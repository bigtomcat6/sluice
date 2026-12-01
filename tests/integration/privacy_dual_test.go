package integration

// Every local privacy detector is optional, and selecting one never installs
// it. These user-facing boundaries run over the real control and data listeners:
// the first-run document selects AstrLink Guard, publishes both fixed detector
// identities and leaves every detector uninstalled; a settings save that enables
// the selected detector without its private artifacts is refused without
// publishing a revision or starting a download; and a policy already naming such
// a detector still starts Core but fails closed on the first real request before
// any upstream send. The durable document is seeded while Core is stopped because
// startup deliberately does not verify model artifacts; the request proves that
// verification happens before dispatch. Enabling and the request-time failure are
// detector-agnostic; the selection exercised here is the AstrLink Guard default.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/platform"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
)

func TestProtocolCorePrivacyMissingEnabledDetector(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)

	// The untouched first-run document already selects AstrLink Guard, publishes
	// both fixed detector identities, and leaves every detector uninstalled. No
	// detector is enabled or downloaded on its own.
	doc := protocolReadPrivacyDocument(t, f)
	if doc.Settings.Enabled || doc.Settings.ModelEnabled || doc.Settings.ModelID != privacy.ModelAstrLinkGuard {
		t.Fatalf("first-run privacy selection=%+v", doc.Settings)
	}
	requirePrivacyModelStatuses(t, doc, privacy.ModelAstrLinkGuard, privacy.ModelPrivacyFilter)
	requireNoPrivacyDownload(t, doc)

	// Phase 1: enabling a detector through the control API requires verified
	// artifacts. A missing detector is a zero-side-effect refusal.
	firstRevision := strings.Repeat("1", 32)
	protocolSeedPrivacyDocument(t, f, firstRevision, func(settings *privacy.Settings) {
		settings.Enabled = true
		settings.Secrets = true
		settings.ModelEnabled = false
	})
	doc = protocolReadPrivacyDocument(t, f)
	if doc.Revision != firstRevision || !doc.Settings.Enabled || doc.Settings.ModelEnabled {
		t.Fatalf("seeded privacy document=%+v", doc)
	}
	if doc.Settings.ModelID != privacy.ModelAstrLinkGuard {
		t.Fatalf("privacy default model=%q want=%q", doc.Settings.ModelID, privacy.ModelAstrLinkGuard)
	}
	requirePrivacyModelStatuses(t, doc, privacy.ModelAstrLinkGuard, privacy.ModelPrivacyFilter)
	requireNoPrivacyDownload(t, doc)

	enable := doc.Settings
	enable.ModelEnabled = true
	update, err := json.Marshal(privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: enable})
	if err != nil {
		t.Fatal(err)
	}
	status, raw := f.Control(t, "PUT", "/api/v3/privacy", update)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("missing detector enable status=%d body=%s", status, raw)
	}
	requirePrivacyErrorCode(t, raw, privacy.CodeConfigurationUnavailable)

	doc = protocolReadPrivacyDocument(t, f)
	if doc.Revision != firstRevision || doc.Settings.ModelEnabled {
		t.Fatalf("refused enable changed the document=%+v", doc)
	}
	requireNoPrivacyDownload(t, doc)
	if sends := f.Upstream.Sends(); len(sends) != 0 {
		t.Fatalf("privacy enable performed %d upstream sends", len(sends))
	}

	// Phase 2: a document that already names the missing detector is admitted
	// at startup, but the first real request must verify the artifacts and fail
	// before dispatch, without downloading them or leaking the private value.
	secondRevision := strings.Repeat("2", 32)
	protocolSeedPrivacyDocument(t, f, secondRevision, func(settings *privacy.Settings) {
		settings.Enabled = true
		settings.Secrets = true
		settings.ModelEnabled = true
	})
	doc = protocolReadPrivacyDocument(t, f)
	if doc.Revision != secondRevision || !doc.Settings.ModelEnabled {
		t.Fatalf("seeded enabled document=%+v", doc)
	}
	if doc.Settings.ModelID != privacy.ModelAstrLinkGuard || doc.Model.ModelID != privacy.ModelAstrLinkGuard {
		t.Fatalf("enabled privacy model=%q status=%q want=%q", doc.Settings.ModelID, doc.Model.ModelID, privacy.ModelAstrLinkGuard)
	}
	requirePrivacyModelStatuses(t, doc, privacy.ModelAstrLinkGuard, privacy.ModelPrivacyFilter)
	requireNoPrivacyDownload(t, doc)

	before := len(f.Upstream.Sends())
	body := protocolSetUserText(t, protocolTextRequest(protocol.OpenAIChat, false), "please handle "+protocolPrivacySecretA+" carefully")
	status, _, raw = f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("missing detector request status=%d body=%s", status, raw)
	}
	requirePrivacyErrorCode(t, raw, privacy.CodeConfigurationUnavailable)
	if bytes.Contains(raw, []byte(protocolPrivacySecretA)) {
		t.Fatalf("privacy failure leaked the private value: %s", raw)
	}
	if sends := f.Upstream.Sends(); len(sends) != before {
		t.Fatalf("missing detector request reached the upstream %d times", len(sends)-before)
	}

	doc = protocolReadPrivacyDocument(t, f)
	if doc.Revision != secondRevision || !doc.Settings.ModelEnabled {
		t.Fatalf("failed request changed the document=%+v", doc)
	}
	requireNoPrivacyDownload(t, doc)
}

