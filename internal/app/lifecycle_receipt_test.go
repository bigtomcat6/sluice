package app

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

func receiptFixture(state string) lifecycle.ExitReceipt {
	raw := strings.Repeat("c", 64)
	return lifecycle.ExitReceipt{
		Version:           1,
		OperationID:       lifecycle.OperationID(operationID('9')),
		Identity:          lifecycle.Identity{PID: 1234, StartedAt: 1700000000000},
		Build:             lifecycle.Build{Version: "dev", CodeSHA256: raw, BinarySHA256: raw, BuildID: "custom-" + raw},
		LaunchFingerprint: "sha256:launch",
		Mode:              lifecycle.ExitModeMaintenance,
		Clean:             true,
	}
}

func TestMaintenanceReceiptIsPrivateAtomicAndFixedPath(t *testing.T) {
	state := t.TempDir()
	if err := os.Chmod(state, 0o700); err != nil {
		t.Fatal(err)
	}
	receipt := receiptFixture(state)
	if err := writeMaintenanceReceipt(state, receipt); err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Stat(filepath.Join(state, "maintenance"))
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("maintenance directory mode: %v %v", dirInfo, err)
	}
	path := filepath.Join(state, "maintenance", receipt.OperationID.String()+".json")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("receipt mode: %v %v", info, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var decoded lifecycle.ExitReceipt
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded != receipt {
		t.Fatalf("receipt round trip: %+v %v", decoded, err)
	}
	if err := writeMaintenanceReceipt(state, receipt); err == nil {
		t.Fatal("an existing clean receipt was overwritten")
	}
}

