package gateway

import (
	"bytes"
	"encoding/json"
)

// The observer below is diagnostic only. It never participates in validation,
// transformation, forwarding, commit, failure or timing decisions, and it
// retains no payload, tool identity, argument text or upstream string.
//
// A side is the ingress (upstream SSE data events) or the egress (SSE data
// events actually written downstream after reasoning mapping and privacy
// restoration). Frame ordinals count non-empty data events observed on that
// side; a privacy-restored source event may therefore occupy a different
// ordinal, or several ordinals, on egress. Complete requires a valid [DONE]
// without a budget gap. Anomaly false and Complete false is inconclusive.
const (
	maxChatToolFrameOrderChoices    = 64
	maxChatToolFrameOrderFrameBytes = 32 << 10
)

const (
	chatToolFrameOrderFieldID          = "id"
	chatToolFrameOrderFieldName        = "name"
	chatToolFrameOrderFieldArguments   = "arguments"
	chatToolFrameOrderFieldCustomInput = "custom_input"
)

// Only a fixed vocabulary of standard finish reasons may leave the relay.
// Anything else is classified as "other", never copied from upstream.
const (
	chatToolFrameOrderFinishStop          = "stop"
	chatToolFrameOrderFinishLength        = "length"
	chatToolFrameOrderFinishToolCalls     = "tool_calls"
	chatToolFrameOrderFinishContentFilter = "content_filter"
	chatToolFrameOrderFinishFunctionCall  = "function_call"
	chatToolFrameOrderFinishOther         = "other"
)

// ChatToolFrameOrderSide is the finite structural state of one relay side.
// ChoiceIndex, FinishFrame and LateFrame are -1 when this side has no anomaly.
// Field is one of the fixed field names above; FinishReason is one of the fixed
// finish classes above. No observed value is retained.
type ChatToolFrameOrderSide struct {
	Anomaly      bool
	Complete     bool
	ChoiceIndex  int64
	FinishFrame  int64
	LateFrame    int64
	Field        string
	FinishReason string
}

// ChatToolFrameOrderDiagnostic distinguishes an upstream boundary (Ingress)
// from what the client actually received (Egress). It is memory-only request
// evidence and must not be persisted with completion telemetry.
type ChatToolFrameOrderDiagnostic struct {
	Ingress ChatToolFrameOrderSide
	Egress  ChatToolFrameOrderSide
}

type chatToolFrameOrderFinish struct {
	frame  int64
	reason string
}

// chatToolFrameOrderTracker records the first late meaningful tool delta per
// side. The finish map is bounded and the tracker stops parsing after its one
// anomaly, so an arbitrarily long stream cannot grow this state.
type chatToolFrameOrderTracker struct {
	frame          int64
	finishes       map[int64]chatToolFrameOrderFinish
	anomaly        bool
	side           ChatToolFrameOrderSide
	complete       bool
	budgetExceeded bool
}

func (t *chatToolFrameOrderTracker) withinBudget(size int) bool {
	// ponytail: A skipped frame may contain the first finish or anomaly, so
	// stop on this side. Use bounded span parsing if large-frame coverage matters.
	if size > maxChatToolFrameOrderFrameBytes {
		t.budgetExceeded = true
	}
	return !t.budgetExceeded
}

