package protocol

import (
	"bytes"
	"strings"
	"testing"
)

const chatResponse = `{"id":"src1","object":"chat.completion","created":1,"model":"m1","choices":[{"index":0,
 "message":{"role":"assistant","content":"Hi","tool_calls":[
   {"id":"call_a","type":"function","function":{"name":"get","arguments":"{\"x\":1}"}}]},
 "finish_reason":"tool_calls"}],
 "usage":{"prompt_tokens":3,"completion_tokens":4}}`

const responsesResponse = `{"id":"src1","object":"response","created_at":1,"status":"completed","model":"m1","output":[
 {"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hi","annotations":[]}]},
 {"type":"function_call","id":"fc_1","call_id":"call_a","name":"get","arguments":"{\"x\":1}","status":"completed"}],
 "usage":{"input_tokens":3,"output_tokens":4}}`

const anthropicResponse = `{"id":"src1","type":"message","role":"assistant","model":"m1","content":[
 {"type":"text","text":"Hi"},
 {"type":"tool_use","id":"call_a","name":"get","input":{"x":1}}],
 "stop_reason":"tool_use","stop_sequence":null,
 "usage":{"input_tokens":1,"cache_creation_input_tokens":1,"cache_read_input_tokens":1,"output_tokens":4}}`

const geminiResponse = `{"candidates":[{"content":{"role":"model","parts":[
 {"text":"Hi"},{"functionCall":{"id":"call_a","name":"get","args":{"x":1}}}]},"finishReason":"STOP","index":0}],
 "usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":4,"thoughtsTokenCount":0},"modelVersion":"m1","responseId":"src1"}`

const ollamaResponse = `{"model":"m1","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant",
 "content":"Hi","tool_calls":[{"id":"call_a","function":{"name":"get","arguments":{"x":1}}}]},"done":true,
 "done_reason":"stop","prompt_eval_count":3,"eval_count":4}`

var responseFixture = map[ID]string{
	OpenAIChat:        chatResponse,
	OpenAIResponses:   responsesResponse,
	AnthropicMessages: anthropicResponse,
	Gemini:            geminiResponse,
	Ollama:            ollamaResponse,
}

