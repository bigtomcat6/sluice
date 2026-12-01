package pii

import (
	"context"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"

	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guard"
	"sluice/internal/privacy/pii/guardort"
)

// guardLabelMap maps the model's raw labels to the parent engine's supported
// labels. URL, IP address and date findings stay in the rules path: the engine
// already derives them from text, and its model mapping deliberately ignores
// private_url and private_date. Mapping url and ip_address to private_url keeps
// the label set valid for the cache and engine without letting the model
// duplicate the rules' work.
var guardLabelMap = map[string]string{
	"private_person":  "private_person",
	"private_address": "private_address",
	"phone":           "private_phone",
	"email":           "private_email",
	"account":         "account_number",
	"payment_card":    "account_number",
	"common_secret":   "secret",
	"url":             "private_url",
	"ip_address":      "private_url",
	"private_date":    "private_date",
}

// guardState is one job's progress between detector calls. A job's own turns
// read or write its progress; a queue refresh may only mark a completed claim
// and read the scheduling estimate, never copy an unfinished prefix. Adoption
// of a retained prefix happens under the claim lock when the job takes ownership
// in claimGuardCall. A request therefore runs at most one detector call per turn
// and the queue re-selects the shortest remaining work after each completed
// call.
type guardState struct {
	// matches and complete are indexed like the job's texts. A text is final
	// only once every planned piece was read and validated, or another job
	// published the identical text's result.
	matches  [][]privacy.Found
	complete []bool
	// read is the end offset of the last piece planned for each text. Planning
	// the rest of a partially read text resumes on its overlap.
	read []int
	// spans and reads accumulate one text's validated readings across calls.
	spans [][]guard.Span
	reads []int
	// pending is the job's admitted cache-miss set.
	pending   []int
	scannable []int
	// key, keyOK, generation, cache, claimScope and modelIdentity are the
	// engine-specific identity the job was admitted under. Results are
	// published only into that cache, generation and claim scope.
	key           cacheKey
	keyOK         bool
	generation    uint64
	engine        guardEngine
	cache         *detectionCache
	claimScope    *claimSet
	modelIdentity privacy.ModelIdentity
	claims        map[int]*textClaim
	// callTexts is scratch space for the preliminary call's distinct text
	// indexes, in plan order. It is used only under the claim lock.
	callTexts []int
}

func newGuardState(texts []string, pending []int) *guardState {
	return &guardState{
		matches:  make([][]privacy.Found, len(texts)),
		complete: make([]bool, len(texts)),
		read:     make([]int, len(texts)),
		spans:    make([][]guard.Span, len(texts)),
		reads:    make([]int, len(texts)),
		pending:  pending,
		claims:   make(map[int]*textClaim, len(pending)),
	}
}

// guardScheduledRead is the furthest offset a job's next call could start from
// for scheduling only: its own validated progress and, for a long text, any
// retained prefix. It never copies the prefix into the job state. Adoption
// happens only in claimGuardCall, atomically with ownership, so a queued waiter
// cannot hold a prefix that a later invalid result or reset must discard, and an
// offset read here cannot outlive an expiry that happened before its own turn.
//
// A prefix covering the whole text is never retained, so it cannot be mistaken
// for a complete result.
func (b *GuardBackend) guardScheduledRead(job *findJob, state *guardState, index int, retained bool) int {
	read := state.read[index]
	// Only a text cut into pieces can hold unfinished work; every text that
	// fits one piece either completed or was never read. Skipping the short
	// ones keeps queue refresh off the cache lock for ordinary text lists.
	if !retained || state.complete[index] || len(job.texts[index]) <= guardPieceBytes {
		return read
	}
	if progress := b.stateCache(state).peekGuardProgressRead(state.key, job.texts[index], state.generation); progress > read {
		read = progress
	}
	return read
}

