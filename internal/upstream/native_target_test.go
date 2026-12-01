package upstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

const syntheticTargetKey = "synthetic-key"

func wantUpstreamCode(t *testing.T, err error, code string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("got %v want code=%s", err, code)
	}
}

func TestNativeTargetURLAndHeaders(t *testing.T) {
	geminiBody := `{"contents":[{"role":"user","parts":[{"text":"x"}]}]}`
	for _, tc := range []struct {
		name, api, base, model string
		stream                 bool
		body, wantURL, accept  string
		authHeader, authValue  string
		fixed                  map[string]string
	}{
		{
			name: "chat", api: "openai-compatible", base: "https://chat.example.invalid/v1/", model: "wire",
			body:    `{"model":"wire","messages":[{"role":"user","content":"x"}],"stream":false}`,
			wantURL: "https://chat.example.invalid/v1/chat/completions", accept: "application/json",
			authHeader: "Authorization", authValue: "Bearer " + syntheticTargetKey,
		},
		{
			name: "responses", api: "openai-responses", base: "https://responses.example.invalid/v1", model: "wire",
			body:    `{"model":"wire","input":"x","stream":false}`,
			wantURL: "https://responses.example.invalid/v1/responses", accept: "application/json",
			authHeader: "Authorization", authValue: "Bearer " + syntheticTargetKey,
		},
		{
			name: "messages", api: "anthropic-messages", base: "https://messages.example.invalid", model: "wire", stream: true,
			body:    `{"model":"wire","max_tokens":10,"messages":[{"role":"user","content":"x"}],"stream":true}`,
			wantURL: "https://messages.example.invalid/v1/messages", accept: "text/event-stream",
			authHeader: "x-api-key", authValue: syntheticTargetKey,
			fixed: map[string]string{"anthropic-version": "2023-06-01"},
		},
		{
			name: "gemini generate", api: "gemini", base: "https://generative.example.invalid/v1beta", model: "models/模 型:1?",
			body:    geminiBody,
			wantURL: "https://generative.example.invalid/v1beta/models/%E6%A8%A1%20%E5%9E%8B%3A1%3F:generateContent",
			accept:  "application/json", authHeader: "x-goog-api-key", authValue: syntheticTargetKey,
		},
		{
			name: "gemini stream", api: "gemini", base: "https://generative.example.invalid/v1beta", model: "wire", stream: true,
			body:    geminiBody,
			wantURL: "https://generative.example.invalid/v1beta/models/wire:streamGenerateContent?alt=sse",
			accept:  "text/event-stream", authHeader: "x-goog-api-key", authValue: syntheticTargetKey,
		},
		{
			name: "ollama", api: "ollama", base: "http://127.0.0.1:11434", model: "wire",
			body:    `{"model":"wire","messages":[{"role":"user","content":"x"}],"stream":false}`,
			wantURL: "http://127.0.0.1:11434/api/chat", accept: "application/json",
			authHeader: "Authorization", authValue: "Bearer " + syntheticTargetKey,
		},
		{
			name: "ollama stream", api: "ollama", base: "http://127.0.0.1:11434", model: "wire", stream: true,
			body:    `{"model":"wire","messages":[{"role":"user","content":"x"}],"stream":true}`,
			wantURL: "http://127.0.0.1:11434/api/chat", accept: "application/x-ndjson",
			authHeader: "Authorization", authValue: "Bearer " + syntheticTargetKey,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := configured.Route{API: tc.api, BaseURL: tc.base, UpstreamModel: tc.model}
			prepared, err := PrepareNativeRequest(route, json.RawMessage(tc.body), tc.stream, syntheticTargetKey, "")
			if err != nil {
				t.Fatal(err)
			}
			if prepared.URL != tc.wantURL || prepared.ExpectedStream != tc.stream || prepared.ReasoningField != "" {
				t.Fatalf("prepared=%+v", prepared)
			}
			if prepared.Header.Get("Content-Type") != "application/json" || prepared.Header.Get("Accept") != tc.accept {
				t.Fatalf("headers=%v", prepared.Header)
			}
			if prepared.Header.Get(tc.authHeader) != tc.authValue {
				t.Fatalf("%s=%q", tc.authHeader, prepared.Header.Get(tc.authHeader))
			}
			for name, want := range tc.fixed {
				if prepared.Header.Get(name) != want {
					t.Fatalf("%s=%q want %q", name, prepared.Header.Get(name), want)
				}
			}
			if len(prepared.Header.Values("User-Agent")) != 0 {
				t.Fatalf("User-Agent=%q", prepared.Header.Values("User-Agent"))
			}
			if _, ok := prepared.Header["Accept-Encoding"]; ok {
				t.Fatal("Accept-Encoding must stay unset")
			}
			if !bytes.Equal(prepared.Body, []byte(tc.body)) {
				t.Fatalf("body changed: %s", prepared.Body)
			}
		})
	}

	for _, model := range []string{"wire", "models/wire"} {
		prepared, err := PrepareNativeRequest(configured.Route{API: "gemini", BaseURL: "https://g.example.invalid/v1beta", UpstreamModel: model},
			json.RawMessage(geminiBody), false, syntheticTargetKey, "")
		if err != nil || prepared.URL != "https://g.example.invalid/v1beta/models/wire:generateContent" {
			t.Fatalf("model %q: %+v err=%v", model, prepared, err)
		}
	}
	escaped, err := PrepareNativeRequest(configured.Route{API: "gemini", BaseURL: "https://g.example.invalid/v1beta", UpstreamModel: "models/a#b%c"},
		json.RawMessage(geminiBody), false, syntheticTargetKey, "")
	if err != nil || escaped.URL != "https://g.example.invalid/v1beta/models/a%23b%25c:generateContent" {
		t.Fatalf("escaped model: %+v err=%v", escaped, err)
	}
	for _, model := range []string{"", "models/", "models/a/b", `models/a\b`, "models/.", "models/.."} {
		_, err := PrepareNativeRequest(configured.Route{API: "gemini", BaseURL: "https://g.example.invalid/v1beta", UpstreamModel: model},
			json.RawMessage(geminiBody), false, syntheticTargetKey, "")
		wantUpstreamCode(t, err, CodeInvalidTarget)
	}
}

