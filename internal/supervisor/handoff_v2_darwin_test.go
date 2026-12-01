//go:build darwin

package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// v2HandoffRequest is the typed handoff_manager_v2 request for one verified
// successor. The payload freezes the exact build the caller selected; the
// manager re-derives the digest from its own private copy.
func v2HandoffRequest(id lifecycle.OperationID, rev lifecycle.Revision, build lifecycle.Build) lifecycle.Request {
	return lifecycle.Request{
		V:                1,
		ID:               id,
		Method:           lifecycle.MethodHandoffManagerV2,
		ExpectedRevision: revision(rev),
		Payload:          &lifecycle.HandoffManagerV2Payload{CandidateID: build.BuildID, SuccessorBuild: build},
	}
}

// v2ManagerOptions prepares one locked-capable v2 manager. It is the
// predecessor shape: this build declares the frozen B₀ tokens and the journal is
// already v2, so the effective handoff capability is advertised.
func v2ManagerOptions(t *testing.T) Options {
	t.Helper()
	opts := testOptions(t, nil)
	opts.Capabilities = managerFixtureCapabilities()
	return opts
}

// seedEmptyV2 creates the durable v2 journal a serving predecessor owns and
// returns it together with the revision a request must expect.
func seedEmptyV2(t *testing.T, opts Options) (*JournalStore, lifecycle.Revision) {
	t.Helper()
	store, err := NewJournalStore(opts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := store.MigrateV2(0)
	if err != nil {
		t.Fatal(err)
	}
	return store, journal.Revision
}

func readJournalBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func netListenUnix(path string) (net.Listener, error) {
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	listener.SetUnlinkOnClose(false)
	return listener, nil
}

// stageCustomManagerFixture publishes one custom (non-official, ineligible)
// version copy so the accept path can prove it refuses a custom successor.
func stageCustomManagerFixture(t *testing.T, paths platform.RuntimePaths) coreruntime.Candidate {
	t.Helper()
	router, _ := writeCustomRouter(t, "")
	settings := filepath.Join(t.TempDir(), "custom-settings.json")
	raw, err := json.Marshal(struct {
		SchemaVersion int                `json:"schema_version"`
		Revision      lifecycle.Revision `json:"revision"`
		RouterPath    string             `json:"router_path"`
	}{SchemaVersion: 1, Revision: 1, RouterPath: router})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	candidate, err := coreruntime.StageCustom(context.Background(), settings, paths)
	if err != nil {
		t.Fatal(err)
	}
	return candidate
}

func managerRequestFrame(t *testing.T, paths platform.RuntimePaths, request lifecycle.Request) lifecycle.Reply {
	t.Helper()
	conn := dialSocket(t, paths.ManagerSocketPath)
	defer conn.Close()
	writeFrame(t, conn, request)
	return mustReadFrame(t, conn)
}

// TestManagerHandoffV2AcceptedHelp covers the predecessor half of §9: a live
// locked manager accepts one v2 handoff for a verified exact successor, closes
// admission, removes only its own endpoint, spawns the frozen binding while it
// still holds manager.lock, and only then releases the locks.
func TestManagerHandoffV2AcceptedHelp(t *testing.T) {
	opts := v2ManagerOptions(t)
	paths := opts.Paths
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	verified, _, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, base := seedEmptyV2(t, opts)
	opts.Store = store

	type spawnRecord struct {
		binding     HandoffBinding
		journal     []byte
		managerBusy bool
		auxBusy     bool
		socketGone  bool
		closed      bool
	}
	var (
		spawned  atomic.Int32
		recorded spawnRecord
	)
	restore := spawnSuccessorOverride
	spawnSuccessorOverride = func(server *Server, binding HandoffBinding) (spawnOutcome, error) {
		spawned.Add(1)
		recorded.binding = binding
		recorded.journal = readJournalBytes(t, paths.ManagerStatePath)
		recorded.closed = server.closed()
		_, statErr := os.Stat(paths.ManagerSocketPath)
		recorded.socketGone = errors.Is(statErr, os.ErrNotExist)
		// The predecessor must still own manager.lock and the auxiliary test
		// lock at the moment the successor is launched.
		if release, err := platform.AcquireManagerLock(paths); err == nil {
			_ = release()
		} else {
			recorded.managerBusy = true
		}
		if release, err := platform.AcquireTestManagerLock(paths); err == nil {
			_ = release()
		} else {
			recorded.auxBusy = true
		}
		// Stand in for the successor's own endpoint: it must survive the
		// predecessor's exit and never be removed by stale cleanup.
		listener, err := netListenUnix(paths.ManagerSocketPath)
		if err != nil {
			t.Errorf("successor endpoint: %v", err)
			return spawnOutcomeUnknown, err
		}
		t.Cleanup(func() {
			_ = listener.Close()
			_ = os.Remove(paths.ManagerSocketPath)
		})
		return spawnOutcomeStarted, nil
	}
	t.Cleanup(func() { spawnSuccessorOverride = restore })

	ready := make(chan struct{}, 1)
	opts.Ready = func() { ready <- struct{}{} }
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), opts) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("predecessor exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("predecessor did not become ready")
	}

	conn := dialSocket(t, paths.ManagerSocketPath)
	writeFrame(t, conn, v2HandoffRequest(opA, base, verified.Build))
	accepted := replyAccepted(t, mustReadFrame(t, conn))
	conn.Close()
	if accepted.OperationID != opA || accepted.AcceptedRevision != base+1 {
		t.Fatalf("accepted handoff = %+v", accepted)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("predecessor exit = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("predecessor did not exit after accepting the handoff")
	}
	if spawned.Load() != 1 {
		t.Fatalf("successor spawn count = %d, want exactly one", spawned.Load())
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	wantBinding := HandoffBinding{
		OperationID: opA, RequestDigest: journal.Execution.RequestDigest,
		AcceptedRevision: base + 1, SuccessorBuild: verified.Build, ManifestSHA256: manifestSHA,
	}
	if recorded.binding != wantBinding {
		t.Fatalf("spawn binding = %+v, want %+v", recorded.binding, wantBinding)
	}
	if !recorded.managerBusy || !recorded.auxBusy {
		t.Fatalf("spawn happened without the predecessor locks: manager=%t auxiliary=%t",
			recorded.managerBusy, recorded.auxBusy)
	}
	if !recorded.socketGone || !recorded.closed {
		t.Fatalf("spawn happened before admission/endpoint cleanup: socket=%t closed=%t",
			recorded.socketGone, recorded.closed)
	}
	if _, err := os.Stat(paths.ManagerSocketPath); err != nil {
		t.Fatalf("stale cleanup removed the successor endpoint: %v", err)
	}
	if journal.Execution == nil || journal.Execution.Kind != lifecycle.MethodHandoffManagerV2 ||
		journal.Execution.Coordination == nil ||
		journal.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
		t.Fatalf("accepted handoff was not left recoverable: %+v", journal.Execution)
	}
	if journal.Revision != base+1 {
		t.Fatalf("predecessor wrote after acceptance: revision %d", journal.Revision)
	}
	if _, ok := journal.CoordinationResults[opA]; ok {
		t.Fatalf("predecessor fabricated a terminal result: %+v", journal.CoordinationResults[opA])
	}
	if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(recorded.journal, after) {
		t.Fatal("predecessor wrote the journal after starting its successor")
	}
	if opts.Host.StartCount() != 0 || opts.Host.ForceSignalCount() != 0 {
		t.Fatalf("handoff produced a Core effect: starts=%d signals=%d",
			opts.Host.StartCount(), opts.Host.ForceSignalCount())
	}
	// Both locks are free for the successor's independent acquisition.
	release, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatalf("manager.lock was not released last: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	aux, err := platform.AcquireTestManagerLock(paths)
	if err != nil {
		t.Fatalf("auxiliary lock was not released: %v", err)
	}
	if err := aux(); err != nil {
		t.Fatal(err)
	}
}

// TestManagerHandoffV2RealSpawnCompletesAuthority proves the whole v2 handoff
// with the production launcher: a locked predecessor accepts one verified
// successor through its own socket, exits through the ordered path, starts the
// frozen successor suspended, proves the exact held object, resumes it, and
// never writes the journal again. The successor itself is the argv recorder
// double, so this establishes the spawn authority boundary only.
func TestManagerHandoffV2RealSpawnCompletesAuthority(t *testing.T) {
	requireVerifiedExec(t)
	opts := v2ManagerOptions(t)
	paths := opts.Paths
	recorder, candidate := stageSuccessorArgvRecorder(t, paths)
	verified, _, _, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, base := seedEmptyV2(t, opts)
	opts.Store = store
	ready := make(chan struct{}, 1)
	opts.Ready = func() { ready <- struct{}{} }
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), opts) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("predecessor exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("predecessor did not become ready")
	}
	conn := dialSocket(t, paths.ManagerSocketPath)
	writeFrame(t, conn, v2HandoffRequest(opA, base, verified.Build))
	accepted := replyAccepted(t, mustReadFrame(t, conn))
	conn.Close()
	if accepted.OperationID != opA || accepted.AcceptedRevision != base+1 {
		t.Fatalf("accepted handoff = %+v", accepted)
	}
	atExit := readJournalBytes(t, paths.ManagerStatePath)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("predecessor exit = %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("predecessor did not exit after accepting the handoff")
	}
	// The successor is the recorder: it only runs if the production gate proved
	// and resumed it. It publishes its own pid before any wait.
	recorder.assertCreated(t)
	awaitSuccessorRecorderSignal(t, recorder.pid, "pid")
	// The predecessor must not have written again after resuming the successor.
	if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(atExit, after) {
		t.Fatal("the predecessor wrote the journal after the successor started")
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Revision != base+1 {
		t.Fatalf("predecessor wrote after acceptance: revision %d", journal.Revision)
	}
	if _, ok := journal.CoordinationResults[opA]; ok {
		t.Fatalf("predecessor fabricated a terminal result: %+v", journal.CoordinationResults[opA])
	}
	if journal.Execution == nil || journal.Execution.Coordination == nil ||
		journal.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
		t.Fatalf("accepted record was not preserved: %+v", journal.Execution)
	}
	if opts.Host.StartCount() != 0 || opts.Host.ForceSignalCount() != 0 {
		t.Fatalf("handoff produced a Core effect: starts=%d signals=%d",
			opts.Host.StartCount(), opts.Host.ForceSignalCount())
	}
	// Both predecessor locks are free for the successor's own acquisition.
	release, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatalf("manager.lock was not released: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	aux, err := platform.AcquireTestManagerLock(paths)
	if err != nil {
		t.Fatalf("auxiliary lock was not released: %v", err)
	}
	if err := aux(); err != nil {
		t.Fatal(err)
	}
	// Let the recorder finish so its own cleanup sees its exit marker.
	if err := os.WriteFile(recorder.release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release recorder: %v", err)
	}
	if err := awaitSuccessorRecorderExit(recorder.done, 10*time.Second); err != nil {
		t.Fatalf("recorder did not exit: %v", err)
	}
}

