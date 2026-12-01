//go:build !unix && !windows

package privacy

import "os"

// sameVolume has no platform volume identity on these targets. The supported
// build targets are Unix and Windows; this keeps the package buildable without
// claiming a durability guarantee elsewhere.
func sameVolume(a, b *os.Root) (bool, error) {
	return true, nil
}