// guardScannable measures remaining work without reserving unread texts. The
// retained prefix only informs the scheduling estimate; it is adopted when this
// job actually takes ownership of the text in claimGuardCall, so a waiter behind
// an interrupted scan still resumes at the first unfinished piece instead of
// re-reading the whole prefix.
func (b *GuardBackend) guardScannable(job *findJob, state *guardState) []int {
	scannable := state.scannable[:0]
	b.stateClaims(state).mu.Lock()
	defer b.stateClaims(state).mu.Unlock()
	waiting := false
	var previewOwners []*findJob
	for _, index := range state.pending {
		if state.complete[index] {
			continue
		}
		claim := state.claims[index]
		switch {
		case claim.ok && claim.owner != job:
			state.matches[index] = claim.matches
			state.complete[index] = true
		case claim.owner == nil || claim.owner == job:
			scannable = append(scannable, index)
		default:
			waiting = true
			if job.priority == privacy.RequestPriority && claim.owner.priority == privacy.PreviewPriority {
				previewOwners = append(previewOwners, claim.owner)
			}
		}
	}
	// Only a text cut into pieces can hold unfinished work; every text that fits
	// one piece either completed or was never read. Checking that first keeps
	// ordinary text lists off the cache lock entirely.
	hasLong := false
	for _, index := range scannable {
		if len(job.texts[index]) > guardPieceBytes {
			hasLong = true
			break
		}
	}
	retained := false
	if hasLong && state.keyOK {
		if cache := b.stateCache(state); cache != nil {
			retained = cache.guardProgressReady(state.key, state.generation)
		}
	}
	remaining := 0
	for _, index := range scannable {
		remaining += len(job.texts[index]) - b.guardScheduledRead(job, state, index, retained)
	}
	state.scannable = scannable
	job.remainingBytes.Store(int64(remaining))
	blocked := len(scannable) == 0 && waiting
	job.blocked.Store(blocked)
	if blocked {
		// A real request with no other work is waiting on these previews. The
		// queue promotes them into the real selection so unrelated real traffic
		// cannot starve the request behind them.
		for _, owner := range previewOwners {
			owner.wantedByReal.Store(true)
		}
	}
	return scannable
}

// claimGuardCall adopts, for every text in the call, any retained prefix that
// reaches farther than this job's own progress, and marks those texts owned by
// this job, atomically under the claim lock. A retained prefix was validated
// piece by piece before it was stored, so adopting it is exactly the work this
// job would have done. Adopting and owning in one step is what makes it safe:
// a queued waiter never holds a prefix that a later invalid result of its owner
// must discard, and a reset or eviction that happened before this turn simply
// leaves the job to read from its own progress.
//
// Rebuild the call from the available offsets without adding texts. A changed
// offset can change the piece sizes, so a candidate is only owned and its
// prefix only adopted once a piece for that text fits in the final call.
func (b *GuardBackend) claimGuardCall(job *findJob, state *guardState, call []guardPiece) []guardPiece {
	if b == nil || job == nil || state == nil || b.claims == nil || len(call) == 0 {
		return call
	}
	b.stateClaims(state).mu.Lock()
	defer b.stateClaims(state).mu.Unlock()
	texts := state.callTexts[:0]
	for _, piece := range call {
		if len(texts) == 0 || texts[len(texts)-1] != piece.text {
			texts = append(texts, piece.text)
		}
	}
	state.callTexts = texts
	// The text indexes are now separate, so the final call can reuse the
	// preliminary call's piece storage.
	call = call[:0]
	size := 0
	budget := guardCallBytes()
	for _, index := range texts {
		claim := state.claims[index]
		if claim == nil || (claim.owner != nil && claim.owner != job) {
			continue
		}
		text := job.texts[index]
		covered := state.read[index]
		var resume guardProgress
		// Only a text cut into pieces can have an unfinished prefix: a text
		// that fits one piece either completed or was never read.
		if !state.complete[index] && state.keyOK && len(text) > guardPieceBytes {
			if progress, ok := b.stateCache(state).getGuardProgress(state.key, text, state.generation); ok && progress.read > covered && progress.read < len(text) {
				resume = progress
				covered = progress.read
			}
		}
		before := len(call)
		var fits bool
		call, fits = appendGuardCallText(call, &size, budget, text, index, covered)
		if len(call) > before {
			claim.owner = job
			if resume.read != 0 {
				state.read[index] = resume.read
				state.reads[index] = resume.reads
				state.spans[index] = resume.spans
			}
		}
		if !fits {
			break
		}
	}
	return call
}