func decodeIRResponse(t *testing.T, id ID, body []byte) *Response {
	t.Helper()
	resp, _, err := DecodeResponse(id, body, ResponseOptions{})
	if err != nil {
		t.Fatalf("decode %s response: %v\n%s", id, err, body)
	}
	return resp
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

func responseTexts(resp *Response) []string {
	var out []string
	for _, p := range resp.Parts {
		if p.Kind == PartText {
			out = append(out, p.Text)
		}
	}
	return out
}

func responseCalls(resp *Response) []string {
	var out []string
	for _, p := range resp.Parts {
		if p.Kind == PartToolCall {
			out = append(out, p.Name+"("+string(p.Args)+")")
		}
	}
	return out
}

func TestResponseMatrix(t *testing.T) {
	for _, pair := range conversationPairs() {
		from, to := pair[0], pair[1]
		t.Run(string(from)+"->"+string(to), func(t *testing.T) {
			out, err := ConvertResponse(from, to, []byte(responseFixture[from]), ResponseOptions{})
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			if out.Finish != FinishToolCalls {
				t.Fatalf("finish: %q", out.Finish)
			}
			if out.Usage.InputTokens == nil || *out.Usage.InputTokens != 3 ||
				out.Usage.OutputTokens == nil || *out.Usage.OutputTokens != 4 {
				t.Fatalf("source usage: %+v", out.Usage)
			}
			resp := decodeIRResponse(t, to, out.Body)
			if resp.Finish != FinishToolCalls {
				t.Fatalf("%s finish: %q", to, resp.Finish)
			}
			eqStrings(t, "text", responseTexts(resp), []string{"Hi"})
			eqStrings(t, "calls", responseCalls(resp), []string{`get({"x":1})`})
			switch to {
			case AnthropicMessages:
				if !bytes.Contains(out.Body, []byte(`"input_tokens":3`)) {
					t.Fatalf("anthropic usage: %s", out.Body)
				}
			case Gemini:
				if !bytes.Contains(out.Body, []byte(`"candidatesTokenCount":4`)) {
					t.Fatalf("gemini usage: %s", out.Body)
				}
			default:
				if resp.Usage.InputTokens == nil || *resp.Usage.InputTokens != 3 ||
					resp.Usage.OutputTokens == nil || *resp.Usage.OutputTokens != 4 {
					t.Fatalf("%s usage: %+v", to, resp.Usage)
				}
			}
		})
	}
}

func TestResponseFailuresAreErrors(t *testing.T) {
	cases := []struct {
		name string
		from ID
		body string
		code string
	}{
		{"chat_unknown_finish", OpenAIChat, `{"model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"Hi"},"finish_reason":"sparkle"}]}`, CodeUnmappedFinish},
		{"chat_missing_finish", OpenAIChat, `{"model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"Hi"}}]}`, CodeUpstreamFailed},
		{"chat_error", OpenAIChat, `{"error":{"message":"boom","type":"api_error"}}`, CodeUpstreamFailed},
		{"responses_failed", OpenAIResponses, `{"id":"x","object":"response","status":"failed","error":{"code":"x","message":"boom"},"model":"m1","output":[]}`, CodeUpstreamFailed},
		{"responses_in_progress", OpenAIResponses, `{"id":"x","object":"response","status":"in_progress","model":"m1","output":[]}`, CodeUpstreamFailed},
		{"responses_incomplete_unknown", OpenAIResponses, `{"id":"x","object":"response","status":"incomplete","incomplete_details":{"reason":"wat"},"model":"m1","output":[]}`, CodeUnmappedFinish},
		{"anthropic_error", AnthropicMessages, `{"type":"error","error":{"type":"api_error","message":"boom"}}`, CodeUpstreamFailed},
		{"anthropic_missing", AnthropicMessages, `{"id":"x","type":"message","role":"assistant","model":"m1","content":[{"type":"text","text":"Hi"}],"stop_reason":"","usage":{}}`, CodeUpstreamFailed},
		{"anthropic_unknown", AnthropicMessages, `{"id":"x","type":"message","role":"assistant","model":"m1","content":[{"type":"text","text":"Hi"}],"stop_reason":"sparkle","usage":{}}`, CodeUnmappedFinish},
		{"gemini_error", Gemini, `{"error":{"code":500,"message":"boom","status":"INTERNAL"}}`, CodeUpstreamFailed},
		{"gemini_unknown", Gemini, `{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"}]},"finishReason":"SPARKLE","index":0}],"modelVersion":"m1"}`, CodeUnmappedFinish},
		{"gemini_missing", Gemini, `{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"}]},"index":0}],"modelVersion":"m1"}`, CodeUpstreamFailed},
		{"ollama_not_done", Ollama, `{"model":"m1","message":{"role":"assistant","content":"Hi"},"done":false}`, CodeUpstreamFailed},
		{"ollama_error", Ollama, `{"error":"boom"}`, CodeUpstreamFailed},
		{"ollama_unknown", Ollama, `{"model":"m1","message":{"role":"assistant","content":"Hi"},"done":true,"done_reason":"sparkle"}`, CodeUnmappedFinish},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			to := AnthropicMessages
			if c.from == AnthropicMessages {
				to = OpenAIChat
			}
			_, err := ConvertResponse(c.from, to, []byte(c.body), ResponseOptions{})
			assertProtocolCode(t, err, c.code)
			if strings.Contains(err.Error(), "boom") || strings.Contains(err.Error(), "sparkle") {
				t.Fatalf("error echoed wire content: %v", err)
			}
		})
	}
}

