package upstream

import (
	"bytes"
	"encoding/json"
	"slices"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
	"sluice/internal/protocol"
)

// officialTarget resolves the exact official address for one selected target.
// known is false for an official model outside the Task VI table; its default
// and model capabilities are unknown.
func officialTarget(route configured.Route, target protocol.ID) (thinking.OfficialRule, bool, bool) {
	if target != protocol.OpenAIChat && target != protocol.OpenAIResponses {
		return thinking.OfficialRule{}, false, false
	}
	base, err := configured.CanonicalBaseURL(route.BaseURL)
	if err != nil {
		base, err = configured.CanonicalModelBaseURL(route.BaseURL)
	}
	if err != nil || !thinking.OfficialAddress(string(target), base) {
		return thinking.OfficialRule{}, false, false
	}
	rule, known := thinking.OfficialModelRule(route.UpstreamModel)
	return rule, known, true
}

// officialChatTarget is the Chat-target spelling. An empty API is the legacy
// Chat assembly spelling and still means the Chat protocol, so the canonical
// official address owns its rules just like an explicitly configured Chat
// provider.
func officialChatTarget(route configured.Route) (thinking.OfficialRule, bool, bool) {
	if route.API != "" {
		id, ok := configured.ProtocolForAPI(route.API)
		if !ok || id != protocol.OpenAIChat {
			return thinking.OfficialRule{}, false, false
		}
	}
	return officialTarget(route, protocol.OpenAIChat)
}

// IsOfficialTarget reports whether the selected route's exact canonical
// address is the official API for that target protocol.
func IsOfficialTarget(route configured.Route, target protocol.ID) bool {
	_, _, official := officialTarget(route, target)
	return official
}

// IsOfficialTableTarget reports whether the route's exact address and wire model
// select an official table row. Those models may legally choose not to think, so
// a normal zero-reasoning answer is not evidence that thinking was swallowed.
func IsOfficialTableTarget(route configured.Route) bool {
	target := protocol.OpenAIChat
	if route.API != "" {
		id, ok := configured.ProtocolForAPI(route.API)
		if !ok {
			return false
		}
		target = id
	}
	_, known, official := officialTarget(route, target)
	return official && known
}

// OfficialSendRequirement applies the official model table's default when the
// effective intent is absent. ok is false for a non-official target, whose
// requirement stays with its existing generic derivation.
func OfficialSendRequirement(route configured.Route, target protocol.ID, intent *protocol.Reasoning) (ThinkingSendRequirement, bool) {
	rule, known, official := officialTarget(route, target)
	if !official {
		return ThinkingSendUnset, false
	}
	return officialRequirement(rule, known, intent), true
}

// officialRequirement reports what the upstream does when the resolved intent
// is sent. An unlisted model's no-intent default is unknown, not "required".
func officialRequirement(rule thinking.OfficialRule, known bool, reasoning *protocol.Reasoning) ThinkingSendRequirement {
	if officialNone(reasoning) {
		return ThinkingSendNotRequired
	}
	if reasoning != nil {
		return ThinkingSendRequired
	}
	if !known {
		return ThinkingSendUnset
	}
	if rule.DefaultEffort == thinking.OfficialDefaultNone {
		return ThinkingSendNotRequired
	}
	return ThinkingSendRequired
}

func officialNone(reasoning *protocol.Reasoning) bool {
	return reasoning != nil && (reasoning.Disabled || reasoning.Effort == "none")
}

// officialControlField names the only thinking member the official protocol
// may carry.
func officialControlField(target protocol.ID) string {
	if target == protocol.OpenAIResponses {
		return "reasoning.effort"
	}
	return "reasoning_effort"
}

// officialLevelAllowed accepts a forced level the exact official wire model
// supports, so a public alias wired to a table model keeps that model's
// vocabulary (forced "medium" included) without widening the alias's own row.
// Forced "on" is the existing on-without-level intent and maps to high.
func officialLevelAllowed(route configured.Route, target protocol.ID, level string) bool {
	if thinking.Valid(route.ModelID, level) {
		return true
	}
	if _, _, official := officialTarget(route, target); !official {
		return false
	}
	levels, known := thinking.Levels(route.UpstreamModel)
	return known && slices.Contains(levels, level)
}

func officialReasoning(target protocol.ID, rule thinking.OfficialRule, known bool, reasoning *protocol.Reasoning, forced bool, identity ThinkingTarget) (*protocol.Reasoning, error) {
	field := officialControlField(target)
	switch {
	case reasoning.BudgetTokens != nil:
		return nil, thinkingRefusal(identity, field)
	case officialNone(reasoning):
		if known && !rule.None {
			return nil, thinkingRefusal(identity, field)
		}
		return &protocol.Reasoning{Disabled: true}, nil
	}
	effort := reasoning.Effort
	if effort == "" {
		effort = "high"
	}
	if known && effort == "max" {
		switch rule.Max {
		case thinking.OfficialMaxSupported:
		case thinking.OfficialMaxFollow:
			if forced {
				return nil, thinkingRefusal(identity, field)
			}
		default:
			return nil, thinkingRefusal(identity, field)
		}
	}
	return &protocol.Reasoning{Effort: effort}, nil
}

