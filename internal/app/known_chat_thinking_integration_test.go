package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"sluice/internal/catalog/thinking"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
)

// knownChatTarget is one exact provider target whose fake upstream accepts only
// the thinking control its live endpoint accepts and defaults to no reasoning.
type knownChatTarget struct {
	name      string
	baseURL   string
	wireModel string
	style     string
	mistral   bool
}

var knownChatTargets = []knownChatTarget{
	{
		name:      "AMD",
		baseURL:   "https://developer.amd.com.cn/radeon/api/v1",
		wireModel: "DeepSeek-V4-Flash",
		style:     thinking.StyleChatTemplate,
	},
	{
		name:      "Mistral",
		baseURL:   thinking.MistralChatBaseURL,
		wireModel: "deepseek-v4-1-flash-1017",
		mistral:   true,
	},
}

type knownChatCase struct {
	name, controls string
	wantReasoning  bool
	refusalField   string
}

func (target knownChatTarget) cases() []knownChatCase {
	off := []knownChatCase{
		{name: "off_reasoning_effort_none", controls: `"reasoning_effort":"none"`},
		{name: "off_thinking_disabled", controls: `"thinking":{"type":"disabled"}`},
		{name: "off_enable_thinking_false", controls: `"enable_thinking":false`},
		{name: "off_template_switch_false", controls: `"chat_template_kwargs":{"thinking":false}`},
		{name: "off_reasoning_effort_none_object", controls: `"reasoning":{"effort":"none"}`},
	}
	cases := []knownChatCase{
		{name: "omitted_default_on", wantReasoning: true},
		{name: "on_thinking_enabled", controls: `"thinking":{"type":"enabled"}`, wantReasoning: true},
		{name: "high", controls: `"reasoning_effort":"high"`, wantReasoning: true},
		{name: "max", controls: `"reasoning_effort":"max"`, wantReasoning: true},
	}
	cases = append(cases, off...)
	if target.mistral {
		cases = append(cases,
			knownChatCase{name: "unsupported_low", controls: `"reasoning_effort":"low"`, refusalField: "reasoning_effort"},
			knownChatCase{name: "unsupported_medium", controls: `"reasoning_effort":"medium"`, refusalField: "reasoning_effort"},
		)
	} else {
		cases = append(cases,
			knownChatCase{name: "low", controls: `"reasoning_effort":"low"`, wantReasoning: true},
			knownChatCase{name: "medium", controls: `"reasoning_effort":"medium"`, wantReasoning: true},
			knownChatCase{name: "unreadable_thinking_type", controls: `"thinking":{"type":"vendor"}`, refusalField: "thinking"},
		)
	}
	return cases
}

// knownChatHarness uses the production document compiler through the mutation
// composition, keeps only the target's exact row and one attempt, and routes the
// build link to that single provider so a refusal cannot be masked by a peer.
func knownChatHarness(t *testing.T, target knownChatTarget, rt http.RoundTripper) *Dispatcher {
	t.Helper()
	d, runtime, _, path, _ := c2MutationCompositionFull(t, func(s *seams) {
		s.roundTrip = rt
	})
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	doc.Models = []credentials.RouterModel{{
		ID: "large", ContextLimit: config.DeclarationLimit.Context, OutputLimit: config.DeclarationLimit.Output,
	}}
	provider := &doc.Providers[0]
	provider.BaseURL = target.baseURL
	provider.ThinkingStyle = target.style
	provider.Models = []credentials.RouterProviderModel{{Model: "large", Upstream: target.wireModel}}
	doc.Links[0].Models = []string{"large"}
	doc.Links[0].Model = "large"
	doc.Links[0].Route = []routepolicy.Card{{Provider: provider.ID}}
	doc.Links[0].Providers = nil
	doc.Links[0].Failover = nil
	doc.Links[0].Attempts = 1
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links,
	}); err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
	if err := d.router.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	return d
}

func knownChatBody(stream bool, controls string) json.RawMessage {
	raw := `{"model":"build","messages":[{"role":"user","content":"known-prompt"}]`
	if stream {
		raw += `,"stream":true`
	}
	if controls != "" {
		raw += "," + controls
	}
	return json.RawMessage(raw + "}")
}

