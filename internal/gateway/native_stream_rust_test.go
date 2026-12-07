package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"sluice/internal/decisions"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

// These tests run the ordinary nativeStream policy with the production Rust
// stream adapter injected through the existing seam. Known gaps are asserted
// explicitly (no finite upstream-error classification, no Rust fail encoder)
// instead of being normalized into parity claims.

func rustStreamFactory(r *relayRun) nativeStreamCodec {
	return &rustNativeStreamCodec{
		upstream:   r.upstreamID,
		client:     r.clientID,
		responseID: r.requestID,
		classifier: r.classifier,
	}
}

func frozenGoStreamFactory(r *relayRun) nativeStreamCodec {
	return goNativeStreamCodec{upstream: r.upstreamID, client: r.clientID, classifier: r.classifier}
}

func rustStreamRunRelay(t *testing.T, upstreamID, clientID protocol.ID, body []byte, configure func(*RelayOptions)) (RelayResult, []byte) {
	t.Helper()
	result, wire, err := rustStreamRunRelayErr(upstreamID, clientID, body, configure)
	if err != nil {
		t.Fatalf("relay %s -> %s: %v", upstreamID, clientID, err)
	}
	return result, wire
}

func rustStreamRunRelayErr(upstreamID, clientID protocol.ID, body []byte, configure func(*RelayOptions)) (RelayResult, []byte, error) {
	descriptor, ok := protocol.Lookup(upstreamID)
	if !ok {
		return RelayResult{}, nil, errors.New("unknown upstream protocol")
	}
	response := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{descriptor.StreamContentType}},
		Body:       io.NopCloser(iotest.OneByteReader(bytes.NewReader(body))),
	}
	options := RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "relay-a",
		ExpectedStream:   true,
		ClientProtocol:   clientID,
		UpstreamProtocol: upstreamID,
	}
	if configure != nil {
		configure(&options)
	}
	recorder := httptest.NewRecorder()
	result, err := Relay(context.Background(), recorder, response, options)
	return result, recorder.Body.Bytes(), err
}

func rustStreamDecodeClient(t *testing.T, id protocol.ID, wire []byte) seamTextFacts {
	t.Helper()
	decoder, err := protocol.NewDecoder(id)
	if err != nil {
		t.Fatalf("new client decoder: %v", err)
	}
	var facts seamTextFacts
	var text strings.Builder
	consume := func(frames []protocol.Frame) {
		for _, frame := range frames {
			for _, event := range frame.Events {
				facts.events++
				switch event.Kind {
				case protocol.EventStart:
					facts.model = event.Model
				case protocol.EventText:
					text.WriteString(event.Text)
				case protocol.EventUsage:
					facts.usage = seamMergeUsage(facts.usage, event.Usage)
				case protocol.EventFinish:
					facts.finish = event.Finish
				}
			}
		}
	}
	frames, err := decoder.Feed(wire)
	if err != nil {
		t.Fatalf("decode client feed: %v", err)
	}
	consume(frames)
	frames, err = decoder.Close()
	if err != nil {
		t.Fatalf("decode client close: %v", err)
	}
	consume(frames)
	facts.text = text.String()
	return facts
}

func rustStreamChatFrame(t *testing.T, model any, delta map[string]any, finish any, usage map[string]any) []byte {
	t.Helper()
	frame := map[string]any{
		"id":     "chatcmpl-rust-stream",
		"object": "chat.completion.chunk",
		"model":  model,
		"choices": []any{map[string]any{
			"index": 0, "delta": delta, "finish_reason": finish,
		}},
	}
	if usage != nil {
		frame["usage"] = usage
	}
	data, err := json.Marshal(frame)
	if err != nil {
		t.Fatalf("marshal chat frame: %v", err)
	}
	return append(append([]byte("data: "), data...), []byte("\n\n")...)
}

func rustStreamChatTextBody(t *testing.T, model, text string) []byte {
	t.Helper()
	var body bytes.Buffer
	body.Write(rustStreamChatFrame(t, model, map[string]any{"role": "assistant"}, nil, nil))
	body.Write(rustStreamChatFrame(t, model, map[string]any{"content": text}, nil, nil))
	body.Write(rustStreamChatFrame(t, model, map[string]any{}, "stop", nil))
	body.Write(rustStreamChatFrame(t, model, map[string]any{}, nil, map[string]any{
		"prompt_tokens": 4, "completion_tokens": 10,
		"prompt_tokens_details":     map[string]any{"cached_tokens": 2},
		"completion_tokens_details": map[string]any{"reasoning_tokens": 2},
	}))
	body.WriteString("data: [DONE]\n\n")
	return body.Bytes()
}

