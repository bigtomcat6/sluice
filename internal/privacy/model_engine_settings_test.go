package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func modelEngineSettingsJSON(t *testing.T, engine string, threads int) []byte {
	t.Helper()
	settings := privacySettingsFixture()
	settings.ModelEngine = engine
	settings.ModelEngineThreads = threads
	raw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal("marshal model engine settings fixture")
	}
	return raw
}

// modelEngineLegacySettingsJSON is the settings document written before the
// model-engine preference existed.
func modelEngineLegacySettingsJSON(t *testing.T) []byte {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(modelEngineSettingsJSON(t, ModelEngineGo, DefaultModelEngineThreads), &fields); err != nil {
		t.Fatal("decode model engine settings fixture")
	}
	delete(fields, modelEngineField)
	delete(fields, modelEngineThreadsField)
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal("marshal legacy model engine settings fixture")
	}
	return raw
}

func TestModelEngineSettings(t *testing.T) {
	t.Run("defaults are ort and two threads", func(t *testing.T) {
		if DefaultModelEngine != ModelEngineORT {
			t.Fatalf("DefaultModelEngine = %q", DefaultModelEngine)
		}
		got := defaultSettings()
		if got.ModelEngine != ModelEngineORT || got.ModelEngineThreads != DefaultModelEngineThreads {
			t.Fatalf("default engine = %q/%d", got.ModelEngine, got.ModelEngineThreads)
		}
		if got.EffectiveModelEngine() != ModelEngineORT || got.EffectiveModelEngineThreads() != 2 {
			t.Fatalf("effective default = %q/%d", got.EffectiveModelEngine(), got.EffectiveModelEngineThreads())
		}
		if (Settings{}).EffectiveModelEngine() != ModelEngineORT {
			t.Fatalf("empty engine reads as %q", (Settings{}).EffectiveModelEngine())
		}
		if !strings.Contains(got.String(), "model_engine:ort") || !strings.Contains(got.String(), "model_engine_threads:2") {
			t.Fatalf("settings string omitted engine facts: %s", got.String())
		}
	})

	t.Run("legacy document and request omit and default", func(t *testing.T) {
		legacy := modelEngineLegacySettingsJSON(t)
		if bytes.Contains(legacy, []byte(modelEngineField)) || bytes.Contains(legacy, []byte(modelEngineThreadsField)) {
			t.Fatal("legacy fixture unexpectedly contains an engine field")
		}
		got, err := DecodeSettings(legacy)
		if err != nil {
			t.Fatalf("legacy settings rejected: %v", err)
		}
		if got.ModelEngine != DefaultModelEngine || got.ModelEngineThreads != DefaultModelEngineThreads {
			t.Fatalf("legacy settings = %q/%d", got.ModelEngine, got.ModelEngineThreads)
		}
		var viaHook Settings
		if err := json.Unmarshal(legacy, &viaHook); err != nil {
			t.Fatalf("legacy UnmarshalJSON rejected: %v", err)
		}
		if viaHook.ModelEngine != DefaultModelEngine || viaHook.ModelEngineThreads != DefaultModelEngineThreads {
			t.Fatalf("legacy hook settings = %q/%d", viaHook.ModelEngine, viaHook.ModelEngineThreads)
		}
		req, err := DecodeUpdateRequest(mediaUpdateJSON(t, "revision", legacy))
		if err != nil {
			t.Fatalf("legacy update rejected: %v", err)
		}
		if req.Settings.ModelEngine != DefaultModelEngine || req.Settings.ModelEngineThreads != DefaultModelEngineThreads {
			t.Fatalf("legacy update settings = %q/%d", req.Settings.ModelEngine, req.Settings.ModelEngineThreads)
		}
	})

	t.Run("explicit values round-trip and zero means the default", func(t *testing.T) {
		cases := []struct {
			engine  string
			threads int
			want    int
		}{
			{ModelEngineGo, 0, DefaultModelEngineThreads},
			{ModelEngineGo, 1, 1},
			{ModelEngineGo, 4, 4},
			{ModelEngineORT, 0, DefaultModelEngineThreads},
			{ModelEngineORT, 2, 2},
			{ModelEngineORT, 4, 4},
		}
		for _, tc := range cases {
			got, err := DecodeSettings(modelEngineSettingsJSON(t, tc.engine, tc.threads))
			if err != nil {
				t.Fatalf("engine=%s threads=%d rejected: %v", tc.engine, tc.threads, err)
			}
			if got.ModelEngine != tc.engine || got.ModelEngineThreads != tc.want {
				t.Fatalf("engine=%s threads=%d decoded %q/%d", tc.engine, tc.threads, got.ModelEngine, got.ModelEngineThreads)
			}
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("engine=%s threads=%d marshal: %v", tc.engine, tc.threads, err)
			}
			if !bytes.Contains(raw, []byte(`"`+modelEngineField+`":"`+tc.engine+`"`)) ||
				!bytes.Contains(raw, []byte(`"`+modelEngineThreadsField+`":`+strconv.Itoa(tc.want))) {
				t.Fatalf("engine=%s threads=%d missing from re-encoded settings: %s", tc.engine, tc.threads, raw)
			}
		}
	})

	t.Run("malformed or out-of-contract values are rejected", func(t *testing.T) {
		valid := modelEngineSettingsJSON(t, ModelEngineGo, DefaultModelEngineThreads)
		cases := []struct {
			name string
			raw  []byte
		}{
			{"empty engine", bytes.Replace(valid, []byte(`"model_engine":"go"`), []byte(`"model_engine":""`), 1)},
			{"case variant", bytes.Replace(valid, []byte(`"model_engine":"go"`), []byte(`"model_engine":"GO"`), 1)},
			{"unknown engine", bytes.Replace(valid, []byte(`"model_engine":"go"`), []byte(`"model_engine":"other"`), 1)},
			{"null engine", bytes.Replace(valid, []byte(`"model_engine":"go"`), []byte(`"model_engine":null`), 1)},
			{"number engine", bytes.Replace(valid, []byte(`"model_engine":"go"`), []byte(`"model_engine":1`), 1)},
			{"null threads", bytes.Replace(valid, []byte(`"model_engine_threads":2`), []byte(`"model_engine_threads":null`), 1)},
			{"negative threads", bytes.Replace(valid, []byte(`"model_engine_threads":2`), []byte(`"model_engine_threads":-1`), 1)},
			{"too many threads", bytes.Replace(valid, []byte(`"model_engine_threads":2`), []byte(`"model_engine_threads":5`), 1)},
			{"fractional threads", bytes.Replace(valid, []byte(`"model_engine_threads":2`), []byte(`"model_engine_threads":1.5`), 1)},
			{"string threads", bytes.Replace(valid, []byte(`"model_engine_threads":2`), []byte(`"model_engine_threads":"2"`), 1)},
		}
		for _, tc := range cases {
			if _, err := DecodeSettings(tc.raw); err == nil {
				t.Fatalf("%s: accepted malformed model engine settings", tc.name)
			}
		}
	})

	t.Run("compile keeps the preference when the Go engine is selected", func(t *testing.T) {
		settings, data, err := compileSettings(Settings{})
		if err != nil {
			t.Fatalf("zero settings rejected: %v", err)
		}
		if settings.ModelEngine != DefaultModelEngine || settings.ModelEngineThreads != DefaultModelEngineThreads || data == nil {
			t.Fatalf("zero settings normalized to %q/%d", settings.ModelEngine, settings.ModelEngineThreads)
		}
		settings, _, err = compileSettings(Settings{ModelEngine: ModelEngineORT, ModelEngineThreads: 4})
		if err != nil || settings.ModelEngine != ModelEngineORT || settings.ModelEngineThreads != 4 {
			t.Fatalf("ORT preference = %q/%d err=%v", settings.ModelEngine, settings.ModelEngineThreads, err)
		}
		settings, _, err = compileSettings(Settings{ModelEngine: ModelEngineGo, ModelEngineThreads: 4})
		if err != nil || settings.ModelEngine != ModelEngineGo || settings.ModelEngineThreads != 4 {
			t.Fatalf("Go preference lost threads = %q/%d err=%v", settings.ModelEngine, settings.ModelEngineThreads, err)
		}
		for _, bad := range []Settings{
			{ModelEngine: "other"},
			{ModelEngine: ModelEngineORT, ModelEngineThreads: -1},
			{ModelEngine: ModelEngineORT, ModelEngineThreads: MaxModelEngineThreads + 1},
		} {
			if _, _, err := compileSettings(bad); err == nil {
				t.Fatalf("invalid engine settings accepted: %+v", bad)
			}
		}
	})
}