func TestReceiptWriteFailureCannotAuthorizeRestart(t *testing.T) {
	state := t.TempDir()
	if err := os.Chmod(state, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(state, "maintenance")); err != nil {
		t.Fatal(err)
	}
	if err := writeMaintenanceReceipt(state, receiptFixture(state)); err == nil {
		t.Fatal("symlinked receipt directory was accepted")
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("receipt escaped through a symlink: %v %v", entries, err)
	}

	insecure := t.TempDir()
	if err := os.Chmod(insecure, 0o700); err != nil {
		t.Fatal(err)
	}
	maintenance := filepath.Join(insecure, "maintenance")
	if err := os.Mkdir(maintenance, 0o755); err != nil {
		t.Fatal(err)
	}
	// The fixture needs the exact permissive mode regardless of the caller's
	// umask, which creation alone cannot guarantee.
	if err := os.Chmod(maintenance, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeMaintenanceReceipt(insecure, receiptFixture(insecure)); err == nil {
		t.Fatal("permissive receipt directory was accepted")
	}

	broken := receiptFixture(state)
	broken.Mode = lifecycle.ExitModeManualStop
	if err := writeMaintenanceReceipt(state, broken); err == nil {
		t.Fatal("manual receipt mode was accepted as automatic proof")
	}
	broken = receiptFixture(state)
	broken.Clean = false
	if err := writeMaintenanceReceipt(state, broken); err == nil {
		t.Fatal("unclean receipt was accepted as proof")
	}
}

func TestIdleExitWritesReceiptBeforeUnlock(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var writerState string
	var writerReceipt lifecycle.ExitReceipt
	f := startLifecycleCore(t, lifecycleCoreOptions{receipt: func(state string, receipt lifecycle.ExitReceipt) error {
		writerState, writerReceipt = state, receipt
		once.Do(func() { close(entered) })
		<-release
		return writeMaintenanceReceipt(state, receipt)
	}})
	before := f.lifecycle()
	f.clock.Advance(31 * time.Second)
	status, raw := f.stopIfIdle(operationID('7'))
	if status != 202 {
		t.Fatalf("idle stop: %d %s", status, raw)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("automatic exit never reached receipt publication")
	}
	// The deterministic barrier proves publication happens only after the
	// servers close, the store/queue/handlers are joined, and while the original
	// user/state lock is still held.
	if conn, err := net.DialTimeout("tcp4", f.controlAddr, 100*time.Millisecond); err == nil {
		conn.Close()
		t.Fatal("control port was still open before receipt publication")
	}
	if conn, err := net.DialTimeout("tcp4", f.dataAddr, 100*time.Millisecond); err == nil {
		conn.Close()
		t.Fatal("data port was still open before receipt publication")
	}
	lock, err := platform.AcquireLock(f.state)
	if err == nil {
		_ = lock()
		t.Fatal("state lock was released before receipt publication")
	}
	close(release)
	select {
	case code := <-f.done:
		if code != ExitSuccess {
			t.Fatalf("automatic exit=%d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("automatic exit did not complete")
	}
	if writerState != f.state || writerReceipt.Mode != lifecycle.ExitModeMaintenance || !writerReceipt.Clean {
		t.Fatalf("receipt contract: %+v", writerReceipt)
	}
	path := filepath.Join(f.state, "maintenance", writerReceipt.OperationID.String()+".json")
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stored lifecycle.ExitReceipt
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.OperationID != lifecycle.OperationID(operationID('7')) || stored.LaunchFingerprint != before.LaunchFingerprint ||
		stored.Build.BinarySHA256 != executableSHA256ForTest(t) || stored.Identity != before.Identity || stored.Version != 1 {
		t.Fatalf("stored receipt lost identity: %+v", stored)
	}
}

func TestReceiptWriterFailureMakesExitUnclean(t *testing.T) {
	receiptErr := make(chan struct{}, 1)
	f := startLifecycleCore(t, lifecycleCoreOptions{receipt: func(string, lifecycle.ExitReceipt) error {
		receiptErr <- struct{}{}
		return os.ErrPermission
	}})
	f.clock.Advance(31 * time.Second)
	if status, raw := f.stopIfIdle(operationID('8')); status != 202 {
		t.Fatalf("idle stop: %d %s", status, raw)
	}
	select {
	case <-receiptErr:
	case <-time.After(5 * time.Second):
		t.Fatal("receipt writer was not called")
	}
	select {
	case code := <-f.done:
		if code == ExitSuccess {
			t.Fatal("a failed receipt still produced a clean exit")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("unclean automatic exit did not complete")
	}
	if entries, err := os.ReadDir(filepath.Join(f.state, "maintenance")); err == nil && len(entries) != 0 {
		t.Fatalf("failed receipt left a clean proof: %v", entries)
	}
}

func TestWriteManualReceiptMode(t *testing.T) {
	state := t.TempDir()
	if err := os.Chmod(state, 0o700); err != nil {
		t.Fatal(err)
	}
	r := receiptFixture(state)
	r.Mode = lifecycle.ExitModeManualStop
	r.OperationID = lifecycle.OperationID(operationID('b'))
	if err := writeExitReceipt(state, r); err != nil {
		t.Fatal(err)
	}
}

var errInjectedPostRenameSync = errors.New("injected post-rename directory sync failure")

func withReceiptFS(t *testing.T, syncDir func(string) error, remove func(string) error, truncate func(string) error) {
	t.Helper()
	oldSync, oldRemove, oldTruncate := receiptSyncDir, receiptRemove, receiptTruncate
	receiptSyncDir, receiptRemove, receiptTruncate = syncDir, remove, truncate
	t.Cleanup(func() {
		receiptSyncDir, receiptRemove, receiptTruncate = oldSync, oldRemove, oldTruncate
	})
}

func TestPostRenameSyncFailureRemovesPublishedProof(t *testing.T) {
	state := privateReceiptState(t)
	receipt := receiptFixture(state)
	oldSync := syncReceiptDirectory
	var calls atomic.Int32
	withReceiptFS(t, func(dir string) error {
		if calls.Add(1) == 1 {
			return errInjectedPostRenameSync
		}
		return oldSync(dir)
	}, os.Remove, func(path string) error { return os.Truncate(path, 0) })

	err := writeMaintenanceReceipt(state, receipt)
	if err == nil || errors.Is(err, errReceiptProofRetained) {
		t.Fatalf("post-rename failure was masked: %v", err)
	}
	if !errors.Is(err, errInjectedPostRenameSync) {
		t.Fatalf("original directory-sync failure was not retained: %v", err)
	}
	target := receiptPath(state, receipt.OperationID)
	if _, statErr := os.Stat(target); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("published proof survived post-rename failure: %v", statErr)
	}
	assertNoReceiptTemps(t, state)
}

func TestRetainedReceiptProofRequiresConfirmedInvalidation(t *testing.T) {
	state := privateReceiptState(t)
	receipt := receiptFixture(state)
	oldSync := syncReceiptDirectory
	var calls atomic.Int32
	syncFailure := func(dir string) error {
		if calls.Add(1) == 1 {
			return errInjectedPostRenameSync
		}
		return oldSync(dir)
	}
	retainedRemove := func(string) error { return os.ErrPermission }
	retainedTruncate := func(string) error { return os.ErrPermission }
	withReceiptFS(t, syncFailure, retainedRemove, retainedTruncate)

	err := writeMaintenanceReceipt(state, receipt)
	if !errors.Is(err, errReceiptProofRetained) || !errors.Is(err, errInjectedPostRenameSync) {
		t.Fatalf("retained proof did not fail closed with the IO cause: %v", err)
	}
	target := receiptPath(state, receipt.OperationID)
	if _, statErr := os.Stat(target); statErr != nil {
		t.Fatalf("retained proof was removed without confirmation: %v", statErr)
	}

	// Invalidation must be retried by the caller until confirmed. Restoring the
	// filesystem seam proves the retained proof can then be safely removed.
	receiptRemove, receiptTruncate = os.Remove, func(path string) error { return os.Truncate(path, 0) }
	if err := invalidateReceipt(filepath.Dir(target), target); err != nil {
		t.Fatalf("confirmed invalidation failed: %v", err)
	}
	if _, statErr := os.Stat(target); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("confirmed invalidation left proof: %v", statErr)
	}
}

func TestAutomaticExitHoldsAuthorizationUntilRetainedProofInvalidated(t *testing.T) {
	var failRemove atomic.Bool
	failRemove.Store(true)
	removeAttempt := make(chan struct{}, 1)
	oldSync, oldRemove, oldTruncate, oldRetry := receiptSyncDir, receiptRemove, receiptTruncate, receiptRetryInterval
	var calls atomic.Int32
	receiptSyncDir = func(dir string) error {
		if calls.Add(1) == 1 {
			return errInjectedPostRenameSync
		}
		return oldSync(dir)
	}
	receiptRemove = func(path string) error {
		select {
		case removeAttempt <- struct{}{}:
		default:
		}
		if failRemove.Load() {
			return os.ErrPermission
		}
		return oldRemove(path)
	}
	receiptTruncate = func(string) error { return os.ErrPermission }
	receiptRetryInterval = 5 * time.Millisecond
	t.Cleanup(func() {
		failRemove.Store(false)
		receiptSyncDir, receiptRemove, receiptTruncate, receiptRetryInterval = oldSync, oldRemove, oldTruncate, oldRetry
	})

	f := startLifecycleCore(t, lifecycleCoreOptions{})
	f.clock.Advance(31 * time.Second)
	operation := lifecycle.OperationID(operationID('a'))
	if status, raw := f.stopIfIdle(operation.String()); status != 202 {
		t.Fatalf("idle stop: %d %s", status, raw)
	}
	select {
	case <-removeAttempt:
	case <-time.After(10 * time.Second):
		t.Fatal("automatic receipt invalidation was never attempted")
	}
	target := receiptPath(f.state, operation)
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("fail-closed path did not retain the unpublished proof: %v", err)
	}
	if lock, err := platform.AcquireLock(f.state); err == nil {
		_ = lock()
		t.Fatal("authorization lock was released while proof may remain")
	}
	select {
	case <-f.joined:
		t.Fatal("automatic exit completed while proof may remain")
	default:
	}

	failRemove.Store(false)
	select {
	case code := <-f.done:
		if code == ExitSuccess {
			t.Fatal("invalidated automatic receipt still reported a clean exit")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("confirmed invalidation did not let the exit complete")
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("confirmed invalidation left a clean proof: %v", err)
	}
}

func privateReceiptState(t *testing.T) string {
	t.Helper()
	state := t.TempDir()
	if err := os.Chmod(state, 0o700); err != nil {
		t.Fatal(err)
	}
	return state
}

func assertNoReceiptTemps(t *testing.T, state string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(state, maintenanceDirName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".receipt-") {
			t.Fatalf("temporary receipt survived: %s", entry.Name())
		}
	}
}
