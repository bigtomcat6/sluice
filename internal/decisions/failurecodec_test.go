package decisions

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

func failureClassifier(t *testing.T, id protocol.ID) upstream.FailureClassifier {
	t.Helper()
	api, ok := configured.APIForProtocol(id)
	if !ok {
		t.Fatalf("no compiled API spelling for %s", id)
	}
	return upstream.NewFailureClassifier(configured.ProviderSpec{API: api})
}

func projectFailure(t *testing.T, id protocol.ID, origin FailureOrigin, status int, event FailureEvent, provisional bool, body string) FailureProjection {
	t.Helper()
	projected, err := ProjectFailure(FailureUnit{
		Protocol:    id,
		Origin:      origin,
		Status:      status,
		Event:       event,
		Provisional: provisional,
		Body:        []byte(body),
	})
	if err != nil {
		t.Fatalf("project %s %d: %v", id, status, err)
	}
	return projected
}

func assertFailureEvidenceMatches(t *testing.T, got FailureProjection, want upstream.Failure) {
	t.Helper()
	if upstream.FailureClass(got.Class) != want.Class {
		t.Fatalf("class = %d, want %d (%+v)", got.Class, want.Class, want)
	}
	if upstream.FailureEvidence(got.Evidence) != want.Evidence {
		t.Fatalf("evidence = %d, want %d (%+v)", got.Evidence, want.Evidence, want)
	}
	if got.Ambiguous403 != want.Ambiguous403 {
		t.Fatalf("ambiguous403 = %t, want %t (%+v)", got.Ambiguous403, want.Ambiguous403, want)
	}
}

func assertHTTPObservationMatches(t *testing.T, got FailureProjection, status int, observation upstream.FailureObservation, message string) {
	t.Helper()
	// The projection owns payload evidence only. Re-apply the production Go
	// status policy so a bare 400/422 is compared after the same ordinary
	// request classification the reader uses.
	effective := upstream.ApplyProjectedFailure(
		upstream.FailureClass(got.Class),
		upstream.FailureEvidence(got.Evidence),
		got.Ambiguous403,
		upstream.EnvelopeHTTP,
		status,
	)
	// A proven unknown field owns its terminal policy, so the reader drops the
	// status-derived request class before the same observation is exposed.
	if upstream.UnknownField(got.UnknownField) != upstream.UnknownFieldNone &&
		effective.Class == upstream.FailureRequest && effective.Evidence == upstream.EvidenceHTTPStatus {
		effective = upstream.Failure{}
	}
	if effective.Class != observation.Failure.Class {
		t.Fatalf("class = %d, want %d (%+v)", effective.Class, observation.Failure.Class, observation.Failure)
	}
	if effective.Evidence != observation.Failure.Evidence {
		t.Fatalf("evidence = %d, want %d (%+v)", effective.Evidence, observation.Failure.Evidence, observation.Failure)
	}
	if effective.Ambiguous403 != observation.Failure.Ambiguous403 {
		t.Fatalf("ambiguous403 = %t, want %t (%+v)", effective.Ambiguous403, observation.Failure.Ambiguous403, observation.Failure)
	}
	if got.ContextOverflow != observation.ContextOverflow {
		t.Fatalf("context overflow = %t, want %t", got.ContextOverflow, observation.ContextOverflow)
	}
	if got.RateLimitSignal != observation.RateLimitSignal {
		t.Fatalf("rate-limit signal = %t, want %t", got.RateLimitSignal, observation.RateLimitSignal)
	}
	if got.QuotaSignal != observation.QuotaSignal {
		t.Fatalf("quota signal = %t, want %t", got.QuotaSignal, observation.QuotaSignal)
	}
	if got.ImageRefusalVeto != observation.ImageRefusalVeto {
		t.Fatalf("image veto = %t, want %t", got.ImageRefusalVeto, observation.ImageRefusalVeto)
	}
	if got.RequestBodyTooLarge != observation.RequestBodyTooLarge {
		t.Fatalf("request body too large = %t, want %t", got.RequestBodyTooLarge, observation.RequestBodyTooLarge)
	}
	if got.InvalidEncryptedContent != observation.InvalidEncryptedContent {
		t.Fatalf("invalid encrypted content = %t, want %t", got.InvalidEncryptedContent, observation.InvalidEncryptedContent)
	}
	if !bytes.Equal(got.RawUsage, observation.RawUsage) {
		t.Fatalf("raw usage = %q, want %q", got.RawUsage, observation.RawUsage)
	}
	if got.UpstreamMessage != message {
		t.Fatalf("message = %q, want %q", got.UpstreamMessage, message)
	}
	unknown := observation.UnknownField
	if upstream.UnknownField(got.UnknownField) != unknown.Field {
		t.Fatalf("unknown field = %d, want %d", got.UnknownField, unknown.Field)
	}
	if unknown.Field != upstream.UnknownFieldNone {
		if upstream.UnknownFieldLocation(got.UnknownFieldLocation) != unknown.Location {
			t.Fatalf("unknown location = %d, want %d", got.UnknownFieldLocation, unknown.Location)
		}
		index := -1
		if got.UnknownFieldMessageIndex != nil {
			index = *got.UnknownFieldMessageIndex
		}
		if index != unknown.MessageIndex {
			t.Fatalf("unknown message index = %d, want %d", index, unknown.MessageIndex)
		}
	}
}

