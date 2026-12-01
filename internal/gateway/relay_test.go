package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/upstream"
)

const (
	relaySentinelContent = "TEST_ONLY_RELAY_CONTENT_SENTINEL"
	// testRequestID is the already-created local request ID T09 would supply.
	testRequestID = "req-synthetic-0001"
)

func wireFixture(t *testing.T, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "tests", "fixtures", "wire", rel))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func sseResponse(body []byte) *http.Response {
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func jsonResponse(body []byte) *http.Response {
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

// relayOpts builds the frozen relay options for a direct happy-path call.
func relayOpts(field, requestID string, expectedStream bool, reasoningField ...string) RelayOptions {
	options := RelayOptions{ReasoningField: field, RequestID: requestID, ExpectedStream: expectedStream}
	if len(reasoningField) > 0 {
		options.ReasoningField = reasoningField[0]
	}
	options.RedactError = func(s string) string { return strings.ReplaceAll(s, relaySentinelContent, "[redacted]") }
	return options
}

func relayOK(t *testing.T, resp *http.Response, field, requestID string, expectedStream bool, reasoningField ...string) (RelayResult, *httptest.ResponseRecorder) {
	t.Helper()
	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, resp, relayOpts(field, requestID, expectedStream, reasoningField...))
	if err != nil {
		t.Fatalf("relay failed: %v", err)
	}
	if result.TerminalState != TerminalCompleted {
		t.Fatalf("terminal = %s, want completed", result.TerminalState)
	}
	return result, rec
}

func downstreamEvents(t *testing.T, data []byte) []Event {
	t.Helper()
	events, err := ParseSSE(bytes.NewReader(data), MaxSSEEventBytes)
	if err != nil {
		t.Fatalf("parse downstream: %v", err)
	}
	return events
}

func deltaObjects(t *testing.T, data []byte) []map[string]json.RawMessage {
	t.Helper()
	var out []map[string]json.RawMessage
	for _, ev := range downstreamEvents(t, data) {
		if len(ev.Data) == 0 || ev.Data[0] != '{' {
			continue
		}
		var top struct {
			Choices []struct {
				Delta map[string]json.RawMessage `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(ev.Data, &top); err != nil {
			continue
		}
		for _, choice := range top.Choices {
			if choice.Delta != nil {
				out = append(out, choice.Delta)
			}
		}
	}
	return out
}

func TestRelayGoStreamIsBytePreserving(t *testing.T) {
	raw := wireFixture(t, "go/stream-response.sse")
	result, rec := relayOK(t, sseResponse(raw), "", testRequestID, true)

	if !bytes.Equal(rec.Body.Bytes(), raw) {
		t.Fatalf("Go profile must forward bytes unchanged:\n got %q\nwant %q", rec.Body.Bytes(), raw)
	}
	if result.BytesForwarded != int64(len(raw)) {
		t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, len(raw))
	}
	if result.CommitState != CommitYes {
		t.Fatalf("commit state = %s, want yes", result.CommitState)
	}
	if result.FirstByteAt == nil {
		t.Fatal("FirstByteAt must be set after the first upstream body byte")
	}
	if result.RawUsage == nil || !bytes.Contains(result.RawUsage, []byte(`"prompt_tokens":18`)) {
		t.Fatalf("raw usage not extracted: %s", result.RawUsage)
	}
	if strings.Contains(fmt.Sprint(result), relaySentinelContent) {
		t.Fatal("RelayResult retained response content")
	}
}

func TestRelaySyntheticStreamMapsOpenRouterReasoning(t *testing.T) {
	raw := wireFixture(t, "synthetic-stream.sse")
	result, rec := relayOK(t, sseResponse(raw), "reasoning", testRequestID, true)
	out := rec.Body.Bytes()

	if bytes.Contains(out, []byte(`"reasoning":`)) {
		t.Fatal("upstream reasoning field leaked downstream")
	}
	if !bytes.Contains(out, []byte(`"reasoning_content":"synthetic reasoning"`)) {
		t.Fatal("reasoning text was not mapped to reasoning_content")
	}
	if !bytes.Contains(out, []byte(`"signature":"synthetic-signature"`)) {
		t.Fatal("reasoning_details were not preserved")
	}
	// A frame carrying event name/id must keep them when it is re-encoded.
	if !bytes.Contains(out, []byte("event: reasoning\nid: 7\n")) {
		t.Fatalf("event name/id lost during re-encode:\n%s", out)
	}
	// The comment frame and no-rewrite frames stay byte-identical.
	if !bytes.HasPrefix(out, []byte(": synthetic keep-alive comment\n\n")) {
		t.Fatalf("comment frame not forwarded first:\n%q", out[:min(64, len(out))])
	}
	if !bytes.Contains(out, []byte(`"arguments":"{\"a\":1,"`)) ||
		!bytes.Contains(out, []byte(`"arguments":"\"b\":2}"`)) {
		t.Fatal("tool argument fragments were not preserved")
	}

	deltas := deltaObjects(t, out)
	var reasoningText, content string
	var fragments []string
	for _, delta := range deltas {
		if v, ok := delta["reasoning_content"]; ok {
			json.Unmarshal(v, &reasoningText)
		}
		if v, ok := delta["content"]; ok {
			json.Unmarshal(v, &content)
		}
		var calls []struct {
			Function struct {
				Arguments string `json:"arguments"`
			} `json:"function"`
		}
		if v, ok := delta["tool_calls"]; ok {
			json.Unmarshal(v, &calls)
			for _, call := range calls {
				if call.Function.Arguments != "" {
					fragments = append(fragments, call.Function.Arguments)
				}
			}
		}
	}
	if reasoningText != "synthetic reasoning" {
		t.Fatalf("reasoning_content = %q", reasoningText)
	}
	if strings.Contains(content, "synthetic reasoning") {
		t.Fatal("reasoning text leaked into content")
	}
	if !bytes.Contains(out, []byte(`"usage":{"prompt_tokens":9`)) ||
		result.RawUsage == nil || !bytes.Contains(result.RawUsage, []byte(`"total_tokens":12`)) {
		t.Fatalf("multiline usage event not preserved/extracted: %s", result.RawUsage)
	}
	if len(fragments) != 2 || fragments[0] != `{"a":1,` || fragments[1] != `"b":2}` {
		t.Fatalf("tool fragment order/values changed: %q", fragments)
	}
}

func TestRelayOpenRouterReasoningNeverEntersContent(t *testing.T) {
	raw := wireFixture(t, "openrouter/reasoning-response.sse")
	_, rec := relayOK(t, sseResponse(raw), "reasoning", testRequestID, true)
	out := rec.Body.Bytes()
	if bytes.Contains(out, []byte(`"reasoning":`)) {
		t.Fatal("upstream reasoning field leaked downstream")
	}
	deltas := deltaObjects(t, out)
	var sawReasoning, sawDetails, sawContent bool
	for _, delta := range deltas {
		if v, ok := delta["reasoning_content"]; ok {
			var text string
			json.Unmarshal(v, &text)
			if text == "Two plus two is four." {
				sawReasoning = true
			}
		}
		if v, ok := delta["reasoning_details"]; ok && bytes.Contains(v, []byte("synth-signature")) {
			sawDetails = true
		}
		if v, ok := delta["content"]; ok {
			var text string
			json.Unmarshal(v, &text)
			if text == "4" {
				sawContent = true
			}
			if strings.Contains(text, "four") {
				t.Fatal("reasoning text appeared inside content")
			}
		}
	}
	if !sawReasoning || !sawDetails || !sawContent {
		t.Fatalf("reasoning/details/content not preserved (reasoning=%v details=%v content=%v)", sawReasoning, sawDetails, sawContent)
	}
}

func TestRelayToolFragmentsRemainBytePreservedWithoutReasoning(t *testing.T) {
	raw := wireFixture(t, "openrouter/tool-roundtrip-response-1.sse")
	_, rec := relayOK(t, sseResponse(raw), "", testRequestID, true)
	if !bytes.Equal(rec.Body.Bytes(), raw) {
		t.Fatal("a stream with no reasoning rewrite must stay byte-identical")
	}
}

func TestRelayEmitsDoneOnlyWhenUpstreamSentIt(t *testing.T) {
	raw := wireFixture(t, "go/stream-response.sse")
	_, rec := relayOK(t, sseResponse(raw), "", testRequestID, true)
	if !bytes.HasSuffix(rec.Body.Bytes(), []byte("data: [DONE]\n\n")) {
		t.Fatalf("normal terminal marker not forwarded:\n%q", rec.Body.Bytes())
	}

	cut := bytes.LastIndex(raw, []byte("data: [DONE]"))
	truncated := raw[:cut]
	resp := sseResponse(truncated)
	rec2 := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec2, resp, relayOpts("", testRequestID, true))
	if err == nil {
		t.Fatal("a stream without [DONE] must fail")
	}
	if result.TerminalState != TerminalFailed || result.ErrorCode != CodeStreamTruncated {
		t.Fatalf("terminal = %s/%s, want failed/%s", result.TerminalState, result.ErrorCode, CodeStreamTruncated)
	}
	if bytes.Contains(rec2.Body.Bytes(), []byte("[DONE]")) {
		t.Fatal("relay synthesized [DONE] after truncation")
	}
}

func TestRelayUnterminatedFirstEventFailsBeforeCommit(t *testing.T) {
	resp := sseResponse([]byte(`data: {"choices":[{"index":0,"delta":{"content":"x"}}]}`))
	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, resp, relayOpts("", testRequestID, true))
	if err == nil {
		t.Fatal("unterminated event must fail")
	}
	if result.CommitState != CommitNo {
		t.Fatalf("commit state = %s, want no (nothing was written)", result.CommitState)
	}
	if result.TerminalState != TerminalFailed || result.ErrorCode != CodeStreamTruncated {
		t.Fatalf("terminal = %s/%s", result.TerminalState, result.ErrorCode)
	}
}

func TestRelayCommentCommitsBeforeVisibleContent(t *testing.T) {
	body := []byte(": ping\n\ndata: [DONE]\n\n")
	result, rec := relayOK(t, sseResponse(body), "", testRequestID, true)
	if result.CommitState != CommitYes {
		t.Fatal("comment bytes must mark the response committed")
	}
	if !bytes.HasPrefix(rec.Body.Bytes(), []byte(": ping\n\n")) {
		t.Fatalf("comment not forwarded: %q", rec.Body.Bytes())
	}
}

func TestRelayEventTooLarge(t *testing.T) {
	oversized := "data: " + strings.Repeat("a", MaxSSEEventBytes+1) + "\n\n"

	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, sseResponse([]byte(oversized)), relayOpts("", testRequestID, true))
	if err == nil || result.ErrorCode != CodeSSEEventTooLarge {
		t.Fatalf("err = %v, code = %s", err, result.ErrorCode)
	}
	if result.CommitState != CommitNo {
		t.Fatalf("oversized first event must fail before commit, got %s", result.CommitState)
	}

	rec2 := httptest.NewRecorder()
	body := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"one\"}}]}\n\n" + oversized)
	result2, err := Relay(context.Background(), rec2, sseResponse(body), relayOpts("", testRequestID, true))
	if err == nil || result2.ErrorCode != CodeSSEEventTooLarge {
		t.Fatalf("err = %v, code = %s", err, result2.ErrorCode)
	}
	if result2.CommitState != CommitYes {
		t.Fatalf("a later oversized event is after commit, got %s", result2.CommitState)
	}
}

func TestRelayFirstFrameUpstreamErrorIsSanitized(t *testing.T) {
	body := []byte("data: {\"error\":{\"message\":\"" + relaySentinelContent + "\"}}\n\n")
	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, sseResponse(body), relayOpts("", testRequestID, true))
	if err == nil {
		t.Fatal("upstream error event must fail the relay")
	}
	if result.TerminalState != TerminalFailed || result.ErrorCode != CodeStreamFailed {
		t.Fatalf("terminal = %s/%s, want failed/%s", result.TerminalState, result.ErrorCode, CodeStreamFailed)
	}
	if result.DownstreamStatus != http.StatusBadGateway {
		t.Fatalf("downstream status = %d, want 502", result.DownstreamStatus)
	}
	if result.CommitState != CommitYes {
		t.Fatal("the sanitized local error was written, so the response is committed")
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(relaySentinelContent)) {
		t.Fatal("upstream error payload leaked downstream")
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(CodeStreamFailed)) {
		t.Fatalf("sanitized local error code missing: %s", rec.Body.Bytes())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"request_id":"`+testRequestID+`"`)) {
		t.Fatalf("first-frame SSE error body missing request_id: %s", rec.Body.Bytes())
	}
	var relErr *RelayError
	if !errors.As(err, &relErr) {
		t.Fatalf("err = %v, want *RelayError", err)
	}
	if strings.Contains(relErr.Error(), relaySentinelContent) {
		t.Fatal("relay error reflected upstream error content")
	}
}

func TestRelayErrorFrameAfterValidFramesTerminatesWithoutForwarding(t *testing.T) {
	valid := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"kept\"}}]}\n\n"
	body := []byte(valid + "data: {\"error\":{\"message\":\"" + relaySentinelContent + "\"}}\n\n" + "data: [DONE]\n\n")
	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, sseResponse(body), relayOpts("", testRequestID, true))
	if err == nil {
		t.Fatal("an error frame after valid frames must fail the relay")
	}
	if result.TerminalState != TerminalFailed || result.ErrorCode != CodeStreamFailed {
		t.Fatalf("terminal = %s/%s", result.TerminalState, result.ErrorCode)
	}
	if result.CommitState != CommitYes {
		t.Fatal("the prior valid frame was forwarded, so the response is committed")
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("kept")) {
		t.Fatal("prior valid frame was dropped")
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(relaySentinelContent)) {
		t.Fatal("upstream error payload leaked downstream")
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("[DONE]")) {
		t.Fatal("relay forwarded or synthesized [DONE] after an error frame")
	}
}

func TestRelayMapsNon2xxUpstreamStatusBeforeCommit(t *testing.T) {
	cases := []struct {
		name        string
		upstream    int
		retryAfter  string
		wantStatus  int
		wantCode    string
		wantRetry   string
		wantMessage string
		contentType string
	}{
		{name: "401", upstream: 401, wantStatus: http.StatusUnauthorized, wantCode: CodeUpstreamAuthFailed, wantMessage: "[a] 上游返回 HTTP 401，具体原因未确认", contentType: "application/json"},
		{name: "403", upstream: 403, wantStatus: http.StatusForbidden, wantCode: CodeUpstreamAuthFailed, wantMessage: "[a] 上游返回 HTTP 403，具体原因未确认", contentType: "application/json"},
		{name: "429", upstream: 429, retryAfter: "7", wantStatus: http.StatusTooManyRequests, wantCode: CodeUpstreamRateLimited, wantRetry: "7", wantMessage: "[a] 上游触发速率限制，请稍后重试", contentType: "application/json"},
		{name: "429-invalid-retry", upstream: 429, retryAfter: relaySentinelContent, wantStatus: http.StatusTooManyRequests, wantCode: CodeUpstreamRateLimited, wantRetry: "", wantMessage: "[a] 上游触发速率限制，请稍后重试", contentType: "application/json"},
		{name: "503", upstream: 503, wantStatus: http.StatusBadGateway, wantCode: CodeUpstreamUnavailable, wantMessage: "[a] 上游暂时不可用，请稍后重试", contentType: "application/json"},
		{name: "401-sse", upstream: 401, wantStatus: http.StatusUnauthorized, wantCode: CodeUpstreamAuthFailed, wantMessage: "[a] 上游返回 HTTP 401，具体原因未确认", contentType: "text/event-stream"},
		{name: "400", upstream: 400, wantStatus: http.StatusBadRequest, wantCode: CodeUpstreamRejected, wantMessage: "[a] 上游拒绝了该请求，请检查请求内容", contentType: "application/json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"error":{"message":"` + relaySentinelContent + `"}}`)
			resp := &http.Response{
				StatusCode: tc.upstream,
				Header:     http.Header{"Content-Type": []string{tc.contentType}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}
			if tc.retryAfter != "" {
				resp.Header.Set("Retry-After", tc.retryAfter)
			}
			rec := httptest.NewRecorder()
			options := hotRelayOptions(true, "reasoning_content")
			options.RedactError = func(s string) string { return strings.ReplaceAll(s, relaySentinelContent, "[redacted]") }
			result, err := Relay(context.Background(), rec, resp, options)
			if err == nil {
				t.Fatal("non-2xx upstream status must fail the relay")
			}
			if result.TerminalState != TerminalFailed || result.ErrorCode != tc.wantCode {
				t.Fatalf("terminal = %s/%s, want failed/%s", result.TerminalState, result.ErrorCode, tc.wantCode)
			}
			if rec.Code != tc.wantStatus {
				t.Fatalf("downstream status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if result.DownstreamStatus != tc.wantStatus {
				t.Fatalf("DownstreamStatus = %d, want %d", result.DownstreamStatus, tc.wantStatus)
			}
			if got := rec.Header().Get("Retry-After"); got != tc.wantRetry {
				t.Fatalf("Retry-After = %q, want %q", got, tc.wantRetry)
			}
			if bytes.Contains(rec.Body.Bytes(), []byte(relaySentinelContent)) {
				t.Fatal("raw upstream error body leaked downstream")
			}
			if strings.Contains(fmt.Sprintf("%+v %v", result, err), relaySentinelContent) || hotClientMessage(t, rec) != tc.wantMessage {
				t.Fatalf("credential retained or client message = %q, want %q", hotClientMessage(t, rec), tc.wantMessage)
			}
			if !bytes.Contains(rec.Body.Bytes(), []byte(tc.wantCode)) {
				t.Fatalf("sanitized code missing from body: %s", rec.Body.Bytes())
			}
			if !bytes.Contains(rec.Body.Bytes(), []byte(`"request_id":"`+testRequestID+`"`)) {
				t.Fatalf("non-2xx sanitized error body missing request_id: %s", rec.Body.Bytes())
			}
			if result.CommitState != CommitYes {
				t.Fatal("the sanitized local error must be committed")
			}
		})
	}
}

// readCountingBody records whether the upstream body was read at all, so a
// protocol-mismatch rejection can prove the raw provider bytes were never
// touched.
type readCountingBody struct {
	reader io.Reader
	reads  atomic.Int64
}

func (b *readCountingBody) Read(p []byte) (int, error) {
	b.reads.Add(1)
	return b.reader.Read(p)
}

func (b *readCountingBody) Close() error { return nil }

// TestRelayProtocolMismatchOnSuccessfulContentType pins the successful-response
// representation contract for both directions. A 2xx body whose media type does
// not match the requested mode is replaced by a bounded local 502; matching
// media types (including parameters such as charset) relay normally.
func TestRelayProtocolMismatchOnSuccessfulContentType(t *testing.T) {
	const sentinel = relaySentinelContent
	cases := []struct {
		name           string
		expectedStream bool
		contentType    string
		body           []byte
		wantMismatch   bool
	}{
		{
			name:           "expected-sse-got-json",
			expectedStream: true,
			contentType:    "application/json",
			body:           []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"` + sentinel + `"},"finish_reason":"stop"}]}`),
			wantMismatch:   true,
		},
		{
			name:           "expected-json-got-sse",
			expectedStream: false,
			contentType:    "text/event-stream",
			body:           []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"" + sentinel + "\"}}]}\n\n"),
			wantMismatch:   true,
		},
		{
			name:           "expected-json-charset-accepted",
			expectedStream: false,
			contentType:    "application/json; charset=utf-8",
			body:           []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":null},"finish_reason":"stop"}]}`),
			wantMismatch:   false,
		},
		{
			name:           "expected-sse-charset-accepted",
			expectedStream: true,
			contentType:    "text/event-stream; charset=utf-8",
			body:           []byte("data: [DONE]\n\n"),
			wantMismatch:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := &readCountingBody{reader: bytes.NewReader(tc.body)}
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{tc.contentType}},
				Body:       body,
			}
			rec := httptest.NewRecorder()
			result, err := Relay(context.Background(), rec, resp, RelayOptions{
				RequestID:      testRequestID,
				ExpectedStream: tc.expectedStream,
			})
			if !tc.wantMismatch {
				if err != nil {
					t.Fatalf("a matching content type must relay: %v", err)
				}
				if result.TerminalState != TerminalCompleted {
					t.Fatalf("terminal = %s/%s, want completed", result.TerminalState, result.ErrorCode)
				}
				return
			}
			if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch {
				t.Fatalf("err = %v, code = %s, want %s", err, result.ErrorCode, CodeUpstreamProtocolMismatch)
			}
			if result.TerminalState != TerminalFailed {
				t.Fatalf("terminal = %s, want failed", result.TerminalState)
			}
			if rec.Code != http.StatusBadGateway || result.DownstreamStatus != http.StatusBadGateway {
				t.Fatalf("downstream status = %d/%d, want 502", rec.Code, result.DownstreamStatus)
			}
			if bytes.Contains(rec.Body.Bytes(), []byte(sentinel)) {
				t.Fatal("raw upstream body leaked downstream")
			}
			if strings.Contains(err.Error(), sentinel) {
				t.Fatal("raw upstream body leaked into the error value")
			}
			if !bytes.Contains(rec.Body.Bytes(), []byte(CodeUpstreamProtocolMismatch)) {
				t.Fatalf("sanitized local error code missing: %s", rec.Body.Bytes())
			}
			if !bytes.Contains(rec.Body.Bytes(), []byte(`"request_id":"`+testRequestID+`"`)) {
				t.Fatalf("sanitized local error body missing request_id: %s", rec.Body.Bytes())
			}
			if got := body.reads.Load(); got != 0 {
				t.Fatalf("raw upstream body was read %d times before rejection", got)
			}
			if result.CommitState != CommitYes {
				t.Fatal("the sanitized local error must be committed")
			}
		})
	}
}

