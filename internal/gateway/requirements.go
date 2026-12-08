package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
	"sluice/internal/upstream"
	"sort"
	"strconv"
	"unicode/utf8"
)

// InputAllowance is the fixed framing allowance in the decoded-content input
// estimate. It covers roles, delimiters and tool envelopes that the decoded
// content does not include. This is a conservative heuristic, not tokenizer
// output or a proven token bound.
const InputAllowance = 16

// ImageInputTokenAllowance is the fixed input-token charge for every image in
// the decoded-content estimate. The router never reads pixels or dimensions:
// a wire image can be an HTTPS reference, and decoding untrusted image data
// would be a new parser surface. 4096 tokens is deliberately above the
// documented first-party charges for one high-detail image (about 765 for
// OpenAI's 1024x1024 high detail, about 1600 for a provider's largest image,
// and about 258 per Gemini tile), so the context estimate stays conservative
// for mixed responses without pretending to price a vendor's actual image.
const ImageInputTokenAllowance = 4096

type RequestBudget struct{ Output int64 }
type MismatchReason string

const (
	MismatchOutputBudget    MismatchReason = "output_budget_exceeds_instance_output"
	MismatchContextEstimate MismatchReason = "request_estimate_exceeds_instance_context"
)

type FitCheck struct {
	Input      int64          `json:"input"`
	InputKnown bool           `json:"input_known"`
	Budget     RequestBudget  `json:"budget"`
	Mismatch   MismatchReason `json:"mismatch,omitempty"`
}

func (c FitCheck) Fits() bool { return c.Mismatch == "" }

// HardMismatch is the part of the fit that refuses a target even when it is
// the only candidate. A context estimate is advisory: it may steer a multi-
// candidate selection away from a clearly small model, but it never refuses a
// lone candidate.
func (c FitCheck) HardMismatch() MismatchReason {
	if c.Mismatch == MismatchOutputBudget {
		return c.Mismatch
	}
	return ""
}

// OutputBudgetExceeded refuses a local output mismatch, not an upstream context overflow.
func OutputBudgetExceeded() *Error {
	return &Error{Code: CodeInvalidRequest, Detail: "the frozen output budget exceeds the model output limit", reason: reasonOutputLimit}
}

type CandidateEvaluation struct {
	Body        json.RawMessage                  `json:"body"`
	Fit         FitCheck                         `json:"fit"`
	NeedsTools  bool                             `json:"needs_tools"`
	NeedsImages bool                             `json:"needs_images"`
	Thinking    upstream.ThinkingSendRequirement `json:"-"`
	// Lossy carries the selected body's fixed conversion loss labels for the
	// request log. It is diagnostic only and never carries client content.
	Lossy []string `json:"-"`
	// ToolNames is this candidate's immutable namespace-tool map. It is nil on
	// the ordinary path and never shared with another candidate.
	ToolNames *protocol.ToolNameMap `json:"-"`
}

func FreezeRequestBudget(req ValidatedRequest, published int64) (RequestBudget, error) {
	id, limit := sourceProtocol(req), req.bodyLimits().HardCapLimit()
	if err := AuditInstanceBodyWithinCache(req.audit, id, req.Body, limit); err != nil {
		return RequestBudget{}, err
	}
	var snapshot *protocol.RequestSnapshot
	if id == protocol.OpenAIChat {
		snapshot = req.RequestSnapshot()
	}
	budget, _, err := freezeAuditedBudget(id, req.Body, limit, published, snapshot)
	return budget, err
}

