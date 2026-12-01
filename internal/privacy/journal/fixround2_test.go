package journal

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/privacy"
)

// retainedPayloadBytes reports the sensitive bytes one stored entry actually
// keeps: the body, the masked fragments and the originals. It is deliberately
// not the store's ledger figure.
func retainedPayloadBytes(entry *detailEntry) int64 {
	if entry == nil {
		return 0
	}
	total := int64(len(entry.body))
	for _, snip := range entry.snips {
		total += int64(len(snip.HitID) + len(snip.Text))
	}
	if entry.hasCapture {
		total += int64(entry.capture.SizeBytes())
	}
	return total
}

// Inspect the entire index allocation, including consumed backing-array slots.
// Unlike the charge ledger, these are actual pointers the GC would follow.
func (s *detailStore) orderPinnedBytes() int64 {
	var pinned int64
	for _, ref := range s.order[:cap(s.order)] {
		if ref.entry != nil && s.entries[ref.id] != ref.entry {
			pinned += retainedPayloadBytes(ref.entry)
		}
	}
	return pinned
}

// storedPayload reports the real retained payload of every live entry together
// with the ledger the store charges for it.
func storedPayload(t *testing.T, j *Journal) (actual, ledger int64) {
	t.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, entry := range j.details.entries {
		actual += retainedPayloadBytes(entry)
	}
	_, _, _, ledger = j.details.snapshot()
	return actual, ledger
}

// multiWordPipeline is one real engine request that replaces several distinct
// words, so the bounded fragments are a real, non-trivial part of the detail.
// It returns the joined value; callers wrap it in their own request body.
func multiWordPipeline(t *testing.T) (*pipeline, string) {
	t.Helper()
	words := []string{
		"synthetic-word-alpha", "synthetic-word-bravo", "synthetic-word-charlie",
		"synthetic-word-delta", "synthetic-word-echo", "synthetic-word-foxtrot",
		"synthetic-word-golf", "synthetic-word-hotel",
	}
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = words })
	return p, strings.Join(words, " ")
}