func TestRelaySanitizedErrorsContainSuppliedRequestID(t *testing.T) {
	const otherID = "req-synthetic-0002"
	cases := []struct {
		name string
		id   string
		run  func(id string) (*RelayResult, *httptest.ResponseRecorder)
	}{
		{
			name: "non2xx-401",
			id:   otherID,
			run: func(id string) (*RelayResult, *httptest.ResponseRecorder) {
				resp := &http.Response{
					StatusCode: 401,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader([]byte(`{"error":{"message":"` + relaySentinelContent + `"}}`))),
				}
				rec := httptest.NewRecorder()
				result, _ := Relay(context.Background(), rec, resp, relayOpts("", id, true))
				return &result, rec
			},
		},
		{
			name: "non2xx-503",
			id:   testRequestID,
			run: func(id string) (*RelayResult, *httptest.ResponseRecorder) {
				resp := &http.Response{
					StatusCode: 503,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader([]byte(relaySentinelContent))),
				}
				rec := httptest.NewRecorder()
				result, _ := Relay(context.Background(), rec, resp, relayOpts("", id, true))
				return &result, rec
			},
		},
		{
			name: "first-frame-sse-error",
			id:   otherID,
			run: func(id string) (*RelayResult, *httptest.ResponseRecorder) {
				body := []byte("data: {\"error\":{\"message\":\"" + relaySentinelContent + "\"}}\n\n")
				rec := httptest.NewRecorder()
				result, _ := Relay(context.Background(), rec, sseResponse(body), relayOpts("", id, true))
				return &result, rec
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, rec := tc.run(tc.id)
			want := []byte(`"request_id":"` + tc.id + `"`)
			if !bytes.Contains(rec.Body.Bytes(), want) {
				t.Fatalf("sanitized error body missing %s: %s", want, rec.Body.Bytes())
			}
			if bytes.Contains(rec.Body.Bytes(), []byte(relaySentinelContent)) {
				t.Fatal("upstream payload leaked into a sanitized error body")
			}
			if result.CommitState != CommitYes {
				t.Fatal("the sanitized local error must be committed")
			}
		})
	}
}

