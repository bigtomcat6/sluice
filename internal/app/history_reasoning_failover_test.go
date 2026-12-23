package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

var testOfficialHost = upstreamHost(appOfficialBase)

const (
	responsesHistoryBody = `{"model":"build","stream":false,"input":[` +
		`{"type":"message","role":"user","content":"synthetic"},` +
		`{"type":"reasoning","id":"rs_prior","summary":[{"type":"summary_text","text":"private thought"}],"encrypted_content":"SYNTHETIC_SEALED_REASONING"},` +
		`{"type":"function_call","call_id":"call_1","name":"look","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":"ok"}],` +
		`"include":["reasoning.encrypted_content"],"store":false}`
	responsesInvalidEncrypted = `{"error":{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"synthetic"}}`
	responsesStreamOK         = "event: response.created\n" +
		`data: {"type":"response.created","response":{"id":"resp_stream","object":"response","created_at":1,"status":"in_progress","model":"gpt-5.2","output":[]}}` + "\n\n" +
		"event: response.output_item.added\n" +
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_stream","status":"in_progress","role":"assistant","content":[]}}` + "\n\n" +
		"event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","item_id":"msg_stream","output_index":0,"content_index":0,"delta":"OK"}` + "\n\n" +
		"event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_stream","status":"completed","role":"assistant","content":[{"type":"output_text","text":"OK","annotations":[]}]}}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_stream","object":"response","created_at":1,"status":"completed","model":"gpt-5.2","output":[{"type":"message","id":"msg_stream","status":"completed","role":"assistant","content":[{"type":"output_text","text":"OK","annotations":[]}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}` + "\n\n"
)

type upstreamNet struct {
	mu      sync.Mutex
	targets map[string]*httptest.Server
	calls   map[string]int
	bodies  map[string][]string
	base    http.RoundTripper
}

func newUpstreamNet(t *testing.T) *upstreamNet {
	t.Helper()
	n := &upstreamNet{targets: map[string]*httptest.Server{}, calls: map[string]int{}, bodies: map[string][]string{}, base: &http.Transport{}}
	t.Cleanup(func() {
		for _, server := range n.targets {
			server.Close()
		}
	})
	return n
}

func (n *upstreamNet) serve(host string, handler func(req *http.Request, body []byte) (int, string)) {
	n.serveContent(host, "application/json", handler)
}

func (n *upstreamNet) serveContent(host, contentType string, handler func(req *http.Request, body []byte) (int, string)) {
	n.targets[host] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n.mu.Lock()
		n.calls[host]++
		n.bodies[host] = append(n.bodies[host], string(body))
		n.mu.Unlock()
		status, response := handler(r, body)
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, response)
	}))
}

func (n *upstreamNet) RoundTrip(req *http.Request) (*http.Response, error) {
	n.mu.Lock()
	server := n.targets[req.URL.Host]
	n.mu.Unlock()
	if server == nil {
		return nil, fmt.Errorf("no local upstream for %s", req.URL.Host)
	}
	u, err := url.Parse(server.URL)
	if err != nil {
		return nil, err
	}
	clone := req.Clone(req.Context())
	clone.URL.Scheme, clone.URL.Host = u.Scheme, u.Host
	clone.Host = u.Host
	return n.base.RoundTrip(clone)
}

func (n *upstreamNet) count(host string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.calls[host]
}

func (n *upstreamNet) bodiesFor(host string) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.bodies[host]...)
}

func responsesThinkingDispatch(d *Dispatcher, sessionID, body string) (*httptest.ResponseRecorder, error) {
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "openai-responses", Protocol: protocol.OpenAIResponses},
		http.Header{"X-Session-Id": []string{sessionID}}, json.RawMessage(body))
	return w, err
}

