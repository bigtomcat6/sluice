package privacy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
)

// Engine owns the immutable detector dependencies for final request masking.
// It selects no route, performs no I/O beyond the injected finder, and stores
// no process-global state.
type Engine struct {
	store *TokenStore
	model ModelFinder
	// reuse is the other installed detector whose cached results may stand in
	// for texts the current detector never read. It is consulted only through
	// its cache; it is never loaded or queued.
	reuse *ReuseSource
	// Service supplies the live fence for cache-only results that bypass Find.
	checkDetectorEpoch func(Policy) error
	// Instance-local test seam for cancellation in request-local planning.
	onRequestKnownScan func(buildWork int)
}

// NewEngine builds a masking engine over the existing token store and optional
// model finder. A nil finder is allowed only while the frozen policy has model
// detection disabled.
func NewEngine(store *TokenStore, model ModelFinder) *Engine {
	return &Engine{store: store, model: model}
}

// WithCachedReuse adds the other installed detector as a cache-only result
// source. It changes nothing when the frozen policy disables model detection.
func (e *Engine) WithCachedReuse(source ReuseSource) *Engine {
	if e == nil {
		return nil
	}
	e.reuse = &source
	return e
}

// Prepared is one request's result. A failed request still returns a non-nil
// Prepared with safe stats/hits, but Body and Restorer are nil. Every caller
// must Close a non-nil Prepared.
type Prepared struct {
	mu              sync.Mutex
	body            json.RawMessage
	hits            []Hit
	restorer        *Restorer
	capture         Capture
	stats           ProcessingStats
	lease           *MappingLease
	opaqueMedia     bool
	sealedReasoning bool
	closed          bool
}

// Body returns an independent read-only copy of the final body. It is nil when
// the request is blocked, failed, canceled, or already closed.
func (p *Prepared) Body() json.RawMessage {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.body == nil {
		return nil
	}
	return append(json.RawMessage(nil), p.body...)
}

// BodyBounded is Body with a pre-copy size check: a body larger than maxBytes is
// refused without being copied, so a temporary oversize body cannot first be
// duplicated and then rejected. ok is false when there is no body or it does not
// fit; the caller keeps its summary either way.
func (p *Prepared) BodyBounded(maxBytes int) (json.RawMessage, bool) {
	if p == nil || maxBytes <= 0 {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.body == nil || len(p.body) > maxBytes {
		return nil, false
	}
	body := make(json.RawMessage, len(p.body))
	copy(body, p.body)
	return body, true
}

// HasOpaqueMedia reports whether the final body carried an admitted opaque
// media slot. It is derived from that final body, not from the route or a
// caller-supplied request flag, so an overlay that adds or removes media is
// reflected. The marker never contains a URL, base64 or other media value.
func (p *Prepared) HasOpaqueMedia() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opaqueMedia
}

// DiagnosticSummaryOnly reports whether a request's body, snips and originals
// must be excluded from private diagnostic capture.
func (p *Prepared) DiagnosticSummaryOnly() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opaqueMedia || p.sealedReasoning
}

// Hits returns a copy of the safe request-local hit summary.
func (p *Prepared) Hits() []Hit {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || len(p.hits) == 0 {
		return nil
	}
	out := make([]Hit, len(p.hits))
	copy(out, p.hits)
	return out
}

// Restorer returns this request's opaque restoration handle, or nil when no
// successful masked body exists.
func (p *Prepared) Restorer() *Restorer {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	return p.restorer
}