// freezeAuditedBudget requires an instance media audit of these exact bytes at
// limit. Native codecs also return their decoded request for the same-body fit.
// A snapshot that describes these exact bytes supplies the two Chat
// output-limit members without decoding the top level again; nil or a
// non-Chat snapshot keeps the original exact-bytes parse.
func freezeAuditedBudget(id protocol.ID, body []byte, limit, published int64, snapshot *protocol.RequestSnapshot) (RequestBudget, *protocol.Request, error) {
	var decoded *protocol.Request
	if id == protocol.OpenAIChat {
		var maxTokens, maxCompletionTokens json.RawMessage
		if snapshot != nil {
			maxTokens, maxCompletionTokens = snapshot.ChatOutputLimits()
		} else {
			top, err := decodeTopLevel(body)
			if err != nil {
				return RequestBudget{}, nil, err
			}
			maxTokens, maxCompletionTokens = top["max_tokens"], top["max_completion_tokens"]
		}
		found := false
		for _, raw := range []json.RawMessage{maxTokens, maxCompletionTokens} {
			if raw == nil {
				continue
			}
			if found {
				return RequestBudget{}, nil, errf(CodeConflictingTokens, "output token limits conflict")
			}
			found = true
			if isNull(raw) || json.Unmarshal(raw, &published) != nil || published < 1 {
				return RequestBudget{}, nil, &Error{Code: CodeInvalidRequest, Detail: "client output budget is invalid", reason: reasonOutputLimit}
			}
		}
	} else if id == protocol.OpenAIResponses {
		// A same-protocol Responses request may carry informational members the
		// conversion codec does not model yet (include, text.verbosity, ...).
		// The output limit is one plain top-level integer, so read it directly
		// instead of requiring a full conversion decode.
		top, err := decodeTopLevel(body)
		if err != nil {
			return RequestBudget{}, nil, err
		}
		if raw, exists := top["max_output_tokens"]; exists {
			if isNull(raw) || json.Unmarshal(raw, &published) != nil || published < 1 {
				return RequestBudget{}, nil, &Error{Code: CodeInvalidRequest, Detail: "client output budget is invalid", reason: reasonOutputLimit}
			}
		}
	} else {
		// Only the output limit is frozen here. Thinking controls are validated
		// and replaced by the selected conversion, so an exact source spelling
		// the codec does not yet know (Messages output_config) must not fail
		// this preflight.
		var err error
		decoded, err = decodeBudgetRequest(id, body, limit)
		if err != nil {
			return RequestBudget{}, nil, selectedProtocolError(err)
		}
		if decoded.MaxTokens != nil {
			published = *decoded.MaxTokens
		}
	}
	if published < 1 {
		return RequestBudget{}, nil, errf(CodeInvalidRequest, "the route publishes no output limit")
	}
	return RequestBudget{published}, decoded, nil
}

// AuditInstanceBody is applied before conversion and again to the final privacy body.
// An unsupported-media error is terminal, never a capacity mismatch.
func AuditInstanceBody(id protocol.ID, body []byte) error {
	return AuditInstanceBodyWithin(id, body, 0)
}

// AuditInstanceBodyWithin is AuditInstanceBody with the admitted decoded bound.
// The media inspector keeps its fixed structural scan budgets. A zero limit
// keeps the production hard cap.
//
// Only image input is in scope for an instance link. Audio, document and video
// remain terminal unsupported-content refusals before any candidate is selected;
// whether an image candidate is eligible is decided per frozen route by
// EvaluateCandidate.
func AuditInstanceBodyWithin(id protocol.ID, body []byte, limit int64) error {
	return AuditInstanceBodyWithinCache(nil, id, body, limit)
}

// AuditInstanceBodyWithinCache applies the same instance-media audit with an
// optional request-local memo for identical bytes and bound.
func AuditInstanceBodyWithinCache(cache *protocol.RequestAuditCache, id protocol.ID, body []byte, limit int64) error {
	_, err := auditInstanceMediaWithinCache(cache, id, body, limit)
	return err
}

func auditInstanceMediaWithin(id protocol.ID, body []byte, limit int64) (protocol.MediaSummary, error) {
	return auditInstanceMediaWithinCache(nil, id, body, limit)
}

// auditInstanceMediaWithinCache is auditInstanceMediaWithin with an optional
// request-local audit memo. It audits only the exact bytes it is given, so a
// final privacy body is never replaced by a source-body verdict.
func auditInstanceMediaWithinCache(cache *protocol.RequestAuditCache, id protocol.ID, body []byte, limit int64) (protocol.MediaSummary, error) {
	if limit <= 0 {
		limit = config.MaxRequestBodyBytes
	}
	d, ok := protocol.Lookup(id)
	if !ok || d.Family != protocol.FamilyConversation {
		return protocol.MediaSummary{}, errf(CodeUnsupportedFeature, "strict instance routing supports text conversations only")
	}
	m, err := selectedMediaCached(cache, id, body, limit)
	if err != nil {
		return protocol.MediaSummary{}, err
	}
	if m.Documents+m.Audio+m.Video != 0 {
		return protocol.MediaSummary{}, errf(CodeUnsupportedContent, "strict instance routing supports only image input, not audio, documents or video")
	}
	return m, nil
}

// ErrCandidateImages marks one frozen candidate that cannot take an image the
// request actually carries. It is a local pre-send skip, not an upstream
// failure: the caller may try another already-frozen candidate, and if none is
// left it reports unsupported_content. Ordinary text-only requests never see it.
var ErrCandidateImages = &Error{Code: CodeUnsupportedContent, Detail: "the selected instance does not support images", reason: reasonFrozenImageUnsupported}