// The actual Chat -> Messages relay has parity in model, usage, TTFT and the
// certified answer window. The Rust facts carry the source branch, so the
// window is no longer left unknown.
func TestRustNativeStreamActualChatToMessages(t *testing.T) {
	body := seamChatBody(t)
	seamWithCodecFactory(t, frozenGoStreamFactory)
	goResult, goWire := seamRunRelay(t, seamUpstream, seamClient, body, true)

	operations, observe := rustResponseObserver()
	seamWithCodecFactory(t, func(r *relayRun) nativeStreamCodec {
		codec := rustStreamFactory(r).(*rustNativeStreamCodec)
		codec.observe = observe
		return codec
	})
	rustResult, rustWire := seamRunRelay(t, seamUpstream, seamClient, body, true)

	if len(*operations) != 2 ||
		(*operations)[0] != "stream-events-decode openai-chat->anthropic-messages" ||
		(*operations)[1] != "stream-events-encode openai-chat->anthropic-messages" {
		t.Fatalf("Rust stream operations = %v", *operations)
	}
	if rustResult.TerminalState != TerminalCompleted || !rustResult.BusinessSuccess {
		t.Fatalf("Rust result=%+v", rustResult)
	}
	if rustResult.ResponseModel == nil || !reflect.DeepEqual(rustResult.ResponseModel, goResult.ResponseModel) {
		t.Fatalf("model Go=%+v Rust=%+v", goResult.ResponseModel, rustResult.ResponseModel)
	}
	if rustResult.ResponseModel.ReturnedModel != seamModel {
		t.Fatalf("Rust model=%+v", rustResult.ResponseModel)
	}
	if goResult.Usage == nil || rustResult.Usage == nil || !reflect.DeepEqual(*goResult.Usage, *rustResult.Usage) {
		t.Fatalf("usage Go=%+v Rust=%+v", goResult.Usage, rustResult.Usage)
	}
	if rustResult.Usage.State != usage.UsageComplete {
		t.Fatalf("Rust usage=%+v", rustResult.Usage)
	}
	if goResult.FirstTextAt == nil || rustResult.FirstTextAt == nil {
		t.Fatalf("first text Go=%v Rust=%v", goResult.FirstTextAt, rustResult.FirstTextAt)
	}
	if goResult.AnswerGenerationMS == nil || rustResult.AnswerGenerationMS == nil {
		t.Fatalf("answer window Go=%v Rust=%v", goResult.AnswerGenerationMS, rustResult.AnswerGenerationMS)
	}
	if goResult.Recovery != rustResult.Recovery || rustResult.Recovery.Candidate == 0 {
		t.Fatalf("recovery Go=%+v Rust=%+v", goResult.Recovery, rustResult.Recovery)
	}

	goFacts := rustStreamDecodeClient(t, protocol.AnthropicMessages, goWire)
	rustFacts := rustStreamDecodeClient(t, protocol.AnthropicMessages, rustWire)
	if rustFacts.model != seamModel || rustFacts.text != "hello seam" || rustFacts.finish != protocol.FinishStop {
		t.Fatalf("Rust client facts=%+v", rustFacts)
	}
	if goFacts.model != rustFacts.model || goFacts.text != rustFacts.text || goFacts.finish != rustFacts.finish {
		t.Fatalf("client facts Go=%+v Rust=%+v", goFacts, rustFacts)
	}
	seamCompareUsage(t, goFacts.usage, rustFacts.usage)
}

