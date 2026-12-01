//go:build unix

package credentials

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"sluice/internal/platform"
)

// A FIFO destination must be rejected without blocking or being followed. This
// test is Unix-only because syscall.Mkfifo only exists on Unix; the portable
// accounts tests must still compile for Windows.
func TestAccountsAtomicFIFOTargetRejected(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "accounts.json")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := WriteAccounts(path, sampleAccountFile())
	if err == nil || res.Committed {
		t.Fatalf("fifo target accepted: %+v", res)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatal("fifo target was followed or replaced")
	}
	assertNoAccountsTemp(t, dir)
}

// A staging pathname swapped to a symlink before rename must be rejected: the
// symlink's own identity differs from the descriptor that was written.
func TestAccountsStagingSymlinkSourceRejected(t *testing.T) {
	path := newAccountsPath(t)
	mustWriteAccounts(t, path, sampleAccountFile())
	decoy := filepath.Join(filepath.Dir(path), "decoy.json")
	writeAccountsRaw(t, decoy, `{"version":1,"accounts":[],"retired":[]}`)

	prev := newAccountsTemp
	newAccountsTemp = func(dir string) (accountsTempFile, error) {
		f, err := platform.CreatePrivateTemp(dir, accountsTempPattern)
		if err != nil {
			return nil, err
		}
		return &swapTempFile{f: f, swap: func(staging string) {
			_ = os.Remove(staging)
			_ = os.Symlink(decoy, staging)
		}}, nil
	}
	t.Cleanup(func() { newAccountsTemp = prev })

	res, err := WriteAccounts(path, sampleAccountFile())
	if err == nil || res.Committed {
		t.Fatalf("symlinked staging source was published: %+v", res)
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatal("destination was replaced by a symlink")
	}
	if _, err := platform.ReadPrivateFile(path, maxAccountsFileBytes); err != nil {
		t.Fatalf("destination privacy changed: %v", err)
	}
	assertNoAccountsTemp(t, filepath.Dir(path))
}
