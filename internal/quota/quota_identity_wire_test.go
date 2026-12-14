package quota

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"

	"sluice/internal/outbound"
	"sluice/internal/outbound/outboundtest"
)

func TestQuotaVendorWireIdentity(t *testing.T) {
	var mu sync.Mutex
	var wires []outboundtest.WireRequest
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		wires = append(wires, outboundtest.CaptureWire(t, r))
		mu.Unlock()
		_, _ = io.WriteString(w, goUsage)
	}))
	t.Cleanup(srv.Close)
	local := quotaLoopbackTransport(t, srv)
	var routed atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		routed.Add(1)
		return local.RoundTrip(r)
	})
	p := provider(t, "https://opencode.ai/zen/go/v1")
	if report := s.Get(t.Context(), p, "wire-revision", false); report.Status != "ready" {
		t.Fatalf("shared quota read = %+v", report)
	}
	if got := routed.Load(); got != 1 {
		t.Fatalf("injected quota transport used %d times, want 1", got)
	}
	mu.Lock()
	captured := append([]outboundtest.WireRequest(nil), wires...)
	mu.Unlock()
	if len(captured) != 1 {
		t.Fatalf("captured %d shared quota requests, want 1", len(captured))
	}
	wire := captured[0]
	outboundtest.AssertVendorWire(t, wire, outboundtest.WireOptions{AtReceiver: true})
	if wire.Method != http.MethodGet || wire.URL != "https://opencode.ai/zen/go/v1/usage" || wire.Header.Get("Authorization") != "Bearer synthetic-key" {
		t.Errorf("quota request = %s %s", wire.Method, wire.URL)
	}
}

// quotaLoopbackTransport keeps the fixed vendor host name while dialing the
// synthetic TLS receiver, so the real fixed-origin reader path is exercised
// over a real socket.
func quotaLoopbackTransport(t *testing.T, srv *httptest.Server) *http.Transport {
	t.Helper()
	base := srv.Client().Transport.(*http.Transport).Clone()
	base.Proxy = nil
	base.TLSClientConfig.ServerName = "example.com" // httptest's certificate
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	t.Cleanup(base.CloseIdleConnections)
	return base
}

func TestQuotaVendorWireIdentityDirectTransport(t *testing.T) {
	const ua = "http-client/1.0"
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		wire := outboundtest.CaptureWire(t, r)
		outboundtest.AssertVendorWire(t, wire, outboundtest.WireOptions{InboundUserAgent: ua})
		if wire.Method != http.MethodGet || wire.URL != "https://console.mistral.ai/api/vibe/whoami" || wire.Header.Get("Authorization") != "Bearer synthetic-kind-key" {
			t.Error("direct quota request has the wrong method, path or credential")
		}
		_, _ = io.WriteString(w, `{"plan_type":"chat"}`)
	}))
	t.Cleanup(srv.Close)

	// Take the real default-transport clone branch, but only dial loopback.
	// The shared client would fail before reaching the receiver.
	base := srv.Client().Transport.(*http.Transport).Clone()
	base.TLSClientConfig.ServerName = "example.com" // httptest's certificate
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	base.Proxy = func(*http.Request) (*url.URL, error) { return nil, errors.New("shared transport used") }
	previous := http.DefaultTransport
	http.DefaultTransport = base
	t.Cleanup(func() { http.DefaultTransport = previous })
	s := New()
	t.Cleanup(s.directClient.CloseIdleConnections)
	ctx := outbound.WithClientUserAgent(t.Context(), http.Header{"User-Agent": {ua}})
	if kind, err := s.MistralKeyKind(ctx, "synthetic-kind-key"); err != nil || kind != "chat" {
		t.Fatalf("direct key-kind read: kind=%q err=%v", kind, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("captured %d direct quota requests, want 1", got)
	}
}
