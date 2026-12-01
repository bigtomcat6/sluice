package journal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sluice/internal/platform"
	"sluice/internal/privacy"
)

// Journal is one Core instance's masking record. It owns one writer goroutine
// and one ordered packer goroutine (there is no unbounded background work), a
// bounded non-blocking queue, the bounded in-memory detail store and the durable
// UTC-day summary files.
//
// Lock order: mu is a short state lock for records/details/generation and is
// never held across disk I/O; writeMu serializes the actual file work between
// the writer goroutine and Clear; diskMu guards root lifetime and lets a query
// observe a consistent history while Close is allowed to finish.
type Journal struct {
	opts options
	dir  string

	root *os.Root
	fs   *fileSystem

	mu             sync.Mutex
	details        *detailStore
	recent         []Record
	generation     uint64
	dropped        uint64
	partial        bool
	diskFailed     bool
	lastDay        time.Time
	evictedThrough time.Time
	evictedCount   uint64
	clearedAt      time.Time
	pendingGap     []diskLine
	daySizes       map[string]int64
	diskBytes      int64
	tailBroken     map[string]bool
	// inFlight counts the writer's current unit of durable work so a caller
	// (and a test) can observe a true drain rather than a moment between two
	// steps of the same unit.
	inFlight int
	// inflightBytes covers open tickets and raw detail owned by the queue or
	// active packer. Published, compressed detail has its own separate budget.
	inflightBytes int64

	queue  chan job
	stop   chan struct{}
	closed bool
	// closing stops new durable work while the writer drains. It is permanent
	// once set: a shutdown can never reopen admission, even if the join timed
	// out and the writer is still finishing its bounded remaining work.
	closing bool
	// active counts admitted requests that have not settled. Admission happens
	// only in Begin while the journal is open, so this is bounded by the real
	// in-flight requests rather than by ticket history. The clean-close proof is
	// published only when it reaches zero, so a completion of an admitted request
	// can never be erased by a marker removed too early.
	active int
	// proofDecided is set together with closed, after the writer has joined and
	// while mu is held. From that point a late Finish may only count its loss in
	// memory: it can never append a gap that no writer will persist, and it
	// cannot invalidate a decision that already observed every admitted request.
	proofDecided bool
	// clearing is set while a clear owns the file gate. The writer waits on
	// clearCond before touching writeMu instead of racing the clear, so a record
	// finished during the clear is written after the deletion, never deleted.
	clearing bool

	clearCond *sync.Cond

	writeMu sync.Mutex
	diskMu  sync.RWMutex

	closeOnce  sync.Once
	writerDone chan struct{}
	packerDone chan struct{}
	packWake   chan struct{}
	closeErr   error

	now    func() time.Time
	unique uint64
}

// job is one durable unit. A record job also carries the in-memory overlay ID
// so a successful append can retire it.
type job struct {
	gen      uint64
	day      time.Time
	line     diskLine
	recordID string
}

// Open assembles one journal over dir. An operational disk failure (missing
// object, permissions, unreadable state) returns a usable in-memory journal
// with nil error and unavailable coverage; only invalid assembly and a canceled
// context return nil, error, because only then can Core not run at all.
func Open(ctx context.Context, dir string, opts Options) (*Journal, error) {
	if ctx == nil {
		return nil, ErrCanceled
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, ErrTimeout
		}
		return nil, ErrCanceled
	}
	if strings.TrimSpace(dir) == "" || strings.ContainsRune(dir, 0) ||
		filepath.Clean(dir) == "." || !filepath.IsAbs(dir) {
		return nil, &Error{Code: CodeInvalidAssembly}
	}
	normalized := opts.normalize()
	j := &Journal{
		opts:       normalized,
		dir:        dir,
		fs:         mergeFileSystem(normalized.fs),
		details:    newDetailStore(&normalized),
		queue:      make(chan job, normalized.queueCapacity),
		stop:       make(chan struct{}),
		writerDone: make(chan struct{}),
		packerDone: make(chan struct{}),
		packWake:   make(chan struct{}, 1),
		now:        normalized.now,
		daySizes:   make(map[string]int64),
		tailBroken: make(map[string]bool),
	}
	j.clearCond = sync.NewCond(&j.mu)
	j.details.onPendingRelease = j.releaseInflightLocked
	// The packer is the journal's second and only other long-lived goroutine.
	// It exists even when the disk is unavailable: completed detail compression
	// is memory work and the in-memory summary must remain usable.
	go j.packLoop()
	if err := j.openDisk(dir); err != nil {
		// Operational unavailability is still a live journal: memory summaries
		// stay usable and every query reports unavailable coverage.
		if j.root != nil {
			_ = j.root.Close()
			j.root = nil
		}
		j.partial = true
		j.diskFailed = true
		close(j.writerDone)
		return j, nil
	}
	go j.writeLoop()
	return j, nil
}

// openDisk pins the private directory, detects a previous unclean run, records
// the resulting gap and prunes retention. It reports any operational failure.
func (j *Journal) openDisk(dir string) error {
	if err := platform.EnsurePrivateDir(dir); err != nil {
		return err
	}
	root, err := j.fs.openRoot(dir)
	if err != nil {
		return err
	}
	info, statErr := root.Stat(".")
	if statErr != nil || !info.IsDir() {
		_ = root.Close()
		return ErrUnavailable
	}
	if err := platform.VerifyPrivateDir(dir); err != nil {
		_ = root.Close()
		return err
	}
	j.root = root
	now := j.now().UTC()

	if clearedAt, ok := j.readClearedMarker(); ok {
		j.clearedAt = clearedAt
	}
	if through, count, ok := j.readEvictionMarker(); ok {
		j.evictedThrough = through
		j.evictedCount = count
	}
	unclean, markerErr := runMarkerExists(root)
	if markerErr != nil {
		j.partial = true
	}
	if unclean {
		// The previous process did not reach a durable clean close. Record the
		// gap durably before the new run marker, so a later transient recovery
		// can never turn this segment back into complete coverage. If the gap
		// itself cannot be written, the marker stays in place: replacing it
		// would erase the only durable proof of the crash.
		j.partial = true
		if gapErr := j.appendGap(now, gapUnclean, 1); gapErr != nil {
			return gapErr
		}
	}
	if err := writeRunMarker(root, j.fs, now); err != nil {
		j.partial = true
		return err
	}
	if err := j.fs.syncDir(root); err != nil {
		j.partial = true
		return err
	}
	files, err := dayFiles(root, j.fs)
	if err != nil {
		j.partial = true
		return err
	}
	total := int64(0)
	for _, file := range files {
		j.daySizes[file.name] = file.size
		total += file.size
	}
	j.diskBytes = total
	if len(files) > 0 {
		j.lastDay = files[0].day
		if files[0].day.After(startOfDayUTC(now)) {
			// The newest retained segment is in the future relative to the
			// clock, so a monotonic range cannot be stated.
			j.partial = true
			_ = j.appendGap(now, gapClock, 1)
		}
	}
	j.prune(now)
	if j.fs.syncDir(root) != nil {
		j.partial = true
	}
	return nil
}

