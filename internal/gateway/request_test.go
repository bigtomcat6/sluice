package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/upstream"
)

func TestHotTurnAndUnknownField(t *testing.T) {
	for _, tc := range []struct{ role, turn string }{{"user", "new_turn"}, {"system", "new_turn"}, {"assistant", "continuation"}} {
		raw := []byte(`{"model":"router","messages":[{"role":"` + tc.role + `","content":"x","extra":null}],"top_p":0.8,"reasoning_effort":{"vendor":"any"},"temperature":[null],"input":true,"functions":42}`)
		req, err := ValidateRequest(raw)
		if err != nil || req.TurnKind != tc.turn || req.Model != "router" || req.Stream || !bytes.Equal(req.Body, raw) {
			t.Fatalf("role=%s: req=%+v err=%v", tc.role, req, err)
		}
		raw[0] = '!'
		if req.Body[0] != '{' {
			t.Fatal("request does not own body")
		}
	}
	for _, key := range []string{"provider", "models", "route", "transforms", "plugins", "base_url", "api_key"} {
		_, err := ValidateRequest([]byte(`{"model":"router","messages":[{"role":"user","content":"x"}],"` + key + `":null}`))
		var e *Error
		if !errors.As(err, &e) || e.Code != CodeUnsupportedParam {
			t.Fatalf("bypass %s: %v", key, err)
		}
	}
	for _, tc := range []struct {
		n  string
		ok bool
	}{{"1", true}, {" 1 ", true}, {"2", false}, {"0", false}, {"-1", false}, {"null", false}, {`"1"`, false}, {"1.0", false}, {"1e0", false}, {"true", false}, {"[1]", false}} {
		_, err := ValidateRequest([]byte(`{"model":"router","messages":[{"role":"user","content":"x"}],"n":` + tc.n + `}`))
		if (err == nil) != tc.ok {
			t.Fatalf("n=%s: %v", tc.n, err)
		}
	}
}

func TestHotStrictRequestBoundary(t *testing.T) {
	base := `{"model":"router","messages":[{"role":"user","content":"x"}]`
	for _, tc := range []struct{ name, raw, code string }{
		{"nested duplicate", base + `,"vendor":{"secret-sentinel":1,"secret-sentinel":2}}`, CodeDuplicateField},
		{"escaped duplicate", base + `,"vendor":{"a":1,"\u0061":2}}`, CodeDuplicateField},
		{"depth65", base + `,"vendor":` + strings.Repeat("[", 64) + `0` + strings.Repeat("]", 64) + `}`, CodeDepthExceeded},
		{"utf8", base + `,"vendor":"` + string([]byte{0xff}) + `"}`, CodeInvalidJSON},
		{"two objects", base + `} {}`, CodeInvalidJSON},
		{"array", `[]`, CodeInvalidJSON},
		{"null", `null`, CodeInvalidJSON},
		{"empty messages", `{"model":"router","messages":[]}`, CodeInvalidMessages},
		{"role", `{"model":"router","messages":[{"role":"secret-sentinel","content":"x"}]}`, CodeInvalidMessages},
		{"content", `{"model":"router","messages":[{"role":"user","content":[{"type":"secret-sentinel"}]}]}`, CodeUnsupportedContent},
		{"stream null", base + `,"stream":null}`, CodeInvalidRequest},
		{"stream type", base + `,"stream":"true"}`, CodeInvalidRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := ValidateRequest([]byte(tc.raw))
			var e *Error
			if !errors.As(err, &e) || e.Code != tc.code || len(req.Body) != 0 || strings.Contains(err.Error(), "secret-sentinel") {
				t.Fatalf("req=%+v err=%v want=%s", req, err, tc.code)
			}
		})
	}
	if _, err := ValidateRequest([]byte(base + `,"vendor":` + strings.Repeat("[", 63) + `0` + strings.Repeat("]", 63) + `}`)); err != nil {
		t.Fatal("depth64 rejected", err)
	}
}

