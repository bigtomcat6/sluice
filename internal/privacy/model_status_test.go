package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// An ignored model label must never hide an actionable detection that a wider
// overlapping reading of the same text also reported. The engine drops ignored
// labels before its overlap arbitration, so a private_url span covering an email
// leaves the email able to mask its own value.
func TestIgnoredWiderModelSpanDoesNotHideActionableOne(t *testing.T) {
	artifact := testModelArtifact()
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.Personal = true
		s.ModelEnabled = true
	})
	p = policyWithModelIdentity(p, artifact)
	const email = "bob@northwind-traders.com"
	content := "plain agent output " + email + " trailing output"
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + content + `"}]}`)
	at := strings.Index(content, email)
	if at < 0 {
		t.Fatal("case=email-fixture-missing")
	}
	found := []Found{
		{Start: at - 8, End: at + len(email) + 8, Label: "private_url"},
		{Start: at, End: at + len(email), Label: "private_email"},
	}
	finder := &fakeModelFinder{artifact: artifact, useMatches: true, matchesOverride: [][]Found{found}}
	prep, err := NewEngine(mustEngineStore(t), finder).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-ignored-overlap"}, body, RequestPriority)
	if err != nil {
		t.Fatalf("case=ignored-overlap code=%s", privacyErrorCode(t, err))
	}
	defer prep.Close()
	if bytes.Contains(prep.Body(), []byte(email)) {
		t.Fatal("case=ignored-wider-span-hid-email")
	}
	if len(prep.Hits()) != 1 || prep.Hits()[0].Kind != "EMAIL" {
		t.Fatalf("case=ignored-overlap-hits count=%d", len(prep.Hits()))
	}
}

// The privacy document is the only place the GUI can learn that a detector
// failed and is in its backoff. Today it reports running=true and an empty
// error_code for that state, so the privacy page shows nothing.
func TestDocumentReportsDetectorBackoff(t *testing.T) {
	fixture := newServiceFixture(t, nil, false)
	fixture.manager.mu.Lock()
	fixture.manager.status = ModelStatus{
		Supported: true, Installed: true, Running: true, Device: ModelDeviceCPU,
		ErrorCode: "privacy_model_helper_failed", FailureCount: 2, BackoffUntilMS: 1_700_000_060_000,
	}
	fixture.manager.identity = testModelArtifact()
	fixture.manager.mu.Unlock()

	snap := fixture.repo.Inspect()
	settings := snap.Settings
	settings.ModelEnabled = true
	settings.ModelID = ModelAstrLinkGuard
	doc, err := fixture.svc.Update(context.Background(), UpdateRequest{BaseRevision: snap.Revision, Settings: settings})
	if err != nil {
		t.Fatalf("case=enable-model-failed code=%s", privacyErrorCode(t, err))
	}
	model := doc.Models[ModelAstrLinkGuard]
	if model.ErrorCode != "privacy_model_helper_failed" || model.FailureCount != 2 || model.BackoffUntilMS != 1_700_000_060_000 {
		t.Fatalf("case=document-backoff code=%s failures=%d until=%d", model.ErrorCode, model.FailureCount, model.BackoffUntilMS)
	}
	if doc.Model.ModelID != ModelAstrLinkGuard || doc.Model.FailureCount != 2 || doc.Model.BackoffUntilMS != 1_700_000_060_000 {
		t.Fatalf("case=document-selected-model id=%s failures=%d until=%d", doc.Model.ModelID, doc.Model.FailureCount, doc.Model.BackoffUntilMS)
	}
	// Only the fixed code, a count and a deadline reach the wire.
	raw, marshalErr := json.Marshal(doc.Model)
	if marshalErr != nil {
		t.Fatalf("case=marshal-model-failed")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("case=unmarshal-model-failed")
	}
	for _, name := range []string{"failure_count", "backoff_until_ms"} {
		if _, ok := fields[name]; !ok {
			t.Fatalf("case=wire-field-missing name=%s", name)
		}
	}
	if strings.Contains(string(raw), "synthetic-model-sha") {
		t.Fatal("case=model-status-leaked-detail")
	}
}

// The document budget reserves the widest nonnegative values of every status
// field, so a large failure count or deadline can never push a settings save
// over the response bound after it is committed.
func TestDocumentBudgetReservesBackoffBounds(t *testing.T) {
	fixture := newServiceFixture(t, nil, false)
	fixture.manager.mu.Lock()
	fixture.manager.status = ModelStatus{
		Installed: true, Running: true, Device: ModelDeviceCPU,
		ErrorCode: "privacy_model_helper_failed", FailureCount: 1 << 20, BackoffUntilMS: 1 << 40,
	}
	fixture.manager.mu.Unlock()
	projected := fixture.svc.Inspect()
	projected.ErrorCode = CodeConfigurationUnavailable
	projected.WarningCode = WarningCleanupPending
	for id := range projected.Models {
		projected.Models[id] = ModelStatus{
			ModelID: id, Device: ModelDeviceUnknown,
			OperationID: strings.Repeat("r", 128), ErrorCode: strings.Repeat("e", 128),
			FailureCount: 1 << 62, BackoffUntilMS: 1 << 62,
			Done: 1 << 62, Total: 1 << 62, Size: 1 << 62, Waiting: 1 << 31, LoadMS: 1 << 31,
		}
	}
	projected.Model = projected.Models[projected.Settings.ModelID]
	encoded, err := json.Marshal(projected)
	if err != nil {
		t.Fatalf("case=projected-marshal-failed")
	}
	if len(encoded) > MaxDocumentResponseBytes {
		t.Fatalf("case=projected-document-over-budget bytes=%d", len(encoded))
	}
}
