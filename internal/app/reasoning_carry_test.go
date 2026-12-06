package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/reasoningcarry"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

// carryTestClientID returns the one replacement ID a Chat client received.
func carryTestClientID(t *testing.T, body string) string {
	t.Helper()
	var found []string
	for _, token := range strings.Split(body, `"`) {
		if reasoningcarry.ValidID(token) {
			found = append(found, token)
		}
	}
	if len(found) != 1 {
		t.Fatalf("client received %d replacement IDs, want 1: %s", len(found), body)
	}
	return found[0]
}

// carryTestHistory builds the Chat tool round trip a harness sends after it
// received a replacement ID.
func carryTestHistory(user, id string) string {
	return fmt.Sprintf(`{"model":"build","stream":false,"reasoning_effort":"high","messages":[%s,`+
		`{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}}]},`+
		`{"role":"tool","tool_call_id":%q,"content":"ok"}]}`, user, id, id)
}

func testReasoningCarryStore(t *testing.T) *reasoningcarry.Store {
	t.Helper()
	state := filepath.Join(t.TempDir(), "state")
	if err := platform.EnsurePrivateDir(state); err != nil {
		t.Fatal(err)
	}
	private, err := reasoningcarry.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	return private
}

func TestReasoningCarryDispatchOwnershipAndDecryptRefusal(t *testing.T) {
	const opaque = "SYNTH_OPAQUE_synthetic-prompt_FROM_OFFICIAL"
	const original = "call_SYNTH_ORIGINAL"
	transport := &task6Transport{}
	d, _ := thinkingLegacyDispatcher(t, 2, []thinkingTarget{{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses}}, transport)
	_, _ = privacyFixture(t, d, true, "")
	state := filepath.Join(t.TempDir(), "state")
	if err := platform.EnsurePrivateDir(state); err != nil {
		t.Fatal(err)
	}
	private, err := reasoningcarry.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	d.reasoningCarry = private
	transport.onRequest = func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://api.openai.com/v1/responses" {
			t.Fatalf("unexpected target: %v", req.URL)
		}
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		body := string(raw)
		if !strings.Contains(body, `"include":["reasoning.encrypted_content"]`) {
			t.Fatal("official wire missing internal include")
		}
		if strings.Contains(body, `"text":"synthetic-prompt"`) {
			t.Fatal("ordinary user text escaped privacy masking")
		}
		if transport.calls.Load() == 1 {
			return hotResponse(200, `{"id":"resp_test","model":"gpt-5.2","status":"completed","output":[{"type":"reasoning","id":"rs_test","summary":[],"encrypted_content":"`+opaque+`"},{"type":"function_call","id":"fc_test","call_id":"`+original+`","name":"look","arguments":"{}","status":"completed"}]}`), nil
		}
		if !strings.Contains(body, opaque) || strings.Count(body, original) != 2 {
			t.Fatal("official wire missing original call/result and ciphertext")
		}
		return hotResponse(503, `{"error":{"message":"could not decrypt `+opaque+` `+original+`","type":"server_error"}}`), nil
	}
	w, err := thinkingDispatch(d, "allowed", `{"model":"build","stream":false,"messages":[{"role":"user","content":"synthetic-prompt"}]}`)
	if err != nil || w.Code != 200 || strings.Contains(w.Body.String(), opaque) || strings.Contains(w.Body.String(), original) {
		t.Fatalf("first turn status=%d err=%v", w.Code, err)
	}
	var id string
	for _, token := range strings.Split(w.Body.String(), `"`) {
		if reasoningcarry.ValidID(token) {
			id = token
			break
		}
	}
	if id == "" {
		t.Fatal("first turn did not return a replacement ID")
	}
	history := func(id string) string {
		return fmt.Sprintf(`{"model":"build","stream":false,"messages":[{"role":"user","content":"synthetic-prompt"},{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":%q,"content":"ok"}]}`, id, id)
	}
	missingID, err := reasoningcarry.NewID()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, session, id string }{{"foreign", "other", id}, {"truncated", "allowed", id[:len(id)-1]}, {"missing", "allowed", missingID}} {
		t.Run(tc.name, func(t *testing.T) {
			w, err := thinkingDispatch(d, tc.session, history(tc.id))
			if err == nil || w.Code != 400 || transport.calls.Load() != 1 || !strings.Contains(w.Body.String(), "restore the Router state directory") {
				t.Fatalf("unsafe history: status=%d sends=%d err=%v", w.Code, transport.calls.Load(), err)
			}
		})
	}
	d.reasoningCarry, err = reasoningcarry.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	w, err = thinkingDispatch(d, "allowed", history(id))
	if err == nil || w.Code != 502 || transport.calls.Load() != 2 || strings.Contains(w.Body.String(), opaque) || strings.Contains(w.Body.String(), original) {
		t.Fatalf("decrypt refusal: status=%d sends=%d err=%v", w.Code, transport.calls.Load(), err)
	}
}

