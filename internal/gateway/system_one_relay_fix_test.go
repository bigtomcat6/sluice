package gateway

// T8 fix regressions: synthetic fixtures only, no real vendor or model facts.

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/upstream"
)

// systemOneSuccessWriter accepts the whole body and returns (len(p), nil) even
// when the test cancels the context or waits for a relay lifetime bound. The
// relay must not turn that accepted body into success facts once the bound has
// expired.
type systemOneSuccessWriter struct {
	header http.Header
	body   bytes.Buffer
	writes atomic.Int64
	cancel context.CancelFunc
	ctx    context.Context
	wait   <-chan struct{}
}

func (w *systemOneSuccessWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *systemOneSuccessWriter) WriteHeader(int) {}

func (w *systemOneSuccessWriter) Write(p []byte) (int, error) {
	w.writes.Add(1)
	if w.wait != nil {
		<-w.wait
	}
	if w.ctx != nil {
		<-w.ctx.Done()
	}
	if w.cancel != nil {
		w.cancel()
	}
	return w.body.Write(p)
}

func assertSystemOneInterruptedCompleteWrite(t *testing.T, result RelayResult, err error, writer *systemOneSuccessWriter, observe *observeBody, terminal TerminalState, code string, status int) {
	t.Helper()
	if err == nil || result.TerminalState != terminal || result.ErrorCode != code {
		t.Fatalf("result=%+v err=%v, want %s/%s", result, err, terminal, code)
	}
	if result.CommitState != CommitYes || result.UpstreamStatus != http.StatusOK || result.DownstreamStatus != status {
		t.Fatalf("state = commit %s upstream %d downstream %d", result.CommitState, result.UpstreamStatus, result.DownstreamStatus)
	}
	if result.BusinessSuccess || result.FirstSemanticAt != nil || result.Recovery != (upstream.RecoveryEvidence{}) {
		t.Fatalf("expired write recorded success: %+v", result)
	}
	if result.Failure != (upstream.Failure{}) {
		t.Fatalf("expired write recorded health evidence: %+v", result.Failure)
	}
	if result.BytesForwarded != int64(len(systemOneRelayFixture)) {
		t.Fatalf("BytesForwarded = %d, want the %d accepted bytes", result.BytesForwarded, len(systemOneRelayFixture))
	}
	if writer.writes.Load() != 1 {
		t.Fatalf("downstream writes = %d, want one committed body without a second error body", writer.writes.Load())
	}
	if !bytes.Equal(writer.body.Bytes(), []byte(systemOneRelayFixture)) {
		t.Fatalf("committed body was appended or replayed: %s", writer.body.String())
	}
	if observe.count.Load() != 1 {
		t.Fatalf("upstream body close count = %d, want exactly 1", observe.count.Load())
	}
}

func TestSystemOneExpiredCompleteWriteIsNotSuccess(t *testing.T) {
	options := systemOneRelayOptions()

	t.Run("cancelled during complete write", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		writer := &systemOneSuccessWriter{header: make(http.Header), cancel: cancel}
		observe := newObserveBody(bytes.NewReader([]byte(systemOneRelayFixture)))
		resp := jsonResponse(nil)
		resp.Body = observe
		result, err := Relay(ctx, writer, resp, options)
		assertSystemOneInterruptedCompleteWrite(t, result, err, writer, observe, TerminalCancelled, CodeCancelled, http.StatusOK)
	})

	t.Run("deadline during complete write", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		writer := &systemOneSuccessWriter{header: make(http.Header), ctx: ctx}
		observe := newObserveBody(bytes.NewReader([]byte(systemOneRelayFixture)))
		resp := jsonResponse(nil)
		resp.Body = observe
		result, err := Relay(ctx, writer, resp, options)
		assertSystemOneInterruptedCompleteWrite(t, result, err, writer, observe, TerminalFailed, CodeUpstreamTimeout, http.StatusOK)
	})

	t.Run("idle bound expires during complete write", func(t *testing.T) {
		observe := newObserveBody(bytes.NewReader([]byte(systemOneRelayFixture)))
		writer := &systemOneSuccessWriter{header: make(http.Header), wait: observe.closed}
		resp := jsonResponse(nil)
		resp.Body = observe
		result, err := relayWith(context.Background(), writer, resp, options, relayTimeouts{
			write: time.Second,
			idle:  20 * time.Millisecond,
			total: 2 * time.Second,
		})
		assertSystemOneInterruptedCompleteWrite(t, result, err, writer, observe, TerminalFailed, CodeUpstreamTimeout, http.StatusOK)
	})

	t.Run("total bound expires during complete write", func(t *testing.T) {
		observe := newObserveBody(bytes.NewReader([]byte(systemOneRelayFixture)))
		writer := &systemOneSuccessWriter{header: make(http.Header), wait: observe.closed}
		resp := jsonResponse(nil)
		resp.Body = observe
		result, err := relayWith(context.Background(), writer, resp, options, relayTimeouts{
			write: time.Second,
			idle:  2 * time.Second,
			total: 20 * time.Millisecond,
		})
		assertSystemOneInterruptedCompleteWrite(t, result, err, writer, observe, TerminalFailed, CodeUpstreamTimeout, http.StatusOK)
	})
}