// gateMarkerPayload writes its side-effect marker only when user code starts.
const gateMarkerPayload = `package main

import "os"

func main() {
	if marker := os.Getenv("PR3_GATE_MARKER"); marker != "" {
		_ = os.WriteFile(marker, []byte("ran\n"), 0o600)
	}
}
`

// TestManagerHandoffV2RealSpawnUnknownPreservesAuthority proves the fail-closed
// real gate: when the kernel proof is unavailable the owned child is killed and
// reaped without resuming, the launch is classified unknown, the predecessor
// exits without fabricating a terminal result, and the accepted record stays
// recoverable.
func TestManagerHandoffV2RealSpawnUnknownPreservesAuthority(t *testing.T) {
	requireVerifiedExec(t)
	opts := v2ManagerOptions(t)
	paths := opts.Paths
	candidate := stageManagerFixtureRouter(t, paths, managerFixtureCapabilities(), cachedExecProofPayload(t, gateMarkerPayload))
	verified, _, _, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "marker")
	t.Setenv("PR3_GATE_MARKER", marker)
	restore := verifiedProcessExecutable
	verifiedProcessExecutable = func(int, []string, []string) (coreruntime.ExecutableIdentity, error) {
		return coreruntime.ExecutableIdentity{}, coreruntime.ErrExecutableProof
	}
	t.Cleanup(func() { verifiedProcessExecutable = restore })
	store, base := seedEmptyV2(t, opts)
	opts.Store = store
	ready := make(chan struct{}, 1)
	opts.Ready = func() { ready <- struct{}{} }
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), opts) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("predecessor exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("predecessor did not become ready")
	}
	conn := dialSocket(t, paths.ManagerSocketPath)
	writeFrame(t, conn, v2HandoffRequest(opA, base, verified.Build))
	replyAccepted(t, mustReadFrame(t, conn))
	conn.Close()
	select {
	case runErr := <-done:
		if !errors.Is(runErr, ErrHandoffSpawnFailed) {
			t.Fatalf("predecessor exit = %v, want ErrHandoffSpawnFailed", runErr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("predecessor did not exit")
	}
	// The gate never resumed the child, so no user code ran.
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("a child without proof ran user code")
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Revision != base+1 {
		t.Fatalf("unknown spawn wrote the journal: revision %d", journal.Revision)
	}
	if _, ok := journal.CoordinationResults[opA]; ok {
		t.Fatalf("unknown spawn fabricated a result: %+v", journal.CoordinationResults[opA])
	}
	if journal.Execution == nil || journal.Execution.Coordination == nil ||
		journal.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
		t.Fatalf("accepted record was not preserved: %+v", journal.Execution)
	}
	if opts.Host.StartCount() != 0 || opts.Host.ForceSignalCount() != 0 {
		t.Fatalf("unknown spawn produced a Core effect: starts=%d signals=%d",
			opts.Host.StartCount(), opts.Host.ForceSignalCount())
	}
	// No successor endpoint and no leaked lock.
	if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("predecessor left its endpoint: %v", err)
	}
	release, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatalf("manager.lock leaked: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

// TestManagerHandoffV2AdmissionBoundary proves the accept commit and the
// mutation/admission closure share one arbitration boundary: after the accepted
// ACK no further mutation is admitted, and the duplicate request is answered
// from the retained receipt without a second write.
func TestManagerHandoffV2AdmissionBoundary(t *testing.T) {
	opts := v2ManagerOptions(t)
	paths := opts.Paths
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	verified, _, _, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, base := seedEmptyV2(t, opts)
	server := seededServerAuthority(t, opts, store, "", true)

	// Observe the boundary from inside it: the durable acceptance must already
	// be readable while admission is closed and no background writer runs.
	var (
		insideRevision  lifecycle.Revision
		insideClosed    bool
		insideAdmission bool
	)
	restoreSeam := managerAfterHandoffAccept
	managerAfterHandoffAccept = func(s *Server) {
		insideClosed = s.closed()
		insideAdmission = s.admissionClosed()
		journal, err := store.Load()
		if err == nil {
			insideRevision = journal.Revision
		}
	}
	t.Cleanup(func() { managerAfterHandoffAccept = restoreSeam })

	replyAccepted(t, server.handleHandoffV2(v2HandoffRequest(opA, base, verified.Build)))
	// At the instant the acceptance is durable, admission must already be
	// closed and the mutation worker set must not have been started.
	if !insideClosed || !insideAdmission || insideRevision != base+1 {
		t.Fatalf("acceptance boundary: closed=%t admissionClosed=%t revision=%d",
			insideClosed, insideAdmission, insideRevision)
	}
	if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("acceptance opened an endpoint: %v", err)
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Execution == nil || journal.Execution.Coordination == nil ||
		journal.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
		t.Fatalf("accepted execution = %+v", journal.Execution)
	}
	// A later mutation that is not blocked by the reservation alone (auto
	// policy has no reservation check) is refused only because admission closed
	// at the same boundary that made the acceptance durable.
	before := readJournalBytes(t, paths.ManagerStatePath)
	busy := server.Handle(context.Background(), lifecycle.Request{
		V: 1, ID: opC, Method: lifecycle.MethodSetAutoPolicy, ExpectedRevision: revision(journal.Revision),
		Payload: &lifecycle.SetAutoPolicyPayload{Enabled: true},
	})
	if busy.Error == nil || (busy.Error.Code != lifecycle.CodeTransactionBusy &&
		busy.Error.Code != lifecycle.CodeIO) {
		t.Fatalf("mutation after acceptance = %+v, want a closed admission", busy.Error)
	}
	if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
		t.Fatal("a post-acceptance mutation wrote the journal")
	}
	// The same policy change is refused from the closed manager view without a
	// revision, proving the gate is admission and not the reservation.
	closedProbe := server.Handle(context.Background(), configureRequest(opC, journal.Revision, verified.CandidateID))
	if closedProbe.Error == nil || (closedProbe.Error.Code != lifecycle.CodeTransactionBusy &&
		closedProbe.Error.Code != lifecycle.CodeIO) {
		t.Fatalf("configure after acceptance = %+v", closedProbe.Error)
	}
	// The identical request is answered from the retained receipt with the
	// original accepted revision and no second write.
	duplicate := v2HandoffRequest(opA, base, verified.Build)
	replay := server.Handle(context.Background(), duplicate)
	accepted, ok := replay.Result.(*lifecycle.CommandAccepted)
	if replay.Error != nil || !ok || accepted.AcceptedRevision != journal.Revision {
		t.Fatalf("duplicate handoff = %+v err=%+v", replay, replay.Error)
	}
	// A same-ID request with a different arbitration round is a conflict, not
	// a re-claim of the original operation.
	conflict := server.Handle(context.Background(), v2HandoffRequest(opA, journal.Revision, verified.Build))
	if conflict.Error == nil || conflict.Error.Code != lifecycle.CodeRequestIDConflict {
		t.Fatalf("conflicting duplicate handoff = %+v", conflict)
	}
	if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
		t.Fatal("a post-acceptance rejection wrote the journal")
	}
}

