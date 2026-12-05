package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/strictselection"
	"sluice/internal/upstream"
)

const appOfficialBase = "https://api.openai.com/v1"

func appOfficialTop(t *testing.T, body string) map[string]json.RawMessage {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &top); err != nil {
		t.Fatalf("decode dispatched body: %v (%s)", err, body)
	}
	return top
}

func appOfficialString(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode dispatched string: %v (%s)", err, raw)
	}
	return value
}

type appOfficialCapture struct {
	mu     sync.Mutex
	bodies []string
}

func (c *appOfficialCapture) roundTrip(t *testing.T, respond func(*http.Request) *http.Response) hotRoundTripFunc {
	t.Helper()
	return func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read dispatched body: %v", err)
		}
		c.mu.Lock()
		c.bodies = append(c.bodies, string(raw))
		c.mu.Unlock()
		return respond(r), nil
	}
}

func (c *appOfficialCapture) only(t *testing.T) string {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.bodies) != 1 {
		t.Fatalf("dispatched %d requests, want 1", len(c.bodies))
	}
	return c.bodies[0]
}

func appOfficialDispatchResponses(d *Dispatcher, session, body string) (*httptest.ResponseRecorder, error) {
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w,
		configured.RequestContext{Resource: string(protocol.OpenAIResponses), Protocol: protocol.OpenAIResponses},
		http.Header{"X-Session-Id": []string{session}}, json.RawMessage(body))
	return w, err
}

func appOfficialRefusal(t *testing.T, err error) *upstream.ThinkingUnsupportedError {
	t.Helper()
	var refusal *upstream.ThinkingUnsupportedError
	if !errors.As(err, &refusal) {
		t.Fatalf("err = %T %v, want *upstream.ThinkingUnsupportedError", err, err)
	}
	return refusal
}

// TestOfficialChatOrdinaryNormalizesAndSends drives one real ordinary route:
// the official Chat target must receive the single control and normalized
// parameters, and the request must still produce one durable attempt.
func TestOfficialChatOrdinaryNormalizesAndSends(t *testing.T) {
	capture := &appOfficialCapture{}
	reads := &thinkingReads{}
	d, st := thinkingLegacyDispatcher(t, 1, []thinkingTarget{{
		id: "official", baseURL: appOfficialBase, upstream: "gpt-5.4",
	}}, capture.roundTrip(t, func(*http.Request) *http.Response {
		return hotResponse(http.StatusOK, hotOK)
	}), func(s *seams) { s.resolveCredential = reads.resolve })

	body := `{"model":"build","messages":[{"role":"user","content":"synthetic-official"}],"stream":false,"max_tokens":77,"n":1,"temperature":0.25,"reasoning_effort":"high"}`
	w, err := thinkingDispatch(d, "official-ordinary", body)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	sent := capture.only(t)
	top := appOfficialTop(t, sent)
	if raw := top["reasoning_effort"]; appOfficialString(t, raw) != "high" {
		t.Fatalf("reasoning_effort = %s (%s)", raw, sent)
	}
	if raw := top["max_completion_tokens"]; string(raw) != "77" {
		t.Fatalf("max_completion_tokens = %s (%s)", raw, sent)
	}
	if raw := top["temperature"]; string(raw) != "0.25" {
		t.Fatalf("temperature = %s (%s)", raw, sent)
	}
	for _, key := range []string{"max_tokens", "n", "thinking"} {
		if _, exists := top[key]; exists {
			t.Fatalf("official Chat sent %q (%s)", key, sent)
		}
	}
	row := thinkingHistory(t, st)
	if row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Attempts[0].Provider != "official" {
		t.Fatalf("attempt metadata = %+v attempts=%+v", row.Request, row.Attempts)
	}
	if row.Request.FailoverSkips != "" {
		t.Fatalf("accepted official request wrote skip rows: %q", row.Request.FailoverSkips)
	}
}

