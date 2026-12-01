package opendesign

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"sluice/internal/platform"
)

const (
	// quotaAccountsTempPattern names the private staging file replaced
	// atomically.
	quotaAccountsTempPattern = ".quota-accounts-*.tmp"

	// quotaAccountsDirSyncWarning is the fixed post-commit warning for a failed
	// directory fsync; the rename commit point already succeeded.
	quotaAccountsDirSyncWarning = "quota_accounts_directory_sync_failed"
)

// quotaAccountsTempFile is the narrow seam over the staging file so each
// pipeline stage can fail deterministically in tests.
type quotaAccountsTempFile interface {
	Name() string
	Stat() (os.FileInfo, error)
	Write([]byte) (int, error)
	Sync() error
	Hold() (*os.File, error)
	Close() error
}

// quotaAccountsStagingFile implements quotaAccountsTempFile for the real
// platform temp file and exposes the descriptor hold the pipeline needs before
// closing.
type quotaAccountsStagingFile struct{ *os.File }

// Hold pins the staging inode across Close so a same-path replacement cannot
// recycle it before the source-identity check.
func (f quotaAccountsStagingFile) Hold() (*os.File, error) {
	return platform.HoldOpenFile(f.File)
}

var (
	quotaAccountsLstat  = os.Lstat
	quotaAccountsRename = os.Rename
	quotaAccountsRemove = os.Remove

	// quotaAccountsFileIdentity captures a stable identity from a no-follow
	// descriptor. It is called for the destination before staging so a platform
	// whose pathname stat resolves file IDs lazily cannot resolve both the
	// before and after values against a replacement introduced during staging.
	// On Unix the before snapshot pins the inode open across staging, so a
	// remove-and-recreate cannot recycle the identity being compared.
	quotaAccountsFileIdentity = platform.PrivateFileIdentity

	// newQuotaAccountsTemp creates a staging file with the OS-aware private
	// policy already applied (0600 on Unix, current-user owner and protected
	// DACL on Windows) so Windows never relies on chmod.
	newQuotaAccountsTemp = func(dir string) (quotaAccountsTempFile, error) {
		f, err := platform.CreatePrivateTemp(dir, quotaAccountsTempPattern)
		if err != nil {
			return nil, err
		}
		return quotaAccountsStagingFile{f}, nil
	}

	syncQuotaAccountsDir = syncQuotaDirectory
)

// syncQuotaDirectory flushes a directory entry so a rename survives a crash.
// Platforms where directory fsync is unsupported surface that as a post-commit
// warning rather than a failed commit.
func syncQuotaDirectory(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// writeQuotaBindingsAtomic performs temp write -> file fsync -> close ->
// target identity checks -> rename -> directory fsync. Rename is the logical
// commit point. A failure before or at rename leaves the old file untouched with
// no residue; a directory fsync failure after rename is a success carrying a
// warning. A cancelled ctx aborts before the rename only; the committed
// document is never rolled back by ctx.
func writeQuotaBindingsAtomic(ctx context.Context, path string, raw []byte) (CommitResult, error) {
	dir := filepath.Dir(path)
	if err := platform.EnsurePrivateDir(dir); err != nil {
		return CommitResult{}, quotaStoreError()
	}

	// Capture the destination identity before staging. A pathname-only stat
	// (notably on Windows) can defer file-ID resolution until os.SameFile, at
	// which point both the "before" and "after" values would describe a
	// replacement introduced during staging. An insecure existing destination
	// is rejected here, never chmodded or silently repaired by replacement.
	before, beforeErr := quotaAccountsFileIdentity(path)
	if beforeErr == nil {
		defer before.Close()
	}
	if beforeErr != nil && !errors.Is(beforeErr, os.ErrNotExist) {
		return CommitResult{}, quotaStoreError()
	}

	f, err := newQuotaAccountsTemp(dir)
	if err != nil {
		return CommitResult{}, quotaStoreError()
	}
	stagingPath := f.Name()
	stagingInfo, err := f.Stat()
	if err != nil {
		f.Close()
		quotaAccountsRemove(stagingPath)
		return CommitResult{}, quotaStoreError()
	}
	closed := false
	cleanup := func() {
		if closed {
			quotaAccountsRemove(stagingPath)
			return
		}
		closed = true
		f.Close()
		quotaAccountsRemove(stagingPath)
	}
	if _, err := f.Write(raw); err != nil {
		cleanup()
		return CommitResult{}, quotaStoreError()
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return CommitResult{}, quotaStoreError()
	}
	// The write descriptor is about to close, but the source-identity check
	// below must still observe the inode that was written. Keep a duplicate
	// descriptor open so a same-path replacement cannot recycle it.
	hold, holdErr := f.Hold()
	if holdErr != nil {
		cleanup()
		return CommitResult{}, quotaStoreError()
	}
	if hold != nil {
		defer hold.Close()
	}
	if err := f.Close(); err != nil {
		closed = true
		quotaAccountsRemove(stagingPath)
		return CommitResult{}, quotaStoreError()
	}
	closed = true

	// The staging pathname must still name the private regular file that was
	// written. A symlink, FIFO, other file or lowered privacy is refused, and
	// only our own staging path is ever removed.
	sourceNow, sourceErr := quotaAccountsLstat(stagingPath)
	if sourceErr != nil || !os.SameFile(stagingInfo, sourceNow) ||
		sourceNow.Mode()&os.ModeSymlink != 0 || !sourceNow.Mode().IsRegular() {
		quotaAccountsRemove(stagingPath)
		return CommitResult{}, quotaStoreError()
	}
	if err := platform.VerifyPrivateFile(stagingPath); err != nil {
		quotaAccountsRemove(stagingPath)
		return CommitResult{}, quotaStoreError()
	}

	// Both identities come from no-follow descriptors, so this comparison does
	// not re-resolve either side against a pathname that staged work replaced.
	// The before snapshot remains open on Unix, so a recycled inode cannot make
	// the replacement compare equal.
	after, afterErr := quotaAccountsFileIdentity(path)
	if afterErr == nil {
		defer after.Close()
	}
	if beforeErr == nil {
		if afterErr != nil || !os.SameFile(before.Info(), after.Info()) {
			quotaAccountsRemove(stagingPath)
			return CommitResult{}, quotaStoreError()
		}
	} else if afterErr == nil {
		quotaAccountsRemove(stagingPath)
		return CommitResult{}, quotaStoreError()
	} else if !errors.Is(afterErr, os.ErrNotExist) {
		quotaAccountsRemove(stagingPath)
		return CommitResult{}, quotaStoreError()
	}

	// The logical commit point. A client cancellation observed here abandons the
	// staged file and leaves the old file untouched; after this rename the
	// document is committed and ctx must not roll it back.
	if err := ctx.Err(); err != nil {
		quotaAccountsRemove(stagingPath)
		return CommitResult{}, err
	}
	if err := quotaAccountsRename(stagingPath, path); err != nil {
		quotaAccountsRemove(stagingPath)
		return CommitResult{}, quotaStoreError()
	}

	result := CommitResult{Committed: true, Warnings: []string{}}
	if err := syncQuotaAccountsDir(dir); err != nil {
		result.Warnings = append(result.Warnings, quotaAccountsDirSyncWarning)
	}
	return result, nil
}
