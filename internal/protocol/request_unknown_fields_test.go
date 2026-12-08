package protocol

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestUnknownRequestSiblingsAreStrippedAndReported(t *testing.T) {
	chatBody := []byte(`{"model":"m1","messages":[` +
		`{"role":"user","content":[{"type":"text","text":"Synthetic question.","private":"x"}],"message_extra":1},` +
		`{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}","extra":"x"}}]},` +
		`{"role":"tool","tool_call_id":"call_1","content":"ok"}],` +
		`"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"},"extra":"x"}}],` +
		`"private_root":true}`)
	chatPaths := []string{
		"/messages/0/content/0/private",
		"/messages/0/message_extra",
		"/messages/1/tool_calls/0/function/extra",
		"/private_root",
		"/tools/0/function/extra",
	}

	responsesBody := []byte(`{"model":"m1","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"Synthetic question.","private":"x"}],"message_extra":1},` +
		`{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}","private":"x"},` +
		`{"type":"function_call_output","call_id":"call_1","output":"ok"},` +
		`{"type":"reasoning","encrypted_content":"synthetic-sealed","private":"x"}],` +
		`"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"},"private":"x"}],` +
		`"private_root":true}`)
	responsesPaths := []string{
		"/input/0/content/0/private",
		"/input/0/message_extra",
		"/input/1/private",
		"/input/3/private",
		"/private_root",
		"/tools/0/private",
	}

	messagesBody := []byte(`{"model":"m1","max_tokens":64,` +
		`"system":[{"type":"text","text":"Synthetic system.","private":"x"}],` +
		`"messages":[` +
		`{"role":"user","content":[{"type":"text","text":"Synthetic question.","private":"x"}],"message_extra":1},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"lookup","input":{"synthetic":true},"private":"x"}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"ok"}]}],` +
		`"tools":[{"name":"lookup","input_schema":{"type":"object"},"private":"x"}],` +
		`"private_root":true}`)
	messagesPaths := []string{
		"/messages/0/content/0/private",
		"/messages/0/message_extra",
		"/messages/1/content/0/private",
		"/private_root",
		"/system/0/private",
		"/tools/0/private",
	}

	cases := []struct {
		name  string
		from  ID
		body  []byte
		paths []string
	}{
		{"chat", OpenAIChat, chatBody, chatPaths},
		{"responses", OpenAIResponses, responsesBody, responsesPaths},
		{"messages", AnthropicMessages, messagesBody, messagesPaths},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, losses, paths, err := DecodeRequestDetailed(tc.from, tc.body, RequestOptions{Strict: true})
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if req == nil {
				t.Fatal("decode returned no request")
			}
			if !reflect.DeepEqual(paths, tc.paths) {
				t.Fatalf("paths = %v, want %v", paths, tc.paths)
			}
			if !containsLoss(losses, LossUnknownField) {
				t.Fatalf("losses = %v, want %s", losses, LossUnknownField)
			}
			for _, target := range []ID{OpenAIChat, OpenAIResponses, AnthropicMessages} {
				if target == tc.from {
					continue
				}
				converted, err := ConvertRequest(tc.from, target, tc.body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
				if err != nil {
					t.Fatalf("convert to %s: %v", target, err)
				}
				if !reflect.DeepEqual(converted.UnknownFields, tc.paths) {
					t.Fatalf("convert to %s paths = %v, want %v", target, converted.UnknownFields, tc.paths)
				}
				if !containsLoss(converted.Lossy, LossUnknownField) {
					t.Fatalf("convert to %s losses = %v", target, converted.Lossy)
				}
				for _, unknown := range []string{"private", "message_extra", "extra\":\"x"} {
					if bytes.Contains(converted.Body, []byte(unknown)) {
						t.Fatalf("convert to %s kept %q: %s", target, unknown, converted.Body)
					}
				}
			}
		})
	}
}