func TestOfficialChatThinkingVerification(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name, model, control, effort, counter, observation string
			status                                             int
		}{
			{"default-zero", "gpt-5.5", "", "", "0", "explicit_zero", 200},
			{"enabled-unconfirmed", "gpt-5.5", `"thinking":{"type":"enabled"}`, `"high"`, "", "unconfirmed", 200},
			{"none-zero", "gpt-5.5", `"reasoning_effort":"none"`, `"none"`, "0", "", 200},
			{"unlisted-zero", "gpt-9-preview", "", "", "0", "", 200},
		} {
			t.Run(fmt.Sprintf("stream=%t/%s", stream, tc.name), func(t *testing.T) {
				capture := &appOfficialCapture{}
				d, _ := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
					{id: "official", baseURL: appOfficialBase, upstream: tc.model},
					{id: "alternate", baseURL: "https://alternate.invalid/v1", upstream: "vendor/alternate"},
				}, capture.roundTrip(t, func(r *http.Request) *http.Response {
					if r.URL.Host != "api.openai.com" || r.URL.Path != "/v1/chat/completions" {
						t.Errorf("unexpected upstream URL: %s", r.URL)
					}
					return selectedResponsesFixture(false, stream, tc.counter)
				}))
				w, facts := httptest.NewRecorder(), &requestFacts{}
				ctx := context.WithValue(t.Context(), requestLogKey{}, facts)
				err := d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"},
					sessionHeader("official-verification"), knownChatBody(stream, tc.control))
				top := appOfficialTop(t, capture.only(t))
				if string(top["reasoning_effort"]) != tc.effort || top["thinking"] != nil || top["reasoning"] != nil {
					t.Errorf("official thinking controls: reasoning_effort=%s thinking=%s reasoning=%s; want only effort %s",
						top["reasoning_effort"], top["thinking"], top["reasoning"], tc.effort)
				}
				if w.Code != tc.status || facts.thinkingVerification != tc.observation {
					t.Fatalf("status=%d want=%d verification=%q want=%q err=%v body=%s",
						w.Code, tc.status, facts.thinkingVerification, tc.observation, err, w.Body)
				}
				if tc.status == 502 {
					if w.Flushed || strings.Contains(w.Body.String(), "synthetic-answer") || !strings.Contains(w.Body.String(), `"thinking_not_observed"`) {
						t.Fatalf("paid zero reasoning leaked the answer or lost the typed error: %s", w.Body)
					}
				} else if err != nil || !strings.Contains(w.Body.String(), "synthetic-answer") || stream && !strings.Contains(w.Body.String(), "[DONE]") {
					t.Fatalf("successful answer was not delivered: err=%v body=%s", err, w.Body)
				}
			})
		}
	}
}

// TestOfficialResponsesToChatStoreFalseAtEntry drives a Responses client with
// tool history through the real ordinary route: the converted official Chat
// body must carry store:false and no legacy limit key.
func TestOfficialResponsesToChatStoreFalseAtEntry(t *testing.T) {
	capture := &appOfficialCapture{}
	d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{{
		id: "official", baseURL: appOfficialBase, upstream: "gpt-5.4",
	}}, capture.roundTrip(t, func(*http.Request) *http.Response {
		return hotResponse(http.StatusOK, hotOK)
	}))
	body := `{"model":"build","stream":false,"store":false,"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},` +
		`{"type":"function_call","call_id":"call_1","name":"f","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":"ok"}],` +
		`"tools":[{"type":"function","name":"f","parameters":{"type":"object","properties":{}}}],"tool_choice":"auto"}`
	w, err := appOfficialDispatchResponses(d, "official-store", body)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	sent := capture.only(t)
	top := appOfficialTop(t, sent)
	if raw, exists := top["store"]; !exists || string(raw) != "false" {
		t.Fatalf("official Chat store = %s (%s)", raw, sent)
	}
	if _, exists := top["max_tokens"]; exists {
		t.Fatalf("official Chat kept max_tokens (%s)", sent)
	}
	var messages []json.RawMessage
	if err := json.Unmarshal(top["messages"], &messages); err != nil || len(messages) != 3 {
		t.Fatalf("tool history messages = %d err=%v (%s)", len(messages), err, sent)
	}
}

// TestOfficialResponsesStatefulIsZeroSend keeps a stateful Responses request
// out of the official Chat target before any credential or attempt. store is a
// transport hint that converts, so a genuine state reference is the invariant.
func TestOfficialResponsesStatefulIsZeroSend(t *testing.T) {
	hosts := &thinkingHosts{}
	reads := &thinkingReads{}
	d, st := thinkingLegacyDispatcher(t, 1, []thinkingTarget{{
		id: "official", baseURL: appOfficialBase, upstream: "gpt-5.4",
	}}, hosts, func(s *seams) { s.resolveCredential = reads.resolve })
	reads.reset()
	w, err := appOfficialDispatchResponses(d, "official-stateful",
		`{"model":"build","stream":false,"previous_response_id":"synthetic-stateful","input":"synthetic-stateful"}`)
	if err == nil || w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	if hosts.counts != nil || reads.total != 0 {
		t.Fatalf("stateful official request sent or read credentials: sends=%v reads=%v", hosts.counts, reads.byID)
	}
	if _, readErr := st.ReadHistoryDetail(context.Background(), "00000000000000000000000000000001"); readErr == nil {
		t.Fatal("stateful official request manufactured a row")
	}
}

