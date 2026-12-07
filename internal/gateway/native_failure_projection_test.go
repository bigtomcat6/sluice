package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/decisions"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

func nativeFailureProjectionClassifier(t *testing.T, id protocol.ID) upstream.FailureClassifier {
	t.Helper()
	api, ok := configured.APIForProtocol(id)
	if !ok {
		t.Fatalf("no compiled API spelling for %s", id)
	}
	return upstream.NewFailureClassifier(configured.ProviderSpec{API: api})
}

type nativeFailureProjectionRun struct {
	result   RelayResult
	wire     []byte
	err      error
	messages []string
}

func nativeFailureProjectionRelay(
	t *testing.T,
	factory func(*relayRun) nativeResponseCodec,
	upstreamID, clientID protocol.ID,
	body []byte,
	mutate func(*RelayOptions),
) nativeFailureProjectionRun {
	t.Helper()
	responseSeamWithFactory(t, factory)
	run := nativeFailureProjectionRun{messages: []string{}}
	result, wire, err := responseSeamRelay(t, upstreamID, clientID, body, func(options *RelayOptions) {
		options.FailureClassifier = nativeFailureProjectionClassifier(t, upstreamID)
		options.OnUpstreamFailure = func(message string) { run.messages = append(run.messages, message) }
		if mutate != nil {
			mutate(options)
		}
	})
	run.result, run.wire, run.err = result, wire, err
	return run
}

