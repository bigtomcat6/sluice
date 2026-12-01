package privacy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func benchmarkPrivacyPolicy(b *testing.B) Policy {
	b.Helper()
	root := b.TempDir()
	anchor, err := os.OpenRoot(root)
	if err != nil {
		b.Fatal("benchmark_anchor")
	}
	defer anchor.Close()
	repo, err := OpenRepository(filepath.Join(root, "privacy"), RepositoryOptions{DurableAncestor: anchor})
	if err != nil || !repo.Inspect().Available {
		b.Fatal("benchmark_repository")
	}
	b.Cleanup(func() { _ = repo.Close() })
	snapshot := repo.Inspect()
	settings := snapshot.Settings
	settings.Enabled = true
	settings.Words = []string{"TRIAL_SYNTHETIC_MARKER"}
	if _, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: snapshot.Revision, Settings: settings}); err != nil {
		b.Fatal("benchmark_policy")
	}
	return repo.Freeze()
}

// Synthetic rules throughput only, not P22 real-model acceptance or RSS.
func BenchmarkPrivacyRules(b *testing.B) {
	p := benchmarkPrivacyPolicy(b)
	const size = 8 << 20
	text := strings.Repeat("synthetic plain prose ", size/22+1)
	text = text[:size-len(" TRIAL_SYNTHETIC_MARKER")] + " TRIAL_SYNTHETIC_MARKER"
	b.SetBytes(int64(len(text)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		found, err := FindCandidates(text, p)
		if err != nil || len(found) == 0 {
			b.Fatal("benchmark_detection")
		}
	}
}

// Eight concurrent requests share one engine/store and repeat the same synthetic
// history. This measures rule/known-value work, not helper inference/cache hits.
func BenchmarkPrivacyWarmHistory(b *testing.B) {
	p := benchmarkPrivacyPolicy(b)
	store, err := NewTokenStore([]byte("synthetic-benchmark-key-0123456789"), DefaultMemoryLimits())
	if err != nil {
		b.Fatal("benchmark_store")
	}
	engine := NewEngine(store, nil)
	text := strings.Repeat("synthetic history TRIAL_SYNTHETIC_MARKER ", 32)
	var messages []map[string]string
	for range 8 {
		messages = append(messages, map[string]string{"role": "user", "content": text})
	}
	body, err := json.Marshal(map[string]any{"model": "synthetic", "messages": messages})
	if err != nil {
		b.Fatal("benchmark_body")
	}
	scope := Scope{SessionHMAC: "synthetic-session", LinkID: "synthetic-link"}
	warm, err := engine.MaskJSON(context.Background(), p, scope, body, RequestPriority)
	if err != nil {
		b.Fatal("benchmark_warmup")
	}
	warm.Close()
	b.SetBytes(int64(len(body) * 8))
	b.ReportMetric(8, "requests/op")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var wg sync.WaitGroup
		failed := make(chan bool, 8)
		for range 8 {
			wg.Go(func() {
				prepared, err := engine.MaskJSON(context.Background(), p, scope, body, RequestPriority)
				failed <- err != nil || prepared == nil
				if prepared != nil {
					prepared.Close()
				}
			})
		}
		wg.Wait()
		close(failed)
		for bad := range failed {
			if bad {
				b.Fatal("benchmark_request")
			}
		}
	}
}
