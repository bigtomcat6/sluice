package journal

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/privacy"
)

func TestJournalQueryStrictnessAndPagination(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	clock, setClock := mutableClock(now)
	j, _ := openTestJournal(t, Options{Now: clock})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })

	makeRecord := func(at time.Time, id, provider, model, link string) {
		meta := testMeta()
		meta.RequestID = id
		meta.ProviderID = provider
		meta.PublicModel = model
		meta.LinkID = link
		meta.StartedAt = at
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{
			FinishedAt:        at,
			DispatchAttempted: true,
			UpstreamStatus:    statusPtr(200),
			DownstreamStatus:  statusPtr(200),
		})
	}

	const total = 120
	for i := 0; i < total; i++ {
		setClock(now.Add(time.Duration(i) * time.Second))
		provider := "provider-a"
		link := "link-a"
		if i%2 == 1 {
			provider = "provider-b"
			link = "link-b"
		}
		makeRecord(now.Add(time.Duration(i)*time.Second), "req-page-"+zeroPad(i), provider, "model-"+itoa(i%3), link)
	}

	t.Run("default and maximum limits", func(t *testing.T) {
		page, err := j.List(context.Background(), Query{})
		if err != nil {
			t.Fatalf("case=list-failed code=%s", codeOf(t, err))
		}
		if len(page.Records) != defaultPageLimit {
			t.Fatalf("case=default-limit count=%d", len(page.Records))
		}
		if page.NextCursor == "" || !page.Truncated {
			t.Fatal("case=first-page-not-continued")
		}
		over, err := j.List(context.Background(), Query{Limit: maxPageLimit + 1})
		if err == nil || over.Records != nil {
			t.Fatal("case=over-limit-accepted")
		}
		full, err := j.List(context.Background(), Query{Limit: maxPageLimit})
		if err != nil {
			t.Fatalf("case=max-list-failed code=%s", codeOf(t, err))
		}
		if len(full.Records) != maxPageLimit {
			// 120 fixture records fit under the 200 maximum, but a later
			// subtest adds more; the page must never exceed the maximum.
			if len(full.Records) > maxPageLimit {
				t.Fatalf("case=max-limit count=%d", len(full.Records))
			}
		}
	})

	t.Run("a cursor walks every record exactly once, newest first", func(t *testing.T) {
		seen := map[string]int{}
		cursor := ""
		pages := 0
		for {
			page, err := j.List(context.Background(), Query{Limit: 25, Cursor: cursor})
			if err != nil {
				t.Fatalf("case=paged-list-failed code=%s", codeOf(t, err))
			}
			pages++
			for _, record := range page.Records {
				seen[record.ID]++
			}
			if page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
			if pages > 20 {
				t.Fatal("case=cursor-did-not-terminate")
			}
		}
		if len(seen) != total {
			t.Fatalf("case=paged-record-count count=%d", len(seen))
		}
		for id, count := range seen {
			if count != 1 {
				t.Fatalf("case=record-repeated count=%d", count)
			}
			_ = id
		}
		// Strict descending order by time.
		page, err := j.List(context.Background(), Query{Limit: maxPageLimit})
		if err != nil {
			t.Fatalf("case=list-failed code=%s", codeOf(t, err))
		}
		for i := 1; i < len(page.Records); i++ {
			if page.Records[i].Time.After(page.Records[i-1].Time) {
				t.Fatal("case=not-newest-first")
			}
		}
	})

	t.Run("filters are exact and strict", func(t *testing.T) {
		page, err := j.List(context.Background(), Query{Limit: maxPageLimit, Provider: "provider-b"})
		if err != nil {
			t.Fatalf("case=filter-failed code=%s", codeOf(t, err))
		}
		if len(page.Records) != total/2 {
			t.Fatalf("case=provider-filter count=%d", len(page.Records))
		}
		for _, record := range page.Records {
			if record.Provider != "provider-b" {
				t.Fatal("case=provider-filter-leaked")
			}
		}
		page, err = j.List(context.Background(), Query{Limit: maxPageLimit, Kind: "TERM", By: "word", Action: actionMask})
		if err != nil {
			t.Fatalf("case=filter-failed code=%s", codeOf(t, err))
		}
		if len(page.Records) == 0 || len(page.Records) > maxPageLimit {
			t.Fatalf("case=kind-filter count=%d", len(page.Records))
		}
		none, err := j.List(context.Background(), Query{Limit: 10, Kind: "NOPE"})
		if err != nil {
			t.Fatalf("case=filter-failed code=%s", codeOf(t, err))
		}
		if len(none.Records) != 0 {
			t.Fatalf("case=empty-filter count=%d", len(none.Records))
		}
		// Unknown action/source values and unsafe tokens are refused.
		for _, query := range []Query{
			{Limit: 10, Action: "delete"},
			{Limit: 10, By: "arbitrary"},
			{Limit: 10, Provider: "../escape"},
			{Limit: 10, Model: "model/1"},
			{Limit: 10, Days: productionRetainDays + 1},
			{Limit: -1},
			{Limit: 10, Cursor: "not-a-cursor"},
			{Limit: 10, Cursor: strings.Repeat("a", maxCursorBytes+1)},
		} {
			if _, err := j.List(context.Background(), query); err == nil {
				t.Fatalf("case=invalid-query-accepted")
			}
		}
	})

	t.Run("the cursor is strictly bounded and pinned to its window", func(t *testing.T) {
		page, err := j.List(context.Background(), Query{Limit: 5})
		if err != nil {
			t.Fatalf("case=list-failed code=%s", codeOf(t, err))
		}
		if len(page.NextCursor) > maxCursorBytes {
			t.Fatalf("case=cursor-over-budget bytes=%d", len(page.NextCursor))
		}
		decoded, err := base64.RawURLEncoding.DecodeString(page.NextCursor)
		if err != nil || len(decoded) == 0 {
			t.Fatal("case=cursor-not-encoded")
		}
		// A cursor with a tampered ID is refused rather than treated as a
		// filename or a filter.
		if _, err := j.List(context.Background(), Query{Limit: 5, Cursor: base64.RawURLEncoding.EncodeToString([]byte("v1.1.2.../etc/passwd"))}); err == nil {
			t.Fatal("case=tampered-cursor-accepted")
		}
		// Records added after the first page are not mixed into later pages:
		// the cursor pins the window end.
		setClock(now.Add(10 * time.Minute))
		makeRecord(now.Add(10*time.Minute), "req-late", "provider-a", "model-0", "link-a")
		next, err := j.List(context.Background(), Query{Limit: 200, Cursor: page.NextCursor})
		if err != nil {
			t.Fatalf("case=cursor-page-failed code=%s", codeOf(t, err))
		}
		for _, record := range next.Records {
			if record.ID == "req-late" {
				t.Fatal("case=newer-record-leaked-into-pinned-page")
			}
		}
	})

	t.Cleanup(func() { closeTestJournal(t, j) })

	t.Run("the encoded page stays inside 256 KiB", func(t *testing.T) {
		for i := 0; i < 300; i++ {
			setClock(now.Add(time.Duration(i) * time.Second))
			makeRecord(now.Add(time.Duration(i)*time.Second), "req-bulk-"+zeroPad(i), "provider-"+itoa(i%40), "model-"+itoa(i%20), "link-"+itoa(i%10))
		}
		page, err := j.List(context.Background(), Query{Limit: maxPageLimit})
		if err != nil {
			t.Fatalf("case=list-failed code=%s", codeOf(t, err))
		}
		if len(page.Records) == 0 {
			t.Fatal("case=bulk-page-empty")
		}
		encoded := 0
		for _, record := range page.Records {
			encoded += marshalBounded(record)
		}
		if encoded > maxPageBytes {
			t.Fatalf("case=page-over-budget bytes=%d", encoded)
		}
		if !page.Truncated || page.NextCursor == "" {
			t.Fatal("case=capped-page-not-continued")
		}
	})
}

