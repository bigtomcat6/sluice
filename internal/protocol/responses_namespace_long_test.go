package protocol

import (
	"errors"
	"strings"
	"testing"
)

func TestFlattenNamespaceToolNameKnownAnswers(t *testing.T) {
	namespace60 := strings.Repeat("a", 60)
	prefix46 := strings.Repeat("a", 46)
	cases := []struct {
		name      string
		namespace string
		tool      string
		want      string
	}{
		{"ordinary alias", "Synthetic-Ns_1", "Look-Up_2", "Synthetic-Ns_1__Look-Up_2"},
		{"sixty-three bytes", namespace60, "b", namespace60 + "__b"},
		{"exactly sixty-four bytes", namespace60, "bc", namespace60 + "__bc"},
		{"sixty-five bytes", namespace60, "bcd", prefix46 + "__6fa401d15eecb7e8"},
		{"sixty-seven bytes first prefix", namespace60, "bcdef", prefix46 + "__86f606e732a4c3d5"},
		{"sixty-seven bytes shared prefix", namespace60, "bcdeg", prefix46 + "__e0016b08efc368a0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := flattenNamespaceToolName(tc.namespace, tc.tool)
			if err != nil {
				t.Fatalf("flatten %q/%q: %v", tc.namespace, tc.tool, err)
			}
			if got != tc.want {
				t.Fatalf("flatten %q/%q = %q, want %q", tc.namespace, tc.tool, got, tc.want)
			}
			if len(got) > 64 {
				t.Fatalf("alias length = %d, want at most 64", len(got))
			}
		})
	}

	longest, err := flattenNamespaceToolName(strings.Repeat("x", 64), strings.Repeat("y", 64))
	if err != nil {
		t.Fatalf("longest components refused: %v", err)
	}
	longestPrefix := strings.Repeat("x", 46) + "__"
	if len(longest) != 64 || !strings.HasPrefix(longest, longestPrefix) {
		t.Fatalf("longest components alias = %q", longest)
	}
	suffix := strings.TrimPrefix(longest, longestPrefix)
	if len(suffix) != 16 {
		t.Fatalf("longest components hash suffix = %q", suffix)
	}
	for i := 0; i < len(suffix); i++ {
		if !(suffix[i] >= '0' && suffix[i] <= '9' || suffix[i] >= 'a' && suffix[i] <= 'f') {
			t.Fatalf("longest components suffix is not lowercase hex: %q", suffix)
		}
	}
}

func TestFlattenNamespaceToolNamePreservesComponentValidation(t *testing.T) {
	namespace60 := strings.Repeat("a", 60)
	cases := []struct {
		name      string
		namespace string
		tool      string
	}{
		{"empty namespace", "", "lookup"},
		{"empty tool", "synthetic_ns", ""},
		{"namespace over component bound", strings.Repeat("a", 65), "lookup"},
		{"tool over component bound", "synthetic_ns", strings.Repeat("b", 65)},
		{"namespace punctuation", "synthetic.ns", "lookup"},
		{"tool punctuation after hashed prefix", namespace60, "bc.d"},
		{"namespace whitespace", "synthetic ns", "lookup"},
		{"tool slash", "synthetic_ns", "look/up"},
		{"namespace non-ascii", "synthetic_é", "lookup"},
		{"tool non-ascii", "synthetic_ns", "looké"},
		{"namespace nul", "synthetic\x00ns", "lookup"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := flattenNamespaceToolName(tc.namespace, tc.tool); err == nil {
				t.Fatalf("invalid components %q/%q produced alias %q", tc.namespace, tc.tool, got)
			} else {
				assertProtocolCode(t, err, CodeInvalidBody)
			}
		})
	}
}

func TestFlattenNamespaceToolNameOrdinaryPathAllocations(t *testing.T) {
	namespace := "synthetic_namespace"
	name := "lookup"
	var (
		got string
		err error
	)
	allocs := testing.AllocsPerRun(100, func() {
		got, err = flattenNamespaceToolName(namespace, name)
	})
	if err != nil || got != "synthetic_namespace__lookup" {
		t.Fatalf("ordinary alias = %q err=%v", got, err)
	}
	if allocs != 1 {
		t.Fatalf("ordinary namespace alias allocated %.1f times; want the pre-existing single join allocation", allocs)
	}
}