func TestRelayRejectsEmptyOrInvalidRequestIDBeforeCommit(t *testing.T) {
	cases := []struct {
		name string
		id   string
	}{
		{name: "empty", id: ""},
		{name: "whitespace", id: "   "},
		{name: "control", id: "req\n1"},
		{name: "too-long", id: strings.Repeat("x", MaxRequestIDBytes+1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			result, err := Relay(context.Background(), rec, sseResponse([]byte("data: [DONE]\n\n")), relayOpts("", tc.id, true))
			if err == nil || result.ErrorCode != CodeInvalidRequestID {
				t.Fatalf("err = %v, code = %s, want %s", err, result.ErrorCode, CodeInvalidRequestID)
			}
			if result.CommitState != CommitNo || rec.Body.Len() != 0 {
				t.Fatal("an invalid request ID must fail before any commit")
			}
			if rec.Header().Get("Content-Type") != "" {
				t.Fatal("an invalid request ID must not write response headers")
			}
		})
	}

	// A request ID exactly at the bound is accepted.
	atLimit := strings.Repeat("x", MaxRequestIDBytes)
	result, rec := relayOK(t, sseResponse([]byte("data: [DONE]\n\n")), "", atLimit, true)
	if result.TerminalState != TerminalCompleted {
		t.Fatalf("boundary request ID rejected: %s", result.ErrorCode)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("data: [DONE]")) {
		t.Fatal("valid request ID did not relay normally")
	}
}