// withRoot runs fn with a pinned private root while holding the shared disk
// lock, so a concurrent Close cannot close the handle underneath a reader. A
// closed journal still allows a read-only verification of its durable files:
// it reopens the same private directory for the call and closes it again. That
// is what lets shutdown prove the data is readable instead of only reporting a
// successful close.
func (j *Journal) withRoot(fn func(*os.Root) error) error {
	j.diskMu.RLock()
	defer j.diskMu.RUnlock()
	j.mu.Lock()
	root := j.root
	closed := j.closed
	dir := j.dir
	j.mu.Unlock()
	if root != nil {
		return fn(root)
	}
	if !closed || dir == "" {
		return ErrUnavailable
	}
	if err := platform.VerifyPrivateDir(dir); err != nil {
		return ErrUnavailable
	}
	reopened, err := j.fs.openRoot(dir)
	if err != nil {
		return ErrUnavailable
	}
	defer func() { _ = reopened.Close() }()
	return fn(reopened)
}

// appendGap writes one durable gap statement. It is called before the writer
// starts during Open, or by the writer/finalize while writeMu is held.
func (j *Journal) appendGap(at time.Time, reason string, count uint64) error {
	day := startOfDayUTC(j.now())
	name := dayFileName(day)
	utc := at.UTC()
	line := diskLine{Version: diskLineVersion, Kind: lineKindGap, At: &utc, Reason: reason, Count: count}
	var size int64
	err := j.withRoot(func(root *os.Root) error {
		var writeErr error
		size, writeErr = appendLine(root, j.fs, name, line)
		return writeErr
	})
	if err != nil {
		j.mu.Lock()
		j.partial = true
		j.mu.Unlock()
		return err
	}
	j.mu.Lock()
	j.daySizes[name] += size
	j.diskBytes += size
	j.mu.Unlock()
	return nil
}

// Begin freezes one request's allowlisted summary fields. Only the fields the
// design permits are copied: never BaseURL, a full session identifier, an
// arbitrary header or any request content. The ticket keeps no Prepared, lease,
// store or restorer pointer.
//
// Begin is the only admission point and performs no disk work. An admitted
// request is counted until its single Finish settles, so shutdown can tell a real
// in-flight request from a finished one without keeping a ticket registry.
func (j *Journal) Begin(meta privacy.RequestMeta, p privacy.Policy) *Ticket {
	if j == nil {
		return &Ticket{}
	}
	j.mu.Lock()
	generation := j.generation
	j.unique++
	unique := j.unique
	// An admitted request is tracked only while this instance still owns its
	// durable fate. A cleared generation or a shutting-down instance settles it
	// immediately, so the count is bounded by real open requests.
	admitted := !j.closing && !j.closed
	if admitted {
		j.active++
	}
	started := meta.StartedAt.UTC()
	fallback := j.now().UTC()
	j.mu.Unlock()

	if started.IsZero() {
		started = fallback
	}
	record := Record{
		ID:             safeRecordID(meta.RequestID, func() uint64 { return unique }),
		Time:           started,
		Link:           safeFilter(meta.LinkID),
		Provider:       safeFilter(meta.ProviderID),
		Model:          safeFilter(meta.PublicModel),
		Session:        safeSession(meta.SessionHMAC),
		Agent:          safeAgent(meta.Agent),
		PolicyRevision: safeFilter(p.Revision()),
	}
	if identity := p.ModelArtifact(); identity != (privacy.ModelIdentity{}) {
		copied := identity
		record.ModelArtifact = &copied
	}
	return &Ticket{j: j, gen: generation, base: record, admitted: admitted}
}

// Ticket is one in-flight request's journal handle. Its methods are idempotent
// and every one after Finish is a no-op.
//
// entry is the single owned copy of this request's bounded sensitive detail
// (masked body, fragments and originals) plus its bookkeeping. It is charged
// once against the in-flight budget; at Finish it is handed off with that
// reservation until the packer can publish the compressed representation.
type Ticket struct {
	j   *Journal
	gen uint64
	// admitted reports whether Begin counted this ticket in the journal's active
	// set. Exactly one settle clears it.
	admitted bool

	mu         sync.Mutex
	base       Record
	counts     Counts
	agg        recordAgg
	values     []privacy.Hit
	extra      int
	truncated  bool
	entry      *detailEntry
	ownedBytes int64
	prepared   bool
	masking    *int64
	wait       *int64
	reused     int
	reusedBy   privacy.ModelIdentity
	actualBy   privacy.ModelIdentity
	dispatched bool
	finished   bool
}

// Prepared copies the bounded detail synchronously, while the Prepared value is
// still open. Eligibility is decided first: a request with no accounting hit
// copies no body and no capture at all. It keeps only owned copies: no Prepared,
// lease, restorer or store pointer survives, and no entire session lifetime is
// retained.
//
// The totals and the bounded aggregation are derived here, from the complete hit
// list, so the ticket never has to retain every hit row for the final summary.
func (t *Ticket) Prepared(prep *privacy.Prepared) {
	t.preparedValue(privacy.RequestMeta{}, prep, false)
}

