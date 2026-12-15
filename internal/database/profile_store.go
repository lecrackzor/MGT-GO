package database

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// A full ladder is written on the first sample, when the strike list changes,
// and after this many deltas. Reads walk back only as far as that full ladder.
const profileKeyframeEvery = 40

// maxScanRows bounds how far back profileAtLive widens hunting for a keyframe.
// It is a var so a test can lower it instead of seeding 20k rows.
var maxScanRows = 20000

// profileFormatVersion 2 keeps only the values the chart draws in each ladder
// row. Lookbacks (classic priors, greek prior values) are rebuilt from stored
// history on read, and the constant fields the API always sends empty are
// dropped. A payload without this marker was written by an older build and is
// read exactly as written; it is never re-encoded or rewritten.
const profileFormatVersion = 2

// profileLadderValues is how many leading values of each ladder row survive.
// Everything past that is a lookback, rebuilt from stored history, or is
// constant in the public API (put_cvolume is 0, put_cvolume_priors is null).
var profileLadderValues = map[string]int{
	"strikes":        3, // [strike, gex_vol, gex_oi, priors...]
	"mini_contracts": 4, // [strike, call_ivol, put_ivol, greek, priors..., put_cvolume, put_cvolume_priors]
}

var profileLadderKeys = []string{"strikes", "mini_contracts"}

// normalizeProfile rewrites a live payload to the stored shape: ladder rows are
// trimmed to the values the chart draws and the format marker is added. The
// caller keeps the live payload untouched; only what goes to disk is trimmed.
func normalizeProfile(raw []byte) []byte {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return raw
	}
	// Already in the current storage shape (a recovered payload normalized by
	// BackfillLadderPayload, or a freshly stored chain row). Re-parsing it here
	// would add an unmarshal/marshal pair per ladder for no change.
	if profileIsCurrent(raw) {
		return raw
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return raw
	}
	for key, keep := range profileLadderValues {
		value, ok := obj[key]
		if !ok {
			continue
		}
		if trimmed, changed := trimLadderRows(value, keep); changed {
			obj[key] = trimmed
		}
	}
	obj["_f"] = json.RawMessage(strconv.Itoa(profileFormatVersion))
	return marshalObject(obj)
}

// trimLadderRows keeps the first keep values of every row that has more.
// A row that is not an array, or is already short, is left as it was.
func trimLadderRows(raw json.RawMessage, keep int) (json.RawMessage, bool) {
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || rows == nil {
		return raw, false
	}
	changed := false
	out := make([]json.RawMessage, len(rows))
	for i, row := range rows {
		var values []json.RawMessage
		if json.Unmarshal(row, &values) != nil || len(values) <= keep {
			out[i] = row
			continue
		}
		out[i] = joinRows(values[:keep])
		changed = true
	}
	if !changed {
		return raw, false
	}
	return joinRows(out), true
}

// profileIsCurrent reports whether a stored payload uses the current format.
// A legacy head forces the next write to be a full ladder, so a delta never
// mixes two ladder shapes.
func profileIsCurrent(raw []byte) bool {
	var probe struct {
		F int `json:"_f"`
	}
	if json.Unmarshal(raw, &probe) != nil {
		return false
	}
	return probe.F == profileFormatVersion
}

// stripProfileMeta removes the storage-only keys before a ladder is served.
// Legacy payloads are returned untouched.
func stripProfileMeta(raw []byte) []byte {
	if profileIsCurrent(raw) {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return raw
		}
		delete(obj, "_f")
		return marshalObject(obj)
	}
	return raw
}

var profileStoreReady sync.Map

func ensureProfileTable(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS endpoint_profile (
			timestamp REAL,
			endpoint TEXT,
			payload BLOB,
			PRIMARY KEY (timestamp, endpoint)
		) WITHOUT ROWID
	`); err != nil {
		return err
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_endpoint_profile_ep_ts ON endpoint_profile(endpoint, timestamp)`); err != nil {
		return err
	}
	return nil
}