func TestValidateModelRequiresNonemptyString(t *testing.T) {
	for _, tc := range []struct{ name, field string }{
		{"missing", ""},
		{"null", `"model":null,`},
		{"empty", `"model":"",`},
		{"number", `"model":1,`},
		{"boolean", `"model":true,`},
		{"object", `"model":{"PRIVATE_BODY":true},`},
		{"array", `"model":["PRIVATE_BODY"],`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := ValidateRequest([]byte(`{` + tc.field + `"messages":[{"role":"user","content":"PRIVATE_BODY"}]}`))
			var e *Error
			if !errors.As(err, &e) || e.Code != CodeInvalidRequest {
				t.Errorf("want invalid_request, got %v", err)
			}
			if req.Body != nil || req.Model != "" {
				t.Error("invalid model produced a validated request")
			}
			if err != nil && strings.Contains(err.Error(), "PRIVATE_BODY") {
				t.Error("validation error leaked request body")
			}
		})
	}
}

const hotCalls = `{"role":"assistant","content":null,"tool_calls":[{"id":"one","type":"function","function":{"name":"f","arguments":"not JSON {"}},{"id":"two","type":"function","function":{"name":"g","arguments":""}}]}`
const hotResults = `{"role":"tool","tool_call_id":"two","content":"2"},{"role":"tool","tool_call_id":"one","content":"1"}`

func TestHotToolTurnsAndHistory(t *testing.T) {
	for _, tc := range []struct{ history, turn string }{
		{hotCalls + `,` + hotResults, "continuation"},
		{hotCalls + `,` + hotResults + `,{"role":"assistant","content":"done"}`, "continuation"},
		{hotCalls + `,` + hotResults + `,{"role":"user","content":"new"}`, "new_turn"},
		{hotCalls + `,` + hotResults + `,{"role":"system","content":"new"}`, "new_turn"},
	} {
		req, err := ValidateRequest([]byte(`{"model":"router","messages":[` + tc.history + `]}`))
		if err != nil || req.TurnKind != tc.turn {
			t.Fatal("valid parallel history/turn", req, err)
		}
	}
	for i, history := range []string{
		`{"role":"tool","tool_call_id":"secret-sentinel","content":"x"}`,
		hotCalls,
		hotCalls + `,{"role":"user","content":"unresolved"}`,
		hotCalls + `,{"role":"assistant","content":"unresolved"}`,
		hotCalls + `,` + hotResults + `,{"role":"tool","tool_call_id":"one","content":"duplicate"}`,
		strings.Replace(hotCalls, `"two"`, `"one"`, 1) + `,` + hotResults,
		strings.Replace(hotCalls, `"not JSON {"`, `null`, 1) + `,` + hotResults,
		strings.Replace(hotCalls, `"not JSON {"`, `{}`, 1) + `,` + hotResults,
	} {
		_, err := ValidateRequest([]byte(`{"model":"router","messages":[` + history + `]}`))
		if err == nil || strings.Contains(err.Error(), "secret-sentinel") {
			t.Fatalf("malformed history case %d accepted/leaked: %v", i, err)
		}
	}
}

// JSON null unmarshals into a string without an error; it is not a string.
// Exercise the shared validator and the legacy consumer before changing it.
func TestHotToolArgumentsMustBeString(t *testing.T) {
	for _, arguments := range []string{`null`, `{}`, `[]`, `1`, `true`} {
		calls := json.RawMessage(`[{"id":"one","type":"function","function":{"name":"f","arguments":` + arguments + `}}]`)
		if err := validateToolCalls(calls); err == nil {
			t.Fatalf("shared helper accepts arguments=%s", arguments)
		}
	}
	raw := []byte(`{"model":"router","messages":[{"role":"assistant","tool_calls":[{"id":"one","type":"function","function":{"name":"f","arguments":null}}]},{"role":"tool","tool_call_id":"one","content":"x"}]}`)
	if _, err := ValidateRequest(raw); err == nil {
		t.Fatal("request caller accepts null arguments")
	}
}