// PreparedAttempt replaces the bounded final-preparation detail of one logical
// request. The dispatcher calls it only after the preceding attempt and its
// relay have finished. Earlier sends remain in Outcome.DispatchAttempted and in
// durable attempt metadata; hit counts and sensitive detail describe this target.
func (t *Ticket) PreparedAttempt(meta privacy.RequestMeta, prep *privacy.Prepared) {
	t.preparedValue(meta, prep, true)
}

func (t *Ticket) preparedValue(meta privacy.RequestMeta, prep *privacy.Prepared, attempt bool) {
	if t == nil || t.j == nil || prep == nil {
		return
	}
	stats := prep.Stats()
	hits := prep.Hits()

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.finished || t.prepared && !attempt {
		return
	}
	if attempt {
		if t.entry != nil {
			t.entry.release()
			t.entry = nil
		}
		t.j.settleInflight(t.ownedBytes, 0)
		t.ownedBytes = 0
		t.counts, t.agg = Counts{}, recordAgg{}
		t.values, t.extra, t.truncated = nil, 0, false
		t.reused, t.reusedBy = 0, privacy.ModelIdentity{}
		t.actualBy = privacy.ModelIdentity{}
		t.dispatched = false
		t.base.Provider, t.base.Model = safeFilter(meta.ProviderID), safeFilter(meta.PublicModel)
	}
	t.prepared = true
	// A measured zero stays 0; an unsampled phase stays null.
	masking := stats.Masking.Microseconds()
	wait := stats.ModelWait.Microseconds()
	t.masking = &masking
	t.wait = &wait
	t.reused, t.reusedBy = stats.ReusedTexts, stats.ReusedModel
	t.actualBy = stats.ActualModelArtifact

	counts, entries := countFromHits(hits)
	if len(entries) == 0 {
		// Disabled policy, local-provider exception, no hit, or a failure: no
		// request content is copied into the detail budget.
		return
	}
	t.counts = counts
	t.agg = aggregateHits(entries)
	bounded := t.base
	bounded.agg = t.agg
	bounded.Counts = counts
	bounded.Values = entries
	boundRecordValues(&bounded)
	t.values, t.extra, t.truncated = bounded.Values, bounded.ExtraValues, bounded.Truncated

	// Requests with media or encrypted reasoning keep the hit summary only.
	// Do not reserve space for or copy their body, snippets or originals.
	if prep.DiagnosticSummaryOnly() {
		return
	}

	// Only a request that may replace a value on the wire has an external body
	// worth copying; a block-only decision never dispatches.
	var wantBody bool
	for _, hit := range entries {
		if hit.Action == actionMask || hit.Action == actionWarn {
			wantBody = true
			break
		}
	}
	if !wantBody {
		return
	}

	// Reserve the pessimistic upper bound of one entry (bookkeeping, the body
	// cap, the originals and the bounded fragments) from the single shared
	// budget. A grant that cannot even cover the bookkeeping owns nothing at all,
	// so no copy is ever charged as zero.
	capture := prep.Capture()
	captureSize := captureCharge(capture)
	want := detailEntryOverhead + t.j.opts.maxBodyBytes + captureSize + maxSnipReserve
	granted := t.j.reserveInflight(want)
	if granted <= detailEntryOverhead {
		t.j.settleInflight(granted, 0)
		return
	}

	// Fill one owned entry in a fixed priority (bookkeeping, body, originals,
	// fragments) inside the granted allowance, then settle to what it actually
	// holds. This entry is the only copy: Finish transfers it to the store.
	entry := &detailEntry{}
	allowance := granted - detailEntryOverhead
	bodyLimit := allowance
	if bodyLimit > t.j.opts.maxBodyBytes {
		bodyLimit = t.j.opts.maxBodyBytes
	}
	if bodyLimit > 0 {
		if body, ok := prep.BodyBounded(int(bodyLimit)); ok {
			entry.body = body
		}
	}
	allowance -= int64(len(entry.body))
	if captureSize > 0 && captureSize <= allowance {
		if clone, ok := capture.Clone(capture.SizeBytes()); ok && clone.SizeBytes() > 0 {
			entry.capture = clone
			entry.hasCapture = true
			allowance -= captureCharge(clone)
		}
	}
	if allowance > 0 && len(entry.body) > 0 {
		entry.snips = snipsFromBounded(entry.body, t.values, allowance)
	}
	entry.bytes = detailSize(entry)
	t.entry = entry
	t.ownedBytes = entry.bytes
	t.j.settleInflight(granted, t.ownedBytes)
}

// maxSnipReserve is the pessimistic fragment allowance reserved while a body is
// sized: every fragment the record may keep, with its ID (bounded like a record
// ID) and bookkeeping.
const maxSnipReserve = int64(maxSnipsPerRecord) * (maxSnipBytes + maxRecordIDBytes + detailSnipOverhead)

// Dispatched marks that the actual upstream RoundTrip is about to be called. It
// does not claim the provider received anything; it only lets the final body
// become available as an attempted external payload.
func (t *Ticket) Dispatched() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.finished {
		return
	}
	t.dispatched = true
}