// The reverse supported pair learns the source model from the first Start
// frame, preserves the target model and usage, and certifies TTFT.
func TestRustNativeStreamActualMessagesToChat(t *testing.T) {
	body := nativeStreamEvents(t, protocol.AnthropicMessages, []protocol.Event{
		{Kind: protocol.EventStart, ID: "msg_upstream", Model: "vendor/messages"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: "hello messages"},
		{Kind: protocol.EventUsage, Usage: protocol.Usage{
			InputTokens:  nativeInt64(5),
			OutputTokens: nativeInt64(3),
		}},
		{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
	}, true)
	seamWithCodecFactory(t, frozenGoStreamFactory)
	goResult, goWire := seamRunRelay(t, protocol.AnthropicMessages, protocol.OpenAIChat, body, true)

	seamWithCodecFactory(t, rustStreamFactory)
	rustResult, rustWire := seamRunRelay(t, protocol.AnthropicMessages, protocol.OpenAIChat, body, true)

	if rustResult.TerminalState != TerminalCompleted || !rustResult.BusinessSuccess {
		t.Fatalf("Rust result=%+v", rustResult)
	}
	if rustResult.ResponseModel == nil || rustResult.ResponseModel.ReturnedModel != "vendor/messages" {
		t.Fatalf("Rust model=%+v", rustResult.ResponseModel)
	}
	if goResult.Usage == nil || rustResult.Usage == nil || !reflect.DeepEqual(*goResult.Usage, *rustResult.Usage) {
		t.Fatalf("usage Go=%+v Rust=%+v", goResult.Usage, rustResult.Usage)
	}
	if rustResult.FirstTextAt == nil {
		t.Fatalf("Rust first text instant is nil")
	}
	if goResult.AnswerGenerationMS != nil || rustResult.AnswerGenerationMS != nil {
		t.Fatalf("answer window Go=%v Rust=%v, want unknown without a reasoning report", goResult.AnswerGenerationMS, rustResult.AnswerGenerationMS)
	}
	rustFacts := rustStreamDecodeClient(t, protocol.OpenAIChat, rustWire)
	if rustFacts.model != "vendor/messages" || rustFacts.text != "hello messages" || rustFacts.finish != protocol.FinishStop {
		t.Fatalf("Rust client facts=%+v", rustFacts)
	}
	goFacts := rustStreamDecodeClient(t, protocol.OpenAIChat, goWire)
	seamCompareUsage(t, goFacts.usage, rustFacts.usage)
}

// Model validity and the first conflict stay in the existing Go observation
// merge; Rust only supplies the per-frame typed declaration.
func TestRustNativeStreamModelConflictAndInvalid(t *testing.T) {
	var body bytes.Buffer
	body.Write(rustStreamChatFrame(t, "model-a", map[string]any{"role": "assistant"}, nil, nil))
	body.Write(rustStreamChatFrame(t, "model-b", map[string]any{"content": "hello"}, nil, nil))
	body.Write(rustStreamChatFrame(t, []any{}, map[string]any{"content": " world"}, nil, nil))
	body.Write(rustStreamChatFrame(t, "model-a", map[string]any{}, "stop", nil))
	body.WriteString("data: [DONE]\n\n")

	seamWithCodecFactory(t, frozenGoStreamFactory)
	goResult, _ := seamRunRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, body.Bytes(), true)
	seamWithCodecFactory(t, rustStreamFactory)
	rustResult, _ := seamRunRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, body.Bytes(), true)

	if goResult.ResponseModel == nil || rustResult.ResponseModel == nil ||
		!reflect.DeepEqual(*goResult.ResponseModel, *rustResult.ResponseModel) {
		t.Fatalf("model Go=%+v Rust=%+v", goResult.ResponseModel, rustResult.ResponseModel)
	}
	if rustResult.ResponseModel.ReturnedModel != "model-a" ||
		rustResult.ResponseModel.ConflictingModel != "model-b" ||
		!rustResult.ResponseModel.Invalid {
		t.Fatalf("Rust model=%+v", rustResult.ResponseModel)
	}
	if rustResult.Usage == nil || rustResult.Usage.State != usage.UsageMissing {
		t.Fatalf("Rust usage=%+v, want missing for absent and [DONE] frames", rustResult.Usage)
	}
	if rustResult.FirstTextAt == nil {
		t.Fatal("Rust first text instant is nil")
	}
	if rustResult.AnswerGenerationMS != nil {
		t.Fatalf("Rust answer window=%v, want nil without a complete usage report", *rustResult.AnswerGenerationMS)
	}
}