func TestReasoningCarryUnavailableZeroSendsButExplicitNoneUnchanged(t *testing.T) {
	var sent []string
	transport := &task6Transport{onRequest: func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		sent = append(sent, string(body))
		return hotResponse(200, managedResponsesOK), nil
	}}
	d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.4", protocol: protocol.OpenAIResponses}}, transport)
	d.reasoningCarry = testReasoningCarryStore(t)
	if err := os.Remove(d.reasoningCarry.Dir()); err != nil {
		t.Fatal(err)
	}
	base := `{"model":"build","messages":[{"role":"user","content":"synthetic"}]`
	// gpt-5.4 is a known default-none model: an omitted control needs no
	// capture, so the unwritable store must be exercised with explicit high.
	if w, err := thinkingDispatch(d, "no-state", base+`,"reasoning_effort":"high"}`); err == nil || w.Code != 503 || transport.calls.Load() != 0 {
		t.Fatalf("unwritable carry dispatched or succeeded: status=%d sends=%d err=%v", w.Code, transport.calls.Load(), err)
	}
	// The catalog's default-none target still sends unchanged without capture.
	if w, err := thinkingDispatch(d, "default-none", base+`}`); err != nil || w.Code != 200 || transport.calls.Load() != 1 {
		t.Fatalf("known default none: status=%d sends=%d err=%v", w.Code, transport.calls.Load(), err)
	}
	if strings.Contains(sent[0], `"include"`) || strings.Contains(sent[0], `"reasoning"`) {
		t.Fatalf("known default none added controls: %s", sent[0])
	}
	// An explicit none also stays on its original, unchanged wire path.
	if w, err := thinkingDispatch(d, "explicit-none", base+`,"reasoning_effort":"none"}`); err != nil || w.Code != 200 || transport.calls.Load() != 2 {
		t.Fatalf("explicit none: status=%d sends=%d err=%v", w.Code, transport.calls.Load(), err)
	}
	if strings.Contains(sent[1], `"include"`) || !strings.Contains(sent[1], `"effort":"none"`) {
		t.Fatalf("explicit none changed its wire behavior: %s", sent[1])
	}
}

