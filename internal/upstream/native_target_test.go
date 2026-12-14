package upstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"sluice/internal/catalog"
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
	// A configured value that depends on {session} is generated identity, and an
	// unrecognized name is not a target header. Neither reaches the vendor.
	if prepared.Header.Get("X-Test") != "" || prepared.Header.Get("X-Beta") != "" {
		t.Fatalf("unrecognized or session-derived configured header reached the vendor: %v", prepared.Header)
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

// Configured headers are operator payload, but the vendored session identity is
// local to the router's inbound link. No alias or {session}-dependent value may
// reach a vendor, including mixed literals and case variants.
func TestConfiguredSessionIdentityNeverReachesVendor(t *testing.T) {
	const hmac = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const canary = "SYNTHETIC_SESSION_CANARY"
	route := configured.Route{
		API: "openai-compatible", BaseURL: "https://chat.example.invalid/v1", UpstreamModel: "wire",
		Headers: map[string]string{
			"X-Static":                "keep",
			"x-opencode-session":      "{session}",
			"X-OPENCODE-SESSION-ID":   "literal-" + canary,
			"X-Mixed":                 "Bearer " + canary + ":{session}",
			"X-Upper":                 "{SESSION}",
			"X-Dependent-With-Suffix": "{session}-suffix",
		},
	}
	prepared, err := PrepareNativeRequest(route, json.RawMessage(`{"model":"wire","messages":[{"role":"user","content":"x"}],"stream":false}`), false, syntheticTargetKey, hmac)
	if err != nil {
		t.Fatal(err)
	}
	if got := prepared.Header.Get("X-Static"); got != "" {
		t.Fatalf("unrecognized configured header reached the vendor: %q", got)
	}
	for name, values := range prepared.Header {
		lower := strings.ToLower(name)
		if lower == "x-opencode-session" || lower == "x-opencode-session-id" {
			t.Fatalf("session identity header %s reached the vendor", name)
		}
		for _, value := range values {
			for _, forbidden := range []string{hmac, canary, "{session}", "{SESSION}", "-suffix"} {
				if strings.Contains(value, forbidden) {
					t.Fatalf("session-dependent value %q reached %s", value, name)
				}
			}
		}
	}
}

// The descriptor keeps target auth and media headers; every saved or local
// credential, session, observation, RPC/tenant and forwarding category stays
// local. The preset-owned slot option is tested separately; a header value for
// an unrelated Chat route must not opt in.
func TestTrustedConfiguredHeadersKeepLocalIdentityLocal(t *testing.T) {
	const hmac = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	route := configured.Route{
		API: "openai-compatible", BaseURL: "https://chat.example.invalid/v1", UpstreamModel: "wire",
		Headers: map[string]string{
			"X-Wait-For-Slot":      "true",
			"X-Static":             "keep",
			"X-Test":               "arbitrary",
			"X-Probe":              "arbitrary",
			"anthropic-beta":       "interleaved-thinking-2025-05-14",
			"Authorization":        "Bearer configured-override",
			"x-api-key":            "configured-anthropic-key",
			"Cookie":               "private=1",
			"Origin":               "https://client.invalid",
			"X-Forwarded-For":      "203.0.113.9",
			"X-Rpc-Request-Id":     "rpc-canary",
			"x-router-session":     "session-canary",
			"x-session-affinity":   "session-canary",
			"X-ModelRouter-Client": "opencode",
			"User-Agent":           "configured-agent",
		},
	}
	prepared, err := PrepareNativeRequest(route, json.RawMessage(`{"model":"wire","messages":[{"role":"user","content":"x"}],"stream":false}`), false, syntheticTargetKey, hmac)
	if err != nil {
		t.Fatal(err)
	}
	if got := prepared.Header.Get("Authorization"); got != "Bearer "+syntheticTargetKey {
		t.Fatalf("target auth was overridden: %q", got)
	}
	for _, name := range []string{"X-Wait-For-Slot", "X-Static", "X-Test", "X-Probe", "anthropic-beta", "x-api-key", "Cookie", "Origin", "X-Forwarded-For", "X-Rpc-Request-Id", "x-router-session", "x-session-affinity", "X-ModelRouter-Client", "User-Agent"} {
		if values, exists := prepared.Header[http.CanonicalHeaderKey(name)]; exists {
			t.Fatalf("unrecognized or local header %s reached the vendor: %v", name, values)
		}
	}
}

// X-Wait-For-Slot belongs only to the selected OpenScale Chat preset and is
// always the fixed false option. TemplateID is trusted catalog provenance: a
// custom account ID, a matching base URL or a route header value cannot opt in,
// and a replacement value cannot override the fixed one.
func TestOpenScaleWaitForSlotOptionIsPresetOwned(t *testing.T) {
	chatBody := json.RawMessage(`{"model":"wire","messages":[{"role":"user","content":"x"}],"stream":false}`)
	messagesBody := json.RawMessage(`{"model":"wire","max_tokens":1,"messages":[{"role":"user","content":"x"}],"stream":false}`)
	for _, tc := range []struct {
		name  string
		route configured.Route
		body  json.RawMessage
		want  string
	}{
		{
			name: "selected openscale preset ignores a header override",
			route: configured.Route{
				API: "openai-compatible", BaseURL: "https://api.openscale.so/v1", UpstreamModel: "wire",
				ProviderID: "openscale-account", TemplateID: "openscale",
				Headers: map[string]string{"X-Wait-For-Slot": "true", "X-Static": "arbitrary"},
			},
			body: chatBody, want: "false",
		},
		{
			name: "unrelated chat route keeps header false local",
			route: configured.Route{
				API: "openai-compatible", BaseURL: "https://chat.example.invalid/v1", UpstreamModel: "wire",
				Headers: map[string]string{"X-Wait-For-Slot": "false"},
			},
			body: chatBody, want: "",
		},
		{
			name: "custom provider id and preset host cannot opt in",
			route: configured.Route{
				API: "openai-compatible", BaseURL: "https://api.openscale.so/v1", UpstreamModel: "wire",
				ProviderID: "openscale",
				Headers:    map[string]string{"X-Wait-For-Slot": "false"},
			},
			body: chatBody, want: "",
		},
		{
			name: "preset provenance is chat only",
			route: configured.Route{
				API: "anthropic-messages", BaseURL: "https://api.openscale.so/v1", UpstreamModel: "wire",
				ProviderID: "openscale-account", TemplateID: "openscale",
				Headers: map[string]string{"X-Wait-For-Slot": "false"},
			},
			body: messagesBody, want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := PrepareNativeRequest(tc.route, tc.body, false, syntheticTargetKey, "")
			if err != nil {
				t.Fatal(err)
			}
			if got := prepared.Header.Get("X-Wait-For-Slot"); got != tc.want {
				t.Fatalf("X-Wait-For-Slot = %q, want %q", got, tc.want)
			}
			if got := prepared.Header.Get("X-Static"); got != "" {
				t.Fatalf("arbitrary saved header reached the vendor: %q", got)
			}
		})
	}
}

