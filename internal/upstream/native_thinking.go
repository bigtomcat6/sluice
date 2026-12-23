package upstream

import (
	"encoding/json"
	"strings"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
	"sluice/internal/protocol"
)

// nativeIntent is the exact thinking intent resolved before a source body is
// decoded. field names the source control that carried it so a target refusal
// never has to include a request value.
type nativeIntent struct {
	reasoning *protocol.Reasoning
	field     string
}

// sourceEfforts mirrors the existing strict source decoders' effort
// vocabulary. A value outside it was invalid before the intent moved into this
// resolver and must stay invalid rather than being passed through.
var sourceEfforts = map[string]bool{
	"none":    true,
	"minimal": true,
	"low":     true,
	"medium":  true,
	"high":    true,
	"xhigh":   true,
}

// messagesEfforts is the verified output_config.effort vocabulary. Messages has
// no "none" spelling: its explicit off is thinking.type=disabled.
var messagesEfforts = map[string]bool{
	"low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

// messagesMinThinkingBudget is the smallest budget Anthropic accepts. The
// encoder enforces it too; this copy lets a followed refusal stay typed before
// conversion.
const messagesMinThinkingBudget = 1024

// nativeRuleFor resolves the exact native target row. It never falls back to a
// protocol-wide vocabulary: a target whose canonical base and configured wire
// model do not both match has no verified spelling.
func nativeRuleFor(route configured.Route, target protocol.ID) (thinking.NativeRule, bool) {
	base, err := configured.CanonicalBaseURL(route.BaseURL)
	if err != nil {
		base, err = configured.CanonicalModelBaseURL(route.BaseURL)
	}
	if err != nil {
		return thinking.NativeRule{}, false
	}
	return thinking.NativeTargetRule(thinking.Target{Protocol: string(target), BaseURL: base, Model: route.UpstreamModel})
}

// relayResponsesRule is the contract of a Responses target that is neither the
// official address nor an exact native row. The wire spells an effort the same
// way everywhere, so an explicit level or an explicit off is sent as
// reasoning.effort and the upstream decides whether its model accepts it. A
// token budget or an on without a level has no Responses spelling.
var relayResponsesRule = thinking.NativeRule{
	Off:     true,
	Efforts: []string{"minimal", "low", "medium", "high", "xhigh", "max"},
}

func normalizeSourceEffort(value string) (string, bool) {
	return normalizeSourceEffortWithin(value, false)
}

// normalizeSourceEffortWithin admits the official target's "max" level without
// widening the generic conversion vocabulary every other target keeps.
func normalizeSourceEffortWithin(value string, allowMax bool) (string, bool) {
	value = strings.ToLower(value)
	if allowMax && value == "max" {
		return value, true
	}
	return value, value != "" && sourceEfforts[value]
}

func effortIntent(effort string) *protocol.Reasoning {
	if effort == "none" {
		return &protocol.Reasoning{Disabled: true}
	}
	return &protocol.Reasoning{Effort: effort}
}

func targetControlField(target protocol.ID) string {
	switch target {
	case protocol.OpenAIResponses:
		return "reasoning.effort"
	case protocol.AnthropicMessages:
		return "output_config.effort"
	case protocol.Gemini:
		return "thinkingConfig"
	case protocol.Ollama:
		return "think"
	default:
		return "reasoning_effort"
	}
}

func selectedTargetProtocol(route configured.Route) (protocol.ID, bool) {
	if route.API == "" {
		return protocol.OpenAIChat, true
	}
	return configured.ProtocolForAPI(route.API)
}

// thinkingIdentity builds the safe target identity used by a refusal. A base
// URL that is not canonical is still safe to show; it never contains a key.
func thinkingIdentity(route configured.Route, target protocol.ID) ThinkingTarget {
	identity := ThinkingTarget{Protocol: string(target), UpstreamModel: route.UpstreamModel}
	base, err := configured.CanonicalBaseURL(route.BaseURL)
	if err != nil {
		base, err = configured.CanonicalModelBaseURL(route.BaseURL)
	}
	if err == nil {
		identity.BaseURL = base
	}
	return identity
}

// StripSourceThinking removes the governed thinking controls from an assembled
// source body without interpreting them. It exists for preflight decodes that
// do not build a target body (tool/media checks and the frozen output budget).
// Unrelated members of the same object remain for the source codec's ordinary
// strict validation.
func StripSourceThinking(source protocol.ID, body json.RawMessage) (json.RawMessage, error) {
	top, err := strictBodyObject(body)
	if err != nil {
		return nil, err
	}
	if err := stripThinkingControls(source, top); err != nil {
		return nil, err
	}
	return marshalRawObject(top), nil
}

// ResolveThinking removes the source's governed thinking controls and returns
// the effective target-independent intent. A forced route level wins over every
// client and overlay control. During follow, only the effective source intent
// is used, and only an intent the exact target cannot express is a typed
// refusal. The returned body must be decoded before the target codecs run.
//
// preserve is true only for an unknown native target receiving the same
// protocol: its strict source controls belong to that target and must survive
// untouched. In that case the caller must not overwrite the decoded intent.
func ResolveThinking(route configured.Route, source protocol.ID, body json.RawMessage, allowChatCarry ...bool) (json.RawMessage, *protocol.Reasoning, bool, error) {
	top, err := strictBodyObject(body)
	if err != nil {
		return nil, nil, false, err
	}
	target, ok := selectedTargetProtocol(route)
	if !ok {
		return nil, nil, false, errf(CodeInvalidTarget, "configured route is invalid")
	}
	identity := thinkingIdentity(route, target)
	forced := route.Thinking != "" && route.Thinking != thinking.Follow

	if target == protocol.OpenAIChat {
		if _, _, official := officialTarget(route, target); official {
			return resolveOfficialTarget(route, source, target, top, identity, forced, false)
		}
		var intent *nativeIntent
		if forced {
			intent, err = forcedChatIntent(route, target, identity)
		} else {
			intent, err = followedThinkingIntent(route, source, top, identity, false)
			if err == nil {
				err = validateChatFollowedIntent(route, intent, identity)
			}
		}
		if err != nil {
			return nil, nil, false, err
		}
		if err := stripThinkingControls(source, top); err != nil {
			return nil, nil, false, err
		}
		return marshalRawObject(top), intentReasoning(intent), false, nil
	}
	// The official address policy outranks every native row, including the
	// legacy exact gpt-5.2 row: a non-Responses source may only reach the
	// official Responses target with an explicit off.
	if _, _, official := officialTarget(route, target); official {
		return resolveOfficialTarget(route, source, target, top, identity, forced, len(allowChatCarry) != 0 && allowChatCarry[0])
	}
	rule, known := nativeRuleFor(route, target)
	relay := !known && target == protocol.OpenAIResponses && (forced || source == protocol.OpenAIChat)
	if relay {
		rule, known = relayResponsesRule, true
	}
	if forced {
		if !known {
			return nil, nil, false, thinkingRefusal(identity, targetControlField(target))
		}
		intent, err := forcedNativeIntent(route, target, rule, identity)
		if err != nil {
			return nil, nil, false, err
		}
		if err := stripThinkingControls(source, top); err != nil {
			return nil, nil, false, err
		}
		return marshalRawObject(top), intent.reasoning, false, nil
	}
	if !known && source == target {
		// The target speaks the source's own vocabulary. Preserve the body
		// byte-for-byte after overlays; a malformed control is left for the
		// strict target validation instead of being reclassified here. A
		// readable intent still travels so the relay does not re-infer it.
		intent, intentErr := followedThinkingIntent(route, source, top, identity, false)
		if intentErr != nil {
			return body, nil, true, nil
		}
		return body, intentReasoning(intent), true, nil
	}
	intent, err := followedThinkingIntent(route, source, top, identity, relay)
	if err != nil {
		return nil, nil, false, err
	}
	if !known {
		if intent != nil && intent.reasoning != nil {
			return nil, nil, false, thinkingRefusal(identity, intentField(intent, target))
		}
	} else if err := validateNativeRuleIntent(rule, target, intent, identity); err != nil {
		return nil, nil, false, err
	}
	if err := stripThinkingControls(source, top); err != nil {
		return nil, nil, false, err
	}
	return marshalRawObject(top), intentReasoning(intent), false, nil
}

func intentReasoning(intent *nativeIntent) *protocol.Reasoning {
	if intent == nil {
		return nil
	}
	return intent.reasoning
}

func intentField(intent *nativeIntent, target protocol.ID) string {
	if intent != nil && intent.field != "" {
		return intent.field
	}
	return targetControlField(target)
}

func forcedChatIntent(route configured.Route, target protocol.ID, identity ThinkingTarget) (*nativeIntent, error) {
	level := route.Thinking
	if !thinking.Valid(route.ModelID, level) {
		return nil, errf(CodeInvalidTarget, "configured thinking level is invalid")
	}
	// The Chat policy owns the exact spelling and already reports a typed
	// refusal for an exact row or style it cannot express.
	if _, err := forcedThinkingParameters(route); err != nil {
		return nil, err
	}
	return levelIntent(level, targetControlField(target)), nil
}

func forcedNativeIntent(route configured.Route, target protocol.ID, rule thinking.NativeRule, identity ThinkingTarget) (*nativeIntent, error) {
	level := route.Thinking
	if !thinking.Valid(route.ModelID, level) {
		return nil, errf(CodeInvalidTarget, "configured thinking level is invalid")
	}
	field := targetControlField(target)
	switch level {
	case "off":
		if !rule.Off {
			return nil, thinkingRefusal(identity, field)
		}
		return levelIntent(level, field), nil
	case "on":
		if !rule.On {
			return nil, thinkingRefusal(identity, field)
		}
		return levelIntent(level, field), nil
	default:
		if !rule.SupportsEffort(level) {
			return nil, thinkingRefusal(identity, field)
		}
		return levelIntent(level, field), nil
	}
}

func levelIntent(level, field string) *nativeIntent {
	switch level {
	case "off":
		return &nativeIntent{reasoning: &protocol.Reasoning{Disabled: true}, field: field}
	case "on":
		return &nativeIntent{reasoning: &protocol.Reasoning{}, field: field}
	default:
		return &nativeIntent{reasoning: &protocol.Reasoning{Effort: level}, field: field}
	}
}

func validateNativeRuleIntent(rule thinking.NativeRule, target protocol.ID, intent *nativeIntent, identity ThinkingTarget) error {
	if intent == nil || intent.reasoning == nil {
		return nil
	}
	field := intentField(intent, target)
	reasoning := intent.reasoning
	switch {
	case reasoning.Disabled || reasoning.Effort == "none":
		if !rule.Off {
			return thinkingRefusal(identity, field)
		}
	case reasoning.BudgetTokens != nil:
		if !rule.Budget || *reasoning.BudgetTokens < 1 {
			return thinkingRefusal(identity, field)
		}
		if target == protocol.AnthropicMessages && *reasoning.BudgetTokens < messagesMinThinkingBudget {
			return thinkingRefusal(identity, field)
		}
		if rule.MaxBudget > 0 && *reasoning.BudgetTokens > rule.MaxBudget {
			return thinkingRefusal(identity, field)
		}
	case reasoning.Effort != "":
		if !rule.SupportsEffort(reasoning.Effort) {
			return thinkingRefusal(identity, field)
		}
	default:
		// On without a level.
		if !rule.On {
			return thinkingRefusal(identity, field)
		}
	}
	return nil
}

// followedThinkingIntent reads the effective client or overlay intent. allowMax
// admits "max" for OpenAI targets that spell it; every other conversion keeps
// the generic vocabulary.
func followedThinkingIntent(route configured.Route, source protocol.ID, top map[string]json.RawMessage, identity ThinkingTarget, allowMax bool) (*nativeIntent, error) {
	sourceBody := top
	if source == protocol.OpenAIChat {
		if overlay, ok := overlayThinkingSource(route); ok {
			sourceBody = overlay
		}
	} else if overlay := nativeThinkingOverlay(route, source); overlay != nil {
		sourceBody = overlay
	}
	return readSourceThinking(source, sourceBody, identity, allowMax)
}

// nativeThinkingOverlay mirrors the Chat overlay rule for a native source: the
// highest configured scope that owns one of that protocol's thinking controls
// supplies the effective intent, and lower scopes' controls do not mix in.
// Gemini is the exception: its control is nested in generationConfig, which is
// itself one top-level overlay value. A higher scope that replaces that value
// removes any lower thinkingConfig with it, so the already-merged body is the
// effective source and no separate scope lookup is needed.
func nativeThinkingOverlay(route configured.Route, source protocol.ID) map[string]json.RawMessage {
	if source == protocol.Gemini {
		return nil
	}
	for _, scope := range []map[string]json.RawMessage{route.EndpointBody, route.ModelBody, route.ProviderBody} {
		switch source {
		case protocol.OpenAIResponses:
			if _, ok := scope["reasoning"]; ok {
				return scope
			}
		case protocol.AnthropicMessages:
			if _, ok := scope["thinking"]; ok {
				return scope
			}
			if _, ok := scope["output_config"]; ok {
				return scope
			}
		case protocol.Ollama:
			if _, ok := scope["think"]; ok {
				return scope
			}
		}
	}
	return nil
}

func readSourceThinking(source protocol.ID, top map[string]json.RawMessage, identity ThinkingTarget, allowMax bool) (*nativeIntent, error) {
	switch source {
	case protocol.OpenAIChat:
		return readChatNativeIntent(top, identity, allowMax)
	case protocol.OpenAIResponses:
		return readResponsesNativeIntent(top, identity, allowMax)
	case protocol.AnthropicMessages:
		return readMessagesNativeIntent(top, identity)
	case protocol.Gemini:
		return readGeminiNativeIntent(top, identity, allowMax)
	case protocol.Ollama:
		return readOllamaNativeIntent(top, identity, allowMax)
	}
	return nil, nil
}

// readChatNativeIntent applies the Chat precedence tiers but preserves an exact
// positive budget, which a native target may be able to carry even though the
// Chat translators cannot.
func readChatNativeIntent(top map[string]json.RawMessage, identity ThinkingTarget, allowMax bool) (*nativeIntent, error) {
	first, second, third := readThinkingControls(top)
	var effective thinkingControl
	var lower []thinkingControl
	field := ""
	switch {
	case first != nil:
		if !first.known {
			return nil, thinkingRefusal(identity, first.field)
		}
		effective = *first
		field = first.field
		if second != nil && second.known {
			lower = append(lower, *second)
		}
		lower = append(lower, third...)
	case second != nil:
		if !second.known {
			return nil, thinkingRefusal(identity, second.field)
		}
		effective = *second
		field = second.field
		lower = third
	case len(third) > 0:
		for _, control := range third {
			if !control.known {
				return nil, thinkingRefusal(identity, control.field)
			}
		}
		effective = third[0]
		field = effective.field
		for _, control := range third[1:] {
			if control.field != effective.field && control.on != effective.on {
				return nil, thinkingRefusal(identity, control.field)
			}
		}
		lower = third[1:]
	default:
		return nil, nil
	}
	if !effective.on {
		return &nativeIntent{reasoning: &protocol.Reasoning{Disabled: true}, field: field}, nil
	}
	var budget *int64
	var effort string
	for _, control := range append([]thinkingControl{effective}, lower...) {
		if !control.known {
			continue
		}
		if control.hasBudget && control.hasEffort {
			return nil, thinkingRefusal(identity, control.budgetField)
		}
		if control.hasBudget {
			if budget != nil && *budget != control.budget {
				return nil, thinkingRefusal(identity, control.budgetField)
			}
			value := control.budget
			budget, field = &value, control.budgetField
			continue
		}
		if control.hasEffort {
			if effort != "" && effort != control.effort {
				return nil, thinkingRefusal(identity, control.field)
			}
			effort, field = control.effort, control.field
		}
	}
	if budget != nil && effort != "" {
		return nil, thinkingRefusal(identity, field)
	}
	if budget != nil {
		return &nativeIntent{reasoning: &protocol.Reasoning{BudgetTokens: budget}, field: field}, nil
	}
	if effort != "" {
		effort, ok := normalizeSourceEffortWithin(effort, allowMax)
		if !ok {
			return nil, thinkingRefusal(identity, field)
		}
		return &nativeIntent{reasoning: &protocol.Reasoning{Effort: effort}, field: field}, nil
	}
	return &nativeIntent{reasoning: &protocol.Reasoning{}, field: field}, nil
}

func readResponsesNativeIntent(top map[string]json.RawMessage, identity ThinkingTarget, allowMax bool) (*nativeIntent, error) {
	if raw, exists := top["reasoning"]; exists {
		object, ok := controlObject(raw)
		if !ok {
			return nil, thinkingRefusal(identity, "reasoning")
		}
		if rawEffort, exists := object["effort"]; exists {
			var effort string
			if json.Unmarshal(rawEffort, &effort) != nil {
				return nil, thinkingRefusal(identity, "reasoning.effort")
			}
			if effort != "" {
				effort, ok = normalizeSourceEffortWithin(effort, allowMax)
				if !ok {
					return nil, thinkingRefusal(identity, "reasoning.effort")
				}
				return &nativeIntent{reasoning: effortIntent(effort), field: "reasoning.effort"}, nil
			}
		}
	}
	// opencode v2 merges model variants into the body verbatim, so the Chat
	// spelling can arrive top-level on a Responses entry. It is the same
	// intent as reasoning.effort; the native member wins when both are present.
	raw, exists := top["reasoning_effort"]
	if !exists {
		return nil, nil
	}
	var effort string
	if json.Unmarshal(raw, &effort) != nil {
		return nil, thinkingRefusal(identity, "reasoning_effort")
	}
	if effort == "" {
		return nil, nil
	}
	normalized, ok := normalizeSourceEffortWithin(effort, allowMax)
	if !ok {
		return nil, thinkingRefusal(identity, "reasoning_effort")
	}
	return &nativeIntent{reasoning: effortIntent(normalized), field: "reasoning_effort"}, nil
}

func readMessagesNativeIntent(top map[string]json.RawMessage, identity ThinkingTarget) (*nativeIntent, error) {
	var switchControl *thinkingControl
	if raw, exists := top["thinking"]; exists {
		control, err := readMessagesSwitch(raw, identity)
		if err != nil {
			return nil, err
		}
		switchControl = control
	}
	effort, hasEffort, err := readOutputConfigEffort(top["output_config"], identity)
	if err != nil {
		return nil, err
	}
	if switchControl != nil {
		if !switchControl.on {
			return &nativeIntent{reasoning: &protocol.Reasoning{Disabled: true}, field: "thinking"}, nil
		}
		if switchControl.hasBudget {
			if hasEffort {
				return nil, thinkingRefusal(identity, switchControl.budgetField)
			}
			return &nativeIntent{reasoning: &protocol.Reasoning{BudgetTokens: &switchControl.budget}, field: switchControl.budgetField}, nil
		}
		if hasEffort {
			return &nativeIntent{reasoning: effortIntent(effort), field: "output_config.effort"}, nil
		}
		return &nativeIntent{reasoning: &protocol.Reasoning{}, field: "thinking"}, nil
	}
	if hasEffort {
		return &nativeIntent{reasoning: effortIntent(effort), field: "output_config.effort"}, nil
	}
	return nil, nil
}

func readMessagesSwitch(raw json.RawMessage, identity ThinkingTarget) (*thinkingControl, error) {
	object, ok := controlObject(raw)
	if !ok {
		return nil, thinkingRefusal(identity, "thinking")
	}
	rawType, exists := object["type"]
	if !exists {
		return nil, thinkingRefusal(identity, "thinking")
	}
	var kind string
	if json.Unmarshal(rawType, &kind) != nil {
		return nil, thinkingRefusal(identity, "thinking")
	}
	control := &thinkingControl{field: "thinking", on: true, known: true}
	switch kind {
	case "enabled":
	case "adaptive":
	case "disabled":
		control.on = false
	default:
		return nil, thinkingRefusal(identity, "thinking")
	}
	if rawBudget, exists := object["budget_tokens"]; exists {
		budget, ok := controlBudget(rawBudget)
		if !ok || kind == "adaptive" || !control.on {
			return nil, thinkingRefusal(identity, "thinking.budget_tokens")
		}
		if budget > 0 {
			control.hasBudget, control.budget = true, budget
			control.budgetField = "thinking.budget_tokens"
		} else if control.on {
			return nil, thinkingRefusal(identity, "thinking.budget_tokens")
		}
	} else if kind == "enabled" {
		// The strict source decoder requires a positive budget for enabled.
		// Treating the missing budget as an on-without-level intent would
		// repair a malformed client control instead of preserving its refusal.
		return nil, thinkingRefusal(identity, "thinking.budget_tokens")
	}
	return control, nil
}

func readOutputConfigEffort(raw json.RawMessage, identity ThinkingTarget) (string, bool, error) {
	if len(raw) == 0 {
		return "", false, nil
	}
	object, ok := controlObject(raw)
	if !ok {
		return "", false, thinkingRefusal(identity, "output_config")
	}
	rawEffort, exists := object["effort"]
	if !exists {
		return "", false, nil
	}
	var effort string
	if json.Unmarshal(rawEffort, &effort) != nil {
		return "", false, thinkingRefusal(identity, "output_config.effort")
	}
	effort = strings.ToLower(effort)
	if !messagesEfforts[effort] {
		return "", false, thinkingRefusal(identity, "output_config.effort")
	}
	return effort, true, nil
}

func readGeminiNativeIntent(top map[string]json.RawMessage, identity ThinkingTarget, allowMax bool) (*nativeIntent, error) {
	generation, ok := controlObject(top["generationConfig"])
	if !ok {
		return nil, nil
	}
	raw, exists := generation["thinkingConfig"]
	if !exists {
		return nil, nil
	}
	config, ok := controlObject(raw)
	if !ok {
		return nil, thinkingRefusal(identity, "thinkingConfig")
	}
	rawLevel, hasLevel := config["thinkingLevel"]
	rawBudget, hasBudget := config["thinkingBudget"]
	if hasLevel {
		var level string
		if json.Unmarshal(rawLevel, &level) != nil {
			return nil, thinkingRefusal(identity, "thinkingLevel")
		}
		// An empty level is how the strict decoder spells "present but no
		// level"; the budget member below still owns the intent then.
		if level != "" {
			if hasBudget {
				return nil, thinkingRefusal(identity, "thinkingConfig")
			}
			level, ok = normalizeSourceEffortWithin(level, allowMax)
			if !ok {
				return nil, thinkingRefusal(identity, "thinkingLevel")
			}
			return &nativeIntent{reasoning: effortIntent(level), field: "thinkingLevel"}, nil
		}
	}
	if hasBudget {
		var budget int64
		if json.Unmarshal(rawBudget, &budget) != nil {
			return nil, thinkingRefusal(identity, "thinkingBudget")
		}
		switch {
		case budget == -1:
			return &nativeIntent{reasoning: &protocol.Reasoning{}, field: "thinkingBudget"}, nil
		case budget == 0:
			return &nativeIntent{reasoning: &protocol.Reasoning{Disabled: true}, field: "thinkingBudget"}, nil
		case budget > 0:
			return &nativeIntent{reasoning: &protocol.Reasoning{BudgetTokens: &budget}, field: "thinkingBudget"}, nil
		default:
			return nil, thinkingRefusal(identity, "thinkingBudget")
		}
	}
	// thinkingConfig exists but names neither depth control: the strict source
	// decoder treats that as an on-without-level intent.
	return &nativeIntent{reasoning: &protocol.Reasoning{}, field: "thinkingConfig"}, nil
}

func readOllamaNativeIntent(top map[string]json.RawMessage, identity ThinkingTarget, allowMax bool) (*nativeIntent, error) {
	raw, exists := top["think"]
	if !exists {
		return nil, nil
	}
	if on, ok := controlBool(raw); ok {
		if on {
			return &nativeIntent{reasoning: &protocol.Reasoning{}, field: "think"}, nil
		}
		return &nativeIntent{reasoning: &protocol.Reasoning{Disabled: true}, field: "think"}, nil
	}
	var level string
	if json.Unmarshal(raw, &level) != nil {
		return nil, thinkingRefusal(identity, "think")
	}
	level, ok := normalizeSourceEffortWithin(level, allowMax)
	if !ok {
		return nil, thinkingRefusal(identity, "think")
	}
	return &nativeIntent{reasoning: effortIntent(level), field: "think"}, nil
}

func validateChatFollowedIntent(route configured.Route, intent *nativeIntent, identity ThinkingTarget) error {
	if intent == nil || intent.reasoning == nil {
		return nil
	}
	reasoning := intent.reasoning
	if reasoning.Disabled || reasoning.Effort == "none" {
		return nil
	}
	field := intentField(intent, protocol.OpenAIChat)
	if reasoning.BudgetTokens != nil {
		return thinkingRefusal(identity, field)
	}
	target, _, targeted := routeThinkingTarget(route)
	if !targeted {
		return nil
	}
	if rule, ok := thinking.TargetRule(target); ok {
		if reasoning.Effort != "" && !rule.SupportsEffort(reasoning.Effort) {
			return thinkingRefusal(identity, rule.ControlField)
		}
		if reasoning.Effort == "" {
			if _, hasOn := rule.Parameters("on"); !hasOn {
				return thinkingRefusal(identity, rule.ControlField)
			}
		}
		return nil
	}
	if thinking.AddressRule(target.Protocol, target.BaseURL) {
		// The address has verified field behavior but this wire model has no
		// verified thinking mapping. Required intent is refused instead of
		// sending the source protocol's switch to Chat.
		return thinkingRefusal(identity, targetControlField(protocol.OpenAIChat))
	}
	return nil
}

// stripThinkingControls removes only the named control members. A sibling
// member of the same object stays behind and still fails the source codec's
// ordinary strict validation.
func stripThinkingControls(source protocol.ID, top map[string]json.RawMessage) error {
	switch source {
	case protocol.OpenAIChat:
		return stripChatThinkingMembers(top)
	case protocol.OpenAIResponses:
		stripObjectMembers(top, "reasoning", "effort")
		delete(top, "reasoning_effort")
	case protocol.AnthropicMessages:
		// A display-only thinking hint must stay visible to the source codec so
		// it can validate the spelling and report the hint loss. The governed
		// switch and budget are still removed so the resolved intent alone
		// decides the target outcome; re-adding the verified adaptive envelope
		// keeps the remaining display a valid source shape.
		preserveDisplay := false
		if thinking, ok := controlObject(top["thinking"]); ok {
			_, preserveDisplay = thinking["display"]
		}
		stripObjectMembers(top, "thinking", "type", "budget_tokens")
		stripObjectMembers(top, "output_config", "effort")
		if preserveDisplay {
			thinking, ok := controlObject(top["thinking"])
			if !ok {
				thinking = map[string]json.RawMessage{}
			}
			thinking["type"] = json.RawMessage(`"adaptive"`)
			top["thinking"] = marshalRawObject(thinking)
		}
	case protocol.Gemini:
		generation, ok := controlObject(top["generationConfig"])
		if !ok {
			return nil
		}
		config, ok := controlObject(generation["thinkingConfig"])
		if !ok {
			if _, exists := generation["thinkingConfig"]; exists {
				delete(generation, "thinkingConfig")
				top["generationConfig"] = marshalRawObject(generation)
			}
			return nil
		}
		delete(config, "thinkingLevel")
		delete(config, "thinkingBudget")
		if len(config) == 0 {
			delete(generation, "thinkingConfig")
		} else {
			generation["thinkingConfig"] = marshalRawObject(config)
		}
		top["generationConfig"] = marshalRawObject(generation)
	case protocol.Ollama:
		delete(top, "think")
	}
	return nil
}

// stripChatThinkingMembers removes only the verified members of each Chat
// control object. A malformed value or an unrelated member is left in place for
// the strict source codec, so a forced level cannot hide a sibling field.
func stripChatThinkingMembers(top map[string]json.RawMessage) error {
	if err := removeTemplateThinking(top); err != nil {
		return err
	}
	stripObjectMembers(top, "thinking", "type", "budget_tokens")
	stripObjectMembers(top, "reasoning", "enabled", "effort", "max_tokens")
	delete(top, "enable_thinking")
	delete(top, "reasoning_effort")
	return nil
}

// stripObjectMembers removes only the named members. A value that is not an
// object is not a recognized control shape: it stays so the strict source
// decoder can reject it instead of silently dropping it.
func stripObjectMembers(top map[string]json.RawMessage, key string, members ...string) {
	raw, exists := top[key]
	if !exists {
		return
	}
	object, ok := controlObject(raw)
	if !ok {
		return
	}
	for _, member := range members {
		delete(object, member)
	}
	if len(object) == 0 {
		delete(top, key)
		return
	}
	top[key] = marshalRawObject(object)
}
