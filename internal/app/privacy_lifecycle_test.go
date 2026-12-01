package app

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"sluice/internal/privacy"
)

// Test-owned containers are the only synthetic provisioning premise.
func testPrivacyRuntime(ctx context.Context, state string) (*privacyRuntime, error) {
	anchor, err := os.OpenRoot(filepath.Dir(state))
	if err != nil {
		return nil, err
	}
	defer anchor.Close()
	return assemblePrivacyRuntime(ctx, state, anchor)
}

func TestPrivacyHalfStartupCleanup(t *testing.T) {
	for _, mode := range []string{"nil_runtime", "partial_error", "nil_service"} {
		t.Run(mode, func(t *testing.T) {
			path, state := prepareTestRouterConfig(t, t.TempDir())
			var owned *privacyRuntime
			listens := 0
			r := &serveRuntime{loaded: hotConfig(t), configPath: path, stateDir: state, stdout: io.Discard, stderr: io.Discard, listen: func(string, string) (net.Listener, error) { listens++; return nil, errors.New("unexpected_listener") }}
			r.newPrivacyRuntime = func(ctx context.Context, state string) (*privacyRuntime, error) {
				if mode == "nil_runtime" {
					return nil, nil
				}
				var err error
				owned, err = testPrivacyRuntime(ctx, state)
				if err != nil {
					return owned, err
				}
				if mode == "partial_error" {
					return owned, errors.New("synthetic_assembly")
				}
				if err := owned.service.Close(context.Background()); err != nil {
					t.Fatal("partial close")
				}
				owned.service = nil
				return owned, nil
			}
			if r.run(context.Background()) != ExitUnavailable || listens != 0 {
				t.Fatal("invalid assembly reached listener")
			}
			if owned != nil {
				if _, err := owned.repo.DeriveKey("cache"); err == nil {
					t.Fatal("partial repository lease leaked")
				}
				if owned.backend.Close(context.Background()) != nil {
					t.Fatal("partial backend join")
				}
			}
		})
	}
}

func TestPrivacyShutdownJoinsAndGUIIndependent(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	ctx, cancel := context.WithCancel(context.Background())
	r, err := testPrivacyRuntime(ctx, state)
	if err != nil || r == nil {
		t.Fatal("runtime assembly")
	}
	// A GUI/client lifetime is not the Core/model lifetime.
	cancel()
	if !r.service.Inspect().Available {
		t.Fatal("GUI cancellation closed Core")
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal("runtime join")
	}
	if r.service.Freeze().Revision() != "" {
		t.Fatal("service admission survived close")
	}
	if _, err := r.repo.DeriveKey("cache"); err == nil {
		t.Fatal("repository lease survived close")
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal("repeat close")
	}
	canceled, stop := context.WithCancel(context.Background())
	stop()
	if value, err := testPrivacyRuntime(canceled, filepath.Join(root, "canceled")); value != nil || err == nil {
		t.Fatal("canceled assembly continued")
	}
}

func TestPrivacyControlledAncestorAndIndependentPin(t *testing.T) {
	root := t.TempDir()
	container, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal("container")
	}
	defer container.Close()
	state := filepath.Join(root, "application", "state")
	anchor, err := provisionPrivacyInContainer(container, state)
	if err != nil || anchor == nil {
		t.Fatal("controlled provisioning")
	}
	repo, err := privacy.OpenRepository(state, privacy.RepositoryOptions{DurableAncestor: anchor})
	_ = anchor.Close()
	if err != nil || !repo.Inspect().Available {
		t.Fatal("independent repository pin")
	}
	if err := os.WriteFile(filepath.Join(state, "privacy.repair"), []byte(`{"version":1,"kind":"settings","created_at":"2026-10-29T00:00:00Z"}`), 0600); err != nil {
		t.Fatal("marker fixture")
	}
	_ = repo.Close()
	// Reopening is conservative even after a successful creation.
	anchor, err = provisionPrivacyInContainer(container, state)
	if err != nil {
		t.Fatal("repeat ancestor")
	}
	repo, err = privacy.OpenRepository(state, privacy.RepositoryOptions{DurableAncestor: anchor})
	_ = anchor.Close()
	if err != nil || repo.Inspect().Available {
		t.Fatal("restart marker admitted")
	}
	_ = repo.Close()
	for _, path := range []string{root, filepath.Dir(root), filepath.Join(root, "..", "outside")} {
		if anchor, err := provisionPrivacyInContainer(container, path); err == nil || anchor != nil {
			t.Fatal("uncontrolled ancestor admitted")
		}
	}
	if err := os.Symlink("application", filepath.Join(root, "link")); err != nil {
		t.Fatal("link fixture")
	}
	if anchor, err := provisionPrivacyInContainer(container, filepath.Join(root, "link", "state")); err == nil || anchor != nil {
		t.Fatal("linked ancestor admitted")
	}
}
