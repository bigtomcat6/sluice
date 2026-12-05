package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/health"
	"sluice/internal/privacy"
	"sluice/internal/upstream"
)

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func policyDispatch(d *Dispatcher, ctx context.Context, w http.ResponseWriter, session string, stream bool) error {
	body := json.RawMessage(fmt.Sprintf(`{"model":"build","messages":[{"role":"user","content":"synthetic"}],"stream":%t}`, stream))
	return d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": []string{session}}, body)
}

func waitProbe(t *testing.T, probes <-chan *io.PipeWriter) *io.PipeWriter {
	t.Helper()
	select {
	case writer := <-probes:
		return writer
	case <-time.After(5 * time.Second):
		t.Fatal("recovery probe did not start")
		return nil
	}
}

func waitDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("dispatch did not finish")
		return nil
	}
}

type flushSignalWriter struct {
	*httptest.ResponseRecorder
	once    sync.Once
	flushed chan struct{}
}

func (w *flushSignalWriter) Flush() {
	w.ResponseRecorder.Flush()
	w.once.Do(func() { close(w.flushed) })
}

func waitFlushed(t *testing.T, w *flushSignalWriter) {
	t.Helper()
	select {
	case <-w.flushed:
	case <-time.After(5 * time.Second):
		t.Fatal("first semantic output was not flushed")
	}
}

