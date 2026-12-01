package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/privacy"
)

const (
	privacyFixtureSession = "synthetic-gateway-privacy-session"
	privacyFixtureKey     = "synthetic-gateway-privacy-key-0001"
)

// privacyRelayFixture is one real request-local restoration handle produced by
// the privacy engine. It contains synthetic mappings only.
type privacyRelayFixture struct {
	restorer    *privacy.Restorer
	replacement map[string]string
}

// newPrivacyRelayFixture masks one synthetic request body containing every
// value and keeps the resulting Prepared restorer. Values are embedded one per
// message so the masked content is that value's replacement. mutate adjusts the
// saved policy before the request is masked.
func newPrivacyRelayFixture(t *testing.T, mutate func(*privacy.Settings), values ...string) *privacyRelayFixture {
	t.Helper()
	stateDir := filepath.Join(t.TempDir(), "privacy")
	parent := filepath.Dir(stateDir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatalf("create privacy fixture parent: %v", err)
	}
	anchor, err := os.OpenRoot(parent)
	if err != nil {
		t.Fatalf("open privacy fixture anchor: %v", err)
	}
	t.Cleanup(func() { _ = anchor.Close() })
	repo, err := privacy.OpenRepository(stateDir, privacy.RepositoryOptions{DurableAncestor: anchor})
	if err != nil {
		t.Fatalf("open privacy fixture repository: %v", err)
	}
	snapshot := repo.Inspect()
	if !snapshot.Available {
		t.Fatalf("privacy fixture repository unavailable: code=%s", snapshot.ErrorCode)
	}
	settings := snapshot.Settings
	settings.Enabled = true
	if mutate != nil {
		mutate(&settings)
	}
	updated, err := repo.Update(context.Background(), privacy.UpdateRequest{BaseRevision: snapshot.Revision, Settings: settings})
	if err != nil {
		t.Fatalf("save privacy fixture settings: %v", err)
	}
	if !updated.Available {
		t.Fatalf("privacy fixture settings unavailable: code=%s", updated.ErrorCode)
	}
	store, err := privacy.NewTokenStore([]byte(privacyFixtureKey), privacy.DefaultMemoryLimits())
	if err != nil {
		t.Fatalf("new privacy fixture token store: %v", err)
	}
	messages := make([]string, 0, len(values))
	for i, value := range values {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("encode privacy fixture value %d: %v", i, err)
		}
		messages = append(messages, `{"role":"user","content":`+string(encoded)+`}`)
	}
	body := json.RawMessage(`{"model":"synthetic","messages":[` + strings.Join(messages, ",") + `]}`)
	prep, err := privacy.NewEngine(store, nil).MaskJSON(
		context.Background(), repo.Freeze(),
		privacy.Scope{SessionHMAC: privacyFixtureSession}, body, privacy.RequestPriority,
	)
	if err != nil {
		t.Fatalf("mask privacy fixture request with %d value(s): %v", len(values), err)
	}
	t.Cleanup(prep.Close)
	maskedBody, restorer := prep.Body(), prep.Restorer()
	if maskedBody == nil || restorer == nil {
		t.Fatalf("privacy fixture preparation incomplete: body=%t restorer=%t", maskedBody != nil, restorer != nil)
	}
	var masked struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(maskedBody, &masked); err != nil {
		t.Fatalf("decode masked privacy fixture body: %v", err)
	}
	if len(masked.Messages) != len(values) {
		t.Fatalf("masked fixture messages = %d, want %d", len(masked.Messages), len(values))
	}
	fixture := &privacyRelayFixture{restorer: restorer, replacement: make(map[string]string, len(values))}
	for i, value := range values {
		replacement := masked.Messages[i].Content
		if replacement == value || len(replacement) == 0 {
			t.Fatalf("fixture value %d (%d bytes) was not replaced (%d bytes)", i, len(value), len(replacement))
		}
		fixture.replacement[value] = replacement
	}
	return fixture
}

