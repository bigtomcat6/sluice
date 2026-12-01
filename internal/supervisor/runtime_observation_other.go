//go:build !darwin

package supervisor

import (
	"errors"
	"os"
)

// Values come only from a successful fixed Start; the wrapper does not grant
// ownership and never aliases the host-owned Process released by its reaper.
type runtimeObservationChild struct {
	pid    int
	handle *os.Process
}

type testRuntimeObserver struct{}
type testRuntimeObservationAttempt struct{}

func newTestRuntimeObserver(enabled bool, _ string) *testRuntimeObserver {
	if !enabled {
		return nil
	}
	return &testRuntimeObserver{}
}
func (o *testRuntimeObserver) begin(string, string) *testRuntimeObservationAttempt {
	if o == nil {
		return nil
	}
	return &testRuntimeObservationAttempt{}
}
func (a *testRuntimeObservationAttempt) finish(runtimeObservationChild, string) error {
	if a == nil {
		return nil
	}
	return errors.New("isolated creation observation unsupported on this platform")
}
func (o *testRuntimeObserver) trackingIncomplete() bool { return o != nil }