// TestReasoningCarryFailoverReplayDropsSealedForAlternate proves a replay that
// gets a real fallback-eligible rejection on its issuing target still switches:
// the alternate receives no ciphertext or original call ID, records the loss,
// and the request succeeds.
func TestReasoningCarryFailoverReplayDropsSealedForAlternate(t *testing.T) {
	const opaque = "SYNTH_FAILOVER_OPAQUE"
	const original = "call_SYNTH_FAILOVER"
	var alternateBody string
	var logs bytes.Buffer
	transport := &task6Transport{onRequest: func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		switch req.URL.Host {
		case testOfficialHost:
			if !strings.Contains(string(raw), opaque) {
				return hotResponse(200, `{"id":"resp_failover","model":"gpt-5.2","status":"completed","output":[{"type":"reasoning","id":"rs_failover","summary":[],"encrypted_content":"`+opaque+`"},{"type":"function_call","id":"fc_failover","call_id":"`+original+`","name":"look","arguments":"{}","status":"completed"}]}`), nil
			}
			return hotResponse(http.StatusServiceUnavailable, `{"error":{"message":"could not decrypt `+opaque+`"}}`), nil
		case "alternate.invalid":
			alternateBody = string(raw)
			return hotResponse(200, hotOK), nil
		default:
			t.Fatalf("replay reached an unexpected target: %v", req.URL)
			return nil, nil
		}
	}}
	d, st := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
		{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses},
		{id: "alternate", baseURL: "https://alternate.invalid/v1", upstream: "alternative"},
	}, transport)
	d.reasoningCarry = testReasoningCarryStore(t)
	d.logger = newRequestLogger(&logs)
	w, err := thinkingDispatch(d, "failover-carry", `{"model":"build","stream":false,"reasoning_effort":"high","messages":[{"role":"user","content":"synthetic"}]}`)
	if err != nil || w.Code != 200 || transport.calls.Load() != 1 {
		t.Fatalf("first turn: status=%d sends=%d err=%v", w.Code, transport.calls.Load(), err)
	}
	id := carryTestClientID(t, w.Body.String())
	waitCompletionIdle(t, d.queue)
	history := fmt.Sprintf(`{"model":"build","stream":false,"messages":[{"role":"user","content":"synthetic"},{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":%q,"content":"ok"}]}`, id, id)
	w, err = thinkingDispatch(d, "failover-carry", history)
	if err != nil || w.Code != 200 || transport.calls.Load() != 3 {
		t.Fatalf("replay did not switch cleanly: status=%d sends=%d err=%v body=%s logs=%s", w.Code, transport.calls.Load(), err, alternateBody, logs.String())
	}
	if strings.Contains(alternateBody, opaque) || strings.Contains(alternateBody, original) {
		t.Fatalf("alternate received sealed history: %s", alternateBody)
	}
	if !strings.Contains(logs.String(), `"conversion_losses":["thinking_signature"]`) {
		t.Fatalf("request log did not record the sealed loss: %s", logs.String())
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 2))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if row.Request.AttemptCount != 2 || len(row.Attempts) != 2 || row.Attempts[0].Provider != "official" || row.Attempts[1].Provider != "alternate" {
		t.Fatalf("replay attempts = %+v %+v", row.Request, row.Attempts)
	}
	for _, secret := range []string{opaque, original} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatalf("terminal body leaked carry material %q: %s", secret, w.Body.String())
		}
	}
}

