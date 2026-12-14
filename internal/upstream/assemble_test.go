package upstream

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/configured"
)

func TestHotAssemblyPreservesMessages(t *testing.T) {
	history := `[ { "role" : "user", "content" : "<x>\u4e2d", "extra":9007199254740993 } ]`
	raw := json.RawMessage(`{"model":"router","messages":` + history + `,"stream":true,"stream_options":{"include_usage":false},"vendor":{"client":1},"big":9007199254740993,"exp":1.2300e+45,"literal":"<>&\u4e2d"}`)
	route := configured.Route{UpstreamModel: "deepseek/a", ReasoningField: "reasoning_content",
		ProviderBody: map[string]json.RawMessage{"vendor": json.RawMessage(`{"provider":1,"keep":2}`), "stream_options": json.RawMessage(`{"include_usage":true}`)},
		ModelBody:    map[string]json.RawMessage{"vendor": json.RawMessage(`{"model":3}`)}}
	before := append([]byte(nil), raw...)
	first, err := AssembleBody(route, raw)
	if err != nil {
		t.Fatal(err)
	}
	wantBody := `{"big":9007199254740993,"exp":1.2300e+45,"literal":"<>&\u4e2d","messages":` + history + `,"model":"deepseek/a","stream":true,"stream_options":{"include_usage":true},"vendor":{"model":3}}`
	if string(first) != wantBody {
		t.Fatalf("raw sorted object=%s", first)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(first, &top); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"messages": history, "vendor": `{"model":3}`, "stream_options": `{"include_usage":true}`, "model": `"deepseek/a"`, "big": "9007199254740993", "exp": "1.2300e+45", "literal": `"<>&\u4e2d"`} {
		if string(top[key]) != want {
			t.Fatalf("%s=%s want=%s", key, top[key], want)
		}
	}
	for i := 0; i < 20; i++ {
		next, err := AssembleBody(route, raw)
		if err != nil || !bytes.Equal(first, next) {
			t.Fatal("nondeterministic", err)
		}
	}
	if !bytes.Equal(before, raw) || string(route.ModelBody["vendor"]) != `{"model":3}` {
		t.Fatal("input mutation")
	}
	first[0] = '!'
	if raw[0] != '{' || route.ProviderBody["vendor"][0] != '{' {
		t.Fatal("output aliases input")
	}
}

func TestHotAssemblyUsageOverlay(t *testing.T) {
	for _, tc := range []struct {
		name, client, provider, model, want string
		stream                              bool
	}{
		{"absent", "", "", "", `{"include_usage":true}`, true},
		{"empty", `{}`, "", "", `{"include_usage":true}`, true},
		{"client false", `{"include_usage":false}`, "", "", `{"include_usage":false}`, true},
		{"client true", `{"include_usage":true}`, "", "", `{"include_usage":true}`, true},
		{"provider false", `{"include_usage":true}`, `{"include_usage":false}`, "", `{"include_usage":false}`, true},
		{"model false", `{"include_usage":true}`, `{"include_usage":true}`, `{"include_usage":false}`, `{"include_usage":false}`, true},
		{"config true beats client false", `{"include_usage":false}`, `{"include_usage":true}`, "", `{"include_usage":true}`, true},
		{"model empty replaces provider", `{"include_usage":false}`, `{"include_usage":false,"provider":1}`, `{}`, `{"include_usage":true}`, true},
		{"preserve vendor", `{ "vendor" : 1.00e+3 }`, "", "", `{"include_usage":true,"vendor":1.00e+3}`, true},
		{"nonstream missing", "", "", "", "", false},
		{"nonstream options", `{ "include_usage" : false }`, "", "", `{ "include_usage" : false }`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := configured.Route{UpstreamModel: "a", ReasoningField: "reasoning_content", ProviderBody: map[string]json.RawMessage{}, ModelBody: map[string]json.RawMessage{}}
			raw := `{"model":"router","messages":[{"role":"user","content":"x"}],"stream":false`
			if tc.stream {
				raw = strings.Replace(raw, `false`, `true`, 1)
			}
			if tc.client != "" {
				raw += `,"stream_options":` + tc.client
			}
			raw += `}`
			if tc.provider != "" {
				route.ProviderBody["stream_options"] = json.RawMessage(tc.provider)
			}
			if tc.model != "" {
				route.ModelBody["stream_options"] = json.RawMessage(tc.model)
			}
			out, err := AssembleBody(route, json.RawMessage(raw))
			if err != nil {
				t.Fatal(err)
			}
			var top map[string]json.RawMessage
			_ = json.Unmarshal(out, &top)
			if string(top["stream_options"]) != tc.want {
				t.Fatalf("options=%s want=%s", top["stream_options"], tc.want)
			}
		})
	}
}