func TestResponseInvalidUsageDoesNotBreakContent(t *testing.T) {
	bodies := map[ID]string{
		OpenAIChat:        strings.Replace(chatResponse, `"usage":{"prompt_tokens":3,"completion_tokens":4}`, `"usage":{"prompt_tokens":-1,"completion_tokens":4}`, 1),
		OpenAIResponses:   strings.Replace(responsesResponse, `"usage":{"input_tokens":3,"output_tokens":4}`, `"usage":{"input_tokens":-1,"output_tokens":4}`, 1),
		AnthropicMessages: strings.Replace(anthropicResponse, `"input_tokens":1`, `"input_tokens":-1`, 1),
		Gemini:            strings.Replace(geminiResponse, `"promptTokenCount":3`, `"promptTokenCount":-3`, 1),
		Ollama:            strings.Replace(ollamaResponse, `"prompt_eval_count":3`, `"prompt_eval_count":-3`, 1),
	}
	for id, body := range bodies {
		t.Run(string(id), func(t *testing.T) {
			resp, lossy, err := DecodeResponse(id, []byte(body), ResponseOptions{Strict: true})
			if err != nil {
				t.Fatalf("invalid usage failed content: %v", err)
			}
			if resp.Usage.Known() {
				t.Fatalf("invalid usage kept counts: %+v", resp.Usage)
			}
			if !contains(lossy, LossInvalidUsage) {
				t.Fatalf("lossy: %v", lossy)
			}
			if resp.Finish != FinishToolCalls || len(responseTexts(resp)) == 0 {
				t.Fatalf("content lost: %+v", resp)
			}
		})
	}
}

func TestUsageCrossProtocol(t *testing.T) {
	out, err := ConvertResponse(AnthropicMessages, OpenAIChat, []byte(`{"id":"x","type":"message","role":"assistant","model":"m1",
	 "content":[{"type":"text","text":"Hi"}],"stop_reason":"end_turn",
	 "usage":{"input_tokens":10,"cache_creation_input_tokens":4,"cache_read_input_tokens":6,"output_tokens":5}}`), ResponseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	resp := decodeIRResponse(t, OpenAIChat, out.Body)
	if resp.Usage.InputTokens == nil || *resp.Usage.InputTokens != 20 || resp.Usage.CachedTokens == nil || *resp.Usage.CachedTokens != 6 {
		t.Fatalf("anthropic->chat usage: %+v", resp.Usage)
	}
	if !bytes.Contains(out.Body, []byte(`"prompt_tokens":20`)) || !bytes.Contains(out.Body, []byte(`"cached_tokens":6`)) {
		t.Fatalf("usage counters: %s", out.Body)
	}

	out, err = ConvertResponse(OpenAIChat, AnthropicMessages, []byte(`{"model":"m1","choices":[{"index":0,
	 "message":{"role":"assistant","content":"Hi"},"finish_reason":"stop"}],
	 "usage":{"prompt_tokens":20,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":6}}}`), ResponseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out.Body, []byte(`"input_tokens":14`)) || !bytes.Contains(out.Body, []byte(`"cache_read_input_tokens":6`)) {
		t.Fatalf("chat->anthropic usage: %s", out.Body)
	}
	resp = decodeIRResponse(t, AnthropicMessages, out.Body)
	if resp.Usage.InputTokens != nil || resp.Usage.CachedTokens == nil || *resp.Usage.CachedTokens != 6 {
		t.Fatalf("chat->anthropic decoded usage: %+v", resp.Usage)
	}

	out, err = ConvertResponse(Gemini, OpenAIChat, []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"}]},"finishReason":"STOP","index":0}],
	 "usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":7,"thoughtsTokenCount":3},"modelVersion":"m1"}`), ResponseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	resp = decodeIRResponse(t, OpenAIChat, out.Body)
	if resp.Usage.OutputTokens == nil || *resp.Usage.OutputTokens != 10 || resp.Usage.ReasoningTokens == nil || *resp.Usage.ReasoningTokens != 3 {
		t.Fatalf("gemini->chat usage: %+v", resp.Usage)
	}

	out, err = ConvertResponse(OpenAIChat, Gemini, []byte(`{"model":"m1","choices":[{"index":0,
	 "message":{"role":"assistant","content":"Hi"},"finish_reason":"stop"}],
	 "usage":{"prompt_tokens":10,"completion_tokens":10,"completion_tokens_details":{"reasoning_tokens":3}}}`), ResponseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	resp = decodeIRResponse(t, Gemini, out.Body)
	if resp.Usage.OutputTokens == nil || *resp.Usage.OutputTokens != 10 || resp.Usage.ReasoningTokens == nil || *resp.Usage.ReasoningTokens != 3 {
		t.Fatalf("chat->gemini usage: %+v", resp.Usage)
	}
	if !bytes.Contains(out.Body, []byte(`"candidatesTokenCount":7`)) || !bytes.Contains(out.Body, []byte(`"thoughtsTokenCount":3`)) {
		t.Fatalf("gemini usage counters: %s", out.Body)
	}
}

func TestResponseOwnedSignatures(t *testing.T) {
	anthropic := []byte(`{"id":"x","type":"message","role":"assistant","model":"m1","content":[{"type":"thinking","thinking":"TH","signature":"SIG"},{"type":"text","text":"Hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"cache_creation_input_tokens":1,"cache_read_input_tokens":1,"output_tokens":1}}`)
	out, err := ConvertResponse(AnthropicMessages, AnthropicMessages, anthropic, ResponseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	resp := decodeIRResponse(t, AnthropicMessages, out.Body)
	var found bool
	for _, p := range resp.Parts {
		if p.Kind == PartThinking && p.Signature == "SIG" {
			found = true
		}
	}
	if !found {
		t.Fatalf("own signature lost: %+v", resp.Parts)
	}

	gemini := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"TH","thought":true,"thoughtSignature":"GSIG"},{"text":"Hi"}]},"finishReason":"STOP","index":0}],"modelVersion":"m1"}`)
	out, err = ConvertResponse(Gemini, Gemini, gemini, ResponseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	resp = decodeIRResponse(t, Gemini, out.Body)
	found = false
	for _, p := range resp.Parts {
		if p.Kind == PartThinking && p.Signature == "GSIG" {
			found = true
		}
	}
	if !found {
		t.Fatalf("Gemini signature lost: %+v", resp.Parts)
	}

	responses := []byte(`{"id":"x","object":"response","status":"completed","model":"m1","output":[{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"TH"}],"encrypted_content":"ENC"},{"type":"message","id":"m","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hi","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	out, err = ConvertResponse(OpenAIResponses, OpenAIResponses, responses, ResponseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	resp = decodeIRResponse(t, OpenAIResponses, out.Body)
	found = false
	for _, p := range resp.Parts {
		if p.Kind == PartThinking && p.Opaque == "ENC" && p.Origin == OpenAIResponses {
			found = true
		}
	}
	if !found {
		t.Fatalf("Responses sealed reasoning lost: %+v", resp.Parts)
	}
}

