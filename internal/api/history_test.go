package api

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"market-terminal/internal/config"
)

// A Classic account must never spend a request on a Greek or orderflow
// category, because that is a 403 and a wasted quota slot.
func TestHistoryCategoriesFollowTiers(t *testing.T) {
	settings := &config.Settings{APISubscriptionTiers: []string{"classic"}}
	categories := HistoryCategoriesForEndpoints(GetEndpointsForTiers(settings.APISubscriptionTiers))
	if len(categories) == 0 {
		t.Fatal("classic account resolved no categories")
	}
	for _, category := range categories {
		if category.Package != "classic" {
			t.Fatalf("classic account requested %s/%s", category.Package, category.Category)
		}
	}

	state := HistoryCategoriesForEndpoints(GetEndpointsForTiers([]string{"state"}))
	seen := map[string]bool{}
	for _, category := range state {
		seen[category.Package] = true
	}
	if !seen["state"] {
		t.Fatalf("state account resolved %v", state)
	}
	if seen["orderflow"] {
		t.Fatal("state account requested orderflow")
	}

	found := false
	for _, category := range HistoryCategoriesForEndpoints(GetEndpointsForTiers([]string{"orderflow"})) {
		if category.Endpoint == "orderflow" {
			found = true
		}
	}
	if !found {
		t.Fatal("orderflow account resolved no orderflow category")
	}
}

func TestArchiveEndpointMapping(t *testing.T) {
	cases := map[string]string{
		"classic/gex_zero":    "classic_zero",
		"classic/gex_full":    "classic_full",
		"state/delta_zero":    "delta_zero",
		"state/gamma_one":     "gamma_one",
		"orderflow/orderflow": "orderflow",
	}
	for path, want := range cases {
		parts := strings.SplitN(path, "/", 2)
		if got := EndpointForArchive(parts[0], parts[1]); got != want {
			t.Fatalf("%s -> %q, want %q", path, got, want)
		}
	}
	if EndpointForArchive("classic", "volume_zero") != "" {
		t.Fatal("volume_zero must not map to an endpoint")
	}
}

func TestArchiveDateFromDisposition(t *testing.T) {
	cases := map[string]string{
		`attachment; filename="SPX_2026-11-17.zip"`: "2026-11-17",
		`attachment; filename=SPX_20261117.zip`:     "2026-11-17",
		`attachment; filename="spx-archive.zip"`:    "",
		``:                                          "",
	}
	for header, want := range cases {
		if got := archiveDateFromDisposition(header); got != want {
			t.Fatalf("%q -> %q, want %q", header, got, want)
		}
	}
}

func TestParseHistoryStreamForms(t *testing.T) {
	ndjson := `{"timestamp":1700000000,"spot":6000,"strikes":[[6000,1,2,[9,8,7,6,5]]]}` + "\n" +
		`{"timestamp":1700000001,"spot":6001}` + "\n"
	array := `[{"timestamp":1700000000,"spot":6000,"strikes":[[6000,1,2,[9,8,7,6,5]]]},{"timestamp":1700000001,"spot":6001}]`
	for name, body := range map[string]string{"ndjson": ndjson, "array": array} {
		var got []HistorySample
		err := parseHistoryStream(context.Background(), strings.NewReader(body), func(sample HistorySample) error {
			got = append(got, sample)
			return nil
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got) != 2 {
			t.Fatalf("%s: %d samples", name, len(got))
		}
		if got[0].Timestamp != 1700000000 || got[1].Timestamp != 1700000001 {
			t.Fatalf("%s timestamps: %v", name, got)
		}
		if _, ok := got[0].Payload["timestamp"]; ok {
			t.Fatalf("%s kept the timestamp field", name)
		}
		if _, ok := got[0].Payload["strikes"]; !ok {
			t.Fatalf("%s dropped the ladder", name)
		}
	}
}

// A rate limited history call must return straight away so the pass can stop.
func TestFetchIntradayHistoryRateLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	client := NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	_, err := client.FetchIntradayHistory(context.Background(), "SPX", "classic", "gex_zero", 1, 2)
	var limited *RateLimitError
	if !errors.As(err, &limited) {
		t.Fatalf("error = %v, want RateLimitError", err)
	}
	if limited.RetryAfter != "120" {
		t.Fatalf("retry after = %q", limited.RetryAfter)
	}
}

