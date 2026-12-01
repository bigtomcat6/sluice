package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"sluice/internal/control"
	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guard"
)

func TestPrivacyCoreRuntimeActivation(t *testing.T) {
	containerPath := t.TempDir()
	if err := os.Chmod(containerPath, 0o700); err != nil {
		t.Fatal("private fixture")
	}
	container, err := os.OpenRoot(containerPath)
	if err != nil {
		t.Fatal("container fixture")
	}
	t.Cleanup(func() { _ = container.Close() })
	state := filepath.Join(containerPath, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal("state fixture")
	}
	var calls []string
	runtime, err := assemblePrivacyRuntimeWithDeps(context.Background(), state, container, privacyAssemblyDeps{
		setCoreMode: func(mode string) { calls = append(calls, mode) },
	})
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	if len(calls) != 1 || calls[0] != privacy.ModelCoresAll {
		t.Fatalf("startup core mode calls = %v", calls)
	}
	epoch := runtime.repo.DetectorEpoch()
	document := runtime.service.Inspect()
	if document.Settings.ModelCores != "" {
		t.Fatalf("default document persisted mode %q", document.Settings.ModelCores)
	}

	// A preview draft, even one that selects efficiency, is not a persisted
	// publication and must not touch the process-wide mode.
	draft := document.Settings
	draft.ModelCores = privacy.ModelCoresEfficiency
	if _, err := runtime.service.Preview(context.Background(), privacy.PreviewRequest{
		BaseRevision: document.Revision,
		Text:         "synthetic preview",
		Settings:     &draft,
	}); err != nil {
		t.Fatalf("preview: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("preview applied core mode: %v", calls)
	}

	efficiency := document.Settings
	efficiency.ModelCores = privacy.ModelCoresEfficiency
	saved, err := runtime.service.Update(context.Background(), privacy.UpdateRequest{
		BaseRevision: document.Revision,
		Settings:     efficiency,
	})
	if err != nil {
		t.Fatalf("save efficiency: %v", err)
	}
	if len(calls) != 2 || calls[1] != privacy.ModelCoresEfficiency {
		t.Fatalf("persisted efficiency calls = %v", calls)
	}
	if saved.Settings.ModelCores != privacy.ModelCoresEfficiency {
		t.Fatalf("saved mode = %q", saved.Settings.ModelCores)
	}
	if got := runtime.repo.DetectorEpoch(); got != epoch {
		t.Fatalf("mode-only save changed detector epoch %d -> %d", epoch, got)
	}

	// A stale draft is refused before the callback, so the mode call count is
	// unchanged.
	stale := saved.Settings
	stale.ModelCores = privacy.ModelCoresAll
	if _, err := runtime.service.Update(context.Background(), privacy.UpdateRequest{
		BaseRevision: document.Revision,
		Settings:     stale,
	}); err == nil {
		t.Fatal("stale mode save accepted")
	}
	if len(calls) != 2 {
		t.Fatalf("stale save applied core mode: %v", calls)
	}

	// Explicit all is a real publication and clears the persisted mode.
	if _, err := runtime.service.Update(context.Background(), privacy.UpdateRequest{
		BaseRevision: saved.Revision,
		Settings:     stale,
	}); err != nil {
		t.Fatalf("save all: %v", err)
	}
	if len(calls) != 3 || calls[2] != privacy.ModelCoresAll {
		t.Fatalf("persisted all calls = %v", calls)
	}
	if got := runtime.repo.DetectorEpoch(); got != epoch {
		t.Fatalf("clearing mode changed detector epoch %d -> %d", epoch, got)
	}
}

func privacyCoreStatuses(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("decode privacy document: %v", err)
	}
	models := document["models"].(map[string]any)
	guardStatus := models[privacy.ModelAstrLinkGuard].(map[string]any)
	filterStatus := models[privacy.ModelPrivacyFilter].(map[string]any)
	selected := document["model"].(map[string]any)
	selectedID := selected["model_id"].(string)
	if !jsonEqual(selected, models[selectedID]) {
		t.Fatalf("selected model is not its nested entry: %v", selected)
	}
	return []map[string]any{guardStatus, filterStatus}
}

func jsonEqual(a, b any) bool {
	rawA, errA := json.Marshal(a)
	rawB, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(rawA, rawB)
}