// The typed failure projection is used only for an actual tagged/native
// non-stream success body that the Rust decoder rejects. The same body through
// the frozen Go oracle must produce the same finite class, evidence, health
// policy, diagnostic, client body and transient message, with no upstream text
// on the error, result or wire.
func TestRustNativeFailureProjectionMatchesGoOracle(t *testing.T) {
	const sentinel = "TEST_ONLY_PROJECTED_NATIVE_FAILURE_SENTINEL"
	exactBound := func(body string) string {
		return body + strings.Repeat(" ", decisions.FailureEvidenceMaxUnitBytes-len(body))
	}
	for _, tc := range []struct {
		name       string
		upstreamID protocol.ID
		clientID   protocol.ID
		body       string
		want       upstream.Failure
		wantText   string
		sentBody   []byte
	}{
		{
			name:       "messages temporary",
			upstreamID: protocol.AnthropicMessages,
			clientID:   protocol.OpenAIChat,
			body:       `{"type":"error","error":{"type":"overloaded_error","message":"` + sentinel + `"}}`,
			want: upstream.Failure{
				Class: upstream.FailureTemporary, Evidence: upstream.EvidenceNativeProtocol,
				Scope: upstream.ScopeCandidate, Penalty: upstream.PenaltyT30,
			},
			wantText: sentinel,
		},
		{
			name:       "messages permission stays shared at a success status",
			upstreamID: protocol.AnthropicMessages,
			clientID:   protocol.OpenAIChat,
			body:       `{"type":"error","error":{"type":"permission_error","message":"` + sentinel + `"}}`,
			want: upstream.Failure{
				Class: upstream.FailureUnknown403, Evidence: upstream.EvidenceNativeProtocol,
				Scope: upstream.ScopeCandidate, Penalty: upstream.PenaltyC60,
			},
			wantText: sentinel,
		},
		{
			name:       "messages quota keeps pre-commit evidence",
			upstreamID: protocol.AnthropicMessages,
			clientID:   protocol.OpenAIChat,
			body:       `{"type":"error","error":{"type":"billing_error","message":"` + sentinel + `"}}`,
			want: upstream.Failure{
				Class: upstream.FailureQuota, Evidence: upstream.EvidenceNativeProtocol,
				Scope: upstream.ScopeCandidate, Penalty: upstream.PenaltyC60,
			},
			wantText: sentinel,
		},
		{
			name:       "responses quota",
			upstreamID: protocol.OpenAIResponses,
			clientID:   protocol.OpenAIChat,
			body:       `{"error":{"type":"insufficient_quota","message":"` + sentinel + `"}}`,
			want: upstream.Failure{
				Class: upstream.FailureQuota, Evidence: upstream.EvidenceNativeProtocol,
				Scope: upstream.ScopeCandidate, Penalty: upstream.PenaltyC60,
			},
			wantText: sentinel,
		},
		{
			name:       "responses rate",
			upstreamID: protocol.OpenAIResponses,
			clientID:   protocol.OpenAIChat,
			body:       `{"error":{"code":"rate_limit_exceeded","message":"` + sentinel + `"}}`,
			want: upstream.Failure{
				Class: upstream.FailureRateLimit, Evidence: upstream.EvidenceNativeProtocol,
				Scope: upstream.ScopeCandidate, Penalty: upstream.PenaltyR,
			},
			wantText: sentinel,
		},
		{
			name:       "responses failed nested",
			upstreamID: protocol.OpenAIResponses,
			clientID:   protocol.AnthropicMessages,
			body:       `{"type":"response.failed","response":{"error":{"code":"server_error","message":"` + sentinel + `"}}}`,
			want: upstream.Failure{
				Class: upstream.FailureTemporary, Evidence: upstream.EvidenceNativeProtocol,
				Scope: upstream.ScopeCandidate, Penalty: upstream.PenaltyT30,
			},
			wantText: sentinel,
		},
		{
			name:       "responses typed error",
			upstreamID: protocol.OpenAIResponses,
			clientID:   protocol.OpenAIChat,
			body:       `{"type":"error","code":"authentication_error","message":"` + sentinel + `"}`,
			want: upstream.Failure{
				Class: upstream.FailureUnknown401, Evidence: upstream.EvidenceNativeProtocol,
				Scope: upstream.ScopeCandidate, Penalty: upstream.PenaltyC60,
			},
			wantText: sentinel,
		},
		{
			name:       "gemini unavailable",
			upstreamID: protocol.Gemini,
			clientID:   protocol.AnthropicMessages,
			body:       `{"error":{"code":503,"status":"UNAVAILABLE","message":"` + sentinel + `"}}`,
			want: upstream.Failure{
				Class: upstream.FailureTemporary, Evidence: upstream.EvidenceNativeProtocol,
				Scope: upstream.ScopeCandidate, Penalty: upstream.PenaltyT30,
			},
			wantText: sentinel,
		},
		{
			name:       "chat structured context",
			upstreamID: protocol.OpenAIChat,
			clientID:   protocol.AnthropicMessages,
			body:       `{"error":{"code":"context_length_exceeded","message":"` + sentinel + `"}}`,
			want: upstream.Failure{
				Class: upstream.FailureContext, Evidence: upstream.EvidenceChatProtocol,
			},
			wantText: sentinel,
		},
		{
			name:       "chat status candidate is not promoted at a success body",
			upstreamID: protocol.OpenAIChat,
			clientID:   protocol.AnthropicMessages,
			body:       `{"error":{"code":500,"message":"` + sentinel + `"}}`,
			wantText:   sentinel,
		},
		{
			name:       "ollama string carries only a message",
			upstreamID: protocol.Ollama,
			clientID:   protocol.OpenAIChat,
			body:       `{"error":"` + sentinel + `"}`,
			wantText:   sentinel,
		},
		{
			name:       "malformed body establishes nothing",
			upstreamID: protocol.AnthropicMessages,
			clientID:   protocol.OpenAIChat,
			body:       `{"type":"error","error":`,
		},
		{
			name:       "declared envelope with no class stays undeclared",
			upstreamID: protocol.AnthropicMessages,
			clientID:   protocol.OpenAIChat,
			body:       `{"type":"error","error":{}}`,
		},
		{
			name:       "failed response status with no class stays undeclared",
			upstreamID: protocol.OpenAIResponses,
			clientID:   protocol.OpenAIChat,
			body:       `{"status":"failed"}`,
		},
		{
			name:       "foreign protocol shape keeps only its message",
			upstreamID: protocol.OpenAIResponses,
			clientID:   protocol.OpenAIChat,
			body:       `{"type":"error","error":{"type":"overloaded_error","message":"` + sentinel + `"}}`,
			wantText:   sentinel,
		},
		{
			name:       "success-body unknown field is not sent-field evidence",
			upstreamID: protocol.OpenAIChat,
			clientID:   protocol.AnthropicMessages,
			body:       `{"error":{"type":"unsupported_parameter","param":"store"}}`,
			sentBody:   []byte(`{"store":true}`),
		},
		{
			name:       "exact error-unit bound",
			upstreamID: protocol.AnthropicMessages,
			clientID:   protocol.OpenAIChat,
			body:       exactBound(`{"type":"error","error":{"type":"overloaded_error","message":"` + sentinel + `"}}`),
			want: upstream.Failure{
				Class: upstream.FailureTemporary, Evidence: upstream.EvidenceNativeProtocol,
				Scope: upstream.ScopeCandidate, Penalty: upstream.PenaltyT30,
			},
			wantText: sentinel,
		},
		{
			name:       "over the error-unit bound establishes nothing",
			upstreamID: protocol.AnthropicMessages,
			clientID:   protocol.OpenAIChat,
			body:       strings.Repeat(" ", decisions.FailureEvidenceMaxUnitBytes+1),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseline := nativeFailureProjectionRelay(t, frozenGoResponseFactory, tc.upstreamID, tc.clientID, []byte(tc.body), func(options *RelayOptions) {
				options.SentBody = tc.sentBody
			})

			operations, observe := rustResponseObserver()
			candidate := nativeFailureProjectionRelay(t, rustResponseFactory(observe), tc.upstreamID, tc.clientID, []byte(tc.body), func(options *RelayOptions) {
				options.SentBody = tc.sentBody
			})

			if len(*operations) != 1 ||
				(*operations)[0] != "response-events-decode "+string(tc.upstreamID)+"->"+string(tc.clientID) {
				t.Fatalf("candidate operations = %v, want one Rust decode and no Go parse", *operations)
			}
			assertNativeFailureProjectionParity(t, tc.want, tc.wantText, baseline, candidate, sentinel)
		})
	}
}