func TestModelEngineSettingsPersistence(t *testing.T) {
	t.Run("legacy file is read without rewrite and explicit values survive", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		revision := repo.Inspect().Revision
		if err := repo.Close(); err != nil {
			t.Fatalf("close initialized repository: %v", err)
		}

		legacy := mediaDocumentJSON(t, revision, modelEngineLegacySettingsJSON(t))
		path := filepath.Join(dir, privateSettingsName)
		if err := os.WriteFile(path, legacy, 0o600); err != nil {
			t.Fatalf("write legacy settings document: %v", err)
		}

		repo = mustOpenPrivacy(t, dir)
		snap := repo.Inspect()
		if !snap.Available || snap.Revision != revision {
			t.Fatalf("legacy document not loaded: %+v", snap)
		}
		if snap.Settings.ModelEngine != DefaultModelEngine || snap.Settings.ModelEngineThreads != DefaultModelEngineThreads {
			t.Fatalf("legacy document defaults = %q/%d", snap.Settings.ModelEngine, snap.Settings.ModelEngineThreads)
		}
		unchanged, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read legacy document: %v", err)
		}
		if !bytes.Equal(unchanged, legacy) {
			t.Fatal("loading a legacy document rewrote it")
		}

		saved := updateWithSettings(t, repo, revision, func(s *Settings) {
			s.ModelEngine = ModelEngineORT
			s.ModelEngineThreads = 4
		})
		written, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read saved document: %v", err)
		}
		if !bytes.Contains(written, []byte(`"model_engine":"ort"`)) ||
			!bytes.Contains(written, []byte(`"model_engine_threads":4`)) {
			t.Fatalf("saved document omitted the engine preference: %s", written)
		}
		if err := repo.Close(); err != nil {
			t.Fatalf("close saved repository: %v", err)
		}
		repo = mustOpenPrivacy(t, dir)
		reloaded := repo.Inspect()
		if !reloaded.Available || reloaded.Revision != saved.Revision ||
			reloaded.Settings.ModelEngine != ModelEngineORT || reloaded.Settings.ModelEngineThreads != 4 {
			t.Fatalf("engine preference did not survive reload: %+v", reloaded)
		}
	})

	t.Run("omitted legacy input preserves the persisted engine preference", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		before := repo.Inspect()
		updated := updateWithSettings(t, repo, before.Revision, func(s *Settings) {
			s.Enabled = true
			s.Personal = true
			s.ModelEngine = ModelEngineORT
			s.ModelEngineThreads = 4
		})
		if updated.Settings.ModelEngine != ModelEngineORT || updated.Settings.ModelEngineThreads != 4 {
			t.Fatalf("explicit engine was not published: %+v", updated.Settings)
		}
		req, err := DecodeUpdateRequest(mediaUpdateJSON(t, updated.Revision, modelEngineLegacySettingsJSON(t)))
		if err != nil {
			t.Fatalf("legacy update rejected: %v", err)
		}
		if !req.Settings.modelEngineOmitted || !req.Settings.modelEngineThreadsOmitted {
			t.Fatal("legacy wire omission was not recorded")
		}
		req.Settings.Enabled = true
		req.Settings.Personal = true
		req.Settings.Words = []string{"synthetic-word"}
		after, err := repo.Update(context.Background(), req)
		if err != nil {
			t.Fatalf("legacy update: %v", err)
		}
		if after.Settings.ModelEngine != ModelEngineORT || after.Settings.ModelEngineThreads != 4 {
			t.Fatalf("omitted engine did not preserve the preference: %+v", after.Settings)
		}
		if !after.Settings.Enabled || !after.Settings.Personal || len(after.Settings.Words) != 1 {
			t.Fatalf("legacy update changed unrelated settings: %+v", after.Settings)
		}
		frozen := repo.Freeze()
		if frozen.data == nil || frozen.data.settings.ModelEngine != ModelEngineORT ||
			frozen.data.settings.ModelEngineThreads != 4 {
			t.Fatal("frozen policy did not keep the preserved engine")
		}
		// A stale legacy write must still conflict without rewriting anything.
		stale, err := DecodeUpdateRequest(mediaUpdateJSON(t, updated.Revision, modelEngineLegacySettingsJSON(t)))
		if err != nil {
			t.Fatalf("stale legacy update decode: %v", err)
		}
		if _, err := repo.Update(context.Background(), stale); err == nil {
			t.Fatal("stale legacy update accepted")
		}
		if got := repo.Inspect(); got.Revision != after.Revision || got.Settings.ModelEngineThreads != 4 {
			t.Fatalf("stale legacy update changed state: %+v", got.Settings)
		}
	})

	t.Run("default pair stays implicit on disk and reopens", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		path := filepath.Join(dir, privateSettingsName)
		if got := repo.Inspect(); got.Settings.ModelEngine != DefaultModelEngine || got.Settings.ModelEngineThreads != DefaultModelEngineThreads {
			t.Fatalf("default settings loaded as %q/%d", got.Settings.ModelEngine, got.Settings.ModelEngineThreads)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read default settings document: %v", err)
		}
		if bytes.Contains(raw, []byte(`"model_engine"`)) || bytes.Contains(raw, []byte(`"model_engine_threads"`)) {
			t.Fatalf("default engine pair was persisted explicitly: %s", raw)
		}
		// Explicit Go with the default thread count is an opt-out of the
		// default engine: it must be written so a reopen does not read it as ORT.
		optOut := updateWithSettings(t, repo, repo.Inspect().Revision, func(s *Settings) {
			s.ModelEngine = ModelEngineGo
			s.ModelEngineThreads = DefaultModelEngineThreads
		})
		raw, err = os.ReadFile(path)
		if err != nil {
			t.Fatalf("read go settings document: %v", err)
		}
		if !bytes.Contains(raw, []byte(`"model_engine":"go"`)) {
			t.Fatalf("explicit go was not persisted: %s", raw)
		}
		if err := repo.Close(); err != nil {
			t.Fatalf("close go repository: %v", err)
		}
		repo = mustOpenPrivacy(t, dir)
		if got := repo.Inspect(); got.Revision != optOut.Revision || got.Settings.EffectiveModelEngine() != ModelEngineGo {
			t.Fatalf("explicit go reopened as %q", got.Settings.EffectiveModelEngine())
		}
		// Explicit Go with custom threads retains both preferences.
		updated := updateWithSettings(t, repo, repo.Inspect().Revision, func(s *Settings) {
			s.ModelEngine = ModelEngineGo
			s.ModelEngineThreads = 4
		})
		raw, err = os.ReadFile(path)
		if err != nil {
			t.Fatalf("read custom settings document: %v", err)
		}
		if !bytes.Contains(raw, []byte(`"model_engine":"go"`)) || !bytes.Contains(raw, []byte(`"model_engine_threads":4`)) {
			t.Fatalf("custom preference was not persisted explicitly: %s", raw)
		}
		if got := updated.Settings; got.ModelEngineThreads != 4 {
			t.Fatalf("custom preference response = %+v", got)
		}
	})
}