func TestRelayPartialBytesResetIdleAndSetFirstByte(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	resp := sseResponse(nil)
	resp.Body = newObserveBody(pr)
	resultCh := make(chan RelayResult, 1)
	go func() {
		result, _ := relayWith(context.Background(), httptest.NewRecorder(), resp, relayOpts("", testRequestID, true), relayTimeouts{
			write: time.Second,
			idle:  120 * time.Millisecond,
			total: 3 * time.Second,
		})
		resultCh <- result
	}()

	// Bytes arrive in fragments well inside the idle bound but no frame is
	// completed until the final delimiter.
	for _, piece := range []string{
		`data: {"choices":[{"index":0,"del`,
		`ta":{"content":"x`,
		`yz"}}]}`,
	} {
		if _, err := pw.Write([]byte(piece)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(60 * time.Millisecond)
	}
	delimiterSent := time.Now()
	if _, err := pw.Write([]byte("\n\ndata: [DONE]\n\n")); err != nil {
		t.Fatal(err)
	}

	select {
	case result := <-resultCh:
		if result.TerminalState != TerminalCompleted {
			t.Fatalf("terminal = %s/%s, want completed", result.TerminalState, result.ErrorCode)
		}
		if result.FirstByteAt == nil {
			t.Fatal("FirstByteAt must be set from partial bytes, before the frame delimiter")
		}
		if !result.FirstByteAt.Before(delimiterSent) {
			t.Fatal("FirstByteAt was recorded after the delimiter, not on the first received bytes")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("relay did not complete")
	}
}

// TestRelayFirstSemanticAtForStreamingShapes proves the semantic TTFT marker is
// set only by the first non-empty content or profile reasoning delta. Comments,
// role-only frames, usage-only frames, empty strings, reasoning_details and
// empty tool-call metadata never count; generated tool names/arguments do.
func TestRelayFirstSemanticAtForStreamingShapes(t *testing.T) {
	cases := []struct {
		name         string
		field        string
		event        string
		wantSemantic bool
	}{
		{"comment only", "", ": keep-alive\n\n", false},
		{"role only delta", "", `data: {"choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n\n", false},
		{"usage only event", "", `data: {"choices":[],"usage":{"prompt_tokens":1}}` + "\n\n", false},
		{"non-empty content delta", "", `data: {"choices":[{"index":0,"delta":{"content":"hello"}}]}` + "\n\n", true},
		{"non-empty reasoning delta", "reasoning", `data: {"choices":[{"index":0,"delta":{"reasoning":"why"}}]}` + "\n\n", true},
		{"non-empty reasoning_content delta", "", `data: {"choices":[{"index":0,"delta":{"reasoning_content":"why"}}]}` + "\n\n", true},
		{"empty content and reasoning", "reasoning", `data: {"choices":[{"index":0,"delta":{"content":"","reasoning":""}}]}` + "\n\n", false},
		{"non-string reasoning", "reasoning", `data: {"choices":[{"index":0,"delta":{"reasoning":null}}]}` + "\n\n", false},
		{"tool call arguments only", "", `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"add","arguments":"{\"a\":1}"}}]}}]}` + "\n\n", true},
		{"tool name only", "", `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"add","arguments":""}}]}}]}` + "\n\n", true},
		{"tool argument fragment with null name", "", `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":null,"arguments":"{"}}]}}]}` + "\n\n", true},
		{"tool metadata only", "", `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-1","type":"function"}]}}]}` + "\n\n", false},
		{"empty tool strings", "", `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"","arguments":""}}]}}]}` + "\n\n", false},
		{"null tool fields", "", `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":null,"arguments":null}}]}}]}` + "\n\n", false},
		{"reasoning details only", "reasoning", `data: {"choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.text","text":"why"}]}}]}` + "\n\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.event + "data: [DONE]\n\n")
			result, _ := relayOK(t, sseResponse(body), "ignored", testRequestID, true, tc.field)
			if result.FirstByteAt == nil {
				t.Fatal("FirstByteAt must be set for any received upstream body byte")
			}
			if tc.wantSemantic {
				if result.FirstSemanticAt == nil {
					t.Fatal("FirstSemanticAt must be set for semantic output")
				}
			} else if result.FirstSemanticAt != nil {
				t.Fatalf("FirstSemanticAt = %v, want nil", result.FirstSemanticAt)
			}
		})
	}
}

