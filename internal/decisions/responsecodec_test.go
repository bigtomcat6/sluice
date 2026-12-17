package decisions

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

func mustDecodeResponseEvents(t *testing.T, source protocol.ID, body string) ResponseEvents {
	t.Helper()
	events, err := DecodeResponseEvents(source, []byte(body))
	if err != nil {
		t.Fatalf("decode %s: %v", source, err)
	}
	return events
}

func mustEncodeResponseEvents(t *testing.T, target protocol.ID, events ResponseEvents) []byte {
	t.Helper()
	body, err := EncodeResponseEvents(target, events)
	if err != nil {
		t.Fatalf("encode %s: %v", target, err)
	}
	return body
}

func responseJSON(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatalf("response is not JSON: %v\n%s", err, body)
	}
	return document
}

func TestResponseEventsNonStreamIdentifierParityWithGo(t *testing.T) {
	const chatSource = `{
		"id":"chat_up","model":"wire-large",
		"choices":[{"index":0,"message":{
			"role":"assistant","content":"answer",
			"tool_calls":[{"id":"call_keep","type":"function",
				"function":{"name":"lookup","arguments":"{\"city\":\"A\"}"}}]
		},"finish_reason":"tool_calls"}],
		"usage":{"prompt_tokens":7,"completion_tokens":3}
	}`
	const missingToolIDSource = `{
		"id":"chat_missing","model":"wire-large",
		"choices":[{"index":0,"message":{
			"role":"assistant","content":null,
			"tool_calls":[{"id":"","type":"function",
				"function":{"name":"lookup","arguments":"{}"}}]
		},"finish_reason":"tool_calls"}]
	}`
	const responsesReasoningSource = `{
		"id":"resp_up","status":"completed","model":"wire-large",
		"output":[
			{"type":"reasoning","id":"rs_keep","summary":[{"type":"summary_text","text":"plan"}],
			 "encrypted_content":"sealed"},
			{"type":"message","id":"msg_source","content":[{"type":"output_text","text":"answer"}]},
			{"type":"function_call","id":"fc_source","call_id":"call_keep","name":"lookup",
			 "arguments":"{\"city\":\"A\"}","status":"completed"}
		]
	}`
	allTargets := []protocol.ID{
		protocol.OpenAIChat,
		protocol.OpenAIResponses,
		protocol.AnthropicMessages,
		protocol.Gemini,
		protocol.Ollama,
	}
	cases := []struct {
		name                 string
		source               protocol.ID
		body                 string
		targets              []protocol.ID
		preservedCallID      string
		preservedReasoningID string
	}{
		{
			name: "chat source", source: protocol.OpenAIChat, body: chatSource,
			targets: allTargets, preservedCallID: "call_keep",
		},
		{
			name: "responses reasoning source", source: protocol.OpenAIResponses,
			body: responsesReasoningSource, targets: []protocol.ID{protocol.OpenAIResponses},
			preservedCallID: "call_keep", preservedReasoningID: "rs_keep",
		},
		{
			name: "missing tool id", source: protocol.OpenAIChat, body: missingToolIDSource,
			targets: allTargets,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			goSource, _, err := protocol.DecodeResponse(tc.source, []byte(tc.body), protocol.ResponseOptions{Strict: true})
			if err != nil {
				t.Fatalf("Go decode %s: %v", tc.source, err)
			}
			events := mustDecodeResponseEvents(t, tc.source, tc.body)
			for _, target := range tc.targets {
				t.Run(string(target), func(t *testing.T) {
					goWire, _, err := protocol.EncodeResponse(target, goSource, protocol.ResponseOptions{Strict: true})
					if err != nil {
						t.Fatalf("Go encode %s: %v", target, err)
					}
					rustWire := mustEncodeResponseEvents(t, target, events)
					goDocument := responseJSON(t, goWire)
					rustDocument := responseJSON(t, rustWire)
					assertResponseIdentifierPolicy(t, target, rustDocument, tc.preservedCallID, tc.preservedReasoningID)
					normalizeGeneratedResponseIDs(t, target, goDocument, map[string]string{})
					normalizeGeneratedResponseIDs(t, target, rustDocument, map[string]string{})
					if !reflect.DeepEqual(goDocument, rustDocument) {
						got, _ := json.MarshalIndent(rustDocument, "", "  ")
						want, _ := json.MarshalIndent(goDocument, "", "  ")
						t.Fatalf("%s -> %s identifier parity differs:\nGo:\n%s\nRust:\n%s\nraw Go: %s\nraw Rust: %s",
							tc.source, target, want, got, goWire, rustWire)
					}
				})
			}
		})
	}
}

var (
	generatedChatEnvelopeID    = regexp.MustCompile(`^chatcmpl-[0-9a-f]{24}$`)
	generatedResponsesEnvelope = regexp.MustCompile(`^resp_[0-9a-f]{24}$`)
	generatedMessageItemID     = regexp.MustCompile(`^msg_[0-9a-f]{24}$`)
	generatedFunctionItemID    = regexp.MustCompile(`^fc_[0-9a-f]{24}$`)
	generatedReasoningItemID   = regexp.MustCompile(`^rs_[0-9a-f]{24}$`)
	generatedToolIdentity      = regexp.MustCompile(`^call_[0-9a-f]{24}$`)
	generatedGeminiResponseID  = regexp.MustCompile(`^[0-9a-f]{24}$`)
)

