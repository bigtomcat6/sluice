package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"sluice/internal/usage"
)

// The legacy Chat adapter tests drive the real Relay path. The frozen Go oracle
// is selected by leaving the trial factory nil; the Rust candidate is selected
// by injecting the same adapter the explicit build tag installs. Each candidate
// run must prove the actual Rust projection and render operations entered the
// boundary through the request-scoped observer, not a startup banner or a Go
// fallback.

type legacyChatRustOutcome struct {
	result     RelayResult
	rec        *httptest.ResponseRecorder
	err        error
	operations []string
}

func runLegacyChatBackend(t *testing.T, body []byte, options RelayOptions, rust bool) legacyChatRustOutcome {
	t.Helper()
	previous := legacyChatResponseRustFactory
	legacyChatResponseRustFactory = nil
	var operations []string
	if rust {
		legacyChatResponseRustFactory = func(r *relayRun) legacyChatResponseCodec {
			return rustLegacyChatResponseCodec{
				reasoningField: r.mapping.UpstreamField,
				observe: func(operation, source, target string) {
					operations = append(operations, operation+" "+source+"->"+target)
				},
			}
		}
	}
	t.Cleanup(func() { legacyChatResponseRustFactory = previous })

	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, jsonResponse(body), options)
	return legacyChatRustOutcome{result: result, rec: rec, err: err, operations: operations}
}

func requireLegacyChatRustPair(t *testing.T, operations []string) {
	t.Helper()
	want := []string{
		"response-events-decode openai-chat->openai-chat",
		"response-events-encode openai-chat->openai-chat",
	}
	if !reflect.DeepEqual(operations, want) {
		t.Fatalf("Rust operations = %v, want the actual project/render pair %v", operations, want)
	}
}

func requireLegacyChatRustProjectOnly(t *testing.T, operations []string) {
	t.Helper()
	want := []string{"response-events-decode openai-chat->openai-chat"}
	if !reflect.DeepEqual(operations, want) {
		t.Fatalf("Rust operations = %v, want only the actual projection %v", operations, want)
	}
}

func requireLegacyChatRustSuccess(t *testing.T, out legacyChatRustOutcome) {
	t.Helper()
	if out.err != nil {
		t.Fatalf("relay failed: %v", out.err)
	}
	if out.result.TerminalState != TerminalCompleted || !out.result.BusinessSuccess {
		t.Fatalf("terminal=%s business=%t, want completed success", out.result.TerminalState, out.result.BusinessSuccess)
	}
	if out.rec.Code != http.StatusOK {
		t.Fatalf("downstream status = %d, want 200", out.rec.Code)
	}
}

// requireLegacyChatJSONEqual compares complete JSON values without losing
// native number precision. It is used only where the Rust projector's documented
// mapping-only member order differs from the Go oracle's sorted re-encoding.
func requireLegacyChatJSONEqual(t *testing.T, got, want []byte) {
	t.Helper()
	decode := func(raw []byte) any {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			t.Fatalf("decode JSON value: %v", err)
		}
		return value
	}
	if !reflect.DeepEqual(decode(got), decode(want)) {
		t.Fatalf("JSON output differs:\n got %s\nwant %s", got, want)
	}
}

func TestLegacyChatRustNonStreamExactBody(t *testing.T) {
	body := wireFixture(t, "go/nonstream-response.json")
	options := relayOpts("", testRequestID, false)

	goOut := runLegacyChatBackend(t, body, options, false)
	rustOut := runLegacyChatBackend(t, body, options, true)
	requireLegacyChatRustSuccess(t, goOut)
	requireLegacyChatRustSuccess(t, rustOut)

	if !bytes.Equal(rustOut.rec.Body.Bytes(), body) {
		t.Fatalf("tagged Chat path changed the exact upstream bytes:\n got %q\nwant %q", rustOut.rec.Body.Bytes(), body)
	}
	if !bytes.Equal(rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes()) {
		t.Fatalf("tagged Chat output differs from the Go oracle:\n rust=%q\n  go=%q", rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes())
	}
	requireLegacyChatRustPair(t, rustOut.operations)

	if !reflect.DeepEqual(rustOut.result.ResponseModel, goOut.result.ResponseModel) {
		t.Fatalf("model observation = %+v, want %+v", rustOut.result.ResponseModel, goOut.result.ResponseModel)
	}
	if !reflect.DeepEqual(rustOut.result.Usage, goOut.result.Usage) {
		t.Fatalf("usage observation = %+v, want %+v", rustOut.result.Usage, goOut.result.Usage)
	}
	if (rustOut.result.FinishReason == nil) != (goOut.result.FinishReason == nil) ||
		rustOut.result.FinishReason != nil && *rustOut.result.FinishReason != *goOut.result.FinishReason {
		t.Fatalf("finish observation = %v, want %v", rustOut.result.FinishReason, goOut.result.FinishReason)
	}
	if rustOut.result.Thinking != goOut.result.Thinking || rustOut.result.BusinessSuccess != goOut.result.BusinessSuccess ||
		rustOut.result.Recovery != goOut.result.Recovery || rustOut.result.BytesForwarded != int64(len(body)) {
		t.Fatalf("observations diverge: thinking=%s/%s recovery=%+v/%+v bytes=%d",
			rustOut.result.Thinking, goOut.result.Thinking, rustOut.result.Recovery, goOut.result.Recovery, rustOut.result.BytesForwarded)
	}
	// Rust typed facts intentionally carry no raw usage bytes. The typed
	// observation above is exact; the legacy RawUsage side channel is a
	// reported limitation of this tagged path, never filled by a Go JSON parse.
	if goOut.result.RawUsage == nil {
		t.Fatal("Go oracle did not extract raw usage; the fixture is wrong")
	}
	if rustOut.result.RawUsage != nil {
		t.Fatalf("tagged Chat path unexpectedly gained a raw usage side channel: %s", rustOut.result.RawUsage)
	}
}