// TestRelayFirstSemanticAtForNonStreamingShapes proves the same semantic rule
// for a complete non-stream response object.
func TestRelayFirstSemanticAtForNonStreamingShapes(t *testing.T) {
	cases := []struct {
		name         string
		field        string
		body         string
		wantSemantic bool
	}{
		{"message content", "", `{"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`, true},
		{"message reasoning mapping", "reasoning", `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning":"why"},"finish_reason":"stop"}]}`, true},
		{"message reasoning_content", "", `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning_content":"why"},"finish_reason":"stop"}]}`, true},
		{"empty message content", "", `{"choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`, false},
		{"message role only", "", `{"choices":[{"index":0,"message":{"role":"assistant","content":null},"finish_reason":"stop"}]}`, false},
		{"empty choices", "", `{"choices":[]}`, false},
		{"tool call arguments only", "", `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"synthetic-call","type":"function","function":{"name":"add","arguments":"{\"a\":1}"}}]},"finish_reason":"tool_calls"}]}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "empty choices" {
				w := httptest.NewRecorder()
				r, err := Relay(context.Background(), w, jsonResponse([]byte(tc.body)), relayOpts("ignored", testRequestID, false))
				if err == nil || w.Code != 502 || r.ErrorCode != CodeUpstreamProtocolMismatch || r.FirstSemanticAt != nil {
					t.Fatal("empty nonstream choices must fail safely without semantic output")
				}
				return
			}
			result, _ := relayOK(t, jsonResponse([]byte(tc.body)), "ignored", testRequestID, false, tc.field)
			if result.FirstByteAt == nil {
				t.Fatal("FirstByteAt must be set after the upstream body is read")
			}
			if tc.wantSemantic {
				if result.FirstSemanticAt == nil {
					t.Fatal("FirstSemanticAt must be set for semantic output")
				}
			} else if result.FirstSemanticAt != nil {
				t.Fatalf("FirstSemanticAt = %v, want nil", result.FirstSemanticAt)
			}
		})
	}
}

// TestRelayStartedAtBeforeRelayIsIncludedInDurationAndTTFT pins the
// response-header wait into the metrics: an explicit StartedAt earlier than the
// Relay call must appear in both the total duration and the semantic TTFT.
func TestRelayStartedAtBeforeRelayIsIncludedInDurationAndTTFT(t *testing.T) {
	const preHeaderWait = 75 * time.Millisecond
	startedAt := time.Now().Add(-preHeaderWait)
	body := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\ndata: [DONE]\n\n")

	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, sseResponse(body), RelayOptions{
		RequestID:      testRequestID,
		ExpectedStream: true,
		StartedAt:      startedAt,
	})
	if err != nil {
		t.Fatalf("relay failed: %v", err)
	}
	if !result.StartedAt.Equal(startedAt) {
		t.Fatalf("StartedAt = %v, want %v", result.StartedAt, startedAt)
	}
	if result.FirstSemanticAt == nil {
		t.Fatal("FirstSemanticAt must be set for the content delta")
	}
	if got := result.FinishedAt.Sub(result.StartedAt); got < preHeaderWait {
		t.Fatalf("duration %v does not include the pre-Relay interval %v", got, preHeaderWait)
	}
	if got := result.FirstSemanticAt.Sub(result.StartedAt); got < preHeaderWait {
		t.Fatalf("TTFT %v does not include the pre-Relay interval %v", got, preHeaderWait)
	}
}

// TestRelayCollisionFailsBeforeCommitWithoutSemanticTTFT proves a mapped field
// plus downstream-field collision fails without forwarding any semantic output,
// so no TTFT may be recorded even though the raw event is semantically eligible.
func TestRelayCollisionFailsBeforeCommitWithoutSemanticTTFT(t *testing.T) {
	body := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"why\",\"reasoning_content\":\"why\"}}]}\n\ndata: [DONE]\n\n")
	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, sseResponse(body), relayOpts("reasoning", testRequestID, true))
	if err == nil || result.ErrorCode != CodeTransformFailed {
		t.Fatalf("err = %v, code = %s, want %s", err, result.ErrorCode, CodeTransformFailed)
	}
	if result.CommitState != CommitYes || rec.Code != 502 || result.DownstreamStatus != 502 {
		t.Fatalf("collision must commit only a local 502: %+v", result)
	}
	if result.FirstByteAt == nil {
		t.Fatal("FirstByteAt must be set after receiving the raw upstream bytes")
	}
	if result.FirstSemanticAt != nil {
		t.Fatalf("FirstSemanticAt = %v, want nil because no semantic output was forwarded", result.FirstSemanticAt)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(CodeTransformFailed)) || bytes.Contains(rec.Body.Bytes(), []byte("why")) || bytes.Contains(rec.Body.Bytes(), []byte("[DONE]")) {
		t.Fatal("a failed transform must not forward the semantic event downstream")
	}
}

// TestRelayNonStreamCollisionFailsBeforeCommitWithoutSemanticTTFT is the
// non-stream counterpart: a remapped-but-colliding message fails before commit
// and records no TTFT.
func TestRelayNonStreamCollisionFailsBeforeCommitWithoutSemanticTTFT(t *testing.T) {
	body := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning":"why","reasoning_content":"why"},"finish_reason":"stop"}]}`)
	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, jsonResponse(body), relayOpts("reasoning", testRequestID, false))
	if err == nil || result.ErrorCode != CodeTransformFailed {
		t.Fatalf("err = %v, code = %s, want %s", err, result.ErrorCode, CodeTransformFailed)
	}
	if result.CommitState != CommitYes || rec.Code != 502 || result.DownstreamStatus != 502 {
		t.Fatalf("collision must commit only a local 502: %+v", result)
	}
	if result.FirstByteAt == nil {
		t.Fatal("FirstByteAt must be set after receiving the raw upstream bytes")
	}
	if result.FirstSemanticAt != nil {
		t.Fatalf("FirstSemanticAt = %v, want nil because no semantic output was forwarded", result.FirstSemanticAt)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(CodeTransformFailed)) || bytes.Contains(rec.Body.Bytes(), []byte("why")) {
		t.Fatal("a failed transform must not forward the semantic response downstream")
	}
}

type semanticSnapshotWriter struct {
	*httptest.ResponseRecorder
	beforeWrite func()
}

func (w *semanticSnapshotWriter) Write(p []byte) (int, error) {
	w.beforeWrite()
	return w.ResponseRecorder.Write(p)
}

// TestRelayFirstSemanticInstantIsFixedBeforeSecondSemanticFrame proves the first
// semantic timestamp is captured once at the first semantic frame and is not
// overwritten by a later semantic frame. Snapshot the marker synchronously at
// the second write: the first write/flush/mark have all completed at that point.
// Pointer AND value equality catch overwrites even at equal clock ticks, without
// assuming that a flush notification runs after the relay records its marker.
func TestRelayFirstSemanticInstantIsFixedBeforeSecondSemanticFrame(t *testing.T) {
	frames := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"one\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"two\"}}]}\n\n" + "data: [DONE]\n\n"
	w := &semanticSnapshotWriter{ResponseRecorder: httptest.NewRecorder()}
	mapping := upstream.ReasoningMapping{UpstreamField: "reasoning_content", LocalField: "reasoning_content"}
	run := &relayRun{
		ctx: context.Background(), w: w, resp: sseResponse([]byte(frames)),
		requestID: testRequestID, expectedStream: true, mapping: mapping,
		t: defaultRelayTimeouts(), committer: newCommitter(w),
	}
	var first *time.Time
	var instant time.Time
	writes := 0
	w.beforeWrite = func() {
		writes++
		if writes == 2 {
			first = run.res.FirstSemanticAt
			if first == nil || first.IsZero() || !w.Flushed {
				t.Fatal("first semantic timestamp must be recorded after forwarding the first frame, before the second write")
			}
			instant = *first
		}
	}
	result, err := run.execute()
	if err != nil || result.TerminalState != TerminalCompleted || writes != 3 || w.Body.String() != frames {
		t.Fatalf("relay did not forward both semantic frames and DONE: result=%+v err=%v writes=%d", result, err, writes)
	}
	if first == nil || result.FirstSemanticAt != first || !result.FirstSemanticAt.Equal(instant) {
		t.Fatalf("first semantic instant was overwritten: got %v, first %v", result.FirstSemanticAt, instant)
	}
}

