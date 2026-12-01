//go:build unix

package platform

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestRenameDirNoReplaceNeverCopiesAcrossDevices(t *testing.T) {
	fromBase := t.TempDir()
	toBase := crossDeviceTempDir(t, fromBase)
	if toBase == "" {
		t.Skip("no second writable filesystem on this host")
	}
	from := filepath.Join(fromBase, "legacy")
	to := filepath.Join(toBase, "current")
	if err := os.Mkdir(from, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := []byte("must stay in place")
	if err := os.WriteFile(filepath.Join(from, "state"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	err := RenameDirNoReplace(from, to)
	if err == nil {
		t.Fatal("cross-device rename succeeded; a copy fallback must not exist")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected missing path: %v", err)
	}
	if raw, readErr := os.ReadFile(filepath.Join(from, "state")); readErr != nil || string(raw) != string(payload) {
		t.Fatalf("source was removed or changed: %q, %v", raw, readErr)
	}
	if _, statErr := os.Lstat(to); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("destination was partially created: %v", statErr)
	}
}

func crossDeviceTempDir(t *testing.T, reference string) string {
	t.Helper()
	refInfo, err := os.Stat(reference)
	if err != nil {
		t.Fatal(err)
	}
	ref, ok := refInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	for _, candidate := range []string{"/dev/shm", "/run/shm", "/tmp", "/private/tmp", os.TempDir()} {
		info, err := os.Stat(candidate)
		if err != nil || !info.IsDir() {
			continue
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Dev == ref.Dev {
			continue
		}
		dir, err := os.MkdirTemp(candidate, "sluice-cross-device-")
		if err != nil {
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		return dir
	}
	return ""
}