func assertNativeFailureProjectionParity(
	t *testing.T,
	want upstream.Failure,
	wantText string,
	baseline, candidate nativeFailureProjectionRun,
	sentinel string,
) {
	t.Helper()
	if baseline.err == nil || candidate.err == nil {
		t.Fatalf("errors baseline=%v candidate=%v, want the local protocol rejection", baseline.err, candidate.err)
	}
	if baseline.err.Error() != candidate.err.Error() {
		t.Fatalf("error differs:\nbaseline=%v\ncandidate=%v", baseline.err, candidate.err)
	}
	var candidateRelayErr *RelayError
	if !errors.As(candidate.err, &candidateRelayErr) || candidateRelayErr.Code != CodeUpstreamProtocolMismatch {
		t.Fatalf("candidate error = %v, want %s", candidate.err, CodeUpstreamProtocolMismatch)
	}
	if candidate.result.TerminalState != TerminalFailed || candidate.result.ErrorCode != CodeUpstreamProtocolMismatch ||
		candidate.result.Diagnostic != DiagnosticStream || candidate.result.BusinessSuccess {
		t.Fatalf("candidate result = %+v", candidate.result)
	}
	if candidate.result.UpstreamStatus != http.StatusOK || candidate.result.DownstreamStatus != http.StatusBadGateway ||
		candidate.result.CommitState != CommitYes {
		t.Fatalf("candidate status/commit = %d/%d/%s", candidate.result.UpstreamStatus, candidate.result.DownstreamStatus, candidate.result.CommitState)
	}
	if baseline.result.BytesForwarded != candidate.result.BytesForwarded ||
		candidate.result.BytesForwarded != int64(len(candidate.wire)) {
		t.Fatalf("forwarded bytes baseline=%d candidate=%d wire=%d",
			baseline.result.BytesForwarded, candidate.result.BytesForwarded, len(candidate.wire))
	}
	if !reflect.DeepEqual(baseline.result.Failure, candidate.result.Failure) {
		t.Fatalf("failure differs:\nbaseline=%+v\ncandidate=%+v", baseline.result.Failure, candidate.result.Failure)
	}
	if candidate.result.Failure != want {
		t.Fatalf("candidate failure = %+v, want %+v", candidate.result.Failure, want)
	}
	wantDeclared := want.Class != upstream.FailureNone
	if candidate.result.declaredUpstreamFailure != wantDeclared ||
		candidate.result.UpstreamFailure() != wantDeclared {
		t.Fatalf("declared=%t upstreamFailure=%t, want %t",
			candidate.result.declaredUpstreamFailure, candidate.result.UpstreamFailure(), wantDeclared)
	}
	wantQuota := want.Class == upstream.FailureQuota
	if candidate.result.QuotaEvidence() != wantQuota || baseline.result.QuotaEvidence() != wantQuota {
		t.Fatalf("quota evidence baseline=%t candidate=%t, want %t",
			baseline.result.QuotaEvidence(), candidate.result.QuotaEvidence(), wantQuota)
	}
	if candidate.result.QuotaSignal() || candidate.result.InsufficientCredits() {
		t.Fatalf("candidate invented a success-body signal: quota=%t credits=%t",
			candidate.result.QuotaSignal(), candidate.result.InsufficientCredits())
	}
	if candidate.result.RawUsage != nil || candidate.result.Recovery != (upstream.RecoveryEvidence{}) {
		t.Fatalf("candidate invented usage/recovery: usage=%q recovery=%+v",
			candidate.result.RawUsage, candidate.result.Recovery)
	}
	if !bytes.Equal(baseline.wire, candidate.wire) {
		t.Fatalf("client wire differs:\nbaseline=%s\ncandidate=%s", baseline.wire, candidate.wire)
	}
	if len(candidate.wire) == 0 {
		t.Fatalf("candidate local error body is empty")
	}
	if !reflect.DeepEqual(baseline.messages, candidate.messages) {
		t.Fatalf("message sink value differs baseline=%v candidate=%v", baseline.messages, candidate.messages)
	}
	if len(candidate.messages) > 1 {
		t.Fatalf("message sink called %d times", len(candidate.messages))
	}
	gotText := ""
	if len(candidate.messages) == 1 {
		gotText = candidate.messages[0]
	}
	if gotText != wantText {
		t.Fatalf("transient message = %q, want %q", gotText, wantText)
	}
	if sentinel != "" {
		if strings.Contains(candidate.err.Error(), sentinel) || bytes.Contains(candidate.wire, []byte(sentinel)) ||
			strings.Contains(fmt.Sprintf("%+v", candidate.result), sentinel) {
			t.Fatalf("upstream text escaped: err=%v wire=%s result=%+v", candidate.err, candidate.wire, candidate.result)
		}
	}
}

