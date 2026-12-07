package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/reasoningcarry"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

// These tests run the ordinary nativeNonStream policy with the linked Rust
// response event codec injected through the existing seam. They are not a
// production switch: the untouched factory still resolves to the Go oracle.
// Known Rust gaps (recovery evidence and Ollama's clock) are asserted
// explicitly rather than normalized into parity claims.

func rustResponseObserver() (*[]string, nativeRustObserver) {
	var operations []string
	return &operations, func(operation, source, target string) {
		operations = append(operations, operation+" "+source+"->"+target)
	}
}

func rustResponseFactory(observe nativeRustObserver) func(*relayRun) nativeResponseCodec {
	return func(r *relayRun) nativeResponseCodec {
		return rustNativeResponseCodec{upstream: r.upstreamID, client: r.clientID, observe: observe}
	}
}

// frozenGoResponseFactory explicitly selects the frozen Go oracle. These tests
// compare that oracle with the Rust candidate, so the case that must run Go may
// not inherit the build-tag trial factory selected by native_response_rust_trial.go.
func frozenGoResponseFactory(r *relayRun) nativeResponseCodec {
	return goNativeResponseCodec{upstream: r.upstreamID, client: r.clientID, classifier: r.classifier}
}

func rustResponseGeneratedID(t *testing.T, value, prefix string) string {
	t.Helper()
	suffix := strings.TrimPrefix(value, prefix)
	if suffix == value || len(suffix) != 24 {
		t.Fatalf("generated identity %q does not have prefix %q plus 24 hex digits", value, prefix)
	}
	for _, char := range suffix {
		if !strings.ContainsRune("0123456789abcdef", char) {
			t.Fatalf("generated identity %q is not lowercase 24-digit hex", value)
		}
	}
	return value
}

func rustResponseDecode(t *testing.T, id protocol.ID, body []byte) *protocol.Response {
	t.Helper()
	response, _, err := protocol.DecodeResponse(id, body, protocol.ResponseOptions{Strict: true})
	if err != nil {
		t.Fatalf("decode %s client response: %v\n%s", id, err, body)
	}
	return response
}

