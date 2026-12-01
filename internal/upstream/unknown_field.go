package upstream

import (
	"encoding/json"
	"strings"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
	"sluice/internal/protocol"
)

// UnknownField is the finite set of exact wire field names whose explicit
// rejection may inform memory-only future decisions for one exact target. It is
// never a value, a message, a path or a provider-specific spelling: only the
// allowlisted name survives one bounded error observation.
//
// safety_identifier is recognized so its rejection is documented, but the
// settled policy preserves it entirely: it is neither removed nor skipped and
// therefore never learned.
type UnknownField uint8

const (
	UnknownFieldNone UnknownField = iota
	UnknownFieldPromptCacheKey
	UnknownFieldSafetyIdentifier
	UnknownFieldStore
	UnknownFieldPromptCacheRetention
	UnknownFieldStreamOptions
	UnknownFieldThinking
	UnknownFieldReasoning
	UnknownFieldReasoningEffort
	UnknownFieldChatTemplateKwargs
	UnknownFieldEnableThinking
	UnknownFieldReasoningContent
	UnknownFieldReasoningDetails
)

var unknownFieldNames = [...]string{
	UnknownFieldNone:                 "",
	UnknownFieldPromptCacheKey:       "prompt_cache_key",
	UnknownFieldSafetyIdentifier:     "safety_identifier",
	UnknownFieldStore:                "store",
	UnknownFieldPromptCacheRetention: "prompt_cache_retention",
	UnknownFieldStreamOptions:        "stream_options",
	UnknownFieldThinking:             "thinking",
	UnknownFieldReasoning:            "reasoning",
	UnknownFieldReasoningEffort:      "reasoning_effort",
	UnknownFieldChatTemplateKwargs:   "chat_template_kwargs",
	UnknownFieldEnableThinking:       "enable_thinking",
	UnknownFieldReasoningContent:     "reasoning_content",
	UnknownFieldReasoningDetails:     "reasoning_details",
}

// assistantUnknownFields are the reasoning-history fields whose only real wire
// location is a direct member of one assistant message.
var assistantUnknownFields = [...]UnknownField{
	UnknownFieldReasoningContent,
	UnknownFieldReasoningDetails,
}

// String returns the exact wire spelling, or empty for UnknownFieldNone.
func (f UnknownField) String() string {
	if int(f) >= len(unknownFieldNames) {
		return ""
	}
	return unknownFieldNames[f]
}

// Learnable reports whether one rejection of this field may inform future
// in-memory decisions. safety_identifier is deliberately excluded.
func (f UnknownField) Learnable() bool {
	if f == UnknownFieldNone || f == UnknownFieldSafetyIdentifier {
		return false
	}
	return f.String() != ""
}

// AssistantLocated reports whether this field's only real wire location is a
// direct member of one assistant message.
func (f UnknownField) AssistantLocated() bool {
	for _, candidate := range assistantUnknownFields {
		if candidate == f {
			return true
		}
	}
	return false
}

// TopLevelLocated reports whether this field may be a request top-level member.
// The history-only reasoning fields may not. reasoning is the one field that is
// genuinely both a top-level control and an assistant-history member.
func (f UnknownField) TopLevelLocated() bool {
	return f != UnknownFieldNone && f.String() != "" && !f.AssistantLocated()
}

// Removable reports whether a learned decision may omit the field on a future
// request. Only prompt_cache_key qualifies: omitting store or
// prompt_cache_retention could lengthen retention, and every thinking control
// or reasoning history field must never be dropped, translated or downgraded.
func (f UnknownField) Removable() bool { return f == UnknownFieldPromptCacheKey }

// ParseUnknownField maps one exact wire name onto the allowlist.
func ParseUnknownField(name string) (UnknownField, bool) {
	for field := UnknownFieldPromptCacheKey; field <= UnknownFieldReasoningDetails; field++ {
		if unknownFieldNames[field] == name {
			return field, true
		}
	}
	return UnknownFieldNone, false
}

// UnknownFieldSet is a bitset of UnknownField values; bit N represents field N.
type UnknownFieldSet uint16

