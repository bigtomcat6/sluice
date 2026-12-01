package protocol

import (
	"strings"
	"testing"
)

// conversationIDs is the closed five-protocol set.
var conversationIDs = []ID{OpenAIChat, OpenAIResponses, AnthropicMessages, Gemini, Ollama}

func conversationPairs() [][2]ID {
	var out [][2]ID
	for _, from := range conversationIDs {
		for _, to := range conversationIDs {
			if from != to {
				out = append(out, [2]ID{from, to})
			}
		}
	}
	return out
}

func mustConvertRequest(t *testing.T, from, to ID, body string, opts RequestOptions) RequestResult {
	t.Helper()
	out, err := ConvertRequest(from, to, []byte(body), opts)
	if err != nil {
		t.Fatalf("%s->%s: %v", from, to, err)
	}
	return out
}

func decodeIR(t *testing.T, id ID, body []byte, opts RequestOptions) *Request {
	t.Helper()
	if opts.Model == "" {
		opts.Model = "m1"
	}
	req, _, err := DecodeRequest(id, body, opts)
	if err != nil {
		t.Fatalf("decode %s: %v\n%s", id, err, body)
	}
	return req
}

func eqStrings(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %v want %v", what, got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s: got %v want %v", what, got, want)
		}
	}
}

func allText(req *Request) string {
	var parts []string
	for _, p := range req.System {
		if p.Kind == PartText {
			parts = append(parts, p.Text)
		}
	}
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			if p.Kind == PartText {
				parts = append(parts, p.Text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func callNames(req *Request) []string {
	var out []string
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			if p.Kind == PartToolCall {
				out = append(out, p.Name+"("+string(p.Args)+")")
			}
		}
	}
	return out
}

func resultTexts(req *Request) []string {
	var out []string
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			if p.Kind == PartToolResult {
				out = append(out, p.Name+":"+textOf(p.Content, ""))
			}
		}
	}
	return out
}

func toolNames(req *Request) []string {
	var out []string
	for _, tool := range req.Tools {
		out = append(out, tool.Name)
	}
	return out
}

const chatBasic = `{"model":"m1","max_tokens":512,"messages":[
 {"role":"system","content":"Be brief."},
 {"role":"user","content":"List files."},
 {"role":"assistant","tool_calls":[
  {"id":"call_1","type":"function","function":{"name":"ls","arguments":"{\"path\":\"/\"}"}},
  {"id":"call_2","type":"function","function":{"name":"pwd","arguments":"{}"}}]},
 {"role":"tool","tool_call_id":"call_1","content":"a.txt"},
 {"role":"tool","tool_call_id":"call_2","content":"/"},
 {"role":"user","content":"Thanks."}],
 "tools":[{"type":"function","function":{"name":"ls","description":"List","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}},
          {"type":"function","function":{"name":"pwd","description":"Where","parameters":{"type":"object","properties":{}}}}],
 "tool_choice":"auto"}`

const responsesBasic = `{"model":"m1","max_output_tokens":512,"instructions":"Be brief.","input":[
 {"type":"message","role":"user","content":[{"type":"input_text","text":"List files."}]},
 {"type":"function_call","call_id":"call_1","name":"ls","arguments":"{\"path\":\"/\"}"},
 {"type":"function_call","call_id":"call_2","name":"pwd","arguments":"{}"},
 {"type":"function_call_output","call_id":"call_1","output":"a.txt"},
 {"type":"function_call_output","call_id":"call_2","output":"/"},
 {"type":"message","role":"user","content":[{"type":"input_text","text":"Thanks."}]}],
 "tools":[{"type":"function","name":"ls","description":"List","parameters":{"type":"object","properties":{"path":{"type":"string"}}}},
          {"type":"function","name":"pwd","description":"Where","parameters":{"type":"object","properties":{}}}],
 "tool_choice":"auto"}`

const anthropicBasic = `{"model":"m1","max_tokens":512,"system":"Be brief.","messages":[
 {"role":"user","content":"List files."},
 {"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"ls","input":{"path":"/"}},{"type":"tool_use","id":"call_2","name":"pwd","input":{}}]},
 {"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"a.txt"},{"type":"tool_result","tool_use_id":"call_2","content":"/"}]},
 {"role":"user","content":"Thanks."}],
 "tools":[{"name":"ls","description":"List","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}},
          {"name":"pwd","description":"Where","input_schema":{"type":"object","properties":{}}}],
 "tool_choice":{"type":"auto"}}`

