package modelcatalog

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

// catalogWireReceiver records requests as the real HTTP server received them,
// after the production client serialized them. Nothing is captured inside the
// injected RoundTripper.
type catalogWireReceiver struct {
	srv   *httptest.Server
	mu    sync.Mutex
	wires []outboundtest.WireRequest
}

func newCatalogWireReceiver(t *testing.T, tls bool, body string) *catalogWireReceiver {
	t.Helper()
	r := &catalogWireReceiver{}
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

func (r *catalogWireReceiver) captured() []outboundtest.WireRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]outboundtest.WireRequest(nil), r.wires...)
}

// catalogLoopbackTransport keeps the production host name while dialing the
// synthetic TLS receiver, so the saved and default-transport paths send the
// same canonical destination they would in production.
func catalogLoopbackTransport(t *testing.T, srv *httptest.Server) *http.Transport {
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

// Exercise the catalog constructor and the preview client copied from it.
func TestCatalogVendorWireIdentity(t *testing.T) {
	receiver := newCatalogWireReceiver(t, false, `{"data":[{"id":"wire-model"}]}`)
	base := receiver.srv.URL + "/v1"
	var routed atomic.Int32
	local := receiver.srv.Client().Transport
	s := NewService(Dependencies{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		routed.Add(1)
		return local.RoundTrip(r)
	})})
	if _, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "wire-account", BaseURL: base, Credential: "synthetic-catalog-key", OfficialProvider: "relay-a"}); err != nil {
		t.Fatalf("RefreshProvider: %v", err)
	}
	if _, err := s.PreviewProvider(context.Background(), PreviewInput{BaseURL: base, Credential: "synthetic-preview-key", Protocol: "openai-chat", Preset: "relay-a", OfficialProvider: "relay-a"}); err != nil {
		t.Fatalf("PreviewProvider: %v", err)
	}
	if got := routed.Load(); got != 2 {
		t.Fatalf("injected catalog transport used %d times, want 2", got)
	}
	wires := receiver.captured()
	if len(wires) != 2 {
		t.Fatalf("captured %d catalog requests, want 2 (saved and preview)", len(wires))
	}
	for i, auth := range []string{"Bearer synthetic-catalog-key", "Bearer synthetic-preview-key"} {
		wire := wires[i]
		outboundtest.AssertVendorWire(t, wire, outboundtest.WireOptions{AtReceiver: true})
		if wire.Method != http.MethodGet || wire.URL != base+"/models" || wire.Header.Get("Authorization") != auth {
			t.Fatalf("catalog request %d has the wrong method, URL or credential", i)
		}
	}
}

func TestCatalogVendorWireIdentityDefaultTransport(t *testing.T) {
	receiver := newCatalogWireReceiver(t, true, `{"relay-a":{"api":"https://relay-a.example.invalid/v1","models":{"wire-model":{"id":"wire-model"}}}}`)
	local := catalogLoopbackTransport(t, receiver.srv)
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = local
	s := NewService(Dependencies{})
	if _, err := s.RefreshMetadata(t.Context()); err != nil {
		t.Fatalf("RefreshMetadata with default transport: %v", err)
	}
	wires := receiver.captured()
	if len(wires) != 1 {
		t.Fatalf("captured %d metadata requests, want 1", len(wires))
	}
	wire := wires[0]
	outboundtest.AssertVendorWire(t, wire, outboundtest.WireOptions{AtReceiver: true})
	if wire.Method != http.MethodGet || wire.URL != MetadataURL || wire.Header.Get("Authorization") != "" {
		t.Fatal("metadata request has the wrong method, URL or credential")
	}
}
