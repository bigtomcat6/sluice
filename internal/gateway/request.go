package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"unicode/utf8"

	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
	"sluice/internal/upstream"
)

// ValidateRequest checks the local structural boundary, not provider policy.
// Other top-level values remain raw until the selected configuration overlays
// them. In particular, output limits and usage flags are checked afterwards.
func ValidateRequest(raw []byte) (ValidatedRequest, error) {
	limits := requestbudget.Limits{HardCap: config.MaxRequestBodyBytes}
	if err := reserveInput(limits, raw); err != nil {
		return ValidatedRequest{}, err
	}
	return validateChatRequest(raw, limits)
}

// ValidateRequestWithin is ValidateRequest for a request that already carries a
// shared byte reservation from the HTTP edge.
func ValidateRequestWithin(raw []byte, limits requestbudget.Limits) (ValidatedRequest, error) {
	if err := reserveInput(limits, raw); err != nil {
		return ValidatedRequest{}, err
	}
	return validateChatRequest(raw, limits)
}

func validateChatRequest(raw []byte, limits requestbudget.Limits) (ValidatedRequest, error) {
	if limits.HardCap <= 0 {
		limits.HardCap = config.MaxRequestBodyBytes
	}
	if !utf8.Valid(raw) {
		return ValidatedRequest{}, errf(CodeInvalidJSON, "body is not valid UTF-8 JSON")
	}
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		code := CodeInvalidJSON
		if errors.Is(err, jsonstrict.ErrDuplicateKey) {
			code = CodeDuplicateField
		} else if errors.Is(err, jsonstrict.ErrTooDeep) {
			code = CodeDepthExceeded
		}
		return ValidatedRequest{}, errf(code, "body fails strict JSON validation")
	}
	// A tool message's image is moved, not dropped, into one user message
	// after the complete tool-result batch. Chat's own tool slot is text-only,
	// but several clients return a tool image that a vision model should see.
	// The original turn kind is preserved: the synthesized trailing user message
	// describes the tool result, so it does not make the request a new turn.
	normalized, appended, err := protocol.NormalizeChatToolImagesWithin(raw, limits.HardCapLimit())
	if err != nil {
		return ValidatedRequest{}, gatewayMediaError(err)
	}
	if len(normalized) != len(raw) {
		if err := reserveInput(limits, normalized); err != nil {
			return ValidatedRequest{}, err
		}
	}
	top, err := decodeTopLevel(normalized)
	if err != nil {
		return ValidatedRequest{}, configuredError(err)
	}
	if err := rejectRoutingOverrides(top); err != nil {
		return ValidatedRequest{}, err
	}
	// A Chat web-search control is a server tool loop, not a conversation
	// option. The gateway refuses it by its fixed field name instead of
	// forwarding an unsupported response shape.
	if _, exists := top["web_search_options"]; exists {
		return ValidatedRequest{}, unsupportedFieldErr("web_search_options", "web_search_options is a semantic tool and cannot be converted")
	}
	model, err := requiredString(top, "model")
	if err != nil {
		return ValidatedRequest{}, configuredError(err)
	}
	if model == "" {
		return ValidatedRequest{}, errf(CodeInvalidRequest, "model must be a nonempty string")
	}
	stream, err := optionalBool(top, "stream")
	if err != nil {
		return ValidatedRequest{}, configuredError(err)
	}
	if err := singleChoice(top); err != nil {
		return ValidatedRequest{}, err
	}
	messages, err := decodeMessages(top["messages"])
	if err != nil {
		return ValidatedRequest{}, configuredError(err)
	}
	// The shared inspector owns the exact Chat media slots and wire source
	// forms, including data URL unwrapping. It cannot be bypassed by a raw
	// content part that the text whitelist alone would accept.
	//
	// The document scan at the top of this function covered the client bytes.
	// Tool-image relocation changes the bytes, so the strict scan runs once
	// again at this original media point for the changed document; unchanged
	// bytes keep the same earlier proof. This preserves the old inspector's
	// error category for a normalized body that crosses the fixed structural
	// budgets.
	if !bytes.Equal(normalized, raw) {
		if err := protocol.CheckDocumentWithin(normalized, limits.HardCapLimit()); err != nil {
			return ValidatedRequest{}, gatewayMediaError(err)
		}
	}
	snapshot, err := protocol.NewValidatedRequestSnapshot(protocol.OpenAIChat, normalized, limits.HardCapLimit(), top, messages)
	if err != nil {
		return ValidatedRequest{}, gatewayMediaError(err)
	}
	if _, err := snapshot.Media(); err != nil {
		return ValidatedRequest{}, gatewayMediaError(err)
	}
	if err := validateTools(top); err != nil {
		return ValidatedRequest{}, configuredError(err)
	}
	// Tool presence is not computed here: validateTools already owns the tools
	// error order, and the snapshot derives the structural flag lazily when
	// admission asks for it. Keeping it lazy also preserves the legacy
	// functions/function_call error path for the complete evaluation.
	var role string
	_ = decodeStructuralFields(messages[len(messages)-1], map[string]any{"role": &role})
	turn := "continuation"
	// A synthesized trailing user message belongs to the tool-result batch it
	// describes. The admitted turn stays whatever the original final role said,
	// exactly as if no relocation had happened.
	if !appended && (role == "user" || role == "system") {
		turn = "new_turn"
	}
	return ValidatedRequest{Model: model, Stream: stream, Body: append(json.RawMessage(nil), normalized...), TurnKind: turn, Limits: limits, snapshot: snapshot, audit: snapshot.NewAuditCache()}, nil
}