func TestLegacyChatRustNonStreamNormalizationAndMapping(t *testing.T) {
	body := []byte(`{"id":"chatcmpl-synthetic","object":"chat.completion","model":"synthetic-model","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"a<b&c"}],"reasoning":"think"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	options := relayOpts("reasoning", testRequestID, false)

	goOut := runLegacyChatBackend(t, body, options, false)
	rustOut := runLegacyChatBackend(t, body, options, true)
	requireLegacyChatRustSuccess(t, goOut)
	requireLegacyChatRustSuccess(t, rustOut)

	// The Rust projector preserves source member order when its reasoning
	// mapping rewrites a body; the Go oracle re-marshals that stage from maps
	// and sorts keys. Values, types and escaping must stay exact. This is a
	// documented body-byte gap, not a semantic conversion gap.
	if !bytes.Equal(rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes()) {
		requireLegacyChatJSONEqual(t, rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes())
	}
	if bytes.Contains(rustOut.rec.Body.Bytes(), []byte(`"reasoning":`)) {
		t.Fatalf("configured reasoning alias leaked downstream: %s", rustOut.rec.Body.Bytes())
	}
	if !bytes.Contains(rustOut.rec.Body.Bytes(), []byte(`"reasoning_content":"think"`)) {
		t.Fatalf("reasoning was not mapped to the local member: %s", rustOut.rec.Body.Bytes())
	}
	var decoded struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rustOut.rec.Body.Bytes(), &decoded); err != nil || len(decoded.Choices) != 1 {
		t.Fatalf("normalized body is not one chat choice: %v", err)
	}
	if decoded.Choices[0].Message.Content != "a<b&c" {
		t.Fatalf("normalized content = %q", decoded.Choices[0].Message.Content)
	}
	requireLegacyChatRustPair(t, rustOut.operations)
}

func TestLegacyChatRustNonStreamUsageObservation(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		state usage.UsageState
	}{
		{`null`, usage.UsageMissing},
		{`{"total_tokens":5}`, usage.UsageMissing},
		{`{"prompt_tokens":3,"completion_tokens":2}`, usage.UsagePartial},
		{`{"prompt_tokens":3,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0}}`, usage.UsageComplete},
		{`{"prompt_tokens":-1}`, usage.UsageInvalid},
		{`[]`, usage.UsageInvalid},
	} {
		t.Run(string(tc.state)+"/"+tc.raw, func(t *testing.T) {
			body := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"你好","tool_calls":[{"id":"call-1","type":"function","function":{"name":"f","arguments":"not parsed JSON"}}]},"finish_reason":"tool_calls"}],"usage":` + tc.raw + `,"model":"opaque-actual-model"}`)
			options := relayOpts("", testRequestID, false)
			goOut := runLegacyChatBackend(t, body, options, false)
			rustOut := runLegacyChatBackend(t, body, options, true)
			requireLegacyChatRustSuccess(t, goOut)
			requireLegacyChatRustSuccess(t, rustOut)
			if !bytes.Equal(rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes()) {
				t.Fatalf("usage-state output changed: rust=%s go=%s", rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes())
			}
			if !reflect.DeepEqual(rustOut.result.Usage, goOut.result.Usage) {
				t.Fatalf("typed usage = %+v, want %+v", rustOut.result.Usage, goOut.result.Usage)
			}
			if rustOut.result.Usage == nil || rustOut.result.Usage.State != tc.state {
				t.Fatalf("usage state = %+v, want %s", rustOut.result.Usage, tc.state)
			}
			requireLegacyChatRustPair(t, rustOut.operations)
		})
	}
}

