package integration

// Real-Core coverage for the final dispatch failure envelope. Every case enters
// the production data listener through the frozen T23 fixture, so the body is
// produced by the same admitted request and terminal dispatch path a client
// sees. Assertions read the wire bytes, the fake upstream's actual send
// sequence and the production history projection; no production encoder is
// replaced by a test double.

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

func TestProtocolFinalDispatchErrors(t *testing.T) {
	t.Run("gemini_upstream_400", testFinalDispatchGeminiUpstream400)
	t.Run("gemini_upstream_503", testFinalDispatchGeminiUpstream503)
	t.Run("messages_upstream_400", testFinalDispatchMessagesUpstream400)
	t.Run("ollama_upstream_503", testFinalDispatchOllamaUpstream503)
	t.Run("responses_upstream_400", testFinalDispatchResponsesUpstream400)
	t.Run("gemini_fallback_exhaustion", testFinalDispatchGeminiFallbackExhaustion)
	t.Run("messages_all_cooling", testFinalDispatchMessagesAllCooling)
}

// finalDispatchObject is the decoded top-level JSON object of one terminal
// response. It is intentionally local to this file so the frozen harness and
// matrix helpers keep their existing contracts.
func finalDispatchObject(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("terminal error is not a JSON object: %v body=%s", err, raw)
	}
	return doc
}

func finalDispatchNested(t *testing.T, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("terminal error member is not a JSON object: %v raw=%s", err, raw)
	}
	return doc
}

func finalDispatchString(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("terminal error member is not a string: %v raw=%s", err, raw)
	}
	return value
}

func requireFinalDispatchNoChatCorrelation(t *testing.T, doc map[string]json.RawMessage) {
	t.Helper()
	if requestID, ok := doc["request_id"]; ok {
		t.Fatalf("native terminal error kept the Chat request_id: %s", requestID)
	}
	if errorObject, ok := doc["error"]; ok {
		var nested map[string]json.RawMessage
		if json.Unmarshal(errorObject, &nested) == nil {
			if requestID, ok := nested["request_id"]; ok {
				t.Fatalf("native terminal error kept the nested Chat request_id: %s", requestID)
			}
		}
	}
}

func testFinalDispatchGeminiUpstream400(t *testing.T) {
	f := newProtocolCore(t, protocol.Gemini, protocol.Gemini)
	// A protocol-correct INVALID_ARGUMENT 400 is an ordinary request-shaped
	// 400: it takes the one permitted switch to the backup. The backup repeats
	// the same terminal, so the client sees one envelope after two attempts.
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	const sentinel = "FINAL_GEMINI_400_PRIVATE"
	f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusBadRequest, []byte(
		`{"error":{"code":400,"message":"`+sentinel+`","status":"INVALID_ARGUMENT"}}`)))

	status, header, raw := f.SendClient(t, protocol.Gemini, false, "FINAL-GEMINI-400", protocolTextRequest(protocol.Gemini, false))
	if status != http.StatusBadRequest {
		t.Fatalf("gemini 400 status=%d body=%s", status, raw)
	}
	if header.Get("Content-Type") != "application/json" {
		t.Fatalf("gemini 400 content-type=%q", header.Get("Content-Type"))
	}
	if strings.Contains(string(raw), sentinel) {
		t.Fatalf("gemini 400 leaked the upstream body: %s", raw)
	}
	doc := finalDispatchObject(t, raw)
	requireFinalDispatchNoChatCorrelation(t, doc)
	errorObject, ok := doc["error"]
	if !ok {
		t.Fatalf("gemini 400 has no error object: %s", raw)
	}
	nested := finalDispatchNested(t, errorObject)
	if string(nested["code"]) != "400" {
		t.Fatalf("gemini 400 numeric code=%s body=%s", nested["code"], raw)
	}
	if got := finalDispatchString(t, nested["status"]); got != "INVALID_ARGUMENT" {
		t.Fatalf("gemini 400 status=%q body=%s", got, raw)
	}
	if got := finalDispatchString(t, nested["message"]); got == "" || strings.Contains(got, sentinel) {
		t.Fatalf("gemini 400 message=%q body=%s", got, raw)
	}
	if got := len(f.Upstream.Sends()); got != 2 {
		t.Fatalf("gemini 400 sends=%d want 2", got)
	}
	item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 1)
	if item.AttemptCount != 2 || item.FailoverState != "failed" || item.EffectiveProvider != nil || len(detail.Attempts) != 2 {
		t.Fatalf("gemini 400 projection=%+v attempts=%+v", item, detail.Attempts)
	}
	for i, wantProvider := range []string{"target", "backup"} {
		attempt := detail.Attempts[i]
		if attempt.Provider != wantProvider || attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusBadRequest ||
			attempt.Status != "failed" || attempt.ErrorCode == nil || *attempt.ErrorCode != "upstream_rejected" {
			t.Fatalf("gemini 400 attempt[%d] facts=%+v", i, attempt)
		}
	}
}

