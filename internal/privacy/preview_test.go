package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// previewHitsBy returns the ordered source ("rule", "word", "model", "known")
// of every hit so a test can prove known-value history was not consulted.
func previewHitsBy(hits []Hit) []string {
	out := make([]string, len(hits))
	for i, hit := range hits {
		out[i] = hit.By
	}
	return out
}

// TestPreviewFormattingStaysSafeAndWirePayloadIntact proves the preview value
// types do not leak an original or an unmatched draft through default
// formatting, while their intentional JSON wire payload keeps working: unlike
// RequestMeta, PreviewRequest/PreviewResult are a real client payload and must
// still encode text and hits.
func TestPreviewFormattingStaysSafeAndWirePayloadIntact(t *testing.T) {
	const (
		original = "synthetic-original-preview-value"
		draft    = "synthetic-draft-word"
	)
	placeholder := "{{TERM_syntheticplaceholder}}"
	settings := defaultSettings()
	settings.Words = []string{draft}
	request := PreviewRequest{
		BaseRevision: "synthetic-base-revision",
		Text:         "please mask " + original + " and " + draft,
		Settings:     &settings,
	}
	result := PreviewResult{
		Text: "please mask " + placeholder + " and " + placeholder,
		Hits: []Hit{{
			ID:          "0",
			Kind:        "TERM",
			By:          ByWord,
			Action:      maskAction,
			Placeholder: placeholder,
			Length:      len(draft),
			Count:       2,
		}},
		Simulation: true,
		Truncated:  true,
	}
	draftRewritten := "rewritten-request-value"

	requestFormats := []string{
		fmt.Sprint(request),
		fmt.Sprintf("%v", request),
		fmt.Sprintf("%+v", request),
		fmt.Sprintf("%#v", request),
		fmt.Sprint(&request),
		fmt.Sprintf("%v", &request),
		fmt.Sprintf("%+v", &request),
		fmt.Sprintf("%#v", &request),
	}
	for i, text := range requestFormats {
		if text == "" {
			t.Fatalf("case=preview-request-format-empty form=%d", i)
		}
		if strings.Contains(text, original) {
			t.Fatalf("case=preview-request-format-leak form=%d", i)
		}
	}
	resultFormats := []string{
		fmt.Sprint(result),
		fmt.Sprintf("%v", result),
		fmt.Sprintf("%+v", result),
		fmt.Sprintf("%#v", result),
		fmt.Sprint(&result),
		fmt.Sprintf("%v", &result),
		fmt.Sprintf("%+v", &result),
		fmt.Sprintf("%#v", &result),
	}
	for i, text := range resultFormats {
		if text == "" {
			t.Fatalf("case=preview-result-format-empty form=%d", i)
		}
		if strings.Contains(text, original) {
			t.Fatalf("case=preview-result-format-leak form=%d", i)
		}
	}
	if !strings.Contains(requestFormats[0], "privacy.PreviewRequest") ||
		!strings.Contains(resultFormats[0], "privacy.PreviewResult") {
		t.Fatalf("case=preview-format-opaque request_len=%d result_len=%d",
			len(requestFormats[0]), len(resultFormats[0]))
	}

	// A failure message built with a formatted value must not carry the
	// original either: that is how such a value reaches a log or an error.
	if text := fmt.Errorf("preview failed: %v", request).Error(); text == "" || strings.Contains(text, original) {
		t.Fatalf("case=preview-request-failure-message-leak length=%d", len(text))
	}
	if text := fmt.Errorf("preview failed: %+v", result).Error(); strings.Contains(text, original) {
		t.Fatalf("case=preview-result-failure-message-leak length=%d", len(text))
	}

	// The wire payload is intentional and complete.
	rawRequest, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("case=preview-request-marshal-failed")
	}
	for _, name := range []string{"base_revision", "text", "settings"} {
		if !bytes.Contains(rawRequest, []byte(`"`+name+`"`)) {
			t.Fatalf("case=preview-request-wire-field-missing len=%d", len(name))
		}
	}
	if !bytes.Contains(rawRequest, []byte(original)) {
		t.Fatalf("case=preview-request-wire-text-missing bytes=%d", len(rawRequest))
	}
	rawResult, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("case=preview-result-marshal-failed")
	}
	var wireResult struct {
		Text       *string `json:"text"`
		Hits       []Hit   `json:"hits"`
		Simulation *bool   `json:"simulation"`
		Truncated  *bool   `json:"truncated"`
	}
	if err := json.Unmarshal(rawResult, &wireResult); err != nil {
		t.Fatalf("case=preview-result-wire-decode-failed")
	}
	if wireResult.Text == nil || *wireResult.Text != result.Text ||
		wireResult.Simulation == nil || !*wireResult.Simulation ||
		wireResult.Truncated == nil || !*wireResult.Truncated ||
		len(wireResult.Hits) != 1 || wireResult.Hits[0].Placeholder != placeholder {
		t.Fatalf("case=preview-result-wire-payload-wrong bytes=%d", len(rawResult))
	}

	// A pointer receiver keeps the same contract in both directions.
	rawPointer, err := json.Marshal(&result)
	if err != nil || len(rawPointer) == 0 {
		t.Fatalf("case=preview-result-pointer-marshal-failed bytes=%d", len(rawPointer))
	}
	request.Text = draftRewritten
	if text := fmt.Sprintf("%#v", request); text == "" || strings.Contains(text, original) {
		t.Fatalf("case=preview-request-mutated-string length=%d", len(text))
	}
}