// TestManagerHandoffV2RequiresOperationResultCapability proves the v2 handoff
// gate needs both effective tokens, exactly like custom registration: a manager
// that declares the claim token but not the result token must answer
// unsupported and stay live. The successor copy is valid here, so the missing
// result capability is the only reason for the refusal.
func TestManagerHandoffV2RequiresOperationResultCapability(t *testing.T) {
	opts := v2ManagerOptions(t)
	declared := make([]string, 0, len(opts.Capabilities))
	for _, capability := range opts.Capabilities {
		if capability == lifecycle.CapabilityManagerOperationResultV1 {
			continue
		}
		declared = append(declared, capability)
	}
	opts.Capabilities = declared
	paths := opts.Paths
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	verified, _, _, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, base := seedEmptyV2(t, opts)
	server := seededServerAuthority(t, opts, store, "", true)
	var spawned atomic.Int32
	restore := spawnSuccessorOverride
	spawnSuccessorOverride = func(*Server, HandoffBinding) (spawnOutcome, error) {
		spawned.Add(1)
		return spawnOutcomeStarted, nil
	}
	t.Cleanup(func() { spawnSuccessorOverride = restore })
	before := readJournalBytes(t, paths.ManagerStatePath)
	reply := server.Handle(context.Background(), v2HandoffRequest(opA, base, verified.Build))
	if reply.Error == nil || reply.Error.Code != lifecycle.CodeUnsupported {
		t.Fatalf("handoff without the result capability = %+v, want unsupported", reply)
	}
	if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
		t.Fatal("an unsupported handoff wrote the journal")
	}
	if server.closed() || server.admissionClosed() {
		t.Fatalf("an unsupported handoff closed the live manager: closed=%t admission=%t",
			server.closed(), server.admissionClosed())
	}
	// The same live manager still serves ordinary requests.
	status := server.Handle(context.Background(), statusRequest())
	if status.Error != nil {
		t.Fatalf("live manager stopped serving: %+v", status.Error)
	}
	if opts.Host.StartCount() != 0 || opts.Host.ForceSignalCount() != 0 {
		t.Fatalf("refused handoff produced a Core effect: starts=%d signals=%d",
			opts.Host.StartCount(), opts.Host.ForceSignalCount())
	}
	if spawned.Load() != 0 {
		t.Fatalf("unsupported handoff spawned %d successors", spawned.Load())
	}
}

