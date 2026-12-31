package decisions

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

func conversationOptions(hardCap int64) ConversationOptions {
	return ConversationOptions{
		Model:              "wire",
		Stream:             false,
		Strict:             true,
		ChatReasoningField: "",
		HardCap:            hardCap,
	}
}

func TestConversationRequestReturnsBorrowedBodyAndReleasesIdempotently(t *testing.T) {
	body := []byte(`{"model":"build","messages":[{"role":"user","content":"hi"}]}`)
	result, err := ConvertRequest(protocol.OpenAIChat, protocol.OpenAIResponses, body, conversationOptions(1<<20), nil)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(result.Body, &decoded); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if decoded["model"] != "wire" {
		t.Fatalf("model = %v", decoded["model"])
	}
	result.Release()
	result.Release()
	if result.Body != nil {
		t.Fatal("release kept the body view")
	}
}

func TestConversationRequestKeepsSafeFieldShapedRefusal(t *testing.T) {
	body := []byte(`{"model":"build","messages":[{"role":"user","content":"hi"}],"max_output_tokens":5}`)
	_, err := ConvertRequest(protocol.OpenAIChat, protocol.OpenAIResponses, body, conversationOptions(1<<20), nil)
	var failure *ConversationError
	if !errors.As(err, &failure) {
		t.Fatalf("error = %v", err)
	}
	if failure.Code != ConversationCodeUnsupportedFeature || !failure.FieldShaped {
		t.Fatalf("failure = %+v", failure)
	}
	if failure.Field != "max_output_tokens" {
		t.Fatalf("field = %q", failure.Field)
	}
}

func TestConversationRequestRejectsAnOverCapBodyBeforeBorrowing(t *testing.T) {
	body := []byte(`{"model":"build","messages":[{"role":"user","content":"hi"}]}`)
	options := conversationOptions(int64(len(body) - 1))
	_, err := ConvertRequest(protocol.OpenAIChat, protocol.OpenAIResponses, body, options, nil)
	if !errors.Is(err, ErrConversationTooLarge) {
		t.Fatalf("error = %v, want conversation too-large", err)
	}
	if errors.Is(err, ErrTooLarge) {
		t.Fatal("conversation overflow must not reuse the 32 MiB decision error")
	}
}

func TestConversationRequestAcceptsTheEffectiveCapBoundaries(t *testing.T) {
	body := []byte(`{"model":"build","messages":[{"role":"user","content":"hi"}]}`)
	// The same effective cap bounds the input body and the serialized output.
	probe, err := ConvertRequest(protocol.OpenAIChat, protocol.OpenAIResponses, body, conversationOptions(ConversationMaxIOBytes), nil)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	outputLen := int64(len(probe.Body))
	probe.Release()
	exact := int64(len(body))
	if outputLen > exact {
		exact = outputLen
	}
	// Both the body and the output exactly at the effective cap are accepted;
	// one byte less rejects as the typed conversation overflow.
	if _, err := ConvertRequest(protocol.OpenAIChat, protocol.OpenAIResponses, body, conversationOptions(exact), nil); err != nil {
		t.Fatalf("body and output at the cap: %v", err)
	}
	if _, err := ConvertRequest(protocol.OpenAIChat, protocol.OpenAIResponses, body, conversationOptions(exact-1), nil); !errors.Is(err, ErrConversationTooLarge) {
		t.Fatalf("one byte over the cap: %v", err)
	}
	// The cap itself must stay within the documented 512 MiB ceiling.
	if _, err := ConvertRequest(protocol.OpenAIChat, protocol.OpenAIResponses, body, conversationOptions(ConversationMaxIOBytes+1), nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("cap over the ceiling: %v", err)
	}
}

func TestConversationRequestBoundsOptionsIndependently(t *testing.T) {
	body := []byte(`{"model":"build","messages":[{"role":"user","content":"hi"}]}`)
	options := conversationOptions(int64(len(body)))
	options.Model = strings.Repeat("m", conversationMaxOptionsBytes)
	if _, err := ConvertRequest(protocol.OpenAIChat, protocol.OpenAIResponses, body, options, nil); !errors.Is(err, ErrConversationTooLarge) {
		t.Fatalf("oversized options: %v", err)
	}
}

func TestConversationSizeCheckIsIndependentNotAggregate(t *testing.T) {
	// Neither the body, options nor carry may be charged against each other.
	if err := conversationPartsWithin(ConversationMaxIOBytes, conversationMaxOptionsBytes, conversationMaxCarryBytes); err != nil {
		t.Fatalf("each part at its own bound was rejected: %v", err)
	}
	if err := conversationPartsWithin(ConversationMaxIOBytes+1, 1, 1); !errors.Is(err, ErrConversationTooLarge) {
		t.Fatalf("body over its bound: %v", err)
	}
	if err := conversationPartsWithin(1, conversationMaxOptionsBytes+1, 1); !errors.Is(err, ErrConversationTooLarge) {
		t.Fatalf("options over their bound: %v", err)
	}
	if err := conversationPartsWithin(1, 1, conversationMaxCarryBytes+1); !errors.Is(err, ErrConversationTooLarge) {
		t.Fatalf("carry over its bound: %v", err)
	}
}