// TestPrivacyPreviewNoRequestState covers the draft preview: an independent
// effects, explicit simulation and priority, and the bounded response.
func TestPrivacyPreviewNoRequestState(t *testing.T) {
	t.Run("preview leaves the published store and revision untouched", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Words = []string{"alpha-secret"}
		}, false)
		beforeStore := fx.svc.storePointer()
		beforeRevision := fx.svc.Inspect().Revision
		beforeIdle := beforeStore.String()

		result, err := fx.svc.Preview(context.Background(), PreviewRequest{
			BaseRevision: beforeRevision,
			Text:         "value alpha-secret here",
		})
		if err != nil {
			t.Fatalf("case=preview-failed code=%s", privacyErrorCode(t, err))
		}
		if bytes.Contains([]byte(result.Text), []byte("alpha-secret")) {
			t.Fatal("case=preview-not-masked")
		}
		if len(result.Hits) != 1 || result.Hits[0].Kind != "TERM" || result.Hits[0].By != ByWord {
			t.Fatalf("case=preview-hit-unexpected hits=%d by_len=%d", len(result.Hits), len(result.Hits[0].By))
		}
		if result.Simulation {
			t.Fatal("case=enabled-preview-claimed-simulation")
		}
		if result.Truncated {
			t.Fatal("case=small-preview-claimed-truncated")
		}
		if fx.svc.storePointer() != beforeStore {
			t.Fatal("case=preview-replaced-published-store")
		}
		if got := beforeStore.String(); got != beforeIdle {
			t.Fatalf("case=preview-changed-published-store idle_before=%d idle_after=%d",
				len(beforeIdle), len(got))
		}
		if fx.svc.Inspect().Revision != beforeRevision {
			t.Fatal("case=preview-changed-revision")
		}
		// A repeated preview is still a rule hit, not a known-history hit: the
		// temporary store from the first call was destroyed.
		again, err := fx.svc.Preview(context.Background(), PreviewRequest{
			BaseRevision: beforeRevision,
			Text:         "value alpha-secret here",
		})
		if err != nil {
			t.Fatalf("case=second-preview-failed code=%s", privacyErrorCode(t, err))
		}
		if got := previewHitsBy(again.Hits); len(got) != 1 || got[0] != ByWord {
			t.Fatalf("case=preview-reused-known-history hits=%d", len(got))
		}
		// A real request in the same synthetic session must not see a preview
		// value as known either.
		req, err := fx.svc.Prepare(context.Background(), fx.svc.Freeze(), RequestMeta{SessionHMAC: "preview-session"},
			mustPrivacyBody(t, "value alpha-secret here"))
		if err != nil {
			t.Fatalf("case=request-after-preview-failed code=%s", privacyErrorCode(t, err))
		}
		if hits := req.Hits(); len(hits) != 1 || hits[0].By != ByWord {
			t.Fatalf("case=preview-polluted-request-known hits=%d", len(hits))
		}
		req.Close()
		if _, _, _, _, _, _, start := fx.manager.snapshotCalls(); start != 0 {
			t.Fatalf("case=preview-started-download count=%d", start)
		}
	})

	t.Run("preview never reads published known history", func(t *testing.T) {
		const (
			secret = "synth_knownPreviewValue0123456789"
			kind   = "CUSTOMX"
		)
		fx := newServiceFixture(t, func(s *Settings) {
			s.Secrets = true
			s.Rules = []Rule{{Kind: kind, Prefix: secret[:6]}}
		}, false)
		// Publish that value as a known custom secret into exactly the session
		// a preview uses.
		seed, err := fx.svc.Prepare(context.Background(), fx.svc.Freeze(), RequestMeta{SessionHMAC: "preview"},
			mustPrivacyBody(t, secret))
		if err != nil {
			t.Fatalf("case=known-seed-failed code=%s", privacyErrorCode(t, err))
		}
		if hits := seed.Hits(); len(hits) != 1 || hits[0].Kind != kind {
			t.Fatalf("case=known-seed-not-masked hits=%d", len(hits))
		}
		seed.Close()
		doc := fx.svc.Inspect()
		// The draft drops the rule but keeps secret detection on, so the kind is
		// still eligible for known history. A temporary preview store has none;
		// reusing the published store would mask the retired value here.
		draft := doc.Settings
		draft.Rules = []Rule{}
		result, err := fx.svc.Preview(context.Background(), PreviewRequest{
			BaseRevision: doc.Revision,
			Text:         secret,
			Settings:     &draft,
		})
		if err != nil {
			t.Fatalf("case=known-free-preview-failed code=%s", privacyErrorCode(t, err))
		}
		if len(result.Hits) != 0 || result.Text != secret {
			t.Fatalf("case=preview-read-published-known-history hits=%d", len(result.Hits))
		}
		// The published policy never lost the value, so this is not a broken
		// fixture: a real request still recognizes it.
		published, err := fx.svc.Prepare(context.Background(), fx.svc.Freeze(), RequestMeta{SessionHMAC: "preview"},
			mustPrivacyBody(t, secret))
		if err != nil {
			t.Fatalf("case=known-still-published-failed code=%s", privacyErrorCode(t, err))
		}
		if by := previewHitsBy(published.Hits()); len(by) != 1 {
			t.Fatalf("case=published-known-changed hits=%d", len(by))
		}
		published.Close()
	})

	t.Run("a disabled published policy previews as a simulation", func(t *testing.T) {
		fx := newServiceFixture(t, nil, false)
		doc := fx.svc.Inspect()
		if doc.Settings.Enabled {
			t.Fatal("case=fixture-not-disabled")
		}
		// A draft that enables rules masks the text but must not claim real
		// traffic is protected.
		draft := doc.Settings
		draft.Enabled = true
		draft.Words = []string{"alpha-secret"}
		result, err := fx.svc.Preview(context.Background(), PreviewRequest{
			BaseRevision: doc.Revision,
			Text:         "value alpha-secret here",
			Settings:     &draft,
		})
		if err != nil {
			t.Fatalf("case=simulated-preview-failed code=%s", privacyErrorCode(t, err))
		}
		if !result.Simulation {
			t.Fatal("case=disabled-policy-did-not-mark-simulation")
		}
		if len(result.Hits) != 1 || bytes.Contains([]byte(result.Text), []byte("alpha-secret")) {
			t.Fatal("case=simulated-draft-not-applied")
		}
		plain, err := fx.svc.Preview(context.Background(), PreviewRequest{
			BaseRevision: doc.Revision,
			Text:         "value alpha-secret here",
		})
		if err != nil {
			t.Fatalf("case=plain-preview-failed code=%s", privacyErrorCode(t, err))
		}
		if !plain.Simulation || plain.Text != "value alpha-secret here" || len(plain.Hits) != 0 {
			t.Fatal("case=disabled-preview-changed-text")
		}
		if fx.svc.Inspect().Settings.Enabled {
			t.Fatal("case=preview-draft-was-published")
		}
	})

	t.Run("preview and request use their own priorities and the frozen identity", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Personal = true
			s.ModelEnabled = true
		}, true)
		doc := fx.svc.Inspect()
		draft := doc.Settings
		draft.ModelEnabled = true
		result, err := fx.svc.Preview(context.Background(), PreviewRequest{
			BaseRevision: doc.Revision,
			Text:         "Alice Example",
			Settings:     &draft,
		})
		if err != nil {
			t.Fatalf("case=model-preview-failed code=%s", privacyErrorCode(t, err))
		}
		if !bytes.Contains([]byte(result.Text), []byte("{{PERSON_")) {
			t.Fatal("case=model-preview-not-masked")
		}
		priorities := fx.manager.lastPriorities()
		expected := fx.manager.lastExpected()
		if len(priorities) != 1 || priorities[0] != PreviewPriority {
			t.Fatalf("case=preview-priority-unexpected count=%d", len(priorities))
		}
		if len(expected) != 1 || expected[0] != fx.manager.ArtifactIdentity() {
			t.Fatal("case=preview-identity-not-frozen")
		}
		if _, err := fx.svc.Prepare(context.Background(), fx.svc.Freeze(), RequestMeta{SessionHMAC: "request-priority"},
			mustPrivacyBody(t, "Alice Example")); err != nil {
			t.Fatalf("case=request-prepare-failed code=%s", privacyErrorCode(t, err))
		}
		priorities = fx.manager.lastPriorities()
		if len(priorities) != 2 || priorities[1] != RequestPriority {
			t.Fatalf("case=request-priority-unexpected count=%d", len(priorities))
		}
		// The frozen policy binds the identity now; a later identity change
		// cannot rewrite it.
		frozen := fx.svc.Freeze()
		changed := fx.manager.ArtifactIdentity()
		changed.ModelSHA256 = "synthetic-other-sha"
		fx.manager.mu.Lock()
		fx.manager.identity = changed
		fx.manager.mu.Unlock()
		if frozen.ModelArtifact() == changed {
			t.Fatal("case=frozen-identity-rewritten")
		}
	})

	t.Run("preview bounds the text and truncates the hit list", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Personal = true
		}, false)
		doc := fx.svc.Inspect()
		if _, err := fx.svc.Preview(context.Background(), PreviewRequest{
			BaseRevision: doc.Revision,
			Text:         strings.Repeat("a", maxPreviewTextBytes+1),
		}); err == nil || StatusCode(err) != 413 {
			t.Fatalf("case=oversized-preview-code code=%s", codeOf(err))
		}
		var builder strings.Builder
		distinct := 0
		for i := 0; distinct <= maxPreviewHits+16; i++ {
			if i > 0 {
				builder.WriteString(" ")
			}
			builder.WriteString("user")
			builder.WriteString(strconv.Itoa(i))
			builder.WriteString("@privacytest.com")
			distinct++
		}
		text := builder.String()
		if len(text) > maxPreviewTextBytes {
			t.Fatalf("case=synthetic-preview-fixture-too-large bytes=%d", len(text))
		}
		result, err := fx.svc.Preview(context.Background(), PreviewRequest{BaseRevision: doc.Revision, Text: text})
		if err != nil {
			t.Fatalf("case=hit-bound-preview-failed code=%s", privacyErrorCode(t, err))
		}
		if !result.Truncated {
			t.Fatalf("case=hit-list-not-truncated hits=%d", len(result.Hits))
		}
		if len(result.Hits) != maxPreviewHits {
			t.Fatalf("case=hit-list-bound hits=%d", len(result.Hits))
		}
		encoded, err := json.Marshal(result)
		if err != nil || len(encoded) > maxPreviewResponseBytes {
			t.Fatalf("case=preview-response-bound bytes=%d", len(encoded))
		}
	})

	t.Run("preview rejects state that cannot be previewed", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Words = []string{"alpha-secret"}
		}, false)
		doc := fx.svc.Inspect()
		if _, err := fx.svc.Preview(context.Background(), PreviewRequest{
			BaseRevision: "stale-revision",
			Text:         "value alpha-secret here",
		}); err == nil || StatusCode(err) != 409 {
			t.Fatalf("case=stale-preview-code code=%s", codeOf(err))
		}
		if _, err := fx.svc.Preview(context.Background(), PreviewRequest{Text: "value"}); err == nil ||
			StatusCode(err) != 400 {
			t.Fatalf("case=missing-base-code code=%s", codeOf(err))
		}
		bad := doc.Settings
		bad.Words = []string{"alpha-secret"}
		bad.Rules = []Rule{{Kind: "TERM", Prefix: "a", Regex: "b"}}
		if _, err := fx.svc.Preview(context.Background(), PreviewRequest{
			BaseRevision: doc.Revision,
			Text:         "value",
			Settings:     &bad,
		}); err == nil || StatusCode(err) != 400 {
			t.Fatalf("case=invalid-draft-code code=%s", codeOf(err))
		}
		if _, err := fx.svc.Preview(context.Background(), PreviewRequest{
			BaseRevision: doc.Revision,
			Text:         "value \xff here",
		}); err == nil || StatusCode(err) != 400 {
			t.Fatalf("case=invalid-preview-text-code code=%s", codeOf(err))
		}
	})

	t.Run("a closed service refuses preview", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Words = []string{"alpha-secret"}
		}, false)
		doc := fx.svc.Inspect()
		if err := fx.svc.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed code=%s", privacyErrorCode(t, err))
		}
		if _, err := fx.svc.Preview(context.Background(), PreviewRequest{
			BaseRevision: doc.Revision,
			Text:         "value alpha-secret here",
		}); err == nil || StatusCode(err) != 503 {
			t.Fatalf("case=closed-preview-code code=%s", codeOf(err))
		}
		if _, _, _, _, _, _, start := fx.manager.snapshotCalls(); start != 0 {
			t.Fatalf("case=closed-preview-started-download count=%d", start)
		}
	})

	t.Run("an unavailable repository refuses preview", func(t *testing.T) {
		dir := t.TempDir()
		repo := mustOpenPrivacy(t, dir+"/state")
		if err := corruptSettingsFixture(t, dir+"/state"); err != nil {
			t.Fatalf("case=corrupt-fixture-failed")
		}
		repo = mustOpenPrivacy(t, dir+"/state")
		svc, err := NewService(context.Background(), repo, ServiceDeps{})
		if err != nil {
			t.Fatalf("case=unavailable-service-failed code=%s", privacyErrorCode(t, err))
		}
		doc := svc.Inspect()
		if doc.Available {
			t.Fatal("case=corrupt-fixture-still-available")
		}
		if _, err := svc.Preview(context.Background(), PreviewRequest{
			BaseRevision: doc.Revision,
			Text:         "value",
		}); err == nil || StatusCode(err) != 503 {
			t.Fatalf("case=unavailable-preview-code code=%s", codeOf(err))
		}
	})
}

// corruptSettingsFixture replaces the committed settings file with a value that
// no strict read can accept, so a reopen stays unavailable.
func corruptSettingsFixture(t *testing.T, stateDir string) error {
	t.Helper()
	return os.WriteFile(filepath.Join(stateDir, privateSettingsName), []byte(`{"version":1`), 0o600)
}