// Capture returns the request-scoped originals by hit ID. The value remains a
// usable immutable copy after Close; Prepared.Capture() returns zero after
// Close, matching the caller's documented clone-before-close order.
func (p *Prepared) Capture() Capture {
	if p == nil {
		return Capture{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return Capture{}
	}
	return p.capture
}

// Stats returns a plain immutable value.
func (p *Prepared) Stats() ProcessingStats {
	if p == nil {
		return ProcessingStats{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}

// Close releases this request's active mapping and drops its body, hits,
// restorer and capture. It is idempotent and safe to call concurrently.
func (p *Prepared) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	lease := p.lease
	restorer := p.restorer
	p.lease = nil
	p.body = nil
	p.hits = nil
	p.restorer = nil
	p.capture = Capture{}
	p.mu.Unlock()
	if restorer != nil {
		restorer.Close()
	}
	if lease != nil {
		lease.Close()
	}
}

func (p *Prepared) String() string {
	if p == nil {
		return "privacy.Prepared<nil>"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return fmt.Sprintf("privacy.Prepared{body:%t hits:%d restorer:%t mask_wait:%s model_wait:%s}",
		len(p.body) > 0, len(p.hits), p.restorer != nil, p.stats.Masking, p.stats.ModelWait)
}

func (p *Prepared) GoString() string { return p.String() }

// MaskJSON masks one already-final Chat request body. It is the legacy entry
// and keeps every existing Chat path rule.
func (e *Engine) MaskJSON(ctx context.Context, p Policy, scope Scope, body json.RawMessage, priority Priority) (*Prepared, error) {
	return e.MaskProtocolJSON(ctx, p, scope, protocol.OpenAIChat, body, priority)
}

// MaskProtocolJSON masks one already-final request body for the selected
// protocol. The input is copied before any potentially slow model call. On any
// failure the returned Prepared is non-nil but cannot dispatch; the caller must
// still Close it.
func (e *Engine) MaskProtocolJSON(ctx context.Context, p Policy, scope Scope, id protocol.ID, body json.RawMessage, priority Priority) (prep *Prepared, err error) {
	start := time.Now()
	prep = &Prepared{stats: ProcessingStats{ModelArtifact: p.ModelArtifact()}}
	defer func() {
		prep.stats.Masking = time.Since(start)
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	if e == nil || e.store == nil || e.store.tokenStoreState == nil {
		return prep, unavailableReasonError(ReasonServiceNotReady)
	}
	if p.data == nil {
		return prep, unavailableReasonError(ReasonPolicyAbsent)
	}
	if err := maskingContextError(ctx); err != nil {
		return prep, err
	}
	limits := requestbudget.LimitsFrom(ctx)
	if err := limits.ReserveMeasured(int64(len(body))); err != nil {
		return prep, budgetRefusal(err)
	}
	if !utf8.Valid(body) {
		return prep, invalidError()
	}
	if err := jsonstrict.CheckNoDuplicateKeys(body); err != nil {
		if errors.Is(err, jsonstrict.ErrTooLarge) {
			return prep, payloadTooLargeError()
		}
		return prep, invalidError()
	}
	// Audit the final body before the Enabled early return or provider
	// exemption can bypass the media permission. This also runs when detection
	// is disabled: media still requires the frozen opt-in.
	opaqueMedia, sealedReasoning, err := inspectRequestPrivacyCached(protocol.RequestAuditCacheFrom(ctx), p, id, body, limits.HardCapLimit())
	if err != nil {
		return prep, err
	}
	raw := append(json.RawMessage(nil), body...)
	prep.opaqueMedia, prep.sealedReasoning = opaqueMedia, sealedReasoning
	settings := p.data.settings
	if !settings.Enabled {
		prep.body = raw
		return prep, nil
	}
	if id == protocol.SystemOne {
		// System One decision questions have no approved masking profile. A
		// disabled policy and the existing local-provider exemption return above
		// without entering here; every other enabled target is blocked before a
		// mapping lease or the generic conversation walker can touch business
		// state. There is no capture, replacement or restorer to dispatch.
		return prep, blockedError()
	}

	lease, err := e.store.beginContext(ctx, scope, p)
	if err != nil {
		return prep, maskingStoreError(err)
	}
	prep.lease = lease

	if err := maskingContextError(ctx); err != nil {
		return prep, err
	}
	texts, err := collectProtocolTextsWithin(id, raw, limits, walkOptions{vibeAttribution: scope.VibeAttribution})
	if err != nil {
		if errors.Is(err, errInvalidJSON) {
			return prep, invalidError()
		}
		return prep, maskingStoreError(err)
	}
	modelMatches := make([][]Found, len(texts))
	var chunked []bool
	var chunkedMasks [][][2]int
	maxText := 0
	for i, text := range texts {
		if i&1023 == 0 {
			if err := maskingContextError(ctx); err != nil {
				return prep, err
			}
		}
		if len(text) > maxText {
			maxText = len(text)
		}
	}
	historyMatches, err := lease.knownBatchContext(ctx, texts, maxText)
	if err != nil {
		return prep, err
	}
	if settings.ModelEnabled {
		if e.model == nil {
			return prep, unavailableReasonError(ReasonDetectorNotReady)
		}
		if err := maskingContextError(ctx); err != nil {
			return prep, err
		}
		// Keep the frozen selection epoch on the context used for cache misses,
		// so Find can return a retryable timeout if the detector was retired.
		if p.detectorEpoch != 0 {
			ctx = WithDetectorEpoch(ctx, p.detectorEpoch)
		}
		detected, findErr := e.detectTexts(ctx, p, texts, priority)
		prep.stats.ModelWait += detected.wait
		if findErr != nil {
			return prep, maskingModelError(findErr)
		}
		prep.stats.ReusedTexts, prep.stats.ReusedModel = detected.reused, detected.reusedModel
		prep.stats.ActualModelArtifact = detected.actual
		modelMatches = detected.matches
		if chunked = detected.chunked; chunked != nil {
			chunkedMasks = make([][][2]int, len(texts))
		}
	}
	if err := maskingContextError(ctx); err != nil {
		return prep, err
	}

	type resolvedUnit struct {
		text       string
		candidates []Candidate
	}
	unitCandidates := make([][]Candidate, len(texts))
	baseResolved := make([][]Candidate, len(texts))
	requestKnown := knownIndex{onScan: e.onRequestKnownScan}
	for i, text := range texts {
		candidates, err := FindCandidates(text, p)
		if err != nil {
			return prep, maskingStoreError(err)
		}
		all := make([]Candidate, 0, len(candidates)+len(modelMatches[i])+8)
		all = append(all, candidates...)
		all = append(all, historyMatches[i]...)
		for _, found := range modelMatches[i] {
			candidate, status := modelCandidate(text, found)
			switch status {
			case modelCandidateInvalid:
				return prep, unavailableReasonError(ReasonDetectorFailure)
			case modelCandidateIgnored:
				continue
			}
			all = append(all, candidate)
		}
		actionable, err := actionableCandidates(text, p, all)
		if err != nil {
			if settings.ModelEnabled && len(modelMatches[i]) > 0 {
				return prep, unavailableReasonError(ReasonDetectorFailure)
			}
			return prep, maskingStoreError(err)
		}
		if chunked != nil && chunked[i] {
			chunkedMasks[i] = chunkedMaskUnions(actionable)
		}
		resolved := resolveOverlaps(actionable)
		unitCandidates[i] = all
		baseResolved[i] = resolved
		for _, candidate := range resolved {
			if err := maskingContextError(ctx); err != nil {
				return prep, err
			}
			value := text[candidate.Start:candidate.End]
			if lease.knownEligibleLocked(candidate.Kind, value) {
				requestKnown.add(candidate.Kind, value)
			}
		}
	}
	resolvedUnits := make([]resolvedUnit, len(texts))
	requestMachine, err := requestKnown.buildContext(ctx, maxText, lease.knownEligibleLocked)
	if err != nil {
		return prep, err
	}
	var blocked blockAccumulator
	for i, text := range texts {
		resolved := baseResolved[i]
		if len(requestKnown.values) != 0 {
			all := append([]Candidate(nil), unitCandidates[i]...)
			ephemeral, _, err := requestMachine.scanContext(ctx, text)
			if err != nil {
				return prep, err
			}
			for j := range ephemeral {
				if j&1023 == 0 {
					if err := maskingContextError(ctx); err != nil {
						return prep, err
					}
				}
				ephemeral[j].Action = actionFor(settings, ephemeral[j].Kind)
			}
			ephemeral, err = knownOutsidePlaceholders(ctx, text, ephemeral)
			if err != nil {
				return prep, err
			}
			all, err = mergeRequestKnown(ctx, all, ephemeral, baseResolved[i])
			if err != nil {
				return prep, err
			}
			resolved, err = ResolveCandidates(text, p, all)
			if err != nil {
				if settings.ModelEnabled && len(modelMatches[i]) > 0 {
					return prep, unavailableReasonError(ReasonDetectorFailure)
				}
				return prep, maskingStoreError(err)
			}
		}
		resolvedUnits[i] = resolvedUnit{text: text, candidates: resolved}
		blocked.add(resolved, text)
	}
	if len(blocked.hits) > 0 {
		prep.hits = blocked.hits
		return prep, blockedError()
	}
	for i, unions := range chunkedMasks {
		if !preserveChunkedMasks(resolvedUnits[i].candidates, unions, settings.PreserveFormat) {
			return prep, unavailableReasonError(ReasonDetectorFailure)
		}
	}

	plans := make([]string, len(texts))
	var plannedBytes int64
	hits := make([]Hit, 0)
	hitGroups := make(map[hitGroupKey]int)
	captureValues := make(map[string]string)
	for i, unit := range resolvedUnits {
		text := unit.text
		replacements := make([]unitReplacement, 0)
		for _, candidate := range unit.candidates {
			value := text[candidate.Start:candidate.End]
			placeholder := ""
			if candidate.Action == maskAction {
				placeholder, err = lease.Replace(candidate.Kind, value)
				if err != nil {
					return prep, maskingStoreError(err)
				}
				replacements = append(replacements, unitReplacement{
					start: candidate.Start,
					end:   candidate.End,
					value: placeholder,
				})
			}
			key := hitGroupKey{
				kind:        candidate.Kind,
				value:       value,
				by:          candidate.By,
				action:      candidate.Action,
				placeholder: placeholder,
			}
			if index, ok := hitGroups[key]; ok {
				hits[index].Count++
				continue
			}
			hitID := strconv.Itoa(len(hits))
			hits = append(hits, Hit{
				ID:          hitID,
				Kind:        candidate.Kind,
				By:          candidate.By,
				Action:      candidate.Action,
				Placeholder: placeholder,
				Length:      len(value),
				Count:       1,
			})
			hitGroups[key] = len(hits) - 1
			captureValues[hitID] = value
		}
		plans[i], err = applyUnitReplacementsWithin(text, replacements, limits.HardCapLimit(), limits.Hold, plannedBytes)
		if err != nil {
			prep.hits = hits
			if errors.Is(err, errInvalidJSON) {
				return prep, unavailableError()
			}
			return prep, maskingStoreError(err)
		}
		if len(replacements) > 0 {
			plannedBytes += int64(len(plans[i]))
		}
	}

	if err := maskingContextError(ctx); err != nil {
		prep.hits = hits
		return prep, err
	}
	out, err := transformProtocolTextsWithin(id, raw, plans, limits, walkOptions{vibeAttribution: scope.VibeAttribution})
	if err != nil {
		prep.hits = hits
		if errors.Is(err, errInvalidJSON) {
			return prep, unavailableError()
		}
		return prep, maskingStoreError(err)
	}
	if err := limits.CheckMeasured(int64(len(out))); err != nil {
		prep.hits = hits
		return prep, budgetRefusal(err)
	}
	if !utf8.Valid(out) || jsonstrict.CheckNoDuplicateKeys(out) != nil {
		prep.hits = hits
		return prep, unavailableError()
	}
	if err := maskingContextError(ctx); err != nil {
		prep.hits = hits
		return prep, err
	}
	if priority == RequestPriority {
		if err := lease.PublishKnown(); err != nil {
			prep.hits = hits
			return prep, maskingStoreError(err)
		}
	}
	prep.body = append(json.RawMessage(nil), out...)
	prep.hits = hits
	prep.capture = newCapture(captureValues)
	prep.restorer = &Restorer{lease: lease}
	return prep, nil
}

// detectedBatch is one request's model detection: one result per collected
// text, the optional chunked flags bound to those results, the measured queue
// wait of the current detector, and the count/identity of texts whose result
// came from the other installed detector's cache.
type detectedBatch struct {
	matches     [][]Found
	chunked     []bool
	wait        time.Duration
	reused      int
	reusedModel ModelIdentity
	// actual is the optional engine identity that produced the complete
	// result. Zero means the frozen policy identity itself (the Go engine).
	actual ModelIdentity
}

// detectTexts resolves every text's model detection in one fixed order: the
// selected engine's cache first, another installed detector's valid cache
// second, and only the remaining texts from the selected detector itself. The
// optional engine is attempted as a whole batch; if it fails before producing a
// complete result, every one of its cache hits and partial reads is discarded
// and the original texts are retried from scratch: FP16 to signed INT8, then
// to Go if eligible. A caller cancellation, a policy/identity refusal or a typed
// request-local admission refusal is never retried.
func (e *Engine) detectTexts(ctx context.Context, p Policy, texts []string, priority Priority) (detectedBatch, error) {
	engine := p.ModelEngine()
	threads := p.ModelEngineThreads()
	if engine != ModelEngineORT {
		return e.detectTextsOn(WithModelEngine(ctx, ModelEngineGo, 0), p, texts, priority, ModelEngineGo)
	}
	var fp16 bool
	if selector, ok := e.model.(ModelEngineVariantPreselector); ok {
		engine, threads, fp16 = selector.PreselectModelEngineVariant(p.ModelArtifact(), engine, threads)
	} else if selector, ok := e.model.(ModelEnginePreselector); ok {
		engine, threads = selector.PreselectModelEngine(p.ModelArtifact(), engine, threads)
	}
	primary, err := e.detectTextsOn(WithModelEngineVariant(ctx, engine, threads, fp16), p, texts, priority, engine)
	if err == nil || engine != ModelEngineORT {
		return primary, err
	}
	if fp16 && errors.Is(err, ErrDetectorFP16Fallback) {
		// The experimental session failed before a complete result. Discard it
		// and retry every original text on the signed INT8 helper; only if that
		// also fails does the existing whole-preparation Go retry run.
		if ctxErr := maskingDetectorContextError(ctx); ctxErr != nil {
			return primary, maskingModelError(ctxErr)
		}
		signed, signedErr := e.detectTextsOn(WithModelEngineVariant(ctx, ModelEngineORT, threads, false), p, texts, priority, ModelEngineORT)
		if signedErr == nil || !errors.Is(signedErr, ErrDetectorFallback) {
			return signed, signedErr
		}
		primary = signed
		err = signedErr
	}
	if !errors.Is(err, ErrDetectorFallback) {
		return primary, err
	}
	// The optional attempt did not complete. Its caller still owns the request
	// bound; an expired or canceled bound is the typed failure, not a retry. The
	// wall-clock deadline is checked too: its timer notification can lag.
	if ctxErr := maskingDetectorContextError(ctx); ctxErr != nil {
		return primary, maskingModelError(ctxErr)
	}
	return e.detectTextsOn(WithModelEngine(ctx, ModelEngineGo, 0), p, texts, priority, ModelEngineGo)
}

// detectTextsOn is the fixed cache-then-inference order for one selected
// engine. The context already carries that engine marker, so a cache-only
// lookup and a real Find use the same cache and claim scope.
func (e *Engine) detectTextsOn(ctx context.Context, p Policy, texts []string, priority Priority, engine string) (detectedBatch, error) {
	batch := detectedBatch{matches: make([][]Found, len(texts))}
	hit := make([]bool, len(texts))
	mark := func(index int, spans []Found, isChunked bool) {
		batch.matches[index] = spans
		hit[index] = true
		if isChunked {
			if batch.chunked == nil {
				batch.chunked = make([]bool, len(texts))
			}
			batch.chunked[index] = true
		}
	}
	acceptActual := func(actual ModelIdentity) error {
		if actual == (ModelIdentity{}) {
			return nil
		}
		if engine != ModelEngineORT || actual.Engine != engine {
			return unavailableReasonError(ReasonDetectorFailure)
		}
		batch.actual = actual
		return nil
	}

	// Rule 1: the current detector's own cache, read without entering Find. A
	// same-scope corrupt record is not a hit here: the current detector may still
	// read the text itself and replace it, so it stays a miss for Find. A reuse
	// source gets the stricter fail-closed rule below.
	if cached, ok := e.model.(CachedFinder); ok {
		result, err := cached.FindCached(ctx, texts, p.ModelArtifact())
		if err == nil {
			if shapeErr := cacheOnlyResultShape(result, p.ModelArtifact(), len(texts)); shapeErr != nil {
				return batch, shapeErr
			}
			if actualErr := acceptActual(result.ActualModelArtifact); actualErr != nil {
				return batch, actualErr
			}
			for index, present := range result.Hits {
				if present && (result.Malformed == nil || !result.Malformed[index]) {
					mark(index, result.Matches[index], result.Chunked != nil && result.Chunked[index])
				}
			}
		}
	}

	remaining := make([]int, 0, len(texts))
	for index := range texts {
		if !hit[index] {
			remaining = append(remaining, index)
		}
	}
	// Rule 2: the other installed detector's cache, only for texts the current
	// detector's cache did not already settle. Current cache precedence keeps a
	// text's bytes stable while both detectors hold it. The selected model is
	// never its own reuse source, so the optional and Go engines never read each
	// other's results here.
	if e.reuse != nil && len(remaining) > 0 {
		subset := make([]string, len(remaining))
		for i, index := range remaining {
			subset[i] = texts[index]
		}
		result, err := e.reuse.Finder.FindCached(ctx, subset, e.reuse.Identity)
		// Pure misses need no installation check. Validate hits and reported
		// corruption only once the source has passed the same handoff fence.
		if err == nil && cacheOnlyResultCandidate(result) && (e.reuse.Available == nil || e.reuse.Available(result.Proof)) {
			if shapeErr := cacheOnlyResultShape(result, e.reuse.Identity, len(subset)); shapeErr != nil {
				return batch, shapeErr
			}
			if cacheOnlyResultMalformed(result) {
				return batch, unavailableReasonError(ReasonDetectorFailure)
			}
			for i, present := range result.Hits {
				if present {
					mark(remaining[i], result.Matches[i], result.Chunked != nil && result.Chunked[i])
					batch.reused++
				}
			}
			if batch.reused > 0 {
				batch.reusedModel = e.reuse.Identity
			}
		}
	}

	remaining = remaining[:0]
	for index := range texts {
		if !hit[index] {
			remaining = append(remaining, index)
		}
	}
	if len(remaining) == 0 && e.checkDetectorEpoch != nil {
		return batch, e.checkDetectorEpoch(p)
	}
	// Rule 3: only the texts neither cache could settle are read by the current
	// detector. An unscanned text never dispatches: a Find failure propagates.
	if len(remaining) > 0 {
		subset := make([]string, len(remaining))
		for i, index := range remaining {
			subset[i] = texts[index]
		}
		result, err := e.model.Find(ctx, subset, priority, p.ModelArtifact())
		batch.wait += result.Wait
		if err != nil {
			return batch, err
		}
		if result.ModelArtifact != p.ModelArtifact() || len(result.Matches) != len(subset) ||
			(result.Chunked != nil && len(result.Chunked) != len(subset)) {
			return batch, unavailableReasonError(ReasonDetectorFailure)
		}
		if actualErr := acceptActual(result.ActualModelArtifact); actualErr != nil {
			return batch, actualErr
		}
		for i, index := range remaining {
			mark(index, result.Matches[i], result.Chunked != nil && result.Chunked[i])
		}
	}
	return batch, nil
}

type requestCandidateKey struct {
	start, end int
	kind       string
}

// mergeRequestKnown adds this request's ephemeral known matches without
// duplicating an exact base candidate, including a model span normalized by
// ResolveCandidates. The base candidate keeps its source priority, so a
// rule/model occurrence is not counted again as request-known.
func mergeRequestKnown(ctx context.Context, base, extra, normalizedBase []Candidate) ([]Candidate, error) {
	if len(extra) == 0 {
		return base, maskingContextError(ctx)
	}
	w := knownWork{ctx: ctx}
	seen := make(map[requestCandidateKey]struct{}, len(base)+len(normalizedBase))
	for _, candidate := range base {
		if !w.step() {
			return nil, w.err
		}
		seen[requestCandidateKey{start: candidate.Start, end: candidate.End, kind: candidate.Kind}] = struct{}{}
	}
	for _, candidate := range normalizedBase {
		if !w.step() {
			return nil, w.err
		}
		seen[requestCandidateKey{start: candidate.Start, end: candidate.End, kind: candidate.Kind}] = struct{}{}
	}
	for _, candidate := range extra {
		if !w.step() {
			return nil, w.err
		}
		key := requestCandidateKey{start: candidate.Start, end: candidate.End, kind: candidate.Kind}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		base = append(base, candidate)
	}
	return base, maskingContextError(ctx)
}

type hitGroupKey struct {
	kind        string
	value       string
	by          string
	action      string
	placeholder string
}

type blockAccumulator struct {
	hits   []Hit
	groups map[hitGroupKey]int
}

func (a *blockAccumulator) add(resolved []Candidate, text string) {
	for _, candidate := range resolved {
		if candidate.Action != blockAction {
			continue
		}
		value := text[candidate.Start:candidate.End]
		key := hitGroupKey{kind: candidate.Kind, value: value, by: candidate.By, action: candidate.Action}
		if index, ok := a.groups[key]; ok {
			a.hits[index].Count++
			continue
		}
		if a.groups == nil {
			a.groups = make(map[hitGroupKey]int)
		}
		a.hits = append(a.hits, Hit{
			ID:     strconv.Itoa(len(a.hits)),
			Kind:   candidate.Kind,
			By:     candidate.By,
			Action: candidate.Action,
			Length: len(value),
			Count:  1,
		})
		a.groups[key] = len(a.hits) - 1
	}
}

// modelKindAliases are the existing safe kind names accepted in addition to
// the model card's eight labels. There is deliberately no arbitrary uppercase
// kind fallback.
var modelKindAliases = map[string]string{
	"PERSON":  "PERSON",
	"ADDRESS": "ADDRESS",
	"PHONE":   "PHONE",
	"EMAIL":   "EMAIL",
	"ACCOUNT": "ACCOUNT",
	"SECRET":  "SECRET",
}

var ignoredModelLabels = map[string]bool{
	"private_url":  true,
	"private_date": true,
}

type modelCandidateStatus uint8

const (
	modelCandidateOK modelCandidateStatus = iota
	modelCandidateIgnored
	modelCandidateInvalid
)

func modelCandidate(text string, found Found) (Candidate, modelCandidateStatus) {
	if found.Start < 0 || found.End <= found.Start || found.End > len(text) ||
		!utf8.RuneStart(text[found.Start]) || (found.End < len(text) && !utf8.RuneStart(text[found.End])) {
		return Candidate{}, modelCandidateInvalid
	}
	kind, ok := modelKinds[found.Label]
	if !ok {
		kind, ok = modelKindAliases[found.Label]
	}
	if !ok {
		if ignoredModelLabels[found.Label] {
			return Candidate{}, modelCandidateIgnored
		}
		return Candidate{}, modelCandidateInvalid
	}
	return Candidate{Start: found.Start, End: found.End, Kind: kind, By: ByModel}, modelCandidateOK
}

// maskingDetectorContextError reports a detector attempt's ended caller bound,
// including a deadline whose timer notification has not been observed yet.
func maskingDetectorContextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func maskingContextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return timeoutError()
		}
		return &Error{Code: CodeCanceled}
	}
	return nil
}

func maskingModelError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return timeoutError()
	}
	if errors.Is(err, context.Canceled) {
		return &Error{Code: CodeCanceled}
	}
	var privacyErr *Error
	if errors.As(err, &privacyErr) && privacyErr != nil {
		switch privacyErr.Code {
		case CodeCanceled, CodeTimeout:
			return &Error{Code: privacyErr.Code, reason: privacyErr.reason}
		case CodePayloadTooLarge:
			// The detector answered that this request's own content cannot be
			// read. That is a request failure (413), not an unavailable
			// detector: the client must not be told to retry the same body, and
			// the source cause stays unknown so it is recorded as an ordinary
			// preparation refusal rather than a detector outage.
			return &Error{Code: CodePayloadTooLarge}
		case CodeConfigurationUnavailable:
			// This helper is only reached from the detector boundary. The PII
			// backend reports a bare configuration-unavailable when a Find
			// operation actually fails, so an unannotated cause here is a
			// detector failure, not an unknown broad configuration fault.
			reason := DiagnosticReason(privacyErr)
			if reason == ReasonUnknown {
				reason = ReasonDetectorFailure
			}
			return &Error{Code: privacyErr.Code, reason: reason}
		}
	}
	return unavailableReasonError(ReasonDetectorFailure)
}

func maskingStoreError(err error) error {
	var privacyErr *Error
	if errors.As(err, &privacyErr) && privacyErr != nil {
		switch privacyErr.Code {
		case CodeInvalid, CodeCanceled, CodeTimeout, CodePayloadTooLarge,
			CodeConfigurationUnavailable, CodeBudgetUnavailable, CodeBlocked:
			return &Error{Code: privacyErr.Code, reason: privacyErr.reason}
		}
	}
	return unavailableError()
}
