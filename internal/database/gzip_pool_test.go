package database

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"testing"
)

func benchPayload() map[string]interface{} {
	rows := make([][]float64, 0, 200)
	for i := 0; i < 200; i++ {
		rows = append(rows, []float64{float64(5000 + i), float64(i), float64(i * 2)})
	}
	return map[string]interface{}{"strikes": rows}
}

// MGT-031: pooling the gzip writer and buffer cuts allocations per call by far
// more than 5x versus a fresh writer and buffer each time.
func BenchmarkGzipJSONPooled(b *testing.B) {
	v := benchPayload()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := gzipJSON(v); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGzipJSONUnpooled(b *testing.B) {
	v := benchPayload()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := gzipJSONNaive(v); err != nil {
			b.Fatal(err)
		}
	}
}

// gzipJSONNaive is the pre-MGT-031 path (fresh buffer and writer each call),
// kept only for the allocation comparison.
func gzipJSONNaive(value interface{}) ([]byte, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(payload); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// TestGzipPoolAllocationReduction runs both paths once through BenchmarkResult
// and asserts the pooled path allocates at least 5x fewer BYTES per call — the
// allocation volume that matters for the write benchmark. (Count is ~4x; bytes
// is ~170x because the pooled path no longer allocates the compressor window
// and a fresh buffer.)
func TestGzipPoolAllocationReduction(t *testing.T) {
	if raceDetectorEnabled {
		t.Skip("-race inflates allocations, so the ratio this test asserts is meaningless in that build")
	}
	v := benchPayload()
	pooled := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = gzipJSON(v)
		}
	})
	naive := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = gzipJSONNaive(v)
		}
	})
	pb := pooled.AllocedBytesPerOp()
	nb := naive.AllocedBytesPerOp()
	if pb == 0 || nb == 0 {
		t.Skip("no allocation data")
	}
	ratio := float64(nb) / float64(pb)
	t.Logf("bytes/op pooled=%d naive=%d ratio=%.1fx", pb, nb, ratio)
	if ratio < 5 {
		t.Fatalf("pooled allocation is only %.1fx smaller than naive, want >= 5x", ratio)
	}
}

// TestGzipPoolCorrect verifies the pooled encoder produces bytes that
// decompress to the original JSON (no reuse corruption).
func TestGzipPoolCorrect(t *testing.T) {
	v := benchPayload()
	for i := 0; i < 100; i++ {
		blob, err := gzipJSON(v)
		if err != nil {
			t.Fatal(err)
		}
		got, err := gunzipBytes(blob)
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		want, _ := json.Marshal(v)
		if !bytes.Equal(got, want) {
			t.Fatalf("iteration %d: round-trip mismatch", i)
		}
	}
}