// routingOverrideFields are client controls that could select an origin,
// provider or route. They are refused at admission, before unknown-member
// sanitation can drop them from a same-wire body.
var routingOverrideFields = []string{
	"provider", "models", "route", "transforms", "plugins", "base_url", "api_key",
}

// rejectRoutingOverrides refuses the fixed routing-override member set. The
// detail is package-owned text; no client key or value is echoed.
func rejectRoutingOverrides(top map[string]json.RawMessage) error {
	for _, key := range routingOverrideFields {
		if _, exists := top[key]; exists {
			return &Error{Code: CodeUnsupportedParam, Detail: "routing override is not allowed", reason: reasonRoutingOverride}
		}
	}
	return nil
}

// SelectedRequest is one effective target body together with the thinking send
// requirement frozen by the same assembly. The requirement must travel with the
// body: relay and response handling must never re-infer it from the wire body.
// ThinkingSendUnset means the target's default-on behavior is unknown, which is
// distinct from a determined ThinkingSendNotRequired.
type SelectedRequest struct {
	Body     json.RawMessage
	Thinking upstream.ThinkingSendRequirement
	// Lossy lists the protocol package's fixed loss labels for this converted
	// body, such as hint_field. It is diagnostic data only and never carries a
	// client key or value.
	Lossy []string
	// ToolNames is this attempt's immutable namespace-tool map. It is nil for
	// every ordinary request and is never shared with another candidate.
	ToolNames *protocol.ToolNameMap
}

// ValidateSelectedRequest returns the effective, owned frozen body. It consumes
// the selected model limit; it does not look up credentials or persist anything.
func ValidateSelectedRequest(req ValidatedRequest, route configured.Route) (json.RawMessage, error) {
	selected, err := ValidateSelectedRequestResult(req, route)
	return selected.Body, err
}

// ValidateSelectedRequestResult is ValidateSelectedRequest with the thinking
// requirement frozen while the target body was built. It is the internal
// companion a caller that must observe thinking uses instead of the byte-only
// wrapper.
func ValidateSelectedRequestResult(req ValidatedRequest, route configured.Route) (SelectedRequest, error) {
	return validateSelectedWithin(req, route, true, nil)
}

