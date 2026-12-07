package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"sluice/internal/protocol"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

// The legacy Chat adapter tests drive the real Relay path, which now selects
// the linked Rust projection/render pair for every Chat-to-Chat non-stream
// response. They assert the exact client bytes and the typed observations
// directly rather than comparing two backends.

type legacyChatRustOutcome struct {
	result RelayResult
	rec    *httptest.ResponseRecorder
	err    error
}

func runLegacyChatBackend(t *testing.T, body []byte, options RelayOptions) legacyChatRustOutcome {
	t.Helper()
	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, jsonResponse(body), options)
	return legacyChatRustOutcome{result: result, rec: rec, err: err}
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

func TestLegacyChatRustNonStreamExactBody(t *testing.T) {
	body := wireFixture(t, "go/nonstream-response.json")
	options := relayOpts("", testRequestID, false)

	out := runLegacyChatBackend(t, body, options)
	requireLegacyChatRustSuccess(t, out)

	if !bytes.Equal(out.rec.Body.Bytes(), body) {
		t.Fatalf("Chat path changed the exact upstream bytes:\n got %q\nwant %q", out.rec.Body.Bytes(), body)
	}
	var fixtureModel struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &fixtureModel); err != nil {
		t.Fatalf("decode fixture model: %v", err)
	}
	if out.result.ResponseModel == nil || out.result.ResponseModel.ReturnedModel != fixtureModel.Model ||
		out.result.ResponseModel.Invalid || out.result.ResponseModel.ConflictingModel != "" {
		t.Fatalf("model observation = %+v, want %q", out.result.ResponseModel, fixtureModel.Model)
	}
	wantUsage := usage.NormalizeNative(protocol.OpenAIChat, body)
	if out.result.Usage == nil || !reflect.DeepEqual(*out.result.Usage, wantUsage) {
		t.Fatalf("usage observation = %+v, want %+v", out.result.Usage, wantUsage)
	}
	if out.result.FinishReason == nil || *out.result.FinishReason != "stop" {
		t.Fatalf("finish observation = %v", out.result.FinishReason)
	}
	if out.result.Recovery != upstream.VerifiedSuccessEvidence() ||
		out.result.BytesForwarded != int64(len(body)) || !out.result.BusinessSuccess {
		t.Fatalf("observations = recovery %+v bytes=%d success=%t",
			out.result.Recovery, out.result.BytesForwarded, out.result.BusinessSuccess)
	}
	wantRawUsage := extractUsage(body)
	if wantRawUsage == nil || !bytes.Equal(out.result.RawUsage, wantRawUsage) {
		t.Fatalf("raw usage = %s, want the exact source token %s", out.result.RawUsage, wantRawUsage)
	}
}

