package pii

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"sluice/internal/privacy"
)

// Scheduling bounds: at most one new preview waits per detector. Both
// priorities share that detector's worker and one call at a time. A real request is
// never refused for queue length: it waits until the worker claims it or its
// own context ends (the caller's cancellation or the privacy phase deadline).
// Its texts are already reserved in the shared live-request byte budget, and a
// job whose context ends leaves the queue at once, so the queue only ever holds
// work of live, budgeted requests.
const (
	previewQueueLimit = 1

	// After eight skips, a runnable Guard job goes ahead of shorter work. Only
	// already older (or equally old, earlier) runnable jobs can go first, once
	// each. Against a stream of new short jobs, one long job runs every nine turns.
	agingEvery = 8

	// batchChunkBytes is how large a joined batch of short texts may grow before
	// the next text starts a new batch. Joining short texts is what keeps a long
	// history from costing one inference each; a text longer than this budget is
	// sent alone so its returned byte offsets stay exact.
	batchChunkBytes = 12 << 10
	// batchSeparator ends one joined text before the next: a paragraph break, so
	// the helper reads each text as a text of its own.
	batchSeparator = "\n\n"

	// idleTimeout is how long the helper may run with no request before it is
	// unloaded and its memory released.
	idleTimeout = 10 * time.Minute
	// backoffBase and backoffMax bound the crash backoff: 30 seconds, doubling
	// each consecutive failure, at most 10 minutes.
	backoffBase = 30 * time.Second
	backoffMax  = 10 * time.Minute
)

// backoffAfter is the delay before the model is tried again after its n-th
// consecutive failure.
func backoffAfter(n int) time.Duration {
	delay := backoffBase
	for attempt := 1; attempt < n && delay < backoffMax; attempt++ {
		delay *= 2
	}
	return min(delay, backoffMax)
}

// errPolicySwitched releases a real request whose live durable policy no longer
// selects the detector it was admitted against. It uses the existing
// privacy_timeout (504) that clients already retry, so no error code and no
// dispatch behavior changes: the retry is admitted by the newly selected
// detector.
var errPolicySwitched = &privacy.Error{Code: privacy.CodeTimeout}

// findJob is one queued detection request. Its own mutex guards the two
// timestamps that define the measured queue wait and the cache generation it was
// admitted under; the queue mutex guards membership.
//
// Guard jobs carry their remaining work between calls. Privacy Filter keeps its
// original whole-request IPC plan and leaves those scheduling fields unset.
type findJob struct {
	ctx      context.Context
	texts    []string
	priority privacy.Priority
	// expected is the detector identity frozen by the request's policy. A real
	// request admitted against a policy that has since selected another detector
	// is released instead of scanned.
	expected privacy.ModelIdentity
	// policyEpoch is the detector-selection epoch this request froze with its
	// policy snapshot. A later publication that changes the selection uses a
	// higher epoch, so a request from before a switch (including a switch away
	// and back) can never be admitted or resumed by the newer policy.
	policyEpoch uint64
	// engine and threads are the frozen attempt's forward engine and its
	// clamped worker count. The zero engine is the legacy Go path.
	engine  guardEngine
	threads int
	// seq is the admission order. Equal remaining bytes are served first in first
	// out order.
	seq uint64

	mu         sync.Mutex
	queuedAt   time.Time
	claimedAt  time.Time
	generation uint64
	// deferred is the number of selections this job was runnable for but passed
	// over. Only the queue selector updates it, under the queue lock.
	deferred int
	// work is the owning backend's progress between turns. The scheduler never
	// inspects it; each backend type-asserts its own state.
	work any
	// abandon releases what a claimed-and-requeued job still holds when its
	// caller removes it from the queue (its identical-text claims). It is taken
	// at most once, under this mutex.
	abandon func()

	// remainingBytes orders real and preview jobs within one priority: the bytes
	// of cached-miss input still to read. It is updated only by the owning
	// backend.
	remainingBytes atomic.Int64
	// blocked marks a job whose every remaining text is already being scanned by
	// another job. Such a job is skipped until that claim resolves.
	blocked atomic.Bool
	// wantedByReal marks a preview that owns a text a queued real request is
	// waiting on. The queue lets such a preview compete in the real selection so
	// unrelated real traffic cannot starve the request behind it. Only the queue
	// refresh sets it, under the queue lock.
	wantedByReal atomic.Bool

	done chan jobOutcome
}