// TestOfficialChatToolRefusalSkipsOrdinaryCandidate proves the table's Chat
// tool refusal is a zero-send typed skip: the next ordinary candidate sends,
// while the official target never reads a credential, records an attempt or
// cools.
func TestOfficialChatToolRefusalSkipsOrdinaryCandidate(t *testing.T) {
	hosts := &thinkingHosts{}
	reads := &thinkingReads{}
	d, st := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
		{id: "official", baseURL: appOfficialBase, upstream: "gpt-6.1-terra"},
		{id: "good", baseURL: "https://good.invalid/v1", upstream: "vendor/good"},
	}, hosts, func(s *seams) { s.resolveCredential = reads.resolve })
	reads.reset()
	body := `{"model":"build","messages":[{"role":"user","content":"synthetic-official"}],"stream":false,"reasoning_effort":"high","tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}}}}]}`
	w, err := thinkingDispatch(d, "official-tools", body)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s hosts=%v", w.Code, err, w.Body.String(), hosts.counts)
	}
	waitCompletionIdle(t, d.queue)
	if hosts.count("api.openai.com") != 0 || hosts.count("good.invalid") != 1 {
		t.Fatalf("sends = %v", hosts.counts)
	}
	if reads.count("official") != 0 || reads.count("good") == 0 {
		t.Fatalf("credential reads = %v", reads.byID)
	}
	row := thinkingHistory(t, st)
	if row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Attempts[0].Provider != "good" {
		t.Fatalf("attempt metadata = %+v attempts=%+v", row.Request, row.Attempts)
	}
	if row.Request.FailoverSkips != "" || thinkingCooling(d, "official") != nil {
		t.Fatalf("typed skip affected durable or health state: skips=%q cooling=%v", row.Request.FailoverSkips, thinkingCooling(d, "official"))
	}
}

func TestOfficialChatUnlistedToolEffortAtEntry(t *testing.T) {
	const user = `{"role":"user","content":"hi"}`
	for _, tools := range []struct{ name, body string }{
		{"definitions", `{"model":"build","messages":[` + user + `],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]`},
		{"history_only", `{"model":"build","messages":[` + user +
			`,{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"ok"}]`},
	} {
		for _, effort := range []string{"", "none", "high", "future-level"} {
			name, control := effort, `,"reasoning_effort":`+fmt.Sprintf("%q", effort)
			if effort == "" {
				name, control = "omitted", ""
			}
			t.Run(tools.name+"/"+name, func(t *testing.T) {
				capture := &appOfficialCapture{}
				d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{{
					id: "official", baseURL: appOfficialBase, upstream: "gpt-9-preview",
				}}, capture.roundTrip(t, func(*http.Request) *http.Response {
					return hotResponse(http.StatusOK, hotOK)
				}))
				w, err := thinkingDispatch(d, "official-unlisted-tools", tools.body+control+`}`)
				if effort == "none" {
					if err != nil || w.Code != http.StatusOK {
						t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
					}
					if raw := appOfficialTop(t, capture.only(t))["reasoning_effort"]; string(raw) != `"none"` {
						t.Fatalf("sent reasoning_effort = %s, want none", raw)
					}
					return
				}
				if w.Code != http.StatusBadRequest || len(capture.bodies) != 0 {
					t.Fatalf("status=%d err=%v sends=%d, want 400 and zero sends", w.Code, err, len(capture.bodies))
				}
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != upstream.CodeThinkingUnsupported || !strings.Contains(refusal.Message, "field reasoning_effort") {
					t.Fatalf("err = %v, want thinking_unsupported for reasoning_effort", err)
				}
			})
		}
	}
}