func TestRustNativeResponseAdapterPreservesResponsesParts(t *testing.T) {
	const body = `{
		"id":"resp_source","object":"response","created_at":1,"status":"completed","model":"synthetic-model",
		"input_transformations":[{"id":"private","reason":"turn_boundary"}],
		"output":[
			{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"sealed"},
			{"type":"message","id":"msg_1","status":"completed","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"alpha","annotations":[]}]},
			{"type":"message","id":"msg_2","status":"completed","role":"assistant","phase":null,"content":[{"type":"output_text","text":"beta","annotations":[]}]},
			{"type":"function_call","id":"fc_1","call_id":"call_1","name":"look","arguments":"{\"city\":\"A\"}","status":"completed"}
		],
		"usage":{"input_tokens":4,"output_tokens":2}
	}`
	operations, observe := rustResponseObserver()
	codec := rustNativeResponseCodec{upstream: protocol.OpenAIResponses, client: protocol.OpenAIResponses, observe: observe}
	decoded, err := codec.Decode([]byte(body))
	if err != nil {
		t.Fatalf("Rust decode: %v", err)
	}
	response := decoded.Response
	if response.ID != "resp_source" || response.Model != "synthetic-model" || response.Finish != protocol.FinishToolCalls {
		t.Fatalf("facts = id %q model %q finish %q", response.ID, response.Model, response.Finish)
	}
	if !reflect.DeepEqual(response.InputTransformations, []string{"turn_boundary"}) {
		t.Fatalf("transformations = %v", response.InputTransformations)
	}
	if decoded.Facts.CleanedResponses == nil || bytes.Contains(decoded.Facts.CleanedResponses, []byte("input_transformations")) {
		t.Fatalf("cleaned Responses bypass was not carried: %s", decoded.Facts.CleanedResponses)
	}
	if len(response.Parts) != 4 {
		t.Fatalf("parts = %d, want four in source order", len(response.Parts))
	}
	if part := response.Parts[0]; part.Kind != protocol.PartThinking || part.ID != "rs_1" ||
		part.Text != "plan" || part.Opaque != "sealed" || part.Origin != protocol.OpenAIResponses {
		t.Fatalf("reasoning part = %+v", part)
	}
	if part := response.Parts[1]; part.Kind != protocol.PartText || part.ID != "msg_1" ||
		part.Text != "alpha" || !part.HasPhase || part.Phase != "commentary" || part.PhaseNull {
		t.Fatalf("first message part = %+v", part)
	}
	if part := response.Parts[2]; part.Kind != protocol.PartText || part.ID != "msg_2" ||
		part.Text != "beta" || !part.HasPhase || !part.PhaseNull {
		t.Fatalf("second message part = %+v", part)
	}
	if part := response.Parts[3]; part.Kind != protocol.PartToolCall || part.ID != "call_1" ||
		part.Name != "look" || part.ArgsText != `{"city":"A"}` || string(part.Args) != `{"city":"A"}` {
		t.Fatalf("tool part = %+v", part)
	}

	encoded, err := codec.Encode(decoded)
	if err != nil {
		t.Fatalf("Rust encode: %v", err)
	}
	if bytes.Contains(encoded, []byte("input_transformations")) || bytes.Contains(encoded, []byte("private")) {
		t.Fatalf("private diagnostics were re-emitted: %s", encoded)
	}
	var document struct {
		ID     string `json:"id"`
		Output []struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Encrypted string `json:"encrypted_content"`
			Phase     any    `json:"phase"`
			Content   []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(encoded, &document); err != nil {
		t.Fatalf("decode encoded response: %v", err)
	}
	if len(document.Output) != 4 {
		t.Fatalf("encoded envelope = %+v", document)
	}
	rustResponseGeneratedID(t, document.ID, "resp_")
	if document.ID == "resp_source" {
		t.Fatalf("source envelope identity was reused: %q", document.ID)
	}
	if got := document.Output[0]; got.Type != "reasoning" || got.ID != "rs_1" || got.Encrypted != "sealed" {
		t.Fatalf("encoded reasoning = %+v", got)
	}
	firstMessage := rustResponseGeneratedID(t, document.Output[1].ID, "msg_")
	secondMessage := rustResponseGeneratedID(t, document.Output[2].ID, "msg_")
	if firstMessage == secondMessage || firstMessage == "msg_1" || secondMessage == "msg_2" {
		t.Fatalf("message identities were reused: %q %q", firstMessage, secondMessage)
	}
	if got := document.Output[1]; got.Type != "message" || got.Phase != "commentary" ||
		len(got.Content) != 1 || got.Content[0].Text != "alpha" {
		t.Fatalf("encoded first message = %+v", got)
	}
	if got := document.Output[2]; got.Type != "message" || len(got.Content) != 1 || got.Content[0].Text != "beta" {
		t.Fatalf("encoded second message = %+v", got)
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(encoded, &envelope) != nil {
		t.Fatal("encoded response is not an object")
	}
	var output []map[string]json.RawMessage
	if json.Unmarshal(envelope["output"], &output) != nil || len(output) != 4 {
		t.Fatal("encoded output is not the expected array")
	}
	if raw, ok := output[2]["phase"]; !ok || !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		t.Fatalf("explicit null phase was not preserved: %s", raw)
	}
	if _, ok := output[1]["phase"]; !ok {
		t.Fatalf("value phase was not preserved: %s", output[1])
	}
	if got := document.Output[3]; got.Type != "function_call" || got.CallID != "call_1" ||
		got.Name != "look" || got.Arguments != `{"city":"A"}` {
		t.Fatalf("encoded tool call = %+v", got)
	} else {
		rustResponseGeneratedID(t, got.ID, "fc_")
	}
	if len(*operations) != 2 ||
		(*operations)[0] != "response-events-decode openai-responses->openai-responses" ||
		(*operations)[1] != "response-events-encode openai-responses->openai-responses" {
		t.Fatalf("candidate operations = %v", *operations)
	}
}

func TestRustNativeResponseRelayGeneratesFreshToolIDsPerCandidate(t *testing.T) {
	const body = `{
		"id":"chat_missing","model":"synthetic-model",
		"choices":[{"index":0,"message":{
			"role":"assistant","content":null,
			"tool_calls":[{"id":"","type":"function",
				"function":{"name":"lookup","arguments":"{}"}}]
		},"finish_reason":"tool_calls"}]
	}`
	responseSeamWithFactory(t, rustResponseFactory(nil))
	firstResult, firstWire, err := responseSeamRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, []byte(body), nil)
	if err != nil || firstResult.TerminalState != TerminalCompleted || !firstResult.BusinessSuccess {
		t.Fatalf("first candidate result=%+v err=%v", firstResult, err)
	}
	secondResult, secondWire, err := responseSeamRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, []byte(body), nil)
	if err != nil || secondResult.TerminalState != TerminalCompleted || !secondResult.BusinessSuccess {
		t.Fatalf("second candidate result=%+v err=%v", secondResult, err)
	}
	first := rustResponseDecode(t, protocol.AnthropicMessages, firstWire)
	second := rustResponseDecode(t, protocol.AnthropicMessages, secondWire)
	if len(first.Parts) != 1 || first.Parts[0].Kind != protocol.PartToolCall ||
		len(second.Parts) != 1 || second.Parts[0].Kind != protocol.PartToolCall {
		t.Fatalf("candidate parts are not one tool call: first=%+v second=%+v", first.Parts, second.Parts)
	}
	firstEnvelope := rustResponseGeneratedID(t, first.ID, "msg_")
	secondEnvelope := rustResponseGeneratedID(t, second.ID, "msg_")
	if firstEnvelope == secondEnvelope {
		t.Fatalf("independent candidate relays reused generated envelope id %q", firstEnvelope)
	}
	firstID := rustResponseGeneratedID(t, first.Parts[0].ID, "call_")
	secondID := rustResponseGeneratedID(t, second.Parts[0].ID, "call_")
	if firstID == secondID {
		t.Fatalf("independent candidate relays reused generated tool id %q", firstID)
	}
}