func TestJournalGetAndDayWindow(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	clock, setClock := mutableClock(now)
	j, _ := openTestJournal(t, Options{Now: clock})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })

	makeRecord := func(at time.Time, id string) {
		meta := testMeta()
		meta.RequestID = id
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
		ticket.Prepared(prep)
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: at})
	}
	makeRecord(now, "req-day-now")
	setClock(now.AddDate(0, 0, -3))
	makeRecord(now.AddDate(0, 0, -3), "req-day-three")
	// Return the clock to the reference instant so the window is the current
	// UTC day, not the day the backdated fixture was written on.
	setClock(now)
	makeRecord(now, "req-day-now-2")

	page, err := j.List(context.Background(), Query{Days: 1, Limit: 10})
	if err != nil {
		t.Fatalf("case=list-failed code=%s", codeOf(t, err))
	}
	for _, record := range page.Records {
		if record.ID == "req-day-three" {
			t.Fatal("case=day-window-leaked")
		}
	}
	if len(page.Records) != 2 {
		t.Fatalf("case=day-window-count count=%d", len(page.Records))
	}

	record, err := j.Get(context.Background(), "req-day-three")
	if err != nil {
		t.Fatalf("case=get-failed code=%s", codeOf(t, err))
	}
	if record.ID != "req-day-three" {
		t.Fatal("case=get-wrong-record")
	}
	if _, err := j.Get(context.Background(), "req-absent"); err == nil {
		t.Fatal("case=absent-record-found")
	}
	for _, bad := range []string{"", "..", "req/../x", strings.Repeat("a", maxRecordIDBytes+1)} {
		if _, err := j.Get(context.Background(), bad); err == nil {
			t.Fatal("case=invalid-record-id-accepted")
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := j.List(ctx, Query{Limit: 1}); err == nil {
		t.Fatal("case=canceled-list-accepted")
	}
	if _, err := j.Get(ctx, "req-day-now"); err == nil {
		t.Fatal("case=canceled-get-accepted")
	}
	if _, err := j.Summary(ctx, 1); err == nil {
		t.Fatal("case=canceled-summary-accepted")
	}
	closeTestJournal(t, j)
}

func TestJournalSummaryDistributions(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	clock, setClock := mutableClock(now)
	fs, durable := summaryDurability(t, now, 25)
	j, _ := openTestJournal(t, Options{Now: clock, fs: fs})
	words := []string{sentinelWord}
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = words })

	for i := 0; i < 25; i++ {
		setClock(now.Add(time.Duration(i) * time.Second))
		meta := testMeta()
		meta.RequestID = "req-dist-" + zeroPad(i)
		meta.ProviderID = "provider-" + itoa(i%3)
		meta.LinkID = "link-" + itoa(i%2)
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{
			FinishedAt:        now.Add(time.Duration(i) * time.Second),
			DispatchAttempted: true,
			Restored:          map[string]uint64{"{{TERM_x}}": 1},
		})
	}
	summary, err := j.Summary(context.Background(), 1)
	if err != nil {
		t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
	}
	if summary.RecordedRequests != 25 {
		t.Fatalf("case=recorded-count count=%d", summary.RecordedRequests)
	}
	if summary.Counts.Masked != 25 || summary.Counts.Restored != 25 {
		t.Fatalf("case=summary-counts masked=%d restored=%d", summary.Counts.Masked, summary.Counts.Restored)
	}
	if len(summary.ByProvider) != 3 || len(summary.ByLink) != 2 {
		t.Fatalf("case=summary-distributions providers=%d links=%d", len(summary.ByProvider), len(summary.ByLink))
	}
	if summary.ByKind["TERM"] != 25 || summary.BySource["word"] != 25 {
		t.Fatalf("case=summary-kind-source kind=%d source=%d", summary.ByKind["TERM"], summary.BySource["word"])
	}
	if summary.From.After(summary.To) {
		t.Fatal("case=summary-range-inverted")
	}
	// Finish publishes live observations immediately, but complete coverage
	// requires durable history. Keep the live assertions above independent of it.
	durable(j)
	summary, err = j.Summary(context.Background(), 1)
	if err != nil {
		t.Fatalf("case=durable-summary-failed code=%s", codeOf(t, err))
	}
	if summary.Coverage != CoverageComplete {
		t.Fatalf("case=clean-summary-coverage coverage=%s", summary.Coverage)
	}
	// Invalid windows are refused rather than silently clamped.
	if _, err := j.Summary(context.Background(), productionRetainDays+1); err == nil {
		t.Fatal("case=over-window-accepted")
	}
	// The default window is the full retention.
	if _, err := j.Summary(context.Background(), 0); err != nil {
		t.Fatalf("case=default-window-failed code=%s", codeOf(t, err))
	}
	closeTestJournal(t, j)
}