// Eligible same-protocol raw Responses success keeps the Go validator for the
// exact success bytes, but a rejected HTTP-200 error body must take the linked
// Rust typed projection instead of the Go classifier. The spy wraps the real
// Rust call so a green run proves both the selected path and the resulting Go
// policy, attempt and transient-message semantics.
func TestRawResponsesFailureUsesTypedProjection(t *testing.T) {
	const sentinel = "TEST_ONLY_RAW_RESPONSES_FAILURE_SENTINEL"
	body := []byte(`{"error":{"code":"context_length_exceeded","message":"` + sentinel + `"}}`)

	var units []decisions.FailureUnit
	previous := projectNativeFailure
	projectNativeFailure = func(unit decisions.FailureUnit) (decisions.FailureProjection, error) {
		units = append(units, unit)
		return decisions.ProjectFailure(unit)
	}
	t.Cleanup(func() { projectNativeFailure = previous })

	var messages []string
	result, wire, err := responseSeamRelay(t, protocol.OpenAIResponses, protocol.OpenAIResponses, body, func(options *RelayOptions) {
		options.FailureClassifier = nativeFailureProjectionClassifier(t, protocol.OpenAIResponses)
		options.OnUpstreamFailure = func(message string) { messages = append(messages, message) }
	})

	if len(units) != 1 {
		t.Fatalf("typed projections = %d, want one for the rejected raw HTTP-200 body", len(units))
	}
	unit := units[0]
	if unit.Protocol != protocol.OpenAIResponses || unit.Origin != decisions.FailureOriginSuccessBody ||
		unit.Status != http.StatusOK || !bytes.Equal(unit.Body, body) {
		t.Fatalf("projection unit = %+v", unit)
	}

	if err == nil {
		t.Fatal("relay accepted an error envelope as a raw Responses success")
	}
	var relayErr *RelayError
	if !errors.As(err, &relayErr) || relayErr.Code != CodeUpstreamProtocolMismatch {
		t.Fatalf("relay error = %v, want %s", err, CodeUpstreamProtocolMismatch)
	}
	wantFailure := upstream.ApplyProjectedFailure(
		upstream.FailureContext, upstream.EvidenceNativeProtocol, false,
		upstream.EnvelopeResponses, http.StatusOK,
	)
	if result.Failure != wantFailure || result.ErrorCode != CodeUpstreamProtocolMismatch ||
		result.TerminalState != TerminalFailed || result.BusinessSuccess ||
		result.DownstreamStatus != http.StatusBadGateway || result.CommitState != CommitYes {
		t.Fatalf("result = %+v, want failure %+v", result, wantFailure)
	}
	if !result.declaredUpstreamFailure || !result.UpstreamFailure() {
		t.Fatalf("declared=%t upstreamFailure=%t, want a declared context veto",
			result.declaredUpstreamFailure, result.UpstreamFailure())
	}
	if result.QuotaEvidence() || result.QuotaSignal() || result.InsufficientCredits() {
		t.Fatalf("raw rejection invented quota evidence: %+v", result)
	}
	if !reflect.DeepEqual(messages, []string{sentinel}) {
		t.Fatalf("transient messages = %v, want the typed projection-owned message", messages)
	}
	if strings.Contains(err.Error(), sentinel) || bytes.Contains(wire, []byte(sentinel)) ||
		strings.Contains(fmt.Sprintf("%+v", result), sentinel) {
		t.Fatalf("upstream text escaped: err=%v wire=%s result=%+v", err, wire, result)
	}
}

