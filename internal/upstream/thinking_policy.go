package upstream

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
	"sluice/internal/protocol"
)

// CodeThinkingUnsupported identifies a local refusal to send a request whose
// effective thinking intent the selected Chat target cannot express. Only this
// error may let routing try another frozen candidate; other local errors keep
// their existing behavior.
const CodeThinkingUnsupported = "thinking_unsupported"

// ThinkingSendRequirement is the frozen answer to whether one selected send
// asks its target to think. It is derived while the effective intent is
// resolved and must travel with that body; relay code must never re-infer it
// from the wire body. The zero value means no determination was made, which is
// distinct from a determined "not required".
type ThinkingSendRequirement uint8

const (
	ThinkingSendUnset ThinkingSendRequirement = iota
	ThinkingSendRequired
	ThinkingSendNotRequired
)

// ThinkingRequirementForIntent maps an explicitly resolved intent. A nil intent
// is not a determination: the target may default thinking on, so the result is
// ThinkingSendUnset rather than an implied "not required".
func ThinkingRequirementForIntent(intent *protocol.Reasoning) ThinkingSendRequirement {
	switch {
	case intent == nil:
		return ThinkingSendUnset
	case intent.Disabled || intent.Effort == "none":
		return ThinkingSendNotRequired
	default:
		return ThinkingSendRequired
	}
}

// ThinkingTarget is the safe identity carried by a thinking refusal: the
// protocol, canonical endpoint and exact configured upstream model. It never
// contains a provider ID, public alias, credential, request value or body.
type ThinkingTarget struct {
	Protocol      string
	BaseURL       string
	UpstreamModel string
}

func (t ThinkingTarget) String() string {
	parts := make([]string, 0, 3)
	if t.Protocol != "" {
		parts = append(parts, t.Protocol)
	}
	if t.BaseURL != "" {
		parts = append(parts, t.BaseURL)
	}
	if t.UpstreamModel != "" {
		parts = append(parts, "model "+t.UpstreamModel)
	}
	return strings.Join(parts, " ")
}

// RefusalKind distinguishes the reasons a typed pre-send refusal exists. Both
// kinds use the established skip path; only the client message differs.
type RefusalKind uint8

const (
	RefusalThinking RefusalKind = iota
	// RefusalTargetField reports a memory-only learned rejection of one exact
	// non-removable wire field by this target.
	RefusalTargetField
)

// ThinkingUnsupportedError reports that an exact target has no known lossless
// way to express the thinking intent. Field names the control only; the value
// and the rest of the request are never included.
type ThinkingUnsupportedError struct {
	Field  string
	Target ThinkingTarget
	Kind   RefusalKind
	// BlockedUntil is set when a learned unobserved-thinking refusal expires.
	// It is zero for every structural refusal that has no timed block.
	BlockedUntil time.Time
}

func (e *ThinkingUnsupportedError) Error() string {
	message := CodeThinkingUnsupported + ": " + e.Target.String()
	if e.Kind == RefusalTargetField {
		message += " rejects " + e.Field
	} else {
		message += " cannot express " + e.Field
	}
	if hint := e.RecoveryHint(); hint != "" {
		message += "; " + hint
	}
	return message
}

// RecoveryHint explains a timed learned block without echoing request content.
// Restarting Core clears the memory-only evidence immediately; otherwise the
// block ends without an operator action.
func (e *ThinkingUnsupportedError) RecoveryHint() string {
	if e == nil || e.BlockedUntil.IsZero() {
		return ""
	}
	return "thinking is blocked until " + e.BlockedUntil.UTC().Format(time.RFC3339) +
		"; retry then, or restart Sluice Core to clear it now"
}

func thinkingRefusal(target ThinkingTarget, field string) error {
	return &ThinkingUnsupportedError{Field: field, Target: target}
}

// UnobservedThinkingTarget describes a learned refusal without any wire evidence.
func UnobservedThinkingTarget(route configured.Route) *ThinkingUnsupportedError {
	id, _ := selectedTargetProtocol(route)
	return &ThinkingUnsupportedError{Field: "thinking", Target: thinkingIdentity(route, id)}
}