func TestHotReasoningRenameAndCollision(t *testing.T) {
	untouched := `{ "role" : "user", "content" : "<>&\u4e2d", "extra" : 9007199254740993 }`
	for _, tc := range []struct {
		name, field, assistant string
		collision, renamed     bool
	}{
		{"text", "reasoning", `{"role":"assistant","content":"x","reasoning_content":"<r>","reasoning_details":[1]}`, false, true},
		{"null rename", "reasoning", `{"role":"assistant","content":"x","reasoning_content":null}`, false, true},
		{"no source", "reasoning", `{ "role" : "assistant", "content" : "x", "reasoning":null }`, false, false},
		{"no reasoning", "reasoning", `{ "role" : "assistant", "content" : "x" }`, false, false},
		{"default", "reasoning_content", `{ "role":"assistant", "content":"x", "reasoning_content":null,"reasoning":null }`, false, false},
		{"both text", "reasoning", `{"role":"assistant","content":"x","reasoning_content":"r","reasoning":"s"}`, true, false},
		{"source null", "reasoning", `{"role":"assistant","content":"x","reasoning_content":null,"reasoning":"s"}`, true, false},
		{"target null", "reasoning", `{"role":"assistant","content":"x","reasoning_content":"r","reasoning":null}`, true, false},
		{"both null", "reasoning", `{"role":"assistant","content":"x","reasoning_content":null,"reasoning":null}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := `[ ` + untouched + ` , ` + tc.assistant + ` ]`
			raw := json.RawMessage(`{"model":"router","messages":` + history + `}`)
			out, err := AssembleBody(configured.Route{UpstreamModel: "a", ReasoningField: tc.field}, raw)
			if tc.collision {
				if err == nil || out != nil {
					t.Fatal("collision accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var top map[string]json.RawMessage
			_ = json.Unmarshal(out, &top)
			if !tc.renamed {
				if string(top["messages"]) != history {
					t.Fatal("unchanged history rewritten")
				}
				return
			}
			var messages []json.RawMessage
			_ = json.Unmarshal(top["messages"], &messages)
			if string(messages[0]) != untouched {
				t.Fatal("untouched message rewritten")
			}
			var before, after map[string]json.RawMessage
			_ = json.Unmarshal([]byte(tc.assistant), &before)
			_ = json.Unmarshal(messages[1], &after)
			before[tc.field] = before["reasoning_content"]
			delete(before, "reasoning_content")
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("rename lost fields: %s", messages[1])
			}
		})
	}
}

func TestPrepareRequestCarriesNoRouterIdentity(t *testing.T) {
	route := configured.Route{API: "openai-compatible", BaseURL: "https://example.invalid/v1", Headers: map[string]string{"User-Agent": "custom", "x-modelrouter-profile": "oss", "X-ModelRouter-Client": "opencode", "X-Test": "config", "X-Wait-For-Slot": "false"}}
	prepared, err := PrepareRequest(route, json.RawMessage(`{"stream":false}`), "synthetic-key", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := prepared.Header["User-Agent"]; ok {
		t.Fatal("prepared header carries a User-Agent key; the outbound transport owns it")
	}
	for name := range prepared.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-modelrouter-") {
			t.Fatalf("prepared header carries %s", name)
		}
	}
	if prepared.Header.Get("X-Test") != "" {
		t.Fatal("unrecognized template header reached the vendor")
	}
	if prepared.Header.Get("X-Wait-For-Slot") != "" {
		t.Fatal("saved slot header reached the vendor without preset provenance")
	}
}

func TestHotPrepareFrozenBodyAndHeaders(t *testing.T) {
	route := configured.Route{API: "openai-compatible", BaseURL: "https://EXAMPLE.invalid:443/v1/", UpstreamModel: "must-not-reassemble", ReasoningField: "reasoning", Headers: map[string]string{"User-Agent": "custom {session}/{session} {other}", "X-Test": "config", "X-Wait-For-Slot": "false"}, ModelBody: map[string]json.RawMessage{"vendor": json.RawMessage(`"must-not-overlay"`)}}
	body := json.RawMessage(` { "model" : "already-assembled", "messages" : [ {"role":"assistant","content":"<>&","reasoning":null} ], "vendor" : 9007199254740993, "stream" : true } `)
	before := append([]byte(nil), body...)
	prepared, err := PrepareRequest(route, body, "synthetic-key", "0123abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if prepared.URL != "https://example.invalid/v1/chat/completions" || !prepared.ExpectedStream || prepared.ReasoningField != "reasoning" || !bytes.Equal(prepared.Body, body) {
		t.Fatalf("frozen request %+v", prepared)
	}
	for key, want := range map[string]string{"Content-Type": "application/json", "Accept": "text/event-stream", "Authorization": "Bearer synthetic-key", "X-Wait-For-Slot": "", "X-Test": "", "Accept-Encoding": ""} {
		if prepared.Header.Get(key) != want {
			t.Fatalf("header %s=%q", key, prepared.Header.Get(key))
		}
	}
	if route.Headers["User-Agent"] != "custom {session}/{session} {other}" || !bytes.Equal(before, body) {
		t.Fatal("input mutation")
	}
	prepared.Body[0] = '!'
	prepared.Header.Set("X-Test", "mutated")
	if !bytes.Equal(before, body) || route.Headers["X-Test"] != "config" {
		t.Fatal("prepared output aliases input")
	}
	plain, err := PrepareRequest(configured.Route{API: "openai-compatible", BaseURL: "http://127.0.0.1:19002/v1", ReasoningField: "reasoning_content"}, json.RawMessage(`{"stream":false}`), "synthetic-key", "")
	if _, ok := plain.Header["User-Agent"]; ok || err != nil || plain.ExpectedStream || plain.Header.Get("Accept") != "application/json" || plain.Header.Get("Accept-Encoding") != "" {
		t.Fatal("plain defaults", plain, err)
	}
}

func TestHotPrepareSafeFailures(t *testing.T) {
	route := configured.Route{API: "openai-compatible", BaseURL: "https://example.invalid/v1", ReasoningField: "reasoning_content"}
	for _, key := range []string{"", "secret-sentinel\n", "secret-sentinel\r", "secret-sentinel\x00", " secret-sentinel", "secret-sentinel ", "secret-sentinel\x7f", "secret-sentinel中", strings.Repeat("x", 8193)} {
		prepared, err := PrepareRequest(route, json.RawMessage(`{"stream":true}`), key, "")
		if err == nil || !reflect.DeepEqual(prepared, PreparedRequest{}) || strings.Contains(err.Error(), "secret-sentinel") {
			t.Fatal("credential failure leaked/returned request", err)
		}
	}
	for _, raw := range []string{`[]`, `{} {}`, `{"stream":null}`, `{"stream":"true"}`, `{"vendor":{"secret-sentinel":1,"secret-sentinel":2}}`} {
		prepared, err := PrepareRequest(route, json.RawMessage(raw), "synthetic-key", "")
		if err == nil || !reflect.DeepEqual(prepared, PreparedRequest{}) || strings.Contains(err.Error(), "secret-sentinel") {
			t.Fatal("body failure", err)
		}
	}
	route.Headers = map[string]string{"X-Session": "{session}"}
	for _, session := range []string{"", "secret-sentinel\r\n", "secret-sentinel\x00"} {
		prepared, err := PrepareRequest(route, json.RawMessage(`{}`), "synthetic-key", session)
		if err == nil || !reflect.DeepEqual(prepared, PreparedRequest{}) || strings.Contains(err.Error(), "secret-sentinel") {
			t.Fatal("unsafe session", err)
		}
	}
	route.Headers = nil
	route.BaseURL = "https://user:secret-sentinel@example.invalid/v1"
	if prepared, err := PrepareRequest(route, json.RawMessage(`{}`), "synthetic-key", ""); err == nil || !reflect.DeepEqual(prepared, PreparedRequest{}) || strings.Contains(err.Error(), "secret-sentinel") {
		t.Fatal("unsafe URL", err)
	}
}

// TestAssembledBodiesMeasureTheFinalLimit proves the last boundary of the
// request chain: an assembly whose input fits the admitted bound but whose
// completed body does not is refused with the fixed 413 category, before any
// prepared request can be sent. Small explicit limits exercise the same code
// as the production 512 MiB cap without allocating a production-sized body.
func TestAssembledBodiesMeasureTheFinalLimit(t *testing.T) {
	const longModel = "upstream-model-longer-than-router"
	route := configured.Route{API: "openai-compatible", BaseURL: "https://a.invalid/v1", UpstreamModel: longModel}
	raw := json.RawMessage(`{"model":"router","messages":[{"role":"user","content":"x"}]}`)
	limit := int64(len(raw)) + 1

	t.Run("chat_target", func(t *testing.T) {
		body, err := AssembleChatTargetBodyWithin(route, raw, limit)
		if err == nil || body != nil {
			t.Fatalf("assembled body past the limit was returned: %d", len(body))
		}
		wantUpstreamCode(t, err, CodeTooLarge)
	})
	t.Run("native_target", func(t *testing.T) {
		overlaid := route
		overlaid.ModelBody = map[string]json.RawMessage{"padding": json.RawMessage(`"` + strings.Repeat("a", 64) + `"`)}
		body, err := AssembleNativeBodyWithin(overlaid, raw, limit)
		if err == nil || body != nil {
			t.Fatalf("assembled native body past the limit was returned: %d", len(body))
		}
		wantUpstreamCode(t, err, CodeTooLarge)
	})
	t.Run("prepared", func(t *testing.T) {
		body := json.RawMessage(`{"model":"router","messages":[{"role":"user","content":"x"}]}`)
		prepared, err := PrepareNativeRequestWithin(route, body, false, syntheticTargetKey, "", int64(len(body))-1)
		if err == nil || !reflect.DeepEqual(prepared, PreparedRequest{}) {
			t.Fatal("measured body past the limit produced a prepared request")
		}
		wantUpstreamCode(t, err, CodeTooLarge)
	})
}

func TestHotAssemblyWholeStrictBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		ok          bool
	}{
		{"depth64", strings.Repeat("[", 63) + "0" + strings.Repeat("]", 63), true},
		{"depth65", strings.Repeat("[", 64) + "0" + strings.Repeat("]", 64), false},
		{"duplicate", `{"secret-sentinel":1,"secret-sentinel":2}`, false},
		{"UTF8", `"secret-sentinel` + string([]byte{0xff}) + `"`, false},
		{"trailing", `{} {}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := configured.Route{API: "openai-compatible", BaseURL: "https://a.invalid/v1", UpstreamModel: "a", ModelBody: map[string]json.RawMessage{"vendor": json.RawMessage(tc.value)}}
			body, err := AssembleBody(route, json.RawMessage(`{"model":"router","messages":[ { "role":"user", "content":"x" } ]}`))
			if !tc.ok {
				if err == nil || body != nil || strings.Contains(err.Error(), "secret-sentinel") {
					t.Fatalf("whole strict boundary missing: err=%v bodyNil=%v", err, body == nil)
				}
				return
			}
			want := `{"messages":[ { "role":"user", "content":"x" } ],"model":"a","vendor":` + tc.value + `}`
			if err != nil || string(body) != want {
				t.Fatalf("strict validation must preserve raw values: %v", err)
			}
			prepared, err := PrepareRequest(route, body, "synthetic-key", "")
			if err != nil || !bytes.Equal(prepared.Body, body) {
				t.Fatal("assembled body not preparable unchanged", err)
			}
		})
	}
}