// A 2xx other than 200 is still a success body. The actual HTTP status stays
// audit evidence while the local rejection and the typed failure match.
func TestRustNativeFailureProjectionKeepsActualSuccessStatus(t *testing.T) {
	const sentinel = "TEST_ONLY_PROJECTED_CREATED_SENTINEL"
	body := []byte(`{"type":"error","error":{"type":"billing_error","message":"` + sentinel + `"}}`)
	run := func(t *testing.T, factory func(*relayRun) nativeResponseCodec) (RelayResult, []byte, error) {
		t.Helper()
		responseSeamWithFactory(t, factory)
		response := jsonResponse(body)
		response.StatusCode = http.StatusCreated
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, response, RelayOptions{
			RequestID:         testRequestID,
			ClientProtocol:    protocol.OpenAIChat,
			UpstreamProtocol:  protocol.AnthropicMessages,
			FailureClassifier: nativeFailureProjectionClassifier(t, protocol.AnthropicMessages),
		})
		return result, recorder.Body.Bytes(), err
	}

	baseline, baselineWire, baselineErr := run(t, frozenGoResponseFactory)
	operations, observe := rustResponseObserver()
	candidate, candidateWire, candidateErr := run(t, rustResponseFactory(observe))

	if len(*operations) != 1 {
		t.Fatalf("candidate operations = %v", *operations)
	}
	if baselineErr == nil || candidateErr == nil || baselineErr.Error() != candidateErr.Error() {
		t.Fatalf("errors baseline=%v candidate=%v", baselineErr, candidateErr)
	}
	if baseline.UpstreamStatus != http.StatusCreated || candidate.UpstreamStatus != http.StatusCreated ||
		candidate.DownstreamStatus != http.StatusBadGateway {
		t.Fatalf("status baseline=%d candidate=%d/%d", baseline.UpstreamStatus, candidate.UpstreamStatus, candidate.DownstreamStatus)
	}
	if !reflect.DeepEqual(baseline.Failure, candidate.Failure) || candidate.Failure.Class != upstream.FailureQuota {
		t.Fatalf("failure differs:\nbaseline=%+v\ncandidate=%+v", baseline.Failure, candidate.Failure)
	}
	if !candidate.QuotaEvidence() || !bytes.Equal(baselineWire, candidateWire) {
		t.Fatalf("quota evidence/wire baseline=%+v candidate=%+v", baseline.QuotaEvidence(), candidate.QuotaEvidence())
	}
}