// Finish records the single final summary. Repeated calls are ignored, so a
// request cannot produce two lines or double-count its totals.
//
// It performs no disk work on any path: the ticket's bounded copy is handed to
// the journal under its state lock, and the summary queues for the writer
// independently of any pending body compression. That holds
// for a closed, closing or cleared journal too; shutdown owns the durable
// uncertainty, so a late completion can never block the request thread on a disk.
func (t *Ticket) Finish(outcome Outcome) {
	if t == nil || t.j == nil {
		return
	}
	t.mu.Lock()
	if t.finished {
		t.mu.Unlock()
		return
	}
	t.finished = true
	record := t.base
	record.Time = outcome.FinishedAt.UTC()
	if record.Time.IsZero() {
		record.Time = t.j.now().UTC()
	}
	record.ErrorCode = safeErrorCode(outcome.ErrorCode)
	record.DispatchAttempted = outcome.DispatchAttempted
	record.UpstreamStatus = safeStatus(outcome.UpstreamStatus)
	record.DownstreamStatus = safeStatus(outcome.DownstreamStatus)
	record.MaskingUS = t.masking
	record.ModelWaitUS = t.wait
	record.ReusedTexts = t.reused
	if t.reused > 0 && t.reusedBy != (privacy.ModelIdentity{}) {
		reusedBy := t.reusedBy
		record.ReusedModelArtifact = &reusedBy
	}
	if t.actualBy != (privacy.ModelIdentity{}) {
		actualBy := t.actualBy
		record.ActualModelArtifact = &actualBy
	}

	// Totals and the bounded aggregation were computed from every hit when the
	// ticket was prepared; only the detail rows are cut at 256.
	record.Counts = t.counts
	record.Counts.Restored = restoredTotal(outcome.Restored)
	record.agg = t.agg
	record.ExtraValues = t.extra
	record.Truncated = t.truncated
	record.Values = t.values

	// Only a request that actually attempted the upstream call with a replaced
	// value has an external body worth keeping. The ticket's owned entry is the
	// only copy and it is transferred, never duplicated.
	var detail *detailEntry
	if t.entry != nil {
		if t.dispatched && len(t.values) > 0 {
			detail = t.entry
			// Only an attempted upstream call may expose an external body. The
			// entry was copied before dispatch, so its record identity and the
			// dispatch flag are stamped at the single ownership transfer.
			detail.recordID = record.ID
			detail.dispatched = true
		} else {
			detail = t.entry
			detail.release()
			detail = nil
		}
	}
	owned := t.ownedBytes
	admitted := t.admitted
	t.admitted = false

	// The ticket drops its own references; the journal owns the payload now. No
	// Prepared, lease or restorer survives this point.
	t.entry = nil
	t.ownedBytes = 0
	t.agg = recordAgg{}
	t.values = nil
	t.masking = nil
	t.wait = nil
	t.reused, t.reusedBy = 0, privacy.ModelIdentity{}
	t.actualBy = privacy.ModelIdentity{}
	t.dispatched = false
	t.mu.Unlock()

	t.j.finish(t.gen, record, detail, owned, admitted)
}

// settleActive records that one admitted request has settled. It is called
// exactly once from Finish, under the state lock that also publishes the record.
func (j *Journal) settleActiveLocked() {
	if j.active > 0 {
		j.active--
	}
}

