package journal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/privacy"
)

// finishOne records one minimal finished request at the given instant.
func finishOne(t *testing.T, j *Journal, p *pipeline, at time.Time, id string) {
	t.Helper()
	meta := testMeta()
	meta.RequestID = id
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

func waitFor(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("case=%s-timeout", what)
}

func TestJournalUTCClockStepCoverage(t *testing.T) {
	t.Run("a UTC day boundary creates a new file and both days are counted", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 23, 59, 0, 0, time.UTC)
		clock, setClock := mutableClock(now)
		j, dir := openTestJournal(t, Options{Now: clock})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		finishOne(t, j, p, now, "req-day-1")
		setClock(now.Add(2 * time.Minute))
		finishOne(t, j, p, now.Add(2*time.Minute), "req-day-2")
		closeTestJournal(t, j)

		files := fileWalk(t, dir)
		days := 0
		for name := range files {
			if strings.HasSuffix(name, dayFileSuffix) {
				days++
			}
		}
		if days != 2 {
			t.Fatalf("case=utc-day-files count=%d", days)
		}
		page, err := j.List(context.Background(), Query{Limit: 10})
		if err != nil {
			t.Fatalf("case=list-failed code=%s", codeOf(t, err))
		}
		if len(page.Records) != 2 {
			t.Fatalf("case=day-records-missing count=%d", len(page.Records))
		}
		summary, err := j.Summary(context.Background(), 2)
		if err != nil {
			t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
		}
		if summary.RecordedRequests != 2 {
			t.Fatalf("case=summary-recorded count=%d", summary.RecordedRequests)
		}
		if summary.Coverage != CoverageComplete {
			t.Fatalf("case=complete-run-not-complete coverage=%s", summary.Coverage)
		}
	})

	t.Run("a backwards clock step is explicit partial, not silent reordering", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
		clock, setClock := mutableClock(now)
		j, _ := openTestJournal(t, Options{Now: clock})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		finishOne(t, j, p, now, "req-clock-late")
		// Step back across a day boundary.
		back := now.AddDate(0, 0, -1)
		setClock(back)
		finishOne(t, j, p, back, "req-clock-early")
		summary, err := j.Summary(context.Background(), 2)
		if err != nil {
			t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
		}
		if summary.Coverage != CoveragePartial {
			t.Fatalf("case=backwards-step-not-partial coverage=%s", summary.Coverage)
		}
		if summary.Dropped == 0 {
			t.Fatal("case=clock-gap-not-reported")
		}
		closeTestJournal(t, j)
	})

	t.Run("a stale run marker is partial and never repaired by a clean close", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
		dir := filepath.Join(t.TempDir(), "masking")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("case=fixture-dir-failed")
		}
		// A run marker left behind by an unclean process is the only durable
		// evidence of that crash.
		if err := os.WriteFile(filepath.Join(dir, runMarkerName), []byte(`{"version":1}`), 0o600); err != nil {
			t.Fatalf("case=fixture-marker-failed")
		}

		second, err := Open(context.Background(), dir, Options{Now: testClock(now)})
		if err != nil || second == nil {
			t.Fatalf("case=reopen-failed code=%s", codeOf(t, err))
		}
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		finishOne(t, second, p, now, "req-unclean-1")
		closeTestJournal(t, second)

		// A clean close of the recovery run does not erase the crash gap.
		third, err := Open(context.Background(), dir, Options{Now: testClock(now.Add(time.Minute))})
		if err != nil || third == nil {
			t.Fatalf("case=third-open-failed code=%s", codeOf(t, err))
		}
		summary, err := third.Summary(context.Background(), 2)
		if err != nil {
			t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
		}
		if summary.Coverage != CoveragePartial {
			t.Fatalf("case=unclean-run-not-partial coverage=%s", summary.Coverage)
		}
		if summary.Dropped == 0 {
			t.Fatal("case=unclean-gap-count-missing")
		}
		closeTestJournal(t, third)

		// A further clean run still reports the gap: transient recovery never
		// rewrites a prior gap into complete coverage.
		fourth, err := Open(context.Background(), dir, Options{Now: testClock(now.Add(2 * time.Minute))})
		if err != nil || fourth == nil {
			t.Fatalf("case=fourth-open-failed code=%s", codeOf(t, err))
		}
		defer closeTestJournal(t, fourth)
		again, err := fourth.Summary(context.Background(), 2)
		if err != nil {
			t.Fatalf("case=second-summary-failed code=%s", codeOf(t, err))
		}
		if again.Coverage != CoveragePartial || again.Dropped == 0 {
			t.Fatalf("case=prior-gap-erased coverage=%s dropped=%d", again.Coverage, again.Dropped)
		}
	})

	t.Run("retention keeps the newest UTC days and evicts the oldest with a gap", func(t *testing.T) {
		last := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
		j, dir := openTestJournal(t, Options{Now: testClock(last), RetainDays: 5})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		const written = 8
		for i := 0; i < written; i++ {
			at := last.AddDate(0, 0, -(written - 1 - i))
			finishOne(t, j, p, at, "req-retain-"+itoa(i))
		}
		waitFor(t, "retention-writes", func() bool {
			queued, inFlight, recent, gaps := j.drainState()
			return queued == 0 && inFlight == 0 && recent == 0 && gaps == 0 &&
				len(dayFilesNow(t, j)) <= 5
		})
		closeTestJournal(t, j)

		days := 0
		for name := range fileWalk(t, dir) {
			if _, ok := parseDayFileName(name); ok {
				days++
			}
		}
		if days != 5 {
			t.Fatalf("case=retention-days count=%d", days)
		}
		// A window that reaches behind the newest evicted day cannot claim
		// complete coverage and reports the loss.
		summary, err := j.Summary(context.Background(), 8)
		if err != nil {
			t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
		}
		if summary.Coverage != CoveragePartial {
			t.Fatalf("case=eviction-not-partial coverage=%s", summary.Coverage)
		}
		if summary.Dropped == 0 {
			t.Fatal("case=eviction-gap-missing")
		}
		// The retained window itself is still complete: eviction outside the
		// requested range is not misreported.
		inside, err := j.Summary(context.Background(), 5)
		if err != nil {
			t.Fatalf("case=inside-summary-failed code=%s", codeOf(t, err))
		}
		if inside.Coverage != CoverageComplete {
			t.Fatalf("case=retained-window-not-complete coverage=%s", inside.Coverage)
		}
		if inside.RecordedRequests != 5 {
			t.Fatalf("case=retained-window-count count=%d", inside.RecordedRequests)
		}
	})

	t.Run("a day older than the retention window is evicted even below the count cap", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
		j, dir := openTestJournal(t, Options{Now: testClock(now), RetainDays: 3})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		finishOne(t, j, p, now, "req-age-now")
		finishOne(t, j, p, now.AddDate(0, 0, -10), "req-age-old")
		// Wait until the writer has no queued or executing work, so the
		// assertion observes a completed retention pass rather than a moment
		// inside it.
		waitFor(t, "writer-drained", func() bool {
			queued, inFlight, recent, gaps := j.drainState()
			return queued == 0 && inFlight == 0 && recent == 0 && gaps == 0
		})
		names := map[string]bool{}
		for name := range fileWalk(t, dir) {
			names[name] = true
		}
		if names[dayFileName(now.AddDate(0, 0, -10))] {
			t.Fatal("case=expired-day-retained")
		}
		if !names[dayFileName(now)] {
			t.Fatal("case=current-day-pruned")
		}
		closeTestJournal(t, j)
	})

	t.Run("the byte budget evicts whole days", func(t *testing.T) {
		base := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
		clock, setClock := mutableClock(base)
		// One small day file is a few hundred bytes; a 2 KiB budget keeps only
		// a handful of days.
		j, dir := openTestJournal(t, Options{Now: clock, DiskBytes: 2 << 10})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		for i := 0; i < 8; i++ {
			at := base.AddDate(0, 0, i)
			setClock(at)
			finishOne(t, j, p, at, "req-bytes-"+itoa(i))
		}
		closeTestJournal(t, j)
		var total int64
		for name, raw := range fileWalk(t, dir) {
			if _, ok := parseDayFileName(name); ok {
				total += int64(len(raw))
			}
		}
		if total > 2<<10 {
			t.Fatalf("case=byte-budget-exceeded bytes=%d", total)
		}
	})

	t.Run("a full queue never claims complete coverage", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
		release := make(chan struct{})
		seam := &failWrites{release: release}
		fs := defaultFileSystem()
		fs.write = seam.write
		j, openErr := Open(context.Background(), filepath.Join(t.TempDir(), "masking"), Options{
			Now: testClock(now), QueueCapacity: 1, fs: fs,
		})
		if openErr != nil || j == nil {
			t.Fatalf("case=open-failed code=%s", codeOf(t, openErr))
		}
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})
		seam.mu.Lock()
		seam.blockAt = seam.calls + 1
		seam.mu.Unlock()
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		done := make(chan struct{})
		go func() {
			defer close(done)
			for i := 0; i < 6; i++ {
				finishOne(t, j, p, now, "req-clock-queue-"+itoa(i))
			}
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("case=queue-blocked-business-path")
		}
		if coverageOf(t, j) == CoverageComplete {
			t.Fatal("case=queue-loss-claimed-complete")
		}
		close(release)
		closeTestJournal(t, j)
	})

	t.Run("a disk failure never claims complete coverage", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
		seam := &failWrites{failAt: 2}
		fs := defaultFileSystem()
		fs.write = seam.write
		j, openErr := Open(context.Background(), filepath.Join(t.TempDir(), "masking"), Options{
			Now: testClock(now), fs: fs,
		})
		if openErr != nil || j == nil {
			t.Fatalf("case=open-failed code=%s", codeOf(t, openErr))
		}
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		finishOne(t, j, p, now, "req-clock-disk")
		waitFor(t, "disk-failure-observed", func() bool {
			j.mu.Lock()
			defer j.mu.Unlock()
			return j.dropped > 0 || len(j.pendingGap) > 0
		})
		if coverageOf(t, j) == CoverageComplete {
			t.Fatal("case=disk-loss-claimed-complete")
		}
		seam.mu.Lock()
		seam.failAt = 0
		seam.mu.Unlock()
		closeTestJournal(t, j)
	})

	t.Run("an empty run has unavailable coverage, never a confident zero", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
		j, _ := openTestJournal(t, Options{Now: testClock(now)})
		summary, err := j.Summary(context.Background(), 7)
		if err != nil {
			t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
		}
		if summary.Coverage != CoverageUnavailable {
			t.Fatalf("case=empty-window-claimed coverage=%s", summary.Coverage)
		}
		page, err := j.List(context.Background(), Query{Limit: 10})
		if err != nil {
			t.Fatalf("case=list-failed code=%s", codeOf(t, err))
		}
		if page.Coverage != CoverageUnavailable {
			t.Fatalf("case=empty-list-claimed coverage=%s", page.Coverage)
		}
		closeTestJournal(t, j)
	})
}

