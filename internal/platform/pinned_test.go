package platform

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func pinnedTestDir(t *testing.T) (root, outside string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "root")
	outside = filepath.Join(base, "outside")
	for _, dir := range []string{root, outside} {
		if err := EnsurePrivateDir(dir); err != nil {
			t.Fatal(err)
		}
	}
	return root, outside
}

func pinnedTestErrorCode(t *testing.T, err error) string {
	t.Helper()
	var perr *Error
	if !errors.As(err, &perr) {
		t.Fatalf("error = %v, want a platform error", err)
	}
	return perr.Code
}

func TestPinDirRejectsSymlinkAndNonDirectory(t *testing.T) {
	root, outside := pinnedTestDir(t)
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := PinDir(link); pinnedTestErrorCode(t, err) != CodeUnsafePath {
		t.Fatalf("symlink root error = %v", err)
	}
	file := filepath.Join(root, "file")
	if err := WritePrivateFile(file, []byte("data")); err != nil {
		t.Fatal(err)
	}
	if _, err := PinDir(file); pinnedTestErrorCode(t, err) != CodeUnsafePath {
		t.Fatalf("file root error = %v", err)
	}
}

func TestPinnedDirRejectsSymlinkedDescendants(t *testing.T) {
	root, outside := pinnedTestDir(t)
	secret := []byte("outside secret")
	if err := WritePrivateFile(filepath.Join(outside, "secret"), secret); err != nil {
		t.Fatal(err)
	}
	pin, err := PinDir(root)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	if _, err := pin.ReadFile("link/secret", 4096); pinnedTestErrorCode(t, err) != CodeUnsafePath {
		t.Fatalf("read through symlink = %v", err)
	}
	if _, err := pin.OpenDir("link"); pinnedTestErrorCode(t, err) != CodeUnsafePath {
		t.Fatalf("open symlinked directory = %v", err)
	}
	if _, err := pin.Lstat("link"); pinnedTestErrorCode(t, err) != CodeUnsafePath {
		t.Fatalf("lstat symlink = %v", err)
	}
	if _, err := pin.LstatAny("link"); pinnedTestErrorCode(t, err) != CodeUnsafePath {
		t.Fatalf("lstat any symlink = %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(outside, "secret"))
	if err != nil || !bytes.Equal(raw, secret) {
		t.Fatalf("outside file changed: %q, %v", raw, err)
	}
}

func TestPinnedDirLstatAnyAcceptsDirectoriesAndFiles(t *testing.T) {
	root, _ := pinnedTestDir(t)
	nested := filepath.Join(root, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivateFile(filepath.Join(nested, "state.json"), []byte("state")); err != nil {
		t.Fatal(err)
	}
	pin, err := PinDir(root)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()

	info, err := pin.LstatAny("nested")
	if err != nil || !info.IsDir() {
		t.Fatalf("nested directory = %v, %v", info, err)
	}
	info, err = pin.LstatAny("nested/state.json")
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("nested file = %v, %v", info, err)
	}
	child, err := pin.OpenDir("nested")
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	if raw, err := child.ReadFile("state.json", 4096); err != nil || string(raw) != "state" {
		t.Fatalf("nested read = %q, %v", raw, err)
	}
}

func TestPinnedDirReplaceRenameAndRemove(t *testing.T) {
	root, _ := pinnedTestDir(t)
	path := filepath.Join(root, "state.json")
	if err := WritePrivateFile(path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	pin, err := PinDir(root)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()

	if raw, err := pin.ReadFile("state.json", 4096); err != nil || string(raw) != "old" {
		t.Fatalf("read = %q, %v", raw, err)
	}
	if err := pin.ReplaceFile("state.json", []byte("new")); err != nil {
		t.Fatal(err)
	}
	if raw, err := pin.ReadFile("state.json", 4096); err != nil || string(raw) != "new" {
		t.Fatalf("replaced read = %q, %v", raw, err)
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("replaced mode = %v, %v", info, err)
	}
	if err := pin.Rename("state.json", "state.legacy"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old name remained: %v", err)
	}
	if err := pin.Remove("state.legacy"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, "state.legacy")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed file remained: %v", err)
	}
}

func TestPinnedDirNeverRewritesThroughSymlink(t *testing.T) {
	root, outside := pinnedTestDir(t)
	original := []byte(`{"state":"outside"}`)
	if err := WritePrivateFile(filepath.Join(outside, "target.json"), original); err != nil {
		t.Fatal(err)
	}
	pin, err := PinDir(root)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	if err := os.Symlink(filepath.Join(outside, "target.json"), filepath.Join(root, "target.json")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	if err := pin.ReplaceFile("target.json", []byte(`{"state":"rewritten"}`)); pinnedTestErrorCode(t, err) != CodeUnsafePath {
		t.Fatalf("replace through symlink = %v", err)
	}
	if err := pin.Rename("target.json", "moved.json"); pinnedTestErrorCode(t, err) != CodeUnsafePath {
		t.Fatalf("rename through symlink = %v", err)
	}
	if err := pin.Remove("target.json"); pinnedTestErrorCode(t, err) != CodeUnsafePath {
		t.Fatalf("remove through symlink = %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(outside, "target.json"))
	if err != nil || !bytes.Equal(raw, original) {
		t.Fatalf("outside file changed: %q, %v", raw, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "moved.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rename created a destination: %v", err)
	}
}

func TestPinnedDirRefusesParentTraversal(t *testing.T) {
	root, _ := pinnedTestDir(t)
	pin, err := PinDir(root)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	for _, name := range []string{"../outside", "nested/../../outside", "/abs"} {
		if _, err := pin.ReadFile(name, 4096); pinnedTestErrorCode(t, err) != CodeUnsafePath {
			t.Fatalf("%q error = %v", name, err)
		}
	}
}
