package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
)

// A System One-only link is a decision route, not a conversation model. Keep
// it in the control snapshot for routing pages, but never publish it through
// /v1/models or the OpenCode model fragment/preview.
func TestSystemOneOnlyEndpointIsExcludedFromConversationListings(t *testing.T) {
	d, runtime, cfg, path, producer := c2MutationCompositionFull(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	decision := doc.Providers[0]
	decision.ID = "decision"
	decision.Name = "Decision"
	decision.Protocol = "system-one"
	decision.BaseURL = "https://decision.example.invalid/v1"
	decision.Models = []credentials.RouterProviderModel{{Model: "large", Upstream: "decision/large"}, {Model: "decide-only", Upstream: "decision/only"}}
	doc.Models = append(doc.Models, credentials.RouterModel{ID: "decide-only", ContextLimit: 1000, OutputLimit: 200})
	doc.Providers = append(doc.Providers, decision)
	doc.Links = append(doc.Links,
		credentials.RouterLink{ID: "decide", Models: []string{"decide-only"}, Model: "decide-only", Attempts: 1, Route: []routepolicy.Card{{Provider: "decision"}}},
		credentials.RouterLink{ID: "mixed", Models: []string{"large"}, Model: "large", Attempts: 2, Route: []routepolicy.Card{{Provider: "fake"}, {Provider: "decision"}}},
		credentials.RouterLink{ID: "decide-alias", Models: []string{"decide-only", "large"}, Model: "decide-only", Attempts: 1, Route: []routepolicy.Card{{Provider: "decision"}}},
	)
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links,
	}); err != nil {
		t.Fatalf("put config: %v", err)
	}
	view := runtime.Load()
	cfg.Graph = view.Graph()

	h := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", token: testDataTokenSentinel, dispatcher: d, limiter: gateway.NewLimiter(gateway.MaxConcurrentRequests), telemetryDegraded: d.queue.TelemetryDegraded}
	w := configuredRequest(h, "GET", "/v1/models", testDataTokenSentinel, "")
	if w.Code != 200 {
		t.Fatalf("models status = %d body=%s", w.Code, w.Body.String())
	}
	var listed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	var order []string
	for _, item := range listed.Data {
		ids[item.ID] = true
		order = append(order, item.ID)
	}
	if !ids["build"] || !ids["mixed"] || !ids["decide-alias"] || ids["decide"] {
		t.Fatalf("/v1/models = %v, want build/mixed/decide-alias without decide", ids)
	}
	if len(order) != 3 || order[0] != "build" || order[1] != "mixed" || order[2] != "decide-alias" {
		t.Fatalf("/v1/models order = %v, want [build mixed decide-alias]", order)
	}

	blob, err := openCodeRoutingFragmentJSON(cfg, filepath.Join(t.TempDir(), "data-token"), "1")
	if err != nil {
		t.Fatal(err)
	}
	var fragment openCodeFragment
	if err := json.Unmarshal(blob, &fragment); err != nil {
		t.Fatal(err)
	}
	models := fragment.Provider["sluice"].Models
	if _, ok := models["build"]; !ok {
		t.Fatalf("OpenCode fragment lost conversation model: %s", blob)
	}
	if _, ok := models["mixed"]; !ok {
		t.Fatalf("OpenCode fragment lost mixed model: %s", blob)
	}
	if _, ok := models["decide-alias"]; !ok {
		t.Fatalf("OpenCode fragment lost chat-reachable continuation model: %s", blob)
	}
	if _, ok := models["decide"]; ok {
		t.Fatalf("OpenCode fragment published a System One-only model: %s", blob)
	}

	clock := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	snapshot := producer.routingStaticSnapshot(clock)
	if err := validateRoutingSnapshotMetadata(cfg, view, producer.configPath, snapshot); err != nil {
		t.Fatalf("snapshot validation: %v", err)
	}
	found := map[string]bool{}
	for _, endpoint := range snapshot.Endpoints {
		found[endpoint.ID] = true
	}
	if !found["decide"] || !found["build"] || !found["mixed"] || !found["decide-alias"] {
		t.Fatalf("snapshot no longer publishes every endpoint: %v", found)
	}
}