// jobOutcome is one finished job. The channel is buffered, so a caller that has
// already returned on cancellation never blocks the worker.
type jobOutcome struct {
	matches [][]privacy.Found
	wait    time.Duration
	err     error
	// actualIdentity is the optional engine that produced this complete result.
	// Zero means the frozen policy identity.
	actualIdentity privacy.ModelIdentity
}

func newFindJob(ctx context.Context, texts []string, priority privacy.Priority, expected privacy.ModelIdentity, epoch, seq uint64, now time.Time) *findJob {
	return &findJob{
		ctx:         ctx,
		texts:       texts,
		priority:    priority,
		expected:    expected,
		policyEpoch: epoch,
		seq:         seq,
		queuedAt:    now,
		done:        make(chan jobOutcome, 1),
	}
}

// admit records the cache generation this job is allowed to publish into. A job
// admitted before a reset can therefore never write a result into the generation
// that replaced it.
func (j *findJob) admit(generation uint64) {
	j.mu.Lock()
	j.generation = generation
	j.mu.Unlock()
}

func (j *findJob) admittedGeneration() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.generation
}

// claim records the moment the worker first took this job. That instant, not the
// completion time, is the measured queue wait: a long job's later turns never
// extend it.
func (j *findJob) claim(now time.Time) {
	j.mu.Lock()
	if j.claimedAt.IsZero() {
		j.claimedAt = now
	}
	j.mu.Unlock()
}

// waitAt is the queue wait at instant now: to the claim when the worker took it,
// or to the cancellation when it never did.
func (j *findJob) waitAt(now time.Time) time.Duration {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.claimedAt.IsZero() {
		return j.claimedAt.Sub(j.queuedAt)
	}
	return now.Sub(j.queuedAt)
}

// setWork publishes the owning backend's per-job progress.
func (j *findJob) setWork(work any) {
	j.mu.Lock()
	j.work = work
	j.mu.Unlock()
}

func (j *findJob) workState() any {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.work
}

// setAbandon records the release a queued job owes if its caller removes it.
func (j *findJob) setAbandon(fn func()) {
	j.mu.Lock()
	j.abandon = fn
	j.mu.Unlock()
}

// takeAbandon removes and returns the release, so it runs at most once whether
// the queue removes the job or the worker finishes it.
func (j *findJob) takeAbandon() func() {
	j.mu.Lock()
	fn := j.abandon
	j.abandon = nil
	j.mu.Unlock()
	return fn
}

func (j *findJob) complete(outcome jobOutcome) {
	select {
	case j.done <- outcome:
	default:
	}
}

// Within a priority, jobs are ordered by remaining uncached bytes then arrival,
// unless a job has aged into its guaranteed turn. A runnable real request is
// always chosen before a preview.
type jobQueue struct {
	mu       sync.Mutex
	requests []*findJob
	previews []*findJob
	wake     chan struct{}
	sequence atomic.Uint64
	refresh  func(*findJob) // Guard recomputes work from completed and in-flight texts before selection.
	// closed makes enqueue and shutdown atomic: once Close has drained the
	// queue under this lock, no caller can add a job behind it that nobody would
	// ever claim.
	closed bool
}

func newJobQueue() *jobQueue {
	return &jobQueue{wake: make(chan struct{}, 1)}
}

// nextSequence is an admission order shared by both priorities, so equal work
// always resolves to first in first out.
func (q *jobQueue) nextSequence() uint64 {
	return q.sequence.Add(1)
}

// add enqueues one job, or refuses it when the preview slot is taken or the
// Core has already closed its queue. A refused job never waits and never holds
// a slot; closed reports why it was refused.
func (q *jobQueue) add(job *findJob) (enqueued, closed bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false, true
	}
	switch job.priority {
	case privacy.RequestPriority:
		q.requests = append(q.requests, job)
	case privacy.PreviewPriority:
		if len(q.previews) >= previewQueueLimit {
			return false, false
		}
		q.previews = append(q.previews, job)
	default:
		return false, false
	}
	q.signal()
	return true, false
}

// requeue puts a job the worker has already claimed back for its next call. It
// keeps the admission order and measured wait. A preview may finish what it
// started even if one more preview arrived during its call.
func (q *jobQueue) requeue(job *findJob) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return codeError(CodeCanceled)
	}
	if err := job.ctx.Err(); err != nil {
		return err
	}
	switch job.priority {
	case privacy.RequestPriority:
		q.requests = append(q.requests, job)
	case privacy.PreviewPriority:
		q.previews = append(q.previews, job)
	}
	q.signal()
	return nil
}

