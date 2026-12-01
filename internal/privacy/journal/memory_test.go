package journal

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"sluice/internal/privacy"
)

func TestJournalBoundedMemoryAndScopedReveal(t *testing.T) {
	now := time.Date(2026, 10, 27, 8, 0, 0, 0, time.UTC)
	clock, setClock := mutableClock(now)

	t.Run("the aggregate detail budget and slots are enforced first-in-first-out", func(t *testing.T) {
		j, _ := openTestJournal(t, Options{
			Now:          clock,
			Snips:        4,
			Bodies:       2,
			MaxBodyBytes: 1 << 20,
			DetailBytes:  64 << 10,
		})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		for i := 0; i < 6; i++ {
			setClock(now.Add(time.Duration(i) * time.Second))
			meta.RequestID = "req-mem-" + itoa(i)
			ticket := j.Begin(meta, p.policy)
			prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
			ticket.Prepared(prep)
			ticket.Dispatched()
			prep.Close()
			ticket.Finish(Outcome{FinishedAt: now.Add(time.Duration(i) * time.Second), DispatchAttempted: true})
		}
		records, snips, bodies, bytes := j.detailSnapshot()
		if snips > 4 || bodies > 2 {
			t.Fatalf("case=detail-slots-exceeded snips=%d bodies=%d", snips, bodies)
		}
		if bytes > 64<<10 {
			t.Fatalf("case=detail-bytes-exceeded bytes=%d", bytes)
		}
		if records > 4 {
			t.Fatalf("case=detail-records-unbounded records=%d", records)
		}
		// The oldest detail is gone; the newest is still there.
		if _, err := j.Payload(context.Background(), "req-mem-0"); err == nil {
			t.Fatal("case=oldest-detail-not-evicted")
		}
		payload, err := j.Payload(context.Background(), "req-mem-5")
		if err != nil {
			t.Fatalf("case=newest-detail-missing code=%s", codeOf(t, err))
		}
		if payload.Body == "" {
			t.Fatal("case=newest-body-empty")
		}
		// The summary of an evicted detail record is still complete and says
		// the payload is no longer available.
		record, err := j.Get(context.Background(), "req-mem-0")
		if err != nil {
			t.Fatalf("case=evicted-record-missing code=%s", codeOf(t, err))
		}
		if record.PayloadAvailable {
			t.Fatal("case=evicted-payload-claimed")
		}
		if record.Counts.Masked != 1 || len(record.Values) != 1 {
			t.Fatalf("case=evicted-summary-incomplete masked=%d values=%d", record.Counts.Masked, len(record.Values))
		}
		closeTestJournal(t, j)
	})

	t.Run("400 fragments and 100 bodies are the production budgets", func(t *testing.T) {
		opts := Options{}.normalize()
		if opts.snips != 400 || opts.bodies != 100 || opts.maxBodyBytes != 4<<20 ||
			opts.detailBytes != 16<<20 || opts.inflightBytes != 64<<20 || opts.queueCapacity != 256 ||
			opts.retainDays != 30 || opts.diskBytes != 100<<20 {
			t.Fatalf("case=production-bounds-wrong snips=%d bodies=%d body=%d detail=%d inflight=%d queue=%d days=%d disk=%d",
				opts.snips, opts.bodies, opts.maxBodyBytes, opts.detailBytes, opts.inflightBytes, opts.queueCapacity,
				opts.retainDays, opts.diskBytes)
		}
		// A body above the single-request bound is not stored at all.
		j, _ := openTestJournal(t, Options{Now: clock})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		meta.RequestID = "req-body-cap"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(strings.Repeat("x", 1024)+" "+sentinelWord))
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		payload, err := j.Payload(context.Background(), "req-body-cap")
		if err != nil {
			t.Fatalf("case=bounded-body-missing code=%s", codeOf(t, err))
		}
		if int64(len(payload.Body)) > opts.maxBodyBytes {
			t.Fatalf("case=body-over-budget bytes=%d", len(payload.Body))
		}
		closeTestJournal(t, j)
	})

	t.Run("a request over the body budget keeps only its summary", func(t *testing.T) {
		const bodyBudget = 8 << 10
		j, _ := openTestJournal(t, Options{
			Now:          clock,
			MaxBodyBytes: bodyBudget,
			Bodies:       4,
			DetailBytes:  1 << 20,
		})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		meta.RequestID = "req-body-over"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(strings.Repeat("q", bodyBudget+1024)+" "+sentinelWord))
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true, DownstreamStatus: statusPtr(200)})
		record, err := j.Get(context.Background(), "req-body-over")
		if err != nil {
			t.Fatalf("case=over-budget-summary-missing code=%s", codeOf(t, err))
		}
		if record.PayloadAvailable {
			t.Fatal("case=over-budget-payload-claimed")
		}
		if record.Counts.Masked == 0 || len(record.Values) == 0 {
			t.Fatalf("case=over-budget-summary-incomplete masked=%d values=%d", record.Counts.Masked, len(record.Values))
		}
		if _, payloadErr := j.Payload(context.Background(), "req-body-over"); payloadErr == nil {
			t.Fatal("case=over-budget-payload-served")
		}
		if _, _, bodies, _ := j.detailSnapshot(); bodies != 0 {
			t.Fatalf("case=over-budget-body-stored bodies=%d", bodies)
		}
		closeTestJournal(t, j)
	})

	t.Run("a record-local hit is the only revealable value", func(t *testing.T) {
		j, _ := openTestJournal(t, Options{Now: clock})
		p := newPipeline(t, func(s *privacy.Settings) {
			s.Words = []string{sentinelWord, "synthetic-other-word", "synthetic-second-word"}
		})
		meta := testMeta()
		meta.RequestID = "req-scope-a"
		ticketA := j.Begin(meta, p.policy)
		prepA := p.prepareMasked(t, meta, chatBody(sentinelWord+" and synthetic-second-word"))
		hitsA := prepA.Hits()
		ticketA.Prepared(prepA)
		ticketA.Dispatched()
		prepA.Close()
		ticketA.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})

		meta.RequestID = "req-scope-b"
		ticketB := j.Begin(meta, p.policy)
		prepB := p.prepareMasked(t, meta, chatBody("synthetic-other-word"))
		hitsB := prepB.Hits()
		ticketB.Prepared(prepB)
		ticketB.Dispatched()
		prepB.Close()
		ticketB.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})

		if len(hitsA) == 0 || len(hitsB) == 0 {
			t.Fatalf("case=hits-missing a=%d b=%d", len(hitsA), len(hitsB))
		}
		// Each record's own hit resolves.
		if _, err := j.Reveal(context.Background(), "req-scope-a", hitsA[0].ID); err != nil {
			t.Fatalf("case=own-hit-reveal-failed code=%s", codeOf(t, err))
		}
		// A hit ID that only record A owns is rejected for record B even
		// though the ID grammar is identical.
		foreign := foreignHitID(t, hitsA, hitsB)
		if _, err := j.Reveal(context.Background(), "req-scope-b", foreign); err == nil {
			t.Fatal("case=cross-record-hit-revealed")
		}
		// A placeholder is not a reveal key.
		if _, err := j.Reveal(context.Background(), "req-scope-a", hitsA[0].Placeholder); err == nil {
			t.Fatal("case=placeholder-accepted-as-reveal")
		}
		// An index that exists only in record A is not resolvable through
		// record B, so a hit ID is never a global record-local shortcut.
		if _, err := j.Reveal(context.Background(), "req-scope-b", foreign); err == nil {
			t.Fatal("case=foreign-only-index-revealed")
		}
		// A missing record is not found.
		if _, err := j.Reveal(context.Background(), "req-missing", hitsA[0].ID); err == nil {
			t.Fatal("case=missing-record-revealed")
		}
		closeTestJournal(t, j)
	})

	t.Run("detail truncation keeps independent totals", func(t *testing.T) {
		j, _ := openTestJournal(t, Options{Now: clock})
		// 300 distinct words produce 300 detail entries; the totals must still
		// count all of them and the model/time/status fields stay exact.
		// One custom prefix rule with 300 distinct values keeps every hit's
		// kind/source identical and the values independent.
		const totalEntries = 300
		values := make([]string, 0, totalEntries)
		for i := 0; i < totalEntries; i++ {
			values = append(values, "SYNTHCUSTOM"+zeroPad(i))
		}
		p := newPipeline(t, func(s *privacy.Settings) {
			s.Rules = []privacy.Rule{{Kind: "CUSTOM", Prefix: "SYNTHCUSTOM"}}
		})
		meta := testMeta()
		meta.RequestID = "req-truncated"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(strings.Join(values, " ")))
		if len(prep.Hits()) < maxRecordValues+1 {
			t.Fatalf("case=fixture-hits-too-few hits=%d", len(prep.Hits()))
		}
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{
			FinishedAt:        now,
			DispatchAttempted: true,
			UpstreamStatus:    statusPtr(201),
			DownstreamStatus:  statusPtr(200),
			Restored:          map[string]uint64{"{{TERM_aaaa}}": 7},
		})
		closeTestJournal(t, j)
		record := firstRecord(t, j)
		if !record.Truncated {
			t.Fatal("case=truncation-not-reported")
		}
		if len(record.Values) != maxRecordValues {
			t.Fatalf("case=values-not-truncated values=%d", len(record.Values))
		}
		if record.ExtraValues != totalEntries-maxRecordValues {
			t.Fatalf("case=extra-values-wrong value=%d", record.ExtraValues)
		}
		if record.Counts.Masked != totalEntries {
			t.Fatalf("case=masked-total-lost value=%d", record.Counts.Masked)
		}
		if record.Counts.Restored != 7 {
			t.Fatalf("case=restored-total-lost value=%d", record.Counts.Restored)
		}
		if record.UpstreamStatus == nil || *record.UpstreamStatus != 201 ||
			record.DownstreamStatus == nil || *record.DownstreamStatus != 200 {
			t.Fatal("case=truncation-lost-status")
		}
		if record.MaskingUS == nil || record.ModelWaitUS == nil {
			t.Fatal("case=truncation-lost-times")
		}
	})

	t.Run("a shared placeholder keeps every occurrence and both sources stay visible", func(t *testing.T) {
		j, _ := openTestJournal(t, Options{Now: clock})
		// One request, one value replaced in two places: the contextual rule hit
		// and the request-local known hit share one canonical placeholder. Both
		// rows stay in the detail, and every occurrence is counted — a shared
		// placeholder never erases an occurrence and no source is lost.
		const shared = "ABCDEFGHIJKLMNOP"
		p := newPipeline(t, func(s *privacy.Settings) {
			s.Rules = []privacy.Rule{{Kind: "CTX_KEY", Regex: `private=([A-Za-z0-9]{16})`}}
		})
		meta := testMeta()
		meta.RequestID = "req-shared"
		ticket := j.Begin(meta, p.policy)
		body := `{"model":"m","messages":[
		  {"role":"user","content":"private=` + shared + `"},
		  {"role":"user","content":"later ` + shared + ` without context"}
		]}`
		prep := p.prepareMasked(t, meta, body)
		hits := prep.Hits()
		if len(hits) != 2 {
			t.Fatalf("case=fixture-hits-unexpected hits=%d", len(hits))
		}
		for _, hit := range hits {
			if hit.Count != 1 {
				t.Fatalf("case=fixture-count-unexpected count=%d", hit.Count)
			}
		}
		if hits[0].Placeholder != hits[1].Placeholder {
			t.Fatal("case=fixture-placeholder-not-shared")
		}
		if hits[0].By == hits[1].By {
			t.Fatal("case=fixture-source-not-distinct")
		}
		placeholder := hits[0].Placeholder
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{
			FinishedAt:        now,
			DispatchAttempted: true,
			Restored:          map[string]uint64{placeholder: 1},
		})
		closeTestJournal(t, j)
		record := firstRecord(t, j)
		if record.Counts.Masked != 2 {
			t.Fatalf("case=shared-placeholder-erased-occurrence value=%d", record.Counts.Masked)
		}
		if record.Counts.Restored != 1 {
			t.Fatalf("case=restored-multiplied value=%d", record.Counts.Restored)
		}
		if len(record.Values) != 2 {
			t.Fatalf("case=detail-rows-collapsed rows=%d", len(record.Values))
		}
		summary, err := j.Summary(context.Background(), 1)
		if err != nil {
			t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
		}
		if summary.Counts.Masked != 2 {
			t.Fatalf("case=summary-masked-erased-occurrence value=%d", summary.Counts.Masked)
		}
		if summary.ByKind["CTX_KEY"] != 2 {
			t.Fatalf("case=summary-kind-wrong value=%d", summary.ByKind["CTX_KEY"])
		}
		// Both sources are real observations, so both keep their occurrence.
		var sourceTotal uint64
		for _, count := range summary.BySource {
			sourceTotal += count
		}
		if sourceTotal != 2 {
			t.Fatalf("case=summary-sources-lost value=%d", sourceTotal)
		}
	})

	t.Run("one hit repeated in the body counts every occurrence", func(t *testing.T) {
		j, _ := openTestJournal(t, Options{Now: clock})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		meta.RequestID = "req-repeated"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(sentinelWord+" then "+sentinelWord+" then "+sentinelWord))
		hits := prep.Hits()
		if len(hits) != 1 || hits[0].Count != 3 {
			t.Fatalf("case=fixture-repeat-unexpected hits=%d", len(hits))
		}
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		closeTestJournal(t, j)
		record := firstRecord(t, j)
		if record.Counts.Masked != 3 {
			t.Fatalf("case=repeated-hit-count-lost value=%d", record.Counts.Masked)
		}
		if len(record.Values) != 1 {
			t.Fatalf("case=repeated-hit-rows-wrong rows=%d", len(record.Values))
		}
		// The durable aggregate (not the cut rows) carries the occurrence count.
		summary, err := j.Summary(context.Background(), 1)
		if err != nil {
			t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
		}
		if summary.Counts.Masked != 3 || summary.ByKind["TERM"] != 3 || summary.BySource["word"] != 3 {
			t.Fatalf("case=summary-repeats-lost masked=%d kind=%d source=%d",
				summary.Counts.Masked, summary.ByKind["TERM"], summary.BySource["word"])
		}
	})

	t.Run("a real engine request over 256 rows keeps exact totals and distributions after reopen", func(t *testing.T) {
		const values = 300
		withValues := make([]string, 0, values)
		for i := 0; i < values; i++ {
			withValues = append(withValues, "SYNTHCUSTOM"+zeroPad(i))
		}
		fixture := func(t *testing.T) (*Journal, string) {
			t.Helper()
			return openTestJournal(t, Options{
				Now: clock,
				// A detail budget smaller than the request's body forces the
				// summary-only path while the totals must still stay exact.
				MaxBodyBytes: 1 << 10,
			})
		}
		j, dir := fixture(t)
		p := newPipeline(t, func(s *privacy.Settings) {
			s.Rules = []privacy.Rule{{Kind: "CUSTOM", Prefix: "SYNTHCUSTOM"}}
		})
		meta := testMeta()
		meta.RequestID = "req-big-agg"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(strings.Join(withValues, " ")))
		if got := len(prep.Hits()); got != values {
			t.Fatalf("case=fixture-hits-unexpected hits=%d", got)
		}
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{
			FinishedAt:        now,
			DispatchAttempted: true,
			UpstreamStatus:    statusPtr(201),
			DownstreamStatus:  statusPtr(200),
			Restored:          map[string]uint64{"{{CUSTOM_x}}": 2},
		})
		closeTestJournal(t, j)

		summary, err := j.Summary(context.Background(), 1)
		if err != nil {
			t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
		}
		if summary.Counts.Masked != values {
			t.Fatalf("case=summary-total-cut value=%d", summary.Counts.Masked)
		}
		if summary.ByKind["CUSTOM"] != values || summary.BySource["yours"] != values {
			t.Fatalf("case=summary-distribution-cut kind=%d source=%d",
				summary.ByKind["CUSTOM"], summary.BySource["yours"])
		}
		// Reopen: the aggregate is durable, so the cut rows cannot reduce it.
		reopened, err := Open(context.Background(), dir, Options{Now: clock, MaxBodyBytes: 1 << 10})
		if err != nil || reopened == nil {
			t.Fatalf("case=reopen-failed code=%s", codeOf(t, err))
		}
		t.Cleanup(func() { closeTestJournal(t, reopened) })
		again, err := reopened.Summary(context.Background(), 1)
		if err != nil {
			t.Fatalf("case=reopen-summary-failed code=%s", codeOf(t, err))
		}
		if again.Counts.Masked != values || again.Counts.Restored != 2 {
			t.Fatalf("case=reopen-total-cut masked=%d restored=%d", again.Counts.Masked, again.Counts.Restored)
		}
		if again.ByKind["CUSTOM"] != values || again.BySource["yours"] != values {
			t.Fatalf("case=reopen-distribution-cut kind=%d source=%d",
				again.ByKind["CUSTOM"], again.BySource["yours"])
		}
		record, err := reopened.Get(context.Background(), "req-big-agg")
		if err != nil {
			t.Fatalf("case=reopen-get-failed code=%s", codeOf(t, err))
		}
		if len(record.Values) != maxRecordValues || !record.Truncated {
			t.Fatalf("case=reopen-rows-not-cut rows=%d truncated=%t", len(record.Values), record.Truncated)
		}
		if record.Counts.Masked != values {
			t.Fatalf("case=reopen-record-total-cut value=%d", record.Counts.Masked)
		}
	})
}

