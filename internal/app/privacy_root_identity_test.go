package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/platform"
	"sluice/internal/privacy"
)

func TestPrivacyRootAbsoluteIdentity(t *testing.T) {
	for _, relative := range []string{"state", filepath.Join("application", "state")} {
		t.Run(relative, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal("canonical container fixture")
			}
			container, err := os.OpenRoot(base)
			if err != nil {
				t.Fatal("container fixture")
			}
			defer container.Close()
			state := filepath.Join(base, relative)
			for range 2 {
				anchor, err := provisionPrivacyInContainer(container, state)
				if err != nil || anchor == nil {
					t.Fatal("private application root provisioning failed")
				}
				repo, err := privacy.OpenRepository(state, privacy.RepositoryOptions{DurableAncestor: anchor})
				_ = anchor.Close()
				if err != nil || repo == nil {
					t.Fatal("repository open failed")
				}
				if !repo.Inspect().Available {
					_ = repo.Close()
					t.Fatal("provisioned root could not authorize the private repository")
				}
				key, err := repo.DeriveKey("cache")
				if err != nil || len(key) == 0 {
					_ = repo.Close()
					t.Fatal("repository lost its independent root identity")
				}
				clear(key)
				if err := repo.Close(); err != nil {
					t.Fatal("repository close failed")
				}
			}
			if _, err := container.Stat("."); err != nil {
				t.Fatal("borrowed container was closed")
			}
			if _, err := container.Stat(filepath.Join(relative, "privacy.json")); err != nil {
				t.Fatal("private settings were not published below the container")
			}
		})
	}
}

func TestPrivacyRootHostChainIdentity(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal("canonical home fixture")
	}
	rel := filepath.Join("Library", "Application Support")
	if err := os.MkdirAll(filepath.Join(base, rel), 0700); err != nil {
		t.Fatal("host container fixture")
	}
	home, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal("home fixture")
	}
	defer home.Close()
	container, err := openAbsolutePrivacyRoot(home, rel)
	if err != nil {
		t.Fatal("host container identity")
	}
	defer container.Close()
	state := filepath.Join(base, rel, platform.AppDirNameDarwin, "state")
	anchor, err := provisionPrivacyInContainer(container, state)
	if err != nil {
		t.Fatal("host application identity")
	}
	defer anchor.Close()
	repo, err := privacy.OpenRepository(state, privacy.RepositoryOptions{DurableAncestor: anchor})
	if err != nil || repo == nil {
		t.Fatal("host repository open")
	}
	defer repo.Close()
	if !repo.Inspect().Available {
		t.Fatal("host root chain could not authorize the private repository")
	}
}

func TestPrivacyRootAnchoredReopen(t *testing.T) {
	const secret = "SYNTHETIC_ROOT_SECRET_68ea"
	for _, mode := range []string{"replaced", "escape"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			containerPath := filepath.Join(base, secret)
			if err := os.MkdirAll(filepath.Join(containerPath, "application"), 0700); err != nil {
				t.Fatal("container fixture")
			}
			container, err := os.OpenRoot(containerPath)
			if err != nil {
				t.Fatal("container pin")
			}
			defer container.Close()
			outside := t.TempDir()
			if mode == "replaced" {
				if os.Rename(containerPath, containerPath+"-moved") != nil || os.MkdirAll(filepath.Join(containerPath, "application"), 0700) != nil {
					t.Fatal("replacement fixture")
				}
			} else {
				if os.Remove(filepath.Join(containerPath, "application")) != nil || os.Symlink(outside, filepath.Join(containerPath, "application")) != nil {
					t.Fatal("escape fixture")
				}
			}
			root, err := openAbsolutePrivacyRoot(container, "application")
			if root != nil {
				_ = root.Close()
				t.Fatal("unconfined or mismatched root accepted")
			}
			var privacyErr *privacy.Error
			if !errors.As(err, &privacyErr) || privacyErr.Code != privacy.CodeConfigurationUnavailable || strings.Contains(err.Error(), secret) {
				t.Fatal("root failure was not fail-closed and sanitized")
			}
			entries, err := os.ReadDir(outside)
			if err != nil || len(entries) != 0 {
				t.Fatal("outside directory was modified")
			}
		})
	}
}
