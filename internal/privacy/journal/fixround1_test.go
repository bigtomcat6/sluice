package journal

import (
	"context"
	"encoding/base64"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"sluice/internal/privacy"
)

// TestJournalInFlightDetailIsBounded proves the sensitive copies an open ticket
// owns are charged against the same aggregate budget as the stored details, and
// that the request-scoped copies are released when the ticket finishes, is
// cleared, or the journal closes.
func TestJournalInFlightDetailIsBounded(t *testing.T) {
	now := time.Date(2026, 10, 28, 9, 0, 0, 0, time.UTC)
	t.Run("an open ticket owns a charged, bounded copy and releases it", func(t *testing.T) {
		const detailBudget = 64 << 10
		j, _ := openTestJournal(t, Options{
			Now:           testClock(now),
			MaxBodyBytes:  1 << 20,
			DetailBytes:   detailBudget,
			InflightBytes: detailBudget,
		})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		meta.RequestID = "req-inflight"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(strings.Repeat("x", 4096)+" "+sentinelWord))
		ticket.Prepared(prep)
		owned := ownedBytesOf(t, ticket)
		if owned <= 0 {
			t.Fatal("case=inflight-not-charged")
		}
		if charged := inflightBytes(t, j); charged != owned {
			t.Fatalf("case=inflight-charge-mismatch charged=%d owned=%d", charged, owned)
		}
		if owned > detailBudget {
			t.Fatalf("case=inflight-over-budget owned=%d budget=%d", owned, detailBudget)
		}
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		waitPacker(t, j)
		if charged := inflightBytes(t, j); charged != 0 {
			t.Fatalf("case=inflight-not-released charged=%d", charged)
		}
		// The stored detail is charged instead, and only once: the ticket hands
		// its bounded copy to the store rather than duplicating it.
		_, _, _, storedBytes := j.detailSnapshot()
		if storedBytes <= 0 || storedBytes > detailBudget {
			t.Fatalf("case=stored-detail-budget bytes=%d", storedBytes)
		}
		closeTestJournal(t, j)
		if _, err := j.Payload(context.Background(), "req-inflight"); err == nil {
			t.Fatal("case=closed-detail-survived")
		}
	})

	t.Run("a ticket gets its own in-flight budget even when stored details fill theirs", func(t *testing.T) {
		// Completed detail and in-flight detail have independent budgets: a store
		// filled to its compressed byte bound must not shrink the transient copy
		// an open request may own.
		const detailBudget = 6 << 10
		const inflightBudget = 6 << 10
		j, _ := openTestJournal(t, Options{
			Now:           testClock(now),
			MaxBodyBytes:  4 << 10,
			DetailBytes:   detailBudget,
			InflightBytes: inflightBudget,
			Bodies:        4,
			Snips:         16,
		})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		meta.RequestID = "req-first"
		first := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(strings.Repeat("a", 3<<10)+" "+sentinelWord))
		first.Prepared(prep)
		first.Dispatched()
		prep.Close()
		first.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		waitPacker(t, j)
		_, _, _, storedBytes := j.detailSnapshot()
		if storedBytes == 0 {
			t.Fatal("case=fixture-first-detail-empty")
		}

		meta.RequestID = "req-second"
		second := j.Begin(meta, p.policy)
		prep2 := p.prepareMasked(t, meta, chatBody(strings.Repeat("b", 3<<10)+" "+sentinelWord))
		second.Prepared(prep2)
		if owned := ownedBytesOf(t, second); owned <= 0 {
			prep2.Close()
			t.Fatal("case=second-request-denied-transient-copy")
		}
		if charged := inflightBytes(t, j); charged > inflightBudget {
			prep2.Close()
			t.Fatalf("case=inflight-over-budget charged=%d budget=%d", charged, inflightBudget)
		}
		second.Dispatched()
		prep2.Close()
		second.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		waitPacker(t, j)
		_, _, _, afterBytes := j.detailSnapshot()
		if afterBytes > detailBudget {
			t.Fatalf("case=completed-detail-over-budget bytes=%d budget=%d", afterBytes, detailBudget)
		}
		// Totals survive even when a completed detail had to be evicted.
		record, err := j.Get(context.Background(), "req-second")
		if err != nil {
			t.Fatalf("case=second-record-missing code=%s", codeOf(t, err))
		}
		if record.Counts.Masked != 1 {
			t.Fatalf("case=second-record-total-lost value=%d", record.Counts.Masked)
		}
		closeTestJournal(t, j)
	})

	t.Run("disabled, no-hit and blocked requests keep zero copies", func(t *testing.T) {
		j, _ := openTestJournal(t, Options{Now: testClock(now), DetailBytes: 1 << 20, Bodies: 8, Snips: 32})
		cases := []struct {
			mutate func(*privacy.Settings)
			body   string
		}{
			{mutate: nil, body: chatBody(sentinelWord)},
			{mutate: func(s *privacy.Settings) { s.Words = []string{sentinelWord} }, body: chatBody("nothing to mask")},
			{mutate: func(s *privacy.Settings) {
				s.Actions = map[string]string{"API_KEY": "block"}
			}, body: chatBody(sentinelSecret)},
		}
		for i, tc := range cases {
			p := newPipeline(t, tc.mutate)
			meta := testMeta()
			meta.RequestID = "req-zero-" + itoa(i)
			ticket := j.Begin(meta, p.policy)
			prep, _ := p.prepare(t, meta, tc.body)
			before := inflightBytes(t, j)
			ticket.Prepared(prep)
			if charged := inflightBytes(t, j); charged != before {
				t.Fatalf("case=unnecessary-copy-charged case=%d charged=%d", i, charged)
			}
			if owned := ownedBytesOf(t, ticket); owned != 0 {
				t.Fatalf("case=unnecessary-ownership case=%d owned=%d", i, owned)
			}
			prep.Close()
			ticket.Finish(Outcome{FinishedAt: now})
		}
		_, _, bodies, _ := j.detailSnapshot()
		if bodies != 0 {
			t.Fatalf("case=inert-request-bodies bodies=%d", bodies)
		}
		closeTestJournal(t, j)
	})

	t.Run("an ineligible request allocates no body copy while a hit request does", func(t *testing.T) {
		// The proof is the real allocation, not the accounting ledger: a copy of
		// this body would move at least its own size through TotalAlloc.
		const bodyBytes = 4 << 20
		huge := chatBody(strings.Repeat("q", bodyBytes))
		measure := func(t *testing.T, mutate func(*privacy.Settings), body string) (uint64, *Ticket, *privacy.Prepared) {
			t.Helper()
			j, _ := openTestJournal(t, Options{Now: testClock(now), DetailBytes: 64 << 20, MaxBodyBytes: 4 << 20})
			p := newPipeline(t, mutate)
			meta := testMeta()
			meta.RequestID = "req-alloc"
			ticket := j.Begin(meta, p.policy)
			prep, _ := p.prepare(t, meta, body)
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			ticket.Prepared(prep)
			runtime.ReadMemStats(&after)
			return after.TotalAlloc - before.TotalAlloc, ticket, prep
		}
		// Disabled policy: Prepare succeeded with a 16 MiB body, and the journal
		// must not copy it at all.
		disabledAlloc, disabledTicket, disabledPrep := measure(t, nil, huge)
		if disabledAlloc > bodyBytes/4 {
			t.Fatalf("case=disabled-request-copied-body alloc=%d", disabledAlloc)
		}
		disabledPrep.Close()
		disabledTicket.Finish(Outcome{FinishedAt: now})
		// A real masked hit with a small body does own a copy, so the measurement
		// above is a meaningful negative rather than a broken probe.
		hitAlloc, hitTicket, hitPrep := measure(t,
			func(s *privacy.Settings) { s.Words = []string{sentinelWord} },
			chatBody(strings.Repeat("h", 1<<20)+" "+sentinelWord))
		if hitAlloc <= 256<<10 {
			t.Fatalf("case=hit-request-did-not-copy-body alloc=%d", hitAlloc)
		}
		hitTicket.Dispatched()
		hitPrep.Close()
		hitTicket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	})

	t.Run("an oversize body is refused before it is copied", func(t *testing.T) {
		const bodyCap = 2 << 10
		j, _ := openTestJournal(t, Options{Now: testClock(now), MaxBodyBytes: bodyCap, DetailBytes: 1 << 20})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		meta.RequestID = "req-oversize"
		ticket := j.Begin(meta, p.policy)
		// 4 MiB of body against a 2 KiB copy cap: the ticket never owns it.
		prep := p.prepareMasked(t, meta, chatBody(strings.Repeat("z", 4<<20)+" "+sentinelWord))
		ticket.Prepared(prep)
		if owned := ownedBytesOf(t, ticket); owned > int64(bodyCap)+4*detailHitOverhead {
			t.Fatalf("case=oversize-body-copied owned=%d cap=%d", owned, bodyCap)
		}
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		record, err := j.Get(context.Background(), "req-oversize")
		if err != nil {
			t.Fatalf("case=oversize-summary-missing code=%s", codeOf(t, err))
		}
		if record.Counts.Masked != 1 {
			t.Fatalf("case=oversize-summary-total value=%d", record.Counts.Masked)
		}
		if record.PayloadAvailable {
			t.Fatal("case=oversize-body-claimed")
		}
		closeTestJournal(t, j)
	})

	t.Run("finish and close release the in-flight charge", func(t *testing.T) {
		j, _ := openTestJournal(t, Options{Now: testClock(now), MaxBodyBytes: 1 << 20})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		meta.RequestID = "req-open-ticket"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
		ticket.Prepared(prep)
		if ownedBytesOf(t, ticket) == 0 {
			t.Fatal("case=fixture-ticket-empty")
		}
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		waitPacker(t, j)
		if charged := inflightBytes(t, j); charged != 0 {
			t.Fatalf("case=finish-path-inflight-leak charged=%d", charged)
		}
		// A ticket abandoned before Finish must not keep the charge after close.
		abandoned := j.Begin(meta, p.policy)
		abandoned.Prepared(prep)
		if ownedBytesOf(t, abandoned) != 0 {
			t.Fatal("case=fixture-second-copy")
		}
		closeTestJournal(t, j)
		if charged := inflightBytes(t, j); charged != 0 {
			t.Fatalf("case=close-path-inflight-leak charged=%d", charged)
		}
	})
}