// ValidateSelectedRequestPolicy checks client/endpoint policy without borrowing
// a possibly unavailable account's template, precision, reasoning or limits.
// The actual account's full assembly remains mandatory after route determination.
//
// The policy route keeps the selected target's exact wire identity and resolved
// thinking level. Replacing them with the client's public model and an implied
// follow made this probe reinterpret an already-overridden client control
// against a target that the actual send never uses. Account-scoped template,
// precision and limit values stay excluded.
func ValidateSelectedRequestPolicy(req ValidatedRequest, route configured.Route) error {
	policy := configured.Route{
		ModelID:       route.ModelID,
		UpstreamModel: route.UpstreamModel,
		API:           route.API,
		BaseURL:       route.BaseURL,
		Thinking:      route.Thinking,
		ThinkingStyle: route.ThinkingStyle,
		EndpointBody:  route.EndpointBody,
	}
	if policy.UpstreamModel == "" {
		// A structural/policy-only route may not carry a wire model, while the
		// assemblies require one. The client model keeps that probe usable.
		policy.UpstreamModel = req.Model
	}
	_, err := validateSelectedWithin(req, policy, false, nil)
	return err
}

// ValidateSelectedMedia checks only the selected target's media representation.
func ValidateSelectedMedia(req ValidatedRequest, route configured.Route) error {
	if d, ok := protocol.Lookup(sourceProtocol(req)); !ok || d.Family != protocol.FamilyConversation {
		return nil
	}
	body, err := assembleCandidateSource(req, route)
	if err != nil {
		return err
	}
	return validateMediaTarget(req, route, body)
}

func validateMediaTarget(req ValidatedRequest, route configured.Route, body json.RawMessage) error {
	source := sourceProtocol(req)
	target, ok := configured.ProtocolForAPI(route.API)
	if route.API == "" {
		target, ok = protocol.OpenAIChat, true
	}
	if !ok {
		return errf(CodeInvalidRequest, "the selected target is not supported")
	}
	limits := req.bodyLimits()
	if err := limits.ReserveConservative(requestbudget.ConversionBound(int64(len(body)))); err != nil {
		return sizeRefusal(err)
	}
	if err := protocol.ValidateMediaTargetWithin(source, target, body, limits.HardCapLimit()); err != nil {
		return selectedProtocolError(err)
	}
	return nil
}

// validateSelectedWithin reserves the conservative peak envelope of the
// candidate the selection will build, then runs the ordinary validation. A
// body whose envelope the budget cannot hold is refused before a codec
// allocates its output; the measured result is checked again afterwards.
func validateSelectedWithin(req ValidatedRequest, route configured.Route, checkOutputBound bool, output *int64) (SelectedRequest, error) {
	limits := req.bodyLimits()
	if err := limits.ReserveConservative(assemblyEnvelope(req, route)); err != nil {
		return SelectedRequest{}, sizeRefusal(err)
	}
	return validateSelectedRequest(req, route, checkOutputBound, output, nil)
}

// assemblyEnvelope is the conservative peak bound for one selected candidate.
// A cross-protocol selection decodes, re-encodes and then overlays, so it needs
// the wider conversion envelope; a Chat-to-Chat selection only assembles the
// raw body with overlays and target policy.
func assemblyEnvelope(req ValidatedRequest, route configured.Route) int64 {
	overlay := RouteOverlayBytes(route)
	source := req.Protocol
	if source == "" {
		source = protocol.OpenAIChat
	}
	if source == protocol.OpenAIChat && (route.API == "" || route.API == "openai-compatible") {
		return requestbudget.AssemblyBound(int64(len(req.Body)), overlay)
	}
	return requestbudget.ConversionBound(int64(len(req.Body)) + overlay)
}

// RouteOverlayBytes is the raw byte size of the configured body values one
// route may place into the selected request. It sizes the conservative
// envelope a caller reserves before an assembly allocates.
func RouteOverlayBytes(route configured.Route) int64 {
	var n int64
	for _, overlay := range []map[string]json.RawMessage{route.ProviderBody, route.ModelBody, route.EndpointBody} {
		for key, value := range overlay {
			n += int64(len(key) + len(value) + 4)
		}
	}
	for _, value := range route.OpenRouterQuantizations {
		n += int64(len(value) + 3)
	}
	return n
}

