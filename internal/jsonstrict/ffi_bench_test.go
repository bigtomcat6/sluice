//go:build sluice_jsonstrict_rust

package jsonstrict

import (
	"fmt"
	"os"
	"testing"
)

// benchmarkGoCheck calls the in-process pure-Go scanner so the Rust run and
// the baseline share one fixture, one limit set and one benchmark loop.
func benchmarkGoCheck(raw []byte) error {
	return goCheckNoDuplicateKeys(raw, defaultScanLimits)
}

func benchmarkRustCheck(raw []byte) error {
	return CheckNoDuplicateKeys(raw)
}

// BenchmarkStrictJSON compares the Go and linked-Rust scanners on the local
// deterministic chat-body fixtures. `-benchmem` reports only Go heap traffic;
// the Rust allocator is measured separately by BenchmarkRustHeap.
func BenchmarkStrictJSON(b *testing.B) {
	for _, size := range []int{1 << 20, 8 << 20} {
		label := fmt.Sprintf("%dMiB", size>>20)
		bodies := []struct {
			name string
			raw  []byte
		}{
			{name: "LargeText", raw: benchmarkLargeTextBody(size)},
			{name: "ManyMessageTool", raw: benchmarkManyMessageToolBody(size)},
		}
		for _, body := range bodies {
			for _, implementation := range []struct {
				name string
				scan func([]byte) error
			}{
				{name: "go", scan: benchmarkGoCheck},
				{name: "rust", scan: benchmarkRustCheck},
			} {
				b.Run(body.name+"/"+label+"/"+implementation.name, func(b *testing.B) {
					benchmarkScan(b, body.raw, implementation.scan)
				})
			}
		}
	}
}

// BenchmarkStrictJSONFixture runs the same comparison against a caller-provided
// local fixture without copying it into Go source:
//
//	SLUICE_JSONSTRICT_FIXTURE=/path/to/body.json \
//	  go test -tags=sluice_jsonstrict_rust ./internal/jsonstrict \
//	  -run '^$' -bench BenchmarkStrictJSONFixture -benchmem
func BenchmarkStrictJSONFixture(b *testing.B) {
	path := os.Getenv("SLUICE_JSONSTRICT_FIXTURE")
	if path == "" {
		b.Skip("set SLUICE_JSONSTRICT_FIXTURE to a local JSON body")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		b.Fatalf("read fixture: %v", err)
	}
	if err := CheckNoDuplicateKeys(raw); err != nil {
		b.Fatalf("fixture rejected by Rust backend: %v", err)
	}
	for _, implementation := range []struct {
		name string
		scan func([]byte) error
	}{
		{name: "go", scan: benchmarkGoCheck},
		{name: "rust", scan: benchmarkRustCheck},
	} {
		b.Run(implementation.name, func(b *testing.B) {
			benchmarkScan(b, raw, implementation.scan)
		})
	}
	b.Run("rust-heap", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		var allocated, peak uint64
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rustResetAllocStats()
			if err := CheckNoDuplicateKeys(raw); err != nil {
				b.Fatalf("scan failed: %v", err)
			}
			allocated += rustAllocTotal()
			if current := rustAllocPeak(); current > peak {
				peak = current
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(allocated)/float64(b.N), "rust-alloc-B/op")
		b.ReportMetric(float64(peak), "rust-peak-B/op")
	})
}

// BenchmarkRustHeap measures the Rust global allocator for the same fixtures.
// The input buffer stays in Go and is passed by pointer, so no Go copy is
// counted; Go's own allocation counters are reported by -benchmem alongside
// these explicit metrics.
func BenchmarkRustHeap(b *testing.B) {
	for _, size := range []int{1 << 20, 8 << 20} {
		label := fmt.Sprintf("%dMiB", size>>20)
		bodies := []struct {
			name string
			raw  []byte
		}{
			{name: "LargeText", raw: benchmarkLargeTextBody(size)},
			{name: "ManyMessageTool", raw: benchmarkManyMessageToolBody(size)},
		}
		for _, body := range bodies {
			b.Run(body.name+"/"+label, func(b *testing.B) {
				if err := CheckNoDuplicateKeys(body.raw); err != nil {
					b.Fatalf("benchmark body rejected: %v", err)
				}
				b.SetBytes(int64(len(body.raw)))
				b.ReportAllocs()
				var allocated, peak uint64
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					rustResetAllocStats()
					if err := CheckNoDuplicateKeys(body.raw); err != nil {
						b.Fatalf("scan failed: %v", err)
					}
					allocated += rustAllocTotal()
					if current := rustAllocPeak(); current > peak {
						peak = current
					}
				}
				b.StopTimer()
				b.ReportMetric(float64(allocated)/float64(b.N), "rust-alloc-B/op")
				b.ReportMetric(float64(peak), "rust-peak-B/op")
			})
		}
	}
}

//go:noinline
func benchmarkGoNoOp() {}

// BenchmarkFFICallOverhead isolates the fixed Go-to-C transition from scanning.
func BenchmarkFFICallOverhead(b *testing.B) {
	b.Run("go-call", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			benchmarkGoNoOp()
		}
	})
	b.Run("cgo-rust-call", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rustNoOp()
		}
	})
}
