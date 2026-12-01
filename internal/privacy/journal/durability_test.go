package journal

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/privacy"
)

// TestJournalTrimGapTimestampStatesTheRealBoundary pins the durable loss
// statement of an oversized day: it must be placed at the newest discarded
// observation, not at the day boundary, otherwise a window that starts later in
// the day would be reported partial for records it never covered.
func TestJournalTrimGapTimestampStatesTheRealBoundary(t *testing.T) {
	now := time.Date(2026, 10, 27, 18, 0, 0, 0, time.UTC)
	day := startOfDayUTC(now)
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("case=fixture-root-failed")
	}
	defer func() { _ = root.Close() }()
	fs := defaultFileSystem()
	// Three records: the oldest two will be discarded by the trim.
	stamps := []time.Time{
		day.Add(9 * time.Hour),
		day.Add(10 * time.Hour),
		day.Add(11 * time.Hour),
	}
	for i, at := range stamps {
		record := Record{
			ID:   "req-trim-" + itoa(i),
			Time: at,
		}
		line := diskLine{Version: diskLineVersion, Kind: lineKindRecord, Record: &record}
		if _, err := appendLine(root, fs, dayFileName(day), line); err != nil {
			t.Fatalf("case=fixture-write-failed index=%d", i)
		}
	}
	info, err := root.Lstat(dayFileName(day))
	if err != nil {
		t.Fatalf("case=fixture-stat-failed")
	}
	file := dayFile{name: dayFileName(day), day: day, size: info.Size()}
	// Choose a budget that keeps exactly the newest line: one line must fit in
	// the trim target and two must not.
	var lineSizes []int64
	for _, at := range stamps {
		record := Record{ID: "req-size-" + itoa(len(lineSizes)), Time: at}
		raw, marshalErr := json.Marshal(diskLine{Version: diskLineVersion, Kind: lineKindRecord, Record: &record})
		if marshalErr != nil {
			t.Fatalf("case=fixture-marshal-failed")
		}
		lineSizes = append(lineSizes, int64(len(raw))+1)
	}
	newestLine := lineSizes[len(lineSizes)-1]
	keepLimit := newestLine + 1 // fits, one more line would not
	budget := int64(float64(keepLimit+maxGapLineBytes) / 0.875)
	for budget < keepLimit+maxGapLineBytes {
		budget++
	}
	plan, ok, err := planTrim(root, fs, file, budget)
	if err != nil {
		t.Fatalf("case=trim-plan-failed code=%s", codeOf(t, err))
	}
	if !ok {
		t.Fatal("case=trim-plan-not-built")
	}
	if plan.dropped != 2 {
		t.Fatalf("case=trim-plan-count dropped=%d", plan.dropped)
	}
	var gap diskLine
	for _, raw := range strings.Split(strings.TrimSuffix(string(plan.content), "\n"), "\n") {
		line, ok := parseLine([]byte(raw))
		if !ok {
			t.Fatalf("case=trim-plan-line-unreadable")
		}
		if line.Kind == lineKindGap {
			gap = line
		}
	}
	if gap.At == nil {
		t.Fatal("case=trim-gap-missing")
	}
	if !gap.At.Equal(stamps[1]) {
		t.Fatalf("case=trim-gap-timestamp-wrong at=%s want=%s", gap.At, stamps[1])
	}
	if gap.Count != 2 {
		t.Fatalf("case=trim-gap-count-wrong count=%d", gap.Count)
	}
}

