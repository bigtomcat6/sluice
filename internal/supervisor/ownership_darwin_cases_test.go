//go:build darwin

package supervisor

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestOwnedTeardownCoversSuccessorBeforeFinalStop(t *testing.T) {
	opts := testOptions(t, nil)
	// Independent outer ownership survives the inner assertion/return boundary.
	t.Cleanup(func() { cleanupTestHost(t, opts.Host) })
	root := opts.Paths.Root
	var successor ChildIdentity
	t.Run("return before final Stop", func(inner *testing.T) {
		server, _ := newTestServer(inner, opts)
		first, err := opts.Host.Start(context.Background(), helperCoreSpec(inner, filepath.Join(root, "a"), true))
		if err != nil {
			inner.Fatal(err)
		}
		cleanupTestOwnedPID(inner, int(first.PID))
		successor, err = opts.Host.Start(context.Background(), helperCoreSpec(inner, filepath.Join(root, "b"), true))
		if err != nil {
			inner.Fatal(err)
		}
		_ = server // deliberately return at the same boundary as an early assertion failure
	})
	observation, err := opts.Host.Observe(context.Background())
	if err != nil || observation.State == ObservationRunning {
		t.Fatalf("successor %d survived inner test cleanup: %+v %v", successor.PID, observation, err)
	}
}

func TestOwnedIdentityChangeRefusesTeardownAndPreservesRoot(t *testing.T) {
	opts := testOptions(t, nil)
	t.Cleanup(func() { cleanupTestHost(t, opts.Host) })
	root := ownedTestRoot(t, "identity-")
	child, err := opts.Host.Start(context.Background(), helperCoreSpec(t, filepath.Join(root, "heartbeat"), true))
	if err != nil {
		t.Fatal(err)
	}
	testChildren.Lock()
	var captured *testChildRecord
	for _, r := range testChildren.records {
		if r.PID == int(child.PID) && r.host == opts.Host {
			captured = r
		}
	}
	testChildren.Unlock()
	if captured == nil {
		t.Fatal("creation record missing before failure step")
	}
	changed := *captured
	changed.Start += "-changed"
	if err := stopTestChild(&changed); err == nil {
		t.Fatal("changed identity authorized teardown")
	}
	if observed, err := opts.Host.Observe(context.Background()); err != nil || observed.State != ObservationRunning {
		t.Fatal("identity refusal signalled owned child")
	}
	if _, err := os.Lstat(root); err != nil {
		t.Fatal("identity refusal removed case root")
	}
}