func newPrivacyWordFixture(t *testing.T, values ...string) *privacyRelayFixture {
	t.Helper()
	return newPrivacyRelayFixture(t, func(settings *privacy.Settings) {
		settings.Words = append(append([]string(nil), settings.Words...), values...)
	}, values...)
}

// newPrivacyLongFixture uses one fixed prefix rule, so a single value of an
// arbitrary size is masked and a large expansion can be exercised.
func newPrivacyLongFixture(t *testing.T, prefix string, size int) (*privacyRelayFixture, string) {
	t.Helper()
	original := prefix + strings.Repeat("a", size)
	fixture := newPrivacyRelayFixture(t, func(settings *privacy.Settings) {
		settings.Rules = append(append([]privacy.Rule(nil), settings.Rules...), privacy.Rule{Kind: "PASSWORD", Prefix: prefix})
	}, original)
	return fixture, original
}

// privacyRelayOpts is relayOpts with this request's restoration handle.
func privacyRelayOpts(field, requestID string, stream bool, restorer *privacy.Restorer) RelayOptions {
	options := relayOpts(field, requestID, stream)
	options.PrivacyRestorer = restorer
	return options
}

// privacyStreamFrame builds one synthetic upstream choice-zero SSE frame.
func privacyStreamFrame(t *testing.T, delta map[string]any, finish any) []byte {
	t.Helper()
	payload := map[string]any{
		"id":     "chatcmpl-synthetic",
		"object": "chat.completion.chunk",
		"model":  "synthetic-model",
		"choices": []any{
			map[string]any{"index": 0, "delta": delta, "finish_reason": finish},
		},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("build synthetic stream frame: %v", err)
	}
	return []byte("data: " + string(data) + "\n\n")
}

// privacyUsageCarrierFrame builds one synthetic choice-zero chunk that carries
// usage but no vendor extras, so a test can add usage to a later text frame
// without duplicating a first frame's envelope markers.
func privacyUsageCarrierFrame(t *testing.T, delta map[string]any, usage map[string]any) []byte {
	t.Helper()
	payload := map[string]any{
		"id":      "chatcmpl-synthetic",
		"object":  "chat.completion.chunk",
		"model":   "synthetic-model",
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}},
		"usage":   usage,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("build synthetic usage carrier frame: %v", err)
	}
	return []byte("data: " + string(data) + "\n\n")
}

// privacyUsageFrame builds one synthetic usage-only upstream SSE frame.
func privacyUsageFrame(t *testing.T, usage map[string]any) []byte {
	t.Helper()
	payload := map[string]any{
		"id":      "chatcmpl-synthetic",
		"object":  "chat.completion.chunk",
		"model":   "synthetic-model",
		"choices": []any{},
		"usage":   usage,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("build synthetic usage frame: %v", err)
	}
	return []byte("data: " + string(data) + "\n\n")
}

// privacyToolDelta builds one tool-call delta. metadata controls whether the
// opening id/type/name frame fields are present.
func privacyToolDelta(index int, id, name, arguments string, metadata bool) map[string]any {
	call := map[string]any{"index": index}
	function := map[string]any{}
	if metadata {
		if id != "" {
			call["id"] = id
		}
		call["type"] = "function"
		if name != "" {
			function["name"] = name
		}
	}
	if arguments != "" {
		function["arguments"] = arguments
	}
	call["function"] = function
	return map[string]any{"tool_calls": []any{call}}
}

func privacySSEWire(frames ...[]byte) []byte {
	return bytes.Join(frames, nil)
}

func relayPrivacy(t *testing.T, body []byte, stream bool, options RelayOptions) (RelayResult, *httptest.ResponseRecorder, error) {
	t.Helper()
	resp := jsonResponse(body)
	if stream {
		resp = sseResponse(body)
	}
	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, resp, options)
	return result, rec, err
}

func TestPrivacyRelayOffIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   []byte
		stream bool
		field  string
	}{
		{"go-stream", wireFixture(t, "go/stream-response.sse"), true, ""},
		{"tool-stream", wireFixture(t, "openrouter/tool-roundtrip-response-1.sse"), true, ""},
		{"nonstream", wireFixture(t, "go/nonstream-response.json"), false, ""},
		{"synthetic-stream", wireFixture(t, "synthetic-stream.sse"), true, "reasoning"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, rec, err := relayPrivacy(t, tc.body, tc.stream, relayOpts(tc.field, testRequestID, tc.stream))
			if err != nil || result.TerminalState != TerminalCompleted {
				t.Fatalf("baseline relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
			}
			if tc.field == "" && !bytes.Equal(rec.Body.Bytes(), tc.body) {
				t.Fatalf("nil restorer changed %d wire bytes into %d", len(tc.body), rec.Body.Len())
			}
			if tc.field != "" && !bytes.Contains(rec.Body.Bytes(), []byte(`"reasoning_content":"synthetic reasoning"`)) {
				t.Fatalf("nil restorer changed the reasoning mapping (%d bytes)", rec.Body.Len())
			}
			if len(result.PrivacyRestored) != 0 {
				t.Fatalf("nil restorer reported %d restored replacement(s)", len(result.PrivacyRestored))
			}
			if result.BytesForwarded != int64(rec.Body.Len()) {
				t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, rec.Body.Len())
			}
		})
	}
}

