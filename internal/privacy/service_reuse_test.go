package privacy

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type pausedReuseVerifier struct {
	*fakeModelManager
	entered, release chan struct{}
}

type switchingCachedFinder struct {
	*fakeModelManager
	afterRead func()
}

func (m *switchingCachedFinder) FindCached(ctx context.Context, texts []string, id ModelIdentity) (CachedFindResult, error) {
	result, err := m.fakeModelManager.FindCached(ctx, texts, id)
	m.afterRead()
	return result, err
}

func TestServiceAllCacheResultsFenceDetectorEpoch(t *testing.T) {
	for _, name := range []string{"current", "alternate"} {
		t.Run(name, func(t *testing.T) {
			repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
			updateWithSettings(t, repo, repo.Inspect().Revision, func(s *Settings) {
				s.Enabled, s.ModelEnabled = true, true
			})
			const text = "synthetic history"
			guard := &fakeModelManager{identity: testModelArtifactFor("guard")}
			filter := &fakeModelManager{
				identity: testModelArtifactFor("privacy-filter"),
				status:   ModelStatus{Installed: true},
			}
			var current, other ModelManager = guard, filter
			selected := guard
			if name == "alternate" {
				selected = filter
			}
			selected.cached = map[string][]Found{text: nil}
			switching := &switchingCachedFinder{fakeModelManager: selected, afterRead: func() {}}
			if name == "alternate" {
				other = switching
			} else {
				current = switching
			}
			ctx := context.Background()
			svc, err := NewService(ctx, repo, ServiceDeps{Model: other, Guard: current, MemoryLimits: testMemoryLimits(nil)})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = svc.Close(ctx) })
			policy := svc.Freeze()
			meta := RequestMeta{RequestID: "cache-epoch", SessionHMAC: "cache-epoch"}
			body := []byte(`{"messages":[{"role":"user","content":"` + text + `"}]}`)
			prep, err := svc.Prepare(ctx, policy, meta, body)
			if err != nil || len(prep.Body()) == 0 {
				t.Fatalf("warm preparation: %v", err)
			}
			prep.Close()

			switching.afterRead = func() {
				// ABA during the cache-only read: the original identity comes
				// back, but the frozen epoch must not become usable again.
				for _, id := range []string{ModelPrivacyFilter, ModelAstrLinkGuard} {
					updateWithSettings(t, repo, repo.Inspect().Revision, func(s *Settings) { s.ModelID = id })
				}
			}
			prep, err = svc.Prepare(ctx, policy, meta, body)
			defer prep.Close()
			if StatusCode(err) != 504 || len(prep.Body()) != 0 || prep.Restorer() != nil {
				t.Fatalf("stale all-cache preparation: err=%v body=%t", err, len(prep.Body()) != 0)
			}
			if guardCalls, _ := guard.findSnapshot(); guardCalls != 0 {
				t.Fatalf("all-cache request ran Guard %d times", guardCalls)
			}
			if filterCalls, _ := filter.findSnapshot(); filterCalls != 0 {
				t.Fatalf("all-cache request ran Privacy Filter %d times", filterCalls)
			}
		})
	}
}

func (m *pausedReuseVerifier) CachedReuseCurrent(CachedProof) bool {
	close(m.entered)
	<-m.release
	return true
}

func TestServiceReuseRechecksRemovalClaimAfterPresence(t *testing.T) {
	repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
	other := &pausedReuseVerifier{
		fakeModelManager: &fakeModelManager{identity: testModelArtifactFor("privacy-filter")},
		entered:          make(chan struct{}), release: make(chan struct{}),
	}
	ctx := context.Background()
	svc, err := NewService(ctx, repo, ServiceDeps{Model: other, MemoryLimits: testMemoryLimits(nil)})
	if err != nil {
		t.Fatal(err)
	}
	source, ok := svc.cachedReuse(ModelAstrLinkGuard)
	if !ok {
		t.Fatal("no alternate source")
	}
	done := make(chan bool, 1)
	go func() { done <- source.Available(CachedProof{}) }()
	<-other.entered
	// A claim can begin and end before presence returns, even when it fails
	// without reaching the backend. It must not straddle a successful handoff.
	_, removeErr := svc.RemoveModel(ctx, ModelCommand{ModelID: ModelPrivacyFilter})
	close(other.release)
	if <-done || removeErr != nil {
		t.Fatalf("accepted a proof spanning a removal claim or removal failed: %v", removeErr)
	}
}

