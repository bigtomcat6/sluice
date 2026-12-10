package gateway

// T8 synthetic fixtures only: every model, answer and value below is neutral
// and does not claim that a real vendor, product or model produced it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

const systemOneRelayModel = "synthetic-upstream-model"

const systemOneRelayFixture = `{"model":"synthetic-upstream-model","answers":{"pick":{"type":"choice","choice":"first","confidence":0.9,"note":"<>&\u4e2d"},"rate":{"type":"score","score":0,"probabilities":{"a":0.5,"b":1}},"risk":{"type":"noul","noul":0}},"extra_member":{"big":123456789012345678901234567890,"exponent":1.2300e+45,"tiny":1e-1000,"negzero":-0.0},"usage":{"input_tokens":7,"output_tokens":3}}`

func systemOneRelayOptions() RelayOptions {
	return RelayOptions{
		RequestID:         testRequestID,
		ProviderID:        "a",
		ExpectedStream:    false,
		ClientProtocol:    protocol.SystemOne,
		UpstreamProtocol:  protocol.SystemOne,
		FailureClassifier: upstream.NewFailureClassifier(configured.ProviderSpec{API: "system-one"}),
	}
}

func decodeSystemOneRelayError(t *testing.T, rec *httptest.ResponseRecorder) (code, message string) {
	t.Helper()
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("client error is not a System One envelope: %v body=%s", err, rec.Body.String())
	}
	return envelope.Error.Code, envelope.Error.Message
}

// systemOneReadError yields data and then a non-EOF read error, so a complete
// or partial body followed by a transport failure cannot be mistaken for EOF.
type systemOneReadError struct {
	data []byte
	err  error
}

func (r *systemOneReadError) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

func assertSystemOneRelayError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string, forbidden ...string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("downstream status = %d, want %d", rec.Code, status)
	}
	gotCode, message := decodeSystemOneRelayError(t, rec)
	if gotCode != code || message == "" {
		t.Fatalf("client error = %q %q, want code %q with a fixed message", gotCode, message, code)
	}
	for _, value := range forbidden {
		if value != "" && strings.Contains(rec.Body.String(), value) {
			t.Fatalf("client error reflected upstream content %q: %s", value, rec.Body.String())
		}
	}
}

