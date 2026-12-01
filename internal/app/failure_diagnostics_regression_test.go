package app

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/failurediag"
	"sluice/internal/gateway"
	"sluice/internal/platform"
	"sluice/internal/privacy"
	"sluice/internal/session"
	"sluice/internal/strictselection"
)

const firstDiagnosticsID = "00000000000000000000000000000001"

// attachFailureDiagnostics installs a real private sidecar on the dispatcher so
// the tests observe exactly what Enqueue persisted, including its validation.
func attachFailureDiagnostics(t *testing.T, d *Dispatcher) *failurediag.Store {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "failure-diagnostics")
	if err := platform.EnsurePrivateDir(dir); err != nil {
		t.Fatalf("prepare failure-diagnostics dir: %v", err)
	}
	diag, err := failurediag.Open(dir)
	if err != nil {
		t.Fatalf("open failure diagnostics: %v", err)
	}
	t.Cleanup(func() { _ = diag.Close(context.Background()) })
	d.failureDiagnostics = diag
	return diag
}

// waitFailureDiagnostics polls the writer's bounded batch window. An invalid
// record is dropped by Enqueue, so a lookup match also proves the record passed
// the closed-enum gate.
func waitFailureDiagnostics(t *testing.T, diag *failurediag.Store, id string, want int) []failurediag.Record {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		records, err := diag.Lookup(context.Background(), id)
		if err != nil {
			t.Fatalf("lookup %s: %v", id, err)
		}
		if len(records) == want {
			return records
		}
		if len(records) > want {
			t.Fatalf("lookup %s = %d records, want %d", id, len(records), want)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d records for %s (have %d)", want, id, len(records))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// assertNoPrehistoryRejections waits past the batch window so a wrongly
// captured rejection would have been written, then proves the class stays
// empty. It is the strict/managed gating regression.
func assertNoPrehistoryRejections(t *testing.T, d *Dispatcher) {
	t.Helper()
	deadline := time.Now().Add(700 * time.Millisecond)
	for {
		records, err := d.failureDiagnosticRejections(context.Background(), 10)
		if err != nil {
			t.Fatalf("list rejections: %v", err)
		}
		if len(records) != 0 {
			t.Fatalf("non-ordinary admission was captured: %+v", records)
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A fail-closed privacy preparation before the first attempt row is owned by
// attempt 0. Capture happens after the session lock is released, so the
// dispatch completing at all proves the refusal cannot deadlock it.
func TestFailureDiagnosticsZeroAttemptPrivacyRefusal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cancel     bool
		wantCode   string
		wantStatus int
		wantReason failurediag.Reason
	}{
		{"normal", false, privacy.CodeConfigurationUnavailable, http.StatusServiceUnavailable, failurediag.ReasonPrivacyDetectorUnavailable},
		{"aborted", true, privacy.CodeCanceled, 499, failurediag.ReasonPrivacyPrepare},
		{"input refusal", false, privacy.CodePayloadTooLarge, http.StatusRequestEntityTooLarge, failurediag.ReasonPrivacyPrepare},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, st := instanceDispatchFixture(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Error("a refused privacy preparation reached the transport")
				return nil, errors.New("unexpected send")
			}))
			diag := attachFailureDiagnostics(t, d)
			privacyModelFixture(t, d, true, "", privacyFailModel{find: func(context.Context) (privacy.FindResult, error) {
				if tc.cancel {
					return privacy.FindResult{}, context.Canceled
				}
				if tc.name == "input refusal" {
					return privacy.FindResult{}, &privacy.Error{Code: privacy.CodePayloadTooLarge}
				}
				return privacy.FindResult{}, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
			}})
			w, err := failoverDispatch(d, context.Background(), false)
			var appErr *Error
			if !errors.As(err, &appErr) || appErr.Code != tc.wantCode || appErr.Status != tc.wantStatus {
				t.Fatalf("privacy refusal: status=%d err=%v body=%s", w.Code, err, w.Body.String())
			}
			if tc.cancel {
				if w.Flushed || w.Code != http.StatusOK || w.Body.Len() != 0 || len(w.Header()) != 0 {
					t.Fatalf("aborted refusal wrote a response: %+v", w)
				}
			} else if w.Code != tc.wantStatus || !strings.Contains(w.Body.String(), tc.wantCode) {
				t.Fatalf("privacy refusal response: %d %s", w.Code, w.Body.String())
			}
			records := waitFailureDiagnostics(t, diag, firstDiagnosticsID, 1)
			record := records[0]
			if record.AttemptNo != 0 || record.Source != failurediag.SourcePrehistory ||
				record.Stage != failurediag.StagePrivacyPrepare ||
				record.Reason != tc.wantReason ||
				record.Dispatch != failurediag.DispatchNo || record.Commit != failurediag.CommitNo ||
				record.UpstreamStatus != 0 || record.DownstreamStatus != 0 ||
				!record.Rejected {
				t.Fatalf("attempt-0 privacy record = %+v", record)
			}
			attempts, err := st.ReadAttempts(context.Background(), firstDiagnosticsID)
			if err != nil {
				t.Fatal(err)
			}
			if len(attempts) != 0 {
				t.Fatalf("pre-send refusal wrote attempt rows: %+v", attempts)
			}
		})
	}
}