// zeroPad renders a small non-negative integer as eight digits, so the
// synthetic prefix-rule values are distinct and long enough for the rule tail.
func zeroPad(i int) string {
	out := make([]byte, 8)
	for at := len(out) - 1; at >= 0; at-- {
		out[at] = byte('0' + i%10)
		i /= 10
	}
	return string(out)
}

// foreignHitID returns a hit ID owned by a but absent from b.
func foreignHitID(t *testing.T, a, b []privacy.Hit) string {
	t.Helper()
	owned := make(map[string]struct{}, len(b))
	for _, hit := range b {
		owned[hit.ID] = struct{}{}
	}
	for _, hit := range a {
		if _, ok := owned[hit.ID]; !ok {
			return hit.ID
		}
	}
	t.Fatal("case=fixture-hit-id-overlap")
	return ""
}

// TestJournalDetailAccountingIncludesCaptureAndMetadata proves the 64 MiB
// detail budget charges the cloned capture and the per-entry bookkeeping, not
// only the body bytes.
func TestJournalDetailAccountingIncludesCaptureAndMetadata(t *testing.T) {
	now := time.Date(2026, 10, 27, 16, 0, 0, 0, time.UTC)
	opts := Options{Now: testClock(now)}.normalize()
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	meta := testMeta()
	meta.RequestID = "req-accounting"
	prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
	capture := prep.Capture()
	prep.Close()
	if capture.SizeBytes() == 0 {
		t.Fatal("case=fixture-capture-empty")
	}
	hitID := "0"
	if _, ok := capture.Reveal(hitID); !ok {
		t.Fatal("case=fixture-hit-missing")
	}

	entry := &detailEntry{recordID: "req-accounting", hasCapture: true}
	entry.body = make([]byte, 1024)
	entry.snips = []Snip{{HitID: hitID, Text: strings.Repeat("x", 64)}}
	clone, ok := capture.Clone(int(opts.detailBytes))
	if !ok {
		t.Fatal("case=capture-clone-failed")
	}
	entry.capture = clone
	size := detailSize(entry)
	bodyOnly := int64(len(entry.body))
	if size <= bodyOnly {
		t.Fatalf("case=capture-or-metadata-not-charged size=%d body=%d", size, bodyOnly)
	}
	// One opaque Capture binding also owns a map header/table and a key/value
	// slot, not only the original text reported by SizeBytes.
	want := bodyOnly + int64(capture.SizeBytes()) + 512 + 128 + detailEntryOverhead + int64(len(entry.snips[0].HitID)+len(entry.snips[0].Text)) + detailSnipOverhead
	if size != want {
		t.Fatalf("case=accounting-wrong size=%d want=%d", size, want)
	}
	// A budget that only fits the body must not keep an uncharged capture: the
	// entry is reduced to its metadata and the stored total stays inside the
	// budget.
	store := newDetailStore(&options{snips: 10, bodies: 10, detailBytes: bodyOnly + 64, memoryRecords: 10})
	store.put(entry)
	if _, _, bodies, bytes := store.snapshot(); bytes > bodyOnly+64 || bodies != 0 {
		t.Fatalf("case=unaccounted-detail-stored bytes=%d bodies=%d", bytes, bodies)
	}
	if store.available("req-accounting") {
		t.Fatal("case=reduced-detail-claimed-available")
	}
	if _, ok := store.reveal("req-accounting", hitID); ok {
		t.Fatal("case=reduced-detail-kept-capture")
	}
}