// A source identity that already has the target's generated shape is still a
// source identity: encode regenerates the envelope and Responses message item
// IDs, while the semantic tool-call ID passes through exactly. The Go oracle
// establishes the same policy.
func TestRustNativeResponseAdapterRegeneratesGoShapedSourceIDs(t *testing.T) {
	const (
		sourceID        = "resp_0123456789abcdef01234567"
		sourceMessageID = "msg_0123456789abcdef01234567"
		semanticCallID  = "call_0123456789abcdef01234567"
		body            = `{
			"id":"` + sourceID + `","object":"response","status":"completed","model":"synthetic-model",
			"output":[
				{"type":"message","id":"` + sourceMessageID + `","status":"completed","role":"assistant",
				 "content":[{"type":"output_text","text":"answer","annotations":[]}]},
				{"type":"function_call","id":"fc_0123456789abcdef01234567",
				 "call_id":"` + semanticCallID + `","name":"lookup","arguments":"{}","status":"completed"}
			]
		}`
	)
	check := func(name string, wire []byte) {
		t.Helper()
		var document struct {
			ID     string `json:"id"`
			Output []struct {
				Type   string `json:"type"`
				ID     string `json:"id"`
				CallID string `json:"call_id"`
			} `json:"output"`
		}
		if err := json.Unmarshal(wire, &document); err != nil {
			t.Fatalf("%s client response is not JSON: %v", name, err)
		}
		rustResponseGeneratedID(t, document.ID, "resp_")
		if document.ID == sourceID {
			t.Fatalf("%s reused the source envelope identity %q", name, document.ID)
		}
		var messageID, callID string
		for _, item := range document.Output {
			switch item.Type {
			case "message":
				messageID = item.ID
			case "function_call":
				callID = item.CallID
			}
		}
		rustResponseGeneratedID(t, messageID, "msg_")
		if messageID == sourceMessageID {
			t.Fatalf("%s reused the source message identity %q", name, messageID)
		}
		if callID != semanticCallID {
			t.Fatalf("%s tool id = %q, want preserved %q", name, callID, semanticCallID)
		}
	}

	goSource, _, err := protocol.DecodeResponse(protocol.OpenAIResponses, []byte(body), protocol.ResponseOptions{Strict: true})
	if err != nil {
		t.Fatalf("Go decode: %v", err)
	}
	goWire, _, err := protocol.EncodeResponse(protocol.OpenAIResponses, goSource, protocol.ResponseOptions{Strict: true})
	if err != nil {
		t.Fatalf("Go encode: %v", err)
	}
	check("Go oracle", goWire)

	codec := rustNativeResponseCodec{upstream: protocol.OpenAIResponses, client: protocol.OpenAIResponses}
	decoded, err := codec.Decode([]byte(body))
	if err != nil {
		t.Fatalf("Rust decode: %v", err)
	}
	rustWire, err := codec.Encode(decoded)
	if err != nil {
		t.Fatalf("Rust encode: %v", err)
	}
	check("Rust candidate", rustWire)
}