// normalizeGeneratedResponseIDs replaces only the target's Go-generated
// envelope and part identities, so preserved fixtures and every non-ID field
// remain exact. A preserved source ID that Go would regenerate therefore stays
// visible as a difference.
func normalizeGeneratedResponseIDs(t *testing.T, target protocol.ID, document map[string]any, seen map[string]string) {
	t.Helper()
	marker := func(raw string) string {
		if value, ok := seen[raw]; ok {
			return value
		}
		value := fmt.Sprintf("<generated:%d>", len(seen)+1)
		seen[raw] = value
		return value
	}
	replace := func(object map[string]any, key string, pattern *regexp.Regexp) {
		if object == nil {
			return
		}
		raw, ok := object[key].(string)
		if ok && pattern.MatchString(raw) {
			object[key] = marker(raw)
		}
	}
	object := func(value any) map[string]any {
		out, _ := value.(map[string]any)
		return out
	}
	array := func(value any) []any {
		out, _ := value.([]any)
		return out
	}
	toolCalls := func(message map[string]any) {
		for _, rawCall := range array(message["tool_calls"]) {
			replace(object(rawCall), "id", generatedToolIdentity)
		}
	}
	markClock := func(key string) {
		switch document[key].(type) {
		case float64:
			document[key] = "<clock:number>"
		case string:
			document[key] = "<clock:string>"
		default:
			t.Fatalf("%s %s = %#v, want a protocol clock value", target, key, document[key])
		}
	}
	switch target {
	case protocol.OpenAIChat:
		replace(document, "id", generatedChatEnvelopeID)
		markClock("created")
		for _, rawChoice := range array(document["choices"]) {
			toolCalls(object(object(rawChoice)["message"]))
		}
	case protocol.OpenAIResponses:
		replace(document, "id", generatedResponsesEnvelope)
		markClock("created_at")
		for _, rawItem := range array(document["output"]) {
			item := object(rawItem)
			switch item["type"] {
			case "message":
				replace(item, "id", generatedMessageItemID)
			case "reasoning":
				replace(item, "id", generatedReasoningItemID)
			case "function_call":
				replace(item, "id", generatedFunctionItemID)
				replace(item, "call_id", generatedToolIdentity)
			}
		}
	case protocol.AnthropicMessages:
		replace(document, "id", generatedMessageItemID)
		for _, rawBlock := range array(document["content"]) {
			block := object(rawBlock)
			if block["type"] == "tool_use" {
				replace(block, "id", generatedToolIdentity)
			}
		}
	case protocol.Gemini:
		replace(document, "responseId", generatedGeminiResponseID)
		for _, rawCandidate := range array(document["candidates"]) {
			content := object(object(rawCandidate)["content"])
			for _, rawPart := range array(content["parts"]) {
				call := object(object(rawPart)["functionCall"])
				if call != nil {
					replace(call, "id", generatedToolIdentity)
				}
			}
		}
	case protocol.Ollama:
		markClock("created_at")
		toolCalls(object(document["message"]))
	default:
		t.Fatalf("unexpected target %s", target)
	}
}

// assertResponseIdentifierPolicy pins the target's generated shape and the
// exact source-supplied values Go passes through.
func assertResponseIdentifierPolicy(t *testing.T, target protocol.ID, document map[string]any, callID, reasoningID string) {
	t.Helper()
	requireGenerated := func(value any, pattern *regexp.Regexp, where string) {
		raw, ok := value.(string)
		if !ok || !pattern.MatchString(raw) {
			t.Fatalf("%s %s = %#v, want the Go generated shape", target, where, value)
		}
	}
	requirePreserved := func(value any, want, where string) {
		raw, ok := value.(string)
		if !ok || raw != want {
			t.Fatalf("%s %s = %#v, want preserved %q", target, where, value, want)
		}
	}
	object := func(value any) map[string]any {
		out, _ := value.(map[string]any)
		return out
	}
	array := func(value any) []any {
		out, _ := value.([]any)
		return out
	}
	assertTool := func(call map[string]any) {
		if callID != "" {
			requirePreserved(call["id"], callID, "tool id")
		} else {
			requireGenerated(call["id"], generatedToolIdentity, "tool id")
		}
	}
	switch target {
	case protocol.OpenAIChat:
		requireGenerated(document["id"], generatedChatEnvelopeID, "envelope id")
		choices := array(document["choices"])
		if len(choices) == 0 {
			t.Fatalf("%s has no choices", target)
		}
		calls := array(object(object(choices[0])["message"])["tool_calls"])
		if len(calls) != 1 {
			t.Fatalf("%s tool calls = %d", target, len(calls))
		}
		assertTool(object(calls[0]))
	case protocol.OpenAIResponses:
		requireGenerated(document["id"], generatedResponsesEnvelope, "envelope id")
		for _, rawItem := range array(document["output"]) {
			item := object(rawItem)
			switch item["type"] {
			case "message":
				requireGenerated(item["id"], generatedMessageItemID, "message id")
			case "reasoning":
				if reasoningID != "" {
					requirePreserved(item["id"], reasoningID, "reasoning id")
				} else {
					requireGenerated(item["id"], generatedReasoningItemID, "reasoning id")
				}
			case "function_call":
				requireGenerated(item["id"], generatedFunctionItemID, "function item id")
				if callID != "" {
					requirePreserved(item["call_id"], callID, "call id")
				} else {
					requireGenerated(item["call_id"], generatedToolIdentity, "call id")
				}
			}
		}
	case protocol.AnthropicMessages:
		requireGenerated(document["id"], generatedMessageItemID, "envelope id")
		found := false
		for _, rawBlock := range array(document["content"]) {
			block := object(rawBlock)
			if block["type"] != "tool_use" {
				continue
			}
			found = true
			assertTool(block)
		}
		if !found {
			t.Fatalf("%s has no tool_use block", target)
		}
	case protocol.Gemini:
		requireGenerated(document["responseId"], generatedGeminiResponseID, "responseId")
		found := false
		for _, rawCandidate := range array(document["candidates"]) {
			content := object(object(rawCandidate)["content"])
			for _, rawPart := range array(content["parts"]) {
				call := object(object(rawPart)["functionCall"])
				if call == nil {
					continue
				}
				found = true
				assertTool(call)
			}
		}
		if !found {
			t.Fatalf("%s has no functionCall", target)
		}
	case protocol.Ollama:
		calls := array(object(document["message"])["tool_calls"])
		if len(calls) != 1 {
			t.Fatalf("%s tool calls = %d", target, len(calls))
		}
		assertTool(object(calls[0]))
	default:
		t.Fatalf("unexpected target %s", target)
	}
}