func TestLegacyChatRustNonStreamNormalizationBytes(t *testing.T) {
	body := []byte(`{"id":"chatcmpl-synthetic","object":"chat.completion","model":"synthetic-model","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"a<b&c"}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	options := relayOpts("", testRequestID, false)

	goOut := runLegacyChatBackend(t, body, options, false)
	rustOut := runLegacyChatBackend(t, body, options, true)
	requireLegacyChatRustSuccess(t, goOut)
	requireLegacyChatRustSuccess(t, rustOut)
	// As with mapping, a normalization-only Rust rewrite preserves source
	// member order while the Go oracle re-marshals and sorts. The JSON value
	// and normalized content must stay exact. A byte-identical rewrite is a
	// documented body-format gap, not a conversion gap.
	if !bytes.Equal(rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes()) {
		requireLegacyChatJSONEqual(t, rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes())
	}
	requireLegacyChatRustPair(t, rustOut.operations)
}

func TestLegacyChatRustNonStreamRestoresTypedOccurrences(t *testing.T) {
	quoted := "SYNTHETIC_LEGACY \"quoted\" \\path\\line 中文"
	plain := "SYNTHETIC_LEGACY_PLAIN"
	fixture := newPrivacyWordFixture(t, quoted, plain)
	quotedReplacement := fixture.replacement[quoted]
	plainReplacement := fixture.replacement[plain]
	arguments, err := json.Marshal(map[string]string{"env": quotedReplacement, "keep": "unchanged"})
	if err != nil {
		t.Fatalf("build synthetic arguments: %v", err)
	}
	message := map[string]any{
		"role":              "assistant",
		"content":           plainReplacement + " and " + quotedReplacement,
		"reasoning_content": plainReplacement + " reasoning",
		"refusal":           plainReplacement + " refusal",
		"tool_calls": []any{
			map[string]any{"id": "call-1", "type": "function", "function": map[string]any{"name": "write", "arguments": string(arguments)}},
			map[string]any{"id": "call-2", "type": "function", "function": map[string]any{"name": "opaque", "arguments": `unfinished {"raw":`}},
		},
	}
	payload := map[string]any{
		"id":      "chatcmpl-synthetic",
		"object":  "chat.completion",
		"model":   "synthetic-model",
		"extra":   json.RawMessage("9007199254740993"),
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": "tool_calls"}},
		"usage":   map[string]any{"prompt_tokens": 3, "completion_tokens": 4, "total_tokens": 7},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("build synthetic body: %v", err)
	}
	options := privacyRelayOpts("", testRequestID, false, fixture.restorer)

	goOut := runLegacyChatBackend(t, body, options, false)
	rustOut := runLegacyChatBackend(t, body, options, true)
	requireLegacyChatRustSuccess(t, goOut)
	requireLegacyChatRustSuccess(t, rustOut)

	if !bytes.Equal(rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes()) {
		t.Fatalf("restored typed output differs from the Go oracle:\n rust=%s\n  go=%s", rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes())
	}
	requireLegacyChatRustPair(t, rustOut.operations)

	var decoded struct {
		Extra   json.RawMessage `json:"extra"`
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Refusal          string `json:"refusal"`
				ToolCalls        []struct {
					Function struct {
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rustOut.rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("restored body is not JSON: %v", err)
	}
	if len(decoded.Choices) != 1 || len(decoded.Choices[0].Message.ToolCalls) != 2 {
		t.Fatalf("restored choices/tool calls changed: %d/%d", len(decoded.Choices), len(decoded.Choices[0].Message.ToolCalls))
	}
	if got, want := decoded.Choices[0].Message.Content, plain+" and "+quoted; got != want {
		t.Fatalf("restored content differs (%d bytes, want %d)", len(got), len(want))
	}
	if got, want := decoded.Choices[0].Message.ReasoningContent, plain+" reasoning"; got != want {
		t.Fatalf("restored reasoning differs (%d bytes, want %d)", len(got), len(want))
	}
	if got, want := decoded.Choices[0].Message.ToolCalls[0].Function.Arguments, string(mustMarshalRestoredArguments(t, quoted)); got != want {
		t.Fatalf("restored arguments differ: %q", got)
	}
	if decoded.Choices[0].Message.ToolCalls[1].Function.Arguments != `unfinished {"raw":` {
		t.Fatalf("opaque arguments changed: %q", decoded.Choices[0].Message.ToolCalls[1].Function.Arguments)
	}
	if decoded.Choices[0].Message.Refusal != plainReplacement+" refusal" {
		t.Fatalf("refusal restoration policy changed: %q", decoded.Choices[0].Message.Refusal)
	}
	if string(decoded.Extra) != "9007199254740993" {
		t.Fatalf("untouched number changed: %s", decoded.Extra)
	}
	bodyWithoutRefusal := bytes.ReplaceAll(rustOut.rec.Body.Bytes(), []byte(plainReplacement+" refusal"), nil)
	if bytes.Contains(bodyWithoutRefusal, []byte(plainReplacement)) ||
		bytes.Contains(bodyWithoutRefusal, []byte(quotedReplacement)) {
		t.Fatal("a replacement string survived in a restorable field")
	}
	if !reflect.DeepEqual(rustOut.result.PrivacyRestored, goOut.result.PrivacyRestored) {
		t.Fatalf("restoration counts = %v, want %v", rustOut.result.PrivacyRestored, goOut.result.PrivacyRestored)
	}
	if rustOut.result.PrivacyRestored[plainReplacement] != 2 ||
		rustOut.result.PrivacyRestored[quotedReplacement] != 2 {
		t.Fatalf("restoration counts = %v, want two of each replacement", rustOut.result.PrivacyRestored)
	}
	if decoded.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("finish reason = %q", decoded.Choices[0].FinishReason)
	}
}

func TestLegacyChatRustNonStreamRestoredBytesUnsortedSource(t *testing.T) {
	value := "SYNTHETIC_UNSORTED_RESTORE"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	// Deliberately unsorted source members. A restored body must match the Go
	// oracle's sorted, HTML-escaped re-marshal byte for byte.
	body := []byte(`{"usage":{"total_tokens":7,"prompt_tokens":1},"choices":[{"finish_reason":"stop","message":{"reasoning_content":"` + replacement + ` think","content":"` + replacement + ` text","role":"assistant"},"index":0}],"model":"synthetic-model","id":"chatcmpl-x","object":"chat.completion"}`)
	options := privacyRelayOpts("", testRequestID, false, fixture.restorer)

	goOut := runLegacyChatBackend(t, body, options, false)
	rustOut := runLegacyChatBackend(t, body, options, true)
	requireLegacyChatRustSuccess(t, goOut)
	requireLegacyChatRustSuccess(t, rustOut)
	if !bytes.Equal(rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes()) {
		t.Fatalf("restored unsorted source differs from the Go oracle:\n rust=%s\n  go=%s", rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes())
	}
	requireLegacyChatRustPair(t, rustOut.operations)
	if !bytes.Contains(rustOut.rec.Body.Bytes(), []byte(value+" text")) ||
		!bytes.Contains(rustOut.rec.Body.Bytes(), []byte(value+" think")) {
		t.Fatalf("restored values missing: %s", rustOut.rec.Body.Bytes())
	}
}

func mustMarshalRestoredArguments(t *testing.T, env string) []byte {
	t.Helper()
	value, err := json.Marshal(map[string]string{"env": env, "keep": "unchanged"})
	if err != nil {
		t.Fatalf("build restored arguments: %v", err)
	}
	return value
}

func TestLegacyChatRustNonStreamHTTP200Error(t *testing.T) {
	body := []byte(`{"error":{"message":"synthetic context","type":"invalid_request_error","code":"context_length_exceeded"}}`)
	options := relayOpts("", testRequestID, false)

	goOut := runLegacyChatBackend(t, body, options, false)
	rustOut := runLegacyChatBackend(t, body, options, true)
	if goOut.err == nil || rustOut.err == nil {
		t.Fatalf("HTTP 200 error envelope must fail closed: go=%v rust=%v", goOut.err, rustOut.err)
	}
	if rustOut.result.TerminalState != goOut.result.TerminalState ||
		rustOut.result.ErrorCode != goOut.result.ErrorCode ||
		rustOut.rec.Code != goOut.rec.Code ||
		!bytes.Equal(rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes()) {
		t.Fatalf("HTTP 200 error output differs: rust=(%s,%s,%d,%s) go=(%s,%s,%d,%s)",
			rustOut.result.TerminalState, rustOut.result.ErrorCode, rustOut.rec.Code, rustOut.rec.Body.Bytes(),
			goOut.result.TerminalState, goOut.result.ErrorCode, goOut.rec.Code, goOut.rec.Body.Bytes())
	}
	if rustOut.result.ErrorCode != CodeUpstreamProtocolMismatch {
		t.Fatalf("error code = %s, want %s", rustOut.result.ErrorCode, CodeUpstreamProtocolMismatch)
	}
	if !reflect.DeepEqual(rustOut.result.ChatShape, goOut.result.ChatShape) {
		t.Fatalf("chat shape = %+v, want %+v", rustOut.result.ChatShape, goOut.result.ChatShape)
	}
	if rustOut.result.ChatShape == nil || rustOut.result.ChatShape.Reason != chatShapeReasonErrorField ||
		rustOut.result.ChatShape.Stage != chatShapeStageNonStream || rustOut.result.ChatShape.Field != "error" ||
		!rustOut.result.ChatShape.FieldPresent || rustOut.result.ChatShape.FieldNull {
		t.Fatalf("chat shape did not preserve error-before-shape attribution: %+v", rustOut.result.ChatShape)
	}
	if !reflect.DeepEqual(rustOut.result.Failure, goOut.result.Failure) {
		t.Fatalf("failure evidence = %+v, want %+v", rustOut.result.Failure, goOut.result.Failure)
	}
	requireLegacyChatRustProjectOnly(t, rustOut.operations)
	if bytes.Contains(rustOut.rec.Body.Bytes(), []byte("synthetic context")) {
		t.Fatal("upstream error message leaked downstream")
	}
}

func TestLegacyChatRustNonStreamShapeFailures(t *testing.T) {
	cases := []struct {
		name   string
		field  string
		body   string
		reason string
	}{
		{
			name:   "invalid-json",
			body:   `{"choices":`,
			reason: chatShapeReasonInvalidJSON,
		},
		{
			name:   "content-normalization",
			body:   `{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"image"}]},"finish_reason":"stop"}]}`,
			reason: chatShapeReasonContentInvalid,
		},
		{
			name:   "content-validation",
			body:   `{"choices":[{"index":0,"message":{"role":"assistant","content":5},"finish_reason":"stop"}]}`,
			reason: chatShapeReasonContentInvalid,
		},
		{
			name:   "role-null",
			body:   `{"choices":[{"index":0,"message":{"role":null,"content":"x"},"finish_reason":"stop"}]}`,
			reason: chatShapeReasonRoleInvalid,
		},
		{
			name:  "reasoning-collision",
			field: "reasoning",
			body:  `{"choices":[{"index":0,"message":{"role":"assistant","content":"x","reasoning":"a","reasoning_content":"b"},"finish_reason":"stop"}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := relayOpts(tc.field, testRequestID, false)
			goOut := runLegacyChatBackend(t, []byte(tc.body), options, false)
			rustOut := runLegacyChatBackend(t, []byte(tc.body), options, true)
			if (goOut.err == nil) != (rustOut.err == nil) {
				t.Fatalf("failure presence differs: go=%v rust=%v", goOut.err, rustOut.err)
			}
			if rustOut.result.TerminalState != goOut.result.TerminalState ||
				rustOut.result.ErrorCode != goOut.result.ErrorCode ||
				rustOut.rec.Code != goOut.rec.Code ||
				!bytes.Equal(rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes()) {
				t.Fatalf("shape failure output differs: rust=(%s,%s,%d,%s) go=(%s,%s,%d,%s)",
					rustOut.result.TerminalState, rustOut.result.ErrorCode, rustOut.rec.Code, rustOut.rec.Body.Bytes(),
					goOut.result.TerminalState, goOut.result.ErrorCode, goOut.rec.Code, goOut.rec.Body.Bytes())
			}
			if !reflect.DeepEqual(rustOut.result.ChatShape, goOut.result.ChatShape) {
				t.Fatalf("chat shape = %+v, want %+v", rustOut.result.ChatShape, goOut.result.ChatShape)
			}
			if !reflect.DeepEqual(rustOut.result.Failure, goOut.result.Failure) {
				t.Fatalf("failure evidence = %+v, want %+v", rustOut.result.Failure, goOut.result.Failure)
			}
			if tc.reason != "" && (rustOut.result.ChatShape == nil || rustOut.result.ChatShape.Reason != tc.reason) {
				t.Fatalf("chat shape reason = %+v, want %s", rustOut.result.ChatShape, tc.reason)
			}
			if !bytes.Equal(rustOut.rec.Body.Bytes(), goOut.rec.Body.Bytes()) {
				t.Fatal("shape failure body differs")
			}
			requireLegacyChatRustProjectOnly(t, rustOut.operations)
		})
	}
}
