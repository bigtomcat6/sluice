package decisions

import (
	"encoding/json"
	"errors"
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
