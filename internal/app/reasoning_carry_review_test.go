package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/managedselection"
	"sluice/internal/platform"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
	"sluice/internal/reasoningcarry"
	"sluice/internal/strictselection"
)

const reviewCarryFirst = `{"model":"build","reasoning_effort":"high","messages":[{"role":"user","content":"go"}]}`
const reviewCarryResponse = `{"id":"resp_review","model":"gpt-5.2","status":"completed","output":[{"type":"reasoning","id":"rs_review","summary":[],"encrypted_content":"sealed_review"},{"type":"function_call","id":"fc_review","call_id":"call_review","name":"look","arguments":"{}","status":"completed"}]}`

func reviewCarryStore(t *testing.T) *reasoningcarry.Store {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := platform.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	s, err := reasoningcarry.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func reviewCarryIDs(s string) []string {
	var ids []string
	for _, token := range strings.Split(s, `"`) {
		if reasoningcarry.ValidID(token) {
			ids = append(ids, token)
		}
	}
	return ids
}

func reviewCarryHistory(id, user string) string {
	return fmt.Sprintf(`{"model":"build","reasoning_effort":"high","messages":[%s,{"role":"assistant","tool_calls":[{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":%q,"content":"ok"}]}`, user, id, id)
}

func TestReasoningCarryReviewExactChatKeys(t *testing.T) {
	const history = `{"model":"build","MESSAGES":{"extension":true},"messages":[{"role":"assistant","ROLE":{},"tool_calls":[{"id":"call_real","ID":{},"type":"function","function":{"name":"look","arguments":"{}"}}],"TOOL_CALLS":{}},{"role":"tool","tool_call_id":"call_real","TOOL_CALL_ID":"mrrc_truncated","content":"ok"}]}`
	owner := func(string) (string, error) { return "owner", nil }
	req, err := gateway.ValidateRequest([]byte(history))
	if err != nil {
		t.Fatal(err)
	}
	if err := gateway.AdmitReasoningCarry(&req, nil, "build", owner); err != nil || string(req.Body) != history {
		t.Fatalf("carry admission rejected or rewrote accepted extensions: %v", err)
	}
	const hidden = `{"model":"build","messages":[{"role":"assistant","tool_calls":[{"id":"mrrc_truncated","ID":"ordinary","type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":"mrrc_truncated","TOOL_CALL_ID":"ordinary","content":"ok"}]}`
	req, err = gateway.ValidateRequest([]byte(hidden))
	if err != nil {
		t.Fatal(err)
	}
	if err = gateway.AdmitReasoningCarry(&req, nil, "build", owner); err == nil || !strings.Contains(err.Error(), gateway.CodeCarryState) {
		t.Fatalf("exact reserved ID escaped admission: %v", err)
	}
}

func TestReasoningCarryReviewFixedOwnership(t *testing.T) {
	for _, edge := range []string{"strict", "managed"} {
		t.Run(edge, func(t *testing.T) {
			ctx := context.Background()
			var lastWire string
			transport := &task6Transport{onRequest: func(r *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(r.Body)
				lastWire = string(body)
				if !strings.Contains(lastWire, `"include"`) {
					return hotResponse(200, managedResponsesOK), nil
				}
				return hotResponse(200, reviewCarryResponse), nil
			}}
			d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.4", protocol: protocol.OpenAIResponses}}, transport)
			d.reasoningCarry = reviewCarryStore(t)
			rc := configured.RequestContext{EndpointID: "build", Resource: "chat", Protocol: protocol.OpenAIChat}
			view := d.runtime.Load()
			var call func(int, http.Header, string) (*httptest.ResponseRecorder, error)
			if edge == "strict" {
				a := strictselection.NewAuthority()
				pair, err := a.Register("review-instance", "/synthetic/review")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := a.SetSelection(pair.Scope.ID, 0, "build", "official", "build", view); err != nil {
					t.Fatal(err)
				}
				call = func(i int, h http.Header, body string) (*httptest.ResponseRecorder, error) {
					claim, err := a.Claim(ctx, pair.Capability, strictselection.ClaimInput{Session: "owner", HumanRoot: fmt.Sprint(i), Endpoint: "build", Model: "build"}, d)
					if err != nil {
						t.Fatal(err)
					}
					w := httptest.NewRecorder()
					return w, d.DispatchStrict(ctx, w, rc, h, json.RawMessage(body), a, claim.Handle)
				}
			} else {
				target := managedselection.Target{Kind: managedselection.TargetAPI, Endpoint: "build", Provider: "official", Model: "large", ConfigRevision: view.Revision()}
				a, pair, _ := managedTestSetupFor(t, d, d.runtime, target)
				call = func(i int, h http.Header, body string) (*httptest.ResponseRecorder, error) {
					claim, err := a.Claim(ctx, pair.Capability, managedselection.ClaimRequest{SelectionRevision: "1", Session: "owner", Affinity: "affinity", HumanRoot: fmt.Sprint(i)}, managedFreezer{d})
					if err != nil {
						t.Fatal(err)
					}
					permit, err := a.Permit(pair.Capability, managedselection.SendPermitRequest{BindingID: claim.BindingID, RequestID: fmt.Sprint(i)}, "http://127.0.0.1:8787")
					if err != nil {
						t.Fatal(err)
					}
					frozen := managedConsume(t, a, permit.Receipt)
					w := httptest.NewRecorder()
					return w, d.DispatchManaged(ctx, w, rc, h, json.RawMessage(body), frozen, a)
				}
			}
			// Ordinary fixed, non-carry traffic keeps its existing headerless behavior.
			w, err := call(0, nil, strings.Replace(reviewCarryFirst, `"high"`, `"none"`, 1))
			if err != nil || w.Code != 200 || transport.calls.Load() != 1 || strings.Contains(lastWire, `"include"`) {
				t.Fatalf("headerless non-carry: status=%d sends=%d err=%v", w.Code, transport.calls.Load(), err)
			}
			w, err = call(1, http.Header{"x-session-affinity": {"owner"}}, reviewCarryFirst)
			ids := reviewCarryIDs(w.Body.String())
			if err != nil || w.Code != 200 || len(ids) != 1 {
				t.Fatalf("owner did not get ID: status=%d ids=%d err=%v", w.Code, len(ids), err)
			}
			history := reviewCarryHistory(ids[0], `{"role":"user","content":"go"}`)
			for i, tc := range []struct {
				name, code string
				header     http.Header
			}{
				{"missing", "session_required", nil},
				{"unaccepted-alias", "session_required", http.Header{"Session-Id": {"owner"}}},
				{"invalid", "session_invalid", http.Header{"X-Session-Id": {"not valid"}}},
				{"conflict", "session_header_conflict", http.Header{"X-Router-Session": {"owner"}, "X-Opencode-Session": {"other"}}},
				{"mismatch", gateway.CodeCarryState, http.Header{"X-Session-Id": {"other"}}},
			} {
				for j, body := range []string{reviewCarryFirst, history} {
					w, err := call(2+2*i+j, tc.header, body)
					if err == nil || w.Code != 400 || !strings.Contains(w.Body.String(), tc.code) || transport.calls.Load() != 2 {
						t.Errorf("%s history=%t: status=%d sends=%d err=%v", tc.name, j == 1, w.Code, transport.calls.Load(), err)
					}
				}
			}
			w, err = call(20, http.Header{"X-Opencode-Session": {"owner"}, "X-Router-Session": {"owner"}}, history)
			if err != nil || w.Code != 200 || !strings.Contains(lastWire, `"encrypted_content":"sealed_review"`) || strings.Count(lastWire, `"call_id":"call_review"`) != 2 {
				t.Fatalf("same owner did not restore exact ID: status=%d err=%v", w.Code, err)
			}
		})
	}
}

func TestReasoningCarryReviewKnownDefaultNone(t *testing.T) {
	for _, model := range []string{"gpt-5.4", "gpt-5.2"} {
		t.Run(model, func(t *testing.T) {
			transport := &task6Transport{onRequest: func(r *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), `"include"`) || strings.Contains(string(body), `"reasoning"`) {
					t.Errorf("known default none added controls: %s", body)
				}
				return hotResponse(200, managedResponsesOK), nil
			}}
			d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{{id: "official", baseURL: appOfficialBase, upstream: model, protocol: protocol.OpenAIResponses}}, transport)
			w, err := thinkingDispatch(d, "owner", `{"model":"build","messages":[{"role":"user","content":"go"}]}`)
			if model == "gpt-5.4" {
				if err != nil || w.Code != 200 || transport.calls.Load() != 1 {
					t.Fatalf("known none required carry store: status=%d sends=%d err=%v", w.Code, transport.calls.Load(), err)
				}
			} else if err == nil || w.Code != 503 || transport.calls.Load() != 0 {
				t.Fatalf("unknown omission bypassed carry store: status=%d sends=%d err=%v", w.Code, transport.calls.Load(), err)
			}
		})
	}
}