// TestJournalDetailBudgetAtomicTransfer covers the shared detail budget as one
// bound over stored bytes and every open ticket's owned copies (body, capture,
// fragments and their bookkeeping): ownership moves to the store atomically, a
// grant of nothing owns nothing, and fragments are charged to their owner.
func TestJournalDetailBudgetAtomicTransfer(t *testing.T) {
	now := time.Date(2026, 10, 28, 14, 0, 0, 0, time.UTC)
	t.Run("reservations survive transfer and close while actual owners remain", func(t *testing.T) {
		const budget = int64(12 << 10)
		j, _ := openTestJournal(t, Options{
			Now:           testClock(now),
			DetailBytes:   1 << 20,
			InflightBytes: budget,
			MaxBodyBytes:  4 << 10,
		})
		p, text := multiWordPipeline(t)
		meta := testMeta()
		meta.RequestID = "req-owner"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(text))
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()
		entry := ticketEntry(t, ticket)
		if entry == nil || len(entry.snips) == 0 || !entry.hasCapture {
			t.Fatal("case=fixture-missing-owned-detail")
		}
		// Check actual slice capacities and Capture map metadata, independently of
		// detailSize/the ownership ledger. Spare backing slots are still owned.
		minimum := int64(detailEntryOverhead+cap(entry.body)+cap(entry.snips)*detailSnipOverhead) + int64(entry.capture.SizeBytes())
		for _, snip := range entry.snips {
			minimum += int64(len(snip.HitID) + len(snip.Text))
		}
		minimum += int64(512 + len(prepHitsForCapture(t, entry))*128)
		if owned := ownedBytesOf(t, ticket); owned < minimum {
			t.Errorf("case=owned-metadata-not-charged owned=%d minimum=%d", owned, minimum)
		}
		// The completed store keeps this exact entry under its own budget. The
		// in-flight bound is independent: filling it afterwards must not evict
		// the stored record, and it must still refuse further reservations.
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		waitPacker(t, j)
		j.mu.Lock()
		stored := j.details.entries[meta.RequestID]
		storedBytes := j.details.bytes
		j.inflightBytes = budget
		j.mu.Unlock()
		if stored != entry || storedBytes > j.details.maxBytes || j.reserveInflight(1) != 0 {
			t.Fatalf("case=transfer-not-exclusive stored=%d budget=%d", storedBytes, j.details.maxBytes)
		}
		j.mu.Lock()
		j.inflightBytes = 0
		j.mu.Unlock()

		meta.RequestID = "req-close-owner"
		late := j.Begin(meta, p.policy)
		prep = p.prepareMasked(t, meta, chatBody(text))
		late.Prepared(prep)
		prep.Close()
		owned := ownedBytesOf(t, late)
		closeTestJournal(t, j)
		if charged := inflightBytes(t, j); charged != owned || owned == 0 {
			t.Fatalf("case=close-unaccounted-live-owner charged=%d owned=%d", charged, owned)
		}
		late.Finish(Outcome{FinishedAt: now})
		if inflightBytes(t, j) != 0 {
			t.Fatal("case=late-owner-not-released")
		}
	})

	for _, remaining := range []int64{0, 4, detailEntryOverhead - 1, detailEntryOverhead} {
		t.Run("insufficient-grant-"+itoa(int(remaining)), func(t *testing.T) {
			const budget = int64(8 << 10)
			j, _ := openTestJournal(t, Options{
				Now:           testClock(now),
				MaxBodyBytes:  4 << 10,
				DetailBytes:   1 << 20,
				InflightBytes: budget,
				Bodies:        8,
				Snips:         32,
			})
			// Fill the in-flight budget directly so the remaining grant is smaller
			// than one entry's bookkeeping: the next request must own nothing at all.
			// The completed store is a separate budget and does not shrink this one.
			j.mu.Lock()
			j.inflightBytes = budget - remaining
			j.mu.Unlock()
			if before := inflightBytes(t, j); before != budget-remaining {
				t.Fatalf("case=fixture-inflight-not-filled charged=%d", before)
			}

			p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
			meta := testMeta()
			meta.RequestID = "req-zero-grant"
			ticket := j.Begin(meta, p.policy)
			prep := p.prepareMasked(t, meta, chatBody(strings.Repeat("g", 512)+" "+sentinelWord))
			ticket.Prepared(prep)
			if entry := ticketEntry(t, ticket); entry != nil {
				t.Fatalf("case=ungranted-owner-retained actual=%d", retainedPayloadBytes(entry))
			}
			if owned := ownedBytesOf(t, ticket); owned != 0 {
				t.Fatalf("case=ungranted-ownership-charged owned=%d", owned)
			}
			ticket.Dispatched()
			prep.Close()
			ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
			waitPacker(t, j)
			_, ledger := storedPayload(t, j)
			if ledger > j.details.maxBytes {
				t.Fatalf("case=zero-grant-over-budget ledger=%d budget=%d", ledger, j.details.maxBytes)
			}
			j.mu.Lock()
			j.inflightBytes = 0
			j.mu.Unlock()
			closeTestJournal(t, j)
		})
	}

	t.Run("ownership transfer keeps completed and in-flight bounds independent", func(t *testing.T) {
		const completedBudget = int64(12 << 10)
		const inflightBudget = int64(48 << 10)
		j, _ := openTestJournal(t, Options{
			Now:           testClock(now),
			MaxBodyBytes:  16 << 10,
			DetailBytes:   completedBudget,
			InflightBytes: inflightBudget,
			Bodies:        8,
			Snips:         32,
		})
		p, fragmentBody := multiWordPipeline(t)
		check := func(t *testing.T, when string) {
			t.Helper()
			actual, ledger := storedPayload(t, j)
			inflight := inflightBytes(t, j)
			if inflight > inflightBudget {
				t.Fatalf("case=inflight-budget-exceeded when=%s inflight=%d budget=%d",
					when, inflight, inflightBudget)
			}
			if ledger > completedBudget || actual > completedBudget {
				t.Fatalf("case=stored-budget-exceeded when=%s actual=%d ledger=%d budget=%d",
					when, actual, ledger, completedBudget)
			}
		}

		meta := testMeta()
		meta.RequestID = "req-transfer-a"
		first := j.Begin(meta, p.policy)
		prepA := p.prepareMasked(t, meta, chatBody(strings.Repeat("a", 2<<10)+" "+fragmentBody))
		first.Prepared(prepA)
		ownedA := ownedBytesOf(t, first)
		// The ticket owns the masked fragments it will hand over, not only the
		// body: an uncharged fragment set is the budget hole this covers.
		if entry := ticketEntry(t, first); entry != nil {
			if want := detailSize(entry); ownedA < want {
				t.Fatalf("case=fragments-not-owned owned=%d entry_bytes=%d", ownedA, want)
			}
		}
		if ownedA == 0 {
			t.Fatal("case=fixture-first-owns-nothing")
		}
		check(t, "after-first-prepared")

		meta.RequestID = "req-transfer-b"
		second := j.Begin(meta, p.policy)
		prepB := p.prepareMasked(t, meta, chatBody(strings.Repeat("b", 8<<10)+" "+fragmentBody))
		second.Prepared(prepB)
		check(t, "after-second-prepared")

		// Finishing must transfer ownership atomically from the in-flight bound to
		// the completed one; the other ticket keeps its own charge.
		first.Dispatched()
		prepA.Close()
		first.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		waitPacker(t, j)
		check(t, "after-first-finished")

		second.Dispatched()
		prepB.Close()
		second.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		waitPacker(t, j)
		check(t, "after-second-finished")
		if inflight := inflightBytes(t, j); inflight != 0 {
			t.Fatalf("case=finished-ticket-still-charged inflight=%d", inflight)
		}
		closeTestJournal(t, j)
	})

	t.Run("concurrent preparation and finish never break either bound", func(t *testing.T) {
		const completedBudget = int64(48 << 10)
		const inflightBudget = int64(24 << 10)
		j, _ := openTestJournal(t, Options{
			Now:           testClock(now),
			MaxBodyBytes:  8 << 10,
			DetailBytes:   completedBudget,
			InflightBytes: inflightBudget,
			Bodies:        8,
			Snips:         32,
		})
		p, fragmentBody := multiWordPipeline(t)
		stop := make(chan struct{})
		var violation atomicViolation
		var sampler sync.WaitGroup
		sampler.Add(1)
		go func() {
			defer sampler.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				j.mu.Lock()
				inflight := j.inflightBytes
				j.mu.Unlock()
				if inflight > inflightBudget {
					violation.set(inflight)
				}
				time.Sleep(time.Millisecond)
			}
		}()

		var workers sync.WaitGroup
		for w := 0; w < 2; w++ {
			workers.Add(1)
			go func(w int) {
				defer workers.Done()
				for i := 0; i < 12; i++ {
					meta := testMeta()
					meta.RequestID = "req-concurrent-" + itoa(w) + "-" + itoa(i)
					ticket := j.Begin(meta, p.policy)
					prep, err := p.prepare(t, meta, chatBody(strings.Repeat("c", 1<<10)+" "+fragmentBody))
					if err != nil || prep == nil {
						t.Errorf("case=concurrent-prepare-failed code=%s", codeOf(t, err))
						return
					}
					ticket.Prepared(prep)
					ticket.Dispatched()
					prep.Close()
					ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
				}
			}(w)
		}
		workers.Wait()
		close(stop)
		sampler.Wait()
		if total := violation.value(); total > 0 {
			t.Fatalf("case=concurrent-inflight-budget-exceeded total=%d budget=%d", total, inflightBudget)
		}
		checkBound := func() {
			waitPacker(t, j)
			actual, ledger := storedPayload(t, j)
			if inflightBytes(t, j) > inflightBudget || actual > completedBudget || ledger > completedBudget {
				t.Fatalf("case=final-budget-exceeded actual=%d ledger=%d inflight=%d", actual, ledger, inflightBytes(t, j))
			}
		}
		checkBound()
		closeTestJournal(t, j)
	})
}