func seedBinding(t *testing.T, d *Dispatcher, st *store.Store, sessionID, provider, model, endpoint string) {
	t.Helper()
	hash, err := session.IdentifyEndpoint(http.Header{"X-Session-Id": []string{sessionID}}, endpoint, d.secret)
	if err != nil {
		t.Fatal(err)
	}
	now := d.now().UTC().UnixMilli()
	err = st.StartTurn(context.Background(), store.TurnStartInput{
		RequestID: strings.Repeat("f", 32),
		Binding: store.TurnBinding{SessionHash: hash, EndpointID: endpoint, ProviderID: provider, ModelID: model,
			CreatedAtMS: now, LastActivityAtMS: now},
		UpstreamModel: "wire-model", ConfigRevision: d.runtime.Load().Revision(),
		TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: now,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func assertLosses(t *testing.T, logs string, want ...string) {
	t.Helper()
	var last struct {
		ConversionLosses []string `json:"conversion_losses"`
	}
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		var event struct {
			ConversionLosses []string `json:"conversion_losses"`
		}
		if json.Unmarshal([]byte(line), &event) == nil {
			last = event
		}
	}
	for _, label := range want {
		found := false
		for _, got := range last.ConversionLosses {
			if got == label {
				found = true
			}
		}
		if !found {
			t.Fatalf("conversion_losses = %v, want %q; logs=%s", last.ConversionLosses, label, logs)
		}
	}
}

func assertAttemptLosses(t *testing.T, logs string, want [][]string) {
	t.Helper()
	type sendFacts struct {
		AttemptLosses [][]string `json:"upstream_conversion_losses"`
		Protocols     []string   `json:"upstream_protocols"`
	}
	var last sendFacts
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		var event sendFacts
		if json.Unmarshal([]byte(line), &event) == nil {
			last = event
		}
	}
	if len(last.AttemptLosses) != len(want) {
		t.Fatalf("upstream_conversion_losses = %v, want %v; logs=%s", last.AttemptLosses, want, logs)
	}
	if len(last.Protocols) != len(want) {
		t.Fatalf("upstream_protocols = %v, want %d sends", last.Protocols, len(want))
	}
	for i := range want {
		if len(last.AttemptLosses[i]) != len(want[i]) {
			t.Fatalf("upstream_conversion_losses[%d] = %v, want %v; logs=%s", i, last.AttemptLosses[i], want[i], logs)
		}
		for j := range want[i] {
			if last.AttemptLosses[i][j] != want[i][j] {
				t.Fatalf("upstream_conversion_losses[%d] = %v, want %v; logs=%s", i, last.AttemptLosses[i], want[i], logs)
			}
		}
	}
}

// TestResponsesHistoryFailoverToChat is scenario 1: the start Responses target
// fails and the Chat fallback receives the history without sealed content.
func TestResponsesHistoryFailoverToChat(t *testing.T) {
	net := newUpstreamNet(t)
	net.serve(testOfficialHost, func(*http.Request, []byte) (int, string) {
		return http.StatusInternalServerError, `{"error":{"type":"server_error","message":"synthetic"}}`
	})
	net.serve("relay-a.example", func(*http.Request, []byte) (int, string) {
		return http.StatusOK, hotOK
	})
	var logs strings.Builder
	d, _ := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
		{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses},
		{id: "relay-a", baseURL: "https://relay-a.example/v1", upstream: "gpt-5.2"},
	}, net)
	d.logger = newRequestLogger(&logs)

	w, err := responsesThinkingDispatch(d, "history-to-chat", responsesHistoryBody)
	if err != nil || w.Code != http.StatusOK || net.count(testOfficialHost) != 1 || net.count("relay-a.example") != 1 {
		t.Fatalf("status=%d calls=%d/%d err=%v body=%s", w.Code, net.count(testOfficialHost), net.count("relay-a.example"), err, w.Body.String())
	}
	if body := net.bodiesFor(testOfficialHost)[0]; !strings.Contains(body, "SYNTHETIC_SEALED_REASONING") {
		t.Fatalf("issuer did not receive the sealed history: %s", body)
	}
	if body := net.bodiesFor("relay-a.example")[0]; strings.Contains(body, "SYNTHETIC_SEALED_REASONING") || strings.Contains(body, `"type":"reasoning"`) || !strings.Contains(body, `"tool_calls"`) {
		t.Fatalf("chat fallback body = %s", body)
	}
	assertLosses(t, logs.String(), protocol.LossThinkingSignature, protocol.LossThinking)
	assertAttemptLosses(t, logs.String(), [][]string{{}, {protocol.LossHintField, protocol.LossThinking, protocol.LossThinkingSignature}})
}

