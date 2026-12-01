package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

const (
	maintenanceDirName  = "maintenance"
	maintenanceReceiptV = 1
	maxReceiptBytes     = 64 << 10
)

// errReceiptProofRetained means a clean receipt was renamed into place but
// could not be invalidated after a post-rename publication failure. The caller
// must not release its authorization locks until invalidation is confirmed.
var errReceiptProofRetained = errors.New("maintenance_receipt_proof_retained")

// The filesystem operations are minimal package seams so post-rename failure
// paths are deterministic in tests. Production always uses the OS calls.
var (
	receiptSyncDir       = syncReceiptDirectory
	receiptRemove        = os.Remove
	receiptTruncate      = truncateReceiptFile
	receiptRetryInterval = 100 * time.Millisecond
)

func receiptPath(stateDir string, operation lifecycle.OperationID) string {
	return filepath.Join(stateDir, maintenanceDirName, operation.String()+".json")
}

func truncateReceiptFile(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(0); err != nil {
		return err
	}
	return f.Sync()
}

// invalidateReceipt removes the published proof, or truncates it so it cannot
// decode as a clean receipt, and fsyncs the directory. It reports success only
// when the target is absent or a zero-length regular file and the directory sync
// also succeeds.
func invalidateReceipt(dir, target string) error {
	var first error
	if err := receiptRemove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		first = err
		info, statErr := os.Lstat(target)
		if statErr != nil {
			if !errors.Is(statErr, os.ErrNotExist) {
				return errors.Join(first, statErr)
			}
		} else {
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				return errors.Join(first, errors.New("receipt_invalidation_unconfirmed"))
			}
			if err := receiptTruncate(target); err != nil {
				return errors.Join(first, err)
			}
		}
	}
	info, err := os.Lstat(target)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() != 0 {
			return errors.Join(first, errors.New("receipt_invalidation_unconfirmed"))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.Join(first, err)
	}
	if err := receiptSyncDir(dir); err != nil {
		return errors.Join(first, err)
	}
	return nil
}

// writeMaintenanceReceipt atomically publishes the clean automatic-exit proof
// at the fixed <state>/maintenance/<operation-id>.json path. The directory and
// file are private, the bytes are fsynced before rename, the directory is
// fsynced after rename, and an existing receipt is never overwritten. Only a
// successful return is a clean proof.
func writeMaintenanceReceipt(stateDir string, receipt lifecycle.ExitReceipt) error {
	if receipt.Mode != lifecycle.ExitModeMaintenance {
		return errors.New("maintenance_receipt_invalid")
	}
	return writeExitReceipt(stateDir, receipt)
}

// writeExitReceipt publishes any clean exit receipt. Manual modes share the same
// fixed path but their mode can never authorize an automatic resume.
func writeExitReceipt(stateDir string, receipt lifecycle.ExitReceipt) error {
	if receipt.Version != maintenanceReceiptV || !receipt.Clean {
		return errors.New("maintenance_receipt_invalid")
	}
	switch receipt.Mode {
	case lifecycle.ExitModeMaintenance, lifecycle.ExitModeManualStop, lifecycle.ExitModeManualRestart:
	default:
		return errors.New("maintenance_receipt_invalid")
	}
	if _, err := lifecycle.ParseOperationID(receipt.OperationID.String()); err != nil {
		return errors.New("maintenance_receipt_invalid")
	}
	if receipt.Identity.Validate() != nil || receipt.Build.Validate() != nil || receipt.LaunchFingerprint == "" {
		return errors.New("maintenance_receipt_invalid")
	}
	raw, err := json.Marshal(receipt)
	if err != nil || len(raw) > maxReceiptBytes {
		return errors.New("maintenance_receipt_invalid")
	}

	dir := filepath.Join(stateDir, maintenanceDirName)
	if err := platform.EnsurePrivateDir(dir); err != nil {
		return err
	}
	target := receiptPath(stateDir, receipt.OperationID)
	if _, err := os.Lstat(target); err == nil {
		return fmt.Errorf("maintenance receipt already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	f, err := platform.CreatePrivateTemp(dir, ".receipt-*")
	if err != nil {
		return err
	}
	temp := f.Name()
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
		_ = os.Remove(temp)
	}()
	if _, err := f.Write(raw); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		closed = true
		return err
	}
	closed = true
	if err := platform.VerifyPrivateFile(temp); err != nil {
		return err
	}
	if err := os.Rename(temp, target); err != nil {
		return err
	}
	if err := receiptSyncDir(dir); err != nil {
		// The rename is visible. Invalidate it before returning so a failed
		// publication cannot leave a clean proof behind. If invalidation is not
		// confirmed, the caller receives a fail-closed sentinel and must retain
		// authorization until the proof is gone.
		if invErr := invalidateReceipt(dir, target); invErr != nil {
			return errors.Join(errReceiptProofRetained, err, invErr)
		}
		return err
	}
	return nil
}

func syncReceiptDirectory(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		if runtime.GOOS == "windows" {
			return nil
		}
		return err
	}
	return nil
}
