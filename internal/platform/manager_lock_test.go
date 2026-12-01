//go:build darwin

package platform_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"sluice/internal/platform"
)

// managerLockPaths creates one exclusive runtime root for a lock test.
func managerLockPaths(t *testing.T) platform.RuntimePaths {
	t.Helper()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	home := t.TempDir()
	root := filepath.Join(t.TempDir(), "manager lock runtime")
	paths, err := platform.ResolveRuntimePaths(home, root)
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func requirePlatformCode(t *testing.T, err error, code string) {
	t.Helper()
	var perr *platform.Error
	if !errors.As(err, &perr) || perr.Code != code {
		t.Fatalf("error = %v, want %s", err, code)
	}
}

type managerLockResult struct {
	release func() error
	err     error
}

// TestManagerLockWaitIsBounded proves the waiting acquisition budget is
// bounded, that a timeout is a busy result, that context cancellation is a
// distinct error, and that a failed attempt never releases the owner's lock.
func TestManagerLockWaitIsBounded(t *testing.T) {
	paths := managerLockPaths(t)
	t.Run("released owner is awaited", func(t *testing.T) {
		owner, err := platform.AcquireManagerLock(paths)
		if err != nil {
			t.Fatal(err)
		}
		result := make(chan managerLockResult, 1)
		started := time.Now()
		go func() {
			release, err := platform.AcquireManagerLockUntil(context.Background(), paths, 5*time.Second)
			result <- managerLockResult{release: release, err: err}
		}()
		time.Sleep(200 * time.Millisecond)
		if err := owner(); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-result:
			if got.err != nil || got.release == nil {
				t.Fatalf("waiter = %v", got.err)
			}
			if elapsed := time.Since(started); elapsed < 150*time.Millisecond || elapsed > 4*time.Second {
				t.Fatalf("waiter returned after %v", elapsed)
			}
			if err := got.release(); err != nil {
				t.Fatal(err)
			}
		case <-time.After(6 * time.Second):
			t.Fatal("waiter did not acquire the released manager lock")
		}
	})

	t.Run("timeout leaves owner intact", func(t *testing.T) {
		owner, err := platform.AcquireManagerLock(paths)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = owner() }()
		started := time.Now()
		release, err := platform.AcquireManagerLockUntil(context.Background(), paths, 120*time.Millisecond)
		if release != nil {
			_ = release()
			t.Fatal("a busy lock produced a release handle")
		}
		requirePlatformCode(t, err, platform.CodeLocked)
		if elapsed := time.Since(started); elapsed < 100*time.Millisecond || elapsed > 3*time.Second {
			t.Fatalf("bounded wait returned after %v", elapsed)
		}
		if _, err := platform.AcquireManagerLock(paths); err == nil {
			t.Fatal("a failed waiter unlocked the owner's reference")
		} else {
			requirePlatformCode(t, err, platform.CodeLocked)
		}
	})

	t.Run("context cancellation is distinct", func(t *testing.T) {
		owner, err := platform.AcquireManagerLock(paths)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = owner() }()
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan managerLockResult, 1)
		go func() {
			release, err := platform.AcquireManagerLockUntil(ctx, paths, 5*time.Second)
			result <- managerLockResult{release: release, err: err}
		}()
		time.Sleep(150 * time.Millisecond)
		started := time.Now()
		cancel()
		select {
		case got := <-result:
			if got.release != nil {
				_ = got.release()
				t.Fatal("a cancelled wait produced a release handle")
			}
			if !errors.Is(got.err, context.Canceled) {
				t.Fatalf("cancelled wait error = %v, want context.Canceled", got.err)
			}
			if elapsed := time.Since(started); elapsed > 2*time.Second {
				t.Fatalf("cancelled wait returned after %v", elapsed)
			}
		case <-time.After(6 * time.Second):
			t.Fatal("cancelled wait did not return")
		}
	})

	t.Run("negative wait is invalid", func(t *testing.T) {
		if _, err := platform.AcquireManagerLockUntil(context.Background(), paths, -time.Second); err == nil {
			t.Fatal("accepted a negative wait budget")
		} else {
			requirePlatformCode(t, err, platform.CodeRuntimeInvalid)
		}
	})
}

// TestManagerLockPathSwap proves a waiting acquirer that opened the old inode
// never reports ownership after the fixed path was replaced.
func TestManagerLockPathSwap(t *testing.T) {
	paths := managerLockPaths(t)
	owner, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			_ = owner()
		}
	}()
	result := make(chan managerLockResult, 1)
	go func() {
		release, err := platform.AcquireManagerLockUntil(context.Background(), paths, 5*time.Second)
		result <- managerLockResult{release: release, err: err}
	}()
	// The waiter has opened the current lock inode and is polling.
	time.Sleep(250 * time.Millisecond)
	replacement := filepath.Join(paths.Root, ".manager-lock-replacement")
	if err := os.WriteFile(replacement, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, paths.ManagerLockPath); err != nil {
		t.Fatal(err)
	}
	released = true
	if err := owner(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-result:
		if got.release != nil {
			_ = got.release()
			t.Fatal("acquired a manager lock that is no longer the current path")
		}
		if got.err == nil {
			t.Fatal("replaced manager lock path was accepted")
		}
		requirePlatformCode(t, got.err, platform.CodeLocked)
	case <-time.After(6 * time.Second):
		t.Fatal("waiter did not notice the replaced path")
	}
	// The replacement is a distinct file and must still be acquirable.
	next, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatalf("replaced path is unusable: %v", err)
	}
	if err := next(); err != nil {
		t.Fatal(err)
	}
}