// TestManagerHandoffV2RetainedArbitrationDuringAcceptance covers the race the
// sequential replay test cannot. The deterministic Handle gate holds a duplicate
// after Handle's initial closed check but before the method is dispatched, so it
// is still in flight while the first request commits and closes admission. When
// released, the duplicate runs under writeMu against the closed boundary.
// Retained-ID arbitration must run before that closed-mutation rejection, so the
// duplicate still receives its original ACK (or request_id_conflict for the same
// ID in another round) and writes nothing.
func TestManagerHandoffV2RetainedArbitrationDuringAcceptance(t *testing.T) {
	cases := []struct {
		name     string
		conflict bool
	}{
		{name: "identical duplicate keeps its original ACK"},
		{name: "conflicting same ID keeps its conflict", conflict: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := v2ManagerOptions(t)
			paths := opts.Paths
			candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
			verified, _, _, err := VerifyManagerCandidate(paths, candidate.Path)
			if err != nil {
				t.Fatal(err)
			}
			store, base := seedEmptyV2(t, opts)
			server := seededServerAuthority(t, opts, store, "", true)

			entered := make(chan struct{})
			release := make(chan struct{})
			var gateEnabled atomic.Bool
			restoreGate := managerHandleGate
			managerHandleGate = func(lifecycle.Request) {
				if gateEnabled.Load() {
					close(entered)
					<-release
				}
			}
			t.Cleanup(func() { managerHandleGate = restoreGate })

			duplicate := v2HandoffRequest(opA, base, verified.Build)
			if tc.conflict {
				duplicate = v2HandoffRequest(opA, base+1, verified.Build)
			}
			gateEnabled.Store(true)
			duplicates := make(chan lifecycle.Reply, 1)
			go func() { duplicates <- server.Handle(context.Background(), duplicate) }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the duplicate never reached the acceptance barrier")
			}

			// The first request commits and closes admission while the duplicate
			// is already past the closed check in Handle.
			gateEnabled.Store(false)
			accepted := replyAccepted(t, server.Handle(context.Background(), v2HandoffRequest(opA, base, verified.Build)))
			if accepted.AcceptedRevision != base+1 {
				t.Fatalf("accepted handoff = %+v", accepted)
			}
			// Removing the successor copy proves retained arbitration happens
			// before any eligibility or input I/O: a re-verification here would
			// fail and change the reply.
			if err := os.RemoveAll(filepath.Join(paths.VersionsDir, verified.Build.BuildID)); err != nil {
				t.Fatal(err)
			}
			before := readJournalBytes(t, paths.ManagerStatePath)
			close(release)
			var replay lifecycle.Reply
			select {
			case replay = <-duplicates:
			case <-time.After(5 * time.Second):
				t.Fatal("the duplicate was not arbitrated")
			}
			if !tc.conflict {
				replayed, ok := replay.Result.(*lifecycle.CommandAccepted)
				if replay.Error != nil || !ok || replayed.OperationID != opA ||
					replayed.AcceptedRevision != base+1 {
					t.Fatalf("overlapping duplicate = %+v err=%+v, want the original ACK", replay, replay.Error)
				}
			} else if replay.Error == nil || replay.Error.Code != lifecycle.CodeRequestIDConflict {
				t.Fatalf("overlapping same-ID conflict = %+v err=%+v", replay, replay.Error)
			}
			if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
				t.Fatal("an overlapping duplicate wrote the journal")
			}
			journal, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if journal.Revision != base+1 {
				t.Fatalf("overlapping duplicate advanced the revision to %d", journal.Revision)
			}
			if opts.Host.StartCount() != 0 || opts.Host.ForceSignalCount() != 0 {
				t.Fatalf("overlapping duplicate produced a Core effect: starts=%d signals=%d",
					opts.Host.StartCount(), opts.Host.ForceSignalCount())
			}
			// A genuinely new request is still refused because admission closed
			// at the acceptance boundary, and it writes nothing.
			unrelated := server.Handle(context.Background(), lifecycle.Request{
				V: 1, ID: opC, Method: lifecycle.MethodSetAutoPolicy, ExpectedRevision: revision(journal.Revision),
				Payload: &lifecycle.SetAutoPolicyPayload{Enabled: true},
			})
			if unrelated.Error == nil || (unrelated.Error.Code != lifecycle.CodeTransactionBusy &&
				unrelated.Error.Code != lifecycle.CodeIO) {
				t.Fatalf("new request after acceptance = %+v, want closed admission", unrelated.Error)
			}
			if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
				t.Fatal("a new request after acceptance wrote the journal")
			}
		})
	}
}

// TestManagerHandoffV2SpawnFailure distinguishes the three spawn outcomes. Only
// a proven not_created attempt may terminalize the original operation; a
// started or unknown outcome must not fabricate a failed result, and the
// predecessor must not write again after a started successor.
func TestManagerHandoffV2SpawnFailure(t *testing.T) {
	cases := []struct {
		name       string
		outcome    spawnOutcome
		spawnErr   error
		wantFailed bool
		wantRunErr error
	}{
		{name: "not created terminalizes", outcome: spawnOutcomeNotCreated,
			spawnErr: errors.New("synthetic spawn failure"), wantFailed: true, wantRunErr: ErrHandoffSpawnFailed},
		{name: "started preserves accepted", outcome: spawnOutcomeStarted},
		{name: "unknown preserves accepted", outcome: spawnOutcomeUnknown,
			spawnErr: errors.New("synthetic uncertain spawn"), wantRunErr: ErrHandoffSpawnFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := v2ManagerOptions(t)
			paths := opts.Paths
			candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
			verified, _, _, err := VerifyManagerCandidate(paths, candidate.Path)
			if err != nil {
				t.Fatal(err)
			}
			store, base := seedEmptyV2(t, opts)
			opts.Store = store
			var (
				spawned atomic.Int32
				atSpawn []byte
			)
			restore := spawnSuccessorOverride
			spawnSuccessorOverride = func(_ *Server, _ HandoffBinding) (spawnOutcome, error) {
				spawned.Add(1)
				atSpawn = readJournalBytes(t, paths.ManagerStatePath)
				return tc.outcome, tc.spawnErr
			}
			t.Cleanup(func() { spawnSuccessorOverride = restore })

			ready := make(chan struct{}, 1)
			opts.Ready = func() { ready <- struct{}{} }
			done := make(chan error, 1)
			go func() { done <- Run(context.Background(), opts) }()
			select {
			case <-ready:
			case err := <-done:
				t.Fatalf("predecessor exited before ready: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("predecessor did not become ready")
			}
			conn := dialSocket(t, paths.ManagerSocketPath)
			writeFrame(t, conn, v2HandoffRequest(opA, base, verified.Build))
			replyAccepted(t, mustReadFrame(t, conn))
			conn.Close()
			select {
			case runErr := <-done:
				if tc.wantRunErr == nil && runErr != nil {
					t.Fatalf("exit = %v", runErr)
				}
				if tc.wantRunErr != nil && !errors.Is(runErr, tc.wantRunErr) {
					t.Fatalf("exit = %v, want %v", runErr, tc.wantRunErr)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("predecessor did not exit")
			}
			if spawned.Load() != 1 {
				t.Fatalf("spawn attempts = %d, want exactly one", spawned.Load())
			}
			journal, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			result, hasResult := journal.CoordinationResults[opA]
			if tc.wantFailed {
				if !hasResult || result.State != lifecycle.CoordinationStateFailed ||
					result.ResultCode != lifecycle.CoordinationResultHandoffSpawnFailed ||
					result.CompletedRevision == nil || *result.CompletedRevision != base+2 {
					t.Fatalf("spawn failure result = %+v", result)
				}
				if journal.Execution != nil {
					t.Fatalf("failed spawn left a live execution: %+v", journal.Execution)
				}
				if journal.Revision != base+2 {
					t.Fatalf("spawn failure revision = %d", journal.Revision)
				}
			} else {
				if hasResult {
					t.Fatalf("non-not_created outcome fabricated a result: %+v", result)
				}
				if journal.Execution == nil || journal.Execution.Coordination == nil ||
					journal.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
					t.Fatalf("accepted record was not preserved: %+v", journal.Execution)
				}
				if journal.Revision != base+1 {
					t.Fatalf("predecessor wrote after a started/unknown spawn: revision %d", journal.Revision)
				}
				if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(atSpawn, after) {
					t.Fatal("predecessor wrote the journal after the spawn attempt")
				}
			}
			if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("predecessor left its own endpoint: %v", err)
			}
			release, err := platform.AcquireManagerLock(paths)
			if err != nil {
				t.Fatalf("manager.lock leaked: %v", err)
			}
			if err := release(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestManagerHandoffV2NoForceTransfer proves accepting and spawning a successor
// never signals, stops or re-parents the Core, and never reconstructs a Child.
func TestManagerHandoffV2NoForceTransfer(t *testing.T) {
	opts := v2ManagerOptions(t)
	paths := opts.Paths
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	verified, _, _, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, base := seedEmptyV2(t, opts)
	opts.Store = store
	identity, err := opts.Host.Start(context.Background(),
		helperCoreSpec(t, filepath.Join(opts.Paths.Root, "hb"), true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(identity.PID)) })
	restore := spawnSuccessorOverride
	spawnSuccessorOverride = func(*Server, HandoffBinding) (spawnOutcome, error) {
		return spawnOutcomeStarted, nil
	}
	t.Cleanup(func() { spawnSuccessorOverride = restore })

	ready := make(chan struct{}, 1)
	opts.Ready = func() { ready <- struct{}{} }
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), opts) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("predecessor exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("predecessor did not become ready")
	}
	conn := dialSocket(t, paths.ManagerSocketPath)
	writeFrame(t, conn, v2HandoffRequest(opA, base, verified.Build))
	replyAccepted(t, mustReadFrame(t, conn))
	conn.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exit = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("predecessor did not exit")
	}
	if err := syscall.Kill(int(identity.PID), 0); err != nil {
		t.Fatalf("handoff stopped or signalled the Core: %v", err)
	}
	if opts.Host.StartCount() != 1 || opts.Host.ForceSignalCount() != 0 {
		t.Fatalf("handoff effects: starts=%d signals=%d",
			opts.Host.StartCount(), opts.Host.ForceSignalCount())
	}
}