// TestBoundResponsesHistoryDropsToOtherOrigin is scenario 2: the previous turn
// binding A is the issuer; B receives the input without reasoning items.
func TestBoundResponsesHistoryDropsToOtherOrigin(t *testing.T) {
	net := newUpstreamNet(t)
	net.serve(testOfficialHost, func(*http.Request, []byte) (int, string) {
		return http.StatusInternalServerError, `{"error":{"type":"server_error","message":"synthetic"}}`
	})
	net.serve("relay-b.example", func(*http.Request, []byte) (int, string) {
		return http.StatusOK, managedResponsesOK
	})
	var logs strings.Builder
	d, st := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
		{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses},
		{id: "relay-b", baseURL: "https://relay-b.example/v1", upstream: "gpt-5.2", protocol: protocol.OpenAIResponses},
	}, net)
	d.logger = newRequestLogger(&logs)
	seedBinding(t, d, st, "bound-responses", "official", "large", "build")

	w, err := responsesThinkingDispatch(d, "bound-responses", responsesHistoryBody)
	if err != nil || w.Code != http.StatusOK || net.count(testOfficialHost) != 1 || net.count("relay-b.example") != 1 {
		t.Fatalf("status=%d calls=%d/%d err=%v body=%s", w.Code, net.count(testOfficialHost), net.count("relay-b.example"), err, w.Body.String())
	}
	if body := net.bodiesFor(testOfficialHost)[0]; !strings.Contains(body, "SYNTHETIC_SEALED_REASONING") {
		t.Fatalf("issuer did not receive raw history: %s", body)
	}
	body := net.bodiesFor("relay-b.example")[0]
	if strings.Contains(body, "SYNTHETIC_SEALED_REASONING") || strings.Contains(body, `"type":"reasoning"`) ||
		!strings.Contains(body, `"type":"function_call"`) || !strings.Contains(body, `"call_id":"call_1"`) {
		t.Fatalf("bound alternate body = %s", body)
	}
	assertLosses(t, logs.String(), protocol.LossThinkingSignature, protocol.LossThinking)
	assertAttemptLosses(t, logs.String(), [][]string{{}, {protocol.LossThinking, protocol.LossThinkingSignature}})
}

// TestChatSealFailoverToAnotherOfficialOrigin is scenario 3: a sealed Chat
// replay switches to a different official Responses account without the seal.
func TestChatSealFailoverToAnotherOfficialOrigin(t *testing.T) {
	const opaque = "SYNTH_SECOND_OFFICIAL_SEAL"
	const original = "call_SECOND_OFFICIAL"
	var secondBody string
	var logs strings.Builder
	net := newUpstreamNet(t)
	net.serve(testOfficialHost, func(req *http.Request, body []byte) (int, string) {
		if strings.Contains(req.Header.Get("Authorization"), providerKey("official-b")) {
			secondBody = string(body)
			return http.StatusOK, managedResponsesOK
		}
		if strings.Contains(string(body), opaque) {
			return http.StatusInternalServerError, `{"error":{"type":"server_error","message":"synthetic"}}`
		}
		return http.StatusOK, `{"id":"resp_seal","status":"completed","model":"gpt-5.2","output":[{"type":"reasoning","id":"rs_seal","summary":[],"encrypted_content":"` + opaque + `"},{"type":"function_call","id":"fc_seal","call_id":"` + original + `","name":"look","arguments":"{}","status":"completed"}]}`
	})
	d, _ := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
		{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses},
		{id: "official-b", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses},
	}, net)
	d.reasoningCarry = testReasoningCarryStore(t)
	d.logger = newRequestLogger(&logs)
	w, err := thinkingDispatch(d, "chat-second-official", `{"model":"build","stream":false,"reasoning_effort":"high","messages":[{"role":"user","content":"synthetic"}]}`)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("first turn: status=%d err=%v", w.Code, err)
	}
	id := carryTestClientID(t, w.Body.String())
	waitCompletionIdle(t, d.queue)
	w, err = thinkingDispatch(d, "chat-second-official", carryTestHistory(`{"role":"user","content":"synthetic"}`, id))
	if err != nil || w.Code != http.StatusOK || net.count(testOfficialHost) != 3 {
		t.Fatalf("chat seal failover: status=%d calls=%d err=%v body=%s", w.Code, net.count(testOfficialHost), err, w.Body.String())
	}
	if strings.Contains(secondBody, opaque) || strings.Contains(secondBody, original) {
		t.Fatalf("second official target received the seal: %s", secondBody)
	}
	assertAttemptLosses(t, logs.String(), [][]string{{}, {protocol.LossThinkingSignature}})
}