// Capture is opaque: count its real hit bindings via the record-local IDs that
// the fixture put into the fragments, never by parsing String or its ledger.
func prepHitsForCapture(t *testing.T, entry *detailEntry) []string {
	t.Helper()
	var ids []string
	for _, snip := range entry.snips {
		if _, ok := entry.capture.Reveal(snip.HitID); ok {
			ids = append(ids, snip.HitID)
		}
	}
	if len(ids) != 8 {
		t.Fatalf("case=fixture-capture-count count=%d", len(ids))
	}
	return ids
}

// atomicViolation records the worst observed shared-budget total.
type atomicViolation struct {
	mu   sync.Mutex
	seen int64
}

func (v *atomicViolation) set(total int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if total > v.seen {
		v.seen = total
	}
}

func (v *atomicViolation) value() int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.seen
}

func ticketEntry(t *testing.T, ticket *Ticket) *detailEntry {
	t.Helper()
	ticket.mu.Lock()
	defer ticket.mu.Unlock()
	return ticket.entry
}

// TestJournalDetailPayloadNotRetained covers the detail index: dropping,
// removing, evicting or consuming a record must release its body, fragments and
// originals immediately. The FIFO metadata may keep a bounded ID, but it must
// never keep a discarded payload reachable.
func TestJournalDetailPayloadNotRetained(t *testing.T) {
	now := time.Date(2026, 10, 28, 15, 0, 0, 0, time.UTC)
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	meta := testMeta()
	meta.RequestID = "req-capture"
	prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
	capture, ok := prep.Capture().Clone(1 << 20)
	prep.Close()
	if !ok || capture.SizeBytes() == 0 {
		t.Fatal("case=fixture-capture-failed")
	}

	newEntry := func(id string) *detailEntry {
		return &detailEntry{
			recordID:   id,
			body:       make([]byte, 128<<10),
			snips:      []Snip{{HitID: "0", Text: strings.Repeat("s", 128)}},
			capture:    capture,
			hasCapture: true,
			dispatched: true,
		}
	}
	newStore := func() *detailStore {
		return newDetailStore(&options{snips: 8, bodies: 8, detailBytes: 64 << 20, memoryRecords: 8})
	}

	t.Run("a dropped record releases its payload at once", func(t *testing.T) {
		store := newStore()
		if !store.put(newEntry("req-drop")) {
			t.Fatal("case=fixture-put-failed")
		}
		if _, _, _, bytes := store.snapshot(); bytes == 0 {
			t.Fatal("case=fixture-entry-empty")
		}
		store.drop("req-drop")
		if pinned := store.orderPinnedBytes(); pinned != 0 {
			t.Fatalf("case=dropped-payload-retained pinned=%d", pinned)
		}
	})

	t.Run("a consumed FIFO slot releases its payload", func(t *testing.T) {
		store := newStore()
		if !store.put(newEntry("req-consume")) {
			t.Fatal("case=fixture-put-failed")
		}
		// Keep the allocation base: reslicing order[1:] hides the consumed
		// slot from len AND cap of the new slice, but not from the GC.
		backing := store.order[:cap(store.order)]
		if !store.evictOldest() {
			t.Fatal("case=fixture-eviction-failed")
		}
		for _, ref := range backing {
			if bytes := retainedPayloadBytes(ref.entry); bytes != 0 {
				t.Fatalf("case=consumed-slot-retained bytes=%d", bytes)
			}
		}
		if pinned := store.orderPinnedBytes(); pinned != 0 {
			t.Fatalf("case=evicted-backing-slot-retained pinned=%d", pinned)
		}
	})

	t.Run("direct removal releases payload even through an older reference", func(t *testing.T) {
		store := newStore()
		entry := newEntry("req-remove")
		if !store.put(entry) {
			t.Fatal("case=fixture-put-failed")
		}
		store.remove(entry)
		if bytes := retainedPayloadBytes(entry); bytes != 0 {
			t.Fatalf("case=removed-entry-retained bytes=%d", bytes)
		}
	})

	t.Run("a reused request ID does not pin the older payload", func(t *testing.T) {
		store := newStore()
		older := newEntry("req-reused")
		if !store.put(older) {
			t.Fatal("case=fixture-put-failed")
		}
		if !store.put(newEntry("req-reused")) {
			t.Fatal("case=fixture-put-failed")
		}
		if entry := store.entries["req-reused"]; entry == older {
			t.Fatal("case=fixture-reused-entry-not-replaced")
		}
		if pinned := store.orderPinnedBytes(); pinned != 0 {
			t.Fatalf("case=superseded-payload-retained pinned=%d", pinned)
		}
	})

	t.Run("a reset releases every payload", func(t *testing.T) {
		store := newStore()
		if !store.put(newEntry("req-reset")) {
			t.Fatal("case=fixture-put-failed")
		}
		store.reset()
		if pinned := store.orderPinnedBytes(); pinned != 0 {
			t.Fatalf("case=reset-payload-retained pinned=%d", pinned)
		}
	})

	t.Run("queue overflow does not retain discarded detail", func(t *testing.T) {
		gate := &writeGate{}
		fs := defaultFileSystem()
		fs.write = gate.write
		j, err := Open(context.Background(), filepath.Join(t.TempDir(), "masking"), Options{
			Now:           testClock(now),
			QueueCapacity: 1,
			Snips:         4,
			Bodies:        2,
			MaxBodyBytes:  1 << 20,
			DetailBytes:   8 << 20,
			fs:            fs,
		})
		if err != nil || j == nil {
			t.Fatalf("case=open-failed code=%s", codeOf(t, err))
		}
		gate.arm()
		finishOne(t, j, p, now, "req-overflow-0")
		gate.awaitEntered(t)
		for i := 1; i <= 200; i++ {
			meta := testMeta()
			meta.RequestID = "req-overflow-" + zeroPad(i)
			ticket := j.Begin(meta, p.policy)
			prep := p.prepareMasked(t, meta, chatBody(strings.Repeat("o", 64<<10)+" "+sentinelWord))
			ticket.Prepared(prep)
			ticket.Dispatched()
			prep.Close()
			ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		}
		j.mu.Lock()
		pinned := j.details.orderPinnedBytes()
		actual := int64(0)
		for _, entry := range j.details.entries {
			actual += retainedPayloadBytes(entry)
		}
		j.mu.Unlock()
		if pinned != 0 {
			t.Fatalf("case=overflow-payload-retained pinned=%d", pinned)
		}
		if actual > j.details.maxBytes {
			t.Fatalf("case=overflow-payload-over-budget actual=%d budget=%d", actual, j.details.maxBytes)
		}
		waitPacker(t, j)
		if charged := inflightBytes(t, j); charged != 0 {
			t.Fatalf("case=overflow-reservation-retained charged=%d", charged)
		}
		gate.unblock()
		closeTestJournal(t, j)
	})
}

