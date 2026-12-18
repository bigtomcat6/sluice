package app

import (
	"context"
	"net/http"
	"testing"

	"sluice/internal/configured"
)

// TestDoctorProbeCommandCodeSessionHeader covers the standalone doctor's live
// probe preparation path: it rebuilds the trusted header map with the fixed
// placeholder session, so a Command Code target still carries a derived
// CommandCode-Session-Id without contacting the real service.
func TestDoctorProbeCommandCodeSessionHeader(t *testing.T) {
	var got http.Header
	deps := cliDeps{probeTransport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Clone()
		return hotResponse(http.StatusOK, `{"ok":true}`), nil
	})}
	route := configured.Route{
		API: "openai-compatible", BaseURL: "https://api.commandcode.ai/provider/v1",
		UpstreamModel: "wire-model", ProviderID: "account-a",
	}
	if err := probeRoute(context.Background(), deps, route, "synthetic-doctor-key"); err != nil {
		t.Fatalf("probeRoute: %v", err)
	}
	const want = "145390b8719f7edd35fd200ff979c9ba2228f0d104d27bcb3bd9d3aedcaf456c"
	if header := got.Get("CommandCode-Session-Id"); header != want {
		t.Fatalf("doctor probe session header = %q, want the fixed placeholder derivation", header)
	}
}