// TestChatSealFailoverToRelayResponses is the mixed route a Chat client uses:
// the official target answers the first turn with a sealed tool call, then
// fails mid-conversation, and a Responses relay finishes the turn. The relay
// gets the client's effort and tool history but never the foreign seal.
func TestChatSealFailoverToRelayResponses(t *testing.T) {
	const opaque = "SYNTH_OFFICIAL_SEAL_FOR_RELAY"
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var relayBody string
			net := newUpstreamNet(t)
			net.serve(testOfficialHost, func(_ *http.Request, body []byte) (int, string) {
				if strings.Contains(string(body), opaque) {
					return status, `{"error":{"type":"server_error","message":"synthetic"}}`
				}
				return http.StatusOK, `{"id":"resp_seal","status":"completed","model":"gpt-6.2-sol","output":[{"type":"reasoning","id":"rs_seal","summary":[],"encrypted_content":"` + opaque + `"},{"type":"function_call","id":"fc_seal","call_id":"call_RELAY","name":"look","arguments":"{}","status":"completed"}]}`
			})
			net.serve("relay-a.example", func(_ *http.Request, body []byte) (int, string) {
				relayBody = string(body)
				return http.StatusOK, managedResponsesOK
			})
			d, _ := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
				{id: "official", baseURL: appOfficialBase, upstream: "gpt-6.2-sol", protocol: protocol.OpenAIResponses},
				{id: "relay-a", baseURL: "https://relay-a.example/v1", upstream: "channel/gpt-6.2-sol", protocol: protocol.OpenAIResponses},
			}, net)
			d.reasoningCarry = testReasoningCarryStore(t)
			w, err := thinkingDispatch(d, "chat-relay-responses", `{"model":"build","stream":false,"reasoning_effort":"xhigh","messages":[{"role":"user","content":"synthetic"}]}`)
			if err != nil || w.Code != http.StatusOK {
				t.Fatalf("first turn: status=%d err=%v body=%s", w.Code, err, w.Body)
			}
			id := carryTestClientID(t, w.Body.String())
			waitCompletionIdle(t, d.queue)
			history := strings.Replace(carryTestHistory(`{"role":"user","content":"synthetic"}`, id), `"reasoning_effort":"high"`, `"reasoning_effort":"xhigh"`, 1)
			w, err = thinkingDispatch(d, "chat-relay-responses", history)
			if err != nil || w.Code != http.StatusOK || net.count("relay-a.example") != 1 {
				t.Fatalf("switch: status=%d relay calls=%d err=%v body=%s", w.Code, net.count("relay-a.example"), err, w.Body)
			}
			if strings.Contains(relayBody, opaque) {
				t.Fatalf("relay received the official seal: %s", relayBody)
			}
			for _, want := range []string{`"effort":"xhigh"`, `"type":"function_call"`, `"type":"function_call_output"`} {
				if !strings.Contains(relayBody, want) {
					t.Fatalf("relay body lacks %s: %s", want, relayBody)
				}
			}
		})
	}
}

// TestMessagesThinkingFailoverToChat is scenario 4: a foreign signed thinking
// part is dropped before the Chat fallback is sent.
func TestMessagesThinkingFailoverToChat(t *testing.T) {
	net := newUpstreamNet(t)
	net.serve("relay-m.example", func(*http.Request, []byte) (int, string) {
		return http.StatusInternalServerError, `{"error":{"type":"api_error","message":"synthetic"}}`
	})
	net.serve("relay-c.example", func(*http.Request, []byte) (int, string) {
		return http.StatusOK, hotOK
	})
	d, _ := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
		{id: "messages-a", baseURL: "https://relay-m.example/v1", upstream: "claude-opus-4-6", protocol: protocol.AnthropicMessages},
		{id: "chat-b", baseURL: "https://relay-c.example/v1", upstream: "gpt-5.2"},
	}, net)
	var logs strings.Builder
	d.logger = newRequestLogger(&logs)
	body := `{"model":"build","stream":false,"max_tokens":128,"messages":[` +
		`{"role":"user","content":"synthetic"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"private thought","signature":"SYNTHETIC_SIGNATURE"},{"type":"text","text":"answer"}]},` +
		`{"role":"user","content":"again"}]}`
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "anthropic-messages", Protocol: protocol.AnthropicMessages},
		http.Header{"X-Session-Id": []string{"messages-to-chat"}}, json.RawMessage(body))
	if err != nil || w.Code != http.StatusOK || net.count("relay-c.example") != 1 {
		t.Fatalf("status=%d calls=%d err=%v body=%s", w.Code, net.count("relay-c.example"), err, w.Body.String())
	}
	if sent := net.bodiesFor("relay-c.example")[0]; strings.Contains(sent, "SYNTHETIC_SIGNATURE") || strings.Contains(sent, "private thought") {
		t.Fatalf("chat fallback received signed thinking: %s", sent)
	}
	assertLosses(t, logs.String(), protocol.LossThinkingSignature, protocol.LossThinking)
	assertAttemptLosses(t, logs.String(), [][]string{{}, {protocol.LossThinking, protocol.LossThinkingSignature}})
}