func TestRelayTransformPreservesCoLocatedFieldsAndCRLF(t *testing.T) {
	body := []byte(": upstream comment\r\n" +
		"retry: 1000\r\n" +
		"x-synthetic-extension: keep\r\n" +
		"event: reasoning\r\n" +
		"id: 11\r\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"why\"}}]}\r\n" +
		"\r\n" +
		"data: [DONE]\r\n\r\n")
	result, rec := relayOK(t, sseResponse(body), "reasoning", testRequestID, true)
	out := rec.Body.Bytes()

	for _, want := range []string{
		": upstream comment\r\n",
		"retry: 1000\r\n",
		"x-synthetic-extension: keep\r\n",
		"event: reasoning\r\n",
		"id: 11\r\n",
	} {
		if !bytes.Contains(out, []byte(want)) {
			t.Fatalf("co-located field lost: %q\n%s", want, out)
		}
	}
	if bytes.Contains(out, []byte(`"reasoning":`)) {
		t.Fatal("upstream reasoning field was not mapped")
	}
	if !bytes.Contains(out, []byte(`"reasoning_content":"why"`)) {
		t.Fatal("reasoning_content missing after transform")
	}
	if bytes.Count(out, []byte("\n")) != bytes.Count(out, []byte("\r\n")) {
		t.Fatalf("original CRLF convention was not preserved:\n%q", out)
	}
	_ = result
}

func TestRelayResponseHeadersAreAllowlisted(t *testing.T) {
	resp := sseResponse([]byte("data: [DONE]\n\n"))
	resp.Header.Set("Authorization", "Bearer "+relaySentinelContent)
	resp.Header.Set("Cookie", "session="+relaySentinelContent)
	resp.Header.Set("Set-Cookie", "session="+relaySentinelContent)
	resp.Header.Set("Connection", "keep-alive")
	resp.Header.Set("Transfer-Encoding", "chunked")
	resp.Header.Set("X-Upstream-Secret", relaySentinelContent)
	resp.Header.Set("Retry-After", "3")
	rec := httptest.NewRecorder()
	if _, err := Relay(context.Background(), rec, resp, relayOpts("", testRequestID, true)); err != nil {
		t.Fatal(err)
	}
	got := rec.Result().Header
	if got.Get("Content-Type") == "" {
		t.Fatal("content-type must be copied")
	}
	if got.Get("Retry-After") != "3" {
		t.Fatal("Retry-After must be copied")
	}
	for _, banned := range []string{"Authorization", "Cookie", "Set-Cookie", "Connection", "Transfer-Encoding", "X-Upstream-Secret"} {
		if got.Get(banned) != "" {
			t.Fatalf("upstream header %s leaked downstream", banned)
		}
	}
}

func TestRelayIgnoredProfileCannotBypassModeBeforeCommit(t *testing.T) {
	resp := sseResponse([]byte("data: [DONE]\n\n"))
	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, resp, relayOpts("", testRequestID, false))
	if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch {
		t.Fatalf("err = %v, code = %s", err, result.ErrorCode)
	}
	if result.CommitState != CommitYes || rec.Code != 502 || result.FirstByteAt != nil || bytes.Contains(rec.Body.Bytes(), []byte("[DONE]")) {
		t.Fatal("ignored profile must not permit a mode mismatch or read upstream bytes")
	}
}

func TestRelayNonStreamGoIsBytePreserving(t *testing.T) {
	raw := wireFixture(t, "go/nonstream-response.json")
	result, rec := relayOK(t, jsonResponse(raw), "", testRequestID, false)
	if !bytes.Equal(rec.Body.Bytes(), raw) {
		t.Fatal("Go non-stream response must be byte-identical")
	}
	if result.RawUsage == nil || !bytes.Contains(result.RawUsage, []byte(`"prompt_tokens": 18`)) {
		t.Fatalf("raw usage not extracted: %s", result.RawUsage)
	}
}

func TestRelayNonStreamTransformsOpenRouterReasoning(t *testing.T) {
	body := []byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","reasoning":"think","reasoning_details":[{"type":"reasoning.text","text":"think","signature":"sig"}],"content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1}}`)
	result, rec := relayOK(t, jsonResponse(body), "reasoning", testRequestID, false)
	var decoded struct {
		Choices []struct {
			Message map[string]json.RawMessage `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("downstream body is not JSON: %v", err)
	}
	message := decoded.Choices[0].Message
	if _, leaked := message["reasoning"]; leaked {
		t.Fatal("upstream reasoning field leaked downstream")
	}
	var text string
	json.Unmarshal(message["reasoning_content"], &text)
	if text != "think" {
		t.Fatalf("reasoning_content = %q", text)
	}
	if !bytes.Contains(message["reasoning_details"], []byte(`"signature":"sig"`)) {
		t.Fatal("reasoning_details not preserved")
	}
	var content string
	json.Unmarshal(message["content"], &content)
	if content != "hello" {
		t.Fatalf("content = %q", content)
	}
	if result.RawUsage == nil || !bytes.Contains(result.RawUsage, []byte(`"prompt_tokens":2`)) {
		t.Fatalf("raw usage = %s", result.RawUsage)
	}
}

func TestRelayNonStreamSizeBoundary(t *testing.T) {
	prefix := `{"choices":[{"index":0,"message":{"role":"assistant","content":"`
	suffix := `"},"finish_reason":"stop"}]}`
	atLimit := io.MultiReader(strings.NewReader(prefix), io.LimitReader(zeroReader{}, MaxNonStreamResponseBytes-int64(len(prefix)+len(suffix))), strings.NewReader(suffix))
	rec := httptest.NewRecorder()
	resp := &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(atLimit),
	}
	result, err := Relay(context.Background(), rec, resp, relayOpts("", testRequestID, false))
	if err != nil {
		t.Fatalf("a response exactly at the limit must pass: %v", err)
	}
	if result.BytesForwarded != MaxNonStreamResponseBytes {
		t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, MaxNonStreamResponseBytes)
	}

	over := io.MultiReader(strings.NewReader(prefix), io.LimitReader(zeroReader{}, MaxNonStreamResponseBytes+1-int64(len(prefix)+len(suffix))), strings.NewReader(suffix))
	rec2 := httptest.NewRecorder()
	resp2 := &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(over),
	}
	result2, err := Relay(context.Background(), rec2, resp2, relayOpts("", testRequestID, false))
	if err == nil || result2.ErrorCode != CodeResponseTooLarge {
		t.Fatalf("err = %v, code = %s", err, result2.ErrorCode)
	}
	if result2.CommitState != CommitNo || rec2.Body.Len() != 0 {
		t.Fatal("oversized non-stream response must fail before commit")
	}
}

// zeroReader yields zeros without allocating the whole response.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = '0'
	}
	return len(p), nil
}

// observeBody records that the upstream body was closed, which must happen
// before a caller releases its concurrency slot.
type observeBody struct {
	r      io.Reader
	closed chan struct{}
	once   sync.Once
	count  atomic.Int64
}

func newObserveBody(r io.Reader) *observeBody {
	return &observeBody{r: r, closed: make(chan struct{})}
}