func TestResponseEventsDecodeRewriteEncode(t *testing.T) {
	const upstream = `{
		"id":"chat_up","model":"wire-large",
		"choices":[{"index":0,"message":{
			"role":"assistant","reasoning_content":"plan","content":"hello",
			"tool_calls":[{"id":"call_a","type":"function",
				"function":{"name":"lookup","arguments":"{\"city\":\"A\"}"}}]
		},"finish_reason":"tool_calls"}],
		"usage":{"prompt_tokens":7,"completion_tokens":3,
			"prompt_tokens_details":{"cached_tokens":2},
			"completion_tokens_details":{"reasoning_tokens":1}}
	}`
	events := mustDecodeResponseEvents(t, protocol.OpenAIChat, upstream)
	if events.Facts.Source != protocol.OpenAIChat || events.Facts.ID != "chat_up" || events.Facts.Model != "wire-large" {
		t.Fatalf("facts = %+v", events.Facts)
	}
	if events.Facts.Finish != ResponseFinishToolCalls {
		t.Fatalf("finish = %d", events.Facts.Finish)
	}
	if events.Facts.Usage.Input == nil || *events.Facts.Usage.Input != 7 ||
		events.Facts.Usage.Output == nil || *events.Facts.Usage.Output != 3 ||
		events.Facts.Usage.Cached == nil || *events.Facts.Usage.Cached != 2 ||
		events.Facts.Usage.Reasoning == nil || *events.Facts.Usage.Reasoning != 1 ||
		!events.Facts.Usage.Present || events.Facts.Usage.Invalid {
		t.Fatalf("usage = %+v", events.Facts.Usage)
	}
	if len(events.Parts) != 3 {
		t.Fatalf("parts = %d, want 3", len(events.Parts))
	}
	if events.Parts[0].Kind != ResponsePartThinking || events.Parts[0].Text != "plan" || events.Parts[0].Index != 0 {
		t.Fatalf("thinking part = %+v", events.Parts[0])
	}
	if events.Parts[1].Kind != ResponsePartText || events.Parts[1].Text != "hello" || events.Parts[1].Index != 1 {
		t.Fatalf("text part = %+v", events.Parts[1])
	}
	tool := events.Parts[2]
	if tool.Kind != ResponsePartToolCall || tool.ID != "call_a" || tool.Name != "lookup" ||
		!tool.Arguments.HasText || tool.Arguments.Text != `{"city":"A"}` ||
		!tool.Arguments.HasJSON || tool.Arguments.JSON != `{"city":"A"}` {
		t.Fatalf("tool part = %+v", tool)
	}

	// Rust decoded the ordered parts; Go now owns them. Remove the thinking
	// event, rewrite the visible text, and replace the tool arguments with both
	// exact forms. Encoding consumes only the Go-owned events, never the source
	// body.
	rewritten := make([]ResponsePart, 0, 2)
	for _, part := range events.Parts {
		switch part.Kind {
		case ResponsePartThinking:
			continue
		case ResponsePartText:
			part.Text = "HELLO"
			rewritten = append(rewritten, part)
		case ResponsePartToolCall:
			part.Arguments = ResponseArguments{
				Text:    `{"city":"B"}`,
				HasText: true,
				JSON:    `{"city":"B"}`,
				HasJSON: true,
			}
			rewritten = append(rewritten, part)
		default:
			rewritten = append(rewritten, part)
		}
	}
	events.Parts = rewritten

	messages := responseJSON(t, mustEncodeResponseEvents(t, protocol.AnthropicMessages, events))
	content, ok := messages["content"].([]any)
	if !ok || len(content) != 2 {
		t.Fatalf("messages content = %#v", messages["content"])
	}
	if block := content[0].(map[string]any); block["type"] != "text" || block["text"] != "HELLO" {
		t.Fatalf("text block = %#v", block)
	}
	toolBlock, ok := content[1].(map[string]any)
	if !ok || toolBlock["type"] != "tool_use" || toolBlock["id"] != "call_a" || toolBlock["name"] != "lookup" {
		t.Fatalf("tool block = %#v", content[1])
	}
	input, ok := toolBlock["input"].(map[string]any)
	if !ok || input["city"] != "B" {
		t.Fatalf("tool input = %#v", toolBlock["input"])
	}
	if messages["stop_reason"] != "tool_use" {
		t.Fatalf("stop_reason = %#v", messages["stop_reason"])
	}
	usage, ok := messages["usage"].(map[string]any)
	if !ok || usage["input_tokens"] != float64(5) || usage["cache_read_input_tokens"] != float64(2) ||
		usage["output_tokens"] != float64(3) {
		t.Fatalf("messages usage = %#v", messages["usage"])
	}

	chat := string(mustEncodeResponseEvents(t, protocol.OpenAIChat, events))
	for _, want := range []string{
		`"model":"wire-large"`,
		`"content":"HELLO"`,
		`"arguments":"{\"city\":\"B\"}"`,
		`"prompt_tokens":7`,
		`"completion_tokens":3`,
		`"cached_tokens":2`,
		`"reasoning_tokens":1`,
	} {
		if !strings.Contains(chat, want) {
			t.Fatalf("chat response missing %s: %s", want, chat)
		}
	}
	if strings.Contains(chat, "reasoning_content") {
		t.Fatalf("suppressed thinking came back: %s", chat)
	}
}