// TestJournalNewestDayStaysInsideTheByteBudget covers the hard byte cap for a
// single, still-growing UTC day: retention cannot stop at "one file remains", and
// discarding records to stay inside the budget must be stated durably and exactly
// rather than leaving silently missing rows with a complete coverage.
func TestJournalNewestDayStaysInsideTheByteBudget(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	const budget = int64(8 << 10)
	j, dir := openTestJournal(t, Options{Now: testClock(now), DiskBytes: budget})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	const written = 120
	for i := 0; i < written; i++ {
		finishOne(t, j, p, now, "req-cap-"+zeroPad(i))
	}
	// Close is the deterministic drain: it stops admission, drains every queued
	// write and joins the writer, so the disk reads below observe the settled
	// state instead of racing a fixed poll deadline.
	closeTestJournal(t, j)

	var dayBytes int64
	dayFilesSeen := 0
	for name, raw := range fileWalk(t, dir) {
		if _, ok := parseDayFileName(name); ok {
			dayFilesSeen++
			dayBytes += int64(len(raw))
		}
	}
	if dayFilesSeen != 1 {
		t.Fatalf("case=newest-day-files count=%d", dayFilesSeen)
	}
	if dayBytes > budget {
		t.Fatalf("case=same-day-budget-exceeded bytes=%d budget=%d", dayBytes, budget)
	}

	// The loss is explicit and cannot be mistaken for a complete window.
	summary, err := j.Summary(context.Background(), 1)
	if err != nil {
		t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
	}
	if summary.Dropped == 0 {
		t.Fatal("case=same-day-discard-hidden")
	}
	if summary.Coverage == CoverageComplete {
		t.Fatal("case=same-day-discard-claimed-complete")
	}
	if summary.RecordedRequests >= written {
		t.Fatalf("case=same-day-discard-did-not-happen count=%d", summary.RecordedRequests)
	}
	page, err := j.List(context.Background(), Query{Limit: maxPageLimit})
	if err != nil {
		t.Fatalf("case=list-failed code=%s", codeOf(t, err))
	}
	if page.Coverage == CoverageComplete {
		t.Fatal("case=trimmed-list-claimed-complete")
	}
	recorded := summary.RecordedRequests

	// Reopen: the durable loss statement survives, so a later run cannot report
	// the range as complete either.
	reopened, err := Open(context.Background(), dir, Options{Now: testClock(now), DiskBytes: budget})
	if err != nil || reopened == nil {
		t.Fatalf("case=reopen-failed code=%s", codeOf(t, err))
	}
	t.Cleanup(func() { closeTestJournal(t, reopened) })
	again, err := reopened.Summary(context.Background(), 1)
	if err != nil {
		t.Fatalf("case=reopen-summary-failed code=%s", codeOf(t, err))
	}
	if again.Coverage == CoverageComplete || again.Dropped == 0 {
		t.Fatalf("case=reopen-discard-erased coverage=%s dropped=%d", again.Coverage, again.Dropped)
	}
	if again.RecordedRequests != recorded {
		t.Fatalf("case=reopen-record-count-changed before=%d after=%d", recorded, again.RecordedRequests)
	}
}

// TestJournalClearFencesAfterFileGate pins the root cause of the resurrection
// race: the clear must own the file gate before it publishes the generation
// fence. If the fence were published first, a newer record could be written and
// retired from the overlay in that window and then deleted with the old files.
func TestJournalClearFencesAfterFileGate(t *testing.T) {
	now := time.Date(2026, 10, 27, 13, 30, 0, 0, time.UTC)
	j, dir := openTestJournal(t, Options{Now: testClock(now)})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	finishOne(t, j, p, now, "req-seed")
	waitFor(t, "seed-durable", func() bool {
		queued, inFlight, recent, gaps := j.drainState()
		return queued == 0 && inFlight == 0 && recent == 0 && gaps == 0
	})

	// Stand in for the writer holding the file gate on an earlier append.
	j.writeMu.Lock()
	cleared := make(chan error, 1)
	go func() { cleared <- j.Clear(context.Background()) }()
	waitFor(t, "clear-pending", func() bool {
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.clearing
	})
	j.mu.Lock()
	fencePublished := j.generation
	recentReset := len(j.recent)
	j.mu.Unlock()
	if fencePublished != 0 {
		t.Fatalf("case=generation-fenced-before-file-gate generation=%d", fencePublished)
	}
	if recentReset != 0 {
		t.Fatalf("case=memory-reset-before-file-gate records=%d", recentReset)
	}
	// The clear is waiting for the gate, not for a deadline: it must still be
	// blocked while the test holds it.
	select {
	case err := <-cleared:
		t.Fatalf("case=clear-ignored-file-gate err=%s", codeOf(t, err))
	case <-time.After(50 * time.Millisecond):
	}
	j.writeMu.Unlock()
	if err := <-cleared; err != nil {
		t.Fatalf("case=clear-failed code=%s", codeOf(t, err))
	}

	// New work after the clear is recorded under the new generation, on disk and
	// in the overlay, and the cleared record never comes back.
	meta := testMeta()
	meta.RequestID = "req-after-fence"
	ticket := j.Begin(meta, p.policy)
	prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
	ticket.Prepared(prep)
	ticket.Dispatched()
	prep.Close()
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true, DownstreamStatus: statusPtr(200)})
	waitFor(t, "post-fence-durable", func() bool {
		queued, inFlight, recent, gaps := j.drainState()
		return queued == 0 && inFlight == 0 && recent == 0 && gaps == 0
	})
	page, err := j.List(context.Background(), Query{Limit: 10})
	if err != nil {
		t.Fatalf("case=list-failed code=%s", codeOf(t, err))
	}
	if len(page.Records) != 1 || page.Records[0].ID != "req-after-fence" {
		t.Fatalf("case=post-fence-record-count count=%d", len(page.Records))
	}
	closeTestJournal(t, j)
	reopened, err := Open(context.Background(), dir, Options{Now: testClock(now)})
	if err != nil || reopened == nil {
		t.Fatalf("case=reopen-failed code=%s", codeOf(t, err))
	}
	defer closeTestJournal(t, reopened)
	again, err := reopened.List(context.Background(), Query{Limit: 10})
	if err != nil {
		t.Fatalf("case=reopen-list-failed code=%s", codeOf(t, err))
	}
	if len(again.Records) != 1 || again.Records[0].ID != "req-after-fence" {
		t.Fatalf("case=post-fence-record-not-durable count=%d", len(again.Records))
	}
}