func TestPrivacyRelayNonStreamRestoresPrivacyValues(t *testing.T) {
	quoted := "SYNTHETIC \"quoted\" \\path\\line\n中文 value"
	plain := "SYNTHETIC_CONTENT_ALPHA"
	fixture := newPrivacyWordFixture(t, quoted, plain)
	quotedReplacement := fixture.replacement[quoted]
	plainReplacement := fixture.replacement[plain]
	arguments, err := json.Marshal(map[string]string{"env": quotedReplacement, "keep": "unchanged"})
	if err != nil {
		t.Fatalf("build synthetic arguments: %v", err)
	}
	opaque := `unfinished {"raw":`
	message := map[string]any{
		"role":              "assistant",
		"content":           plainReplacement + " and " + quotedReplacement,
		"reasoning_content": plainReplacement + " reasoning",
		"tool_calls": []any{
			map[string]any{"id": "call-1", "type": "function", "function": map[string]any{"name": "write", "arguments": string(arguments)}},
			map[string]any{"id": "call-2", "type": "function", "function": map[string]any{"name": "opaque", "arguments": opaque}},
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
		t.Fatalf("build synthetic non-stream body: %v", err)
	}

	result, rec, err := relayPrivacy(t, body, false, privacyRelayOpts("", testRequestID, false, fixture.restorer))
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("privacy non-stream relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
	}
	var decoded struct {
		Extra   json.RawMessage `json:"extra"`
		Choices []struct {
			Index   int `json:"index"`
			Message struct {
				Content          json.RawMessage `json:"content"`
				ReasoningContent json.RawMessage `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("downstream non-stream body is not JSON: %v", err)
	}
	if len(decoded.Choices) != 1 || decoded.Choices[0].Index != 0 {
		t.Fatalf("downstream choices = %d", len(decoded.Choices))
	}
	var content, reasoning string
	if err := json.Unmarshal(decoded.Choices[0].Message.Content, &content); err != nil {
		t.Fatalf("downstream content is not a string: %v", err)
	}
	if err := json.Unmarshal(decoded.Choices[0].Message.ReasoningContent, &reasoning); err != nil {
		t.Fatalf("downstream reasoning_content is not a string: %v", err)
	}
	wantContent := plain + " and " + quoted
	if content != wantContent {
		t.Fatalf("restored content is %d bytes, want %d", len(content), len(wantContent))
	}
	wantReasoning := plain + " reasoning"
	if reasoning != wantReasoning {
		t.Fatalf("restored reasoning is %d bytes, want %d", len(reasoning), len(wantReasoning))
	}
	calls := decoded.Choices[0].Message.ToolCalls
	if len(calls) != 2 {
		t.Fatalf("downstream tool calls = %d, want 2", len(calls))
	}
	if !json.Valid([]byte(calls[0].Function.Arguments)) {
		t.Fatalf("restored arguments are not valid inner JSON (%d bytes)", len(calls[0].Function.Arguments))
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("restored arguments did not decode: %v", err)
	}
	if args["env"] != quoted || args["keep"] != "unchanged" {
		t.Fatalf("restored arguments changed: env=%d bytes keep=%d bytes", len(args["env"]), len(args["keep"]))
	}
	if calls[1].Function.Arguments != opaque {
		t.Fatalf("opaque arguments changed: got %d bytes, want %d", len(calls[1].Function.Arguments), len(opaque))
	}
	if string(decoded.Extra) != "9007199254740993" {
		t.Fatalf("untouched number changed: %d bytes", len(decoded.Extra))
	}
	if got := result.PrivacyRestored[plainReplacement]; got != 2 {
		t.Fatalf("restored count for the plain replacement = %d, want 2", got)
	}
	if got := result.PrivacyRestored[quotedReplacement]; got != 2 {
		t.Fatalf("restored count for the quoted replacement = %d, want 2", got)
	}
	if len(result.PrivacyRestored) != 2 {
		t.Fatalf("restored replacement kinds = %d, want 2", len(result.PrivacyRestored))
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(plainReplacement)) || bytes.Contains(rec.Body.Bytes(), []byte(quotedReplacement)) {
		t.Fatal("a replacement string survived downstream")
	}
	if result.BytesForwarded != int64(rec.Body.Len()) {
		t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, rec.Body.Len())
	}
	if result.RawUsage == nil || !bytes.Contains(result.RawUsage, []byte(`"total_tokens":7`)) {
		t.Fatalf("raw usage was not preserved (%d bytes)", len(result.RawUsage))
	}
	if result.FirstSemanticAt == nil {
		t.Fatal("restored semantic output recorded no semantic instant")
	}
	if decoded.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("finish reason = %q", decoded.Choices[0].FinishReason)
	}
}

func TestPrivacyRelayNonStreamOutputBound(t *testing.T) {
	prefix := "SYNTHBIGBOUND"
	fixture, original := newPrivacyLongFixture(t, prefix, 512<<10)
	replacement := fixture.replacement[original]
	// Each replacement expands by the original's size. Repeating it past the
	// fixed 32 MiB restored bound must fail even though the upstream body is
	// small, so the bound is on the restored output rather than the input.
	payload := map[string]any{
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": strings.Repeat(replacement, 66)}, "finish_reason": "stop"}},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("build oversized synthetic body: %v", err)
	}
	if int64(len(body)) > MaxNonStreamResponseBytes {
		t.Fatalf("synthetic upstream body is %d bytes, above the %d-byte upstream bound", len(body), MaxNonStreamResponseBytes)
	}

	result, rec, relayErr := relayPrivacy(t, body, false, privacyRelayOpts("", testRequestID, false, fixture.restorer))
	if relayErr == nil {
		t.Fatal("an expansion above the 32 MiB restored bound must fail")
	}
	if result.TerminalState != TerminalFailed || result.ErrorCode != CodeTransformFailed {
		t.Fatalf("terminal=%s error=%q, want failed/%s", result.TerminalState, result.ErrorCode, CodeTransformFailed)
	}
	if rec.Code != http.StatusBadGateway || result.DownstreamStatus != http.StatusBadGateway || result.CommitState != CommitYes {
		t.Fatalf("status=%d downstream=%d commit=%s", rec.Code, result.DownstreamStatus, result.CommitState)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"code":"transform_failed"`)) {
		t.Fatalf("downstream error body is not the fixed local error (%d bytes)", rec.Body.Len())
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(replacement)) || bytes.Contains(rec.Body.Bytes(), []byte(prefix)) {
		t.Fatal("the oversized expansion leaked upstream content")
	}
	if len(result.PrivacyRestored) != 0 {
		t.Fatalf("failed restoration reported %d restored replacement(s)", len(result.PrivacyRestored))
	}
	if result.BytesForwarded != int64(rec.Body.Len()) {
		t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, rec.Body.Len())
	}
}

func TestPrivacyRelayWireAccounting(t *testing.T) {
	value := "SYNTHETIC_WIRE_ACCOUNTING_01"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]

	t.Run("stream", func(t *testing.T) {
		wire := privacySSEWire(
			privacyStreamFrame(t, map[string]any{"content": "one " + replacement}, nil),
			privacyStreamFrame(t, map[string]any{"content": " two"}, nil),
			privacyUsageFrame(t, map[string]any{"prompt_tokens": 1, "completion_tokens": 2}),
			[]byte("data: [DONE]\n\n"),
		)
		result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("stream relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		if result.BytesForwarded != int64(rec.Body.Len()) {
			t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, rec.Body.Len())
		}
		if result.PrivacyRestored[replacement] != 1 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("stream restored counts = %v", result.PrivacyRestored)
		}
		if result.FirstSemanticAt == nil {
			t.Fatal("restored content recorded no semantic instant")
		}
	})

	t.Run("tool-only", func(t *testing.T) {
		wire := privacySSEWire(
			privacyStreamFrame(t, privacyToolDelta(0, "call-a", "write", replacement, true), nil),
			privacyStreamFrame(t, map[string]any{}, "tool_calls"),
			[]byte("data: [DONE]\n\n"),
		)
		result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("tool-only relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		if result.FirstSemanticAt == nil {
			t.Fatal("delivered tool output recorded no semantic instant")
		}
		if result.BytesForwarded != int64(rec.Body.Len()) {
			t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, rec.Body.Len())
		}
		if result.PrivacyRestored[replacement] != 1 {
			t.Fatalf("tool-only restored count = %d, want 1", result.PrivacyRestored[replacement])
		}
	})

	t.Run("nonstream", func(t *testing.T) {
		payload := map[string]any{
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": replacement}, "finish_reason": "stop"}},
		}
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("build synthetic non-stream body: %v", err)
		}
		result, rec, relayErr := relayPrivacy(t, body, false, privacyRelayOpts("", testRequestID, false, fixture.restorer))
		if relayErr != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("non-stream relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, relayErr)
		}
		if result.BytesForwarded != int64(rec.Body.Len()) {
			t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, rec.Body.Len())
		}
		if result.PrivacyRestored[replacement] != 1 {
			t.Fatalf("non-stream restored count = %d, want 1", result.PrivacyRestored[replacement])
		}
	})
}

