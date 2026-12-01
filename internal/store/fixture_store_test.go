package store

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// Store tests need a real migrated database: applying the migrations through
// the production owner costs more than most test bodies. One blank migrated
// image is therefore built per test process and copied for each test that only
// needs an initialized database. Every test still gets its own private file on
// disk; no handle, lock, WAL or temporary directory is shared.
//
// The seed is a real Open (real migrations and validation), fully closed so the
// WAL is checkpointed into the main file, and only the closed main image is
// copied. The copy is opened through the production Open path. An existing
// database is never overwritten: reopen, upgrade, migration, tamper,
// permission, preflight and byte-preservation tests keep using openRawTestStore
// (or Open directly) so they observe the real behavior for the file they built.
var (
	fixtureSeedRoot string
	fixtureSeedOnce sync.Once
	fixtureSeedDir  string
	fixtureSeedPath string
	fixtureSeedErr  error
)

// TestMain captures the temporary root before any test can redirect TMPDIR or
// change the working directory, and removes the seed directory after the run
// even when building it failed. The seed itself is built lazily on first
// fixture use, so tests that never need a database (-test.list, SQLite-free
// rejection cases) do not depend on a usable temporary directory.
func TestMain(m *testing.M) {
	// Capture the root before any test can redirect TMPDIR or chdir.
	fixtureSeedRoot = os.TempDir()
	if abs, err := filepath.Abs(fixtureSeedRoot); err == nil {
		fixtureSeedRoot = abs
	}
	code := m.Run()
	cleanupFixtureStore()
	os.Exit(code)
}

func fixtureSeed() (string, error) {
	fixtureSeedOnce.Do(func() {
		dir, err := os.MkdirTemp(fixtureSeedRoot, "sluice-test-fixture-")
		if err != nil {
			fixtureSeedErr = err
			return
		}
		fixtureSeedDir = dir
		seed := filepath.Join(dir, "seed.db")
		st, err := Open(seed)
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

// openTestStore returns a store on its own copy of the migrated seed image when
// path does not exist yet. Reopening an existing path stays on the production
// Open path; the copy helper never replaces a database a test already built.
func openTestStore(t *testing.T, path string) *Store {
	t.Helper()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		seed, err := fixtureSeed()
		if err != nil {
			t.Fatal(err)
		}
		if err := copyFixtureSeed(seed, path); err != nil {
			t.Fatal(err)
		}
	}
	return openRawTestStore(t, path)
}

// openRawTestStore always creates or opens path through the production Open
// path. Tests that own migration, upgrade, tamper, permission, preflight, WAL
// or byte/durability behavior use it instead of the seed copy.
func openRawTestStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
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
