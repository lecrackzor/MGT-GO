package database

import (
	"encoding/json"
	"math"
	"strconv"
)

// LevelFields are the columns whose value is a price or a gamma level the user
// reads off the chart. For these, Gexbot's literal 0 is not a price: it is the
// vendor's "no crossing / not computed" placeholder (Opus §2.3-A: 14,231 RTH
// SPX rows on 44 days). A level that arrives as 0 is therefore stored as NULL
// and drawn as a gap. Every other numeric column keeps a real 0: sum_gex_*,
// delta_risk_reversal, min_dte and the counts can legitimately be zero.
var LevelFields = map[string]bool{
	"zero_gamma":        true,
	"major_pos_vol":     true,
	"major_neg_vol":     true,
	"major_pos_oi":      true,
	"major_neg_oi":      true,
	"major_long_gamma":  true,
	"major_short_gamma": true,
	"major_positive":    true,
	"major_negative":    true,
	"major_call_gamma":  true,
	"major_put_gamma":   true,
}

// IsLevelField reports whether field is a level column.
func IsLevelField(field string) bool {
	return LevelFields[field]
}

// SpotField is the price column. It is not a LevelField: a spot of 0 is a
// placeholder the vendor sends before the first print (the corpus has 400 such
// rows, all ≤ 2026-01-14), but unlike a level it is also invalid below zero.
// So it gets its own rule — "a price must be > 0" — instead of the level rule
// "a stored 0 is a placeholder" (D6).
const SpotField = "spot"

// spotMissing reports whether a spot value is the vendor's "no price yet"
// placeholder. A real spot is always a positive price; 0 (or a negative, which
// the feed never sends but a corrupt row can) is not a price the chart can draw.
func spotMissing(v float64) bool {
	return v <= 0
}

// MainWindowFallbackMaxAge bounds how old the last non-null value may be to
// stand in for a NULL in the newest row. Older than this, the main window shows
// "—" rather than a value whose real age the user cannot see.
const MainWindowFallbackMaxAge = 15 * 60 // seconds

// indexOf returns the position of name in list, or -1.
func indexOf(list []string, name string) int {
	for i, v := range list {
		if v == name {
			return i
		}
	}
	return -1
}

// levelValue maps a level field's literal 0 to NaN (which encodes as JSON null
// and draws as a gap) and leaves every other value alone. A non-level field is
// returned unchanged so its real zeros survive the read.
func levelValue(field string, v float64) float64 {
	if LevelFields[field] && v == 0 {
		return math.NaN()
	}
	return v
}

// chartValue is levelValue plus the spot rule: a non-positive spot reads as NaN
// so a stored pre-open 0 draws as a gap rather than a price of 0 (D6). It is the
// single gate every chart read path uses, so the spot mask and the level mask
// cannot drift apart.
func chartValue(field string, v float64) float64 {
	if field == SpotField && spotMissing(v) {
		return math.NaN()
	}
	return levelValue(field, v)
}

// dropPlaceholderZero reports whether a level field's value should be dropped at
// ingest: a numeric zero on a level column is a placeholder. keep is false when
// the value must be dropped; placeholder is true only for that case so a caller
// can count it. A non-level field, or a non-zero value, is kept.
func dropPlaceholderZero(field string, value interface{}) (keep bool, placeholder bool) {
	if !LevelFields[field] {
		return true, false
	}
	if isNumericZero(value) {
		return false, true
	}
	return true, false
}

// isNumericZero reports a value that is numerically 0, whatever numeric type the
// JSON decoder produced.
func isNumericZero(value interface{}) bool {
	f, ok := numericValue(value)
	return ok && f == 0
}

// numericValue returns a value's float form whatever numeric type the decoder
// produced, and whether it was numeric at all.
func numericValue(value interface{}) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		f, err := strconv.ParseFloat(v.String(), 64)
		return f, err == nil
	}
	return 0, false
}