// prepareProfileStore creates the profile table and its endpoint index once.
// The loader's pooled connection is read-only, so this uses its own handle.
func prepareProfileStore(path string) error {
	if _, ok := profileStoreReady.Load(path); ok {
		return nil
	}
	db, err := sql.Open("sqlite", SQLiteURI(path))
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA busy_timeout=10000"); err != nil {
		return err
	}
	if err := ensureProfileTable(db); err != nil {
		return err
	}
	if err := ensureProfileFillTable(db); err != nil {
		return err
	}
	profileStoreReady.Store(path, struct{}{})
	return nil
}

func markProfileStoreReady(path string) {
	profileStoreReady.Store(path, struct{}{})
}

// encodeProfile stores a full ladder, or a delta of the strikes and fields that
// changed. skip means the sample is identical to the previous one.
// The returned chain is how many deltas have been written since the last full ladder.
func encodeProfile(prev []byte, prevChain int, next []byte) (stored []byte, chain int, skip bool, err error) {
	next = bytes.TrimSpace(next)
	prev = bytes.TrimSpace(prev)
	if len(next) == 0 || next[0] != '{' || !hasStrikeLadder(next) {
		return next, 0, false, nil
	}
	if len(prev) == 0 || prev[0] != '{' || prevChain+1 >= profileKeyframeEvery {
		return next, 0, false, nil
	}
	if bytes.Equal(compact(prev), compact(next)) {
		return nil, prevChain, true, nil
	}
	var prevObj, nextObj map[string]json.RawMessage
	if json.Unmarshal(prev, &prevObj) != nil {
		return next, 0, false, nil
	}
	if err := json.Unmarshal(next, &nextObj); err != nil {
		return nil, 0, false, err
	}
	delta := map[string]interface{}{"_d": 1, "_f": profileFormatVersion, "n": prevChain + 1}
	changed := false
	for _, key := range profileLadderKeys {
		nextRaw, inNext := nextObj[key]
		if !inNext {
			if _, inPrev := prevObj[key]; inPrev {
				// The new sample has no ladder for a key the base carried.
				// A delta would leave the old ladder visible; store a full
				// ladder so the absence is represented.
				return next, 0, false, nil
			}
			continue
		}
		prevRaw, inPrev := prevObj[key]
		prevRows, prevOK := decodeRows(prevRaw)
		nextRows, nextOK := decodeRows(nextRaw)
		if !inPrev || !prevOK || !nextOK || !sameStrikeSeq(prevRows, nextRows) {
			return next, 0, false, nil
		}
		var rows []json.RawMessage
		for i := range nextRows {
			if !bytes.Equal(compact(prevRows[i]), compact(nextRows[i])) {
				rows = append(rows, json.RawMessage(compact(nextRows[i])))
			}
		}
		if len(rows) > 0 {
			delta[key] = rows
			changed = true
		}
	}
	set := map[string]json.RawMessage{}
	seen := map[string]bool{}
	for key, value := range nextObj {
		if isLadderKey(key) {
			continue
		}
		seen[key] = true
		prevValue, ok := prevObj[key]
		if !ok || !bytes.Equal(compact(prevValue), compact(value)) {
			set[key] = json.RawMessage(compact(value))
		}
	}
	if len(set) > 0 {
		delta["set"] = set
		changed = true
	}
	var drop []string
	for key := range prevObj {
		if isLadderKey(key) || seen[key] {
			continue
		}
		drop = append(drop, key)
	}
	if len(drop) > 0 {
		sort.Strings(drop)
		delta["drop"] = drop
		changed = true
	}
	if !changed {
		return nil, prevChain, true, nil
	}
	stored, err = json.Marshal(delta)
	if err != nil {
		return nil, 0, false, err
	}
	return stored, prevChain + 1, false, nil
}

// profileQuery is the Query method on *sql.DB and *sql.Tx.
type profileQuery interface {
	Query(query string, args ...interface{}) (*sql.Rows, error)
	QueryRow(query string, args ...interface{}) *sql.Row
}

