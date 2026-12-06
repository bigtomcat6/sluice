package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"slices"

	"sluice/internal/configured"
	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// candidateRequestAnalysis is the request-level part of admission: the source
// top-level object, one decoded request, the media count and the tool
// requirement. Everything here depends only on the admitted bytes, never on a
// candidate. It is computed at most once per admission and is read-only.
type candidateRequestAnalysis struct {
	source     *upstream.CandidateSourceBody
	media      protocol.MediaSummary
	needsTools bool
	estimate   int64
	ok         bool
}

// requestAnalysis builds or returns the one request-level analysis. Strict
// validation and the source decode run once here; every proven-safe candidate
// derives its facts from this object.
func (c *RequestEvaluationCache) requestAnalysis(req ValidatedRequest) *candidateRequestAnalysis {
	if c.request != nil {
		return c.request
	}
	analysis := &candidateRequestAnalysis{}
	c.request = analysis
	limits := req.bodyLimits()
	snapshot := req.RequestSnapshot()
	// The snapshot, when present, is the validator's one parse of exactly these
	// bytes, including the strict encoding proof. A request without one (only a
	// direct internal caller) keeps the original explicit Unicode gate plus the
	// validated media inspection.
	if snapshot == nil && !jsonstrict.ValidUnicode(req.Body) {
		return analysis
	}
	source := c.analysis(req)
	if source == nil {
		return analysis
	}
	media, ok := requestMediaFacts(snapshot, req)
	if !ok {
		return analysis
	}
	needsTools, ok := requestToolsFacts(snapshot, req)
	if !ok {
		return analysis
	}
	decoded, ok := estimateSourceRequest(snapshot, source, limits.HardCapLimit())
	if !ok {
		return analysis
	}
	analysis.source = source
	analysis.media = media
	analysis.needsTools = needsTools
	analysis.estimate = estimateDecodedInput(decoded)
	analysis.ok = true
	return analysis
}

// estimateSourceRequest decodes the source once for the admission estimate.
// With a matching snapshot it strips thinking on the already-parsed top and
// decodes that top directly, avoiding a re-marshal and a second source parse.
func estimateSourceRequest(snapshot *protocol.RequestSnapshot, source *upstream.CandidateSourceBody, limit int64) (*protocol.Request, bool) {
	if snapshot != nil && snapshot.Chat() {
		strippedTop, err := upstream.StripThinkingTop(protocol.OpenAIChat, snapshot.Top())
		if err != nil {
			return nil, false
		}
		decoded, err := snapshot.DecodeChatEstimate(strippedTop)
		return decoded, err == nil
	}
	// StripSourceThinking is the exact body estimateInputWithin decodes:
	// governed thinking controls are removed before the codec sees the body.
	stripped, err := source.StripThinkingWithin(protocol.OpenAIChat)
	if err != nil {
		return nil, false
	}
	decoded, _, err := protocol.DecodeRequestValidatedWithin(protocol.OpenAIChat, stripped, protocol.RequestOptions{}, limit)
	return decoded, err == nil
}

// requestMediaFacts returns the request-level media count from the validator's
// immutable snapshot when it describes these exact bytes; otherwise the
// original validated-boundary inspection runs. The snapshot replaces the
// protocol document scan and the per-request media walk, so the source body is
// never parsed again for admission.
func requestMediaFacts(snapshot *protocol.RequestSnapshot, req ValidatedRequest) (protocol.MediaSummary, bool) {
	if snapshot != nil && snapshot.Chat() {
		media, err := snapshot.Media()
		return media, err == nil
	}
	media, err := protocol.InspectRequestMediaValidatedWithin(protocol.OpenAIChat, req.Body, req.bodyLimits().HardCapLimit())
	return media, err == nil
}

// requestToolsFacts returns Chat tool/history presence from the same snapshot,
// or the original request-level scan when no snapshot covers these bytes.
func requestToolsFacts(snapshot *protocol.RequestSnapshot, req ValidatedRequest) (bool, bool) {
	if snapshot != nil && snapshot.Chat() {
		needs, err := snapshot.NeedsTools()
		return needs, err == nil
	}
	needs, err := protocol.ChatBodyNeedsTools(req.Body)
	return needs, err == nil
}