// NoImageCandidateError is the request-wide refusal when neither the link nor
// one eligible candidate declares images. Its safe client text is deliberately
// content-free and carries the stable safe reason; an optional already-sanitized
// refusal detail may be appended.
func NoImageCandidateError(detail ...string) *Error {
	message := "this link has no instance that supports images"
	if len(detail) > 0 && detail[0] != "" {
		message += ": " + detail[0]
	}
	return &Error{Code: CodeUnsupportedContent, Detail: message, reason: reasonNoImageCandidate}
}

// FrozenImageUnsupportedError refuses an explicit fixed instance that never
// declared image input.
func FrozenImageUnsupportedError() *Error {
	return &Error{Code: CodeUnsupportedContent, Detail: "the frozen instance does not support images", reason: reasonFrozenImageUnsupported}
}

// FrozenImageRefusedError refuses an explicit fixed instance already observed
// refusing an image since Core started.
func FrozenImageRefusedError() *Error {
	return &Error{Code: CodeUnsupportedContent, Detail: "the frozen instance was recorded as unable to read images", reason: reasonFrozenImageRefused}
}

// RequestHasImages reports whether the admitted source body itself carries an
// image. Instance overlays cannot introduce media, so this one bounded
// inspection is enough to decide whether image capability filtering applies.
func RequestHasImages(req ValidatedRequest) (bool, error) {
	return RequestHasImagesCached(req.audit, req)
}

// RequestHasImagesCached is RequestHasImages with an optional request-local
// audit memo. The validator's immutable snapshot is preferred when it covers
// these exact bytes, so the request's one media walk is reused instead of
// parsing the source again; otherwise the same exact-bytes inspection runs.
func RequestHasImagesCached(cache *protocol.RequestAuditCache, req ValidatedRequest) (bool, error) {
	id := sourceProtocol(req)
	if snapshot := req.RequestSnapshot(); snapshot != nil {
		media, err := snapshot.Media()
		if err != nil {
			return false, gatewayMediaError(err)
		}
		return media.Images > 0, nil
	}
	media, err := cache.InspectMedia(id, req.Body, req.bodyLimits().HardCapLimit())
	if err != nil {
		return false, gatewayMediaError(err)
	}
	return media.Images > 0, nil
}

func EvaluateCandidate(req ValidatedRequest, route configured.Route, budget RequestBudget) (CandidateEvaluation, error) {
	return evaluateCandidate(req, route, budget)
}

func evaluateCandidate(req ValidatedRequest, route configured.Route, budget RequestBudget) (CandidateEvaluation, error) {
	if err := checkCapacityInputs(route, budget); err != nil {
		return CandidateEvaluation{}, err
	}
	selected, err := validateSelectedWithin(req, route, false, &budget.Output)
	return evaluateSelectedCandidate(req, route, budget, selected, err)
}

func evaluateSelectedCandidate(req ValidatedRequest, route configured.Route, budget RequestBudget, selected SelectedRequest, err error) (CandidateEvaluation, error) {
	return evaluateSelectedCandidateCache(req.audit, req, route, budget, selected, err)
}

func evaluateSelectedCandidateCache(cache *protocol.RequestAuditCache, req ValidatedRequest, route configured.Route, budget RequestBudget, selected SelectedRequest, err error) (CandidateEvaluation, error) {
	if err == errCandidateTools {
		return CandidateEvaluation{NeedsTools: true}, nil
	}
	if err != nil {
		return CandidateEvaluation{}, err
	}
	id, ok := configured.ProtocolForAPI(route.API)
	if !ok {
		return CandidateEvaluation{}, errf(CodeInvalidRequest, "selected protocol is unavailable")
	}
	media, err := auditInstanceMediaWithinCache(cache, id, selected.Body, req.bodyLimits().HardCapLimit())
	if err != nil {
		return CandidateEvaluation{}, err
	}
	if media.Images > 0 && route.Capabilities != nil && !route.Capabilities.Images {
		return CandidateEvaluation{NeedsImages: true}, ErrCandidateImages
	}
	// Only this selected body may carry the router's own include; it is removed
	// before the target codec sees it again.
	needs, err := requestBodyNeedsToolsWithin(stripInternalCarryInclude(id, selected.Body), id, protocol.RequestOptions{Model: route.UpstreamModel}, req.bodyLimits().HardCapLimit())
	if err != nil {
		return CandidateEvaluation{}, err
	}
	fit, err := CheckCandidateBodyWithinCache(cache, selected.Body, route, budget, req.bodyLimits().HardCapLimit())
	return CandidateEvaluation{Body: selected.Body, Fit: fit, NeedsTools: needs, NeedsImages: media.Images > 0, Thinking: selected.Thinking, Lossy: selected.Lossy, ToolNames: selected.ToolNames}, err
}

