package journal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
	"time"

	"sluice/internal/privacy"
)

// TestJournalCompressesCompletedBody is the first compression slice: after a
// dispatched request finishes, the stored body is the compressed representation,
// while the payload view still returns the exact masked body.
func TestJournalCompressesCompletedBody(t *testing.T) {
	now := time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{
		Now:          testClock(now),
		DetailBytes:  64 << 20,
		MaxBodyBytes: 4 << 20,
		Bodies:       8,
		Snips:        32,
	})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	meta := testMeta()
	meta.RequestID = "req-compressed-roundtrip"
	ticket := j.Begin(meta, p.policy)
	// Repetitive JSON text plus a real masked hit: the original is large, the
	// compressed form is far smaller, and the masked payload is exact.
	prep := p.prepareMasked(t, meta, chatBody(strings.Repeat("abcdefghij", 6000)+" "+sentinelWord))
	expectedBody := string(append([]byte(nil), prep.Body()...))
	hits := prep.Hits()
	if len(hits) == 0 {
		prep.Close()
		t.Fatal("case=fixture-hit-missing")
	}
	hitID := hits[0].ID
	originalValue, _ := prep.Capture().Reveal(hitID)
	ticket.Prepared(prep)
	expectedSnips := append([]Snip(nil), ticketEntry(t, ticket).snips...)
	ticket.Dispatched()
	prep.Close()
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})

	payload, err := j.Payload(context.Background(), meta.RequestID)
	if err != nil {
		t.Fatalf("case=compressed-payload-missing code=%s", codeOf(t, err))
	}
	if payload.Body != expectedBody {
		t.Fatalf("case=compressed-payload-differs got=%d want=%d", len(payload.Body), len(expectedBody))
	}
	if len(payload.Snips) != len(expectedSnips) {
		t.Fatalf("case=compressed-snips-differ got=%d want=%d", len(payload.Snips), len(expectedSnips))
	}
	for i := range expectedSnips {
		if payload.Snips[i] != expectedSnips[i] {
			t.Fatalf("case=compressed-snip-row-differ index=%d", i)
		}
	}
	if value, err := j.Reveal(context.Background(), meta.RequestID, hitID); err != nil || value != originalValue {
		t.Fatalf("case=compressed-reveal-differ value_len=%d err=%s", len(value), codeOf(t, err))
	}

	waitPacker(t, j)
	j.mu.Lock()
	entry := j.details.entries[meta.RequestID]
	stored := 0
	if entry != nil {
		stored = len(entry.body)
	}
	j.mu.Unlock()
	if entry == nil {
		t.Fatal("case=completed-entry-missing")
	}
	if stored >= len(expectedBody) {
		t.Fatalf("case=completed-body-not-compressed stored=%d original=%d", stored, len(expectedBody))
	}
	// The existing read-only usage surface keeps its exact signature; its byte
	// count now reflects compressed completed storage.
	var snapshot func() (records, snips, bodies int, bytes int64) = j.detailSnapshot
	_, _, _, charged := snapshot()
	if charged <= 0 || charged >= int64(len(expectedBody)) {
		t.Fatalf("case=detail-snapshot-not-compressed charge=%d original=%d", charged, len(expectedBody))
	}
	closeTestJournal(t, j)
}

// hexBody is deterministic fixed-size text for tests that only need a body of
// a known size. It is not a compression fixture: the fastest DEFLATE level may
// store random hex nearly verbatim, and that behavior changes with the Go
// toolchain. It never contains a secret.
func hexBody(size int) string {
	var out strings.Builder
	for i := 0; len(out.String()) < size; i++ {
		sum := sha256.Sum256([]byte("journal-fixture-" + strconv.Itoa(i)))
		out.WriteString(hex.EncodeToString(sum[:8]))
		out.WriteString(" ")
	}
	return out.String()[:size]
}