func ownedBytesOf(t *testing.T, ticket *Ticket) int64 {
	t.Helper()
	ticket.mu.Lock()
	defer ticket.mu.Unlock()
	return ticket.ownedBytes
}

func inflightBytes(t *testing.T, j *Journal) int64 {
	t.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.inflightBytes
}

// waitPacker waits until the single packer has no pending readable body left.
// A completed body keeps its raw reservation until that transfer or removal.
func waitPacker(t *testing.T, j *Journal) {
	t.Helper()
	waitFor(t, "packer-drain", func() bool {
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.details.oldestPending() == nil
	})
}

// TestJournalDetailOrderMetadataIsBounded proves the FIFO index of the detail
// store does not grow with every finished record: dropped IDs are compacted, so a
// long blocked writer or a queue overflow cannot turn the index into an
// unbounded history of IDs for records that no longer own any detail.
func TestJournalDetailOrderMetadataIsBounded(t *testing.T) {
	now := time.Date(2026, 10, 28, 10, 0, 0, 0, time.UTC)
	t.Run("evicted detail keeps the index proportional to capacity", func(t *testing.T) {
		j, _ := openTestJournal(t, Options{
			Now:          testClock(now),
			Snips:        8,
			Bodies:       4,
			MaxBodyBytes: 1 << 20,
			DetailBytes:  1 << 20,
		})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		const finished = 600
		for i := 0; i < finished; i++ {
			meta := testMeta()
			meta.RequestID = "req-order-" + zeroPad(i)
			ticket := j.Begin(meta, p.policy)
			prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
			ticket.Prepared(prep)
			ticket.Dispatched()
			prep.Close()
			ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
			if i%40 == 0 {
				// A blocked writer or a full queue legitimately keeps summaries in
				// memory; drain between batches so the assertion is about the FIFO
				// metadata, not about an intentional overlay.
				waitFor(t, "order-batch-drain", func() bool {
					queued, inFlight, _, _ := j.drainState()
					return queued == 0 && inFlight == 0
				})
			}
		}
		waitFor(t, "order-index-drain", func() bool {
			queued, inFlight, recent, gaps := j.drainState()
			return queued == 0 && inFlight == 0 && recent == 0 && gaps == 0
		})
		j.mu.Lock()
		orderLen := len(j.details.order)
		entries := len(j.details.entries)
		maxEntries := j.details.maxEntries()
		j.mu.Unlock()
		if bound := maxEntries + entries + 2; orderLen > bound {
			t.Fatalf("case=detail-order-unbounded order=%d bound=%d entries=%d", orderLen, bound, entries)
		}
		if _, err := j.Payload(context.Background(), "req-order-"+zeroPad(finished-1)); err != nil {
			t.Fatalf("case=newest-detail-missing code=%s", codeOf(t, err))
		}
		closeTestJournal(t, j)
	})

	t.Run("a blocked writer with dropped records keeps the index bounded", func(t *testing.T) {
		// Queue overflow removes each finished record's detail immediately, so no
		// eviction ever pops the index. That is the case where an append-only
		// index grows with the whole blocked period.
		gate := &writeGate{}
		fs := defaultFileSystem()
		fs.write = gate.write
		j, err := Open(context.Background(), filepath.Join(t.TempDir(), "masking"), Options{
			Now:           testClock(now),
			QueueCapacity: 1,
			Snips:         4,
			Bodies:        2,
			MaxBodyBytes:  1 << 20,
			DetailBytes:   1 << 20,
			fs:            fs,
		})
		if err != nil || j == nil {
			t.Fatalf("case=open-failed code=%s", codeOf(t, err))
		}
		gate.arm()
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		// Block the writer, then finish far more records than any detail capacity.
		finishOne(t, j, p, now, "req-blocked-0")
		gate.awaitEntered(t)
		const extra = 200
		for i := 1; i <= extra; i++ {
			meta := testMeta()
			meta.RequestID = "req-blocked-" + zeroPad(i)
			ticket := j.Begin(meta, p.policy)
			prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
			ticket.Prepared(prep)
			ticket.Dispatched()
			prep.Close()
			ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		}
		j.mu.Lock()
		orderLen := len(j.details.order)
		entries := len(j.details.entries)
		maxEntries := j.details.maxEntries()
		j.mu.Unlock()
		bound := maxEntries + entries + 2
		if orderLen > bound {
			t.Fatalf("case=blocked-writer-order-unbounded order=%d bound=%d entries=%d",
				orderLen, bound, entries)
		}
		gate.unblock()
		closeTestJournal(t, j)
	})

	t.Run("a reused request ID keeps its newest position, not its oldest", func(t *testing.T) {
		store := newDetailStore(&options{snips: 4, bodies: 4, detailBytes: 1 << 20, memoryRecords: 8})
		entry := func(id string) *detailEntry {
			return &detailEntry{
				recordID:   id,
				body:       []byte("body"),
				snips:      []Snip{{HitID: "0", Text: "snip"}},
				dispatched: true,
			}
		}
		// A, B, then A again (a bounded retry reusing the request ID). The live
		// insertion order is B then A, so the next eviction must remove B. A
		// stale A position that resolved by ID would remove the newer A instead.
		for _, id := range []string{"req-alpha", "req-beta", "req-alpha"} {
			if !store.put(entry(id)) {
				t.Fatalf("case=fixture-put-failed id_len=%d", len(id))
			}
		}
		// Force exactly one eviction.
		if !store.evictOldest() {
			t.Fatal("case=fixture-eviction-failed")
		}
		if _, ok := store.payload("req-alpha"); !ok {
			t.Fatal("case=newest-reused-entry-evicted")
		}
		if _, ok := store.payload("req-beta"); ok {
			t.Fatal("case=oldest-live-entry-not-evicted")
		}
	})
}