// assembleCandidateSource reserves before constructing the overlaid source for
// legacy preflight. The conversion path inspects its own assembled source.
func assembleCandidateSource(req ValidatedRequest, route configured.Route) (json.RawMessage, error) {
	limits := req.bodyLimits()
	if err := reserveCandidateSource(req, route); err != nil {
		return nil, err
	}
	body, err := upstream.AssembleNativeSourceBodyWithin(route, req.Body, limits.HardCapLimit())
	return stripCandidateSource(req, body, err)
}

func reserveCandidateSource(req ValidatedRequest, route configured.Route) error {
	if err := req.bodyLimits().ReserveConservative(requestbudget.AssemblyBound(int64(len(req.Body)), RouteOverlayBytes(route))); err != nil {
		return sizeRefusal(err)
	}
	return nil
}

func stripCandidateSource(req ValidatedRequest, body json.RawMessage, err error) (json.RawMessage, error) {
	if err != nil {
		if refusal := sizeError(err); refusal != nil {
			return nil, refusal
		}
		return nil, errf(CodeInvalidRequest, "the selected request could not be assembled")
	}
	// Preflight inspects only tools and media. Remove the governed thinking
	// controls so a source protocol the strict codec does not teach about those
	// controls (Messages output_config today) can still be inspected; the
	// selected conversion resolves and validates the intent itself.
	body, err = upstream.StripSourceThinking(sourceProtocol(req), body)
	if err != nil {
		if refusal := sizeError(err); refusal != nil {
			return nil, refusal
		}
		return nil, errf(CodeInvalidRequest, "the selected request could not be assembled")
	}
	return body, nil
}

func sourceProtocol(req ValidatedRequest) protocol.ID {
	id := req.Protocol
	if id == "" {
		id = protocol.OpenAIChat
	}
	return id
}

// CandidateSourceCapabilities reports legacy requirements without rejecting
// allowed media. Assembly and validation errors are not candidate skips.
func CandidateSourceCapabilities(req ValidatedRequest, route configured.Route) (bool, bool, error) {
	return candidateSourceCapabilities(req, route, false)
}

// PreflightLegacySource checks the original image target before tool-based
// reselection, using the same assembled source for both checks.
func PreflightLegacySource(req ValidatedRequest, route configured.Route) (bool, error) {
	tools, _, err := candidateSourceCapabilities(req, route, true)
	return tools, err
}

func candidateSourceCapabilities(req ValidatedRequest, route configured.Route, preflight bool) (bool, bool, error) {
	id := sourceProtocol(req)
	if d, ok := protocol.Lookup(id); ok && d.Family == protocol.FamilyDecision {
		return false, false, nil
	}
	body, err := assembleCandidateSource(req, route)
	if err != nil {
		return false, false, err
	}
	media, err := req.audit.InspectMedia(id, body, req.bodyLimits().HardCapLimit())
	if err != nil {
		return false, false, gatewayMediaError(err)
	}
	if preflight && media.Images > 0 {
		if route.Capabilities != nil && !route.Capabilities.Images {
			return false, false, errf(CodeUnsupportedContent, "the frozen target does not support images")
		}
		if err := validateMediaTarget(req, route, body); err != nil {
			return false, false, err
		}
	}
	tools, err := selectedSourceNeedsTools(req, route, id, body)
	return tools, media.Images > 0, err
}

// CandidateSourceNeedsTools applies strict instance media accounting.
func CandidateSourceNeedsTools(req ValidatedRequest, route configured.Route) (bool, error) {
	body, err := assembleCandidateSource(req, route)
	return checkCandidateSourceTools(req, route, body, err)
}

func checkCandidateSourceTools(req ValidatedRequest, route configured.Route, body json.RawMessage, err error) (bool, error) {
	return checkCandidateSourceToolsCached(req.audit, req, route, body, err)
}

func checkCandidateSourceToolsCached(cache *protocol.RequestAuditCache, req ValidatedRequest, route configured.Route, body json.RawMessage, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	id := sourceProtocol(req)
	if err := AuditInstanceBodyWithinCache(cache, id, body, req.bodyLimits().HardCapLimit()); err != nil {
		return false, err
	}
	return selectedSourceNeedsTools(req, route, id, body)
}