func TestResponseEventsPhaseTriStateAndResponsesBypass(t *testing.T) {
	const dirty = `{
		"id":"resp_up","object":"response","status":"completed","model":"wire-large",
		"input_transformations":[{"id":"PRIVATE_MARKER","reason":"turn_boundary"}],
		"output":[
			{"type":"reasoning","id":"rs_1","encrypted_content":"SEALED","summary":[]},
			{"type":"message","id":"msg_a","status":"completed","role":"assistant",
			 "phase":"commentary","content":[{"type":"output_text","text":"a","annotations":[]}]},
			{"type":"message","id":"msg_b","status":"completed","role":"assistant",
			 "phase":null,"content":[{"type":"output_text","text":"b","annotations":[]}]},
			{"type":"message","id":"msg_c","status":"completed","role":"assistant",
			 "content":[{"type":"output_text","text":"c","annotations":[]}]}
		],
		"usage":{"input_tokens":4,"output_tokens":2}
	}`
	events := mustDecodeResponseEvents(t, protocol.OpenAIResponses, dirty)
	if events.Facts.ID != "resp_up" || events.Facts.Model != "wire-large" {
		t.Fatalf("facts = %+v", events.Facts)
	}
	if len(events.Facts.InputTransformations) != 1 ||
		events.Facts.InputTransformations[0] != ResponseInputTransformationTurnBoundary {
		t.Fatalf("transformations = %+v", events.Facts.InputTransformations)
	}
	if len(events.Parts) != 4 {
		t.Fatalf("parts = %+v", events.Parts)
	}
	reasoning := events.Parts[0]
	if reasoning.Kind != ResponsePartThinking || reasoning.ID != "rs_1" || reasoning.Opaque != "SEALED" ||
		!reasoning.Origin.Present || reasoning.Origin.Protocol != protocol.OpenAIResponses {
		t.Fatalf("reasoning = %+v", reasoning)
	}
	if events.Parts[1].ID != "msg_a" || events.Parts[2].ID != "msg_b" || events.Parts[3].ID != "msg_c" {
		t.Fatalf("message ids = %q, %q, %q", events.Parts[1].ID, events.Parts[2].ID, events.Parts[3].ID)
	}
	if got := events.Parts[1].Phase; got.State != ResponsePhaseValue || got.Value != "commentary" {
		t.Fatalf("commentary phase = %+v", got)
	}
	if got := events.Parts[2].Phase; got.State != ResponsePhaseNull || got.Value != "" {
		t.Fatalf("null phase = %+v", got)
	}
	if got := events.Parts[3].Phase; got.State != ResponsePhaseAbsent || got.Value != "" {
		t.Fatalf("absent phase = %+v", got)
	}
	if !events.RawResponses.Present || !events.RawResponses.HasCleanedBody {
		t.Fatalf("bypass = %+v", events.RawResponses)
	}
	if strings.Contains(string(events.RawResponses.CleanedBody), "PRIVATE_MARKER") {
		t.Fatalf("private diagnostics survived: %s", events.RawResponses.CleanedBody)
	}
	if !strings.Contains(string(events.RawResponses.CleanedBody), "SEALED") {
		t.Fatalf("cleaned body lost the exact response: %s", events.RawResponses.CleanedBody)
	}

	responses := responseJSON(t, mustEncodeResponseEvents(t, protocol.OpenAIResponses, events))
	if _, present := responses["input_transformations"]; present {
		t.Fatalf("private diagnostics were re-emitted: %#v", responses)
	}
	output, ok := responses["output"].([]any)
	if !ok || len(output) != 4 {
		t.Fatalf("responses output = %#v", responses["output"])
	}
	if got := output[1].(map[string]any)["phase"]; got != "commentary" {
		t.Fatalf("value phase = %#v", got)
	}
	if got, present := output[2].(map[string]any)["phase"]; !present || got != nil {
		t.Fatalf("null phase = %#v (present %v)", got, present)
	}
	if _, present := output[3].(map[string]any)["phase"]; present {
		t.Fatalf("absent phase became present: %#v", output[3])
	}
	if got := output[0].(map[string]any)["encrypted_content"]; got != "SEALED" {
		t.Fatalf("sealed reasoning = %#v", got)
	}

	clean := mustDecodeResponseEvents(t, protocol.OpenAIResponses,
		`{"id":"resp_clean","status":"completed","model":"wire","output":[{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"ok"}]}]}`)
	if !clean.RawResponses.Present || clean.RawResponses.HasCleanedBody || len(clean.RawResponses.CleanedBody) != 0 {
		t.Fatalf("clean bypass = %+v", clean.RawResponses)
	}
	chat := mustDecodeResponseEvents(t, protocol.OpenAIChat,
		`{"id":"chat_1","model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}]}`)
	if chat.RawResponses.Present {
		t.Fatalf("non-Responses source carried a bypass: %+v", chat.RawResponses)
	}
}