func TestPrivacyRelayNonStreamPartialWriteAccounting(t *testing.T) {
	value := "SYNTHETIC_NONSTREAM_PARTIAL_9d3e"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	payload := map[string]any{
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": replacement + strings.Repeat("x", 2048)}, "finish_reason": "stop"}},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("build synthetic non-stream body: %v", err)
	}
	w := &nonStreamPartialWriter{header: make(http.Header), accept: 64}
	result, relayErr := Relay(context.Background(), w, jsonResponse(body), privacyRelayOpts("", testRequestID, false, fixture.restorer))
	if relayErr == nil || result.ErrorCode != CodeDownstreamWriteFailed {
		t.Fatalf("relay error = %v, code = %q, want %s", relayErr, result.ErrorCode, CodeDownstreamWriteFailed)
	}
	if result.TerminalState != TerminalFailed || result.CommitState != CommitYes {
		t.Fatalf("terminal=%s commit=%s", result.TerminalState, result.CommitState)
	}
	if w.accepted != 64 || result.BytesForwarded != 64 {
		t.Fatalf("accepted=%d BytesForwarded=%d, want the 64 bytes the writer accepted", w.accepted, result.BytesForwarded)
	}
	if result.FirstSemanticAt != nil {
		t.Fatal("a failed non-stream write recorded a semantic instant")
	}
	if len(result.PrivacyRestored) != 0 {
		t.Fatalf("a failed non-stream write reported %v", result.PrivacyRestored)
	}
}

// nonStreamPartialWriter accepts a bounded prefix of one write and then fails.
type nonStreamPartialWriter struct {
	header   http.Header
	body     bytes.Buffer
	accept   int
	accepted int
	failed   bool
}