// guardNextCall proposes the next detector call over scannable texts, without
// taking ownership or adopting retained offsets.
func guardNextCall(texts []string, scannable []int, state *guardState) []guardPiece {
	var call []guardPiece
	size := 0
	budget := guardCallBytes()
	for _, index := range scannable {
		var fits bool
		call, fits = appendGuardCallText(call, &size, budget, texts[index], index, state.read[index])
		if !fits {
			break
		}
	}
	return call
}

// appendGuardCallText adds the next pieces in order, returning false if the
// byte or input bound prevented the text from fitting in its entirety. budget
// is the planning pass's snapshot, so a mode toggle cannot mix two limits
// inside one call.
func appendGuardCallText(call []guardPiece, size *int, budget int, text string, index, covered int) ([]guardPiece, bool) {
	for {
		piece := nextGuardPiece(text, index, covered)
		n := piece.end - piece.start
		if *size+n > budget || len(call) == guard.MaxBatchTexts {
			return call, false
		}
		call = append(call, piece)
		*size += n
		if piece.end == len(text) {
			return call, true
		}
		covered = piece.end
	}
}

// execGuardCall runs one planned detector call and records every input the model
// actually finished. Each validated input is bounded and thresholded against its
// own piece before it is offset into its text, and a text earns its result only
// once its last piece was read; a partial long text stays incomplete so a later
// attempt starts it at the same overlapping boundary. A finished text publishes
// its claim at once, so a waiter with the identical text adopts it instead of
// reading the bytes again.
func (b *GuardBackend) execGuardCall(workCtx, requestCtx context.Context, model *guardModel, job *findJob, state *guardState, call []guardPiece) (err error) {
	defer func() {
		if recover() != nil {
			err = codeError(CodeHelperFailed)
		}
	}()
	call = b.claimGuardCall(job, state, call)
	if len(call) == 0 {
		return nil
	}
	inputs := guardCallInputs(job.texts, call)
	stop := func() error {
		if b.switched(job) {
			return errPolicySwitched
		}
		if err := workCtx.Err(); err != nil {
			return err
		}
		return requestCtx.Err()
	}
	found, done, err := model.detector.FindBatchContextStop(workCtx, inputs, stop)
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, errPolicySwitched) {
		// Neither a request-local refusal nor a detector failure keeps progress.
		if errors.Is(err, guard.ErrTextTooLarge) {
			return err
		}
		// A request-level admission refusal is local to this call: the helper is
		// healthy, so it must not close the process, open the breaker or authorize
		// a Go fallback. Preserve the typed distinction so the worker can report
		// the refusal without treating capacity as a crash.
		if errors.Is(err, guardort.ErrCapacity) {
			return err
		}
		// The optional engine's transport or protocol failure stays identifiable
		// so the caller can stop and reap it, then retry the original texts on Go.
		if model.engine == guardEngineORT {
			return fmt.Errorf("%w: protocol", guardort.ErrUnavailable)
		}
		return codeError(CodeVerificationFailed)
	}
	if len(found) != len(call) || len(done) != len(call) {
		return codeError(CodeVerificationFailed)
	}
	for i := range call {
		if done[i] && !validGuardSpans(inputs[i], found[i]) {
			return codeError(CodeVerificationFailed)
		}
	}
	for i, piece := range call {
		text := piece.text
		// An interrupted call can leave some of its inputs unread.
		if !done[i] {
			continue
		}
		// Validate and threshold the raw detector result against its own piece
		// before anything is offset. An invalid label, score or boundary is a
		// detector failure, never a span that an overlap could absorb, and a
		// below-threshold reading can never be lifted by a more confident
		// overlapping one.
		if piece.end > state.read[text] {
			state.read[text] = piece.end
		}
		actionable := guardActionableSpans(found[i])
		if len(actionable) > 0 {
			state.reads[text]++
			state.spans[text] = append(state.spans[text], offsetGuardSpans(actionable, piece.start)...)
		}
		if piece.end != len(job.texts[text]) || state.complete[text] {
			continue
		}
		mapped, ok := guardTextMatches(job.texts[text], state.spans[text], state.reads[text])
		if !ok {
			return codeError(CodeVerificationFailed)
		}
		state.matches[text] = mapped
		state.complete[text] = true
	}
	// A malformed later input must not publish any result from this call.
	for _, piece := range call {
		if state.complete[piece.text] {
			b.stateClaims(state).publish(state.claims[piece.text], state.matches[piece.text])
		}
	}
	return err
}