// The archive reader decodes a gzipped entry and skips entries with no
// snapshot endpoint, without decoding them.
func TestReadEODArchiveSkipsUnknownEntries(t *testing.T) {
	archive := buildTestArchive(t, map[string]string{
		"SPX/classic/gex_zero/SPX_2026-11-17.json.gz":    `{"timestamp":1700000000,"spot":6000}` + "\n",
		"SPX/orderflow/orderflow/SPX_2026-11-17.json.gz": `{"timestamp":1700000000,"zgr":1}` + "\n",
		"SPX/notes/readme.txt":                           "not a snapshot",
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="SPX_2026-11-17.zip"`)
		w.Write(archive)
	}))
	defer server.Close()

	client := NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	var endpoints []string
	date, err := client.ReadEODArchive(context.Background(), "SPX", "", func(endpoint string, sample HistorySample) error {
		endpoints = append(endpoints, endpoint)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if date != "2026-11-17" {
		t.Fatalf("archive date = %q", date)
	}
	if len(endpoints) != 2 {
		t.Fatalf("endpoints = %v", endpoints)
	}
	for _, endpoint := range endpoints {
		if endpoint == "" {
			t.Fatal("unknown archive entry was decoded")
		}
	}
}

// countingBody records how many bytes the client reads from a response body.
type countingBody struct {
	r     io.Reader
	read  *int64
	close []func()
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	atomic.AddInt64(b.read, int64(n))
	return n, err
}

func (b *countingBody) Close() error {
	for _, fn := range b.close {
		fn()
	}
	return nil
}

type countingTransport struct {
	read   *int64
	status int
	header http.Header
}

func (t *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body := &countingBody{r: bytes.NewReader(make([]byte, 4<<20)), read: t.read}
	return &http.Response{
		StatusCode: t.status,
		Header:     t.header,
		Body:       body,
		Request:    req,
	}, nil
}

// MGT-008: when the server still serves an older session, the reader must
// abort from the date header before reading the body.
func TestReadEODArchiveAbortsBeforeBodyWhenNotPublished(t *testing.T) {
	var read int64
	client := NewClient("test-key", func(string, string) {})
	defer client.Close()
	client.httpClient.Transport = &countingTransport{
		read:   &read,
		status: http.StatusOK,
		header: http.Header{"Content-Disposition": {`attachment; filename="SPX_2026-11-17.zip"`}},
	}

	served, err := client.ReadEODArchive(context.Background(), "SPX", "2026-11-18", func(string, HistorySample) error {
		t.Fatal("visit called for an archive that was not published")
		return nil
	})
	var notPublished *ArchiveNotPublishedError
	if !errors.As(err, &notPublished) {
		t.Fatalf("error = %v, want *ArchiveNotPublishedError", err)
	}
	if notPublished.Served != "2026-11-17" || notPublished.Requested != "2026-11-18" {
		t.Fatalf("error = %+v", notPublished)
	}
	if served != "2026-11-17" {
		t.Fatalf("served date = %q", served)
	}
	if read != 0 {
		t.Fatalf("client read %d body bytes of an unpublished archive; want 0", read)
	}
}

// MGT-009: the archive body is streamed to a temp file, not buffered in RAM.
// spoolToTempFile must not allocate in proportion to the body size.
func TestSpoolToTempFileBoundedMemory(t *testing.T) {
	const size = 128 << 20
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	// A reader that produces `size` bytes without holding them in RAM.
	f, written, err := spoolToTempFile("", io.LimitReader(zeroReader{}, size), size+1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		f.Close()
		os.Remove(f.Name())
	}()

	runtime.ReadMemStats(&after)
	if written != size {
		t.Fatalf("spooled %d bytes, want %d", written, size)
	}
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != size {
		t.Fatalf("temp file size = %d, want %d", info.Size(), size)
	}
	// Buffering would allocate ~128 MB; spooling should stay far under.
	const budget = 16 << 20
	if delta := after.TotalAlloc - before.TotalAlloc; delta > budget {
		t.Fatalf("spool allocated %d MB, want under %d MB", delta>>20, budget>>20)
	}
}

// The cap still rejects an oversized archive without buffering it.
func TestSpoolToTempFileRejectsOversize(t *testing.T) {
	_, _, err := spoolToTempFile("", io.LimitReader(zeroReader{}, 2048), 1024)
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("err = %v, want an oversize error", err)
	}
}

// A configured spool directory must be created and used, so archive temp files
// can live beside the data drive instead of a RAM-backed system /tmp.
func TestSpoolToTempFileUsesConfiguredDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spool")
	f, written, err := spoolToTempFile(dir, strings.NewReader("archive"), 1024)
	if err != nil {
		t.Fatal(err)
	}
	path := f.Name()
	defer func() {
		f.Close()
		os.Remove(path)
	}()
	if written != int64(len("archive")) {
		t.Fatalf("written = %d", written)
	}
	if filepath.Dir(path) != dir {
		t.Fatalf("spool path = %s, want directory %s", path, dir)
	}
}

// zeroReader yields an endless run of zero bytes for sizing tests.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

// MGT-016: the usage line's limiter field is "unknown" with no callback and the
// callback's text once one is installed.
func TestLimiterLineReportsUnknownAndCallback(t *testing.T) {
	client := NewClient("test-key", func(string, string) {})
	defer client.Close()

	if got := client.limiterLine(); !strings.Contains(got, "limit=unknown") {
		t.Fatalf("default limiter line = %q, want limit=unknown", got)
	}

	client.SetLimiterStatus(func() string { return "limit=120 remaining=90 interval=2.00s" })
	if got := client.limiterLine(); got != "limit=120 remaining=90 interval=2.00s" {
		t.Fatalf("limiter line = %q", got)
	}
}

// A gateway blip must be retried, not surfaced as a permanent failure.
func TestFetchEndpointRetriesServerErrors(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error":"unavailable"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"timestamp":1700000000,"spot":6000,"strikes":[[6000,1,2]]}`))
	}))
	defer server.Close()

	client := NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	data, err := client.FetchEndpoint(context.Background(), "classic_zero", "SPX")
	if err != nil {
		t.Fatal(err)
	}
	if data["spot"] != 6000.0 {
		t.Fatalf("spot = %#v", data["spot"])
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
}

// A truncated body decodes as invalid JSON; one retry recovers it.
func TestFetchEndpointRetriesInvalidJSON(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Write([]byte(`{"timestamp":1700000000,"spot":`))
			return
		}
		w.Write([]byte(`{"timestamp":1700000000,"spot":6000}`))
	}))
	defer server.Close()

	client := NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	if _, err := client.FetchEndpoint(context.Background(), "classic_zero", "SPX"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

// A 403 is the account's tier, not a blip, and must not be retried.
func TestFetchEndpointDoesNotRetryForbidden(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	client := NewClient("test-key", func(string, string) {})
	client.SetBaseURL(server.URL)
	_, err := client.FetchEndpoint(context.Background(), "gamma_zero", "SPX")
	var subscription *SubscriptionError
	if !errors.As(err, &subscription) {
		t.Fatalf("error = %v, want SubscriptionError", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}

// buildTestArchive builds a zip whose entries are gzipped JSON, the shape the
// end-of-day route serves.
func buildTestArchive(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(name, ".gz") {
			gz := gzip.NewWriter(w)
			if _, err := gz.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
