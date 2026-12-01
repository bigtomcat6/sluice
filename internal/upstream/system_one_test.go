package upstream

// T3 synthetic fixtures only: the names, models and values are neutral and do
// not claim that a real vendor or model produced this exchange.

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
	"sluice/internal/protocol"
)

func syntheticSystemOneRequest() json.RawMessage {
	return json.RawMessage(`{"model":"synthetic-route-model","state":{
		"big":123456789012345678901234567890,"exponent":1.2300e+45,
		"tiny":1e-1000,"negzero":-0.0,"text":"<>&\u4e2d",
		"model":"inside-state","signature":"inside-state","stream":true},
		"questions":{
		 "kind":{"type":"choice","instructions":"Pick one.","criteria":{"a":null,"b":"second"}},
		 "quality":{"type":"score","criteria":[123456789012345678901234567890,1e-1000]},
		 "risky":{"type":"noul","criteria":{"nested":{"ok":true}}}}}`)
}

func systemOneTop(t *testing.T, body json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	return top
}

func TestSystemOneTargetRawAssembly(t *testing.T) {
	raw := syntheticSystemOneRequest()
	before := append([]byte(nil), raw...)
	route := configured.Route{
		API: "system-one", UpstreamModel: "synthetic-wire-model",
		ProviderBody: map[string]json.RawMessage{"model": json.RawMessage(`"provider-model"`)},
		ModelBody:    map[string]json.RawMessage{"model": json.RawMessage(`"model-model"`)},
		EndpointBody: map[string]json.RawMessage{"model": json.RawMessage(`"endpoint-model"`)},
	}
	out, err := AssembleSystemOneBody(route, raw)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, before) {
		t.Fatal("assembly mutated the request")
	}
	top := systemOneTop(t, out)
	original := systemOneTop(t, raw)
	if string(top["model"]) != `"synthetic-wire-model"` {
		t.Fatalf("wire model = %s", top["model"])
	}
	if string(top["state"]) != string(original["state"]) {
		t.Fatalf("state was rewritten: %s", top["state"])
	}
	if string(top["questions"]) != string(original["questions"]) {
		t.Fatalf("questions were rewritten: %s", top["questions"])
	}
	for _, token := range []string{
		"123456789012345678901234567890", "1.2300e+45", "1e-1000", "-0.0",
		`"<>&\u4e2d"`, `"model":"inside-state"`, `"signature":"inside-state"`, `"stream":true`,
	} {
		if !bytes.Contains(out, []byte(token)) {
			t.Fatalf("raw token %q was lost", token)
		}
	}
	for _, key := range []string{
		"messages", "stream", "stream_options", "thinking", "reasoning",
		"reasoning_effort", "max_tokens", "provider", "chat_template_kwargs",
	} {
		if _, exists := top[key]; exists {
			t.Fatalf("assembly injected Chat parameter %q", key)
		}
	}
	next, err := AssembleSystemOneBody(route, raw)
	if err != nil || !bytes.Equal(out, next) {
		t.Fatalf("assembly is not deterministic: %v", err)
	}
	out[0] = '!'
	if raw[0] != '{' {
		t.Fatal("assembly output aliases the request")
	}

	t.Run("overlay_priority_once", func(t *testing.T) {
		route := configured.Route{
			API: "system-one", UpstreamModel: "synthetic-wire-model",
			ProviderBody: map[string]json.RawMessage{
				"state":     json.RawMessage(`{"scope":"provider"}`),
				"questions": json.RawMessage(`{"provider":{"type":"noul"}}`),
			},
			ModelBody:    map[string]json.RawMessage{"state": json.RawMessage(`{"scope":"model"}`)},
			EndpointBody: map[string]json.RawMessage{"state": json.RawMessage(`{"scope":"endpoint"}`), "model": json.RawMessage(`"endpoint-model"`)},
		}
		out, err := AssembleSystemOneBody(route, syntheticSystemOneRequest())
		if err != nil {
			t.Fatal(err)
		}
		top := systemOneTop(t, out)
		if string(top["state"]) != `{"scope":"endpoint"}` {
			t.Fatalf("overlay order = %s", top["state"])
		}
		if string(top["questions"]) != `{"provider":{"type":"noul"}}` {
			t.Fatalf("provider overlay was reapplied or lost: %s", top["questions"])
		}
		if string(top["model"]) != `"synthetic-wire-model"` {
			t.Fatalf("overlay overrode the wire model: %s", top["model"])
		}
	})

	t.Run("string_state_and_single_choice", func(t *testing.T) {
		raw := json.RawMessage(`{"model":"route","state":"plain text","questions":{` +
			`"kind":{"type":"choice","instructions":{"task":"Pick one."},"criteria":{"a":"only"}}}}`)
		out, err := AssembleSystemOneBody(configured.Route{API: "system-one", UpstreamModel: "wire"}, raw)
		if err != nil {
			t.Fatal(err)
		}
		top := systemOneTop(t, out)
		if string(top["state"]) != `"plain text"` {
			t.Fatalf("string state = %s", top["state"])
		}
		if !bytes.Contains(out, []byte(`"criteria":{"a":"only"}`)) {
			t.Fatalf("single choice was rewritten: %s", out)
		}
	})

	t.Run("empty_state_nested_criteria", func(t *testing.T) {
		raw := json.RawMessage(`{"model":"route","state":{},"questions":{"q":{"type":"noul","criteria":{"nested":{"value":123456789012345678901234567890}}}}}`)
		out, err := AssembleSystemOneBody(configured.Route{API: "system-one", UpstreamModel: "wire"}, raw)
		if err != nil {
			t.Fatal(err)
		}
		top := systemOneTop(t, out)
		if string(top["state"]) != `{}` {
			t.Fatalf("empty state = %s", top["state"])
		}
		if !bytes.Contains(out, []byte("123456789012345678901234567890")) {
			t.Fatalf("nested criteria token was lost: %s", out)
		}
	})

	t.Run("rejects_injected_chat_parameters", func(t *testing.T) {
		valid := `{"model":"synthetic-route-model","state":{},"questions":{"q":{"type":"noul"}}}`
		for _, tc := range []struct {
			name, raw string
		}{
			{"client stream true", strings.TrimSuffix(valid, "}") + `,"stream":true}`},
			{"client stream false", strings.TrimSuffix(valid, "}") + `,"stream":false}`},
			{"client stream null", strings.TrimSuffix(valid, "}") + `,"stream":null}`},
			{"client messages", strings.TrimSuffix(valid, "}") + `,"messages":[]}`},
			{"client thinking", strings.TrimSuffix(valid, "}") + `,"thinking":{"type":"enabled"}}`},
			{"client stream options", strings.TrimSuffix(valid, "}") + `,"stream_options":{"include_usage":true}}`},
			{"client max tokens", strings.TrimSuffix(valid, "}") + `,"max_tokens":10}`},
			{"client provider precision", strings.TrimSuffix(valid, "}") + `,"provider":{"quantizations":["fp8"]}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out, err := AssembleSystemOneBody(configured.Route{API: "system-one", UpstreamModel: "wire"}, json.RawMessage(tc.raw))
				if err == nil || out != nil {
					t.Fatalf("injected request accepted: %s", out)
				}
				wantUpstreamCode(t, err, CodeInvalidBody)
			})
		}

		for _, tc := range []struct {
			name, key, value string
		}{
			{"overlay stream", "stream", `false`},
			{"overlay messages", "messages", `[]`},
			{"overlay thinking", "thinking", `{"type":"enabled"}`},
			{"overlay stream options", "stream_options", `{"include_usage":true}`},
			{"overlay max tokens", "max_tokens", `10`},
			{"overlay provider precision", "provider", `{"quantizations":["fp8"]}`},
			{"overlay reasoning effort", "reasoning_effort", `"high"`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				route := configured.Route{API: "system-one", UpstreamModel: "wire",
					ProviderBody: map[string]json.RawMessage{tc.key: json.RawMessage(tc.value)}}
				out, err := AssembleSystemOneBody(route, json.RawMessage(valid))
				if err == nil || out != nil {
					t.Fatalf("configured Chat field accepted: %s", out)
				}
				wantUpstreamCode(t, err, CodeInvalidBody)
			})
		}
	})

	t.Run("rejects_unrepresentable_thinking", func(t *testing.T) {
		for _, level := range []string{"off", "low", "high", "max"} {
			route := configured.Route{API: "system-one", UpstreamModel: "wire", Thinking: level}
			out, err := AssembleSystemOneBody(route, syntheticSystemOneRequest())
			if err == nil || out != nil {
				t.Fatalf("thinking %q was silently dropped: %s", level, out)
			}
			wantUpstreamCode(t, err, CodeInvalidTarget)
		}
		for _, style := range []string{thinking.StyleDefault, thinking.StyleDeepSeek, thinking.StyleChatTemplate} {
			route := configured.Route{API: "system-one", UpstreamModel: "wire", Thinking: thinking.Follow, ThinkingStyle: style}
			out, err := AssembleSystemOneBody(route, syntheticSystemOneRequest())
			if err != nil {
				t.Fatalf("follow thinking style %q: %v", style, err)
			}
			top := systemOneTop(t, out)
			for _, key := range []string{"thinking", "reasoning_effort", "reasoning", "chat_template_kwargs"} {
				if _, exists := top[key]; exists {
					t.Fatalf("thinking style %q injected %q", style, key)
				}
			}
		}
	})

	t.Run("rejects_missing_upstream_model", func(t *testing.T) {
		out, err := AssembleSystemOneBody(configured.Route{API: "system-one"}, syntheticSystemOneRequest())
		if err == nil || out != nil {
			t.Fatalf("missing wire model accepted: %s", out)
		}
		wantUpstreamCode(t, err, CodeInvalidTarget)
	})

	t.Run("rejects_invalid_profile", func(t *testing.T) {
		for name, raw := range map[string]string{
			"malformed":         `{`,
			"non_object":        `[]`,
			"duplicate_top_key": `{"model":"route","model":"route","state":{},"questions":{"q":{"type":"noul"}}}`,
			"missing_state":     `{"model":"route","questions":{"q":{"type":"noul"}}}`,
			"null_state":        `{"model":"route","state":null,"questions":{"q":{"type":"noul"}}}`,
			"empty_questions":   `{"model":"route","state":{},"questions":{}}`,
			"unknown_type":      `{"model":"route","state":{},"questions":{"q":{"type":"ranking"}}}`,
			"unknown_question":  `{"model":"route","state":{},"questions":{"q":{"type":"noul","extra":true}}}`,
		} {
			t.Run(name, func(t *testing.T) {
				out, err := AssembleSystemOneBody(configured.Route{API: "system-one", UpstreamModel: "wire"}, json.RawMessage(raw))
				if err == nil || out != nil {
					t.Fatalf("invalid request accepted: %s", out)
				}
				wantUpstreamCode(t, err, CodeInvalidBody)
			})
		}
	})

	t.Run("rejects_effective_body_over_limit", func(t *testing.T) {
		route := configured.Route{API: "system-one", UpstreamModel: "wire",
			EndpointBody: map[string]json.RawMessage{
				"state": json.RawMessage(`{"blob":"` + strings.Repeat("a", 8<<20) + `"}`),
			}}
		out, err := AssembleSystemOneBody(route, json.RawMessage(`{"model":"route","state":{},"questions":{"q":{"type":"noul"}}}`))
		if err == nil || out != nil {
			t.Fatalf("oversized effective body accepted: %d bytes", len(out))
		}
		wantUpstreamCode(t, err, CodeTooLarge)
	})
}

func TestSystemOneTargetHTTPBoundary(t *testing.T) {
	route := configured.Route{
		API: "system-one", BaseURL: "https://decisions.example.invalid/private/v1/",
		UpstreamModel: "synthetic-wire-model",
		Headers: map[string]string{
			"User-Agent": "client-agent", "X-Test": "config {session}", "X-ModelRouter-Profile": "oss",
			"Authorization": "Bearer local-only", "Cookie": "session=local", "Origin": "https://client.invalid",
			"anthropic-beta": "secret-beta",
		},
	}
	assembled, err := AssembleSystemOneBody(route, syntheticSystemOneRequest())
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareNativeRequest(route, assembled, false, "synthetic-provider-key", "synthetic-session-hmac")
	if err != nil {
		t.Fatal(err)
	}
	if prepared.URL != "https://decisions.example.invalid/private/v1/systemone" || strings.ContainsAny(prepared.URL, "?#") {
		t.Fatalf("URL = %q", prepared.URL)
	}
	if prepared.ExpectedStream || prepared.ReasoningField != "" {
		t.Fatalf("prepared mode = %+v", prepared)
	}
	if prepared.Header.Get("Content-Type") != "application/json" || prepared.Header.Get("Accept") != "application/json" {
		t.Fatalf("media headers = %v", prepared.Header)
	}
	if prepared.Header.Get("Authorization") != "Bearer synthetic-provider-key" {
		t.Fatalf("Authorization = %q", prepared.Header.Get("Authorization"))
	}
	allowed := map[string]bool{"Content-Type": true, "Accept": true, "Authorization": true}
	for name, values := range prepared.Header {
		if !allowed[name] {
			t.Fatalf("prepared header %s was copied", name)
		}
		for _, value := range values {
			for _, leak := range []string{"local", "session-hmac", "client-agent", "client.invalid", "secret-beta"} {
				if strings.Contains(value, leak) {
					t.Fatalf("prepared header leaked %q in %s", leak, name)
				}
			}
		}
	}
	if len(prepared.Header.Values("User-Agent")) != 0 {
		t.Fatalf("User-Agent = %q", prepared.Header.Values("User-Agent"))
	}
	if !bytes.Equal(prepared.Body, assembled) {
		t.Fatalf("prepared body changed: %s", prepared.Body)
	}
	withoutSession, err := PrepareNativeRequest(route, assembled, false, "synthetic-provider-key", "")
	if err != nil {
		t.Fatalf("System One required a Chat session template: %v", err)
	}
	if _, exists := withoutSession.Header["X-Test"]; exists || withoutSession.Header.Get("Authorization") != "Bearer synthetic-provider-key" {
		t.Fatalf("prepared headers inherited a template: %v", withoutSession.Header)
	}
	prepared.Body[0] = '!'
	if assembled[0] != '{' {
		t.Fatal("prepared body aliases the assembled body")
	}

	assembled, err = AssembleSystemOneBody(route, syntheticSystemOneRequest())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareNativeRequest(route, assembled, true, "synthetic-provider-key", ""); err == nil {
		t.Fatal("streaming System One request was prepared")
	} else {
		wantUpstreamCode(t, err, CodeInvalidBody)
	}
	if _, err := PrepareNativeRequest(route, assembled, false, "", ""); err == nil {
		t.Fatal("System One request without a credential was prepared")
	} else {
		wantUpstreamCode(t, err, CodeMissingCredential)
	}

	for _, value := range []string{"true", "false", "null"} {
		body := json.RawMessage(`{"model":"wire","state":{},"questions":{"q":{"type":"noul"}},"stream":` + value + `}`)
		t.Run("stream_presence_"+value, func(t *testing.T) {
			if out, err := AssembleSystemOneBody(route, body); err == nil || out != nil {
				t.Fatalf("assembled stream presence %s: %s", value, out)
			}
			if err := ValidateNativeBody(protocol.SystemOne, body, false); err == nil {
				t.Fatalf("validated body stream presence %s", value)
			} else {
				wantUpstreamCode(t, err, CodeInvalidBody)
			}
			if _, err := PrepareNativeRequest(route, body, false, "synthetic-provider-key", ""); err == nil {
				t.Fatalf("prepared body stream presence %s", value)
			} else {
				wantUpstreamCode(t, err, CodeInvalidBody)
			}
		})
	}

	if err := ValidateNativeBody(protocol.SystemOne, assembled, false); err != nil {
		t.Fatal(err)
	}
	if err := ValidateNativeBody(protocol.SystemOne, assembled, true); err == nil {
		t.Fatal("frozen streaming System One body was validated")
	} else {
		wantUpstreamCode(t, err, CodeInvalidBody)
	}

	invalidUTF8 := []byte(`{"model":"wire","state":{"x":"`)
	invalidUTF8 = append(invalidUTF8, 0xff)
	invalidUTF8 = append(invalidUTF8, []byte(`"},"questions":{"q":{"type":"noul"}}}`)...)
	for name, body := range map[string][]byte{
		"missing_state":    []byte(`{"model":"wire","questions":{"q":{"type":"noul"}}}`),
		"unknown_top":      []byte(`{"model":"wire","state":{},"questions":{"q":{"type":"noul"}},"temperature":1}`),
		"duplicate_key":    []byte(`{"model":"wire","model":"wire","state":{},"questions":{"q":{"type":"noul"}}}`),
		"invalid_utf8":     invalidUTF8,
		"unknown_question": []byte(`{"model":"wire","state":{},"questions":{"q":{"type":"noul","extra":true}}}`),
	} {
		t.Run("final_"+name, func(t *testing.T) {
			out, err := PrepareNativeRequest(route, body, false, "synthetic-provider-key", "")
			if err == nil {
				t.Fatalf("prepared invalid final body: %+v", out)
			}
			wantUpstreamCode(t, err, CodeInvalidBody)
		})
	}
	t.Run("final_oversized_body", func(t *testing.T) {
		// The leaf default stays the fixed 8 MiB scanner reference; a request
		// path passes its admitted bound explicitly instead.
		out, err := PrepareNativeRequest(route, make([]byte, 8<<20+1), false, "synthetic-provider-key", "")
		if err == nil {
			t.Fatalf("prepared oversized final body: %+v", out)
		}
		wantUpstreamCode(t, err, CodeTooLarge)
	})
}