// reserveInflight atomically claims up to want bytes of the in-flight detail
// budget. It returns the bytes actually granted, which may be zero when open
// tickets already fill that bound. Completed stored details are a separate
// budget and never reduce this allowance.
func (j *Journal) reserveInflight(want int64) int64 {
	if want <= 0 {
		return 0
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closing || j.closed {
		return 0
	}
	limit := j.opts.inflightBytes
	available := limit - j.inflightBytes
	if available <= 0 {
		return 0
	}
	if want > available {
		want = available
	}
	j.inflightBytes += want
	return want
}

// settleInflight replaces a reservation with the real owned size.
func (j *Journal) settleInflight(granted, actual int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.inflightBytes -= granted
	if actual > 0 {
		j.inflightBytes += actual
	}
	if j.inflightBytes < 0 {
		j.inflightBytes = 0
	}
}

// finish publishes one finalized record: bounded memory first, then a
// non-blocking durable write. The business path never waits for the disk, and no
// path here performs disk I/O — including a closed, closing or cleared journal.
//
// Publication (summary, day bucket and detail FIFO position)
// happens synchronously under this one state lock. Only after that is the entry
// handed to the single packer; a large or slow compression can therefore never
// overtake a later Finish in the day/FIFO order, and never runs while j.mu is
// held.
func (j *Journal) finish(gen uint64, record Record, detail *detailEntry, owned int64, admitted bool) {
	j.mu.Lock()
	if admitted {
		j.settleActiveLocked()
	}
	if j.closed {
		// The writer is gone and the clean-close proof was decided only after
		// every admitted request settled. A summary that still arrives was not
		// admitted (Begin observed a closing/closed journal), cannot be made
		// durable, and is counted as a loss here without touching the disk. No
		// stored detail is dropped: a reused ID may belong to an earlier record.
		j.dropped++
		j.partial = true
		if detail != nil {
			detail.release()
		}
		j.releaseInflightLocked(owned)
		j.mu.Unlock()
		return
	}
	if j.closing || gen != j.generation {
		// A drained instance or a cleared generation must not resurrect a
		// record. A request that still finishes after shutdown began is the
		// documented in-flight loss, not a silent success: it is counted here,
		// and either the writer still flushes its gap or the retained unclean
		// marker states the uncertainty on the next run. Once the proof decision
		// is taken, no gap is appended: no writer remains to persist it and the
		// decision already observed every admitted request.
		if j.closing {
			j.dropped++
			j.partial = true
			if !j.proofDecided {
				j.addPendingGapLocked(gapLine(j.now().UTC(), gapDropped, 1))
			}
		}
		if detail != nil {
			detail.release()
		}
		j.releaseInflightLocked(owned)
		j.mu.Unlock()
		return
	}
	day := startOfDayUTC(record.Time)
	if !j.lastDay.IsZero() && day.Before(j.lastDay) {
		// A backwards UTC day step cannot be placed in a monotonic retained
		// range; keep the record but state the gap explicitly.
		j.partial = true
		j.addPendingGapLocked(gapLine(j.now().UTC(), gapClock, 1))
	} else if day.After(j.lastDay) {
		j.lastDay = day
	}
	if detail != nil && detail.bytes > 0 {
		if len(detail.body) > 0 && detail.dispatched {
			if j.details.putPending(detail, owned) {
				record.PayloadAvailable = j.details.available(record.ID)
				owned = 0 // pending work took ownership of the reservation
				j.signalPackLocked()
			} else {
				detail.release()
			}
		} else {
			// The completed store has its own compressed-byte budget, separate
			// from the in-flight reservations: a full store cannot deny a live
			// request its copy and open tickets cannot evict stored records.
			if j.details.put(detail) {
				record.PayloadAvailable = j.details.available(record.ID)
			} else {
				detail.release()
			}
		}
	}
	j.releaseInflightLocked(owned)
	// All late fields are finalized. Recheck the real disk envelope before
	// either the overlay or writer can observe the record.
	boundRecordValues(&record)
	j.addRecentLocked(record)
	task := job{
		gen:      gen,
		day:      day,
		line:     diskLine{Version: diskLineVersion, Kind: lineKindRecord, Record: &record},
		recordID: record.ID,
	}
	// The bounded aggregation is written only when it carries an observation, so
	// a no-hit or failed request keeps the minimal record line.
	if !record.agg.empty() {
		agg := record.agg
		task.line.Agg = &agg
	}
	select {
	case j.queue <- task:
	default:
		// Queue full: the in-memory summary stays usable, the loss is counted
		// and coverage becomes partial. Dropping the detail also releases a
		// pending raw reservation through the store's removal hook.
		j.dropped++
		j.partial = true
		j.details.drop(record.ID)
		j.addPendingGapLocked(gapLine(j.now().UTC(), gapDropped, 1))
	}
	j.mu.Unlock()
}

// signalPackLocked coalesces one packer wake-up. It never queues work: the
// detail store's bounded FIFO is the pending index, so a burst of finishes
// cannot create an unbounded job list.
func (j *Journal) signalPackLocked() {
	select {
	case j.packWake <- struct{}{}:
	default:
	}
}

// releaseInflightLocked refunds bytes no longer owned by a ticket or packer.
// The detail store also uses it to release the pending entry's share.
func (j *Journal) releaseInflightLocked(charge int64) {
	if charge <= 0 {
		return
	}
	j.inflightBytes -= charge
	if j.inflightBytes < 0 {
		j.inflightBytes = 0
	}
}

// packLoop is the single ordered compressor. It takes the oldest pending entry
// from the detail store, compresses its body outside every journal lock, then
// transfers the raw reservation into the compressed completed budget. There is
// no separate queue or per-job goroutine, so pending work is bounded by the
// store's body/snips/entry slots and by the in-flight byte budget.
func (j *Journal) packLoop() {
	defer close(j.packerDone)
	for {
		select {
		case <-j.stop:
			return
		default:
		}
		j.mu.Lock()
		entry := j.details.oldestPending()
		if entry == nil {
			j.mu.Unlock()
			select {
			case <-j.stop:
				return
			case <-j.packWake:
			}
			continue
		}
		// Only the worker now owns this slice and its reservation. Eviction
		// can refund the entry's remaining bytes, but not the active raw body.
		raw := entry.body
		charge := int64(cap(raw))
		entry.body = nil
		entry.pendingCharge -= charge
		j.mu.Unlock()

		packed := j.compressPending(raw)
		raw = nil
		j.mu.Lock()
		j.details.completePending(entry, packed)
		j.releaseInflightLocked(charge)
		j.mu.Unlock()
	}
}

// compressPending uses the production compressor unless a test supplied the
// deterministic packer seam.
func (j *Journal) compressPending(raw []byte) []byte {
	if j.opts.compress != nil {
		return j.opts.compress(raw)
	}
	return compressBody(raw)
}

// maxRecentCap bounds the unpersisted overlay. Evicting one of those summaries
// is itself a recorded loss.
const maxRecentCap = 512

func (j *Journal) addRecentLocked(record Record) {
	limit := j.opts.memoryRecords
	if limit <= 0 || limit > maxRecentCap {
		limit = maxRecentCap
	}
	j.recent = append(j.recent, record)
	for len(j.recent) > limit {
		j.recent = j.recent[1:]
		j.dropped++
		j.partial = true
		j.addPendingGapLocked(gapLine(j.now().UTC(), gapDropped, 1))
	}
}

func (j *Journal) dropRecent(id string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for i := 0; i < len(j.recent); i++ {
		if j.recent[i].ID == id {
			j.recent = append(j.recent[:i], j.recent[i+1:]...)
			return
		}
	}
}

func (j *Journal) recentRecords() []Record {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.recent) == 0 {
		return nil
	}
	out := make([]Record, len(j.recent))
	copy(out, j.recent)
	return out
}

func (j *Journal) writeLoop() {
	defer close(j.writerDone)
	for {
		select {
		case <-j.stop:
			for {
				select {
				case task := <-j.queue:
					j.handle(task)
				default:
					j.finalize()
					return
				}
			}
		case task := <-j.queue:
			j.handle(task)
		}
	}
}

// handle performs one durable append. It waits out a clear before it touches the
// file gate, so a record that finished during a clear is written after the
// deletion instead of being deleted with it. It holds writeMu for the file work
// and a short state lock only for the generation and pending-gap checks.
func (j *Journal) handle(task job) {
	j.mu.Lock()
	j.inFlight++
	for j.clearing {
		j.clearCond.Wait()
	}
	j.mu.Unlock()
	defer func() {
		j.mu.Lock()
		j.inFlight--
		j.mu.Unlock()
	}()
	if task.gen != j.generationNow() {
		return
	}
	j.writeMu.Lock()
	defer j.writeMu.Unlock()
	if task.gen != j.generationNow() {
		return
	}
	if err := j.flushPendingGaps(); err != nil {
		return
	}
	if task.line.Kind == "" {
		return
	}
	name := dayFileName(task.day)
	if j.tailBrokenNow(name) {
		// Isolate an earlier partial line so this record stays readable.
		if err := j.appendRaw(name, []byte("\n")); err != nil {
			j.writeFailed()
			return
		}
		j.setTailBroken(name, false)
	}
	var size int64
	err := j.withRoot(func(root *os.Root) error {
		var writeErr error
		size, writeErr = appendLine(root, j.fs, name, task.line)
		return writeErr
	})
	if err != nil {
		j.writeFailed()
		j.setTailBroken(name, true)
		return
	}
	j.mu.Lock()
	j.daySizes[name] += size
	j.diskBytes += size
	j.mu.Unlock()
	j.dropRecent(task.recordID)
	j.pruneLocked(j.now())
}