// TestOfficialChatAllRefusedOrdinaryTerminal proves an all-official route with
// an unsupported off is a zero-send 400 without a credential read or row.
func TestOfficialChatAllRefusedOrdinaryTerminal(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		t.Run(fmt.Sprintf("attempts_%d", attempts), func(t *testing.T) {
			hosts := &thinkingHosts{}
			reads := &thinkingReads{}
			d, st := thinkingLegacyDispatcher(t, attempts, []thinkingTarget{
				{id: "refuse1", baseURL: appOfficialBase, upstream: "gpt-6.2-astra"},
				{id: "refuse2", baseURL: appOfficialBase, upstream: "gpt-6.2-astra"},
			}, hosts, func(s *seams) { s.resolveCredential = reads.resolve })
			reads.reset()
			body := `{"model":"build","messages":[{"role":"user","content":"synthetic-official"}],"stream":false,"reasoning_effort":"none"}`
			w, err := thinkingDispatch(d, "official-all-refused", body)
			if err == nil || w.Code != http.StatusBadRequest {
				t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
			}
			text := w.Body.String()
			for _, want := range []string{"thinking_unsupported", "gpt-6.2-astra", "reasoning_effort"} {
				if !strings.Contains(text, want) {
					t.Fatalf("terminal body %q lacks %q", text, want)
				}
			}
			for _, secret := range []string{`"none"`, "synthetic-official"} {
				if strings.Contains(text, secret) {
					t.Fatalf("terminal body echoed request content %q: %s", secret, text)
				}
			}
			waitCompletionIdle(t, d.queue)
			if hosts.counts != nil || reads.total != 0 {
				t.Fatalf("all-refused official route sent or read credentials: sends=%v reads=%v", hosts.counts, reads.byID)
			}
			if _, readErr := st.ReadHistoryDetail(context.Background(), "00000000000000000000000000000001"); readErr == nil {
				t.Fatal("all-refused official admission manufactured a request row")
			}
		})
	}
}

