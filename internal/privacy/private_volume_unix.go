//go:build unix

package privacy

import (
	"os"
	"syscall"
)

// sameVolume reports whether the two pinned directories live on the same
// filesystem device. Durability barriers cannot be inferred across volumes.
func sameVolume(a, b *os.Root) (bool, error) {
	ai, err := a.Stat(".")
	if err != nil {
		return false, err
	}
	bi, err := b.Stat(".")
	if err != nil {
		return false, err
	}
	as, ok := ai.Sys().(*syscall.Stat_t)
	if !ok {
		return false, nil
	}
	bs, ok := bi.Sys().(*syscall.Stat_t)
	if !ok {
		return false, nil
	}
	return as.Dev == bs.Dev, nil
}