// ValidateThinkingTarget reports whether the route's saved non-follow thinking
// level can be expressed by its exact Chat target without a request body. A
// follow route always passes here because client intent is checked during
// assembly. Non-Chat targets belong to the separate native-target work.
func ValidateThinkingTarget(route configured.Route) error {
	if route.Thinking == "" || route.Thinking == thinking.Follow {
		return nil
	}
	_, err := forcedThinkingParameters(route)
	return err
}

// routeThinkingTarget resolves the table key only for an openai-compatible
// route. An empty API is the legacy Chat test/assembly spelling and never
// selects an address rule.
func routeThinkingTarget(route configured.Route) (thinking.Target, ThinkingTarget, bool) {
	id, ok := configured.ProtocolForAPI(route.API)
	identity := ThinkingTarget{UpstreamModel: route.UpstreamModel}
	if ok {
		identity.Protocol = string(id)
	}
	if !ok || id != protocol.OpenAIChat {
		return thinking.Target{}, identity, false
	}
	base, err := configured.CanonicalBaseURL(route.BaseURL)
	if err != nil {
		base, err = configured.CanonicalModelBaseURL(route.BaseURL)
	}
	if err != nil {
		return thinking.Target{}, identity, false
	}
	identity.BaseURL = base
	return thinking.Target{Protocol: thinking.ProtocolOpenAIChat, BaseURL: base, Model: route.UpstreamModel}, identity, true
}

// forcedThinkingParameters is shared by assembly and the routing pre-check.
// An explicit thinking_style keeps its existing meaning and overrides a table
// model row's serialization. An exact model row still owns which levels exist,
// its default-on intent and its control field; a style that cannot spell that
// contract is a typed target refusal rather than a silent shape change.
func forcedThinkingParameters(route configured.Route) (map[string]json.RawMessage, error) {
	target, identity, targeted := routeThinkingTarget(route)
	if route.ThinkingStyle != "" && !thinking.ValidStyle(route.ThinkingStyle) {
		return nil, errf(CodeInvalidTarget, "configured thinking level is invalid")
	}
	if rule, known, official := officialChatTarget(route); official {
		return forcedOfficialChatParameters(route, rule, known, thinkingIdentity(route, protocol.OpenAIChat))
	}
	if targeted {
		if rule, ok := thinking.TargetRule(target); ok {
			return targetStyleParameters(route, rule, route.Thinking, identity)
		}
		if thinking.AddressRule(target.Protocol, target.BaseURL) {
			return nil, thinkingRefusal(identity, "thinking")
		}
	}
	if route.ThinkingStyle != "" {
		parameters, ok := thinking.ParametersForStyle(route.ThinkingStyle, route.ModelID, route.Thinking, route.TemplateID == openRouterTemplateID)
		if !ok {
			// An explicit style is a route-level choice: every candidate would
			// reject the same combination, so this stays a configuration error
			// instead of a target refusal that routing could skip past.
			return nil, errf(CodeInvalidTarget, "configured thinking level is invalid")
		}
		return parameters, nil
	}
	parameters, ok := thinking.ParametersForStyle(thinking.StyleDefault, route.ModelID, route.Thinking, route.TemplateID == openRouterTemplateID)
	if !ok {
		return nil, thinkingRefusal(identity, "thinking")
	}
	return parameters, nil
}

// targetStyleParameters keeps an exact model row's intent contract and lets an
// explicit style choose only the wire spelling. The returned style parameters
// must carry the row's sole control field and no other thinking field; an
// unsupported spelling is refused instead of dropping or guessing a member.
func targetStyleParameters(route configured.Route, rule thinking.Rule, level string, target ThinkingTarget) (map[string]json.RawMessage, error) {
	parameters, ok := rule.ExactChatParameters(level, route.ThinkingStyle, route.TemplateID == openRouterTemplateID)
	if !ok {
		return nil, thinkingRefusal(target, rule.ControlField)
	}
	return parameters, nil
}

