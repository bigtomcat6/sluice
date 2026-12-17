package gateway

import (
	"context"
	"encoding/json"
	"errors"

	"sluice/internal/configured"
	"sluice/internal/decisions"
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
func validateSelectedNative(req ValidatedRequest, route configured.Route, checkOutputBound bool, output *int64, preflight *candidateSourceScratch, lossy *[]string) (json.RawMessage, upstream.ThinkingSendRequirement, *protocol.ToolNameMap, error) {
	source := req.Protocol
	if source == "" {
		source = protocol.OpenAIChat
	}
	target, ok := configured.ProtocolForAPI(route.API)
	if !ok || route.UpstreamModel == "" {
		return nil, upstream.ThinkingSendUnset, nil, errf(CodeInvalidRequest, "the selected target is not supported")
	}
	sourceDescriptor, sourceOK := protocol.Lookup(source)
	targetDescriptor, targetOK := protocol.Lookup(target)
	if !sourceOK || !targetOK {
		return nil, upstream.ThinkingSendUnset, nil, errf(CodeInvalidRequest, "the selected target is not supported")
	}
	if sourceDescriptor.Family != targetDescriptor.Family {
		return nil, upstream.ThinkingSendUnset, nil, errf(CodeUnsupportedFeature, "conversation and decision protocols cannot be converted")
	}
	if sourceDescriptor.Family == protocol.FamilyDecision {
		if output != nil {
			return nil, upstream.ThinkingSendUnset, nil, errf(CodeUnsupportedFeature, "strict instance routing supports text conversations only")
		}
		if source == protocol.SystemOne && target == protocol.SystemOne {
			body, err := validateSelectedSystemOne(req, route)
			return body, upstream.ThinkingSendUnset, nil, err
		}
		body, err := validateSelectedDecision(req, route, source, target)
		return body, upstream.ThinkingSendUnset, nil, err
	}
	// A same-wire target keeps the client's own vocabulary. Sanitize unknown
	// siblings from the client body before configured overlays are assembled,
	// so both the raw preserve branch and the same-wire codec path see the
	// admitted protocol shape. Cross-wire bodies stay untouched for the Rust
	// request operation, which owns their source paths.
	sourceBody := req.Body
	sameWireLossy := []string(nil)
	if source == target && sameWireUnknownProtocol(source) {
		var stripErr error
		sourceBody, sameWireLossy, stripErr = stripSameWireUnknown(source, req)
		if stripErr != nil {
			return nil, upstream.ThinkingSendUnset, nil, stripErr
		}
		if len(sameWireLossy) > 0 && lossy != nil {
			*lossy = mergeLosses(*lossy, sameWireLossy)
		}
	}
	var body json.RawMessage
	var err error
	if preflight != nil && len(sameWireLossy) == 0 {
		body = preflight.body
	} else {
		body, err = upstream.AssembleNativeSourceBodyWithin(route, sourceBody, req.bodyLimits().HardCapLimit())
	}
	if err != nil {
		if sizeError(err) != nil {
			return nil, upstream.ThinkingSendUnset, nil, sizeError(err)
		}
		return nil, upstream.ThinkingSendUnset, nil, errf(CodeInvalidRequest, "the selected request could not be assembled")
	}
	body, intent, preserve, err := upstream.ResolveThinking(route, source, body, req.Carry != nil)
	if err != nil {
		if sizeError(err) != nil {
			return nil, upstream.ThinkingSendUnset, nil, sizeError(err)
		}
		var refusal *upstream.ThinkingUnsupportedError
		if errors.As(err, &refusal) {
			return nil, upstream.ThinkingSendUnset, nil, refusal
		}
		return nil, upstream.ThinkingSendUnset, nil, errf(CodeInvalidRequest, "the selected request could not be assembled")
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
			return nil, upstream.ThinkingSendUnset, nil, configuredError(err)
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
		body = encodeRawObject(top)
		if target == protocol.AnthropicMessages {
			if _, err := protocol.InspectStrictMessagesMediaTop(top); err != nil {
				return nil, upstream.ThinkingSendUnset, nil, selectedProtocolError(err)
			}
		} else if _, err := req.audit.InspectMedia(target, body, req.bodyLimits().HardCapLimit()); err != nil {
			return nil, upstream.ThinkingSendUnset, nil, selectedProtocolError(err)
		}
		if err := upstream.ValidateNativeBodyWithin(target, body, req.Stream, req.bodyLimits().HardCapLimit()); err != nil {
			if sizeError(err) != nil {
				return nil, upstream.ThinkingSendUnset, nil, sizeError(err)
			}
			return nil, upstream.ThinkingSendUnset, nil, errf(CodeInvalidRequest, "the selected request could not be converted")
		}
		if _, err := selectedMediaCached(req.audit, target, body, req.bodyLimits().HardCapLimit()); err != nil {
			return nil, upstream.ThinkingSendUnset, nil, err
		}
		return append(json.RawMessage(nil), body...), requirement, nil, nil
	}
	if err := checkSelectedSource(req, route, source, body, output != nil, preflight); err != nil {
		return nil, upstream.ThinkingSendUnset, nil, err
	}
	// Frozen facts of this conversion. The same-wire Go codec path projects
	// them onto protocol.RequestOptions; the cross-wire path passes them to the
	// one Rust request operation.
	options := selectedConversationOptions(req, route, target, intent, checkOutputBound, output)
	var out json.RawMessage
	var toolNames *protocol.ToolNameMap
	if source == target {
		// A recognized same-wire pair keeps the audited Go codec path that
		// predates the Rust request operation: decode, apply the frozen
		// max-token choice and intent, restore admitted carry with its #66
		// per-record decision, and re-encode through the same protocol's codec.
		// The Rust operation is for cross-wire conversion only; a same-wire
		// request is neither a raw bypass nor a Rust fallback.
		out, err = selectedSameWireBody(req, route, source, intent, options, checkOutputBound, output, body, lossy)
		if err != nil {
			return nil, upstream.ThinkingSendUnset, nil, err
		}
	} else {
		// The one Rust request operation owns decode, the effective max-token
		// choice, the frozen thinking intent, the admitted carry restore and
		// target encode. Everything before and after this call stays the same
		// byte-level Go policy.
		var carry []decisions.CarryRecord
		if checkOutputBound || output != nil {
			// Each admitted record is projected independently: only a record that
			// this exact target can seal carries its ciphertext and original call
			// IDs. A foreign record contributes only its summaries and keeps the
			// client's replacement IDs, so no foreign sealed material crosses FFI.
			carry = selectedCarryRecords(req.Carry, route)
		}
		converted, err := decisions.ConvertRequest(source, target, body, options, carry)
		if err != nil {
			if lossy != nil {
				// A conversion that completed the restore before a later bound or
				// encode failure still publishes the completed restore losses. A
				// restore failure itself publishes none.
				*lossy = mergeLosses(*lossy, decisions.ConversationLosses(err))
			}
			return nil, upstream.ThinkingSendUnset, nil, selectedConversationError(err)
		}
		// The borrowed Rust wire body is used only by the synchronous
		// validation below. The final append is the single Go ownership copy;
		// Release runs after that copy is made.
		defer converted.Release()
		out = json.RawMessage(converted.Body)
		toolNames = converted.ToolNames
		if lossy != nil {
			// Only the protocol package's fixed Loss labels are retained; the
			// target encoder never records client keys or values here. Restored
			// history losses and target encoder losses are unioned with the
			// conversion findings.
			*lossy = mergeLosses(*lossy, converted.Losses)
		}
	}
	if target == protocol.OpenAIChat {
		// The converted body must consume the same saved Chat target policy as
		// the legacy raw path. Overlays were already applied before decoding;
		// only the target policy is applied here. The native intent already owns
		// the outcome, but the policy still supplies its exact Chat spelling.
		var chatRequirement upstream.ThinkingSendRequirement
		out, chatRequirement, err = upstream.AssembleChatTargetBodyWithThinkingRequirementWithin(route, out, req.bodyLimits().HardCapLimit())
		if err != nil {
			return nil, upstream.ThinkingSendUnset, nil, selectedChatAssemblyError(err)
		}
		if requirement == upstream.ThinkingSendUnset {
			requirement = chatRequirement
		}
		if source == protocol.OpenAIResponses && upstream.IsOfficialTarget(route, protocol.OpenAIChat) {
			// The source's explicit store is mapped through the shared IR; only
			// an omitted store takes the official target's stateless default.
			out, err = upstream.ApplyOfficialChatStoreDefault(out)
			if err != nil {
				return nil, upstream.ThinkingSendUnset, nil, errf(CodeInvalidRequest, "the selected request could not be converted")
			}
		}
	}
	if target == protocol.OpenAIResponses && source == protocol.OpenAIChat && upstream.IsOfficialTarget(route, protocol.OpenAIResponses) {
		// Chat omits tool strict while the official Responses target has a
		// different default, so an omitted value is made explicit.
		out, err = upstream.ApplyOfficialResponsesToolStrict(out)
		if err != nil {
			return nil, upstream.ThinkingSendUnset, nil, errf(CodeInvalidRequest, "the selected request could not be converted")
		}
		if req.Carry != nil && requirement != upstream.ThinkingSendNotRequired {
			if (checkOutputBound || output != nil) && req.Carry.ownerErr != nil {
				return nil, upstream.ThinkingSendUnset, nil, req.Carry.ownerErr
			}
			top, err := decodeTopLevel(out)
			if err != nil {
				return nil, upstream.ThinkingSendUnset, nil, err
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
				return nil, upstream.ThinkingSendUnset, nil, sizeError(err)
			}
			return nil, upstream.ThinkingSendUnset, nil, errf(CodeInvalidRequest, "the selected request could not be converted")
		}
	}
	if err := upstream.ValidateNativeBodyWithin(target, out, req.Stream, req.bodyLimits().HardCapLimit()); err != nil {
		if sizeError(err) != nil {
			return nil, upstream.ThinkingSendUnset, nil, sizeError(err)
		}
		return nil, upstream.ThinkingSendUnset, nil, errf(CodeInvalidRequest, "the selected request could not be converted")
	}
	if _, err := selectedMediaCached(req.audit, target, out, req.bodyLimits().HardCapLimit()); err != nil {
		return nil, upstream.ThinkingSendUnset, nil, err
	}
	return append(json.RawMessage(nil), out...), requirement, toolNames, nil
}

// selectedSameWireBody keeps the audited Go codec path for a target that is the
// client's own conversation protocol. A same-protocol request is not a raw
// bypass: it still decodes and re-encodes through the shared representation, so
// the target's own vocabulary, exact tool-argument bytes and signatures survive
// exactly as they did before the Rust request operation existed. The #66 carry
// restore keeps its per-record sealed decision and publishes completed restore
// losses even when a later bound or encode refusal follows. This path never
// falls back to the Rust operation, and the Rust operation never runs first.
func selectedSameWireBody(req ValidatedRequest, route configured.Route, source protocol.ID, intent *protocol.Reasoning, options decisions.ConversationOptions, checkOutputBound bool, output *int64, body json.RawMessage, lossy *[]string) (json.RawMessage, error) {
	protocolOptions := selectedProtocolRequestOptions(options)
	decoded, _, unknown, err := protocol.DecodeRequestDetailedWithin(source, body, protocolOptions, req.bodyLimits().HardCapLimit())
	if err != nil {
		return nil, selectedProtocolError(err)
	}
	if len(unknown) > 0 && lossy != nil {
		*lossy = mergeLosses(*lossy, []string{protocol.LossUnknownField})
	}
	if decoded.Stream != req.Stream {
		return nil, errf(CodeInvalidRequest, "the effective stream mode changed")
	}
	if output != nil {
		limit := *output
		decoded.MaxTokens = &limit
	}
	decoded.Reasoning = intent
	if checkOutputBound || output != nil {
		restoreLosses, err := req.Carry.restore(decoded, route)
		if err != nil {
			return nil, err
		}
		if lossy != nil {
			*lossy = mergeLosses(*lossy, restoreLosses)
		}
	}
	if decoded.MaxTokens != nil && (*decoded.MaxTokens < 1 || checkOutputBound && *decoded.MaxTokens > route.Limit.Output) {
		return nil, &Error{Code: CodeInvalidRequest, Detail: "effective output limit is invalid", reason: reasonOutputLimit}
	}
	out, losses, err := protocol.EncodeRequestWithin(source, decoded, protocolOptions, req.bodyLimits().HardCapLimit())
	if err != nil {
		return nil, selectedProtocolError(err)
	}
	if lossy != nil {
		*lossy = mergeLosses(*lossy, losses)
	}
	return out, nil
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

// ValidateDecisionTarget checks whether the frozen transport can carry the
// client's decision wire. Only native System One owns the /ai/run wrapper.
func ValidateDecisionTarget(source protocol.ID, route configured.Route) error {
	if route.SystemOneUpstreamFormat == protocol.SystemOneUpstreamCloudflare &&
		source != protocol.SystemOne && protocol.IsDecision(source) {
		return errf(CodeUnsupportedFeature, "a translated decision request cannot use this target's Cloudflare System One wrapper")
	}
	return nil
}

// validateSelectedDecision applies the frozen source overlays once and lets the
// Rust codec translate or validate the exact target wire. Capabilities come
// from the production default (none) plus only an exact test grant; a model
// alias, host, header or body never authorizes media or box support.
func validateSelectedDecision(req ValidatedRequest, route configured.Route, source, target protocol.ID) (json.RawMessage, error) {
	if err := ValidateDecisionTarget(source, route); err != nil {
		return nil, err
	}
	if req.Stream {
		return nil, errf(CodeUnsupportedFeature, "decision protocols do not support streaming")
	}
	if route.Thinking != "" && route.Thinking != "follow" {
		return nil, errf(CodeUnsupportedFeature, "configured thinking cannot be represented by a decision protocol")
	}
	limit := req.bodyLimits().HardCapLimit()
	body, err := upstream.AssembleNativeBodyWithin(route, req.Body, limit)
	if err != nil {
		if refusal := sizeError(err); refusal != nil {
			return nil, refusal
		}
		return nil, errf(CodeInvalidRequest, "the selected request could not be assembled")
	}
	if len(body) > 0 && !json.Valid(body) {
		return nil, errf(CodeInvalidJSON, "body fails strict JSON validation")
	}
	translated, err := decisions.TranslateRequest(source, target, route.UpstreamModel, decisionCapabilities(route), body)
	if err != nil {
		return nil, decisionCodecError(err)
	}
	if int64(len(translated.Body)) > limit {
		return nil, errf(CodeBodyTooLarge, "the selected request exceeds the size limit")
	}
	return append(json.RawMessage(nil), translated.Body...), nil
}

// DecisionCapabilities returns the exact route's test grant or the conservative
// production profile. Production configuration has no grant surface.
func DecisionCapabilities(route configured.Route) decisions.Capabilities {
	return decisionCapabilities(route)
}

// DecisionDangerZone reports whether this final System One target body carries
// one or more assets and the exact target independently holds the image grant.
// A model name, alias, host, header or body value never grants it; production
// has no grant at all.
func DecisionDangerZone(route configured.Route, body []byte) bool {
	if route.API != "system-one" || !decisionCapabilities(route).Images {
		return false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return false
	}
	_, ok := top["assets"]
	return ok
}

// decisionCapabilities returns the exact route's test grant or the conservative
// production profile. Production configuration has no grant surface.
func decisionCapabilities(route configured.Route) decisions.Capabilities {
	return decisions.CapabilitiesFor(decisions.Route{
		EndpointID:    route.EndpointID,
		ProviderID:    route.ProviderID,
		UpstreamModel: route.UpstreamModel,
		Protocol:      decisionProtocol(route.API),
	})
}

func decisionProtocol(api string) protocol.ID {
	if id, ok := configured.ProtocolForAPI(api); ok {
		return id
	}
	return ""
}

// decisionSourceKey carries the admitted client protocol to the later candidate
// preparation. It is a fixed internal value, never client text.
type decisionSourceKey struct{}

// WithDecisionSource marks one executed decision request.
func WithDecisionSource(ctx context.Context, source protocol.ID) context.Context {
	return context.WithValue(ctx, decisionSourceKey{}, source)
}

// DecisionSource reports the admitted client protocol when it is a decision.
func DecisionSource(ctx context.Context) (protocol.ID, bool) {
	source, ok := ctx.Value(decisionSourceKey{}).(protocol.ID)
	return source, ok && protocol.IsDecision(source)
}

// decisionCodecError preserves the codec's stable categories and the 32 MiB
// bound. A panic is a fixed local failure; no payload is echoed.
func decisionCodecError(err error) error {
	if errors.Is(err, decisions.ErrTooLarge) {
		return errf(CodeBodyTooLarge, "the decision request exceeds the size limit")
	}
	if errors.Is(err, decisions.ErrPanic) {
		return errf(CodeInvalidRequest, "the decision codec failed")
	}
	var codec *decisions.Error
	if errors.As(err, &codec) {
		switch codec.Code {
		case "invalid_json", "invalid_body", "unsupported_feature":
			message := codec.Detail
			if message == "" {
				message = "the selected request does not match the decision profile"
			}
			// The diagnostic is fixed public context from the codec (question
			// ordinal, field, limit); it never contains a request value or vendor
			// text. It becomes the client message in the inbound envelope.
			return &Error{Code: codec.Code, Detail: message, reason: reasonDecisionConversion, clientMessage: message}
		}
	}
	return errf(CodeInvalidRequest, "the selected request could not be converted")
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
// gateway categories, exposing only the protocol's fixed field diagnostics.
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