// TestBoundResponsesHistoryKeepsIssuer is scenario 5: the bound start target is
// the issuer, so the sealed item stays byte-for-byte on the wire.
func TestBoundResponsesHistoryKeepsIssuer(t *testing.T) {
	net := newUpstreamNet(t)
	net.serve(testOfficialHost, func(*http.Request, []byte) (int, string) {
		return http.StatusOK, managedResponsesOK
	})
	d, st := thinkingLegacyDispatcher(t, 1, []thinkingTarget{
		{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses},
	}, net)
	seedBinding(t, d, st, "issuer-start", "official", "large", "build")
	w, err := responsesThinkingDispatch(d, "issuer-start", responsesHistoryBody)
	if err != nil || w.Code != http.StatusOK || net.count(testOfficialHost) != 1 {
		t.Fatalf("status=%d calls=%d err=%v body=%s", w.Code, net.count(testOfficialHost), err, w.Body.String())
	}
	if body := net.bodiesFor(testOfficialHost)[0]; !strings.Contains(body, "SYNTHETIC_SEALED_REASONING") || !strings.Contains(body, `"type":"reasoning"`) {
		t.Fatalf("issuer wire lost the sealed history: %s", body)
	}
}

// TestAllCandidatesIncapableKeepsError is scenario 6: an unrelated media
// refusal remains the same local error; history dropping never hides it.
func TestAllCandidatesIncapableKeepsError(t *testing.T) {
	d, _ := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
		{id: "chat-a", baseURL: "https://relay-a.example/v1", upstream: "gpt-5.2"},
		{id: "chat-b", baseURL: "https://relay-b.example/v1", upstream: "gpt-5.2"},
	}, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	body := `{"model":"build","messages":[{"role":"user","content":[{"type":"text","text":"look"},` +
		`{"type":"image_url","image_url":{"url":"https://images.example.invalid/a.png"}}]}]}`
	w, err := thinkingDispatch(d, "all-images-incapable", body)
	if err == nil || w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "unsupported_content") {
		t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
}

// TestInvalidEncryptedContentCleanRetry is scenario 7a: one exact 400 is hidden,
// the same target is retried without reasoning, and no health evidence remains.
func TestInvalidEncryptedContentCleanRetry(t *testing.T) {
	var sends []string
	net := newUpstreamNet(t)
	net.serve(testOfficialHost, func(_ *http.Request, body []byte) (int, string) {
		sends = append(sends, string(body))
		if len(sends) == 1 {
			return http.StatusBadRequest, responsesInvalidEncrypted
		}
		return http.StatusOK, managedResponsesOK
	})
	var logs strings.Builder
	d, st := thinkingLegacyDispatcher(t, 1, []thinkingTarget{
		{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses},
	}, net)
	d.logger = newRequestLogger(&logs)
	w, err := responsesThinkingDispatch(d, "invalid-retry", responsesHistoryBody)
	if err != nil || w.Code != http.StatusOK || net.count(testOfficialHost) != 2 {
		t.Fatalf("status=%d sends=%d err=%v body=%s", w.Code, net.count(testOfficialHost), err, w.Body.String())
	}
	if len(sends) != 2 || !strings.Contains(sends[0], "SYNTHETIC_SEALED_REASONING") || strings.Contains(sends[1], `"type":"reasoning"`) {
		t.Fatalf("retry bodies = %+v", sends)
	}
	waitCompletionIdle(t, d.queue)
	if cooling := thinkingCooling(d, "official"); cooling != nil {
		t.Fatalf("hidden invalid 400 cooled the endpoint: %v", cooling)
	}
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil || row.Request.AttemptCount != 1 || row.Attempts[0].Status != "completed" {
		t.Fatalf("attempt metadata after retry: %+v %+v err=%v", row.Request, row.Attempts, readErr)
	}
	assertLosses(t, logs.String(), protocol.LossThinkingSignature, protocol.LossThinking)
	assertAttemptLosses(t, logs.String(), [][]string{{}, {protocol.LossThinking, protocol.LossThinkingSignature}})
}