// ThinkingModelContract captures the effect of the public alias on a frozen
// thinking policy. Follow is target/overlay-owned; a forced level can depend
// on the public vocabulary or on the Chat spelling selected for that model.
func ThinkingModelContract(route configured.Route) string {
	if route.Thinking == "" || route.Thinking == thinking.Follow {
		return ""
	}
	id, _ := selectedTargetProtocol(route)
	if id == protocol.OpenAIChat {
		if params, err := forcedThinkingParameters(route); err == nil {
			// Non-Chat clients may use the extra public-level gate in forcedChatIntent.
			_, _, official := officialChatTarget(route)
			raw, _ := json.Marshal(struct {
				Params          map[string]json.RawMessage
				AllowConversion bool
			}{params, official || thinking.Valid(route.ModelID, route.Thinking)})
			return string(raw)
		}
	} else if _, _, official := officialTarget(route, id); official {
		if officialLevelAllowed(route, id, route.Thinking) {
			return "native"
		}
	} else if thinking.Valid(route.ModelID, route.Thinking) {
		return "native"
	}
	return "unsupported"
}

// overlayThinkingSource returns the highest-priority configured scope that owns
// an effective thinking control. Endpoint outranks model, and model outranks
// provider, matching applyConfiguredOverlays. A higher scope that replaces
// chat_template_kwargs without a thinking member also removes a lower scope's
// template control. Client controls are used only when no overlay owns one.
func overlayThinkingSource(route configured.Route) (map[string]json.RawMessage, bool) {
	scopes := []map[string]json.RawMessage{route.EndpointBody, route.ModelBody, route.ProviderBody}
	templateOwner := -1
	for i, scope := range scopes {
		if _, exists := scope[thinking.ChatTemplateKwargs]; exists {
			templateOwner = i
			break
		}
	}
	for i, scope := range scopes {
		controls := make(map[string]json.RawMessage)
		for _, key := range []string{"thinking", "reasoning", "reasoning_effort", "enable_thinking"} {
			if value, exists := scope[key]; exists {
				controls[key] = value
			}
		}
		if i == templateOwner {
			if raw, exists := scope[thinking.ChatTemplateKwargs]; exists {
				kwargs, err := strictBodyObject(raw)
				if err != nil {
					// The malformed template still has to fail its structural
					// validator, but it does not define a readable control.
					return controls, true
				}
				if _, exists := kwargs["thinking"]; exists {
					controls[thinking.ChatTemplateKwargs] = raw
				}
			}
		}
		if len(controls) > 0 {
			return controls, true
		}
	}
	return nil, false
}

func followThinkingSource(top map[string]json.RawMessage, route configured.Route) map[string]json.RawMessage {
	if overlay, ok := overlayThinkingSource(route); ok {
		return overlay
	}
	return top
}

// applyForcedThinking replaces every client thinking control with the exact
// target's parameters. The target's level wins over overlays (already applied)
// and over the client, so conflicting overridden controls are not vetoes.
func applyForcedThinking(top map[string]json.RawMessage, route configured.Route) error {
	parameters, err := forcedThinkingParameters(route)
	if err != nil {
		return err
	}
	if err := clearThinkingControls(top); err != nil {
		return err
	}
	for key, value := range parameters {
		if key == thinking.ChatTemplateKwargs {
			merged, err := mergeChatTemplateKwargs(top[key], value)
			if err != nil {
				return err
			}
			value = merged
		}
		top[key] = value
	}
	return nil
}

func applyChatThinking(top map[string]json.RawMessage, route configured.Route) (ThinkingSendRequirement, error) {
	if route.Thinking == "" || route.Thinking == thinking.Follow {
		return applyFollowThinkingRequirement(top, route)
	}
	if err := applyForcedThinking(top, route); err != nil {
		return ThinkingSendUnset, err
	}
	if route.Thinking == "off" {
		return ThinkingSendNotRequired, nil
	}
	return ThinkingSendRequired, nil
}