// The linked coupled event decoder parses source usage with its own bounded
// integer reader, so a malformed counter fails the frame before the typed
// invalid-usage fact can be projected. The shared relay must not turn that into
// a zero or a valid report; this is an explicit pre-cutover gap, while the
// typed-facts converter below is tested for the invalid state the Rust usage
// observer itself does support.
func TestRustNativeStreamInvalidUsageDecodeGap(t *testing.T) {
	var body bytes.Buffer
	body.Write(rustStreamChatFrame(t, seamModel, map[string]any{"role": "assistant"}, nil, nil))
	body.Write(rustStreamChatFrame(t, seamModel, map[string]any{"content": "answer"}, nil, nil))
	body.Write(rustStreamChatFrame(t, seamModel, map[string]any{}, nil, map[string]any{"prompt_tokens": "bad"}))
	body.Write(rustStreamChatFrame(t, seamModel, map[string]any{}, "stop", nil))
	body.WriteString("data: [DONE]\n\n")

	seamWithCodecFactory(t, rustStreamFactory)
	result, _, err := rustStreamRunRelayErr(protocol.OpenAIChat, protocol.AnthropicMessages, body.Bytes(), nil)
	if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeStreamFailed {
		t.Fatalf("Rust malformed-usage result=%+v err=%v", result, err)
	}
	if result.Usage != nil && result.Usage.State == usage.UsageInvalid {
		t.Fatalf("Rust claimed a typed invalid usage fact after a decode failure: %+v", result.Usage)
	}
	if result.Usage != nil && result.Usage.Usage.PromptTokens != nil {
		t.Fatalf("Rust fabricated a prompt count: %+v", result.Usage)
	}
}

// The typed facts convert absent, Chat [DONE], invalid usage, model validity,
// dropped-tool, branches, sealed reasoning and recovery without a second parse.
func TestRustNativeStreamFrameFacts(t *testing.T) {
	absent, err := rustNativeStreamFrameFacts(decisions.EventFrameFacts{Payload: decisions.EventPayloadAbsent}, nil, upstream.FailureClassifier{})
	if err != nil {
		t.Fatalf("absent facts: %v", err)
	}
	if absent.ModelObserved || absent.UsageObserved || absent.Recovered || len(absent.TerminalReasoning) != 0 {
		t.Fatalf("absent facts=%+v", absent)
	}

	done, err := rustNativeStreamFrameFacts(decisions.EventFrameFacts{
		Payload:   decisions.EventPayloadChatDone,
		Model:     decisions.EventModelObservation{Observed: true},
		Recovered: true,
	}, nil, upstream.FailureClassifier{})
	if err != nil {
		t.Fatalf("done facts: %v", err)
	}
	if !done.ModelObserved || done.UsageObserved || !done.Recovered {
		t.Fatalf("done facts=%+v", done)
	}
	if done.Recovery.Candidate == 0 {
		t.Fatalf("done recovery=%+v, want ordinary candidate coverage", done.Recovery)
	}

	invalid, err := rustNativeStreamFrameFacts(decisions.EventFrameFacts{
		Payload:     decisions.EventPayloadJSON,
		Model:       decisions.EventModelObservation{Observed: true, Invalid: true},
		Usage:       decisions.EventUsageObservation{Observed: true, State: decisions.EventUsageInvalid},
		DroppedTool: true,
	}, []int{3, -1}, upstream.FailureClassifier{})
	if err != nil {
		t.Fatalf("invalid facts: %v", err)
	}
	if !invalid.ModelObserved || !invalid.Model.Invalid || !invalid.UsageObserved ||
		invalid.Usage.State != usage.UsageInvalid || !invalid.DroppedTool {
		t.Fatalf("invalid facts=%+v", invalid)
	}
	if !reflect.DeepEqual(invalid.AnswerBranches, []int{3, -1}) {
		t.Fatalf("branches=%v", invalid.AnswerBranches)
	}

	reasoning, err := rustNativeStreamFrameFacts(decisions.EventFrameFacts{
		Payload: decisions.EventPayloadJSON,
		TerminalReasoning: []decisions.EventTerminalReasoning{{
			ID: "rs_1", ItemIndex: 2, EncryptedContent: "sealed", Origin: protocol.OpenAIResponses,
		}},
	}, nil, upstream.FailureClassifier{})
	if err != nil {
		t.Fatalf("terminal reasoning: %v", err)
	}
	if len(reasoning.TerminalReasoning) != 1 ||
		reasoning.TerminalReasoning[0].ID != "rs_1" ||
		reasoning.TerminalReasoning[0].ItemIndex != 2 ||
		reasoning.TerminalReasoning[0].EncryptedContent != "sealed" {
		t.Fatalf("terminal reasoning=%+v", reasoning.TerminalReasoning)
	}
	if _, err := rustNativeStreamFrameFacts(decisions.EventFrameFacts{
		TerminalReasoning: []decisions.EventTerminalReasoning{{Origin: protocol.OpenAIChat}},
	}, nil, upstream.FailureClassifier{}); !errors.Is(err, errRustNativeStreamReasoning) {
		t.Fatalf("foreign terminal reasoning error=%v", err)
	}

	partial, err := rustNativeStreamFrameFacts(decisions.EventFrameFacts{
		Payload: decisions.EventPayloadJSON,
		Usage: decisions.EventUsageObservation{
			Observed: true,
			State:    decisions.EventUsagePartial,
			Input:    nativeInt64(5),
			Output:   nativeInt64(2),
		},
	}, nil, upstream.FailureClassifier{})
	if err != nil {
		t.Fatalf("partial usage: %v", err)
	}
	if partial.Usage.State != usage.UsagePartial {
		t.Fatalf("partial usage state=%+v", partial.Usage)
	}
	seamCompareInt64(t, "partial input", partial.Usage.Usage.PromptTokens, nativeInt64(5))
	seamCompareInt64(t, "partial output", partial.Usage.Usage.OutputTokens, nativeInt64(2))
}

