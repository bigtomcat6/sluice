package platform

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRenameDirNoReplace(t *testing.T) {
	base := t.TempDir()
	from := filepath.Join(base, "legacy")
	to := filepath.Join(base, "current")
	if err := os.Mkdir(from, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := []byte("state")
	if err := os.WriteFile(filepath.Join(from, "config.toml"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RenameDirNoReplace(from, to); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(from); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source still exists: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(to, "config.toml"))
	if err != nil || string(got) != string(payload) {
		t.Fatalf("moved contents = %q, %v", got, err)
	}
}

func TestRenameDirNoReplaceRejectsExistingDestination(t *testing.T) {
	base := t.TempDir()
	from := filepath.Join(base, "legacy")
	to := filepath.Join(base, "current")
	for _, dir := range []string{from, to} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(from, "legacy-marker"), []byte("legacy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(to, "current-marker"), []byte("current"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := RenameDirNoReplace(from, to)
	var perr *Error
	if !errors.As(err, &perr) || perr.Code != CodeFileExists {
		t.Fatalf("existing destination error = %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(from, "legacy-marker")); err != nil || string(raw) != "legacy" {
		t.Fatalf("source changed: %q, %v", raw, err)
	}
	if raw, err := os.ReadFile(filepath.Join(to, "current-marker")); err != nil || string(raw) != "current" {
		t.Fatalf("destination changed: %q, %v", raw, err)
	}
	if _, err := os.Lstat(filepath.Join(to, "legacy-marker")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source merged into destination: %v", err)
	}
}

func TestRenameDirNoReplaceRejectsUnsafePaths(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "legacy")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	cases := []struct {
		name string
		from string
		to   string
	}{
		{"relative", "legacy", filepath.Join(base, "current")},
		{"same", dir, dir},
		{"filesystem root", string(filepath.Separator), filepath.Join(base, "current")},
		{"symlink source", link, filepath.Join(base, "current")},
		{"file source", file, filepath.Join(base, "current")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := RenameDirNoReplace(tc.from, tc.to)
			var perr *Error
			if !errors.As(err, &perr) || perr.Code != CodeUnsafePath {
				t.Fatalf("error = %v", err)
			}
			if tc.name == "symlink source" {
				if _, err := os.Lstat(link); err != nil {
					t.Fatalf("rejected symlink was moved: %v", err)
				}
			}
		})
	}
}