func TestPrivacyCoresControlNegotiation(t *testing.T) {
	model := &privacyHTTPModel{installed: true}
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{}, model)
	request := func(method, path string, body []byte, cores []string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		r.Host = "127.0.0.1:8788"
		r.Header.Set("Authorization", "Bearer control")
		for _, value := range cores {
			r.Header.Add(control.PrivacyCoresHeader, value)
		}
		w := httptest.NewRecorder()
		privacyWrapped(p).ServeHTTP(w, r)
		return w
	}
	get := func(cores []string) *httptest.ResponseRecorder {
		t.Helper()
		return request(http.MethodGet, "/api/v3/privacy", nil, cores)
	}
	assertLegacyShape := func(t *testing.T, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("legacy status=%d", w.Code)
		}
		var document map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &document); err != nil {
			t.Fatalf("decode document: %v", err)
		}
		if _, present := document["model_cores"]; present {
			t.Fatal("legacy document leaked top-level model_cores")
		}
		if _, present := document["settings"].(map[string]any)["model_cores"]; present {
			t.Fatal("legacy settings leaked model_cores")
		}
		statuses := []any{document["model"]}
		for _, status := range document["models"].(map[string]any) {
			statuses = append(statuses, status)
		}
		for _, rawStatus := range statuses {
			status := rawStatus.(map[string]any)
			for _, name := range []string{"cores", "efficiency_cores"} {
				if _, present := status[name]; present {
					t.Fatalf("legacy status %v leaked %s", status["model_id"], name)
				}
			}
		}
	}

	// Save efficiency without opting in; the mode is persisted but the legacy
	// response shape never shows it.
	observed := privacyDocument(t, get(nil))
	settings := observed.Settings
	settings.ModelCores = privacy.ModelCoresEfficiency
	if saved := privacyPut(t, p, privacy.UpdateRequest{BaseRevision: observed.Revision, Settings: settings}); saved.Code != http.StatusOK {
		t.Fatalf("save efficiency status=%d", saved.Code)
	}
	assertLegacyShape(t, get(nil))
	// The engine-wire opt-in is independent and must not reveal core facts.
	wireOnly := httptest.NewRequest(http.MethodGet, "/api/v3/privacy", nil)
	wireOnly.Host = "127.0.0.1:8788"
	wireOnly.Header.Set("Authorization", "Bearer control")
	wireOnly.Header.Set(control.PrivacyWireHeader, control.PrivacyWireValue)
	wireRecorder := httptest.NewRecorder()
	privacyWrapped(p).ServeHTTP(wireRecorder, wireOnly)
	assertLegacyShape(t, wireRecorder)

	negotiated := get([]string{control.PrivacyCoresValue})
	if negotiated.Code != http.StatusOK {
		t.Fatalf("negotiated GET status=%d", negotiated.Code)
	}
	var negotiatedDocument map[string]any
	if err := json.Unmarshal(negotiated.Body.Bytes(), &negotiatedDocument); err != nil {
		t.Fatalf("decode negotiated document: %v", err)
	}
	negotiatedSettings := negotiatedDocument["settings"].(map[string]any)
	if negotiatedSettings["model_cores"] != privacy.ModelCoresEfficiency {
		t.Fatalf("negotiated settings mode = %v", negotiatedSettings["model_cores"])
	}
	statuses := privacyCoreStatuses(t, negotiated.Body.Bytes())
	if got, want := int(statuses[0]["cores"].(float64)), guard.Cores(); got != want {
		t.Fatalf("guard cores = %d, want %d", got, want)
	}
	if got, want := int(statuses[0]["efficiency_cores"].(float64)), guard.EfficiencyCores(); got != want {
		t.Fatalf("guard efficiency_cores = %d, want %d", got, want)
	}
	if statuses[1]["cores"] != float64(0) || statuses[1]["efficiency_cores"] != float64(0) {
		t.Fatalf("privacy filter cores = %v/%v", statuses[1]["cores"], statuses[1]["efficiency_cores"])
	}
	if _, present := negotiatedDocument["privacy_wire_version"]; present {
		t.Fatal("cores opt-in also enabled the independent engine wire")
	}

	// Only exact single header values negotiate; all other spellings stay strict.
	for _, values := range [][]string{{"0"}, {"1", "1"}, {""}} {
		assertLegacyShape(t, get(values))
	}

	// A bare model-operation status follows the same opt-in, with the selected
	// target's roles: Guard gets hardware/shared-limit facts, Q8 gets 0/0.
	guardBody, _ := json.Marshal(privacy.ModelCommand{ModelID: privacy.ModelAstrLinkGuard})
	legacyCancel := request(http.MethodPost, "/api/v3/privacy/model/cancel", guardBody, nil)
	var cancelStatus map[string]any
	if err := json.Unmarshal(legacyCancel.Body.Bytes(), &cancelStatus); err != nil {
		t.Fatalf("decode legacy cancel: %v", err)
	}
	for _, name := range []string{"cores", "efficiency_cores"} {
		if _, present := cancelStatus[name]; present {
			t.Fatalf("legacy cancel leaked %s", name)
		}
	}
	wiredCancel := request(http.MethodPost, "/api/v3/privacy/model/cancel", guardBody, []string{control.PrivacyCoresValue})
	if err := json.Unmarshal(wiredCancel.Body.Bytes(), &cancelStatus); err != nil {
		t.Fatalf("decode wired cancel: %v", err)
	}
	if int(cancelStatus["cores"].(float64)) != guard.Cores() ||
		int(cancelStatus["efficiency_cores"].(float64)) != guard.EfficiencyCores() {
		t.Fatalf("wired guard cancel = %v/%v", cancelStatus["cores"], cancelStatus["efficiency_cores"])
	}
	q8Cancel := request(http.MethodPost, "/api/v3/privacy/model/cancel", nil, []string{control.PrivacyCoresValue})
	if err := json.Unmarshal(q8Cancel.Body.Bytes(), &cancelStatus); err != nil {
		t.Fatalf("decode q8 cancel: %v", err)
	}
	if cancelStatus["model_id"] != privacy.ModelPrivacyFilter ||
		cancelStatus["cores"] != float64(0) || cancelStatus["efficiency_cores"] != float64(0) {
		t.Fatalf("wired q8 cancel = %v", cancelStatus)
	}

	// An older client omits model_cores. That keeps the stored efficiency mode
	// under the same-revision CAS; a current client can still clear it with an
	// explicit all.
	preserved := privacyDocument(t, get([]string{control.PrivacyCoresValue}))
	legacySettings := preserved.Settings
	legacySettings.ModelCores = ""
	legacyRaw, err := json.Marshal(legacySettings)
	if err != nil {
		t.Fatal("marshal legacy settings")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(legacyRaw, &fields); err != nil {
		t.Fatal("decode legacy settings")
	}
	delete(fields, "model_cores")
	legacyRaw, err = json.Marshal(fields)
	if err != nil {
		t.Fatal("marshal omitted settings")
	}
	legacyBody, err := json.Marshal(struct {
		BaseRevision string          `json:"base_revision"`
		Settings     json.RawMessage `json:"settings"`
	}{BaseRevision: preserved.Revision, Settings: legacyRaw})
	if err != nil {
		t.Fatal("marshal legacy update")
	}
	if w := request(http.MethodPut, "/api/v3/privacy", legacyBody, nil); w.Code != http.StatusOK {
		t.Fatalf("legacy save status=%d", w.Code)
	}
	afterLegacy := privacyDocument(t, get([]string{control.PrivacyCoresValue}))
	if afterLegacy.Settings.ModelCores != privacy.ModelCoresEfficiency {
		t.Fatalf("legacy omission reset mode to %q", afterLegacy.Settings.ModelCores)
	}

	all := afterLegacy.Settings
	all.ModelCores = privacy.ModelCoresAll
	allRaw, err := json.Marshal(privacy.UpdateRequest{BaseRevision: afterLegacy.Revision, Settings: all})
	if err != nil {
		t.Fatal("marshal all update")
	}
	cleared := request(http.MethodPut, "/api/v3/privacy", allRaw, []string{control.PrivacyCoresValue})
	if cleared.Code != http.StatusOK {
		t.Fatalf("save all status=%d", cleared.Code)
	}
	var clearedDocument map[string]any
	if err := json.Unmarshal(cleared.Body.Bytes(), &clearedDocument); err != nil {
		t.Fatalf("decode cleared document: %v", err)
	}
	if _, present := clearedDocument["settings"].(map[string]any)["model_cores"]; present {
		t.Fatal("all was persisted on the wire")
	}
	// Negotiated statuses remain paired even after the setting is cleared.
	privacyCoreStatuses(t, cleared.Body.Bytes())
}