func TestInvalidEncryptedContentRetryLogsBothLosses(t *testing.T) {
	const seal = "SYNTHETIC_RETRY_SEAL"
	const text = "synthetic unsealed reasoning"
	var sends []string
	d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{
		{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses},
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		sends = append(sends, string(body))
		switch len(sends) {
		case 1:
			return hotResponse(http.StatusOK, `{"id":"resp_seal","status":"completed","model":"gpt-5.2","output":[{"type":"reasoning","id":"rs_seal","summary":[],"encrypted_content":"`+seal+`"},{"type":"function_call","id":"fc_seal","call_id":"call_original","name":"look","arguments":"{}","status":"completed"}]}`), nil
		case 2:
			return hotResponse(http.StatusBadRequest, responsesInvalidEncrypted), nil
		default:
			return hotResponse(http.StatusOK, managedResponsesOK), nil
		}
	}))
	d.reasoningCarry = testReasoningCarryStore(t)
	w, err := thinkingDispatch(d, "retry-mixed-loss", `{"model":"build","stream":false,"reasoning_effort":"high","messages":[{"role":"user","content":"synthetic"}]}`)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("first turn: status=%d err=%v", w.Code, err)
	}
	id := carryTestClientID(t, w.Body.String())
	waitCompletionIdle(t, d.queue)
	var logs strings.Builder
	d.logger = newRequestLogger(&logs)
	history := carryTestHistory(`{"role":"user","content":"synthetic"},{"role":"assistant","content":"prior answer","reasoning_content":"`+text+`"}`, id)
	w, err = thinkingDispatch(d, "retry-mixed-loss", history)
	if err != nil || w.Code != http.StatusOK || len(sends) != 3 {
		t.Fatalf("retry: status=%d err=%v sends=%d", w.Code, err, len(sends))
	}
	if !strings.Contains(sends[1], seal) || strings.Contains(sends[2], seal) || strings.Contains(sends[1], text) || strings.Contains(sends[2], text) {
		t.Fatal("the clean retry did not inherit the first send's text loss and remove the seal")
	}
	assertLosses(t, logs.String(), protocol.LossThinking, protocol.LossThinkingSignature)
	assertAttemptLosses(t, logs.String(), [][]string{{protocol.LossThinking}, {protocol.LossThinking, protocol.LossThinkingSignature}})
}

// The first declared instance lacks tools. The eligible start keeps the seal;
// the later instance fits only if its sealed history is removed before fit.
func TestInstanceResponsesHistoryStripsBeforeFit(t *testing.T) {
	seal := strings.Repeat("S", 2400)
	var largeBody, smallBody string
	d, _ := instanceDispatchFixtureDocument(t, 2, func(doc *credentials.RouterDocument) {
		p := &doc.Providers[0]
		p.Protocol = protocol.OpenAIResponses
		toolFree := p.Models[0]
		toolFree.Model, toolFree.Upstream = "tool-free", "vendor/tool-free"
		p.Models = append([]credentials.RouterProviderModel{toolFree}, p.Models...)
		large, small := *p.Models[1].Spec, *p.Models[2].Spec
		large.Tools = true
		small.ContextLimit = 1200
		p.Models[1].Spec, p.Models[2].Spec = &large, &small
		model := doc.Models[0]
		model.ID = "tool-free"
		doc.Models = append(doc.Models, model)
		link := &doc.Links[0]
		link.Models = append(link.Models, model.ID)
		link.Route = append([]routepolicy.Card{{Provider: "fake", Model: model.ID}}, link.Route...)
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var sent struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(body, &sent); err != nil {
			t.Fatal(err)
		}
		switch sent.Model {
		case "vendor/large":
			largeBody = string(body)
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		case "vendor/small":
			smallBody = string(body)
			return hotResponse(http.StatusOK, managedResponsesOK), nil
		}
		t.Fatalf("unexpected instance model: %s", body)
		return nil, nil
	}))
	body := strings.Replace(responsesHistoryBody, "SYNTHETIC_SEALED_REASONING", seal, 1)
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "openai-responses", Protocol: protocol.OpenAIResponses},
		http.Header{"X-Session-Id": []string{"instance-history-fit"}}, json.RawMessage(body))
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("instance history fit: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	if !strings.Contains(largeBody, seal) {
		t.Fatalf("start instance lost the sealed history: %s", largeBody)
	}
	if strings.Contains(smallBody, seal) || strings.Contains(smallBody, `"type":"reasoning"`) {
		t.Fatalf("fitted alternate received sealed history: %s", smallBody)
	}
}

