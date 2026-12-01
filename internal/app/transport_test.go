package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// timeoutError stands in for the transport-level response-header timeout Go
// reports as "net/http: timeout awaiting response headers". It is a net.Error
// timeout but never a context error, so it proves classification does not depend
// on the dispatch context having expired.
type timeoutError struct{}

func (timeoutError) Error() string   { return "net/http: timeout awaiting response headers" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return false }

// TestProductionTransportClonesExactBounds proves productionRoundTripper clones
// a real *http.Transport, applies the Router-owned dial, TLS and response-header
// bounds, and never mutates the base transport.
func TestProductionTransportClonesExactBounds(t *testing.T) {
	base := &http.Transport{}
	base.DialContext = (&net.Dialer{Timeout: time.Millisecond}).DialContext

	wrapped := productionRoundTripper(base)
	got, ok := wrapped.(*http.Transport)
	if !ok {
		t.Fatalf("productionRoundTripper returned %T, want *http.Transport", wrapped)
	}
	if got == base {
		t.Fatal("productionRoundTripper must return a clone, not the base transport")
	}
	if base.TLSHandshakeTimeout != 0 || base.ResponseHeaderTimeout != 0 {
		t.Fatalf("the base transport was mutated: tls=%v header=%v",
			base.TLSHandshakeTimeout, base.ResponseHeaderTimeout)
	}
	if got.TLSHandshakeTimeout != upstreamTLSHandshakeTimeout {
		t.Fatalf("TLSHandshakeTimeout = %v, want %v", got.TLSHandshakeTimeout, upstreamTLSHandshakeTimeout)
	}
	if got.ResponseHeaderTimeout != upstreamResponseHeaderTimeout {
		t.Fatalf("ResponseHeaderTimeout = %v, want %v", got.ResponseHeaderTimeout, upstreamResponseHeaderTimeout)
	}
	if got.DialContext == nil {
		t.Fatal("the clone must carry the bounded production DialContext")
	}
	if dialer := productionDialer(); dialer.Timeout != upstreamDialTimeout {
		t.Fatalf("dial timeout = %v, want %v", dialer.Timeout, upstreamDialTimeout)
	}
	if upstreamDialTimeout != 10*time.Second ||
		upstreamTLSHandshakeTimeout != 10*time.Second ||
		upstreamResponseHeaderTimeout != 180*time.Second {
		t.Fatalf("production bounds drifted: dial=%v tls=%v header=%v",
			upstreamDialTimeout, upstreamTLSHandshakeTimeout, upstreamResponseHeaderTimeout)
	}
}

// TestProductionDialerKeepAliveAndDefaultTransportUntouched pins the production
// dialer policy and process-global immutability: the single production dialer
// carries the fixed 10s timeout and 30s keep-alive, and wrapping
// http.DefaultTransport never mutates it.
func TestProductionDialerKeepAliveAndDefaultTransportUntouched(t *testing.T) {
	dialer := productionDialer()
	if dialer.Timeout != 10*time.Second {
		t.Fatalf("dial timeout = %v, want 10s", dialer.Timeout)
	}
	if dialer.KeepAlive != 30*time.Second {
		t.Fatalf("dial keep-alive = %v, want 30s", dialer.KeepAlive)
	}
	if upstreamDialTimeout != 10*time.Second || upstreamKeepAlive != 30*time.Second {
		t.Fatalf("production dial policy drifted: timeout=%v keepalive=%v", upstreamDialTimeout, upstreamKeepAlive)
	}

	// Cloning must never mutate the process-global transport.
	defaultTransport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatal("http.DefaultTransport is not a *http.Transport")
	}
	beforeDial := defaultTransport.DialContext
	beforeTLS := defaultTransport.TLSHandshakeTimeout
	beforeHeader := defaultTransport.ResponseHeaderTimeout

	_ = productionRoundTripper(http.DefaultTransport)

	if (defaultTransport.DialContext == nil) != (beforeDial == nil) {
		t.Fatal("http.DefaultTransport.DialContext was mutated by productionRoundTripper")
	}
	if defaultTransport.DialContext != nil &&
		reflect.ValueOf(defaultTransport.DialContext).Pointer() != reflect.ValueOf(beforeDial).Pointer() {
		t.Fatal("http.DefaultTransport.DialContext was mutated by productionRoundTripper")
	}
	if defaultTransport.TLSHandshakeTimeout != beforeTLS || defaultTransport.ResponseHeaderTimeout != beforeHeader {
		t.Fatalf("http.DefaultTransport was mutated: tls=%v header=%v",
			defaultTransport.TLSHandshakeTimeout, defaultTransport.ResponseHeaderTimeout)
	}
}