// An ordinary admission refusal at the authenticated data edge has no
// selection or attempt row; it is a standalone prehistory rejection with the
// actual mapped client status.
func TestFailureDiagnosticsOrdinaryAdmissionRejections(t *testing.T) {
	const dataToken = "diagnostics-data-token"
	chat := map[string]string{
		"Authorization":      "Bearer " + dataToken,
		"Content-Type":       "application/json",
		"X-Opencode-Session": "diagnostics-session",
	}
	t.Run("unknown-link", func(t *testing.T) {
		handler, h := newTestDataHandler(t, dataToken)
		diag := attachFailureDiagnostics(t, h.d)
		rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"missing-link","messages":[{"role":"user","content":"synthetic-prompt"}]}`), "", chat)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "link_not_found") {
			t.Fatalf("unknown link = %d %s", rec.Code, rec.Body.String())
		}
		assertPrehistoryRejection(t, diag, firstDiagnosticsID, http.StatusNotFound)
		assertNoUpstreamOrRows(t, h)
	})
	t.Run("invalid-session", func(t *testing.T) {
		handler, h := newTestDataHandler(t, dataToken)
		diag := attachFailureDiagnostics(t, h.d)
		headers := map[string]string{
			"Authorization":      "Bearer " + dataToken,
			"Content-Type":       "application/json",
			"X-Opencode-Session": "bad session",
		}
		rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", strings.NewReader(string(hotBody)), "", headers)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "session_invalid") {
			t.Fatalf("invalid session = %d %s", rec.Code, rec.Body.String())
		}
		assertPrehistoryRejection(t, diag, firstDiagnosticsID, http.StatusBadRequest)
		assertNoUpstreamOrRows(t, h)
	})
	t.Run("queue-full", func(t *testing.T) {
		handler, h := newTestDataHandler(t, dataToken)
		diag := attachFailureDiagnostics(t, h.d)
		fillConcurrencySlots(t, handler)
		queued := make([]*queuedChatRequest, 0, gateway.MaxQueuedRequests)
		for i := 0; i < gateway.MaxQueuedRequests; i++ {
			queued = append(queued, startQueuedChat(handler, dataToken))
		}
		t.Cleanup(func() { joinQueued(t, handler, queued...) })
		waitLimiterQueued(t, handler, gateway.MaxQueuedRequests)
		rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", strings.NewReader(string(hotBody)), "",
			map[string]string{
				"Authorization":      "Bearer " + dataToken,
				"Content-Type":       "application/json",
				"X-Opencode-Session": "queue-overflow",
			})
		if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "router_busy") {
			t.Fatalf("queue full = %d %s", rec.Code, rec.Body.String())
		}
		assertPrehistoryRejection(t, diag, firstDiagnosticsID, http.StatusTooManyRequests)
		assertNoUpstreamOrRows(t, h)
		joinQueued(t, handler, queued...)
		records, err := diag.ListRejections(context.Background(), 10)
		if err != nil || len(records) != 1 || records[0].RequestID != firstDiagnosticsID {
			t.Fatalf("queue rejections = %+v %v", records, err)
		}
	})
}

func assertPrehistoryRejection(t *testing.T, diag *failurediag.Store, id string, status int) {
	t.Helper()
	record := waitFailureDiagnostics(t, diag, id, 1)[0]
	if record.AttemptNo != 0 || record.Source != failurediag.SourcePrehistory ||
		record.Stage != failurediag.StagePrehistory || record.Reason != failurediag.ReasonHTTP ||
		record.Dispatch != failurediag.DispatchNo || record.Commit != failurediag.CommitNo ||
		record.DownstreamStatus != status || record.UpstreamStatus != 0 || !record.Rejected {
		t.Fatalf("prehistory rejection = %+v", record)
	}
}

func assertNoUpstreamOrRows(t *testing.T, h *harness) {
	t.Helper()
	if h.rt.callCount() != 0 {
		t.Fatalf("refused admission sent %d upstream requests", h.rt.callCount())
	}
	if rows := requestRows(t, h); rows != 0 {
		t.Fatalf("refused admission wrote %d request rows", rows)
	}
}

// A transport failure is refined by ClassifyTransportError only after the
// existing cancellation/timeout precedence. The attempt record must still show
// the dispatch plane and prove that no downstream write happened.
func TestFailureDiagnosticsTransportClassification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		wantStage  failurediag.Stage
		wantReason failurediag.Reason
		wantStatus int
	}{
		{"connect", errors.New("synthetic transport failure"), failurediag.StageDispatch, failurediag.ReasonConnect, http.StatusBadGateway},
		{"dns", &net.DNSError{Err: "no such host", Name: "example.invalid"}, failurediag.StageDispatch, failurediag.ReasonDNS, http.StatusBadGateway},
		{"tls", tls.RecordHeaderError{Msg: "synthetic record header"}, failurediag.StageDispatch, failurediag.ReasonTLS, http.StatusBadGateway},
		{"cancel-sentinel", context.Canceled, failurediag.StageDispatch, failurediag.ReasonCancel, http.StatusBadGateway},
		{"timeout", timeoutError{}, failurediag.StageDispatch, failurediag.ReasonTimeout, http.StatusGatewayTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := failoverDispatcher(t, false, roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, tc.err
			}))
			diag := attachFailureDiagnostics(t, d)
			w, err := failoverDispatch(d, context.Background(), false)
			if err == nil || w.Code != tc.wantStatus {
				t.Fatalf("terminal: status=%d want=%d err=%v body=%s", w.Code, tc.wantStatus, err, w.Body.String())
			}
			record := waitFailureDiagnostics(t, diag, firstDiagnosticsID, 1)[0]
			if record.AttemptNo != 1 || record.Source != failurediag.SourceDispatch ||
				record.Stage != tc.wantStage || record.Reason != tc.wantReason ||
				record.Dispatch != failurediag.DispatchYes || record.Commit != failurediag.CommitNo ||
				record.UpstreamStatus != 0 || record.DownstreamStatus != 0 || record.Rejected {
				t.Fatalf("transport record = %+v", record)
			}
		})
	}
}

func TestFailureDiagnosticsTLSHandshakeAlert(t *testing.T) {
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("rejected handshake reached the upstream HTTP handler")
	}))
	up.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		// Go's TLS server sends a handshake alert when its policy rejects the client.
		return nil, errors.New("synthetic TLS policy rejection")
	}}
	up.StartTLS()
	t.Cleanup(up.Close)

	d, runtime, _, path, _ := c2MutationCompositionFull(t, func(s *seams) {
		s.roundTrip = up.Client().Transport
		s.newRequestID = func() (string, error) { return firstDiagnosticsID, nil }
	})
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	doc.Providers[0].BaseURL = up.URL + "/v1"
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatal(err)
	}
	diag := attachFailureDiagnostics(t, d)
	observed := make(chan error, 1)
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
		select {
		case observed <- err:
		default:
		}
	}})
	w, err := failoverDispatch(d, ctx, false)
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != "upstream_connect_failed" || w.Code != http.StatusBadGateway {
		t.Fatalf("terminal: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	select {
	case err := <-observed:
		if err == nil || gateway.ClassifyTransportError(err) != gateway.DiagnosticConnect {
			t.Fatalf("expected a handshake alert the typed classifier cannot recognize, got %v", err)
		}
	default:
		t.Fatal("existing TLS trace hook was not called")
	}
	record := waitFailureDiagnostics(t, diag, firstDiagnosticsID, 1)[0]
	if record.AttemptNo != 1 || record.Stage != failurediag.StageDispatch || record.Reason != failurediag.ReasonTLS ||
		record.Dispatch != failurediag.DispatchYes || record.Commit != failurediag.CommitNo || record.UpstreamStatus != 0 || record.DownstreamStatus != 0 {
		t.Fatalf("TLS handshake record = %+v", record)
	}
}

// A managed receipt and a strict handle are separate admission identities, so
// their queue terminals must never become ordinary prehistory rejections.
func TestFailureDiagnosticsManagedQueueGateIsSilent(t *testing.T) {
	d, _, _, _, runtime := hotHarnessRT(t, seams{})
	attachFailureDiagnostics(t, d)
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-diagnostics-gate")
	handler := &dataHandler{
		runtime: runtime, dispatcher: d, token: "data-token", hostPort: "127.0.0.1:8787",
		limiter: gateway.NewLimiter(1), processCtx: context.Background(), managed: authority,
		queueWait: 5 * time.Millisecond,
	}
	if !handler.limiter.TryAcquire() {
		t.Fatal("could not occupy the managed concurrency slot")
	}
	t.Cleanup(func() {
		for handler.limiter.InFlight() > 0 {
			handler.limiter.Release()
		}
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(managedResponsesBody)))
	request.Host = "127.0.0.1:8787"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+permit.Receipt)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusTooManyRequests || !strings.Contains(recorder.Body.String(), "router_busy") {
		t.Fatalf("managed queue terminal = %d %s", recorder.Code, recorder.Body.String())
	}
	assertNoPrehistoryRejections(t, d)
}

// A strict handle is a turn binding, not an ordinary request identity: its
// queue terminal must fail the binding without becoming prehistory evidence.
func TestFailureDiagnosticsStrictQueueGateIsSilent(t *testing.T) {
	const dataToken = "diagnostics-strict-token"
	d, _, _, _, runtime := hotHarnessRT(t, seams{})
	diag := attachFailureDiagnostics(t, d)
	authority := strictselection.NewAuthority()
	pair, err := authority.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authority.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictClaim(t, authority, pair, "root-diagnostics-strict", d)
	handler := &dataHandler{
		runtime: runtime, dispatcher: d, token: dataToken, hostPort: "127.0.0.1:8787",
		limiter: gateway.NewLimiter(1), processCtx: context.Background(), strict: authority,
		queueWait: 5 * time.Millisecond,
	}
	if !handler.limiter.TryAcquire() {
		t.Fatal("could not occupy the strict concurrency slot")
	}
	t.Cleanup(func() {
		for handler.limiter.InFlight() > 0 {
			handler.limiter.Release()
		}
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(strictTestBody())))
	request.Host = "127.0.0.1:8787"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+dataToken)
	request.Header.Set("X-Opencode-Session", "strict-session")
	request.Header.Set("X-ModelRouter-Strict-Handle", claimed.Handle)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusTooManyRequests || !strings.Contains(recorder.Body.String(), "router_busy") {
		t.Fatalf("strict queue terminal = %d %s", recorder.Code, recorder.Body.String())
	}
	if _, err := authority.ResolveHandle(claimed.Handle); err == nil {
		t.Fatal("strict queue terminal left the binding active")
	}
	assertNoPrehistoryRejections(t, d)
	if records, err := diag.ListRejections(context.Background(), 10); err != nil || len(records) != 0 {
		t.Fatalf("strict queue rejections = %+v %v", records, err)
	}
}