// applyFollowThinkingRequirement leaves non-official targets without a known
// translating row or style byte-for-byte alone.
func applyFollowThinkingRequirement(top map[string]json.RawMessage, route configured.Route) (ThinkingSendRequirement, error) {
	if rule, known, official := officialChatTarget(route); official {
		return translateFollowOfficialChat(top, route, rule, known, thinkingIdentity(route, protocol.OpenAIChat))
	}
	target, identity, targetKnown := routeThinkingTarget(route)
	if targetKnown {
		if rule, ok := thinking.TargetRule(target); ok {
			if err := validateThinkingTemplate(top); err != nil {
				return ThinkingSendUnset, err
			}
			return translateFollowRule(top, route, identity, rule)
		}
	}
	if route.ThinkingStyle == thinking.StyleChatTemplate {
		if err := validateThinkingTemplate(top); err != nil {
			return ThinkingSendUnset, err
		}
		return translateFollowChatTemplate(top, route, identity)
	}
	// Without an exact rule or template style, the body keeps its raw client
	// controls. An explicit effective intent is still a determination; no
	// client intent leaves default-on unknown rather than inferred. Read the
	// same precedence as the native resolver so a positive budget still counts
	// as an ask even though these translators cannot spell it. A value this
	// probe cannot read is not a determination: the passthrough target owns
	// its raw controls, so rejecting or guessing here would change behavior.
	source := followThinkingSource(top, route)
	intent, err := readChatNativeIntent(source, identity, false)
	if err != nil {
		// The cross-protocol vocabulary excludes Chat's max effort, but a raw
		// passthrough keeps that exact control on the wire. It is still an
		// explicit ask, so do not demote it to no determination.
		if rawChatMaxEffort(source, identity) {
			return ThinkingSendRequired, nil
		}
		return ThinkingSendUnset, nil
	}
	if intent == nil {
		return ThinkingSendUnset, nil
	}
	return ThinkingRequirementForIntent(intent.reasoning), nil
}

// rawChatMaxEffort reports an effective raw max effort on a passthrough body.
// The shared native vocabulary deliberately excludes max because native
// encoders cannot translate it; this probe only recognizes the control the
// passthrough target will receive unchanged. Unreadable or conflicting
// controls stay no determination.
func rawChatMaxEffort(source map[string]json.RawMessage, identity ThinkingTarget) bool {
	control, present, err := resolveThinkingIntent(source, identity)
	return err == nil && present && control.on && control.hasEffort &&
		!control.hasBudget && strings.EqualFold(control.effort, "max")
}

func validateThinkingTemplate(top map[string]json.RawMessage) error {
	raw, exists := top[thinking.ChatTemplateKwargs]
	if !exists {
		return nil
	}
	if _, err := strictBodyObject(raw); err != nil {
		return errf(CodeInvalidBody, "chat_template_kwargs must be an object")
	}
	return nil
}

// clearThinkingControls deletes every top-level thinking switch and the
// chat_template_kwargs.thinking member while preserving the template's
// unrelated arguments and their original bytes.
func clearThinkingControls(top map[string]json.RawMessage) error {
	for _, key := range []string{"thinking", "reasoning", "reasoning_effort", "enable_thinking"} {
		delete(top, key)
	}
	return removeTemplateThinking(top)
}

func removeTemplateThinking(top map[string]json.RawMessage) error {
	raw, exists := top[thinking.ChatTemplateKwargs]
	if !exists {
		return nil
	}
	kwargs, err := strictBodyObject(raw)
	if err != nil {
		return errf(CodeInvalidBody, "chat_template_kwargs must be an object")
	}
	if _, exists := kwargs["thinking"]; !exists {
		return nil
	}
	delete(kwargs, "thinking")
	if len(kwargs) == 0 {
		delete(top, thinking.ChatTemplateKwargs)
		return nil
	}
	top[thinking.ChatTemplateKwargs] = marshalRawObject(kwargs)
	return nil
}

// thinkingControl is one parsed source control. known is false when its value
// is semantically unreadable; such a control is refused only when it governs
// the effective intent. budgetField names a positive depth budget that the
// known translators cannot express; it is refused even under a higher on-switch
// because dropping it would lose the caller's requested depth.
type thinkingControl struct {
	field       string
	on          bool
	effort      string
	hasEffort   bool
	budget      int64
	hasBudget   bool
	budgetField string
	known       bool
}

func controlObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if len(raw) == 0 || isNull(raw) {
		return nil, false
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return nil, false
	}
	return object, true
}

func controlBool(raw json.RawMessage) (bool, bool) {
	if len(raw) == 0 || isNull(raw) {
		return false, false
	}
	var value bool
	if json.Unmarshal(raw, &value) != nil {
		return false, false
	}
	return value, true
}

// controlBudget reads an explicit non-negative thinking budget without going
// through float64. Zero is the only budget the known translators can express;
// it means off.
func controlBudget(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 || isNull(raw) {
		return 0, false
	}
	var value int64
	if json.Unmarshal(raw, &value) != nil || value < 0 {
		return 0, false
	}
	return value, true
}

// readThinkingControls parses every recognized Chat thinking control from one
// source. It keeps three precedence tiers: the explicit chat-template toggle,
// the legacy thinking.type switch, and same-priority controls (reasoning,
// enable_thinking, reasoning_effort). Semantic shape errors become unreadable
// controls; they are refused only when they govern the effective intent. Nested
// members outside a control's known contract are unreadable rather than an
// implied on-switch, and a positive budget is recorded as unexpressible depth.
func readThinkingControls(source map[string]json.RawMessage) (*thinkingControl, *thinkingControl, []thinkingControl) {
	var first, second *thinkingControl
	var third []thinkingControl

	if raw, exists := source[thinking.ChatTemplateKwargs]; exists {
		if kwargs, ok := controlObject(raw); ok {
			if raw, exists := kwargs["thinking"]; exists {
				on, ok := controlBool(raw)
				first = &thinkingControl{field: thinking.ChatTemplateKwargs, on: on, known: ok}
			}
		}
	}
	if raw, exists := source["thinking"]; exists {
		second = readThinkingSwitch(raw)
	}
	if raw, exists := source["reasoning"]; exists {
		third = append(third, readReasoningControl(raw))
	}
	if raw, exists := source["enable_thinking"]; exists {
		on, ok := controlBool(raw)
		third = append(third, thinkingControl{field: "enable_thinking", on: on, known: ok})
	}
	if raw, exists := source["reasoning_effort"]; exists {
		control := thinkingControl{field: "reasoning_effort", on: true}
		var effort string
		if json.Unmarshal(raw, &effort) == nil && effort != "" {
			control.effort = effort
			control.hasEffort = effort != "none"
			control.on, control.known = control.hasEffort, true
		}
		third = append(third, control)
	}
	return first, second, third
}

// readThinkingSwitch reads the legacy thinking object. Its only verified members
// are type and budget_tokens; an unknown member makes the control unreadable so
// its meaning is refused rather than guessed. A contradictory switch and budget
// pair is unreadable, while budget 0 alone is an explicit off intent.
func readThinkingSwitch(raw json.RawMessage) *thinkingControl {
	control := &thinkingControl{field: "thinking", on: true}
	object, ok := controlObject(raw)
	if !ok {
		return control
	}
	known, on := true, true
	hasType, typeOn := false, false
	if raw, exists := object["type"]; exists {
		hasType = true
		var kind string
		if json.Unmarshal(raw, &kind) == nil {
			switch kind {
			case "enabled", "adaptive":
				typeOn = true
			case "disabled":
				typeOn = false
			default:
				known = false
			}
		} else {
			known = false
		}
		on = typeOn
	}
	if raw, exists := object["budget_tokens"]; exists {
		budget, ok := controlBudget(raw)
		switch {
		case !ok:
			known = false
		case budget > 0:
			if hasType && !typeOn {
				known = false
			} else {
				control.budgetField = "thinking.budget_tokens"
				control.budget = budget
				control.hasBudget = true
			}
		default:
			if hasType && typeOn {
				known = false
			} else {
				on = false
			}
		}
	}
	for member := range object {
		if member != "type" && member != "budget_tokens" {
			known = false
		}
	}
	control.on, control.known = on, known
	return control
}