func knownChatDispatch(d *Dispatcher, session string, body json.RawMessage) (*httptest.ResponseRecorder, error) {
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "build", Resource: "chat"},
		http.Header{"X-Session-Id": {session}}, body)
	return w, err
}

func (target knownChatTarget) fakeRoundTrip(t *testing.T, body []byte) (bool, bool, *http.Response) {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Errorf("%s fake could not decode request: %v", target.name, err)
		return false, false, hotResponse(http.StatusBadRequest, `{}`)
	}
	var envelope struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &envelope)
	reasoning := false
	if target.mistral {
		for _, field := range []string{"store", "thinking", "reasoning", "enable_thinking", "chat_template_kwargs"} {
			if _, exists := top[field]; exists {
				t.Errorf("%s fake received forbidden %s", target.name, field)
				return false, envelope.Stream, hotResponse(http.StatusBadRequest, `{}`)
			}
		}
		raw, exists := top["reasoning_effort"]
		if !exists {
			t.Errorf("%s fake received no reasoning_effort", target.name)
			return false, envelope.Stream, hotResponse(http.StatusBadRequest, `{}`)
		}
		var effort string
		if err := json.Unmarshal(raw, &effort); err != nil {
			t.Errorf("%s fake received unreadable reasoning_effort", target.name)
			return false, envelope.Stream, hotResponse(http.StatusBadRequest, `{}`)
		}
		switch effort {
		case "high", "max":
			reasoning = true
		case "none":
		default:
			t.Errorf("%s fake received unverified effort %q", target.name, effort)
			return false, envelope.Stream, hotResponse(http.StatusBadRequest, `{}`)
		}
		return reasoning, envelope.Stream, nil
	}
	for _, field := range []string{"thinking", "reasoning", "enable_thinking"} {
		if _, exists := top[field]; exists {
			t.Errorf("%s fake received forbidden %s", target.name, field)
			return false, envelope.Stream, hotResponse(http.StatusBadRequest, `{}`)
		}
	}
	raw, exists := top["chat_template_kwargs"]
	if !exists {
		t.Errorf("%s fake received no chat_template_kwargs", target.name)
		return false, envelope.Stream, hotResponse(http.StatusBadRequest, `{}`)
	}
	var kwargs map[string]json.RawMessage
	if err := json.Unmarshal(raw, &kwargs); err != nil || len(kwargs) != 1 {
		t.Errorf("%s fake received unexpected chat_template_kwargs: %s", target.name, raw)
		return false, envelope.Stream, hotResponse(http.StatusBadRequest, `{}`)
	}
	raw, exists = kwargs["thinking"]
	if !exists {
		t.Errorf("%s fake received no template thinking switch", target.name)
		return false, envelope.Stream, hotResponse(http.StatusBadRequest, `{}`)
	}
	if err := json.Unmarshal(raw, &reasoning); err != nil {
		t.Errorf("%s fake received unreadable template switch: %s", target.name, raw)
		return false, envelope.Stream, hotResponse(http.StatusBadRequest, `{}`)
	}
	if raw, exists := top["reasoning_effort"]; exists {
		var effort string
		switch {
		case json.Unmarshal(raw, &effort) != nil:
			t.Errorf("%s fake received unreadable effort: %s", target.name, raw)
			return false, envelope.Stream, hotResponse(http.StatusBadRequest, `{}`)
		case effort != "none" && effort != "low" && effort != "medium" && effort != "high" && effort != "max":
			t.Errorf("%s fake received unverified effort %q", target.name, effort)
			return false, envelope.Stream, hotResponse(http.StatusBadRequest, `{}`)
		}
	}
	return reasoning, envelope.Stream, nil
}

func knownChatReply(reasoning, stream bool) *http.Response {
	if !stream {
		message := `{"role":"assistant","content":"known-answer"`
		if reasoning {
			message += `,"reasoning_content":"known-reasoning"`
		}
		message += `}`
		return hotResponse(http.StatusOK, `{"choices":[{"index":0,"message":`+message+`,"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_cache_hit_tokens":3}}`)
	}
	delta := `{"content":"known-answer"}`
	if reasoning {
		delta = `{"reasoning_content":"known-reasoning","content":"known-answer"}`
	}
	body := "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":" + delta + ",\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	response := hotResponse(http.StatusOK, body)
	response.Header.Set("Content-Type", "text/event-stream")
	return response
}

