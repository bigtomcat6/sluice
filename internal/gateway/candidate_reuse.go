package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"slices"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// RequestEvaluationCache is local to one immutable request and is not safe for
// concurrent use. It keeps the original strict parse, a few bodyless preflight
// results and only the last selected body. A nonconsecutive selected-body hit
// would require retaining another full rewrite; rebuild it instead.
type RequestEvaluationCache struct {
	source    *upstream.CandidateSourceBody
	sourceErr error

	preflights [4]candidatePreflight
	next       int

	bodyKey candidateBodyKey
	full    CandidateEvaluation
	fullErr error
	hasBody bool

	// request is the one request-level strict analysis shared by the fast
	// admission path. A nil analysis means it was never needed; an analysis
	// with ok=false falls back to the per-candidate path.
	request *candidateRequestAnalysis

	// audit memoizes protocol media inspections over the exact source, native
	// source and selected bodies this request actually assembles. It is
	// request-local fallback for callers that did not use the validator.
	audit        protocol.RequestAuditCache
	nativeSource candidateSourceScratch

	// deferredTop is the one assembled body top of the most recent fast
	// admission result that still has to materialize. A caller materializes the
	// candidate it just evaluated, so one slot is enough; a different key must
	// rebuild instead of borrowing another candidate's body. The slot is owned
	// by this cache, consumed read-only and cleared once spent.
	deferredKey  candidateBodyKey
	deferredTop  map[string]json.RawMessage
	deferredSend upstream.ThinkingSendRequirement
	deferredOK   bool
}

// candidateSourceKey also includes the model and target API used by the tools
// preflight. A raw Responses candidate and a converting target can reach
// different verdicts for the same source body.
type candidateSourceKey struct {
	overlays candidateOverlays
	limit    int64
	model    string
	api      string
}

// candidateSourceScratch holds at most one assembled source body. It is offered
// by the tools preflight and consumed once by the complete evaluation, so a
// native candidate is assembled at most once per candidate instead of once per
// stage. A key mismatch always rebuilds; nothing is retained across candidates.
type candidateSourceScratch struct {
	key          candidateSourceKey
	body         json.RawMessage
	strippedHash [32]byte
	strippedLen  int
	needs        bool
	valid        bool
}

func (c *candidateSourceScratch) take(route configured.Route, limit int64) *candidateSourceScratch {
	saved := *c
	*c = candidateSourceScratch{}
	if saved.valid && saved.key.limit == limit && saved.key.model == route.UpstreamModel &&
		saved.key.api == route.API &&
		saved.key.overlays.equal(overlaysFor(upstream.NativeSourceOverlayRoute(route))) {
		return &saved
	}
	return nil
}

func (c *RequestEvaluationCache) auditFor(req ValidatedRequest) *protocol.RequestAuditCache {
	if req.audit != nil {
		return req.audit
	}
	return &c.audit
}

type candidateOverlays [3]map[string]json.RawMessage

func overlaysFor(route configured.Route) candidateOverlays {
	return candidateOverlays{route.ProviderBody, route.ModelBody, route.EndpointBody}
}

func (a candidateOverlays) equal(b candidateOverlays) bool {
	for i, overlay := range a {
		if len(overlay) != len(b[i]) {
			return false
		}
		for key, value := range overlay {
			other, ok := b[i][key]
			if !ok || !bytes.Equal(value, other) {
				return false
			}
		}
	}
	return true
}

type candidatePreflight struct {
	overlays candidateOverlays
	model    string
	api      string
	limit    int64
	needs    bool
	err      error
	valid    bool
}

// candidateBodyKey covers the complete evaluation after reservation: the wire
// transformation, typed refusal target, fit and capability gates. Responses
// passthroughs can only share a body if they make the same issuer decision.
type candidateBodyKey struct {
	modelID, thinking, upstreamModel, api, baseURL string
	reasoningField, thinkingStyle, templateID      string
	openRouterQuantizations                        []string
	overlays                                       candidateOverlays
	budget                                         RequestBudget
	limit                                          configured.Limit
	capsPresent, tools, images                     bool
	dropResponsesHistory                           bool
}