func TestResponseEventsSignedAndOpaqueGeminiData(t *testing.T) {
	const body = `{"candidates":[{"content":{"role":"model","parts":[
		{"text":"visible","thoughtSignature":"TEXT_SIG"},
		{"text":"hidden","thought":true,"thoughtSignature":"THINK_SIG"},
		{"functionCall":{"id":"call_1","name":"echo","args":{"text":"hi"}},"thoughtSignature":"CALL_SIG"}
	]},"finishReason":"STOP"}],"modelVersion":"wire-large"}`
	events := mustDecodeResponseEvents(t, protocol.Gemini, body)
	if len(events.Parts) != 3 {
		t.Fatalf("parts = %+v", events.Parts)
	}
	if events.Parts[0].Kind != ResponsePartText || events.Parts[0].Signature != "TEXT_SIG" ||
		!events.Parts[0].Origin.Present || events.Parts[0].Origin.Protocol != protocol.Gemini {
		t.Fatalf("signed text = %+v", events.Parts[0])
	}
	if events.Parts[1].Kind != ResponsePartThinking || events.Parts[1].Signature != "THINK_SIG" {
		t.Fatalf("signed thinking = %+v", events.Parts[1])
	}
	if events.Parts[2].Kind != ResponsePartToolCall || events.Parts[2].Signature != "CALL_SIG" {
		t.Fatalf("signed tool = %+v", events.Parts[2])
	}

	gemini := string(mustEncodeResponseEvents(t, protocol.Gemini, events))
	for _, want := range []string{"TEXT_SIG", "THINK_SIG", "CALL_SIG", `"thought":true`} {
		if !strings.Contains(gemini, want) {
			t.Fatalf("gemini response missing %s: %s", want, gemini)
		}
	}

	_, err := EncodeResponseEvents(protocol.OpenAIChat, events)
	var failure *ResponseCodecError
	if !errors.As(err, &failure) || failure.Issue != ResponseCodecUnsupported {
		t.Fatalf("signed foreign encode = %v", err)
	}

	// The current strict decoder does not retain native media parts from a
	// successful Gemini response. An opaque part can still cross the envelope
	// when the runtime constructs it explicitly, and it remains Gemini-only.
	opaque := ResponseEvents{
		Facts: ResponseFacts{Source: protocol.Gemini, Model: "wire-large", Finish: ResponseFinishStop},
		Parts: []ResponsePart{{
			Kind:      ResponsePartGeminiOpaque,
			Index:     0,
			GeminiRaw: `{"inlineData":{"mimeType":"image/png","data":"SYNTHETIC"}}`,
		}},
	}
	opaqueGemini := string(mustEncodeResponseEvents(t, protocol.Gemini, opaque))
	if !strings.Contains(opaqueGemini, "inlineData") || !strings.Contains(opaqueGemini, "SYNTHETIC") {
		t.Fatalf("opaque gemini response = %s", opaqueGemini)
	}
	opaqueRoundTrip, err := parseResponseEvents(mustEncodeResponseEventsBlob(t, opaque))
	if err != nil {
		t.Fatalf("opaque envelope: %v", err)
	}
	if len(opaqueRoundTrip.Parts) != 1 || opaqueRoundTrip.Parts[0].GeminiRaw != opaque.Parts[0].GeminiRaw {
		t.Fatalf("opaque round-trip = %+v", opaqueRoundTrip.Parts)
	}
	_, err = EncodeResponseEvents(protocol.OpenAIChat, opaque)
	if !errors.As(err, &failure) || failure.Issue != ResponseCodecUnrepresentable {
		t.Fatalf("opaque foreign encode = %v", err)
	}
}

func TestResponseEventsMalformedEnvelopeAndCaps(t *testing.T) {
	base := ResponseEvents{
		Facts: ResponseFacts{Source: protocol.OpenAIChat, ID: "chat_1", Model: "wire", Finish: ResponseFinishStop},
		Parts: []ResponsePart{{Kind: ResponsePartText, Index: 0, Text: "abcdefghij"}},
	}
	blob, err := encodeResponseEventsBlob(base)
	if err != nil {
		t.Fatalf("encode envelope: %v", err)
	}
	if _, err := parseResponseEvents(blob); err != nil {
		t.Fatalf("parse valid envelope: %v", err)
	}

	future := append([]byte(nil), blob...)
	binary.LittleEndian.PutUint32(future[0:4], ResponseEventsFormatVersionV2+1)
	if _, err := parseResponseEvents(future); !responseCodecCode(err, ResponseCodecVersion) {
		t.Fatalf("future version = %v", err)
	}

	if _, err := parseResponseEvents(blob[:responseCodecHeaderBytes-1]); !responseCodecCode(err, ResponseCodecMalformed) {
		t.Fatalf("truncated header = %v", err)
	}

	tooManyParts := append([]byte(nil), blob...)
	binary.LittleEndian.PutUint32(tooManyParts[4:8], ResponseEventMaxParts+1)
	if _, err := parseResponseEvents(tooManyParts); !errors.Is(err, ErrResponseEventsTooLarge) {
		t.Fatalf("too many parts = %v", err)
	}

	badStrings := append([]byte(nil), blob...)
	binary.LittleEndian.PutUint32(badStrings[8:12], 1<<20)
	if _, err := parseResponseEvents(badStrings); !responseCodecCode(err, ResponseCodecMalformed) {
		t.Fatalf("string size mismatch = %v", err)
	}

	badOffset := append([]byte(nil), blob...)
	firstPart := responseCodecHeaderBytes
	binary.LittleEndian.PutUint32(badOffset[firstPart+16:firstPart+20], 1<<20)
	if _, err := parseResponseEvents(badOffset); !responseCodecCode(err, ResponseCodecMalformed) {
		t.Fatalf("string offset = %v", err)
	}

	// Text and signature point at the same ten bytes. A parser that copies
	// every field without charging the shared string section would materialize
	// twenty bytes from a ten-byte envelope.
	overlapText := append([]byte(nil), blob...)
	binary.LittleEndian.PutUint16(overlapText[firstPart+4:firstPart+6],
		responsePartPresenceText|responsePartPresenceSignature)
	binary.LittleEndian.PutUint32(overlapText[firstPart+56:firstPart+60], 0)
	binary.LittleEndian.PutUint32(overlapText[firstPart+60:firstPart+64], 10)
	_, err = parseResponseEvents(overlapText)
	var overlapFailure *ResponseCodecError
	if !errors.As(err, &overlapFailure) || overlapFailure.Issue != ResponseCodecMalformed ||
		overlapFailure.Detail != "overlapping response string ranges exceed the string section" {
		t.Fatalf("overlapping strings = %v", err)
	}

	cleanedWithoutBypass := append([]byte(nil), blob...)
	binary.LittleEndian.PutUint16(cleanedWithoutBypass[50:52], responseEventFlagCleanedBody)
	if _, err := parseResponseEvents(cleanedWithoutBypass); !responseCodecCode(err, ResponseCodecMalformed) {
		t.Fatalf("cleaned body without bypass = %v", err)
	}

	oversizedStrings := make([]byte, responseCodecHeaderBytes)
	binary.LittleEndian.PutUint32(oversizedStrings[0:4], ResponseEventsFormatVersionV2)
	binary.LittleEndian.PutUint32(oversizedStrings[8:12], ResponseEventMaxRetainedBytes+1)
	if _, err := parseResponseEvents(oversizedStrings); !errors.Is(err, ErrResponseEventsTooLarge) {
		t.Fatalf("oversized string section = %v", err)
	}

	if _, err := DecodeResponseEvents(protocol.OpenAIChat, make([]byte, ResponseEventMaxBodyBytes+1)); !errors.Is(err, ErrResponseEventsTooLarge) {
		t.Fatalf("oversized body = %v", err)
	}
	if _, err := EncodeResponseEvents(protocol.OpenAIChat, ResponseEvents{
		Facts: ResponseFacts{Source: protocol.OpenAIChat, Finish: ResponseFinishStop},
		Parts: make([]ResponsePart, ResponseEventMaxParts+1),
	}); !errors.Is(err, ErrResponseEventsTooLarge) {
		t.Fatalf("oversized parts = %v", err)
	}
	if _, err := EncodeResponseEvents(protocol.OpenAIResponses, ResponseEvents{
		Facts: ResponseFacts{Source: protocol.OpenAIResponses, Finish: ResponseFinishStop},
		RawResponses: ResponseBypass{
			Present:        true,
			HasCleanedBody: true,
			CleanedBody:    make([]byte, ResponseEventMaxBodyBytes+1),
		},
	}); !errors.Is(err, ErrResponseEventsTooLarge) {
		t.Fatalf("oversized cleaned body = %v", err)
	}
}