// policyExecRetry removes fault-injection DDL while the completion queue may be
// retrying a pending finalization on another connection.
func policyExecRetry(t *testing.T, db *sql.DB, statement string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := db.Exec(statement)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("fault cleanup %q: %v", statement, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func seedCandidateRecovery(t *testing.T, d *Dispatcher, clock *policyClock) healthIdentityFixture {
	t.Helper()
	id := fakeHealthIdentity(t, d, "fake", fakeRouteModel(t, d, "fake"), "C1_FAKE_SECRET")
	d.health.Begin(id).Finish(testUnknown402Result())
	clock.advance(time.Second)
	d.health.Begin(id).Finish(testUnknown402Result())
	clock.advance(61 * time.Second)
	return healthIdentityFixture{id: id}
}

type healthIdentityFixture struct {
	id health.Identity
}

// seedCandidateAndCredentialRecovery installs a real recovery marker on both
// scopes of one candidate identity. Each marker is expired before the test
// dispatch, so the request still takes both owners without entering cooling.
func seedCandidateAndCredentialRecovery(t *testing.T, d *Dispatcher, clock *policyClock) health.Identity {
	t.Helper()
	id := fakeHealthIdentity(t, d, "fake", fakeRouteModel(t, d, "fake"), "C1_FAKE_SECRET")
	d.health.Begin(id).Finish(testUnknown402Result())
	clock.advance(time.Second)
	d.health.Begin(id).Finish(testUnknown402Result())
	d.health.Begin(id).Finish(health.Result{
		Status:     429,
		RetryAfter: "30",
		Failure: upstream.Failure{
			Class:       upstream.FailureRateLimit,
			Evidence:    upstream.EvidenceHTTPStatus,
			Scope:       upstream.ScopeCredential,
			Penalty:     upstream.PenaltyR,
			CanFallback: true,
		},
	})
	clock.advance(61 * time.Second)
	return id
}

// requireOriginalRecoveryScopes proves the original candidate and credential
// owners are reusable. A leaked owner returns GateBusy even after every
// legitimate cooling deadline has passed. The escalation ladder caps at ten
// minutes, so one advance past that bound is enough.
func requireOriginalRecoveryScopes(t *testing.T, d *Dispatcher, clock *policyClock, id health.Identity) {
	t.Helper()
	clock.advance(11 * time.Minute)
	d.syncHealthConfig()
	ticket, gate := d.health.Reserve(id, d.health.NextIdentityObservation())
	if gate.State != health.GateAllowed || ticket == nil {
		t.Fatalf("original candidate/credential recovery scopes are still owned: %+v", gate)
	}
	ticket.Release()
}

func primaryProviderHost(t *testing.T, d *Dispatcher, provider string) string {
	t.Helper()
	p, ok := d.runtime.Load().Graph().Provider(provider)
	if !ok {
		t.Fatalf("missing provider %s", provider)
	}
	u, err := url.Parse(p.BaseURL)
	if err != nil || u.Host == "" {
		t.Fatalf("provider %s has invalid base URL %q: %v", provider, p.BaseURL, err)
	}
	return u.Host
}

func TestRecoverySingleFlightBeforeAndAfterFirstSemantic(t *testing.T) {
	clock := &policyClock{at: time.Unix(90000, 0)}
	probes := make(chan *io.PipeWriter, 4)
	var mu sync.Mutex
	bCalls := 0
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "b.invalid" {
			mu.Lock()
			bCalls++
			mu.Unlock()
			return hotResponse(200, hotOK), nil
		}
		pr, pw := io.Pipe()
		resp := hotResponse(200, "")
		resp.Body = pr
		resp.Header.Set("Content-Type", "text/event-stream")
		probes <- pw
		return resp, nil
	}), func(s *seams) { s.now = clock.now })
	fixture := seedCandidateRecovery(t, d, clock)

	first := &flushSignalWriter{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{})}
	firstDone := make(chan error, 1)
	go func() { firstDone <- policyDispatch(d, context.Background(), first, "probe-one", true) }()
	firstWriter := waitProbe(t, probes)
	if _, err := firstWriter.Write([]byte(": keepalive\n\n")); err != nil {
		t.Fatal(err)
	}

	// Keepalive is not a semantic output: a second real request still cannot
	// enter the same recovery scope.
	second := httptest.NewRecorder()
	if err := policyDispatch(d, context.Background(), second, "probe-two", false); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if bCalls != 1 {
		mu.Unlock()
		t.Fatalf("second request did not use the healthy backup: bCalls=%d", bCalls)
	}
	mu.Unlock()
	select {
	case <-probes:
		t.Fatal("keepalive released the recovery owner")
	default:
	}

	if _, err := firstWriter.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"semantic"}}]}` + "\n\n")); err != nil {
		t.Fatal(err)
	}
	waitFlushed(t, first)

	third := httptest.NewRecorder()
	thirdDone := make(chan error, 1)
	go func() { thirdDone <- policyDispatch(d, context.Background(), third, "probe-three", true) }()
	thirdWriter := waitProbe(t, probes)
	if _, err := thirdWriter.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"semantic"}}]}` + "\n\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := thirdWriter.Write([]byte("data: [DONE]\n\n")); err != nil {
		t.Fatal(err)
	}
	_ = thirdWriter.Close()
	if _, err := firstWriter.Write([]byte("data: [DONE]\n\n")); err != nil {
		t.Fatal(err)
	}
	_ = firstWriter.Close()
	if err := waitDone(t, firstDone); err != nil {
		t.Fatal(err)
	}
	if err := waitDone(t, thirdDone); err != nil {
		t.Fatal(err)
	}
	if first.Code != 200 || third.Code != 200 {
		t.Fatalf("probe responses: %d/%d", first.Code, third.Code)
	}
	if state := d.health.State(fixture.id); state.State != "healthy" {
		t.Fatalf("verified successes did not clear recovery: %+v", state)
	}
}