const geminiBasic = `{"contents":[
 {"role":"user","parts":[{"text":"List files."}]},
 {"role":"model","parts":[{"functionCall":{"name":"ls","args":{"path":"/"}}},{"functionCall":{"name":"pwd","args":{}}}]},
 {"role":"user","parts":[{"functionResponse":{"name":"ls","response":{"output":"a.txt"}}},{"functionResponse":{"name":"pwd","response":{"output":"/"}}}]},
 {"role":"user","parts":[{"text":"Thanks."}]}],
 "systemInstruction":{"parts":[{"text":"Be brief."}]},
 "tools":[{"functionDeclarations":[{"name":"ls","description":"List","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"}}}},
                                   {"name":"pwd","description":"Where","parameters":{"type":"OBJECT","properties":{}}}]}],
 "toolConfig":{"functionCallingConfig":{"mode":"AUTO"}},
 "generationConfig":{"maxOutputTokens":512}}`

const ollamaBasic = `{"model":"m1","messages":[
 {"role":"system","content":"Be brief."},
 {"role":"user","content":"List files."},
 {"role":"assistant","content":"","tool_calls":[
  {"function":{"name":"ls","arguments":{"path":"/"}}},
  {"function":{"name":"pwd","arguments":{}}}]},
 {"role":"tool","tool_name":"ls","content":"a.txt"},
 {"role":"tool","tool_name":"pwd","content":"/"},
 {"role":"user","content":"Thanks."}],
 "tools":[{"type":"function","function":{"name":"ls","description":"List","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}},
          {"type":"function","function":{"name":"pwd","description":"Where","parameters":{"type":"object","properties":{}}}}],
 "options":{"num_predict":512}}`

var basicFixture = map[ID]string{
	OpenAIChat:        chatBasic,
	OpenAIResponses:   responsesBasic,
	AnthropicMessages: anthropicBasic,
	Gemini:            geminiBasic,
	Ollama:            ollamaBasic,
}

func TestRequestMatrixBasic(t *testing.T) {
	for _, pair := range conversationPairs() {
		from, to := pair[0], pair[1]
		t.Run(string(from)+"->"+string(to), func(t *testing.T) {
			out := mustConvertRequest(t, from, to, basicFixture[from], RequestOptions{Model: "m1"})
			if len(out.Lossy) != 0 {
				t.Fatalf("basic request must convert losslessly: %v", out.Lossy)
			}
			req := decodeIR(t, to, out.Body, RequestOptions{Model: "m1"})
			if req.Model != "m1" {
				t.Fatalf("model: %q", req.Model)
			}
			if got := allText(req); got != "Be brief.\nList files.\nThanks." {
				t.Fatalf("text: %q", got)
			}
			eqStrings(t, "calls", callNames(req), []string{`ls({"path":"/"})`, `pwd({})`})
			eqStrings(t, "results", resultTexts(req), []string{"ls:a.txt", "pwd:/"})
			eqStrings(t, "tools", toolNames(req), []string{"ls", "pwd"})
			if from != Ollama && to != Ollama {
				if req.ToolChoice == nil || req.ToolChoice.Mode != ToolChoiceAuto {
					t.Fatalf("tool_choice: %+v", req.ToolChoice)
				}
			} else if req.ToolChoice != nil {
				t.Fatalf("Ollama has no tool_choice field: %+v", req.ToolChoice)
			}
			if req.MaxTokens == nil || *req.MaxTokens != 512 {
				t.Fatalf("max tokens: %v", req.MaxTokens)
			}
		})
	}
}

func TestWireShapes(t *testing.T) {
	in := `{"model":"m1","messages":[{"role":"system","content":"S"},{"role":"user","content":"U"}]}`
	cases := map[ID]string{
		AnthropicMessages: `{"model":"m1","max_tokens":64,"system":"S","messages":[{"role":"user","content":[{"type":"text","text":"U"}]}],"stream":false}`,
		OpenAIResponses:   `{"model":"m1","instructions":"S","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"U"}]}],"stream":false,"store":false}`,
		Gemini:            `{"contents":[{"role":"user","parts":[{"text":"U"}]}],"systemInstruction":{"parts":[{"text":"S"}]}}`,
		Ollama:            `{"model":"m1","messages":[{"role":"system","content":"S"},{"role":"user","content":"U"}],"stream":false}`,
	}
	for to, want := range cases {
		out := mustConvertRequest(t, OpenAIChat, to, in, RequestOptions{DefaultMaxTokens: 64})
		if got := string(out.Body); got != want {
			t.Fatalf("%s wire shape:\n got %s\nwant %s", to, got, want)
		}
	}
}