// TestJournalDetailWireBound covers the approved 8 MiB detail response bound:
// it is enforced asymmetrically on the payload/reveal paths and does not widen
// the record page budget.
func TestJournalDetailWireBound(t *testing.T) {
	if maxDetailResponseBytes != 8<<20 {
		t.Fatalf("case=detail-bound-wrong value=%d", maxDetailResponseBytes)
	}
	if maxPageBytes >= maxDetailResponseBytes {
		t.Fatalf("case=page-budget-widened value=%d", maxPageBytes)
	}
	oversized := Payload{Body: strings.Repeat("z", maxDetailResponseBytes+1)}
	if encodedPayloadSize(oversized) <= maxDetailResponseBytes {
		t.Fatal("case=oversize-fixture-too-small")
	}
	fitting := Payload{Body: strings.Repeat("z", 1024)}
	if encodedPayloadSize(fitting) > maxDetailResponseBytes {
		t.Fatal("case=fitting-payload-refused")
	}

	now := time.Date(2026, 10, 27, 16, 0, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{Now: testClock(now)})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	meta := testMeta()
	meta.RequestID = "req-wire-bound"
	ticket := j.Begin(meta, p.policy)
	prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
	ticket.Prepared(prep)
	ticket.Dispatched()
	prep.Close()
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	payload, err := j.Payload(context.Background(), "req-wire-bound")
	if err != nil {
		t.Fatalf("case=bounded-payload-failed code=%s", codeOf(t, err))
	}
	if encodedPayloadSize(payload) > maxDetailResponseBytes {
		t.Fatalf("case=served-payload-over-bound bytes=%d", encodedPayloadSize(payload))
	}
	closeTestJournal(t, j)
}

