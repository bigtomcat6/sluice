package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// createMigrationSelectionFixture builds a real schema at exactly version. It
// then reopens the database in WAL mode so a latest committed selection can be
// proven to live only in the WAL sidecar.
func createMigrationSelectionFixture(t *testing.T, path string, version int64) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db}
	for v := int64(1); v <= version; v++ {
		m, ok := migrationByVersion(v)
		if !ok {
			db.Close()
			t.Fatalf("migration %d is not registered", v)
		}
		if err := s.applyMigration(context.Background(), m); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	wal, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		t.Fatal(err)
	}
	wal.SetMaxOpenConns(1)
	wal.SetMaxIdleConns(1)
	if err := wal.Ping(); err != nil {
		wal.Close()
		t.Fatal(err)
	}
	return wal
}

// seedMigrationSelection checkpoints one selection into the main file, then
// updates it so the latest committed value exists only in the WAL.
func seedMigrationSelection(t *testing.T, path string, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	s := &Store{db: db}
	if err := s.PutEndpointSelection(ctx, EndpointSelection{EndpointID: "deepseek", ProviderID: "main-provider", Generation: 1, SelectedAtMS: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutEndpointSelection(ctx, EndpointSelection{EndpointID: "other", ProviderID: "other-provider", Generation: 1, SelectedAtMS: 1000}); err != nil {
		t.Fatal(err)
	}
	var busy, log, checkpointed int
	if err := db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &log, &checkpointed); err != nil || busy != 0 {
		t.Fatalf("fixture checkpoint: busy=%d log=%d done=%d err=%v", busy, log, checkpointed, err)
	}
	if err := s.PutEndpointSelection(ctx, EndpointSelection{EndpointID: "deepseek", ProviderID: "wal-latest", Generation: 2, SelectedAtMS: 2000}); err != nil {
		t.Fatal(err)
	}
	requireLiveWAL(t, path)
	if bytes.Contains(readFileBytes(t, path), []byte("wal-latest")) {
		t.Fatal("fixture did not keep the latest selection out of the main file")
	}
	if !bytes.Contains(readFileBytes(t, path+"-wal"), []byte("wal-latest")) {
		t.Fatal("fixture did not commit the latest selection to WAL")
	}
}

func closeMigrationSelectionFixture(t *testing.T, path string, db *sql.DB) {
	t.Helper()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

type migrationSourceFile struct {
	exists bool
	info   os.FileInfo
	digest [32]byte
}

func takeMigrationSourceSnapshot(t *testing.T, path string) [len(preflightSuffixes)]migrationSourceFile {
	t.Helper()
	var out [len(preflightSuffixes)]migrationSourceFile
	for i, suffix := range preflightSuffixes {
		src := path + suffix
		info, err := os.Stat(src)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		digest, err := fileDigest(src)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = migrationSourceFile{exists: true, info: info, digest: digest}
	}
	return out
}

func requireMigrationSourceUnchanged(t *testing.T, before [len(preflightSuffixes)]migrationSourceFile, path string) {
	t.Helper()
	after := takeMigrationSourceSnapshot(t, path)
	for i, suffix := range preflightSuffixes {
		name := "router.db" + suffix
		if before[i].exists != after[i].exists {
			t.Fatalf("%s presence changed", name)
		}
		if !before[i].exists {
			continue
		}
		if !os.SameFile(before[i].info, after[i].info) {
			t.Fatalf("%s identity changed", name)
		}
		if before[i].info.Mode() != after[i].info.Mode() {
			t.Fatalf("%s permissions changed: %v -> %v", name, before[i].info.Mode(), after[i].info.Mode())
		}
		if before[i].info.Size() != after[i].info.Size() || !before[i].info.ModTime().Equal(after[i].info.ModTime()) {
			t.Fatalf("%s size or mtime changed", name)
		}
		if before[i].digest != after[i].digest {
			t.Fatalf("%s content changed", name)
		}
	}
}

func requireMigrationSelectionFailure(t *testing.T, got map[string]EndpointSelection, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected a fail-closed error")
	}
	if got != nil {
		t.Fatalf("failure returned a usable selection map: %v", got)
	}
}

func TestMigrationSelectionSnapshotVersions(t *testing.T) {
	for version := int64(1); version <= latestVersion(); version++ {
		t.Run(fmt.Sprintf("schema_%03d", version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			db := createMigrationSelectionFixture(t, path, version)
			defer db.Close()
			seedMigrationSelection(t, path, db)
			// Historical SQLite files may be group/world readable. The migration
			// reader must preserve, not "repair", those permissions.
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path+"-wal", 0o644); err != nil {
				t.Fatal(err)
			}
			before := takeMigrationSourceSnapshot(t, path)

			got, err := ReadEndpointSelectionsForMigration(context.Background(), path, []string{"deepseek", "missing"})
			if err != nil {
				t.Fatalf("read migration selections: %v", err)
			}
			want := EndpointSelection{EndpointID: "deepseek", ProviderID: "wal-latest", Generation: 2, SelectedAtMS: 2000}
			if len(got) != 1 || got["deepseek"] != want {
				t.Fatalf("selections = %+v, want only %+v", got, want)
			}
			requireMigrationSourceUnchanged(t, before, path)
		})
	}

	t.Run("empty_schema_zero", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		before := takeMigrationSourceSnapshot(t, path)
		got, err := ReadEndpointSelectionsForMigration(context.Background(), path, []string{"deepseek"})
		if err != nil {
			t.Fatalf("read empty database: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("empty database selections = %+v, want none", got)
		}
		requireMigrationSourceUnchanged(t, before, path)
	})

	t.Run("missing_database_without_sidecars", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "router.db")
		got, err := ReadEndpointSelectionsForMigration(context.Background(), path, []string{"deepseek"})
		if err != nil {
			t.Fatalf("read missing database: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("missing database selections = %+v, want none", got)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("missing-database read left files or failed: %v, %v", entries, err)
		}
	})
}