// TestAccountPrecisionFinalOverlay proves the approved P15 last-layer exception:
// after inbound → template provider/model → endpoint top-level overlays, the
// actual account's canonical precision wins, a default removes lower-priority
// quantizations, an empty provider object is omitted, and a non-OpenRouter
// account strips the whole OpenRouter-specific top-level provider object.
func TestAccountPrecisionFinalOverlay(t *testing.T) {
	const base = `{"model":"router","messages":[{"role":"user","content":"x"}],"big":9223372036854775807,"temperature":0.9}`
	topOf := func(t *testing.T, body json.RawMessage) map[string]json.RawMessage {
		t.Helper()
		var top map[string]json.RawMessage
		if err := json.Unmarshal(body, &top); err != nil {
			t.Fatal(err)
		}
		return top
	}

	t.Run("account wins and keeps other provider members", func(t *testing.T) {
		route := configured.Route{UpstreamModel: "wire", ReasoningField: "reasoning_content", TemplateID: "openrouter",
			OpenRouterQuantizations: []string{"fp8"},
			ProviderBody:            map[string]json.RawMessage{"provider": json.RawMessage(`{"order":["vendor"],"quantizations":["int4"]}`)},
			ModelBody:               map[string]json.RawMessage{"provider": json.RawMessage(`{"quantizations":["int8"]}`)},
			EndpointBody:            map[string]json.RawMessage{"provider": json.RawMessage(`{"quantizations":["fp16"],"require_parameters":true}`)}}
		body, err := AssembleBody(route, json.RawMessage(base))
		if err != nil {
			t.Fatal(err)
		}
		top := topOf(t, body)
		if got := string(top["provider"]); got != `{"quantizations":["fp8"],"require_parameters":true}` {
			t.Fatalf("provider=%s", got)
		}
		if string(top["model"]) != `"wire"` || string(top["big"]) != "9223372036854775807" || string(top["temperature"]) != "0.9" {
			t.Fatalf("unrelated fields changed: %s", body)
		}
	})

	t.Run("default removes lower quantizations and omits empty provider", func(t *testing.T) {
		route := configured.Route{UpstreamModel: "wire", ReasoningField: "reasoning_content", TemplateID: "openrouter",
			ProviderBody: map[string]json.RawMessage{"provider": json.RawMessage(`{"quantizations":["int4"],"order":["vendor"]}`)}}
		body, err := AssembleBody(route, json.RawMessage(base))
		if err != nil {
			t.Fatal(err)
		}
		if got := string(topOf(t, body)["provider"]); got != `{"order":["vendor"]}` {
			t.Fatalf("provider=%s", got)
		}
		only := route
		only.ProviderBody = map[string]json.RawMessage{"provider": json.RawMessage(`{"quantizations":["int4"]}`)}
		body, err = AssembleBody(only, json.RawMessage(base))
		if err != nil {
			t.Fatal(err)
		}
		if _, exists := topOf(t, body)["provider"]; exists {
			t.Fatalf("empty provider not omitted: %s", body)
		}
	})

	t.Run("absent provider is created only when needed", func(t *testing.T) {
		route := configured.Route{UpstreamModel: "wire", ReasoningField: "reasoning_content", TemplateID: "openrouter", OpenRouterQuantizations: []string{"fp8", "fp16"}}
		body, err := AssembleBody(route, json.RawMessage(base))
		if err != nil {
			t.Fatal(err)
		}
		if got := string(topOf(t, body)["provider"]); got != `{"quantizations":["fp8","fp16"]}` {
			t.Fatalf("provider=%s", got)
		}
		route.OpenRouterQuantizations = nil
		body, err = AssembleBody(route, json.RawMessage(base))
		if err != nil {
			t.Fatal(err)
		}
		if _, exists := topOf(t, body)["provider"]; exists {
			t.Fatalf("default invented a provider: %s", body)
		}
	})

	t.Run("invalid effective provider is rejected before dispatch", func(t *testing.T) {
		for _, value := range []string{`null`, `1`, `"x"`, `[1]`, `true`} {
			route := configured.Route{UpstreamModel: "wire", ReasoningField: "reasoning_content", TemplateID: "openrouter",
				EndpointBody: map[string]json.RawMessage{"provider": json.RawMessage(value)}}
			if body, err := AssembleBody(route, json.RawMessage(base)); err == nil || body != nil {
				t.Fatalf("provider %s accepted: %s", value, body)
			}
		}
	})

	t.Run("non openrouter strips the top-level provider", func(t *testing.T) {
		route := configured.Route{UpstreamModel: "wire", ReasoningField: "reasoning_content", TemplateID: "deepseek",
			ProviderBody: map[string]json.RawMessage{"provider": json.RawMessage(`{"quantizations":["fp8"],"order":["vendor"]}`)}}
		body, err := AssembleBody(route, json.RawMessage(`{"model":"router","messages":[{"role":"user","content":"x"}],"provider":{"inbound":true}}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, exists := topOf(t, body)["provider"]; exists {
			t.Fatalf("openrouter provider leaked to a non-openrouter account: %s", body)
		}
	})
}
func TestClientMarkerNeverForwarded(t *testing.T) {
	route := configured.Route{API: "openai-compatible", BaseURL: "https://p.invalid/v1", UpstreamModel: "m", Headers: map[string]string{"X-ModelRouter-Client": "opencode"}}
	p, e := PrepareRequest(route, json.RawMessage(`{"model":"m","messages":[]}`), "synthetic-key", strings.Repeat("a", 64))
	if e != nil {
		t.Fatal(e)
	}
	if p.Header.Get("X-ModelRouter-Client") != "" {
		t.Fatal("observation marker forwarded")
	}
}