func officialForcedReasoning(route configured.Route, target protocol.ID, rule thinking.OfficialRule, known bool, identity ThinkingTarget) (*protocol.Reasoning, error) {
	level := route.Thinking
	if !officialLevelAllowed(route, target, level) {
		return nil, errf(CodeInvalidTarget, "configured thinking level is invalid")
	}
	reasoning := &protocol.Reasoning{}
	switch level {
	case "off":
		reasoning.Disabled = true
	case "on":
		reasoning.Effort = "high"
	default:
		reasoning.Effort = level
	}
	return officialReasoning(target, rule, known, reasoning, true, identity)
}

// forcedOfficialChatParameters spells a forced Chat level with the official
// wire's single control. The address rule outranks an explicit thinking_style.
func forcedOfficialChatParameters(route configured.Route, rule thinking.OfficialRule, known bool, identity ThinkingTarget) (map[string]json.RawMessage, error) {
	reasoning, err := officialForcedReasoning(route, protocol.OpenAIChat, rule, known, identity)
	if err != nil {
		return nil, err
	}
	if reasoning.Disabled {
		return map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"none"`)}, nil
	}
	return map[string]json.RawMessage{"reasoning_effort": mustJSONString(reasoning.Effort)}, nil
}

// translateFollowOfficialChat replaces every Chat thinking control in the
// effective body with the official single control. No intent leaves the body
// without one; the upstream default is not injected.
func translateFollowOfficialChat(top map[string]json.RawMessage, route configured.Route, rule thinking.OfficialRule, known bool, identity ThinkingTarget) (ThinkingSendRequirement, error) {
	source := followThinkingSource(top, route)
	intent, present, err := resolveThinkingIntent(source, identity)
	if err != nil {
		return ThinkingSendUnset, err
	}
	var reasoning *protocol.Reasoning
	if present {
		control := &protocol.Reasoning{}
		switch {
		case !intent.on:
			control.Disabled = true
		case intent.hasEffort:
			control.Effort = intent.effort
		}
		reasoning, err = officialReasoning(protocol.OpenAIChat, rule, known, control, false, identity)
		if err != nil {
			return ThinkingSendUnset, err
		}
	}
	if err := clearThinkingControls(top); err != nil {
		return ThinkingSendUnset, err
	}
	if reasoning != nil {
		if reasoning.Disabled {
			top["reasoning_effort"] = json.RawMessage(`"none"`)
		} else {
			top["reasoning_effort"] = mustJSONString(reasoning.Effort)
		}
	}
	return officialRequirement(rule, known, reasoning), nil
}

// validateOfficialChatTools enforces the two Chat tool capabilities from the
// table. Tool definitions and tool call/result history both count: the official
// wire rejects a tool message that has no definition too. The effective effort
// is the control left by the thinking policy, or the model's own default when
// none was sent. An unlisted model has no known default, so it needs explicit
// none.
func validateOfficialChatTools(top map[string]json.RawMessage, rule thinking.OfficialRule, known bool, identity ThinkingTarget) error {
	needsTools, err := protocol.ChatBodyNeedsTools(marshalRawObject(top))
	if err != nil {
		return errf(CodeInvalidBody, "tool history is invalid")
	}
	if !needsTools {
		return nil
	}
	var effort string
	if known {
		if rule.ChatTools == thinking.OfficialChatToolsUnsupported {
			return thinkingRefusal(identity, "tools")
		}
		if rule.ChatTools != thinking.OfficialChatToolsNoneOnly {
			return nil
		}
		effort = rule.DefaultEffort
	}
	if raw, exists := top["reasoning_effort"]; exists {
		if json.Unmarshal(raw, &effort) != nil {
			return errf(CodeInvalidBody, "reasoning_effort must be a string")
		}
	}
	if effort != "none" {
		return thinkingRefusal(identity, officialControlField(protocol.OpenAIChat))
	}
	return nil
}

// applyOfficialChatTarget normalizes the official Chat wire after overlays and
// the thinking policy: one output-limit spelling, no redundant single choice,
// and the table's Chat tool capability.
func applyOfficialChatTarget(top map[string]json.RawMessage, route configured.Route) error {
	rule, known, official := officialChatTarget(route)
	if !official {
		return nil
	}
	// Both limit keys are the same limit on this wire. Keep the conflict for the
	// existing limit check when both are present instead of choosing one.
	if raw, exists := top["max_tokens"]; exists {
		if _, both := top["max_completion_tokens"]; !both {
			top["max_completion_tokens"] = raw
			delete(top, "max_tokens")
		}
	}
	if raw, exists := top["n"]; exists && bytes.Equal(bytes.TrimSpace(raw), []byte("1")) {
		delete(top, "n")
	}
	return validateOfficialChatTools(top, rule, known, thinkingIdentity(route, protocol.OpenAIChat))
}

// ApplyOfficialChatStoreDefault adds the stateless Chat request member after
// the target policy and overlays only when the converted body has no store
// member. An explicit boolean store from the source is preserved: Task A maps
// store by name on both OpenAI wires. Only a Responses source reaches this
// helper, so a Chat-to-Chat request and every other target keep their bytes.
func ApplyOfficialChatStoreDefault(body json.RawMessage) (json.RawMessage, error) {
	top, err := strictBodyObject(body)
	if err != nil {
		return nil, err
	}
	if _, exists := top["store"]; !exists {
		top["store"] = json.RawMessage("false")
	}
	return marshalRawObject(top), nil
}

// ApplyOfficialResponsesToolStrict makes the Chat source's omitted tool strict
// explicit for the official Responses target. Only tools that lack the member
// are changed; an explicit true or false is preserved.
func ApplyOfficialResponsesToolStrict(body json.RawMessage) (json.RawMessage, error) {
	top, err := strictBodyObject(body)
	if err != nil {
		return nil, err
	}
	rawTools, exists := top["tools"]
	if !exists || isNull(rawTools) {
		return marshalRawObject(top), nil
	}
	var tools []json.RawMessage
	if json.Unmarshal(rawTools, &tools) != nil {
		return nil, errf(CodeInvalidBody, "tools must be an array")
	}
	changed := false
	for i, rawTool := range tools {
		tool, err := strictBodyObject(rawTool)
		if err != nil {
			return nil, err
		}
		if _, exists := tool["strict"]; exists {
			continue
		}
		tool["strict"] = json.RawMessage("false")
		tools[i], changed = marshalRawObject(tool), true
	}
	if !changed {
		return marshalRawObject(top), nil
	}
	var out bytes.Buffer
	out.WriteByte('[')
	for i, tool := range tools {
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(tool)
	}
	out.WriteByte(']')
	top["tools"] = out.Bytes()
	return marshalRawObject(top), nil
}

// followedOfficialThinkingIntent reads the source intent with the official
// target's effort vocabulary. Only "max" is widened: it is a valid official
// level but not a generic conversion effort.
func followedOfficialThinkingIntent(route configured.Route, source protocol.ID, top map[string]json.RawMessage, identity ThinkingTarget) (*nativeIntent, error) {
	sourceBody := top
	if source == protocol.OpenAIChat {
		if overlay, ok := overlayThinkingSource(route); ok {
			sourceBody = overlay
		}
	} else if overlay := nativeThinkingOverlay(route, source); overlay != nil {
		sourceBody = overlay
	}
	return readSourceThinking(source, sourceBody, identity, true)
}

// resolveOfficialTarget owns both official protocols' effective thinking. A
// Chat target receives the single Chat control; a Responses target receives the
// single Responses control. Only Chat with the private carry path can use
// thinking across this protocol boundary.
func resolveOfficialTarget(route configured.Route, source protocol.ID, target protocol.ID, top map[string]json.RawMessage, identity ThinkingTarget, forced, allowChatCarry bool) (json.RawMessage, *protocol.Reasoning, bool, error) {
	rule, known, _ := officialTarget(route, target)
	var reasoning *protocol.Reasoning
	var err error
	if forced {
		if target == protocol.OpenAIChat && route.ThinkingStyle != "" && !thinking.ValidStyle(route.ThinkingStyle) {
			return nil, nil, false, errf(CodeInvalidTarget, "configured thinking level is invalid")
		}
		reasoning, err = officialForcedReasoning(route, target, rule, known, identity)
	} else {
		var intent *nativeIntent
		intent, err = followedOfficialThinkingIntent(route, source, top, identity)
		if err == nil && intent != nil && intent.reasoning != nil {
			reasoning, err = officialReasoning(target, rule, known, intent.reasoning, false, identity)
		}
	}
	if err != nil {
		return nil, nil, false, err
	}
	if target == protocol.OpenAIResponses && source != protocol.OpenAIResponses && !(source == protocol.OpenAIChat && allowChatCarry) && !officialNone(reasoning) {
		return nil, nil, false, thinkingRefusal(identity, officialControlField(target))
	}
	if err := stripThinkingControls(source, top); err != nil {
		return nil, nil, false, err
	}
	return marshalRawObject(top), reasoning, false, nil
}