// TestJournalClearGenerationOrdering proves the clear no longer deletes a record
// that a new-generation ticket finished while the clear held its fence: the
// writer waits the clear out, then writes the record, and the record survives a
// reopen on disk as well as in the overlay.
func TestJournalClearGenerationOrdering(t *testing.T) {
	now := time.Date(2026, 10, 27, 13, 0, 0, 0, time.UTC)
	gate := &readDirGate{}
	fs := defaultFileSystem()
	fs.readDir = gate.readDir
	j, dir := openTestJournal(t, Options{Now: testClock(now), fs: fs})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	finishOne(t, j, p, now, "req-before-clear")
	waitFor(t, "seed-record-durable", func() bool {
		queued, inFlight, recent, gaps := j.drainState()
		return queued == 0 && inFlight == 0 && recent == 0 && gaps == 0
	})

	// Block the clear after it took its fence but before it deletes files.
	gate.arm()
	cleared := make(chan error, 1)
	go func() { cleared <- j.Clear(context.Background()) }()
	gate.awaitEntered(t)

	// A new-generation request finishes during the clear. The business path must
	// not block, and the record must not be deleted with the clearing window.
	meta := testMeta()
	meta.RequestID = "req-during-clear"
	ticket := j.Begin(meta, p.policy)
	prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
	ticket.Prepared(prep)
	ticket.Dispatched()
	prep.Close()
	done := make(chan struct{})
	go func() {
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true, DownstreamStatus: statusPtr(200)})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("case=finish-blocked-on-clear")
	}
	gate.unlockGate()
	if err := <-cleared; err != nil {
		t.Fatalf("case=clear-failed code=%s", codeOf(t, err))
	}

	waitFor(t, "post-clear-write", func() bool {
		queued, inFlight, recent, gaps := j.drainState()
		return queued == 0 && inFlight == 0 && recent == 0 && gaps == 0
	})
	found := false
	page, err := j.List(context.Background(), Query{Limit: 50})
	if err != nil {
		t.Fatalf("case=list-failed code=%s", codeOf(t, err))
	}
	for _, record := range page.Records {
		if record.ID == "req-before-clear" {
			t.Fatal("cleared record resurrected")
		}
		if record.ID == "req-during-clear" {
			found = true
			if !record.PayloadAvailable {
				t.Fatal("case=during-clear-record-lost-its-detail")
			}
		}
	}
	if !found {
		t.Fatal("case=record-finished-during-clear-lost")
	}
	closeTestJournal(t, j)

	// It is durable, not only in the overlay.
	reopened, err := Open(context.Background(), dir, Options{Now: testClock(now)})
	if err != nil || reopened == nil {
		t.Fatalf("case=reopen-failed code=%s", codeOf(t, err))
	}
	defer closeTestJournal(t, reopened)
	again, err := reopened.Get(context.Background(), "req-during-clear")
	if err != nil {
		t.Fatalf("case=reopen-record-missing code=%s", codeOf(t, err))
	}
	if again.Counts.Masked == 0 {
		t.Fatal("case=reopen-record-empty")
	}
}

// readDirGate blocks one readDir call so the clear's post-fence window is
// deterministic rather than timed.
type readDirGate struct {
	mu      sync.Mutex
	armed   bool
	entered chan struct{}
	release chan struct{}
}