func TestFailureEvidenceHTTPMatchesExistingGoObservation(t *testing.T) {
	const synthetic = "synthetic message"
	for _, tc := range []struct {
		name   string
		id     protocol.ID
		status int
		body   string
	}{
		{name: "empty unit", id: protocol.OpenAIChat, status: 500, body: ``},
		{name: "status only", id: protocol.OpenAIChat, status: 401, body: `{"error":{"message":"` + synthetic + `"}}`},
		{name: "chat structured context", id: protocol.OpenAIChat, status: 413, body: `{"error":{"code":"context_length_exceeded","message":"` + synthetic + `"}}`},
		{name: "chat context prose", id: protocol.OpenAIChat, status: 413, body: `{"error":{"message":"maximum context length ` + synthetic + `"}}`},
		{name: "chat context prose invalid utf8 raw text", id: protocol.OpenAIChat, status: 413, body: "maximum context length \xff"},
		{name: "chat context prose invalid utf8 json object", id: protocol.OpenAIChat, status: 413, body: "{\"error\":{\"message\":\"maximum context length \xff\"}}"},
		{name: "chat context prose unpaired surrogate json object", id: protocol.OpenAIChat, status: 413, body: `{"error":{"message":"maximum context length \ud800"}}`},
		{name: "chat body size wins prose", id: protocol.OpenAIChat, status: 413, body: `{"error":{"code":"request_too_large","message":"request body too large: too many tokens"}}`},
		{name: "chat body size 400", id: protocol.OpenAIChat, status: 400, body: `{"error":{"code":"request_too_large","message":"` + synthetic + `"}}`},
		{name: "responses rate", id: protocol.OpenAIResponses, status: 429, body: `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"` + synthetic + `"}}`},
		{name: "responses quota", id: protocol.OpenAIResponses, status: 402, body: `{"error":{"code":"insufficient_quota","message":"` + synthetic + `"}}`},
		{name: "responses invalid code keeps status", id: protocol.OpenAIResponses, status: 401, body: `{"error":{"type":"authentication_error","code":[],"message":"` + synthetic + `"}}`},
		{name: "responses invalid top type voids body", id: protocol.OpenAIResponses, status: 400, body: `{"type":[],"error":{"code":"content_policy_violation","message":"` + synthetic + `"}}`},
		{name: "messages permission", id: protocol.AnthropicMessages, status: 403, body: `{"type":"error","error":{"type":"permission_error","message":"` + synthetic + `"}}`},
		{name: "messages billing", id: protocol.AnthropicMessages, status: 402, body: `{"type":"error","error":{"type":"billing_error","message":"` + synthetic + `"}}`},
		{name: "gemini permission", id: protocol.Gemini, status: 403, body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"` + synthetic + `"}}`},
		{name: "gemini resource exhausted", id: protocol.Gemini, status: 429, body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"` + synthetic + `"}}`},
		{name: "gemini failed precondition", id: protocol.Gemini, status: 400, body: `{"error":{"code":400,"status":"FAILED_PRECONDITION","message":"` + synthetic + `"}}`},
		{name: "ollama plain error", id: protocol.Ollama, status: 401, body: `{"error":"` + synthetic + `"}`},
		{name: "unknown field top level", id: protocol.OpenAIChat, status: 400, body: `{"error":{"type":"extra_forbidden","loc":["body","store"]}}`},
		{name: "unknown field assistant", id: protocol.OpenAIChat, status: 400, body: `{"error":{"type":"extra_forbidden","loc":["body","messages",0,"reasoning_content"]}}`},
		{name: "unknown field assistant negative zero", id: protocol.OpenAIChat, status: 400, body: `{"error":{"type":"extra_forbidden","loc":["body","messages",-0,"reasoning_content"]}}`},
		{name: "unknown field assistant max int", id: protocol.OpenAIChat, status: 400, body: `{"error":{"type":"extra_forbidden","loc":["body","messages",9223372036854775807,"reasoning_content"]}}`},
		{name: "unknown field assistant fraction index", id: protocol.OpenAIChat, status: 400, body: `{"error":{"type":"extra_forbidden","loc":["body","messages",1.0,"reasoning_content"]}}`},
		{name: "unknown field assistant exponent index", id: protocol.OpenAIChat, status: 400, body: `{"error":{"type":"extra_forbidden","loc":["body","messages",1e2,"reasoning_content"]}}`},
		{name: "unknown field assistant negative zero float index", id: protocol.OpenAIChat, status: 400, body: `{"error":{"type":"extra_forbidden","loc":["body","messages",-0.0,"reasoning_content"]}}`},
		{name: "unknown field bare", id: protocol.OpenAIChat, status: 422, body: `{"error":{"type":"unsupported_parameter","param":"prompt_cache_key"}}`},
		{name: "unknown field value complaint", id: protocol.OpenAIChat, status: 400, body: `{"error":{"type":"value_error","loc":["body","store"],"message":"bad value"}}`},
		{name: "invalid encrypted content", id: protocol.OpenAIChat, status: 400, body: `{"error":{"code":"invalid_encrypted_content","message":"` + synthetic + `"}}`},
		{name: "rate signal", id: protocol.OpenAIChat, status: 429, body: `{"error":{"code":"rate_limit_exceeded","message":"` + synthetic + `"}}`},
		{name: "quota signal", id: protocol.OpenAIChat, status: 429, body: `{"error":{"code":"insufficient_quota","message":"` + synthetic + `"}}`},
		{name: "image veto", id: protocol.OpenAIChat, status: 400, body: `{"error":{"code":"content_policy_violation","message":"` + synthetic + `"}}`},
		{name: "explicit null usage", id: protocol.OpenAIChat, status: 429, body: `{"error":{"message":"` + synthetic + `"},"usage":null}`},
		{name: "raw usage object", id: protocol.OpenAIChat, status: 429, body: `{"error":{"message":"` + synthetic + `"},"usage":{"prompt_tokens":1e400,"total_tokens": 2}}`},
		{name: "truncated unit", id: protocol.OpenAIChat, status: 500, body: `{"error":`},
		{name: "duplicate key", id: protocol.OpenAIChat, status: 500, body: `{"error":{},"error":{}}`},
		{name: "non object", id: protocol.OpenAIChat, status: 400, body: `[1,2]`},
		{name: "string error", id: protocol.OpenAIChat, status: 413, body: `{"error":"maximum context length","prompt":"unrelated"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observation, message, err := upstream.ReadHTTPFailureMessage(
				strings.NewReader(tc.body), tc.status, failureClassifier(t, tc.id),
			)
			if err != nil {
				t.Fatalf("read Go failure: %v", err)
			}
			got := projectFailure(t, tc.id, FailureOriginHTTPResponse, tc.status, FailureEventNone, false, tc.body)
			assertHTTPObservationMatches(t, got, tc.status, observation, message)
		})
	}
}

func TestFailureEvidenceHTTPStatusFallbackMatchesEveryProtocol(t *testing.T) {
	const body = `{"error":{"message":"synthetic"}}`
	for _, id := range []protocol.ID{
		protocol.OpenAIChat,
		protocol.OpenAIResponses,
		protocol.AnthropicMessages,
		protocol.Gemini,
		protocol.Ollama,
	} {
		for _, status := range []int{400, 401, 402, 403, 404, 408, 409, 422, 429, 500, 529, 599} {
			observation, message, err := upstream.ReadHTTPFailureMessage(
				strings.NewReader(body), status, failureClassifier(t, id),
			)
			if err != nil {
				t.Fatalf("%s %d: read Go failure: %v", id, status, err)
			}
			got := projectFailure(t, id, FailureOriginHTTPResponse, status, FailureEventNone, false, body)
			assertHTTPObservationMatches(t, got, status, observation, message)
		}
	}
}

func TestFailureEvidenceNativeHTTP200MatchesExistingGoResult(t *testing.T) {
	const synthetic = "synthetic message"
	for _, tc := range []struct {
		name   string
		id     protocol.ID
		kind   upstream.ErrorEnvelopeKind
		origin FailureOrigin
		event  FailureEvent
		body   string
	}{
		{
			name: "responses stream error", id: protocol.OpenAIResponses, kind: upstream.EnvelopeResponses,
			origin: FailureOriginSuccessBody,
			body:   `{"type":"error","sequence_number":0,"code":"server_error","message":"` + synthetic + `"}`,
		},
		{
			name: "responses response failed", id: protocol.OpenAIResponses, kind: upstream.EnvelopeResponses,
			origin: FailureOriginSuccessBody,
			body:   `{"type":"response.failed","sequence_number":2,"response":{"id":"resp_synthetic","status":"failed","error":{"code":"server_error","message":"` + synthetic + `"}}}`,
		},
		{
			name: "messages overload", id: protocol.AnthropicMessages, kind: upstream.EnvelopeMessages,
			origin: FailureOriginSuccessBody,
			body:   `{"type":"error","error":{"type":"overloaded_error","message":"` + synthetic + `"}}`,
		},
		{
			name: "messages permission", id: protocol.AnthropicMessages, kind: upstream.EnvelopeMessages,
			origin: FailureOriginSuccessBody,
			body:   `{"type":"error","error":{"type":"permission_error","message":"` + synthetic + `"}}`,
		},
		{
			name: "gemini unavailable", id: protocol.Gemini, kind: upstream.EnvelopeGemini,
			origin: FailureOriginSuccessBody,
			body:   `{"error":{"code":503,"status":"UNAVAILABLE","message":"` + synthetic + `"}}`,
		},
		{
			name: "ollama text is not evidence", id: protocol.Ollama, kind: upstream.EnvelopeOllama,
			origin: FailureOriginSuccessBody,
			body:   `{"error":"` + synthetic + `"}`,
		},
		{
			name: "chat stream error", id: protocol.OpenAIChat, kind: upstream.EnvelopeSSE,
			origin: FailureOriginStreamFrame, event: FailureEventError,
			body: `{"error":{"code":429,"message":"` + synthetic + `"}}`,
		},
		{
			name: "chat stream context", id: protocol.OpenAIChat, kind: upstream.EnvelopeSSE,
			origin: FailureOriginStreamFrame, event: FailureEventError,
			body: `{"error":{"code":"context_length_exceeded","message":"` + synthetic + `"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := failureClassifier(t, tc.id).ClassifyErrorEnvelope(tc.kind, 200, []byte(tc.body))
			got := projectFailure(t, tc.id, tc.origin, 200, tc.event, false, tc.body)
			assertFailureEvidenceMatches(t, got, want)
			if got.UpstreamMessage != synthetic {
				t.Fatalf("message = %q, want %q", got.UpstreamMessage, synthetic)
			}
		})
	}
}

