//go:build unix

package opendesign

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"sluice/internal/platform"
)

func TestStorePrivateFIFO(t *testing.T) {
	dir := newQuotaTestDir(t)
	path := filepath.Join(dir, "quota-accounts.json")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}

	readDone := make(chan error, 1)
	go func() {
		_, err := ReadBindings(path)
		readDone <- err
	}()
	select {
	case err := <-readDone:
		if err == nil {
			t.Fatal("FIFO source accepted")
		}
		assertFixedStoreError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("FIFO read blocked")
	}

	result, err := WriteBindings(context.Background(), path, sampleQuotaBindings())
	if err == nil || result.Committed {
		t.Fatalf("FIFO target accepted: %+v, %v", result, err)
	}
	assertFixedStoreError(t, err)
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatal("FIFO target was followed, replaced, or repaired")
	}
	assertNoQuotaTemp(t, dir)
}

func TestStorePrivateSymlinkTarget(t *testing.T) {
	dir := newQuotaTestDir(t)
	path := filepath.Join(dir, "quota-accounts.json")
	decoy := filepath.Join(dir, "decoy.json")
	writeQuotaRaw(t, decoy, quotaDocumentJSON())
	decoyBefore := readQuotaRaw(t, decoy)
	if err := os.Symlink(decoy, path); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	if _, err := ReadBindings(path); err == nil {
		t.Fatal("symlink source accepted")
	} else {
		assertFixedStoreError(t, err)
	}
	result, err := WriteBindings(context.Background(), path, sampleQuotaBindings())
	if err == nil || result.Committed {
		t.Fatalf("symlink target accepted: %+v, %v", result, err)
	}
	assertFixedStoreError(t, err)
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink target was followed or replaced")
	}
	if after := readQuotaRaw(t, decoy); !bytes.Equal(decoyBefore, after) {
		t.Fatal("symlink decoy was modified")
	}
	assertNoQuotaTemp(t, dir)
}

type swapQuotaTempFile struct {
	f    *os.File
	swap func(staging string)
}

func (x *swapQuotaTempFile) Name() string               { return x.f.Name() }
func (x *swapQuotaTempFile) Stat() (os.FileInfo, error) { return x.f.Stat() }
func (x *swapQuotaTempFile) Write(data []byte) (int, error) {
	return x.f.Write(data)
}
func (x *swapQuotaTempFile) Sync() error { return x.f.Sync() }
func (x *swapQuotaTempFile) Hold() (*os.File, error) {
	return platform.HoldOpenFile(x.f)
}
func (x *swapQuotaTempFile) Close() error {
	err := x.f.Close()
	if x.swap != nil {
		x.swap(x.f.Name())
		x.swap = nil
	}
	return err
}

func TestStoreStagingSymlinkSourceRejected(t *testing.T) {
	dir := newQuotaTestDir(t)
	path := filepath.Join(dir, "quota-accounts.json")
	mustWriteQuotaBindings(t, path, sampleQuotaBindings()[:1])
	before := readQuotaRaw(t, path)
	decoy := filepath.Join(dir, "decoy.json")
	writeQuotaRaw(t, decoy, quotaDocumentJSON())
	decoyBefore := readQuotaRaw(t, decoy)

	prev := newQuotaAccountsTemp
	newQuotaAccountsTemp = func(dir string) (quotaAccountsTempFile, error) {
		f, err := platform.CreatePrivateTemp(dir, quotaAccountsTempPattern)
		if err != nil {
			return nil, err
		}
		return &swapQuotaTempFile{f: f, swap: func(staging string) {
			_ = os.Remove(staging)
			_ = os.Symlink(decoy, staging)
		}}, nil
	}
	t.Cleanup(func() { newQuotaAccountsTemp = prev })

	result, err := WriteBindings(context.Background(), path, sampleQuotaBindings())
	if err == nil || result.Committed {
		t.Fatalf("symlinked staging source was published: %+v, %v", result, err)
	}
	assertFixedStoreError(t, err)
	if after := readQuotaRaw(t, path); !bytes.Equal(before, after) {
		t.Fatal("destination changed after a rejected staging source")
	}
	if after := readQuotaRaw(t, decoy); !bytes.Equal(decoyBefore, after) {
		t.Fatal("staging decoy was modified")
	}
	assertNoQuotaTemp(t, dir)
}
