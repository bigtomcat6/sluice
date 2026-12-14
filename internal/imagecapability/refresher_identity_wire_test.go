package imagecapability

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"sluice/internal/outbound/outboundtest"
)

// refresherWireReceiver records requests as the real HTTP server received
// them, after the production refresher client serialized them.
type refresherWireReceiver struct {
	srv   *httptest.Server
	mu    sync.Mutex
	wires []outboundtest.WireRequest
}

func newRefresherWireReceiver(t *testing.T, tls bool, body string) *refresherWireReceiver {
	t.Helper()
	r := &refresherWireReceiver{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.wires = append(r.wires, outboundtest.CaptureWire(t, req))
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	})
	if tls {
		r.srv = httptest.NewTLSServer(handler)
	} else {
		r.srv = httptest.NewServer(handler)
	}
	t.Cleanup(r.srv.Close)
	return r
}

func (r *refresherWireReceiver) captured() []outboundtest.WireRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]outboundtest.WireRequest(nil), r.wires...)
}

// refresherLoopbackTransport keeps the canonical provider host name while
// dialing the synthetic TLS receiver.
func refresherLoopbackTransport(t *testing.T, srv *httptest.Server) *http.Transport {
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

// TestRefresherVendorWireIdentity captures the startup model-list refresh at a
// real loopback receiver after the production client has serialized it. The
// refresh client is built inside NewRefresher, so this proves the production
// construction path keeps the boundary and the blank User-Agent policy.
func TestRefresherVendorWireIdentity(t *testing.T) {
	receiver := newRefresherWireReceiver(t, false, `{"data":[{"id":"upstream-m","input_modalities":["text","image/jpeg"]}]}`)
	base := receiver.srv.URL + "/v1"
	view := refreshView(t, "deepseek", "openai-compatible", base)
	store := NewStore(t.TempDir() + "/state")
	var calls atomic.Int32
	refresher := testRefresher(t, view, store, refresherCountingTransport(t, receiver.srv, &calls))
	refresher.Start(context.Background())
	t.Cleanup(func() { _ = refresher.Shutdown(context.Background()) })
	waitFor(t, func() bool {
		return calls.Load() == 1
	}, "refresh did not reach the injected transport")
	if err := refresher.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	wires := receiver.captured()
	if len(wires) != 1 {
		t.Fatalf("captured %d refresher requests, want 1", len(wires))
	}
	outboundtest.AssertVendorWire(t, wires[0], outboundtest.WireOptions{AtReceiver: true})
	if wires[0].Method != http.MethodGet || wires[0].URL != base+"/models" {
		t.Fatalf("refresh request = %s %s", wires[0].Method, wires[0].URL)
	}
}

func refresherCountingTransport(t *testing.T, srv *httptest.Server, calls *atomic.Int32) http.RoundTripper {
	t.Helper()
	base := srv.Client().Transport
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return base.RoundTrip(r)
	})
}

func TestRefresherVendorWireIdentityDefaultTransport(t *testing.T) {
	receiver := newRefresherWireReceiver(t, true, `{"data":[{"id":"upstream-m"}]}`)
	base := "https://relay-a.example.invalid/v1"
	local := refresherLoopbackTransport(t, receiver.srv)
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = local
	refresher := NewRefresher(Deps{Store: NewStore(t.TempDir() + "/state")})
	if items, err := refresher.fetchModels(t.Context(), base, "synthetic-image-key"); err != nil || len(items) != 1 {
		t.Fatalf("fetch with default transport: items=%v err=%v", items, err)
	}
	wires := receiver.captured()
	if len(wires) != 1 {
		t.Fatalf("captured %d refresher requests, want 1", len(wires))
	}
	wire := wires[0]
	outboundtest.AssertVendorWire(t, wire, outboundtest.WireOptions{AtReceiver: true})
	if wire.Method != http.MethodGet || wire.URL != base+"/models" {
		t.Fatalf("refresh request = %s %s", wire.Method, wire.URL)
	}
}