// TestProductionRoundTripperSuppliesProductionDialer proves the production
// constructor supplies the exact production dialer and fixed bounds to the
// clone, rather than merely a func value that happens to share code with
// net.Dialer.DialContext. It replaces the construction seam to record the
// arguments production passes, then delegates to the real constructor.
func TestProductionRoundTripperSuppliesProductionDialer(t *testing.T) {
	original := cloneUpstreamTransport
	t.Cleanup(func() { cloneUpstreamTransport = original })

	var gotBase http.RoundTripper
	var gotDialer *net.Dialer
	var gotTLS, gotHeader time.Duration
	cloneUpstreamTransport = func(base http.RoundTripper, dialer *net.Dialer, tlsHandshakeTimeout, responseHeaderTimeout time.Duration) http.RoundTripper {
		gotBase, gotDialer = base, dialer
		gotTLS, gotHeader = tlsHandshakeTimeout, responseHeaderTimeout
		return original(base, dialer, tlsHandshakeTimeout, responseHeaderTimeout)
	}

	base := &http.Transport{}
	wrapped := productionRoundTripper(base)

	if gotBase != http.RoundTripper(base) {
		t.Fatalf("production supplied base %T, want the exact *http.Transport", gotBase)
	}
	if gotDialer == nil {
		t.Fatal("production must supply the production dialer to the clone")
	}
	if gotDialer.Timeout != 10*time.Second || gotDialer.KeepAlive != 30*time.Second {
		t.Fatalf("production supplied dialer timeout=%v keepalive=%v, want 10s/30s",
			gotDialer.Timeout, gotDialer.KeepAlive)
	}
	if gotDialer.Timeout != upstreamDialTimeout || gotDialer.KeepAlive != upstreamKeepAlive {
		t.Fatalf("production supplied dialer drifted from the fixed policy: %+v", gotDialer)
	}
	if gotTLS != upstreamTLSHandshakeTimeout || gotHeader != upstreamResponseHeaderTimeout {
		t.Fatalf("production supplied bounds tls=%v header=%v, want %v/%v",
			gotTLS, gotHeader, upstreamTLSHandshakeTimeout, upstreamResponseHeaderTimeout)
	}
	if _, ok := wrapped.(*http.Transport); !ok {
		t.Fatalf("productionRoundTripper returned %T, want *http.Transport", wrapped)
	}
}

// TestProductionTransportLeavesInjectedFakeUnchanged proves the deterministic
// non-*http.Transport test seams are returned byte-for-byte unchanged.
func TestProductionTransportLeavesInjectedFakeUnchanged(t *testing.T) {
	fake := &recordingTransport{}
	got := productionRoundTripper(fake)
	if got != http.RoundTripper(fake) {
		t.Fatalf("a non-*http.Transport fake must be returned unchanged, got %T", got)
	}
}

// TestBoundedTransportResponseHeaderTimeoutClosesConnection proves a provider
// that accepts and reads the request but never sends response headers is bounded:
// the RoundTrip fails within the bound with a timeout, the connection is closed,
// and exactly one dial happens. The short injected 50 ms bound keeps the test
// fast without changing the production constants.
func TestBoundedTransportResponseHeaderTimeoutClosesConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var dials int32
	var peerClosed int32
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			atomic.AddInt32(&dials, 1)
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 1024)
				for {
					if _, rerr := c.Read(buf); rerr != nil {
						// EOF/ECONNRESET here is the client-side close that
						// follows the response-header timeout.
						atomic.AddInt32(&peerClosed, 1)
						return
					}
				}
			}(conn)
		}
	}()

	rt := boundedRoundTripper(http.DefaultTransport,
		&net.Dialer{Timeout: time.Second, KeepAlive: time.Second}, time.Second, 50*time.Millisecond)
	req, err := http.NewRequest(http.MethodPost,
		"http://"+ln.Addr().String()+"/v1/chat/completions", strings.NewReader(`{"model":"x"}`))
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	resp, rtErr := rt.RoundTrip(req)
	elapsed := time.Since(start)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if rtErr == nil {
		t.Fatal("a provider that never sends response headers must fail")
	}
	var netErr net.Error
	if !errors.As(rtErr, &netErr) || !netErr.Timeout() {
		t.Fatalf("error %v is not a timeout", rtErr)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("response-header timeout took %v, want it bounded near 50ms", elapsed)
	}

	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&peerClosed) == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&peerClosed); got != 1 {
		t.Fatalf("server observed %d closed connections, want exactly 1", got)
	}
	// A retry would dial a second connection.
	time.Sleep(50 * time.Millisecond)
	if got := atomic.LoadInt32(&dials); got != 1 {
		t.Fatalf("upstream dials = %d, want exactly 1 (no retry)", got)
	}
	_ = ln.Close()
	<-acceptDone
}

// controllableDeadlineContext is a parent context that expires only when the
// test signals it. A real short timeout can fire during admission, before
// RoundTrip is entered; expiring this context after the transport call starts
// keeps the fixture deterministic while still driving the production context
// tree through a parent Done close and a DeadlineExceeded state.
type controllableDeadlineContext struct {
	done chan struct{}
	once sync.Once
}