// flushPendingGaps writes every queued gap statement. It never drops a gap
// silently: every statement that has not reached the disk stays pending — at the
// head, in order — so one failure cannot discard the later losses, and no clean
// close proof can be published while an unwritten gap remains.
func (j *Journal) flushPendingGaps() error {
	for {
		j.mu.Lock()
		if len(j.pendingGap) == 0 {
			j.mu.Unlock()
			return nil
		}
		gap := j.pendingGap[0]
		j.mu.Unlock()
		if gap.At != nil {
			if err := j.appendGap(*gap.At, gap.Reason, gap.Count); err != nil {
				j.mu.Lock()
				j.partial = true
				j.mu.Unlock()
				return err
			}
		}
		j.mu.Lock()
		// Only the statement that was just written is removed, so a failure
		// leaves every unwritten gap (including this one) pending.
		if len(j.pendingGap) > 0 {
			j.pendingGap = j.pendingGap[1:]
		}
		j.mu.Unlock()
	}
}

// writeFailed keeps the memory summary, counts the loss and states the gap
// durably when the writer next runs. A later successful write never clears an
// earlier gap.
func (j *Journal) writeFailed() {
	j.mu.Lock()
	j.dropped++
	j.partial = true
	j.addPendingGapLocked(gapLine(j.now().UTC(), gapWriteFailed, 1))
	j.mu.Unlock()
}

// maxPendingGaps bounds the in-memory queue of gap statements. A long disk
// failure must not grow memory: beyond the cap the statements are merged into
// the last one, which keeps the loss count and the reason.
const maxPendingGaps = 64

func gapLine(at time.Time, reason string, count uint64) diskLine {
	utc := at.UTC()
	return diskLine{Version: diskLineVersion, Kind: lineKindGap, At: &utc, Reason: reason, Count: count}
}

func (j *Journal) addPendingGapLocked(line diskLine) {
	if len(j.pendingGap) >= maxPendingGaps {
		j.pendingGap[len(j.pendingGap)-1].Count += line.Count
		return
	}
	j.pendingGap = append(j.pendingGap, line)
}

func (j *Journal) generationNow() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.generation
}

func (j *Journal) tailBrokenNow(name string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.tailBroken[name]
}

func (j *Journal) setTailBroken(name string, broken bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.tailBroken == nil {
		j.tailBroken = make(map[string]bool)
	}
	if broken {
		j.tailBroken[name] = true
		return
	}
	delete(j.tailBroken, name)
}

// appendRaw writes a fixed byte sequence used only to separate a failed partial
// line from the next record.
func (j *Journal) appendRaw(name string, data []byte) error {
	return j.withRoot(func(root *os.Root) error {
		f, err := j.fs.openAppend(root, name)
		if err != nil {
			return err
		}
		if err := writeAll(j.fs, f, data); err != nil {
			_ = j.fs.closeFile(f)
			return err
		}
		if err := j.fs.syncFile(f); err != nil {
			_ = j.fs.closeFile(f)
			return err
		}
		return j.fs.closeFile(f)
	})
}

// prune enforces the UTC-day retention and the byte budget under writeMu.
func (j *Journal) prune(now time.Time) {
	j.writeMu.Lock()
	defer j.writeMu.Unlock()
	j.pruneLocked(now)
}

// pruneLocked is prune with writeMu already held by the writer.
func (j *Journal) pruneLocked(now time.Time) {
	var files []dayFile
	if err := j.withRoot(func(root *os.Root) error {
		var listErr error
		files, listErr = dayFiles(root, j.fs)
		return listErr
	}); err != nil {
		j.mu.Lock()
		j.partial = true
		j.mu.Unlock()
		return
	}
	evict, trim := retainedDays(files, startOfDayUTC(now), j.opts.retainDays, j.opts.diskBytes)
	removed := 0
	for _, file := range evict {
		err := j.withRoot(func(root *os.Root) error {
			return removeDay(root, j.fs, file.name)
		})
		if err != nil {
			j.mu.Lock()
			j.partial = true
			j.mu.Unlock()
			return
		}
		removed++
		j.mu.Lock()
		delete(j.daySizes, file.name)
		j.diskBytes -= file.size
		if j.diskBytes < 0 {
			j.diskBytes = 0
		}
		j.mu.Unlock()
	}
	trimmed := false
	if trim != nil {
		// The byte budget is a hard cap even for the newest day: keep the newest
		// records that fit and state the exact discarded count durably in the
		// same file, so no later prune can claim the range was complete.
		ok, err := j.trimDay(*trim)
		if err != nil {
			j.mu.Lock()
			j.partial = true
			j.mu.Unlock()
			return
		}
		trimmed = ok
	}
	if len(evict) == 0 && !trimmed {
		return
	}
	_ = j.withRoot(func(root *os.Root) error { return j.fs.syncDir(root) })
	if removed > 0 {
		// Remember the newest evicted day durably. It is a fixed small file, so
		// it survives the day rotation it describes: a later summary over a
		// window that reaches behind it is partial even after a clean restart.
		newest := evict[0].day
		for _, file := range evict[1:] {
			if file.day.After(newest) {
				newest = file.day
			}
		}
		j.mu.Lock()
		if newest.After(j.evictedThrough) {
			j.evictedThrough = newest
		}
		j.evictedCount += uint64(removed)
		through := j.evictedThrough
		count := j.evictedCount
		j.mu.Unlock()
		if err := j.writeEvictionMarker(through, count); err != nil {
			j.mu.Lock()
			j.partial = true
			j.mu.Unlock()
		}
	}
}

