//go:build unix

package supervisor

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain completes the ownership harness that the in-process seams assume.
// Runtime-observation receipts name their launching process, and helper
// children self-acknowledge through SUPERVISOR_TEST_OWNERSHIP_DIR at process
// start; a go test binary is exec'd by the toolchain without that environment,
// so the outer process cannot have taken the init() seam. TestMain registers
// this process itself and publishes the default ownership ledger that every
// test's helper children inherit.
func TestMain(m *testing.M) {
	// Helper children run this same binary: they inherit the outer ledger and
	// must not re-root it, or their records would land in a directory the
	// helper deletes on exit. The init() seam already self-acknowledges them.
	if os.Getenv("SUPERVISOR_HELPER_MODE") != "" || os.Getenv("SUPERVISOR_TEST_OWNERSHIP_DIR") != "" {
		os.Exit(m.Run())
	}
	root, rootErr := os.MkdirTemp("", "supervisor-test-root-")
	if rootErr == nil {
		ledger := filepath.Join(root, "ownership")
		if os.MkdirAll(ledger, 0o700) == nil && os.Setenv("SUPERVISOR_TEST_OWNERSHIP_DIR", ledger) == nil {
			if executable, exeErr := os.Executable(); exeErr == nil {
				if self, _ := os.FindProcess(os.Getpid()); self != nil {
					// The same self-acknowledgment the init() seam runs for
					// helper children, now for the outer test process.
					if snapshot, obsErr := observedTestChild(self, os.Getppid(), executable, root, nil, false); obsErr == nil {
						if snapshot.PPID == 1 {
							_ = writeTestOwnership("snapshot", snapshot)
						} else {
							_ = publishTestCreation(snapshot)
						}
					}
				}
			}
		}
	}
	code := m.Run()
	if rootErr == nil {
		os.RemoveAll(root)
	}
	os.Exit(code)
}
