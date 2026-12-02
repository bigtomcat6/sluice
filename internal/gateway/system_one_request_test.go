package gateway

// T4 synthetic fixtures only: the names, models and values are neutral and do
// not claim that a real vendor or model produced this exchange.

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
)

const systemOneAdmissionFixture = `{"model":"build","state":{
	"messages":[{"role":"user","content":"inside-state"}],
	"big":123456789012345678901234567890,"exponent":1.2300e+45,
	"tiny":1e-1000,"negzero":-0.0,"text":"<>&\u4e2d",
	"model":"inside-state","signature":"inside-state","stream":true},
	"questions":{
	 "kind":{"type":"choice","instructions":"Pick one.","criteria":{"a":null,"b":"second"}},
	 "quality":{"type":"score","criteria":[123456789012345678901234567890,1e-1000]},
	 "risky":{"type":"noul","criteria":{"nested":{"ok":true}}}}}`

func systemOneRequest(t *testing.T, body string) ValidatedRequest {
	t.Helper()
	return nativeRequest(t, configured.RequestContext{Resource: "system-one", Protocol: protocol.SystemOne}, body)
}

func TestSystemOneNativeAdmission(t *testing.T) {
	req := systemOneRequest(t, systemOneAdmissionFixture)
	if req.Model != "build" || req.Protocol != protocol.SystemOne || req.Stream || req.TurnKind != "new_turn" {
		t.Fatalf("admission facts = %+v", req)
	}
	if string(req.Body) != systemOneAdmissionFixture {
		t.Fatalf("raw body changed: %s", req.Body)
	}
	top, err := decodeTopLevel(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(top) != 3 {
		t.Fatalf("admission invented protocol fields: %s", req.Body)
	}
	for _, key := range []string{"model", "state", "questions"} {
		if _, exists := top[key]; !exists {
			t.Fatalf("admission lost %q: %s", key, req.Body)
		}
	}
	// state is opaque business data even when it names protocol or conversation
	// members; it must not change the route or turn.
	if !bytes.Contains(req.Body, []byte(`"model":"inside-state"`)) ||
		!bytes.Contains(req.Body, []byte(`"messages":[{"role":"user"`)) {
		t.Fatalf("opaque state was rewritten: %s", req.Body)
	}

	for name, body := range map[string]string{
		"string state": `{"model":"build","state":"plain text","questions":{"q":{"type":"noul"}}}`,
		"array state":  `{"model":"build","state":["describe",{"image":"synthetic"}],"questions":{"q":{"type":"noul"}}}`,
		"object instructions": `{"model":"build","state":{},"questions":{"q":{"type":"noul",
			"instructions":{"task":"Identify unsolicited advertising."}}}}`,
		"single choice": `{"model":"build","state":{},"questions":{"q":{"type":"choice","criteria":{"a":"only"}}}}`,
	} {
		t.Run("accepted/"+name, func(t *testing.T) {
			if req := systemOneRequest(t, body); req.Model != "build" || string(req.Body) != body {
				t.Fatalf("accepted request facts = %+v", req)
			}
		})
	}

	const valid = `"state":{},"questions":{"q":{"type":"noul"}}`
	for _, tc := range []struct{ name, body, code string }{
		{"missing model", `{` + valid + `}`, CodeInvalidRequest},
		{"null model", `{"model":null,` + valid + `}`, CodeInvalidRequest},
		{"numeric model", `{"model":1,` + valid + `}`, CodeInvalidRequest},
		{"empty model", `{"model":"",` + valid + `}`, CodeInvalidRequest},
		{"route with space", `{"model":"Bad Route",` + valid + `}`, CodeInvalidRequest},
		{"route with slash", `{"model":"a/b",` + valid + `}`, CodeInvalidRequest},
		{"route leading digit", `{"model":"1build",` + valid + `}`, CodeInvalidRequest},
		{"stream true", `{"model":"build",` + valid + `,"stream":true}`, CodeUnsupportedFeature},
		{"stream false", `{"model":"build",` + valid + `,"stream":false}`, CodeUnsupportedFeature},
		{"stream null", `{"model":"build",` + valid + `,"stream":null}`, CodeUnsupportedFeature},
		{"top messages", `{"model":"build","messages":[{"role":"user","content":"x"}],` + valid + `}`, CodeUnsupportedFeature},
		{"top tools", `{"model":"build","tools":[],` + valid + `}`, CodeUnsupportedFeature},
		{"top thinking", `{"model":"build","thinking":{"type":"enabled"},` + valid + `}`, CodeUnsupportedFeature},
		{"top max tokens", `{"model":"build","max_tokens":10,` + valid + `}`, CodeUnsupportedFeature},
		{"top stream options", `{"model":"build","stream_options":{"include_usage":true},` + valid + `}`, CodeUnsupportedFeature},
		{"top conversation state", `{"model":"build","store":true,` + valid + `}`, CodeUnsupportedFeature},
		{"top previous response", `{"model":"build","previous_response_id":"synthetic",` + valid + `}`, CodeUnsupportedFeature},
		{"missing state", `{"model":"build","questions":{"q":{"type":"noul"}}}`, CodeInvalidRequest},
		{"null state", `{"model":"build","state":null,"questions":{"q":{"type":"noul"}}}`, CodeInvalidRequest},
		{"number state", `{"model":"build","state":1,"questions":{"q":{"type":"noul"}}}`, CodeInvalidRequest},
		{"boolean state", `{"model":"build","state":false,"questions":{"q":{"type":"noul"}}}`, CodeInvalidRequest},
		{"empty questions", `{"model":"build","state":{},"questions":{}}`, CodeInvalidRequest},
		{"unknown question type", `{"model":"build","state":{},"questions":{"q":{"type":"ranking"}}}`, CodeUnsupportedFeature},
		{"question extension", `{"model":"build","state":{},"questions":{"q":{"type":"noul","messages":[]}}}`, CodeUnsupportedFeature},
		{"score empty criteria", `{"model":"build","state":{},"questions":{"q":{"type":"score","criteria":[]}}}`, CodeInvalidRequest},
		{"score object criteria", `{"model":"build","state":{},"questions":{"q":{"type":"score","criteria":{"a":1}}}}`, CodeInvalidRequest},
		{"choice numeric value", `{"model":"build","state":{},"questions":{"q":{"type":"choice","criteria":{"a":1}}}}`, CodeInvalidRequest},
		{"numeric instructions", `{"model":"build","state":{},"questions":{"q":{"type":"noul","instructions":1}}}`, CodeInvalidRequest},
		{"duplicate top key", `{"model":"build","model":"other","state":{},"questions":{"q":{"type":"noul"}}}`, CodeDuplicateField},
		{"duplicate state key", `{"model":"build","state":{"a":1,"a":2},"questions":{"q":{"type":"noul"}}}`, CodeDuplicateField},
		{"trailing value", `{"model":"build","state":{},"questions":{"q":{"type":"noul"}}} {}`, CodeInvalidJSON},
		{"depth", `{"model":"build","state":{"x":` + strings.Repeat("[", 65) + `0` + strings.Repeat("]", 65) + `},"questions":{"q":{"type":"noul"}}}`, CodeDepthExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantNativeCode(t, configured.RequestContext{Resource: "system-one", Protocol: protocol.SystemOne}, tc.body, tc.code)
		})
	}

	invalidUTF8 := []byte(`{"model":"build","state":{"x":"`)
	invalidUTF8 = append(invalidUTF8, 0xff)
	invalidUTF8 = append(invalidUTF8, []byte(`"},"questions":{"q":{"type":"noul"}}}`)...)
	wantNativeCode(t, configured.RequestContext{Resource: "system-one", Protocol: protocol.SystemOne}, string(invalidUTF8), CodeInvalidJSON)
	wantNativeCode(t, configured.RequestContext{Resource: "system-one", Protocol: protocol.SystemOne},
		`{"model":"build","state":{"x":"\ud800"},"questions":{"q":{"type":"noul"}}}`, CodeInvalidJSON)
}

