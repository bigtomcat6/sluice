package protocol

import (
	"errors"
	"strings"
	"testing"
)

func TestShortenOrdinaryToolNameKnownAnswers(t *testing.T) {
	prefix := strings.Repeat("a", 46)
	cases := []struct {
		name string
		want string
	}{
		{strings.Repeat("a", 64) + "z", prefix + "__71f3440944b8e33f"},
		{strings.Repeat("a", 72) + "z", prefix + "__a49d4dcc45867386"},
		{strings.Repeat("a", 127) + "z", prefix + "__a2d1f3fe71084117"},
	}
	for _, tc := range cases {
		got, shortened := shortenOrdinaryToolName(tc.name)
		if !shortened || got != tc.want {
			t.Fatalf("shorten length %d = %q/%v, want %q", len(tc.name), got, shortened, tc.want)
		}
		if len(got) != 64 {
			t.Fatalf("alias length = %d, want 64", len(got))
		}
	}

	preserved := []string{
		strings.Repeat("a", 64),
		strings.Repeat("a", 128) + "z",
		strings.Repeat("é", 40),
		strings.Repeat("a", 46) + strings.Repeat("é", 20),
		strings.Repeat("a", 64) + ".",
	}
	for _, name := range preserved {
		if got, shortened := shortenOrdinaryToolName(name); shortened || got != name {
			t.Fatalf("name outside feature length %d changed to %q/%v", len(name), got, shortened)
		}
	}
}

func messagesLongToolBody(long, other string) []byte {
	return []byte(`{"model":"m1","max_tokens":64,` +
		`"messages":[` +
		`{"role":"user","content":"Synthetic question."},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"call_wire_1","name":"` + long + `","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_wire_1","content":"Synthetic result."}]}],` +
		`"tools":[{"name":"` + long + `","input_schema":{"type":"object"}},` +
		`{"name":"` + other + `","input_schema":{"type":"object"}}],` +
		`"tool_choice":{"type":"tool","name":"` + long + `"}}`)
}

func convertedCallNames(req *Request) []string {
	var out []string
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			if p.Kind == PartToolCall {
				out = append(out, p.Name)
			}
		}
	}
	return out
}