func TestReasoningCarryReviewKnownNoneStillRestores(t *testing.T) {
	var wire string
	transport := &task6Transport{onRequest: func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		wire = string(body)
		if strings.Contains(wire, `"include"`) {
			return hotResponse(200, reviewCarryResponse), nil
		}
		return hotResponse(200, managedResponsesOK), nil
	}}
	d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.4", protocol: protocol.OpenAIResponses}}, transport)
	d.reasoningCarry = reviewCarryStore(t)
	w, err := thinkingDispatch(d, "owner", reviewCarryFirst)
	ids := reviewCarryIDs(w.Body.String())
	if err != nil || len(ids) != 1 {
		t.Fatalf("first turn: status=%d ids=%d err=%v", w.Code, len(ids), err)
	}
	history := strings.Replace(reviewCarryHistory(ids[0], `{"role":"user","content":"go"}`), `"reasoning_effort":"high",`, "", 1)
	w, err = thinkingDispatch(d, "foreign", history)
	if err == nil || w.Code != 400 || !strings.Contains(w.Body.String(), gateway.CodeCarryState) || transport.calls.Load() != 1 {
		t.Fatalf("known none bypassed ID ownership: status=%d sends=%d err=%v", w.Code, transport.calls.Load(), err)
	}
	w, err = thinkingDispatch(d, "owner", history)
	if err != nil || w.Code != 200 || transport.calls.Load() != 2 || strings.Contains(wire, `"include"`) || !strings.Contains(wire, `"encrypted_content":"sealed_review"`) || strings.Count(wire, `"call_id":"call_review"`) != 2 {
		t.Fatalf("known none lost carry history or added include: status=%d sends=%d err=%v", w.Code, transport.calls.Load(), err)
	}
}

