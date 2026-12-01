//go:build !darwin

package pii

import "errors"

// The explicit artifact trial is currently macOS-root gated. Never manufacture
// identity or zero RSS on another platform; fake sampling remains portable.
func trialProcessIdentity(pid int) ([32]byte, error) {
	return [32]byte{}, errors.New("rss_platform_unknown")
}