// Has reports whether the set carries one exact field.
func (s UnknownFieldSet) Has(field UnknownField) bool {
	return field != UnknownFieldNone && field <= UnknownFieldReasoningDetails && s&(1<<field) != 0
}

// With returns the set including one field.
func (s UnknownFieldSet) With(field UnknownField) UnknownFieldSet {
	if field == UnknownFieldNone || field > UnknownFieldReasoningDetails {
		return s
	}
	return s | 1<<field
}

// IsZero reports whether no field is present.
func (s UnknownFieldSet) IsZero() bool { return s == 0 }

// Fields returns the set's members in allowlist order.
func (s UnknownFieldSet) Fields() []UnknownField {
	var out []UnknownField
	for field := UnknownFieldPromptCacheKey; field <= UnknownFieldReasoningDetails; field++ {
		if s.Has(field) {
			out = append(out, field)
		}
	}
	return out
}

// UnknownFieldLocation is the finite wire location class one rejection proves.
type UnknownFieldLocation uint8

const (
	// UnknownFieldLocationNone means no usable structured location exists.
	UnknownFieldLocationNone UnknownFieldLocation = iota
	// UnknownFieldLocationTopLevel is the request body's own member.
	UnknownFieldLocationTopLevel
	// UnknownFieldLocationAssistantMessage is a direct member of the exact
	// assistant message index carried by the structured location.
	UnknownFieldLocationAssistantMessage
	// UnknownFieldLocationBare is a claim that names only the field. It is
	// usable only when the sent body has exactly one owning location.
	UnknownFieldLocationBare
)

// UnknownFieldSignal is one complete, exact unknown-field observation: only the
// allowlisted field, its finite location class and, for a history field, the
// exact assistant message index. It never carries a value, message, path string
// or echoed body.
type UnknownFieldSignal struct {
	Field        UnknownField
	Location     UnknownFieldLocation
	MessageIndex int
}

// IsZero reports whether no signal was proven.
func (s UnknownFieldSignal) IsZero() bool { return s.Field == UnknownFieldNone }

// SentFieldLocations reports which allowlisted fields one complete effective
// request body carries at each real wire location: the request top level and
// assistant message direct members. A malformed body, or a lookalike nested
// under an unrelated member, adds nothing. Values are never inspected.
func SentFieldLocations(body []byte) (top, assistant UnknownFieldSet) {
	object, err := strictBodyObject(body)
	if err != nil {
		return 0, 0
	}
	for field := UnknownFieldPromptCacheKey; field <= UnknownFieldReasoningDetails; field++ {
		if _, exists := object[field.String()]; exists {
			top = top.With(field)
		}
	}
	messages, ok := messageObjects(object)
	if !ok {
		return top, 0
	}
	for _, field := range assistantUnknownFields {
		for _, message := range messages {
			if rawString(message["role"]) != "assistant" {
				continue
			}
			if _, exists := message[field.String()]; exists {
				assistant = assistant.With(field)
				break
			}
		}
	}
	// reasoning is also a real assistant-history member, so its presence on an
	// assistant message is a distinct owning location.
	for _, message := range messages {
		if rawString(message["role"]) != "assistant" {
			continue
		}
		if _, exists := message[UnknownFieldReasoning.String()]; exists {
			assistant = assistant.With(UnknownFieldReasoning)
			break
		}
	}
	return top, assistant
}

// SentFieldSet reports which allowlisted fields one complete effective request
// body carries at any real wire location, regardless of location class.
func SentFieldSet(body []byte) UnknownFieldSet {
	top, assistant := SentFieldLocations(body)
	var set UnknownFieldSet
	for _, field := range top.Fields() {
		set = set.With(field)
	}
	for _, field := range assistant.Fields() {
		set = set.With(field)
	}
	return set
}

// BodyCarriesField reports whether one complete effective body carries the
// field at any real wire location.
func BodyCarriesField(body []byte, field UnknownField) bool {
	return SentFieldSet(body).Has(field)
}