func newControllableDeadlineContext() *controllableDeadlineContext {
	return &controllableDeadlineContext{done: make(chan struct{})}
}

func (c *controllableDeadlineContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *controllableDeadlineContext) Done() <-chan struct{}       { return c.done }
func (c *controllableDeadlineContext) Value(any) any               { return nil }
func (c *controllableDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *controllableDeadlineContext) expire() {
	c.once.Do(func() { close(c.done) })
}

// TestDispatchBlockedRoundTripDeadlineIsUpstreamTimeout proves a request whose
// parent deadline expires while it is blocked in RoundTrip produces exactly one
// terminal failed/upstream_timeout completion and an uncommitted 504, with no
// retry. The expiry happens only after RoundTrip has started: a short real
// timer can instead fire during admission, which exercises the pre-call
// cancellation guard rather than in-flight RoundTrip classification.
func TestDispatchBlockedRoundTripDeadlineIsUpstreamTimeout(t *testing.T) {
	cfg := hotConfig(t)
	h := newHarness(t, cfg, mustTime(t, "2026-09-21T00:30:00Z"), nil)
	entered := make(chan struct{}, 1)
	h.rt.set(func(req *http.Request, _ int) (*http.Response, error) {
		// Block exactly as a provider that never returns an *http.Response.
		entered <- struct{}{}
		<-req.Context().Done()
		return nil, req.Context().Err()
	})

	ctx := newControllableDeadlineContext()
	defer ctx.expire()
	rec := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() {
		done <- h.d.DispatchRequest(ctx, rec, hotRC, sessionHeader("raw-session-1"), chatBody())
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("RoundTrip was never entered, so the deadline expired before dispatch")
	}
	ctx.expire()
	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("dispatch did not complete after the in-flight deadline expired")
	}

	calls := h.rt.callCount()
	record := h.terminate(fmt.Sprintf("%032x", 1))
	attempts, err2 := h.st.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1))
	if err2 != nil || len(attempts) != 1 || attempts[0].DispatchStarted == nil || !*attempts[0].DispatchStarted {
		t.Fatalf("attempt RoundTrip evidence = %+v err=%v; want one attempted dispatch", attempts, err2)
	}
	// Version 5 keeps parent rows free of dispatch evidence when attempts exist;
	// the attempt row above is the authority.
	if record.DispatchStarted != nil {
		t.Fatalf("parent dispatch evidence = %v, want unknown for an attempt-backed request", *record.DispatchStarted)
	}
	if calls != 1 {
		t.Fatalf("RoundTrip evidence = calls %d; want 1", calls)
	}
	assertAppCode(t, err, "upstream_timeout")
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("downstream status = %d, want 504", rec.Code)
	}
	if record.Status != "failed" || record.CommitState != "no" {
		t.Fatalf("terminal record = status %q commit %q, want failed/no", record.Status, record.CommitState)
	}
	var errorCode any = "<nil>"
	if record.ErrorCode != nil {
		errorCode = *record.ErrorCode
	}
	if errorCode != "upstream_timeout" {
		t.Fatalf("error code = %v, want upstream_timeout", errorCode)
	}
}

// TestDispatchTransportTimeoutIsOneTerminal504 proves a transport-level timeout
// before response headers (the context is still live) is classified as
// upstream_timeout, yields one terminal failed/no completion and an uncommitted
// 504, and never replays.
func TestDispatchTransportTimeoutIsOneTerminal504(t *testing.T) {
	cfg := hotConfig(t)
	h := newHarness(t, cfg, mustTime(t, "2026-09-21T00:30:00Z"), nil)
	h.rt.set(func(*http.Request, int) (*http.Response, error) {
		return nil, timeoutError{}
	})

	rec := httptest.NewRecorder()
	err := h.d.DispatchRequest(context.Background(), rec, hotRC, sessionHeader("raw-session-1"), chatBody())
	assertAppCode(t, err, "upstream_timeout")
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("downstream status = %d, want 504", rec.Code)
	}
	if h.rt.callCount() != 1 {
		t.Fatalf("upstream attempts = %d, want exactly 1", h.rt.callCount())
	}
	if got := h.rt.request(0).URL.String(); !strings.Contains(got, "a.example.invalid") {
		t.Fatalf("a timeout must not fall back to another target: %q", got)
	}
	record := h.terminate(fmt.Sprintf("%032x", 1))
	if record.Status != "failed" || record.CommitState != "no" {
		t.Fatalf("terminal record = status %q commit %q, want failed/no", record.Status, record.CommitState)
	}
	if record.ErrorCode == nil || *record.ErrorCode != "upstream_timeout" {
		t.Fatalf("error code = %v, want upstream_timeout", record.ErrorCode)
	}
}