func TestResponseEventsTransformationSectionBound(t *testing.T) {
	transformations := make([]ResponseInputTransformation, ResponseEventMaxBodyBytes)
	for index := range transformations {
		transformations[index] = ResponseInputTransformationUnknown
	}
	events := ResponseEvents{
		Facts: ResponseFacts{
			Source:               protocol.OpenAIChat,
			Finish:               ResponseFinishStop,
			InputTransformations: transformations,
		},
	}
	blob, err := encodeResponseEventsBlob(events)
	if err != nil {
		t.Fatalf("boundary transformation section: %v", err)
	}
	if got := binary.LittleEndian.Uint32(blob[12:16]); got != ResponseEventMaxBodyBytes {
		t.Fatalf("transformation count = %d", got)
	}
	blob = nil
	events.Facts.InputTransformations = append(events.Facts.InputTransformations,
		ResponseInputTransformationUnknown)
	if _, err := encodeResponseEventsBlob(events); !errors.Is(err, ErrResponseEventsTooLarge) {
		t.Fatalf("oversized transformation section = %v", err)
	}

	oversized := ResponseEventMaxBodyBytes + 1
	reader := make([]byte, responseCodecHeaderBytes+oversized)
	binary.LittleEndian.PutUint32(reader[0:4], ResponseEventsFormatVersionV2)
	binary.LittleEndian.PutUint32(reader[12:16], uint32(oversized))
	if _, err := parseResponseEvents(reader); !errors.Is(err, ErrResponseEventsTooLarge) {
		t.Fatalf("reader oversized transformation section = %v", err)
	}
	reader = reader[:responseCodecHeaderBytes+ResponseEventMaxBodyBytes]
	binary.LittleEndian.PutUint32(reader[12:16], ResponseEventMaxBodyBytes)
	if _, err := parseResponseEvents(reader); errors.Is(err, ErrResponseEventsTooLarge) {
		t.Fatalf("reader boundary transformation section = %v", err)
	}
}