func chatAdmissionOverlaySafe(route configured.Route) bool {
	for _, overlay := range []map[string]json.RawMessage{route.ProviderBody, route.ModelBody, route.EndpointBody} {
		for key, value := range overlay {
			if !chatAdmissionOverlayKey(key, value) {
				return false
			}
		}
	}
	return true
}

// chatAdmissionOverlayKey lists the top-level Chat members an overlay may carry
// without invalidating the shared analysis. Content members are impossible in
// a version-5 instance overlay by construction, but the caller still rejects
// them defensively so a hand-built route cannot take the fast path.
func chatAdmissionOverlayKey(key string, value json.RawMessage) bool {
	switch key {
	case "temperature", "top_p", "presence_penalty", "frequency_penalty":
		return jsonNumberValue(value)
	case "top_k", "seed":
		return jsonIntegerValue(value)
	case "stop", "response_format", "stream_options":
		// These change the decoded shape between an absent and an overlaid
		// value in ways the shared estimate does not model. Keep the complete
		// path; production overlays use the scalar sampling fields below.
		return false
	case "parallel_tool_calls":
		return jsonBoolValue(value)
	case "max_tokens", "max_completion_tokens", "n":
		// The output rewrite replaces one limit and singleChoice owns n, so
		// neither reaches the decoded estimate.
		return true
	case "reasoning_effort", "enable_thinking":
		// Both are removed unconditionally by the source-thinking strip.
		return true
	case "thinking":
		return strippableThinkingObject(value, "type", "budget_tokens")
	case "reasoning":
		return strippableThinkingObject(value, "enabled", "effort", "max_tokens")
	case "chat_template_kwargs":
		// Only the governed member is removed before the strict decode. An
		// unrelated member would make the old estimate explicitly unknown, so
		// keep that shape on the complete path.
		return strippableThinkingObject(value, "thinking")
	}
	return false
}

func jsonNumberValue(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '-' && (raw[0] < '0' || raw[0] > '9') {
		return false
	}
	var number json.Number
	return json.Unmarshal(raw, &number) == nil
}

func jsonIntegerValue(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '-' && (raw[0] < '0' || raw[0] > '9') {
		return false
	}
	var number int64
	return json.Unmarshal(raw, &number) == nil
}

func jsonBoolValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return bytes.Equal(trimmed, []byte("true")) || bytes.Equal(trimmed, []byte("false"))
}

// strippableThinkingObject requires every member of a thinking control object
// to be one the strip owns. Such an object disappears completely before the
// estimate decode; any other member would remain and make that decode unknown.
func strippableThinkingObject(raw json.RawMessage, allowed ...string) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(trimmed, &object) != nil {
		return false
	}
	for key := range object {
		if !slices.Contains(allowed, key) {
			return false
		}
	}
	return true
}

// chatAdmissionRouteEligible excludes unproven shapes before analyzing the body.
func chatAdmissionRouteEligible(req ValidatedRequest, route configured.Route) bool {
	if len(req.Body) > jsonstrict.MaxBytes || sourceProtocol(req) != protocol.OpenAIChat {
		return false
	}
	if route.API != "" && route.API != "openai-compatible" {
		return false
	}
	if route.UpstreamModel == "" {
		return false
	}
	// A non-default reasoning rename can change assistant history bytes and
	// therefore the decoded estimate. Keep the exact old path for it.
	if route.ReasoningField != "" && route.ReasoningField != "reasoning_content" {
		return false
	}
	// OpenRouter precision rewrites the top-level provider object; that field
	// is unknown to the Chat codec and makes the old estimate explicitly
	// unknown. Only the full path reproduces that outcome.
	if route.TemplateID == "openrouter" || len(route.OpenRouterQuantizations) != 0 {
		return false
	}
	// The official Chat target marshals the body inside its tool capability
	// check. That path stays on the complete evaluation until it is separately
	// proven; it is not needed for the ordinary instance accounts.
	if upstream.IsOfficialTarget(route, protocol.OpenAIChat) {
		return false
	}
	// Bodies above the scanner's reference size can approach its aggregate
	// member/token budgets. They are not proven equivalent without counting
	// those scans, so they keep the complete path.
	if int64(len(req.Body))+RouteOverlayBytes(route) > jsonstrict.MaxBytes {
		return false
	}
	// A standalone value at the depth limit becomes too deep once nested in
	// the assembled object.
	return chatAdmissionOverlaySafe(route) && overlayDepthSafe(route)
}