// TestInstanceOfficialModelSkip drives instance admission: the first real
// model's off is unsupported, so the compatible model sends and owns the single
// attempt.
func TestInstanceOfficialModelSkip(t *testing.T) {
	var calls atomic.Int64
	capture := &appOfficialCapture{}
	d, st := instanceDispatchFixtureDocument(t, 2, func(doc *credentials.RouterDocument) {
		doc.Providers[0].Protocol = protocol.OpenAIChat
		doc.Providers[0].BaseURL = appOfficialBase
		doc.Providers[0].Models[0].Upstream = "gpt-6.2-astra"
		doc.Providers[0].Models[1].Upstream = "gpt-5.4"
		doc.Links[0].Thinking = map[string]string{"large": "off", "small": "off"}
	}, capture.roundTrip(t, func(*http.Request) *http.Response {
		calls.Add(1)
		return instanceOK("gpt-5.4")
	}))
	body := `{"model":"build","messages":[{"role":"user","content":"synthetic-official"}],"stream":false}`
	w, err := thinkingDispatch(d, "instance-official", body)
	if err != nil || w.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("status=%d calls=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	top := appOfficialTop(t, capture.only(t))
	if got := appOfficialString(t, top["model"]); got != "gpt-5.4" {
		t.Fatalf("instance dispatch model = %q", got)
	}
	if raw := top["reasoning_effort"]; appOfficialString(t, raw) != "none" {
		t.Fatalf("reasoning_effort = %s", raw)
	}
	row, err := st.LoadTurnRequest(context.Background(), "00000000000000000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if row.AttemptCount != 1 || row.ModelID != "small" || row.UpstreamModel != "gpt-5.4" {
		t.Fatalf("instance terminal = %+v", row)
	}
	list, err := st.ReadAttempts(context.Background(), row.RequestID)
	if err != nil || len(list) != 1 || list[0].Model != "small" || list[0].UpstreamModel != "gpt-5.4" {
		t.Fatalf("instance attempts = %+v err=%v", list, err)
	}
	if thinkingCooling(d, "fake") != nil {
		t.Fatal("typed official skip cooled the provider")
	}
}

// TestInstanceOfficialResponsesCarryUsesEffectiveEffort covers B at the
// instance edge: a legal route overlay replaces the client's explicit none.
func TestInstanceOfficialResponsesCarryUsesEffectiveEffort(t *testing.T) {
	var calls atomic.Int64
	capture := &appOfficialCapture{}
	d, st := instanceDispatchFixtureDocument(t, 2, func(doc *credentials.RouterDocument) {
		doc.Providers[0].Protocol = protocol.OpenAIResponses
		doc.Providers[0].BaseURL = appOfficialBase
		doc.Providers[0].Models[0].Upstream = "gpt-5.5"
		doc.Providers[0].Models[1].Upstream = "gpt-5.4"
		doc.Links[0].Thinking = map[string]string{"large": "high"}
	}, capture.roundTrip(t, func(*http.Request) *http.Response {
		calls.Add(1)
		return hotResponse(http.StatusOK, `{"id":"resp_instance","model":"gpt-5.5","status":"completed","output":[{"type":"reasoning","id":"rs_instance","summary":[],"encrypted_content":"opaque"},{"type":"message","id":"msg_instance","role":"assistant","status":"completed","content":[{"type":"output_text","text":"answer","annotations":[]}]}]}`)
	}))
	d.reasoningCarry = testReasoningCarryStore(t)
	body := `{"model":"build","messages":[{"role":"user","content":"synthetic-official"}],"stream":false,"reasoning_effort":"none"}`
	w, err := thinkingDispatch(d, "instance-official-responses", body)
	if err != nil || w.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("status=%d calls=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	top := appOfficialTop(t, capture.only(t))
	if got := appOfficialString(t, top["model"]); got != "gpt-5.5" {
		t.Fatalf("instance dispatch model = %q", got)
	}
	var reasoning map[string]json.RawMessage
	if err := json.Unmarshal(top["reasoning"], &reasoning); err != nil {
		t.Fatalf("reasoning: %v (%v)", err, top)
	}
	if got := appOfficialString(t, reasoning["effort"]); got != "high" {
		t.Fatalf("reasoning.effort = %q", got)
	}
	if _, exists := top["reasoning_effort"]; exists {
		t.Fatalf("official Responses received a Chat control: %v", top)
	}
	if string(top["include"]) != `["reasoning.encrypted_content"]` {
		t.Fatal("resolved thinking must request encrypted content")
	}
	row, err := st.LoadTurnRequest(context.Background(), "00000000000000000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if row.AttemptCount != 1 || row.ModelID != "large" || row.UpstreamModel != "gpt-5.5" {
		t.Fatalf("instance terminal = %+v", row)
	}
}

// TestAllocationOfficialRefusalSkipsMember covers allocation admission: the
// first member's unsupported off is skipped before credentials or capacity, and
// the compatible member owns the binding.
func TestAllocationOfficialRefusalSkipsMember(t *testing.T) {
	reads := &thinkingReads{}
	doc := thinkingAllocationDocument(map[string]bool{}, []routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2)
	doc.Providers[0].Protocol = protocol.OpenAIChat
	doc.Providers[0].BaseURL = appOfficialBase
	doc.Providers[0].Models[0].Upstream = "gpt-6.2-astra"
	f := newAllocationAppFixture(t, doc, 50*time.Millisecond, thinkingAllocationReadsWrapper(reads))
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(http.StatusOK, hotOK), nil })
	body := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"synthetic-official"}],"stream":false,"reasoning_effort":"none"}`)
	w, err := thinkingAllocationRaw(f, "alloc-official", body)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s hosts=%v", w.Code, err, w.Body.String(), f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("api.openai.com") != 0 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("allocation sends = %v", f.transport.hosts)
	}
	if reads.count("a") != 0 || reads.count("b") == 0 {
		t.Fatalf("allocation credential reads = %v", reads.byID)
	}
	detail := f.history("alloc-official")
	if detail.Request.AttemptCount != 1 || len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "b" {
		t.Fatalf("allocation attempts = %+v %+v", detail.Request, detail.Attempts)
	}
	if detail.Request.FailoverSkips != "" {
		t.Fatalf("typed skip wrote durable skip rows: %q", detail.Request.FailoverSkips)
	}
	state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("alloc-official"), "build")
	if err != nil || len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) {
		t.Fatalf("allocation binding = %+v %v", state, err)
	}
	if thinkingCooling(f.d, "a") != nil {
		t.Fatal("typed official skip cooled the allocation member")
	}
}

// TestManagedFixedOfficialRefusalIsZeroSend keeps the managed fixed target: an
// unsupported off is a 400 before any capacity, attempt or send.
func TestManagedFixedOfficialRefusalIsZeroSend(t *testing.T) {
	templates := hotCatalog()
	templates[0].BaseURL = appOfficialBase
	templates[0].WireModel = "gpt-6.2-astra"
	calls := 0
	d, st, _, _, runtime := hotHarnessCatalogRT(t, seams{
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(http.StatusOK, hotOK), nil
		}),
	}, templates)
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-official-thinking")
	frozen := managedConsume(t, authority, permit.Receipt)
	body := json.RawMessage(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic managed official"}],"reasoning_effort":"none"}`)
	recorder := managedDispatch(d, authority, frozen, body)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("managed official refusal status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	for _, want := range []string{"thinking_unsupported", "gpt-6.2-astra", "reasoning_effort"} {
		if !strings.Contains(recorder.Body.String(), want) {
			t.Fatalf("managed refusal body %q lacks %q", recorder.Body.String(), want)
		}
	}
	if strings.Contains(recorder.Body.String(), `"none"`) || strings.Contains(recorder.Body.String(), "synthetic managed official") {
		t.Fatalf("managed refusal echoed request content: %s", recorder.Body.String())
	}
	if calls != 0 {
		t.Fatalf("managed fixed refusal reached upstream %d times", calls)
	}
	if _, err := st.LoadTurnRequest(context.Background(), "00000000000000000000000000000001"); err == nil {
		t.Fatal("managed fixed refusal manufactured a request row")
	}
}

