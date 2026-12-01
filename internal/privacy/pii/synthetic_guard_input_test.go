package pii

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guard"
	"sluice/internal/protocol"
)

func guardServiceInputFixture(t *testing.T, spans func(string) ([]guard.Span, error)) (*guardFixtureKit, *privacy.Service) {
	t.Helper()
	f := newGuardFixture(t)
	installer := newGuardTestInstaller(t, f, InstallDeps{})
	startGuardAndWait(t, installer)

	detector := &fakeGuardDetector{spans: spans}
	loaderCalls := 0
	backend, err := newGuardBackend(context.Background(), f.state, GuardDeps{}, f.manifest,
		func(context.Context, *guardCredential, *guardInstaller) (guardDetector, error) {
			loaderCalls++
			return detector, nil
		})
	if err != nil {
		t.Fatalf("case=guard-service-open-failed code=%s", errorCode(err))
	}
	repoDir := filepath.Join(t.TempDir(), "state")
	anchor, err := os.OpenRoot(filepath.Dir(repoDir))
	if err != nil {
		t.Fatalf("case=guard-service-anchor-failed code=%s", findCode(err))
	}
	t.Cleanup(func() { _ = anchor.Close() })
	repo, err := privacy.OpenRepository(repoDir, privacy.RepositoryOptions{DurableAncestor: anchor})
	if err != nil {
		t.Fatalf("case=guard-service-repository-failed code=%s", findCode(err))
	}
	svc, err := privacy.NewService(context.Background(), repo, privacy.ServiceDeps{Guard: backend, MemoryLimits: privacy.DefaultMemoryLimits()})
	if err != nil {
		t.Fatalf("case=guard-service-failed code=%s", findCode(err))
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = svc.Close(ctx)
		_ = backend.Close(ctx)
		_ = repo.Close()
	})
	return &guardFixtureKit{fixture: f, detector: detector, loader: &loaderCalls, backend: backend}, svc
}

// A >=1 MiB synthetic chat JSON goes through the production Service.PrepareProtocol
// and the production privacy engine. The Guard backend is the real queue,
// cache, piece planner and validation path. Its detector boundary (tokenizer
// and inference) is faked because the publisher's weights are not
// redistributed with this repository; the real tokenizer's batch sealing has
// separate synthetic evidence in the guard package tests.
func TestGuardServicePrepareReadsOverOneMiBJSON(t *testing.T) {
	const marker = "Synthetic Model Person"
	kit, svc := guardServiceInputFixture(t, func(text string) ([]guard.Span, error) {
		if at := strings.Index(text, marker); at >= 0 {
			return []guard.Span{{Start: at, End: at + len(marker), Label: "private_person", Score: 0.95}}, nil
		}
		return nil, nil
	})
	ctx := context.Background()
	doc := svc.Inspect()
	settings := doc.Settings
	settings.Enabled, settings.Personal, settings.ModelEnabled = true, true, true
	settings.ModelID = privacy.ModelAstrLinkGuard
	if _, err := svc.Update(ctx, privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings}); err != nil {
		t.Fatalf("case=guard-service-update code=%s", findCode(err))
	}

	content := strings.Repeat("x", 1<<20) + "\n" + marker
	body, err := json.Marshal(struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}{Model: "synthetic-public-model", Messages: []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}{{Role: "user", Content: content}}})
	if err != nil {
		t.Fatalf("case=guard-service-body-failed code=%s", findCode(err))
	}
	if len(body) < 1<<20 {
		t.Fatalf("case=guard-service-body-size bytes=%d", len(body))
	}
	prep, err := svc.PrepareProtocol(ctx, svc.Freeze(), privacy.RequestMeta{SessionHMAC: "synthetic-guard-1mib"}, protocol.OpenAIChat, body)
	if err != nil {
		t.Fatalf("case=guard-service-prepare code=%s", findCode(err))
	}
	defer prep.Close()
	if prep.Body() == nil || prep.Restorer() == nil {
		t.Fatalf("case=guard-service-prepare-shape body=%t restorer=%t", prep.Body() != nil, prep.Restorer() != nil)
	}
	var sent struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(prep.Body(), &sent); err != nil || len(sent.Messages) != 1 {
		t.Fatalf("case=guard-service-sent-body invalid")
	}
	if bytes.Contains(prep.Body(), []byte(marker)) {
		t.Fatalf("case=guard-service-marker-leaked hits=%d calls=%d", len(prep.Hits()), kit.detector.callCount())
	}
	if !bytes.Contains(prep.Body(), []byte(strings.Repeat("x", 64))) {
		t.Fatalf("case=guard-service-payload-missing")
	}
	if len(prep.Hits()) == 0 {
		t.Fatalf("case=guard-service-hits-empty")
	}
	// The production piece planner, not the test, cut the >1 MiB text into
	// ordered 8 KiB pieces and sent each through the real backend path.
	seen := kit.detector.seenTexts()
	if len(seen) < 100 {
		t.Fatalf("case=guard-service-pieces calls=%d", len(seen))
	}
	for _, piece := range seen {
		if len(piece) > guardPieceBytes {
			t.Fatalf("case=guard-service-piece-too-large bytes=%d", len(piece))
		}
	}
}

// A synthetic detector refusal in a later 8 KiB piece of the same >1 MiB body
// fails that request closed with the fixed 413 and no partial masked body.
func TestGuardServicePrepareLaterPieceRefusalIsClosed(t *testing.T) {
	kit, svc := guardServiceInputFixture(t, func(text string) ([]guard.Span, error) {
		if strings.Contains(text, "LATE-REFERENCE") {
			return nil, guard.ErrTextTooLarge
		}
		return nil, nil
	})
	ctx := context.Background()
	doc := svc.Inspect()
	settings := doc.Settings
	settings.Enabled, settings.Personal, settings.ModelEnabled = true, true, true
	settings.ModelID = privacy.ModelAstrLinkGuard
	if _, err := svc.Update(ctx, privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings}); err != nil {
		t.Fatalf("case=guard-service-refusal-update code=%s", findCode(err))
	}
	content := strings.Repeat("x", 1<<20) + "LATE-REFERENCE"
	body, err := json.Marshal(struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}{Model: "synthetic-public-model", Messages: []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}{{Role: "user", Content: content}}})
	if err != nil {
		t.Fatalf("case=guard-service-refusal-body-failed code=%s", findCode(err))
	}
	prep, err := svc.PrepareProtocol(ctx, svc.Freeze(), privacy.RequestMeta{SessionHMAC: "synthetic-guard-refusal"}, protocol.OpenAIChat, body)
	defer prep.Close()
	if code := findCode(err); code != privacy.CodePayloadTooLarge {
		t.Fatalf("case=guard-service-refusal code=%s", code)
	}
	if prep.Body() != nil || prep.Restorer() != nil {
		t.Fatalf("case=guard-service-refusal-partial body=%t restorer=%t", prep.Body() != nil, prep.Restorer() != nil)
	}
	// The refusal came after the first pieces were read, not from a precheck.
	if kit.detector.callCount() < 2 {
		t.Fatalf("case=guard-service-refusal-calls calls=%d", kit.detector.callCount())
	}
	if status := kit.backend.Status(); !status.Running || status.FailureCount != 0 || status.BackoffUntilMS != 0 {
		t.Fatalf("case=guard-service-refusal-status running=%t failures=%d until=%d", status.Running, status.FailureCount, status.BackoffUntilMS)
	}
}