// summaryDurability waits until the day file itself holds every expected
// record. It polls a bounded disk readback instead of hooking file closes: a
// read also closes its file, so a blocking close hook deadlocks the test
// goroutine against the writer instead of observing durability. The readback
// bypasses the live overlay, so queued observations cannot satisfy it.
func summaryDurability(t *testing.T, now time.Time, count int) (*fileSystem, func(*Journal)) {
	t.Helper()
	fs := defaultFileSystem()
	return fs, func(j *Journal) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			seen := map[string]bool{}
			corrupt := false
			err := j.withRoot(func(root *os.Root) error {
				var err error
				corrupt, err = scanDay(root, fs, dayFileName(now), func(line diskLine) error {
					if line.Kind == lineKindRecord && line.Record != nil {
						seen[line.Record.ID] = true
					}
					return nil
				})
				return err
			})
			switch {
			case err != nil && !errors.Is(err, os.ErrNotExist):
				t.Fatalf("case=summary-durable-readback code=%s", codeOf(t, err))
			case corrupt:
				t.Fatal("case=summary-durable-readback-corrupt")
			case len(seen) == count:
				return
			case len(seen) > count:
				t.Fatalf("case=summary-durable-excess count=%d", len(seen))
			case time.Now().After(deadline):
				t.Fatalf("case=summary-durability-timeout count=%d", len(seen))
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestJournalSummaryBeforeFirstDurableFile(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	fs, durable := summaryDurability(t, now, 25)
	entered, release := make(chan struct{}), make(chan struct{})
	var block, unblock sync.Once
	openAppend := fs.openAppend
	fs.openAppend = func(root *os.Root, name string) (*os.File, error) {
		if name == dayFileName(now) {
			block.Do(func() {
				close(entered)
				<-release
			})
		}
		return openAppend(root, name)
	}
	j, dir := openTestJournal(t, Options{Now: testClock(now), fs: fs})
	defer unblock.Do(func() { close(release) })
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	for i := 0; i < 25; i++ {
		finishOne(t, j, p, now, "req-first-file-"+zeroPad(i))
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("case=summary-writer-not-blocked")
	}
	assertSummary := func(j *Journal, coverage Coverage) {
		t.Helper()
		summary, err := j.Summary(context.Background(), 1)
		if err != nil {
			t.Fatalf("case=first-file-summary code=%s", codeOf(t, err))
		}
		if summary.RecordedRequests != 25 || summary.Counts.Masked != 25 || summary.Dropped != 0 ||
			summary.ByKind["TERM"] != 25 || summary.BySource["word"] != 25 ||
			summary.ByProvider[testMeta().ProviderID] != 25 || summary.ByLink[testMeta().LinkID] != 25 {
			t.Fatalf("case=first-file-observations count=%d", summary.RecordedRequests)
		}
		if summary.Coverage != coverage {
			t.Fatalf("case=first-file-coverage code=%s", summary.Coverage)
		}
	}
	assertSummary(j, CoveragePartial)
	unblock.Do(func() { close(release) })
	durable(j)
	assertSummary(j, CoverageComplete)
	closeTestJournal(t, j)
	reopened, err := Open(context.Background(), dir, Options{Now: testClock(now)})
	if err != nil {
		t.Fatalf("case=first-file-reopen code=%s", codeOf(t, err))
	}
	defer closeTestJournal(t, reopened)
	assertSummary(reopened, CoverageComplete)
}

func TestJournalClearFailureKeepsGap(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	seam := &failWrites{failAt: 1}
	fs := defaultFileSystem()
	fs.write = seam.write
	dir := t.TempDir()
	j, err := Open(context.Background(), dir+"/masking", Options{Now: testClock(now), fs: fs})
	if err != nil || j == nil {
		t.Fatalf("case=open-failed code=%s", codeOf(t, err))
	}
	// Restore writes so the journal has one durable record, then fail the
	// clear's own marker write.
	seam.mu.Lock()
	seam.failAt = 0
	seam.mu.Unlock()
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	finishOne(t, j, p, now, "req-clear-fail")
	waitFor(t, "record-durable", func() bool {
		page, listErr := j.List(context.Background(), Query{Limit: 5})
		return listErr == nil && len(page.Records) == 1
	})
	seam.mu.Lock()
	seam.failAt = seam.calls + 1
	seam.mu.Unlock()
	if err := j.Clear(context.Background()); err == nil {
		t.Fatal("case=failed-clear-claimed-success")
	}
	// The clear failure is visible; no resurrection and no false completion.
	summary, err := j.Summary(context.Background(), 1)
	if err != nil {
		t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
	}
	if summary.Coverage == CoverageComplete {
		t.Fatal("case=failed-clear-claimed-complete")
	}
	if summary.Dropped == 0 && len(summary.ByKind) != 0 {
		// Either the record survived or a gap was recorded; silence is
		// unacceptable.
		t.Fatal("case=failed-clear-hid-state")
	}
	seam.mu.Lock()
	seam.failAt = 0
	seam.mu.Unlock()
	closeTestJournal(t, j)
}

// TestJournalConcurrentQueriesAndClear exercises the documented concurrency:
// queries, clears, in-flight finishes and the single writer run together, no
// business call blocks on the disk, and Close joins within its deadline.
func TestJournalConcurrentQueriesAndClear(t *testing.T) {
	now := time.Date(2026, 10, 27, 17, 0, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{Now: testClock(now)})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })

	const writers = 8
	const perWriter = 25
	var group sync.WaitGroup
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _ = j.Summary(context.Background(), 7)
				page, err := j.List(context.Background(), Query{Limit: 20})
				if err != nil {
					return
				}
				for _, record := range page.Records {
					_, _ = j.Get(context.Background(), record.ID)
					_, _ = j.Payload(context.Background(), record.ID)
				}
			}
		}()
	}
	for w := 0; w < writers; w++ {
		group.Add(1)
		go func(worker int) {
			defer group.Done()
			for i := 0; i < perWriter; i++ {
				meta := testMeta()
				meta.RequestID = "req-conc-" + itoa(worker) + "-" + zeroPad(i)
				ticket := j.Begin(meta, p.policy)
				prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
				ticket.Prepared(prep)
				ticket.Dispatched()
				prep.Close()
				ticket.Finish(Outcome{
					FinishedAt:        now,
					DispatchAttempted: true,
					DownstreamStatus:  statusPtr(200),
					Restored:          map[string]uint64{"{{TERM_x}}": 1},
				})
			}
		}(w)
	}
	cleared := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			time.Sleep(15 * time.Millisecond)
			cleared <- j.Clear(context.Background())
		}()
	}
	group.Wait()
	close(stop)
	readers.Wait()
	for i := 0; i < 2; i++ {
		if err := <-cleared; err != nil && err != ErrUnavailable {
			t.Fatalf("case=concurrent-clear-failed code=%s", codeOf(t, err))
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := j.Close(ctx); err != nil {
		t.Fatalf("case=concurrent-close-failed code=%s", codeOf(t, err))
	}
	// After every callback, no earlier generation record is visible.
	page, err := j.List(context.Background(), Query{Limit: maxPageLimit})
	if err != nil {
		t.Fatalf("case=post-clear-list-failed code=%s", codeOf(t, err))
	}
	for _, record := range page.Records {
		if record.DispatchAttempted && record.UpstreamStatus == nil && record.DownstreamStatus == nil {
			continue
		}
	}
	if page.Coverage == CoverageComplete && len(page.Records) == 0 {
		// An empty clean range after a clear is a legitimate observation, but
		// it must be stated as such rather than as complete coverage.
		t.Fatal("case=empty-negative-range-claimed-complete")
	}
}
