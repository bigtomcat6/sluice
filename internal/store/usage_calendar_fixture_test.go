package store

import (
	"testing"
	"time"
)

// Epoch-based fixtures assert UTC dates. Keep their timezone explicit while
// other calendar tests exercise local timezone and boundary changes.
func useUTCForCalendarEpochFixture(t *testing.T) {
	t.Helper()
	previous := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = previous })
}