// TestServiceReusesOtherBuiltInCache proves the composition boundary: the
// frozen selection stays the current detector, the other built-in is consulted
// only through FindCached, and its installed/removal fence decides whether the
// hit is handed off. Nothing here claims a real detector or artifact.
func TestServiceReusesOtherBuiltInCache(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	repo := mustOpenPrivacy(t, dir)
	updateWithSettings(t, repo, repo.Inspect().Revision, func(s *Settings) {
		s.Enabled = true
		s.ModelEnabled = true
		s.Personal = true
	})

	oldText := "employee Alice Example"
	newText := "employee Bob Example"
	other := &fakeModelManager{
		identity: testModelArtifactFor("privacy-filter"),
		status:   ModelStatus{Supported: true, Installed: true, Device: ModelDeviceUnknown},
		cached:   map[string][]Found{oldText: {{Start: 9, End: 22, Label: "private_person"}}},
	}
	current := &fakeModelManager{
		identity: testModelArtifactFor("guard"),
		status:   ModelStatus{Supported: true, Installed: true, Device: ModelDeviceUnknown},
		label:    "private_person",
		value:    "Bob Example",
	}
	svc, err := NewService(context.Background(), repo, ServiceDeps{Model: other, Guard: current, MemoryLimits: testMemoryLimits(nil)})
	if err != nil {
		t.Fatalf("case=service-reuse-new-failed code=%s", privacyErrorCode(t, err))
	}
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	policy := svc.Freeze()
	meta := RequestMeta{RequestID: "reuse-service", SessionHMAC: "reuse-service", StartedAt: time.Now()}
	body := []byte(`{"messages":[{"role":"user","content":"` + oldText + `"},{"role":"user","content":"` + newText + `"}]}`)

	prep, err := svc.Prepare(context.Background(), policy, meta, body)
	if err != nil {
		t.Fatalf("case=service-reuse-prepare-failed code=%s", privacyErrorCode(t, err))
	}
	out := prep.Body()
	stats := prep.Stats()
	prep.Close()
	if !strings.Contains(string(out), "{{PERSON_") || strings.Contains(string(out), oldText) || strings.Contains(string(out), newText) {
		t.Fatal("case=service-reuse-not-masked")
	}
	if stats.ReusedTexts != 1 || stats.ReusedModel != other.identity {
		t.Fatalf("case=service-reuse-stats count=%d", stats.ReusedTexts)
	}
	if calls, texts := current.findSnapshot(); calls != 1 || len(texts) != 1 || len(texts[0]) != 1 || texts[0][0] != newText {
		t.Fatalf("case=service-reuse-current-scan calls=%d texts=%d", calls, len(texts))
	}
	if calls, _ := other.findSnapshot(); calls != 0 {
		t.Fatalf("case=service-reuse-other-scanned calls=%d", calls)
	}

	// The other model stops being installed. Its cached answer is now a stale
	// source: the whole request is read by the current detector before dispatch.
	other.mu.Lock()
	other.status.Installed = false
	other.mu.Unlock()
	before, _ := current.findSnapshot()
	prep, err = svc.Prepare(context.Background(), policy, meta, body)
	if err != nil {
		t.Fatalf("case=service-reuse-removed-failed code=%s", privacyErrorCode(t, err))
	}
	stats = prep.Stats()
	prep.Close()
	if stats.ReusedTexts != 0 || stats.ReusedModel != (ModelIdentity{}) {
		t.Fatalf("case=service-reuse-removed-stats count=%d", stats.ReusedTexts)
	}
	if calls, texts := current.findSnapshot(); calls != before+1 || len(texts) != 2 || len(texts[1]) != 2 {
		t.Fatalf("case=service-reuse-removed-scan calls=%d texts=%d", calls, len(texts))
	}
}
