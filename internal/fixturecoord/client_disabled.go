//go:build !lifecyclefixture || !darwin

package fixturecoord

import (
	"context"
	"io"
	"os"
)

// Normal builds do not read environment, files or sockets for this protocol.
func Admit(Admission) error                                           { return nil }
func Prearm(context.Context, Plan) (*Attempt, error)                  { return nil, nil }
func (a *Attempt) Started(context.Context, *os.Process, string) error { return nil }
func (a *Attempt) Joined(int)                                         {}
func Checkpoint(context.Context, CheckpointFact) error                { return nil }
func Fence() error                                                    { return nil }
func Inspect(io.ReaderAt) (io.ReaderAt, func(), error)                { return nil, func() {}, ErrUnsupported }

func PrepareLaunch(context.Context, string, string, []string, []string, string, uint64, uint64) (*Attempt, error) {
	return nil, nil
}

func IsFixture() bool { return false }

func AdmitFixedLaunch(context.Context, string, string, []string, []string, string, uint64, uint64) (*LaunchAdmission, error) {
	return nil, nil
}
func (a *LaunchAdmission) Prepare(context.Context, *FixedStdio) (*Attempt, error) { return nil, nil }