func TestNativeTargetNoLeakOrRedirect(t *testing.T) {
	body := `{"model":"wire","max_tokens":10,"messages":[{"role":"user","content":"x"}],"stream":false}`
	route := configured.Route{
		API: "anthropic-messages", BaseURL: "https://messages.example.invalid", UpstreamModel: "wire",
		Headers: map[string]string{
			"User-Agent": "client-agent", "X-Test": "config", "X-ModelRouter-Profile": "oss",
			"Authorization": "Bearer local-only", "x-api-key": "local-key", "x-goog-api-key": "local-google",
			"Cookie": "session=local", "Origin": "https://client.invalid", "anthropic-beta": "secret-beta",
		},
	}
	prepared, err := PrepareNativeRequest(route, json.RawMessage(body), false, syntheticTargetKey, "client-session-hmac")
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"Content-Type": true, "Accept": true, "X-Api-Key": true, "Anthropic-Version": true}
	for name, values := range prepared.Header {
		if !allowed[name] {
			t.Fatalf("native target copied header %s", name)
		}
		for _, value := range values {
			for _, secret := range []string{"local", "client-session-hmac", "secret-beta", "client.invalid"} {
				if strings.Contains(value, secret) {
					t.Fatalf("native target leaked %q in %s", secret, name)
				}
			}
		}
	}
	if prepared.Header.Get("Location") != "" {
		t.Fatal("prepared a redirect header")
	}

	chatRoute := configured.Route{
		API: "openai-compatible", BaseURL: "https://chat.example.invalid/v1", UpstreamModel: "wire",
		Headers: map[string]string{
			"User-Agent": "client-agent", "X-Test": "config {session}", "x-modelrouter-profile": "oss", "X-Beta": "configured-beta",
		},
	}
	chatBody := `{"model":"wire","messages":[{"role":"user","content":"x"}],"stream":false}`
	prepared, err = PrepareNativeRequest(chatRoute, json.RawMessage(chatBody), false, syntheticTargetKey, "session-hmac")
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Header.Get("X-Test") != "config session-hmac" || prepared.Header.Get("X-Beta") != "configured-beta" {
		t.Fatalf("Chat template headers lost: %v", prepared.Header)
	}
	if len(prepared.Header.Values("User-Agent")) != 0 || len(prepared.Header.Values("X-ModelRouter-Profile")) != 0 {
		t.Fatalf("Chat router identity leaked: %v", prepared.Header)
	}
	if _, err := PrepareNativeRequest(chatRoute, json.RawMessage(chatBody), false, syntheticTargetKey, ""); err == nil {
		t.Fatal("missing Chat session HMAC admitted")
	} else {
		wantUpstreamCode(t, err, CodeMissingSession)
	}
	chatRoute.Headers = nil
	route.Headers = map[string]string{"X-Session": "{session}"}
	if _, err := PrepareNativeRequest(route, json.RawMessage(body), false, syntheticTargetKey, ""); err != nil {
		t.Fatalf("native target required a Chat-only session: %v", err)
	}
}

