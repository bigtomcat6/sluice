//go:build !darwin && !routertest

package app

import (
	"os"
	"testing"
)

// TestMain owns the process-wide migrated fixture seed lifecycle on hosts whose
// platform-specific or routertest TestMain does not apply. It adds no test
// behavior of its own.
func TestMain(m *testing.M) {
	cleanupEnvironment, err := isolateAppTestEnvironment()
	if err != nil {
		os.Exit(1)
	}
	code := m.Run()
	cleanupFixtureStore()
	cleanupEnvironment()
	os.Exit(code)
}
