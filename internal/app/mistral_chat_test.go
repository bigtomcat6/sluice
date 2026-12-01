package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
	"sluice/internal/session"
)

const mistralTestURL = "https://api.mistral.ai/v1/chat/completions"

func mistralFixture(t *testing.T, attempts int, provider string, rt roundTripFunc) *Dispatcher {
	t.Helper()
	d, _ := attemptDispatcher(t, attempts, rt)
	doc, err := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range doc.Providers {
		if doc.Providers[i].ID == provider {
			doc.Providers[i].BaseURL = "https://api.mistral.ai/v1"
		}
	}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
	return d
}

func mistralDispatch(t *testing.T, d *Dispatcher, rc configured.RequestContext, raw string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	if err := d.DispatchRequest(context.Background(), w, rc, http.Header{"X-Session-Id": {"mistral-test"}}, json.RawMessage(raw)); err != nil || w.Code != http.StatusOK {
		t.Fatalf("dispatch: status=%d err=%v body=%s", w.Code, err, w.Body)
	}
	return w
}

// A fake at the transport boundary rejects the fields the official endpoint
// rejects. It can never make a real network call.
func mistralFakeBody(t *testing.T, r *http.Request) (map[string]json.RawMessage, []map[string]json.RawMessage, *http.Response) {
	t.Helper()
	if r.URL.String() != mistralTestURL {
		t.Fatalf("unexpected upstream %s", r.URL)
	}
	var top map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&top); err != nil {
		t.Fatal(err)
	}
	var messages []map[string]json.RawMessage
	if err := json.Unmarshal(top["messages"], &messages); err != nil {
		t.Fatal(err)
	}
	reject := func(field string) *http.Response {
		t.Errorf("official Mistral request retained %s", field)
		return hotResponse(422, `{"detail":[{"type":"extra_forbidden","msg":"Extra inputs are not permitted"}]}`)
	}
	if _, ok := top["store"]; ok {
		return top, messages, reject("store")
	}
	for _, m := range messages {
		for _, field := range []string{"reasoning_content", "reasoning", "reasoning_details"} {
			if _, ok := m[field]; ok {
				return top, messages, reject(field)
			}
		}
	}
	return top, messages, nil
}

func TestMistralChatFirstStream(t *testing.T) {
	const sse = "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	calls := 0
	d := mistralFixture(t, 1, "fake", func(r *http.Request) (*http.Response, error) {
		calls++
		top, _, refusal := mistralFakeBody(t, r)
		if refusal != nil {
			return refusal, nil
		}
		if string(top["stream_options"]) != `{"include_usage":false,"vendor":9007199254740993}` || r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("stream options=%s accept=%s", top["stream_options"], r.Header.Get("Accept"))
		}
		resp := hotResponse(200, sse)
		resp.Header.Set("Content-Type", "text/event-stream")
		return resp, nil
	})
	w := mistralDispatch(t, d, configured.RequestContext{Resource: "chat"}, `{"model":"build","store":false,"stream":true,"stream_options":{"include_usage":false,"vendor":9007199254740993},"messages":[{"role":"user","content":"hello"}]}`)
	if calls != 1 || w.Body.String() != sse {
		t.Fatalf("first stream: sends=%d body=%s", calls, w.Body)
	}
}

