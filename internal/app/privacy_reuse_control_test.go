package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/privacy"
	"sluice/internal/privacy/journal"
)

// reuseControlModel is one local detector double for the record opt-in test. It
// implements the cache-only surface so the service can hand off one text, and it
// never claims a real helper or artifact file.
type reuseControlModel struct {
	identity  privacy.ModelIdentity
	installed bool
	cached    map[string][]privacy.Found
	value     string
	label     string
}

func (m *reuseControlModel) Find(_ context.Context, texts []string, _ privacy.Priority, expected privacy.ModelIdentity) (privacy.FindResult, error) {
	result := privacy.FindResult{Matches: make([][]privacy.Found, len(texts)), ModelArtifact: expected}
	if expected != m.identity {
		return result, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	for index, text := range texts {
		if at := strings.Index(text, m.value); m.value != "" && at >= 0 {
			result.Matches[index] = []privacy.Found{{Start: at, End: at + len(m.value), Label: m.label}}
		}
	}
	return result, nil
}

func (m *reuseControlModel) FindCached(ctx context.Context, texts []string, expected privacy.ModelIdentity) (privacy.CachedFindResult, error) {
	result := privacy.CachedFindResult{Matches: make([][]privacy.Found, len(texts)), Hits: make([]bool, len(texts)), ModelArtifact: expected}
	if expected != m.identity {
		return privacy.CachedFindResult{ModelArtifact: m.identity}, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	if engine, _, _ := privacy.ModelEngineFromContext(ctx); engine == privacy.ModelEngineORT {
		actual := m.identity
		actual.Engine = privacy.ModelEngineORT
		result.ActualModelArtifact = actual
	}
	for index, text := range texts {
		if spans, ok := m.cached[text]; ok {
			result.Matches[index], result.Hits[index] = spans, true
		}
	}
	return result, nil
}

func (m *reuseControlModel) ArtifactIdentity() privacy.ModelIdentity { return m.identity }
func (m *reuseControlModel) Status() privacy.ModelStatus {
	return privacy.ModelStatus{Supported: true, Installed: m.installed, Device: privacy.ModelDeviceUnknown}
}
func (m *reuseControlModel) Verify(context.Context) error { return nil }
func (m *reuseControlModel) StartDownload() (privacy.DownloadReceipt, error) {
	return privacy.DownloadReceipt{OperationID: "synthetic", State: "downloading"}, nil
}
func (m *reuseControlModel) CancelDownload()                  {}
func (m *reuseControlModel) Remove(context.Context) error     { m.installed = false; return nil }
func (m *reuseControlModel) ResetCache(context.Context) error { return nil }
func (m *reuseControlModel) Close(context.Context) error      { return nil }

func reuseControlIdentity(id string) privacy.ModelIdentity {
	return privacy.ModelIdentity{
		ModelSHA256:         "synthetic-model-sha-" + id,
		HelperArchiveSHA256: "synthetic-helper-sha-" + id,
		Target:              "darwin-arm64",
		DetectorVersion:     "synthetic-detector-" + id,
	}
}

// TestPrivacyRecordReuseFieldsAreOptIn proves the additive reuse facts follow the
// same fixed native header as the detector details: an older strict GUI gets
// exactly the legacy record and page shape, while the new GUI/CLI can read both
// fields from the detail and list responses.
func TestPrivacyRecordReuseFieldsAreOptIn(t *testing.T) {
	containerPath := t.TempDir()
	if os.Chmod(containerPath, 0700) != nil {
		t.Fatal("reuse fixture")
	}
	container, err := os.OpenRoot(containerPath)
	if err != nil {
		t.Fatal("reuse container")
	}
	t.Cleanup(func() { _ = container.Close() })
	state := filepath.Join(containerPath, "state")
	if os.Mkdir(state, 0700) != nil {
		t.Fatal("reuse state")
	}
	repo, err := privacy.OpenRepository(state, privacy.RepositoryOptions{DurableAncestor: container})
	if err != nil {
		t.Fatal("reuse repository")
	}
	t.Cleanup(func() { _ = repo.Close() })
	oldText := "employee Alice Example"
	newText := "employee Bob Example"
	other := &reuseControlModel{
		identity:  reuseControlIdentity("privacy-filter"),
		installed: true,
		cached:    map[string][]privacy.Found{oldText: {{Start: 9, End: 22, Label: "private_person"}}},
	}
	current := &reuseControlModel{
		identity:  reuseControlIdentity("guard"),
		installed: true,
		value:     "Bob Example",
		label:     "private_person",
	}
	svc, err := privacy.NewService(context.Background(), repo, privacy.ServiceDeps{Model: other, Guard: current})
	if err != nil {
		t.Fatal("reuse service")
	}
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	doc := svc.Inspect()
	settings := doc.Settings
	settings.Enabled, settings.ModelEnabled, settings.Personal = true, true, true
	if _, err := svc.Update(context.Background(), privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings}); err != nil {
		t.Fatal("reuse settings")
	}
	j, err := journal.Open(context.Background(), filepath.Join(state, "privacy", "masking"), journal.Options{})
	if err != nil {
		t.Fatal("reuse journal")
	}
	t.Cleanup(func() { _ = j.Close(context.Background()) })
	p := newPrivacyControl(svc, j).(*privacyControl)

	policy := svc.Freeze()
	meta := privacy.RequestMeta{RequestID: "reuse-record", LinkID: "link", ProviderID: "provider", PublicModel: "model", StartedAt: time.Now()}
	ticket := j.Begin(meta, policy)
	body := []byte(`{"messages":[{"role":"user","content":"` + oldText + `"},{"role":"user","content":"` + newText + `"}]}`)
	prep, err := svc.Prepare(context.Background(), policy, meta, body)
	if err != nil {
		t.Fatalf("reuse prepare: %v", err)
	}
	if stats := prep.Stats(); stats.ReusedTexts != 1 {
		t.Fatalf("reuse fixture count=%d", stats.ReusedTexts)
	}
	ticket.Prepared(prep)
	ticket.Dispatched()
	ticket.Finish(journal.Outcome{DispatchAttempted: true})
	prep.Close()

	get := func(path string, details bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Host = "127.0.0.1:8788"
		r.Header.Set("Authorization", "Bearer control")
		if details {
			r.Header.Set(control.PrivacyDetailsHeader, control.PrivacyDetailsValue)
		}
		w := httptest.NewRecorder()
		privacyWrapped(p).ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("reuse route status=%d", w.Code)
		}
		return w
	}
	fields := func(raw []byte) map[string]json.RawMessage {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			t.Fatal("reuse record decode")
		}
		return obj
	}
	for _, details := range []bool{false, true} {
		detail := fields(get("/api/v3/privacy/masking/records/reuse-record", details).Body.Bytes())
		_, hasCount := detail["reused_texts"]
		_, hasIdentity := detail["reused_model_artifact"]
		if hasCount != details || hasIdentity != details {
			t.Fatalf("case=reuse-detail-opt-in details=%t count=%t identity=%t", details, hasCount, hasIdentity)
		}
	}
	var page struct {
		Records []map[string]json.RawMessage `json:"records"`
	}
	if err := json.Unmarshal(get("/api/v3/privacy/masking/records", false).Body.Bytes(), &page); err != nil || len(page.Records) == 0 {
		t.Fatal("reuse legacy page decode")
	}
	if _, present := page.Records[0]["reused_texts"]; present {
		t.Fatal("case=reuse-page-legacy-leaked-count")
	}
	if _, present := page.Records[0]["reused_model_artifact"]; present {
		t.Fatal("case=reuse-page-legacy-leaked-identity")
	}
	var detailedPage struct {
		Records []struct {
			ReusedTexts         int                    `json:"reused_texts"`
			ReusedModelArtifact *privacy.ModelIdentity `json:"reused_model_artifact"`
		} `json:"records"`
	}
	if err := json.Unmarshal(get("/api/v3/privacy/masking/records", true).Body.Bytes(), &detailedPage); err != nil || len(detailedPage.Records) == 0 {
		t.Fatal("reuse detailed page decode")
	}
	if detailedPage.Records[0].ReusedTexts != 1 || detailedPage.Records[0].ReusedModelArtifact == nil ||
		*detailedPage.Records[0].ReusedModelArtifact != other.identity {
		t.Fatalf("case=reuse-page-detailed count=%d", detailedPage.Records[0].ReusedTexts)
	}
}