func testFinalDispatchGeminiUpstream503(t *testing.T) {
	f := newProtocolCore(t, protocol.Gemini, protocol.Gemini)
	protocolLifecycleRoute(t, f, 1, "target")
	const sentinel = "FINAL_GEMINI_503_PRIVATE"
	f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusServiceUnavailable, []byte(
		`{"error":{"code":503,"message":"`+sentinel+`","status":"UNAVAILABLE"}}`)))

	status, _, raw := f.SendClient(t, protocol.Gemini, false, "FINAL-GEMINI-503", protocolTextRequest(protocol.Gemini, false))
	if status != http.StatusBadGateway {
		t.Fatalf("gemini 503 terminal status=%d body=%s", status, raw)
	}
	if strings.Contains(string(raw), sentinel) {
		t.Fatalf("gemini 503 leaked the upstream body: %s", raw)
	}
	doc := finalDispatchObject(t, raw)
	requireFinalDispatchNoChatCorrelation(t, doc)
	nested := finalDispatchNested(t, doc["error"])
	if string(nested["code"]) != "502" {
		t.Fatalf("gemini 503 numeric code=%s body=%s", nested["code"], raw)
	}
	if got := finalDispatchString(t, nested["status"]); got != "INTERNAL" {
		t.Fatalf("gemini 503 status=%q body=%s", got, raw)
	}
	_, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 1)
	if len(detail.Attempts) != 1 || detail.Attempts[0].UpstreamStatus == nil ||
		*detail.Attempts[0].UpstreamStatus != http.StatusServiceUnavailable {
		t.Fatalf("gemini 503 attempt facts=%+v", detail.Attempts)
	}
}

func testFinalDispatchMessagesUpstream400(t *testing.T) {
	f := newProtocolCore(t, protocol.AnthropicMessages, protocol.AnthropicMessages)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	const sentinel = "FINAL_MESSAGES_400_PRIVATE"
	f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusBadRequest, []byte(
		`{"type":"error","error":{"type":"invalid_request_error","message":"`+sentinel+`"}}`)))

	status, _, raw := f.SendClient(t, protocol.AnthropicMessages, false, "FINAL-MESSAGES-400", protocolTextRequest(protocol.AnthropicMessages, false))
	if status != http.StatusBadRequest {
		t.Fatalf("messages 400 status=%d body=%s", status, raw)
	}
	if strings.Contains(string(raw), sentinel) {
		t.Fatalf("messages 400 leaked the upstream body: %s", raw)
	}
	doc := finalDispatchObject(t, raw)
	requireFinalDispatchNoChatCorrelation(t, doc)
	if got := finalDispatchString(t, doc["type"]); got != "error" {
		t.Fatalf("messages 400 top-level type=%q body=%s", got, raw)
	}
	nested := finalDispatchNested(t, doc["error"])
	if got := finalDispatchString(t, nested["type"]); got != "invalid_request_error" {
		t.Fatalf("messages 400 error type=%q body=%s", got, raw)
	}
	if got := finalDispatchString(t, nested["message"]); got == "" || strings.Contains(got, sentinel) {
		t.Fatalf("messages 400 message=%q body=%s", got, raw)
	}
	if _, ok := nested["code"]; ok {
		t.Fatalf("messages 400 kept a Chat code member: %s", raw)
	}
	if got := len(f.Upstream.Sends()); got != 2 {
		t.Fatalf("messages 400 sends=%d want 2", got)
	}
	item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 1)
	if item.AttemptCount != 2 || item.FailoverState != "failed" || item.EffectiveProvider != nil || len(detail.Attempts) != 2 {
		t.Fatalf("messages 400 projection=%+v attempts=%+v", item, detail.Attempts)
	}
	for i, wantProvider := range []string{"target", "backup"} {
		attempt := detail.Attempts[i]
		if attempt.Provider != wantProvider || attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusBadRequest ||
			attempt.Status != "failed" || attempt.ErrorCode == nil || *attempt.ErrorCode != "upstream_rejected" {
			t.Fatalf("messages 400 attempt[%d] facts=%+v", i, attempt)
		}
	}
}

