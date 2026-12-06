package gateway

import (
	"encoding/json"
	"sort"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/reasoningcarry"
)

// ResponsesHistory names the one target that signed the sealed reasoning items
// in a Responses client's frozen input. A live previous-turn binding is the
// issuer; without one, only the frozen start candidate may receive those items
// unchanged. It is request-local runtime state, never persisted.
type ResponsesHistory struct {
	EndpointID    string
	StartProvider string
	StartModel    string
	// Bound marks a previous-turn session binding. HasIssuer is false when a
	// binding exists but its route can no longer be resolved; then no target
	// receives the sealed history.
	Bound     bool
	HasIssuer bool
	Issuer    reasoningcarry.Issuer
}

// NewResponsesHistory builds the request-local origin from the frozen start
// route and the previous turn binding, if any. The bound route is optional so
// a removed binding target can only drop the sealed history.
func NewResponsesHistory(start configured.Route, bound *configured.Route, hasBinding bool) *ResponsesHistory {
	h := &ResponsesHistory{
		EndpointID:    start.EndpointID,
		StartProvider: start.ProviderID,
		StartModel:    start.ModelID,
	}
	if hasBinding {
		h.Bound = true
		if bound != nil {
			h.HasIssuer = true
			// Sealed Responses history can only have been issued by a
			// Responses turn. The resolved binding route may still name the
			// provider's preferred Chat spelling, so pin the issuer protocol
			// to Responses; the selected target's effective wire is compared
			// by the same identity.
			h.Issuer = responsesCarryIssuer(*bound)
		}
	}
	return h
}

func responsesCarryIssuer(route configured.Route) reasoningcarry.Issuer {
	issuer := carryIssuer(route)
	issuer.Protocol = string(protocol.OpenAIResponses)
	return issuer
}

// Allows reports whether the exact target may receive the sealed Responses
// history unchanged.
func (h *ResponsesHistory) Allows(route configured.Route) bool {
	if h == nil {
		return true
	}
	if h.Bound {
		return h.HasIssuer && h.Issuer == carryIssuer(route)
	}
	return h.EndpointID == route.EndpointID && h.StartProvider == route.ProviderID && h.StartModel == route.ModelID
}

// StripResponsesReasoningHistory removes every input reasoning item that still
// carries sealed content. Other input items and their IDs stay byte-for-byte
// intact. It never mutates body. dropped reports that at least one item was
// removed; textDropped reports that a removed item also carried visible
// reasoning text.
func StripResponsesReasoningHistory(body json.RawMessage) (clean json.RawMessage, dropped, textDropped bool, err error) {
	top, err := decodeTopLevel(body)
	if err != nil {
		return nil, false, false, err
	}
	rawInput, exists := top["input"]
	if !exists {
		return body, false, false, nil
	}
	var items []json.RawMessage
	if json.Unmarshal(rawInput, &items) != nil {
		// A string or another legal non-array input has no item to strip.
		return body, false, false, nil
	}
	kept := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		sealed, text := responsesReasoningItem(item)
		if !sealed {
			kept = append(kept, item)
			continue
		}
		dropped = true
		textDropped = textDropped || text
	}
	if !dropped {
		return body, false, false, nil
	}
	encoded, err := json.Marshal(kept)
	if err != nil {
		return nil, false, false, err
	}
	top["input"] = encoded
	return encodeRawObject(top), true, textDropped, nil
}

// responsesReasoningItem reports a sealed reasoning item by only its type and
// encrypted_content. The optional visible members are read separately: a relay
// may reshape summary or content, and that shape must neither keep the
// ciphertext in place nor invent a text loss.
func responsesReasoningItem(raw json.RawMessage) (sealed, text bool) {
	var item struct {
		Type             string          `json:"type"`
		EncryptedContent json.RawMessage `json:"encrypted_content"`
		Summary          json.RawMessage `json:"summary"`
		Content          json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &item) != nil || item.Type != "reasoning" {
		return false, false
	}
	var encrypted string
	if json.Unmarshal(item.EncryptedContent, &encrypted) != nil || encrypted == "" {
		return false, false
	}
	return true, responsesReasoningText(item.Summary) || responsesReasoningText(item.Content)
}

// responsesReasoningText inspects one optional visible member of a reasoning
// item. It accepts the canonical part array, a bare text string, or a single
// part object; anything else carries no text this path can report.
func responsesReasoningText(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) == nil {
		for _, part := range parts {
			if responsesReasoningPartText(part) {
				return true
			}
		}
		return false
	}
	return responsesReasoningPartText(raw)
}

func responsesReasoningPartText(raw json.RawMessage) bool {
	var plain string
	if json.Unmarshal(raw, &plain) == nil {
		return plain != ""
	}
	var part struct {
		Text json.RawMessage `json:"text"`
	}
	if json.Unmarshal(raw, &part) != nil {
		return false
	}
	var text string
	return json.Unmarshal(part.Text, &text) == nil && text != ""
}

// mergeLosses unions fixed loss labels while preserving the sorted order the
// protocol package uses, so diagnostics stay deterministic.
func mergeLosses(groups ...[]string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, group := range groups {
		for _, label := range group {
			if label == "" || seen[label] {
				continue
			}
			seen[label] = true
			out = append(out, label)
		}
	}
	sort.Strings(out)
	return out
}