// validateSelectedRequest keeps Chat and Responses on the raw assembled body
// for same-protocol targets and otherwise uses the audited protocol codecs,
// using the stream mode already frozen on the validated request.
func validateSelectedRequest(req ValidatedRequest, route configured.Route, checkOutputBound bool, output *int64, source *candidateSourceScratch) (SelectedRequest, error) {
	if rawChatCandidate(req, route) {
		selected, err := validateSelectedChat(req, route, checkOutputBound, output)
		if err == nil && req.Carry != nil && req.Carry.Replaying() && !req.Carry.hasSealed(route) {
			// The sealed history exists only in the side record. A target that
			// is not its issuer sends the client's body without it and records
			// the loss; no local refusal.
			losses := []string{protocol.LossThinkingSignature}
			if req.Carry.hasSummary() {
				losses = append(losses, protocol.LossThinking)
			}
			selected.Lossy = mergeLosses(selected.Lossy, losses)
		}
		return selected, err
	}
	if rawResponsesCandidate(req, route) {
		return validateSelectedResponses(req, route, checkOutputBound, output)
	}
	var lossy []string
	body, requirement, toolNames, err := validateSelectedNative(req, route, checkOutputBound, output, source, &lossy)
	if err == nil {
		err = CheckRouteBodyCapabilitiesWithinCache(req.audit, route, body, req.bodyLimits().HardCapLimit())
	}
	return SelectedRequest{Body: body, Thinking: requirement, Lossy: lossy, ToolNames: toolNames}, err
}

func rawChatCandidate(req ValidatedRequest, route configured.Route) bool {
	return sourceProtocol(req) == protocol.OpenAIChat && (route.API == "" || route.API == "openai-compatible")
}

// rawResponsesCandidate selects the same-protocol passthrough. Any other target
// protocol keeps the conversion path.
func rawResponsesCandidate(req ValidatedRequest, route configured.Route) bool {
	return sourceProtocol(req) == protocol.OpenAIResponses && route.API == "openai-responses"
}

// validateSelectedResponses keeps the Responses body raw: overlays and the wire
// model are applied, the existing thinking policy is resolved, and only the
// output budget is rewritten. Stateful members were rejected at admission and
// are checked again here because a configured overlay could add one.
func validateSelectedResponses(req ValidatedRequest, route configured.Route, checkOutputBound bool, output *int64) (SelectedRequest, error) {
	limits := req.bodyLimits()
	source, lossy, stripErr := stripSameWireUnknown(protocol.OpenAIResponses, req)
	if stripErr != nil {
		return SelectedRequest{}, stripErr
	}
	body, requirement, err := upstream.AssembleResponsesPassthroughWithin(route, source, limits.HardCapLimit())
	if err != nil {
		if refusal := sizeError(err); refusal != nil {
			return SelectedRequest{}, refusal
		}
		var stateful *upstream.ResponsesStatefulError
		if errors.As(err, &stateful) {
			return SelectedRequest{}, unsupportedFieldErr(stateful.Field, stateful.Error())
		}
		var thinking *upstream.ThinkingUnsupportedError
		if errors.As(err, &thinking) {
			return SelectedRequest{}, thinking
		}
		return SelectedRequest{}, errf(CodeInvalidRequest, "the selected request could not be assembled")
	}
	if req.History != nil && !req.History.Allows(route) {
		// A different account or target cannot decrypt the previous turn's
		// sealed reasoning or sealed compaction history. Drop the whole input
		// item (not just its ciphertext) and record the matching loss category;
		// every other item stays unchanged.
		stripped, drop, historyErr := StripResponsesOriginHistory(body)
		if historyErr != nil {
			return SelectedRequest{}, errf(CodeInvalidRequest, "the selected request could not be converted")
		}
		if drop.Dropped() {
			body = stripped
			if drop.Reasoning {
				lossy = mergeLosses(lossy, []string{protocol.LossThinkingSignature})
				if drop.ReasoningText {
					lossy = mergeLosses(lossy, []string{protocol.LossThinking})
				}
			}
			if drop.Compaction {
				lossy = mergeLosses(lossy, []string{protocol.LossCompaction})
			}
		}
	}
	top, err := decodeTopLevel(body)
	if err != nil {
		return SelectedRequest{}, configuredError(err)
	}
	if _, err := responsesTurn(top); err != nil {
		return SelectedRequest{}, err
	}
	if output != nil {
		top["max_output_tokens"] = json.RawMessage(strconv.FormatInt(*output, 10))
		body = encodeRawObject(top)
	}
	if raw, exists := top["max_output_tokens"]; exists {
		var value int64
		if isNull(raw) || json.Unmarshal(raw, &value) != nil || value < 1 || checkOutputBound && value > route.Limit.Output {
			return SelectedRequest{}, &Error{Code: CodeInvalidRequest, Detail: "effective output limit is invalid", reason: reasonOutputLimit}
		}
	}
	if err := upstream.ValidateNativeBodyWithin(protocol.OpenAIResponses, body, req.Stream, limits.HardCapLimit()); err != nil {
		if refusal := sizeError(err); refusal != nil {
			return SelectedRequest{}, refusal
		}
		return SelectedRequest{}, errf(CodeInvalidRequest, "the selected request could not be validated")
	}
	media, err := protocol.InspectStrictResponsesMediaTop(top)
	if err != nil {
		return SelectedRequest{}, selectedProtocolError(err)
	}
	if media.Images > 0 && route.Capabilities != nil && !route.Capabilities.Images {
		return SelectedRequest{}, errf(CodeUnsupportedContent, "the selected instance does not support images")
	}
	needsTools, err := requestBodyNeedsToolsWithin(body, protocol.OpenAIResponses, protocol.RequestOptions{}, limits.HardCapLimit())
	if err != nil {
		return SelectedRequest{}, err
	}
	if needsTools && route.Capabilities != nil && !route.Capabilities.Tools {
		return SelectedRequest{}, errCandidateTools
	}
	return SelectedRequest{Body: body, Thinking: requirement, Lossy: lossy}, nil
}