// readReasoningControl reads the reasoning object shared by the translating
// targets. A positive max_tokens asks for a depth neither translator can
// express, so it is recorded as a refusal; zero is an explicit off intent. An
// unknown member or a contradictory switch/effort/budget pair is unreadable.
func readReasoningControl(raw json.RawMessage) thinkingControl {
	control := thinkingControl{field: "reasoning", on: true, known: true}
	object, ok := controlObject(raw)
	if !ok {
		control.known = false
		return control
	}
	known, on := true, true
	enabled, hasEnabled := false, false
	effort, hasEffort, effortOn := "", false, false
	if raw, exists := object["enabled"]; exists {
		var ok bool
		enabled, ok = controlBool(raw)
		if !ok {
			known = false
		} else {
			hasEnabled, on = true, enabled
		}
	}
	if raw, exists := object["effort"]; exists {
		if json.Unmarshal(raw, &effort) != nil || effort == "" {
			known = false
		} else {
			hasEffort, effortOn = true, effort != "none"
			if hasEnabled && enabled != effortOn {
				known = false
			} else if !hasEnabled {
				on = effortOn
			}
		}
	}
	if raw, exists := object["max_tokens"]; exists {
		budget, ok := controlBudget(raw)
		switch {
		case !ok:
			known = false
		case budget > 0:
			if (hasEnabled && !enabled) || (hasEffort && !effortOn) {
				known = false
			} else {
				on = true
				control.budgetField = "reasoning.max_tokens"
				control.budget = budget
				control.hasBudget = true
			}
		default:
			if (hasEnabled && enabled) || (hasEffort && effortOn) {
				known = false
			} else {
				on = false
			}
		}
	}
	for member := range object {
		if member != "enabled" && member != "effort" && member != "max_tokens" {
			known = false
		}
	}
	control.on, control.known = on, known
	if hasEffort {
		control.effort, control.hasEffort = effort, effortOn
	}
	return control
}

// resolveThinkingIntent applies source precedence first, then the existing
// field tiers inside that source. An on-switch retains a compatible explicit
// effort from a lower tier; an off-switch still wins over every lower effort.
func resolveThinkingIntent(source map[string]json.RawMessage, target ThinkingTarget) (thinkingControl, bool, error) {
	first, second, third := readThinkingControls(source)
	if first != nil {
		if !first.known {
			return thinkingControl{}, false, thinkingRefusal(target, first.field)
		}
		// The second tier is otherwise replaced by an explicit template switch,
		// but a positive budget there still asks for depth the translator cannot
		// express; dropping it would lose that intent.
		if first.on && second != nil && second.known && second.budgetField != "" {
			return thinkingControl{}, false, thinkingRefusal(target, second.budgetField)
		}
		return mergeLowerEffort(*first, third, target)
	}
	if second != nil {
		if !second.known {
			return thinkingControl{}, false, thinkingRefusal(target, second.field)
		}
		return mergeLowerEffort(*second, third, target)
	}
	if len(third) == 0 {
		return thinkingControl{}, false, nil
	}
	for _, control := range third {
		if !control.known {
			return thinkingControl{}, false, thinkingRefusal(target, control.field)
		}
	}
	effective := third[0]
	for _, control := range third[1:] {
		if control.field != effective.field && control.on != effective.on {
			return thinkingControl{}, false, thinkingRefusal(target, control.field)
		}
	}
	return mergeLowerEffort(effective, third[1:], target)
}