func TestFailureEvidenceInsufficientCreditsShapeIsPayloadOnly(t *testing.T) {
	const (
		code    = "BAD_REQUEST"
		kind    = "invalid_request_error"
		message = "You have insufficient credits to make this request. Please purchase more credits to continue using the service."
	)
	exact := `{"code":"` + code + `","type":"` + kind + `","message":"` + message + `"}`
	nested := `{"error":` + exact + `}`
	for _, body := range []string{exact, nested} {
		projected := projectFailure(t, protocol.OpenAIChat, FailureOriginHTTPResponse, 400, FailureEventNone, false, body)
		if !projected.InsufficientCreditsShape {
			t.Fatalf("payload shape was lost: %s", body)
		}
		if projected.Class != FailureClassNone || projected.Evidence != FailureEvidenceNone {
			t.Fatalf("payload shape changed classification: %+v", projected)
		}
		if projected.QuotaSignal || projected.RateLimitSignal {
			t.Fatalf("payload shape invented a throttling signal: %+v", projected)
		}
	}

	// The shape is independent of the caller's actual-status gate.
	wrongStatus := projectFailure(t, protocol.OpenAIChat, FailureOriginHTTPResponse, 429, FailureEventNone, false, exact)
	if !wrongStatus.InsufficientCreditsShape || wrongStatus.Class != FailureClassRateLimit || wrongStatus.Evidence != FailureEvidenceHTTPStatus {
		t.Fatalf("wrong-status projection = %+v", wrongStatus)
	}

	for _, body := range []string{
		`{"code":"BAD_REQUEST","type":"invalid_request_error","error":{"message":"` + message + `"}}`,
		`{"message":"` + message + `","error":{"code":"BAD_REQUEST","type":"invalid_request_error"}}`,
		`{"code":"BAD_REQUEST","type":"invalid_request_error","message":"other"}`,
		`{"code":"INVALID","type":"invalid_request_error","message":"` + message + `"}`,
		`{"code":"BAD_REQUEST","type":"other","message":"` + message + `"}`,
		`{"code":"BAD_REQUEST","type":"invalid_request_error"}`,
		`{"code":null,"type":"invalid_request_error","message":"` + message + `"}`,
		`{"code":7,"type":"invalid_request_error","message":"` + message + `"}`,
		`{"code":"BAD_REQUEST","type":"invalid_request_error","message":7}`,
		`{"code":"BAD_REQUEST","type":"invalid_request_error","message":"` + message + `","type":"invalid_request_error"}`,
	} {
		if projectFailure(t, protocol.OpenAIChat, FailureOriginHTTPResponse, 400, FailureEventNone, false, body).InsufficientCreditsShape {
			t.Fatalf("near miss accepted as the shape: %s", body)
		}
	}

	for _, origin := range []FailureOrigin{FailureOriginSuccessBody, FailureOriginStreamFrame} {
		if projectFailure(t, protocol.OpenAIChat, origin, 200, FailureEventError, false, exact).InsufficientCreditsShape {
			t.Fatalf("origin %d accepted a non-2xx shape", origin)
		}
	}

	// A response-nested or detail-nested lookalike is not the owning object the
	// Go reader inspects.
	for _, body := range []string{
		`{"response":{"error":` + exact + `}}`,
		`{"detail":[` + exact + `]}`,
	} {
		if projectFailure(t, protocol.OpenAIChat, FailureOriginHTTPResponse, 400, FailureEventNone, false, body).InsufficientCreditsShape {
			t.Fatalf("unowned nested shape accepted: %s", body)
		}
	}
}