func TestRecoveryLateTerminalCannotOverrideNewerEvidence(t *testing.T) {
	t.Run("late_failure_does_not_override_success", func(t *testing.T) {
		clock := &policyClock{at: time.Unix(100000, 0)}
		var mu sync.Mutex
		calls := 0
		var firstBody *io.PipeWriter
		firstStarted := make(chan struct{})
		release := make(chan struct{})
		d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			calls++
			call := calls
			mu.Unlock()
			if call == 1 {
				pr, pw := io.Pipe()
				mu.Lock()
				firstBody = pw
				mu.Unlock()
				close(firstStarted)
				<-release
				resp := hotResponse(429, "")
				resp.Body = pr
				return resp, nil
			}
			if call == 2 {
				return hotResponse(200, hotOK), nil
			}
			return hotResponse(402, `{}`), nil
		}), func(s *seams) { s.now = clock.now })
		firstDone := make(chan error, 1)
		go func() {
			firstDone <- policyDispatch(d, context.Background(), httptest.NewRecorder(), "late-failure", false)
		}()
		select {
		case <-firstStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("old request did not start")
		}
		if err := policyDispatch(d, context.Background(), httptest.NewRecorder(), "new-success", false); err != nil {
			t.Fatal(err)
		}
		close(release)
		mu.Lock()
		writer := firstBody
		mu.Unlock()
		_, _ = writer.Write([]byte(`{}`))
		_ = writer.Close()
		if err := waitDone(t, firstDone); err == nil {
			t.Fatal("old failure reported success")
		}
		id := fakeHealthIdentity(t, d, "fake", fakeRouteModel(t, d, "fake"), "C1_FAKE_SECRET")
		if state := d.health.State(id); state.State != "healthy" {
			t.Fatalf("late old failure overrode newer success: %+v", state)
		}
	})

	t.Run("late_success_does_not_clear_newer_failure", func(t *testing.T) {
		clock := &policyClock{at: time.Unix(110000, 0)}
		var mu sync.Mutex
		calls := 0
		var firstBody *io.PipeWriter
		firstStarted := make(chan struct{})
		d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			calls++
			call := calls
			mu.Unlock()
			if call == 1 {
				pr, pw := io.Pipe()
				mu.Lock()
				firstBody = pw
				mu.Unlock()
				close(firstStarted)
				resp := hotResponse(200, "")
				resp.Body = pr
				return resp, nil
			}
			return hotResponse(429, `{}`), nil
		}), func(s *seams) { s.now = clock.now })
		firstDone := make(chan error, 1)
		go func() {
			firstDone <- policyDispatch(d, context.Background(), httptest.NewRecorder(), "late-success", false)
		}()
		select {
		case <-firstStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("old success request did not start")
		}
		if err := policyDispatch(d, context.Background(), httptest.NewRecorder(), "new-failure", false); err == nil {
			t.Fatal("new failure reported success")
		}
		id := fakeHealthIdentity(t, d, "fake", fakeRouteModel(t, d, "fake"), "C1_FAKE_SECRET")
		if state := d.health.State(id); state.State != "cooling" {
			t.Fatalf("new failure was not recorded: %+v", state)
		}
		mu.Lock()
		writer := firstBody
		mu.Unlock()
		_, _ = writer.Write([]byte(hotOK))
		_ = writer.Close()
		if err := waitDone(t, firstDone); err != nil {
			t.Fatal(err)
		}
		if state := d.health.State(id); state.State != "cooling" {
			t.Fatalf("late old success cleared newer failure: %+v", state)
		}
	})
}

type failingHTTPWriter struct {
	header http.Header
	code   int
}