func (g *readDirGate) arm() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.armed = true
	g.entered = make(chan struct{})
	g.release = make(chan struct{})
}

func (g *readDirGate) awaitEntered(t *testing.T) {
	t.Helper()
	g.mu.Lock()
	entered := g.entered
	g.mu.Unlock()
	if entered == nil {
		t.Fatal("case=read-dir-gate-not-armed")
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("case=read-dir-gate-not-entered")
	}
}

func (g *readDirGate) unlockGate() {
	g.mu.Lock()
	release := g.release
	g.mu.Unlock()
	if release == nil {
		return
	}
	select {
	case <-release:
	default:
		close(release)
	}
}

func (g *readDirGate) readDir(root *os.Root) ([]os.DirEntry, error) {
	g.mu.Lock()
	armed := g.armed
	entered, release := g.entered, g.release
	if armed {
		g.armed = false
	}
	g.mu.Unlock()
	if armed {
		close(entered)
		<-release
	}
	return readRootDir(root)
}

// TestJournalCloseIsPermanent covers shutdown admission: once Close starts, a
// later Finish is never queued to a stopped writer, and a timed-out join does not
// reopen admission. The loss is counted instead of vanishing.
func TestJournalCloseIsPermanent(t *testing.T) {
	now := time.Date(2026, 10, 27, 14, 0, 0, 0, time.UTC)
	block := &writeGate{}
	fs := defaultFileSystem()
	fs.write = block.write
	j, dir := openTestJournal(t, Options{Now: testClock(now), fs: fs})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	block.arm()
	finishOne(t, j, p, now, "req-in-drain")
	block.awaitEntered(t)

	// A close with an expired deadline cannot join the stuck writer.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := j.Close(ctx); err == nil {
		t.Fatal("case=timed-out-close-claimed-success")
	}
	j.mu.Lock()
	closing := j.closing
	j.mu.Unlock()
	if !closing {
		t.Fatal("case=shutdown-admission-reopened")
	}

	// A request that finishes after the timed-out close is a counted loss, not a
	// queued job for a writer that is about to stop.
	meta := testMeta()
	meta.RequestID = "req-after-close"
	ticket := j.Begin(meta, p.policy)
	prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
	ticket.Prepared(prep)
	ticket.Dispatched()
	prep.Close()
	before := droppedCount(t, j)
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true, DownstreamStatus: statusPtr(200)})
	after := droppedCount(t, j)
	if after <= before {
		t.Fatal("case=post-shutdown-loss-not-counted")
	}
	if _, err := j.Payload(context.Background(), "req-after-close"); err == nil {
		t.Fatal("case=post-shutdown-detail-kept")
	}
	block.unblock()
	closeTestJournal(t, j)

	// Reopen: the drained record is durable and the dropped one is not silently
	// reported as recorded.
	reopened, err := Open(context.Background(), dir, Options{Now: testClock(now)})
	if err != nil || reopened == nil {
		t.Fatalf("case=reopen-failed code=%s", codeOf(t, err))
	}
	defer closeTestJournal(t, reopened)
	page, err := reopened.List(context.Background(), Query{Limit: 10})
	if err != nil {
		t.Fatalf("case=list-failed code=%s", codeOf(t, err))
	}
	summary, err := reopened.Summary(context.Background(), 1)
	if err != nil {
		t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
	}
	for _, record := range page.Records {
		if record.ID == "req-after-close" {
			t.Fatal("case=post-shutdown-record-persisted")
		}
	}
	if summary.Coverage == CoverageComplete && summary.Dropped == 0 {
		// The shutdown loss was the only gap of this segment; it must be visible
		// either as a count or as partial coverage.
		t.Fatal("case=shutdown-loss-erased")
	}
}

