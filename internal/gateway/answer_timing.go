package gateway

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"sluice/internal/protocol"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

// answerOutputKind classifies the answer-bearing output of one frame before
// conversion. Role, usage, signature, empty text and empty reasoning are not
// output.
type answerOutputKind uint8

const (
	answerOutputNone answerOutputKind = iota
	answerOutputText
	answerOutputReasoning
	answerOutputTool
	// answerOutputUnsupported marks a shape that cannot be a single text
	// answer stream (several choice/candidate branches, a non-text part or an
	// impossible answer envelope).
	answerOutputUnsupported
)

// answerObservation is the pre-conversion classification of one event or
// complete response. text reports non-empty answer text; branch is the answer
// owner (choice/item index) when the source names one.
type answerObservation struct {
	kind answerOutputKind
	text bool
	// branch names the answer owner of this occurrence, or -1 when unknown.
	branch int
}

// inspectChatAnswer reads one bounded Chat event's choice delta before the
// reasoning mapping, restoration or encoding. A non-null, non-empty tool_calls
// array, including a call with empty name/arguments, disqualifies the window;
// the legacy function_call and audio members do too, even when the same delta
// carries text. Content and refusal strings are answer text; only the
// configured upstream reasoning field is reasoning. Several choices or a
// malformed answer envelope are unsupported. Output is inspected transiently
// and never retained.
func inspectChatAnswer(data []byte, mapping upstream.ReasoningMapping) answerObservation {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return answerObservation{}
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(trimmed, &top) != nil {
		return answerObservation{}
	}
	rawChoices, ok := top["choices"]
	if !ok || isJSONNull(rawChoices) {
		return answerObservation{}
	}
	var choices []map[string]json.RawMessage
	if json.Unmarshal(rawChoices, &choices) != nil {
		return answerObservation{kind: answerOutputUnsupported}
	}
	if len(choices) > 1 {
		return answerObservation{kind: answerOutputUnsupported}
	}
	if len(choices) == 0 {
		return answerObservation{}
	}
	rawDelta, ok := choices[0]["delta"]
	if !ok {
		return answerObservation{}
	}
	var delta map[string]json.RawMessage
	if json.Unmarshal(rawDelta, &delta) != nil {
		return answerObservation{kind: answerOutputUnsupported}
	}
	text := nonEmptyString(delta["content"]) || nonEmptyString(delta["refusal"])
	branch := answerBranchIndex(choices[0]["index"], true)
	if kind := chatDeltaNonText(delta); kind != answerOutputNone {
		return answerObservation{kind: kind, text: text, branch: branch}
	}
	if text {
		return answerObservation{kind: answerOutputText, text: true, branch: branch}
	}
	if mapping.UpstreamField != "" && nonEmptyString(delta[mapping.UpstreamField]) {
		return answerObservation{kind: answerOutputReasoning, branch: branch}
	}
	return answerObservation{}
}

func chatDeltaNonText(delta map[string]json.RawMessage) answerOutputKind {
	if raw, ok := delta["audio"]; ok && !isJSONNull(raw) {
		return answerOutputUnsupported
	}
	if raw, ok := delta["function_call"]; ok && !isJSONNull(raw) {
		return answerOutputTool
	}
	if raw, ok := delta["tool_calls"]; ok && !isJSONNull(raw) {
		var calls []json.RawMessage
		if json.Unmarshal(raw, &calls) != nil {
			return answerOutputUnsupported
		}
		if len(calls) > 0 {
			return answerOutputTool
		}
	}
	return answerOutputNone
}

// inspectNativeAnswer reads one decoded native event before restoration or
// client encoding. EventText is answer text (a refusal included); EventThinking
// is reasoning; any tool start/arguments event is a tool even when empty. Sealed
// reasoning is still reasoning, so it does not disqualify by itself; signatures
// are metadata and do not either. Branch ownership is read from the raw frame
// separately because these events do not carry a protocol branch identity.
func inspectNativeAnswer(event protocol.Event) answerObservation {
	switch event.Kind {
	case protocol.EventText:
		return answerObservation{kind: answerOutputText, text: event.Text != "", branch: -1}
	case protocol.EventThinking:
		if event.Text != "" {
			return answerObservation{kind: answerOutputReasoning, branch: -1}
		}
	case protocol.EventToolStart, protocol.EventToolArgs:
		return answerObservation{kind: answerOutputTool, branch: -1}
	}
	return answerObservation{branch: -1}
}

