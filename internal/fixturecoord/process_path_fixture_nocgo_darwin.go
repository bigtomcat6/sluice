//go:build lifecyclefixture && darwin && !cgo

package fixturecoord

func processExecutablePath(int) (string, error) { return "", ErrUnsupported }

func identityAdapterAvailable() bool { return false }