func TestResponseEventsUTF8AndUsageCounterParity(t *testing.T) {
	base := ResponseEvents{
		Facts: ResponseFacts{Source: protocol.OpenAIChat, ID: "chat_1", Model: "wire", Finish: ResponseFinishStop},
		Parts: []ResponsePart{{Kind: ResponsePartText, Index: 0, Text: "abcdefghij"}},
	}
	blob, err := encodeResponseEventsBlob(base)
	if err != nil {
		t.Fatalf("encode envelope: %v", err)
	}

	invalidUTF8 := append([]byte(nil), blob...)
	invalidUTF8[responseCodecHeaderBytes+responseCodecPartBytes] = 0xff
	_, err = parseResponseEvents(invalidUTF8)
	var failure *ResponseCodecError
	if !errors.As(err, &failure) || failure.Issue != ResponseCodecMalformed ||
		failure.Detail != "response string is not UTF-8" {
		t.Fatalf("non-UTF-8 string = %v", err)
	}
	if _, err := encodeResponseEventsBlob(ResponseEvents{
		Facts: ResponseFacts{
			Source: protocol.OpenAIChat,
			ID:     string([]byte{0xff}),
			Finish: ResponseFinishStop,
		},
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("non-UTF-8 input = %v", err)
	}

	withUsage := append([]byte(nil), blob...)
	binary.LittleEndian.PutUint16(withUsage[50:52], responseEventFlagUsagePresent)
	binary.LittleEndian.PutUint16(withUsage[52:54], responseUsageInput)
	binary.LittleEndian.PutUint64(withUsage[56:64], uint64(math.MaxInt64))
	parsed, err := parseResponseEvents(withUsage)
	if err != nil || parsed.Facts.Usage.Input == nil || *parsed.Facts.Usage.Input != math.MaxInt64 {
		t.Fatalf("max int64 counter = %+v, %v", parsed.Facts.Usage, err)
	}
	binary.LittleEndian.PutUint64(withUsage[56:64], uint64(math.MaxInt64)+1)
	_, err = parseResponseEvents(withUsage)
	if !errors.As(err, &failure) || failure.Issue != ResponseCodecMalformed ||
		failure.Detail != "response usage counter exceeds its range" {
		t.Fatalf("counter above max int64 = %v", err)
	}
}

func TestResponseEventsUsagePresenceAndStopSequenceRoundTrip(t *testing.T) {
	absent := mustDecodeResponseEvents(t, protocol.OpenAIChat,
		`{"id":"c","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}]}`)
	if absent.Facts.Usage.Present || absent.Facts.Usage.Invalid || absent.Facts.Usage.Input != nil {
		t.Fatalf("absent usage = %+v", absent.Facts.Usage)
	}

	zero := mustDecodeResponseEvents(t, protocol.OpenAIChat,
		`{"id":"c","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}}`)
	if !zero.Facts.Usage.Present || zero.Facts.Usage.Invalid ||
		zero.Facts.Usage.Input == nil || *zero.Facts.Usage.Input != 0 ||
		zero.Facts.Usage.Output == nil || *zero.Facts.Usage.Output != 0 ||
		zero.Facts.Usage.Cached == nil || *zero.Facts.Usage.Cached != 0 ||
		zero.Facts.Usage.Reasoning == nil || *zero.Facts.Usage.Reasoning != 0 {
		t.Fatalf("zero usage = %+v", zero.Facts.Usage)
	}
	zeroChat := responseJSON(t, mustEncodeResponseEvents(t, protocol.OpenAIChat, zero))
	if usage, ok := zeroChat["usage"].(map[string]any); !ok || usage["prompt_tokens"] != float64(0) {
		t.Fatalf("zero usage encode = %#v", zeroChat["usage"])
	}

	invalid := mustDecodeResponseEvents(t, protocol.OpenAIChat,
		`{"id":"c","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":-1,"completion_tokens":2}}`)
	if !invalid.Facts.Usage.Present || !invalid.Facts.Usage.Invalid || invalid.Facts.Usage.Input != nil {
		t.Fatalf("invalid usage = %+v", invalid.Facts.Usage)
	}
	invalidRoundTrip, err := parseResponseEvents(mustEncodeResponseEventsBlob(t, invalid))
	if err != nil {
		t.Fatalf("invalid usage envelope: %v", err)
	}
	if !invalidRoundTrip.Facts.Usage.Present || !invalidRoundTrip.Facts.Usage.Invalid {
		t.Fatalf("invalid usage round-trip = %+v", invalidRoundTrip.Facts.Usage)
	}
	invalidChat, err := EncodeResponseEvents(protocol.OpenAIChat, invalid)
	if err != nil {
		t.Fatalf("invalid usage FFI encode: %v", err)
	}
	if bytes.Contains(invalidChat, []byte(`"usage"`)) {
		t.Fatalf("invalid usage emitted counters: %s", invalidChat)
	}

	stopped := mustDecodeResponseEvents(t, protocol.AnthropicMessages,
		`{"id":"msg","type":"message","role":"assistant","model":"wire","content":[{"type":"text","text":"x"}],"stop_reason":"stop_sequence","stop_sequence":"END","usage":{"input_tokens":3,"output_tokens":4}}`)
	if stopped.Facts.Finish != ResponseFinishStop || !stopped.Facts.HasStopSequence || stopped.Facts.StopSequence != "END" {
		t.Fatalf("stopped facts = %+v", stopped.Facts)
	}
	roundTrip, err := parseResponseEvents(mustEncodeResponseEventsBlob(t, stopped))
	if err != nil {
		t.Fatalf("stopped envelope: %v", err)
	}
	if roundTrip.Facts.ID != "msg" || roundTrip.Facts.Model != "wire" ||
		!roundTrip.Facts.HasStopSequence || roundTrip.Facts.StopSequence != "END" {
		t.Fatalf("stopped round-trip = %+v", roundTrip.Facts)
	}
	messages := responseJSON(t, mustEncodeResponseEvents(t, protocol.AnthropicMessages, stopped))
	if messages["stop_reason"] != "stop_sequence" || messages["stop_sequence"] != "END" {
		t.Fatalf("messages stop = %#v", messages)
	}
}

func TestResponseEventsFormatVersionIsVerified(t *testing.T) {
	if err := Verify(); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got := ResponseEventsFormat(); got != ResponseEventsFormatVersion {
		t.Fatalf("format = %d", got)
	}
	if got := ResponseEventsFormatV2(); got != ResponseEventsFormatVersionV2 {
		t.Fatalf("format v2 = %d", got)
	}
	if err := verifyResponseEventsFormatV2(ResponseEventsFormatVersionV2 + 1); err == nil {
		t.Fatal("v2 version mismatch was accepted")
	}
	err := verifyResponseEventsFormat(ResponseEventsFormatVersion + 1)
	if err == nil || !strings.Contains(err.Error(), "response events format mismatch") || !strings.Contains(err.Error(), "rebuild") {
		t.Fatalf("version error = %v", err)
	}
}

func mustEncodeResponseEventsBlob(t *testing.T, events ResponseEvents) []byte {
	t.Helper()
	blob, err := encodeResponseEventsBlob(events)
	if err != nil {
		t.Fatalf("encode envelope: %v", err)
	}
	return blob
}

func responseCodecCode(err error, code ResponseCodecIssue) bool {
	var failure *ResponseCodecError
	return errors.As(err, &failure) && failure.Issue == code
}

// TestResponseEventsV2PreservesToolNamespaceAcrossAnArgumentEdit covers the
// privacy reverse path: an upstream Responses function call with a namespace is
// decoded into the additive v2 envelope, its arguments are edited in Go, and
// the re-encoded Responses item must still name the original namespace.
func TestResponseEventsV2PreservesToolNamespaceAcrossAnArgumentEdit(t *testing.T) {
	const body = `{"id":"resp_1","object":"response","status":"completed","model":"wire","output":[{"type":"function_call","id":"fc_1","call_id":"call_a","namespace":"synthetic_namespace","name":"lookup","arguments":"{\"q\":1}","status":"completed"}]}`
	events := mustDecodeResponseEvents(t, protocol.OpenAIResponses, body)
	if len(events.Parts) != 1 || events.Parts[0].Namespace != "synthetic_namespace" {
		t.Fatalf("decoded namespace = %+v", events.Parts)
	}
	events.Parts[0].Arguments.Text = `{"q":2}`
	events.Parts[0].Arguments.HasText = true
	events.Parts[0].Arguments.JSON = `{"q":2}`
	events.Parts[0].Arguments.HasJSON = true

	encoded, err := EncodeResponseEvents(protocol.OpenAIResponses, events)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var response struct {
		Output []struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
			Arguments string `json:"arguments"`
		} `json:"output"`
	}
	if err := json.Unmarshal(encoded, &response); err != nil {
		t.Fatalf("encoded response: %v", err)
	}
	if len(response.Output) != 1 {
		t.Fatalf("output = %+v", response.Output)
	}
	item := response.Output[0]
	if item.Type != "function_call" || item.Name != "lookup" ||
		item.Namespace != "synthetic_namespace" || item.Arguments != `{"q":2}` {
		t.Fatalf("encoded item = %+v", item)
	}

	// The envelope itself carries the namespace through a parse/rewrite.
	blob, err := encodeResponseEventsBlob(events)
	if err != nil {
		t.Fatalf("envelope: %v", err)
	}
	parsed, err := parseResponseEvents(blob)
	if err != nil {
		t.Fatalf("parse envelope: %v", err)
	}
	if parsed.Parts[0].Namespace != "synthetic_namespace" {
		t.Fatalf("round-trip namespace = %+v", parsed.Parts[0])
	}
}

