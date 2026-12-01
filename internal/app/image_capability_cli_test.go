package app

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/imagecapability"
)

func TestIntegratePrintUsesVerifiedStartupImageEvidence(t *testing.T) {
	document := strings.Replace(c1Document, `"preset":null,"base_url":"http://127.0.0.1:12345/v1"`, `"preset":"deepseek"`, 1)
	document = strings.Replace(document, `{"model":"large","upstream":"vendor/large"}`, `{"model":"large","upstream":"deepseek-flash"}`, 1)
	path, state := c1Files(t, document)
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	templates, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	loadedView, err := routerView(cfg, state, templates)
	if err != nil {
		t.Fatal(err)
	}
	provider := loadedView.Graph().Providers()[0]
	store := imagecapability.NewStore(state)
	if err := store.EnsureKey(); err != nil {
		t.Fatal(err)
	}
	identity := imagecapability.IdentityFor(provider)
	yes := true
	if err := store.ApplySuccess(identity, "C1_FAKE_SECRET", map[string]imagecapability.ModelEvidence{
		"deepseek-flash": {Image: &yes, InputModalities: imagecapability.NormalizeModalities(&[]string{"text", "image/jpeg"})},
	}, time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := c1CLI(path, state, "integrate", "opencode", "--print")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	var fragment struct {
		Provider map[string]struct {
			Models map[string]json.RawMessage `json:"models"`
		} `json:"provider"`
	}
	if err := json.Unmarshal([]byte(out), &fragment); err != nil {
		t.Fatal(err)
	}
	var model struct {
		Modalities struct {
			Input []string `json:"input"`
		} `json:"modalities"`
	}
	if err := json.Unmarshal(fragment.Provider["sluice"].Models["build"], &model); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(model.Modalities.Input, "image") {
		t.Fatalf("verified startup evidence missing from print advertisement: %+v", model.Modalities.Input)
	}
	// Config check remains evidence-free and offline: it never reads a key.
	if code, _, stderr := c1CLI(path, state, "config", "check"); code != 0 {
		t.Fatalf("config check exit %d: %s", code, stderr)
	}
}