func TestInvalidEncryptedContentRetryRevalidatesExternalCredential(t *testing.T) {
	const env = "SYNTHETIC_RETRY_KEY"
	const key = "synthetic-original-key"
	for _, tc := range []struct{ name, replacement string }{
		{"revoked", ""},
		{"replaced", "synthetic-replacement-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(env, key)
			held, release := make(chan struct{}), make(chan struct{})
			body := &heldReadCloser{data: []byte(responsesInvalidEncrypted), held: held, release: release}
			var auth []string
			d, st := instanceDispatchFixtureDocument(t, 1, func(doc *credentials.RouterDocument) {
				p := &doc.Providers[0]
				p.Protocol = protocol.OpenAIResponses
				p.Auth = credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: env}
				p.Models[0].Spec.Tools = true
			}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				auth = append(auth, r.Header.Get("Authorization"))
				if len(auth) > 1 {
					return hotResponse(http.StatusOK, managedResponsesOK), nil
				}
				return &http.Response{StatusCode: http.StatusBadRequest,
					Header: http.Header{"Content-Type": {"application/json"}}, Body: body}, nil
			}))
			id := fakeHealthIdentity(t, d, "fake", "large", key)
			type dispatchResult struct {
				status int
				err    error
			}
			result := make(chan dispatchResult, 1)
			go func() {
				w, err := responsesThinkingDispatch(d, "invalid-external-key", responsesHistoryBody)
				result <- dispatchResult{w.Code, err}
			}()
			select {
			case <-held:
			case out := <-result:
				t.Fatalf("never reached the upstream rejection: %+v", out)
			}
			var err error
			if tc.replacement == "" {
				err = os.Unsetenv(env)
			} else {
				err = os.Setenv(env, tc.replacement)
			}
			close(release)
			out := <-result
			if err != nil || out.err == nil || out.status != http.StatusBadRequest || len(auth) != 1 || auth[0] != "Bearer "+key {
				t.Fatalf("status=%d sends=%d dispatch err=%v env err=%v", out.status, len(auth), out.err, err)
			}
			if state := d.health.State(id); state.Errors != 0 {
				t.Fatalf("suppressed retry recorded health evidence: %+v", state)
			}
			waitCompletionIdle(t, d.queue)
			row, err := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
			if err != nil || len(row.Attempts) != 1 || row.Attempts[0].UpstreamStatus == nil || *row.Attempts[0].UpstreamStatus != http.StatusBadRequest {
				t.Fatalf("attempt history = %+v, err=%v", row.Attempts, err)
			}
		})
	}
}

// TestAllocationResponsesHistoryStripsForeignLeaf proves the allocation
// admission carries the frozen start issuer through selection, commit and
// failover; the second leaf never receives the start's ciphertext.
func TestAllocationResponsesHistoryStripsForeignLeaf(t *testing.T) {
	doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2)
	for i := range doc.Providers {
		if doc.Providers[i].ID == "a" || doc.Providers[i].ID == "b" {
			doc.Providers[i].Protocol = protocol.OpenAIResponses
		}
	}
	f := newAllocationAppFixture(t, doc, 100*time.Millisecond)
	var aBody, bBody string
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		switch r.URL.Host {
		case "a.invalid":
			aBody = string(body)
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		case "b.invalid":
			bBody = string(body)
			return hotResponse(http.StatusOK, managedResponsesOK), nil
		}
		t.Fatalf("unexpected allocation host: %s", r.URL.Host)
		return nil, nil
	})
	w := httptest.NewRecorder()
	err := f.d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "openai-responses", Protocol: protocol.OpenAIResponses},
		http.Header{"X-Session-Id": []string{"allocation-history"}}, json.RawMessage(responsesHistoryBody))
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("allocation history: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	if !strings.Contains(aBody, "SYNTHETIC_SEALED_REASONING") {
		t.Fatalf("allocation start lost sealed history: %s", aBody)
	}
	if strings.Contains(bBody, "SYNTHETIC_SEALED_REASONING") || strings.Contains(bBody, `"type":"reasoning"`) {
		t.Fatalf("allocation alternate received sealed history: %s", bBody)
	}
}