const chatStream = "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"},\"finish_reason\":null}]}\n\n" +
	"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hé\"}}]}\n\n" +
	"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"llo\"}}]}\n\n" +
	"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_a\",\"type\":\"function\",\"function\":{\"name\":\"get\",\"arguments\":\"\"}}]}}]}\n\n" +
	"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"x\\\":1}\"}}]}}]}\n\n" +
	"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
	"data: {\"id\":\"chatcmpl-1\",\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4}}\n\n" +
	"data: [DONE]\n\n"

const anthropicStream = "event: message_start\n" +
	"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"m1\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":3,\"cache_creation_input_tokens\":0,\"cache_read_input_tokens\":0}}}\n\n" +
	"event: content_block_start\n" +
	"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
	"event: content_block_delta\n" +
	"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hé\"}}\n\n" +
	"event: content_block_delta\n" +
	"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"llo\"}}\n\n" +
	"event: content_block_stop\n" +
	"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
	"event: content_block_start\n" +
	"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_a\",\"name\":\"get\",\"input\":{}}}\n\n" +
	"event: content_block_delta\n" +
	"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"x\\\":\"}}\n\n" +
	"event: content_block_delta\n" +
	"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"1}\"}}\n\n" +
	"event: content_block_stop\n" +
	"data: {\"type\":\"content_block_stop\",\"index\":1}\n\n" +
	"event: message_delta\n" +
	"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":4}}\n\n" +
	"event: message_stop\n" +
	"data: {\"type\":\"message_stop\"}\n\n"