func TestResponsesDecoderAcceptsNativeToolNameShapes(t *testing.T) {
	namespace60 := strings.Repeat("a", 60)
	longAlias := strings.Repeat("a", 46) + "__6fa401d15eecb7e8"
	cases := []struct {
		name  string
		tools string
		want  []string
	}{
		{
			"ordinary duplicate",
			`{"type":"function","name":"synthetic_lookup","parameters":{"type":"object"}},` +
				`{"type":"function","name":"synthetic_lookup","parameters":{"type":"object"}}`,
			[]string{"synthetic_lookup", "synthetic_lookup"},
		},
		{
			"ordinary before namespace alias",
			`{"type":"function","name":"synthetic_ns__lookup","parameters":{"type":"object"}},` +
				`{"type":"namespace","name":"synthetic_ns","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`,
			[]string{"synthetic_ns__lookup", "synthetic_ns__lookup"},
		},
		{
			"namespace alias before ordinary",
			`{"type":"namespace","name":"synthetic_ns","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]},` +
				`{"type":"function","name":"synthetic_ns__lookup","parameters":{"type":"object"}}`,
			[]string{"synthetic_ns__lookup", "synthetic_ns__lookup"},
		},
		{
			"ordinary before generated alias",
			`{"type":"function","name":"` + longAlias + `","parameters":{"type":"object"}},` +
				`{"type":"namespace","name":"` + namespace60 + `","tools":[{"type":"function","name":"bcd","parameters":{"type":"object"}}]}`,
			[]string{longAlias, longAlias},
		},
		{
			"generated alias before ordinary",
			`{"type":"namespace","name":"` + namespace60 + `","tools":[{"type":"function","name":"bcd","parameters":{"type":"object"}}]},` +
				`{"type":"function","name":"` + longAlias + `","parameters":{"type":"object"}}`,
			[]string{longAlias, longAlias},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"m1","input":"Synthetic question.","tools":[` + tc.tools + `]}`)
			req, _, err := DecodeRequest(OpenAIResponses, body, RequestOptions{Strict: true})
			if err != nil {
				t.Fatalf("native Responses tool names refused: %v", err)
			}
			eqStrings(t, "decoded tools", toolNames(req), tc.want)
		})
	}
}

func TestResponsesGeneratedAliasCollisionWithOrdinaryToolIsExplicitError(t *testing.T) {
	namespace60 := strings.Repeat("a", 60)
	longAlias := strings.Repeat("a", 46) + "__6fa401d15eecb7e8"
	orders := []struct {
		name      string
		namespace bool
	}{
		{"ordinary first", false},
		{"namespace first", true},
	}
	for _, target := range []ID{OpenAIChat, AnthropicMessages, Gemini, Ollama} {
		for _, order := range orders {
			t.Run(string(target)+"/"+order.name, func(t *testing.T) {
				ordinary := `{"type":"function","name":"` + longAlias + `","parameters":{"type":"object"}}`
				namespace := `{"type":"namespace","name":"` + namespace60 + `","tools":[` +
					`{"type":"function","name":"bcd","parameters":{"type":"object"}}]}`
				tools := ordinary + "," + namespace
				if order.namespace {
					tools = namespace + "," + ordinary
				}
				body := []byte(`{"model":"m1","input":"Synthetic question.","tools":[` + tools + `]}`)
				_, err := ConvertRequest(OpenAIResponses, target, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
				var perr *Error
				if !errors.As(err, &perr) || perr.Code != CodeUnsupported || !perr.UnsupportedField ||
					perr.Field != "tools" || perr.Detail != "namespace functions collide with an existing tool name" {
					t.Fatalf("collision error = %v", err)
				}
			})
		}
	}
}

func TestResponsesGeneratedAliasCollisionWithAnotherGeneratedAliasIsExplicitError(t *testing.T) {
	namespace60 := strings.Repeat("a", 60)
	body := []byte(`{"model":"m1","input":"Synthetic question.","tools":[` +
		`{"type":"namespace","name":"` + namespace60 + `","tools":[` +
		`{"type":"function","name":"bcd","parameters":{"type":"object"}},` +
		`{"type":"function","name":"bcd","parameters":{"type":"object"}}]}]}`)
	if _, _, err := DecodeRequest(OpenAIResponses, body, RequestOptions{Strict: true}); err != nil {
		t.Fatalf("native Responses generated aliases refused: %v", err)
	}
	_, err := ConvertRequest(OpenAIResponses, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	var perr *Error
	if !errors.As(err, &perr) || perr.Code != CodeUnsupported || !perr.UnsupportedField ||
		perr.Field != "tools" || perr.Detail != "namespace functions collide with an existing tool name" {
		t.Fatalf("generated alias collision error = %v", err)
	}
}

func TestResponsesFlatConversionKeepsUnshortenedToolNameShapes(t *testing.T) {
	cases := []struct {
		name  string
		tools string
		want  []string
	}{
		{
			"ordinary duplicate",
			`{"type":"function","name":"synthetic_lookup","parameters":{"type":"object"}},` +
				`{"type":"function","name":"synthetic_lookup","parameters":{"type":"object"}}`,
			[]string{"synthetic_lookup", "synthetic_lookup"},
		},
		{
			"ordinary before short namespace alias",
			`{"type":"function","name":"synthetic_ns__lookup","parameters":{"type":"object"}},` +
				`{"type":"namespace","name":"synthetic_ns","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`,
			[]string{"synthetic_ns__lookup", "synthetic_ns__lookup"},
		},
		{
			"short namespace alias before ordinary",
			`{"type":"namespace","name":"synthetic_ns","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]},` +
				`{"type":"function","name":"synthetic_ns__lookup","parameters":{"type":"object"}}`,
			[]string{"synthetic_ns__lookup", "synthetic_ns__lookup"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"m1","input":"Synthetic question.","tools":[` + tc.tools + `]}`)
			chat, err := ConvertRequest(OpenAIResponses, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
			if err != nil {
				t.Fatalf("flat conversion refused unchanged tool names: %v", err)
			}
			chatReq, _, err := DecodeRequest(OpenAIChat, chat.Body, RequestOptions{Strict: true})
			if err != nil {
				t.Fatalf("decode Chat conversion: %v", err)
			}
			eqStrings(t, "Chat tools", toolNames(chatReq), tc.want)
		})
	}
}

func TestFlatTargetToolCollisionCheckAllocationOnlyForGeneratedAliases(t *testing.T) {
	ordinary := []Tool{
		{Name: "synthetic_ns__lookup"},
		{Name: "synthetic_ns__lookup"},
	}
	var err error
	allocs := testing.AllocsPerRun(100, func() {
		err = rejectFlatTargetToolCollision(OpenAIResponses, OpenAIChat, ordinary)
	})
	if err != nil {
		t.Fatalf("ordinary names refused: %v", err)
	}
	if allocs != 0 {
		t.Fatalf("ordinary names allocated %.1f times; want zero", allocs)
	}

	unrelated := []Tool{
		{Name: "duplicate"},
		{Name: "duplicate"},
		{Name: "long-alias", generatedAlias: true},
	}
	if err := rejectFlatTargetToolCollision(OpenAIResponses, OpenAIChat, unrelated); err != nil {
		t.Fatalf("unrelated ordinary duplicate refused: %v", err)
	}

	colliding := []Tool{
		{Name: "long-alias"},
		{Name: "long-alias", generatedAlias: true},
	}
	if err := rejectFlatTargetToolCollision(OpenAIResponses, OpenAIChat, colliding); err == nil {
		t.Fatal("generated alias collision was not refused")
	}
}

func TestResponsesLongNamespaceToolsConvertToDistinctAliases(t *testing.T) {
	namespace := strings.Repeat("a", 60)
	prefix := strings.Repeat("a", 46)
	body := []byte(`{"model":"m1","input":[` +
		`{"type":"message","role":"user","content":"Synthetic question."},` +
		`{"type":"function_call","call_id":"call_long","namespace":"` + namespace + `","name":"bcdef","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_long","output":"Synthetic result."}],` +
		`"tools":[{"type":"namespace","name":"` + namespace + `","tools":[` +
		`{"type":"function","name":"bcdef","parameters":{"type":"object"}},` +
		`{"type":"function","name":"bcdeg","parameters":{"type":"object"}},` +
		`{"type":"function","name":"bc","parameters":{"type":"object"}}]}],` +
		`"tool_choice":{"type":"function","namespace":"` + namespace + `","name":"bcdef"}}`)
	want := []string{
		prefix + "__86f606e732a4c3d5",
		prefix + "__e0016b08efc368a0",
		namespace + "__bc",
	}
	req, _, err := DecodeRequest(OpenAIResponses, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("decode long namespace tools: %v", err)
	}
	eqStrings(t, "decoded tools", toolNames(req), want)
	if req.ToolChoice == nil || req.ToolChoice.Name != want[0] {
		t.Fatalf("decoded tool_choice = %+v", req.ToolChoice)
	}
	if req.Messages[1].Parts[0].Name != want[0] {
		t.Fatalf("decoded call name = %q, want %q", req.Messages[1].Parts[0].Name, want[0])
	}

	chat, err := ConvertRequest(OpenAIResponses, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("convert long namespace tools to Chat: %v", err)
	}
	chatReq, _, err := DecodeRequest(OpenAIChat, chat.Body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("decode Chat conversion: %v", err)
	}
	eqStrings(t, "Chat tools", toolNames(chatReq), want)
	if chatReq.ToolChoice == nil || chatReq.ToolChoice.Name != want[0] {
		t.Fatalf("Chat tool_choice = %+v", chatReq.ToolChoice)
	}
	if chatReq.Messages[1].Parts[0].Name != want[0] {
		t.Fatalf("Chat call name = %q, want %q", chatReq.Messages[1].Parts[0].Name, want[0])
	}
}