// BodyCarriesFieldAt reports whether one complete effective body proves the
// signaled location. A structured location must match the field's own wire
// location: a history field only at an assistant message, a top-level control
// only at the request top level. A bare signal requires exactly one concrete
// owning location in this body.
func BodyCarriesFieldAt(body []byte, signal UnknownFieldSignal) bool {
	field := signal.Field
	if !field.Learnable() {
		return false
	}
	if signal.Location == UnknownFieldLocationAssistantMessage {
		return AssistantMessageCarriesField(body, signal.MessageIndex, field)
	}
	top, err := strictBodyObject(body)
	if err != nil {
		return false
	}
	_, hasTop := top[field.String()]
	switch signal.Location {
	case UnknownFieldLocationTopLevel:
		return field.TopLevelLocated() && hasTop
	case UnknownFieldLocationBare:
		if !field.AssistantHistory() {
			return hasTop
		}
		if hasTop && !field.TopLevelLocated() {
			return false
		}
		found := hasTop
		messages, _ := messageObjects(top)
		for _, message := range messages {
			if _, exists := message[field.String()]; exists && rawString(message["role"]) == "assistant" {
				if found {
					return false
				}
				found = true
			}
		}
		return found
	default:
		return false
	}
}

// AssistantMessageCarriesField reports whether the exact message at index is an
// assistant message whose direct member carries this history field. The index
// and role are part of the proof, so an echo naming another index proves
// nothing.
func AssistantMessageCarriesField(body []byte, index int, field UnknownField) bool {
	if index < 0 || !(field.AssistantLocated() || field == UnknownFieldReasoning) {
		return false
	}
	object, err := strictBodyObject(body)
	if err != nil {
		return false
	}
	raw, exists := object["messages"]
	if !exists {
		return false
	}
	var messages []map[string]json.RawMessage
	if json.Unmarshal(raw, &messages) != nil || index >= len(messages) {
		return false
	}
	message := messages[index]
	if rawString(message["role"]) != "assistant" {
		return false
	}
	_, carried := message[field.String()]
	return carried
}

func messageObjects(top map[string]json.RawMessage) ([]map[string]json.RawMessage, bool) {
	raw, exists := top["messages"]
	if !exists {
		return nil, false
	}
	var messages []map[string]json.RawMessage
	if json.Unmarshal(raw, &messages) != nil {
		return nil, false
	}
	return messages, true
}

// RouteOverlayCarriesField reports whether the configuration, rather than the
// client request, owns one allowlisted field on this frozen target. A learned
// decision never covers a configured value: the overlay would re-add it, so the
// only honest outcome is the existing behavior.
func RouteOverlayCarriesField(route configured.Route, source protocol.ID, field UnknownField) bool {
	if field == UnknownFieldNone {
		return false
	}
	name := field.String()
	for _, overlay := range []map[string]json.RawMessage{route.ProviderBody, route.ModelBody, route.EndpointBody} {
		if overlay == nil {
			continue
		}
		if _, exists := overlay[name]; exists {
			return true
		}
		// Replacing the whole message list also owns every assistant-history
		// field, including reasoning's message location.
		if _, exists := overlay["messages"]; exists && field.AssistantHistory() {
			return true
		}
	}
	// A Responses overlay supplies the intent before the codec writes Chat's
	// effort and the Chat target policy chooses its final control spelling.
	// Only consider these names on the effective body, not the source payload.
	if source == protocol.OpenAIResponses && (route.Thinking == "" || route.Thinking == thinking.Follow) {
		target, _ := selectedTargetProtocol(route)
		if target == protocol.OpenAIChat && (field == UnknownFieldReasoningEffort || field == UnknownFieldThinking || field == UnknownFieldChatTemplateKwargs) {
			overlay := nativeThinkingOverlay(route, source)
			intent, err := readResponsesNativeIntent(overlay, thinkingIdentity(route, target), true)
			return err == nil && intent != nil
		}
	}
	return false
}

// AssistantHistory reports whether the field also exists as assistant-message
// history. reasoning is included because it is a real history member too.
func (f UnknownField) AssistantHistory() bool {
	return f.AssistantLocated() || f == UnknownFieldReasoning
}