func knownChatAssertReply(t *testing.T, body string, stream, wantReasoning bool) {
	t.Helper()
	if !strings.Contains(body, `"known-answer"`) {
		t.Fatalf("response lost the answer: %s", body)
	}
	if got := strings.Contains(body, `"known-reasoning"`); got != wantReasoning {
		t.Fatalf("reasoning presence = %v, want %v: %s", got, wantReasoning, body)
	}
	if stream && wantReasoning {
		knownChatAssertStream(t, body)
	}
}

// knownChatAssertStream pins the approved order at the real relay edge: the
// role frame comes first, and reasoning plus answer arrive in the same frame.
func knownChatAssertStream(t *testing.T, body string) {
	t.Helper()
	role, combined := -1, false
	for index, frame := range strings.Split(body, "\n\n") {
		const prefix = "data: "
		if !strings.HasPrefix(frame, prefix) {
			continue
		}
		payload := strings.TrimPrefix(frame, prefix)
		if payload == "[DONE]" {
			continue
		}
		var event struct {
			Choices []struct {
				Delta map[string]json.RawMessage `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(payload), &event) != nil || len(event.Choices) != 1 {
			continue
		}
		delta := event.Choices[0].Delta
		if string(delta["role"]) == `"assistant"` {
			if role == -1 {
				role = index
			}
			if _, exists := delta["reasoning_content"]; exists {
				t.Fatalf("role frame carried reasoning: %s", body)
			}
		}
		if raw, exists := delta["reasoning_content"]; exists {
			if role == -1 || index < role {
				t.Fatalf("reasoning arrived before the role frame: %s", body)
			}
			if string(raw) != `"known-reasoning"` || string(delta["content"]) != `"known-answer"` {
				t.Fatalf("reasoning and answer were not relayed in one frame: %s", body)
			}
			combined = true
		}
	}
	if role == -1 || !combined {
		t.Fatalf("missing role frame or same-frame reasoning: %s", body)
	}
}

func TestKnownChatThinkingFakeUpstream(t *testing.T) {
	for _, target := range knownChatTargets {
		t.Run(target.name, func(t *testing.T) {
			var calls atomic.Int64
			d := knownChatHarness(t, target, hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("%s fake read request: %v", target.name, err)
					return hotResponse(http.StatusBadRequest, `{}`), nil
				}
				calls.Add(1)
				reasoning, stream, refusal := target.fakeRoundTrip(t, body)
				if refusal != nil {
					return refusal, nil
				}
				return knownChatReply(reasoning, stream), nil
			}))
			for index, tc := range target.cases() {
				for _, stream := range []bool{false, true} {
					mode := "nonstream"
					if stream {
						mode = "stream"
					}
					t.Run(tc.name+"/"+mode, func(t *testing.T) {
						before := calls.Load()
						w, err := knownChatDispatch(d, fmt.Sprintf("known-%s-%d-%t", target.name, index, stream), knownChatBody(stream, tc.controls))
						if tc.refusalField != "" {
							if err == nil || w.Code != http.StatusBadRequest {
								t.Fatalf("refusal status=%d err=%v body=%s", w.Code, err, w.Body.String())
							}
							assertAppCode(t, err, "thinking_unsupported")
							for _, want := range []string{target.wireModel, "field " + tc.refusalField} {
								if !strings.Contains(w.Body.String(), want) {
									t.Fatalf("refusal body %q lacks %q", w.Body.String(), want)
								}
							}
							if calls.Load() != before {
								t.Fatalf("refused intent reached the fake upstream")
							}
							return
						}
						if err != nil || w.Code != http.StatusOK {
							t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
						}
						knownChatAssertReply(t, w.Body.String(), stream, tc.wantReasoning)
					})
				}
			}
		})
	}
}

const (
	knownToolCalls = `[{"id":"call_known","type":"function","function":{"name":"lookup","arguments":"{\"n\":1}"}}]`
	knownTools     = `[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]`
)

// checkToolHistory proves the second real round still carries the assistant's
// reasoning: unchanged reasoning_content on AMD, thinking parts on Mistral.
func (target knownChatTarget) checkToolHistory(t *testing.T, body []byte) {
	t.Helper()
	var top struct {
		Messages []map[string]json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &top); err != nil || len(top.Messages) != 3 {
		t.Fatalf("%s tool history messages = %d, err=%v", target.name, len(top.Messages), err)
	}
	assistant := top.Messages[1]
	if _, exists := assistant["tool_calls"]; !exists {
		t.Fatalf("%s tool history lost tool_calls: %s", target.name, assistant["tool_calls"])
	}
	if target.mistral {
		if _, exists := assistant["reasoning_content"]; exists {
			t.Fatalf("Mistral tool history kept reasoning_content: %s", assistant)
		}
		var parts []struct {
			Type     string `json:"type"`
			Thinking []struct {
				Text string `json:"text"`
			} `json:"thinking"`
		}
		if err := json.Unmarshal(assistant["content"], &parts); err != nil || len(parts) != 1 || parts[0].Type != "thinking" ||
			len(parts[0].Thinking) != 1 || parts[0].Thinking[0].Text != "known-tool-thinking" {
			t.Fatalf("Mistral tool history thinking = %s, err=%v", assistant["content"], err)
		}
	} else if string(assistant["reasoning_content"]) != `"known-tool-thinking"` {
		t.Fatalf("AMD tool history reasoning_content = %s", assistant["reasoning_content"])
	}
	if string(top.Messages[2]["tool_call_id"]) != `"call_known"` {
		t.Fatalf("%s tool result changed: %s", target.name, top.Messages[2])
	}
}

func TestKnownChatThinkingSecondToolRound(t *testing.T) {
	for _, target := range knownChatTargets {
		t.Run(target.name, func(t *testing.T) {
			calls := 0
			d := knownChatHarness(t, target, hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("%s fake read tool request: %v", target.name, err)
					return hotResponse(http.StatusBadRequest, `{}`), nil
				}
				calls++
				reasoning, stream, refusal := target.fakeRoundTrip(t, body)
				if refusal != nil {
					return refusal, nil
				}
				if calls == 1 {
					reply := `{"choices":[{"index":0,"message":{"role":"assistant","content":null,` +
						`"reasoning_content":"known-tool-thinking","tool_calls":` + knownToolCalls + `},"finish_reason":"tool_calls"}]}`
					return hotResponse(http.StatusOK, reply), nil
				}
				target.checkToolHistory(t, body)
				return knownChatReply(reasoning, stream), nil
			}))

			first, err := knownChatDispatch(d, "known-tool-"+target.name,
				json.RawMessage(`{"model":"build","stream":false,"tools":`+knownTools+`,"messages":[{"role":"user","content":"run lookup"}]}`))
			if err != nil || first.Code != http.StatusOK {
				t.Fatalf("first tool status=%d err=%v body=%s", first.Code, err, first.Body.String())
			}
			var reply struct {
				Choices []struct {
					Message json.RawMessage `json:"message"`
				} `json:"choices"`
			}
			if json.Unmarshal(first.Body.Bytes(), &reply) != nil || len(reply.Choices) != 1 {
				t.Fatalf("%s first tool response shape: %s", target.name, first.Body.String())
			}
			assistant := string(reply.Choices[0].Message)
			if !strings.Contains(assistant, "known-tool-thinking") {
				t.Fatalf("%s first tool response lost reasoning: %s", target.name, assistant)
			}
			second, err := knownChatDispatch(d, "known-tool-"+target.name,
				json.RawMessage(`{"model":"build","stream":false,"tools":`+knownTools+`,"messages":[{"role":"user","content":"run lookup"},`+
					assistant+`,{"role":"tool","tool_call_id":"call_known","content":"result"}]}`))
			if err != nil || second.Code != http.StatusOK || calls != 2 {
				t.Fatalf("second tool status=%d calls=%d err=%v body=%s", second.Code, calls, err, second.Body.String())
			}
			knownChatAssertReply(t, second.Body.String(), false, true)
		})
	}
}