// signal wakes the worker without blocking and without a goroutine.
func (q *jobQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// next takes the next runnable job, choosing a real request over a preview at
// the moment of selection. It returns nil when nothing runnable waits; a job
// whose remaining texts another job is scanning is skipped until that claim
// resolves.
//
// A preview that owns a text a queued real request is waiting on competes in the
// real selection, so unrelated real traffic cannot starve the request behind it.
// It ages only while that request is blocked: when the condition clears, the
// next refresh stops promoting it and it returns to the preview list's rules.
func (q *jobQueue) next() *findJob {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.refreshLocked()
	if promoted := q.promotedLocked(); len(promoted) != 0 {
		candidates := make([]queueCandidate, 0, len(q.requests)+len(promoted))
		for _, job := range q.requests {
			candidates = append(candidates, queueCandidate{job: job, list: &q.requests})
		}
		for _, job := range promoted {
			candidates = append(candidates, queueCandidate{job: job, list: &q.previews})
		}
		if job := q.selectLocked(candidates); job != nil {
			return job
		}
	}
	if job := q.selectOneLocked(&q.requests); job != nil {
		return job
	}
	return q.selectOneLocked(&q.previews)
}

// refreshLocked recomputes every queued job's remaining work and blocking state
// under the queue lock. The preview promotion flag is derived state, so it is
// cleared first and set again only by a real job that is still blocked.
func (q *jobQueue) refreshLocked() {
	if q.refresh == nil {
		return
	}
	for _, job := range q.previews {
		job.wantedByReal.Store(false)
	}
	for _, job := range q.requests {
		if job.ctx.Err() == nil {
			q.refresh(job)
		}
	}
	for _, job := range q.previews {
		if job.ctx.Err() == nil {
			q.refresh(job)
		}
	}
}

func (q *jobQueue) promotedLocked() []*findJob {
	var promoted []*findJob
	for _, job := range q.previews {
		if job.wantedByReal.Load() {
			promoted = append(promoted, job)
		}
	}
	return promoted
}

// queueCandidate is one selectable job and the priority list that owns it. A
// promoted preview stays in its preview list, so removal and requeue never
// change the job's priority.
type queueCandidate struct {
	job  *findJob
	list *[]*findJob
}

func (q *jobQueue) selectOneLocked(list *[]*findJob) *findJob {
	candidates := make([]queueCandidate, len(*list))
	for i, job := range *list {
		candidates[i] = queueCandidate{job: job, list: list}
	}
	return q.selectLocked(candidates)
}

// selectLocked removes and returns one runnable job from the candidate set. It
// normally takes the job with the fewest remaining bytes (first in first out at
// equal bytes). A runnable job that has been passed over agingEvery times is
// taken first, so no stream of shorter work can defer it again; a tie between
// such jobs keeps admission order.
func (q *jobQueue) selectLocked(candidates []queueCandidate) *findJob {
	var chosen *findJob
	for _, candidate := range candidates {
		job := candidate.job
		if !job.runnable() {
			continue
		}
		switch {
		case chosen == nil:
			chosen = job
		case job.deferred >= agingEvery && chosen.deferred < agingEvery:
			chosen = job
		case job.deferred >= agingEvery && chosen.deferred >= agingEvery:
			if job.deferred > chosen.deferred || job.deferred == chosen.deferred && job.seq < chosen.seq {
				chosen = job
			}
		case job.deferred < agingEvery && chosen.deferred < agingEvery:
			if job.before(chosen) {
				chosen = job
			}
		}
	}
	if chosen == nil {
		return nil
	}
	for _, candidate := range candidates {
		if candidate.job == chosen || !candidate.job.runnable() {
			continue
		}
		candidate.job.deferred++
	}
	chosen.deferred = 0
	q.removeLocked(chosen)
	return chosen
}

// removeLocked drops one job from whichever priority list currently holds it.
func (q *jobQueue) removeLocked(job *findJob) {
	for _, list := range []*[]*findJob{&q.requests, &q.previews} {
		index := indexOf(*list, job)
		if index < 0 {
			continue
		}
		copy((*list)[index:], (*list)[index+1:])
		(*list)[len(*list)-1] = nil
		*list = (*list)[:len(*list)-1]
		return
	}
}

// runnable reports that the job can make a call now: its caller is still
// waiting and no other job is reading its last remaining text.
func (j *findJob) runnable() bool {
	return !j.blocked.Load() && j.ctx.Err() == nil
}

// before orders two runnable jobs of one priority that are not owed an aged
// turn: fewer remaining bytes first, then admission order.
func (j *findJob) before(other *findJob) bool {
	if mine, theirs := j.remainingBytes.Load(), other.remainingBytes.Load(); mine != theirs {
		return mine < theirs
	}
	return j.seq < other.seq
}

func indexOf(list []*findJob, job *findJob) int {
	for index, candidate := range list {
		if candidate == job {
			return index
		}
	}
	return -1
}

// remove drops a job that its caller abandoned while it still waited. It reports
// whether the job was still queued, so the caller knows whether it was claimed.
func (q *jobQueue) remove(job *findJob) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	target := &q.requests
	if job.priority == privacy.PreviewPriority {
		target = &q.previews
	}
	index := indexOf(*target, job)
	if index < 0 {
		return false
	}
	copy((*target)[index:], (*target)[index+1:])
	(*target)[len(*target)-1] = nil
	*target = (*target)[:len(*target)-1]
	return true
}