// TestJournalFinalizeRetainsProofForAdmittedLateFinish covers the clean-close
// proof: the writer may publish it only when no admitted request can still
// settle. A request admitted before shutdown that finishes after the final
// marker decision must leave the segment unproven, so a reopen reports partial
// coverage instead of silently losing it.
func TestJournalFinalizeRetainsProofForAdmittedLateFinish(t *testing.T) {
	now := time.Date(2026, 10, 28, 16, 0, 0, 0, time.UTC)
	j, dir := openTestJournal(t, Options{Now: testClock(now)})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	finishOne(t, j, p, now, "req-admitted-before")

	// Admitted before shutdown, settled only after the final marker decision:
	// Close returns once the writer has finished finalizing.
	meta := testMeta()
	meta.RequestID = "req-late-finish"
	ticket := j.Begin(meta, p.policy)
	prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
	ticket.Prepared(prep)
	ticket.Dispatched()
	prep.Close()
	closeTestJournal(t, j)
	if _, ok := fileWalk(t, dir)[runMarkerName]; !ok {
		t.Fatal("case=clean-proof-published-with-active-request")
	}

	before := droppedCount(t, j)
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true, DownstreamStatus: statusPtr(200)})
	if after := droppedCount(t, j); after <= before {
		t.Fatal("case=late-finish-not-counted")
	}

	// A reopen must not be able to complete over that loss.
	reopened, err := Open(context.Background(), dir, Options{Now: testClock(now.Add(time.Minute))})
	if err != nil || reopened == nil {
		t.Fatalf("case=reopen-failed code=%s", codeOf(t, err))
	}
	defer closeTestJournal(t, reopened)
	summary, err := reopened.Summary(context.Background(), 1)
	if err != nil {
		t.Fatalf("case=reopen-summary-failed code=%s", codeOf(t, err))
	}
	if summary.Coverage == CoverageComplete {
		t.Fatalf("case=late-finish-erased coverage=%s dropped=%d", summary.Coverage, summary.Dropped)
	}
	for _, record := range mustList(t, reopened).Records {
		if record.ID == "req-late-finish" {
			t.Fatal("case=late-record-persisted")
		}
	}
}

