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

// ResponsesOriginDrop classifies the origin-bound input items removed from one
// Responses body. Reasoning and compaction are separate categories so the
// request log never reports a dropped compaction as a thinking signature.
type ResponsesOriginDrop struct {
	Reasoning      bool
	ReasoningText  bool
	Compaction     bool
	CompactionText bool
}

// Dropped reports whether any origin-bound item was removed.
func (d ResponsesOriginDrop) Dropped() bool { return d.Reasoning || d.Compaction }

// StripResponsesOriginHistory removes every input item that is bound to the
// target that issued it: sealed reasoning and sealed compaction history. Other
// input items and their IDs stay byte-for-byte intact. It never mutates body.
func StripResponsesOriginHistory(body json.RawMessage) (clean json.RawMessage, drop ResponsesOriginDrop, err error) {
	top, err := decodeTopLevel(body)
	if err != nil {
		return nil, ResponsesOriginDrop{}, err
	}
	rawInput, exists := top["input"]
	if !exists {
		return body, ResponsesOriginDrop{}, nil
	}
	var items []json.RawMessage
	if json.Unmarshal(rawInput, &items) != nil {
		// A string or another legal non-array input has no item to strip.
		return body, ResponsesOriginDrop{}, nil
	}
	kept := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		kind, text := responsesSealedHistoryItem(item)
		switch kind {
		case "reasoning":
			drop.Reasoning = true
			drop.ReasoningText = drop.ReasoningText || text
		case "compaction":
			drop.Compaction = true
			drop.CompactionText = drop.CompactionText || text
		default:
			kept = append(kept, item)
		}
	}
	if !drop.Dropped() {
		return body, ResponsesOriginDrop{}, nil
	}
	encoded, err := json.Marshal(kept)
	if err != nil {
		return nil, ResponsesOriginDrop{}, err
	}
	top["input"] = encoded
	return encodeRawObject(top), drop, nil
}

// StripResponsesReasoningHistory is the boolean projection used by callers
// that only retry or strip any origin-bound item. dropped reports that at least
// one item was removed; textDropped reports visible reasoning or compaction
// text in a removed item.
func StripResponsesReasoningHistory(body json.RawMessage) (clean json.RawMessage, dropped, textDropped bool, err error) {
	clean, drop, err := StripResponsesOriginHistory(body)
	textDropped = drop.ReasoningText || drop.CompactionText
	return clean, drop.Dropped(), textDropped, err
}

// responsesSealedHistoryItem reports an origin-bound item kind by only its type
// and encrypted_content. Sealed reasoning and sealed compaction ciphertext can
// only be read by the target that issued them. The optional visible members are
// read separately: a relay may reshape summary or content, and that shape must
// neither keep the ciphertext in place nor invent a text loss.
func responsesSealedHistoryItem(raw json.RawMessage) (kind string, text bool) {
	var item struct {
		Type             string          `json:"type"`
		EncryptedContent json.RawMessage `json:"encrypted_content"`
		Summary          json.RawMessage `json:"summary"`
		Content          json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &item) != nil || (item.Type != "reasoning" && item.Type != "compaction") {
		return "", false
	}
	var encrypted string
	if json.Unmarshal(item.EncryptedContent, &encrypted) != nil || encrypted == "" {
		return "", false
	}
	return item.Type, responsesReasoningText(item.Summary) || responsesReasoningText(item.Content)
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
