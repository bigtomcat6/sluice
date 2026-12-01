//go:build unix

package platform

import "os"

// NewPreflightWorkspace retains the V1 Unix disposable-copy behavior. Hostile
// custom TMPDIR ancestor/path hardening is deferred; Windows uses a separate
// handle-bound implementation.
func NewPreflightWorkspace() (string, func() error, error) {
	dir, err := os.MkdirTemp("", "router-preflight-")
	if err != nil {
		return "", nil, err
	}
	return dir, func() error { return os.RemoveAll(dir) }, nil
}