func (b *observeBody) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *observeBody) Close() error {
	b.count.Add(1)
	b.once.Do(func() { close(b.closed) })
	if closer, ok := b.r.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

func TestRelayClosesUpstreamBeforeSlotRelease(t *testing.T) {
	raw := wireFixture(t, "go/stream-response.sse")
	body := newObserveBody(bytes.NewReader(raw))
	resp := sseResponse(nil)
	resp.Body = body
	limiter := NewLimiter(1)
	if !limiter.TryAcquire() {
		t.Fatal("slot must be available")
	}
	if _, err := Relay(context.Background(), httptest.NewRecorder(), resp, relayOpts("", testRequestID, true)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-body.closed:
	default:
		t.Fatal("upstream body must be closed before Relay returns")
	}
	if body.count.Load() != 1 {
		t.Fatalf("upstream body closed %d times, want 1", body.count.Load())
	}
	limiter.Release()
	if limiter.InFlight() != 0 {
		t.Fatal("slot was not released")
	}
}

type signalRecorder struct {
	*httptest.ResponseRecorder
	wrote chan struct{}
	once  sync.Once
}

func newSignalRecorder() *signalRecorder {
	return &signalRecorder{ResponseRecorder: httptest.NewRecorder(), wrote: make(chan struct{})}
}

func (s *signalRecorder) Write(p []byte) (int, error) {
	n, err := s.ResponseRecorder.Write(p)
	s.once.Do(func() { close(s.wrote) })
	return n, err
}

func TestRelayCancelAfterFirstEventClosesUpstreamWithoutReplay(t *testing.T) {
	pr, pw := io.Pipe()
	var dispatches atomic.Int64
	dispatches.Add(1)
	body := newObserveBody(pr)
	resp := sseResponse(nil)
	resp.Body = body

	ctx, cancel := context.WithCancel(context.Background())
	rec := newSignalRecorder()
	done := make(chan RelayResult, 1)
	var relayErr error
	go func() {
		result, err := Relay(ctx, rec, resp, relayOpts("", testRequestID, true))
		relayErr = err
		done <- result
	}()

	first := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n")
	if _, err := pw.Write(first); err != nil {
		t.Fatal(err)
	}
	select {
	case <-rec.wrote:
	case <-time.After(2 * time.Second):
		t.Fatal("first event never reached downstream")
	}

	cancel()
	var result RelayResult
	select {
	case result = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("relay did not return after cancellation")
	}
	if relayErr == nil || result.TerminalState != TerminalCancelled || result.ErrorCode != CodeCancelled {
		t.Fatalf("terminal = %s/%s err = %v", result.TerminalState, result.ErrorCode, relayErr)
	}
	select {
	case <-body.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream body was not closed")
	}
	if body.count.Load() != 1 {
		t.Fatalf("upstream body closed %d times, want 1", body.count.Load())
	}
	if dispatches.Load() != 1 {
		t.Fatalf("dispatch count = %d, want 1", dispatches.Load())
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("[DONE]")) {
		t.Fatal("relay synthesized [DONE] after cancellation")
	}
	if result.CommitState != CommitYes {
		t.Fatal("the first event was forwarded, so the response is committed")
	}
	pw.Close()

	// A subsequent independent relay must work normally.
	next := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"again\"}}]}\n\ndata: [DONE]\n\n")
	result2, rec2 := relayOK(t, sseResponse(next), "", testRequestID, true)
	if result2.TerminalState != TerminalCompleted || !bytes.Contains(rec2.Body.Bytes(), []byte("again")) {
		t.Fatal("independent relay after cancel did not complete")
	}
}

// failingWriter fails the first write, exercising the after-commit write path.
type failingWriter struct {
	header http.Header
	writes int
}

func (w *failingWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *failingWriter) WriteHeader(int) {}
func (w *failingWriter) Write([]byte) (int, error) {
	w.writes++
	return 0, errors.New("downstream connection lost")
}
func (w *failingWriter) SetWriteDeadline(time.Time) error { return nil }

func TestRelayWriteFailureAfterCommit(t *testing.T) {
	body := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n")
	w := &failingWriter{}
	result, err := Relay(context.Background(), w, sseResponse(body), relayOpts("", testRequestID, true))
	if err == nil || result.ErrorCode != CodeDownstreamWriteFailed {
		t.Fatalf("err = %v, code = %s", err, result.ErrorCode)
	}
	if result.TerminalState != TerminalFailed || result.CommitState != CommitYes {
		t.Fatalf("terminal = %s, commit = %s", result.TerminalState, result.CommitState)
	}
}

// TestRelayFlushesFirstSSEFrameBeforeUpstreamCompletes proves socket-level
// incremental delivery: the client must observe one complete event while the
// fake upstream is still gated before [DONE]. A ResponseRecorder cannot prove
// this, so the relay runs behind a real HTTP server and a real client socket.
func TestRelayFlushesFirstSSEFrameBeforeUpstreamCompletes(t *testing.T) {
	pr, pw := io.Pipe()
	release := make(chan struct{})
	var releaseOnce sync.Once
	openGate := func() { releaseOnce.Do(func() { close(release) }) }

	firstFrame := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first\"}}]}\n\n")
	finalFrame := []byte("data: [DONE]\n\n")

	resultCh := make(chan RelayResult, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := sseResponse(nil)
		resp.Body = pr
		result, _ := Relay(r.Context(), w, resp, relayOpts("", testRequestID, true))
		resultCh <- result
	}))
	// The gate is opened and the pipe closed before the server shuts down so a
	// failed assertion cannot deadlock srv.Close on a live handler.
	t.Cleanup(func() {
		openGate()
		_ = pw.Close()
		srv.Close()
	})

	upstreamWrites := make(chan error, 1)
	go func() {
		if _, err := pw.Write(firstFrame); err != nil {
			upstreamWrites <- err
			return
		}
		<-release
		if _, err := pw.Write(finalFrame); err != nil {
			upstreamWrites <- err
			return
		}
		upstreamWrites <- pw.Close()
	}()

	// The request must return headers and deliver the first complete frame while
	// the upstream is still blocked before [DONE].
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	httpResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("client did not receive the first event before upstream completion: %v", err)
	}
	defer httpResp.Body.Close()

	got := make([]byte, len(firstFrame))
	if _, err := io.ReadFull(httpResp.Body, got); err != nil {
		t.Fatalf("first complete event was not delivered incrementally: %v", err)
	}
	if !bytes.Equal(got, firstFrame) {
		t.Fatalf("first event = %q, want %q", got, firstFrame)
	}
	// Nothing past the release gate has run, so the bytes above could only have
	// arrived because the relay flushed the complete frame.
	select {
	case err := <-upstreamWrites:
		t.Fatalf("upstream finished before the release gate opened: %v", err)
	default:
	}

	openGate()
	rest, err := io.ReadAll(httpResp.Body)
	if err != nil {
		t.Fatalf("reading stream completion: %v", err)
	}
	if !bytes.Equal(rest, finalFrame) {
		t.Fatalf("completion = %q, want the forwarded [DONE] frame", rest)
	}
	if err := <-upstreamWrites; err != nil {
		t.Fatalf("upstream write failed: %v", err)
	}
	select {
	case result := <-resultCh:
		if result.TerminalState != TerminalCompleted {
			t.Fatalf("terminal = %s/%s, want completed", result.TerminalState, result.ErrorCode)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("relay did not report completion")
	}
}

// flushFailingWriter accepts a write but reports the configured flush error, so
// the per-frame flush path is exercised after the write succeeds.
type flushFailingWriter struct {
	header http.Header
	writes int
	err    error
}

func (w *flushFailingWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *flushFailingWriter) WriteHeader(int) {}
func (w *flushFailingWriter) Write(p []byte) (int, error) {
	w.writes++
	return len(p), nil
}
func (w *flushFailingWriter) FlushError() error { return w.err }

// oneFramePerReadBody serves exactly one buffered frame per Read and counts each
// underlying read, so a relay that stops after a failure cannot silently consume
// later frames and a single dispatch can be proven.
type oneFramePerReadBody struct {
	frames [][]byte
	reads  atomic.Int64
}

