package store

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestOpenPathWithQuestionMarkUsesExactDatabaseFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("? is not a legal Windows filename")
	}
	testOpenExactDatabasePath(t, "state?测试")
}

func TestOpenEscapedPathsUseExactDatabaseFile(t *testing.T) {
	for _, name := range []string{"state space 测试", "state#测试", "state%测试"} {
		t.Run(name, func(t *testing.T) { testOpenExactDatabasePath(t, name) })
	}
}

func testOpenExactDatabasePath(t *testing.T, name string) {
	t.Helper()
	base := t.TempDir()
	dir := filepath.Join(base, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "router.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open intended database: %v", err)
	}
	for _, pool := range []struct {
		name  string
		query func() (string, error)
	}{
		{"writable", func() (string, error) { return databaseFilePath(s.db) }},
		{"read-only", func() (string, error) { return databaseFilePath(s.readDB) }},
		{"snapshot", func() (string, error) { return databaseFilePath(s.snapshotDB) }},
		{"measurement", func() (string, error) { return databaseFilePath(s.measureDB) }},
	} {
		actual, err := pool.query()
		if err != nil {
			t.Fatal(err)
		}
		wantInfo, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		gotInfo, err := os.Stat(actual)
		if err != nil || !os.SameFile(wantInfo, gotInfo) {
			t.Fatalf("%s pool database = %q, want %q (stat: %v)", pool.name, actual, path, err)
		}
	}
	if err := s.StartTurn(context.Background(), fixtureStart("request-1", "session", fixtureTargetGo)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := loadTestBinding(s, "session"); err != nil {
		t.Fatalf("binding did not survive exact-path reopen: %v", err)
	}
	if sibling := filepath.Join(base, strings.SplitN(name, "?", 2)[0]); sibling != dir {
		if _, err := os.Stat(sibling); !os.IsNotExist(err) {
			t.Fatalf("unexpected truncated sibling database %q: %v", sibling, err)
		}
	}
}

func databaseFilePath(pool interface{ QueryRow(string, ...any) *sql.Row }) (string, error) {
	var seq int
	var name, path string
	err := pool.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &path)
	return path, err
}

func TestSQLiteFileDSNWindowsDrivePathEscaping(t *testing.T) {
	path := `C:\Users\测试 user\state#%\router.db`
	for _, build := range []func(string) string{dsn, migrationDSN, readOnlyDSN, snapshotReadDSN} {
		u, err := url.Parse(build(path))
		if err != nil {
			t.Fatal(err)
		}
		if u.Scheme != "file" || u.Path != "/C:/Users/测试 user/state#%/router.db" || u.Fragment != "" {
			t.Fatalf("Windows path corrupted in file URI: %s", u.String())
		}
		if _, err := url.PathUnescape(u.EscapedPath()); err != nil {
			t.Fatalf("double or malformed escaping: %v", err)
		}
	}
}

func TestMigrationDSNHasFKWithoutWAL(t *testing.T) {
	u, err := url.Parse(migrationDSN(filepath.Join(t.TempDir(), "router.db")))
	if err != nil {
		t.Fatal(err)
	}
	fk := false
	for _, pragma := range u.Query()["_pragma"] {
		if pragma == "foreign_keys(ON)" {
			fk = true
		}
		if strings.HasPrefix(pragma, "journal_mode") {
			t.Fatal("migration connection must not configure WAL")
		}
	}
	if !fk || u.Query().Get("_txlock") != "immediate" || u.Query().Has("immutable") {
		t.Fatal("unsafe migration DSN")
	}
}