func assertSystemOnePrivacyBeforeStatusRead(t *testing.T, result RelayResult, err error, observe *observeBody, reader *readCountingBody, upstreamStatus int) {
	t.Helper()
	if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeTransformFailed {
		t.Fatalf("result=%+v err=%v, want failed/%s", result, err, CodeTransformFailed)
	}
	if result.CommitState != CommitYes || result.UpstreamStatus != upstreamStatus || result.DownstreamStatus != http.StatusBadGateway {
		t.Fatalf("state = commit %s upstream %d downstream %d", result.CommitState, result.UpstreamStatus, result.DownstreamStatus)
	}
	if reader.reads.Load() != 0 {
		t.Fatalf("privacy guard read %d upstream chunks before rejecting", reader.reads.Load())
	}
	if observe.count.Load() != 1 {
		t.Fatalf("upstream body close count = %d, want exactly 1", observe.count.Load())
	}
	if result.BusinessSuccess || result.FirstSemanticAt != nil || result.Recovery != (upstream.RecoveryEvidence{}) {
		t.Fatalf("privacy guard recorded success: %+v", result)
	}
	if result.Failure != (upstream.Failure{}) || result.declaredUpstreamFailure || result.UpstreamFailure() {
		t.Fatalf("privacy guard recorded failure evidence: %+v", result)
	}
	if result.Usage != nil || result.ResponseModel != nil || result.RawUsage != nil || len(result.PrivacyRestored) != 0 {
		t.Fatalf("privacy guard recorded observations: %+v", result)
	}
}