func TestFailureEvidenceChatStreamKeepsStatusCandidateAndSourceFacts(t *testing.T) {
	projected := projectFailure(t, protocol.OpenAIChat, FailureOriginStreamFrame, 200, FailureEventError, true,
		`{"error":{"code":"500","message":"synthetic"}}`)
	if projected.Class != FailureClassTemporary || projected.Evidence != FailureEvidenceChatProtocol {
		t.Fatalf("class/evidence = %d/%d", projected.Class, projected.Evidence)
	}
	if !projected.Declared || !projected.Provisional {
		t.Fatalf("declared/provisional = %t/%t", projected.Declared, projected.Provisional)
	}
	if projected.ChatStatusCandidate == nil || *projected.ChatStatusCandidate != 500 {
		t.Fatalf("candidate = %v", projected.ChatStatusCandidate)
	}

	// A non-error event spelling is absence, not a second failure declaration.
	nonErrorEvent := projectFailure(t, protocol.OpenAIChat, FailureOriginStreamFrame, 200, FailureEventNone, false,
		`{"type":"response.failed","response":{"error":{"code":"server_error"}}}`)
	if nonErrorEvent.Declared {
		t.Fatalf("non-error event declared a failure")
	}

	// The 200 stream unknown-field rule is a separate exported Go reader; the
	// bridge must reproduce it exactly, including the bare location.
	unknownBody := `{"type":"error","error":{"type":"unsupported_parameter","param":"store"}}`
	unknown := projectFailure(t, protocol.OpenAIChat, FailureOriginStreamFrame, 200, FailureEventError, false, unknownBody)
	wantUnknown := upstream.SSEUnknownField([]byte(unknownBody))
	if upstream.UnknownField(unknown.UnknownField) != wantUnknown.Field ||
		upstream.UnknownFieldLocation(unknown.UnknownFieldLocation) != wantUnknown.Location {
		t.Fatalf("stream unknown field = %d/%d, want %d/%d",
			unknown.UnknownField, unknown.UnknownFieldLocation, wantUnknown.Field, wantUnknown.Location)
	}
	if unknown.UnknownFieldMessageIndex != nil {
		t.Fatalf("bare stream unknown field carried an index: %v", *unknown.UnknownFieldMessageIndex)
	}
}