func TestSystemOneNativeRelay(t *testing.T) {
	t.Run("raw answers are byte-preserving business output", func(t *testing.T) {
		callbacks := 0
		options := systemOneRelayOptions()
		options.OnFirstSemantic = func() { callbacks++ }

		body := newObserveBody(bytes.NewReader([]byte(systemOneRelayFixture)))
		resp := jsonResponse(nil)
		resp.Body = body
		rec := httptest.NewRecorder()
		result, err := Relay(context.Background(), rec, resp, options)
		if err != nil {
			t.Fatalf("System One relay failed: %v", err)
		}
		if result.TerminalState != TerminalCompleted || !result.BusinessSuccess || result.CommitState != CommitYes {
			t.Fatalf("success result = %+v", result)
		}
		if result.UpstreamStatus != http.StatusOK || result.DownstreamStatus != http.StatusOK || rec.Code != http.StatusOK {
			t.Fatalf("status = upstream %d downstream %d client %d", result.UpstreamStatus, result.DownstreamStatus, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("content type = %q, want application/json", got)
		}
		if !bytes.Equal(rec.Body.Bytes(), []byte(systemOneRelayFixture)) {
			t.Fatalf("delivered body was re-encoded:\n got %s\nwant %s", rec.Body.Bytes(), systemOneRelayFixture)
		}
		for _, token := range []string{
			`123456789012345678901234567890`, `1.2300e+45`, `1e-1000`, `-0.0`, `"<>&\u4e2d"`,
			`"score":0`, `"noul":0`, `"probabilities":{"a":0.5,"b":1}`, `"extra_member"`,
		} {
			if !bytes.Contains(rec.Body.Bytes(), []byte(token)) {
				t.Fatalf("delivered body lost raw token %q: %s", token, rec.Body.String())
			}
		}
		if result.BytesForwarded != int64(len(systemOneRelayFixture)) {
			t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, len(systemOneRelayFixture))
		}
		if result.FirstByteAt == nil || result.FirstSemanticAt == nil {
			t.Fatalf("timing facts = first byte %v semantic %v", result.FirstByteAt, result.FirstSemanticAt)
		}
		if callbacks != 1 {
			t.Fatalf("OnFirstSemantic calls = %d, want 1", callbacks)
		}
		if result.ResponseModel == nil || result.ResponseModel.ReturnedModel != systemOneRelayModel ||
			result.ResponseModel.Invalid || result.ResponseModel.ConflictingModel != "" {
			t.Fatalf("model observation = %+v, want %q", result.ResponseModel, systemOneRelayModel)
		}
		if result.Usage == nil || result.Usage.State != usage.UsagePartial ||
			result.Usage.Usage.PromptTokens == nil || *result.Usage.Usage.PromptTokens != 7 ||
			result.Usage.Usage.OutputTokens == nil || *result.Usage.Usage.OutputTokens != 3 ||
			result.Usage.Usage.CachedTokens != nil {
			t.Fatalf("usage observation = %+v, want 7 prompt / 3 output / unknown cache", result.Usage)
		}
		if result.FinishReason != nil {
			t.Fatalf("relay invented finish reason %q", *result.FinishReason)
		}
		if result.RawUsage != nil {
			t.Fatalf("decision relay retained Chat raw usage: %s", result.RawUsage)
		}
		if len(result.PrivacyRestored) != 0 {
			t.Fatalf("nil restorer reported restored counts: %v", result.PrivacyRestored)
		}
		if result.Recovery.Candidate == 0 {
			t.Fatalf("complete delivery carried no candidate recovery: %+v", result.Recovery)
		}
		if body.count.Load() != 1 {
			t.Fatalf("upstream body close count = %d, want exactly 1", body.count.Load())
		}
	})

	t.Run("zero answer values are business output", func(t *testing.T) {
		const body = `{"answers":{"rate":{"score":0},"risk":{"noul":0}},"usage":{"input_tokens":0,"output_tokens":0}}`
		callbacks := 0
		options := systemOneRelayOptions()
		options.OnFirstSemantic = func() { callbacks++ }
		rec := httptest.NewRecorder()
		result, err := Relay(context.Background(), rec, jsonResponse([]byte(body)), options)
		if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
			t.Fatalf("zero-valued answers failed: result=%+v err=%v", result, err)
		}
		if result.FirstSemanticAt == nil || callbacks != 1 {
			t.Fatalf("zero answer semantic facts = %v callbacks=%d", result.FirstSemanticAt, callbacks)
		}
		if !bytes.Equal(rec.Body.Bytes(), []byte(body)) {
			t.Fatalf("zero answer body changed: %s", rec.Body.String())
		}
	})

	t.Run("missing and invalid observations still deliver valid answers", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			body        string
			wantState   usage.UsageState
			wantModel   string
			wantInvalid bool
		}{
			{
				name:      "missing model and usage",
				body:      `{"answers":{"q":{"choice":"a"}}}`,
				wantState: usage.UsageMissing,
			},
			{
				name:        "invalid model",
				body:        `{"model":1,"answers":{"q":{"choice":"a"}}}`,
				wantState:   usage.UsageMissing,
				wantInvalid: true,
			},
			{
				name:      "invalid usage",
				body:      `{"answers":{"q":{"choice":"a"}},"usage":{"input_tokens":"bad","output_tokens":3}}`,
				wantState: usage.UsageInvalid,
			},
			{
				name:      "negative usage",
				body:      `{"answers":{"q":{"score":0}},"usage":{"input_tokens":-1,"output_tokens":3}}`,
				wantState: usage.UsageInvalid,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				result, err := Relay(context.Background(), rec, jsonResponse([]byte(tc.body)), systemOneRelayOptions())
				if err != nil || result.TerminalState != TerminalCompleted || !result.BusinessSuccess {
					t.Fatalf("valid answers were rejected: result=%+v err=%v", result, err)
				}
				if !bytes.Equal(rec.Body.Bytes(), []byte(tc.body)) {
					t.Fatalf("valid answers body changed: %s", rec.Body.String())
				}
				if result.Usage == nil || result.Usage.State != tc.wantState {
					t.Fatalf("usage = %+v, want state %s", result.Usage, tc.wantState)
				}
				if result.ResponseModel == nil || result.ResponseModel.ReturnedModel != tc.wantModel ||
					result.ResponseModel.Invalid != tc.wantInvalid {
					t.Fatalf("model observation = %+v, want %q invalid=%v", result.ResponseModel, tc.wantModel, tc.wantInvalid)
				}
			})
		}
	})
}

