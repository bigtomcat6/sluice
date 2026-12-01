//go:build unix

package app

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"sluice/internal/platform"
)

func holdMigrationTestLock(t *testing.T, path string) *os.File {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Chmod(0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return file
}

func TestMigrationPreflightRespectsHeldLegacyManagerLock(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the independent runtime tree is macOS-only")
	}
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	legacy, current, guiSettings := migrationPreflightTestLayouts(t)
	ensureMigrationLayout(t, legacy)
	writeMigrationFile(t, filepath.Join(legacy.RuntimeRoot, platform.ManagerStateName), []byte(`{"schema_version":1}`))
	lockPath := filepath.Join(legacy.RuntimeRoot, platform.ManagerLockName)
	_ = holdMigrationTestLock(t, lockPath)
	socketPath := filepath.Join(legacy.RuntimeRoot, platform.ManagerSocketName)
	if len(socketPath) >= 104 {
		t.Fatalf("fixture socket path is %d bytes: %s", len(socketPath), socketPath)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	before := migrationSnapshot(t, home)

	receipt, err := migrationPreflightLayouts(context.Background(), runtime.GOOS, legacy, current, guiSettings)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Action != migrationPreflightMigrate || !receipt.LegacyRuntime ||
		receipt.LegacyManagerLock != migrationLockHeld ||
		!receipt.LegacyManagerSocket || receipt.LegacyCoreRunning {
		t.Fatalf("legacy receipt = %+v", receipt)
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))

	probe, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("preflight released the held legacy manager lock: %v", err)
	}
	if _, err := os.Lstat(legacy.StateRoot); err != nil {
		t.Fatalf("preflight moved the legacy root: %v", err)
	}
	if _, err := os.Lstat(current.StateRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preflight created the current root: %v", err)
	}
}

// A legitimate held manager is not by itself a refusal: with an eligible idle
// Core the preflight still reports the migration, and the native owner remains
// the only process that may retire the manager.
func TestMigrationPreflightAllowsHeldManagerWithEligibleIdleCore(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the independent runtime tree is macOS-only")
	}
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	legacy, current, guiSettings := migrationPreflightTestLayouts(t)
	peer := newMigrationCorePeer(t, legacy, migrationCorePeerOptions{})
	_ = holdMigrationTestLock(t, filepath.Join(legacy.RuntimeRoot, platform.ManagerLockName))
	socketPath := filepath.Join(legacy.RuntimeRoot, platform.ManagerSocketName)
	if len(socketPath) >= 104 {
		t.Fatalf("fixture socket path is %d bytes: %s", len(socketPath), socketPath)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	before := migrationSnapshot(t, home)

	receipt, err := migrationPreflightLayouts(context.Background(), runtime.GOOS, legacy, current, guiSettings)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Action != migrationPreflightMigrate || !receipt.LegacyRuntime ||
		receipt.LegacyManagerLock != migrationLockHeld ||
		!receipt.LegacyManagerSocket || !receipt.LegacyCoreRunning {
		t.Fatalf("held manager receipt = %+v", receipt)
	}
	select {
	case <-peer.ack:
		t.Fatal("preflight sent a stop request")
	default:
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
}

// A deep TMPDIR must not make the preflight derive a long socket path or create
// a temporary directory: the manager socket path comes from the (short) HOME
// layout and the preflight only stats it.
func TestMigrationPreflightDoesNotUseALongTMPDIR(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the independent runtime tree is macOS-only")
	}
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	longTmp := filepath.Join(home, strings.Repeat("deep-", 24))
	if err := os.MkdirAll(longTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", longTmp)
	legacy, current, guiSettings := migrationPreflightTestLayouts(t)
	ensureMigrationLayout(t, legacy)
	writeMigrationFile(t, filepath.Join(legacy.RuntimeRoot, platform.ManagerStateName), []byte(`{"schema_version":1}`))
	lockPath := filepath.Join(legacy.RuntimeRoot, platform.ManagerLockName)
	_ = holdMigrationTestLock(t, lockPath)
	socketPath := filepath.Join(legacy.RuntimeRoot, platform.ManagerSocketName)
	if len(socketPath) >= 104 {
		t.Fatalf("fixture socket path is %d bytes: %s", len(socketPath), socketPath)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	before := migrationSnapshot(t, longTmp)

	receipt, err := migrationPreflightLayouts(context.Background(), runtime.GOOS, legacy, current, guiSettings)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Action != migrationPreflightMigrate || receipt.LegacyManagerLock != migrationLockHeld || !receipt.LegacyManagerSocket {
		t.Fatalf("long-TMPDIR receipt = %+v", receipt)
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, longTmp))
}
