//go:build darwin

package platform

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveTestInstanceExactRequiresLocksAndPortsFree(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	root, err := os.MkdirTemp("/tmp", "mr7-exact-registry-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	state := filepath.Join(root, "state")
	if err := EnsurePrivateDir(state); err != nil {
		t.Fatal(err)
	}
	control := freeTestAddr(t)
	data := freeTestAddr(t)
	expected := Instance{PID: 5151, StartedAt: 1700000000000, Version: "v", Commit: "c",
		ControlAddr: control, DataAddr: data, StateDir: state, Test: true}
	cleanup, err := WriteTestInstance(root, expected)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	rootLock, err := AcquireTestCoreLock(root)
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := RemoveTestInstanceExact(root, expected); err != nil || removed {
		t.Fatalf("root-locked exact removal = %t, %v", removed, err)
	}
	_ = rootLock()
	stateLock, err := AcquireLock(state)
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := RemoveTestInstanceExact(root, expected); err != nil || removed {
		t.Fatalf("state-locked exact removal = %t, %v", removed, err)
	}
	_ = stateLock()
	listener, err := net.Listen("tcp4", control)
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := RemoveTestInstanceExact(root, expected); err != nil || removed {
		t.Fatalf("port-busy exact removal = %t, %v", removed, err)
	}
	_ = listener.Close()
	removed, err := RemoveTestInstanceExact(root, expected)
	if err != nil || !removed {
		t.Fatalf("free exact removal = %t, %v", removed, err)
	}
	if _, err := ReadTestInstance(root); !os.IsNotExist(err) {
		t.Fatalf("exact removal left registry: %v", err)
	}

	// The same full identity in a new inode must survive: the removal proof
	// binds the actual opened file, not merely its decoded contents.
	cleanup, err = WriteTestInstance(root, expected)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	raw, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(root, TestInstanceName+".same-identity")
	testBeforeTestInstanceRemove = func() {
		if err := WritePrivateFile(replacement, raw); err != nil {
			return
		}
		_ = os.Rename(replacement, filepath.Join(root, TestInstanceName))
	}
	defer func() { testBeforeTestInstanceRemove = nil }()
	removed, err = RemoveTestInstanceExact(root, expected)
	if err != nil || removed {
		t.Fatalf("same-identity inode replacement removal = %t, %v", removed, err)
	}
	kept, err := ReadTestInstance(root)
	if err != nil || kept != expected {
		t.Fatalf("same-identity replacement registry = %+v, %v", kept, err)
	}
}

func TestRemoveFormalInstanceExactRequiresFullIdentityAndRelease(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	home := t.TempDir()
	t.Setenv("HOME", home)
	state := filepath.Join(t.TempDir(), "state")
	if err := EnsurePrivateDir(state); err != nil {
		t.Fatal(err)
	}
	dir, err := UserInstanceDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	expected := Instance{PID: 6161, StartedAt: 1700000000001, Version: "0.1.0", Commit: "c",
		ControlAddr: freeTestAddr(t), DataAddr: freeTestAddr(t), StateDir: state}
	cleanup, err := WriteInstance(expected)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	userLock, err := AcquireUserLock()
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := RemoveFormalInstanceExact(expected); err != nil || removed {
		t.Fatalf("user-locked formal removal = %t, %v", removed, err)
	}
	_ = userLock()
	stateLock, err := AcquireLock(state)
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := RemoveFormalInstanceExact(expected); err != nil || removed {
		t.Fatalf("state-locked formal removal = %t, %v", removed, err)
	}
	_ = stateLock()
	listener, err := net.Listen("tcp4", expected.ControlAddr)
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := RemoveFormalInstanceExact(expected); err != nil || removed {
		t.Fatalf("port-busy formal removal = %t, %v", removed, err)
	}
	_ = listener.Close()

	replacement := expected
	replacement.PID++
	replacement.StartedAt++
	if _, err := WriteInstance(replacement); err != nil {
		t.Fatal(err)
	}
	if removed, err := RemoveFormalInstanceExact(expected); err != nil || removed {
		t.Fatalf("changed-identity formal removal = %t, %v", removed, err)
	}
	kept, err := ReadInstance()
	if err != nil || kept != replacement {
		t.Fatalf("changed-identity formal registry = %+v, %v", kept, err)
	}

	if _, err := WriteInstance(expected); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	replacementPath := filepath.Join(dir, InstanceName+".same-identity")
	testBeforeFormalInstanceRemove = func() {
		if err := WritePrivateFile(replacementPath, raw); err != nil {
			return
		}
		_ = os.Rename(replacementPath, filepath.Join(dir, InstanceName))
	}
	defer func() { testBeforeFormalInstanceRemove = nil }()
	if removed, err := RemoveFormalInstanceExact(expected); err != nil || removed {
		t.Fatalf("same-identity formal inode replacement = %t, %v", removed, err)
	}
	kept, err = ReadInstance()
	if err != nil || kept != expected {
		t.Fatalf("same-identity formal replacement registry = %+v, %v", kept, err)
	}
	_ = os.Remove(filepath.Join(dir, InstanceName))
	testBeforeFormalInstanceRemove = nil
	removed, err := RemoveFormalInstanceExact(expected)
	if err != nil || removed {
		t.Fatalf("missing formal registry removal = %t, %v", removed, err)
	}
	if _, err := WriteInstance(expected); err != nil {
		t.Fatal(err)
	}
	removed, err = RemoveFormalInstanceExact(expected)
	if err != nil || !removed {
		t.Fatalf("free formal removal = %t, %v", removed, err)
	}
	if _, err := ReadInstance(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("formal removal left registry: %v", err)
	}
}

func freeTestAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}