func TestFailureEvidenceBoundsTruncationAndNullUsage(t *testing.T) {
	if _, err := ProjectFailure(FailureUnit{
		Protocol: protocol.OpenAIChat,
		Origin:   FailureOriginHTTPResponse,
		Status:   500,
		Body:     bytes.Repeat([]byte{' '}, FailureEvidenceMaxUnitBytes+1),
	}); !errors.Is(err, ErrFailureEvidenceTooLarge) {
		t.Fatalf("oversized unit error = %v", err)
	}

	exact := projectFailure(t, protocol.OpenAIChat, FailureOriginHTTPResponse, 500, FailureEventNone, false,
		strings.Repeat(" ", FailureEvidenceMaxUnitBytes))
	if exact.Class != FailureClassTemporary || exact.Evidence != FailureEvidenceHTTPStatus {
		t.Fatalf("exact bound class/evidence = %d/%d", exact.Class, exact.Evidence)
	}

	truncated := projectFailure(t, protocol.OpenAIChat, FailureOriginSuccessBody, 200, FailureEventNone, false, `{"error":`)
	if truncated.Class != FailureClassNone || truncated.UpstreamMessage != "" || truncated.RawUsage != nil {
		t.Fatalf("truncated projection = %+v", truncated)
	}

	absent := projectFailure(t, protocol.OpenAIChat, FailureOriginHTTPResponse, 429, FailureEventNone, false,
		`{"error":{"message":"synthetic"}}`)
	if absent.RawUsage != nil {
		t.Fatalf("absent usage = %q", absent.RawUsage)
	}
	null := projectFailure(t, protocol.OpenAIChat, FailureOriginHTTPResponse, 429, FailureEventNone, false,
		`{"error":{"message":"synthetic"},"usage":null}`)
	if null.RawUsage == nil || string(null.RawUsage) != "null" {
		t.Fatalf("explicit null usage = %q", null.RawUsage)
	}
}