func (w *failingHTTPWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}
func (w *failingHTTPWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func (w *failingHTTPWriter) WriteHeader(status int)    { w.code = status }

type flushFailWriter struct {
	header http.Header
	code   int
}

func (w *flushFailWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}
func (w *flushFailWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *flushFailWriter) WriteHeader(status int)      { w.code = status }

// closeSignalBody signals after ReadHTTPFailure has consumed the complete body
// and the caller is about to close it, then holds that close until the test has
// changed the local safety state. The attempt still owns its recovery scopes at
// this point; the caller releases them only after the response is classified.
type closeSignalBody struct {
	reader  io.Reader
	closed  chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *closeSignalBody) Read(p []byte) (int, error) { return b.reader.Read(p) }
func (b *closeSignalBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	<-b.release
	return nil
}
func (w *flushFailWriter) FlushError() error { return errors.New("synthetic flush failure") }

func TestRecoveryOwnerReleasedOnLocalFailures(t *testing.T) {
	wantCode := map[string]string{
		"transport":     "upstream_connect_failed",
		"read":          gateway.CodeUpstreamReadFailed,
		"cancel":        gateway.CodeCancelled,
		"write":         gateway.CodeDownstreamWriteFailed,
		"flush":         gateway.CodeDownstreamWriteFailed,
		"start_attempt": "store_unavailable",
		// The persistent attempt-row UPDATE fault also fails the terminal
		// metadata barrier, so the remaining observable exit is the existing
		// telemetry-unavailable code. The still-inflight row is checked while
		// the trigger remains effective below.
		"finish_attempt": "telemetry_unavailable",
	}
	for _, mode := range []string{"transport", "read", "cancel", "write", "flush", "start_attempt", "finish_attempt"} {
		t.Run(mode, func(t *testing.T) {
			clock := &policyClock{at: time.Unix(120000, 0)}
			var mu sync.Mutex
			calls := 0
			var hosts []string
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			d, st := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				calls++
				call := calls
				hosts = append(hosts, r.URL.Host)
				mu.Unlock()
				if call > 1 {
					return hotResponse(200, hotOK), nil
				}
				switch mode {
				case "transport":
					return nil, errors.New("synthetic transport failure")
				case "read":
					// A final 2xx body is read by Relay; its local read failure is
					// still a neutral local exit. A non-2xx error body now follows
					// the real received status instead (Task A1).
					resp := hotResponse(200, "")
					resp.Body = io.NopCloser(errorReader{})
					return resp, nil
				case "cancel":
					cancel()
					return hotResponse(429, `{}`), nil
				case "start_attempt":
					return hotResponse(200, hotOK), nil
				case "finish_attempt":
					return hotResponse(402, `{"error":"temporary"}`), nil
				}
				resp := hotResponse(200, `data: {"choices":[{"index":0,"delta":{"content":"semantic"}}]}`+"\n\ndata: [DONE]\n\n")
				resp.Header.Set("Content-Type", "text/event-stream")
				return resp, nil
			}), func(s *seams) { s.now = clock.now })
			identity := seedCandidateAndCredentialRecovery(t, d, clock)
			switch mode {
			case "start_attempt":
				if _, err := policyDB(t).Exec(`CREATE TRIGGER fail_attempt BEFORE INSERT ON request_attempts BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { policyExecRetry(t, policyDB(t), `DROP TRIGGER IF EXISTS fail_attempt`) })
			case "finish_attempt":
				// This trigger stays effective until the still-inflight attempt
				// row has been observed. A fail-once mutation would introduce a
				// queuedFinalize race with the metadata assertion.
				if _, err := policyDB(t).Exec(`CREATE TRIGGER fail_finish_attempt BEFORE UPDATE ON request_attempts BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { policyExecRetry(t, policyDB(t), `DROP TRIGGER IF EXISTS fail_finish_attempt`) })
			}
			dispatchCtx := context.Background()
			if mode == "cancel" {
				dispatchCtx = ctx
			}
			var writer http.ResponseWriter = httptest.NewRecorder()
			if mode == "write" {
				writer = &failingHTTPWriter{}
			}
			if mode == "flush" {
				writer = &flushFailWriter{}
			}
			stream := mode == "write" || mode == "flush"
			err := policyDispatch(d, dispatchCtx, writer, "local-failure", stream)
			var appErr *Error
			if err == nil || !errors.As(err, &appErr) || appErr.Code != wantCode[mode] {
				t.Fatalf("%s local failure: %#v", mode, err)
			}
			switch mode {
			case "start_attempt":
				rows, readErr := st.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1))
				if readErr != nil || len(rows) != 0 {
					t.Fatalf("attempt INSERT fault was not real: rows=%+v err=%v", rows, readErr)
				}
				policyExecRetry(t, policyDB(t), `DROP TRIGGER IF EXISTS fail_attempt`)
			case "finish_attempt":
				// Check the row before dropping the trigger: once metadata
				// retries are unblocked, queuedFinalize may legitimately update
				// it and the inflight assertion would race.
				rows, readErr := st.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1))
				if readErr != nil || len(rows) != 1 || rows[0].Status != "inflight" {
					t.Fatalf("FinishAttempt UPDATE fault was not real while the trigger was effective: rows=%+v err=%v", rows, readErr)
				}
				policyExecRetry(t, policyDB(t), `DROP TRIGGER IF EXISTS fail_finish_attempt`)
			}
			mu.Lock()
			firstCalls := calls
			mu.Unlock()
			if mode == "start_attempt" && firstCalls != 0 {
				t.Fatalf("attempt persistence failure still dispatched: %d", firstCalls)
			}
			if mode == "finish_attempt" && firstCalls != 1 {
				t.Fatalf("FinishAttempt failure dispatched %d times", firstCalls)
			}
			requireOriginalRecoveryScopes(t, d, clock, identity)
			if err := policyDispatch(d, context.Background(), httptest.NewRecorder(), "after-"+mode, false); err != nil {
				t.Fatalf("second request after %s: %v", mode, err)
			}
			mu.Lock()
			secondCalls := calls
			lastHost := hosts[len(hosts)-1]
			mu.Unlock()
			if secondCalls != firstCalls+1 {
				t.Fatalf("%s leaked the recovery owner: calls=%d->%d", mode, firstCalls, secondCalls)
			}
			if want := primaryProviderHost(t, d, "fake"); lastHost != want {
				t.Fatalf("%s leaked the recovery owner to backup %s, want original %s", mode, lastHost, want)
			}
		})
	}
}