// profileAt rebuilds one endpoint as of at (nil means the newest sample).
// A recovered snapshot wins when it is newer than the newest live sample, so a
// filled gap is visible without anything being written into the delta chain.
func profileAt(db profileQuery, endpoint string, at *float64) ([]byte, float64, int, error) {
	body, ts, chain, err := profileAtLive(db, endpoint, at)
	if err != nil {
		return nil, 0, 0, err
	}
	fillBody, fillTS, fillErr := profileFillAt(db, endpoint, at)
	if fillErr != nil {
		return nil, 0, 0, fillErr
	}
	if fillBody != nil && fillTS > ts {
		return stripProfileMeta(fillBody), fillTS, 0, nil
	}
	return body, ts, chain, nil
}

// profileAtLive rebuilds only from the live delta chain. The writer uses this
// for its delta head, because a recovered full snapshot must never become the
// base of a live delta.
func profileAtLive(db profileQuery, endpoint string, at *float64) ([]byte, float64, int, error) {
	// The base of a delta chain is always a full ladder, and one always exists:
	// the first write of a day is stored in full. The common window is
	// profileKeyframeEvery+2 rows. A file written by an older build can hold a
	// longer run of deltas (its flushes were dropped by lock contention), so the
	// window widens until a full ladder is found. The common case reads only the
	// short window; the widen path is rare.
	limit := profileKeyframeEvery + 2
	for {
		body, ts, chain, found, err := profileAtLiveWindow(db, endpoint, at, limit)
		if err != nil {
			return nil, 0, 0, err
		}
		if found {
			return body, ts, chain, nil
		}
		if limit >= maxScanRows {
			// MGT-020: rows exist but none in this window is a full ladder, so the
			// chain cannot be rebuilt. An error naming the endpoint beats a layer
			// that silently disappears (Opus §2.3-N).
			where := "the newest row"
			if at != nil {
				where = fmt.Sprintf("%v", *at)
			}
			return nil, 0, 0, fmt.Errorf("profile %s: no keyframe within %d rows before %s", endpoint, maxScanRows, where)
		}
		limit *= 4
		if limit > maxScanRows {
			limit = maxScanRows
		}
	}
}

func profileAtLiveWindow(db profileQuery, endpoint string, at *float64, limit int) (body []byte, ts float64, chain int, found bool, err error) {
	query := `SELECT timestamp, payload FROM endpoint_profile WHERE endpoint = ?`
	args := []interface{}{endpoint}
	if at != nil {
		query += ` AND timestamp <= ?`
		args = append(args, *at)
	}
	query += ` ORDER BY timestamp DESC LIMIT ?`
	args = append(args, limit)

	rows, err := db.Query(query, args...)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			// A profiles file that only holds recovered snapshots has no live
			// table yet. It is not an error, it is an empty chain.
			return nil, 0, 0, true, nil
		}
		return nil, 0, 0, false, err
	}
	defer rows.Close()

	type sample struct {
		ts  float64
		raw []byte
	}
	var items []sample
	for rows.Next() {
		var rowTS float64
		var payload []byte
		if err := rows.Scan(&rowTS, &payload); err != nil {
			return nil, 0, 0, false, err
		}
		raw, err := gunzipBytes(payload)
		if err != nil {
			return nil, 0, 0, false, fmt.Errorf("profile %s at %v: %w", endpoint, rowTS, err)
		}
		items = append(items, sample{ts: rowTS, raw: raw})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, 0, false, err
	}
	if len(items) == 0 {
		return nil, 0, 0, true, nil
	}
	base := -1
	for i, item := range items {
		if !isProfileDelta(item.raw) {
			base = i
			break
		}
	}
	if base < 0 {
		// No full ladder in this window; the caller widens it.
		return nil, 0, 0, false, nil
	}
	rebuilt := items[base].raw
	for i := base - 1; i >= 0; i-- {
		var applyErr error
		rebuilt, applyErr = applyProfileDelta(rebuilt, items[i].raw)
		if applyErr != nil {
			return nil, 0, 0, false, fmt.Errorf("profile %s at %v: %w", endpoint, items[i].ts, applyErr)
		}
	}
	chain = 0
	if isProfileDelta(items[0].raw) {
		chain = profileDeltaChain(items[0].raw)
	}
	return stripProfileMeta(rebuilt), items[0].ts, chain, true, nil
}