// TestManagerHandoffV2RejectsUnverifiedSuccessor proves the accept path derives
// the frozen identity from this process's own private copy: a wrong build, a
// custom copy and a missing copy are refused with no journal write.
func TestManagerHandoffV2RejectsUnverifiedSuccessor(t *testing.T) {
	opts := v2ManagerOptions(t)
	paths := opts.Paths
	official := stageManagerFixture(t, paths, managerFixtureCapabilities())
	verified, _, _, err := VerifyManagerCandidate(paths, official.Path)
	if err != nil {
		t.Fatal(err)
	}
	custom := stageCustomManagerFixture(t, paths)
	store, base := seedEmptyV2(t, opts)
	server := seededServerAuthority(t, opts, store, "", true)
	before := readJournalBytes(t, paths.ManagerStatePath)
	cases := map[string]lifecycle.Request{
		"custom copy": v2HandoffRequest(opA, base, custom.Build),
		"wrong build": v2HandoffRequest(opA, base, testBuild(9)),
		"missing copy": v2HandoffRequest(opA, base, lifecycle.Build{Version: "1", CodeSHA256: verified.Build.CodeSHA256,
			BinarySHA256: verified.Build.BinarySHA256, Commit: verified.Build.Commit,
			BuildID: verified.Build.Commit + "-" + verified.Build.BinarySHA256}),
	}
	for name, request := range cases {
		reply := server.Handle(context.Background(), request)
		if reply.Error == nil || (reply.Error.Code != lifecycle.CodeInvalidRequest &&
			reply.Error.Code != lifecycle.CodeUnsupported) {
			t.Fatalf("%s accepted: %+v", name, reply)
		}
	}
	if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(before, after) {
		t.Fatal("a rejected successor wrote the journal")
	}
	if server.closed() {
		t.Fatal("a rejected successor closed mutation admission")
	}
}

// TestSuccessorArgvIsTheFixedPrivateRunEntry pins the one argv the predecessor
// may launch: the private version copy, the fixed supervise run entry and the
// three all-or-none binding flags, with no caller executable or argv tail.
func TestSuccessorArgvIsTheFixedPrivateRunEntry(t *testing.T) {
	paths := testRuntime(t)
	build := testBuild(4)
	binding := HandoffBinding{
		OperationID: opA, RequestDigest: digestFor("argv"), AcceptedRevision: 42,
		SuccessorBuild: build, ManifestSHA256: digestFor("manifest"),
	}
	args, err := SuccessorArgv(paths, binding, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		filepath.Join(paths.VersionsDir, build.BuildID, platform.CoreExecutableName),
		"supervise", "run",
		"--handoff-operation-id", opA.String(),
		"--handoff-request-digest", binding.RequestDigest,
		"--handoff-accepted-revision", "42",
		"--test-runtime-root", paths.Root,
	}
	if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("successor argv = %q, want %q", args, want)
	}
	production, err := SuccessorArgv(paths, binding, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(production, " "), "--test-runtime-root") ||
		len(production) != len(want)-2 {
		t.Fatalf("production argv = %q", production)
	}
	// A custom or malformed successor never produces an argv at all.
	custom := testBuild(4)
	custom.BuildID = "custom-" + custom.BinarySHA256
	custom.Commit = ""
	for name, mutate := range map[string]func(*HandoffBinding){
		"custom build": func(b *HandoffBinding) { b.SuccessorBuild = custom },
		"bad digest":   func(b *HandoffBinding) { b.RequestDigest = "short" },
		"bad manifest": func(b *HandoffBinding) { b.ManifestSHA256 = strings.Repeat("z", 64) },
	} {
		changed := binding
		mutate(&changed)
		if _, err := SuccessorArgv(paths, changed, true); err == nil {
			t.Fatalf("%s produced a successor argv", name)
		}
	}
}

