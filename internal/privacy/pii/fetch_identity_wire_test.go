package pii

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"sluice/internal/outbound/outboundtest"
)

// TestArtifactFetchVendorWireIdentity captures the privacy artifact download
// at the real HTTP receiver, after the production download client has
// serialized it. The override-only client keeps just the transport, so this is
// the same HTTP path a production download uses, with no Authorization, Cookie
// or inherited client identity reaching the artifact host.
func TestArtifactFetchVendorWireIdentity(t *testing.T) {
	target := testTarget(t)
	model := testModelBytes()
	helperZip := canonicalHelperZip(t, target)
	fake := &fakeArtifacts{bodies: map[string][]byte{"/model": model, "/helper": helperZip}}
	var mu sync.Mutex
	var wires []outboundtest.WireRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		wires = append(wires, outboundtest.CaptureWire(t, r))
		mu.Unlock()
		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	state := newStateDir(t)
	inst := newTestInstaller(t, state, testManifest(srv.URL, model, helperZip, target), InstallDeps{Client: srv.Client()})
	startAndWait(t, inst)
	if !inst.Status().Installed {
		t.Fatal("install did not complete")
	}
	mu.Lock()
	captured := append([]outboundtest.WireRequest(nil), wires...)
	mu.Unlock()
	if len(captured) < 2 {
		t.Fatalf("captured %d artifact requests, want at least 2 (model and helper)", len(captured))
	}
	for _, wire := range captured {
		outboundtest.AssertVendorWire(t, wire, outboundtest.WireOptions{AtReceiver: true})
		if wire.Method != http.MethodGet {
			t.Errorf("artifact request method = %s, want GET", wire.Method)
		}
	}
}