const geminiStream = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Hé\"}]},\"index\":0}],\"modelVersion\":\"m1\"}\n\n" +
	"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"llo\"}]},\"index\":0}],\"modelVersion\":\"m1\"}\n\n" +
	"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"id\":\"call_a\",\"name\":\"get\",\"args\":{\"x\":1}}}]},\"index\":0}],\"modelVersion\":\"m1\"}\n\n" +
	"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\",\"index\":0}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":4,\"thoughtsTokenCount\":0},\"modelVersion\":\"m1\"}\n\n"

const ollamaStream = "{\"model\":\"m1\",\"created_at\":\"2026-01-01T00:00:00Z\",\"message\":{\"role\":\"assistant\",\"content\":\"Hé\"},\"done\":false}\n" +
	"{\"model\":\"m1\",\"created_at\":\"2026-01-01T00:00:00Z\",\"message\":{\"role\":\"assistant\",\"content\":\"llo\"},\"done\":false}\n" +
	"{\"model\":\"m1\",\"created_at\":\"2026-01-01T00:00:00Z\",\"message\":{\"role\":\"assistant\",\"content\":\"\",\"tool_calls\":[{\"id\":\"call_a\",\"function\":{\"name\":\"get\",\"arguments\":{\"x\":1}}}]},\"done\":false}\n" +
	"{\"model\":\"m1\",\"created_at\":\"2026-01-01T00:00:00Z\",\"message\":{\"role\":\"assistant\",\"content\":\"\"},\"done\":true,\"done_reason\":\"stop\",\"prompt_eval_count\":3,\"eval_count\":4}\n"

const responsesStream = "event: response.created\n" +
	"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"m1\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
	"event: response.output_item.added\n" +
	"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"in_progress\",\"role\":\"assistant\",\"content\":[]}}\n\n" +
	"event: response.output_text.delta\n" +
	"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"Hé\"}\n\n" +
	"event: response.output_text.delta\n" +
	"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"llo\"}\n\n" +
	"event: response.output_text.done\n" +
	"data: {\"type\":\"response.output_text.done\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"text\":\"Héllo\"}\n\n" +
	"event: response.output_item.done\n" +
	"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Héllo\",\"annotations\":[]}]}}\n\n" +
	"event: response.output_item.added\n" +
	"data: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_a\",\"name\":\"get\",\"arguments\":\"\",\"status\":\"in_progress\"}}\n\n" +
	"event: response.function_call_arguments.delta\n" +
	"data: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"output_index\":1,\"delta\":\"{\\\"x\\\":1}\"}\n\n" +
	"event: response.function_call_arguments.done\n" +
	"data: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"output_index\":1,\"arguments\":\"{\\\"x\\\":1}\"}\n\n" +
	"event: response.output_item.done\n" +
	"data: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_a\",\"name\":\"get\",\"arguments\":\"{\\\"x\\\":1}\",\"status\":\"completed\"}}\n\n" +
	"event: response.completed\n" +
	"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"m1\",\"output\":[{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Héllo\",\"annotations\":[]}]},{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_a\",\"name\":\"get\",\"arguments\":\"{\\\"x\\\":1}\",\"status\":\"completed\"}],\"usage\":{\"input_tokens\":3,\"output_tokens\":4}}}\n\n"

var streamFixture = map[ID]string{
	OpenAIChat:        chatStream,
	OpenAIResponses:   responsesStream,
	AnthropicMessages: anthropicStream,
	Gemini:            geminiStream,
	Ollama:            ollamaStream,
}

