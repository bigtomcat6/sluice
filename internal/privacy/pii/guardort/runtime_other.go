//go:build !darwin

package guardort

import "sluice/internal/platform"

func AuthorizedRuntimePaths() (platform.RuntimePaths, error) {
	return platform.RuntimePaths{}, ErrUnavailable
}

func VerifyRuntimeVersion(platform.RuntimePaths, string) error { return ErrUnavailable }

func noACLGrants(string) bool { return true } // Resolve is disabled off Darwin.