func TestConversationSerializedOverflowKeepsCompletedRestoreLosses(t *testing.T) {
	body := []byte(`{"model":"build","messages":[{"role":"user","content":"start"},` +
		`{"role":"assistant","content":"visible","tool_calls":[{"id":"rep_a","type":"function","function":{"name":"look","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"rep_a","content":"ok"}]}`)
	// The admitted body exactly fills the caller's cap. The foreign record
	// completes its restore (recording thinking_signature) and the target body
	// that now carries that summary exceeds the same cap during serialization.
	carry := []CarryRecord{{
		Replacement: "rep_a", Round: "r1", BeforeCall: 0, Sealed: false,
		Items: []CarryItem{{ID: "rs_a", Summary: strings.Repeat("s", 512), Ciphertext: "cipherA"}},
	}}
	result, err := ConvertRequest(protocol.OpenAIChat, protocol.Ollama, body, conversationOptions(int64(len(body))), carry)
	if result != nil {
		result.Release()
		t.Fatal("serialized overflow returned a sendable body")
	}
	if !errors.Is(err, ErrConversationTooLarge) {
		t.Fatalf("overflow error = %v, want conversation too-large", err)
	}
	if errors.Is(err, ErrTooLarge) {
		t.Fatal("conversation overflow must not reuse the 32 MiB decision error")
	}
	var failure *ConversationError
	if !errors.As(err, &failure) || failure.Code != ConversationCodeTooLarge {
		t.Fatalf("overflow failure = %#v", failure)
	}
	if want := []string{protocol.LossThinkingSignature}; !reflect.DeepEqual(ConversationLosses(err), want) {
		t.Fatalf("completed restore losses = %v, want %v", ConversationLosses(err), want)
	}
}

// TestConversationAliasTableOverflowIsConversationTooLarge covers the FFI
// publication path when the Rust conversion built more alias bytes than the
// fixed 1 MiB table allows. The export must publish the typed conversation
// TOO_LARGE outcome without body, field, names or sentinel count instead of a
// 200 body whose null names pair the Go decoder would reject as invalid.
func TestConversationAliasTableOverflowIsConversationTooLarge(t *testing.T) {
	suffix := strings.Repeat("a", 82)
	var body strings.Builder
	body.WriteString(`{"model":"wire","max_tokens":64,"tools":[`)
	for i := 0; i < 5141; i++ {
		if i > 0 {
			body.WriteByte(',')
		}
		name := fmt.Sprintf("%046d%s", i, suffix)
		body.WriteString(fmt.Sprintf(`{"name":"%s","input_schema":{"type":"object"}}`, name))
	}
	body.WriteString(`],"messages":[{"role":"user","content":"Synthetic question."}]}`)
	result, err := ConvertRequest(protocol.AnthropicMessages, protocol.OpenAIChat, []byte(body.String()), conversationOptions(8<<20), nil)
	if result != nil {
		result.Release()
		t.Fatal("alias table overflow returned a sendable body")
	}
	if !errors.Is(err, ErrConversationTooLarge) {
		t.Fatalf("overflow error = %v, want conversation too-large", err)
	}
	if errors.Is(err, ErrTooLarge) {
		t.Fatal("alias table overflow must not reuse the 32 MiB decision error")
	}
	var failure *ConversationError
	if !errors.As(err, &failure) || failure.Code != ConversationCodeTooLarge {
		t.Fatalf("overflow failure = %#v", err)
	}
}

// TestConversationRequestReturnsTheConversionToolNames covers the additive v2
// bridge: the alias table is the one the Rust conversion built, including when
// the namespace tool type is spelled with a JSON escape. A byte pre-scan would
// miss the escaped value; decoding the conversion result must not.
func TestConversationRequestReturnsTheConversionToolNames(t *testing.T) {
	body := []byte(`{"model":"build","input":[{"type":"function_call","call_id":"call_a","namespace":"synthetic_namespace","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"call_a","output":"ok"}],"tools":[{"type":"namespac\u0065","name":"synthetic_namespace","description":"Synthetic namespace.","tools":[{"type":"function","name":"lookup","description":"Look up a synthetic record.","parameters":{"type":"object","properties":{"id":{"type":"string"}}}}]}]}`)
	result, err := ConvertRequest(protocol.OpenAIResponses, protocol.OpenAIChat, body, conversationOptions(1<<20), nil)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	defer result.Release()
	if result.ToolNames == nil || result.ToolNames.Len() != 1 {
		t.Fatalf("tool names = %#v, want one entry", result.ToolNames)
	}
	namespace, name, ok := result.ToolNames.Restore("synthetic_namespace__lookup")
	if !ok || namespace != "synthetic_namespace" || name != "lookup" {
		t.Fatalf("restore = %q/%q/%v", namespace, name, ok)
	}
	var converted struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(result.Body, &converted); err != nil {
		t.Fatalf("converted body: %v", err)
	}
	if len(converted.Tools) != 1 || converted.Tools[0].Function.Name != "synthetic_namespace__lookup" {
		t.Fatalf("converted tools = %+v", converted.Tools)
	}
	// A second conversion is an independent attempt map, not shared state.
	other, err := ConvertRequest(protocol.OpenAIChat, protocol.OpenAIResponses, []byte(`{"model":"build","messages":[{"role":"user","content":"hi"}]}`), conversationOptions(1<<20), nil)
	if err != nil {
		t.Fatalf("plain convert: %v", err)
	}
	defer other.Release()
	if other.ToolNames != nil {
		t.Fatalf("plain conversion carried tool names: %#v", other.ToolNames)
	}
}