// mergeLowerEffort applies the lower same-source tiers to an effective switch.
// A positive budget is unexpressible depth, so an on intent refuses it even
// when a higher switch would otherwise retain only a compatible effort. An
// explicit off switch still wins over every lower control.
func mergeLowerEffort(effective thinkingControl, lower []thinkingControl, target ThinkingTarget) (thinkingControl, bool, error) {
	if !effective.on {
		return effective, true, nil
	}
	if effective.budgetField != "" {
		return thinkingControl{}, false, thinkingRefusal(target, effective.budgetField)
	}
	chosen := effective.effort
	hasChosen := effective.hasEffort
	for _, control := range lower {
		if !control.known {
			continue
		}
		if control.budgetField != "" {
			return thinkingControl{}, false, thinkingRefusal(target, control.budgetField)
		}
		if !control.hasEffort {
			continue
		}
		if hasChosen && control.effort != chosen {
			return thinkingControl{}, false, thinkingRefusal(target, control.field)
		}
		chosen, hasChosen = control.effort, true
	}
	if hasChosen {
		effective.effort, effective.hasEffort = chosen, true
	}
	return effective, true, nil
}

// translateFollowRule maps an intent onto an exact model row. The row owns
// default-on and its verified effort values; an explicit style may only spell
// that contract, and an unsupported value or spelling is refused.
func translateFollowRule(top map[string]json.RawMessage, route configured.Route, target ThinkingTarget, rule thinking.Rule) (ThinkingSendRequirement, error) {
	source := followThinkingSource(top, route)
	intent, present, err := resolveThinkingIntent(source, target)
	if err != nil {
		return ThinkingSendUnset, err
	}
	if !present && !rule.DefaultOn {
		return ThinkingSendNotRequired, nil
	}
	requirement := ThinkingSendRequired
	level := "on"
	switch {
	case present && !intent.on:
		requirement = ThinkingSendNotRequired
		level = "off"
	case present && intent.hasEffort:
		if !rule.SupportsEffort(intent.effort) {
			return ThinkingSendUnset, thinkingRefusal(target, rule.ControlField)
		}
		level = intent.effort
	}
	parameters, err := targetStyleParameters(route, rule, level, target)
	if err != nil {
		return ThinkingSendUnset, err
	}
	for _, key := range []string{"thinking", "reasoning", "enable_thinking", "reasoning_effort"} {
		delete(top, key)
	}
	if err := removeTemplateThinking(top); err != nil {
		return ThinkingSendUnset, err
	}
	if err := setThinkingParameters(top, parameters); err != nil {
		return ThinkingSendUnset, err
	}
	return requirement, nil
}

func setThinkingParameters(top map[string]json.RawMessage, parameters map[string]json.RawMessage) error {
	for key, value := range parameters {
		if key == thinking.ChatTemplateKwargs {
			merged, err := mergeChatTemplateKwargs(top[key], value)
			if err != nil {
				return err
			}
			value = merged
		}
		top[key] = value
	}
	return nil
}

// translateFollowChatTemplate expresses the client's intent as the template
// switch, defaults to on when there is no intent, and removes switches that the
// chat-template target does not understand. A compatible explicit effort stays
// as the target's depth control; an on-switch overrides a lower off effort.
func translateFollowChatTemplate(top map[string]json.RawMessage, route configured.Route, target ThinkingTarget) (ThinkingSendRequirement, error) {
	source := followThinkingSource(top, route)
	intent, present, err := resolveThinkingIntent(source, target)
	if err != nil {
		return ThinkingSendUnset, err
	}
	on := true
	if present {
		on = intent.on
	}
	requirement := ThinkingSendNotRequired
	if on {
		requirement = ThinkingSendRequired
	}
	for _, key := range []string{"thinking", "reasoning", "enable_thinking"} {
		delete(top, key)
	}
	if on {
		if intent.hasEffort {
			top["reasoning_effort"] = mustJSONString(intent.effort)
		} else {
			delete(top, "reasoning_effort")
		}
	} else if raw, exists := top["reasoning_effort"]; exists {
		var effort string
		if json.Unmarshal(raw, &effort) != nil || effort != "none" {
			delete(top, "reasoning_effort")
		}
	}
	merged, err := mergeChatTemplateKwargs(top[thinking.ChatTemplateKwargs], json.RawMessage(`{"thinking":`+strconv.FormatBool(on)+`}`))
	if err != nil {
		return ThinkingSendUnset, err
	}
	top[thinking.ChatTemplateKwargs] = merged
	return requirement, nil
}