func TestRustNativeResponseRelaySupportedDifferential(t *testing.T) {
	body := nativeResponseBody(t, protocol.OpenAIChat, &protocol.Response{
		ID:    "chat_source",
		Model: "synthetic-model",
		Parts: []protocol.Part{
			{Kind: protocol.PartText, Text: "alpha"},
			{Kind: protocol.PartToolCall, ID: "call_1", Name: "lookup", Args: json.RawMessage(`{"city":"A"}`)},
		},
		Finish: protocol.FinishToolCalls,
		Usage: protocol.Usage{
			InputTokens:  nativeInt64(7),
			CachedTokens: nativeInt64(2),
			OutputTokens: nativeInt64(3),
		},
	})
	operations, observe := rustResponseObserver()
	responseSeamWithFactory(t, frozenGoResponseFactory)
	baseline, baselineWire, err := responseSeamRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, body, nil)
	if err != nil || baseline.TerminalState != TerminalCompleted || !baseline.BusinessSuccess {
		t.Fatalf("baseline result=%+v err=%v", baseline, err)
	}
	if len(*operations) != 0 {
		t.Fatalf("Go oracle emitted a Rust candidate marker: %v", *operations)
	}

	responseSeamWithFactory(t, rustResponseFactory(observe))
	candidate, candidateWire, err := responseSeamRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, body, nil)
	if err != nil || candidate.TerminalState != TerminalCompleted || !candidate.BusinessSuccess {
		t.Fatalf("candidate result=%+v err=%v", candidate, err)
	}
	if len(*operations) != 2 ||
		(*operations)[0] != "response-events-decode openai-chat->anthropic-messages" ||
		(*operations)[1] != "response-events-encode openai-chat->anthropic-messages" {
		t.Fatalf("candidate operations = %v", *operations)
	}

	baselineResponse := rustResponseDecode(t, protocol.AnthropicMessages, baselineWire)
	candidateResponse := rustResponseDecode(t, protocol.AnthropicMessages, candidateWire)
	// Both backends generate a fresh Messages envelope identity. The values are
	// opaque, but both use Go's target prefix and 24-digit hex shape and never
	// reuse the Chat source identity.
	baselineID := rustResponseGeneratedID(t, baselineResponse.ID, "msg_")
	candidateID := rustResponseGeneratedID(t, candidateResponse.ID, "msg_")
	if baselineID == candidateID {
		t.Fatalf("generated envelope IDs collided: %q", baselineID)
	}
	if baselineResponse.ID == "chat_source" || candidateResponse.ID == "chat_source" {
		t.Fatalf("source envelope identity was reused: baseline=%q candidate=%q", baselineResponse.ID, candidateResponse.ID)
	}
	if candidateResponse.Model != baselineResponse.Model ||
		candidateResponse.Finish != baselineResponse.Finish ||
		candidateResponse.StopSequence != baselineResponse.StopSequence {
		t.Fatalf("client facts differ: baseline=%+v candidate=%+v", baselineResponse, candidateResponse)
	}
	if !reflect.DeepEqual(candidateResponse.Usage, baselineResponse.Usage) {
		t.Fatalf("client usage differs: baseline=%+v candidate=%+v", baselineResponse.Usage, candidateResponse.Usage)
	}
	if !reflect.DeepEqual(candidateResponse.Parts, baselineResponse.Parts) {
		t.Fatalf("client parts differ:\nbaseline=%+v\ncandidate=%+v", baselineResponse.Parts, candidateResponse.Parts)
	}

	if baseline.Usage == nil || candidate.Usage == nil || !reflect.DeepEqual(*baseline.Usage, *candidate.Usage) {
		t.Fatalf("result usage differs: baseline=%+v candidate=%+v", baseline.Usage, candidate.Usage)
	}
	if baseline.ResponseModel == nil || candidate.ResponseModel == nil ||
		!reflect.DeepEqual(*baseline.ResponseModel, *candidate.ResponseModel) {
		t.Fatalf("model observation differs: baseline=%+v candidate=%+v", baseline.ResponseModel, candidate.ResponseModel)
	}
	if baseline.FinishReason == nil || candidate.FinishReason == nil || *baseline.FinishReason != *candidate.FinishReason {
		t.Fatalf("finish observation differs: baseline=%v candidate=%v", baseline.FinishReason, candidate.FinishReason)
	}
	if baseline.CommitState != candidate.CommitState {
		t.Fatalf("commit state differs: baseline=%+v candidate=%+v", baseline, candidate)
	}
	// The Rust facts carry no classifier success coverage. This is a concrete
	// non-client gap, not hidden parity: recovery is left unrecorded.
	if baseline.Recovery.Candidate == 0 {
		t.Fatal("baseline success did not prove candidate recovery")
	}
	if candidate.Recovery != (upstream.RecoveryEvidence{}) {
		t.Fatalf("candidate synthesized recovery evidence: %+v", candidate.Recovery)
	}
}