func TestUnknownRequestPathsEscapeAndSort(t *testing.T) {
	body := []byte(`{"model":"m1","messages":[{"role":"user","content":"hi","z/private":1,"a~private":2}],"a/b~c":true}`)
	_, losses, paths, err := DecodeRequestDetailed(OpenAIChat, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := []string{"/a~1b~0c", "/messages/0/a~0private", "/messages/0/z~1private"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	if !containsLoss(losses, LossUnknownField) {
		t.Fatalf("losses = %v", losses)
	}
	converted, err := ConvertRequest(OpenAIChat, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true})
	if err != nil {
		t.Fatalf("same-wire: %v", err)
	}
	if !reflect.DeepEqual(converted.UnknownFields, want) {
		t.Fatalf("result paths = %v, want %v", converted.UnknownFields, want)
	}
	if bytes.Contains(converted.Body, []byte(`"a/b~c"`)) || bytes.Contains(converted.Body, []byte(`z/private`)) {
		t.Fatalf("unknown escaped members survived: %s", converted.Body)
	}
}

func TestUnknownRequestDiscriminatorsAndRefusalsStay(t *testing.T) {
	cases := []struct {
		name  string
		from  ID
		body  string
		field string
	}{
		{"chat web search", OpenAIChat,
			`{"model":"m1","messages":[{"role":"user","content":"hi"}],"web_search_options":{}}`,
			"web_search_options"},
		{"responses item reference", OpenAIResponses,
			`{"model":"m1","input":[{"type":"item_reference","id":"x"}]}`,
			"item_reference"},
		{"responses top item reference", OpenAIResponses,
			`{"model":"m1","item_reference":{"id":"x"},"input":"hi"}`,
			"item_reference"},
		{"responses unknown item type", OpenAIResponses,
			`{"model":"m1","input":[{"type":"private_item","text":"x"},{"role":"user","content":"hi"}]}`,
			"input"},
		{"responses unknown tool type", OpenAIResponses,
			`{"model":"m1","input":"hi","tools":[{"type":"private_tool","name":"x"}]}`,
			"tools"},
		{"responses stream options include_usage", OpenAIResponses,
			`{"model":"m1","input":"hi","stream_options":{"include_usage":true}}`,
			"stream_options"},
		{"chat unknown content type", OpenAIChat,
			`{"model":"m1","messages":[{"role":"user","content":[{"type":"private_part","text":"x"}]}]}`,
			""},
		{"chat unknown tool type", OpenAIChat,
			`{"model":"m1","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"private_tool","function":{"name":"x"}}]}`,
			""},
		{"messages unknown content type", AnthropicMessages,
			`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"private_block","text":"x"}]}]}`,
			""},
		{"messages unknown role", AnthropicMessages,
			`{"model":"m1","max_tokens":64,"messages":[{"role":"private_role","content":"x"}]}`,
			""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, err := DecodeRequestDetailed(tc.from, []byte(tc.body), RequestOptions{Strict: true})
			if err == nil {
				t.Fatal("refused shape was accepted")
			}
			if tc.field != "" {
				conversion, ok := err.(*Error)
				if !ok || !conversion.UnsupportedField || conversion.Field != tc.field {
					t.Fatalf("error = %#v, want field %q", err, tc.field)
				}
			}
		})
	}
}

func TestResponsesFileIDRefusalBesideAlternateSource(t *testing.T) {
	bodies := []string{
		`{"model":"m1","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.invalid/a.png","file_id":"file_1"}]}]}`,
		`{"model":"m1","input":[{"role":"user","content":[{"type":"input_file","file_url":"https://example.invalid/a.pdf","file_id":"file_1"}]}]}`,
	}
	for _, body := range bodies {
		if _, _, _, err := DecodeRequestDetailed(OpenAIResponses, []byte(body), RequestOptions{Strict: true}); err == nil {
			t.Fatalf("file_id beside an alternate source was accepted: %s", body)
		}
		if _, err := ConvertRequest(OpenAIResponses, OpenAIChat, []byte(body), RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64}); err == nil {
			t.Fatalf("cross-wire file_id beside an alternate source was accepted: %s", body)
		}
		if _, err := ConvertRequest(OpenAIResponses, OpenAIResponses, []byte(body), RequestOptions{Model: "wire", Strict: true}); err == nil {
			t.Fatalf("same-wire file_id beside an alternate source was accepted: %s", body)
		}
	}
}