// TestStrictOfficialRefusalIsZeroSend pins the strict edge: the fixed target is
// never replaced, and the official unsupported off is a 400 before any send.
func TestStrictOfficialRefusalIsZeroSend(t *testing.T) {
	templates := hotCatalog()
	templates[0].BaseURL = appOfficialBase
	templates[0].WireModel = "gpt-6.2-astra"
	calls := 0
	d, _, _, _, runtime := hotHarnessCatalogRT(t, seams{
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(http.StatusOK, hotOK), nil
		}),
	}, templates)
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictClaim(t, a, pair, "prompt-official", d)
	recorder := httptest.NewRecorder()
	body := json.RawMessage(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic official prompt"}],"reasoning_effort":"none"}`)
	err = d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-official-session"), body, a, claimed.Handle)
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != "thinking_unsupported" || recorder.Code != http.StatusBadRequest {
		t.Fatalf("strict official refusal err=%v status=%d body=%s", err, recorder.Code, recorder.Body.String())
	}
	if calls != 0 {
		t.Fatalf("strict official refusal reached upstream %d times", calls)
	}
	for _, want := range []string{"gpt-6.2-astra", "reasoning_effort"} {
		if !strings.Contains(recorder.Body.String(), want) {
			t.Fatalf("strict refusal body %q lacks %q", recorder.Body.String(), want)
		}
	}
	if strings.Contains(recorder.Body.String(), `"none"`) || strings.Contains(recorder.Body.String(), "synthetic official prompt") {
		t.Fatalf("strict refusal echoed request content: %s", recorder.Body.String())
	}
}

// TestOfficialLaterCandidateNotSentAfterSwitchableFailure keeps an
// inexpressible official candidate out of a mid-switch plan after a real
// fallback-eligible failure, without resurrecting it or reading its credential.
func TestOfficialLaterCandidateNotSentAfterSwitchableFailure(t *testing.T) {
	hosts := &thinkingHosts{status: http.StatusServiceUnavailable}
	reads := &thinkingReads{}
	d, st := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
		{id: "good", baseURL: "https://good.invalid/v1", upstream: "vendor/good"},
		{id: "official", baseURL: appOfficialBase, upstream: "gpt-6.2-astra"},
	}, hosts, func(s *seams) { s.resolveCredential = reads.resolve })
	reads.reset()
	body := `{"model":"build","messages":[{"role":"user","content":"synthetic-official"}],"stream":false,"reasoning_effort":"none"}`
	w, err := thinkingDispatch(d, "official-mid-switch", body)
	if err == nil || w.Code != http.StatusBadGateway {
		t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	if hosts.count("good.invalid") != 1 || hosts.count("api.openai.com") != 0 {
		t.Fatalf("mid-switch sends = %v", hosts.counts)
	}
	if reads.count("official") != 0 {
		t.Fatalf("inexpressible official later target resolved a credential: %v", reads.byID)
	}
	row := thinkingHistory(t, st)
	if row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Attempts[0].Provider != "good" {
		t.Fatalf("mid-switch attempts = %+v %+v", row.Request, row.Attempts)
	}
	if row.Request.FailoverSkips != "" {
		t.Fatalf("typed official skip wrote durable skip rows: %q", row.Request.FailoverSkips)
	}
	if thinkingCooling(d, "official") != nil {
		t.Fatal("typed official skip cooled the inexpressible target")
	}
}
