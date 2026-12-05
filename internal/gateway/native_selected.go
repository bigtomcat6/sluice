package gateway

import (
	"encoding/json"
	"errors"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// validateSelectedNative applies the candidate overlays first, then converts
// the frozen client protocol into the selected target protocol. Every decision
// uses effective values: a client value that a legal overlay replaces is never
// rejected early, and the frozen stream is never re-read from a body. Decision
// protocols never enter that conversion: a cross-family pair is unsupported
// before any target assembly, and a same-family decision target keeps its raw
// request profile.
func validateSelectedNative(req ValidatedRequest, route configured.Route, checkOutputBound bool, output *int64, preflight *candidateSourceScratch, lossy *[]string) (json.RawMessage, upstream.ThinkingSendRequirement, error) {
	source := req.Protocol
	if source == "" {
		source = protocol.OpenAIChat
	}
	target, ok := configured.ProtocolForAPI(route.API)
	if !ok || route.UpstreamModel == "" {
		return nil, upstream.ThinkingSendUnset, errf(CodeInvalidRequest, "the selected target is not supported")
	}
	sourceDescriptor, sourceOK := protocol.Lookup(source)
	targetDescriptor, targetOK := protocol.Lookup(target)
	if !sourceOK || !targetOK {
		return nil, upstream.ThinkingSendUnset, errf(CodeInvalidRequest, "the selected target is not supported")
	}
	if sourceDescriptor.Family != targetDescriptor.Family {
		return nil, upstream.ThinkingSendUnset, errf(CodeUnsupportedFeature, "conversation and decision protocols cannot be converted")
	}
	if sourceDescriptor.Family == protocol.FamilyDecision {
		if output != nil {
			return nil, upstream.ThinkingSendUnset, errf(CodeUnsupportedFeature, "strict instance routing supports text conversations only")
		}
		if source != protocol.SystemOne || target != protocol.SystemOne {
			return nil, upstream.ThinkingSendUnset, errf(CodeUnsupportedFeature, "the selected decision target is not supported")
		}
		body, err := validateSelectedSystemOne(req, route)
		return body, upstream.ThinkingSendUnset, err
	}
	var body json.RawMessage
	var err error
	if preflight != nil {
		body = preflight.body
	} else {
		body, err = upstream.AssembleNativeSourceBodyWithin(route, req.Body, req.bodyLimits().HardCapLimit())
	}
	if err != nil {
		if sizeError(err) != nil {
			return nil, upstream.ThinkingSendUnset, sizeError(err)
		}
		return nil, upstream.ThinkingSendUnset, errf(CodeInvalidRequest, "the selected request could not be assembled")
	}
	body, intent, preserve, err := upstream.ResolveThinking(route, source, body, req.Carry != nil)
	if err != nil {
		if sizeError(err) != nil {
			return nil, upstream.ThinkingSendUnset, sizeError(err)
		}
		var refusal *upstream.ThinkingUnsupportedError
		if errors.As(err, &refusal) {
			return nil, upstream.ThinkingSendUnset, refusal
		}
		return nil, upstream.ThinkingSendUnset, errf(CodeInvalidRequest, "the selected request could not be assembled")
	}
	requirement := upstream.ThinkingRequirementForIntent(intent)
	if officialRequirement, ok := upstream.OfficialSendRequirement(route, target, intent); ok {
		requirement = officialRequirement
	}
	if preserve {
		// An unknown native target receiving its own protocol keeps the exact
		// client controls. They already use that target's vocabulary, so there
		// is nothing to translate and nothing may be dropped. The skipped
		// target codec still owns the wire identity and envelope, so restore
		// only those fields; the source codec also used to own the media error
		// categories, so inspect them here with the same mapping.
		top, err := decodeTopLevel(body)
		if err != nil {
			return nil, upstream.ThinkingSendUnset, configuredError(err)
		}
		if targetDescriptor.ModelInPath {
			delete(top, "model")
		} else {
			model, _ := json.Marshal(route.UpstreamModel)
			top["model"] = model
		}
		if !targetDescriptor.StreamInPath {
			top["stream"] = json.RawMessage("false")
			if req.Stream {
				top["stream"] = json.RawMessage("true")
			}
		}
		if target == protocol.OpenAIResponses {
			// The target codec never forwards stateful Responses requests.
			top["store"] = json.RawMessage("false")
		}
		body = encodeRawObject(top)
		if _, err := req.audit.InspectMedia(target, body, req.bodyLimits().HardCapLimit()); err != nil {
			return nil, upstream.ThinkingSendUnset, selectedProtocolError(err)
		}
		if err := upstream.ValidateNativeBodyWithin(target, body, req.Stream, req.bodyLimits().HardCapLimit()); err != nil {
			if sizeError(err) != nil {
				return nil, upstream.ThinkingSendUnset, sizeError(err)
			}
			return nil, upstream.ThinkingSendUnset, errf(CodeInvalidRequest, "the selected request could not be converted")
		}
		if _, err := selectedMediaCached(req.audit, target, body, req.bodyLimits().HardCapLimit()); err != nil {
			return nil, upstream.ThinkingSendUnset, err
		}
		return append(json.RawMessage(nil), body...), requirement, nil
	}
	if err := checkSelectedSource(req, route, source, body, output != nil, preflight); err != nil {
		return nil, upstream.ThinkingSendUnset, err
	}
	defaultMaxTokens := route.Limit.Output
	if output != nil {
		defaultMaxTokens = *output
	}
	if !checkOutputBound && defaultMaxTokens < 1 {
		// The policy view has no account limit. A positive placeholder lets the
		// encoder check target-required shape; it is never dispatched.
		defaultMaxTokens = 1
	}
	options := protocol.RequestOptions{
		Model:            route.UpstreamModel,
		Stream:           req.Stream,
		DefaultMaxTokens: defaultMaxTokens,
		AllowMaxEffort:   upstream.IsOfficialTarget(route, target),
		Strict:           true,
	}
	if upstream.IsMistralChat(route) {
		// The final Chat preparation turns this text into a thinking block.
		options.ChatReasoningField = "reasoning_content"
	}
	decoded, _, err := protocol.DecodeRequestWithin(source, body, options, req.bodyLimits().HardCapLimit())
	if err != nil {
		return nil, upstream.ThinkingSendUnset, selectedProtocolError(err)
	}
	if decoded.Stream != req.Stream {
		return nil, upstream.ThinkingSendUnset, errf(CodeInvalidRequest, "the effective stream mode changed")
	}
	if output != nil {
		n := *output
		decoded.MaxTokens = &n
	}
	decoded.Reasoning = intent
	if checkOutputBound || output != nil {
		if err := req.Carry.restore(decoded); err != nil {
			return nil, upstream.ThinkingSendUnset, err
		}
	}
	if decoded.MaxTokens != nil && (*decoded.MaxTokens < 1 || checkOutputBound && *decoded.MaxTokens > route.Limit.Output) {
		return nil, upstream.ThinkingSendUnset, &Error{Code: CodeInvalidRequest, Detail: "effective output limit is invalid", reason: reasonOutputLimit}
	}
	out, losses, err := protocol.EncodeRequestWithin(target, decoded, options, req.bodyLimits().HardCapLimit())
	if err != nil {
		return nil, upstream.ThinkingSendUnset, selectedProtocolError(err)
	}
	if lossy != nil {
		// Only the protocol package's fixed Loss labels are retained; the
		// target encoder never records client keys or values here.
		*lossy = append([]string(nil), losses...)
	}
	if target == protocol.OpenAIChat {
		// The converted body must consume the same saved Chat target policy as
		// the legacy raw path. Overlays were already applied before decoding;
		// only the target policy is applied here. The native intent already owns
		// the outcome, but the policy still supplies its exact Chat spelling.
		var chatRequirement upstream.ThinkingSendRequirement
		out, chatRequirement, err = upstream.AssembleChatTargetBodyWithThinkingRequirementWithin(route, out, req.bodyLimits().HardCapLimit())
		if err != nil {
			return nil, upstream.ThinkingSendUnset, selectedChatAssemblyError(err)
		}
		if requirement == upstream.ThinkingSendUnset {
			requirement = chatRequirement
		}
		if source == protocol.OpenAIResponses && upstream.IsOfficialTarget(route, protocol.OpenAIChat) {
			// The source's explicit store is mapped through the shared IR; only
			// an omitted store takes the official target's stateless default.
			out, err = upstream.ApplyOfficialChatStoreDefault(out)
			if err != nil {
				return nil, upstream.ThinkingSendUnset, errf(CodeInvalidRequest, "the selected request could not be converted")
			}
		}
	}
	if target == protocol.OpenAIResponses && source == protocol.OpenAIChat && upstream.IsOfficialTarget(route, protocol.OpenAIResponses) {
		// Chat omits tool strict while the official Responses target has a
		// different default, so an omitted value is made explicit.
		out, err = upstream.ApplyOfficialResponsesToolStrict(out)
		if err != nil {
			return nil, upstream.ThinkingSendUnset, errf(CodeInvalidRequest, "the selected request could not be converted")
		}
		if req.Carry != nil && requirement != upstream.ThinkingSendNotRequired {
			if (checkOutputBound || output != nil) && req.Carry.ownerErr != nil {
				return nil, upstream.ThinkingSendUnset, req.Carry.ownerErr
			}
			top, err := decodeTopLevel(out)
			if err != nil {
				return nil, upstream.ThinkingSendUnset, err
			}
			top["include"] = json.RawMessage(carryInclude)
			out = encodeRawObject(top)
		}
	}
	if upstream.IsMistralChat(route) {
		// A configured metadata member is target-only: the source decode above
		// cannot see it, so it is reapplied after every target transformation
		// and before the final size, strict-JSON and privacy checks.
		out, err = upstream.ApplyConfiguredMistralMetadataWithin(route, out, req.bodyLimits().HardCapLimit())
		if err != nil {
			if sizeError(err) != nil {
				return nil, upstream.ThinkingSendUnset, sizeError(err)
			}
			return nil, upstream.ThinkingSendUnset, errf(CodeInvalidRequest, "the selected request could not be converted")
		}
	}
	if err := upstream.ValidateNativeBodyWithin(target, out, req.Stream, req.bodyLimits().HardCapLimit()); err != nil {
		if sizeError(err) != nil {
			return nil, upstream.ThinkingSendUnset, sizeError(err)
		}
		return nil, upstream.ThinkingSendUnset, errf(CodeInvalidRequest, "the selected request could not be converted")
	}
	if _, err := selectedMediaCached(req.audit, target, out, req.bodyLimits().HardCapLimit()); err != nil {
		return nil, upstream.ThinkingSendUnset, err
	}
	return append(json.RawMessage(nil), out...), requirement, nil
}

// validateSelectedSystemOne keeps the decision profile raw. State, questions
// and answers never enter the conversation representation, so no numeric token
// is re-encoded and no Chat or generation parameter is injected. The assembled
// body is checked once more against the frozen non-stream mode before any
// caller may send it.
func validateSelectedSystemOne(req ValidatedRequest, route configured.Route) (json.RawMessage, error) {
	if req.Stream {
		return nil, errf(CodeUnsupportedFeature, "System One does not support streaming")
	}
	body, err := upstream.AssembleSystemOneBodyWithin(route, req.Body, req.bodyLimits().HardCapLimit())
	if err != nil {
		if sizeError(err) != nil {
			return nil, sizeError(err)
		}
		return nil, errf(CodeInvalidRequest, "the selected request could not be assembled")
	}
	if err := upstream.ValidateNativeBodyWithin(protocol.SystemOne, body, false, req.bodyLimits().HardCapLimit()); err != nil {
		if sizeError(err) != nil {
			return nil, sizeError(err)
		}
		return nil, errf(CodeInvalidRequest, "the selected request does not match the selected target")
	}
	return append(json.RawMessage(nil), body...), nil
}

// selectedChatAssemblyError preserves the legacy Chat assembly categories for
// a converted body without carrying upstream diagnostics to the client.
func selectedChatAssemblyError(err error) error {
	if refusal := sizeError(err); refusal != nil {
		return refusal
	}
	var thinking *upstream.ThinkingUnsupportedError
	if errors.As(err, &thinking) {
		return thinking
	}
	var upstreamError *upstream.Error
	if errors.As(err, &upstreamError) && upstreamError.Code == upstream.CodeReasoningFieldCollision {
		return &Error{Code: CodeInvalidRequest, Detail: "selected request could not be assembled", reason: reasonReasoningCollision}
	}
	return errf(CodeInvalidRequest, "the selected request could not be assembled")
}

// selectedProtocolError maps conversion failures onto the existing stable
// gateway categories without carrying conversion diagnostics to the client.
func selectedProtocolError(err error) error {
	if refusal := sizeError(err); refusal != nil {
		return refusal
	}
	var conversion *protocol.Error
	if errors.As(err, &conversion) {
		switch conversion.Code {
		case protocol.CodeUnsupported:
			mapped := &Error{Code: CodeUnsupportedFeature, Detail: "the selected target cannot represent the request"}
			if conversion.UnsupportedField {
				mapped.reason = reasonUnsupportedField
				mapped.field = conversion.Field
				mapped.clientMessage = conversion.Detail
			}
			return mapped
		case protocol.CodeInvalidToolCallID:
			return &Error{Code: CodeInvalidToolHistory, Detail: "the selected request has an invalid tool history"}
		case protocol.CodeMissingMaxTokens:
			return &Error{Code: CodeInvalidRequest, Detail: "effective output limit is invalid", reason: reasonOutputLimit}
		}
	}
	return errf(CodeInvalidRequest, "the selected request could not be converted")
}
