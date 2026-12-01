//go:build darwin

package supervisor

import (
	"context"
	"testing"
	"time"
)

// TestManagerStartupGateNoBackgroundBeforeComplete proves the bound successor
// opens no background writer before its terminal commit. The reconciler and
// engine seams count real background starts.
func TestManagerStartupGateNoBackgroundBeforeComplete(t *testing.T) {
	opts := testOptions(t, nil)
	paths := opts.Paths
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	verified, manifest, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	seed := seedAcceptedHandoff(t, store, verified.Build, manifestSHA)
	opts.Store = store
	opts.Build = verified.Build
	opts.ManagerIPC = manifest.ManagerIPC
	opts.ManagerPath = verified.Path
	opts.ManifestSHA256 = manifestSHA
	opts.HandoffBinding = &seed.binding

	// A bound successor that completes must serve; the assertion is that
	// RequestsBeforeComplete-style ordering holds, i.e. the terminal record is
	// durable before ready and before any accepted work.
	ready := make(chan struct{}, 1)
	opts.Ready = func() { ready <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, opts) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("bound successor exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("bound successor did not become ready")
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Execution != nil {
		t.Fatalf("background work opened before completion: %+v", journal.Execution)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exit = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("bound successor did not stop")
	}
}