func TestLegacyChatRustNonStreamNormalizationAndMapping(t *testing.T) {
	body := []byte(`{"id":"chatcmpl-synthetic","object":"chat.completion","model":"synthetic-model","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"a<b&c"}],"reasoning":"think"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	options := relayOpts("reasoning", testRequestID, false)

	out := runLegacyChatBackend(t, body, options)
	requireLegacyChatRustSuccess(t, out)

	if bytes.Contains(out.rec.Body.Bytes(), []byte(`"reasoning":`)) {
		t.Fatalf("configured reasoning alias leaked downstream: %s", out.rec.Body.Bytes())
	}
	if !bytes.Contains(out.rec.Body.Bytes(), []byte(`"reasoning_content":"think"`)) {
		t.Fatalf("reasoning was not mapped to the local member: %s", out.rec.Body.Bytes())
	}
	var decoded struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out.rec.Body.Bytes(), &decoded); err != nil || len(decoded.Choices) != 1 {
		t.Fatalf("normalized body is not one chat choice: %v", err)
	}
	if decoded.Choices[0].Message.Content != "a<b&c" {
		t.Fatalf("normalized content = %q", decoded.Choices[0].Message.Content)
	}
	if !bytes.Equal(out.result.RawUsage, json.RawMessage(`{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}`)) {
		t.Fatalf("raw usage = %s", out.result.RawUsage)
	}
}

func TestLegacyChatRustNonStreamReasoningCollisionPreservesModel(t *testing.T) {
	body := []byte(`{"model":"wire-model","choices":[{"index":0,"message":{"role":"assistant","content":"x","reasoning":"a","reasoning_content":"b"},"finish_reason":"stop"}]}`)
	options := relayOpts("reasoning", testRequestID, false)

	out := runLegacyChatBackend(t, body, options)
	if out.err == nil || out.result.TerminalState != TerminalFailed ||
		out.result.ErrorCode != CodeTransformFailed || out.rec.Code == http.StatusOK {
		t.Fatalf("collision output = (%v,%s,%s,%d)",
			out.err, out.result.TerminalState, out.result.ErrorCode, out.rec.Code)
	}
	if out.result.ResponseModel == nil || out.result.ResponseModel.ReturnedModel != "wire-model" ||
		out.result.ResponseModel.Invalid || out.result.ResponseModel.ConflictingModel != "" {
		t.Fatalf("collision model observation = %+v", out.result.ResponseModel)
	}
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
			out := runLegacyChatBackend(t, body, options)
			requireLegacyChatRustSuccess(t, out)
			if !bytes.Equal(out.rec.Body.Bytes(), body) {
				t.Fatalf("usage-state output changed: got %s want %s", out.rec.Body.Bytes(), body)
			}
			want := usage.NormalizeNative(protocol.OpenAIChat, body)
			if out.result.Usage == nil || !reflect.DeepEqual(*out.result.Usage, want) {
				t.Fatalf("typed usage = %+v, want %+v", out.result.Usage, want)
			}
			if out.result.Usage.State != tc.state {
				t.Fatalf("usage state = %+v, want %s", out.result.Usage, tc.state)
			}
			if wantRaw := extractUsage(body); !bytes.Equal(out.result.RawUsage, wantRaw) {
				t.Fatalf("raw usage = %s, want %s", out.result.RawUsage, wantRaw)
			}
		})
	}
}

func TestLegacyChatRustNonStreamNormalizationBytes(t *testing.T) {
	body := []byte(`{"id":"chatcmpl-synthetic","object":"chat.completion","model":"synthetic-model","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"a<b&c"}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	options := relayOpts("", testRequestID, false)

	out := runLegacyChatBackend(t, body, options)
	requireLegacyChatRustSuccess(t, out)
	if !bytes.Contains(out.rec.Body.Bytes(), []byte(`"content":"a<b&c"`)) {
		t.Fatalf("normalization lost content: %s", out.rec.Body.Bytes())
	}
	if bytes.Contains(out.rec.Body.Bytes(), []byte(`"type":"text"`)) {
		t.Fatalf("normalization left a content-part array: %s", out.rec.Body.Bytes())
	}
	if wantRaw := extractUsage(body); !bytes.Equal(out.result.RawUsage, wantRaw) {
		t.Fatalf("raw usage = %s, want %s", out.result.RawUsage, wantRaw)
	}
}

func TestLegacyChatRustNonStreamRawUsageMatchesFrozenRepresentation(t *testing.T) {
	// The frozen Go relay extracted usage after content-part normalization and
	// before the reasoning mapping. Normalization re-encodes raw values without
	// HTML escaping, so the observation is compact but keeps member order,
	// literal <, > and &, and the exact number token. The other stages observe
	// the source token unchanged.
	for _, tc := range []struct {
		name     string
		field    string
		body     string
		want     string
		wantBody bool
	}{
		{
			name: "normalized",
			body: `{"id":"chatcmpl-synthetic","object":"chat.completion","model":"synthetic-model","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"a"}]},"finish_reason":"stop"}],"usage": { "z": 1, "prompt_tokens": 2, "completion_tokens": 3, "note": "a<b&c", "large": 9007199254740993 }}`,
			want: `{"z":1,"prompt_tokens":2,"completion_tokens":3,"note":"a<b&c","large":9007199254740993}`,
		},
		{
			name:  "mapping-only",
			field: "reasoning",
			body:  `{"model":"synthetic-model","choices":[{"index":0,"message":{"role":"assistant","content":"x","reasoning":"a"},"finish_reason":"stop"}],"usage": { "prompt_tokens": 2 }}`,
			want:  `{ "prompt_tokens": 2 }`,
		},
		{
			name:     "unchanged",
			body:     `{"model":"synthetic-model","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}],"usage": { "prompt_tokens": 2 }}`,
			want:     `{ "prompt_tokens": 2 }`,
			wantBody: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			out := runLegacyChatBackend(t, body, relayOpts(tc.field, testRequestID, false))
			requireLegacyChatRustSuccess(t, out)
			if string(out.result.RawUsage) != tc.want {
				t.Fatalf("raw usage = %s, want %s", out.result.RawUsage, tc.want)
			}
			if tc.wantBody && !bytes.Equal(out.rec.Body.Bytes(), body) {
				t.Fatalf("unchanged output differs: got %s want %s", out.rec.Body.Bytes(), body)
			}
			if bytes.Contains(out.rec.Body.Bytes(), []byte(`\u003c`)) || bytes.Contains(out.rec.Body.Bytes(), []byte(`\u003e`)) {
				t.Fatalf("normalization HTML-escaped the body: %s", out.rec.Body.Bytes())
			}
		})
	}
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

	out := runLegacyChatBackend(t, body, options)
	requireLegacyChatRustSuccess(t, out)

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
	if err := json.Unmarshal(out.rec.Body.Bytes(), &decoded); err != nil {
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
	bodyWithoutRefusal := bytes.ReplaceAll(out.rec.Body.Bytes(), []byte(plainReplacement+" refusal"), nil)
	if bytes.Contains(bodyWithoutRefusal, []byte(plainReplacement)) ||
		bytes.Contains(bodyWithoutRefusal, []byte(quotedReplacement)) {
		t.Fatal("a replacement string survived in a restorable field")
	}
	if out.result.PrivacyRestored[plainReplacement] != 2 ||
		out.result.PrivacyRestored[quotedReplacement] != 2 {
		t.Fatalf("restoration counts = %v, want two of each replacement", out.result.PrivacyRestored)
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

	out := runLegacyChatBackend(t, body, options)
	requireLegacyChatRustSuccess(t, out)
	if !bytes.Contains(out.rec.Body.Bytes(), []byte(value+" text")) ||
		!bytes.Contains(out.rec.Body.Bytes(), []byte(value+" think")) {
		t.Fatalf("restored values missing: %s", out.rec.Body.Bytes())
	}
	if out.result.RawUsage == nil || !bytes.Contains(out.result.RawUsage, []byte(`"total_tokens":7`)) {
		t.Fatalf("raw usage = %s", out.result.RawUsage)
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

	out := runLegacyChatBackend(t, body, options)
	if out.err == nil {
		t.Fatal("HTTP 200 error envelope was accepted")
	}
	if out.result.TerminalState != TerminalFailed ||
		out.result.ErrorCode != CodeUpstreamProtocolMismatch ||
		out.rec.Code != http.StatusBadGateway {
		t.Fatalf("HTTP 200 error output = (%s,%s,%d)", out.result.TerminalState, out.result.ErrorCode, out.rec.Code)
	}
	if out.result.ErrorCode != CodeUpstreamProtocolMismatch {
		t.Fatalf("error code = %s, want %s", out.result.ErrorCode, CodeUpstreamProtocolMismatch)
	}
	if out.result.ChatShape == nil || out.result.ChatShape.Reason != chatShapeReasonErrorField ||
		out.result.ChatShape.Stage != chatShapeStageNonStream || out.result.ChatShape.Field != "error" ||
		!out.result.ChatShape.FieldPresent || out.result.ChatShape.FieldNull {
		t.Fatalf("chat shape did not preserve error-before-shape attribution: %+v", out.result.ChatShape)
	}
	wantFailure := upstream.Failure{Class: upstream.FailureContext, Evidence: upstream.EvidenceChatProtocol}
	if out.result.Failure != wantFailure {
		t.Fatalf("HTTP 200 body evidence = %+v, want %+v", out.result.Failure, wantFailure)
	}
	if bytes.Contains(out.rec.Body.Bytes(), []byte("synthetic context")) {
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
			out := runLegacyChatBackend(t, []byte(tc.body), options)
			if out.err == nil || out.result.TerminalState != TerminalFailed || out.rec.Code == http.StatusOK {
				t.Fatalf("shape failure output = (%v,%s,%d)", out.err, out.result.TerminalState, out.rec.Code)
			}
			if tc.reason != "" && (out.result.ChatShape == nil || out.result.ChatShape.Reason != tc.reason) {
				t.Fatalf("chat shape reason = %+v, want %s", out.result.ChatShape, tc.reason)
			}
			if out.result.Failure != (upstream.Failure{}) {
				t.Fatalf("shape failure invented evidence: %+v", out.result.Failure)
			}
		})
	}
}