func TestRustNativeResponseRelayUsageAndModelParity(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		state usage.UsageState
	}{
		{
			name:  "complete",
			body:  `{"id":"chat_1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":2}}}`,
			state: usage.UsageComplete,
		},
		{
			name:  "partial",
			body:  `{"id":"chat_1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`,
			state: usage.UsagePartial,
		},
		{
			name:  "invalid",
			body:  `{"id":"chat_1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":"bad","completion_tokens":2}}`,
			state: usage.UsageInvalid,
		},
		{
			name:  "missing",
			body:  `{"id":"chat_1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`,
			state: usage.UsageMissing,
		},
		{
			name:  "reasoning without output",
			body:  `{"id":"chat_1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"completion_tokens_details":{"reasoning_tokens":1}}}`,
			state: usage.UsageMissing,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			responseSeamWithFactory(t, frozenGoResponseFactory)
			baseline, _, err := responseSeamRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, body, nil)
			if err != nil || baseline.TerminalState != TerminalCompleted {
				t.Fatalf("baseline result=%+v err=%v", baseline, err)
			}
			operations, observe := rustResponseObserver()
			responseSeamWithFactory(t, rustResponseFactory(observe))
			candidate, _, err := responseSeamRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, body, nil)
			if err != nil || candidate.TerminalState != TerminalCompleted {
				t.Fatalf("candidate result=%+v err=%v", candidate, err)
			}
			if baseline.Usage == nil || candidate.Usage == nil || baseline.Usage.State != tc.state || candidate.Usage.State != tc.state {
				t.Fatalf("usage baseline=%+v candidate=%+v, want %s", baseline.Usage, candidate.Usage, tc.state)
			}
			if !reflect.DeepEqual(*baseline.Usage, *candidate.Usage) {
				t.Fatalf("normalized usage differs: baseline=%+v candidate=%+v", *baseline.Usage, *candidate.Usage)
			}
			if baseline.ResponseModel == nil || candidate.ResponseModel == nil ||
				!reflect.DeepEqual(*baseline.ResponseModel, *candidate.ResponseModel) {
				t.Fatalf("model observation differs: baseline=%+v candidate=%+v", baseline.ResponseModel, candidate.ResponseModel)
			}
			if len(*operations) != 2 {
				t.Fatalf("candidate operations = %v", *operations)
			}
		})
	}
}