// The Rust decode signal maps only the fixed upstream-failed identity. Without
// raw source JSON the shared relay cannot claim the Go finite classification;
// the valid prefix is still delivered and no success terminal is invented.
func TestRustNativeStreamUpstreamErrorKeepsPrefixAndGap(t *testing.T) {
	var body bytes.Buffer
	body.Write(rustStreamChatFrame(t, seamModel, map[string]any{"role": "assistant"}, nil, nil))
	body.Write(rustStreamChatFrame(t, seamModel, map[string]any{"content": "prefix before failure"}, nil, nil))
	body.WriteString(`data: {"error":{"message":"synthetic upstream failure","type":"api_error"}}` + "\n\n")

	var messages int
	seamWithCodecFactory(t, rustStreamFactory)
	result, wire, err := rustStreamRunRelayErr(protocol.OpenAIChat, protocol.AnthropicMessages, body.Bytes(), func(options *RelayOptions) {
		options.OnUpstreamFailure = func(string) { messages++ }
	})
	if err == nil ||
		result.TerminalState != TerminalFailed ||
		result.ErrorCode != CodeUpstreamProtocolMismatch ||
		result.Failure != (upstream.Failure{}) ||
		result.UpstreamFailure() {
		t.Fatalf("Rust result=%+v err=%v", result, err)
	}
	if messages != 0 {
		t.Fatalf("Rust path used the Go upstream error extraction %d time(s)", messages)
	}
	if !bytes.Contains(wire, []byte("prefix before failure")) {
		t.Fatalf("valid prefix was not delivered: %s", wire)
	}
	if bytes.Contains(wire, []byte("message_stop")) {
		t.Fatalf("failure invented a client success terminal: %s", wire)
	}
}

// A real privacy restoration rewrite crosses the Rust encoder as one
// materialized text record; the shared restoration and TTFT policy are unchanged.
func TestRustNativeStreamPrivacyRewrite(t *testing.T) {
	const secret = "SYNTHETIC_STREAM_SECRET_VALUE"
	fixture := newPrivacyWordFixture(t, secret)
	placeholder := fixture.replacement[secret]
	if placeholder == "" || placeholder == secret {
		t.Fatalf("privacy fixture did not mask the secret")
	}
	body := rustStreamChatTextBody(t, seamModel, "before "+placeholder+" after")

	seamWithCodecFactory(t, rustStreamFactory)
	result, wire := rustStreamRunRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, body, func(options *RelayOptions) {
		options.PrivacyRestorer = fixture.restorer
	})
	if result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
		t.Fatalf("Rust privacy result=%+v", result)
	}
	facts := rustStreamDecodeClient(t, protocol.AnthropicMessages, wire)
	if facts.text != "before "+secret+" after" {
		t.Fatalf("restored text=%q", facts.text)
	}
	if strings.Contains(facts.text, placeholder) {
		t.Fatal("client text still contains the privacy placeholder")
	}
	if result.FirstTextAt == nil || result.AnswerGenerationMS == nil {
		t.Fatalf("privacy timing first=%v window=%v", result.FirstTextAt, result.AnswerGenerationMS)
	}
}