func TestMigrationSelectionSnapshotFailClosed(t *testing.T) {
	t.Run("too_new", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		db := createMigrationSelectionFixture(t, path, latestVersion())
		defer db.Close()
		seedMigrationSelection(t, path, db)
		if _, err := db.Exec(`INSERT INTO schema_migrations(version,applied_at_ms,checksum) VALUES(?,0,printf('%064d',0))`, latestVersion()+1); err != nil {
			t.Fatal(err)
		}
		before := takeMigrationSourceSnapshot(t, path)
		got, err := ReadEndpointSelectionsForMigration(context.Background(), path, []string{"deepseek"})
		requireMigrationSelectionFailure(t, got, err)
		requireCode(t, err, CodeSchemaTooNew)
		requireMigrationSourceUnchanged(t, before, path)
	})

	t.Run("corrupt_database", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		garbage := bytes.Repeat([]byte("x"), 512)
		if err := os.WriteFile(path, garbage, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ReadEndpointSelectionsForMigration(context.Background(), path, []string{"deepseek"})
		requireMigrationSelectionFailure(t, got, err)
		var se *Error
		if !errors.As(err, &se) || (se.Code != CodeNotADatabase && se.Code != CodeSchemaMalformed) {
			t.Fatalf("corrupt database error = %v", err)
		}
		if !bytes.Equal(garbage, readFileBytes(t, path)) {
			t.Fatal("corrupt source bytes changed")
		}
	})

	t.Run("missing_table", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		db := createMigrationSelectionFixture(t, path, 2)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		mutate, err := sql.Open("sqlite", migrationDSN(path))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mutate.Exec(`DROP TABLE endpoint_selection`); err != nil {
			mutate.Close()
			t.Fatal(err)
		}
		if err := mutate.Close(); err != nil {
			t.Fatal(err)
		}
		before := takeMigrationSourceSnapshot(t, path)
		got, err := ReadEndpointSelectionsForMigration(context.Background(), path, []string{"deepseek"})
		requireMigrationSelectionFailure(t, got, err)
		requireCode(t, err, CodeSchemaMalformed)
		requireMigrationSourceUnchanged(t, before, path)
	})

	t.Run("missing_ledger", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		db := createMigrationSelectionFixture(t, path, 2)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		mutate, err := sql.Open("sqlite", migrationDSN(path))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mutate.Exec(`DROP TABLE schema_migrations`); err != nil {
			mutate.Close()
			t.Fatal(err)
		}
		if err := mutate.Close(); err != nil {
			t.Fatal(err)
		}
		before := takeMigrationSourceSnapshot(t, path)
		got, err := ReadEndpointSelectionsForMigration(context.Background(), path, []string{"deepseek"})
		requireMigrationSelectionFailure(t, got, err)
		requireCode(t, err, CodeSchemaMalformed)
		requireMigrationSourceUnchanged(t, before, path)
	})

	t.Run("illegal_row", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		db := createMigrationSelectionFixture(t, path, 1)
		seedMigrationSelection(t, path, db)
		closeMigrationSelectionFixture(t, path, db)
		corruptHotRow(t, path, struct{ table, set string }{"endpoint_selection", "generation=0"})
		before := takeMigrationSourceSnapshot(t, path)
		got, err := ReadEndpointSelectionsForMigration(context.Background(), path, []string{"deepseek"})
		requireMigrationSelectionFailure(t, got, err)
		requireCode(t, err, CodeSchemaMalformed)
		requireMigrationSourceUnchanged(t, before, path)
	})

	t.Run("missing_database_with_sidecar", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "router.db")
		sidecar := path + "-wal"
		if err := os.WriteFile(sidecar, []byte("synthetic sidecar"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := takeMigrationSourceSnapshot(t, path)
		got, err := ReadEndpointSelectionsForMigration(context.Background(), path, []string{"deepseek"})
		requireMigrationSelectionFailure(t, got, err)
		requireCode(t, err, CodeOpenFailed)
		requireMigrationSourceUnchanged(t, before, path)
	})

	t.Run("cancelled_before_copy", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		db := createMigrationSelectionFixture(t, path, 1)
		defer db.Close()
		seedMigrationSelection(t, path, db)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, err := ReadEndpointSelectionsForMigration(ctx, path, []string{"deepseek"})
		requireMigrationSelectionFailure(t, got, err)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled read error = %v", err)
		}
	})

	t.Run("cancelled_during_copy", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		db := createMigrationSelectionFixture(t, path, 1)
		defer db.Close()
		seedMigrationSelection(t, path, db)
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		t.Setenv("TMP", tmp)
		t.Setenv("TEMP", tmp)
		ctx, cancel := context.WithCancel(context.Background())
		copies := 0
		got, err := readEndpointSelectionsForMigration(ctx, path, []string{"deepseek"},
			func(src, dst string) error {
				copies++
				if copies == 1 {
					cancel()
				}
				return copyFileContext(ctx, src, dst)
			},
			func(db *sql.DB) error { return db.Close() },
			func(cleanup func() error) error { return cleanup() })
		requireMigrationSelectionFailure(t, got, err)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled copy error = %v", err)
		}
		entries, err := os.ReadDir(tmp)
		if err != nil || len(entries) != 0 {
			t.Fatalf("cancelled copy left snapshots: %v, %v", entries, err)
		}
	})

	t.Run("continuous_unstable_snapshot", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		db := createMigrationSelectionFixture(t, path, 1)
		seedMigrationSelection(t, path, db)
		closeMigrationSelectionFixture(t, path, db)
		mainBefore := readFileBytes(t, path)
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		t.Setenv("TMP", tmp)
		t.Setenv("TEMP", tmp)
		mainCopies := 0
		got, err := readEndpointSelectionsForMigration(context.Background(), path, []string{"deepseek"},
			func(src, dst string) error {
				if src == path {
					mainCopies++
					wal := path + "-wal"
					if mainCopies%2 == 1 {
						if err := os.WriteFile(wal, []byte("synthetic churn"), 0o600); err != nil {
							t.Fatal(err)
						}
					} else if err := os.Remove(wal); err != nil {
						t.Fatal(err)
					}
				}
				return copyFile(src, dst)
			},
			func(db *sql.DB) error { return db.Close() },
			func(cleanup func() error) error { return cleanup() })
		requireMigrationSelectionFailure(t, got, err)
		requireCode(t, err, CodeOpenFailed)
		if !strings.Contains(err.Error(), "could not stabilize") || mainCopies < 2 || mainCopies > maxPreflightSnapshotAttempts {
			t.Fatalf("unbounded or not fail-closed: %v after %d main copies", err, mainCopies)
		}
		if !bytes.Equal(mainBefore, readFileBytes(t, path)) {
			t.Fatal("churning read modified the source main database")
		}
		entries, err := os.ReadDir(tmp)
		if err != nil || len(entries) != 0 {
			t.Fatalf("unstable snapshot left temp workspaces: %v, %v", entries, err)
		}
	})

	t.Run("close_failure", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		db := createMigrationSelectionFixture(t, path, 1)
		seedMigrationSelection(t, path, db)
		closeMigrationSelectionFixture(t, path, db)
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		t.Setenv("TMP", tmp)
		t.Setenv("TEMP", tmp)
		closeErr := errors.New("synthetic close failure")
		got, err := readEndpointSelectionsForMigration(context.Background(), path, []string{"deepseek"},
			func(src, dst string) error { return copyFile(src, dst) },
			func(db *sql.DB) error {
				_ = db.Close()
				return closeErr
			},
			func(cleanup func() error) error { return cleanup() })
		requireMigrationSelectionFailure(t, got, err)
		requireCode(t, err, CodeOpenFailed)
		if !strings.Contains(err.Error(), "close") {
			t.Fatalf("close failure was not surfaced: %v", err)
		}
		entries, err := os.ReadDir(tmp)
		if err != nil || len(entries) != 0 {
			t.Fatalf("close failure left temp workspaces: %v, %v", entries, err)
		}
	})

	t.Run("cleanup_failure", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		db := createMigrationSelectionFixture(t, path, 1)
		seedMigrationSelection(t, path, db)
		closeMigrationSelectionFixture(t, path, db)
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		t.Setenv("TMP", tmp)
		t.Setenv("TEMP", tmp)
		cleanupErr := errors.New("synthetic cleanup failure")
		got, err := readEndpointSelectionsForMigration(context.Background(), path, []string{"deepseek"},
			func(src, dst string) error { return copyFile(src, dst) },
			func(db *sql.DB) error { return db.Close() },
			func(cleanup func() error) error {
				if err := cleanup(); err != nil {
					return err
				}
				return cleanupErr
			})
		requireMigrationSelectionFailure(t, got, err)
		requireCode(t, err, CodeOpenFailed)
		if !strings.Contains(err.Error(), "cleanup") {
			t.Fatalf("cleanup failure was not surfaced: %v", err)
		}
		entries, err := os.ReadDir(tmp)
		if err != nil || len(entries) != 0 {
			t.Fatalf("cleanup failure left temp workspaces: %v, %v", entries, err)
		}
	})
}