type delayedFailureBody struct {
	delay time.Duration
	data  []byte
	once  sync.Once
}

func (b *delayedFailureBody) Read(p []byte) (int, error) {
	b.once.Do(func() { time.Sleep(b.delay) })
	if len(b.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}
func (*delayedFailureBody) Close() error { return nil }

func TestRecoveryPrepareFailureReleasesOwner(t *testing.T) {
	clock := &policyClock{at: time.Unix(130000, 0)}
	prepareCalls := 0
	roundTrips := 0
	var hosts []string
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		roundTrips++
		hosts = append(hosts, r.URL.Host)
		return hotResponse(200, hotOK), nil
	}), func(s *seams) {
		s.now = clock.now
		s.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, hmac string) (upstream.PreparedRequest, error) {
			prepareCalls++
			if prepareCalls == 1 {
				return upstream.PreparedRequest{}, &upstream.Error{Code: upstream.CodeInvalidTarget, Detail: "synthetic prepare failure"}
			}
			return upstream.PrepareNativeRequest(route, body, stream, key, hmac)
		}
	})
	identity := seedCandidateAndCredentialRecovery(t, d, clock)
	var appErr *Error
	if err := policyDispatch(d, context.Background(), httptest.NewRecorder(), "prepare-failure", false); !errors.As(err, &appErr) || appErr.Code != "internal_error" || appErr.Status != http.StatusInternalServerError {
		t.Fatalf("prepare failure shape: %#v", err)
	}
	if prepareCalls != 1 || roundTrips != 0 {
		t.Fatalf("prepare failure leaked a dispatch: prepare=%d roundtrip=%d", prepareCalls, roundTrips)
	}
	requireOriginalRecoveryScopes(t, d, clock, identity)
	if err := policyDispatch(d, context.Background(), httptest.NewRecorder(), "after-prepare-failure", false); err != nil {
		t.Fatalf("prepare failure leaked the recovery owner: %v", err)
	}
	if roundTrips != 1 || hosts[0] != primaryProviderHost(t, d, "fake") {
		t.Fatalf("recovery owner was not reusable in place: roundtrip=%d host=%s", roundTrips, hosts[0])
	}
}