func TestMissingModelAndOutputLimit(t *testing.T) {
	_, err := ConvertRequest(Gemini, OpenAIChat, []byte(`{"contents":[{"role":"user","parts":[{"text":"Q"}]}]}`), RequestOptions{})
	assertProtocolCode(t, err, CodeMissingModel)

	chat := `{"model":"m1","messages":[{"role":"user","content":"Q"}]}`
	_, err = ConvertRequest(OpenAIChat, AnthropicMessages, []byte(chat), RequestOptions{})
	assertProtocolCode(t, err, CodeMissingMaxTokens)

	out := mustConvertRequest(t, OpenAIChat, AnthropicMessages, chat, RequestOptions{DefaultMaxTokens: 1024})
	if !strings.Contains(string(out.Body), `"max_tokens":1024`) {
		t.Fatalf("default output limit: %s", out.Body)
	}
	explicit := mustConvertRequest(t, OpenAIChat, AnthropicMessages,
		`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":"Q"}]}`,
		RequestOptions{DefaultMaxTokens: 1024})
	if !strings.Contains(string(explicit.Body), `"max_tokens":64`) {
		t.Fatalf("explicit output limit overridden: %s", explicit.Body)
	}
}

func TestToolChoiceAndLossMatrix(t *testing.T) {
	forced := `{"model":"m1","tool_choice":{"type":"function","function":{"name":"ls"}},
	 "tools":[{"type":"function","function":{"name":"ls","parameters":{"type":"object","properties":{}}}}],
	 "messages":[{"role":"user","content":"Q"}]}`
	out := mustConvertRequest(t, OpenAIChat, AnthropicMessages, forced, RequestOptions{DefaultMaxTokens: 64})
	if !strings.Contains(string(out.Body), `"tool_choice":{"type":"tool","name":"ls"}`) {
		t.Fatalf("anthropic forced choice: %s", out.Body)
	}
	out = mustConvertRequest(t, OpenAIChat, Gemini, forced, RequestOptions{})
	if !strings.Contains(string(out.Body), `"allowedFunctionNames":["ls"]`) {
		t.Fatalf("gemini forced choice: %s", out.Body)
	}
	if _, err := ConvertRequest(OpenAIChat, Ollama, []byte(forced), RequestOptions{Strict: true}); err == nil {
		t.Fatal("Ollama accepted a forced tool choice")
	}

	stop := `{"model":"m1","stop":["S"],"messages":[{"role":"user","content":"Q"}]}`
	if _, err := ConvertRequest(OpenAIChat, OpenAIResponses, []byte(stop), RequestOptions{Strict: true}); err == nil {
		t.Fatal("Responses accepted an unrepresentable stop sequence")
	}
	format := `{"model":"m1","response_format":{"type":"json_object"},"messages":[{"role":"user","content":"Q"}]}`
	if _, err := ConvertRequest(OpenAIChat, AnthropicMessages, []byte(format), RequestOptions{Strict: true, DefaultMaxTokens: 64}); err == nil {
		t.Fatal("Messages accepted an unrepresentable response format")
	}
}

func TestChatRawArgumentsNotRepaired(t *testing.T) {
	for _, args := range []string{"", "{", "not-json"} {
		body := `{"model":"m1","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":` +
			string(mustMarshalString(args)) + `}}]}]}`
		req, _, err := DecodeRequest(OpenAIChat, []byte(body), RequestOptions{})
		if err != nil {
			t.Fatalf("chat arguments rejected: %v", err)
		}
		if req.Messages[0].Parts[0].ArgsText != args {
			t.Fatalf("arguments changed: %q", req.Messages[0].Parts[0].ArgsText)
		}
		// A target that requires an object must reject, not invent {}.
		if args != "" {
			if _, err := ConvertRequest(OpenAIChat, AnthropicMessages, []byte(body), RequestOptions{DefaultMaxTokens: 64}); err == nil {
				t.Fatalf("target repaired arguments %q", args)
			}
		}
	}
}

func mustMarshalString(s string) []byte {
	out, err := marshal(s)
	if err != nil {
		panic(err)
	}
	return out
}