var errCandidateTools = errf(CodeUnsupportedFeature, "the selected instance does not support tools")

func checkSelectedSource(req ValidatedRequest, route configured.Route, id protocol.ID, body json.RawMessage, strict bool, preflight *candidateSourceScratch) error {
	limit := req.bodyLimits().HardCapLimit()
	if strict {
		if err := AuditInstanceBodyWithinCache(req.audit, id, body, limit); err != nil {
			return err
		}
	} else if route.Capabilities != nil {
		media, err := req.audit.InspectMedia(id, body, limit)
		if err != nil {
			return gatewayMediaError(err)
		}
		if media.Images > 0 && !route.Capabilities.Images {
			return errf(CodeUnsupportedContent, "the selected instance does not support images")
		}
	}
	if route.Capabilities != nil {
		var tools bool
		if preflight != nil && preflight.strippedLen == len(body) && preflight.strippedHash == sha256.Sum256(body) {
			tools = preflight.needs
		} else {
			var err error
			tools, err = selectedSourceNeedsTools(req, route, id, body)
			if err != nil {
				return err
			}
		}
		if tools && !route.Capabilities.Tools {
			return errCandidateTools
		}
	}
	return nil
}

func selectedSourceNeedsTools(req ValidatedRequest, route configured.Route, id protocol.ID, body json.RawMessage) (bool, error) {
	if id == protocol.OpenAIResponses && !rawResponsesCandidate(req, route) {
		limit := req.bodyLimits().HardCapLimit()
		options := protocol.RequestOptions{Model: route.UpstreamModel, Stream: req.Stream}
		needs, err := decodedBodyNeedsTools(body, id, options, limit)
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != CodeUnsupportedFeature {
			return needs, err
		}
		// A strict conversion refusal is candidate-only only if these same
		// overlaid bytes are valid for the stateless native profile.
		top, topErr := decodeTopLevel(body)
		if topErr != nil || upstream.ValidateResponsesStateless(top) != nil ||
			upstream.ValidateNativeBodyWithin(id, body, req.Stream, limit) != nil {
			return false, err
		}
		options.Strict = true
		if _, auditErr := requestBodyNeedsToolsWithin(body, id, options, limit); auditErr != nil {
			return false, auditErr
		}
		marked := *refusal
		marked.candidateIncompatible = true
		return false, &marked
	}
	if id == protocol.OpenAIChat {
		top, err := decodeTopLevel(body)
		if err != nil {
			return false, configuredError(err)
		}
		if err := validateMessages(top["messages"]); err != nil {
			return false, configuredError(err)
		}
		if err := validateTools(top); err != nil {
			return false, configuredError(err)
		}
	}
	return requestBodyNeedsToolsWithin(body, id, protocol.RequestOptions{Model: route.UpstreamModel, Stream: req.Stream}, req.bodyLimits().HardCapLimit())
}

// CheckRouteBodyCapabilitiesWithin gates the final outgoing body, including
// changes made by conversion, preparation and privacy.
func CheckRouteBodyCapabilitiesWithin(route configured.Route, body []byte, limit int64) error {
	return CheckRouteBodyCapabilitiesWithinCache(nil, route, body, limit)
}

// CheckRouteBodyCapabilitiesWithinCache is CheckRouteBodyCapabilitiesWithin
// with an optional request-local audit memo. It still audits only the exact
// final bytes and the route's frozen declarations.
func CheckRouteBodyCapabilitiesWithinCache(cache *protocol.RequestAuditCache, route configured.Route, body []byte, limit int64) error {
	if route.Capabilities == nil {
		return nil // Policy-only routes have no selected instance.
	}
	id, ok := configured.ProtocolForAPI(route.API)
	if route.API == "" {
		id, ok = protocol.OpenAIChat, true
	}
	if !ok {
		return errf(CodeInvalidRequest, "selected protocol is unavailable")
	}
	d, _ := protocol.Lookup(id)
	if int64(len(body)) > (requestbudget.Limits{HardCap: limit}).HardCapLimit() {
		return errf(CodeBodyTooLarge, "the selected request exceeds the size limit")
	}
	if d.Family == protocol.FamilyDecision {
		return nil
	}
	media, err := cache.InspectMedia(id, body, limit)
	if err != nil {
		return gatewayMediaError(err)
	}
	if media.Images > 0 && !route.Capabilities.Images {
		return errf(CodeUnsupportedContent, "the selected instance does not support images")
	}
	if !route.Capabilities.Tools {
		// This is the router's own selected/outgoing body, so only here may its
		// private carry include be removed before the target codec re-validates.
		needs, err := requestBodyNeedsToolsWithin(stripInternalCarryInclude(id, body), id, protocol.RequestOptions{}, limit)
		if err != nil {
			return err
		}
		if needs {
			return errCandidateTools
		}
	}
	return nil
}

