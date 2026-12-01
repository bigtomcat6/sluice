package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"sluice/internal/config"
	"sluice/internal/platform"
	"sluice/internal/session"
	"sluice/internal/store"
)

// createLegacyV1Database writes a genuine version-1 store from the authored 001
// bytes so startup can be observed upgrading it to version 2. It never touches
// real user state.
func createLegacyV1Database(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "store", "migrations", "001_initial.sql"))
	if err != nil {
		t.Fatalf("read authored 001: %v", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(string(raw)); err != nil {
		t.Fatalf("apply authored 001: %v", err)
	}
	sum := sha256.Sum256(raw)
	if _, err := db.Exec(`INSERT INTO schema_migrations(version,applied_at_ms,checksum) VALUES(1,0,?)`, hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("seed version-1 ledger: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO endpoint_selection(endpoint_id,provider_id,generation,selected_at_ms) VALUES('deepseek','a',1,0)`); err != nil {
		t.Fatal(err)
	}
}

func corruptLegacyV1Checksum(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE schema_migrations SET checksum=printf('%064d',0) WHERE version=1`); err != nil {
		t.Fatal(err)
	}
}

func readStoreVersion(path string) (int64, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var v int64
	err = db.QueryRow(`SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&v)
	return v, err
}

func storeVersion(t *testing.T, path string) int64 {
	t.Helper()
	v, err := readStoreVersion(path)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func hasSettingsTable(t *testing.T, path string) bool {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='endpoint_settings'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

type stateImageEntry struct {
	exists bool
	data   []byte
	mode   os.FileMode
}

// stateImage captures the bytes and permission bits of the database and every
// possible sidecar so a refusal can be proven not to mutate, create or chmod
// any of them.
func stateImage(t *testing.T, path string) map[string]stateImageEntry {
	t.Helper()
	out := map[string]stateImageEntry{}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		data, err := os.ReadFile(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			out[suffix] = stateImageEntry{}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		out[suffix] = stateImageEntry{exists: true, data: data, mode: info.Mode()}
	}
	return out
}

// TestMigrationRequiresStateLockBeforeTraffic proves the Core acquires the
// state-directory lock before any preflight/upgrade and becomes ready only
// after the frozen 002 commit. A competing Core neither migrates nor serves,
// and a refused migration never reaches a listener.
func TestMigrationRequiresStateLockBeforeTraffic(t *testing.T) {
	t.Run("competitor_cannot_migrate_or_serve", func(t *testing.T) {
		root := t.TempDir()
		configPath, stateDir := prepareTestRouterConfig(t, root)
		dbPath := filepath.Join(stateDir, platform.DatabaseName)
		createLegacyV1Database(t, dbPath)
		if storeVersion(t, dbPath) != 1 || hasSettingsTable(t, dbPath) {
			t.Fatal("legacy fixture is not version 1")
		}
		cfg, err := loadRoutingConfig(configPath)
		if err != nil {
			t.Fatal(err)
		}
		release, err := platform.AcquireLock(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer release()

		before := stateImage(t, dbPath)
		var stderr bytes.Buffer
		listens := 0
		r := &serveRuntime{loaded: cfg, configPath: configPath, stateDir: stateDir, stdout: io.Discard, stderr: &stderr,
			listen: func(string, string) (net.Listener, error) {
				listens++
				return nil, errors.New("unexpected-listen")
			},
			newRoutingDispatcher: func(config.Loaded, *store.Store, *store.CompletionQueue, []byte, *session.Runtime) (*Dispatcher, error) {
				t.Fatal("competing Core composed a dispatcher")
				return nil, errors.New("unreachable")
			},
		}
		if code := r.run(context.Background()); code != ExitUnavailable || listens != 0 || !strings.Contains(stderr.String(), platform.CodeLocked) {
			t.Fatalf("competing Core not refused: code=%d listens=%d stderr=%q", code, listens, stderr.String())
		}
		if storeVersion(t, dbPath) != 1 || hasSettingsTable(t, dbPath) {
			t.Fatal("competing Core migrated or created the settings table")
		}
		if after := stateImage(t, dbPath); !reflect.DeepEqual(before, after) {
			t.Fatal("competing Core mutated database bytes or permissions")
		}
	})

	t.Run("owner_migrates_before_ready", func(t *testing.T) {
		root := t.TempDir()
		configPath, stateDir := prepareTestRouterConfig(t, root)
		dbPath := filepath.Join(stateDir, platform.DatabaseName)
		createLegacyV1Database(t, dbPath)
		writeConfig(t, configPath, testConfigTOML(freeLoopbackPair(t)))
		cfg, err := loadRoutingConfig(configPath)
		if err != nil {
			t.Fatal(err)
		}

		var stderr bytes.Buffer
		observed := int64(-1)
		bound := make(chan struct{})
		listens := 0
		r := &serveRuntime{loaded: cfg, configPath: configPath, stateDir: stateDir, stdout: io.Discard, stderr: &stderr, grace: time.Second,
			listen: func(network, addr string) (net.Listener, error) {
				ln, err := net.Listen(network, addr)
				listens++
				if listens == 2 {
					close(bound)
				}
				return ln, err
			},
			newRoutingDispatcher: func(actual config.Loaded, st *store.Store, q *store.CompletionQueue, key []byte, runtime *session.Runtime) (*Dispatcher, error) {
				// The store is completely upgraded before composition, so 002 is
				// applied strictly before anyone can become ready.
				if v, err := readStoreVersion(dbPath); err == nil {
					observed = v
				}
				return newRoutingDispatcher(actual, st, q, key, runtime, seams{roundTrip: &recordingTransport{}, resolveCredential: defaultResolver})
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() { done <- r.run(ctx) }()
		select {
		case <-bound:
		case code := <-done:
			t.Fatalf("startup failed before ready: %d %s", code, stderr.String())
		case <-time.After(10 * time.Second):
			t.Fatal("startup never reached ready")
		}
		if observed != 17 || storeVersion(t, dbPath) != 17 || !hasSettingsTable(t, dbPath) {
			t.Fatalf("migrations not committed before ready: observed=%d current=%d settings=%t", observed, storeVersion(t, dbPath), hasSettingsTable(t, dbPath))
		}
		cancel()
		select {
		case code := <-done:
			if code != ExitSuccess {
				t.Fatalf("unclean shutdown: %d %s", code, stderr.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("serve did not shut down")
		}
	})

	t.Run("checksum_preflight_refusal_is_not_ready", func(t *testing.T) {
		root := t.TempDir()
		configPath, stateDir := prepareTestRouterConfig(t, root)
		dbPath := filepath.Join(stateDir, platform.DatabaseName)
		createLegacyV1Database(t, dbPath)
		corruptLegacyV1Checksum(t, dbPath)
		cfg, err := loadRoutingConfig(configPath)
		if err != nil {
			t.Fatal(err)
		}
		before := stateImage(t, dbPath)
		var stderr bytes.Buffer
		listens := 0
		r := &serveRuntime{loaded: cfg, configPath: configPath, stateDir: stateDir, stdout: io.Discard, stderr: &stderr,
			listen: func(string, string) (net.Listener, error) {
				listens++
				return nil, errors.New("unexpected-listen")
			},
			newRoutingDispatcher: func(config.Loaded, *store.Store, *store.CompletionQueue, []byte, *session.Runtime) (*Dispatcher, error) {
				t.Fatal("composed after a refused migration")
				return nil, errors.New("unreachable")
			},
		}
		if code := r.run(context.Background()); code != ExitUnavailable || listens != 0 {
			t.Fatalf("refused migration reached a listener: code=%d listens=%d stderr=%q", code, listens, stderr.String())
		}
		if storeVersion(t, dbPath) != 1 || hasSettingsTable(t, dbPath) {
			t.Fatal("refused migration mutated the store")
		}
		if after := stateImage(t, dbPath); !reflect.DeepEqual(before, after) {
			t.Fatal("checksum refusal mutated database bytes or permissions")
		}
	})

	// known_migration_failure_is_not_ready exercises the store-open boundary
	// directly. It is an integration-boundary injection (a real *store.Error with
	// CodeMigrationFailed) because a genuine 002 stage/validator/commit failure
	// cannot be produced through store.Open without corrupting the file, which
	// preflight would refuse earlier. The real 002 validator and Commit failures
	// are proven at the store level in
	// TestDecisionMigrationFinalValidatorRejectsInTransaction and
	// TestDecisionMigrationCommitFailureRollsBack.
	t.Run("known_migration_failure_is_not_ready", func(t *testing.T) {
		root := t.TempDir()
		configPath, stateDir := prepareTestRouterConfig(t, root)
		dbPath := filepath.Join(stateDir, platform.DatabaseName)
		createLegacyV1Database(t, dbPath)
		cfg, err := loadRoutingConfig(configPath)
		if err != nil {
			t.Fatal(err)
		}
		before := stateImage(t, dbPath)
		var stderr bytes.Buffer
		listens := 0
		r := &serveRuntime{loaded: cfg, configPath: configPath, stateDir: stateDir, stdout: io.Discard, stderr: &stderr,
			openStore: func(string) (*store.Store, error) {
				return nil, &store.Error{Code: store.CodeMigrationFailed, Detail: "synthetic known migration failure"}
			},
			listen: func(string, string) (net.Listener, error) {
				listens++
				return nil, errors.New("unexpected-listen")
			},
			newRoutingDispatcher: func(config.Loaded, *store.Store, *store.CompletionQueue, []byte, *session.Runtime) (*Dispatcher, error) {
				t.Fatal("composed after a known migration failure")
				return nil, errors.New("unreachable")
			},
		}
		if code := r.run(context.Background()); code != ExitUnavailable || listens != 0 {
			t.Fatalf("known migration failure reached a listener: code=%d listens=%d stderr=%q", code, listens, stderr.String())
		}
		if !strings.Contains(stderr.String(), store.CodeMigrationFailed) {
			t.Fatalf("known migration failure not reported: %q", stderr.String())
		}
		if storeVersion(t, dbPath) != 1 || hasSettingsTable(t, dbPath) {
			t.Fatal("known migration failure mutated the store")
		}
		if after := stateImage(t, dbPath); !reflect.DeepEqual(before, after) {
			t.Fatal("known migration failure mutated database bytes or permissions")
		}
		// The lock is released even on a refused startup.
		release, err := platform.AcquireLock(stateDir)
		if err != nil {
			t.Fatalf("startup leaked the instance lock: %v", err)
		}
		_ = release()
	})
}
