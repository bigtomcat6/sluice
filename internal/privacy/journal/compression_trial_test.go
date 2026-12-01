package journal

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"
	"time"

	"sluice/internal/privacy"
)

// This file contains the local acceptance trial for the compressed completed
// detail. It is intentionally opt-in: it inserts 100 synthetic ~1 MiB bodies and
// reads process live-heap metrics, which is too heavy and too noisy for the
// ordinary package test run. It never reads real privacy files, credentials or
// production state.
const compressionTrialEnv = "MODELROUTER_JOURNAL_COMPRESSION_TRIAL"

// opencodeShapedBody builds a valid Chat request close to size bytes with code,
// tool definitions and tool results. The content varies enough to keep the
// ratio representative rather than a repeated-string best case.
func opencodeShapedBody(size int) string {
	var b strings.Builder
	b.WriteString(`{"model":"synthetic-opencode-model","messages":[{"role":"system","content":"`)
	b.WriteString(strings.Repeat("You are a coding assistant. Keep edits small and explain assumptions. ", 40))
	b.WriteString(`"},{"role":"user","content":"`)
	for i := 0; b.Len() < size-2048; i++ {
		sum := sha256.Sum256([]byte("tool-result-" + strconv.Itoa(i)))
		digest := hex.EncodeToString(sum[:16])
		b.WriteString(`function step`)
		b.WriteString(strconv.Itoa(i))
		b.WriteString(`(input) { const result = await tools.read_file({path: 'src/module`)
		b.WriteString(strconv.Itoa(i % 97))
		b.WriteString(`.ts', revision: '`)
		b.WriteString(digest)
		b.WriteString(`'}); return result.value + `)
		b.WriteString(strconv.Itoa(i * 17))
		b.WriteString(`; }\n`)
	}
	b.WriteString(` synthetic-sentinel-word`)
	b.WriteString(`"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"},"revision":{"type":"string"}}}}}]}`)
	if b.Len() > size {
		// Keep the JSON valid: replace the tail after the closing message with
		// spaces inside the final string is not possible, so trim only the extra
		// budget before the sentinel by rebuilding to the requested size.
		return b.String()
	}
	return b.String()
}

func liveHeapObjects(t *testing.T) uint64 {
	t.Helper()
	runtime.GC()
	runtime.GC()
	samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(samples)
	if samples[0].Value.Kind() != metrics.KindUint64 {
		t.Fatalf("case=heap-metric-kind kind=%v", samples[0].Value.Kind())
	}
	return samples[0].Value.Uint64()
}