func TestJournalFinalSyncLateFinishRetainsProof(t *testing.T) {
	now := time.Date(2026, 10, 28, 18, 0, 0, 0, time.UTC)
	fs := defaultFileSystem()
	syncDir := fs.syncDir
	entered, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	armed := false
	fs.syncDir = func(root *os.Root) error {
		mu.Lock()
		block := armed
		armed = false
		mu.Unlock()
		if block {
			close(entered)
			<-release
		}
		return syncDir(root)
	}
	j, dir := openTestJournal(t, Options{Now: testClock(now), fs: fs})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	late := j.Begin(testMeta(), p.policy)
	mu.Lock()
	armed = true
	mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- j.Close(context.Background()) }()
	select {
	case <-entered: // finalize has passed its LAST gap flush, not an ordinary write
	case <-time.After(2 * time.Second):
		t.Fatal("case=finalization-barrier-not-reached")
	}
	finished := make(chan struct{})
	go func() { late.Finish(Outcome{FinishedAt: now}); close(finished) }()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("case=finalization-finish-blocked")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("case=close-failed code=%s", codeOf(t, err))
	}
	if _, ok := fileWalk(t, dir)[runMarkerName]; !ok {
		t.Fatal("case=final-gap-clean-proof-race")
	}
	for i := 0; i < 2; i++ {
		reopened, err := Open(context.Background(), dir, Options{Now: testClock(now)})
		if err != nil || reopened == nil {
			t.Fatalf("case=reopen-failed code=%s", codeOf(t, err))
		}
		summary, err := reopened.Summary(context.Background(), 1)
		if err != nil || summary.Coverage == CoverageComplete || summary.Dropped == 0 {
			t.Fatalf("case=final-gap-erased coverage=%s dropped=%d code=%s", summary.Coverage, summary.Dropped, codeOf(t, err))
		}
		closeTestJournal(t, reopened)
	}
}