// TestPrivacyActualModelArtifactIsOptIn proves the versioned wire header alone
// reveals the actual engine identity; the baseline details header keeps the
// strict record shape that does not know the field or its engine marker.
func TestPrivacyActualModelArtifactIsOptIn(t *testing.T) {
	containerPath := t.TempDir()
	if os.Chmod(containerPath, 0700) != nil {
		t.Fatal("actual fixture")
	}
	container, err := os.OpenRoot(containerPath)
	if err != nil {
		t.Fatal("actual container")
	}
	t.Cleanup(func() { _ = container.Close() })
	state := filepath.Join(containerPath, "state")
	if os.Mkdir(state, 0700) != nil {
		t.Fatal("actual state")
	}
	repo, err := privacy.OpenRepository(state, privacy.RepositoryOptions{DurableAncestor: container})
	if err != nil {
		t.Fatalf("actual repository: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	model := &reuseControlModel{
		identity:  reuseControlIdentity("guard"),
		installed: true,
		cached:    map[string][]privacy.Found{"Alice Example": {{Start: 0, End: 13, Label: "private_person"}}},
	}
	svc, err := privacy.NewService(context.Background(), repo, privacy.ServiceDeps{Guard: model})
	if err != nil {
		t.Fatalf("actual service: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	doc := svc.Inspect()
	settings := doc.Settings
	settings.Enabled, settings.ModelEnabled = true, true
	settings.ModelEngine, settings.ModelEngineThreads = privacy.ModelEngineORT, 2
	if _, err := svc.Update(context.Background(), privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings}); err != nil {
		t.Fatalf("actual settings: %v", err)
	}
	j, err := journal.Open(context.Background(), filepath.Join(state, "privacy", "masking"), journal.Options{})
	if err != nil {
		t.Fatalf("actual journal: %v", err)
	}
	t.Cleanup(func() { _ = j.Close(context.Background()) })
	p := newPrivacyControl(svc, j).(*privacyControl)
	policy := svc.Freeze()
	meta := privacy.RequestMeta{RequestID: "actual-record", LinkID: "link", ProviderID: "provider", PublicModel: "model", StartedAt: time.Now()}
	ticket := j.Begin(meta, policy)
	prep, err := svc.Prepare(context.Background(), policy, meta, []byte(`{"messages":[{"role":"user","content":"Alice Example"}]}`))
	if err != nil {
		t.Fatalf("actual prepare: %v", err)
	}
	if got := prep.Stats().ActualModelArtifact.Engine; got != privacy.ModelEngineORT {
		t.Fatalf("actual fixture engine=%q", got)
	}
	ticket.Prepared(prep)
	ticket.Dispatched()
	ticket.Finish(journal.Outcome{DispatchAttempted: true})
	prep.Close()

	get := func(details, wire bool) map[string]json.RawMessage {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/v3/privacy/masking/records/actual-record", nil)
		r.Host = "127.0.0.1:8788"
		r.Header.Set("Authorization", "Bearer control")
		if details {
			r.Header.Set(control.PrivacyDetailsHeader, control.PrivacyDetailsValue)
		}
		if wire {
			r.Header.Set(control.PrivacyWireHeader, control.PrivacyWireValue)
		}
		w := httptest.NewRecorder()
		privacyWrapped(p).ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("actual route status=%d", w.Code)
		}
		var record map[string]json.RawMessage
		if json.Unmarshal(w.Body.Bytes(), &record) != nil {
			t.Fatal("actual record decode")
		}
		return record
	}
	for _, tc := range []struct{ details, wire bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		record := get(tc.details, tc.wire)
		_, hasActual := record["actual_model_artifact"]
		if hasActual != tc.wire {
			t.Fatalf("case=actual-opt-in details=%t wire=%t present=%t", tc.details, tc.wire, hasActual)
		}
		if tc.wire {
			var actual privacy.ModelIdentity
			if json.Unmarshal(record["actual_model_artifact"], &actual) != nil || actual.Engine != privacy.ModelEngineORT {
				t.Fatalf("case=actual-identity engine=%q", actual.Engine)
			}
		}
		var frozen *privacy.ModelIdentity
		if raw, ok := record["model_artifact"]; ok && string(raw) != "null" {
			var identity privacy.ModelIdentity
			if json.Unmarshal(raw, &identity) != nil {
				t.Fatal("case=actual-model-artifact decode")
			}
			frozen = &identity
		}
		if frozen != nil && frozen.Engine != "" {
			t.Fatalf("case=actual-baseline-engine leaked=%q", frozen.Engine)
		}
	}
}
