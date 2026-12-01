//go:build darwin

package supervisor

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// TestManagerHandoffV2Sequence drives the real locked Run path in-process: the
// accepted binding is claimed, a private endpoint is established, the original
// operation completes, and only then does the manager serve. This is explicit
// unit/Options evidence; the real CLI child proof belongs to checkpoint B3.
func TestManagerHandoffV2Sequence(t *testing.T) {
	opts := testOptions(t, nil)
	paths := opts.Paths
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	verified, manifest, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	seed := seedAcceptedHandoff(t, store, verified.Build, manifestSHA)
	opts.Store = nil
	opts.Store = store
	opts.Build = verified.Build
	opts.ManagerIPC = manifest.ManagerIPC
	opts.Capabilities = managerFixtureCapabilities()
	opts.ManagerPath = verified.Path
	opts.ManifestSHA256 = manifestSHA
	opts.HandoffBinding = &seed.binding

	ready := make(chan struct{}, 1)
	opts.Ready = func() { ready <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, opts) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("bound successor exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("bound successor did not become ready")
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Execution != nil {
		t.Fatalf("handoff execution survived completion: %+v", journal.Execution)
	}
	result, ok := journal.CoordinationResults[opA]
	if !ok || result.State != lifecycle.CoordinationStateCompleted ||
		result.ResultCode != lifecycle.CoordinationResultHandoffCompleted ||
		result.CompletedRevision == nil {
		t.Fatalf("completed handoff result = %+v", result)
	}
	if *result.CompletedRevision != seed.journal.Revision+2 {
		t.Fatalf("completed revision = %d, want %d", *result.CompletedRevision, seed.journal.Revision+2)
	}
	if _, err := os.Stat(paths.ManagerSocketPath); err != nil {
		t.Fatalf("bound successor did not establish its endpoint: %v", err)
	}
	// The manager is live and serves the original completed operation.
	conn := dialSocket(t, paths.ManagerSocketPath)
	writeFrame(t, conn, lifecycle.Request{V: 1, ID: lifecycle.OperationID("55555555555555555555555555555555"),
		Method: lifecycle.MethodOperationResult, Payload: &lifecycle.OperationResultPayload{OperationID: opA}})
	reply := mustReadFrame(t, conn)
	conn.Close()
	resultOut, ok := reply.Result.(*lifecycle.OperationResult)
	if reply.Error != nil || !ok || resultOut.Record == nil || resultOut.Record.State != lifecycle.CoordinationStateCompleted {
		t.Fatalf("operation result reply = %+v", reply)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("bound successor exit = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("bound successor did not stop")
	}
}

// TestManagerHandoffV2RequestsBeforeComplete proves no ordinary request is served
// before complete: the terminal commit is forced to fail, so the manager must
// exit with no endpoint and no accepted work.
func TestManagerHandoffV2RequestsBeforeComplete(t *testing.T) {
	opts := testOptions(t, nil)
	paths := opts.Paths
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	verified, manifest, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	seed := seedAcceptedHandoff(t, store, verified.Build, manifestSHA)
	opts.Store = store
	opts.Build = verified.Build
	opts.ManagerIPC = manifest.ManagerIPC
	opts.ManagerPath = verified.Path
	opts.ManifestSHA256 = manifestSHA
	opts.HandoffBinding = &seed.binding
	var ready atomic.Int32
	opts.Ready = func() { ready.Add(1) }

	restore := journalRename
	attempts := 0
	journalRename = func(from, to string) error {
		attempts++
		// The claim publication uses three renames (recovery marker, fence
		// marker, journal). Failing the terminal publication's first marker
		// leaves the durable claim intact and creates no fence.
		if attempts == 4 {
			journalRename = restore
			return errors.New("synthetic terminal failure")
		}
		return restore(from, to)
	}
	defer func() { journalRename = restore }()

	// Bound the call: a guard bypass would serve until the deadline instead of
	// failing the terminal commit, so this is a behavioural failure, not a hang.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = Run(ctx, opts)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("bound start error = %v, want a failed terminal commit instead of service", err)
	}
	if ready.Load() != 0 {
		t.Fatal("ready fired before handoff completion")
	}
	if _, statErr := os.Stat(paths.ManagerSocketPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed completion left an endpoint: %v", statErr)
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Execution == nil || journal.Execution.Coordination == nil ||
		journal.Execution.Coordination.Phase != lifecycle.CoordinationStateClaimed {
		t.Fatalf("failed completion cleared the claim: %+v", journal.Execution)
	}
}

// TestManagerBoundRunRejectsWrongCopyAndLateBinding proves the Run-level gate
// for late/mismatched bindings: exit, no journal advance, no socket, no Core
// effect. The real child proof is B3.
// TestManagerStartupGateLeavesV1HandoffAndClaimedRecords pins the Run-level
// contract for the two records that must never be continued: a v1 pending
// handoff and a v2 claim left by another holder. Both exit without a socket and
// without Core effects.
func TestManagerStartupGateLeavesV1HandoffAndClaimedRecords(t *testing.T) {
	t.Run("v1 pending handoff", func(t *testing.T) {
		opts := testOptions(t, nil)
		paths := opts.Paths
		candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
		verified, manifest, _, err := VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		base := testEmptyJournal()
		next, _, err := Reduce(base, CommandAcceptanceEvent{
			ExpectedRevision: 0,
			Receipt:          lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("v1-run"), State: lifecycle.CommandStateAccepted},
			Intent: ReservationEvent{ExpectedRevision: 0, OperationID: opA, Kind: lifecycle.MethodHandoffManager,
				CandidateID: verified.Build.BuildID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(0, next); err != nil {
			t.Fatal(err)
		}
		before, _ := journalBytes(t, paths)
		opts.Store = store
		opts.Build = verified.Build
		opts.ManagerIPC = manifest.ManagerIPC
		var ready atomic.Int32
		opts.Ready = func() { ready.Add(1) }
		if err := Run(context.Background(), opts); !errors.Is(err, ErrHandoffStartupRefused) {
			t.Fatalf("v1 pending handoff run error = %v, want a refused start", err)
		}
		if ready.Load() != 0 {
			t.Fatal("v1 pending handoff start served")
		}
		after, _ := journalBytes(t, paths)
		if !bytes.Equal(before, after) {
			t.Fatal("v1 pending handoff start rewrote the journal")
		}
		if _, statErr := os.Stat(paths.ManagerSocketPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("v1 pending handoff start created an endpoint: %v", statErr)
		}
		if opts.Host.StartCount() != 0 || opts.Host.ForceSignalCount() != 0 {
			t.Fatal("v1 pending handoff start produced a Core effect")
		}
	})

	t.Run("claim left by another holder", func(t *testing.T) {
		opts := testOptions(t, nil)
		paths := opts.Paths
		candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
		verified, manifest, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		seed := seedAcceptedHandoff(t, store, verified.Build, manifestSHA)
		claimedID := lifecycle.OperationID("00001111222233334444555566667777")
		claimed, _, err := Reduce(seed.journal, ClaimHandoffEvent{
			ExpectedRevision: seed.journal.Revision,
			OperationID:      opA,
			RequestDigest:    seed.binding.RequestDigest,
			Binding:          seedBinding(verified.Build, manifestSHA),
			ClaimID:          claimedID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(seed.journal.Revision, claimed); err != nil {
			t.Fatal(err)
		}
		opts.Store = store
		opts.Build = verified.Build
		opts.ManagerIPC = manifest.ManagerIPC
		opts.ManagerPath = verified.Path
		opts.ManifestSHA256 = manifestSHA
		opts.HandoffBinding = &seed.binding
		var ready atomic.Int32
		opts.Ready = func() { ready.Add(1) }
		if err := Run(context.Background(), opts); !errors.Is(err, ErrHandoffStartupRefused) {
			t.Fatalf("claimed handoff run error = %v, want a refused start", err)
		}
		if ready.Load() != 0 {
			t.Fatal("claimed handoff was served or reconstructed")
		}
		journal, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if journal.Execution != nil {
			t.Fatalf("old claim was continued: %+v", journal.Execution)
		}
		result, ok := journal.CoordinationResults[opA]
		if !ok || result.ResultCode != lifecycle.CoordinationResultHandoffAbandoned {
			t.Fatalf("claimed handoff result = %+v", result)
		}
		if journal.Revision != claimed.Revision+1 {
			t.Fatalf("abandon revision = %d, want %d", journal.Revision, claimed.Revision+1)
		}
		if _, statErr := os.Stat(paths.ManagerSocketPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("claimed handoff start created an endpoint: %v", statErr)
		}
		if opts.Host.StartCount() != 0 || opts.Host.ForceSignalCount() != 0 {
			t.Fatal("claimed handoff start produced a Core effect")
		}
		// The manager lock is free afterwards, so normal recovery can proceed.
		release, err := platform.AcquireManagerLock(paths)
		if err != nil {
			t.Fatalf("claimed handoff leaked the manager lock: %v", err)
		}
		if err := release(); err != nil {
			t.Fatal(err)
		}
	})
}

// TestManagerHandoffV2EndpointFailure proves a determined endpoint failure is
// recorded for the live claim in the same ID, the foreign endpoint is not
// removed, and no service or background work opens.
func TestManagerHandoffV2EndpointFailure(t *testing.T) {
	opts := testOptions(t, nil)
	paths := opts.Paths
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	verified, manifest, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	seed := seedAcceptedHandoff(t, store, verified.Build, manifestSHA)
	opts.Store = store
	opts.Build = verified.Build
	opts.ManagerIPC = manifest.ManagerIPC
	opts.ManagerPath = verified.Path
	opts.ManifestSHA256 = manifestSHA
	opts.HandoffBinding = &seed.binding

	// Hold a live endpoint at the fixed path: listenManagerSocket must refuse
	// rather than remove another owner's socket.
	foreign, err := net.ListenUnix("unix", &net.UnixAddr{Name: paths.ManagerSocketPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	foreign.SetUnlinkOnClose(false)
	accepted := make(chan struct{})
	go func() {
		conn, err := foreign.Accept()
		if err == nil {
			close(accepted)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = foreign.Close()
		_ = os.Remove(paths.ManagerSocketPath)
	})
	var ready atomic.Int32
	opts.Ready = func() { ready.Add(1) }
	if err := Run(context.Background(), opts); err == nil {
		t.Fatal("bound start served over a foreign endpoint")
	}
	if ready.Load() != 0 {
		t.Fatal("ready fired after an endpoint failure")
	}
	if _, err := os.Stat(paths.ManagerSocketPath); err != nil {
		t.Fatalf("foreign endpoint was removed: %v", err)
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	result, ok := journal.CoordinationResults[opA]
	if !ok || result.State != lifecycle.CoordinationStateFailed ||
		result.ResultCode != lifecycle.CoordinationResultHandoffEndpointFailed {
		t.Fatalf("endpoint failure result = %+v", result)
	}
	if journal.Execution != nil {
		t.Fatalf("failed endpoint left a live claim: %+v", journal.Execution)
	}
}

// TestManagerBoundRunWaitsForIndependentLock pins the lock budget split: a
// bound successor waits for the existing handoff budget instead of failing
// immediately, while an ordinary manager keeps the non-blocking single-owner
// behavior. A cancelled wait leaves the journal untouched.
func TestManagerBoundRunWaitsForIndependentLock(t *testing.T) {
	opts := testOptions(t, nil)
	paths := opts.Paths
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	verified, manifest, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	opts.Build = verified.Build
	opts.ManagerIPC = manifest.ManagerIPC
	opts.ManagerPath = verified.Path
	opts.ManifestSHA256 = manifestSHA
	opts.HandoffBinding = &HandoffBinding{
		OperationID:      opA,
		RequestDigest:    digestFor("wait-lock"),
		AcceptedRevision: 7,
		SuccessorBuild:   verified.Build,
		ManifestSHA256:   manifestSHA,
	}
	holder, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder() }()
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	started := time.Now()
	err = Run(ctx, opts)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("bound run under a live owner = %v, want the cancelled wait", err)
	}
	if elapsed := time.Since(started); elapsed < 200*time.Millisecond {
		t.Fatalf("bound run did not wait for the lock: %s", elapsed)
	}
	if _, statErr := os.Stat(paths.ManagerStatePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("waiting bound run wrote a journal: %v", statErr)
	}
	if opts.Host.StartCount() != 0 || opts.Host.ForceSignalCount() != 0 {
		t.Fatal("waiting bound run produced a Core effect")
	}
	// The ordinary (unbound) start still refuses immediately while an owner is
	// live, so it never silently queues behind another manager.
	ordinary := testOptions(t, nil)
	ordinary.ManagerPath = filepath.Join(ordinary.Paths.VersionsDir, strings.Repeat("a", 64), platform.CoreExecutableName)
	ordinary.ManifestSHA256 = digestFor("ordinary-wait")
	ordinaryHolder, err := platform.AcquireManagerLock(ordinary.Paths)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ordinaryHolder() }()
	start := time.Now()
	if err := Run(context.Background(), ordinary); err == nil {
		t.Fatal("ordinary start succeeded while another manager owned the lock")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("ordinary start waited: %s", elapsed)
	}
}

func TestManagerStartupGateNoEffect(t *testing.T) {
	t.Run("late binding without a record", func(t *testing.T) {
		opts := testOptions(t, nil)
		paths := opts.Paths
		candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
		verified, manifest, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		opts.Build = verified.Build
		opts.ManagerIPC = manifest.ManagerIPC
		opts.ManagerPath = verified.Path
		opts.ManifestSHA256 = manifestSHA
		opts.HandoffBinding = &HandoffBinding{
			OperationID:      opA,
			RequestDigest:    digestFor("late"),
			AcceptedRevision: 7,
			SuccessorBuild:   verified.Build,
			ManifestSHA256:   manifestSHA,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := Run(ctx, opts); !errors.Is(err, ErrHandoffStartupRefused) {
			t.Fatalf("late binding run error = %v, want a refused start", err)
		}
		if _, statErr := os.Stat(paths.ManagerStatePath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("late binding wrote a journal: %v", statErr)
		}
		if _, statErr := os.Stat(paths.ManagerSocketPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("late binding created an endpoint: %v", statErr)
		}
		if opts.Host.StartCount() != 0 || opts.Host.ForceSignalCount() != 0 {
			t.Fatal("late binding produced a Core effect")
		}
	})

	t.Run("wrong successor copy is refused under the lock", func(t *testing.T) {
		opts := testOptions(t, nil)
		paths := opts.Paths
		candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
		verified, manifest, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
		if err != nil {
			t.Fatal(err)
		}
		opts.ManagerPath = verified.Path
		opts.ManifestSHA256 = manifestSHA
		opts.HandoffBinding = &HandoffBinding{
			OperationID:      opA,
			RequestDigest:    digestFor("wrong"),
			AcceptedRevision: 7,
			SuccessorBuild:   testBuild(1),
			ManifestSHA256:   manifestSHA,
		}
		if err := Run(context.Background(), opts); !errors.Is(err, ErrHandoffStartupRefused) {
			t.Fatalf("wrong copy run error = %v", err)
		}
		if _, statErr := os.Stat(paths.ManagerStatePath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused start wrote a journal: %v", statErr)
		}
		_ = manifest
	})

	t.Run("ordinary start ignores a stray digest", func(t *testing.T) {
		opts := testOptions(t, nil)
		opts.ManagerPath = filepath.Join(opts.Paths.VersionsDir, strings.Repeat("a", 64), platform.CoreExecutableName)
		opts.ManifestSHA256 = digestFor("stray")
		ready := make(chan struct{}, 1)
		opts.Ready = func() { ready <- struct{}{} }
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- Run(ctx, opts) }()
		select {
		case <-ready:
		case err := <-done:
			t.Fatalf("ordinary start exited early: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("ordinary start did not become ready")
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("ordinary exit = %v", err)
		}
	})
}
