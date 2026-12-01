//go:build windows

package supervisor

import (
	"context"
	"errors"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// Windows does not implement the independent manager process in this release.
// These declarations keep the existing router CLI cross-compilable and never
// pretend that PID-based signalling or named pipes are equivalent.

const ForceMinElapsed = 35 * time.Second

const (
	ObservationAbsent  = "absent"
	ObservationRunning = "running"
	ObservationExited  = "exited"
)

var (
	ErrProcessOwned       = errors.New("supervisor unsupported")
	ErrProcessNotRunning  = errors.New("supervisor unsupported")
	ErrProcessNotVerified = errors.New("supervisor unsupported")
	ErrStopNotCurrent     = errors.New("supervisor unsupported")
	ErrChildExited        = errors.New("supervisor unsupported")
	ErrForceEarly         = errors.New("supervisor unsupported")
	ErrForceAlreadySent   = errors.New("supervisor unsupported")
	ErrChildCheck         = errors.New("supervisor unsupported")
)

type LaunchSpec struct {
	Path                            string
	FixtureOperation                string
	FixtureRevision, FixtureOrdinal uint64
	Args                            []string
	Env                             []string
	ConfigPath                      string
	StateDir                        string
	LogPath                         string
	Build                           lifecycle.Build
}

type ChildIdentity = lifecycle.Identity

type Observation struct {
	State    string
	Verified bool
	Identity *lifecycle.Identity
	Build    lifecycle.Build
	ExitCode *int
}

type ProcessHostOptions struct {
	Verify     func(string) error
	Now        func() time.Time
	CheckChild func() error
}

type ProcessHost struct{}

func (*ProcessHost) setTestRuntimeObserver(*testRuntimeObserver) {}

func NewProcessHost(ProcessHostOptions) (*ProcessHost, error) {
	return nil, platformErrorUnsupported()
}

func (*ProcessHost) Start(context.Context, LaunchSpec) (ChildIdentity, error) {
	return ChildIdentity{}, platformErrorUnsupported()
}

func (*ProcessHost) Observe(context.Context) (Observation, error) {
	return Observation{}, platformErrorUnsupported()
}

func (*ProcessHost) ForceStop(lifecycle.Identity, lifecycle.OperationID) (bool, error) {
	return true, platformErrorUnsupported()
}

func (*ProcessHost) LiveObservation() Observation { return Observation{State: ObservationAbsent} }
func (*ProcessHost) retainedCoreFacts(lifecycle.Identity) (CoreFacts, bool) {
	return CoreFacts{}, false
}
func (*ProcessHost) StopElapsed(lifecycle.OperationID, lifecycle.Identity) (time.Duration, bool) {
	return 0, false
}
func (*ProcessHost) LiveIdentity() (lifecycle.Identity, bool) { return lifecycle.Identity{}, false }

func (*ProcessHost) gracefulStop(lifecycle.OperationID, lifecycle.Identity) error {
	return platformErrorUnsupported()
}

func (*ProcessHost) ForceEligibility(lifecycle.OperationID, lifecycle.Identity) (time.Duration, bool, error) {
	return 0, false, platformErrorUnsupported()
}

func (*ProcessHost) WaitExit(context.Context, lifecycle.Identity, time.Duration) (int, error) {
	return 0, platformErrorUnsupported()
}

func (*ProcessHost) ForceSignalCount() int { return 0 }

func (*ProcessHost) StartCount() int { return 0 }

func (*ProcessHost) BindCoreFacts(ChildIdentity, CoreFacts) error {
	return platformErrorUnsupported()
}

func (*ProcessHost) OwnershipIdentity() (ChildIdentity, bool) {
	return ChildIdentity{}, false
}

func (*ProcessHost) Close() {}

func platformErrorUnsupported() error {
	_, err := platform.ResolveRuntimePaths("", "")
	return err
}