func (b *oneFramePerReadBody) Read(p []byte) (int, error) {
	b.reads.Add(1)
	if len(b.frames) == 0 {
		return 0, io.EOF
	}
	frame := b.frames[0]
	b.frames = b.frames[1:]
	return copy(p, frame), nil
}

func (b *oneFramePerReadBody) Close() error { return nil }

// TestRelayFlushFailureIsTerminalDownstreamWriteFailure pins that any flush
// error after an accepted write is a terminal downstream write failure, never a
// retry or replay, and that no further upstream frame is read. The unsupported
// case is covered explicitly: a writer that cannot flush at all must fail closed
// rather than silently buffering the event until handler completion.
func TestRelayFlushFailureIsTerminalDownstreamWriteFailure(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "deterministic-error", err: errors.New("downstream flush failed")},
		{name: "not-supported", err: http.ErrNotSupported},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := &oneFramePerReadBody{frames: [][]byte{
				[]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first\"}}]}\n\n"),
				[]byte("data: [DONE]\n\n"),
			}}
			resp := sseResponse(nil)
			resp.Body = body
			w := &flushFailingWriter{err: tc.err}

			result, err := Relay(context.Background(), w, resp, relayOpts("", testRequestID, true))
			if err == nil || result.ErrorCode != CodeDownstreamWriteFailed {
				t.Fatalf("err = %v, code = %s, want %s", err, result.ErrorCode, CodeDownstreamWriteFailed)
			}
			if result.TerminalState != TerminalFailed {
				t.Fatalf("terminal = %s, want failed", result.TerminalState)
			}
			if result.CommitState != CommitYes {
				t.Fatalf("commit = %s, want yes", result.CommitState)
			}
			if got := body.reads.Load(); got != 1 {
				t.Fatalf("upstream dispatch/read count = %d, want 1 (no retry or replay)", got)
			}
			if w.writes != 1 {
				t.Fatalf("downstream writes = %d, want 1", w.writes)
			}
		})
	}
}

// TestRelayFailingDownstreamWriteRecordsNoSemanticTTFT proves the semantic TTFT
// marker is recorded only after the downstream write (and, for a stream, its
// flush) actually succeeds. A writer that fails the first write or flush must
// not leave a TTFT claiming model output was delivered.
func TestRelayFailingDownstreamWriteRecordsNoSemanticTTFT(t *testing.T) {
	cases := []struct {
		name           string
		w              http.ResponseWriter
		resp           *http.Response
		expectedStream bool
	}{
		{
			name:           "stream write failure",
			w:              &failingWriter{},
			resp:           sseResponse([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n")),
			expectedStream: true,
		},
		{
			name:           "stream flush failure",
			w:              &flushFailingWriter{err: errors.New("downstream flush failed")},
			resp:           sseResponse([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n")),
			expectedStream: true,
		},
		{
			name:           "tool stream flush failure",
			w:              &flushFailingWriter{err: errors.New("downstream flush failed")},
			resp:           sseResponse([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"ping\",\"arguments\":\"{}\"}}]}}]}\n\n")),
			expectedStream: true,
		},
		{
			name:           "tool nonstream write failure",
			w:              &failingWriter{},
			resp:           jsonResponse([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"ping","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)),
			expectedStream: false,
		},
		{
			name:           "nonstream write failure",
			w:              &failingWriter{},
			resp:           jsonResponse([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}]}`)),
			expectedStream: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := Relay(context.Background(), tc.w, tc.resp, relayOpts("", testRequestID, tc.expectedStream))
			if err == nil || result.ErrorCode != CodeDownstreamWriteFailed {
				t.Fatalf("err = %v, code = %s, want %s", err, result.ErrorCode, CodeDownstreamWriteFailed)
			}
			if result.TerminalState != TerminalFailed {
				t.Fatalf("terminal = %s, want failed", result.TerminalState)
			}
			if result.FirstSemanticAt != nil {
				t.Fatalf("FirstSemanticAt = %v, want nil because no semantic output reached the client", result.FirstSemanticAt)
			}
		})
	}
}

// slowWriter blocks until the per-write deadline passes.
type slowWriter struct {
	header   http.Header
	mu       sync.Mutex
	deadline time.Time
}

func (w *slowWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *slowWriter) WriteHeader(int) {}
func (w *slowWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	w.deadline = t
	w.mu.Unlock()
	return nil
}
func (w *slowWriter) Write([]byte) (int, error) {
	for {
		w.mu.Lock()
		deadline := w.deadline
		w.mu.Unlock()
		if !deadline.IsZero() && time.Now().After(deadline) {
			return 0, errors.New("write deadline exceeded")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRelaySlowDownstreamWriteDoesNotHang(t *testing.T) {
	body := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n")
	resp := sseResponse(body)
	done := make(chan RelayResult, 1)
	go func() {
		result, _ := relayWith(context.Background(), &slowWriter{}, resp, relayOpts("", testRequestID, true), relayTimeouts{
			write: 50 * time.Millisecond,
			idle:  time.Second,
			total: time.Second,
		})
		done <- result
	}()
	select {
	case result := <-done:
		if result.TerminalState != TerminalFailed {
			t.Fatalf("terminal = %s, want failed", result.TerminalState)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("relay hung on a slow downstream write")
	}
}

func TestRelayIdleAndTotalBounds(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		pr, pw := io.Pipe()
		body := newObserveBody(pr)
		resp := sseResponse(nil)
		resp.Body = body
		done := make(chan RelayResult, 1)
		go func() {
			result, _ := relayWith(context.Background(), httptest.NewRecorder(), resp, relayOpts("", testRequestID, true), relayTimeouts{
				write: time.Second,
				idle:  50 * time.Millisecond,
				total: 2 * time.Second,
			})
			done <- result
		}()
		if _, err := pw.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{}}]}\n\n")); err != nil {
			t.Fatal(err)
		}
		select {
		case result := <-done:
			if result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamTimeout {
				t.Fatalf("terminal = %s/%s", result.TerminalState, result.ErrorCode)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("idle bound never fired")
		}
		pw.Close()
	})

	t.Run("total", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pw.Close()
		body := newObserveBody(pr)
		resp := sseResponse(nil)
		resp.Body = body
		done := make(chan RelayResult, 1)
		go func() {
			result, _ := relayWith(context.Background(), httptest.NewRecorder(), resp, relayOpts("", testRequestID, true), relayTimeouts{
				write: time.Second,
				idle:  time.Second,
				total: 50 * time.Millisecond,
			})
			done <- result
		}()
		select {
		case result := <-done:
			if result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamTimeout {
				t.Fatalf("terminal = %s/%s", result.TerminalState, result.ErrorCode)
			}
			if result.CommitState != CommitNo {
				t.Fatalf("commit = %s, want no", result.CommitState)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("total bound never fired")
		}
	})
}

func TestLimiterBoundsConcurrencyWithoutQueue(t *testing.T) {
	limiter := NewLimiter(MaxConcurrentRequests)
	for i := 0; i < MaxConcurrentRequests; i++ {
		if !limiter.TryAcquire() {
			t.Fatalf("acquire %d failed", i)
		}
	}
	if limiter.TryAcquire() {
		t.Fatal("limiter admitted more than its fixed capacity")
	}
	if limiter.InFlight() != MaxConcurrentRequests {
		t.Fatalf("InFlight = %d", limiter.InFlight())
	}
	limiter.Release()
	if !limiter.TryAcquire() {
		t.Fatal("slot was not reusable after release")
	}
	if !NewLimiter(0).TryAcquire() {
		t.Fatal("zero capacity must default to the fixed maximum")
	}
}