// TestJournalCompletedStoreChargesCompressedBytes proves the completed entry is
// accounted by its compressed storage, not by the original body length. The
// entry is packed the way Finish does it, outside the journal state lock, and
// the fixture is the representative JSON request shape used by the compression
// trial rather than random hex, whose ratio depends on the Go fast encoder.
func TestJournalCompletedStoreChargesCompressedBytes(t *testing.T) {
	body := []byte(opencodeShapedBody(1 << 20))
	store := newDetailStore(&options{snips: 8, bodies: 8, detailBytes: 2 << 20, memoryRecords: 8})
	entry := &detailEntry{recordID: "req-charge-compressed", body: body, dispatched: true}
	entry.packBody()
	if !entry.packed {
		t.Fatal("case=fixture-not-packed")
	}
	if !store.put(entry) {
		t.Fatal("case=fixture-put-failed")
	}
	_, _, bodies, _ := store.snapshot()
	if bodies != 1 {
		t.Fatalf("case=fixture-body-missing bodies=%d", bodies)
	}
	if entry.bytes != detailEntryOverhead+int64(len(entry.body)) {
		t.Fatalf("case=completed-charge-not-compressed-size bytes=%d compressed=%d", entry.bytes, len(entry.body))
	}
	ratio := float64(len(body)) / float64(entry.bytes)
	t.Logf("structured-fixture ratio=%.2f original=%d compressed_charge=%d", ratio, len(body), entry.bytes)
	if ratio < 1.25 {
		t.Fatalf("case=completed-not-charged-compressed bytes=%d original=%d", entry.bytes, len(body))
	}
}

// TestJournalCompressedBudgetKeepsFIFOOrder proves the completed byte budget is
// checked against the compressed size and eviction stays oldest-first. The
// budget is derived from the actual compressed charge, so the assertion does
// not depend on a compressor ratio that changes with the Go toolchain. It is
// still below two uncompressed entries, so retaining two records is only
// possible with compressed accounting.
func TestJournalCompressedBudgetKeepsFIFOOrder(t *testing.T) {
	now := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	body := opencodeShapedBody(8 << 10)

	// Measure one published entry's real charge first. The probe budget keeps
	// the single record, so its snapshot is exactly the charge the real store
	// applies to each of the four records below.
	probe, _ := openTestJournal(t, Options{
		Now:          testClock(now),
		DetailBytes:  4 << 20,
		MaxBodyBytes: 1 << 20,
		Bodies:       10,
		Snips:        32,
	})
	probeMeta := testMeta()
	probeMeta.RequestID = "req-compressed-fifo-probe"
	probeTicket := finishTicket(t, probe, p, probeMeta, body, now)
	probeTicket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	waitPacker(t, probe)
	_, _, _, charge := probe.detailSnapshot()
	closeTestJournal(t, probe)
	if charge <= 0 {
		t.Fatal("case=fixture-charge-missing")
	}

	// Two charges fit, three do not. With uncompressed entries the budget would
	// hold at most one, so the two surviving records rely on compressed storage.
	budget := 2*charge + charge/2
	if budget >= 2*(detailEntryOverhead+int64(len(body))) {
		t.Fatalf("case=fixture-budget-fits-uncompressed budget=%d original=%d", budget, len(body))
	}
	j, _ := openTestJournal(t, Options{
		Now:          testClock(now),
		DetailBytes:  budget,
		MaxBodyBytes: 1 << 20,
		Bodies:       10,
		Snips:        32,
	})
	for i := 0; i < 4; i++ {
		meta := testMeta()
		meta.RequestID = "req-compressed-fifo-" + itoa(i)
		ticket := finishTicket(t, j, p, meta, body, now)
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	}
	waitPacker(t, j)
	_, _, bodies, bytes := j.detailSnapshot()
	if bytes > budget {
		t.Fatalf("case=compressed-budget-exceeded bytes=%d budget=%d", bytes, budget)
	}
	if bodies > 10 {
		t.Fatalf("case=body-slots-exceeded bodies=%d", bodies)
	}
	// Oldest-first eviction leaves only the two newest records.
	for _, i := range []int{0, 1} {
		if _, err := j.Payload(context.Background(), "req-compressed-fifo-"+itoa(i)); err == nil {
			t.Fatalf("case=oldest-compressed-detail-retained index=%d", i)
		}
	}
	for _, i := range []int{2, 3} {
		if _, err := j.Payload(context.Background(), "req-compressed-fifo-"+itoa(i)); err != nil {
			t.Fatalf("case=newest-compressed-detail-missing index=%d code=%s", i, codeOf(t, err))
		}
	}
	closeTestJournal(t, j)
}