// TestJournalAllowlistedAgentAndErrorCodes proves the summary keeps only a fixed
// recognized agent name and fixed recognized error codes. A lowercase value that
// looks harmless but is not recognized — including a synthetic secret — is
// replaced, and a real file walk confirms it never reaches the disk.
func TestJournalAllowlistedAgentAndErrorCodes(t *testing.T) {
	now := time.Date(2026, 10, 28, 11, 0, 0, 0, time.UTC)
	const lowercaseSecret = "synthetic-lowercase-secret-value"
	t.Run("recognized values are kept, arbitrary ones are not", func(t *testing.T) {
		j, dir := openTestJournal(t, Options{Now: testClock(now)})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		cases := []struct {
			agent string
			err   string
			wantA string
			wantE string
		}{
			{agent: "claude-code", err: "privacy_blocked", wantA: "claude-code", wantE: "privacy_blocked"},
			{agent: "codex", err: "upstream_rate_limited", wantA: "codex", wantE: "upstream_rate_limited"},
			{agent: "stream_failed", err: "stream_failed", wantA: agentUnknown, wantE: "stream_failed"},
			{agent: lowercaseSecret, err: lowercaseSecret, wantA: agentUnknown, wantE: errorUnknown},
			{agent: "claude_code", err: "privacy_invalid", wantA: agentUnknown, wantE: errorUnknown},
		}
		for i, tc := range cases {
			meta := testMeta()
			meta.RequestID = "req-allow-" + itoa(i)
			meta.Agent = tc.agent
			ticket := j.Begin(meta, p.policy)
			prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
			ticket.Prepared(prep)
			prep.Close()
			ticket.Finish(Outcome{FinishedAt: now, ErrorCode: tc.err})
		}
		closeTestJournal(t, j)

		page, err := j.List(context.Background(), Query{Limit: 10})
		if err != nil {
			t.Fatalf("case=list-failed code=%s", codeOf(t, err))
		}
		if len(page.Records) != len(cases) {
			t.Fatalf("case=record-count count=%d", len(page.Records))
		}
		byID := map[string]Record{}
		for _, record := range page.Records {
			byID[record.ID] = record
		}
		for i, tc := range cases {
			record, ok := byID["req-allow-"+itoa(i)]
			if !ok {
				t.Fatalf("case=record-missing index=%d", i)
			}
			if record.Agent != tc.wantA {
				t.Fatalf("case=agent-not-allowlisted index=%d got=%q want=%q", i, record.Agent, tc.wantA)
			}
			if record.ErrorCode != tc.wantE {
				t.Fatalf("case=error-code-not-allowlisted index=%d got=%q want=%q", i, record.ErrorCode, tc.wantE)
			}
		}
		// The real files carry neither the arbitrary lowercase value nor any
		// value that was not a fixed recognized ID.
		for name, raw := range fileWalk(t, dir) {
			if strings.Contains(string(raw), lowercaseSecret) {
				t.Fatalf("case=lowercase-secret-on-disk file_len=%d", len(name))
			}
		}
	})

	t.Run("the allowlists are exactly the owning packages' fixed sets", func(t *testing.T) {
		if safeAgent("") != agentUnknown || safeAgent("claude-code") != "claude-code" {
			t.Fatal("case=agent-classification-wrong")
		}
		// Every privacy service code the data path can report is recognized.
		for _, code := range []string{
			"privacy_invalid_request", "privacy_configuration_unavailable",
			"privacy_blocked", "privacy_payload_too_large", "privacy_timeout",
			"privacy_canceled", "privacy_invalid_assembly", "privacy_cleanup_pending",
			"privacy_revision_conflict", "privacy_repair_key_required",
			"privacy_repair_key_not_allowed", "privacy_invalid_key_purpose",
		} {
			if got := safeErrorCode(code); got != code {
				t.Fatalf("case=privacy-code-rejected length=%d", len(got))
			}
		}
		// Every gateway relay/validation code is recognized too.
		for _, code := range []string{
			"upstream_unavailable", "upstream_auth_failed", "upstream_rate_limited",
			"upstream_rejected", "upstream_timeout", "upstream_read_failed",
			"upstream_protocol_mismatch", "downstream_write_failed", "stream_failed",
			"stream_truncated", "sse_event_too_large", "nonstream_response_too_large",
			"invalid_request_id", "context_length_exceeded", "transform_failed",
			"unsupported_feature", "unsupported_content", "invalid_tool_history",
			"cancelled",
		} {
			if got := safeErrorCode(code); got != code {
				t.Fatalf("case=gateway-code-rejected length=%d", len(got))
			}
		}
		if safeErrorCode("privacy_not_a_code") != errorUnknown {
			t.Fatal("case=unknown-privacy-shaped-code-kept")
		}
		if safeErrorCode("AKIA"+"0000000000000000") != errorUnknown {
			t.Fatal("case=uppercase-secret-kept")
		}
	})
}