// protocolSeedPrivacyDocument replaces the durable privacy document while the
// fixture's Core is stopped. The existing document is read as raw JSON so its
// version and any future additive keys stay untouched; only the revision and
// the complete settings object are replaced. The private key is preserved.
func protocolSeedPrivacyDocument(t *testing.T, f *protocolCoreFixture, revision string, mutate func(*privacy.Settings)) {
	t.Helper()
	doc := protocolReadPrivacyDocument(t, f)
	settings := doc.Settings
	if mutate != nil {
		mutate(&settings)
	}
	f.Stop()

	path := filepath.Join(f.StateDir, "privacy.json")
	previous, err := platform.ReadPrivateFile(path, int64(privacy.MaxUpdateRequestBytes+4<<10))
	if err != nil {
		t.Fatalf("read privacy document: %v", err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(previous, &document); err != nil {
		t.Fatalf("decode privacy document: %v", err)
	}
	for _, name := range []string{"version", "revision", "settings"} {
		if _, ok := document[name]; !ok {
			t.Fatalf("privacy document lost %q: %s", name, previous)
		}
	}
	settingsRaw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	revisionRaw, err := json.Marshal(revision)
	if err != nil {
		t.Fatal(err)
	}
	document["settings"] = settingsRaw
	document["revision"] = revisionRaw
	next, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("replace privacy document: %v", err)
	}
	if err := platform.WritePrivateFile(path, next); err != nil {
		t.Fatalf("write privacy document: %v", err)
	}
	f.Restart(t)
}

func protocolReadPrivacyDocument(t *testing.T, f *protocolCoreFixture) privacy.PrivacyDocument {
	t.Helper()
	status, raw := f.Control(t, "GET", "/api/v3/privacy", nil)
	if status != http.StatusOK {
		t.Fatalf("privacy GET status=%d body=%s", status, raw)
	}
	var doc privacy.PrivacyDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("privacy GET document: %v %s", err, raw)
	}
	if !doc.Available {
		t.Fatalf("privacy document unavailable: %s", raw)
	}
	if doc.PrivacyVersion != privacy.PrivacyVersion {
		t.Fatalf("privacy version=%d want=%d", doc.PrivacyVersion, privacy.PrivacyVersion)
	}
	return doc
}

// requirePrivacyErrorCode accepts both fixed error envelopes: the control
// envelope has only error.code, while the data plane adds a message and a
// request ID.
func requirePrivacyErrorCode(t *testing.T, raw []byte, want string) {
	t.Helper()
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("privacy error envelope: %v %s", err, raw)
	}
	if envelope.Error.Code != want {
		t.Fatalf("privacy error code=%q want=%q body=%s", envelope.Error.Code, want, raw)
	}
}

// requirePrivacyModelStatuses checks that both fixed local detectors are
// published under their own status identity. Neither is installed by selecting
// it, and the document's singular model is the selected one.
func requirePrivacyModelStatuses(t *testing.T, doc privacy.PrivacyDocument, selected, other string) {
	t.Helper()
	for _, id := range []string{selected, other} {
		status, ok := doc.Models[id]
		if !ok {
			t.Fatalf("privacy document omits model %q: %+v", id, doc.Models)
		}
		if status.ModelID != id {
			t.Fatalf("privacy model %q status identity=%q", id, status.ModelID)
		}
	}
	if doc.Model != doc.Models[selected] {
		t.Fatalf("privacy selected model status=%+v want=%+v", doc.Model, doc.Models[selected])
	}
}

// requireNoPrivacyDownload observes the user-facing install state: no model is
// installed, no operation is running, and nothing is waiting to download.
func requireNoPrivacyDownload(t *testing.T, doc privacy.PrivacyDocument) {
	t.Helper()
	if len(doc.Models) == 0 {
		t.Fatalf("privacy document has no model statuses")
	}
	for id, status := range doc.Models {
		if status.Installed || status.Downloading || status.OperationID != "" || status.Waiting != 0 {
			t.Fatalf("privacy model %q state implies an installation: %+v", id, status)
		}
	}
	if doc.Model.Installed || doc.Model.Downloading || doc.Model.OperationID != "" || doc.Model.Waiting != 0 {
		t.Fatalf("privacy model state implies an installation: %+v", doc.Model)
	}
}