func TestMessagesLongOrdinaryToolNamesConvertToFlatTargets(t *testing.T) {
	long65 := strings.Repeat("a", 64) + "z"
	long128 := strings.Repeat("a", 127) + "z"
	alias65 := strings.Repeat("a", 46) + "__71f3440944b8e33f"
	alias128 := strings.Repeat("a", 46) + "__a2d1f3fe71084117"
	body := messagesLongToolBody(long65, long128)

	for _, target := range []ID{OpenAIChat, OpenAIResponses} {
		t.Run(string(target), func(t *testing.T) {
			res, err := ConvertRequest(AnthropicMessages, target, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
			if err != nil {
				t.Fatalf("convert Messages to %s: %v", target, err)
			}
			converted, _, err := DecodeRequest(target, res.Body, RequestOptions{Strict: true})
			if err != nil {
				t.Fatalf("decode %s conversion: %v", target, err)
			}
			eqStrings(t, "tools", toolNames(converted), []string{alias65, alias128})
			if converted.ToolChoice == nil || converted.ToolChoice.Name != alias65 {
				t.Fatalf("tool_choice = %+v, want %q", converted.ToolChoice, alias65)
			}
			eqStrings(t, "history calls", convertedCallNames(converted), []string{alias65})
			if res.ToolNames == nil || res.ToolNames.Len() != 2 {
				t.Fatalf("ToolNames = %#v, want two ordinary entries", res.ToolNames)
			}
			for _, entry := range res.ToolNames.Entries() {
				if entry.Namespace != "" || entry.Custom || entry.Name == "" || len(entry.Alias) != 64 {
					t.Fatalf("ordinary entry = %+v", entry)
				}
			}
			if namespace, name, ok := res.ToolNames.Restore(alias65); !ok || namespace != "" || name != long65 {
				t.Fatalf("Restore(%q) = %q/%q/%v, want empty namespace and %q", alias65, namespace, name, ok, long65)
			}
			if strings.Contains(string(res.Body), long65) || strings.Contains(string(res.Body), long128) {
				t.Fatalf("converted body kept an original long name: %s", res.Body)
			}
		})
	}
}

func TestMessagesLongOrdinaryToolNameCollisionExplicit(t *testing.T) {
	long65 := strings.Repeat("a", 64) + "z"
	alias65 := strings.Repeat("a", 46) + "__71f3440944b8e33f"
	ordinaryMessages := `{"role":"user","content":"Synthetic question."}`
	cases := []struct {
		name     string
		tools    string
		messages string
	}{
		{"shortened before declared alias", `{"name":"` + long65 + `","input_schema":{"type":"object"}},` +
			`{"name":"` + alias65 + `","input_schema":{"type":"object"}}`, ordinaryMessages},
		{"declared alias before shortened", `{"name":"` + alias65 + `","input_schema":{"type":"object"}},` +
			`{"name":"` + long65 + `","input_schema":{"type":"object"}}`, ordinaryMessages},
		{"history literal matches shortened alias", `{"name":"` + long65 + `","input_schema":{"type":"object"}}`,
			ordinaryMessages + `,{"role":"assistant","content":[{"type":"tool_use","id":"call_hist","name":"` + alias65 + `","input":{}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_hist","content":"Synthetic result."}]}`},
	}
	for _, target := range []ID{OpenAIChat, OpenAIResponses} {
		for _, tc := range cases {
			t.Run(string(target)+"/"+tc.name, func(t *testing.T) {
				body := []byte(`{"model":"m1","max_tokens":64,` +
					`"messages":[` + tc.messages + `],` +
					`"tools":[` + tc.tools + `]}`)
				_, err := ConvertRequest(AnthropicMessages, target, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
				var perr *Error
				if !errors.As(err, &perr) || perr.Code != CodeUnsupported || !perr.UnsupportedField ||
					perr.Field != "tools" || perr.Detail != "long tool names collide with an existing tool name" {
					t.Fatalf("collision error = %v", err)
				}
			})
		}
	}
}

func TestMessagesDuplicateLongToolNameKeepsOneAlias(t *testing.T) {
	long65 := strings.Repeat("a", 64) + "z"
	alias65 := strings.Repeat("a", 46) + "__71f3440944b8e33f"
	body := []byte(`{"model":"m1","max_tokens":64,` +
		`"messages":[{"role":"user","content":"Synthetic question."}],` +
		`"tools":[{"name":"` + long65 + `","input_schema":{"type":"object"}},` +
		`{"name":"` + long65 + `","input_schema":{"type":"object"}}]}`)
	res, err := ConvertRequest(AnthropicMessages, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("duplicate long tool name refused: %v", err)
	}
	if res.ToolNames == nil || res.ToolNames.Len() != 1 {
		t.Fatalf("duplicate long tool names map = %#v", res.ToolNames)
	}
	converted, _, err := DecodeRequest(OpenAIChat, res.Body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("decode duplicate long tool names: %v", err)
	}
	eqStrings(t, "tools", toolNames(converted), []string{alias65, alias65})
}

func TestMessagesLongOrdinaryToolNamesLeaveSameWireAndGeminiUnchanged(t *testing.T) {
	long65 := strings.Repeat("a", 64) + "z"
	alias65 := strings.Repeat("a", 46) + "__71f3440944b8e33f"
	body := messagesLongToolBody(long65, "synthetic_other")

	for _, target := range []ID{AnthropicMessages, Gemini} {
		t.Run(string(target), func(t *testing.T) {
			opts := RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64}
			if target == Gemini {
				opts = RequestOptions{Model: "g", Strict: true}
			}
			res, err := ConvertRequest(AnthropicMessages, target, body, opts)
			if err != nil {
				t.Fatalf("convert Messages to %s: %v", target, err)
			}
			if res.ToolNames != nil {
				t.Fatalf("unchanged target carried aliases: %#v", res.ToolNames.Entries())
			}
			if !strings.Contains(string(res.Body), long65) || strings.Contains(string(res.Body), alias65) {
				t.Fatalf("%s output changed the long name: %s", target, res.Body)
			}
		})
	}
}

func TestMessagesLongOrdinaryToolNamesPreserveOtherNames(t *testing.T) {
	name64 := strings.Repeat("a", 64)
	name129 := strings.Repeat("a", 128) + "z"
	nameUnicode := strings.Repeat("é", 40)
	body := []byte(`{"model":"m1","max_tokens":64,` +
		`"messages":[{"role":"user","content":"Synthetic question."}],` +
		`"tools":[{"name":"` + name64 + `","input_schema":{"type":"object"}},` +
		`{"name":"` + name129 + `","input_schema":{"type":"object"}},` +
		`{"name":"` + nameUnicode + `","input_schema":{"type":"object"}}]}`)
	res, err := ConvertRequest(AnthropicMessages, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("convert preserved names: %v", err)
	}
	if res.ToolNames != nil {
		t.Fatalf("preserved names carried aliases: %#v", res.ToolNames.Entries())
	}
	converted, _, err := DecodeRequest(OpenAIChat, res.Body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("decode preserved names: %v", err)
	}
	eqStrings(t, "preserved tools", toolNames(converted), []string{name64, name129, nameUnicode})
}

func TestShortenMessagesOrdinaryToolNamesOrdinaryPathAllocations(t *testing.T) {
	req := &Request{
		Tools:      []Tool{{Name: "synthetic_tool"}},
		ToolChoice: &ToolChoice{Mode: ToolChoiceTool, Name: "synthetic_tool"},
		Messages: []Message{{Role: RoleAssistant, Parts: []Part{
			{Kind: PartToolCall, ID: "call_1", Name: "synthetic_tool"},
			{Kind: PartToolResult, CallID: "call_1", Name: "synthetic_tool"},
		}}},
	}
	var (
		names *ToolNameMap
		err   error
	)
	allocs := testing.AllocsPerRun(100, func() {
		names, err = shortenMessagesOrdinaryToolNames(req)
	})
	if err != nil || names != nil {
		t.Fatalf("ordinary tool names = %#v err=%v", names, err)
	}
	if allocs != 0 {
		t.Fatalf("ordinary tool names allocated %.1f times; want zero", allocs)
	}
	if req.Tools[0].Name != "synthetic_tool" || req.ToolChoice.Name != "synthetic_tool" ||
		req.Messages[0].Parts[0].Name != "synthetic_tool" || req.Messages[0].Parts[1].Name != "synthetic_tool" {
		t.Fatalf("ordinary tool names changed: %+v %+v %+v", req.Tools, req.ToolChoice, req.Messages)
	}
}

func TestMessagesLongOrdinaryToolNamesRestoreNonstreamResponse(t *testing.T) {
	long65 := strings.Repeat("a", 64) + "z"
	alias65 := strings.Repeat("a", 46) + "__71f3440944b8e33f"
	body := messagesLongToolBody(long65, "synthetic_other")
	chatResponse := `{"id":"chatcmpl_long","object":"chat.completion","created":1,"model":"wire",` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[` +
		`{"id":"call_long","type":"function","function":{"name":"` + alias65 + `","arguments":"{}"}}]},` +
		`"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4}}`
	responsesResponse := `{"id":"resp_long","object":"response","created_at":1,"status":"completed","model":"wire",` +
		`"output":[{"type":"function_call","id":"fc_long","call_id":"call_long","name":"` + alias65 + `",` +
		`"arguments":"{}","status":"completed"}],"usage":{"input_tokens":3,"output_tokens":4}}`
	responses := map[ID]string{OpenAIChat: chatResponse, OpenAIResponses: responsesResponse}

	for _, target := range []ID{OpenAIChat, OpenAIResponses} {
		t.Run(string(target), func(t *testing.T) {
			reqResult, err := ConvertRequest(AnthropicMessages, target, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
			if err != nil {
				t.Fatalf("convert request: %v", err)
			}
			if reqResult.ToolNames == nil {
				t.Fatal("request conversion returned no ordinary alias map")
			}
			restored, err := ConvertResponse(target, AnthropicMessages, []byte(responses[target]),
				ResponseOptions{Strict: true, ToolNames: reqResult.ToolNames})
			if err != nil {
				t.Fatalf("convert response with aliases: %v", err)
			}
			resp, _, err := DecodeResponse(AnthropicMessages, restored.Body, ResponseOptions{Strict: true})
			if err != nil {
				t.Fatalf("decode restored Messages response: %v", err)
			}
			eqStrings(t, "restored calls", responseCalls(resp), []string{long65 + "({})"})

			plain, err := ConvertResponse(target, AnthropicMessages, []byte(responses[target]), ResponseOptions{Strict: true})
			if err != nil {
				t.Fatalf("convert response without aliases: %v", err)
			}
			plainResp, _, err := DecodeResponse(AnthropicMessages, plain.Body, ResponseOptions{Strict: true})
			if err != nil {
				t.Fatalf("decode plain Messages response: %v", err)
			}
			eqStrings(t, "plain calls", responseCalls(plainResp), []string{alias65 + "({})"})
		})
	}

	t.Run("responses target restores ordinary alias", func(t *testing.T) {
		reqResult, err := ConvertRequest(AnthropicMessages, OpenAIResponses, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
		if err != nil {
			t.Fatalf("convert request: %v", err)
		}
		restored, err := ConvertResponse(OpenAIChat, OpenAIResponses, []byte(chatResponse),
			ResponseOptions{Strict: true, ToolNames: reqResult.ToolNames})
		if err != nil {
			t.Fatalf("convert response to Responses: %v", err)
		}
		resp, _, err := DecodeResponse(OpenAIResponses, restored.Body, ResponseOptions{Strict: true})
		if err != nil {
			t.Fatalf("decode restored Responses response: %v", err)
		}
		eqStrings(t, "restored Responses calls", responseCalls(resp), []string{long65 + "({})"})
	})

	t.Run("encode response keeps the input response unchanged", func(t *testing.T) {
		reqResult, err := ConvertRequest(AnthropicMessages, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
		if err != nil {
			t.Fatalf("convert request: %v", err)
		}
		decoded, _, err := DecodeResponse(OpenAIChat, []byte(chatResponse), ResponseOptions{Strict: true})
		if err != nil {
			t.Fatalf("decode Chat response: %v", err)
		}
		encoded, _, err := EncodeResponse(AnthropicMessages, decoded, ResponseOptions{Strict: true, ToolNames: reqResult.ToolNames})
		if err != nil {
			t.Fatalf("encode Messages response: %v", err)
		}
		resp, _, err := DecodeResponse(AnthropicMessages, encoded, ResponseOptions{Strict: true})
		if err != nil {
			t.Fatalf("decode encoded Messages response: %v", err)
		}
		eqStrings(t, "encoded calls", responseCalls(resp), []string{long65 + "({})"})
		if decoded.Parts[0].Name != alias65 {
			t.Fatalf("EncodeResponse mutated input call name to %q", decoded.Parts[0].Name)
		}
	})
}

func TestResponsesNativeNamespaceSkipsOrdinaryAliasRestore(t *testing.T) {
	long65 := strings.Repeat("a", 64) + "z"
	alias65 := strings.Repeat("a", 46) + "__71f3440944b8e33f"
	requestBody := messagesLongToolBody(long65, "synthetic_other")
	reqResult, err := ConvertRequest(AnthropicMessages, OpenAIResponses, requestBody,
		RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
	if err != nil {
		t.Fatalf("convert request: %v", err)
	}
	native := `{"id":"resp_ns","object":"response","created_at":1,"status":"completed","model":"wire",` +
		`"output":[` +
		`{"type":"function_call","id":"fc_ns","call_id":"call_ns","namespace":"synthetic_ns","name":"` + alias65 + `","arguments":"{}","status":"completed"},` +
		`{"type":"function_call","id":"fc_plain","call_id":"call_plain","name":"` + alias65 + `","arguments":"{}","status":"completed"}],` +
		`"usage":{"input_tokens":3,"output_tokens":4}}`
	source, _, err := DecodeResponse(OpenAIResponses, []byte(native), ResponseOptions{Strict: true})
	if err != nil {
		t.Fatalf("decode native Responses response: %v", err)
	}
	if len(source.Parts) != 2 ||
		source.Parts[0].Name != alias65 || source.Parts[0].Namespace != "synthetic_ns" ||
		source.Parts[1].Name != alias65 || source.Parts[1].Namespace != "" {
		t.Fatalf("decoded native calls = %+v", source.Parts)
	}

	for _, target := range []ID{AnthropicMessages, OpenAIResponses} {
		for _, mode := range []string{"convert", "encode"} {
			t.Run(string(target)+"/"+mode, func(t *testing.T) {
				var out []byte
				switch mode {
				case "convert":
					res, err := ConvertResponse(OpenAIResponses, target, []byte(native),
						ResponseOptions{Strict: true, ToolNames: reqResult.ToolNames})
					if err != nil {
						t.Fatalf("convert response: %v", err)
					}
					out = res.Body
				case "encode":
					encoded, _, err := EncodeResponse(target, source,
						ResponseOptions{Strict: true, ToolNames: reqResult.ToolNames})
					if err != nil {
						t.Fatalf("encode response: %v", err)
					}
					out = encoded
				}
				resp, _, err := DecodeResponse(target, out, ResponseOptions{Strict: true})
				if err != nil {
					t.Fatalf("decode %s response: %v", target, err)
				}
				eqStrings(t, "call names", responseCalls(resp), []string{alias65 + "({})", long65 + "({})"})
				if target == OpenAIResponses {
					if len(resp.Parts) != 2 || resp.Parts[0].Namespace != "synthetic_ns" || resp.Parts[1].Namespace != "" {
						t.Fatalf("native namespace changed: %+v", resp.Parts)
					}
				}
			})
		}
	}
}