func coverageOf(t *testing.T, j *Journal) Coverage {
	t.Helper()
	summary, err := j.Summary(context.Background(), 1)
	if err != nil {
		t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
	}
	return summary.Coverage
}

func dayFilesNow(t *testing.T, j *Journal) []dayFile {
	t.Helper()
	var files []dayFile
	_ = j.withRoot(func(root *os.Root) error {
		var err error
		files, err = dayFiles(root, j.fs)
		return err
	})
	return files
}

// failWrites is the deterministic ENOSPC seam: a write returns an error without
// filling any real disk. failAt fails every write from that call on; only fails
// exactly one call, so a later recovery write is observable.
type failWrites struct {
	mu      sync.Mutex
	failAt  int
	only    int
	calls   int
	blockAt int
	release chan struct{}
}

func (f *failWrites) write(file *os.File, data []byte) (int, error) {
	f.mu.Lock()
	f.calls++
	call := f.calls
	block := f.blockAt
	release := f.release
	failAt := f.failAt
	only := f.only
	f.mu.Unlock()
	if block > 0 && call == block {
		<-release
	}
	if only > 0 && call == only {
		return 0, errors.New("synthetic no space left on device")
	}
	if failAt > 0 && call >= failAt {
		return 0, errors.New("synthetic no space left on device")
	}
	return file.Write(data)
}