func TestFailureEvidenceRedactsTransientDiagnostics(t *testing.T) {
	const secret = "private transient message value"
	projected := projectFailure(t, protocol.OpenAIChat, FailureOriginHTTPResponse, 429, FailureEventNone, false,
		`{"error":{"message":"`+secret+`"},"usage":{"input_tokens":7}}`)
	if projected.UpstreamMessage != secret {
		t.Fatalf("message = %q", projected.UpstreamMessage)
	}
	for _, rendered := range []string{
		fmt.Sprintf("%v", projected),
		fmt.Sprintf("%+v", projected),
		fmt.Sprintf("%#v", projected),
	} {
		if strings.Contains(rendered, secret) {
			t.Fatalf("diagnostic leaked the transient message: %s", rendered)
		}
		if strings.Contains(rendered, "input_tokens") {
			t.Fatalf("diagnostic leaked the raw usage token: %s", rendered)
		}
	}
}

func TestFailureEvidenceOwnsReturnedCopies(t *testing.T) {
	body := []byte(`{"error":{"message":"owned message"},"usage":{"input_tokens":7}}`)
	projected, err := ProjectFailure(FailureUnit{
		Protocol: protocol.OpenAIChat,
		Origin:   FailureOriginHTTPResponse,
		Status:   429,
		Body:     body,
	})
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	for index := range body {
		body[index] = 'x'
	}
	if projected.UpstreamMessage != "owned message" {
		t.Fatalf("message aliased the input: %q", projected.UpstreamMessage)
	}
	if string(projected.RawUsage) != `{"input_tokens":7}` {
		t.Fatalf("usage aliased the input: %q", projected.RawUsage)
	}
}