// guardTextMatches turns one text's validated readings into the parent's spans.
// It is called only after every planned piece of that text was read, so the
// overlap merge sees all of its pieces and no partial text can be published.
func guardTextMatches(text string, readings []guard.Span, reads int) ([]privacy.Found, bool) {
	if readings == nil {
		return nil, true
	}
	if reads > 1 {
		readings = mergeGuardSpans(readings)
	}
	return guardFound(text, readings)
}

// offsetGuardSpans moves one piece's spans to their text's own bytes. The caller
// has already refused a span that reaches outside its piece, so every returned
// span is inside the caller's own text.
func offsetGuardSpans(found []guard.Span, offset int) []guard.Span {
	if len(found) == 0 {
		return nil
	}
	out := make([]guard.Span, len(found))
	for i, span := range found {
		out[i] = guard.Span{Start: span.Start + offset, End: span.End + offset, Label: span.Label, Score: span.Score}
	}
	return out
}

// validGuardSpans reports that every raw span is inside text, on rune
// boundaries, carries a label this backend maps and a finite score in [0,1].
func validGuardSpans(text string, spans []guard.Span) bool {
	for _, span := range spans {
		if math.IsNaN(span.Score) || math.IsInf(span.Score, 0) || span.Score < 0 || span.Score > 1 {
			return false
		}
		if _, ok := guardLabelMap[span.Label]; !ok {
			return false
		}
		if span.Start < 0 || span.End <= span.Start || span.End > len(text) ||
			!utf8.RuneStart(text[span.Start]) || (span.End < len(text) && !utf8.RuneStart(text[span.End])) {
			return false
		}
	}
	return true
}

// guardActionableSpans drops the readings under the publisher's threshold. It
// runs on one piece before anything is merged, so a low-confidence reading can
// never be lifted by an overlapping high-confidence span from another piece.
func guardActionableSpans(spans []guard.Span) []guard.Span {
	var out []guard.Span
	for _, span := range spans {
		if span.Score < guard.MinScore {
			continue
		}
		out = append(out, span)
	}
	return out
}

// guardFound reads one text and maps its spans. A span outside the parent label
// set, out of range, splitting a UTF-8 rune or carrying a non-finite score is a
// detector failure: no partial result is returned for that text.
func guardFound(text string, spans []guard.Span) ([]privacy.Found, bool) {
	if len(spans) == 0 {
		return nil, true
	}
	if !validGuardSpans(text, spans) {
		return nil, false
	}
	out := make([]privacy.Found, 0, len(spans))
	for _, span := range spans {
		out = append(out, privacy.Found{Start: span.Start, End: span.End, Label: guardLabelMap[span.Label]})
	}
	return out, true
}