// TestJournalDottedRecordIDsPaginate covers the record-ID grammar allowing dots:
// a dotted ID must survive the cursor encoding, so a page walk never omits or
// repeats a record, including after a reopen.
func TestJournalDottedRecordIDsPaginate(t *testing.T) {
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	j, dir := openTestJournal(t, Options{Now: testClock(now)})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	ids := []string{
		"req.alpha.one", "req.alpha.two", "req.alpha.three",
		"req.beta.one", "req.beta.two", "req.beta.three",
		"req.gamma.one", "req.gamma.two",
	}
	for i, id := range ids {
		finishOne(t, j, p, now.Add(-time.Duration(len(ids)-i)*time.Second), id)
	}
	waitFor(t, "dotted-records-durable", func() bool {
		queued, inFlight, recent, gaps := j.drainState()
		return queued == 0 && inFlight == 0 && recent == 0 && gaps == 0
	})
	assertWalkOnce := func(t *testing.T, j *Journal) {
		t.Helper()
		seen := map[string]int{}
		cursor := ""
		for pages := 0; ; pages++ {
			if pages > 20 {
				t.Fatal("case=dotted-cursor-did-not-terminate")
			}
			page, err := j.List(context.Background(), Query{Limit: 3, Cursor: cursor})
			if err != nil {
				t.Fatalf("case=paged-list-failed code=%s", codeOf(t, err))
			}
			for _, record := range page.Records {
				seen[record.ID]++
			}
			if page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
		}
		if len(seen) != len(ids) {
			t.Fatalf("case=dotted-record-count count=%d", len(seen))
		}
		for _, id := range ids {
			if seen[id] != 1 {
				t.Fatalf("case=dotted-record-repeated count=%d", seen[id])
			}
		}
	}
	assertWalkOnce(t, j)
	closeTestJournal(t, j)
	reopened, err := Open(context.Background(), dir, Options{Now: testClock(now)})
	if err != nil || reopened == nil {
		t.Fatalf("case=reopen-failed code=%s", codeOf(t, err))
	}
	defer closeTestJournal(t, reopened)
	assertWalkOnce(t, reopened)

	// The cursor grammar stays strict: an invalid cursor is still refused rather
	// than treated as an empty position.
	rawCursor := func(payload string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(payload))
	}
	for _, raw := range []string{
		"not-a-cursor",
		rawCursor("v1.1.2"),
		rawCursor("v1.1.2.req..."),
		rawCursor("w1.1.2.id"),
		rawCursor("v1.$$.2.id"),
		rawCursor("v1.1.2." + strings.Repeat("a", maxRecordIDBytes+1)),
	} {
		if _, err := reopened.List(context.Background(), Query{Limit: 3, Cursor: raw}); err == nil {
			t.Fatalf("case=invalid-dotted-cursor-accepted len=%d", len(raw))
		}
	}
	// A cursor with a dotted structural form still works, so the strictness
	// above is about content, not about rejecting every cursor.
	valid := encodeCursor(now.Add(time.Hour), now, "req.alpha.two")
	if valid == "" {
		t.Fatal("case=dotted-cursor-not-encoded")
	}
	if _, err := reopened.List(context.Background(), Query{Limit: 3, Cursor: valid}); err != nil {
		t.Fatalf("case=valid-dotted-cursor-refused code=%s", codeOf(t, err))
	}
}