func (c *RequestEvaluationCache) eligibleChatAnalysis(req ValidatedRequest, route configured.Route) *candidateRequestAnalysis {
	if !chatAdmissionRouteEligible(req, route) {
		return nil
	}
	analysis := c.requestAnalysis(req)
	if !analysis.ok || analysis.media.Documents+analysis.media.Audio+analysis.media.Video != 0 {
		return nil
	}
	return analysis
}

func overlayDepthSafe(route configured.Route) bool {
	for _, overlay := range []map[string]json.RawMessage{route.ProviderBody, route.ModelBody, route.EndpointBody} {
		for _, value := range overlay {
			depth, ok := rawContainerDepth(value)
			if !ok || depth >= jsonstrict.MaxDepth {
				return false
			}
		}
	}
	return true
}

// rawContainerDepth counts nesting the way jsonstrict charges it: the value's
// own outermost object/array is depth one. The caller only uses the result to
// decide whether adding the request's outer object is still inside the limit.
func rawContainerDepth(raw []byte) (int, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	depth, maxDepth := 0, 0
	for {
		token, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, false
		}
		delim, ok := token.(json.Delim)
		if !ok {
			continue
		}
		switch delim {
		case '{', '[':
			depth++
			if depth > maxDepth {
				maxDepth = depth
			}
		case '}', ']':
			depth--
			if depth < 0 {
				return 0, false
			}
		}
	}
	return maxDepth, depth == 0
}

// chatCandidateTop reproduces the complete Chat assembly up to, but excluding,
// serialization. The output map is owned by the caller.
func chatCandidateTop(analysis *candidateRequestAnalysis, route configured.Route) (map[string]json.RawMessage, upstream.ThinkingSendRequirement, error) {
	return analysis.source.AssembleChatTopWithin(route)
}

// chatComposedStructureSafe proves the final top-level object fits the strict
// scanner reference size. Together with the source's one strict scan and the
// overlay depth gate, a document at or below jsonstrict.MaxBytes cannot exceed
// the fixed aggregate member or token budgets: every JSON token occupies at
// least one byte, and every object member needs more than four bytes. Values
// added by the thinking/target policy are fixed shallow objects or scalars.
func chatComposedStructureSafe(top map[string]json.RawMessage) bool {
	return upstream.RawObjectSize(top) <= jsonstrict.MaxBytes
}

// chatCandidateEstimateSafe proves the final estimate decode sees only members
// the source decoded body already accounted for. A thinking style or template
// that leaves an unknown top-level member keeps the complete path, where the
// old estimate is explicitly unknown instead of silently reused.
func chatCandidateEstimateSafe(top map[string]json.RawMessage) bool {
	stripped, err := upstream.StripThinkingTop(protocol.OpenAIChat, top)
	if err != nil {
		return false
	}
	for key := range stripped {
		switch key {
		case "model", "stream", "stream_options", "n", "messages", "tools",
			"tool_choice", "parallel_tool_calls", "max_tokens", "max_completion_tokens",
			"temperature", "top_p", "presence_penalty", "frequency_penalty",
			"top_k", "seed", "stop", "response_format", "reasoning_effort":
		default:
			return false
		}
	}
	return true
}

// sourceNeedsToolsAdmission reports ok=false when the caller must use the
// original assembly.
func (c *RequestEvaluationCache) sourceNeedsToolsAdmission(req ValidatedRequest, route configured.Route) (bool, bool) {
	if c == nil || req.Carry.Replaying() {
		return false, false
	}
	analysis := c.eligibleChatAnalysis(req, route)
	if analysis == nil {
		return false, false
	}
	top, err := analysis.source.AssembleNativeTopWithin(route)
	if err != nil {
		return false, false
	}
	// The strict scanner's aggregate member/token budgets are fixed for an
	// 8 MiB document. A final body at or below that reference size cannot
	// exceed either budget; larger composed values keep the complete path.
	if size := upstream.RawObjectSize(top); size > req.bodyLimits().HardCapLimit() || size > jsonstrict.MaxBytes {
		return false, false
	}
	return analysis.needsTools, true
}