func TestResponseEventsChatOutputImagesReachResponsesAndMessages(t *testing.T) {
	const payload = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
	const notice = "An image was generated, but this interface cannot return it."
	body := `{"id":"chat_image","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"Here","images":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + payload + `"}}]},"finish_reason":"stop"}]}`
	events, err := DecodeCrossResponseEvents(protocol.OpenAIChat, []byte(body))
	if err != nil {
		t.Fatalf("cross decode: %v", err)
	}
	if len(events.Parts) != 2 || events.Parts[1].Kind != ResponsePartImage {
		t.Fatalf("decoded parts = %+v", events.Parts)
	}
	if events.Parts[1].Text != payload || events.Parts[1].Name != "image/png" || events.Parts[1].ID != "" {
		t.Fatalf("decoded image part = %+v", events.Parts[1])
	}

	responses := responseJSON(t, mustEncodeResponseEvents(t, protocol.OpenAIResponses, events))
	output, _ := responses["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("Responses output = %#v", responses["output"])
	}
	image, _ := output[1].(map[string]any)
	if image["type"] != "image_generation_call" || image["status"] != "completed" || image["result"] != payload {
		t.Fatalf("Responses image item = %#v", output[1])
	}

	messages := responseJSON(t, mustEncodeResponseEvents(t, protocol.AnthropicMessages, events))
	content, _ := messages["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("Messages content = %#v", messages["content"])
	}
	textBlock, _ := content[1].(map[string]any)
	if textBlock["type"] != "text" || textBlock["text"] != notice {
		t.Fatalf("Messages notice block = %#v", content[1])
	}
	if strings.Contains(string(mustEncodeResponseEvents(t, protocol.AnthropicMessages, events)), payload) {
		t.Fatal("Messages leaked the image payload")
	}
}

func TestResponseEventsChatUnsupportedOutputImagesBecomeTheFixedNotice(t *testing.T) {
	const notice = "An image was generated, but this interface cannot return it."
	const avif = "U1lOVEhFVElDLUFWSUY="
	outputText := func(document map[string]any) string {
		var text strings.Builder
		output, _ := document["output"].([]any)
		for _, raw := range output {
			item, _ := raw.(map[string]any)
			if item["type"] != "message" {
				continue
			}
			content, _ := item["content"].([]any)
			for _, rawPart := range content {
				part, _ := rawPart.(map[string]any)
				if value, ok := part["text"].(string); ok {
					text.WriteString(value)
				}
			}
		}
		return text.String()
	}
	contentText := func(document map[string]any) string {
		var text strings.Builder
		content, _ := document["content"].([]any)
		for _, raw := range content {
			block, _ := raw.(map[string]any)
			if value, ok := block["text"].(string); ok {
				text.WriteString(value)
			}
		}
		return text.String()
	}
	body := `{"id":"chat_image","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"Here","images":[{"type":"image_url","image_url":{"url":"data:image/avif;base64,` + avif + `"}}]},"finish_reason":"stop"}]}`
	events, err := DecodeCrossResponseEvents(protocol.OpenAIChat, []byte(body))
	if err != nil {
		t.Fatalf("cross decode: %v", err)
	}
	if len(events.Parts) != 2 || events.Parts[1].Kind != ResponsePartImage {
		t.Fatalf("decoded parts = %+v", events.Parts)
	}
	if events.Parts[1].Text != "" || events.Parts[1].Name != "" || events.Parts[1].ID != "" {
		t.Fatalf("notice image carried a source: %+v", events.Parts[1])
	}

	responses := responseJSON(t, mustEncodeResponseEvents(t, protocol.OpenAIResponses, events))
	if text := outputText(responses); text != "Here"+notice {
		t.Fatalf("Responses text = %q", text)
	}
	for _, raw := range responses["output"].([]any) {
		if item, _ := raw.(map[string]any); item["type"] == "image_generation_call" {
			t.Fatalf("Responses returned an unsupported image: %#v", item)
		}
	}

	messages := responseJSON(t, mustEncodeResponseEvents(t, protocol.AnthropicMessages, events))
	if text := contentText(messages); text != "Here"+notice {
		t.Fatalf("Messages text = %q", text)
	}
	wire := string(mustEncodeResponseEvents(t, protocol.AnthropicMessages, events))
	if strings.Contains(wire, avif) || strings.Contains(wire, "data:image") {
		t.Fatalf("Messages leaked the unsupported source: %s", wire)
	}
}