func testFinalDispatchOllamaUpstream503(t *testing.T) {
	f := newProtocolCore(t, protocol.Ollama, protocol.Ollama)
	protocolLifecycleRoute(t, f, 1, "target")
	const sentinel = "FINAL_OLLAMA_503_PRIVATE"
	f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusServiceUnavailable, []byte(`{"error":"`+sentinel+`"}`)))

	status, _, raw := f.SendClient(t, protocol.Ollama, false, "FINAL-OLLAMA-503", protocolTextRequest(protocol.Ollama, false))
	if status != http.StatusBadGateway {
		t.Fatalf("ollama 503 status=%d body=%s", status, raw)
	}
	doc := finalDispatchObject(t, raw)
	requireFinalDispatchNoChatCorrelation(t, doc)
	if _, ok := doc["code"]; ok {
		t.Fatalf("ollama 503 kept a Chat top-level code: %s", raw)
	}
	message := finalDispatchString(t, doc["error"])
	if message == "" || strings.Contains(message, sentinel) {
		t.Fatalf("ollama 503 error=%q body=%s", message, raw)
	}
}

func testFinalDispatchResponsesUpstream400(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIResponses, protocol.OpenAIResponses)
	protocolLifecycleRoute(t, f, 1, "target")
	const sentinel = "FINAL_RESPONSES_400_PRIVATE"
	f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusBadRequest, []byte(
		`{"error":{"type":"invalid_request_error","message":"`+sentinel+`"}}`)))

	status, _, raw := f.SendClient(t, protocol.OpenAIResponses, false, "FINAL-RESPONSES-400", protocolTextRequest(protocol.OpenAIResponses, false))
	if status != http.StatusBadRequest {
		t.Fatalf("responses 400 status=%d body=%s", status, raw)
	}
	if strings.Contains(string(raw), sentinel) {
		t.Fatalf("responses 400 leaked the upstream body: %s", raw)
	}
	doc := finalDispatchObject(t, raw)
	requireFinalDispatchNoChatCorrelation(t, doc)
	nested := finalDispatchNested(t, doc["error"])
	if got := finalDispatchString(t, nested["type"]); got != "upstream_rejected" {
		t.Fatalf("responses 400 error type=%q body=%s", got, raw)
	}
	if got := finalDispatchString(t, nested["code"]); got != "upstream_rejected" {
		t.Fatalf("responses 400 error code=%q body=%s", got, raw)
	}
	if got := finalDispatchString(t, nested["message"]); got == "" || strings.Contains(got, sentinel) {
		t.Fatalf("responses 400 message=%q body=%s", got, raw)
	}
	if string(nested["param"]) != "null" {
		t.Fatalf("responses 400 param=%s body=%s", nested["param"], raw)
	}
}