// trimDay rewrites the single oversized day file through the pinned root.
func (j *Journal) trimDay(file dayFile) (bool, error) {
	var plan trimPlan
	var ok bool
	err := j.withRoot(func(root *os.Root) error {
		var planErr error
		plan, ok, planErr = planTrim(root, j.fs, file, j.opts.diskBytes)
		return planErr
	})
	if err != nil || !ok {
		return false, err
	}
	// The file already carries the loss statement; the in-memory coverage must
	// state it too, because a memory query never re-reads this file.
	err = j.withRoot(func(root *os.Root) error {
		return rewriteDay(root, j.fs, plan.file.name, plan.content)
	})
	if err != nil {
		return false, err
	}
	j.mu.Lock()
	previous := j.daySizes[plan.file.name]
	j.daySizes[plan.file.name] = int64(len(plan.content))
	j.diskBytes += int64(len(plan.content)) - previous
	if j.diskBytes < 0 {
		j.diskBytes = 0
	}
	j.partial = true
	j.mu.Unlock()
	return true, nil
}

// finalize is the writer's last gap/directory step. It deliberately does not
// touch the clean-close marker: the proof is decided by Close only after the
// writer has joined, so no admitted request can settle after the decision. A
// late completion therefore always finds the marker still in place (unclean) or
// is handed to a journal that already fenced admission.
func (j *Journal) finalize() {
	j.writeMu.Lock()
	defer j.writeMu.Unlock()
	if err := j.flushPendingGaps(); err != nil {
		j.closeErr = ErrUnavailable
		return
	}
	if err := j.withRoot(func(root *os.Root) error { return j.fs.syncDir(root) }); err != nil {
		j.mu.Lock()
		j.partial = true
		j.mu.Unlock()
		j.closeErr = ErrUnavailable
	}
}

// Clear removes every retained summary and all in-memory detail. It gates the
// writer first, then fences the generation and deletes the files while it holds
// the file gate, so an earlier write cannot land after the deletion and a
// record finished during the clear is written after it rather than deleted. A
// failing clear leaves an explicit gap and never claims success.
func (j *Journal) Clear(ctx context.Context) error {
	if j == nil {
		return ErrUnavailable
	}
	if ctx == nil {
		return ErrCanceled
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return ErrTimeout
		}
		return ErrCanceled
	}
	j.mu.Lock()
	if j.closed || j.closing {
		j.mu.Unlock()
		return ErrUnavailable
	}
	// Publish the gate before any fallible work. The writer waits it out, so it
	// cannot retire a new-generation record from the overlay and then have the
	// clear delete that record's file.
	j.clearing = true
	j.mu.Unlock()

	// An earlier write that is already running finishes first. A later
	// generation can only be created below, under this same gate, so nothing
	// newer can reach the files before the deletion is complete.
	j.writeMu.Lock()
	j.diskMu.Lock()
	j.mu.Lock()
	// Fence every earlier generation and reset memory only now: a ticket from an
	// older generation, a queued job and a late Finish are all rejected.
	j.generation++
	j.details.reset()
	j.recent = nil
	// A fenced ticket or an active packer still owns its live copies; reset
	// refunds only what it actually drops from the store.
	j.dropped = 0
	j.pendingGap = nil
	j.partial = false
	j.lastDay = time.Time{}
	j.evictedThrough = time.Time{}
	j.evictedCount = 0
	j.tailBroken = make(map[string]bool)
	clearedAt := j.now().UTC()
	root := j.root
	j.mu.Unlock()

	if root == nil {
		j.diskMu.Unlock()
		j.writeMu.Unlock()
		j.mu.Lock()
		j.partial = true
		j.mu.Unlock()
		j.endClear()
		return ErrUnavailable
	}

	var clearErr error
	files, listErr := dayFiles(root, j.fs)
	if listErr != nil {
		clearErr = listErr
	}
	if clearErr == nil {
		for _, file := range files {
			if err := removeDay(root, j.fs, file.name); err != nil {
				clearErr = err
				break
			}
			j.mu.Lock()
			delete(j.daySizes, file.name)
			j.mu.Unlock()
		}
	}
	if clearErr == nil {
		clearErr = j.fs.remove(root, evictionMarkerName)
		if clearErr != nil && !errors.Is(clearErr, os.ErrNotExist) {
			clearErr = ErrUnavailable
		} else {
			clearErr = nil
		}
	}
	if clearErr == nil {
		clearErr = j.fs.syncDir(root)
	}
	if clearErr == nil {
		clearErr = j.writeClearedMarkerAt(root, clearedAt)
	}
	if clearErr == nil {
		j.mu.Lock()
		j.clearedAt = clearedAt
		j.diskBytes = 0
		j.daySizes = make(map[string]int64)
		j.mu.Unlock()
	}
	j.diskMu.Unlock()
	j.writeMu.Unlock()
	j.endClear()

	if clearErr != nil {
		j.markClearFailure()
		return ErrUnavailable
	}
	return nil
}

// endClear releases the file gate and wakes the writer.
func (j *Journal) endClear() {
	j.mu.Lock()
	j.clearing = false
	j.clearCond.Broadcast()
	j.mu.Unlock()
}

// markClearFailure states that a clear did not reach its durable point. The
// remaining records are still readable, so this is a gap, not a resurrection.
func (j *Journal) markClearFailure() {
	j.mu.Lock()
	j.partial = true
	j.mu.Unlock()
	j.writeMu.Lock()
	_ = j.appendGap(j.now().UTC(), gapWriteFailed, 1)
	j.writeMu.Unlock()
}