// The runtime deliberately keeps the preset-owned header as fixed constants so
// a header map can never supply it. This test pins those constants to the same
// catalog preset declaration that defines the provider.
func TestOpenScaleWaitForSlotConstantsMatchCatalog(t *testing.T) {
	var found bool
	for _, tpl := range catalog.Builtins() {
		if tpl.ID != openScaleTemplateID {
			continue
		}
		found = true
		if len(tpl.Headers) != 1 || tpl.Headers[openScaleWaitForSlotHeader] != openScaleWaitForSlotValue {
			t.Fatalf("catalog headers = %v, want only %s: %s", tpl.Headers, openScaleWaitForSlotHeader, openScaleWaitForSlotValue)
		}
	}
	if !found {
		t.Fatalf("catalog preset %q is missing", openScaleTemplateID)
	}
}

// The final vendor body never carries the four client identity hints, even when
// a configured overlay or a converted wire reintroduced them. Only the direct
// metadata.user_id member is removed; siblings and nested values stay.
func TestVendorIdentityFieldsAreStrippedFromFinalBody(t *testing.T) {
	const prompt = "SYNTHETIC_PROMPT_CANARY"
	for _, tc := range []struct{ name, api, base, body string }{
		{"chat", "openai-compatible", "https://chat.example.invalid/v1",
			`{"model":"wire","prompt_cache_key":"cache","safety_identifier":"safety","user":"user","metadata":{"user_id":"meta","keep":"keep","nested":{"user_id":"nested"}},"messages":[{"role":"user","content":"PROMPT"}],"stream":false}`},
		{"responses", "openai-responses", "https://responses.example.invalid/v1",
			`{"model":"wire","input":"PROMPT","prompt_cache_key":"cache","safety_identifier":"safety","user":"user","metadata":{"user_id":"meta","keep":"keep"},"stream":false}`},
		{"anthropic", "anthropic-messages", "https://messages.example.invalid",
			`{"model":"wire","max_tokens":10,"messages":[{"role":"user","content":"PROMPT"}],"metadata":{"user_id":"meta","keep":"keep","nested":{"user_id":"nested"}},"stream":false}`},
		{"gemini", "gemini", "https://generative.example.invalid/v1beta",
			`{"contents":[{"role":"user","parts":[{"text":"PROMPT"}]}],"prompt_cache_key":"cache","safety_identifier":"safety","user":"user","metadata":{"user_id":"meta","keep":"keep"}}`},
		{"ollama", "ollama", "http://127.0.0.1:11434",
			`{"model":"wire","messages":[{"role":"user","content":"PROMPT"}],"prompt_cache_key":"cache","user":"user","metadata":{"user_id":"meta","keep":"keep"},"stream":false}`},
		{"openai-decisions", "openai-decisions", "https://decisions.example.invalid",
			`{"model":"wire","input":"PROMPT","prompt_cache_key":"cache","safety_identifier":"safety","user":"user","metadata":{"user_id":"meta","keep":"keep"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.ReplaceAll(tc.body, "PROMPT", prompt)
			route := configured.Route{API: tc.api, BaseURL: tc.base, UpstreamModel: "wire"}
			prepared, err := PrepareNativeRequest(route, json.RawMessage(body), false, syntheticTargetKey, "")
			if err != nil {
				t.Fatal(err)
			}
			var top map[string]json.RawMessage
			if err := json.Unmarshal(prepared.Body, &top); err != nil {
				t.Fatalf("prepared body is not JSON: %v", err)
			}
			for _, field := range []string{"prompt_cache_key", "safety_identifier", "user"} {
				if _, exists := top[field]; exists {
					t.Fatalf("%s reached the vendor: %s", field, prepared.Body)
				}
			}
			if raw, exists := top["metadata"]; exists {
				var metadata map[string]json.RawMessage
				if err := json.Unmarshal(raw, &metadata); err != nil {
					t.Fatalf("metadata is not an object: %s", raw)
				}
				if _, exists := metadata["user_id"]; exists {
					t.Fatalf("metadata.user_id reached the vendor: %s", raw)
				}
				if string(metadata["keep"]) != `"keep"` {
					t.Fatalf("metadata sibling changed: %s", raw)
				}
			}
			if !bytes.Contains(prepared.Body, []byte(prompt)) {
				t.Fatalf("prompt content was lost: %s", prepared.Body)
			}
		})
	}
}

func TestConfiguredOverlaysCannotReAddVendorIdentity(t *testing.T) {
	route := configured.Route{
		API: "openai-compatible", BaseURL: "https://chat.example.invalid/v1", UpstreamModel: "wire",
		EndpointBody: map[string]json.RawMessage{
			"prompt_cache_key":  json.RawMessage(`"config-cache"`),
			"safety_identifier": json.RawMessage(`"config-safety"`),
			"user":              json.RawMessage(`"config-user"`),
			"metadata":          json.RawMessage(`{"user_id":"config-meta","keep":"keep"}`),
		},
	}
	assembled, err := AssembleBody(route, json.RawMessage(`{"model":"router","messages":[{"role":"user","content":"x"}],"stream":false}`))
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareRequest(route, assembled, syntheticTargetKey, "")
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(prepared.Body, &top); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"prompt_cache_key", "safety_identifier", "user"} {
		if _, exists := top[field]; exists {
			t.Fatalf("configured %s reached the vendor: %s", field, prepared.Body)
		}
	}
	var metadata map[string]json.RawMessage
	if err := json.Unmarshal(top["metadata"], &metadata); err != nil {
		t.Fatal(err)
	}
	if _, exists := metadata["user_id"]; exists || string(metadata["keep"]) != `"keep"` {
		t.Fatalf("configured metadata = %s", top["metadata"])
	}
}