func (t *chatToolFrameOrderTracker) observe(data []byte, done bool) {
	if !t.withinBudget(len(data)) {
		return
	}
	if done {
		t.complete = true
		return
	}
	if t.anomaly {
		return
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return
	}
	t.frame++
	if trimmed[0] != '{' {
		return
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(trimmed, &top) != nil {
		return
	}
	rawChoices, ok := top["choices"]
	if !ok || isJSONNull(rawChoices) {
		return
	}
	var choices []map[string]json.RawMessage
	if json.Unmarshal(rawChoices, &choices) != nil {
		return
	}
	if len(choices) > maxChatToolFrameOrderChoices {
		choices = choices[:maxChatToolFrameOrderChoices]
	}
	for _, choice := range choices {
		index, ok := chatIndexValue(choice["index"], false)
		if !ok {
			continue
		}
		prior, seen := t.finishes[index]
		if seen && prior.frame < t.frame {
			if field := chatToolFrameOrderToolField(choice["delta"]); field != "" {
				t.anomaly = true
				t.side = ChatToolFrameOrderSide{
					Anomaly:      true,
					ChoiceIndex:  index,
					FinishFrame:  prior.frame,
					LateFrame:    t.frame,
					Field:        field,
					FinishReason: prior.reason,
				}
				return
			}
		}
		reason, hasReason := chatToolFrameOrderFinishClass(choice["finish_reason"])
		if !hasReason || seen {
			continue
		}
		if len(t.finishes) >= maxChatToolFrameOrderChoices {
			continue
		}
		if t.finishes == nil {
			t.finishes = make(map[int64]chatToolFrameOrderFinish)
		}
		t.finishes[index] = chatToolFrameOrderFinish{frame: t.frame, reason: reason}
	}
}

func (t *chatToolFrameOrderTracker) status() ChatToolFrameOrderSide {
	if !t.anomaly {
		return ChatToolFrameOrderSide{ChoiceIndex: -1, FinishFrame: -1, LateFrame: -1, Complete: t.complete}
	}
	side := t.side
	side.Complete = t.complete
	return side
}

func chatToolFrameOrderFinishClass(raw json.RawMessage) (string, bool) {
	var reason string
	if json.Unmarshal(raw, &reason) != nil || reason == "" {
		return "", false
	}
	switch reason {
	case chatToolFrameOrderFinishStop, chatToolFrameOrderFinishLength, chatToolFrameOrderFinishToolCalls, chatToolFrameOrderFinishContentFilter, chatToolFrameOrderFinishFunctionCall:
		return reason, true
	default:
		return chatToolFrameOrderFinishOther, true
	}
}

// chatToolFrameOrderToolField reports the first non-empty meaningful tool delta
// field in this choice's delta. Its fixed order is id, function name, function
// arguments, then custom input. Empty strings, nulls, non-strings and missing
// members carry no update.
func chatToolFrameOrderToolField(raw json.RawMessage) string {
	if len(raw) == 0 || isJSONNull(raw) {
		return ""
	}
	var delta map[string]json.RawMessage
	if json.Unmarshal(raw, &delta) != nil {
		return ""
	}
	rawCalls, ok := delta["tool_calls"]
	if !ok || isJSONNull(rawCalls) {
		return ""
	}
	var calls []map[string]json.RawMessage
	if json.Unmarshal(rawCalls, &calls) != nil {
		return ""
	}
	for _, call := range calls {
		if nonEmptyString(call["id"]) {
			return chatToolFrameOrderFieldID
		}
		if function, ok := chatObject(call["function"]); ok {
			if nonEmptyString(function["name"]) {
				return chatToolFrameOrderFieldName
			}
			if nonEmptyString(function["arguments"]) {
				return chatToolFrameOrderFieldArguments
			}
		}
		if custom, ok := chatObject(call["custom"]); ok {
			if nonEmptyString(custom["input"]) {
				return chatToolFrameOrderFieldCustomInput
			}
		}
	}
	return ""
}

// chatToolFrameOrderState owns both sides of one legacy Chat relay. The
// diagnostic is published only when at least one side observed an anomaly.
type chatToolFrameOrderState struct {
	ingress chatToolFrameOrderTracker
	egress  chatToolFrameOrderTracker
}

// observeEgress is called only after a full Chat SSE frame is written and flushed.
func (s *chatToolFrameOrderState) observeEgress(raw []byte) {
	// Bound line splitting too, before allocating any multiline data spans.
	if !s.egress.withinBudget(len(raw)) {
		return
	}
	ev := Event{Data: chatToolFrameOrderDataFromRaw(raw)}
	s.egress.observe(ev.Data, ev.IsDone())
}

func (s *chatToolFrameOrderState) diagnostic() *ChatToolFrameOrderDiagnostic {
	if !s.ingress.anomaly && !s.egress.anomaly {
		return nil
	}
	return &ChatToolFrameOrderDiagnostic{Ingress: s.ingress.status(), Egress: s.egress.status()}
}

// chatToolFrameOrderDataFromRaw extracts the logical data payload from one
// complete emitted SSE frame. One data line returns a slice of raw; multiple
// data lines are joined with "\n" exactly as the relay's parser does.
func chatToolFrameOrderDataFromRaw(raw []byte) []byte {
	var parts [][]byte
	rest := raw
	for len(rest) > 0 {
		line, remainder := splitLine(rest)
		text := trimLineEnding(line)
		if isDataLine(text) {
			value := text[len("data"):]
			if len(value) > 0 && value[0] == ':' {
				value = value[1:]
			}
			if len(value) > 0 && value[0] == ' ' {
				value = value[1:]
			}
			parts = append(parts, value)
		}
		rest = remainder
	}
	switch len(parts) {
	case 0:
		return nil
	case 1:
		return parts[0]
	default:
		return bytes.Join(parts, []byte("\n"))
	}
}