// counts reports how many jobs wait at each priority.
func (q *jobQueue) counts() (requests, previews int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.requests), len(q.previews)
}

// releaseBlocked re-examines every waiting job after an identical-text claim
// resolved. A job whose last remaining text was waiting on that claim becomes
// selectable again; jobs still waiting stay skipped. It is called after the
// claim was published, so the woken job observes the result.
func (q *jobQueue) releaseBlocked() {
	q.mu.Lock()
	for _, job := range q.requests {
		job.blocked.Store(false)
	}
	for _, job := range q.previews {
		job.blocked.Store(false)
	}
	q.mu.Unlock()
	q.signal()
}

// detachStale removes waiting real requests whose frozen detector epoch is older
// than epoch, under the policy lock; their cleanup must run after releasing that
// lock. A request that froze the new epoch in the window before adoption keeps
// its place, and draft previews are never revoked.
func (q *jobQueue) detachStale(epoch uint64) []*findJob {
	q.mu.Lock()
	var stale []*findJob
	kept := q.requests[:0]
	for _, job := range q.requests {
		if job.policyEpoch < epoch {
			stale = append(stale, job)
			continue
		}
		kept = append(kept, job)
	}
	for i := len(kept); i < len(q.requests); i++ {
		q.requests[i] = nil
	}
	q.requests = kept
	q.mu.Unlock()
	return stale
}

// detachFP16 removes retired trial jobs before the scheduler can adopt any
// shared results on their behalf. The backend holds its admission lock.
func (q *jobQueue) detachFP16() []*findJob {
	q.mu.Lock()
	defer q.mu.Unlock()
	var retired []*findJob
	remove := func(job *findJob) bool {
		if !job.engine.experimentalFP16() {
			return false
		}
		retired = append(retired, job)
		return true
	}
	q.requests = slices.DeleteFunc(q.requests, remove)
	q.previews = slices.DeleteFunc(q.previews, remove)
	return retired
}

// failAll removes every waiting job and reports it as failed with the same
// fixed error, so a shutdown never leaves a caller waiting. It atomically closes
// the queue: the same critical section that drains the waiters makes every later
// add refuse, so a Find racing Close can never be enqueued into a queue the
// worker has already stopped draining.
func (q *jobQueue) failAll(err error, now time.Time) {
	q.mu.Lock()
	q.closed = true
	requests, previews := q.requests, q.previews
	q.requests, q.previews = nil, nil
	q.mu.Unlock()
	failJobs(append(requests, previews...), err, now)
}

// drainAll removes every waiting job without closing the queue. Remove uses it
// because artifacts removal ends the affected inference but the Core stays alive
// and a later request must still be refused by the Backend, not by the queue.
func (q *jobQueue) drainAll(err error, now time.Time) {
	failJobs(q.detachAll(), err, now)
}

func (q *jobQueue) detachAll() []*findJob {
	q.mu.Lock()
	requests, previews := q.requests, q.previews
	q.requests, q.previews = nil, nil
	q.mu.Unlock()
	return append(requests, previews...)
}

// failJobs completes every detached job before releasing its claims. Any
// progress a retry must see has to be published by the backend before this.
func failJobs(jobs []*findJob, err error, now time.Time) {
	releases := make([]func(), 0, len(jobs))
	for _, job := range jobs {
		releases = append(releases, job.takeAbandon())
	}
	for _, job := range jobs {
		job.complete(jobOutcome{wait: job.waitAt(now), err: err})
	}
	for _, release := range releases {
		if release != nil {
			release()
		}
	}
}