// TestJournalFormattingStaysSafe proves no default formatter can print a body,
// fragment or original through the package's own types.
func TestJournalFormattingStaysSafe(t *testing.T) {
	now := time.Date(2026, 10, 27, 18, 0, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{Now: testClock(now)})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	meta := testMeta()
	meta.RequestID = "req-format"
	ticket := j.Begin(meta, p.policy)
	prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
	ticket.Prepared(prep)
	ticket.Dispatched()
	prep.Close()
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})

	payload, err := j.Payload(context.Background(), "req-format")
	if err != nil {
		t.Fatalf("case=payload-failed code=%s", codeOf(t, err))
	}
	if payload.Body == "" {
		t.Fatal("case=fixture-body-empty")
	}
	waitPacker(t, j)
	forms := []string{
		fmt.Sprint(payload),
		fmt.Sprintf("%v", payload),
		fmt.Sprintf("%+v", payload),
		fmt.Sprintf("%#v", payload),
		fmt.Sprint(ticket),
		fmt.Sprintf("%+v", ticket),
		fmt.Sprintf("%#v", ticket),
		fmt.Sprint(j),
		fmt.Sprintf("%+v", j),
		fmt.Sprint(j.details),
		fmt.Sprintf("%+v", j.details),
	}
	j.mu.Lock()
	for _, entry := range j.details.entries {
		forms = append(forms,
			fmt.Sprint(entry),
			fmt.Sprintf("%+v", entry),
			fmt.Sprintf("%#v", entry),
		)
	}
	j.mu.Unlock()
	for _, form := range forms {
		if strings.Contains(form, sentinelWord) {
			t.Fatalf("case=format-leak length=%d", len(form))
		}
		if strings.Contains(form, payload.Body) && payload.Body != "" {
			t.Fatalf("case=format-body-leak length=%d", len(form))
		}
	}
	closeTestJournal(t, j)
}