func TestSystemOnePrivacyGuardBeforeAnyStatusBodyRead(t *testing.T) {
	const sentinel = "SYSTEM_ONE_PRIVACY_STATUS_SENTINEL_5c13"
	fixture := newPrivacyWordFixture(t, sentinel)
	options := systemOneRelayOptions()
	options.PrivacyRestorer = fixture.restorer

	for _, tc := range []struct {
		name           string
		status         int
		body           string
		retryAfter     string
		upstreamStatus int
	}{
		{
			name: "rate limit", status: http.StatusTooManyRequests, retryAfter: "3",
			body: `{"error":{"type":"rate_limit_error","message":"` + sentinel + `"}}`,
		},
		{
			name: "server error", status: http.StatusInternalServerError,
			body: `{"error":{"message":"` + sentinel + `"}}`,
		},
		{
			name: "success envelope", status: http.StatusOK,
			body: `{"answers":{"q":{"choice":"` + sentinel + `"}},"model":"synthetic-upstream-model"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &readCountingBody{reader: bytes.NewReader([]byte(tc.body))}
			observe := newObserveBody(reader)
			resp := jsonResponse(nil)
			resp.StatusCode = tc.status
			if tc.retryAfter != "" {
				resp.Header.Set("Retry-After", tc.retryAfter)
			}
			resp.Body = observe
			rec := httptest.NewRecorder()
			result, err := Relay(context.Background(), rec, resp, options)
			assertSystemOnePrivacyBeforeStatusRead(t, result, err, observe, reader, tc.status)
			assertSystemOneRelayError(t, rec, http.StatusBadGateway, CodeTransformFailed, sentinel, `"answers"`, "rate_limit_error")
			if got := rec.Header().Get("Retry-After"); got != "" {
				t.Fatalf("privacy rejection copied upstream Retry-After %q", got)
			}
		})
	}
}

func TestSystemOnePrivacyGuardKeepsConversationAndNilPaths(t *testing.T) {
	const sentinel = "SYSTEM_ONE_PRIVACY_STATUS_SENTINEL_6d24"

	t.Run("nil restorer keeps finite HTTP classification", func(t *testing.T) {
		reader := &readCountingBody{reader: bytes.NewReader([]byte(`{"error":{"message":"` + sentinel + `"}}`))}
		resp := jsonResponse(nil)
		resp.StatusCode = http.StatusTooManyRequests
		resp.Body = reader
		rec := httptest.NewRecorder()
		result, err := Relay(context.Background(), rec, resp, systemOneRelayOptions())
		if err == nil || result.ErrorCode != CodeUpstreamRateLimited || result.TerminalState != TerminalFailed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if reader.reads.Load() == 0 {
			t.Fatal("nil restorer skipped the existing status-body classification")
		}
		if result.Failure.Class != upstream.FailureRateLimit || !result.Failure.CanFallback {
			t.Fatalf("nil restorer lost finite fallback classification: %+v", result)
		}
		assertSystemOneRelayError(t, rec, http.StatusTooManyRequests, CodeUpstreamRateLimited, sentinel)
	})

	t.Run("decision stream with a restorer rejects before privacy state", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, sentinel)
		reader := &readCountingBody{reader: bytes.NewReader([]byte(systemOneRelayFixture))}
		observe := newObserveBody(reader)
		resp := jsonResponse(nil)
		resp.Body = observe
		options := systemOneRelayOptions()
		options.ExpectedStream = true
		options.PrivacyRestorer = fixture.restorer
		rec := httptest.NewRecorder()
		result, err := Relay(context.Background(), rec, resp, options)
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeTransformFailed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if reader.reads.Load() != 0 || result.CommitState != CommitNo || rec.Body.Len() != 0 {
			t.Fatalf("stream privacy state read=%d commit=%s body=%s", reader.reads.Load(), result.CommitState, rec.Body.String())
		}
		if result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) || result.FirstSemanticAt != nil {
			t.Fatalf("stream privacy state recorded success: %+v", result)
		}
		if result.UpstreamStatus != http.StatusOK || result.DownstreamStatus != http.StatusOK {
			t.Fatalf("stream binding rejection changed status = upstream %d downstream %d", result.UpstreamStatus, result.DownstreamStatus)
		}
	})

	t.Run("conversation restoration keeps its existing error path", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, sentinel)
		reader := &readCountingBody{reader: bytes.NewReader([]byte(`{"error":{"message":"` + sentinel + `"}}`))}
		resp := jsonResponse(nil)
		resp.StatusCode = http.StatusTooManyRequests
		resp.Body = reader
		rec := httptest.NewRecorder()
		result, err := Relay(context.Background(), rec, resp, privacyRelayOpts("", testRequestID, false, fixture.restorer))
		if err == nil || result.ErrorCode != CodeUpstreamRateLimited || result.TerminalState != TerminalFailed {
			t.Fatalf("conversation restoration result=%+v err=%v", result, err)
		}
		if reader.reads.Load() == 0 {
			t.Fatal("conversation restoration stopped reading its status body")
		}
		if result.Failure.Class != upstream.FailureRateLimit || !result.Failure.CanFallback {
			t.Fatalf("conversation restoration lost finite classification: %+v", result)
		}
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("conversation restoration client status = %d", rec.Code)
		}
	})
}