// convertStream drives the public decoder/encoder pair without the retired
// StreamConverter seam.
func convertStream(from, to ID, wire []byte, step int) ([]byte, error) {
	d, err := NewDecoder(from)
	if err != nil {
		return nil, err
	}
	e, err := NewEncoder(to)
	if err != nil {
		return nil, err
	}
	var out []byte
	handle := func(frames []Frame) error {
		for _, f := range frames {
			for _, ev := range f.Events {
				wire, err := e.Encode(ev)
				if err != nil {
					return err
				}
				out = append(out, wire...)
			}
			if f.Terminal {
				wire, err := e.End()
				if err != nil {
					return err
				}
				out = append(out, wire...)
			}
		}
		return nil
	}
	if step <= 0 {
		step = len(wire)
	}
	for start := 0; start < len(wire); start += step {
		end := start + step
		if end > len(wire) {
			end = len(wire)
		}
		frames, err := d.Feed(wire[start:end])
		if err != nil {
			return nil, err
		}
		if err := handle(frames); err != nil {
			return nil, err
		}
	}
	tail, err := d.Close()
	if err != nil {
		return nil, err
	}
	if err := handle(tail); err != nil {
		return nil, err
	}
	return out, nil
}

type observedStream struct {
	text      string
	calls     []string
	usage     Usage
	finish    Finish
	terminals int
}

func observeStream(t *testing.T, id ID, wire []byte) observedStream {
	t.Helper()
	d, err := NewDecoder(id)
	if err != nil {
		t.Fatal(err)
	}
	var frames []Frame
	for start := 0; start < len(wire); start += 7 {
		end := start + 7
		if end > len(wire) {
			end = len(wire)
		}
		more, err := d.Feed(wire[start:end])
		if err != nil {
			t.Fatalf("observe %s: %v\n%s", id, err, wire)
		}
		frames = append(frames, more...)
	}
	tail, err := d.Close()
	if err != nil {
		t.Fatalf("observe close %s: %v\n%s", id, err, wire)
	}
	frames = append(frames, tail...)
	var o observedStream
	calls := map[int]string{}
	var order []int
	for _, f := range frames {
		if f.Terminal {
			o.terminals++
		}
		for _, ev := range f.Events {
			switch ev.Kind {
			case EventText:
				o.text += ev.Text
			case EventToolStart:
				calls[ev.Index] = ev.Name + "("
				order = append(order, ev.Index)
			case EventToolArgs:
				calls[ev.Index] += ev.Text
			case EventUsage:
				o.usage = o.usage.merge(ev.Usage)
			case EventFinish:
				o.finish = ev.Finish
			}
		}
	}
	for _, i := range order {
		o.calls = append(o.calls, calls[i]+")")
	}
	return o
}

func TestResponseStreamMatrix(t *testing.T) {
	for _, pair := range conversationPairs() {
		from, to := pair[0], pair[1]
		for _, step := range []int{0, 1} {
			name := string(from) + "->" + string(to)
			if step == 1 {
				name += "/bytes"
			}
			t.Run(name, func(t *testing.T) {
				out, err := convertStream(from, to, []byte(streamFixture[from]), step)
				if err != nil {
					t.Fatalf("convert: %v", err)
				}
				o := observeStream(t, to, out)
				if o.text != "Héllo" {
					t.Fatalf("text: %q\n%s", o.text, out)
				}
				eqStrings(t, "calls", o.calls, []string{`get({"x":1})`})
				if o.finish != FinishToolCalls {
					t.Fatalf("finish: %q", o.finish)
				}
				if o.terminals != 1 {
					t.Fatalf("terminals: %d", o.terminals)
				}
				switch to {
				case AnthropicMessages:
					// A Messages wire without both cache counters cannot
					// state the whole prompt; the output remains exact.
					if o.usage.InputTokens != nil {
						t.Fatalf("anthropic input should be unknown: %+v", o.usage)
					}
					if o.usage.OutputTokens == nil || *o.usage.OutputTokens != 4 {
						t.Fatalf("anthropic output usage: %+v", o.usage)
					}
				case Gemini:
					// A Gemini wire without thoughts keeps the total output
					// intentionally unknown.
					if o.usage.InputTokens == nil || *o.usage.InputTokens != 3 || o.usage.OutputTokens != nil {
						t.Fatalf("gemini usage: %+v", o.usage)
					}
				default:
					if o.usage.InputTokens == nil || *o.usage.InputTokens != 3 ||
						o.usage.OutputTokens == nil || *o.usage.OutputTokens != 4 {
						t.Fatalf("usage: %+v", o.usage)
					}
				}
			})
		}
	}
}