// nativeDroppedToolFrame reports tool/non-text output the native decoder may
// drop, including empty arguments and unknown Responses final output items.
// Gemini and Ollama emit an event or reject each non-text envelope themselves.
func nativeDroppedToolFrame(id protocol.ID, raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(trimmed, &top) != nil {
		return false
	}
	switch id {
	case protocol.AnthropicMessages:
		if answerRawString(top["type"]) == "content_block_delta" {
			var delta map[string]json.RawMessage
			if json.Unmarshal(top["delta"], &delta) == nil {
				return answerRawString(delta["type"]) == "input_json_delta"
			}
		}
	case protocol.OpenAIChat:
		var choices []map[string]json.RawMessage
		if json.Unmarshal(top["choices"], &choices) != nil {
			return false
		}
		for _, choice := range choices {
			var delta map[string]json.RawMessage
			if json.Unmarshal(choice["delta"], &delta) != nil {
				continue
			}
			if chatDeltaNonText(delta) != answerOutputNone {
				return true
			}
		}
	case protocol.OpenAIResponses:
		kind := answerRawString(top["type"])
		if strings.HasPrefix(kind, "response.function_call_arguments.") {
			return true
		}
		if raw, ok := top["item"]; ok && !responsesAnswerItemSupported(raw) {
			return true
		}
		var response map[string]json.RawMessage
		if json.Unmarshal(top["response"], &response) == nil {
			if raw, ok := response["output"]; ok {
				var items []json.RawMessage
				if isJSONNull(raw) || json.Unmarshal(raw, &items) != nil {
					return true
				}
				for _, entry := range items {
					if !responsesAnswerItemSupported(entry) {
						return true
					}
				}
			}
		}
	}
	return false
}

// Allow only known text/reasoning items, not just known function tools: the
// decoder can ignore a new non-text type in completed.response.output.
func responsesAnswerItemSupported(raw json.RawMessage) bool {
	var item map[string]json.RawMessage
	if json.Unmarshal(raw, &item) != nil {
		return false
	}
	kind := answerRawString(item["type"])
	if kind != "message" && kind != "reasoning" {
		return false
	}
	for _, key := range []string{"content", "summary"} {
		raw, ok := item[key]
		if !ok {
			continue
		}
		var parts []map[string]json.RawMessage
		if isJSONNull(raw) || json.Unmarshal(raw, &parts) != nil {
			return false
		}
		for _, part := range parts {
			typ, textKey := answerRawString(part["type"]), "text"
			if kind == "message" {
				if typ == "refusal" {
					textKey = "refusal"
				} else if typ != "output_text" {
					return false
				}
			} else if typ != "summary_text" && typ != "reasoning_text" && typ != "text" {
				return false
			}
			var text string
			if isJSONNull(part[textKey]) || json.Unmarshal(part[textKey], &text) != nil {
				return false
			}
		}
	}
	return true
}