// TestJournalFinishAfterCloseDoesNoDiskIO covers the post-shutdown path: a
// Finish for a closed or closing journal is counted in memory and returns at
// once, even when every disk write would block. Shutdown owns the durable
// uncertainty, never the late callback.
func TestJournalFinishAfterCloseDoesNoDiskIO(t *testing.T) {
	now := time.Date(2026, 10, 28, 17, 0, 0, 0, time.UTC)

	t.Run("after a clean close", func(t *testing.T) {
		gate := &writeGate{}
		fs := defaultFileSystem()
		fs.write = gate.write
		j, dir := openTestJournal(t, Options{Now: testClock(now), fs: fs})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		finishOne(t, j, p, now, "req-before-close")
		closeTestJournal(t, j)
		if _, ok := fileWalk(t, dir)[runMarkerName]; ok {
			t.Fatal("case=fixture-marker-left")
		}
		meta := testMeta()
		meta.RequestID = "req-after-close"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()

		gate.arm()
		defer gate.unblock()
		done := make(chan struct{})
		go func() {
			ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true, DownstreamStatus: statusPtr(200)})
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("case=finish-blocked-on-disk")
		}
		select {
		case <-gate.entered:
			t.Fatal("case=finish-wrote-to-disk")
		default:
		}
		if dropped := droppedCount(t, j); dropped == 0 {
			t.Fatal("case=post-close-finish-not-counted")
		}
	})

	t.Run("during the closing window", func(t *testing.T) {
		gate := &writeGate{}
		fs := defaultFileSystem()
		fs.write = gate.write
		j, _ := openTestJournal(t, Options{Now: testClock(now), fs: fs})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		gate.arm()
		finishOne(t, j, p, now, "req-in-drain")
		gate.awaitEntered(t)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if err := j.Close(ctx); err == nil {
			t.Fatal("case=timed-out-close-claimed-success")
		}
		meta := testMeta()
		meta.RequestID = "req-during-closing"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()
		defer gate.unblock()
		done := make(chan struct{})
		go func() {
			ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true, DownstreamStatus: statusPtr(200)})
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("case=closing-finish-blocked-on-disk")
		}
	})
}