func (w *nonStreamPartialWriter) Header() http.Header { return w.header }
func (w *nonStreamPartialWriter) WriteHeader(int)     {}
func (w *nonStreamPartialWriter) Write(p []byte) (int, error) {
	room := w.accept - w.accepted
	if room <= 0 {
		return 0, errSyntheticNonStreamWrite
	}
	n := len(p)
	if n > room {
		n = room
	}
	w.accepted += n
	w.body.Write(p[:n])
	if n < len(p) {
		return n, errSyntheticNonStreamWrite
	}
	return n, nil
}

var errSyntheticNonStreamWrite = errors.New("downstream connection lost")

func TestPrivacyRelayRejectsUnsupportedChoices(t *testing.T) {
	fixture := newPrivacyWordFixture(t)
	for _, restorer := range []struct {
		name string
		r    *privacy.Restorer
	}{
		{"nil-restorer", nil},
		{"privacy-restorer", fixture.restorer},
	} {
		t.Run(restorer.name, func(t *testing.T) {
			nonZero := `{"choices":[{"index":1,"message":{"role":"assistant","content":"blocked-value"},"finish_reason":"stop"}]}`
			multiple := `{"choices":[{"index":0,"message":{"role":"assistant","content":"kept-value"},"finish_reason":"stop"},{"index":1,"message":{"role":"assistant","content":"blocked-value"},"finish_reason":"stop"}]}`
			for _, tc := range []struct {
				name   string
				body   string
				stream bool
			}{
				{"nonstream-nonzero", nonZero, false},
				{"nonstream-multiple", multiple, false},
				{"stream-nonzero", "data: " + nonZero + "\n\ndata: [DONE]\n\n", true},
				{"stream-multiple", "data: " + multiple + "\n\ndata: [DONE]\n\n", true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					result, rec, err := relayPrivacy(t, []byte(tc.body), tc.stream, privacyRelayOpts("", testRequestID, tc.stream, restorer.r))
					if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamProtocolMismatch {
						t.Fatalf("unsupported choices: terminal=%s error=%q body=%d bytes", result.TerminalState, result.ErrorCode, rec.Body.Len())
					}
					if rec.Code != http.StatusBadGateway || result.DownstreamStatus != http.StatusBadGateway {
						t.Fatalf("status=%d downstream=%d, want a safe 502", rec.Code, result.DownstreamStatus)
					}
					if bytes.Contains(rec.Body.Bytes(), []byte("blocked-value")) || bytes.Contains(rec.Body.Bytes(), []byte("kept-value")) || bytes.Contains(rec.Body.Bytes(), []byte("[DONE]")) {
						t.Fatalf("unsupported choice content escaped (%d bytes)", rec.Body.Len())
					}
				})
			}

			// A valid committed prefix followed by an unsupported choice keeps
			// only the committed bytes, fails, and never fakes DONE.
			valid := privacyStreamFrame(t, map[string]any{"content": "kept-prefix"}, nil)
			wire := privacySSEWire(valid, []byte("data: "+nonZero+"\n\n"), []byte("data: [DONE]\n\n"))
			result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, restorer.r))
			if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamProtocolMismatch {
				t.Fatalf("post-commit unsupported choice: terminal=%s error=%q", result.TerminalState, result.ErrorCode)
			}
			if result.CommitState != CommitYes || rec.Code != http.StatusOK {
				t.Fatalf("post-commit state=%s status=%d, want committed 200", result.CommitState, rec.Code)
			}
			if bytes.Contains(rec.Body.Bytes(), []byte("blocked-value")) || bytes.Contains(rec.Body.Bytes(), []byte("[DONE]")) {
				t.Fatalf("post-commit failure forwarded unapproved bytes (%d)", rec.Body.Len())
			}
			if restorer.r == nil {
				if !bytes.Equal(rec.Body.Bytes(), valid) {
					t.Fatalf("nil restorer lost the committed prefix: %d bytes", rec.Body.Len())
				}
			}
		})
	}
}