func makeBodyKey(req ValidatedRequest, route configured.Route, budget RequestBudget) candidateBodyKey {
	k := candidateBodyKey{
		modelID: route.ModelID, thinking: route.Thinking, upstreamModel: route.UpstreamModel,
		api: route.API, baseURL: route.BaseURL, reasoningField: route.ReasoningField,
		thinkingStyle: route.ThinkingStyle, templateID: route.TemplateID,
		openRouterQuantizations: route.OpenRouterQuantizations, overlays: overlaysFor(route),
		budget: budget, limit: route.Limit, dropResponsesHistory: rawResponsesCandidate(req, route) && !req.History.Allows(route),
	}
	if c := route.Capabilities; c != nil {
		k.capsPresent, k.tools, k.images = true, c.Tools, c.Images
	}
	return k
}

func bodyKeyEqual(a, b candidateBodyKey) bool {
	return a.modelID == b.modelID && a.thinking == b.thinking &&
		a.upstreamModel == b.upstreamModel && a.api == b.api && a.baseURL == b.baseURL &&
		a.reasoningField == b.reasoningField && a.thinkingStyle == b.thinkingStyle && a.templateID == b.templateID &&
		a.dropResponsesHistory == b.dropResponsesHistory &&
		a.budget == b.budget && a.limit == b.limit && a.capsPresent == b.capsPresent && a.tools == b.tools && a.images == b.images &&
		slices.Equal(a.openRouterQuantizations, b.openRouterQuantizations) && a.overlays.equal(b.overlays)
}

func NewRequestEvaluationCache() *RequestEvaluationCache {
	return &RequestEvaluationCache{}
}

func (c *RequestEvaluationCache) analysis(req ValidatedRequest) *upstream.CandidateSourceBody {
	if c.source == nil && c.sourceErr == nil {
		if snapshot := req.RequestSnapshot(); snapshot != nil {
			c.source = upstream.CandidateSourceBodyFromTop(snapshot.Top())
		} else {
			c.source, c.sourceErr = upstream.ParseCandidateSourceBody(req.Body)
		}
	}
	return c.source
}

// CandidateSourceNeedsToolsReuse memoizes the ordinary preflight for the exact
// source assembly overlays. Chat tool inspection ignores the wire model; native
// decoders can consume it. Reservations still run at the original stage.
func CandidateSourceNeedsToolsReuse(cache *RequestEvaluationCache, req ValidatedRequest, route configured.Route) (bool, error) {
	if cache == nil || req.Carry.Replaying() {
		return CandidateSourceNeedsTools(req, route)
	}
	cache.nativeSource = candidateSourceScratch{}
	if err := reserveCandidateSource(req, route); err != nil {
		return false, err
	}
	if needs, ok := cache.sourceNeedsToolsAdmission(req, route); ok {
		return needs, nil
	}
	return candidateSourceNeedsToolsReserved(cache, req, route, true)
}

// CandidateSourceNeedsToolsComplete is the pre-A3 complete preflight path. It
// keeps the request-scoped source/preflight memoization but never takes the
// request-level fast path; the pinned benchmark baseline and differential
// references use it.
func CandidateSourceNeedsToolsComplete(cache *RequestEvaluationCache, req ValidatedRequest, route configured.Route) (bool, error) {
	if cache == nil || req.Carry.Replaying() {
		return CandidateSourceNeedsTools(req, route)
	}
	cache.nativeSource = candidateSourceScratch{}
	if err := reserveCandidateSource(req, route); err != nil {
		return false, err
	}
	return candidateSourceNeedsToolsReserved(cache, req, route, false)
}