func applyProfileDelta(base, delta []byte) ([]byte, error) {
	var doc struct {
		Strikes []json.RawMessage          `json:"strikes"`
		Mini    []json.RawMessage          `json:"mini_contracts"`
		Set     map[string]json.RawMessage `json:"set"`
		Drop    []string                   `json:"drop"`
	}
	if err := json.Unmarshal(delta, &doc); err != nil {
		return nil, err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(base, &obj); err != nil {
		return nil, err
	}
	if obj == nil {
		obj = map[string]json.RawMessage{}
	}
	if len(doc.Strikes) > 0 {
		merged, err := mergeLadder(obj["strikes"], doc.Strikes)
		if err != nil {
			return nil, err
		}
		obj["strikes"] = merged
	}
	if len(doc.Mini) > 0 {
		merged, err := mergeLadder(obj["mini_contracts"], doc.Mini)
		if err != nil {
			return nil, err
		}
		obj["mini_contracts"] = merged
	}
	for key, value := range doc.Set {
		obj[key] = value
	}
	for _, key := range doc.Drop {
		delete(obj, key)
	}
	return marshalObject(obj), nil
}

func mergeLadder(base json.RawMessage, changes []json.RawMessage) (json.RawMessage, error) {
	rows, ok := decodeRows(base)
	if !ok {
		return nil, fmt.Errorf("ladder base is not a strike list")
	}
	index := make(map[string]int, len(rows))
	for i, row := range rows {
		token, ok := strikeToken(row)
		if !ok {
			return nil, fmt.Errorf("strike row is missing its price")
		}
		index[token] = i
	}
	for _, row := range changes {
		token, ok := strikeToken(row)
		if !ok {
			return nil, fmt.Errorf("changed strike row is missing its price")
		}
		at, found := index[token]
		if !found {
			return nil, fmt.Errorf("changed strike %s is not in the saved ladder", token)
		}
		rows[at] = row
	}
	return joinRows(rows), nil
}

func listProfileEndpoints(db *sql.DB, at *float64) ([]string, error) {
	query := `SELECT DISTINCT endpoint FROM endpoint_profile`
	var args []interface{}
	if at != nil {
		query += ` WHERE timestamp <= ?`
		args = append(args, *at)
	}
	rows, err := db.Query(query, args...)
	if err != nil {
		if !strings.Contains(err.Error(), "no such table") {
			return nil, err
		}
		// No live rows at all; the fill table may still have some.
		return profileFillEndpoints(db, at)
	}
	defer rows.Close()
	var names []string
	seen := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	filled, err := profileFillEndpoints(db, at)
	if err != nil {
		return nil, err
	}
	for _, name := range filled {
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	return names, nil
}

func hasStrikeLadder(raw []byte) bool {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return false
	}
	for _, key := range profileLadderKeys {
		rows, ok := decodeRows(obj[key])
		if ok && len(rows) > 0 {
			return true
		}
	}
	return false
}

func isLadderKey(key string) bool {
	for _, name := range profileLadderKeys {
		if key == name {
			return true
		}
	}
	return false
}

func isProfileDelta(raw []byte) bool {
	var probe struct {
		D int `json:"_d"`
	}
	return json.Unmarshal(raw, &probe) == nil && probe.D == 1
}

func profileDeltaChain(raw []byte) int {
	var probe struct {
		N int `json:"n"`
	}
	if json.Unmarshal(raw, &probe) != nil || probe.N < 0 {
		return 0
	}
	return probe.N
}

func decodeRows(raw json.RawMessage) ([]json.RawMessage, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, false
	}
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || len(rows) == 0 {
		return nil, false
	}
	for _, row := range rows {
		if _, ok := strikeToken(row); !ok {
			return nil, false
		}
	}
	return rows, true
}

