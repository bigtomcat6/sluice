package privacy

import (
	"context"
	"path/filepath"
	"testing"
)

// A save that only changes the optional detector engine preference or its
// requested worker count is not a detector-selection change: an admitted
// request keeps the selection frozen with its policy and must not be fenced.
// This holds even where the ORT preference is effective (darwin/arm64), because
// the engine is request-local and the frozen policy already carries it.
func TestModelEngineOnlySavesDoNotAdvanceDetectorEpoch(t *testing.T) {
	ctx := context.Background()
	type engineState struct {
		engine  string
		threads int
	}
	cases := []struct {
		name  string
		start engineState
		next  engineState
	}{
		{
			name:  "go engine threads only",
			start: engineState{engine: ModelEngineGo, threads: DefaultModelEngineThreads},
			next:  engineState{engine: ModelEngineGo, threads: MaxModelEngineThreads},
		},
		{
			name:  "go to ort preference effective on arm64",
			start: engineState{engine: ModelEngineGo, threads: DefaultModelEngineThreads},
			next:  engineState{engine: ModelEngineORT, threads: MaxModelEngineThreads},
		},
		{
			name:  "ort engine threads only",
			start: engineState{engine: ModelEngineORT, threads: DefaultModelEngineThreads},
			next:  engineState{engine: ModelEngineORT, threads: 1},
		},
		{
			name:  "ort to go preference",
			start: engineState{engine: ModelEngineORT, threads: MaxModelEngineThreads},
			next:  engineState{engine: ModelEngineGo, threads: DefaultModelEngineThreads},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
			svc, err := NewService(ctx, repo, ServiceDeps{MemoryLimits: testMemoryLimits(nil)})
			if err != nil {
				t.Fatalf("new service: %v", err)
			}
			t.Cleanup(func() { _ = svc.Close(ctx) })

			// Enable Guard at the repository boundary so the test needs no
			// detector artifact. The following save changes only engine fields.
			snap := repo.Inspect()
			selected := snap.Settings
			selected.Enabled = true
			selected.ModelEnabled = true
			selected.ModelID = ModelAstrLinkGuard
			selected.ModelEngine = tc.start.engine
			selected.ModelEngineThreads = tc.start.threads
			snap, err = repo.Update(ctx, UpdateRequest{BaseRevision: snap.Revision, Settings: selected})
			if err != nil {
				t.Fatalf("enable guard: %s", codeOf(err))
			}

			frozen := svc.Freeze()
			epoch := frozen.DetectorEpoch()
			if epoch == 0 {
				t.Fatal("frozen policy carries no detector epoch")
			}

			next := snap.Settings
			next.ModelEngine = tc.next.engine
			next.ModelEngineThreads = tc.next.threads
			saved, err := repo.Update(ctx, UpdateRequest{BaseRevision: snap.Revision, Settings: next})
			if err != nil {
				t.Fatalf("engine-only save: %s", codeOf(err))
			}
			if got := repo.DetectorEpoch(); got != epoch {
				t.Fatalf("engine-only save advanced detector epoch from %d to %d", epoch, got)
			}
			if err := svc.CheckDetectorEpoch(frozen); err != nil {
				t.Fatalf("engine-only save fenced frozen request: %s", codeOf(err))
			}
			fresh := svc.Freeze()
			if got := fresh.DetectorEpoch(); got != epoch {
				t.Fatalf("new freeze epoch = %d, want %d", got, epoch)
			}
			if got := fresh.ModelEngine(); got != tc.next.engine {
				t.Fatalf("new freeze engine = %q, want %q", got, tc.next.engine)
			}
			if got := fresh.ModelEngineThreads(); got != tc.next.threads {
				t.Fatalf("new freeze threads = %d, want %d", got, tc.next.threads)
			}

			// A model change is still a detector-selection change and fences the
			// policy frozen before it.
			switched := saved.Settings
			switched.ModelID = ModelPrivacyFilter
			if _, err := repo.Update(ctx, UpdateRequest{BaseRevision: saved.Revision, Settings: switched}); err != nil {
				t.Fatalf("model switch: %s", codeOf(err))
			}
			if got := repo.DetectorEpoch(); got == epoch {
				t.Fatalf("model switch did not advance detector epoch %d", epoch)
			}
			if err := svc.CheckDetectorEpoch(frozen); StatusCode(err) != 504 {
				t.Fatalf("model switch did not fence frozen request: err=%v", err)
			}
		})
	}
}