func TestRustNativeResponseRelayInvalidModelObservation(t *testing.T) {
	body := []byte(`{"id":"chat_1","model":"bad\nmodel","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	responseSeamWithFactory(t, frozenGoResponseFactory)
	baseline, _, err := responseSeamRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, body, nil)
	if err != nil || baseline.TerminalState != TerminalCompleted {
		t.Fatalf("baseline result=%+v err=%v", baseline, err)
	}
	operations, observe := rustResponseObserver()
	responseSeamWithFactory(t, rustResponseFactory(observe))
	candidate, _, err := responseSeamRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, body, nil)
	if err != nil || candidate.TerminalState != TerminalCompleted {
		t.Fatalf("candidate result=%+v err=%v", candidate, err)
	}
	if len(*operations) != 2 {
		t.Fatalf("candidate operations = %v", *operations)
	}
	if baseline.ResponseModel == nil || candidate.ResponseModel == nil ||
		!baseline.ResponseModel.Invalid || !candidate.ResponseModel.Invalid ||
		candidate.ResponseModel.ReturnedModel != "" || candidate.ResponseModel.ConflictingModel != "" {
		t.Fatalf("invalid model observation baseline=%+v candidate=%+v", baseline.ResponseModel, candidate.ResponseModel)
	}
}

func TestRustNativeResponseRelayPrivacyRestoration(t *testing.T) {
	const value = "RUST_RESPONSE_PRIVACY_VALUE_5c21"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	args, err := json.Marshal(map[string]string{"city": replacement})
	if err != nil {
		t.Fatal(err)
	}
	body := nativeResponseBody(t, protocol.OpenAIResponses, &protocol.Response{
		ID:    "resp_privacy",
		Model: "synthetic-model",
		Parts: []protocol.Part{
			{Kind: protocol.PartThinking, ID: "rs_privacy", Text: "plan " + replacement, Opaque: "sealed_privacy", Origin: protocol.OpenAIResponses},
			{Kind: protocol.PartText, ID: "msg_privacy", Text: "answer " + replacement},
			{Kind: protocol.PartToolCall, ID: "call_privacy", Name: "lookup", Args: args},
		},
		Finish: protocol.FinishToolCalls,
	})
	operations, observe := rustResponseObserver()
	responseSeamWithFactory(t, rustResponseFactory(observe))
	result, wire, err := responseSeamRelay(t, protocol.OpenAIResponses, protocol.OpenAIResponses, body, func(options *RelayOptions) {
		options.PrivacyRestorer = fixture.restorer
	})
	if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
		t.Fatalf("candidate result=%+v err=%v", result, err)
	}
	if len(*operations) != 2 {
		t.Fatalf("candidate operations = %v", *operations)
	}
	decoded := rustResponseDecode(t, protocol.OpenAIResponses, wire)
	if got := nativeResponseText(decoded); got != "answer "+value {
		t.Fatalf("restored text = %q", got)
	}
	if len(decoded.Parts) != 3 || decoded.Parts[0].Kind != protocol.PartThinking ||
		decoded.Parts[0].Text != "plan "+value || decoded.Parts[0].Opaque != "sealed_privacy" ||
		decoded.Parts[1].Kind != protocol.PartText ||
		decoded.Parts[2].Kind != protocol.PartToolCall ||
		decoded.Parts[2].ID != "call_privacy" ||
		!strings.Contains(decoded.Parts[2].ArgsText, value) ||
		strings.Contains(decoded.Parts[2].ArgsText, replacement) {
		t.Fatalf("restored parts = %+v", decoded.Parts)
	}
	if got := result.PrivacyRestored[replacement]; got != 3 {
		t.Fatalf("restored replacement count = %d, want 3: %v", got, result.PrivacyRestored)
	}
}

func TestRustNativeResponseRelayReasoningCarry(t *testing.T) {
	store := testCarryStore(t)
	body := nativeResponseBody(t, protocol.OpenAIResponses, &protocol.Response{
		ID:    "resp_carry",
		Model: "synthetic-model",
		Parts: []protocol.Part{
			{Kind: protocol.PartThinking, ID: "rs_carry", Text: "summary", Opaque: "sealed_carry", Origin: protocol.OpenAIResponses},
			{Kind: protocol.PartText, ID: "msg_carry", Text: "work", Phase: "commentary", HasPhase: true},
			{Kind: protocol.PartToolCall, ID: "call_original", Name: "lookup", Args: json.RawMessage(`{"city":"A"}`)},
		},
		Finish: protocol.FinishToolCalls,
	})
	round, err := reasoningcarry.NewID()
	if err != nil {
		t.Fatal(err)
	}
	carry := &ReasoningCarryResponse{store: store, record: reasoningcarry.Record{
		Version: 2, Chain: "chain-rust", Model: "synthetic-model",
		Endpoint: "relay-a", Round: round,
		Issuer: reasoningcarry.Issuer{
			ProviderID: "relay-a", Protocol: "openai-responses",
			CanonicalURL: "https://relay-a.example", WireModel: "synthetic-model",
		},
	}}
	operations, observe := rustResponseObserver()
	responseSeamWithFactory(t, rustResponseFactory(observe))
	result, wire, err := responseSeamRelay(t, protocol.OpenAIResponses, protocol.OpenAIChat, body, func(options *RelayOptions) {
		options.Carry = carry
		options.ThinkingRequirement = upstream.ThinkingSendRequired
	})
	if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
		t.Fatalf("candidate result=%+v err=%v", result, err)
	}
	if len(*operations) != 2 {
		t.Fatalf("candidate operations = %v", *operations)
	}
	decoded := rustResponseDecode(t, protocol.OpenAIChat, wire)
	if got := nativeResponseText(decoded); got != "work" {
		t.Fatalf("carried text = %q", got)
	}
	if strings.Contains(string(wire), "call_original") || strings.Contains(string(wire), "sealed_carry") {
		t.Fatalf("sealed reasoning or original call ID leaked: %s", wire)
	}
	if len(decoded.Parts) != 2 || decoded.Parts[0].Kind != protocol.PartText ||
		decoded.Parts[0].Text != "work" ||
		decoded.Parts[1].Kind != protocol.PartToolCall || decoded.Parts[1].Name != "lookup" ||
		!strings.HasPrefix(decoded.Parts[1].ID, reasoningcarry.Prefix) {
		t.Fatalf("carried parts = %+v", decoded.Parts)
	}
	record, err := store.Reader().Load(decoded.Parts[1].ID)
	if err != nil || record.Original != "call_original" || len(record.Items) != 1 ||
		record.Items[0].ID != "rs_carry" || record.Items[0].Ciphertext != "sealed_carry" {
		t.Fatalf("carry record = %+v err=%v", record, err)
	}
}

func TestRustNativeResponseRelayThinkingRequirementFailsClosed(t *testing.T) {
	body := nativeResponseBody(t, protocol.OpenAIChat, &protocol.Response{
		Model:  "synthetic-model",
		Parts:  []protocol.Part{{Kind: protocol.PartText, Text: "answer"}},
		Finish: protocol.FinishStop,
		Usage: protocol.Usage{
			InputTokens:     nativeInt64(1),
			OutputTokens:    nativeInt64(5),
			ReasoningTokens: nativeInt64(0),
		},
	})
	operations, observe := rustResponseObserver()
	responseSeamWithFactory(t, rustResponseFactory(observe))
	result, wire, err := responseSeamRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, body, func(options *RelayOptions) {
		options.ThinkingRequirement = upstream.ThinkingSendRequired
	})
	if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeThinkingNotObserved {
		t.Fatalf("candidate result=%+v err=%v", result, err)
	}
	if len(*operations) != 2 || (*operations)[0] != "response-events-decode openai-chat->anthropic-messages" {
		t.Fatalf("candidate operations = %v", *operations)
	}
	if bytes.Contains(wire, []byte(`"content"`)) || bytes.Contains(wire, []byte("answer")) {
		t.Fatalf("thinking refusal wrote answer text: %s", wire)
	}
}

func TestRustNativeResponseRelaySameProtocolCleanedBypass(t *testing.T) {
	fixture := newPrivacyWordFixture(t, "RUST_RESPONSE_ABSENT_VALUE")
	if !fixture.restorer.CanRestore() {
		t.Fatal("fixture with one masked value reported no restoration potential")
	}
	body := responseSeamAddTransformations(t, responseSeamResponsesBody(t))
	operations, observe := rustResponseObserver()
	responseSeamWithFactory(t, rustResponseFactory(observe))
	result, wire, err := responseSeamRelay(t, protocol.OpenAIResponses, protocol.OpenAIResponses, body, func(options *RelayOptions) {
		options.PrivacyRestorer = fixture.restorer
	})
	if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
		t.Fatalf("candidate result=%+v err=%v", result, err)
	}
	// Zero replacements on the same protocol reuse the validated cleaned
	// source bytes, so only Decode ran.
	if len(*operations) != 1 || (*operations)[0] != "response-events-decode openai-responses->openai-responses" {
		t.Fatalf("candidate operations = %v", *operations)
	}
	if bytes.Contains(wire, []byte("input_transformations")) || bytes.Contains(wire, []byte("rs_private")) {
		t.Fatalf("private diagnostics survived: %s", wire)
	}
	if len(result.InputTransformations) != 1 || result.InputTransformations[0] != "organization_mismatch" {
		t.Fatalf("input transformations = %v", result.InputTransformations)
	}
	if decoded := rustResponseDecode(t, protocol.OpenAIResponses, wire); nativeResponseText(decoded) != "exact bytes" {
		t.Fatalf("cleaned response lost content: %s", wire)
	}
}

func TestRustNativeResponseRawResponsesBypassDoesNotMark(t *testing.T) {
	body := responseSeamResponsesBody(t)
	operations, observe := rustResponseObserver()
	responseSeamWithFactory(t, rustResponseFactory(observe))
	result, wire, err := responseSeamRelay(t, protocol.OpenAIResponses, protocol.OpenAIResponses, body, nil)
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(*operations) != 0 {
		t.Fatalf("raw Responses bypass claimed a Rust operation: %v", *operations)
	}
	if !bytes.Equal(wire, body) {
		t.Fatalf("raw Responses bytes changed:\n got=%s\nwant=%s", wire, body)
	}
}

func TestRustNativeResponseDecodeErrorFailsClosed(t *testing.T) {
	// This historical case measures the injected adapter with no projector.
	// Select that explicitly so the tagged trial's global typed projection does
	// not add evidence, health state or a transient message to its assertions.
	previousProjection := nativeFailureProjectionFor
	nativeFailureProjectionFor = func(codec nativeResponseCodec) nativeResponseCodec { return codec }
	t.Cleanup(func() { nativeFailureProjectionFor = previousProjection })

	const sentinel = "TEST_ONLY_RUST_RESPONSE_ERROR_SENTINEL"
	body := []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"` + sentinel + `"}}`)
	classifier := upstream.NewFailureClassifier(configured.ProviderSpec{API: "anthropic-messages"})
	baselineMessages := 0
	responseSeamWithFactory(t, frozenGoResponseFactory)
	baseline, _, err := responseSeamRelay(t, protocol.AnthropicMessages, protocol.OpenAIChat, body, func(options *RelayOptions) {
		options.FailureClassifier = classifier
		options.OnUpstreamFailure = func(string) { baselineMessages++ }
	})
	if err == nil || baseline.Failure.Class != upstream.FailureRateLimit || baselineMessages != 1 {
		t.Fatalf("baseline result=%+v messages=%d err=%v", baseline, baselineMessages, err)
	}

	operations, observe := rustResponseObserver()
	candidateMessages := 0
	responseSeamWithFactory(t, rustResponseFactory(observe))
	candidate, wire, err := responseSeamRelay(t, protocol.AnthropicMessages, protocol.OpenAIChat, body, func(options *RelayOptions) {
		options.FailureClassifier = classifier
		options.OnUpstreamFailure = func(string) { candidateMessages++ }
	})
	if err == nil || candidate.TerminalState != TerminalFailed ||
		candidate.ErrorCode != CodeUpstreamProtocolMismatch ||
		candidate.Failure != (upstream.Failure{}) || candidate.UpstreamFailure() {
		t.Fatalf("candidate result=%+v err=%v", candidate, err)
	}
	if candidateMessages != 0 {
		t.Fatalf("candidate shared the Go error extraction %d time(s)", candidateMessages)
	}
	if len(*operations) != 1 || (*operations)[0] != "response-events-decode anthropic-messages->openai-chat" {
		t.Fatalf("candidate operations = %v", *operations)
	}
	if strings.Contains(err.Error(), sentinel) || strings.Contains(string(wire), sentinel) {
		t.Fatalf("upstream text escaped: err=%v body=%s", err, wire)
	}
}