func TestMistralChatToolRoundTrip(t *testing.T) {
	const callsJSON = `[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"n\":9007199254740993}"}}]`
	const reply = `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning_content":" think first ","reasoning":"secondary","tool_calls":` + callsJSON + `},"finish_reason":"tool_calls"}]}`
	const tools = `[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]`
	calls := 0
	d := mistralFixture(t, 1, "fake", func(r *http.Request) (*http.Response, error) {
		calls++
		top, messages, refusal := mistralFakeBody(t, r)
		if refusal != nil {
			return refusal, nil
		}
		if calls == 1 {
			return hotResponse(200, reply), nil
		}
		if calls != 2 || len(messages) != 7 {
			t.Fatalf("tool roundtrip: sends=%d messages=%d", calls, len(messages))
		}
		if string(top["tools"]) != tools || string(messages[5]["tool_calls"]) != callsJSON || string(messages[6]["tool_call_id"]) != `"call_1"` || string(messages[6]["content"]) != `"tool result"` {
			t.Errorf("tool declaration, call or result changed: %s / %v", top["tools"], messages[5:])
		}
		for i, want := range map[int]string{
			0: `"earlier"`,
			1: `[{"type":"thinking","thinking":[{"type":"text","text":"alias"}]},{ "type":"text", "text":"visible", "vendor":9007199254740993 }]`,
			3: `"no thinking"`,
			5: `[{"type":"thinking","thinking":[{"type":"text","text":" think first "}]}]`,
		} {
			if got := string(messages[i]["content"]); got != want {
				t.Errorf("message %d: got %s want %s", i, got, want)
			}
		}
		var parts []struct {
			Type     string
			Text     string
			Thinking []struct{ Type, Text string }
		}
		if err := json.Unmarshal(messages[2]["content"], &parts); err != nil || len(parts) != 2 || parts[0].Type != "thinking" || len(parts[0].Thinking) != 2 || parts[0].Thinking[0].Type != "text" || strings.Contains(parts[0].Thinking[0].Text, "synthetic-prompt") || parts[0].Thinking[1].Type != "text" || !strings.HasSuffix(parts[0].Thinking[1].Text, " summary") || parts[1].Type != "text" || parts[1].Text != "answer" {
			t.Errorf("reasoning details must be masked before egress and retain the visible answer: %s", messages[2]["content"])
		}
		return hotResponse(200, hotOK), nil
	})
	svc, _ := privacyFixture(t, d, true, "")
	policy := svc.Inspect()
	policy.Settings.Words = append(policy.Settings.Words, "text")
	if _, err := svc.Update(context.Background(), privacy.UpdateRequest{BaseRevision: policy.Revision, Settings: policy.Settings}); err != nil {
		t.Fatal(err)
	}
	rc := configured.RequestContext{Resource: "chat"}
	w := mistralDispatch(t, d, rc, `{"model":"build","tools":`+tools+`,"messages":[{"role":"user","content":"run lookup"}]}`)
	var answer struct {
		Choices []struct{ Message json.RawMessage }
	}
	if w.Body.String() != reply || json.Unmarshal(w.Body.Bytes(), &answer) != nil || len(answer.Choices) != 1 {
		t.Fatalf("first tool response changed: %s", w.Body)
	}
	mistralDispatch(t, d, rc, `{"model":"build","tools":`+tools+`,"messages":[
		{"role":"user","content":"earlier","reasoning":"non-assistant"},
		{"role":"assistant","content":[{ "type":"text", "text":"visible", "vendor":9007199254740993 }],"reasoning":"alias"},
		{"role":"assistant","content":"answer","reasoning_details":[{"type":"reasoning.text","text":"synthetic-prompt","signature":"opaque"},{"summary":" summary"}]},
		{"role":"assistant","content":"no thinking","reasoning_content":" \n\t "},
		{"role":"user","content":"run lookup"},`+string(answer.Choices[0].Message)+`,
		{"role":"tool","tool_call_id":"call_1","content":"tool result","reasoning_details":null}]}`)
	if calls != 2 {
		t.Fatalf("tool roundtrip sends=%d", calls)
	}
}

func TestMistralChatHandoffKeepsOtherProviderBytes(t *testing.T) {
	const messages = `[{ "role":"user","content":"question" },{"role":"assistant","content":"answer","reasoning":"think"},{"role":"user","content":"next"}]`
	const raw = `{"model":"build","store":false,"messages":` + messages + `}`
	for _, tc := range []struct {
		name, mistralProvider, otherURL, otherModel string
		mistralAttempt                              int
	}{
		{"from Mistral", "fake", "https://b.invalid/v1/chat/completions", "b/large", 1},
		{"to Mistral", "b", "http://127.0.0.1:12345/v1/chat/completions", "vendor/large", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			d := mistralFixture(t, 2, tc.mistralProvider, func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == tc.mistralAttempt {
					_, got, refusal := mistralFakeBody(t, r)
					if refusal != nil {
						return refusal, nil
					}
					if len(got) != 3 || !strings.Contains(string(got[1]["content"]), `"type":"thinking"`) {
						t.Errorf("Mistral did not receive thinking: %v", got)
					}
				} else {
					want := `{"messages":` + messages + `,"model":"` + tc.otherModel + `","store":false}`
					body, err := io.ReadAll(r.Body)
					if r.URL.String() != tc.otherURL || err != nil || string(body) != want {
						t.Errorf("handoff changed target or body: %s %s %v", r.URL, body, err)
					}
				}
				if calls == 1 {
					return hotResponse(503, `{}`), nil
				}
				return hotResponse(200, hotOK), nil
			})
			mistralDispatch(t, d, configured.RequestContext{Resource: "chat"}, raw)
			if calls != 2 {
				t.Fatalf("handoff sends=%d", calls)
			}
		})
	}
}