func TestFailureEvidenceRejectsInvalidInputs(t *testing.T) {
	body := []byte(`{"error":{"message":"synthetic"}}`)
	for _, unit := range []FailureUnit{
		{Protocol: protocol.OpenAIChat, Origin: 3, Status: 500, Body: body},
		{Protocol: protocol.OpenAIChat, Origin: FailureOriginHTTPResponse, Status: -1, Body: body},
		{Protocol: protocol.OpenAIChat, Origin: FailureOriginHTTPResponse, Status: 70000, Body: body},
		{Protocol: protocol.OpenAIChat, Origin: FailureOriginHTTPResponse, Status: 500, Event: 3, Body: body},
		{Protocol: "not-a-protocol", Origin: FailureOriginHTTPResponse, Status: 500, Body: body},
	} {
		if _, err := ProjectFailure(unit); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("invalid unit %+v error = %v", unit, err)
		}
	}
}

func TestFailureEvidenceFormatVersion(t *testing.T) {
	if FailureEvidenceFormat() != FailureEvidenceFormatVersion {
		t.Fatalf("format = %d, want %d", FailureEvidenceFormat(), FailureEvidenceFormatVersion)
	}
	if err := verifyFailureEvidenceFormat(FailureEvidenceFormatVersion); err != nil {
		t.Fatalf("same format rejected: %v", err)
	}
	if err := verifyFailureEvidenceFormat(FailureEvidenceFormatVersion + 1); err == nil || !strings.Contains(err.Error(), "rebuild") {
		t.Fatalf("mismatch error = %v", err)
	}
}