// EvaluateCandidateAdmission serves one instance candidate. deferred is true
// when the returned evaluation is the fast result and its body was not
// materialized yet; the caller only needs Body for a learned-evidence check or
// for the winning initial send. ok=false means this call already fell back and
// the complete evaluation is in evaluation (deferred is false).
func EvaluateCandidateAdmission(cache *RequestEvaluationCache, req ValidatedRequest, route configured.Route, budget RequestBudget) (evaluation CandidateEvaluation, deferred bool, ok bool, err error) {
	// Keep the original stage order and its exact reservation errors.
	if cache == nil || req.Carry.Replaying() {
		evaluation, err := EvaluateCandidateReuse(cache, req, route, budget)
		return evaluation, false, false, err
	}
	if err := checkCapacityInputs(route, budget); err != nil {
		return CandidateEvaluation{}, false, false, err
	}
	if err := req.bodyLimits().ReserveConservative(assemblyEnvelope(req, route)); err != nil {
		return CandidateEvaluation{}, false, false, sizeRefusal(err)
	}
	analysis := cache.eligibleChatAnalysis(req, route)
	if analysis == nil {
		evaluation, err := evaluateCandidateReuseReserved(cache, req, route, budget)
		return evaluation, false, false, err
	}
	top, thinking, err := chatCandidateTop(analysis, route)
	if err != nil {
		// A helper error is mapped differently by finishSelectedChat; let the
		// original path own that exact mapping.
		evaluation, err := evaluateCandidateReuseReserved(cache, req, route, budget)
		return evaluation, false, false, err
	}
	if !chatCandidateEstimateSafe(top) || !chatComposedStructureSafe(top) {
		evaluation, err := evaluateCandidateReuseReserved(cache, req, route, budget)
		return evaluation, false, false, err
	}
	limit := req.bodyLimits().HardCapLimit()
	if upstream.RawObjectSize(top) > limit {
		return CandidateEvaluation{}, false, true, errf(CodeBodyTooLarge, "the selected request exceeds the size limit")
	}
	// checkSelectedSource runs after assembly and before the output rewrite in
	// the complete path. It only rejects tools here for an instance declaration;
	// every other source check was already proven by the request-level analysis.
	if route.Capabilities != nil && analysis.needsTools && !route.Capabilities.Tools {
		return CandidateEvaluation{NeedsTools: true}, false, true, nil
	}
	if err := singleChoice(top); err != nil {
		return CandidateEvaluation{}, false, true, err
	}
	if err := setChatOutputBudget(top, budget.Output, false); err != nil {
		return CandidateEvaluation{}, false, true, err
	}
	if _, a := top["max_tokens"]; a {
		if _, b := top["max_completion_tokens"]; b {
			return CandidateEvaluation{}, false, true, errf(CodeConflictingTokens, "output token limits conflict")
		}
	}
	if upstream.RawObjectSize(top) > limit {
		return CandidateEvaluation{}, false, true, errf(CodeBodyTooLarge, "the selected request exceeds the size limit")
	}
	// The output rewrite can grow the body past the strict scanner's reference
	// size even when the pre-rewrite envelope fit. Fall back rather than claim
	// the fixed member/token budgets from the input size alone.
	if upstream.RawObjectSize(top) > jsonstrict.MaxBytes {
		evaluation, err := evaluateCandidateReuseReserved(cache, req, route, budget)
		return evaluation, false, false, err
	}
	if analysis.media.Images > 0 && route.Capabilities != nil && !route.Capabilities.Images {
		return CandidateEvaluation{NeedsImages: true}, false, true, ErrCandidateImages
	}
	fit := fitFromAnalysis(analysis, route, budget)
	// Keep the one assembled top for this candidate's deferred materialization.
	// Every candidate owns its own rewrite; a different candidate key must
	// rebuild, and the slot is replaced rather than accumulated.
	cache.deferredKey = makeBodyKey(req, route, budget)
	cache.deferredTop = top
	cache.deferredSend = thinking
	cache.deferredOK = true
	return CandidateEvaluation{
		Fit:         fit,
		NeedsTools:  analysis.needsTools,
		NeedsImages: analysis.media.Images > 0,
		Thinking:    thinking,
	}, true, true, nil
}