func CheckRouteBodyCapabilities(route configured.Route, body []byte) error {
	return CheckRouteBodyCapabilitiesWithin(route, body, 0)
}

func requestBodyNeedsTools(body []byte, id protocol.ID, options protocol.RequestOptions) (bool, error) {
	return requestBodyNeedsToolsWithin(body, id, options, 0)
}

func requestBodyNeedsToolsWithin(body []byte, id protocol.ID, options protocol.RequestOptions, limit int64) (bool, error) {
	if id == protocol.OpenAIResponses {
		var err error
		body, err = responsesAuditBody(body, limit)
		if err != nil {
			return false, err
		}
	}
	if id == protocol.OpenAIChat {
		needs, err := protocol.ChatBodyNeedsTools(body)
		if err != nil {
			return false, errf(CodeInvalidRequest, "selected tool history is invalid")
		}
		return needs, nil
	}
	return decodedBodyNeedsTools(body, id, options, limit)
}

func decodedBodyNeedsTools(body []byte, id protocol.ID, options protocol.RequestOptions, limit int64) (bool, error) {
	// This check only needs tools and tool history. The selected conversion
	// already validated the effective thinking intent; a target control the
	// codec does not model (Messages output_config) must not fail it here.
	// The caller owns the body's provenance: an admitted client or overlay body
	// must stay byte-for-byte strict here, because the router's own include is
	// indistinguishable from a client's identical token. Only a body this router
	// assembled removes it before calling this helper.
	stripped, err := upstream.StripSourceThinking(id, body)
	if err != nil {
		return false, selectedProtocolError(err)
	}
	r, _, err := protocol.DecodeRequestWithin(id, stripped, options, limit)
	if err != nil {
		return false, selectedProtocolError(err)
	}
	if len(r.Tools) > 0 {
		return true, nil
	}
	for _, m := range r.Messages {
		for _, p := range m.Parts {
			if p.Kind == protocol.PartToolCall || p.Kind == protocol.PartToolResult {
				return true, nil
			}
		}
	}
	return false, nil
}

func checkCapacityInputs(route configured.Route, b RequestBudget) error {
	if b.Output < 1 || route.Limit.Output < 1 || route.Limit.Context < 1 {
		return errf(CodeInvalidRequest, "the selected target has no declared capacity")
	}
	return nil
}

func CheckCandidateBody(body []byte, route configured.Route, b RequestBudget) (FitCheck, error) {
	return CheckCandidateBodyWithin(body, route, b, 0)
}

// CheckCandidateBodyWithin is CheckCandidateBody with the admitted decoded
// bound. A zero limit keeps the production hard cap.
func CheckCandidateBodyWithin(body []byte, route configured.Route, b RequestBudget, limit int64) (FitCheck, error) {
	return CheckCandidateBodyWithinCache(nil, body, route, b, limit)
}

// CheckCandidateBodyWithinCache shares exact-body media inspections with
// admission and dispatch without changing the fit check's gate order.
func CheckCandidateBodyWithinCache(cache *protocol.RequestAuditCache, body []byte, route configured.Route, b RequestBudget, limit int64) (FitCheck, error) {
	if err := checkCapacityInputs(route, b); err != nil {
		return FitCheck{}, err
	}
	if !utf8.Valid(body) || !json.Valid(body) {
		return FitCheck{}, errf(CodeInvalidJSON, "selected request body is not valid UTF-8 JSON")
	}
	id, ok := configured.ProtocolForAPI(route.API)
	if !ok {
		return FitCheck{}, errf(CodeInvalidRequest, "selected protocol is unavailable")
	}
	budgetLimit := (requestbudget.Limits{HardCap: limit}).HardCapLimit()
	if err := AuditInstanceBodyWithinCache(cache, id, body, budgetLimit); err != nil {
		return FitCheck{}, err
	}
	stripped := stripInternalCarryInclude(id, body)
	if !bytes.Equal(body, stripped) {
		if err := AuditInstanceBodyWithinCache(cache, id, stripped, budgetLimit); err != nil {
			return FitCheck{}, err
		}
	}
	actual, decoded, err := freezeAuditedBudget(id, stripped, budgetLimit, b.Output, nil)
	if err != nil {
		return FitCheck{}, err
	}
	if actual.Output != b.Output {
		return FitCheck{}, &Error{Code: CodeInvalidRequest, Detail: "the frozen output budget changed", reason: reasonOutputBudgetChanged}
	}
	var input int64
	var known bool
	if decoded != nil && limit == budgetLimit {
		input, known = estimateDecodedInput(decoded), true
	} else {
		// A zero bound still means the smaller protocol default for the
		// advisory estimate; it cannot borrow a wider budget decode.
		input, known = estimateInputWithin(id, stripped, limit)
	}
	fit := FitCheck{Input: input, InputKnown: known, Budget: b}
	if b.Output > route.Limit.Output {
		fit.Mismatch = MismatchOutputBudget
	} else if known && (b.Output > math.MaxInt64-input || input+b.Output > route.Limit.Context) {
		fit.Mismatch = MismatchContextEstimate
	}
	return fit, nil
}

