package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func modelCoresSettingsJSON(t *testing.T, mode string) []byte {
	t.Helper()
	settings := privacySettingsFixture()
	settings.ModelCores = mode
	raw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal("marshal model cores settings fixture")
	}
	if mode == "" || mode == ModelCoresAll {
		// Settings omits the default field; build the explicit wire spelling
		// separately for the "all clears" cases.
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal("decode model cores settings fixture")
		}
		delete(fields, modelCoresField)
		raw, err = json.Marshal(fields)
		if err != nil {
			t.Fatal("marshal omitted model cores settings fixture")
		}
		if mode == ModelCoresAll {
			raw = append(raw[:len(raw)-1], []byte(`,"model_cores":"all"}`)...)
		}
	}
	return raw
}

func TestModelCoresSettings(t *testing.T) {
	t.Run("default is all and stays off the wire", func(t *testing.T) {
		got := defaultSettings()
		if got.ModelCores != "" || got.EffectiveModelCores() != ModelCoresAll {
			t.Fatalf("default model cores = %q effective %q", got.ModelCores, got.EffectiveModelCores())
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal("marshal default settings")
		}
		if bytes.Contains(raw, []byte(`"`+modelCoresField+`"`)) {
			t.Fatalf("default settings persisted the field: %s", raw)
		}
	})

	t.Run("efficiency round-trips and all normalizes away", func(t *testing.T) {
		got, err := DecodeSettings(modelCoresSettingsJSON(t, ModelCoresEfficiency))
		if err != nil {
			t.Fatalf("efficiency rejected: %v", err)
		}
		if got.ModelCores != ModelCoresEfficiency || got.EffectiveModelCores() != ModelCoresEfficiency {
			t.Fatalf("efficiency decoded as %q", got.ModelCores)
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal("marshal efficiency settings")
		}
		if !bytes.Contains(raw, []byte(`"model_cores":"efficiency"`)) {
			t.Fatalf("efficiency missing from re-encoded settings: %s", raw)
		}

		explicitAll, err := DecodeSettings(modelCoresSettingsJSON(t, ModelCoresAll))
		if err != nil {
			t.Fatalf("explicit all rejected: %v", err)
		}
		if explicitAll.ModelCores != ModelCoresAll || explicitAll.EffectiveModelCores() != ModelCoresAll {
			t.Fatalf("explicit all decoded as %q", explicitAll.ModelCores)
		}
		compiled, _, err := compileSettings(explicitAll)
		if err != nil || compiled.ModelCores != "" {
			t.Fatalf("explicit all compiled as %q err=%v", compiled.ModelCores, err)
		}
		raw, err = json.Marshal(compiled)
		if err != nil {
			t.Fatal("marshal compiled all")
		}
		if bytes.Contains(raw, []byte(`"`+modelCoresField+`"`)) {
			t.Fatalf("all was persisted: %s", raw)
		}
	})

	t.Run("omitted legacy value is recorded", func(t *testing.T) {
		got, err := DecodeSettings(modelCoresSettingsJSON(t, ""))
		if err != nil {
			t.Fatalf("legacy settings rejected: %v", err)
		}
		if got.ModelCores != "" || !got.modelCoresOmitted {
			t.Fatalf("legacy omission = %q omitted=%t", got.ModelCores, got.modelCoresOmitted)
		}
		if got.EffectiveModelCores() != ModelCoresAll {
			t.Fatalf("legacy effective mode = %q", got.EffectiveModelCores())
		}
		update, err := DecodeUpdateRequest(mediaUpdateJSON(t, "revision", modelCoresSettingsJSON(t, "")))
		if err != nil || !update.Settings.modelCoresOmitted {
			t.Fatalf("legacy update omission = %t err=%v", update.Settings.modelCoresOmitted, err)
		}
	})

	t.Run("invalid values and shapes are rejected", func(t *testing.T) {
		valid := modelCoresSettingsJSON(t, ModelCoresEfficiency)
		cases := []struct {
			name string
			raw  []byte
		}{
			{"empty", bytes.Replace(valid, []byte(`"model_cores":"efficiency"`), []byte(`"model_cores":""`), 1)},
			{"case variant", bytes.Replace(valid, []byte(`"model_cores":"efficiency"`), []byte(`"model_cores":"Efficiency"`), 1)},
			{"unknown", bytes.Replace(valid, []byte(`"model_cores":"efficiency"`), []byte(`"model_cores":"performance"`), 1)},
			{"null", bytes.Replace(valid, []byte(`"model_cores":"efficiency"`), []byte(`"model_cores":null`), 1)},
			{"number", bytes.Replace(valid, []byte(`"model_cores":"efficiency"`), []byte(`"model_cores":1`), 1)},
			{"bool", bytes.Replace(valid, []byte(`"model_cores":"efficiency"`), []byte(`"model_cores":true`), 1)},
			{"duplicate", []byte(strings.TrimSuffix(string(valid), "}") + `,"model_cores":"all"}`)},
			{"escaped duplicate", bytes.Replace(valid, []byte(`"model_cores":"efficiency"`), []byte(`"model_\u0063ores":"efficiency","model_cores":"all"`), 1)},
		}
		for _, tc := range cases {
			if _, err := DecodeSettings(tc.raw); err == nil {
				t.Fatalf("%s: accepted malformed model cores", tc.name)
			}
			if _, err := DecodeUpdateRequest(mediaUpdateJSON(t, "revision", tc.raw)); err == nil {
				t.Fatalf("%s: update accepted malformed model cores", tc.name)
			}
		}
	})
}

