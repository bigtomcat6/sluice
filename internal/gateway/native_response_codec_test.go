package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/responsemodel"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

// This file exercises the native non-stream response codec seam. It is
// test-only: the production factory always resolves to the Go oracle adapter,
// and the raw Responses bypass never selects another backend. The recording
// backend wraps the real Go codec, so the supported workload still runs through
// the current decoder and encoder.

func responseSeamWithFactory(t *testing.T, factory func(*relayRun) nativeResponseCodec) {
	t.Helper()
	previous := nativeResponseCodecFactory
	nativeResponseCodecFactory = factory
	t.Cleanup(func() { nativeResponseCodecFactory = previous })
}

// No production switch exists in this slice: the untouched factory is the
// frozen Go oracle adapter.
func TestNativeResponseCodecDefaultIsGo(t *testing.T) {
	if _, ok := nativeResponseCodecFactory(&relayRun{}).(goNativeResponseCodec); !ok {
		t.Fatalf("default codec factory = %T, want the frozen Go adapter", nativeResponseCodecFactory(&relayRun{}))
	}
}

type responseSeamCodec struct {
	inner        nativeResponseCodec
	mutate       func(nativeResponseDecoded) nativeResponseDecoded
	decodeErr    error
	encodeErr    error
	decodeCalls  int
	encodeCalls  int
	releaseCalls int
}

func (c *responseSeamCodec) Decode(body []byte) (nativeResponseDecoded, error) {
	c.decodeCalls++
	if c.decodeErr != nil {
		return nativeResponseDecoded{}, c.decodeErr
	}
	decoded, err := c.inner.Decode(body)
	if err != nil {
		return decoded, err
	}
	if c.mutate != nil {
		decoded = c.mutate(decoded)
	}
	return decoded, nil
}

func (c *responseSeamCodec) Encode(decoded nativeResponseDecoded) ([]byte, error) {
	c.encodeCalls++
	if c.encodeErr != nil {
		return nil, c.encodeErr
	}
	return c.inner.Encode(decoded)
}

func (c *responseSeamCodec) AllowsGoErrorClassification() bool {
	return c.inner.AllowsGoErrorClassification()
}

func (c *responseSeamCodec) Release() {
	c.releaseCalls++
	c.inner.Release()
}

func responseSeamRelay(t *testing.T, upstreamID, clientID protocol.ID, body []byte, mutate func(*RelayOptions)) (RelayResult, []byte, error) {
	t.Helper()
	options := RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "relay-a",
		ExpectedStream:   false,
		ClientProtocol:   clientID,
		UpstreamProtocol: upstreamID,
	}
	if mutate != nil {
		mutate(&options)
	}
	recorder := httptest.NewRecorder()
	result, err := Relay(context.Background(), recorder, jsonResponse(body), options)
	return result, recorder.Body.Bytes(), err
}

var responseSeamGeneratedID = regexp.MustCompile(`msg_[0-9a-f]{24}`)

func responseSeamNormalize(wire []byte) []byte {
	return responseSeamGeneratedID.ReplaceAll(wire, []byte("<generated-msg>"))
}

// The actual relay must resolve its decoder and encoder through the seam. The
// frozen Go backend wrapped this way must produce the same client wire and
// observations as the default factory.
func TestNativeResponseCodecSeamIsUsedByRelay(t *testing.T) {
	body := nativeResponseBody(t, protocol.OpenAIChat, nativeTextResponse("seam-model"))
	baseline, baselineWire, err := responseSeamRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, body, nil)
	if err != nil {
		t.Fatalf("baseline relay: %v", err)
	}

	recording := &responseSeamCodec{inner: goNativeResponseCodec{
		upstream: protocol.OpenAIChat,
		client:   protocol.AnthropicMessages,
	}}
	responseSeamWithFactory(t, func(*relayRun) nativeResponseCodec { return recording })
	seam, seamWire, err := responseSeamRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, body, nil)
	if err != nil {
		t.Fatalf("seam relay: %v", err)
	}

	if recording.decodeCalls != 1 || recording.encodeCalls != 1 || recording.releaseCalls != 1 {
		t.Fatalf("seam calls decode=%d encode=%d release=%d, want 1/1/1",
			recording.decodeCalls, recording.encodeCalls, recording.releaseCalls)
	}
	if !bytes.Equal(responseSeamNormalize(baselineWire), responseSeamNormalize(seamWire)) {
		t.Fatalf("Go backend through the seam changed the client wire (baseline %d bytes, seam %d bytes)",
			len(baselineWire), len(seamWire))
	}
	if baseline.TerminalState != seam.TerminalState || baseline.BusinessSuccess != seam.BusinessSuccess ||
		baseline.CommitState != seam.CommitState || baseline.BytesForwarded != seam.BytesForwarded {
		t.Fatalf("baseline result=%+v seam result=%+v", baseline, seam)
	}
	if baseline.Usage == nil || seam.Usage == nil || !reflect.DeepEqual(*baseline.Usage, *seam.Usage) {
		t.Fatalf("usage observation baseline=%+v seam=%+v", baseline.Usage, seam.Usage)
	}
	if baseline.ResponseModel == nil || seam.ResponseModel == nil ||
		!reflect.DeepEqual(*baseline.ResponseModel, *seam.ResponseModel) {
		t.Fatalf("model observation baseline=%+v seam=%+v", baseline.ResponseModel, seam.ResponseModel)
	}
	if baseline.Recovery != seam.Recovery {
		t.Fatalf("recovery baseline=%+v seam=%+v", baseline.Recovery, seam.Recovery)
	}
}