func TestHotSelectedEffectiveValidation(t *testing.T) {
	g, err := configured.CompileGraph(configured.GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Providers: []configured.ProviderSpec{
			{ID: "a", Name: "A", API: "openai-compatible", BaseURL: "https://a.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "HOT_SYNTH_A"}, Models: map[string]configured.ModelSpec{"a": {Limit: configured.Limit{Context: 1000000, Output: 393216}, Body: map[string]json.RawMessage{"max_tokens": json.RawMessage(`65536`)}}}},
			{ID: "b", Name: "B", API: "openai-compatible", BaseURL: "https://b.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "HOT_SYNTH_B"}, Models: map[string]configured.ModelSpec{"b": {Limit: configured.Limit{Context: 262144, Output: 32768}, Body: map[string]json.RawMessage{"max_tokens": json.RawMessage(`65536`)}}}},
		}, Endpoints: []configured.EndpointSpec{{ID: "e", Default: "a", Upstreams: []configured.Upstream{{Provider: "a", Model: "a"}, {Provider: "b", Model: "b"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	ep, _ := g.Endpoint("e")
	if ep.Limit.Output != 32768 {
		t.Fatal("advertisement", ep.Limit)
	}
	req, err := ValidateRequest([]byte(`{"model":"router","messages":[{"role":"user","content":"x"}],"max_tokens":"client-invalid","temperature":{"anything":true},"reasoning_effort":null}`))
	if err != nil {
		t.Fatal("inbound must defer output check", err)
	}
	for _, provider := range []string{"a", "b"} {
		route, _ := g.Route("e", provider)
		body, err := ValidateSelectedRequest(req, route)
		if provider == "a" {
			if err != nil || !bytes.Contains(body, []byte(`"max_tokens":65536`)) {
				t.Fatal("selected a effective limit", err)
			}
			var top map[string]json.RawMessage
			if err := json.Unmarshal(body, &top); err != nil || string(top["temperature"]) != `{"anything":true}` || string(top["reasoning_effort"]) != `null` {
				t.Fatal("selected validation must retain arbitrary values", err)
			}
		} else if err == nil || body != nil {
			t.Fatal("selected b effective limit accepted")
		}
	}
	base := `{"model":"router","messages":[{"role":"user","content":"x"}],"stream":true`
	for _, tc := range []struct {
		name, client, overlay string
		ok                    bool
	}{
		{"replace bad token", `,"max_tokens":null`, `{"max_tokens":10}`, true},
		{"replace bad options", `,"stream_options":null`, `{"stream_options":{"include_usage":false}}`, true},
		{"replace bad flag", `,"stream_options":{"include_usage":"bad"}`, `{"stream_options":{}}`, true},
		{"bad token", `,"max_tokens":null`, `{}`, false},
		{"quoted token", `,"max_tokens":"10"`, `{}`, false},
		{"fraction token", `,"max_tokens":1.0`, `{}`, false},
		{"zero token", `,"max_tokens":0`, `{}`, false},
		{"over token", `,"max_completion_tokens":101`, `{}`, false},
		{"both tokens", `,"max_tokens":10,"max_completion_tokens":10`, `{}`, false},
		{"options null", `,"stream_options":null`, `{}`, false},
		{"options array", `,"stream_options":[]`, `{}`, false},
		{"flag null", `,"stream_options":{"include_usage":null}`, `{}`, false},
		{"flag number", `,"stream_options":{"include_usage":1}`, `{}`, false},
		{"extra options", `,"stream_options":{"vendor":9007199254740993}`, `{}`, true},
		{"effective n2", ``, `{"n":2}`, false},
		{"effective n0", ``, `{"n":0}`, false},
		{"effective quoted n", ``, `{"n":"1"}`, false},
		{"effective decimal n", ``, `{"n":1.0}`, false},
		{"effective exponent n", ``, `{"n":1e0}`, false},
		{"effective null n", ``, `{"n":null}`, false},
		{"effective n1", ``, `{"n":1}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := ValidateRequest([]byte(base + tc.client + `}`))
			if err != nil {
				t.Fatal("inbound rejected before overlay", err)
			}
			var overlay map[string]json.RawMessage
			_ = json.Unmarshal([]byte(tc.overlay), &overlay)
			body, err := ValidateSelectedRequest(req, configured.Route{UpstreamModel: "a", ReasoningField: "reasoning_content", Limit: configured.Limit{Context: 1000, Output: 100}, ModelBody: overlay})
			if (err == nil) != tc.ok || !tc.ok && body != nil {
				t.Fatal("effective validation", err, string(body))
			}
		})
	}
	if _, err := ValidateRequest([]byte(base + `,"n":2}`)); err == nil {
		t.Fatal("input n2 may not be rescued by n1 config")
	}
	for _, n := range []string{"2", "null", "1.0"} {
		req, err := ValidateRequest([]byte(base + `}`))
		if err != nil {
			t.Fatal(err)
		}
		if body, err := ValidateSelectedRequest(req, configured.Route{UpstreamModel: "a", ProviderBody: map[string]json.RawMessage{"n": json.RawMessage(n)}, ModelBody: map[string]json.RawMessage{"n": json.RawMessage(`1`)}}); err != nil || body == nil {
			t.Fatal("effective model n1 must replace provider value", err)
		}
	}
	collision, err := ValidateRequest([]byte(`{"model":"router","messages":[{"role":"assistant","content":"x","reasoning_content":null,"reasoning":null}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if body, err := ValidateSelectedRequest(collision, configured.Route{UpstreamModel: "a", ReasoningField: "reasoning"}); err == nil || body != nil {
		t.Fatal("collision accepted")
	} else {
		var e *Error
		if !errors.As(err, &e) {
			t.Fatal("not safe gateway error", err)
		}
	}
}

func TestHotSelectedOwnsFrozenBody(t *testing.T) {
	// Every member here is known to the Chat boundary: C4b strips unknown
	// siblings before assembly, so the raw history and unresolved literal must
	// stay exact through the known `reasoning_details` and `user` members.
	history := `[ { "role" : "assistant", "content" : "<>&\u4e2d", "reasoning_details" : {"n":9007199254740993} } ]`
	raw := []byte(`{"model":"router","messages":` + history + `,"stream":true,"user":"{env:NOT_RESOLVED}"}`)
	req, err := ValidateRequest(raw)
	if err != nil {
		t.Fatal(err)
	}
	route := configured.Route{UpstreamModel: "a", ReasoningField: "reasoning", ProviderBody: map[string]json.RawMessage{"literal": json.RawMessage(`"{file:/not-resolved}"`)}}
	body, err := ValidateSelectedRequest(req, route)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"literal":"{file:/not-resolved}","messages":` + history + `,"model":"a","stream":true,"stream_options":{"include_usage":true},"user":"{env:NOT_RESOLVED}"}`
	if string(body) != want || !bytes.Equal(raw, req.Body) {
		t.Fatal("frozen body changed raw values/history or input")
	}
	req.Body[0] = '!'
	raw[0] = '!'
	route.ProviderBody["literal"][1] = '!'
	if string(body) != want {
		t.Fatal("selected result aliases request or route")
	}
}

// Case-folded decoding would let an unknown alias change validation or the turn
// while the preserved standard role still describes a different history. C4b
// strips the alias siblings before selection, so `want` pins the sanitized
// message bytes: exact members and values survive, aliases never do.
func TestHotExactMessageFields(t *testing.T) {
	for _, tc := range []struct{ name, history, want, turn, code string }{
		{"reported orphan", `{"role":"tool","Role":"user","tool_call_id":"orphan","content":"x"}`, "", "", CodeInvalidToolHistory},
		{"orphan reverse order", `{"Role":"user","role":"tool","tool_call_id":"orphan","content":"x"}`, "", "", CodeInvalidToolHistory},
		{"invalid role", `{"role":"secret-sentinel","Role":"user","content":"x"}`, "", "", CodeInvalidMessages},
		{"missing role", `{"Role":"user","content":"x"}`, "", "", CodeInvalidMessages},
		{"user authoritative", `{ "role":"user", "Role":"assistant", "content":"<>&\u4e2d" }`, `[{"role":"user","content":"<>&\u4e2d"}]`, "new_turn", ""},
		{"user reverse order", `{ "Role":"assistant", "role":"user", "content":"x" }`, `[{"role":"user","content":"x"}]`, "new_turn", ""},
		{"assistant authoritative", `{ "role":"assistant", "Role":"user", "content":"x" }`, `[{"role":"assistant","content":"x"}]`, "continuation", ""},
		{"assistant reverse order", `{ "Role":"user", "role":"assistant", "content":"x" }`, `[{"role":"assistant","content":"x"}]`, "continuation", ""},
		{"alias arbitrary value", `{ "role":"system", "Role":{"unknown":9007199254740993}, "content":"x" }`, `[{"role":"system","content":"x"}]`, "new_turn", ""},
		{"invalid content", `{"role":"user","content":{},"Content":"x"}`, "", "", CodeInvalidMessages},
		{"missing content", `{"role":"user","Content":"x"}`, "", "", CodeInvalidMessages},
		{"exact content extra", `{ "role":"user", "content":"x", "Content":{} }`, `[{"role":"user","content":"x"}]`, "new_turn", ""},
		{"hidden legacy call", `{"role":"user","content":"x","function_call":{},"Function_Call":null}`, "", "", CodeUnsupportedFeature},
		{"hidden tool calls", `{"role":"user","content":"x","tool_calls":[],"Tool_Calls":null}`, "", "", CodeInvalidToolHistory},
		{"hidden tool id", hotCalls + `,{"role":"tool","tool_call_id":"orphan","Tool_Call_ID":"two","content":"x"},{"role":"tool","tool_call_id":"one","content":"x"}`, "", "", CodeInvalidToolHistory},
		{"tool authoritative", hotCalls + `,{"role":"tool","Role":"user","tool_call_id":"two","Tool_Call_ID":{},"content":"x"},{"role":"tool","Role":"user","tool_call_id":"one","content":"x"}`, `[{"role":"assistant","content":null,"tool_calls":[{"id":"one","type":"function","function":{"name":"f","arguments":"not JSON {"}},{"id":"two","type":"function","function":{"name":"g","arguments":""}}]},{"role":"tool","tool_call_id":"two","content":"x"},{"role":"tool","tool_call_id":"one","content":"x"}]`, "continuation", ""},
		{"missing exact reasoning", `{"role":"assistant","Reasoning_Content":"x"}`, "", "", CodeInvalidMessages},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := `[ ` + tc.history + ` ]`
			raw := []byte(`{"model":"router","messages":` + history + `}`)
			req, err := ValidateRequest(raw)
			if tc.code != "" {
				var e *Error
				if !errors.As(err, &e) || e.Code != tc.code || req.Body != nil || strings.Contains(err.Error(), "secret-sentinel") {
					t.Fatalf("invalid standard field accepted/leaked: req=%+v err=%v want=%s", req, err, tc.code)
				}
				return
			}
			if err != nil || req.TurnKind != tc.turn || !bytes.Equal(req.Body, raw) {
				t.Fatalf("exact role/raw authority: turn=%s err=%v", req.TurnKind, err)
			}
			body, err := ValidateSelectedRequest(req, configured.Route{UpstreamModel: "a", ReasoningField: "reasoning"})
			var top map[string]json.RawMessage
			if err != nil || json.Unmarshal(body, &top) != nil || string(top["messages"]) != tc.want {
				t.Fatalf("known history bytes lost or alias retained: %s want=%s err=%v", body, tc.want, err)
			}
		})
	}
}

func TestHotExactNestedFields(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		validate  func(json.RawMessage) error
		ok        bool
	}{
		{"content type shadow", `[{"type":"image","Type":"text","text":"x"}]`, validateContent, false},
		{"content type missing", `[{"Type":"text","text":"x"}]`, validateContent, false},
		{"content text shadow", `[{"type":"text","text":null,"Text":"x"}]`, validateContent, false},
		{"content text missing", `[{"type":"text","Text":"x"}]`, validateContent, false},
		{"content exact plus aliases", `[{"type":"text","Type":{},"text":"x","Text":42}]`, validateContent, true},
		{"call id shadow", `[{"id":"","ID":"one","type":"function","function":{"name":"f","arguments":""}}]`, validateToolCalls, false},
		{"call id missing", `[{"ID":"one","type":"function","function":{"name":"f","arguments":""}}]`, validateToolCalls, false},
		{"call type shadow", `[{"id":"one","type":"bad","Type":"function","function":{"name":"f","arguments":""}}]`, validateToolCalls, false},
		{"call type missing", `[{"id":"one","Type":"function","function":{"name":"f","arguments":""}}]`, validateToolCalls, false},
		{"call function shadow", `[{"id":"one","type":"function","function":null,"Function":{"name":"f","arguments":""}}]`, validateToolCalls, false},
		{"call function missing", `[{"id":"one","type":"function","Function":{"name":"f","arguments":""}}]`, validateToolCalls, false},
		{"call name shadow", `[{"id":"one","type":"function","function":{"name":"","Name":"f","arguments":""}}]`, validateToolCalls, false},
		{"call name missing", `[{"id":"one","type":"function","function":{"Name":"f","arguments":""}}]`, validateToolCalls, false},
		{"call arguments shadow", `[{"id":"one","type":"function","function":{"name":"f","arguments":null,"Arguments":""}}]`, validateToolCalls, false},
		{"call arguments missing", `[{"id":"one","type":"function","function":{"name":"f","Arguments":""}}]`, validateToolCalls, false},
		{"call exact plus aliases", `[{"id":"one","ID":{},"type":"function","Type":42,"function":{"name":"f","Name":[],"arguments":"not JSON {","Arguments":null},"Function":false}]`, validateToolCalls, true},
		{"choice type shadow", `{"type":"bad","Type":"function","function":{"name":"f"}}`, validateToolChoice, false},
		{"choice type missing", `{"Type":"function","function":{"name":"f"}}`, validateToolChoice, false},
		{"choice function shadow", `{"type":"function","function":null,"Function":{"name":"f"}}`, validateToolChoice, false},
		{"choice function missing", `{"type":"function","Function":{"name":"f"}}`, validateToolChoice, false},
		{"choice name shadow", `{"type":"function","function":{"name":"","Name":"f"}}`, validateToolChoice, false},
		{"choice name missing", `{"type":"function","function":{"Name":"f"}}`, validateToolChoice, false},
		{"choice exact plus aliases", `{"type":"function","Type":42,"function":{"name":"f","Name":[]},"Function":false}`, validateToolChoice, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.validate(json.RawMessage(tc.raw)); (err == nil) != tc.ok {
				t.Fatalf("exact nested fields: err=%v wantOK=%v", err, tc.ok)
			}
		})
	}
	for _, tc := range []struct {
		raw string
		ok  bool
	}{
		{`[{"type":"bad","Type":"function","function":{"name":"f"}}]`, false},
		{`[{"Type":"function","function":{"name":"f"}}]`, false},
		{`[{"type":"function","function":null,"Function":{"name":"f"}}]`, false},
		{`[{"type":"function","Function":{"name":"f"}}]`, false},
		{`[{"type":"function","function":{"name":"","Name":"f"}}]`, false},
		{`[{"type":"function","function":{"Name":"f"}}]`, false},
		{`[{"type":"function","Type":42,"function":{"name":"f","Name":[]},"Function":false}]`, true},
	} {
		if err := validateTools(map[string]json.RawMessage{"tools": json.RawMessage(tc.raw)}); (err == nil) != tc.ok {
			t.Errorf("exact tools %s: err=%v wantOK=%v", tc.raw, err, tc.ok)
		}
	}
	calls := json.RawMessage(`[{"id":"one","ID":"alias","type":"function","function":{"name":"f","arguments":""}}]`)
	if ids, err := assistantToolCallIDs(calls); err != nil || len(ids) != 1 || ids[0] != "one" {
		t.Fatalf("sequence IDs must use exact id: ids=%v err=%v", ids, err)
	}
}

// Exercise every actual shared-helper consumer without changing its policy.
func TestHotExactSharedConsumers(t *testing.T) {
	for _, consumer := range []struct {
		name, model string
		validate    func([]byte) (ValidatedRequest, error)
	}{
		{"hot", "router", ValidateRequest},
	} {
		t.Run(consumer.name, func(t *testing.T) {
			base := `{"model":"` + consumer.model + `","messages":[`
			valid := []byte(base + hotCalls + `,` + hotResults + `],"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":{"type":"function","function":{"name":"f"}}}`)
			if req, err := consumer.validate(valid); err != nil || !bytes.Equal(req.Body, valid) {
				t.Fatalf("valid shared history/tools: %v", err)
			}
			invalid := []byte(base + `{"role":"tool","Role":"user","tool_call_id":"orphan","content":"x"}]}`)
			if _, err := consumer.validate(invalid); err == nil {
				t.Fatal("shared consumer accepted case-hidden orphan")
			}
			aliases := []byte(base + `{"role":"assistant","Role":{},"tool_calls":[{"id":"one","ID":"alias","type":"function","Type":42,"function":{"name":"f","Name":[],"arguments":"","Arguments":null},"Function":false}]},{"role":"tool","tool_call_id":"one","content":[{"type":"text","Type":{},"text":"x","Text":42}]}],"tools":[{"type":"function","Type":42,"function":{"name":"f","Name":[]},"Function":false}],"tool_choice":{"type":"function","Type":42,"function":{"name":"f","Name":[]},"Function":false}}`)
			got, err := consumer.validate(aliases)
			if err != nil || !bytes.Equal(got.Body, aliases) {
				t.Fatalf("unknown aliases must not shadow exact fields: %v", err)
			}
		})
	}
}

func TestHotSelectedCompiledBodyDepth(t *testing.T) {
	req, err := ValidateRequest([]byte(`{"model":"router","messages":[ { "role":"user", "content":"<>&\u4e2d" } ]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"provider", "model"} {
		for _, tc := range []struct {
			name   string
			arrays int
			ok     bool
		}{{"whole64", 63, true}, {"whole65", 64, false}} {
			t.Run(scope+"/"+tc.name, func(t *testing.T) {
				value := json.RawMessage(strings.Repeat("[", tc.arrays) + "0" + strings.Repeat("]", tc.arrays))
				p := configured.ProviderSpec{ID: "a", Name: "A", API: "openai-compatible", BaseURL: "https://a.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "HOT_SYNTH_DEPTH"}, Models: map[string]configured.ModelSpec{"a": {Limit: configured.Limit{Context: 1000, Output: 100}}}}
				if scope == "provider" {
					p.Body = map[string]json.RawMessage{"vendor": value}
				} else {
					p.Models["a"] = configured.ModelSpec{Limit: configured.Limit{Context: 1000, Output: 100}, Body: map[string]json.RawMessage{"vendor": value}}
				}
				g, err := configured.CompileGraph(configured.GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", Providers: []configured.ProviderSpec{p}, Endpoints: []configured.EndpointSpec{{ID: "e", Default: "a", Upstreams: []configured.Upstream{{Provider: "a", Model: "a"}}}}})
				if err != nil {
					t.Fatal("valid config input must compile", err)
				}
				route, err := g.Route("e", "a")
				if err != nil {
					t.Fatal(err)
				}
				body, err := ValidateSelectedRequest(req, route)
				if !tc.ok {
					var e *Error
					if !errors.As(err, &e) || body != nil {
						t.Fatalf("compiled overlay depth65 admitted before persistence: err=%v bodyNil=%v", err, body == nil)
					}
					return
				}
				if err != nil {
					t.Fatal("whole depth64 rejected", err)
				}
				want := `{"messages":[ { "role":"user", "content":"<>&\u4e2d" } ],"model":"a","vendor":` + string(value) + `}`
				if string(body) != want {
					t.Fatal("strict check changed raw body")
				}
				prepared, err := upstream.PrepareRequest(route, body, "synthetic-key", "")
				if err != nil || !bytes.Equal(prepared.Body, body) {
					t.Fatal("validated body must be preparable without rewriting", err)
				}
			})
		}
	}
}