func TestChatReasoningDetailsStaysRefusedCanonically(t *testing.T) {
	body := []byte(`{"model":"m1","messages":[{"role":"assistant","content":"answer","reasoning_details":[{"signature":"synthetic-sig"}]}]}`)
	if _, _, _, err := DecodeRequestDetailed(OpenAIChat, body, RequestOptions{Strict: true}); err == nil {
		t.Fatal("canonical Chat decode accepted reasoning_details")
	}
	if _, err := ConvertRequest(OpenAIChat, OpenAIResponses, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64}); err == nil {
		t.Fatal("canonical Chat conversion accepted reasoning_details")
	}
}

func TestUnknownRequestOpaqueValuesStayOpaque(t *testing.T) {
	chat := []byte(`{"model":"m1","messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{\"private\":1}"}}]},` +
		`{"role":"tool","tool_call_id":"c","content":"ok"}],` +
		`"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","private":1}}}],` +
		`"metadata":{"private":1}}`)
	_, _, paths, err := DecodeRequestDetailed(OpenAIChat, chat, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("chat opaque decode: %v", err)
	}
	if len(paths) != 0 {
		// metadata/parameters themselves are known members. Their inner keys
		// are opaque and must not become paths.
		t.Fatalf("unexpected opaque paths: %v", paths)
	}

	messages := []byte(`{"model":"m1","max_tokens":64,"messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"lookup","input":{"private":1}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"ok"}]}],` +
		`"context_management":{"edits":[{"type":"synthetic_edit","private":1}]}}`)
	_, _, paths, err = DecodeRequestDetailed(AnthropicMessages, messages, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("messages opaque decode: %v", err)
	}
	if len(paths) != 0 {
		t.Fatalf("opaque Messages values became paths: %v", paths)
	}

	responses := []byte(`{"model":"m1","input":[{"type":"message","role":"user","content":"hi"}],` +
		`"client_metadata":{"private":1},"text":{"format":{"type":"json_schema","schema":{"private":1}}}}`)
	_, _, paths, err = DecodeRequestDetailed(OpenAIResponses, responses, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("responses opaque decode: %v", err)
	}
	if len(paths) != 0 {
		t.Fatalf("opaque Responses values became paths: %v", paths)
	}
}

