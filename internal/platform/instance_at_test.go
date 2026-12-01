package platform

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReadInstanceAtAndUserLockAt(t *testing.T) {
	root := filepath.Join(t.TempDir(), "instance-root")
	if err := EnsurePrivateDir(root); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadInstanceAt(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing instance error = %v", err)
	}
	want := Instance{
		PID:         4242,
		StartedAt:   1717171717,
		Version:     "0.1.21",
		Commit:      "abc",
		ControlAddr: "127.0.0.1:8788",
		DataAddr:    "127.0.0.1:8787",
		StateDir:    filepath.Join(root, "state"),
	}
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, InstanceName)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadInstanceAt(root)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("instance = %+v, want %+v", got, want)
	}

	held, err := UserInstanceLockHeldAt(root)
	if err != nil || held {
		t.Fatalf("initial lock held = %v, %v", held, err)
	}
	release, err := AcquireUserLockAt(root)
	if err != nil {
		t.Fatal(err)
	}
	held, err = UserInstanceLockHeldAt(root)
	if err != nil || !held {
		t.Fatalf("held lock = %v, %v", held, err)
	}
	if _, err := AcquireUserLockAt(root); err == nil {
		t.Fatal("acquired the same user lock twice")
	} else {
		var perr *Error
		if !errors.As(err, &perr) || perr.Code != CodeLocked {
			t.Fatalf("second user lock error = %v", err)
		}
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	held, err = UserInstanceLockHeldAt(root)
	if err != nil || held {
		t.Fatalf("released lock = %v, %v", held, err)
	}
}

func TestAcquireUserLockAtCreatesNothingForMissingRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	held, err := UserInstanceLockHeldAt(root)
	if err != nil || held {
		t.Fatalf("missing root held = %v, %v", held, err)
	}
	if _, err := AcquireUserLockAt(root); err == nil {
		t.Fatal("acquired a lock for a missing root")
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock probe created %q: %v", root, err)
	}
	if _, err := AcquireUserLockAt("relative"); err == nil {
		t.Fatal("accepted a relative user root")
	}
}