// nativeAnswerBranch returns the answer owner of one decoded native event. A
// Responses text delta names its output item index; Gemini is one candidate and
// Chat one choice, while Anthropic blocks and Ollama messages are sequential
// segments of the same answer. -1 means unknown.
func nativeAnswerBranch(id protocol.ID, raw json.RawMessage) int {
	if id != protocol.OpenAIResponses && id != protocol.OpenAIChat && id != protocol.Gemini {
		return 0
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return -1
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(trimmed, &top) != nil {
		return -1
	}
	if id == protocol.OpenAIResponses {
		return answerBranchIndex(top["output_index"], false)
	}
	key := "choices"
	if id == protocol.Gemini {
		key = "candidates"
	}
	var branches []map[string]json.RawMessage
	if json.Unmarshal(top[key], &branches) != nil || len(branches) != 1 || branches[0] == nil {
		return -1
	}
	return answerBranchIndex(branches[0]["index"], true)
}

func answerBranchIndex(raw json.RawMessage, omittedZero bool) int {
	// A single choice/candidate with no index uses the common implicit branch
	// zero. Mixing that with a named nonzero branch is therefore not certified.
	if len(raw) == 0 && omittedZero {
		return 0
	}
	if len(raw) > 0 && !isJSONNull(raw) {
		var index int
		if json.Unmarshal(raw, &index) == nil && index >= 0 {
			return index
		}
	}
	return -1
}

func answerRawString(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}

// answerTiming authenticates the answer-text delivery window of one streaming
// attempt. It is memory-only and belongs to exactly one relay run: nothing is
// persisted as an eligibility column, and an unset value is unknown, never zero.
//
// The response shape is read from the complete pre-conversion upstream output.
// The window stays unknown unless that shape is one text answer stream that may
// also carry reasoning. Any tool call (including an empty fragment), non-text
// output, several branches, a non-stream response, or a privacy/encoding path
// that cannot prove it preserved the text timing makes the window unknown even
// when the converted client stream still contains text.
//
// The reasoning count is audited per raw usage report before MergeNative, because
// a merge may combine an earlier output count with a later reasoning count and
// cannot prove they came from the same observation.
//
// FirstTextAt may be recorded independently of the window: it is the first
// successfully delivered non-empty answer text and survives a later shape,
// count or completion failure.
type answerTiming struct {
	// shapeOK is false once this response cannot be a single text answer
	// stream whose text delivery timing is provably unchanged.
	shapeOK bool
	// firstTextAt is the first delivered non-empty answer text instant.
	firstTextAt time.Time

	// certified is true only for the last output-bearing usage report whose
	// same-report reasoning count was valid and satisfied 0 <= r <= output.
	certified       bool
	certifiedOutput int64
	certifiedReason int64

	// branchSet/branchIndex prove a single text answer branch. A second
	// distinct text branch (for example a Responses stream with two message
	// items) cannot be one answer window.
	branchSet   bool
	branchIndex int
}

func newAnswerTiming() answerTiming {
	return answerTiming{shapeOK: true}
}

// observe classifies one upstream output occurrence before conversion and tracks
// the single answer branch. Separately named text branches (for example two
// Responses message items) also disqualify the window.
func (t *answerTiming) observe(next answerObservation) {
	switch next.kind {
	case answerOutputTool, answerOutputUnsupported:
		t.shapeOK = false
	}
	if next.text {
		if next.branch < 0 {
			t.shapeOK = false
		} else if !t.branchSet {
			t.branchSet, t.branchIndex = true, next.branch
		} else if t.branchIndex != next.branch {
			t.shapeOK = false
		}
	}
}

// rejectShape marks a response whose answer-text window cannot be
// authenticated. It never clears the independently observed first-text instant.
func (t *answerTiming) rejectShape() {
	t.shapeOK = false
}

// observeUsage audits one raw usage report before it is merged. An invalid
// report revokes certification because it may have carried an output count with
// a malformed reasoning count. A report without an output count (including a
// reasoning-only frame or DONE) neither certifies nor revokes. A report with an
// output count and no valid same-report reasoning count revokes until a later
// complete pair certifies again.
func (t *answerTiming) observeUsage(observation usage.Observation) {
	switch observation.State {
	case usage.UsageInvalid:
		t.certified = false
		return
	case usage.UsageMissing:
		return
	}
	output := observation.Usage.OutputTokens
	if output == nil {
		return
	}
	t.certified = false
	reasoning := observation.Usage.ReasoningTokens
	if reasoning == nil || *reasoning < 0 || *reasoning > *output {
		return
	}
	t.certified = true
	t.certifiedOutput = *output
	t.certifiedReason = *reasoning
}

// markText records the first successfully delivered non-empty answer text.
func (t *answerTiming) markText(at time.Time) {
	if t.firstTextAt.IsZero() {
		t.firstTextAt = at
	}
}

// window freezes the delivery window at the original relay FinishedAt using the
// monotonic difference from FirstTextAt. The final merged counts must equal the
// last certified same-report pair exactly: a later reasoning-only merge must not
// turn an early reasoning count plus a later output count into a sample.
func (t *answerTiming) window(finished time.Time, final usage.Observation) *int64 {
	if !t.shapeOK || t.firstTextAt.IsZero() || !t.certified || finished.IsZero() {
		return nil
	}
	if final.State == usage.UsageInvalid || final.Usage.OutputTokens == nil || final.Usage.ReasoningTokens == nil {
		return nil
	}
	if *final.Usage.OutputTokens != t.certifiedOutput || *final.Usage.ReasoningTokens != t.certifiedReason {
		return nil
	}
	window := finished.Sub(t.firstTextAt)
	if window < 0 {
		return nil
	}
	ms := window.Milliseconds()
	return &ms
}