func TestReasoningCarryReviewOrdinaryMediaPolicy(t *testing.T) {
	var wire string
	transport := &task6Transport{onRequest: func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		wire = string(body)
		return hotResponse(200, reviewCarryResponse), nil
	}}
	d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{{id: "official", baseURL: appOfficialBase, upstream: "gpt-5.2", protocol: protocol.OpenAIResponses}}, transport)
	mediaAppConfig(t, d, func(doc *credentials.RouterDocument) {
		images := true
		for i := range doc.Models {
			doc.Models[i].Capabilities = &credentials.CapabilityValues{Images: &images}
			// The fixed per-image input charge (4096) must fit this fixture's
			// declared window; the test owns media policy and carry, not limits.
			doc.Models[i].ContextLimit = 262144
		}
	})
	d.reasoningCarry = reviewCarryStore(t)
	policy, _ := privacyFixture(t, d, false, "")
	w, err := thinkingDispatch(d, "owner", reviewCarryFirst)
	ids := reviewCarryIDs(w.Body.String())
	if err != nil || len(ids) != 1 {
		t.Fatalf("first turn: status=%d ids=%d err=%v", w.Code, len(ids), err)
	}
	const url = "https://media.example.test/pixel.png?cap=synthetic"
	history := reviewCarryHistory(ids[0], `{"role":"user","content":[{"type":"image_url","image_url":{"url":"`+url+`"}}]}`)
	w, err = thinkingDispatch(d, "owner", history)
	if err == nil || w.Code != 400 || !strings.Contains(w.Body.String(), "privacy_blocked") || transport.calls.Load() != 1 {
		t.Fatalf("disabled media policy: status=%d sends=%d err=%v", w.Code, transport.calls.Load(), err)
	}
	snap := policy.Inspect()
	snap.Settings.AllowOpaqueMedia = true
	if _, err := policy.Update(context.Background(), privacy.UpdateRequest{BaseRevision: snap.Revision, Settings: snap.Settings}); err != nil {
		t.Fatal(err)
	}
	w, err = thinkingDispatch(d, "owner", history)
	if err != nil || w.Code != 200 || transport.calls.Load() != 2 || !strings.Contains(wire, url) || !strings.Contains(wire, `"encrypted_content":"sealed_review"`) {
		t.Fatalf("allowed media with carry: status=%d sends=%d err=%v", w.Code, transport.calls.Load(), err)
	}
}

