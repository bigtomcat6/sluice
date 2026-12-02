package app

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/mistralkey"
)

// TestDoctorProbeAddsMistralVibeAttribution covers the standalone doctor's
// preparation call site: the explicitly opted-in live probe for a Vibe key
// carries the same four metadata values as ordinary dispatch.
func TestDoctorProbeAddsMistralVibeAttribution(t *testing.T) {
	const key = "{{SECRET_4hqeyziyho6dr7q37ck4v6pa2a}}"
	restoreLookup := mistralkey.SetLookup(func(context.Context, string) (string, error) { return mistralkey.Chat, nil })
	t.Cleanup(func() { mistralkey.SetLookup(restoreLookup) })
	var body string
	deps := cliDeps{probeTransport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		body = string(raw)
		return hotResponse(http.StatusOK, `{"ok":true}`), nil
	})}
	route := configured.Route{
		API:           "openai-compatible",
		BaseURL:       "https://api.mistral.ai/v1",
		UpstreamModel: "router",
	}
	if err := probeRoute(context.Background(), deps, route, key); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !strings.Contains(body, `"metadata":{"version":"3.2.0","call_type":"main_call","call_source":"vibe_code","host_kind":"local"}`) {
		t.Fatalf("doctor probe body lost Vibe attribution: %s", body)
	}
}