// StripTopLevelField removes one removable top-level allowlisted field from an
// already effective body. The body is re-encoded from raw member bytes, so every
// other value keeps its original bytes. Only prompt_cache_key is removable; any
// other field, an absent field or an unparsable body is returned unchanged.
func StripTopLevelField(body []byte, field UnknownField) ([]byte, bool) {
	if !field.Removable() {
		return body, false
	}
	top, err := strictBodyObject(body)
	if err != nil {
		return body, false
	}
	if _, exists := top[field.String()]; !exists {
		return body, false
	}
	delete(top, field.String())
	return marshalRawObject(top), true
}

// UnknownFieldRefusal builds the typed pre-send refusal for a target whose
// memory-only learned evidence rejects one field the effective body carries.
// The value is never involved.
func UnknownFieldRefusal(route configured.Route, field UnknownField) *ThinkingUnsupportedError {
	id, _ := selectedTargetProtocol(route)
	return &ThinkingUnsupportedError{Field: field.String(), Target: thinkingIdentity(route, id), Kind: RefusalTargetField}
}

// SSEUnknownField extracts one exact allowlisted unsupported_parameter field
// from one complete SSE error unit. A 200 SSE unit has no 4xx status to qualify
// the HTTP unknown-field rule, so only the exact structured
// unsupported_parameter discriminator with an allowlisted param qualifies.
// Prose, locations, value errors and non-allowlisted names prove nothing.
func SSEUnknownField(data []byte) UnknownFieldSignal {
	if len(data) == 0 || len(data) > maxFailureObservationBytes {
		return UnknownFieldSignal{}
	}
	top, _ := strictFailureObject(data)
	if top == nil {
		return UnknownFieldSignal{}
	}
	objects := []map[string]json.RawMessage{top}
	if envelope, ok := failureErrorObject(top); ok {
		objects = append(objects, envelope)
	}
	var matched UnknownFieldSignal
	for _, object := range objects {
		signal, structured := unknownFieldFromObject(object)
		kind, code := rawString(object["type"]), rawString(object["code"])
		if !structured {
			continue
		}
		if (kind != "unsupported_parameter" && code != "unsupported_parameter") ||
			signal.IsZero() || signal.Location != UnknownFieldLocationBare || !matched.IsZero() {
			return UnknownFieldSignal{}
		}
		matched = signal
	}
	return matched
}

// unknownFieldSignal extracts at most one exact allowlisted unknown-field
// observation from one complete 400/422 error unit. The recognized structured
// shapes are FastAPI's extra_forbidden detail entry with its loc and the
// unsupported_parameter code/type with param; a bare field name is recognized
// only from the exact parameter prose. Structured evidence is authoritative:
// a nested, malformed or contradictory location never falls back to prose, and
// a value failure never becomes an unknown-field claim.
func unknownFieldSignal(status int, top map[string]json.RawMessage) UnknownFieldSignal {
	if top == nil || (status != 400 && status != 422) {
		return UnknownFieldSignal{}
	}
	var prose UnknownFieldSignal
	if envelope, ok := failureErrorObject(top); ok {
		if signal, authoritative := unknownFieldFromObject(envelope); authoritative {
			return signal
		} else {
			prose = signal
		}
	} else if message, ok := failureStringField(top["error"]); ok {
		if field := unknownFieldFromProse(message); field != UnknownFieldNone {
			prose = UnknownFieldSignal{Field: field, Location: UnknownFieldLocationBare, MessageIndex: -1}
		}
	}
	raw, exists := top["detail"]
	if !exists || isNull(raw) {
		return prose
	}
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return UnknownFieldSignal{}
	}
	for _, entry := range entries {
		var object map[string]json.RawMessage
		if json.Unmarshal(entry, &object) != nil {
			continue
		}
		if signal, authoritative := unknownFieldFromObject(object); authoritative {
			return signal
		} else if prose.IsZero() {
			prose = signal
		}
	}
	return prose
}