// A downstream write failure still classifies the same bounded unit before the
// local commit attempt. The finite evidence and quota fact must survive the
// failed write exactly as they do on the Go oracle.
func TestRustNativeFailureProjectionDownstreamWriteFailure(t *testing.T) {
	const sentinel = "TEST_ONLY_PROJECTED_FAILURE_WRITE_SENTINEL"
	body := []byte(`{"type":"error","error":{"type":"billing_error","message":"` + sentinel + `"}}`)
	run := func(t *testing.T, factory func(*relayRun) nativeResponseCodec) (RelayResult, error, []string) {
		t.Helper()
		responseSeamWithFactory(t, factory)
		var messages []string
		result, err := Relay(context.Background(), &failingWriter{}, jsonResponse(body), RelayOptions{
			RequestID:         testRequestID,
			ClientProtocol:    protocol.OpenAIChat,
			UpstreamProtocol:  protocol.AnthropicMessages,
			FailureClassifier: nativeFailureProjectionClassifier(t, protocol.AnthropicMessages),
			OnUpstreamFailure: func(message string) { messages = append(messages, message) },
		})
		return result, err, messages
	}

	baseline, baselineErr, baselineMessages := run(t, frozenGoResponseFactory)
	operations, observe := rustResponseObserver()
	candidate, candidateErr, candidateMessages := run(t, rustResponseFactory(observe))

	if len(*operations) != 1 || (*operations)[0] != "response-events-decode anthropic-messages->openai-chat" {
		t.Fatalf("candidate operations = %v", *operations)
	}
	for name, err := range map[string]error{"baseline": baselineErr, "candidate": candidateErr} {
		var relayErr *RelayError
		if !errors.As(err, &relayErr) || relayErr.Code != CodeDownstreamWriteFailed {
			t.Fatalf("%s error = %v, want %s", name, err, CodeDownstreamWriteFailed)
		}
	}
	if !reflect.DeepEqual(baseline.Failure, candidate.Failure) ||
		candidate.Failure.Class != upstream.FailureQuota {
		t.Fatalf("failure differs:\nbaseline=%+v\ncandidate=%+v", baseline.Failure, candidate.Failure)
	}
	if !baseline.QuotaEvidence() || !candidate.QuotaEvidence() || !candidate.declaredUpstreamFailure {
		t.Fatalf("failure evidence was lost: baseline=%+v candidate=%+v", baseline, candidate)
	}
	if !reflect.DeepEqual(baselineMessages, candidateMessages) || len(candidateMessages) != 1 || candidateMessages[0] != sentinel {
		t.Fatalf("message sink baseline=%v candidate=%v", baselineMessages, candidateMessages)
	}
	if strings.Contains(candidateErr.Error(), sentinel) || strings.Contains(fmt.Sprintf("%+v", candidate), sentinel) {
		t.Fatalf("upstream text escaped: err=%v result=%+v", candidateErr, candidate)
	}
}