// Each reasoning detail keeps its own text block, so a policy rule anchored to
// one detail's text matches it even after the rewrite into thinking content.
func TestMistralChatAnchoredPrivacyPerDetail(t *testing.T) {
	const raw = `{"model":"build","messages":[
		{"role":"user","content":"question"},
		{"role":"assistant","content":"answer","reasoning_details":[{"type":"reasoning.text","text":"FIRST-abcdefgh"},{"summary":"SECOND-ijklmnop"}]},
		{"role":"user","content":"next"}]}`
	var sent []byte
	d := mistralFixture(t, 1, "fake", func(r *http.Request) (*http.Response, error) {
		_, messages, refusal := mistralFakeBody(t, r)
		if refusal != nil {
			return refusal, nil
		}
		if len(messages) != 3 {
			t.Fatalf("messages=%d", len(messages))
		}
		sent = append([]byte(nil), messages[1]["content"]...)
		return hotResponse(200, hotOK), nil
	})
	svc, _ := privacyFixture(t, d, true, "mask")
	policy := svc.Inspect()
	policy.Settings.Rules = []privacy.Rule{
		{Kind: "FIRST", Regex: `^FIRST-[a-z]{8}$`},
		{Kind: "SECOND", Regex: `^SECOND-[a-z]{8}$`},
	}
	policy.Settings.Actions["FIRST"], policy.Settings.Actions["SECOND"] = "mask", "mask"
	if _, err := svc.Update(context.Background(), privacy.UpdateRequest{BaseRevision: policy.Revision, Settings: policy.Settings}); err != nil {
		t.Fatal(err)
	}
	mistralDispatch(t, d, configured.RequestContext{Resource: "chat"}, raw)
	var parts []struct {
		Type     string
		Text     string
		Thinking []struct{ Type, Text string }
	}
	if err := json.Unmarshal(sent, &parts); err != nil || len(parts) != 2 || parts[0].Type != "thinking" || len(parts[0].Thinking) != 2 {
		t.Fatalf("thinking shape changed: %s (%v)", sent, err)
	}
	first, second := parts[0].Thinking[0].Text, parts[0].Thinking[1].Text
	if !strings.HasPrefix(first, "{{FIRST_") || !strings.HasPrefix(second, "{{SECOND_") || parts[1].Text != "answer" {
		t.Fatalf("anchored rules did not mask each detail separately: %q / %q", first, second)
	}
}

// A plain 16 MiB Chat body fits the fallback shared budget once the Mistral
// rewrite no longer reserves its conversion envelope unconditionally.
func TestMistralChatPlainLargeBodyDoesNotReserveConversion(t *testing.T) {
	body := json.RawMessage(`{"messages":[{"role":"user","content":"` + strings.Repeat("a", 16<<20) + `"}]}`)
	if requestbudget.ConversionBound(int64(len(body))) <= requestbudget.FallbackBudget {
		t.Fatal("test premise: the conversion envelope must not fit the fallback budget")
	}
	budget := requestbudget.NewBudget(requestbudget.FallbackBudget)
	limits := requestbudget.Limits{HardCap: requestbudget.DefaultHardCap, Budget: budget}
	limits.Hold = limits.NewHold()
	defer limits.Hold.Release()
	ctx := requestbudget.WithLimits(context.Background(), limits)
	route := configured.Route{API: "openai-compatible", BaseURL: "https://api.mistral.ai/v1"}
	if _, err := (&Dispatcher{}).prepareBody(ctx, route, body, false, "synthetic-key", ""); err != nil {
		t.Fatalf("plain body refused under the fallback budget: %v", err)
	}
	if held, want := limits.Hold.Representation(), requestbudget.AssemblyBound(int64(len(body)), 0); held != want {
		t.Fatalf("hold=%d want=%d; a plain body reserved conversion memory", held, want)
	}
	if budget.Held() != requestbudget.AssemblyBound(int64(len(body)), 0) {
		t.Fatalf("budget held=%d", budget.Held())
	}
}

func TestMistralChatConvertedToolHistory(t *testing.T) {
	calls := 0
	d := mistralFixture(t, 1, "fake", func(r *http.Request) (*http.Response, error) {
		calls++
		_, messages, refusal := mistralFakeBody(t, r)
		if refusal != nil {
			return refusal, nil
		}
		if len(messages) != 3 || string(messages[1]["content"]) != `[{"type":"thinking","thinking":[{"type":"text","text":"use lookup"}]}]` || !strings.Contains(string(messages[1]["tool_calls"]), `"id":"call_1"`) || string(messages[2]["tool_call_id"]) != `"call_1"` {
			t.Errorf("converted tool history: %v", messages)
		}
		return hotResponse(200, hotOK), nil
	})
	mistralDispatch(t, d, configured.RequestContext{Resource: string(protocol.OpenAIResponses), Protocol: protocol.OpenAIResponses}, `{"model":"build","store":false,"input":[
		{"type":"message","role":"user","content":"question"},
		{"type":"reasoning","summary":[{"type":"summary_text","text":"use lookup"}]},
		{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":"tool result"}]}`)
	if calls != 1 {
		t.Fatalf("converted sends=%d", calls)
	}
}
