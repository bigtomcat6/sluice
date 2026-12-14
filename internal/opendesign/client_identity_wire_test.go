package opendesign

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

// controlWireReceiver records requests as the real TLS server received them,
// after the production control client serialized them.
type controlWireReceiver struct {
	srv   *httptest.Server
	mu    sync.Mutex
	wires []outboundtest.WireRequest
}

func newControlWireReceiver(t *testing.T, status int, body string) *controlWireReceiver {
	t.Helper()
	r := &controlWireReceiver{}
	r.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.wires = append(r.wires, outboundtest.CaptureWire(t, req))
		r.mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *controlWireReceiver) captured() []outboundtest.WireRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]outboundtest.WireRequest(nil), r.wires...)
}

// controlLoopbackTransport keeps the fixed control-plane host name while
// dialing the synthetic TLS receiver.
func controlLoopbackTransport(t *testing.T, srv *httptest.Server) *http.Transport {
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

// The body-bearing device start exercises the wrapped HTTP client with an
// explicit transport, independent of the default transport selection.
func TestControlPlaneVendorWireIdentity(t *testing.T) {
	receiver := newControlWireReceiver(t, http.StatusCreated, validStartBody())
	local := controlLoopbackTransport(t, receiver.srv)
	var routed atomic.Int32
	c := testClient(func(r *http.Request) (*http.Response, error) {
		routed.Add(1)
		return local.RoundTrip(r)
	})
	if _, err := c.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got := routed.Load(); got != 1 {
		t.Fatalf("explicit control transport used %d times, want 1", got)
	}
	wires := receiver.captured()
	if len(wires) != 1 {
		t.Fatalf("captured %d device-start requests, want 1", len(wires))
	}
	wire := wires[0]
	outboundtest.AssertVendorWire(t, wire, outboundtest.WireOptions{AtReceiver: true})
	if wire.Method != http.MethodPost || wire.URL != controlOrigin+"/api/v1/cli/device-authorizations" || len(wire.Body) == 0 {
		t.Fatal("device start is missing the expected method, URL or body")
	}
}

func TestControlPlaneVendorWireIdentityNonHTTPDefault(t *testing.T) {
	const path = "/api/v1/workspaces/current"
	receiver := newControlWireReceiver(t, http.StatusOK, `{"workspaceId":"ws-1","workspaceMemberId":"member-1","workspaceName":"Design"}`)
	local := controlLoopbackTransport(t, receiver.srv)
	var routed atomic.Int32
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		routed.Add(1)
		return local.RoundTrip(r)
	})
	// Do not override c.transport: NewClient has to use the non-HTTP default.
	c := NewClient()
	if _, err := c.CurrentWorkspace(t.Context(), "ctl-synthetic"); err != nil {
		t.Fatalf("CurrentWorkspace: %v", err)
	}
	if got := routed.Load(); got != 1 {
		t.Fatalf("non-HTTP default transport used %d times, want 1", got)
	}
	wires := receiver.captured()
	if len(wires) != 1 {
		t.Fatalf("captured %d workspace requests, want 1", len(wires))
	}
	wire := wires[0]
	outboundtest.AssertVendorWire(t, wire, outboundtest.WireOptions{AtReceiver: true})
	if wire.Method != http.MethodGet || wire.URL != controlOrigin+path || wire.Header.Get("Authorization") != "Bearer ctl-synthetic" {
		t.Fatal("workspace request has the wrong method, URL or credential")
	}
}

func TestControlPlaneVendorWireIdentityClonedDefault(t *testing.T) {
	const path = "/api/v1/workspaces/current"
	const ua = "http-client/1.0"
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		wire := outboundtest.CaptureWire(t, r)
		outboundtest.AssertVendorWire(t, wire, outboundtest.WireOptions{InboundUserAgent: ua})
		if wire.Method != http.MethodGet || wire.URL != "https://"+r.Host+path || wire.Header.Get("Authorization") != "Bearer ctl-synthetic" {
			t.Error("workspace request has the wrong method, URL or credential")
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	trustedControlTestTransport(t, srv)
	base := http.DefaultTransport.(*http.Transport)
	base.Proxy = nil
	base.DialContext = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("stock dialer used instead of the control dialer")
	}
	c := NewClient()
	if rt, ok := c.transport.(*http.Transport); ok {
		t.Cleanup(rt.CloseIdleConnections)
	}
	ctx := outbound.WithClientUserAgent(t.Context(), http.Header{"User-Agent": {ua}})
	req, err := c.newRequest(ctx, http.MethodGet, path, nil, "ctl-synthetic")
	if err != nil {
		t.Fatal(err)
	}
	// Redirect only the destination; the production transport must perform
	// the TLS dial with its replacement dialer and serialize the request.
	local, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	req.URL.Host = local.Host
	if _, code := c.do(req, http.StatusOK); code != "" {
		t.Fatalf("workspace request with cloned default transport: %s", code)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("captured %d workspace requests, want 1", got)
	}
}
