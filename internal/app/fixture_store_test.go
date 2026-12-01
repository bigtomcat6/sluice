package app

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"sluice/internal/store"
)

// App tests need a real migrated database, not a synthetic schema. Applying the
// migrations through the production owner costs more than the test body itself,
// so one blank migrated image is built per test process and each test still
// gets its own private file on disk.
//
// The seed is created by a real store.Open (real migrations, real validation),
// fully closed so the WAL is checkpointed into the main file, and only the
// closed main image is copied. A test never shares a live handle, lock, WAL or
// temporary directory with another test. Tests that exercise reopening,
// migration, upgrade, permission or otherwise contract-specific database
// behavior keep using store.Open directly.
var (
	fixtureSeedOnce sync.Once
	fixtureSeedDir  string
	fixtureSeedPath string
	fixtureSeedErr  error
)

func fixtureSeed() (string, error) {
	fixtureSeedOnce.Do(func() {
		dir, err := os.MkdirTemp("", "sluice-test-fixture-")
		if err != nil {
			fixtureSeedErr = err
			return
		}
		fixtureSeedDir = dir
		seed := filepath.Join(dir, "seed.db")
		st, err := store.Open(seed)
		if err != nil {
			fixtureSeedErr = fmt.Errorf("seed database: %w", err)
			return
		}
		if err := st.Close(); err != nil {
			fixtureSeedErr = fmt.Errorf("close seed database: %w", err)
			return
		}
		// Closing the last connection checkpoints the WAL. Refuse a seed whose
		// sidecars still hold content, then drop the empty sidecars so the copy
		// is exactly the closed main image.
		for _, suffix := range []string{"-wal", "-journal"} {
			if info, err := os.Stat(seed + suffix); err == nil && info.Size() != 0 {
				fixtureSeedErr = fmt.Errorf("seed sidecar %s is not checkpointed", suffix)
				return
			}
		}
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if err := os.Remove(seed + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				fixtureSeedErr = err
				return
			}
		}
		fixtureSeedPath = seed
	})
	if fixtureSeedErr != nil {
		return "", fixtureSeedErr
	}
	return fixtureSeedPath, nil
}

func openFixtureStore(t testing.TB, path string) (*store.Store, error) {
	t.Helper()
	seed, err := fixtureSeed()
	if err != nil {
		return nil, err
	}
	if err := copyFixtureSeed(seed, path); err != nil {
		return nil, err
	}
	return store.Open(path)
}

func copyFixtureSeed(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

// cleanupFixtureStore removes the process seed directory. It runs after the
// test binary finishes so a failing test never removes the seed under another
// running test.
func cleanupFixtureStore() {
	if fixtureSeedDir == "" {
		return
	}
	_ = os.RemoveAll(fixtureSeedDir)
	fixtureSeedDir = ""
}