// Source observations come from Decode, not from a second raw read of the
// restored or re-encoded response. A backend may replace them with the typed
// facts it established; the encoded client bytes still follow the response.
func TestNativeResponseCodecUsesTypedSourceFacts(t *testing.T) {
	body := nativeResponseBody(t, protocol.OpenAIChat, &protocol.Response{
		Model:  "raw-model",
		Parts:  []protocol.Part{{Kind: protocol.PartText, Text: "typed facts"}},
		Finish: protocol.FinishStop,
		Usage: protocol.Usage{
			InputTokens:  nativeInt64(4),
			OutputTokens: nativeInt64(2),
		},
	})
	typedUsage := usage.Observation{
		Usage: usage.Usage{
			PromptTokens: nativeInt64(11),
			CachedTokens: nativeInt64(3),
			OutputTokens: nativeInt64(7),
		},
		State: usage.UsageComplete,
	}
	typedRecovery := upstream.RecoveryEvidence{Candidate: 1 << uint(upstream.FailureModel)}
	codec := &responseSeamCodec{
		inner: goNativeResponseCodec{upstream: protocol.OpenAIChat, client: protocol.AnthropicMessages},
		mutate: func(decoded nativeResponseDecoded) nativeResponseDecoded {
			decoded.Facts.Model = responsemodel.Observation{ReturnedModel: "typed-model"}
			decoded.Facts.Usage = typedUsage
			decoded.Facts.Recovery = typedRecovery
			return decoded
		},
	}
	responseSeamWithFactory(t, func(*relayRun) nativeResponseCodec { return codec })
	result, wire, err := responseSeamRelay(t, protocol.OpenAIChat, protocol.AnthropicMessages, body, nil)
	if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
		t.Fatalf("result=%+v err=%v", result, err)
	}

	if result.ResponseModel == nil || result.ResponseModel.ReturnedModel != "typed-model" {
		t.Fatalf("model observation=%+v, want the typed source fact", result.ResponseModel)
	}
	if result.Usage == nil || !reflect.DeepEqual(*result.Usage, typedUsage) {
		t.Fatalf("usage observation=%+v, want the typed source fact", result.Usage)
	}
	if result.Recovery != typedRecovery {
		t.Fatalf("recovery=%+v, want the typed source facts %+v", result.Recovery, typedRecovery)
	}
	decoded, _, err := protocol.DecodeResponse(protocol.AnthropicMessages, wire, protocol.ResponseOptions{Strict: true})
	if err != nil || decoded.Model != "raw-model" || nativeResponseText(decoded) != "typed facts" {
		t.Fatalf("client response model=%q text=%q err=%v", decoded.Model, nativeResponseText(decoded), err)
	}
}

func responseSeamResponsesBody(t *testing.T) []byte {
	t.Helper()
	return nativeResponseBody(t, protocol.OpenAIResponses, &protocol.Response{
		ID:     "resp_seam_source",
		Model:  "seam-model",
		Parts:  []protocol.Part{{Kind: protocol.PartText, Text: "exact bytes"}},
		Finish: protocol.FinishStop,
		Usage: protocol.Usage{
			InputTokens:  nativeInt64(4),
			OutputTokens: nativeInt64(2),
		},
	})
}

func responseSeamAddTransformations(t *testing.T, body []byte) []byte {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("decode Responses fixture: %v", err)
	}
	top["input_transformations"] = json.RawMessage(`[{"id":"rs_private","action":"removed","reason":"organization_mismatch","type":"reasoning"}]`)
	out, err := json.Marshal(top)
	if err != nil {
		t.Fatalf("encode Responses fixture: %v", err)
	}
	return out
}