func validateSelectedChat(req ValidatedRequest, route configured.Route, checkOutputBound bool, output *int64) (SelectedRequest, error) {
	body, lossy, err := stripSameWireUnknown(protocol.OpenAIChat, req)
	if err != nil {
		return SelectedRequest{}, err
	}
	body, requirement, err := upstream.AssembleBodyWithThinkingRequirementWithin(route, body, req.bodyLimits().HardCapLimit())
	return finishSelectedChat(req, route, checkOutputBound, output, body, requirement, lossy, err)
}

// stripSameWireUnknown removes only unknown sibling members from the frozen
// client body before configured overlays are assembled. Raw member order,
// numeric lexemes and every opaque value stay untouched, and no target overlay
// is filtered.
func sameWireUnknownProtocol(id protocol.ID) bool {
	switch id {
	case protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages:
		return true
	}
	return false
}

func stripSameWireUnknown(id protocol.ID, req ValidatedRequest) (json.RawMessage, []string, error) {
	// Admission already proved the exact document boundary for req.Body.
	body, paths, err := protocol.StripUnknownRequestFieldsValidated(id, req.Body)
	if err != nil {
		return nil, nil, selectedProtocolError(err)
	}
	if len(paths) == 0 {
		return body, nil, nil
	}
	return body, []string{protocol.LossUnknownField}, nil
}