func TestNativeTargetFrozenStreamMode(t *testing.T) {
	geminiRoute := configured.Route{API: "gemini", BaseURL: "https://gemini.example.invalid/v1beta", UpstreamModel: "wire"}
	geminiBody := json.RawMessage(`{"contents":[{"role":"user","parts":[{"text":"x"}]}]}`)
	for _, stream := range []bool{false, true} {
		prepared, err := PrepareNativeRequest(geminiRoute, geminiBody, stream, syntheticTargetKey, "")
		if err != nil {
			t.Fatal(err)
		}
		wantURL := "https://gemini.example.invalid/v1beta/models/wire:generateContent"
		wantAccept := "application/json"
		if stream {
			wantURL = "https://gemini.example.invalid/v1beta/models/wire:streamGenerateContent?alt=sse"
			wantAccept = "text/event-stream"
		}
		if prepared.URL != wantURL || prepared.Header.Get("Accept") != wantAccept || prepared.ExpectedStream != stream || !bytes.Equal(prepared.Body, geminiBody) {
			t.Fatalf("stream=%v prepared=%+v", stream, prepared)
		}
		wantQueries := 0
		if stream {
			wantQueries = 1
		}
		if strings.Count(prepared.URL, "?") != wantQueries {
			t.Fatalf("stream=%v query count: %s", stream, prepared.URL)
		}
	}
	for _, body := range []string{
		`{"contents":[{"role":"user","parts":[{"text":"x"}]}],"stream":false}`,
		`{"contents":[{"role":"user","parts":[{"text":"x"}]}],"stream":true}`,
		`{"contents":[{"role":"user","parts":[{"text":"x"}]}],"model":"other"}`,
	} {
		_, err := PrepareNativeRequest(geminiRoute, json.RawMessage(body), false, syntheticTargetKey, "")
		wantUpstreamCode(t, err, CodeInvalidBody)
	}

	for _, tc := range []struct {
		name, api, body string
		stream          bool
		ok              bool
	}{
		{"messages match", "anthropic-messages", `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"stream":true}`, true, true},
		{"messages mismatch", "anthropic-messages", `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"stream":true}`, false, false},
		{"responses match", "openai-responses", `{"model":"m","input":"x","stream":false}`, false, true},
		{"responses mismatch", "openai-responses", `{"model":"m","input":"x","stream":false}`, true, false},
		{"chat match", "openai-compatible", `{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true}`, true, true},
		{"chat mismatch", "openai-compatible", `{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true}`, false, false},
		{"ollama default stream", "ollama", `{"model":"m","messages":[{"role":"user","content":"x"}]}`, true, true},
		{"ollama default nonstream", "ollama", `{"model":"m","messages":[{"role":"user","content":"x"}]}`, false, false},
		{"ollama explicit false", "ollama", `{"model":"m","messages":[{"role":"user","content":"x"}],"stream":false}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := configured.Route{API: tc.api, BaseURL: "https://target.example.invalid", UpstreamModel: "wire"}
			prepared, err := PrepareNativeRequest(route, json.RawMessage(tc.body), tc.stream, syntheticTargetKey, "")
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v wantOK=%v", err, tc.ok)
			}
			if tc.ok && prepared.ExpectedStream != tc.stream {
				t.Fatalf("prepared mode: %+v", prepared)
			}
		})
	}

	route := configured.Route{API: "anthropic-messages", BaseURL: "https://target.example.invalid", UpstreamModel: "wire",
		ProviderBody: map[string]json.RawMessage{"stream": json.RawMessage("false")}}
	streamBody := `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"stream":true}`
	prepared, err := PrepareNativeRequest(route, json.RawMessage(streamBody), true, syntheticTargetKey, "")
	if err != nil || !prepared.ExpectedStream || !bytes.Contains(prepared.Body, []byte(`"stream":true`)) {
		t.Fatalf("candidate overlay changed the frozen mode: %+v err=%v", prepared, err)
	}

	if _, err := PrepareRequest(configured.Route{API: "gemini", BaseURL: "https://gemini.example.invalid/v1beta", UpstreamModel: "wire"},
		geminiBody, syntheticTargetKey, ""); err == nil {
		t.Fatal("Chat wrapper prepared a Gemini target")
	} else {
		wantUpstreamCode(t, err, CodeInvalidTarget)
	}

	if err := ValidateNativeBody(protocol.AnthropicMessages,
		[]byte(`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"stream":false}`), false); err != nil {
		t.Fatal(err)
	}
	if err := ValidateNativeBody(protocol.AnthropicMessages,
		[]byte(`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"stream":true}`), false); err == nil {
		t.Fatal("final body stream mismatch admitted")
	}
	if err := ValidateNativeBody(protocol.Gemini,
		[]byte(`{"contents":[{"role":"user","parts":[{"text":"x"}]}],"stream":false}`), false); err == nil {
		t.Fatal("Gemini final body carried a stream mode")
	}
	if err := ValidateNativeBody(protocol.Ollama,
		[]byte(`{"model":"m","messages":[{"role":"user","content":"x"}]}`), false); err == nil {
		t.Fatal("Ollama body defaulted to stream against the frozen false")
	}
}
