package protocol

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// assertBodyJSON compares one complete converted body. It asserts every member
// and value, not merely that conversion returned without an error.
func assertBodyJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	var gotValue, wantValue any
	if err := json.Unmarshal(got, &gotValue); err != nil {
		t.Fatalf("converted body is not JSON: %v\n%s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("expected body is not JSON: %v\n%s", err, want)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("converted body mismatch\n got: %s\nwant: %s", got, want)
	}
}

func TestChatToResponsesHintFields(t *testing.T) {
	in := []byte(`{"model":"m1","messages":[{"role":"user","content":"hi"}],` +
		`"verbosity":"low","reasoning_effort":"high","prompt_cache_key":"ck",` +
		`"safety_identifier":"sid","user":"u1","metadata":{"k":"v"},` +
		`"service_tier":"flex","store":false}`)
	res, err := ConvertRequest(OpenAIChat, OpenAIResponses, in, RequestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertBodyJSON(t, res.Body, `{
		"model":"m1",
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],
		"reasoning":{"effort":"high"},
		"text":{"verbosity":"low"},
		"prompt_cache_key":"ck",
		"safety_identifier":"sid",
		"user":"u1",
		"metadata":{"k":"v"},
		"service_tier":"flex",
		"stream":false,
		"store":false
	}`)
	if len(res.Lossy) != 0 {
		t.Fatalf("Chat->Responses lost fields: %v", res.Lossy)
	}
}

func TestChatToResponsesXHighEffort(t *testing.T) {
	in := []byte(`{"model":"m1","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"xhigh"}`)
	res, err := ConvertRequest(OpenAIChat, OpenAIResponses, in, RequestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertBodyJSON(t, res.Body, `{
		"model":"m1",
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],
		"reasoning":{"effort":"xhigh"},
		"stream":false,
		"store":false
	}`)
}

func TestResponsesToChatHintFields(t *testing.T) {
	in := []byte(`{"model":"m1","input":"hi","max_output_tokens":64,` +
		`"text":{"format":{"type":"text"},"verbosity":"high"},` +
		`"reasoning":{"effort":"high","summary":"auto"},` +
		`"include":["reasoning.encrypted_content"],` +
		`"prompt_cache_key":"ck","safety_identifier":"sid","user":"u1",` +
		`"metadata":{"k":"v"},"service_tier":"flex","store":true}`)
	res, err := ConvertRequest(OpenAIResponses, OpenAIChat, in, RequestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertBodyJSON(t, res.Body, `{
		"model":"m1",
		"messages":[{"role":"user","content":"hi"}],
		"max_tokens":64,
		"response_format":{"type":"text"},
		"reasoning_effort":"high",
		"verbosity":"high",
		"prompt_cache_key":"ck",
		"safety_identifier":"sid",
		"user":"u1",
		"metadata":{"k":"v"},
		"service_tier":"flex",
		"store":true,
		"stream":false
	}`)
	if want := []string{LossHintField}; !reflect.DeepEqual(res.Lossy, want) {
		t.Fatalf("Responses->Chat losses = %v, want %v", res.Lossy, want)
	}
}

func TestResponsesOpencodeTopLevelHints(t *testing.T) {
	// Captured opencode 2.2.7 Responses body (synthetic prompt and key) with
	// the xhigh-low variant: the variant's Chat spellings arrive top-level
	// beside the native Responses include/store/prompt_cache_key members.
	in := []byte(`{"model":"m1","input":"hi","stream":true,"store":false,` +
		`"prompt_cache_key":"ck","include":["reasoning.encrypted_content"],` +
		`"reasoning_effort":"xhigh","verbosity":"low"}`)
	res, err := ConvertRequest(OpenAIResponses, OpenAIResponses, in, RequestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertBodyJSON(t, res.Body, `{
		"model":"m1",
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],
		"reasoning":{"effort":"xhigh"},
		"text":{"verbosity":"low"},
		"prompt_cache_key":"ck",
		"include":["reasoning.encrypted_content"],
		"stream":true,
		"store":false
	}`)
	if len(res.Lossy) != 0 {
		t.Fatalf("Responses aliases lost fields: %v", res.Lossy)
	}
}

func TestCodexResponsesToChat(t *testing.T) {
	// Captured Codex CLI shape (synthetic installation metadata): summary-only
	// reasoning, encrypted include, client_metadata, tools and parallel calls.
	in := []byte(`{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],` +
		`"stream":true,"store":false,"include":["reasoning.encrypted_content"],` +
		`"reasoning":{"summary":"auto"},"prompt_cache_key":"ck",` +
		`"client_metadata":{"thread_id":"synthetic"},` +
		`"tools":[{"type":"function","name":"f","description":"","parameters":{"type":"object","properties":{}},"strict":false}],` +
		`"tool_choice":"auto","parallel_tool_calls":true}`)
	res, err := ConvertRequest(OpenAIResponses, OpenAIChat, in, RequestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertBodyJSON(t, res.Body, `{
		"model":"m1",
		"messages":[{"role":"user","content":"hi"}],
		"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}},"strict":false}}],
		"tool_choice":"auto",
		"parallel_tool_calls":true,
		"prompt_cache_key":"ck",
		"store":false,
		"stream":true,
		"stream_options":{"include_usage":true}
	}`)
	if want := []string{LossHintField}; !reflect.DeepEqual(res.Lossy, want) {
		t.Fatalf("Codex Responses->Chat losses = %v, want %v", res.Lossy, want)
	}
	for _, forbidden := range []string{"summary", `"include":`, "client_metadata"} {
		if strings.Contains(string(res.Body), forbidden) {
			t.Fatalf("%s leaked into the Chat body: %s", forbidden, res.Body)
		}
	}
}

func TestResponsesToAnthropicDropsHints(t *testing.T) {
	in := []byte(`{"model":"m1","input":"hi","max_output_tokens":64,` +
		`"text":{"verbosity":"high"},"reasoning":{"summary":"auto"},` +
		`"include":["reasoning.encrypted_content"],` +
		`"prompt_cache_key":"ck","safety_identifier":"sid","user":"u1",` +
		`"metadata":{"k":"v"},"service_tier":"flex","store":true}`)
	res, err := ConvertRequest(OpenAIResponses, AnthropicMessages, in, RequestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertBodyJSON(t, res.Body, `{
		"model":"m1",
		"max_tokens":64,
		"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}],
		"stream":false
	}`)
	if want := []string{LossHintField}; !reflect.DeepEqual(res.Lossy, want) {
		t.Fatalf("Responses->Anthropic losses = %v, want %v", res.Lossy, want)
	}
	for _, forbidden := range []string{"verbosity", "prompt_cache_key", "safety_identifier", `"user":`, "metadata", "service_tier", `"store"`, "include", "summary"} {
		if strings.Contains(string(res.Body), forbidden) {
			t.Fatalf("%s leaked into the Anthropic body: %s", forbidden, res.Body)
		}
	}
}

func TestUnsupportedFieldIsNamed(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantField  string
		wantDetail string
	}{
		{
			name:       "stateful previous_response_id",
			body:       `{"model":"m1","previous_response_id":"r1","input":"hi"}`,
			wantField:  "previous_response_id",
			wantDetail: "previous_response_id",
		},
		{
			name:       "include value",
			body:       `{"model":"m1","include":["reasoning.summary_text"],"input":"hi"}`,
			wantField:  "include",
			wantDetail: "include",
		},
		{
			name:       "input item reference",
			body:       `{"model":"m1","input":[{"type":"item_reference","id":"private-item"}]}`,
			wantField:  "item_reference",
			wantDetail: "item_reference",
		},
		{
			name:       "hosted input item type",
			body:       `{"model":"m1","input":[{"type":"web_search_call_private","id":"private-item"}]}`,
			wantField:  "input",
			wantDetail: "input",
		},
		{
			name:       "hosted tool",
			body:       `{"model":"m1","input":"hi","tools":[{"type":"web_search_private"}]}`,
			wantField:  "tools",
			wantDetail: "tools",
		},
		{
			name:       "unknown field is not echoed",
			body:       `{"model":"m1","input":"hi","private-extension":true}`,
			wantField:  "",
			wantDetail: "unknown field",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := DecodeRequest(OpenAIResponses, []byte(tc.body), RequestOptions{})
			if err == nil {
				t.Fatal("request accepted")
			}
			conversion, ok := err.(*Error)
			if !ok || conversion.Code != CodeUnsupported {
				t.Fatalf("error = %v, want an unsupported conversion error", err)
			}
			if !conversion.UnsupportedField {
				t.Fatalf("error is not field-shaped: %+v", conversion)
			}
			if conversion.Field != tc.wantField {
				t.Fatalf("field = %q, want %q", conversion.Field, tc.wantField)
			}
			if !strings.Contains(conversion.Detail, tc.wantDetail) {
				t.Fatalf("detail = %q, want it to name %q", conversion.Detail, tc.wantDetail)
			}
			if tc.wantField == "" && strings.Contains(conversion.Detail, "private-extension") {
				t.Fatalf("detail echoed the client key: %q", conversion.Detail)
			}
		})
	}
}