// Close refuses new durable work, drains the queue and joins the single writer
// within ctx. It is idempotent; a second call returns the first result.
//
// Admission is closed permanently once shutdown starts: a join that times out
// leaves closing set, so a later Finish is counted as a documented in-flight
// loss instead of being queued to a writer that has already exited, and a later
// Close only joins the remaining bounded work.
//
// The clean-close proof is decided only after the writer joined, under the state
// lock that also counts admitted-but-unsettled requests and unwritten gaps. If
// either is non-zero the run marker stays in place, so the next run reports the
// segment unclean. A late Finish never writes the marker itself; a request begun
// after Close was never admitted and cannot be part of the proven segment.
func (j *Journal) Close(ctx context.Context) error {
	if j == nil {
		return nil
	}
	if ctx == nil {
		return ErrCanceled
	}
	j.mu.Lock()
	if j.closed {
		err := j.closeErr
		j.mu.Unlock()
		return err
	}
	if !j.closing {
		j.closing = true
		// Drop queued detail and wake readers even if the close join times out.
		// A live ticket or the active packer must release its own copies.
		j.details.reset()
	}
	j.mu.Unlock()
	j.closeOnce.Do(func() { close(j.stop) })
	// A caller-provided deadline wins; otherwise the join is still bounded so a
	// stuck disk cannot make shutdown unbounded.
	waitCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, maxCloseJoin)
		defer cancel()
	}
	select {
	case <-j.writerDone:
	case <-waitCtx.Done():
		// The writer keeps only its bounded remaining work; the caller gets a
		// fixed error instead of an unbounded wait. closing stays set, so no
		// later Finish can be admitted.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ErrTimeout
		}
		return ErrCanceled
	}
	select {
	case <-j.packerDone:
	case <-waitCtx.Done():
		// Compression is bounded by one body (the approved 4 MiB cap), but the
		// join still uses the same caller deadline as the writer.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ErrTimeout
		}
		return ErrCanceled
	}
	// The writer has stopped, so no further file work can start. Take the
	// exclusive disk lock before dropping the pinned root so an in-flight
	// reader never sees a closed handle.
	j.diskMu.Lock()
	j.mu.Lock()
	j.closed = true
	// The proof decision is taken here, under the same state lock that counts
	// admitted requests and pending gaps. It is clean only when the writer
	// finished without error, no admitted request is still open and nothing is
	// left unwritten. A late completion of an admitted request therefore either
	// settled before this point (its gap is durable) or keeps the marker, so the
	// next run states the segment unclean. After proofDecided no callback can
	// append a gap that no writer would persist.
	clean := j.closeErr == nil && j.active == 0 && len(j.pendingGap) == 0
	j.proofDecided = true
	err := j.closeErr
	root := j.root
	j.root = nil
	j.recent = nil
	j.mu.Unlock()
	if root != nil && clean {
		if markErr := removeRunMarker(root, j.fs); markErr != nil {
			j.mu.Lock()
			j.partial = true
			if err == nil {
				err = ErrUnavailable
			}
			j.closeErr = err
			j.mu.Unlock()
		}
	}
	if root != nil {
		_ = root.Close()
	}
	j.diskMu.Unlock()
	return err
}

// detailAvailable reports payload availability under the state lock.
func (j *Journal) detailAvailable(recordID string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.details.available(recordID)
}

// waitDetailLocked waits only for the original pending entry, dropping the
// state lock during the wait and returning with it held for the detail lookup.
func (j *Journal) waitDetailLocked(ctx context.Context, recordID string) error {
	entry := j.details.entryFor(recordID)
	if entry == nil || entry.pendingDone == nil {
		return nil
	}
	done := entry.pendingDone
	j.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	}
	j.mu.Lock()
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return ErrTimeout
		}
		return ErrCanceled
	}
	if j.details.entryFor(recordID) != entry {
		return ErrNotFound
	}
	return nil
}

// detailPayload copies and decompresses only budgeted, published detail. A
// pending fetch waits outside the state lock, as does decompression.
func (j *Journal) detailPayload(ctx context.Context, recordID string) (Payload, error) {
	j.mu.Lock()
	if err := j.waitDetailLocked(ctx, recordID); err != nil {
		j.mu.Unlock()
		return Payload{}, err
	}
	src, ok := j.details.payloadSource(recordID)
	j.mu.Unlock()
	if !ok {
		return Payload{}, ErrNotFound
	}
	payload, ok := assemblePayload(src)
	if !ok {
		// A stream that cannot be expanded is this record's body being
		// unavailable. Mark it so later queries stop advertising a payload;
		// every other entry is untouched.
		j.mu.Lock()
		j.details.markBroken(recordID, src.entry)
		j.mu.Unlock()
		return Payload{}, ErrNotFound
	}
	return payload, nil
}

// detailReveal resolves one owned hit ID under the state lock.
func (j *Journal) detailReveal(ctx context.Context, recordID, hitID string) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.waitDetailLocked(ctx, recordID); err != nil {
		return "", err
	}
	value, ok := j.details.reveal(recordID, hitID)
	if !ok {
		return "", ErrNotFound
	}
	return value, nil
}

// drainState reports whether the writer has no queued or executing work and no
// unretired summary. Tests use it instead of sleeping.
func (j *Journal) drainState() (queued, inFlight, recent, gaps int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.queue), j.inFlight, len(j.recent), len(j.pendingGap)
}

// detailSnapshot reports the fixed detail accounting under the state lock.
func (j *Journal) detailSnapshot() (records, snips, bodies int, bytes int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.details.snapshot()
}

// TicketString reports only fixed flags; a ticket owns a body and a capture, so
// it must never be printed through a default formatter.
func (t *Ticket) String() string {
	if t == nil {
		return "journal.Ticket<nil>"
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	bodyLen := 0
	capture := false
	if t.entry != nil {
		bodyLen = len(t.entry.body)
		capture = t.entry.hasCapture
	}
	return "journal.Ticket{prepared:" + boolString(t.prepared) + " dispatched:" + boolString(t.dispatched) +
		" finished:" + boolString(t.finished) + " body_len:" + itoa(bodyLen) +
		" hits:" + itoa(len(t.values)) + " capture:" + boolString(capture) + "}"
}

func (t *Ticket) GoString() string { return t.String() }

// String reports only fixed counts; it never prints a record, fragment or body.
func (j *Journal) String() string {
	if j == nil {
		return "journal.Journal<nil>"
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return "journal.Journal{records:" + itoa(len(j.recent)) + " partial:" + boolString(j.partial) + "}"
}

func (j *Journal) GoString() string { return j.String() }

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func boolString(v bool) string {
	if v {
		return "true"
	}
	return "false"
}