func (f *failWrites) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func TestJournalQueueAndDiskFailure(t *testing.T) {
	t.Run("a full queue keeps the business path non-blocking and records the loss", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
		release := make(chan struct{})
		seam := &failWrites{release: release}
		fs := defaultFileSystem()
		fs.write = seam.write
		j, err := Open(context.Background(), filepath.Join(t.TempDir(), "masking"), Options{
			Now:           testClock(now),
			QueueCapacity: 2,
			fs:            fs,
		})
		if err != nil || j == nil {
			t.Fatalf("case=open-failed code=%s", codeOf(t, err))
		}
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})
		// Block the single writer on its first append; the open-time marker and
		// directory work already succeeded.
		seam.mu.Lock()
		seam.blockAt = seam.calls + 1
		seam.mu.Unlock()
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		done := make(chan struct{})
		go func() {
			defer close(done)
			for i := 0; i < 12; i++ {
				finishOne(t, j, p, now, "req-queue-"+itoa(i))
			}
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("case=queue-blocked-business-path")
		}
		j.mu.Lock()
		dropped := j.dropped
		partial := j.partial
		j.mu.Unlock()
		if dropped == 0 {
			t.Fatal("case=queue-loss-not-counted")
		}
		if !partial {
			t.Fatal("case=queue-loss-not-partial")
		}
		// The in-memory summaries remain available while the disk is stuck.
		page, listErr := j.List(context.Background(), Query{Limit: 50})
		if listErr != nil {
			t.Fatalf("case=list-failed code=%s", codeOf(t, listErr))
		}
		if len(page.Records) == 0 {
			t.Fatal("case=memory-summary-lost-on-queue-full")
		}
		close(release)
		closeTestJournal(t, j)
	})

	t.Run("a disk write failure keeps the summary and states the gap", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
		seam := &failWrites{failAt: 2}
		fs := defaultFileSystem()
		fs.write = seam.write
		j, err := Open(context.Background(), filepath.Join(t.TempDir(), "masking"), Options{
			Now: testClock(now),
			fs:  fs,
		})
		if err != nil || j == nil {
			t.Fatalf("case=open-failed code=%s", codeOf(t, err))
		}
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		finishOne(t, j, p, now, "req-disk-a")
		finishOne(t, j, p, now, "req-disk-b")
		waitFor(t, "disk-failure-observed", func() bool {
			j.mu.Lock()
			defer j.mu.Unlock()
			return j.dropped > 0 || len(j.pendingGap) > 0
		})
		page, listErr := j.List(context.Background(), Query{Limit: 10})
		if listErr != nil {
			t.Fatalf("case=list-failed code=%s", codeOf(t, listErr))
		}
		if len(page.Records) == 0 {
			t.Fatal("case=memory-summary-lost-on-disk-failure")
		}
		// The failure is reported as partial coverage, never as success.
		summary, sumErr := j.Summary(context.Background(), 1)
		if sumErr != nil {
			t.Fatalf("case=summary-failed code=%s", codeOf(t, sumErr))
		}
		if summary.Coverage == CoverageComplete {
			t.Fatal("case=disk-failure-claimed-complete")
		}
		// Restore normal writes, then close and reopen: the gap survives.
		seam.mu.Lock()
		seam.failAt = 0
		seam.mu.Unlock()
		closeTestJournal(t, j)
		reopened, openErr := Open(context.Background(), j.dir, Options{Now: testClock(now)})
		if openErr != nil || reopened == nil {
			t.Fatalf("case=reopen-failed code=%s", codeOf(t, openErr))
		}
		again, sumErr := reopened.Summary(context.Background(), 1)
		if sumErr != nil {
			t.Fatalf("case=summary-failed code=%s", codeOf(t, sumErr))
		}
		if again.Coverage == CoverageComplete {
			t.Fatal("case=prior-write-gap-erased")
		}
		closeTestJournal(t, reopened)
	})

	t.Run("an unreadable private directory still yields a usable memory journal", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
		parent := filepath.Join(t.TempDir(), "state")
		if err := os.MkdirAll(parent, 0o700); err != nil {
			t.Fatalf("case=fixture-parent-failed")
		}
		// A symlinked day directory cannot be a private real directory.
		target := filepath.Join(parent, "elsewhere")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatalf("case=fixture-target-failed")
		}
		link := filepath.Join(parent, "masking")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("case=fixture-symlink-failed")
		}
		j, err := Open(context.Background(), link, Options{Now: testClock(now)})
		if err != nil {
			t.Fatalf("case=permission-fault-returned-error code=%s", codeOf(t, err))
		}
		if j == nil {
			t.Fatal("case=permission-fault-returned-nil-journal")
		}
		summary, sumErr := j.Summary(context.Background(), 1)
		if sumErr != nil {
			t.Fatalf("case=summary-failed code=%s", codeOf(t, sumErr))
		}
		if summary.Coverage != CoverageUnavailable {
			t.Fatalf("case=permission-fault-coverage coverage=%s", summary.Coverage)
		}
		// Business calls still work and keep an in-memory record.
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		finishOne(t, j, p, now, "req-unavailable")
		page, listErr := j.List(context.Background(), Query{Limit: 5})
		if listErr != nil {
			t.Fatalf("case=list-failed code=%s", codeOf(t, listErr))
		}
		if len(page.Records) != 1 {
			t.Fatalf("case=memory-record-lost count=%d", len(page.Records))
		}
		closeTestJournal(t, j)
	})

	t.Run("invalid assembly and cancellation are construction errors", func(t *testing.T) {
		if j, err := Open(context.Background(), "relative/path", Options{}); j != nil || err == nil {
			t.Fatal("case=relative-path-accepted")
		}
		if j, err := Open(nil, filepath.Join(t.TempDir(), "masking"), Options{}); j != nil || err == nil {
			t.Fatal("case=nil-context-accepted")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if j, err := Open(ctx, filepath.Join(t.TempDir(), "masking"), Options{}); j != nil || err == nil {
			t.Fatal("case=canceled-open-accepted")
		}
	})
}

