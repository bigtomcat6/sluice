//go:build windows

package privacy

import (
	"os"
	"syscall"
)

// sameVolume reports whether the two pinned directories live on the same
// Windows volume. Durability barriers cannot be inferred across volumes.
func sameVolume(a, b *os.Root) (bool, error) {
	af, err := a.Open(".")
	if err != nil {
		return false, err
	}
	defer af.Close()
	bf, err := b.Open(".")
	if err != nil {
		return false, err
	}
	defer bf.Close()
	var ai, bi syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(af.Fd()), &ai); err != nil {
		return false, err
	}
	if err := syscall.GetFileInformationByHandle(syscall.Handle(bf.Fd()), &bi); err != nil {
		return false, err
	}
	return ai.VolumeSerialNumber == bi.VolumeSerialNumber, nil
}