// TestInvalidEncryptedContentRetryRevalidatesTarget holds the first rejection
// body while a target publication changes the frozen route. The retry must not
// send to the revoked target, and the first exact 400 stays exempt from health.
func TestInvalidEncryptedContentRetryRevalidatesTarget(t *testing.T) {
	var calls int
	held := make(chan struct{})
	release := make(chan struct{})
	body := &heldReadCloser{data: []byte(responsesInvalidEncrypted), held: held, release: release}
	d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{
		{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses},
	}, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusBadRequest,
			Header: http.Header{"Content-Type": {"application/json"}}, Body: body}, nil
	}))
	result := make(chan struct {
		code int
		err  error
	}, 1)
	oldHealth := fakeHealthIdentity(t, d, "official", "large", providerKey("official"))
	go func() {
		w, err := responsesThinkingDispatch(d, "invalid-revalidated", responsesHistoryBody)
		result <- struct {
			code int
			err  error
		}{w.Code, err}
	}()
	<-held
	doc, err := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range doc.Providers {
		if doc.Providers[i].ID == "official" {
			doc.Providers[i].BaseURL = "https://relay-a.example/v1"
		}
	}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links,
	}); err != nil {
		t.Fatal(err)
	}
	close(release)
	out := <-result
	if out.err == nil || out.code != http.StatusBadRequest || calls != 1 {
		t.Fatalf("status=%d calls=%d err=%v", out.code, calls, out.err)
	}
	if cooling := thinkingCooling(d, "official"); cooling != nil {
		t.Fatalf("suppressed retry left 400 health evidence: %v", cooling)
	}
	if state := d.health.State(oldHealth); state.Errors != 0 {
		t.Fatalf("suppressed retry recorded ordinary 400 evidence: %+v", state)
	}
}

type heldReadCloser struct {
	data    []byte
	held    chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *heldReadCloser) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.held) })
	<-r.release
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (r *heldReadCloser) Close() error { return nil }

// TestInvalidEncryptedContentStreamingRetryBeforeCommit exercises the same
// hidden retry before the downstream stream is committed.
func TestInvalidEncryptedContentStreamingRetryBeforeCommit(t *testing.T) {
	var sends int
	net := newUpstreamNet(t)
	net.serveContent(testOfficialHost, "text/event-stream", func(_ *http.Request, body []byte) (int, string) {
		sends++
		if sends == 1 {
			return http.StatusBadRequest, responsesInvalidEncrypted
		}
		return http.StatusOK, responsesStreamOK
	})
	d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{
		{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses},
	}, net)
	streaming := strings.Replace(responsesHistoryBody, `"stream":false`, `"stream":true`, 1)
	w, err := responsesThinkingDispatch(d, "invalid-stream", streaming)
	if err != nil || w.Code != http.StatusOK || sends != 2 || !strings.Contains(w.Body.String(), "response.completed") {
		t.Fatalf("status=%d sends=%d err=%v body=%s", w.Code, sends, err, w.Body.String())
	}
}

// TestInvalidEncryptedContentRepeatRemainsExact400 proves the repeated mismatch
// reaches the client as the real 400, not a local relay 503, and does not cool
// the endpoint on its own.
func TestInvalidEncryptedContentRepeatRemainsExact400(t *testing.T) {
	net := newUpstreamNet(t)
	net.serve(testOfficialHost, func(*http.Request, []byte) (int, string) {
		return http.StatusBadRequest, responsesInvalidEncrypted
	})
	d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{
		{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses},
	}, net)
	w, err := responsesThinkingDispatch(d, "invalid-repeat-terminal", responsesHistoryBody)
	if err == nil || w.Code != http.StatusBadRequest || net.count(testOfficialHost) != 2 {
		t.Fatalf("status=%d sends=%d err=%v body=%s", w.Code, net.count(testOfficialHost), err, w.Body.String())
	}
	if cooling := thinkingCooling(d, "official"); cooling != nil {
		t.Fatalf("repeated invalid 400 cooled the endpoint: %v", cooling)
	}
}

// TestInvalidEncryptedContentRepeatIsOrdinary is scenario 7b: once the clean
// retry also returns the exact 400, the ordinary one-switch path owns it.
func TestInvalidEncryptedContentRepeatIsOrdinary(t *testing.T) {
	net := newUpstreamNet(t)
	net.serve(testOfficialHost, func(_ *http.Request, _ []byte) (int, string) {
		return http.StatusBadRequest, responsesInvalidEncrypted
	})
	net.serve("relay-a.example", func(*http.Request, []byte) (int, string) {
		return http.StatusOK, hotOK
	})
	d, st := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
		{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses},
		{id: "relay-a", baseURL: "https://relay-a.example/v1", upstream: "gpt-5.2"},
	}, net)
	w, err := responsesThinkingDispatch(d, "invalid-repeat", responsesHistoryBody)
	if err != nil || w.Code != http.StatusOK || net.count(testOfficialHost) != 2 || net.count("relay-a.example") != 1 {
		t.Fatalf("status=%d calls=%d/%d err=%v body=%s", w.Code, net.count(testOfficialHost), net.count("relay-a.example"), err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil || len(row.Attempts) != 2 || row.Attempts[0].Status != "failed" || row.Attempts[1].Status != "completed" {
		t.Fatalf("repeat ordinary attempts = %+v err=%v", row.Attempts, readErr)
	}
}
