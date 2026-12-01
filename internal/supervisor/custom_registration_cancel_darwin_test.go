//go:build darwin

package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// TestCustomRegistrationRealStageCancellation keeps the production staging
// owner in the path. The worker's real context expires first, then the actual
// coreruntime.StageCustom returns that context-caused failure. The accepted
// reservation must survive until the writer returns, and the returned
// cancellation cause must be classified as such without trusting ctx.Err.
func TestCustomRegistrationRealStageCancellation(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, _ := customRegistrationServer(t)
	paths := server.opts.Paths
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	router, raw := writeCustomRouter(t, "")
	settingsRevision := lifecycle.Revision(23)
	snapshot := writeCustomSnapshot(t, paths, id, settingsRevision, router)
	request := customRegisterRequest(id, 1, settingsRevision, sha256HexForTest(snapshot))

	customStageCancelBudget = 20 * time.Millisecond
	started := make(chan struct{})
	contextDone := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	customStage = func(ctx context.Context, source string, runtimePaths platform.RuntimePaths) (coreruntime.Candidate, error) {
		close(started)
		<-ctx.Done()
		close(contextDone)
		<-release
		// Same context, same staging owner, after the budget expired.
		return coreruntime.StageCustom(ctx, source, runtimePaths)
	}

	accepted := replyAccepted(t, server.Handle(context.Background(), request))
	if accepted.AcceptedRevision != 2 {
		t.Fatalf("accepted revision = %d", accepted.AcceptedRevision)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not start")
	}
	select {
	case <-contextDone:
	case <-time.After(10 * time.Second):
		t.Fatal("cancel budget did not request cancellation")
	}
	// The real writer has not returned yet, so cancellation cannot release the
	// accepted execution or its reservation.
	journal := server.currentJournal()
	if journal.Execution == nil || journal.Execution.OperationID != id {
		t.Fatal("cancel released the active writer reservation")
	}
	if got := server.Reserved(); got != lifecycle.MethodRegisterCustom {
		t.Fatalf("reservation = %q, want %q", got, lifecycle.MethodRegisterCustom)
	}
	active := queryCustomOperation(t, server, id)
	if active.Record == nil || active.Record.State != lifecycle.CoordinationStateAccepted ||
		active.Record.CompletedRevision != nil || active.Record.ResultCode != "" {
		t.Fatalf("cancel terminalized before the writer returned: %+v", active.Record)
	}

	once.Do(func() { close(release) })
	record := waitCustomResultState(t, server, id, lifecycle.CoordinationStateFailed)
	if record.ResultCode != lifecycle.CoordinationResultCustomRegistrationCancel {
		t.Fatalf("real cancelled staging result = %q, want %q", record.ResultCode, lifecycle.CoordinationResultCustomRegistrationCancel)
	}
	if record.Candidate != nil {
		t.Fatalf("cancelled staging reported a candidate: %+v", record.Candidate)
	}
	waitFor(t, 10*time.Second, func() bool {
		journal := server.currentJournal()
		return journal.Execution == nil && server.Reserved() == ""
	})
	entries, err := os.ReadDir(paths.VersionsDir)
	if err != nil {
		t.Fatal(err)
	}
	buildID := "custom-" + sha256HexForTest(raw)
	for _, entry := range entries {
		if entry.Name() == buildID {
			t.Fatal("cancelled real staging published a version")
		}
	}
	waitOnlyInputSnapshot(t, paths, id)
}