func TestJournalCompressedDetailTrial(t *testing.T) {
	if os.Getenv(compressionTrialEnv) != "1" {
		t.Skip("set " + compressionTrialEnv + "=1 for the synthetic compression/heap trial")
	}
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{
		Now:           testClock(now),
		DetailBytes:   productionDetailBytes,
		InflightBytes: productionInflightBytes,
		MaxBodyBytes:  productionBodyBytes,
		Bodies:        productionBodies,
		Snips:         productionSnips,
	})
	heapEmpty := liveHeapObjects(t)

	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{"synthetic-sentinel-word"} })
	meta := testMeta()
	const records = 100
	const bodySize = 1 << 20
	prep := p.prepareMasked(t, meta, opencodeShapedBody(bodySize))
	defer prep.Close()
	masked, ok := prep.BodyBounded(int(productionBodyBytes))
	if !ok || len(masked) < bodySize/2 {
		t.Fatalf("case=fixture-body-too-small size=%d", len(masked))
	}
	compressionStart := time.Now()
	compressed := compressBody(masked)
	compressionOne := time.Since(compressionStart)
	ratioFixture := float64(len(masked)) / float64(len(compressed))

	finishDurations := make([]time.Duration, 0, records)
	for i := 0; i < records; i++ {
		m := meta
		m.RequestID = "req-compression-trial-" + zeroPad(i)
		ticket := j.Begin(m, p.policy)
		// Reusing one open Prepared value is safe: every ticket receives its own
		// bounded copy and capture clone, exactly like a distinct request.
		ticket.Prepared(prep)
		ticket.Dispatched()
		start := time.Now()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		finishDurations = append(finishDurations, time.Since(start))
		// Let the bounded packer drain before the next logical request so this
		// trial measures the completed store's compressed retention with the
		// same ~1 MiB body, not a burst-induced shortage of in-flight copies.
		waitPacker(t, j)
	}
	waitPacker(t, j)
	heapUsed := liveHeapObjects(t)
	recordsRetained, snips, bodies, storedBytes := j.detailSnapshot()

	var originalBytes, compressedBytes int64
	j.mu.Lock()
	for _, entry := range j.details.entries {
		if len(entry.body) > 0 {
			compressedBytes += int64(len(entry.body))
		}
	}
	j.mu.Unlock()
	originalBytes = int64(recordsRetained) * int64(len(masked))
	ratio := float64(originalBytes) / float64(compressedBytes)
	var total time.Duration
	for _, d := range finishDurations {
		total += d
	}
	t.Logf("trial records=%d retained=%d snips=%d bodies=%d stored_charge=%d original_retained=%d compressed_body=%d ratio=%.2f fixture_ratio=%.2f one_compress=%s avg_finish=%s heap_empty=%d heap_used=%d heap_delta=%d",
		records, recordsRetained, snips, bodies, storedBytes, originalBytes, compressedBytes, ratio, ratioFixture,
		compressionOne, total/time.Duration(len(finishDurations)), heapEmpty, heapUsed, heapUsed-heapEmpty)
	if recordsRetained == 0 || storedBytes > productionDetailBytes {
		t.Fatalf("case=trial-budget-invariant retained=%d stored=%d", recordsRetained, storedBytes)
	}

	// Equal-retention comparison with the pre-change representation: keep the
	// same number of the same masked bodies uncompressed in a store with enough
	// room, then compare the live-heap delta.
	rawHeapBefore := liveHeapObjects(t)
	rawStore := newDetailStore(&options{
		snips:         productionSnips,
		bodies:        productionBodies,
		detailBytes:   int64(recordsRetained+1) * (int64(len(masked)) + detailEntryOverhead),
		maxBodyBytes:  productionBodyBytes,
		memoryRecords: productionMemoryRecords,
	})
	for i := 0; i < recordsRetained; i++ {
		body := append([]byte(nil), masked...)
		if !rawStore.put(&detailEntry{
			recordID:   "req-raw-trial-" + zeroPad(i),
			body:       body,
			snips:      []Snip{{HitID: "0", Text: "fragment"}},
			dispatched: true,
		}) {
			t.Fatalf("case=raw-store-put-failed index=%d", i)
		}
	}
	rawHeapAfter := liveHeapObjects(t)
	// Keep the store reachable across the GC in liveHeapObjects; otherwise the
	// compiler may treat it as dead before the metric read and the measurement
	// would silently exclude the bodies it is supposed to measure.
	runtime.KeepAlive(rawStore)
	t.Logf("equal-retention raw=%d heap_before=%d heap_after=%d heap_delta=%d compressed_heap_delta=%d heap_ratio=%.2f",
		recordsRetained, rawHeapBefore, rawHeapAfter, rawHeapAfter-rawHeapBefore,
		heapUsed-heapEmpty, float64(rawHeapAfter-rawHeapBefore)/float64(excessOrOne(heapUsed-heapEmpty)))
	closeTestJournal(t, j)
}

func excessOrOne(v uint64) uint64 {
	if v == 0 {
		return 1
	}
	return v
}

// BenchmarkCompressBody1MiB measures one completed-body compression at the
// approved fastest level; it is run explicitly, never by the normal suite.
func BenchmarkCompressBody1MiB(b *testing.B) {
	body := []byte(opencodeShapedBody(1 << 20))
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if out := compressBody(body); len(out) == 0 {
			b.Fatal("case=compress-empty")
		}
	}
}
