package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/routepolicy"
)

func TestC2UseRecoversAbsentSelectionWithDurableGeneration(t *testing.T) {
	d, runtime, _, path, p := c2MutationCompositionFull(t)
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), p.generate)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	other := doc.Providers[0]
	other.ID = "other"
	doc.Providers = append(doc.Providers, other)
	doc.Links[0].Providers = []string{"fake", "other"}
	put := func() control.ConfigResult {
		t.Helper()
		result, err := api.Put(context.Background(), control.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	put()
	for _, provider := range []string{"other", "fake"} {
		if _, err := d.router.Pin(context.Background(), "build", provider, ""); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(path), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER fail_selection BEFORE INSERT ON endpoint_selection BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`); err != nil {
		t.Fatal(err)
	}
	doc.Providers = doc.Providers[1:]
	doc.Links[0].Route = []routepolicy.Card{}
	result := put()
	if len(result.Warnings) != 1 || result.Warnings[0] != "selection_not_persisted" {
		t.Fatal("missing committed warning", result)
	}
	if _, ok := d.router.CurrentSelection("build"); ok {
		t.Fatal("failed alignment remained usable")
	}
	snapshot, err := p.Latest(context.Background())
	if err != nil || snapshot.Selections[0].Current != "" {
		t.Fatal("snapshot fabricated selection", err)
	}
	if _, err := db.Exec(`DROP TRIGGER fail_selection`); err != nil {
		t.Fatal(err)
	}

	configPath, state := hotUsePaths(t)
	token, err := platform.ReadSecret(state, platform.SecretControlToken)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	addr := server.Listener.Addr().String()
	server.Config.Handler = control.NewConfigurationHandler(p, strings.TrimSpace(string(token)), addr, switchForControl(d.router), api)
	server.Start()
	defer server.Close()
	if err := os.WriteFile(configPath, []byte(strings.Replace(hotUseConfig, "127.0.0.1:18788", addr, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	code := runWithDeps(context.Background(), []string{"--config", configPath, "--state-dir", state, "use", "other", "--endpoint", "build", "--json"}, &out, &stderr, cliDeps{})
	if code != 0 {
		t.Fatalf("router use recovery exit=%d: %s", code, stderr.String())
	}
	var receipt control.SelectionResult
	if err := json.Unmarshal(out.Bytes(), &receipt); err != nil || receipt.Previous != "" || receipt.Current != "other" || !receipt.Changed || receipt.Generation != 4 {
		t.Fatalf("wrong receipt: %+v %v", receipt, err)
	}
	row, err := p.store.LoadEndpointSelection(context.Background(), "build")
	if err != nil || row.ProviderID != "other" || row.Generation != 4 {
		t.Fatal("wrong durable recovery", row, err)
	}
	// A subsequent command remains idempotent and is accepted by the same client.
	result2, err := postSelection(context.Background(), addr, strings.TrimSpace(string(token)), "build", "other")
	if err != nil || result2.Changed || result2.Generation != 4 {
		t.Fatal("idempotent recovery", result2, err)
	}
}

func TestC2RecoveryReceiptRetainsSelectionBoundary(t *testing.T) {
	for _, tc := range []struct {
		name       string
		generation int64
		changed    bool
		finishing  map[string]int64
		valid      bool
	}{
		{"initial", 1, true, map[string]int64{}, true},
		{"recovery_finishing", 4, true, map[string]int64{"old": 1}, true},
		{"initial_finishing", 1, true, map[string]int64{"old": 1}, false},
		{"zero", 0, true, map[string]int64{}, false},
		{"unchanged_absent", 4, false, map[string]int64{}, false},
		{"nil_finishing", 4, true, nil, false},
		{"negative_finishing", 4, true, map[string]int64{"old": -1}, false},
		{"current_finishing", 4, true, map[string]int64{"other": 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := control.SelectionResult{Endpoint: "build", Current: "other", Changed: tc.changed, Generation: tc.generation, SelectedAt: "2026-10-07T08:00:00Z", FinishingSessions: tc.finishing}
			if validSelectionResult(r, "build", "other") != tc.valid {
				t.Fatal("selection boundary changed")
			}
		})
	}
}