// TestCustomRegistrationSourceChangeWithCancelledBudget proves a genuine
// source-change return is not relabelled as cancellation merely because the
// worker budget fired, and that the accepted writer stays reserved until it
// actually returns.
func TestCustomRegistrationSourceChangeWithCancelledBudget(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, _ := customRegistrationServer(t)
	paths := server.opts.Paths
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	router, _ := writeCustomRouter(t, "")
	settingsRevision := lifecycle.Revision(29)
	snapshot := writeCustomSnapshot(t, paths, id, settingsRevision, router)
	request := customRegisterRequest(id, 1, settingsRevision, sha256HexForTest(snapshot))

	genuine := &coreruntime.StageError{Code: coreruntime.CodeSourceChanged}
	if genuine.Error() != coreruntime.CodeSourceChanged {
		t.Fatalf("source-change error text = %q, want redacted %q", genuine.Error(), coreruntime.CodeSourceChanged)
	}
	if errors.Is(genuine, context.Canceled) || errors.Is(genuine, context.DeadlineExceeded) {
		t.Fatalf("genuine source change satisfies a cancellation check: %v", genuine)
	}

	customStageCancelBudget = 20 * time.Millisecond
	started := make(chan struct{})
	contextDone := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	customStage = func(ctx context.Context, source string, runtimePaths platform.RuntimePaths) (coreruntime.Candidate, error) {
		close(started)
		<-ctx.Done()
		close(contextDone)
		<-release
		return coreruntime.Candidate{}, genuine
	}

	accepted := replyAccepted(t, server.Handle(context.Background(), request))
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not start")
	}
	select {
	case <-contextDone:
	case <-time.After(10 * time.Second):
		t.Fatal("cancel budget did not request cancellation")
	}
	journal := server.currentJournal()
	if journal.Execution == nil || journal.Execution.OperationID != id {
		t.Fatal("cancel released the active writer reservation")
	}
	if got := server.Reserved(); got != lifecycle.MethodRegisterCustom {
		t.Fatalf("reservation = %q, want %q", got, lifecycle.MethodRegisterCustom)
	}
	if active := queryCustomOperation(t, server, id); active.Record == nil ||
		active.Record.State != lifecycle.CoordinationStateAccepted {
		t.Fatalf("accepted writer was terminalized before its return: %+v", active.Record)
	}

	once.Do(func() { close(release) })
	record := waitCustomResultState(t, server, id, lifecycle.CoordinationStateFailed)
	if record.ResultCode != coreruntime.CodeSourceChanged {
		t.Fatalf("genuine source change with cancelled budget = %q, want %q", record.ResultCode, coreruntime.CodeSourceChanged)
	}
	if record.ResultCode == lifecycle.CoordinationResultCustomRegistrationCancel {
		t.Fatal("genuine source change was relabelled as cancellation")
	}
	if record.CompletedRevision == nil || *record.CompletedRevision != accepted.AcceptedRevision+1 {
		t.Fatalf("completed revision = %v, accepted = %d", record.CompletedRevision, accepted.AcceptedRevision)
	}
	waitFor(t, 10*time.Second, func() bool {
		journal := server.currentJournal()
		return journal.Execution == nil && server.Reserved() == ""
	})
	waitOnlyInputSnapshot(t, paths, id)
}

// TestCustomRegistrationLateCancellationKeepsConfirmedSuccess proves a staging
// pass that publishes and confirms a durable candidate wins even after the
// cancellation budget fired.
func TestCustomRegistrationLateCancellationKeepsConfirmedSuccess(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, _ := customRegistrationServer(t)
	paths := server.opts.Paths
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	router, raw := writeCustomRouter(t, "")
	settingsRevision := lifecycle.Revision(31)
	snapshot := writeCustomSnapshot(t, paths, id, settingsRevision, router)
	request := customRegisterRequest(id, 1, settingsRevision, sha256HexForTest(snapshot))

	customStageCancelBudget = 50 * time.Millisecond
	contextExpired := make(chan error, 1)
	var once sync.Once
	released := make(chan struct{})
	t.Cleanup(func() { once.Do(func() { close(released) }) })
	customStage = func(ctx context.Context, source string, runtimePaths platform.RuntimePaths) (coreruntime.Candidate, error) {
		// The real production staging owner publishes and confirms the
		// candidate, then the cancellation budget expires before the worker
		// inspects the returned success.
		candidate, err := coreruntime.StageCustom(context.WithoutCancel(ctx), source, runtimePaths)
		<-ctx.Done()
		contextExpired <- ctx.Err()
		<-released
		return candidate, err
	}

	replyAccepted(t, server.Handle(context.Background(), request))
	var expired error
	select {
	case expired = <-contextExpired:
	case <-time.After(10 * time.Second):
		t.Fatal("cancel budget did not request cancellation")
	}
	if !errors.Is(expired, context.DeadlineExceeded) {
		t.Fatalf("worker context expiry = %v, want deadline exceeded", expired)
	}
	once.Do(func() { close(released) })

	record := waitCustomResultState(t, server, id, lifecycle.CoordinationStateCompleted)
	if record.ResultCode != lifecycle.CoordinationResultCustomRegistered || record.Candidate == nil {
		t.Fatalf("late cancellation discarded a confirmed candidate: %+v", record)
	}
	if record.Candidate.Build.BinarySHA256 != sha256HexForTest(raw) {
		t.Fatalf("completed candidate = %+v", record.Candidate)
	}
	waitFor(t, 10*time.Second, func() bool {
		journal := server.currentJournal()
		return journal.Execution == nil && server.Reserved() == ""
	})
	if _, err := os.Lstat(filepath.Join(paths.VersionsDir, record.Candidate.CandidateID)); err != nil {
		t.Fatalf("confirmed published version is missing: %v", err)
	}
}
