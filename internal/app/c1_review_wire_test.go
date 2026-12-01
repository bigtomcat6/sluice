package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/platform"
)

// Exercise the actual cached producer, decoder, CLI HTTP client and selection
// adapter; only the upstream and persistence fault belong to the caller's fixture.
func c1ReviewWireRecovery(t *testing.T, p *SnapshotProducer, d *Dispatcher, endpoint, provider string) {
	t.Helper()
	if err := p.generateRoutingSnapshot(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	s, err := p.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	schemaRaw, err := os.ReadFile("../../api/control.openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Enum []json.RawMessage `json:"enum"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(schemaRaw, &schema); err != nil {
		t.Fatal(err)
	}
	var decisions []string
	for _, raw := range schema.Components.Schemas["RoutingRequest"].Properties["decision"].Enum {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatalf("RoutingRequest.decision enum contains invalid JSON %s", raw)
		}
		decision, ok := value.(string)
		if !ok {
			t.Fatalf("RoutingRequest.decision enum contains non-string %s", raw)
		}
		decisions = append(decisions, decision)
	}
	for _, r := range s.RecentRequests {
		if !slices.Contains(decisions, r.Decision) {
			t.Errorf("current OpenAPI rejects producer decision %s", r.Decision)
		}
	}
	if _, err := control.DecodeSnapshot(raw, control.CoreBuild{Version: Version, Commit: Commit}); err != nil {
		t.Fatal("producer JSON rejected by Go decoder", err)
	}
	if s.Selections[0].Current == "" {
		if len(s.Endpoints[0].Upstreams) == 0 || s.Selections[0].Default == "" {
			t.Fatal("not the genuine startup save-failure state")
		}
		for _, mutate := range []func(*control.SelectionSummary){
			func(v *control.SelectionSummary) { v.Generation = "1" },
			func(v *control.SelectionSummary) { v.SelectedAt = "2026-10-19T00:00:00Z" },
			func(v *control.SelectionSummary) { v.FinishingSessions = map[string]int64{"old": 1} },
		} {
			var bad control.Snapshot
			if err := json.Unmarshal(raw, &bad); err != nil {
				t.Fatal(err)
			}
			mutate(&bad.Selections[0])
			b, _ := json.Marshal(bad)
			if _, err := control.DecodeSnapshot(b, control.CoreBuild{Version: Version, Commit: Commit}); err == nil {
				t.Fatal("accepted malformed no-current metadata")
			}
		}
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, "state")
	if err := platform.EnsureState(state); err != nil {
		t.Fatal(err)
	}
	token, err := platform.ReadSecret(state, platform.SecretControlToken)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = control.NewSelectionHandler(p, string(token), srv.Listener.Addr().String(), switchForControl(d.router))
	srv.Start()
	defer srv.Close()
	path := filepath.Join(root, "config.toml")
	if err := os.WriteFile(path, []byte(fmt.Sprintf("schema_version=4\n[server]\ndata_addr='127.0.0.1:8787'\ncontrol_addr='%s'\n", srv.Listener.Addr())), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := c1CLI(path, state, "status", "--json"); code != 0 {
		t.Fatalf("CLI status=%d %s", code, stderr)
	}
	if code, _, stderr := c1CLI(path, state, "use", provider, "--endpoint", endpoint, "--json"); code != 0 {
		t.Fatalf("CLI recovery=%d %s", code, stderr)
	}
}
