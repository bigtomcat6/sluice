package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func requireLiveWAL(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Fatalf("expected committed WAL: %v", err)
	}
}

// Checkpoint only the private SQLite fixture, then simulate SQLite removing
// its sidecar after the last connection closes (which varies by platform).
func checkpointAndRemoveFixtureWAL(t *testing.T, s *Store, path string) {
	t.Helper()
	var busy, log, checkpointed int
	if err := s.db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &log, &checkpointed); err != nil || busy != 0 {
		t.Fatalf("fixture checkpoint: busy=%d, error=%v", busy, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path + "-wal"); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestPreflightRetriesWhenWALDisappearsBetweenDiscoveryAndCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openRawTestStore(t, path)
	if err := s.StartTurn(context.Background(), fixtureStart("persisted", "session", fixtureTargetGo)); err != nil {
		t.Fatal(err)
	}
	requireLiveWAL(t, path)
	mainCopies := 0
	walCopies := 0
	err := preflightWithCopy(path, func(src, dst string) error {
		if src == path {
			mainCopies++
		}
		if src == path+"-wal" {
			walCopies++
			if walCopies == 1 {
				checkpointAndRemoveFixtureWAL(t, s, path)
				if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("checkpoint did not remove WAL: %v", err)
				}
			}
		}
		return copyFile(src, dst)
	})
	if err != nil || mainCopies < 2 || walCopies != 1 {
		t.Fatalf("preflight = %v, main copies = %d, WAL copies = %d; want whole-snapshot retry", err, mainCopies, walCopies)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := loadTestRequest(reopened, "persisted"); err != nil {
		t.Fatalf("checkpointed request lost: %v", err)
	}
}

func TestPreflightRejectsStaleMainWhenCheckpointOccursAfterMainCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openRawTestStore(t, path)
	if _, err := s.db.Exec(`UPDATE schema_migrations SET version = 999 WHERE version=(SELECT MAX(version) FROM schema_migrations)`); err != nil {
		t.Fatal(err)
	}
	requireLiveWAL(t, path)
	mainCopies := 0
	err := preflightWithCopy(path, func(src, dst string) error {
		if err := copyFile(src, dst); err != nil {
			return err
		}
		if src == path {
			mainCopies++
			if mainCopies == 1 {
				checkpointAndRemoveFixtureWAL(t, s, path)
				if _, err := os.Stat(path + "-wal"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("checkpoint did not remove WAL: %v", err)
				}
			}
		}
		return nil
	})
	requireCode(t, err, CodeSchemaTooNew)
	if mainCopies < 2 {
		t.Fatalf("preflight copied main %d time(s), accepted stale snapshot", mainCopies)
	}
	before := snapshotDB(t, path)
	_, err = Open(path)
	requireCode(t, err, CodeSchemaTooNew)
	requireSameSnapshot(t, before, snapshotDB(t, path))
}

func TestPreflightRetriesWhenSidecarAppearsDuringSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openRawTestStore(t, path)
	checkpointAndRemoveFixtureWAL(t, s, path)
	if _, err := os.Stat(path + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WAL existed before acquisition: %v", err)
	}
	mainCopies := 0
	var writer *sql.DB
	err := preflightWithCopy(path, func(src, dst string) error {
		if err := copyFile(src, dst); err != nil {
			return err
		}
		if src == path {
			mainCopies++
			if mainCopies == 1 {
				var err error
				writer, err = sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := writer.Exec(`UPDATE schema_migrations SET version = 999 WHERE version=(SELECT MAX(version) FROM schema_migrations)`); err != nil {
					t.Fatal(err)
				}
				requireLiveWAL(t, path)
			}
		}
		return nil
	})
	if writer != nil {
		defer writer.Close()
	}
	requireCode(t, err, CodeSchemaTooNew)
	if mainCopies < 2 {
		t.Fatalf("preflight copied main %d time(s), did not discard changed file set", mainCopies)
	}
}

func TestPreflightFailsClosedUnderContinuousSnapshotChurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openRawTestStore(t, path)
	checkpointAndRemoveFixtureWAL(t, s, path)
	mainBefore := readFileBytes(t, path)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	if got := os.TempDir(); got != tmp {
		t.Fatalf("test does not control temp directory: got %q, want %q", got, tmp)
	}
	mainCopies := 0
	err := preflightWithCopy(path, func(src, dst string) error {
		if err := copyFile(src, dst); err != nil {
			return err
		}
		if src == path {
			mainCopies++
			wal := path + "-wal"
			if mainCopies%2 == 0 {
				if err := os.Remove(wal); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(wal, []byte("synthetic churn"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	})
	requireCode(t, err, CodeOpenFailed)
	if !strings.Contains(err.Error(), "preflight snapshot could not stabilize") || mainCopies < 2 || mainCopies > 16 {
		t.Fatalf("unbounded or not fail-closed: %v after %d main copies", err, mainCopies)
	}
	if got := readFileBytes(t, path); !bytes.Equal(got, mainBefore) {
		t.Fatal("preflight modified source main database")
	}
	entries, err := os.ReadDir(tmp)
	if err != nil || len(entries) != 0 {
		t.Fatalf("preflight left temp snapshots: %v, %v", entries, err)
	}
}