// fitFromAnalysis applies the exact fit rule from CheckCandidateBodyWithin to
// the request-level estimate. Content members are immutable across an instance
// overlay, and the output member was just rewritten, so no decode is needed.
func fitFromAnalysis(analysis *candidateRequestAnalysis, route configured.Route, budget RequestBudget) FitCheck {
	fit := FitCheck{Input: analysis.estimate, InputKnown: true, Budget: budget}
	if budget.Output > route.Limit.Output {
		fit.Mismatch = MismatchOutputBudget
	} else if analysis.estimate > 0 && (budget.Output > math.MaxInt64-analysis.estimate || analysis.estimate+budget.Output > route.Limit.Context) {
		fit.Mismatch = MismatchContextEstimate
	}
	return fit
}

// MaterializeCandidateAdmissionBody builds the exact selected body the fast
// admission proved. It is called at most once per request, for the initial
// candidate, and never for a candidate that used the complete path.
func MaterializeCandidateAdmissionBody(cache *RequestEvaluationCache, req ValidatedRequest, route configured.Route, budget RequestBudget) (json.RawMessage, upstream.ThinkingSendRequirement, error) {
	if cache == nil || req.Carry.Replaying() {
		evaluation, err := EvaluateCandidateReuse(cache, req, route, budget)
		return evaluation.Body, evaluation.Thinking, err
	}
	analysis := cache.eligibleChatAnalysis(req, route)
	if analysis == nil {
		evaluation, err := evaluateCandidateReuseReserved(cache, req, route, budget)
		return evaluation.Body, evaluation.Thinking, err
	}
	key := makeBodyKey(req, route, budget)
	var top map[string]json.RawMessage
	var thinking upstream.ThinkingSendRequirement
	var err error
	if cache.deferredOK && bodyKeyEqual(cache.deferredKey, key) && cache.deferredTop != nil {
		// The admission fast path already assembled this exact candidate. Its
		// deferred top is owned here read-only, so the same body is not
		// reassembled and no other candidate's body is retained. Clear the slot
		// as soon as it is consumed so admission never keeps a second copy of a
		// request body beyond this call.
		top, thinking = cache.deferredTop, cache.deferredSend
		cache.deferredTop, cache.deferredSend, cache.deferredOK = nil, upstream.ThinkingSendUnset, false
		cache.deferredKey = candidateBodyKey{}
	} else {
		top, thinking, err = chatCandidateTop(analysis, route)
		if err != nil {
			evaluation, err := evaluateCandidateReuseReserved(cache, req, route, budget)
			return evaluation.Body, evaluation.Thinking, err
		}
	}
	if !chatCandidateEstimateSafe(top) {
		evaluation, err := evaluateCandidateReuseReserved(cache, req, route, budget)
		return evaluation.Body, evaluation.Thinking, err
	}
	// The complete path serializes the assembled members, decodes that exact
	// body and re-encodes it after the output rewrite. Repeating that
	// normalization here preserves raw-value whitespace and key escaping
	// exactly; only the structural scans were already proven above.
	body := upstream.MarshalTop(top)
	normalized, err := decodeTopLevel(body)
	if err != nil {
		evaluation, err := evaluateCandidateReuseReserved(cache, req, route, budget)
		return evaluation.Body, evaluation.Thinking, err
	}
	if err := singleChoice(normalized); err != nil {
		return nil, upstream.ThinkingSendUnset, err
	}
	if err := setChatOutputBudget(normalized, budget.Output, false); err != nil {
		return nil, upstream.ThinkingSendUnset, err
	}
	return encodeRawObject(normalized), thinking, nil
}