func TestUnknownRequestSourceAlternativesAreStripped(t *testing.T) {
	responses := []byte(`{"model":"m1","input":[{"role":"user","content":[` +
		`{"type":"input_image","image_url":"https://example.invalid/a.png","private":true}]}]}`)
	req, losses, paths, err := DecodeRequestDetailed(OpenAIResponses, responses, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !reflect.DeepEqual(paths, []string{"/input/0/content/0/private"}) {
		t.Fatalf("paths = %v", paths)
	}
	if !containsLoss(losses, LossUnknownField) {
		t.Fatalf("losses = %v", losses)
	}
	if len(req.Messages) == 0 || len(req.Messages[0].Parts) == 0 || req.Messages[0].Parts[0].URL != "https://example.invalid/a.png" {
		t.Fatalf("known image source lost: %+v", req.Messages)
	}

	chat := []byte(`{"model":"m1","messages":[{"role":"user","content":[` +
		`{"type":"file","file":{"file_data":"data:application/pdf;base64,JVBERi0xLjQK","file_url":"https://example.invalid/a.pdf","detail":"high"}}]}]}`)
	_, _, paths, err = DecodeRequestDetailed(OpenAIChat, chat, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("chat decode: %v", err)
	}
	if !reflect.DeepEqual(paths, []string{"/messages/0/content/0/file/detail", "/messages/0/content/0/file/file_url"}) {
		t.Fatalf("chat paths = %v", paths)
	}
}

func TestRemoveRequestPointersPreservesBytes(t *testing.T) {
	body := []byte(`{"z":1.2300e+45,"a/b~c":{"keep":1,"drop":2},"arr":[1,2,3]}`)
	out, err := removeRequestPointers(body, []string{"/a~1b~0c/drop"})
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	want := `{"z":1.2300e+45,"a/b~c":{"keep":1},"arr":[1,2,3]}`
	if string(out) != want {
		t.Fatalf("out = %s, want %s", out, want)
	}
	if !bytes.Contains(out, []byte("1.2300e+45")) {
		t.Fatal("numeric lexeme changed")
	}
	if strings.Index(string(out), `"z"`) > strings.Index(string(out), `"a/b~c"`) {
		t.Fatal("member order changed")
	}
}

func TestUnknownRequestSameWireStripsOnlyUnknown(t *testing.T) {
	chat := []byte(`{"model":"m1","messages":[{"role":"user","content":"hi","private":1}],"private_root":true}`)
	same, err := ConvertRequest(OpenAIChat, OpenAIChat, chat, RequestOptions{Model: "wire", Strict: true})
	if err != nil {
		t.Fatalf("chat same-wire: %v", err)
	}
	if want := []string{"/messages/0/private", "/private_root"}; !reflect.DeepEqual(same.UnknownFields, want) {
		t.Fatalf("chat paths = %v, want %v", same.UnknownFields, want)
	}
	if bytes.Contains(same.Body, []byte("private")) {
		t.Fatalf("chat unknown survived: %s", same.Body)
	}

	responses := []byte(`{"model":"m1","input":[` +
		`{"type":"reasoning","encrypted_content":"synthetic-sealed","private":1},` +
		`{"type":"message","role":"user","content":"hi"}],` +
		`"additional_tools_position_private":1}`)
	same, err = ConvertRequest(OpenAIResponses, OpenAIResponses, responses, RequestOptions{Model: "wire", Strict: true})
	if err != nil {
		t.Fatalf("responses same-wire: %v", err)
	}
	if !bytes.Contains(same.Body, []byte("synthetic-sealed")) {
		t.Fatalf("sealed reasoning lost: %s", same.Body)
	}
	if bytes.Contains(same.Body, []byte("additional_tools_position_private")) {
		t.Fatalf("responses unknown survived: %s", same.Body)
	}

	messages := []byte(`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"hi","private":1}]}],"private_root":true}`)
	same, err = ConvertRequest(AnthropicMessages, AnthropicMessages, messages, RequestOptions{Model: "wire", Strict: true})
	if err != nil {
		t.Fatalf("messages same-wire: %v", err)
	}
	if want := []string{"/messages/0/content/0/private", "/private_root"}; !reflect.DeepEqual(same.UnknownFields, want) {
		t.Fatalf("messages paths = %v, want %v", same.UnknownFields, want)
	}
	if bytes.Contains(same.Body, []byte("private")) {
		t.Fatalf("messages unknown survived: %s", same.Body)
	}
}

// requireUnknownStripped pins the C4b boundary contract for a request whose
// only defects are unknown siblings: strict decode succeeds, the exact paths
// are reported value-free, and the single unknown_field loss is noted.
func requireUnknownStripped(t *testing.T, from ID, body []byte, want ...string) {
	t.Helper()
	req, losses, paths, err := DecodeRequestDetailed(from, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("unknown siblings were refused: %v", err)
	}
	if req == nil {
		t.Fatal("decode returned no request")
	}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	if !containsLoss(losses, LossUnknownField) {
		t.Fatalf("losses = %v", losses)
	}
}

func TestKnownWirePaysNoUnknownFieldCost(t *testing.T) {
	body := []byte(`{"model":"m1","messages":[{"role":"user","content":"hi"}]}`)
	converted, err := ConvertRequest(OpenAIChat, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true})
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if converted.UnknownFields != nil {
		t.Fatalf("clean request reported paths: %v", converted.UnknownFields)
	}
	if containsLoss(converted.Lossy, LossUnknownField) {
		t.Fatalf("clean request reported unknown_field: %v", converted.Lossy)
	}
}