// unknownFieldFromObject keeps one unit's structured evidence authoritative.
// The bool reports that the unit claimed structured unknown-field evidence, so
// an unusable structured unit stops the search instead of yielding to prose.
func unknownFieldFromObject(object map[string]json.RawMessage) (UnknownFieldSignal, bool) {
	if object == nil {
		return UnknownFieldSignal{}, false
	}
	kind := rawString(object["type"])
	code := rawString(object["code"])
	loc, hasLoc := object["loc"]
	rawParam, hasParam := object["param"]
	for _, discriminator := range []string{kind, code} {
		switch discriminator {
		case "value_error", "invalid_value", "unsupported_value", "invalid_parameter_value":
			return UnknownFieldSignal{}, true
		}
	}
	extra := kind == "extra_forbidden"
	unsupported := kind == "unsupported_parameter" || code == "unsupported_parameter"
	switch {
	case extra:
		if !hasLoc {
			return UnknownFieldSignal{}, true
		}
		return signalFromLoc(loc), true
	case hasLoc:
		// A location without the extra_forbidden discriminator is a value or
		// other structured complaint, never an unknown field.
		return UnknownFieldSignal{}, true
	case unsupported:
		field, ok := ParseUnknownField(rawString(rawParam))
		if !ok {
			return UnknownFieldSignal{}, true
		}
		return UnknownFieldSignal{Field: field, Location: UnknownFieldLocationBare, MessageIndex: -1}, true
	case hasParam && !isNull(rawParam):
		// A named parameter without the unsupported_parameter discriminator is
		// a contradictory or value-level claim.
		return UnknownFieldSignal{}, true
	}
	for _, message := range []string{rawString(object["message"]), rawString(object["msg"])} {
		if field := unknownFieldFromProse(message); field != UnknownFieldNone {
			return UnknownFieldSignal{Field: field, Location: UnknownFieldLocationBare, MessageIndex: -1}, false
		}
	}
	return UnknownFieldSignal{}, false
}

// signalFromLoc accepts only a location that names the body root plus either a
// top-level member or one direct member of one assistant message. Every deeper
// path belongs to a nested lookalike and proves nothing.
func signalFromLoc(raw json.RawMessage) UnknownFieldSignal {
	var loc []json.RawMessage
	if json.Unmarshal(raw, &loc) != nil {
		return UnknownFieldSignal{}
	}
	var root string
	switch len(loc) {
	case 1:
	case 2, 4:
		if json.Unmarshal(loc[0], &root) != nil || root != "body" {
			return UnknownFieldSignal{}
		}
		loc = loc[1:]
	default:
		return UnknownFieldSignal{}
	}
	if len(loc) == 1 {
		var name string
		if json.Unmarshal(loc[0], &name) != nil {
			return UnknownFieldSignal{}
		}
		field, ok := ParseUnknownField(name)
		if !ok {
			return UnknownFieldSignal{}
		}
		if !field.TopLevelLocated() {
			// A history-only field lives on its assistant message; a top-level
			// location for it is exactly the lookalike this rule rejects.
			return UnknownFieldSignal{}
		}
		return UnknownFieldSignal{Field: field, Location: UnknownFieldLocationTopLevel, MessageIndex: -1}
	}
	var container, name string
	var index *int
	if json.Unmarshal(loc[0], &container) != nil || container != "messages" {
		return UnknownFieldSignal{}
	}
	if json.Unmarshal(loc[1], &index) != nil || index == nil || *index < 0 {
		return UnknownFieldSignal{}
	}
	if json.Unmarshal(loc[2], &name) != nil {
		return UnknownFieldSignal{}
	}
	field, ok := ParseUnknownField(name)
	if !ok || !field.AssistantHistory() {
		return UnknownFieldSignal{}
	}
	return UnknownFieldSignal{Field: field, Location: UnknownFieldLocationAssistantMessage, MessageIndex: *index}
}

// unknownFieldFromProse accepts one exact "Unknown|Unrecognized|Unsupported
// parameter: <allowlisted name>" message. Any other text, including a value
// complaint, a trailing explanation or an echoed body, proves nothing.
func unknownFieldFromProse(message string) UnknownField {
	for _, prefix := range []string{"Unknown parameter: ", "Unrecognized parameter: ", "Unsupported parameter: "} {
		if !strings.HasPrefix(message, prefix) {
			continue
		}
		field, ok := ParseUnknownField(message[len(prefix):])
		if ok {
			return field
		}
	}
	return UnknownFieldNone
}
