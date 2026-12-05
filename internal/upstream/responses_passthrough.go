package upstream

import (
	"encoding/json"

	"sluice/internal/configured"
	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
)

// ResponsesStatefulError names one Responses member that cannot be passed
// through because it refers to server-held state. The field name is always from
// the fixed allowlist below, never a client value.
type ResponsesStatefulError struct {
	Field string
}

func (e *ResponsesStatefulError) Error() string {
	return "stateful Responses field is not supported: " + e.Field
}

// responsesPassthroughInclude is the only include member the stateless path may
// forward. The target still owns the stored vs returned representation.
const responsesPassthroughInclude = "reasoning.encrypted_content"

// ValidateResponsesStateless rejects the Responses members that depend on one
// account's server-side state. A same-protocol passthrough may forward every
// other informational member, but it must never forward a reference another
// account cannot resolve.
func ValidateResponsesStateless(top map[string]json.RawMessage) error {
	for _, field := range []string{"previous_response_id", "conversation", "prompt"} {
		if _, exists := top[field]; exists {
			return &ResponsesStatefulError{Field: field}
		}
	}
	if raw, exists := top["store"]; exists {
		var store bool
		if isNull(raw) || json.Unmarshal(raw, &store) != nil || store {
			return &ResponsesStatefulError{Field: "store"}
		}
	}
	if raw, exists := top["background"]; exists {
		var background bool
		if isNull(raw) || json.Unmarshal(raw, &background) != nil || background {
			return &ResponsesStatefulError{Field: "background"}
		}
	}
	if raw, exists := top["include"]; exists {
		if isNull(raw) {
			return &ResponsesStatefulError{Field: "include"}
		}
		var include []string
		if json.Unmarshal(raw, &include) != nil {
			return &ResponsesStatefulError{Field: "include"}
		}
		for _, value := range include {
			if value != responsesPassthroughInclude {
				return &ResponsesStatefulError{Field: "include"}
			}
		}
	}
	if _, exists := top["item_reference"]; exists {
		return &ResponsesStatefulError{Field: "item_reference"}
	}
	raw, exists := top["input"]
	if !exists || isNull(raw) {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	for _, rawItem := range items {
		var item map[string]json.RawMessage
		if json.Unmarshal(rawItem, &item) != nil {
			continue
		}
		var kind string
		if json.Unmarshal(item["type"], &kind) == nil && kind == "item_reference" {
			return &ResponsesStatefulError{Field: "item_reference"}
		}
	}
	return nil
}

// AssembleResponsesPassthroughWithin builds one same-protocol Responses body:
// configured overlays and the wire model are applied, the existing thinking
// policy is resolved, and the stateless request marker is kept without
// decoding the request into the shared representation. Every other member keeps
// its exact raw bytes.
func AssembleResponsesPassthroughWithin(route configured.Route, raw json.RawMessage, limit int64) (json.RawMessage, ThinkingSendRequirement, error) {
	if route.UpstreamModel == "" {
		return nil, ThinkingSendUnset, errf(CodeInvalidTarget, "upstream model is required")
	}
	top, err := strictBodyObject(raw)
	if err != nil {
		return nil, ThinkingSendUnset, err
	}
	if err := applyConfiguredOverlays(top, route); err != nil {
		return nil, ThinkingSendUnset, err
	}
	if err := ValidateResponsesStateless(top); err != nil {
		return nil, ThinkingSendUnset, err
	}
	// The existing Responses egress policy requires explicit stateless mode.
	top["store"] = json.RawMessage("false")
	top["model"] = mustJSONString(route.UpstreamModel)
	body := marshalRawObject(top)

	body, intent, preserve, err := ResolveThinking(route, protocol.OpenAIResponses, body)
	if err != nil {
		return nil, ThinkingSendUnset, err
	}
	if !preserve {
		top, err = strictBodyObject(body)
		if err != nil {
			return nil, ThinkingSendUnset, err
		}
		if err := applyResponsesReasoning(top, intent); err != nil {
			return nil, ThinkingSendUnset, err
		}
		body = marshalRawObject(top)
	}
	if limit <= 0 {
		limit = jsonstrict.MaxBytes
	}
	if int64(len(body)) > limit {
		return nil, ThinkingSendUnset, errf(CodeTooLarge, "assembled body exceeds size limit")
	}
	requirement := ThinkingRequirementForIntent(intent)
	if official, ok := OfficialSendRequirement(route, protocol.OpenAIResponses, intent); ok {
		requirement = official
	}
	return body, requirement, nil
}

// applyResponsesReasoning writes the resolved intent in the Responses spelling
// while retaining the source's other reasoning members, such as summary.
func applyResponsesReasoning(top map[string]json.RawMessage, reasoning *protocol.Reasoning) error {
	if reasoning == nil {
		return nil
	}
	object := map[string]json.RawMessage{}
	if raw, exists := top["reasoning"]; exists {
		existing, err := strictBodyObject(raw)
		if err != nil {
			return errf(CodeInvalidBody, "reasoning must be an object")
		}
		object = existing
	}
	switch {
	case reasoning.Disabled || reasoning.Effort == "none":
		object["effort"] = json.RawMessage(`"none"`)
	case reasoning.BudgetTokens != nil:
		return errf(CodeInvalidBody, "reasoning budget has no exact Responses spelling")
	case reasoning.Effort != "":
		object["effort"] = mustJSONString(reasoning.Effort)
	default:
		return errf(CodeInvalidBody, "Responses cannot express thinking without a level")
	}
	top["reasoning"] = marshalRawObject(object)
	return nil
}