// candidateSourceNeedsToolsReserved is the original assembly preflight after
// the caller has already reserved the candidate source envelope.
func candidateSourceNeedsToolsReserved(cache *RequestEvaluationCache, req ValidatedRequest, route configured.Route, keepAssembly bool) (bool, error) {
	sourceRoute := upstream.NativeSourceOverlayRoute(route)
	overlays := overlaysFor(sourceRoute)
	limit := req.bodyLimits().HardCapLimit()
	model := route.UpstreamModel
	if sourceProtocol(req) == protocol.OpenAIChat {
		model = ""
	}
	for _, p := range &cache.preflights {
		if p.valid && p.model == model && p.api == route.API && p.limit == limit && p.overlays.equal(overlays) {
			return p.needs, p.err
		}
	}
	var body json.RawMessage
	var err error
	if source := cache.analysis(req); source != nil {
		body, err = source.AssembleNativeWithin(sourceRoute, limit)
	} else {
		err = cache.sourceErr
	}
	stripped, err := stripCandidateSource(req, body, err)
	needs, err := checkCandidateSourceToolsCached(cache.auditFor(req), req, route, stripped, err)
	if keepAssembly && err == nil && !rawChatCandidate(req, route) {
		cache.nativeSource = candidateSourceScratch{
			key: candidateSourceKey{overlays: overlays, limit: limit, model: route.UpstreamModel, api: route.API}, body: body,
			strippedHash: sha256.Sum256(stripped), strippedLen: len(stripped), needs: needs, valid: true,
		}
	}
	cache.preflights[cache.next] = candidatePreflight{overlays: overlays, model: model, api: route.API, limit: limit, needs: needs, err: err, valid: true}
	cache.next = (cache.next + 1) % len(cache.preflights)
	return needs, err
}

// EvaluateCandidateReuse shares the strict original parse for Chat assembly
// and memoizes identical evaluations. The returned selected body is read-only.
func EvaluateCandidateReuse(cache *RequestEvaluationCache, req ValidatedRequest, route configured.Route, budget RequestBudget) (CandidateEvaluation, error) {
	if cache == nil || req.Carry.Replaying() {
		return evaluateCandidate(req, route, budget)
	}
	if err := checkCapacityInputs(route, budget); err != nil {
		return CandidateEvaluation{}, err
	}
	if err := req.bodyLimits().ReserveConservative(assemblyEnvelope(req, route)); err != nil {
		return CandidateEvaluation{}, sizeRefusal(err)
	}
	return evaluateCandidateReuseReserved(cache, req, route, budget)
}

// evaluateCandidateReuseReserved is the complete candidate evaluation after
// the caller has already performed the capacity check and conservative
// reservation. Admission uses it so a fallback does not reserve twice.
func evaluateCandidateReuseReserved(cache *RequestEvaluationCache, req ValidatedRequest, route configured.Route, budget RequestBudget) (CandidateEvaluation, error) {
	nativeSource := cache.nativeSource.take(route, req.bodyLimits().HardCapLimit())
	key := makeBodyKey(req, route, budget)
	if cache.hasBody && bodyKeyEqual(cache.bodyKey, key) {
		return cache.full, cache.fullErr
	}
	cache.full = CandidateEvaluation{}
	var selected SelectedRequest
	var err error
	if rawChatCandidate(req, route) {
		body, lossy, stripErr := stripSameWireUnknown(protocol.OpenAIChat, req)
		if stripErr != nil {
			selected, err = SelectedRequest{}, stripErr
		} else {
			var thinking upstream.ThinkingSendRequirement
			source := cache.analysis(req)
			if len(lossy) > 0 {
				// Unknown siblings force a sanitized source. The cached strict
				// source still describes the original bytes, so parse the
				// stripped body for this exact assembly; no overlay is filtered.
				source, err = upstream.ParseCandidateSourceBody(body)
			}
			if err == nil && source != nil {
				body, thinking, err = source.AssembleChatWithin(route, req.bodyLimits().HardCapLimit())
			} else if err == nil {
				err = cache.sourceErr
			}
			// Use the original validation and output patch on the assembled
			// body, then measure fit from the final effective body, not the
			// input.
			selected, err = finishSelectedChat(req, route, false, &budget.Output, body, thinking, lossy, err)
		}
	} else {
		selected, err = validateSelectedRequest(req, route, false, &budget.Output, nativeSource)
	}
	eval, err := evaluateSelectedCandidateCache(cache.auditFor(req), req, route, budget, selected, err)
	cache.bodyKey, cache.full, cache.fullErr, cache.hasBody = key, eval, err, true
	return eval, err
}