// A sensitive carry forbids the transient detail sink on both backends. The
// finite failure evidence itself is unaffected.
func TestRustNativeFailureProjectionSensitiveCarrySuppressesMessage(t *testing.T) {
	const sentinel = "TEST_ONLY_PROJECTED_FAILURE_SENSITIVE_SENTINEL"
	body := []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"` + sentinel + `"}}`)
	run := func(t *testing.T, factory func(*relayRun) nativeResponseCodec) (RelayResult, []byte, error, int) {
		t.Helper()
		responseSeamWithFactory(t, factory)
		messages := 0
		options := func(options *RelayOptions) {
			options.FailureClassifier = nativeFailureProjectionClassifier(t, protocol.AnthropicMessages)
			options.SensitiveCarry = true
			options.OnUpstreamFailure = func(string) { messages++ }
		}
		result, wire, err := responseSeamRelay(t, protocol.AnthropicMessages, protocol.OpenAIChat, body, options)
		return result, wire, err, messages
	}

	baseline, baselineWire, baselineErr, baselineMessages := run(t, frozenGoResponseFactory)
	operations, observe := rustResponseObserver()
	candidate, candidateWire, candidateErr, candidateMessages := run(t, rustResponseFactory(observe))

	if len(*operations) != 1 {
		t.Fatalf("candidate operations = %v", *operations)
	}
	if baselineErr == nil || candidateErr == nil || baselineErr.Error() != candidateErr.Error() {
		t.Fatalf("errors baseline=%v candidate=%v", baselineErr, candidateErr)
	}
	if baselineMessages != 0 || candidateMessages != 0 {
		t.Fatalf("sensitive carry reported a message: baseline=%d candidate=%d", baselineMessages, candidateMessages)
	}
	if !reflect.DeepEqual(baseline.Failure, candidate.Failure) ||
		candidate.Failure.Class != upstream.FailureRateLimit {
		t.Fatalf("failure differs:\nbaseline=%+v\ncandidate=%+v", baseline.Failure, candidate.Failure)
	}
	if !bytes.Equal(baselineWire, candidateWire) ||
		bytes.Contains(candidateWire, []byte(sentinel)) || strings.Contains(candidateErr.Error(), sentinel) {
		t.Fatalf("wire/error differs or leaked: baseline=%s candidate=%s err=%v", baselineWire, candidateWire, candidateErr)
	}
}

// projectionErrorCodec proves that a failed projection is not a classification.
// It is a narrow double for the bridge boundary, not a second decoder.
type projectionErrorCodec struct {
	inner nativeResponseCodec
}

func (c projectionErrorCodec) Decode(body []byte) (nativeResponseDecoded, error) {
	return c.inner.Decode(body)
}

func (c projectionErrorCodec) Encode(decoded nativeResponseDecoded) ([]byte, error) {
	return c.inner.Encode(decoded)
}

func (c projectionErrorCodec) AllowsGoErrorClassification() bool {
	return c.inner.AllowsGoErrorClassification()
}

func (c projectionErrorCodec) ProjectFailure(decisions.FailureUnit) (decisions.FailureProjection, error) {
	return decisions.FailureProjection{}, decisions.ErrFailureEvidenceTooLarge
}

func (c projectionErrorCodec) Release() { c.inner.Release() }

// A projection transport failure or over-bound unit establishes no class,
// message or declared fact, and adds no diagnostic of its own. The relay keeps
// the same local protocol rejection it uses for any unproven body.
func TestRustNativeFailureProjectionFailureStaysUnproven(t *testing.T) {
	const sentinel = "TEST_ONLY_PROJECTION_BRIDGE_FAILURE_SENTINEL"
	body := []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"` + sentinel + `"}}`)
	operations, observe := rustResponseObserver()
	responseSeamWithFactory(t, func(r *relayRun) nativeResponseCodec {
		return projectionErrorCodec{inner: rustNativeResponseCodec{upstream: r.upstreamID, client: r.clientID, observe: observe}}
	})
	messages := []string{}
	result, wire, err := responseSeamRelay(t, protocol.AnthropicMessages, protocol.OpenAIChat, body, func(options *RelayOptions) {
		options.FailureClassifier = nativeFailureProjectionClassifier(t, protocol.AnthropicMessages)
		options.OnUpstreamFailure = func(message string) { messages = append(messages, message) }
	})
	if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamProtocolMismatch ||
		result.Diagnostic != DiagnosticStream || result.DownstreamStatus != http.StatusBadGateway {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if result.Failure != (upstream.Failure{}) || result.declaredUpstreamFailure || result.UpstreamFailure() ||
		result.QuotaEvidence() || result.QuotaSignal() || result.InsufficientCredits() {
		t.Fatalf("bridge failure invented evidence: %+v", result)
	}
	if len(messages) != 0 || strings.Contains(err.Error(), sentinel) || bytes.Contains(wire, []byte(sentinel)) {
		t.Fatalf("bridge failure leaked or reported: messages=%v err=%v wire=%s", messages, err, wire)
	}
	if len(*operations) != 1 {
		t.Fatalf("operations = %v", *operations)
	}
}

// projectionOnlyCodec is a comparable backend that already carries the
// projection capability. The selection helper must return it unchanged.
type projectionOnlyCodec struct {
	marker *int
}

func (projectionOnlyCodec) Decode([]byte) (nativeResponseDecoded, error) {
	return nativeResponseDecoded{}, nil
}

func (projectionOnlyCodec) Encode(nativeResponseDecoded) ([]byte, error) { return nil, nil }
func (projectionOnlyCodec) AllowsGoErrorClassification() bool            { return false }
func (projectionOnlyCodec) ProjectFailure(decisions.FailureUnit) (decisions.FailureProjection, error) {
	return decisions.FailureProjection{}, nil
}
func (projectionOnlyCodec) Release() {}

// projectionMessageCodec is a narrow boundary double: its body would yield a
// different class and message through the Go reader, so the result and sink
// prove which reader actually produced the evidence.
type projectionMessageCodec struct {
	inner   nativeResponseCodec
	message string
}