// TestSystemOneBodyBoundedBeforeParsing uses a small injected bound: the body
// is measured and refused before any JSON parse or profile check.
func TestSystemOneBodyBoundedBeforeParsing(t *testing.T) {
	rc := configured.RequestContext{Resource: "system-one", Protocol: protocol.SystemOne}
	limits := requestbudget.Limits{HardCap: 1024}
	if _, err := ValidateNativeRequestWithin(rc, bytes.Repeat([]byte(" "), 1025), limits); gatewayCode(t, err) != CodeBodyTooLarge {
		t.Fatal(err)
	}
}

func TestSystemOneSelectedRawBody(t *testing.T) {
	req := systemOneRequest(t, systemOneAdmissionFixture)
	if req.Stream {
		t.Fatal("system one admission did not freeze the non-stream mode")
	}

	t.Run("raw profile and numbers", func(t *testing.T) {
		body, err := ValidateSelectedRequest(req, configured.Route{API: "system-one", UpstreamModel: "synthetic-wire-model"})
		if err != nil {
			t.Fatal(err)
		}
		top := selectedBodyTop(t, body)
		original, err := decodeTopLevel(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		if string(top["model"]) != `"synthetic-wire-model"` {
			t.Fatalf("wire model = %s", top["model"])
		}
		if string(top["state"]) != string(original["state"]) || string(top["questions"]) != string(original["questions"]) {
			t.Fatalf("raw state/questions changed: %s", body)
		}
		for _, token := range []string{
			"123456789012345678901234567890", "1.2300e+45", "1e-1000", "-0.0",
			`"<>&\u4e2d"`, `"model":"inside-state"`, `"signature":"inside-state"`,
			`"messages":[{"role":"user","content":"inside-state"}]`,
		} {
			if !bytes.Contains(body, []byte(token)) {
				t.Fatalf("raw token %q was lost: %s", token, body)
			}
		}
		for _, key := range []string{
			"messages", "stream", "stream_options", "thinking", "reasoning",
			"reasoning_effort", "max_tokens", "provider", "chat_template_kwargs",
		} {
			if _, exists := top[key]; exists {
				t.Fatalf("selected body invented Chat parameter %q: %s", key, body)
			}
		}
		if err := ValidateSelectedRequestPolicy(req, configured.Route{API: "system-one"}); err != nil {
			t.Fatalf("policy-only probe rejected a valid raw request: %v", err)
		}
	})

	t.Run("overlay order once and forced wire model", func(t *testing.T) {
		route := configured.Route{
			API: "system-one", UpstreamModel: "synthetic-wire-model",
			ProviderBody: map[string]json.RawMessage{"state": json.RawMessage(`{"scope":"provider"}`)},
			ModelBody:    map[string]json.RawMessage{"state": json.RawMessage(`{"scope":"model"}`)},
			EndpointBody: map[string]json.RawMessage{
				"state": json.RawMessage(`{"scope":"endpoint","big":123456789012345678901234567890}`),
				"model": json.RawMessage(`"endpoint-model"`),
			},
		}
		body, err := ValidateSelectedRequest(req, route)
		if err != nil {
			t.Fatal(err)
		}
		top := selectedBodyTop(t, body)
		if string(top["state"]) != `{"scope":"endpoint","big":123456789012345678901234567890}` {
			t.Fatalf("overlay order = %s", top["state"])
		}
		if string(top["model"]) != `"synthetic-wire-model"` {
			t.Fatalf("overlay overrode the saved wire model: %s", top["model"])
		}
		if !bytes.Contains(body, []byte(`123456789012345678901234567890`)) ||
			!bytes.Contains(body, []byte(`1e-1000`)) {
			t.Fatalf("overlaid request lost raw numbers: %s", body)
		}
		if err := ValidateSelectedRequestPolicy(req, configured.Route{API: "system-one", EndpointBody: route.EndpointBody}); err != nil {
			t.Fatalf("policy overlay rejected: %v", err)
		}
	})

	t.Run("no output limit consumption", func(t *testing.T) {
		req := systemOneRequest(t, `{"model":"build","state":{},"questions":{"q":{"type":"noul"}}}`)
		if _, err := ValidateSelectedRequest(req, configured.Route{API: "system-one", UpstreamModel: "wire"}); err != nil {
			t.Fatalf("zero output limit was consumed: %v", err)
		}
		if err := ValidateSelectedRequestPolicy(req, configured.Route{API: "system-one"}); err != nil {
			t.Fatalf("policy probe consumed a generation limit: %v", err)
		}
	})

	t.Run("effective profile is audited after overlays", func(t *testing.T) {
		for name, route := range map[string]configured.Route{
			"invalid endpoint state": {API: "system-one", UpstreamModel: "wire",
				EndpointBody: map[string]json.RawMessage{"state": json.RawMessage("null")}},
			"injected endpoint stream": {API: "system-one", UpstreamModel: "wire",
				EndpointBody: map[string]json.RawMessage{"stream": json.RawMessage("false")}},
			"injected endpoint messages": {API: "system-one", UpstreamModel: "wire",
				EndpointBody: map[string]json.RawMessage{"messages": json.RawMessage("[]")}},
		} {
			t.Run(name, func(t *testing.T) {
				body, err := ValidateSelectedRequest(req, route)
				if err == nil || body != nil {
					t.Fatalf("invalid effective profile accepted: %s", body)
				}
				wantSelectedCode(t, err, CodeInvalidRequest)
			})
		}
	})

	t.Run("unrepresentable configured thinking", func(t *testing.T) {
		for _, level := range []string{"off", "low", "high"} {
			body, err := ValidateSelectedRequest(req, configured.Route{API: "system-one", UpstreamModel: "wire", Thinking: level})
			if err == nil || body != nil {
				t.Fatalf("thinking %q was silently dropped: %s", level, body)
			}
			wantSelectedCode(t, err, CodeInvalidRequest)
		}
	})

	t.Run("frozen stream must be false", func(t *testing.T) {
		streamed := req
		streamed.Stream = true
		body, err := ValidateSelectedRequest(streamed, configured.Route{API: "system-one", UpstreamModel: "wire"})
		if err == nil || body != nil {
			t.Fatalf("stream-frozen decision request accepted: %s", body)
		}
		wantSelectedCode(t, err, CodeUnsupportedFeature)
	})

	t.Run("owned result", func(t *testing.T) {
		route := configured.Route{API: "system-one", UpstreamModel: "synthetic-wire-model",
			EndpointBody: map[string]json.RawMessage{"state": json.RawMessage(`{"scope":"endpoint"}`)}}
		body, err := ValidateSelectedRequest(req, route)
		if err != nil {
			t.Fatal(err)
		}
		want := append([]byte(nil), body...)
		body[0] = '!'
		req.Body[0] = '!'
		route.EndpointBody["state"][1] = '!'
		body, err = ValidateSelectedRequest(systemOneRequest(t, systemOneAdmissionFixture), configured.Route{
			API: "system-one", UpstreamModel: "synthetic-wire-model",
			EndpointBody: map[string]json.RawMessage{"state": json.RawMessage(`{"scope":"endpoint"}`)},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(body, want) {
			t.Fatal("selected result aliases its inputs")
		}
	})
}

func TestSystemOneCrossFamilySelectedRejects(t *testing.T) {
	decisionTarget := configured.Route{API: "system-one", UpstreamModel: "wire"}
	conversation := map[protocol.ID]struct {
		request ValidatedRequest
		route   configured.Route
	}{
		protocol.OpenAIChat: {
			selectedChatRequest(t, `{"model":"build","messages":[{"role":"user","content":"x"}]}`),
			configured.Route{API: "openai-compatible", UpstreamModel: "wire"},
		},
		protocol.OpenAIResponses: {
			nativeRequest(t, configured.RequestContext{Resource: "responses", Protocol: protocol.OpenAIResponses}, `{"model":"build","input":"x"}`),
			configured.Route{API: "openai-responses", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}},
		},
		protocol.AnthropicMessages: {
			nativeRequest(t, configured.RequestContext{Resource: "messages", Protocol: protocol.AnthropicMessages}, `{"model":"build","max_tokens":10,"messages":[{"role":"user","content":"x"}]}`),
			configured.Route{API: "anthropic-messages", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}},
		},
		protocol.Gemini: {
			nativeRequest(t, configured.RequestContext{Resource: "gemini", Protocol: protocol.Gemini, EndpointID: "build"}, `{"contents":[{"role":"user","parts":[{"text":"x"}]}]}`),
			configured.Route{API: "gemini", UpstreamModel: "wire"},
		},
		protocol.Ollama: {
			nativeRequest(t, configured.RequestContext{Resource: "ollama", Protocol: protocol.Ollama}, `{"model":"build","messages":[{"role":"user","content":"x"}]}`),
			configured.Route{API: "ollama", UpstreamModel: "wire"},
		},
	}
	decisionRequest := systemOneRequest(t, systemOneAdmissionFixture)
	if len(conversation) != 5 {
		t.Fatalf("conversation matrix has %d protocols", len(conversation))
	}

	for id, source := range conversation {
		t.Run(string(id)+"_to_decision", func(t *testing.T) {
			body, err := ValidateSelectedRequest(source.request, decisionTarget)
			if err == nil || body != nil {
				t.Fatalf("conversation request converted to System One: %s", body)
			}
			wantSelectedCode(t, err, CodeUnsupportedFeature)
			if err := ValidateSelectedRequestPolicy(source.request, decisionTarget); err == nil {
				t.Fatal("policy probe converted a conversation request to System One")
			} else {
				wantSelectedCode(t, err, CodeUnsupportedFeature)
			}
		})
		t.Run("decision_to_"+string(id), func(t *testing.T) {
			body, err := ValidateSelectedRequest(decisionRequest, source.route)
			if err == nil || body != nil {
				t.Fatalf("System One request converted to %s: %s", id, body)
			}
			wantSelectedCode(t, err, CodeUnsupportedFeature)
			if err := ValidateSelectedRequestPolicy(decisionRequest, source.route); err == nil {
				t.Fatalf("policy probe converted System One to %s", id)
			} else {
				wantSelectedCode(t, err, CodeUnsupportedFeature)
			}
		})
	}

	t.Run("decision_self", func(t *testing.T) {
		body, err := ValidateSelectedRequest(decisionRequest, decisionTarget)
		if err != nil {
			t.Fatal(err)
		}
		top := selectedBodyTop(t, body)
		if string(top["model"]) != `"wire"` || string(top["state"]) == "" || string(top["questions"]) == "" {
			t.Fatalf("System One self selection = %s", body)
		}
		if err := ValidateSelectedRequestPolicy(decisionRequest, configured.Route{API: "system-one"}); err != nil {
			t.Fatalf("System One policy self selection: %v", err)
		}
	})

	t.Run("cross family before assembly", func(t *testing.T) {
		// A target overlay that would fail assembly must not win over the family
		// rejection: the request is unsupported before any target body audit.
		body, err := ValidateSelectedRequest(decisionRequest, configured.Route{API: "openai-compatible", UpstreamModel: "wire",
			ProviderBody: map[string]json.RawMessage{"state": json.RawMessage("{")}})
		if err == nil || body != nil {
			t.Fatalf("decision request reached conversation assembly: %s", body)
		}
		wantSelectedCode(t, err, CodeUnsupportedFeature)

		body, err = ValidateSelectedRequest(conversation[protocol.OpenAIChat].request, configured.Route{API: "system-one", UpstreamModel: "wire", Thinking: "high"})
		if err == nil || body != nil {
			t.Fatalf("conversation request reached decision assembly: %s", body)
		}
		wantSelectedCode(t, err, CodeUnsupportedFeature)
	})

	t.Run("chat raw path unchanged", func(t *testing.T) {
		body, err := ValidateSelectedRequest(conversation[protocol.OpenAIChat].request, conversation[protocol.OpenAIChat].route)
		if err != nil {
			t.Fatal(err)
		}
		if string(selectedBodyTop(t, body)["messages"]) != `[{"role":"user","content":"x"}]` {
			t.Fatalf("Chat raw path changed: %s", body)
		}
	})
}