func TestModelCoresPersistenceAndInheritance(t *testing.T) {
	t.Run("only efficiency is written and reloads", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		path := filepath.Join(dir, privateSettingsName)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read default settings: %v", err)
		}
		if bytes.Contains(raw, []byte(`"`+modelCoresField+`"`)) {
			t.Fatalf("default document wrote model_cores: %s", raw)
		}

		saved := updateWithSettings(t, repo, repo.Inspect().Revision, func(s *Settings) {
			s.ModelCores = ModelCoresEfficiency
		})
		if saved.Settings.ModelCores != ModelCoresEfficiency {
			t.Fatalf("saved mode = %q", saved.Settings.ModelCores)
		}
		raw, err = os.ReadFile(path)
		if err != nil {
			t.Fatalf("read saved settings: %v", err)
		}
		if !bytes.Contains(raw, []byte(`"model_cores":"efficiency"`)) {
			t.Fatalf("efficiency not written: %s", raw)
		}
		if err := repo.Close(); err != nil {
			t.Fatalf("close saved repository: %v", err)
		}
		repo = mustOpenPrivacy(t, dir)
		if got := repo.Inspect().Settings.ModelCores; got != ModelCoresEfficiency {
			t.Fatalf("reloaded mode = %q", got)
		}
		if err := repo.Close(); err != nil {
			t.Fatalf("close reloaded repository: %v", err)
		}
	})

	t.Run("legacy partial write inherits and explicit all clears", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		first := updateWithSettings(t, repo, repo.Inspect().Revision, func(s *Settings) {
			s.ModelCores = ModelCoresEfficiency
		})
		settings := repo.Inspect().Settings
		settings.Enabled = true
		settings.Personal = true
		settings.Words = []string{"synthetic-word"}
		settings.ModelCores = "" // models a current client that sent no key
		legacyRaw, err := json.Marshal(settings)
		if err != nil {
			t.Fatal("marshal inherited settings")
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(legacyRaw, &fields); err != nil {
			t.Fatal("decode inherited settings")
		}
		delete(fields, modelCoresField)
		legacyRaw, err = json.Marshal(fields)
		if err != nil {
			t.Fatal("marshal omitted settings")
		}
		req, err := DecodeUpdateRequest(mediaUpdateJSON(t, first.Revision, legacyRaw))
		if err != nil || !req.Settings.modelCoresOmitted {
			t.Fatalf("legacy update: omitted=%t err=%v", req.Settings.modelCoresOmitted, err)
		}
		inherited, err := repo.Update(context.Background(), req)
		if err != nil {
			t.Fatalf("legacy update rejected: %v", err)
		}
		if inherited.Settings.ModelCores != ModelCoresEfficiency {
			t.Fatalf("omitted legacy write reset mode to %q", inherited.Settings.ModelCores)
		}
		if !inherited.Settings.Enabled || !inherited.Settings.Personal || len(inherited.Settings.Words) != 1 {
			t.Fatalf("legacy write changed unrelated settings: %+v", inherited.Settings)
		}

		// A stale legacy write must conflict without changing anything.
		staleReq, err := DecodeUpdateRequest(mediaUpdateJSON(t, first.Revision, legacyRaw))
		if err != nil {
			t.Fatalf("stale decode: %v", err)
		}
		if _, err := repo.Update(context.Background(), staleReq); err == nil {
			t.Fatal("stale legacy write accepted")
		}
		if got := repo.Inspect(); got.Revision != inherited.Revision || got.Settings.ModelCores != ModelCoresEfficiency {
			t.Fatalf("stale legacy write changed state: %+v", got.Settings)
		}

		// Explicit all is present on the wire and clears the stored mode.
		explicitAll := repo.Inspect().Settings
		explicitAll.ModelCores = ModelCoresAll
		cleared, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: inherited.Revision, Settings: explicitAll})
		if err != nil {
			t.Fatalf("explicit all rejected: %v", err)
		}
		if cleared.Settings.ModelCores != "" {
			t.Fatalf("explicit all stored %q", cleared.Settings.ModelCores)
		}
		raw, err := os.ReadFile(filepath.Join(repo.stateDir, privateSettingsName))
		if err != nil {
			t.Fatalf("read cleared document: %v", err)
		}
		if bytes.Contains(raw, []byte(`"`+modelCoresField+`"`)) {
			t.Fatalf("cleared document still writes model_cores: %s", raw)
		}
	})
}