// TestConversationRequestReturnsExactLossCounts pins the additive v2 count
// fields: two dropped prompt_cache_options members remain two occurrences of
// one distinct category, not a boolean or a byte count.
func TestConversationRequestReturnsExactLossCounts(t *testing.T) {
	body := []byte(`{"model":"build","input":"Synthetic question.","prompt_cache_options":{"mode":"explicit","ttl":"30m"}}`)
	options := conversationOptions(1 << 20)
	options.DefaultMaxTokens = func() *int64 { value := int64(4096); return &value }()
	result, err := ConvertRequest(protocol.OpenAIResponses, protocol.AnthropicMessages, body, options, nil)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	defer result.Release()
	if result.LossCounts.PromptCacheOptions != 2 {
		t.Fatalf("prompt cache option count = %d, want 2", result.LossCounts.PromptCacheOptions)
	}
	if result.LossCounts.Total() != 2 {
		t.Fatalf("total loss count = %d", result.LossCounts.Total())
	}
	found := false
	for _, label := range result.Losses {
		if label == protocol.LossPromptCacheOptions {
			found = true
		}
	}
	if !found {
		t.Fatalf("loss labels = %v, want %s", result.Losses, protocol.LossPromptCacheOptions)
	}
	// The common unaffected path carries the zero value, not a map or a slice.
	plain, err := ConvertRequest(protocol.OpenAIChat, protocol.OpenAIResponses, []byte(`{"model":"build","messages":[{"role":"user","content":"hi"}]}`), conversationOptions(1<<20), nil)
	if err != nil {
		t.Fatalf("plain convert: %v", err)
	}
	defer plain.Release()
	if plain.LossCounts != (ConversationLossCounts{}) || plain.Losses != nil {
		t.Fatalf("plain losses = %+v/%v", plain.LossCounts, plain.Losses)
	}
}

// TestConversationCustomToolKindSurvivesTheAliasTable covers CX1's type
// metadata on the FFI boundary: a Responses custom tool is recorded as custom,
// so the non-stream response encoder can return custom_tool_call instead of a
// function_call. The format is a counted hint loss, not a value.
func TestConversationCustomToolKindSurvivesTheAliasTable(t *testing.T) {
	body := []byte(`{"model":"build","input":"Synthetic question.","tools":[{"type":"custom","name":"synthetic_custom","description":"Synthetic custom tool.","format":{"type":"grammar","syntax":"lark","definition":"start: /[a-z]+/"}}]}`)
	result, err := ConvertRequest(protocol.OpenAIResponses, protocol.OpenAIChat, body, conversationOptions(1<<20), nil)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	defer result.Release()
	if result.ToolNames == nil || result.ToolNames.Len() != 1 {
		t.Fatalf("tool names = %#v, want one entry", result.ToolNames)
	}
	entries := result.ToolNames.Entries()
	if entries[0].Alias != "synthetic_custom" || entries[0].Namespace != "" ||
		entries[0].Name != "synthetic_custom" || !entries[0].Custom {
		t.Fatalf("custom tool entry = %+v", entries[0])
	}
	if result.LossCounts.HintField != 1 || result.LossCounts.Total() != 1 {
		t.Fatalf("custom format losses = %+v", result.LossCounts)
	}
	if !strings.Contains(string(result.Body), `"name":"synthetic_custom"`) ||
		!strings.Contains(string(result.Body), `"required":["input"]`) {
		t.Fatalf("converted custom tool = %s", result.Body)
	}

	chat := []byte(`{"id":"chatcmpl_1","object":"chat.completion","created":1,"model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_custom","type":"function","function":{"name":"synthetic_custom","arguments":"{\"input\":\"free form\"}"}}]},"finish_reason":"tool_calls"}]}`)
	events, err := DecodeResponseEvents(protocol.OpenAIChat, chat)
	if err != nil {
		t.Fatalf("decode chat response: %v", err)
	}
	encoded, err := EncodeResponseEventsWithToolNames(protocol.OpenAIResponses, events, result.ToolNames)
	if err != nil {
		t.Fatalf("encode responses: %v", err)
	}
	if !strings.Contains(string(encoded), `"type":"custom_tool_call"`) ||
		!strings.Contains(string(encoded), `"input":"free form"`) ||
		strings.Contains(string(encoded), `"type":"function_call"`) {
		t.Fatalf("encoded custom response = %s", encoded)
	}
}