// TestJournalFinishAfterCleanCloseStaysOffDisk covers the last shutdown window:
// a summary that finishes after a clean close cannot be written as a record, so
// it is counted in memory. The callback must not perform disk I/O — the round-1
// contract withdrew the durable clean proof with a synchronous marker rewrite,
// which violates the non-blocking request path. The record was never admitted
// (Begin observed closing), so it is not part of the durable segment; the
// admitted case keeps its marker and is covered by
// TestJournalFinalizeRetainsProofForAdmittedLateFinish.
func TestJournalFinishAfterCleanCloseStaysOffDisk(t *testing.T) {
	now := time.Date(2026, 10, 27, 14, 30, 0, 0, time.UTC)
	gate := &writeGate{}
	fs := defaultFileSystem()
	fs.write = gate.write
	j, dir := openTestJournal(t, Options{Now: testClock(now), fs: fs})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	finishOne(t, j, p, now, "req-before-shutdown")
	closeTestJournal(t, j)
	if _, ok := fileWalk(t, dir)[runMarkerName]; ok {
		t.Fatal("case=fixture-clean-close-marker-left")
	}

	// The late completion happens after the journal proved a clean shutdown.
	meta := testMeta()
	meta.RequestID = "req-after-shutdown"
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
		t.Fatal("case=finish-blocked-after-close")
	}
	select {
	case <-gate.entered:
		t.Fatal("case=finish-wrote-to-disk")
	default:
	}
	if after := droppedCount(t, j); after == 0 {
		t.Fatal("case=post-close-finish-not-counted")
	}
	if _, err := j.Payload(context.Background(), "req-after-shutdown"); err == nil {
		t.Fatal("case=post-close-finish-kept-detail")
	}
	if _, ok := fileWalk(t, dir)[runMarkerName]; ok {
		t.Fatal("case=post-close-finish-wrote-marker")
	}

	// Reopen: the late record was never admitted and never persisted. This test
	// makes no claim that its in-memory loss count is durable.
	reopened, err := Open(context.Background(), dir, Options{Now: testClock(now.Add(time.Hour))})
	if err != nil || reopened == nil {
		t.Fatalf("case=reopen-failed code=%s", codeOf(t, err))
	}
	defer closeTestJournal(t, reopened)
	summary, err := reopened.Summary(context.Background(), 1)
	if err != nil {
		t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
	}
	if summary.RecordedRequests != 1 {
		t.Fatalf("case=pre-close-record-count count=%d", summary.RecordedRequests)
	}
	for _, record := range mustList(t, reopened).Records {
		if record.ID == "req-after-shutdown" {
			t.Fatal("case=post-close-record-persisted")
		}
	}
}

func mustList(t *testing.T, j *Journal) Page {
	t.Helper()
	page, err := j.List(context.Background(), Query{Limit: 10})
	if err != nil {
		t.Fatalf("case=list-failed code=%s", codeOf(t, err))
	}
	return page
}

func droppedCount(t *testing.T, j *Journal) uint64 {
	t.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.dropped
}

// writeGate blocks one write until unblock() so shutdown timing is deterministic.
type writeGate struct {
	mu      sync.Mutex
	armed   bool
	entered chan struct{}
	release chan struct{}
}

func (g *writeGate) arm() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.armed = true
	g.entered = make(chan struct{})
	g.release = make(chan struct{})
}

func (g *writeGate) write(file *os.File, data []byte) (int, error) {
	g.mu.Lock()
	armed := g.armed
	entered, release := g.entered, g.release
	if armed {
		g.armed = false
	}
	g.mu.Unlock()
	if armed {
		close(entered)
		<-release
	}
	return file.Write(data)
}

func (g *writeGate) awaitEntered(t *testing.T) {
	t.Helper()
	g.mu.Lock()
	entered := g.entered
	g.mu.Unlock()
	if entered == nil {
		t.Fatal("case=write-gate-not-armed")
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("case=write-gate-not-entered")
	}
}

func (g *writeGate) unblock() {
	g.mu.Lock()
	release := g.release
	g.mu.Unlock()
	if release == nil {
		return
	}
	select {
	case <-release:
	default:
		close(release)
	}
}