// claimKey identifies one exact text under one detection cache generation. The
// claims of a backend all belong to that backend's single model identity.
type claimKey struct {
	generation uint64
	text       string
}

// Jobs register interest at admission, but only a job about to make a call
// owns a text. This keeps a queued request (or preview) from blocking smaller
// work or from forming a cycle of jobs waiting on one another's unread texts.
type textClaim struct {
	users   int
	owner   *findJob
	matches []privacy.Found
	ok      bool
	failed  bool // an unfinished owner crashed while this claim had a waiter
}

// claimSet retains an exact-text result even without a cache while overlapping
// jobs are registered. Every field in a claim is read under mu.
type claimSet struct {
	mu     sync.Mutex
	active map[claimKey]*textClaim
	wake   func()
}

func newClaimSet(wake func()) *claimSet {
	return &claimSet{active: map[claimKey]*textClaim{}, wake: wake}
}

func (s *claimSet) register(key claimKey) *textClaim {
	s.mu.Lock()
	defer s.mu.Unlock()
	claim := s.active[key]
	if claim == nil {
		claim = &textClaim{}
		s.active[key] = claim
	}
	claim.users++
	return claim
}

func (s *claimSet) publish(claim *textClaim, matches []privacy.Found) {
	s.mu.Lock()
	claim.matches, claim.ok = matches, true
	s.mu.Unlock()
	s.wake()
}

// leave releases an incomplete owner so the next waiter starts that text from
// scratch. Only a validated, fully read text ever publishes a result.
func (s *claimSet) leave(job *findJob, state *guardState, crashed bool) {
	s.mu.Lock()
	for i, claim := range state.claims {
		if claim.owner == job {
			claim.owner = nil
			claim.failed = crashed && !claim.ok
		}
		claim.users--
		if claim.users == 0 {
			delete(s.active, claimKey{generation: state.generation, text: job.texts[i]})
		}
	}
	s.mu.Unlock()
	s.wake()
}

// textPlacement is where one text sits inside a joined batch. offset is its byte
// offset in the batch text; index is its position in the caller's text slice.
type textPlacement struct {
	index  int
	offset int
}

// planBatches joins the pending texts into batches of at most batchChunkBytes
// and records where each text landed. A text longer than the budget is sent
// alone, unchanged, so a long or non-Latin text is never split by this layer and
// its byte offsets stay exact.
func planBatches(texts []string, pending []int) (chunks []string, placements [][]textPlacement) {
	var current string
	var currentPlacements []textPlacement
	flush := func() {
		if currentPlacements == nil {
			return
		}
		chunks = append(chunks, current)
		placements = append(placements, currentPlacements)
		current, currentPlacements = "", nil
	}
	for _, index := range pending {
		text := texts[index]
		if currentPlacements != nil && len(current)+len(batchSeparator)+len(text) > batchChunkBytes {
			flush()
		}
		if currentPlacements != nil {
			current += batchSeparator
		}
		currentPlacements = append(currentPlacements, textPlacement{index: index, offset: len(current)})
		current += text
	}
	flush()
	return chunks, placements
}

// mapBatchSpans turns one batch result back into per-text spans. Only a span
// that lies wholly inside its own text is kept: a model span that reached across
// the separator between two joined texts describes neither of them, and clipping
// it would produce an offset that may split a UTF-8 rune.
func mapBatchSpans(texts []string, placements []textPlacement, spans []privacy.Found, out [][]privacy.Found) {
	for _, placement := range placements {
		start := placement.offset
		end := start + len(texts[placement.index])
		for _, span := range spans {
			if span.Start < start || span.End > end {
				continue
			}
			out[placement.index] = append(out[placement.index], privacy.Found{
				Start: span.Start - start,
				End:   span.End - start,
				Label: span.Label,
			})
		}
	}
}

// groupEnd is the end of the next IPC group within the protocol's request byte
// bound. One IPC batch stays under that bound; chunks are at most
// batchChunkBytes each, so this only splits an unusually long pending set.
func groupEnd(chunks []string, start int) (int, int) {
	end, size := start, 0
	for end < len(chunks) {
		next := size + len(chunks[end])
		if end > start && next > maxRequestBytes-8 {
			break
		}
		size = next
		end++
	}
	return end, size
}