type reviewCarryReadFunc func([]byte) (int, error)

func (f reviewCarryReadFunc) Read(p []byte) (int, error) { return f(p) }

func TestReasoningCarryReviewTerminalPhaseBatch(t *testing.T) {
	const create = `{"type":"response.created","response":{"id":"resp_review","model":"gpt-5.2","status":"in_progress","output":[]}}`
	const thinking = `{"type":"reasoning","id":"rs_review","summary":[],"encrypted_content":"sealed_review"}`
	message := func(id, phase string) string {
		return fmt.Sprintf(`{"type":"message","id":%q,"role":"assistant","status":"completed","phase":%s,"content":[{"type":"output_text","text":%q,"annotations":[]}]}`, id, phase, id)
	}
	call := func(id string) string {
		return fmt.Sprintf(`{"type":"function_call","id":%q,"call_id":%q,"name":"look","arguments":"{}","status":"completed"}`, "fc_"+id, "call_"+id)
	}
	frame := func(raw string) string { return "data: " + raw + "\n\n" }
	items := []string{thinking, message("msg_a", `"before_a"`), call("a"), message("msg_b", `"before_b"`), call("b")}
	prefix := frame(create)
	for i, item := range items {
		prefix += frame(fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, i, item))
	}
	for _, tc := range []struct {
		name, second string
		fail         bool
	}{
		{"success", "final_answer", false},
		// '<' is one raw upstream byte, but Go JSON escapes it to six bytes
		// on disk. Only the snapshot's write limit rejects this accepted frame.
		{"write_failure", strings.Repeat("<", reasoningcarry.MaxRecordBytes/6+1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := reviewCarryStore(t)
			route := configured.Route{EndpointID: "build", ProviderID: "official", API: "openai-responses", BaseURL: appOfficialBase, UpstreamModel: "gpt-5.2", Limit: configured.Limit{Output: 32, Context: 4096}}
			req, err := gateway.ValidateRequest([]byte(strings.Replace(reviewCarryFirst, `"model":`, `"stream":true,"model":`, 1)))
			if err != nil {
				t.Fatal(err)
			}
			if err := gateway.AdmitReasoningCarry(&req, s, "build", func(string) (string, error) { return "owner", nil }); err != nil {
				t.Fatal(err)
			}
			selected, err := gateway.ValidateSelectedRequestResult(req, route)
			if err != nil {
				t.Fatal(err)
			}
			capture, _, err := req.Carry.ForSend(route, selected.Body)
			if err != nil || capture == nil {
				t.Fatalf("prepare capture: %v", err)
			}
			w := httptest.NewRecorder()
			finalItems := []string{thinking, message("msg_a", `null`), call("a"), message("msg_b", fmt.Sprintf("%q", tc.second)), call("b")}
			terminal := frame(`{"type":"response.completed","response":{"id":"resp_review","model":"gpt-5.2","status":"completed","output":[` + strings.Join(finalItems, ",") + `]}}`)
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(io.MultiReader(strings.NewReader(prefix), strings.NewReader(terminal)))}
			res, err := gateway.Relay(context.Background(), w, resp, gateway.RelayOptions{RequestID: strings.Repeat("1", 32), ClientProtocol: protocol.OpenAIChat, UpstreamProtocol: protocol.OpenAIResponses, ExpectedStream: true, ThinkingRequirement: selected.Thinking, Carry: capture})
			if tc.fail {
				if err == nil || res.BusinessSuccess || w.Code != 200 || res.ErrorCode != gateway.CodeCarryUnavailable || !strings.Contains(w.Body.String(), gateway.CodeCarryUnavailable) || strings.Contains(w.Body.String(), "[DONE]") {
					t.Fatalf("expected committed write failure without success: HTTP %d code=%s err=%v", w.Code, res.ErrorCode, err)
				}
			} else if err != nil || !res.BusinessSuccess || !strings.Contains(w.Body.String(), "[DONE]") {
				t.Fatalf("expected successful terminal: code=%s err=%v", res.ErrorCode, err)
			}
			ids := reviewCarryIDs(w.Body.String())
			if len(ids) != 2 {
				t.Fatalf("expected two exposed IDs, got %d", len(ids))
			}
			reopened, err := reasoningcarry.Open(filepath.Dir(s.Dir()))
			if err != nil {
				t.Fatal(err)
			}
			reader := reopened.Reader()
			want := []string{"", tc.second}
			if tc.fail {
				want = []string{"before_a", "before_b"}
			}
			for i, id := range ids {
				r, err := reader.Load(id)
				if err != nil || !r.HasPhase || r.PhaseNull != (!tc.fail && i == 0) || r.Phase != want[i] {
					t.Fatalf("sibling %d not restored from atomic phase batch (has=%t null=%t matches=%t): %v", i, r.HasPhase, r.PhaseNull, r.Phase == want[i], err)
				}
			}
		})
	}
}