func TestSystemOneRelayFailureBoundaries(t *testing.T) {
	const sentinel = "SYSTEM_ONE_RELAY_UPSTREAM_SENTINEL_9f21"

	t.Run("binding rejects cross family and streaming", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			options RelayOptions
		}{
			{
				name:    "decision_to_conversation",
				options: func() RelayOptions { o := systemOneRelayOptions(); o.UpstreamProtocol = protocol.OpenAIChat; return o }(),
			},
			{
				name:    "conversation_to_decision",
				options: func() RelayOptions { o := systemOneRelayOptions(); o.ClientProtocol = protocol.OpenAIChat; return o }(),
			},
			{
				name:    "expected stream",
				options: func() RelayOptions { o := systemOneRelayOptions(); o.ExpectedStream = true; return o }(),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reader := &readCountingBody{reader: bytes.NewReader([]byte(systemOneRelayFixture))}
				resp := jsonResponse(nil)
				resp.Body = reader
				rec := httptest.NewRecorder()
				result, err := Relay(context.Background(), rec, resp, tc.options)
				if err == nil || result.ErrorCode != CodeTransformFailed || result.TerminalState != TerminalFailed {
					t.Fatalf("binding result=%+v err=%v", result, err)
				}
				if result.CommitState != CommitNo || rec.Body.Len() != 0 || reader.reads.Load() != 0 {
					t.Fatalf("rejected binding committed=%s body=%s reads=%d", result.CommitState, rec.Body.String(), reader.reads.Load())
				}
				if result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) {
					t.Fatalf("rejected binding reported success: %+v", result)
				}
			})
		}
	})

	t.Run("HTTP 200 error envelope is a representation failure", func(t *testing.T) {
		body := []byte(`{"error":{"code":"rate_limit_error","message":"` + sentinel + `"},"answers":{"q":{"choice":"a"}}}`)
		observe := newObserveBody(bytes.NewReader(body))
		resp := jsonResponse(nil)
		resp.Body = observe
		rec := httptest.NewRecorder()
		result, err := Relay(context.Background(), rec, resp, systemOneRelayOptions())
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamProtocolMismatch {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if result.UpstreamStatus != http.StatusOK || result.DownstreamStatus != http.StatusBadGateway || result.CommitState != CommitYes {
			t.Fatalf("status = upstream %d downstream %d commit %s", result.UpstreamStatus, result.DownstreamStatus, result.CommitState)
		}
		if result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) || result.FirstSemanticAt != nil {
			t.Fatalf("HTTP 200 error reported success: %+v", result)
		}
		if result.Failure != (upstream.Failure{}) || result.UpstreamFailure() {
			t.Fatalf("HTTP 200 error borrowed a finite failure: %+v", result.Failure)
		}
		if result.ResponseModel != nil || result.Usage != nil || result.RawUsage != nil || len(result.PrivacyRestored) != 0 {
			t.Fatalf("HTTP 200 error recorded observations: %+v", result)
		}
		assertSystemOneRelayError(t, rec, http.StatusBadGateway, CodeUpstreamProtocolMismatch, sentinel, `"answers"`, "rate_limit_error")
		if observe.count.Load() != 1 {
			t.Fatalf("upstream body close count = %d, want 1", observe.count.Load())
		}
	})

	t.Run("successful content with the wrong media type", func(t *testing.T) {
		for _, contentType := range []string{"text/plain", "text/event-stream", "application/x-ndjson", "application/octet-stream"} {
			t.Run(contentType, func(t *testing.T) {
				reader := &readCountingBody{reader: strings.NewReader(`{"answers":{"q":{"choice":"` + sentinel + `"}}}`)}
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{contentType}}, Body: reader}
				rec := httptest.NewRecorder()
				result, err := Relay(context.Background(), rec, resp, systemOneRelayOptions())
				if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch || result.TerminalState != TerminalFailed {
					t.Fatalf("result=%+v err=%v", result, err)
				}
				if reader.reads.Load() != 0 {
					t.Fatalf("media-type mismatch read %d upstream chunks", reader.reads.Load())
				}
				if result.CommitState != CommitYes || result.UpstreamStatus != http.StatusOK || result.DownstreamStatus != http.StatusBadGateway {
					t.Fatalf("status = commit %s upstream %d downstream %d", result.CommitState, result.UpstreamStatus, result.DownstreamStatus)
				}
				assertSystemOneRelayError(t, rec, http.StatusBadGateway, CodeUpstreamProtocolMismatch, sentinel)
			})
		}
	})

	t.Run("invalid representation bodies", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "plain text", body: `not json ` + sentinel},
			{name: "sse payload", body: `data: {"answers":{"q":{"choice":"` + sentinel + `"}}}`},
			{name: "duplicate key", body: `{"answers":{"q":{"choice":"` + sentinel + `"}},"answers":{}}`},
			{name: "invalid unicode", body: `{"answers":{"q":{"choice":"\ud800` + sentinel + `"}}}`},
			{name: "truncated json", body: `{"answers":{"q":{"choice":"` + sentinel + `"}}`},
			{name: "empty answers", body: `{"answers":{}}`},
			{name: "answer without output", body: `{"answers":{"q":{"type":"choice"}}}`},
			{name: "non-object root", body: `[]`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				observe := newObserveBody(bytes.NewReader([]byte(tc.body)))
				resp := jsonResponse(nil)
				resp.Body = observe
				rec := httptest.NewRecorder()
				result, err := Relay(context.Background(), rec, resp, systemOneRelayOptions())
				if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamProtocolMismatch {
					t.Fatalf("result=%+v err=%v", result, err)
				}
				if result.CommitState != CommitYes || result.UpstreamStatus != http.StatusOK || result.DownstreamStatus != http.StatusBadGateway {
					t.Fatalf("status = commit %s upstream %d downstream %d", result.CommitState, result.UpstreamStatus, result.DownstreamStatus)
				}
				if result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) || result.FirstSemanticAt != nil ||
					result.ResponseModel != nil || result.Usage != nil {
					t.Fatalf("invalid body recorded success/observations: %+v", result)
				}
				assertSystemOneRelayError(t, rec, http.StatusBadGateway, CodeUpstreamProtocolMismatch, sentinel)
				if observe.count.Load() != 1 {
					t.Fatalf("upstream body close count = %d, want 1", observe.count.Load())
				}
			})
		}
	})

	t.Run("read failure after data", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			data []byte
		}{
			{name: "complete body then error", data: []byte(systemOneRelayFixture)},
			{name: "partial body then error", data: []byte(`{"answers":{"q":{"choice":"a"`)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				observe := newObserveBody(&systemOneReadError{
					data: tc.data,
					err:  errors.New("synthetic upstream read failure"),
				})
				resp := jsonResponse(nil)
				resp.Body = observe
				rec := httptest.NewRecorder()
				result, err := Relay(context.Background(), rec, resp, systemOneRelayOptions())
				if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamReadFailed {
					t.Fatalf("result=%+v err=%v", result, err)
				}
				if result.CommitState != CommitNo || rec.Body.Len() != 0 {
					t.Fatalf("read failure committed=%s body=%s", result.CommitState, rec.Body.String())
				}
				if result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) ||
					result.ResponseModel != nil || result.Usage != nil {
					t.Fatalf("read failure recorded success: %+v", result)
				}
				if observe.count.Load() != 1 {
					t.Fatalf("upstream body close count = %d, want 1", observe.count.Load())
				}
			})
		}
	})

	t.Run("oversized response fails before commit", func(t *testing.T) {
		prefix := `{"answers":{"q":{"choice":"a"}},"pad":"`
		over := io.MultiReader(
			strings.NewReader(prefix),
			io.LimitReader(zeroReader{}, MaxNonStreamResponseBytes),
		)
		observe := newObserveBody(over)
		resp := jsonResponse(nil)
		resp.Body = observe
		rec := httptest.NewRecorder()
		result, err := Relay(context.Background(), rec, resp, systemOneRelayOptions())
		if err == nil || result.ErrorCode != CodeResponseTooLarge || result.TerminalState != TerminalFailed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if result.CommitState != CommitNo || rec.Body.Len() != 0 || result.BusinessSuccess {
			t.Fatalf("oversized response committed=%s body=%s", result.CommitState, rec.Body.String())
		}
		if observe.count.Load() != 1 {
			t.Fatalf("upstream body close count = %d, want 1", observe.count.Load())
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		observe := newObserveBody(bytes.NewReader([]byte(systemOneRelayFixture)))
		resp := jsonResponse(nil)
		resp.Body = observe
		rec := httptest.NewRecorder()
		result, err := Relay(ctx, rec, resp, systemOneRelayOptions())
		if err == nil || result.TerminalState != TerminalCancelled || result.ErrorCode != CodeCancelled {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if result.CommitState != CommitNo || rec.Body.Len() != 0 || result.BusinessSuccess {
			t.Fatalf("cancelled relay committed=%s body=%s", result.CommitState, rec.Body.String())
		}
		if observe.count.Load() != 1 {
			t.Fatalf("upstream body close count = %d, want exactly 1", observe.count.Load())
		}
	})

	t.Run("idle timeout", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pw.Close()
		resp := jsonResponse(nil)
		resp.Body = pr
		done := make(chan RelayResult, 1)
		go func() {
			result, _ := relayWith(context.Background(), httptest.NewRecorder(), resp, systemOneRelayOptions(), relayTimeouts{
				write: time.Second,
				idle:  50 * time.Millisecond,
				total: 2 * time.Second,
			})
			done <- result
		}()
		select {
		case result := <-done:
			if result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamTimeout {
				t.Fatalf("result=%+v", result)
			}
			if result.CommitState != CommitNo || result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) {
				t.Fatalf("timeout recorded success: %+v", result)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("idle bound never fired")
		}
	})

	t.Run("partial downstream write", func(t *testing.T) {
		writer := &nonStreamPartialWriter{header: make(http.Header), accept: 1}
		result, err := Relay(context.Background(), writer, jsonResponse([]byte(systemOneRelayFixture)), systemOneRelayOptions())
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeDownstreamWriteFailed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if result.CommitState != CommitYes || result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) {
			t.Fatalf("partial write recorded success: %+v", result)
		}
		if result.FirstSemanticAt != nil || result.BytesForwarded != 0 || len(result.PrivacyRestored) != 0 {
			t.Fatalf("partial write facts = semantic %v bytes %d restored %v", result.FirstSemanticAt, result.BytesForwarded, result.PrivacyRestored)
		}
		// The validated raw body was observed before the failed write, but that
		// telemetry must never turn into delivery success.
		if result.ResponseModel == nil || result.ResponseModel.ReturnedModel != systemOneRelayModel ||
			result.Usage == nil || result.Usage.State != usage.UsagePartial {
			t.Fatalf("pre-write observations = model %+v usage %+v", result.ResponseModel, result.Usage)
		}
	})

	t.Run("commit gate denial", func(t *testing.T) {
		gate := NewCommitGate()
		if !gate.TryAbort() {
			t.Fatal("gate must abort before the first commit")
		}
		options := systemOneRelayOptions()
		options.CommitGate = gate
		rec := httptest.NewRecorder()
		result, err := Relay(context.Background(), rec, jsonResponse([]byte(systemOneRelayFixture)), options)
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeDownstreamWriteFailed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if result.CommitState != CommitNo || rec.Body.Len() != 0 || result.BusinessSuccess ||
			result.Recovery != (upstream.RecoveryEvidence{}) || result.FirstSemanticAt != nil {
			t.Fatalf("gate denial recorded success: %+v body=%s", result, rec.Body.String())
		}
		if result.ResponseModel == nil || result.Usage == nil {
			t.Fatalf("gate denial lost pre-write observations: model %+v usage %+v", result.ResponseModel, result.Usage)
		}
	})

	t.Run("non-nil restorer fails closed without reading", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, "SYSTEM_ONE_RELAY_PRIVACY_VALUE_4a72")
		reader := &readCountingBody{reader: bytes.NewReader([]byte(systemOneRelayFixture))}
		observe := newObserveBody(reader)
		resp := jsonResponse(nil)
		resp.Body = observe
		options := systemOneRelayOptions()
		options.PrivacyRestorer = fixture.restorer
		rec := httptest.NewRecorder()
		result, err := Relay(context.Background(), rec, resp, options)
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeTransformFailed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if reader.reads.Load() != 0 {
			t.Fatalf("restorer path read %d upstream chunks", reader.reads.Load())
		}
		if result.CommitState != CommitYes || result.DownstreamStatus != http.StatusBadGateway {
			t.Fatalf("privacy failure state = commit %s downstream %d", result.CommitState, result.DownstreamStatus)
		}
		if result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) || result.FirstSemanticAt != nil ||
			result.ResponseModel != nil || result.Usage != nil || len(result.PrivacyRestored) != 0 {
			t.Fatalf("restorer failure recorded success/restoration: %+v", result)
		}
		assertSystemOneRelayError(t, rec, http.StatusBadGateway, CodeTransformFailed, `"answers"`, "SYSTEM_ONE_RELAY_PRIVACY_VALUE_4a72")
		if observe.count.Load() != 1 {
			t.Fatalf("upstream body close count = %d, want 1", observe.count.Load())
		}
	})

	t.Run("non-2xx status-only classification", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			status       int
			body         string
			retryAfter   string
			wantCode     string
			wantStatus   int
			wantClass    upstream.FailureClass
			wantFallback bool
			wantRetry    string
		}{
			{
				name: "bad request is fallback eligible", status: http.StatusBadRequest,
				body:     `{"error":{"code":"context_length_exceeded","message":"` + sentinel + `"}}`,
				wantCode: CodeUpstreamRejected, wantStatus: http.StatusBadRequest,
				wantClass: upstream.FailureRequest, wantFallback: true,
			},
			{
				name: "unprocessable is fallback eligible", status: http.StatusUnprocessableEntity,
				body:     `{"error":{"type":"invalid_request_error","message":"` + sentinel + `"}}`,
				wantCode: CodeUpstreamRejected, wantStatus: http.StatusUnprocessableEntity,
				wantClass: upstream.FailureRequest, wantFallback: true,
			},
			{
				name: "complete rate limit keeps fallback", status: http.StatusTooManyRequests,
				body:       `{"error":{"type":"error","message":"` + sentinel + `"}}`,
				retryAfter: "3", wantCode: CodeUpstreamRateLimited, wantStatus: http.StatusTooManyRequests,
				wantClass: upstream.FailureRateLimit, wantFallback: true, wantRetry: "3",
			},
			{
				name: "server error keeps fallback", status: http.StatusInternalServerError,
				body:     `{"error":{"message":"` + sentinel + `"}}`,
				wantCode: CodeUpstreamUnavailable, wantStatus: http.StatusBadGateway,
				wantClass: upstream.FailureTemporary, wantFallback: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resp := jsonResponse([]byte(tc.body))
				resp.StatusCode = tc.status
				if tc.retryAfter != "" {
					resp.Header.Set("Retry-After", tc.retryAfter)
				}
				rec := httptest.NewRecorder()
				result, err := Relay(context.Background(), rec, resp, systemOneRelayOptions())
				if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != tc.wantCode {
					t.Fatalf("result=%+v err=%v", result, err)
				}
				if result.UpstreamStatus != tc.status || result.DownstreamStatus != tc.wantStatus || result.CommitState != CommitYes {
					t.Fatalf("status = upstream %d downstream %d commit %s", result.UpstreamStatus, result.DownstreamStatus, result.CommitState)
				}
				if result.Failure.Class != tc.wantClass || result.Failure.CanFallback != tc.wantFallback {
					t.Fatalf("failure = %+v, want class %v fallback %v", result.Failure, tc.wantClass, tc.wantFallback)
				}
				if result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) {
					t.Fatalf("non-2xx recorded success: %+v", result)
				}
				if got := rec.Header().Get("Retry-After"); got != tc.wantRetry {
					t.Fatalf("Retry-After = %q, want %q", got, tc.wantRetry)
				}
				assertSystemOneRelayError(t, rec, tc.wantStatus, tc.wantCode, sentinel)
			})
		}
	})

	t.Run("error body bound and read failure", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			status       int
			body         io.Reader
			wantClass    upstream.FailureClass
			wantFallback bool
			wantCode     string
			wantStatus   int
		}{
			{
				name: "complete 64KiB status fallback", status: http.StatusServiceUnavailable,
				body:         strings.NewReader(strings.Repeat("x", 64<<10)),
				wantClass:    upstream.FailureTemporary,
				wantFallback: true,
				wantCode:     CodeUpstreamUnavailable,
				wantStatus:   http.StatusBadGateway,
			},
			{
				name: "oversized error body has no fallback", status: http.StatusServiceUnavailable,
				body:         strings.NewReader(strings.Repeat("x", 64<<10+1)),
				wantClass:    upstream.FailureNone,
				wantFallback: false,
				wantCode:     CodeUpstreamUnavailable,
				wantStatus:   http.StatusBadGateway,
			},
			{
				name: "truncated error body has no fallback", status: http.StatusTooManyRequests,
				body: &systemOneReadError{
					data: []byte(`{"error":{"message":"` + sentinel + `"}}`),
					err:  errors.New("synthetic failure body read failure"),
				},
				wantClass:    upstream.FailureNone,
				wantFallback: false,
				wantCode:     CodeUpstreamRateLimited,
				wantStatus:   http.StatusTooManyRequests,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resp := jsonResponse(nil)
				resp.StatusCode = tc.status
				resp.Body = io.NopCloser(tc.body)
				rec := httptest.NewRecorder()
				result, err := Relay(context.Background(), rec, resp, systemOneRelayOptions())
				if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != tc.wantCode {
					t.Fatalf("result=%+v err=%v", result, err)
				}
				if result.UpstreamStatus != tc.status || result.DownstreamStatus != tc.wantStatus {
					t.Fatalf("status = upstream %d downstream %d", result.UpstreamStatus, result.DownstreamStatus)
				}
				if result.Failure.Class != tc.wantClass || result.Failure.CanFallback != tc.wantFallback {
					t.Fatalf("failure = %+v, want class %v fallback %v", result.Failure, tc.wantClass, tc.wantFallback)
				}
				assertSystemOneRelayError(t, rec, tc.wantStatus, tc.wantCode, sentinel)
			})
		}
	})
}