func testFinalDispatchGeminiFallbackExhaustion(t *testing.T) {
	f := newProtocolCore(t, protocol.Gemini, protocol.Gemini)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusServiceUnavailable, []byte(
		`{"error":{"code":503,"message":"FINAL_GEMINI_EXHAUSTED_PRIVATE","status":"UNAVAILABLE"}}`)))

	status, _, raw := f.SendClient(t, protocol.Gemini, false, "FINAL-GEMINI-EXHAUSTED", protocolTextRequest(protocol.Gemini, false))
	if status != http.StatusBadGateway {
		t.Fatalf("gemini exhausted status=%d body=%s", status, raw)
	}
	if strings.Contains(string(raw), "FINAL_GEMINI_EXHAUSTED_PRIVATE") {
		t.Fatalf("gemini exhausted leaked the upstream body: %s", raw)
	}
	doc := finalDispatchObject(t, raw)
	requireFinalDispatchNoChatCorrelation(t, doc)
	nested := finalDispatchNested(t, doc["error"])
	if string(nested["code"]) != "502" {
		t.Fatalf("gemini exhausted numeric code=%s body=%s", nested["code"], raw)
	}
	if got := finalDispatchString(t, nested["status"]); got != "INTERNAL" {
		t.Fatalf("gemini exhausted status=%q body=%s", got, raw)
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); !sameStrings(got, []string{"target", "backup"}) {
		t.Fatalf("gemini exhausted sends=%v", got)
	}
	item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 1)
	if item.AttemptCount != 2 || item.FailoverState != "failed" || item.EffectiveProvider != nil || len(detail.Attempts) != 2 {
		t.Fatalf("gemini exhausted projection=%+v attempts=%+v", item, detail.Attempts)
	}
	for i, attempt := range detail.Attempts {
		if attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusServiceUnavailable ||
			attempt.Status != "failed" || attempt.ErrorCode == nil || *attempt.ErrorCode != "upstream_unavailable" {
			t.Fatalf("gemini exhausted attempt[%d]=%+v", i, attempt)
		}
	}
}

func testFinalDispatchMessagesAllCooling(t *testing.T) {
	f := newProtocolCore(t, protocol.AnthropicMessages, protocol.AnthropicMessages)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	const authPrivate = "FINAL_ALL_COOLING_PRIVATE"
	f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusUnauthorized, []byte(
		`{"type":"error","error":{"type":"authentication_error","message":"`+authPrivate+`"}}`)))
	for i := 0; i < 2; i++ {
		status, _, raw := f.SendClient(t, protocol.AnthropicMessages, false, "FINAL-ALL-COOL-WARM-"+strconv.Itoa(i), protocolTextRequest(protocol.AnthropicMessages, false))
		if status != http.StatusUnauthorized {
			t.Fatalf("all-cooling warm-up %d status=%d body=%s", i, status, raw)
		}
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); !sameStrings(got, []string{"target", "backup", "target", "backup"}) {
		t.Fatalf("all-cooling warm-up sends=%v", got)
	}

	status, header, raw := f.SendClient(t, protocol.AnthropicMessages, false, "FINAL-ALL-COOL", protocolTextRequest(protocol.AnthropicMessages, false))
	if status != http.StatusServiceUnavailable {
		t.Fatalf("all-cooling status=%d body=%s", status, raw)
	}
	if seconds, err := strconv.Atoi(header.Get("Retry-After")); err != nil || seconds < 1 || seconds > 300 {
		t.Fatalf("all-cooling Retry-After=%q", header.Get("Retry-After"))
	}
	doc := finalDispatchObject(t, raw)
	requireFinalDispatchNoChatCorrelation(t, doc)
	if got := finalDispatchString(t, doc["type"]); got != "error" {
		t.Fatalf("all-cooling top-level type=%q body=%s", got, raw)
	}
	nested := finalDispatchNested(t, doc["error"])
	if got := finalDispatchString(t, nested["type"]); got != "api_error" {
		t.Fatalf("all-cooling error type=%q body=%s", got, raw)
	}
	if got := finalDispatchString(t, nested["message"]); got == "" || strings.Contains(got, authPrivate) {
		t.Fatalf("all-cooling message=%q body=%s", got, raw)
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); !sameStrings(got, []string{"target", "backup", "target", "backup"}) {
		t.Fatalf("all-cooling sent after zero-dispatch terminal: %v", got)
	}
	item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 3)
	if item.AttemptCount != 0 || item.FailoverState != "all_cooling" || len(detail.Attempts) != 0 {
		t.Fatalf("all-cooling projection=%+v attempts=%+v", item, detail.Attempts)
	}
}