// TestJournalSummaryAndListAgreeOnGaps proves both query surfaces agree on a
// persisted gap: a durable drop in the requested window makes the summary *and*
// the list partial after a reopen, while a gap in a UTC day outside the window
// never poisons a clean window.
func TestJournalSummaryAndListAgreeOnGaps(t *testing.T) {
	now := time.Date(2026, 10, 28, 13, 0, 0, 0, time.UTC)
	previous := now.AddDate(0, 0, -1)
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })

	// A previous day with one record and one durable drop, closed cleanly.
	old, dir := openTestJournal(t, Options{Now: testClock(previous)})
	finishOne(t, old, p, previous, "req-gap-previous-day")
	old.mu.Lock()
	old.addPendingGapLocked(gapLine(previous, gapWriteFailed, 1))
	old.mu.Unlock()
	closeTestJournal(t, old)

	// Today: the previous day is outside a one-day window, so its gap is not
	// evidence about this window.
	today, err := Open(context.Background(), dir, Options{Now: testClock(now)})
	if err != nil || today == nil {
		t.Fatalf("case=reopen-failed code=%s", codeOf(t, err))
	}
	finishOne(t, today, p, now, "req-gap-window")
	waitFor(t, "clean-window-durable", func() bool {
		queued, inFlight, recent, gaps := today.drainState()
		return queued == 0 && inFlight == 0 && recent == 0 && gaps == 0
	})
	cleanSummary, err := today.Summary(context.Background(), 1)
	if err != nil {
		t.Fatalf("case=clean-summary-failed code=%s", codeOf(t, err))
	}
	cleanPage, err := today.List(context.Background(), Query{Days: 1, Limit: 10})
	if err != nil {
		t.Fatalf("case=clean-list-failed code=%s", codeOf(t, err))
	}
	if cleanSummary.Coverage != CoverageComplete || cleanSummary.Dropped != 0 {
		t.Fatalf("case=out-of-window-gap-poisoned coverage=%s dropped=%d",
			cleanSummary.Coverage, cleanSummary.Dropped)
	}
	if cleanPage.Coverage != CoverageComplete {
		t.Fatalf("case=out-of-window-list-poisoned coverage=%s", cleanPage.Coverage)
	}
	if len(cleanPage.Records) != 1 || cleanPage.Records[0].ID != "req-gap-window" {
		t.Fatalf("case=window-record-count count=%d", len(cleanPage.Records))
	}

	// A durable loss inside this window, flushed by the writer, is reported by
	// both surfaces.
	today.mu.Lock()
	today.addPendingGapLocked(gapLine(now, gapDropped, 1))
	today.mu.Unlock()
	finishOne(t, today, p, now.Add(time.Minute), "req-gap-window-2")
	waitFor(t, "in-window-gap-durable", func() bool {
		queued, inFlight, recent, gaps := today.drainState()
		return queued == 0 && inFlight == 0 && recent == 0 && gaps == 0
	})
	summary, err := today.Summary(context.Background(), 1)
	if err != nil {
		t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
	}
	page, err := today.List(context.Background(), Query{Days: 1, Limit: 10})
	if err != nil {
		t.Fatalf("case=list-failed code=%s", codeOf(t, err))
	}
	if summary.Coverage != CoveragePartial || summary.Dropped == 0 {
		t.Fatalf("case=summary-gap-missing coverage=%s dropped=%d", summary.Coverage, summary.Dropped)
	}
	if page.Coverage != CoveragePartial {
		t.Fatalf("case=list-gap-not-partial coverage=%s", page.Coverage)
	}
	closeTestJournal(t, today)

	// Reopen: the in-window gap is durable, so a *fresh* process (no in-memory
	// partial flag) still reports both surfaces partial.
	reopened, err := Open(context.Background(), dir, Options{Now: testClock(now.Add(2 * time.Minute))})
	if err != nil || reopened == nil {
		t.Fatalf("case=second-reopen-failed code=%s", codeOf(t, err))
	}
	defer closeTestJournal(t, reopened)
	againSummary, err := reopened.Summary(context.Background(), 1)
	if err != nil {
		t.Fatalf("case=reopen-summary-failed code=%s", codeOf(t, err))
	}
	againPage, err := reopened.List(context.Background(), Query{Days: 1, Limit: 10})
	if err != nil {
		t.Fatalf("case=reopen-list-failed code=%s", codeOf(t, err))
	}
	if againSummary.Coverage != CoveragePartial || againSummary.Dropped == 0 {
		t.Fatalf("case=reopen-summary-gap-erased coverage=%s dropped=%d",
			againSummary.Coverage, againSummary.Dropped)
	}
	if againPage.Coverage != CoveragePartial {
		t.Fatalf("case=reopen-list-gap-erased coverage=%s", againPage.Coverage)
	}
}