func finishSelectedChat(req ValidatedRequest, route configured.Route, checkOutputBound bool, output *int64, body json.RawMessage, requirement upstream.ThinkingSendRequirement, lossy []string, err error) (SelectedRequest, error) {
	if err != nil {
		if refusal := sizeError(err); refusal != nil {
			return SelectedRequest{}, refusal
		}
		var thinking *upstream.ThinkingUnsupportedError
		if errors.As(err, &thinking) {
			// Only this typed refusal may let routing try another frozen
			// candidate. Its safe target/field metadata is preserved for the
			// terminal message.
			return SelectedRequest{}, thinking
		}
		if ue, ok := err.(*upstream.Error); ok && ue.Code == upstream.CodeReasoningFieldCollision {
			return SelectedRequest{}, &Error{Code: CodeInvalidRequest, Detail: "selected request could not be assembled", reason: reasonReasoningCollision}
		}
		return SelectedRequest{}, errf(CodeInvalidRequest, "selected request could not be assembled")
	}
	if err := checkSelectedSource(req, route, protocol.OpenAIChat, body, output != nil, nil); err != nil {
		return SelectedRequest{}, err
	}
	top, err := decodeTopLevel(body)
	if err != nil {
		return SelectedRequest{}, configuredError(err)
	}
	if err := singleChoice(top); err != nil {
		return SelectedRequest{}, err
	}
	if output != nil {
		official := upstream.IsOfficialTarget(route, protocol.OpenAIChat)
		if err := setChatOutputBudget(top, *output, official); err != nil {
			return SelectedRequest{}, err
		}
		body = encodeRawObject(top)
	}
	if _, a := top["max_tokens"]; a {
		if _, b := top["max_completion_tokens"]; b {
			return SelectedRequest{}, errf(CodeConflictingTokens, "output token limits conflict")
		}
	}
	for _, key := range []string{"max_tokens", "max_completion_tokens"} {
		if raw, exists := top[key]; exists {
			var value int64
			if json.Unmarshal(raw, &value) != nil || value < 1 || checkOutputBound && value > route.Limit.Output {
				return SelectedRequest{}, &Error{Code: CodeInvalidRequest, Detail: "effective output limit is invalid", reason: reasonOutputLimit}
			}
		}
	}
	// AssembleBody already checked effective stream_options/include_usage without
	// rejecting vendor options or looking back at the pre-overlay client value.
	limit := req.bodyLimits().HardCapLimit()
	media, err := selectedMediaCached(req.audit, protocol.OpenAIChat, body, limit)
	if err != nil {
		return SelectedRequest{}, err
	}
	body, err = protocol.NormalizeSelectedChatMediaWithin(body, top, media, limit)
	if err != nil {
		return SelectedRequest{}, selectedProtocolError(err)
	}
	return SelectedRequest{Body: body, Thinking: requirement, Lossy: lossy}, nil
}

// auditSelectedBody re-applies the exact media whitelist and the ingress size
// bound to the effective candidate body. Admission checked the client body;
// this check stops a configured overlay from introducing media or media
// positions that the target protocol never admitted.
func auditSelectedBody(id protocol.ID, body json.RawMessage) error {
	return auditSelectedBodyWithin(id, body, 0)
}

// auditSelectedBodyWithin is auditSelectedBody with the admitted decoded bound.
// Zero keeps the production hard cap for a direct internal caller.
func auditSelectedBodyWithin(id protocol.ID, body json.RawMessage, limit int64) error {
	_, err := selectedMedia(id, body, limit)
	return err
}

func selectedMedia(id protocol.ID, body json.RawMessage, limit int64) (protocol.MediaSummary, error) {
	return selectedMediaCached(nil, id, body, limit)
}

func selectedMediaCached(cache *protocol.RequestAuditCache, id protocol.ID, body json.RawMessage, limit int64) (protocol.MediaSummary, error) {
	if limit <= 0 {
		limit = config.MaxRequestBodyBytes
	}
	if int64(len(body)) > limit {
		return protocol.MediaSummary{}, errf(CodeBodyTooLarge, "the selected request exceeds the size limit")
	}
	media, err := cache.InspectMedia(id, body, limit)
	if err != nil {
		if conversion, ok := err.(*protocol.Error); ok {
			switch conversion.Code {
			case protocol.CodeTooLarge:
				return protocol.MediaSummary{}, errf(CodeBodyTooLarge, "the selected request exceeds the size limit")
			case protocol.CodeUnsupported, protocol.CodeInvalidBody:
				return protocol.MediaSummary{}, errf(CodeUnsupportedContent, "the selected request carries unsupported media")
			}
		}
		return protocol.MediaSummary{}, errf(CodeInvalidRequest, "the selected request carries invalid media")
	}
	return media, nil
}

func singleChoice(top map[string]json.RawMessage) error {
	if raw, exists := top["n"]; exists && string(bytes.TrimSpace(raw)) != "1" {
		return &Error{Code: CodeUnsupportedParam, Detail: "n must be omitted or 1", reason: reasonSingleChoice}
	}
	return nil
}

// configuredError preserves a helper's category without returning wire values
// embedded in its diagnostic detail.
func configuredError(err error) error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return &Error{Code: e.Code, Detail: "configured request is not supported"}
	}
	return &Error{Code: CodeInvalidRequest, Detail: "configured request is invalid"}
}