func TestManagerLockReleaseIsIdempotent(t *testing.T) {
	paths := managerLockPaths(t)
	release, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatalf("second release = %v", err)
	}
	next, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatalf("reacquire after double release: %v", err)
	}
	if err := next(); err != nil {
		t.Fatal(err)
	}
}

// TestManagerLockNoInherit executes a lock owner that spawns a grandchild and
// exits. The grandchild must not hold the locked descriptor, so the lock must
// become free while the grandchild is still alive.
func TestManagerLockNoInherit(t *testing.T) {
	paths := managerLockPaths(t)
	ready := filepath.Join(t.TempDir(), "sleeper-report")
	holder := exec.Command(os.Args[0], "-test.run=^TestManagerLockNoInheritProcess$")
	holder.Env = append(os.Environ(),
		"MR_MANAGER_LOCK_HELPER=holder",
		"MR_MANAGER_LOCK_ROOT="+paths.Root,
		"MR_MANAGER_LOCK_READY="+ready,
	)
	if out, err := holder.CombinedOutput(); err != nil {
		t.Fatalf("lock holder failed: %v\n%s", err, out)
	}
	var report []byte
	deadline := time.Now().Add(3 * time.Second)
	for {
		raw, err := os.ReadFile(ready)
		if err == nil {
			report = raw
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sleeper report missing: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	fields := strings.Fields(string(report))
	if len(fields) != 2 {
		t.Fatalf("sleeper report %q", report)
	}
	pid, err := strconv.Atoi(fields[1])
	if err != nil || pid <= 1 {
		t.Fatalf("sleeper pid %q", fields[1])
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	if fields[0] != "clean" {
		t.Fatalf("exec inherited the manager lock descriptor: %s", fields[0])
	}
	release, err := platform.AcquireManagerLockUntil(context.Background(), paths, 2*time.Second)
	if err != nil {
		t.Fatalf("lock stayed held after its owner exited: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

// assertManagerLockFdsCloseOnExec scans this process's descriptors and requires
// every one that refers to path to have FD_CLOEXEC set. A manager lock that is
// visible to a same-process exec is inherited authority, even if a particular
// child happens to close it later.
func assertManagerLockFdsCloseOnExec(t *testing.T, path string) {
	t.Helper()
	found := 0
	// PATH_MAX on darwin; F_GETPATH fills the buffer without a length arg.
	buf := make([]byte, 1024)
	for fd := 3; fd < 256; fd++ {
		_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETPATH,
			uintptr(unsafe.Pointer(&buf[0])))
		if errno != 0 {
			continue
		}
		if target := cString(buf); target != path {
			continue
		}
		found++
		flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
		if errno != 0 {
			t.Fatalf("fcntl fd %d: %v", fd, errno)
		}
		if flags&syscall.FD_CLOEXEC == 0 {
			t.Fatalf("manager lock descriptor %d is not close-on-exec", fd)
		}
	}
	if found == 0 {
		t.Fatal("no open manager lock descriptor was found")
	}
}

// cString reads a NUL-terminated path out of an F_GETPATH buffer.
func cString(buf []byte) string {
	if i := bytes.IndexByte(buf, 0); i >= 0 {
		return string(buf[:i])
	}
	return string(buf)
}

// TestManagerLockNoInheritProcess is the exec helper: the holder owns the lock
// and starts a grandchild; the grandchild proves whether an exec inherited the
// locked open file description. A fresh acquisition can only succeed once the
// original owner exited, so a child that inherited the descriptor keeps
// observing a busy lock and reports "inherited".
func TestManagerLockNoInheritProcess(t *testing.T) {
	role := os.Getenv("MR_MANAGER_LOCK_HELPER")
	if role == "" {
		t.Skip("manager lock helper process only")
	}
	paths, err := platform.ResolveRuntimePaths(os.Getenv("HOME"), os.Getenv("MR_MANAGER_LOCK_ROOT"))
	if err != nil {
		t.Fatal(err)
	}
	switch role {
	case "holder":
		release, err := platform.AcquireManagerLock(paths)
		if err != nil {
			t.Fatal(err)
		}
		// Deliberately never released: process exit is the only release path.
		_ = release
		// Prove the flag directly on the live descriptor, not merely by
		// observing the child. Close-on-exec only hides a descriptor across
		// exec, so the parent still lists it here with FD_CLOEXEC set.
		assertManagerLockFdsCloseOnExec(t, paths.ManagerLockPath)
		child := exec.Command(os.Args[0], "-test.run=^TestManagerLockNoInheritProcess$")
		child.Env = append(os.Environ(), "MR_MANAGER_LOCK_HELPER=sleeper")
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
	case "sleeper":
		state := "inherited"
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			release, err := platform.AcquireManagerLock(paths)
			if err == nil {
				if err := release(); err != nil {
					t.Fatal(err)
				}
				state = "clean"
				break
			}
			var perr *platform.Error
			if !errors.As(err, &perr) || perr.Code != platform.CodeLocked {
				t.Fatalf("probe error = %v", err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		report := fmt.Sprintf("%s %d\n", state, os.Getpid())
		ready := os.Getenv("MR_MANAGER_LOCK_READY")
		// The parent polls for existence; publish only the complete report.
		if err := os.WriteFile(ready+".pending", []byte(report), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(ready+".pending", ready); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
	default:
		t.Fatalf("unknown helper role %q", role)
	}
}