// TestJournalCompletedEntriesSurviveInFlightReservation proves the in-flight
// budget is separate from the completed one: holding the whole in-flight
// allowance must not deny a finished record its stored detail.
func TestJournalCompletedEntriesSurviveInFlightReservation(t *testing.T) {
	now := time.Date(2026, 11, 26, 10, 30, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{
		Now:          testClock(now),
		DetailBytes:  1 << 20,
		MaxBodyBytes: 1 << 20,
		Bodies:       4,
		Snips:        16,
	})
	held := j.reserveInflight(j.opts.detailBytes)
	if held == 0 {
		t.Fatal("case=fixture-reservation-not-granted")
	}
	defer j.settleInflight(held, 0)
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	meta := testMeta()
	meta.RequestID = "req-completed-during-reservation"
	ticket := j.Begin(meta, p.policy)
	prep := p.prepareMasked(t, meta, chatBody(strings.Repeat("h", 512<<10)+" "+sentinelWord))
	ticket.Prepared(prep)
	if owned := ownedBytesOf(t, ticket); owned == 0 {
		prep.Close()
		t.Fatal("case=live-request-denied-its-copy")
	}
	ticket.Dispatched()
	prep.Close()
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	waitPacker(t, j)
	if _, err := j.Payload(context.Background(), meta.RequestID); err != nil {
		t.Fatalf("case=completed-denied-by-reservation code=%s", codeOf(t, err))
	}
	closeTestJournal(t, j)
}

// TestJournalDecompressFailureIsRecordLocal proves a body that cannot be
// expanded is treated as unavailable for that record only: the summaries,
// fragments and every other record stay intact.
func TestJournalDecompressFailureIsRecordLocal(t *testing.T) {
	now := time.Date(2026, 11, 26, 11, 0, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{
		Now:          testClock(now),
		DetailBytes:  4 << 20,
		MaxBodyBytes: 1 << 20,
		Bodies:       4,
		Snips:        16,
	})
	// A valid finished record, then a stored entry whose packed stream is
	// corrupted in place: the expansion must refuse it without panicking.
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	meta := testMeta()
	meta.RequestID = "req-decompress-good"
	ticket := j.Begin(meta, p.policy)
	prep := p.prepareMasked(t, meta, chatBody("synthetic-good "+sentinelWord))
	expected, _ := prep.BodyBounded(1 << 20)
	ticket.Prepared(prep)
	ticket.Dispatched()
	prep.Close()
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})

	corrupt := &detailEntry{
		recordID:   "req-decompress-corrupt",
		body:       []byte("\x00\x01not-a-flate-stream"),
		packed:     true,
		dispatched: true,
		snips:      []Snip{{HitID: "0", Text: "fragment"}},
	}
	j.mu.Lock()
	stored := j.details.put(corrupt)
	recordBytes := corrupt.bytes
	if stored {
		j.addRecentLocked(Record{ID: corrupt.recordID, Time: now})
	}
	j.mu.Unlock()
	if stored && recordBytes <= 0 {
		t.Fatal("case=fixture-corrupt-not-charged")
	}
	if _, err := j.Payload(context.Background(), "req-decompress-corrupt"); err == nil {
		t.Fatal("case=corrupt-body-expanded")
	} else if codeOf(t, err) != CodeNotFound {
		t.Fatalf("case=corrupt-body-error code=%s", codeOf(t, err))
	}
	brokenRecord, err := j.Get(context.Background(), "req-decompress-corrupt")
	if err != nil {
		t.Fatalf("case=corrupt-record-summary-missing code=%s", codeOf(t, err))
	}
	if brokenRecord.PayloadAvailable {
		t.Fatal("case=corrupt-body-still-advertised")
	}
	payload, err := j.Payload(context.Background(), "req-decompress-good")
	if err != nil || payload.Body != string(expected) {
		t.Fatalf("case=sibling-payload-affected code=%s", codeOf(t, err))
	}
	record, err := j.Get(context.Background(), "req-decompress-good")
	if err != nil || record.Counts.Masked == 0 || len(record.Values) == 0 {
		t.Fatalf("case=sibling-summary-affected code=%s", codeOf(t, err))
	}
	closeTestJournal(t, j)
}