func TestPrivacyDocumentWithoutWireDropsEngineShape(t *testing.T) {
	doc := PrivacyDocument{
		PrivacyVersion:          PrivacyVersion,
		Revision:                "revision",
		Available:               true,
		Settings:                Settings{ModelEngine: ModelEngineORT, ModelEngineThreads: 4},
		ModelEngineORTSupported: true,
		PrivacyWireVersion:      PrivacyWireVersion,
	}
	legacy := doc.WithoutModelEngineDetails()
	if legacy.ModelEngineORTSupported || legacy.PrivacyWireVersion != 0 ||
		legacy.Settings.ModelEngine != "" || legacy.Settings.ModelEngineThreads != 0 {
		t.Fatalf("baseline document shape kept engine facts: %+v", legacy)
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy document: %v", err)
	}
	for _, name := range []string{"model_engine_ort_supported", "privacy_wire_version", "model_engine", "model_engine_threads"} {
		if bytes.Contains(raw, []byte(`"`+name+`"`)) {
			t.Fatalf("legacy document leaked %s: %s", name, raw)
		}
	}
	// The baseline details projection is independent and keeps the persisted
	// engine only when the wire projection did not run.
	detailed := doc.WithoutDetectorDetails()
	if detailed.Settings.ModelEngine != ModelEngineORT || detailed.Settings.ModelEngineThreads != 4 {
		t.Fatalf("details projection mixed in wire shape: %+v", detailed.Settings)
	}
}

func TestPrivacyDocumentAlwaysReportsEngineDefaults(t *testing.T) {
	doc := (&Service{}).document(Snapshot{Revision: "unavailable", ErrorCode: CodeConfigurationUnavailable})
	if doc.Settings.ModelEngine != DefaultModelEngine || doc.Settings.ModelEngineThreads != DefaultModelEngineThreads {
		t.Fatalf("unavailable document engine = %q/%d", doc.Settings.ModelEngine, doc.Settings.ModelEngineThreads)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal unavailable document: %v", err)
	}
	if !bytes.Contains(raw, []byte(`"model_engine":"ort"`)) ||
		!bytes.Contains(raw, []byte(`"model_engine_threads":2`)) {
		t.Fatalf("unavailable document omitted engine defaults: %s", raw)
	}
}