func TestModelCoresUpdateOnlyKeepsEpochAndCaches(t *testing.T) {
	fixture := newServiceFixture(t, nil, true)
	before := fixture.svc.Inspect()
	oldPolicy := fixture.repo.Freeze()
	epoch := oldPolicy.DetectorEpoch()

	changed := fixture.update(t, func(s *Settings) {
		s.ModelCores = ModelCoresEfficiency
	})
	if changed.Settings.ModelCores != ModelCoresEfficiency {
		t.Fatalf("mode-only update did not persist: %+v", changed.Settings)
	}
	if got := fixture.repo.Freeze().DetectorEpoch(); got != epoch {
		t.Fatalf("mode-only update bumped detector epoch %d -> %d", epoch, got)
	}
	// Work admitted before the save keeps its frozen policy and old mode; the
	// epoch check still admits it, so the save did not interrupt queued work.
	if err := fixture.svc.CheckDetectorEpoch(oldPolicy); err != nil {
		t.Fatalf("mode-only update revoked the frozen policy: %v", err)
	}
	if oldPolicy.data == nil || oldPolicy.data.settings.ModelCores != "" {
		t.Fatalf("frozen policy mode = %+v", oldPolicy.data)
	}
	if got := fixture.repo.Freeze().Revision(); got != changed.Revision {
		t.Fatalf("frozen revision = %q", got)
	}
	fixture.manager.mu.Lock()
	resets := fixture.manager.resetCalls
	fixture.manager.mu.Unlock()
	if resets != 0 {
		t.Fatalf("mode-only update reset caches %d times", resets)
	}

	if _, err := fixture.svc.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: before.Settings}); err == nil {
		t.Fatal("stale mode update accepted")
	}
	if got := fixture.svc.Inspect().Settings.ModelCores; got != ModelCoresEfficiency {
		t.Fatalf("stale update cleared mode: %q", got)
	}
}

func TestPrivacyDocumentWithoutCoresDropsShape(t *testing.T) {
	cores, efficiency := 8, 6
	doc := PrivacyDocument{
		PrivacyVersion: PrivacyVersion,
		Revision:       "revision",
		Available:      true,
		Settings:       Settings{ModelCores: ModelCoresEfficiency},
		Model:          ModelStatus{ModelID: ModelAstrLinkGuard, Cores: &cores, EfficiencyCores: &efficiency},
		Models: map[string]ModelStatus{
			ModelAstrLinkGuard: {ModelID: ModelAstrLinkGuard, Cores: &cores, EfficiencyCores: &efficiency},
			ModelPrivacyFilter: {ModelID: ModelPrivacyFilter, Cores: &cores, EfficiencyCores: &efficiency},
		},
	}
	legacy := doc.WithoutCoresDetails()
	if legacy.Settings.ModelCores != "" || legacy.Model.Cores != nil || legacy.Model.EfficiencyCores != nil {
		t.Fatalf("legacy document kept cores: %+v", legacy)
	}
	for id, status := range legacy.Models {
		if status.Cores != nil || status.EfficiencyCores != nil {
			t.Fatalf("legacy nested %s kept cores", id)
		}
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy document: %v", err)
	}
	for _, name := range []string{modelCoresField, "cores", "efficiency_cores"} {
		if bytes.Contains(raw, []byte(`"`+name+`"`)) {
			t.Fatalf("legacy document leaked %s: %s", name, raw)
		}
	}

	negotiated := doc.WithCoreCounts(8, 6)
	if negotiated.Model.Cores == nil || *negotiated.Model.Cores != 8 || *negotiated.Model.EfficiencyCores != 6 {
		t.Fatalf("guard negotiated status = %+v", negotiated.Model)
	}
	filter := negotiated.Models[ModelPrivacyFilter]
	if filter.Cores == nil || *filter.Cores != 0 || filter.EfficiencyCores == nil || *filter.EfficiencyCores != 0 {
		t.Fatalf("privacy filter negotiated status = %+v", filter)
	}
	raw, err = json.Marshal(negotiated)
	if err != nil {
		t.Fatalf("marshal negotiated document: %v", err)
	}
	for _, want := range []string{`"cores":8`, `"efficiency_cores":6`, `"cores":0`, `"efficiency_cores":0`} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Fatalf("negotiated document missing %s: %s", want, raw)
		}
	}
}