func TestReasoningCarryReviewLatePhase(t *testing.T) {
	const create = `{"type":"response.created","response":{"id":"resp_review","model":"gpt-5.2","status":"in_progress","output":[]}}`
	const thinking = `{"type":"reasoning","id":"rs_review","summary":[],"encrypted_content":"sealed_review"}`
	const msg = `{"type":"message","id":"msg_review","role":"assistant","status":"completed","content":[{"type":"output_text","text":"working","annotations":[]}]`
	const callA = `{"type":"function_call","id":"fc_a","call_id":"call_a","name":"look","arguments":"{}","status":"completed"}`
	const callB = `{"type":"function_call","id":"fc_b","call_id":"call_b","name":"look","arguments":"{}","status":"completed"}`
	frame := func(raw string) string { return "data: " + raw + "\n\n" }
	done := func(i int, item string) string {
		return frame(fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, i, item))
	}
	added := frame(`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_review","role":"assistant","status":"in_progress","phase":"commentary","content":[]}}`)
	delta := func(word string) string {
		return frame(fmt.Sprintf(`{"type":"response.output_text.delta","item_id":"msg_review","output_index":1,"content_index":0,"delta":%q}`, word))
	}
	prefix := frame(create) + done(0, thinking) + added + delta("work") + done(2, callA) + delta("ing") + done(3, callB) + done(1, msg+`}`)
	for _, tc := range []struct {
		name, late, phase string
		null              bool
	}{
		{"explicit_null", `,"phase":null`, "", true},
		{"late_string", `,"phase":"final_answer"`, "final_answer", false},
		{"omitted", "", "commentary", false},
		{"write_failure", `,"phase":null`, "commentary", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := reviewCarryStore(t)
			route := configured.Route{EndpointID: "build", ProviderID: "official", API: "openai-responses", BaseURL: appOfficialBase, UpstreamModel: "gpt-5.2", Limit: configured.Limit{Output: 32, Context: 4096}}
			owner := func(string) (string, error) { return "owner", nil }
			req, err := gateway.ValidateRequest([]byte(strings.Replace(reviewCarryFirst, `"model":`, `"stream":true,"model":`, 1)))
			if err != nil {
				t.Fatal(err)
			}
			if err := gateway.AdmitReasoningCarry(&req, s, "build", owner); err != nil {
				t.Fatal(err)
			}
			selected, err := gateway.ValidateSelectedRequestResult(req, route)
			if err != nil {
				t.Fatal(err)
			}
			capture, _, err := req.Carry.ForSend(route, selected.Body)
			if err != nil || capture == nil {
				t.Fatalf("prepare capture: %v", err)
			}
			w := httptest.NewRecorder()
			var ids []string
			pinned := s.Reader()
			savedDir := s.Dir() + "-offline"
			terminal := strings.NewReader(frame(`{"type":"response.completed","response":{"id":"resp_review","model":"gpt-5.2","status":"completed","output":[` + thinking + `,` + msg + tc.late + `},` + callA + `,` + callB + `]}}`))
			tail := reviewCarryReadFunc(func(p []byte) (int, error) {
				if ids == nil {
					ids = reviewCarryIDs(w.Body.String())
					if len(ids) != 2 {
						t.Fatalf("IDs not exposed before terminal: %d", len(ids))
					}
					r, err := pinned.Load(ids[0])
					if err != nil || !r.HasPhase || r.Phase != "commentary" {
						t.Fatalf("initial phase not durable: %v", err)
					}
					if tc.name == "write_failure" {
						if err := os.Rename(s.Dir(), savedDir); err != nil {
							t.Fatal(err)
						}
					}
				}
				return terminal.Read(p)
			})
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(io.MultiReader(strings.NewReader(prefix), tail))}
			res, err := gateway.Relay(context.Background(), w, resp, gateway.RelayOptions{RequestID: strings.Repeat("1", 32), ClientProtocol: protocol.OpenAIChat, UpstreamProtocol: protocol.OpenAIResponses, ExpectedStream: true, ThinkingRequirement: selected.Thinking, Carry: capture})
			if tc.name == "write_failure" {
				if err == nil || res.BusinessSuccess || w.Code != 200 || !strings.Contains(w.Body.String(), gateway.CodeCarryUnavailable) || strings.Contains(w.Body.String(), "[DONE]") {
					t.Errorf("failed phase update reported success: status=%d code=%s err=%v", w.Code, res.ErrorCode, err)
				}
				if err := os.Rename(savedDir, s.Dir()); err != nil {
					t.Fatal(err)
				}
			} else if err != nil || !res.BusinessSuccess || !strings.Contains(w.Body.String(), "[DONE]") {
				t.Fatalf("phase stream did not complete: status=%d code=%s err=%v", w.Code, res.ErrorCode, err)
			}
			reopened, err := reasoningcarry.Open(filepath.Dir(s.Dir()))
			if err != nil {
				t.Fatal(err)
			}
			r, err := pinned.Load(ids[1])
			if err != nil || !r.HasPhase || r.Phase != "commentary" {
				t.Fatalf("restore mixed phase versions across siblings: phase=%q err=%v", r.Phase, err)
			}
			fresh := reopened.Reader()
			for i, id := range ids {
				r, err := fresh.Load(id)
				if err != nil || !r.HasPhase || r.PhaseNull != tc.null || r.Phase != tc.phase || r.Original != []string{"call_a", "call_b"}[i] {
					t.Fatalf("sibling %d failed to restore durable phase: phase=%q null=%t err=%v", i, r.Phase, r.PhaseNull, err)
				}
			}
			history := fmt.Sprintf(`{"model":"build","reasoning_effort":"high","messages":[{"role":"assistant","content":"working","tool_calls":[{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}},{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":%q,"content":"a"},{"role":"tool","tool_call_id":%q,"content":"b"}]}`, ids[0], ids[1], ids[0], ids[1])
			replay, err := gateway.ValidateRequest([]byte(history))
			if err != nil {
				t.Fatal(err)
			}
			if err := gateway.AdmitReasoningCarry(&replay, reopened, "build", owner); err != nil {
				t.Fatal(err)
			}
			selected, err = gateway.ValidateSelectedRequestResult(replay, route)
			var phase any = tc.phase
			if tc.null {
				phase = nil
			}
			phaseJSON, _ := json.Marshal(phase)
			if err != nil || !strings.Contains(string(selected.Body), `"phase":`+string(phaseJSON)) || strings.Count(string(selected.Body), `"encrypted_content":"sealed_review"`) != 1 {
				t.Fatalf("restored wire did not carry the durable phase and one ciphertext: %v", err)
			}
		})
	}
}