func sameStrikeSeq(a, b []json.RawMessage) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		left, okA := strikeToken(a[i])
		right, okB := strikeToken(b[i])
		if !okA || !okB || left != right {
			return false
		}
	}
	return true
}

func strikeToken(row json.RawMessage) (string, bool) {
	// Every vendor strike row starts with a JSON number, the strike itself.
	// Reading it with a scanner avoids a json.Decoder and two allocations per
	// row. Any other shape falls through to the decoder, so the result is
	// identical to the general path.
	if token, ok, handled := strikeTokenNumber(row); handled {
		return token, ok
	}
	dec := json.NewDecoder(bytes.NewReader(row))
	token, err := dec.Token()
	if err != nil || token != json.Delim('[') {
		return "", false
	}
	var first json.RawMessage
	if err := dec.Decode(&first); err != nil {
		return "", false
	}
	return string(compact(first)), true
}

// strikeTokenNumber returns the compacted first element of a row whose first
// element is a bare JSON number, which is every strike row. handled is false
// when the row is not that shape, and the caller must use the general decoder.
func strikeTokenNumber(row json.RawMessage) (token string, ok, handled bool) {
	// Trim only the four bytes RFC 8259 calls whitespace, which is all
	// encoding/json skips. bytes.TrimSpace also strips Unicode spaces, so a row
	// prefixed with a form feed or a no-break space would pass the fast path
	// while the decoder rejects it.
	raw := trimJSONSpace(row)
	if len(raw) < 2 || raw[0] != '[' {
		return "", false, false
	}
	i := 1
	for i < len(raw) && isJSONSpace(raw[i]) {
		i++
	}
	start := i
	i = scanJSONNumber(raw, i)
	if i == start {
		return "", false, false
	}
	numberEnd := i
	for i < len(raw) && isJSONSpace(raw[i]) {
		i++
	}
	if i >= len(raw) || (raw[i] != ',' && raw[i] != ']') {
		return "", false, false
	}
	return string(raw[start:numberEnd]), true, true
}

// scanJSONNumber advances past one RFC 8259 number, returning the start index
// when the bytes there are not a valid number.
func scanJSONNumber(raw []byte, i int) int {
	start := i
	if i < len(raw) && raw[i] == '-' {
		i++
	}
	if i >= len(raw) {
		return start
	}
	switch {
	case raw[i] == '0':
		i++
	case raw[i] >= '1' && raw[i] <= '9':
		for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
	default:
		return start
	}
	if i < len(raw) && raw[i] == '.' {
		i++
		digits := i
		for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
		if i == digits {
			return start
		}
	}
	if i < len(raw) && (raw[i] == 'e' || raw[i] == 'E') {
		i++
		if i < len(raw) && (raw[i] == '+' || raw[i] == '-') {
			i++
		}
		digits := i
		for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
		if i == digits {
			return start
		}
	}
	return i
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// trimJSONSpace strips only the bytes JSON treats as whitespace, so the fast
// path sees exactly what encoding/json would skip.
func trimJSONSpace(raw []byte) []byte {
	start, end := 0, len(raw)
	for start < end && isJSONSpace(raw[start]) {
		start++
	}
	for end > start && isJSONSpace(raw[end-1]) {
		end--
	}
	return raw[start:end]
}

func joinRows(rows []json.RawMessage) json.RawMessage {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, row := range rows {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(compact(row))
	}
	buf.WriteByte(']')
	return buf.Bytes()
}

func marshalObject(fields map[string]json.RawMessage) []byte {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		name, _ := json.Marshal(key)
		buf.Write(name)
		buf.WriteByte(':')
		buf.Write(compact(fields[key]))
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

func compact(raw []byte) []byte {
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil {
		return bytes.TrimSpace(raw)
	}
	return buf.Bytes()
}