// rawResponsesRelay must never invoke another backend: it forwards exact
// validated upstream bytes. Responses diagnostics are still stripped because
// the frozen Go baseline validated and cleaned the body.
func TestNativeResponseCodecRawResponsesBypass(t *testing.T) {
	t.Run("exact clean body", func(t *testing.T) {
		body := responseSeamResponsesBody(t)
		use := 0
		responseSeamWithFactory(t, func(*relayRun) nativeResponseCodec {
			use++
			return &responseSeamCodec{inner: goNativeResponseCodec{}}
		})
		result, wire, err := responseSeamRelay(t, protocol.OpenAIResponses, protocol.OpenAIResponses, body, nil)
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if use != 0 {
			t.Fatalf("raw Responses bypass selected another backend %d times", use)
		}
		if !bytes.Equal(wire, body) {
			t.Fatalf("raw Responses bytes changed:\n got=%s\nwant=%s", wire, body)
		}
	})

	t.Run("strips private diagnostics", func(t *testing.T) {
		body := responseSeamAddTransformations(t, responseSeamResponsesBody(t))
		use := 0
		responseSeamWithFactory(t, func(*relayRun) nativeResponseCodec {
			use++
			return &responseSeamCodec{inner: goNativeResponseCodec{}}
		})
		result, wire, err := responseSeamRelay(t, protocol.OpenAIResponses, protocol.OpenAIResponses, body, nil)
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if use != 0 {
			t.Fatalf("raw Responses bypass selected another backend %d times", use)
		}
		if bytes.Contains(wire, []byte("input_transformations")) || bytes.Contains(wire, []byte("rs_private")) {
			t.Fatalf("raw Responses bypass leaked private diagnostics: %s", wire)
		}
		if len(result.InputTransformations) != 1 || result.InputTransformations[0] != "organization_mismatch" {
			t.Fatalf("input transformations=%v", result.InputTransformations)
		}
		if decoded, _, decodeErr := protocol.DecodeResponse(protocol.OpenAIResponses, wire, protocol.ResponseOptions{Strict: true}); decodeErr != nil ||
			nativeResponseText(decoded) != "exact bytes" {
			t.Fatalf("cleaned raw response is not valid: %v\n%s", decodeErr, wire)
		}
	})
}

// A same-protocol Responses body that restoration leaves byte-identical keeps
// its validated upstream bytes; only decode participates, never encode.
func TestNativeResponseCodecZeroRestorationRawBranch(t *testing.T) {
	fixture := newPrivacyWordFixture(t, "RESPONSE_SEAM_ABSENT_VALUE")
	if !fixture.restorer.CanRestore() {
		t.Fatal("fixture with one masked value reported no restoration potential")
	}
	body := responseSeamResponsesBody(t)
	codec := &responseSeamCodec{inner: goNativeResponseCodec{
		upstream: protocol.OpenAIResponses,
		client:   protocol.OpenAIResponses,
	}}
	responseSeamWithFactory(t, func(*relayRun) nativeResponseCodec { return codec })
	result, wire, err := responseSeamRelay(t, protocol.OpenAIResponses, protocol.OpenAIResponses, body, func(options *RelayOptions) {
		options.PrivacyRestorer = fixture.restorer
	})
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if codec.decodeCalls != 1 || codec.encodeCalls != 0 || codec.releaseCalls != 1 {
		t.Fatalf("zero-restoration calls decode=%d encode=%d release=%d, want 1/0/1",
			codec.decodeCalls, codec.encodeCalls, codec.releaseCalls)
	}
	if !bytes.Equal(wire, body) {
		t.Fatalf("zero-restoration branch rebuilt an unchanged body:\n got=%s\nwant=%s", wire, body)
	}
}

// A body over the fixed non-stream bound fails before any backend is selected.
func TestNativeResponseCodecOversizeSkipsBackend(t *testing.T) {
	use := 0
	responseSeamWithFactory(t, func(*relayRun) nativeResponseCodec {
		use++
		return &responseSeamCodec{inner: goNativeResponseCodec{}}
	})
	response := jsonResponse(nil)
	response.Body = io.NopCloser(io.LimitReader(zeroReader{}, MaxNonStreamResponseBytes+1))
	recorder := httptest.NewRecorder()
	result, err := Relay(context.Background(), recorder, response, RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "relay-a",
		ClientProtocol:   protocol.AnthropicMessages,
		UpstreamProtocol: protocol.OpenAIChat,
	})
	if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeResponseTooLarge ||
		result.CommitState != CommitNo || recorder.Body.Len() != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if use != 0 {
		t.Fatalf("oversize body selected a backend %d times", use)
	}
}

// A backend decode failure is not surfaced as its own error. The relay keeps
// the raw native envelope classification and its fixed local protocol code.
func TestNativeResponseCodecDecodeErrorClassification(t *testing.T) {
	const sentinel = "TEST_ONLY_NATIVE_CODEC_ERROR_SENTINEL"
	body := []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"` + sentinel + `"}}`)
	codec := &responseSeamCodec{
		inner:     goNativeResponseCodec{},
		decodeErr: errors.New("test backend decode failed"),
	}
	responseSeamWithFactory(t, func(*relayRun) nativeResponseCodec { return codec })
	result, wire, err := responseSeamRelay(t, protocol.AnthropicMessages, protocol.OpenAIChat, body, func(options *RelayOptions) {
		options.FailureClassifier = upstream.NewFailureClassifier(configured.ProviderSpec{API: "anthropic-messages"})
	})
	if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamProtocolMismatch {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if result.Failure.Class != upstream.FailureRateLimit {
		t.Fatalf("failure=%+v, want the raw envelope classification", result.Failure)
	}
	if codec.decodeCalls != 1 || codec.releaseCalls != 1 || codec.encodeCalls != 0 {
		t.Fatalf("failure calls decode=%d encode=%d release=%d, want 1/0/1",
			codec.decodeCalls, codec.encodeCalls, codec.releaseCalls)
	}
	if strings.Contains(err.Error(), "test backend decode failed") || strings.Contains(string(wire), sentinel) {
		t.Fatalf("backend or upstream text escaped: err=%v body=%s", err, wire)
	}
}