// estimateInputWithin is the decoded-content heuristic behind the context fit
// check. It counts UTF-8 bytes of conversation content and tool definitions
// rather than wire JSON, so escaping, punctuation and member names do not
// consume the caller's window. Four bytes are treated as one token: the
// estimate mostly counts low, which is why a candidate is passed over only
// when even this count exceeds its declared window. The second result is false
// when a body is legal for a raw tolerance-preserving path but the protocol
// codec cannot decode it; an unknown estimate never becomes a context
// mismatch.
func estimateInputWithin(id protocol.ID, body []byte, limit int64) (int64, bool) {
	// Thinking controls never carry conversation content, and a target spelling
	// the codec does not model must only make the estimate unknown, not alter
	// the admitted request.
	if id == protocol.OpenAIResponses {
		var err error
		body, err = responsesAuditBody(body, limit)
		if err != nil {
			return 0, false
		}
	}
	req, err := decodeBudgetRequest(id, body, limit)
	if err != nil {
		return 0, false
	}
	return estimateDecodedInput(req), true
}

func decodeBudgetRequest(id protocol.ID, body []byte, limit int64) (*protocol.Request, error) {
	stripped, err := upstream.StripSourceThinking(id, body)
	if err != nil {
		return nil, err
	}
	req, _, err := protocol.DecodeRequestWithin(id, stripped, protocol.RequestOptions{}, limit)
	return req, err
}

func estimateDecodedInput(req *protocol.Request) int64 {
	var n int64
	var images int64
	for _, p := range req.System {
		b, i := estimatePartBytes(p)
		n += b
		images += i
	}
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			b, i := estimatePartBytes(p)
			n += b
			images += i
		}
	}
	for _, tool := range req.Tools {
		n += int64(len(tool.Name) + len(tool.Description) + len(tool.Parameters))
	}
	// The image charge is fixed and independent of wire bytes; an inline
	// base64 payload therefore never masquerades as millions of text tokens.
	return n/4 + InputAllowance + images*ImageInputTokenAllowance
}

// estimatePartBytes counts one decoded content part. Media is outside strict
// instance text accounting, so only text and tool content contribute bytes;
// images contribute one fixed token charge through countImages. Chat keeps the
// exact argument string while the shared IR also carries its decoded object
// form; count the source text once, never both.
func estimatePartBytes(p protocol.Part) (int64, int64) {
	n := int64(len(p.Text) + len(p.Name) + len(p.Opaque))
	if len(p.Args) > len(p.ArgsText) {
		n += int64(len(p.Args))
	} else {
		n += int64(len(p.ArgsText))
	}
	var images int64
	if p.Kind == protocol.PartImage {
		images++
	}
	for _, content := range p.Content {
		b, i := estimatePartBytes(content)
		n += b
		images += i
	}
	return n, images
}

// setChatOutputBudget writes the candidate's output budget under the target's
// spelling. The official Chat wire only accepts max_completion_tokens, so an
// injected budget must not resurrect the legacy key after normalization.
func setChatOutputBudget(top map[string]json.RawMessage, output int64, official bool) error {
	_, a := top["max_tokens"]
	_, b := top["max_completion_tokens"]
	if a && b {
		return errf(CodeConflictingTokens, "output token limits conflict")
	}
	key := "max_tokens"
	if official || b {
		key = "max_completion_tokens"
	}
	top[key] = json.RawMessage(strconv.FormatInt(output, 10))
	return nil
}

func encodeRawObject(top map[string]json.RawMessage) json.RawMessage {
	keys := make([]string, 0, len(top))
	for k := range top {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out bytes.Buffer
	out.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(encodeRawString(k))
		out.WriteByte(':')
		out.Write(top[k])
	}
	out.WriteByte('}')
	return out.Bytes()
}