// TestJournalDecompressionRespectsOriginalBound proves a packed stream that
// expands past the original per-record bound is refused rather than allocated:
// the decompression is bounded by the body cap the record was captured under.
func TestJournalDecompressionRespectsOriginalBound(t *testing.T) {
	const bodyCap = int64(64 << 10)
	store := newDetailStore(&options{snips: 8, bodies: 8, detailBytes: 4 << 20, maxBodyBytes: bodyCap, memoryRecords: 8})
	// A stream that legitimately expands to more than the cap.
	oversize := []byte(strings.Repeat("z", int(2*bodyCap)))
	packed := compressBody(oversize)
	if len(packed) == 0 {
		t.Fatal("case=fixture-compress-failed")
	}
	entry := &detailEntry{recordID: "req-expand-over", body: packed, packed: true, dispatched: true}
	if !store.put(entry) {
		t.Fatal("case=fixture-put-failed")
	}
	if _, ok := store.payload("req-expand-over"); ok {
		t.Fatal("case=over-bound-stream-expanded")
	}

	// The same shape inside the cap still expands exactly.
	fitting := []byte(strings.Repeat("y", int(bodyCap)))
	packedFitting := compressBody(fitting)
	entryFitting := &detailEntry{recordID: "req-expand-fit", body: packedFitting, packed: true, dispatched: true}
	if !store.put(entryFitting) {
		t.Fatal("case=fixture-fit-put-failed")
	}
	payload, ok := store.payload("req-expand-fit")
	if !ok || payload.Body != string(fitting) {
		t.Fatalf("case=fitting-stream-not-served ok=%t", ok)
	}
}

// TestJournalPackedStreamServedWithoutStoreLock proves the serving half of the
// payload path is a pure function over an immutable source view: it expands a
// completed body with no store or journal lock, so the journal can release its
// state lock before decompression.
func TestJournalPackedStreamServedWithoutStoreLock(t *testing.T) {
	body := []byte(hexBody(256 << 10))
	packed := compressBody(body)
	if len(packed) == 0 {
		t.Fatal("case=fixture-compress-failed")
	}
	payload, ok := assemblePayload(payloadView{
		body:    packed,
		snips:   []Snip{{HitID: "0", Text: "fragment"}},
		packed:  true,
		maxBody: int64(len(body)),
	})
	if !ok || payload.Body != string(body) {
		t.Fatalf("case=unlocked-expansion-differs ok=%t", ok)
	}
	if len(payload.Snips) != 1 {
		t.Fatalf("case=unlocked-expansion-snips snips=%d", len(payload.Snips))
	}
}

func TestJournalInFlightBudgetIsIndependentOfCompletedDetail(t *testing.T) {
	now := time.Date(2026, 11, 26, 9, 30, 0, 0, time.UTC)
	const budget = int64(64 << 10)
	j, _ := openTestJournal(t, Options{
		Now:          testClock(now),
		DetailBytes:  budget,
		MaxBodyBytes: 1 << 20,
		Bodies:       4,
		Snips:        16,
	})
	// Fill the completed store to its exact byte bound through the public store
	// path, then prove an open ticket can still reserve its own in-flight budget.
	j.mu.Lock()
	j.details.put(&detailEntry{
		recordID:   "req-completed-full",
		body:       make([]byte, budget-detailEntryOverhead),
		dispatched: true,
	})
	j.mu.Unlock()
	if _, _, _, bytes := j.detailSnapshot(); bytes != budget {
		t.Fatalf("case=fixture-completed-not-full bytes=%d budget=%d", bytes, budget)
	}
	const want = int64(4 << 10)
	granted := j.reserveInflight(want)
	if granted != want {
		t.Fatalf("case=inflight-blocked-by-completed granted=%d want=%d", granted, want)
	}
	j.settleInflight(granted, 0)
	if charged := inflightBytes(t, j); charged != 0 {
		t.Fatalf("case=fixture-inflight-leaked charged=%d", charged)
	}
	closeTestJournal(t, j)
}