// TestManagerHandoffV2DrainsInFlightHandler holds one admitted status handler
// inside Handle and proves the successor is launched only after that handler has
// been joined, so the predecessor never leaves staging/reconciler work running
// past its manager lock release.
func TestManagerHandoffV2DrainsInFlightHandler(t *testing.T) {
	opts := v2ManagerOptions(t)
	paths := opts.Paths
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	verified, _, _, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, base := seedEmptyV2(t, opts)
	opts.Store = store

	gateEntered := make(chan struct{})
	releaseGate := make(chan struct{})
	var enteredOnce atomic.Bool
	restoreGate := managerHandleGate
	managerHandleGate = func(req lifecycle.Request) {
		if req.Method == lifecycle.MethodStatus && enteredOnce.CompareAndSwap(false, true) {
			close(gateEntered)
			<-releaseGate
		}
	}
	var (
		spawned      atomic.Int32
		handlerGone  atomic.Bool
		spawnedEarly atomic.Bool
		atSpawn      []byte
	)
	restore := spawnSuccessorOverride
	spawnSuccessorOverride = func(_ *Server, _ HandoffBinding) (spawnOutcome, error) {
		spawned.Add(1)
		if !handlerGone.Load() {
			spawnedEarly.Store(true)
		}
		atSpawn = readJournalBytes(t, paths.ManagerStatePath)
		return spawnOutcomeStarted, nil
	}
	restoreAfter := managerAfterRequest
	managerAfterRequest = func(req lifecycle.Request) {
		if req.Method == lifecycle.MethodStatus {
			handlerGone.Store(true)
		}
	}
	t.Cleanup(func() {
		spawnSuccessorOverride = restore
		managerHandleGate = restoreGate
		managerAfterRequest = restoreAfter
	})

	ready := make(chan struct{}, 1)
	opts.Ready = func() { ready <- struct{}{} }
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), opts) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("predecessor exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("predecessor did not become ready")
	}

	first := make(chan lifecycle.Reply, 1)
	go func() { first <- managerRequestFrame(t, paths, statusRequest()) }()
	select {
	case <-gateEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("status handler was not admitted")
	}

	conn := dialSocket(t, paths.ManagerSocketPath)
	writeFrame(t, conn, v2HandoffRequest(opA, base, verified.Build))
	accepted := replyAccepted(t, mustReadFrame(t, conn))
	conn.Close()
	if accepted.AcceptedRevision != base+1 {
		t.Fatalf("accepted handoff = %+v", accepted)
	}
	// The predecessor must still be draining the admitted handler.
	select {
	case runErr := <-done:
		t.Fatalf("predecessor exited with a live admitted handler: %v", runErr)
	case <-time.After(500 * time.Millisecond):
	}
	if spawned.Load() != 0 {
		t.Fatal("successor spawned before the admitted handler was joined")
	}
	close(releaseGate)
	select {
	case reply := <-first:
		if reply.Error != nil && reply.Error.Code != lifecycle.CodeIO {
			t.Fatalf("admitted handler reply = %+v", reply.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("admitted handler was not joined")
	}
	select {
	case runErr := <-done:
		if runErr != nil {
			t.Fatalf("exit = %v", runErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("predecessor did not exit")
	}
	if spawned.Load() != 1 {
		t.Fatalf("spawn count = %d", spawned.Load())
	}
	if spawnedEarly.Load() {
		t.Fatal("successor spawned while a handler was still inside Handle")
	}
	if after := readJournalBytes(t, paths.ManagerStatePath); !bytes.Equal(atSpawn, after) {
		t.Fatal("predecessor wrote after starting the successor")
	}
	// The exit path must not deadlock its own writeMu or leave the lock held.
	release, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatalf("manager.lock leaked: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

// successorArgvRecorder stages the native private executable the real spawn
// launches. The double writes the argv it actually received into a private
// intermediate file and publishes the final record with one rename only after
// every entry exists, so a reader can never observe a partial record. It
// derives its own scratch directory from the private versions layout, so the
// fixed successor argv never needs a test-only argument.
type successorArgvRecorder struct {
	script    string
	final     string
	partial   string
	published string
	// ready is the writer's pre-publication barrier marker.
	ready string
	// release carries the test's go or abort verdict into the writer.
	release string
	// hold is the optional test-owned gate in front of the ready signal.
	hold string
	// pid is the writer's own pid, published before any wait.
	pid string
	// done is written by the writer on every exit path.
	done string
	meta string
}

// argvRecorderProgram is only this fixed-argv unit double. A native image
// keeps its known launched bytes distinct from any shell interpreter.
const argvRecorderProgram = `
func main(){
 p:=paths()
 code:=run(p)
 _=os.WriteFile(p["done"],nil,0600)
 os.Exit(code)
}
func paths() map[string]string {
 exe,_:=os.Executable()
 root:=filepath.Dir(filepath.Dir(filepath.Dir(exe)))
 dir:=filepath.Join(root,"argv-recorder")
 _=os.MkdirAll(dir,0700)
 p:=map[string]string{}
 for _,name:=range []string{"final","partial","published","ready","release","hold","pid","done","meta"}{p[name]=filepath.Join(dir,name)}
 return p
}
func run(p map[string]string) int {
 signals:=make(chan os.Signal,1);signal.Notify(signals,syscall.SIGTERM,syscall.SIGINT,syscall.SIGHUP)
 tick:=func()bool{select{case <-signals:return false;case <-time.After(20*time.Millisecond):return true}}
 nonempty:=func(name string)bool{s,err:=os.Stat(name);return err==nil&&s.Size()>0}
 pgid,err:=syscall.Getpgid(0);if err!=nil{return 2}
 input,e1:=os.Stdin.Stat();null,e2:=os.Stat(os.DevNull)
 meta,_:=json.Marshal(map[string]any{"PID":os.Getpid(),"PPID":os.Getppid(),"PGID":pgid,"StdinNull":e1==nil&&e2==nil&&os.SameFile(input,null)})
 fmt.Fprintln(os.Stdout,"argv_recorder_stdout");fmt.Fprintln(os.Stderr,"argv_recorder_stderr")
 if os.WriteFile(p["meta"]+".partial",meta,0600)!=nil{return 2}
 if os.Rename(p["meta"]+".partial",p["meta"])!=nil{return 2}
 if os.WriteFile(p["pid"],[]byte(strconv.Itoa(os.Getpid())+"\n"),0600)!=nil{return 2}
 for i:=0;;i++{
  if _,err:=os.Stat(p["hold"]);os.IsNotExist(err){break}
  if nonempty(p["release"])||i>1000||!tick(){return 1}
 }
 if os.WriteFile(p["partial"],[]byte("0="+os.Args[0]+"\n"),0600)!=nil{return 2}
 if os.WriteFile(p["ready"],nil,0600)!=nil{return 2}
 for i:=0;!nonempty(p["release"]);i++{if i>1000||!tick(){return 1}}
 verdict,err:=os.ReadFile(p["release"]);if err!=nil||strings.TrimSpace(string(verdict))!="go"{return 1}
 file,err:=os.OpenFile(p["partial"],os.O_WRONLY|os.O_APPEND,0600);if err!=nil{return 2}
 for _,arg:=range os.Args[1:]{if _,err:=fmt.Fprintln(file,"a="+arg);err!=nil{_=file.Close();return 2}}
 if file.Close()!=nil{return 2}
 if os.Rename(p["partial"],p["final"])!=nil{return 2}
 if os.WriteFile(p["published"],nil,0600)!=nil{return 2}
 return 0
}
`

// stageSuccessorArgvRecorder builds the recorder, publishes it through the real
// staging owner so the manifest and layout gate match the launched bytes, and
// returns both the recorder paths and the verified candidate.
func stageSuccessorArgvRecorder(t *testing.T, paths platform.RuntimePaths) (successorArgvRecorder, coreruntime.Candidate) {
	t.Helper()
	buildDir := t.TempDir()
	sourceDir := filepath.Join(buildDir, "cmd", "sluice")
	if err := os.MkdirAll(sourceDir, 0700); err != nil {
		t.Fatal(err)
	}
	source := "package main\nimport(\"encoding/json\";\"fmt\";\"os\";\"os/signal\";\"path/filepath\";\"strconv\";\"strings\";\"syscall\";\"time\")\n" + argvRecorderProgram
	if err := os.WriteFile(filepath.Join(sourceDir, "main.go"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	// The production successor gate accepts only a Core built from the current
	// module and command package; the recorder stands in for that private
	// version copy.
	if err := os.WriteFile(filepath.Join(buildDir, "go.mod"), []byte("module sluice\n\ngo 1.25.0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	built := filepath.Join(buildDir, platform.CoreExecutableName)
	command := exec.Command("go", "build", "-o", built, "./cmd/sluice")
	command.Dir = buildDir
	// Keep the complete explicit offline runner closure, including GOENV,
	// GOTOOLCHAIN/GOPROXY/GOSUMDB/GOVCS/GOWORK/GOFLAGS and private caches.
	command.Env = append([]string(nil), os.Environ()...)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build private argv unit recorder: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(built)
	if err != nil {
		t.Fatal(err)
	}
	candidate := stageManagerFixtureRouter(t, paths, managerFixtureCapabilities(), raw)
	root := filepath.Dir(filepath.Dir(filepath.Dir(candidate.Path)))
	dir := filepath.Join(root, "argv-recorder")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	recorder := successorArgvRecorder{
		script:    candidate.Path,
		final:     filepath.Join(dir, "final"),
		partial:   filepath.Join(dir, "partial"),
		published: filepath.Join(dir, "published"),
		ready:     filepath.Join(dir, "ready"),
		release:   filepath.Join(dir, "release"),
		hold:      filepath.Join(dir, "hold"),
		pid:       filepath.Join(dir, "pid"),
		done:      filepath.Join(dir, "done"),
		meta:      filepath.Join(dir, "meta"),
	}
	// A failure at any point -- including before the recorder is ready -- must
	// end the child this fixture started.
	t.Cleanup(func() { recorder.stop(t) })
	return recorder, candidate
}

// holdBeforeReady closes the test-owned gate in front of the recorder's ready
// signal, so a test can abort the recorder strictly before readiness.
func (r successorArgvRecorder) holdBeforeReady(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(r.hold, nil, 0o600); err != nil {
		t.Fatalf("hold recorder: %v", err)
	}
}

// stop aborts the recorder and proves the child it started reached its own exit
// marker within a bound. It does not assume readiness: abort also cancels the
// pre-ready gate. Original full source creation facts authorize guarded own
// teardown; the recorder's synchronization pidfile grants no signal authority.
func (r successorArgvRecorder) creation() (*testChildRecord, error) {
	records, err := testKnownExecutableRecords(r.script)
	if err != nil {
		return nil, err
	}
	root, err := testRoot(filepath.Dir(filepath.Dir(filepath.Dir(r.script))))
	if err != nil {
		return nil, err
	}
	var found *testChildRecord
	for _, record := range records {
		if record.PPID == os.Getpid() && record.Creator == os.Getpid() && record.Root == root && record.Start != "" && len(record.SHA256) == 64 {
			if found != nil {
				return nil, fmt.Errorf("multiple argv recorder creation events")
			}
			found = record
		}
	}
	if found == nil {
		return nil, fmt.Errorf("exact argv source creation event missing")
	}
	return found, nil
}
func (r successorArgvRecorder) assertCreated(t *testing.T) {
	t.Helper()
	child, err := r.creation()
	if err != nil {
		t.Fatal(err)
	}
	awaitSuccessorRecorderSignal(t, r.meta, "native creation metadata")
	raw, err := os.ReadFile(r.meta)
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		PID, PPID, PGID int
		StdinNull       bool
	}
	if json.Unmarshal(raw, &meta) != nil {
		t.Fatal("invalid argv recorder metadata")
	}
	if meta.PID != child.PID || meta.PPID != os.Getpid() || meta.PGID != child.PGID || child.PGID != child.PID || !meta.StdinNull {
		t.Fatal("argv recorder stdio/group differs from fixed launch")
	}
	output, err := os.ReadFile(filepath.Join(child.Root.Path, "logs", managerSuccessorLogName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(output, []byte("argv_recorder_stdout")) || !bytes.Contains(output, []byte("argv_recorder_stderr")) {
		t.Fatal("fixed child stdio sink did not receive both streams")
	}
}
func (r successorArgvRecorder) stop(t *testing.T) {
	t.Helper()
	child, err := r.creation()
	if err != nil {
		t.Error(err)
		return
	}
	if err := awaitSuccessorRecorderExit(r.done, 0); err != nil {
		if err := os.WriteFile(r.release, []byte("abort\n"), 0600); err != nil {
			t.Error(err)
		} else if err := awaitSuccessorRecorderExit(r.done, 10*time.Second); err != nil {
			t.Error("recorder did not exit after abort")
		}
	}
	// Source creation, not pidfile/PPID snapshot, authorizes this cleanup. The
	// still-live GoTest is the direct parent; stopTestChild Waits only that case.
	if err := stopTestChild(child); err != nil {
		t.Error(err)
	}
}

// awaitSuccessorRecorderSignal waits (bounded) for one explicit marker the
// recorder creates. A timeout means the successor never got that far, so the
// bounded wait reports a launch failure rather than masking a race. The marker
// is written after the state it announces, so whatever follows is complete.
func awaitSuccessorRecorderSignal(t *testing.T, path, name string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("recorder %s signal: %v", name, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the spawned successor never signalled %s", name)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// awaitSuccessorRecorderExit waits (bounded) for the recorder's own exit marker,
// which an EXIT trap writes on every exit path.
func awaitSuccessorRecorderExit(path string, within time.Duration) error {
	deadline := time.Now().Add(within)
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("the recorder wrote no exit marker within " + within.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// successorArgvLines splits one published record into its exact entries.
func successorArgvLines(raw []byte) []string {
	return strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
}

// TestSpawnSuccessorLaunchesTheFixedArgv exercises the real launcher, not the
// override: a private executable placed in the exact versions layout records the
// argv it actually received. The double is only the exec target; process
// creation, stdio, process group and argv construction are production code.
func TestSpawnSuccessorLaunchesTheFixedArgv(t *testing.T) {
	requireVerifiedExec(t)
	opts := v2ManagerOptions(t)
	paths := opts.Paths
	recorder, candidate := stageSuccessorArgvRecorder(t, paths)
	verified, _, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	server := seededServerAuthority(t, opts, seedStoreForSpawn(t, opts), "", true)
	binding := HandoffBinding{
		OperationID: opA, RequestDigest: digestFor("spawn-real"), AcceptedRevision: 9,
		SuccessorBuild: verified.Build, ManifestSHA256: manifestSHA,
	}
	// The real launcher must run while this process still owns manager.lock and
	// the auxiliary test lock and must not release either.
	releaseManager, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = releaseManager() }()
	releaseAux, err := platform.AcquireTestManagerLock(paths)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = releaseAux() }()
	outcome, err := server.spawnSuccessor(binding)
	if err != nil || outcome != spawnOutcomeStarted {
		t.Fatalf("spawn = %v, %v; want started", outcome, err)
	}
	recorder.assertCreated(t)
	// Both locks are still held after the launch: the successor has to open its
	// own descriptor and wait, never inherit these.
	if release, err := platform.AcquireManagerLock(paths); err == nil {
		_ = release()
		t.Fatal("spawn released manager.lock")
	}
	if release, err := platform.AcquireTestManagerLock(paths); err == nil {
		_ = release()
		t.Fatal("spawn released the auxiliary test lock")
	}
	want, err := SuccessorArgv(paths, binding, true)
	if err != nil {
		t.Fatal(err)
	}
	// Deterministic observation point: the recorder has written the first entry
	// and is held before writing the rest. No final record may exist yet, so a
	// reader can never mistake a partial file for the complete argv, and the
	// only visible entry would be an incomplete record.
	awaitSuccessorRecorderSignal(t, recorder.ready, "ready")
	if _, statErr := os.Stat(recorder.final); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("a final record was observable while the writer was held after its first entry: %v", statErr)
	}
	if raw, readErr := os.ReadFile(recorder.partial); readErr != nil {
		t.Fatalf("the recorder's first entry is missing: %v", readErr)
	} else if lines := successorArgvLines(raw); len(lines) != 1 || lines[0] != "0="+want[0] {
		t.Fatalf("held record = %q, want the single first entry", lines)
	}
	// Release the writer and wait for its own post-rename marker, then compare
	// the exact argv it received. The record is never polled for length: the
	// marker proves the rename has happened, so one read is complete.
	if err := os.WriteFile(recorder.release, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release recorder: %v", err)
	}
	awaitSuccessorRecorderSignal(t, recorder.published, "publication")
	raw, err := os.ReadFile(recorder.final)
	if err != nil {
		t.Fatalf("published record: %v", err)
	}
	lines := successorArgvLines(raw)
	if lines[0] != "0="+want[0] {
		t.Fatalf("child argv[0] = %q, want %q", lines[0], want[0])
	}
	if len(lines) != len(want) {
		t.Fatalf("child argv length = %d, want %d: %v", len(lines), len(want), lines)
	}
	for index, arg := range want[1:] {
		if lines[index+1] != "a="+arg {
			t.Fatalf("child argv[%d] = %q, want %q", index+1, lines[index+1], "a="+arg)
		}
	}
}

// TestSpawnSuccessorAbortedBeforeReadyEndsTheRecorder is the regression for the
// fixture's own failure window: the recorder is held behind a test-owned gate
// and the test aborts before it ever signals ready. Whatever the writer is
// waiting on, the child the launcher started must still exit, or a failing
// assertion would strand a recorder for the rest of the run.
func TestSpawnSuccessorAbortedBeforeReadyEndsTheRecorder(t *testing.T) {
	requireVerifiedExec(t)
	opts := v2ManagerOptions(t)
	paths := opts.Paths
	recorder, candidate := stageSuccessorArgvRecorder(t, paths)
	verified, _, manifestSHA, err := VerifyManagerCandidate(paths, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	// The gate exists before the launcher runs, so the recorder cannot pass it.
	recorder.holdBeforeReady(t)
	server := seededServerAuthority(t, opts, seedStoreForSpawn(t, opts), "", true)
	binding := HandoffBinding{
		OperationID: opA, RequestDigest: digestFor("spawn-abort"), AcceptedRevision: 11,
		SuccessorBuild: verified.Build, ManifestSHA256: manifestSHA,
	}
	outcome, err := server.spawnSuccessor(binding)
	if err != nil || outcome != spawnOutcomeStarted {
		t.Fatalf("spawn = %v, %v; want started", outcome, err)
	}
	recorder.assertCreated(t)
	// The recorder is running and published its own pid, but has not signalled
	// ready: this abort is strictly before readiness.
	awaitSuccessorRecorderSignal(t, recorder.pid, "pid")
	if _, err := os.Stat(recorder.ready); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the recorder signalled ready behind the closed gate: %v", err)
	}
	// Abort strictly before readiness and require the recorder's own exit
	// marker: the child the real launcher started must not outlive the test.
	if err := os.WriteFile(recorder.release, []byte("abort\n"), 0o600); err != nil {
		t.Fatalf("abort recorder: %v", err)
	}
	if err := awaitSuccessorRecorderExit(recorder.done, 10*time.Second); err != nil {
		t.Fatalf("the recorder did not exit after an abort before ready: %v", err)
	}
	if _, err := os.Stat(recorder.ready); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the aborted recorder signalled ready: %v", err)
	}
	if _, err := os.Stat(recorder.final); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the aborted recorder published a record: %v", err)
	}
}

// TestSpawnSuccessorRefusesUnverifiedExecutable proves a missing, non-private or
// custom copy is classified not_created before any process exists.
func TestSpawnSuccessorRefusesUnverifiedExecutable(t *testing.T) {
	opts := v2ManagerOptions(t)
	paths := opts.Paths
	server := seededServerAuthority(t, opts, seedStoreForSpawn(t, opts), "", true)
	build := testBuild(5)
	// A loose-mode copy is not a private published version.
	versionDir := filepath.Join(paths.VersionsDir, build.BuildID)
	if err := platform.EnsurePrivateDir(versionDir); err != nil {
		t.Fatal(err)
	}
	core := filepath.Join(versionDir, platform.CoreExecutableName)
	if err := os.WriteFile(core, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	binding := HandoffBinding{
		OperationID: opA, RequestDigest: digestFor("spawn-refuse"), AcceptedRevision: 4,
		SuccessorBuild: build, ManifestSHA256: digestFor("manifest-refuse"),
	}
	outcome, err := server.spawnSuccessor(binding)
	if err == nil || outcome != spawnOutcomeNotCreated {
		t.Fatalf("loose copy spawn = %v, %v; want not_created", outcome, err)
	}
	// A missing copy is also not_created, never unknown.
	if err := os.RemoveAll(versionDir); err != nil {
		t.Fatal(err)
	}
	outcome, err = server.spawnSuccessor(binding)
	if err == nil || outcome != spawnOutcomeNotCreated {
		t.Fatalf("missing copy spawn = %v, %v; want not_created", outcome, err)
	}
}

// seedStoreForSpawn creates the durable journal a locked manager needs before
// the exit path may terminalize a spawn failure.
func seedStoreForSpawn(t *testing.T, opts Options) *JournalStore {
	t.Helper()
	store, _ := seedEmptyV2(t, opts)
	return store
}

// TestManagerHandoffV2OldMethodUnsupported proves a v2 manager still answers the
// old v1 handoff shape with an explicit unsupported error and no effect.
func TestManagerHandoffV2OldMethodUnsupported(t *testing.T) {
	opts := v2ManagerOptions(t)
	store, base := seedEmptyV2(t, opts)
	server := seededServerAuthority(t, opts, store, "", true)
	before := readJournalBytes(t, opts.Paths.ManagerStatePath)
	reply := server.Handle(context.Background(), handoffRequest(opA, base))
	if reply.Error == nil || reply.Error.Code != lifecycle.CodeUnsupported {
		t.Fatalf("v1 handoff on a v2 manager = %+v", reply)
	}
	if after := readJournalBytes(t, opts.Paths.ManagerStatePath); !bytes.Equal(before, after) {
		t.Fatal("unsupported v1 handoff wrote the journal")
	}
	if server.closed() {
		t.Fatal("unsupported v1 handoff closed admission")
	}
}