func TestJournalCloseDrainsAndProvesReadable(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{Now: testClock(now)})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	for i := 0; i < 40; i++ {
		finishOne(t, j, p, now, "req-drain-"+itoa(i))
	}
	closeTestJournal(t, j)

	// After shutdown the durable record is actually readable, not just
	// "closed": a real query reopens the private directory.
	page, err := j.List(context.Background(), Query{Limit: 200})
	if err != nil {
		t.Fatalf("case=post-close-list-failed code=%s", codeOf(t, err))
	}
	if len(page.Records) != 40 {
		t.Fatalf("case=post-close-record-count count=%d", len(page.Records))
	}
	files := fileWalk(t, j.dir)
	if _, ok := files[runMarkerName]; ok {
		t.Fatal("case=run-marker-survived-clean-close")
	}
}

func TestJournalDiskFormatIsStrict(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{Now: testClock(now)})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	finishOne(t, j, p, now, "req-strict")
	closeTestJournal(t, j)

	day := fileWalk(t, j.dir)
	var name string
	for candidate := range day {
		if _, ok := parseDayFileName(candidate); ok {
			name = candidate
		}
	}
	if name == "" {
		t.Fatal("case=day-file-missing")
	}
	raw := day[name]
	if !strings.Contains(string(raw), `"kind":"record"`) {
		t.Fatal("case=record-kind-missing")
	}
	// Corrupt one line and confirm the range becomes partial rather than
	// silently skipping it and reporting complete.
	corrupted := append([]byte("{\"v\":1,\"kind\":\"record\",\"record\":{\"id\":\"..\"}}\n"), raw...)
	if err := os.WriteFile(filepath.Join(j.dir, name), corrupted, 0o600); err != nil {
		t.Fatalf("case=corrupt-fixture-failed")
	}
	reopened, err := Open(context.Background(), j.dir, Options{Now: testClock(now)})
	if err != nil || reopened == nil {
		t.Fatalf("case=reopen-failed code=%s", codeOf(t, err))
	}
	summary, sumErr := reopened.Summary(context.Background(), 1)
	if sumErr != nil {
		t.Fatalf("case=summary-failed code=%s", codeOf(t, sumErr))
	}
	if summary.Coverage == CoverageComplete {
		t.Fatal("case=corrupt-line-claimed-complete")
	}
	page, listErr := reopened.List(context.Background(), Query{Limit: 10})
	if listErr != nil {
		t.Fatalf("case=list-failed code=%s", codeOf(t, listErr))
	}
	if len(page.Records) != 1 {
		t.Fatalf("case=valid-record-lost count=%d", len(page.Records))
	}
	closeTestJournal(t, reopened)
}

func TestJournalPrivatePermissions(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	j, dir := openTestJournal(t, Options{Now: testClock(now)})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	finishOne(t, j, p, now, "req-mode")
	closeTestJournal(t, j)

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("case=dir-stat-failed")
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("case=dir-mode mode=%#o", dirInfo.Mode().Perm())
	}
	seen := 0
	for name := range fileWalk(t, dir) {
		info, statErr := os.Stat(filepath.Join(dir, name))
		if statErr != nil {
			t.Fatalf("case=file-stat-failed")
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("case=file-mode mode=%#o", info.Mode().Perm())
		}
		seen++
	}
	if seen == 0 {
		t.Fatal("case=no-private-files")
	}
}