// encodeRawString quotes one object key without HTML escaping. The standard
// json.Marshal would rewrite <, > and &, which both grows an audit copy and
// changes a client-visible value the capability check must observe exactly.
func encodeRawString(value string) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return []byte(`""`)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
}

// encodeRawArray rebuilds a JSON array from already-validated element bytes.
// Elements are written verbatim so no value is re-escaped or expanded before
// the size limit applies.
func encodeRawArray(values []json.RawMessage) json.RawMessage {
	var out bytes.Buffer
	out.WriteByte('[')
	for i, value := range values {
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(value)
	}
	out.WriteByte(']')
	return out.Bytes()
}

// An audit object has only removed members or smaller values. Make that bound
// explicit before encoding any key: JSON escapes even literal U+2028/U+2029.
func encodeAuditObject(top map[string]json.RawMessage, limit int) (json.RawMessage, error) {
	remaining := limit - 2 - max(0, len(top)-1) // braces and commas
	tooLarge := func() error { return errf(CodeBodyTooLarge, "the selected request exceeds the size limit") }
	for key, value := range top {
		remaining -= 3 + len(value) // quotes and colon
		if remaining < 0 {
			return nil, tooLarge()
		}
		for _, r := range key {
			switch {
			case r == '"' || r == '\\' || r == '\b' || r == '\f' || r == '\n' || r == '\r' || r == '\t':
				remaining -= 2
			case r < 0x20 || r == '\u2028' || r == '\u2029':
				remaining -= 6
			default:
				remaining -= utf8.RuneLen(r)
			}
			if remaining < 0 {
				return nil, tooLarge()
			}
		}
	}
	if remaining < 0 {
		return nil, tooLarge()
	}
	return encodeRawObject(top), nil
}

// responsesAuditBody omits only native-only hints and harmless replay
// bookkeeping for capability/context checks. The actual request is not
// modified, and cross-protocol conversion never sees this projection. The
// admitted limit is checked before any copy is built; raw member values are
// kept verbatim so the projection cannot expand or rewrite them.
func responsesAuditBody(body []byte, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = config.MaxRequestBodyBytes
	}
	if int64(len(body)) > limit {
		return nil, errf(CodeBodyTooLarge, "the selected request exceeds the size limit")
	}
	top, err := decodeTopLevel(body)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"include", "prompt_cache_key", "prompt_cache_options", "prompt_cache_retention", "service_tier", "metadata", "user", "safety_identifier"} {
		delete(top, key)
	}
	for key, member := range map[string]string{"reasoning": "summary", "text": "verbosity"} {
		var object map[string]json.RawMessage
		if json.Unmarshal(top[key], &object) == nil && object[member] != nil {
			delete(object, member)
			top[key], err = encodeAuditObject(object, len(top[key]))
			if err != nil {
				return nil, err
			}
		}
	}
	var items []json.RawMessage
	if json.Unmarshal(top["input"], &items) != nil {
		return encodeAuditObject(top, len(body)) // The codec validates the original input shape.
	}
	for i, rawItem := range items {
		var item map[string]json.RawMessage
		if json.Unmarshal(rawItem, &item) != nil {
			continue
		}
		var kind, role string
		_ = json.Unmarshal(item["type"], &kind)
		_ = json.Unmarshal(item["role"], &role)
		switch {
		case kind == "function_call":
			if string(bytes.TrimSpace(item["async"])) == "false" {
				delete(item, "async")
			}
			var caller map[string]json.RawMessage
			if json.Unmarshal(item["caller"], &caller) == nil && len(caller) == 1 && string(caller["type"]) == `"direct"` {
				delete(item, "caller")
			}
		case (kind == "message" || kind == "") && role == "assistant":
			var content []json.RawMessage
			if json.Unmarshal(item["content"], &content) == nil && content != nil {
				for j, rawPart := range content {
					var part map[string]json.RawMessage
					if json.Unmarshal(rawPart, &part) == nil && string(part["type"]) == `"output_text"` && part["logprobs"] != nil {
						delete(part, "logprobs")
						content[j], err = encodeAuditObject(part, len(rawPart))
						if err != nil {
							return nil, err
						}
					}
				}
				item["content"] = encodeRawArray(content)
			}
		default:
			continue
		}
		items[i], err = encodeAuditObject(item, len(rawItem))
		if err != nil {
			return nil, err
		}
	}
	if items != nil {
		top["input"] = encodeRawArray(items)
	}
	return encodeAuditObject(top, len(body))
}
