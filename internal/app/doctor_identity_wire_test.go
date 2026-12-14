package app

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/outbound/outboundtest"
)

// TestDoctorProbeVendorWireIdentity captures the standalone doctor's one live
// probe at a real loopback receiver, after outbound.Transport has serialized
// it. It proves the injected probe transport is used and that the probe is a
// vendor request with no Sluice identity and the blank User-Agent policy, not
// only that the CLI reports a result.
func TestDoctorProbeVendorWireIdentity(t *testing.T) {
	recorder := &wireRecorder{}
	srv := newWireServer(t, recorder, "doctor-injected", http.StatusOK)
	var routed atomic.Int32
	base := srv.srv.Client().Transport
	deps := cliDeps{probeTransport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		routed.Add(1)
		return base.RoundTrip(r)
	})}
	route := configured.Route{API: "openai-compatible", BaseURL: srv.baseURL(), UpstreamModel: "wire-model"}
	if err := probeRoute(context.Background(), deps, route, "synthetic-doctor-key"); err != nil {
		t.Fatalf("probeRoute: %v", err)
	}
	if got := routed.Load(); got != 1 {
		t.Fatalf("injected probe transport used %d times, want 1", got)
	}
	assertDoctorProbeWire(t, recorder.snapshot(), srv.baseURL()+"/chat/completions")
}

func TestDoctorProbeVendorWireIdentityDefaultTransport(t *testing.T) {
	recorder := &wireRecorder{}
	srv := newWireServer(t, recorder, "doctor-default", http.StatusOK)
	var routed atomic.Int32
	base := srv.srv.Client().Transport
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		routed.Add(1)
		return base.RoundTrip(r)
	})
	// An empty dependency set has to take the production fallback branch.
	route := configured.Route{API: "openai-compatible", BaseURL: srv.baseURL(), UpstreamModel: "wire-model"}
	if err := probeRoute(context.Background(), cliDeps{}, route, "synthetic-doctor-key"); err != nil {
		t.Fatalf("probeRoute with default transport: %v", err)
	}
	if got := routed.Load(); got != 1 {
		t.Fatalf("default probe transport used %d times, want 1", got)
	}
	assertDoctorProbeWire(t, recorder.snapshot(), srv.baseURL()+"/chat/completions")
}

func assertDoctorProbeWire(t *testing.T, captures []wireCapture, wantURL string) {
	t.Helper()
	if len(captures) != 1 {
		t.Fatalf("captured %d doctor probes, want 1", len(captures))
	}
	wire := captures[0].wire
	outboundtest.AssertVendorWire(t, wire, outboundtest.WireOptions{AtReceiver: true})
	if wire.Method != http.MethodPost {
		t.Fatalf("probe method = %s", wire.Method)
	}
	if wire.URL != wantURL {
		t.Fatalf("probe URL = %q", wire.URL)
	}
	if !strings.Contains(string(wire.Body), `"model":"wire-model"`) {
		t.Fatalf("captured probe body = %s", wire.Body)
	}
}