func TestRecoveryFinalizeFailureReleasesOwner(t *testing.T) {
	clock := &policyClock{at: time.Unix(135000, 0)}
	calls := 0
	var hosts []string
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		hosts = append(hosts, r.URL.Host)
		return hotResponse(200, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	identity := seedCandidateAndCredentialRecovery(t, d, clock)
	db := policyDB(t)
	if _, err := db.Exec(`CREATE TRIGGER fail_finalize BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	defer func() { policyExecRetry(t, db, `DROP TRIGGER IF EXISTS fail_finalize`) }()
	w, err := failoverDispatch(d, context.Background(), false)
	// R4 makes successful completion asynchronous, as on main's single path:
	// the worker failure degrades telemetry, not the already-complete reply.
	if err != nil || w.Code != http.StatusOK || calls != 1 {
		t.Fatalf("finalize failure shape: status=%d calls=%d err=%#v", w.Code, calls, err)
	}
	waitCommittedWork(t, d, d.queue.TelemetryDegraded)
	policyExecRetry(t, db, `DROP TRIGGER IF EXISTS fail_finalize`)
	requireOriginalRecoveryScopes(t, d, clock, identity)
	if err := policyDispatch(d, context.Background(), httptest.NewRecorder(), "after-finalize-failure", false); err != nil {
		t.Fatalf("finalize failure leaked the recovery owner: %v", err)
	}
	if calls != 2 || hosts[1] != primaryProviderHost(t, d, "fake") {
		t.Fatalf("finalize failure did not release the recovery owner: calls=%d host=%s", calls, hosts[len(hosts)-1])
	}
}

func TestRecoveryTotalDeadlineReleasesOwner(t *testing.T) {
	clock := &policyClock{at: time.Unix(140000, 0)}
	calls := 0
	var hosts []string
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		hosts = append(hosts, r.URL.Host)
		if calls == 1 {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return hotResponse(200, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	identity := seedCandidateAndCredentialRecovery(t, d, clock)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	var appErr *Error
	w, err := failoverDispatch(d, ctx, false)
	if !errors.As(err, &appErr) || appErr.Code != gateway.CodeUpstreamTimeout || w.Code != http.StatusGatewayTimeout || calls != 1 {
		t.Fatalf("total deadline shape: status=%d calls=%d err=%#v", w.Code, calls, err)
	}
	requireOriginalRecoveryScopes(t, d, clock, identity)
	if err := policyDispatch(d, context.Background(), httptest.NewRecorder(), "after-deadline", false); err != nil {
		t.Fatalf("deadline leaked the recovery owner: %v", err)
	}
	if calls != 2 || hosts[1] != primaryProviderHost(t, d, "fake") {
		t.Fatalf("deadline did not release the recovery owner in place: calls=%d host=%s", calls, hosts[len(hosts)-1])
	}
}

func TestRecoveryTimeoutAfterCompleteHTTPIsHealthNeutral(t *testing.T) {
	clock := &policyClock{at: time.Unix(145000, 0)}
	calls := 0
	var hosts []string
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		hosts = append(hosts, r.URL.Host)
		if calls == 1 {
			resp := hotResponse(429, "")
			resp.Body = &delayedFailureBody{delay: time.Second, data: []byte(`{"error":"temporary"}`)}
			return resp, nil
		}
		return hotResponse(200, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	identity := seedCandidateAndCredentialRecovery(t, d, clock)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	var appErr *Error
	w, err := failoverDispatch(d, ctx, false)
	if !errors.As(err, &appErr) || appErr.Code != gateway.CodeUpstreamTimeout || w.Code != http.StatusGatewayTimeout || calls != 1 {
		t.Fatalf("timeout after complete HTTP shape: status=%d calls=%d err=%#v", w.Code, calls, err)
	}
	if state := d.health.State(identity); state.State != "unknown" || state.RetryAt != nil {
		t.Fatalf("timeout after a full HTTP body applied a health penalty: %+v", state)
	}
	requireOriginalRecoveryScopes(t, d, clock, identity)
	if err := policyDispatch(d, context.Background(), httptest.NewRecorder(), "after-http-timeout", false); err != nil {
		t.Fatalf("timeout after HTTP did not release the recovery owner: %v", err)
	}
	if calls != 2 || hosts[1] != primaryProviderHost(t, d, "fake") {
		t.Fatalf("timeout after HTTP did not release the recovery owner in place: calls=%d host=%s", calls, hosts[len(hosts)-1])
	}
}

type zeroByteWriter struct {
	header http.Header
	code   int
}

func (w *zeroByteWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}
func (w *zeroByteWriter) Write([]byte) (int, error) { return 0, nil }
func (w *zeroByteWriter) WriteHeader(status int)    { w.code = status }

func TestRecoveryCommittedZeroByteAndHeaderOnlyWritesAreNotReplayed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		writer func() http.ResponseWriter
	}{
		{"zero_byte_write", func() http.ResponseWriter { return &zeroByteWriter{} }},
		{"header_only_write_error", func() http.ResponseWriter { return &failingHTTPWriter{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &policyClock{at: time.Unix(150000, 0)}
			calls := 0
			var hosts []string
			d, st := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				hosts = append(hosts, r.URL.Host)
				if calls > 1 {
					return hotResponse(200, hotOK), nil
				}
				resp := hotResponse(200, `data: {"choices":[{"index":0,"delta":{"content":"semantic"}}]}`+"\n\ndata: [DONE]\n\n")
				resp.Header.Set("Content-Type", "text/event-stream")
				return resp, nil
			}), func(s *seams) { s.now = clock.now })
			identity := seedCandidateAndCredentialRecovery(t, d, clock)
			writer := tc.writer()
			var appErr *Error
			err := policyDispatch(d, context.Background(), writer, "committed-write", true)
			if !errors.As(err, &appErr) || appErr.Code != gateway.CodeDownstreamWriteFailed || calls != 1 {
				t.Fatalf("committed write shape: calls=%d err=%#v", calls, err)
			}
			if want := primaryProviderHost(t, d, "fake"); hosts[0] != want {
				t.Fatalf("backup qualified after commit: %s, want original %s", hosts[0], want)
			}
			switch committed := writer.(type) {
			case *zeroByteWriter:
				if committed.code != http.StatusOK {
					t.Fatalf("zero-byte commit status = %d", committed.code)
				}
			case *failingHTTPWriter:
				if committed.code != http.StatusOK {
					t.Fatalf("header-only commit status = %d", committed.code)
				}
			}
			rows, readErr := st.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1))
			if readErr != nil || len(rows) != 1 || rows[0].CommitState != "yes" || rows[0].UpstreamStatus == nil || *rows[0].UpstreamStatus != 200 {
				t.Fatalf("real commit boundary was not recorded: rows=%+v err=%v", rows, readErr)
			}
			requireOriginalRecoveryScopes(t, d, clock, identity)
			if err := policyDispatch(d, context.Background(), httptest.NewRecorder(), "after-committed-write", false); err != nil {
				t.Fatalf("committed write leaked the recovery owner: %v", err)
			}
			if calls != 2 || hosts[1] != primaryProviderHost(t, d, "fake") {
				t.Fatalf("committed write replayed or leaked the owner: calls=%d host=%s", calls, hosts[len(hosts)-1])
			}
		})
	}
}

func policyDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(os.Getenv("HOME"), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestRecoveryOwnerReleasedOnPrivacyBlock(t *testing.T) {
	clock := &policyClock{at: time.Unix(140000, 0)}
	calls := 0
	var hosts []string
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		hosts = append(hosts, r.URL.Host)
		return hotResponse(200, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	identity := seedCandidateAndCredentialRecovery(t, d, clock)
	s, _ := privacyFixture(t, d, true, "")
	updateFailoverPrivacy(t, s, func(settings *privacy.Settings) {
		settings.Actions["TERM"] = "block"
	})
	raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"FAILOVER_PRIVATE_PROMPT"}],"stream":false}`)
	dispatch := func() error {
		return d.DispatchRequest(context.Background(), httptest.NewRecorder(), configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": []string{"privacy-block"}}, raw)
	}
	if err := dispatch(); err == nil || calls != 0 {
		t.Fatalf("privacy block did not stop before dispatch: calls=%d err=%v", calls, err)
	}
	updateFailoverPrivacy(t, s, func(settings *privacy.Settings) { settings.Enabled = false })
	requireOriginalRecoveryScopes(t, d, clock, identity)
	if err := dispatch(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || hosts[0] != primaryProviderHost(t, d, "fake") {
		t.Fatalf("privacy failure leaked the recovery owner: calls=%d host=%s", calls, hosts[len(hosts)-1])
	}
}