// TestJournalPendingGapsAreAllRetained covers the pending gap queue: a failure
// keeps every pending statement (not only the failing one), and recovery writes
// them all before any clean-close proof is published.
func TestJournalPendingGapsAreAllRetained(t *testing.T) {
	now := time.Date(2026, 10, 27, 15, 0, 0, 0, time.UTC)
	seam := &failWrites{}
	fs := defaultFileSystem()
	fs.write = seam.write
	j, err := Open(context.Background(), filepath.Join(t.TempDir(), "masking"), Options{
		Now: testClock(now), fs: fs,
	})
	if err != nil || j == nil {
		t.Fatalf("case=open-failed code=%s", codeOf(t, err))
	}
	// Three queued losses, then a writer that cannot append.
	j.mu.Lock()
	j.addPendingGapLocked(gapLine(now, gapDropped, 1))
	j.addPendingGapLocked(gapLine(now, gapDropped, 2))
	j.addPendingGapLocked(gapLine(now, gapWriteFailed, 3))
	j.mu.Unlock()
	seam.mu.Lock()
	seam.failAt = seam.calls + 1
	seam.mu.Unlock()
	j.writeMu.Lock()
	err = j.flushPendingGaps()
	j.writeMu.Unlock()
	if err == nil {
		t.Fatal("case=failed-gap-write-claimed-success")
	}
	j.mu.Lock()
	pending := len(j.pendingGap)
	total := uint64(0)
	for _, gap := range j.pendingGap {
		total += gap.Count
	}
	j.mu.Unlock()
	if pending != 3 || total != 6 {
		t.Fatalf("case=pending-gaps-dropped pending=%d total=%d", pending, total)
	}
	// Recovery writes all of them; nothing is left for the clean-close proof to
	// publish over.
	seam.mu.Lock()
	seam.failAt = 0
	seam.mu.Unlock()
	j.writeMu.Lock()
	if err := j.flushPendingGaps(); err != nil {
		j.writeMu.Unlock()
		t.Fatalf("case=gap-recovery-failed code=%s", codeOf(t, err))
	}
	j.writeMu.Unlock()
	j.mu.Lock()
	pending = len(j.pendingGap)
	j.mu.Unlock()
	if pending != 0 {
		t.Fatalf("case=pending-gaps-not-cleared pending=%d", pending)
	}
	closeTestJournal(t, j)
	summary, err := j.Summary(context.Background(), 1)
	if err != nil {
		t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
	}
	if summary.Dropped != 6 {
		t.Fatalf("case=recovered-gap-count count=%d", summary.Dropped)
	}
}

// TestJournalUncleanGapWriteFailure covers startup: an unclean marker plus a
// failing gap write must not replace the marker (which would erase the only proof
// of the crash). If it did, a later clean close would erase the segment and a
// reopened journal would claim complete coverage of a lost run.
func TestJournalUncleanGapWriteFailure(t *testing.T) {
	now := time.Date(2026, 10, 27, 16, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "masking")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("case=fixture-dir-failed")
	}
	if err := os.WriteFile(filepath.Join(dir, runMarkerName), []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatalf("case=fixture-marker-failed")
	}
	// Only the startup gap append fails; everything else on this fixture works,
	// so the hypothesis "the marker was already replaced" would be observable.
	// Only the first write (the unclean gap) fails; every later write works, so
	// the hypothesis "the marker was already replaced" is observable.
	seam := &failWrites{only: 1}
	fs := defaultFileSystem()
	fs.write = seam.write
	first, err := Open(context.Background(), dir, Options{Now: testClock(now), fs: fs})
	if err != nil || first == nil {
		t.Fatalf("case=open-failed code=%s", codeOf(t, err))
	}
	if coverageOf(t, first) == CoverageComplete {
		t.Fatal("case=unclean-gap-failure-claimed-complete")
	}
	if _, ok := fileWalk(t, dir)[runMarkerName]; !ok {
		t.Fatal("case=unclean-marker-erased-by-failed-gap")
	}
	closeTestJournal(t, first)

	// A recovery run records a request and closes cleanly.
	second, err := Open(context.Background(), dir, Options{Now: testClock(now.Add(time.Minute))})
	if err != nil || second == nil {
		t.Fatalf("case=recovery-open-failed code=%s", codeOf(t, err))
	}
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	finishOne(t, second, p, now.Add(time.Minute), "req-after-unclean-gap-failure")
	closeTestJournal(t, second)

	// The crash segment is still unproven: the failed gap plus the clean close of
	// the recovery run must not add up to complete coverage.
	third, err := Open(context.Background(), dir, Options{Now: testClock(now.Add(2 * time.Minute))})
	if err != nil || third == nil {
		t.Fatalf("case=reopen-failed code=%s", codeOf(t, err))
	}
	defer closeTestJournal(t, third)
	summary, err := third.Summary(context.Background(), 2)
	if err != nil {
		t.Fatalf("case=summary-failed code=%s", codeOf(t, err))
	}
	if summary.Coverage != CoveragePartial || summary.Dropped == 0 {
		t.Fatalf("case=unclean-gap-lost coverage=%s dropped=%d", summary.Coverage, summary.Dropped)
	}
	if summary.RecordedRequests != 1 {
		t.Fatalf("case=recovery-record-lost count=%d", summary.RecordedRequests)
	}
}