func TestRustNativeResponseKnownOllamaClockGap(t *testing.T) {
	body := nativeResponseBody(t, protocol.Ollama, &protocol.Response{
		Model:  "synthetic-model",
		Parts:  []protocol.Part{{Kind: protocol.PartText, Text: "answer"}},
		Finish: protocol.FinishStop,
	})
	responseSeamWithFactory(t, frozenGoResponseFactory)
	baseline, baselineWire, err := responseSeamRelay(t, protocol.Ollama, protocol.Ollama, body, nil)
	if err != nil || baseline.TerminalState != TerminalCompleted {
		t.Fatalf("baseline result=%+v err=%v", baseline, err)
	}
	operations, observe := rustResponseObserver()
	responseSeamWithFactory(t, rustResponseFactory(observe))
	candidate, candidateWire, err := responseSeamRelay(t, protocol.Ollama, protocol.Ollama, body, nil)
	if err != nil || candidate.TerminalState != TerminalCompleted {
		t.Fatalf("candidate result=%+v err=%v", candidate, err)
	}
	if len(*operations) != 2 {
		t.Fatalf("candidate operations = %v", *operations)
	}
	baselineDocument := map[string]json.RawMessage{}
	candidateDocument := map[string]json.RawMessage{}
	if json.Unmarshal(baselineWire, &baselineDocument) != nil {
		t.Fatalf("baseline Ollama wire: %s", baselineWire)
	}
	if json.Unmarshal(candidateWire, &candidateDocument) != nil {
		t.Fatalf("candidate Ollama wire: %s", candidateWire)
	}
	var baselineClock, candidateClock string
	if json.Unmarshal(baselineDocument["created_at"], &baselineClock) != nil || baselineClock == "" {
		t.Fatalf("baseline clock = %q", baselineClock)
	}
	if json.Unmarshal(candidateDocument["created_at"], &candidateClock) != nil || candidateClock != "1970-01-01T00:00:00Z" {
		t.Fatalf("candidate clock = %q, want the documented deterministic Rust fallback", candidateClock)
	}
	if candidateClock == baselineClock {
		t.Fatalf("candidate clock unexpectedly matched the Go wall clock: %q", candidateClock)
	}
}

func TestRustNativeResponseOversizeBodySkipsRust(t *testing.T) {
	operations, observe := rustResponseObserver()
	responseSeamWithFactory(t, rustResponseFactory(observe))
	response := jsonResponse(nil)
	response.Body = io.NopCloser(io.LimitReader(zeroReader{}, MaxNonStreamResponseBytes+1))
	result, err := Relay(context.Background(), httptest.NewRecorder(), response, RelayOptions{
		RequestID:        testRequestID,
		ClientProtocol:   protocol.AnthropicMessages,
		UpstreamProtocol: protocol.OpenAIChat,
	})
	if err == nil || result.ErrorCode != CodeResponseTooLarge {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(*operations) != 0 {
		t.Fatalf("oversize body entered Rust: %v", *operations)
	}
}