// TestReasoningCarryAllocationReplayRestoresOnlyIssuer exercises the allocation
// entry: the same member restores the sealed item and original call IDs, while
// a cooling issuer plus an ineligible sibling stays a zero-send terminal.
func TestReasoningCarryAllocationReplayRestoresOnlyIssuer(t *testing.T) {
	const opaque = "SYNTH_ALLOCATION_OPAQUE"
	const original = "call_SYNTH_ALLOCATION"
	doc := thinkingAllocationDocument(map[string]bool{}, []routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2)
	for i := range doc.Providers {
		if doc.Providers[i].ID != "a" {
			continue
		}
		doc.Providers[i].Protocol = protocol.OpenAIResponses
		doc.Providers[i].BaseURL = appOfficialBase
		doc.Providers[i].Models[0].Upstream = "gpt-5.2"
	}
	f := newAllocationAppFixture(t, doc, 50*time.Millisecond)
	f.d.reasoningCarry = testReasoningCarryStore(t)
	var replayed string
	f.transport.set(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.openai.com" {
			t.Fatalf("allocation carry reached a non-issuing member: %v", req.URL)
		}
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), opaque) {
			replayed = string(raw)
			return hotResponse(200, managedResponsesOK), nil
		}
		return hotResponse(200, `{"id":"resp_allocation","model":"gpt-5.2","status":"completed","output":[{"type":"reasoning","id":"rs_allocation","summary":[],"encrypted_content":"`+opaque+`"},{"type":"function_call","id":"fc_allocation","call_id":"`+original+`","name":"look","arguments":"{}","status":"completed"}]}`), nil
	})
	w, err := thinkingAllocationRaw(f, "allocation-carry", json.RawMessage(`{"model":"build","stream":false,"reasoning_effort":"high","messages":[{"role":"user","content":"synthetic"}]}`))
	if err != nil || w.Code != 200 {
		t.Fatalf("first turn: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	id := carryTestClientID(t, w.Body.String())
	// Commit the member binding before the replay so the second turn really
	// enters allocation as a live continuation of the issuing member.
	waitCompletionIdle(t, f.d.queue)
	state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("allocation-carry"), "build")
	if err != nil || len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
		t.Fatalf("issuer binding = %+v %v", state, err)
	}
	history := json.RawMessage(carryTestHistory(`{"role":"user","content":"synthetic"}`, id))
	w, err = thinkingAllocationRaw(f, "allocation-carry", history)
	if err != nil || w.Code != 200 || replayed == "" || strings.Count(replayed, original) != 2 || strings.Count(replayed, opaque) != 1 {
		t.Fatalf("allocation replay: status=%d err=%v wire=%s", w.Code, err, replayed)
	}
	// Both turns stay on the same bound member; the replay never re-ranked to
	// the sibling Chat provider.
	if f.transport.count("b.invalid") != 0 {
		t.Fatalf("allocation replay reached the sibling: %v", f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	before := f.transport.count("api.openai.com")
	f.cooling("a", "60")
	w, err = thinkingAllocationRaw(f, "allocation-carry", history)
	if err == nil || w.Code == 200 || f.transport.count("api.openai.com") != before || f.transport.count("b.invalid") != 0 {
		t.Fatalf("allocation replay switched members: status=%d sends=%v err=%v", w.Code, f.transport.hosts, err)
	}
	if strings.Contains(w.Body.String(), opaque) || strings.Contains(w.Body.String(), original) {
		t.Fatalf("terminal body leaked carry material: %s", w.Body.String())
	}
}

// TestReasoningCarryReplayDoesNotResendShort429 pins the retry entry: a replay
// that receives a real retryable 429 with its hint is terminal after one send,
// so the same-target resend never re-enters with sealed history.
func TestReasoningCarryReplayDoesNotResendShort429(t *testing.T) {
	const opaque = "SYNTH_RETRY_OPAQUE"
	const original = "call_SYNTH_RETRY"
	var replaySends atomic.Int64
	transport := &task6Transport{onRequest: func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		body := string(raw)
		if strings.Contains(body, opaque) {
			replaySends.Add(1)
			resp := hotResponse(http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded","message":"synthetic"}}`)
			resp.Header.Set("Retry-After", "0")
			return resp, nil
		}
		return hotResponse(200, `{"id":"resp_retry","model":"gpt-5.2","status":"completed","output":[{"type":"reasoning","id":"rs_retry","summary":[],"encrypted_content":"`+opaque+`"},{"type":"function_call","id":"fc_retry","call_id":"`+original+`","name":"look","arguments":"{}","status":"completed"}]}`), nil
	}}
	d, _ := thinkingLegacyDispatcher(t, 3, []thinkingTarget{{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses}}, transport)
	d.reasoningCarry = testReasoningCarryStore(t)
	w, err := thinkingDispatch(d, "retry-carry", `{"model":"build","stream":false,"reasoning_effort":"high","messages":[{"role":"user","content":"synthetic"}]}`)
	if err != nil || w.Code != 200 || strings.Count(w.Body.String(), opaque) != 0 {
		t.Fatalf("first turn: status=%d err=%v", w.Code, err)
	}
	id := carryTestClientID(t, w.Body.String())
	w, err = thinkingDispatch(d, "retry-carry", carryTestHistory(`{"role":"user","content":"synthetic"}`, id))
	if err == nil || w.Code != http.StatusTooManyRequests || replaySends.Load() != 1 {
		t.Fatalf("replay retried the 429: status=%d replay_sends=%d err=%v", w.Code, replaySends.Load(), err)
	}
}