func (c projectionMessageCodec) Decode(body []byte) (nativeResponseDecoded, error) {
	return c.inner.Decode(body)
}

func (c projectionMessageCodec) Encode(decoded nativeResponseDecoded) ([]byte, error) {
	return c.inner.Encode(decoded)
}

func (c projectionMessageCodec) AllowsGoErrorClassification() bool {
	return c.inner.AllowsGoErrorClassification()
}

func (c projectionMessageCodec) ProjectFailure(decisions.FailureUnit) (decisions.FailureProjection, error) {
	return decisions.FailureProjection{
		Class:           decisions.FailureClassRateLimit,
		Evidence:        decisions.FailureEvidenceNativeProtocol,
		UpstreamMessage: c.message,
	}, nil
}

func (c projectionMessageCodec) Release() { c.inner.Release() }

// The tagged backend's projection is the only reader of the bounded unit. A Go
// parse of the same body would produce another class and message, so neither
// may appear in the result, sink or client surface.
func TestRustNativeFailureProjectionOwnsTheMessage(t *testing.T) {
	const bodyMessage = "TEST_ONLY_GO_PARSED_BODY_MESSAGE"
	const projectionMessage = "TEST_ONLY_RUST_PROJECTED_MESSAGE"
	body := []byte(`{"type":"error","error":{"type":"overloaded_error","message":"` + bodyMessage + `"}}`)
	responseSeamWithFactory(t, func(r *relayRun) nativeResponseCodec {
		return projectionMessageCodec{
			inner:   rustNativeResponseCodec{upstream: r.upstreamID, client: r.clientID},
			message: projectionMessage,
		}
	})
	var messages []string
	result, wire, err := responseSeamRelay(t, protocol.AnthropicMessages, protocol.OpenAIChat, body, func(options *RelayOptions) {
		options.FailureClassifier = nativeFailureProjectionClassifier(t, protocol.AnthropicMessages)
		options.OnUpstreamFailure = func(message string) { messages = append(messages, message) }
	})
	if err == nil || result.Failure.Class != upstream.FailureRateLimit ||
		result.Failure.Evidence != upstream.EvidenceNativeProtocol {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(messages) != 1 || messages[0] != projectionMessage {
		t.Fatalf("transient messages = %v, want only the projection-owned value", messages)
	}
	if strings.Contains(err.Error(), bodyMessage) || bytes.Contains(wire, []byte(bodyMessage)) ||
		strings.Contains(fmt.Sprintf("%+v", result), bodyMessage) {
		t.Fatalf("the Go-parsed body message escaped: err=%v wire=%s result=%+v", err, wire, result)
	}
}

// The selection hook leaves the Go oracle untouched and gives a non-Go backend
// exactly the projection capability. It never authorizes the Go parse.
func TestNativeFailureProjectionSelection(t *testing.T) {
	goCodec := withNativeFailureProjection(goNativeResponseCodec{})
	if _, ok := goCodec.(goNativeResponseCodec); !ok {
		t.Fatalf("Go oracle was wrapped: %T", goCodec)
	}
	rawResponses := withNativeFailureProjection(rawResponsesNativeResponseCodec{
		goNativeResponseCodec: goNativeResponseCodec{
			upstream: protocol.OpenAIResponses,
			client:   protocol.OpenAIResponses,
		},
	})
	if rawResponses.AllowsGoErrorClassification() {
		t.Fatal("raw Responses success validator enabled the Go error parse")
	}
	if _, ok := rawResponses.(nativeFailureProjector); !ok {
		t.Fatalf("raw Responses success validator has no projection capability: %T", rawResponses)
	}
	wrapped := withNativeFailureProjection(rustNativeResponseCodec{})
	if _, ok := wrapped.(nativeFailureProjector); !ok {
		t.Fatalf("non-Go backend has no projection capability: %T", wrapped)
	}
	if wrapped.AllowsGoErrorClassification() {
		t.Fatal("projection capability enabled the Go parse")
	}
	existing := projectionOnlyCodec{marker: new(int)}
	if again := withNativeFailureProjection(existing); again != existing {
		t.Fatalf("existing projection capability was wrapped: %T", again)
	}
}
