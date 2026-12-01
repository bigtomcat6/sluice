//go:build darwin

package supervisor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

func testRuntime(t *testing.T) platform.RuntimePaths {
	t.Helper()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	home := t.TempDir()
	root := ownedTestRoot(t, "r-")
	t.Setenv("HOME", home)
	paths, err := platform.ResolveRuntimePaths(home, root)
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func testOptions(t *testing.T, clock *fakeClock) Options {
	t.Helper()
	paths := testRuntime(t)
	if clock == nil {
		clock = newFakeClock(time.Unix(1700000000, 0))
	}
	host, err := NewProcessHost(ProcessHostOptions{
		Now:    clock.Now,
		Verify: func(string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return Options{
		Paths:        paths,
		Build:        testBuild(4),
		ManagerIPC:   lifecycle.ManagerIPC{Major: 1, Minor: 0},
		Capabilities: []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate, lifecycle.CapabilityForceStop},
		Host:         host,
		Now:          clock.Now,
		Log:          io.Discard,
		Test:         true,
	}
}

// newTestServer builds the passive server and then acts as explicit
// package-test authority in place of Run's real lock owner: it runs the same
// production ordinary startup decision and opens background work. This is a
// unit harness and is not evidence that a separate process took manager.lock.
func newTestServer(t *testing.T, opts Options) (*Server, *JournalStore) {
	t.Helper()
	store, err := NewJournalStore(opts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	opts.Store = store
	server, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	if decision := ordinaryStartupForTest(t, server); decision.Mode != startupModeOrdinary {
		t.Fatalf("test startup mode = %q, want ordinary", decision.Mode)
	}
	t.Cleanup(func() {
		cleanupTestHost(t, server.host)
		_ = server.Close()
		_ = server.WaitWorkers(context.Background())
	})
	return server, store
}

// ordinaryStartupForTest is the explicit test-only startup authority for the
// passive constructor. Production authority is only ever Run's real lock
// owner; no environment variable can turn this into a production bypass.
func ordinaryStartupForTest(t *testing.T, server *Server) startupDecision {
	t.Helper()
	server.markManagerLockHeld()
	decision, err := server.prepareStartup(nil)
	if err != nil {
		t.Fatalf("test startup guard: %v", err)
	}
	if decision.Mode == startupModeOrdinary {
		server.startBackground()
	}
	return decision
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	return addr
}

func sha256HexForTest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func revision(value lifecycle.Revision) *lifecycle.Revision {
	r := value
	return &r
}

func identityPtr(id lifecycle.Identity) *lifecycle.Identity { return &id }

func stopRequest(id lifecycle.OperationID, rev lifecycle.Revision, core lifecycle.Identity) lifecycle.Request {
	return lifecycle.Request{
		V:                1,
		ID:               id,
		Method:           lifecycle.MethodStop,
		ExpectedRevision: revision(rev),
		ExpectedCore:     identityPtr(core),
		Payload:          &lifecycle.StopPayload{ConfirmedInflight: true},
	}
}

func restartRequest(id lifecycle.OperationID, rev lifecycle.Revision, core lifecycle.Identity, candidate string) lifecycle.Request {
	return lifecycle.Request{
		V:                1,
		ID:               id,
		Method:           lifecycle.MethodRestartNow,
		ExpectedRevision: revision(rev),
		ExpectedCore:     identityPtr(core),
		Payload:          &lifecycle.RestartNowPayload{CandidateID: candidate, ConfirmedInflight: true},
	}
}

func forceRequest(id lifecycle.OperationID, rev lifecycle.Revision, core lifecycle.Identity, stopID lifecycle.OperationID) lifecycle.Request {
	return lifecycle.Request{
		V:                1,
		ID:               id,
		Method:           lifecycle.MethodForceStop,
		ExpectedRevision: revision(rev),
		ExpectedCore:     identityPtr(core),
		Payload:          &lifecycle.ForceStopPayload{StopOperationID: stopID},
	}
}

func statusRequest() lifecycle.Request {
	return lifecycle.Request{V: 1, ID: lifecycle.OperationID("eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"), Method: lifecycle.MethodStatus, Payload: &lifecycle.StatusPayload{}}
}

func configureRequest(id lifecycle.OperationID, rev lifecycle.Revision, candidate string) lifecycle.Request {
	return lifecycle.Request{
		V:                1,
		ID:               id,
		Method:           lifecycle.MethodConfigureTarget,
		ExpectedRevision: revision(rev),
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath:  "/tmp/router/config.toml",
			StateDir:    "/tmp/router/state",
			Source:      "test",
			CandidateID: candidate,
		},
	}
}

func toolRequest(id lifecycle.OperationID, rev lifecycle.Revision, candidate string) lifecycle.Request {
	return lifecycle.Request{
		V:                1,
		ID:               id,
		Method:           lifecycle.MethodRunTool,
		ExpectedRevision: revision(rev),
		Payload:          &lifecycle.RunToolPayload{Kind: "init", CandidateID: candidate},
	}
}

func handoffRequest(id lifecycle.OperationID, rev lifecycle.Revision) lifecycle.Request {
	return lifecycle.Request{
		V:                1,
		ID:               id,
		Method:           lifecycle.MethodHandoffManager,
		ExpectedRevision: revision(rev),
		Payload:          &lifecycle.HandoffManagerPayload{CandidateID: "candidate"},
	}
}

func replyAccepted(t *testing.T, reply lifecycle.Reply) *lifecycle.CommandAccepted {
	t.Helper()
	if reply.Error != nil {
		t.Fatalf("reply error = %+v", reply.Error)
	}
	accepted, ok := reply.Result.(*lifecycle.CommandAccepted)
	if !ok {
		t.Fatalf("result = %#v", reply.Result)
	}
	return accepted
}

func replyStatus(t *testing.T, reply lifecycle.Reply) lifecycle.ManagerStatus {
	t.Helper()
	if reply.Error != nil {
		t.Fatalf("reply error = %+v", reply.Error)
	}
	status, ok := reply.Result.(*lifecycle.StatusResult)
	if !ok {
		t.Fatalf("result = %#v", reply.Result)
	}
	return status.Status
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}

// startReadyCore starts the ignore-TERM helper and waits for its first
// heartbeat. The helper writes that heartbeat only after installing its
// SIGTERM handler, so callers may safely issue stop or force signals.
func startReadyCore(t *testing.T, ctx context.Context, host *ProcessHost) ChildIdentity {
	t.Helper()
	root := ""
	if testHostRuntimeRoot != nil {
		root = testHostRuntimeRoot(host)
	}
	if root == "" {
		root = ownedTestRoot(t, "h-")
	}
	// Reserve a unique name and remove only our just-created empty file, so
	// readiness can never be satisfied by a previous child's heartbeat.
	file, err := os.CreateTemp(root, "hb-")
	if err != nil {
		t.Fatal(err)
	}
	heartbeat := file.Name()
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(heartbeat); err != nil {
		t.Fatal(err)
	}
	id, err := host.Start(ctx, helperCoreSpec(t, heartbeat, true))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, func() bool {
		_, err := os.Stat(heartbeat)
		return err == nil
	})
	return id
}

func TestManagerSingleOwnerAndPeerBoundary(t *testing.T) {
	opts := testOptions(t, nil)
	opts.PeerUID = func(*net.UnixConn) (uint32, error) { return uint32(os.Getuid()) + 1, nil }
	ready := make(chan struct{}, 2)
	opts.Ready = func() { ready <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstErr := make(chan error, 1)
	go func() { firstErr <- Run(ctx, opts) }()
	select {
	case <-ready:
	case err := <-firstErr:
		t.Fatalf("first manager exited before ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("first manager did not become ready")
	}
	secondErr := make(chan error, 1)
	go func() { secondErr <- Run(context.Background(), opts) }()
	select {
	case err := <-secondErr:
		if err == nil || !strings.Contains(err.Error(), platform.CodeLocked) {
			t.Fatalf("duplicate manager = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("duplicate manager did not fail")
	}
	if managers := len(ready); managers > 0 {
		t.Fatalf("duplicate owner reached ready: %d", managers)
	}

	// A forged peer UID is rejected before any request is handled.
	conn, err := net.Dial("unix", opts.Paths.ManagerSocketPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	foreign := lifecycle.Request{V: 1, ID: lifecycle.OperationID("ffffffffffffffffffffffffffffffff"), Method: lifecycle.MethodHello, Payload: &lifecycle.HelloPayload{}}
	raw, marshalErr := json.Marshal(foreign)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(raw)))
	_, _ = conn.Write(header[:])
	_, _ = conn.Write(raw)
	if _, err := readFrame(conn); err == nil {
		t.Fatal("forged peer UID received a reply")
	}
	conn.Close()

	cancel()
	select {
	case err := <-firstErr:
		if err != nil {
			t.Fatalf("manager shutdown = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("manager did not stop")
	}
}

func TestManagerSerializesTargetAndTools(t *testing.T) {
	opts := testOptions(t, nil)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var calls atomic.Int32
	var overlaps atomic.Int32
	opts.ToolRunner = func(ctx context.Context, spec ToolSpec) error {
		if calls.Add(1) > 1 {
			overlaps.Add(1)
		}
		started <- struct{}{}
		<-release
		return nil
	}
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	accepted := replyAccepted(t, server.Handle(ctx, toolRequest(opA, 0, "candidate")))
	journal, err := store.Load()
	if err != nil || journal.Execution == nil || journal.Execution.Kind != lifecycle.MethodRunTool ||
		journal.Execution.OperationID != opA || journal.Execution.RequestDigest == "" ||
		journal.RecentCommands[0].AcceptedRevision != accepted.AcceptedRevision {
		t.Fatalf("tool execution intent = %+v receipt=%+v err=%v", journal.Execution, journal.RecentCommands, err)
	}
	if accepted.AcceptedRevision != 1 {
		t.Fatalf("tool accepted revision = %d", accepted.AcceptedRevision)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("tool did not start")
	}
	// Status never waits for the running tool.
	if status := replyStatus(t, server.Handle(ctx, statusRequest())); status.Revision != 1 {
		t.Fatalf("status revision = %d", status.Revision)
	}
	busy := server.Handle(ctx, configureRequest(opB, 1, "candidate"))
	if busy.Error == nil || busy.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("configure while tool runs = %+v", busy.Error)
	}
	close(release)
	waitFor(t, 3*time.Second, func() bool {
		status := replyStatus(t, server.Handle(ctx, statusRequest()))
		for _, receipt := range status.RecentCommands {
			if receipt.ID == opA && receipt.State == lifecycle.CommandCompleted {
				return true
			}
		}
		return false
	})
	replayed := replyAccepted(t, server.Handle(ctx, toolRequest(opA, 0, "candidate")))
	if replayed.AcceptedRevision != 1 || calls.Load() != 1 {
		t.Fatalf("tool replay executed again: revision=%d calls=%d", replayed.AcceptedRevision, calls.Load())
	}
	status := replyStatus(t, server.Handle(ctx, statusRequest()))
	configured := server.Handle(ctx, configureRequest(opB, status.Revision, "candidate"))
	replyAccepted(t, configured)
	if calls.Load() != 1 || overlaps.Load() != 0 {
		t.Fatalf("tools overlapped: calls=%d overlaps=%d", calls.Load(), overlaps.Load())
	}
}

func TestManagerHandoffPreservesCoreAndRejectsBusy(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0))
	opts := testOptions(t, clock)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	opts.ToolRunner = func(context.Context, ToolSpec) error {
		started <- struct{}{}
		<-release
		return nil
	}
	server, store := newTestServer(t, opts)
	server.testVerifyHandoffTarget = func(string) error { return nil }
	id, err := opts.Host.Start(context.Background(), helperCoreSpec(t, filepath.Join(opts.Paths.Root, "hb"), true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
	replyAccepted(t, server.Handle(context.Background(), toolRequest(opA, 0, "candidate")))
	<-started
	busy := server.Handle(context.Background(), handoffRequest(opB, 1))
	if busy.Error == nil || busy.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("busy handoff = %+v", busy.Error)
	}
	select {
	case <-server.Done():
		t.Fatal("busy handoff stopped the manager")
	default:
	}
	close(release)
	waitFor(t, 3*time.Second, func() bool { return server.Reserved() == "" })
	status := replyStatus(t, server.Handle(context.Background(), statusRequest()))
	accepted := replyAccepted(t, server.Handle(context.Background(), handoffRequest(opB, status.Revision)))
	if accepted.AcceptedRevision <= status.Revision {
		t.Fatalf("handoff revision = %d", accepted.AcceptedRevision)
	}
	select {
	case <-server.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("handoff did not stop the manager")
	}
	if err := syscall.Kill(int(id.PID), 0); err != nil {
		t.Fatalf("handoff killed the Core: %v", err)
	}
	journal, err := store.Load()
	if err != nil || journal.Execution == nil || journal.Execution.Kind != lifecycle.MethodHandoffManager ||
		journal.Execution.OperationID != opB || journal.Execution.RequestDigest == "" {
		t.Fatalf("handoff intent = %+v, %v", journal.Execution, err)
	}
}

func TestManagerForceStopRequiresCurrentOwnedManualStop(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0))
	opts := testOptions(t, clock)
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	id := startReadyCore(t, ctx, opts.Host)
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
	facts := bindTestCoreFacts(t, opts.Host, id)
	core := facts.Identity
	stopID := lifecycle.OperationID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	noStop := server.Handle(ctx, forceRequest(opB, 0, core, stopID))
	if noStop.Error == nil || noStop.Error.Code != lifecycle.CodeCoreStopNotCurrent {
		t.Fatalf("force without manual stop = %+v", noStop.Error)
	}
	if opts.Host.ForceSignalCount() != 0 {
		t.Fatal("rejected force sent a signal")
	}

	replyAccepted(t, server.Handle(ctx, stopRequest(stopID, 0, core)))
	waitFor(t, 3*time.Second, func() bool {
		_, ok := opts.Host.StopElapsed(stopID, core)
		return ok
	})
	wrong := core
	wrong.StartedAt++
	if reply := server.Handle(ctx, forceRequest(opC, 1, wrong, stopID)); reply.Error == nil || reply.Error.Code != lifecycle.CodeCoreIdentityMismatch {
		t.Fatalf("wrong identity = %+v", reply.Error)
	}
	clock.Advance(ForceMinElapsed - time.Millisecond)
	early := server.Handle(ctx, forceRequest(opD, 1, core, stopID))
	if early.Error == nil || early.Error.Code != lifecycle.CodeCoreForceEarly {
		t.Fatalf("early force = %+v", early.Error)
	}
	if opts.Host.ForceSignalCount() != 0 {
		t.Fatal("early force sent a signal")
	}
	clock.Advance(time.Millisecond)
	status := replyStatus(t, server.Handle(ctx, statusRequest()))
	if status.ManualStop == nil || status.ManualStop.Force.Kind != lifecycle.ForceEligible || status.ManualStop.StopElapsedMS == nil {
		t.Fatalf("mature manual stop status = %+v", status.ManualStop)
	}
	if opts.Host.ForceSignalCount() != 0 {
		t.Fatal("status alone sent a signal")
	}
	replyAccepted(t, server.Handle(ctx, forceRequest(opA, 1, core, stopID)))
	waitFor(t, 3*time.Second, func() bool { return opts.Host.ForceSignalCount() == 1 })
	waitFor(t, 3*time.Second, func() bool {
		observation, err := opts.Host.Observe(ctx)
		return err == nil && observation.State == ObservationExited
	})
	if opts.Host.StartCount() != 1 {
		t.Fatalf("force started a replacement Core: starts=%d", opts.Host.StartCount())
	}
	_ = server.Close()
	if err := server.WaitWorkers(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A new manager has no live Child and cannot replay force from journal IDs.
	restartOpts := opts
	restartHost, err := NewProcessHost(ProcessHostOptions{Now: clock.Now, Verify: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	restartOpts.Host = restartHost
	restartOpts.Store = store
	restart, err := NewServer(restartOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer restart.Close()
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	recovered := restart.Handle(ctx, forceRequest(lifecycle.OperationID("99999999999999999999999999999999"), journal.Revision, core, stopID))
	if recovered.Error == nil || recovered.Error.Code != lifecycle.CodeCoreNotOwned {
		t.Fatalf("recovered force = %+v", recovered.Error)
	}
	if restartOpts.Host.ForceSignalCount() != 0 {
		t.Fatal("recovered manager signalled from a journal PID")
	}
}
func TestManagerForceStopDedupAndRecheck(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0))
	opts := testOptions(t, clock)
	server, _ := newTestServer(t, opts)
	ctx := context.Background()
	id := startReadyCore(t, ctx, opts.Host)
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
	facts := bindTestCoreFacts(t, opts.Host, id)
	core := facts.Identity
	stopID := lifecycle.OperationID("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	replyAccepted(t, server.Handle(ctx, stopRequest(stopID, 0, core)))
	waitFor(t, 3*time.Second, func() bool {
		_, ok := opts.Host.StopElapsed(stopID, core)
		return ok
	})
	clock.Advance(36 * time.Second)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	opts.Host.setCheckChild(func() error {
		once.Do(func() { close(entered) })
		<-release
		return nil
	})
	accepted := replyAccepted(t, server.Handle(ctx, forceRequest(lifecycle.OperationID("abababababababababababababababab"), 1, core, stopID)))
	if accepted.AcceptedRevision != 2 {
		t.Fatalf("force accepted revision = %d", accepted.AcceptedRevision)
	}
	<-entered
	replay := replyAccepted(t, server.Handle(ctx, forceRequest(lifecycle.OperationID("abababababababababababababababab"), 1, core, stopID)))
	if replay.AcceptedRevision != accepted.AcceptedRevision {
		t.Fatalf("replay revision = %d", replay.AcceptedRevision)
	}
	changed := server.Handle(ctx, lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("abababababababababababababababab"), Method: lifecycle.MethodForceStop, ExpectedRevision: revision(1), ExpectedCore: identityPtr(core),
		Payload: &lifecycle.ForceStopPayload{StopOperationID: "33333333333333333333333333333333"},
	})
	if changed.Error == nil || changed.Error.Code != lifecycle.CodeRequestIDConflict {
		t.Fatalf("changed payload = %+v", changed.Error)
	}
	second := server.Handle(ctx, forceRequest(opD, 2, core, stopID))
	if second.Error == nil || second.Error.Code != lifecycle.CodeCoreForceAlreadyRequested {
		t.Fatalf("second force ID = %+v", second.Error)
	}
	close(release)
	waitFor(t, 10*time.Second, func() bool { return opts.Host.ForceSignalCount() == 1 })
	waitFor(t, 10*time.Second, func() bool {
		observation, err := opts.Host.Observe(ctx)
		return err == nil && observation.State == ObservationExited
	})

	// A stale revision returns the same arbitration status and executes nothing.
	secondOpts := testOptions(t, clock)
	secondServer, _ := newTestServer(t, secondOpts)
	secondID := startReadyCore(t, ctx, secondOpts.Host)
	secondFacts := bindTestCoreFacts(t, secondOpts.Host, secondID)
	secondCore := secondFacts.Identity
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(secondID.PID)) })
	secondStop := lifecycle.OperationID("cccccccccccccccccccccccccccccccc")
	replyAccepted(t, secondServer.Handle(ctx, stopRequest(secondStop, 0, secondCore)))
	waitFor(t, 3*time.Second, func() bool { _, ok := secondOpts.Host.StopElapsed(secondStop, secondCore); return ok })
	clock.Advance(36 * time.Second)
	stale := secondServer.Handle(ctx, forceRequest(lifecycle.OperationID("dddddddddddddddddddddddddddddddd"), 0, secondCore, secondStop))
	if stale.Error == nil || stale.Error.Code != lifecycle.CodeRevisionConflict || stale.Error.CurrentStatus == nil || stale.Result != nil {
		t.Fatalf("stale force = %+v", stale)
	}
	if secondOpts.Host.ForceSignalCount() != 0 {
		t.Fatal("stale force sent a signal")
	}
}

func TestManagerRevisionConflictReturnsCurrentStatus(t *testing.T) {
	opts := testOptions(t, nil)
	server, _ := newTestServer(t, opts)
	ctx := context.Background()
	id, err := opts.Host.Start(ctx, helperCoreSpec(t, filepath.Join(opts.Paths.Root, "hb"), false))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
	accepted := replyAccepted(t, server.Handle(ctx, lifecycle.Request{
		V: 1, ID: opA, Method: lifecycle.MethodSetAutoPolicy, ExpectedRevision: revision(0),
		Payload: &lifecycle.SetAutoPolicyPayload{Enabled: false},
	}))
	status := replyStatus(t, server.Handle(ctx, statusRequest()))
	if accepted.AcceptedRevision != status.Revision || status.Revision != 1 {
		t.Fatalf("revision = accepted %d status %d", accepted.AcceptedRevision, status.Revision)
	}
	stale := server.Handle(ctx, forceRequest(opB, 0, id, lifecycle.OperationID("66666666666666666666666666666666")))
	if stale.Error == nil || stale.Error.Code != lifecycle.CodeRevisionConflict ||
		stale.Error.CurrentStatus == nil || stale.Result != nil {
		t.Fatalf("force conflict = %+v", stale)
	}
	if stale.Error.CurrentStatus.Revision != status.Revision || stale.Error.CurrentStatus.ManagerBuild != status.ManagerBuild {
		t.Fatalf("conflict status = %+v want %+v", stale.Error.CurrentStatus, status)
	}
	staleConfigure := server.Handle(ctx, configureRequest(opC, 0, "candidate"))
	if staleConfigure.Error == nil || staleConfigure.Error.Code != lifecycle.CodeRevisionConflict || staleConfigure.Error.CurrentStatus == nil {
		t.Fatalf("configure conflict = %+v", staleConfigure.Error)
	}
	if got := replyStatus(t, server.Handle(ctx, statusRequest())); got.LaunchTarget != nil || got.Revision != 1 {
		t.Fatalf("conflict executed an effect: %+v", got)
	}
}

func TestSocketFrameBoundsDeadlinesAndStaleSockets(t *testing.T) {
	opts := testOptions(t, nil)
	opts.HandleDelay = 4 * time.Second
	ready := make(chan struct{})
	opts.Ready = func() { close(ready) }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, opts) }()
	<-ready
	path := opts.Paths.ManagerSocketPath
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %#o", info.Mode().Perm())
	}
	rootInfo, err := os.Stat(opts.Paths.Root)
	if err != nil || rootInfo.Mode().Perm() != 0o700 {
		t.Fatalf("root mode = %v, %v", rootInfo, err)
	}

	// Zero-length frame.
	conn := dialSocket(t, path)
	var zeroHeader [4]byte
	_, _ = conn.Write(zeroHeader[:])
	if _, err := readFrame(conn); err == nil {
		t.Fatal("zero-length frame received a reply")
	}
	conn.Close()

	// Invalid JSON strict frame.
	conn = dialSocket(t, path)
	writeFrameBytes(t, conn, []byte("{"))
	if _, err := readFrame(conn); err == nil {
		t.Fatal("invalid JSON frame received a reply")
	}
	conn.Close()

	// Oversize frame.
	conn = dialSocket(t, path)
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(lifecycle.MaxFrameBytes+1))
	_, _ = conn.Write(header[:])
	if _, err := readFrame(conn); err == nil {
		t.Fatal("oversize frame received a reply")
	}
	conn.Close()

	// Truncated frame.
	conn = dialSocket(t, path)
	binary.BigEndian.PutUint32(header[:], 10)
	_, _ = conn.Write(header[:])
	_, _ = conn.Write([]byte("123"))
	_ = conn.(*net.UnixConn).CloseWrite()
	if _, err := readFrame(conn); err == nil {
		t.Fatal("truncated frame received a reply")
	}
	conn.Close()

	// Slow frame is closed at the read deadline.
	conn = dialSocket(t, path)
	binary.BigEndian.PutUint32(header[:], 100)
	_, _ = conn.Write(header[:])
	_, _ = conn.Write([]byte("{"))
	started := time.Now()
	if _, err := readFrame(conn); err == nil || time.Since(started) > 5*time.Second {
		t.Fatalf("slow frame result = %v after %s", err, time.Since(started))
	}
	conn.Close()

	// A valid request whose handler exceeds the response deadline gets closed.
	conn = dialSocket(t, path)
	writeFrame(t, conn, lifecycle.Request{V: 1, ID: lifecycle.OperationID("77777777777777777777777777777777"), Method: lifecycle.MethodHello, Payload: &lifecycle.HelloPayload{}})
	_ = conn.SetReadDeadline(time.Now().Add(6 * time.Second))
	lateStarted := time.Now()
	if _, err := readFrame(conn); err == nil || time.Since(lateStarted) > 3500*time.Millisecond {
		t.Fatalf("late response bound = %v after %s", err, time.Since(lateStarted))
	}
	conn.Close()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("manager did not stop")
	}
}

func TestStaleSocketOnlyReplacedWithoutLiveOwner(t *testing.T) {
	opts := testOptions(t, nil)
	// Leave a stale socket file behind.
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: opts.Paths.ManagerSocketPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(opts.Paths.ManagerSocketPath, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = listener.Close()
	ready := make(chan struct{})
	opts.Ready = func() { close(ready) }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, opts) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("stale socket was not replaced: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("stale replacement did not become ready")
	}

	// An active owner at the path is never removed.
	opts2 := testOptions(t, nil)
	active, err := net.ListenUnix("unix", &net.UnixAddr{Name: opts2.Paths.ManagerSocketPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	if err := Run(context.Background(), opts2); !errors.Is(err, ErrSocketActive) {
		t.Fatalf("active socket = %v", err)
	}
	if _, err := os.Stat(opts2.Paths.ManagerSocketPath); err != nil {
		t.Fatal("active socket was removed")
	}
	cancel()
	<-done
}

func dialSocket(t *testing.T, path string) net.Conn {
	t.Helper()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	return conn
}

func writeFrameBytes(t *testing.T, w io.Writer, raw []byte) {
	t.Helper()
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(raw)))
	if _, err := w.Write(header[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(raw); err != nil {
		t.Fatal(err)
	}
}

func writeFrame(t *testing.T, w io.Writer, request lifecycle.Request) {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(raw)))
	if _, err := w.Write(header[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(raw); err != nil {
		t.Fatal(err)
	}
}

func readFrame(r io.Reader) (lifecycle.Reply, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return lifecycle.Reply{}, err
	}
	length := binary.BigEndian.Uint32(header[:])
	if length == 0 || length > lifecycle.MaxFrameBytes {
		return lifecycle.Reply{}, fmt.Errorf("bad length %d", length)
	}
	raw := make([]byte, length)
	if _, err := io.ReadFull(r, raw); err != nil {
		return lifecycle.Reply{}, err
	}
	return lifecycle.DecodeReply(raw)
}

func TestTestModeRegistryAndPerRootSingleInstance(t *testing.T) {
	opts1 := testOptions(t, nil)
	opts2 := testOptions(t, nil)
	ready1 := make(chan struct{})
	ready2 := make(chan struct{})
	opts1.Ready = func() { close(ready1) }
	opts2.Ready = func() { close(ready2) }
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	err1 := make(chan error, 1)
	err2 := make(chan error, 1)
	go func() { err1 <- Run(ctx1, opts1) }()
	go func() { err2 <- Run(ctx2, opts2) }()
	select {
	case <-ready1:
	case err := <-err1:
		t.Fatalf("root1: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("root1 not ready")
	}
	select {
	case <-ready2:
	case err := <-err2:
		t.Fatalf("root2: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("root2 not ready")
	}
	for _, root := range []string{opts1.Paths.Root, opts2.Paths.Root} {
		if _, err := os.Stat(filepath.Join(root, platform.InstanceName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("manager wrote a formal instance under %s: %v", root, err)
		}
	}
	if duplicate := Run(context.Background(), opts1); duplicate == nil || !strings.Contains(duplicate.Error(), platform.CodeLocked) {
		t.Fatalf("same root duplicate = %v", duplicate)
	}
	cancel1()
	cancel2()
	<-err1
	<-err2
}

func TestStaleSocketReplacementRaceIsRejected(t *testing.T) {
	opts := testOptions(t, nil)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: opts.Paths.ManagerSocketPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(opts.Paths.ManagerSocketPath, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = listener.Close()
	var replacement *net.UnixListener
	beforeStaleSocketRemove = func() {
		_ = os.Remove(opts.Paths.ManagerSocketPath)
		replacement, _ = net.ListenUnix("unix", &net.UnixAddr{Name: opts.Paths.ManagerSocketPath, Net: "unix"})
	}
	t.Cleanup(func() {
		beforeStaleSocketRemove = nil
		if replacement != nil {
			_ = replacement.Close()
		}
	})
	if _, _, err := listenManagerSocket(opts.Paths, nil); !errors.Is(err, ErrSocketActive) {
		t.Fatalf("replacement race = %v", err)
	}
	if replacement == nil {
		t.Fatal("replacement socket was not created")
	}
	if _, err := os.Stat(opts.Paths.ManagerSocketPath); err != nil {
		t.Fatal("replacement socket was removed")
	}
}

func TestForceStopSignalFailureIsFenced(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0))
	opts := testOptions(t, clock)
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	id := startReadyCore(t, ctx, opts.Host)
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
	facts := bindTestCoreFacts(t, opts.Host, id)
	core := facts.Identity
	stopID := lifecycle.OperationID("12121212121212121212121212121212")
	replyAccepted(t, server.Handle(ctx, stopRequest(stopID, 0, core)))
	waitFor(t, 3*time.Second, func() bool { _, ok := opts.Host.StopElapsed(stopID, core); return ok })
	clock.Advance(36 * time.Second)
	var killCalls atomic.Int32
	opts.Host.setForceKillCore(func(_ int, signal syscall.Signal) error {
		killCalls.Add(1)
		if signal != syscall.SIGKILL {
			t.Fatalf("signal = %v", signal)
		}
		return syscall.EPERM
	})
	forceID := lifecycle.OperationID("34343434343434343434343434343434")
	replyAccepted(t, server.Handle(ctx, forceRequest(forceID, 1, core, stopID)))
	waitFor(t, 3*time.Second, func() bool {
		journal, err := store.Load()
		if err != nil {
			return false
		}
		for _, receipt := range journal.RecentCommands {
			if receipt.ID == forceID {
				return receipt.State == lifecycle.CommandFailed && receipt.ResultCode == lifecycle.CodeIO
			}
		}
		return false
	})
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.ManualStop == nil || journal.ManualStop.ForceAttempt == nil || journal.ManualStop.ForceAttempt.NotSent {
		t.Fatalf("signal failure was reported as not sent: %+v", journal.ManualStop)
	}
	status := replyStatus(t, server.Handle(ctx, statusRequest()))
	if status.ManualStop == nil || status.ManualStop.Force.Kind != lifecycle.ForceBlocked ||
		status.ManualStop.Force.Code != lifecycle.CodeCoreForceAlreadyRequested {
		t.Fatalf("signal failure force availability = %+v", status.ManualStop)
	}
	if killCalls.Load() != 1 {
		t.Fatalf("signal syscalls = %d, want exactly one", killCalls.Load())
	}
	opts.Host.setForceKillCore(nil)
	again := server.Handle(ctx, forceRequest(lifecycle.OperationID("56565656565656565656565656565656"), status.Revision, core, stopID))
	if again.Error == nil || again.Error.Code != lifecycle.CodeCoreForceAlreadyRequested {
		t.Fatalf("signal failure was retried = %+v", again.Error)
	}
	if opts.Host.ForceSignalCount() != 1 || opts.Host.StartCount() != 1 {
		t.Fatalf("signal failure effect counts: signals=%d starts=%d", opts.Host.ForceSignalCount(), opts.Host.StartCount())
	}
}
func TestManagerHandoffRunReleasesLockWithoutStoppingCore(t *testing.T) {
	opts := testOptions(t, nil)
	opts.VerifyHandoffTarget = func(string) error { return nil }
	id, err := opts.Host.Start(context.Background(), helperCoreSpec(t, filepath.Join(opts.Paths.Root, "hb"), true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
	ready := make(chan struct{})
	opts.Ready = func() { close(ready) }
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), opts) }()
	<-ready
	conn := dialSocket(t, opts.Paths.ManagerSocketPath)
	writeFrame(t, conn, handoffRequest(opA, 0))
	replyAccepted(t, mustReadFrame(t, conn))
	conn.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handoff did not exit Run")
	}
	release, err := platform.AcquireManagerLock(opts.Paths)
	if err != nil {
		t.Fatalf("manager lock was not released: %v", err)
	}
	_ = release()
	if err := syscall.Kill(int(id.PID), 0); err != nil {
		t.Fatalf("handoff killed the Core: %v", err)
	}
}

func TestManagerExitDoesNotStopCore(t *testing.T) {
	opts := testOptions(t, nil)
	opts.VerifyHandoffTarget = func(string) error { return nil }
	id, err := opts.Host.Start(context.Background(), helperCoreSpec(t, filepath.Join(opts.Paths.Root, "hb"), true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
	ready := make(chan struct{})
	opts.Ready = func() { close(ready) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, opts) }()
	<-ready
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("manager did not exit")
	}
	if err := syscall.Kill(int(id.PID), 0); err != nil {
		t.Fatalf("manager exit killed the Core: %v", err)
	}
}

func mustReadFrame(t *testing.T, conn net.Conn) lifecycle.Reply {
	t.Helper()
	reply, err := readFrame(conn)
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestForceStopChildExitBeforeEffectNeverSignals(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0))
	opts := testOptions(t, clock)
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	id := startReadyCore(t, ctx, opts.Host)
	facts := bindTestCoreFacts(t, opts.Host, id)
	core := facts.Identity
	stopID := lifecycle.OperationID("abababababababababababababababab")
	replyAccepted(t, server.Handle(ctx, stopRequest(stopID, 0, core)))
	waitFor(t, 3*time.Second, func() bool { _, ok := opts.Host.StopElapsed(stopID, core); return ok })
	clock.Advance(36 * time.Second)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	opts.Host.setCheckChild(func() error {
		once.Do(func() { close(entered) })
		<-release
		return nil
	})
	replyAccepted(t, server.Handle(ctx, forceRequest(lifecycle.OperationID("bcbcbcbcbcbcbcbcbcbcbcbcbcbcbcbc"), 1, core, stopID)))
	<-entered
	if err := syscall.Kill(int(id.PID), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	var status syscall.WaitStatus
	if _, err := syscall.Wait4(int(id.PID), &status, 0, nil); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitFor(t, 3*time.Second, func() bool {
		journal, err := store.Load()
		return err == nil && journal.ManualStop != nil && journal.ManualStop.ForceAttempt != nil &&
			journal.ManualStop.ForceAttempt.Receipt.State == lifecycle.CommandFailed &&
			journal.ManualStop.ForceAttempt.NotSent
	})
	if opts.Host.ForceSignalCount() != 0 {
		t.Fatal("force signalled after the accepted Child had already exited and was reaped")
	}
}

func TestHandoffAdmissionUnderSameArbitrationLock(t *testing.T) {
	opts := testOptions(t, nil)
	server, store := newTestServer(t, opts)
	server.testVerifyHandoffTarget = func(string) error { return nil }
	entered := make(chan struct{})
	release := make(chan struct{})
	server.testHookHandoffLocked = func() {
		close(entered)
		<-release
	}
	handoffResult := make(chan lifecycle.Reply, 1)
	go func() { handoffResult <- server.Handle(context.Background(), handoffRequest(opA, 0)) }()
	<-entered
	configureResult := make(chan lifecycle.Reply, 1)
	go func() { configureResult <- server.Handle(context.Background(), configureRequest(opB, 0, "candidate")) }()
	close(release)
	replyAccepted(t, <-handoffResult)
	configured := <-configureResult
	if configured.Error == nil || configured.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("mutation admitted after handoff lock: %+v", configured)
	}
	select {
	case <-server.Done():
	default:
		t.Fatal("handoff did not terminate the manager")
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.LaunchTarget != nil {
		t.Fatalf("queued mutation executed after handoff: %+v", journal.LaunchTarget)
	}
	if journal.Execution == nil || journal.Execution.Kind != lifecycle.MethodHandoffManager || journal.Execution.OperationID != opA {
		t.Fatalf("handoff intent not durable with acceptance: %+v", journal.Execution)
	}
}

func TestStartupAbortsUnknownReservedExecution(t *testing.T) {
	opts := testOptions(t, nil)
	store, err := NewJournalStore(opts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	base := testEmptyJournal()
	receipt := lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("startup"), State: lifecycle.CommandStateAccepted}
	next, _, err := Reduce(base, CommandAcceptanceEvent{
		ExpectedRevision: base.Revision,
		Receipt:          receipt,
		Intent: ReservationEvent{ExpectedRevision: base.Revision, OperationID: opA, Kind: lifecycle.MethodRunTool,
			ToolKind: "init", CandidateID: "candidate", ConfigPath: "/tmp/router/config.toml", StateDir: "/tmp/router/state"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(base.Revision, next); err != nil {
		t.Fatal(err)
	}
	opts.Store = store
	server, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ordinaryStartupForTest(t, server)
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Execution == nil || !journal.Execution.Unknown || journal.Execution.ToolKind != "init" {
		t.Fatalf("unknown execution fence = %+v", journal.Execution)
	}
	found := false
	for _, row := range journal.RecentCommands {
		if row.ID == opA {
			found = true
			if row.State != lifecycle.CommandFailed || row.ResultCode != ResultManagerRestartUnknown {
				t.Fatalf("startup terminal receipt = %+v", row)
			}
		}
	}
	if !found {
		t.Fatal("startup did not terminalize the reserved command")
	}
	ctx := context.Background()
	configured := server.Handle(ctx, lifecycle.Request{V: 1, ID: opB, Method: lifecycle.MethodConfigureTarget,
		ExpectedRevision: revision(journal.Revision), Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: "/tmp/other/config.toml", StateDir: "/tmp/other/state", Source: "x", CandidateID: "candidate"}})
	if configured.Error == nil || configured.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("target changed under unknown execution = %+v", configured.Error)
	}
	tool := server.Handle(ctx, lifecycle.Request{V: 1, ID: opC, Method: lifecycle.MethodRunTool,
		ExpectedRevision: revision(journal.Revision), Payload: &lifecycle.RunToolPayload{Kind: "migrate", CandidateID: "candidate"}})
	if tool.Error == nil || tool.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("new tool ran under unknown execution = %+v", tool.Error)
	}
	handoff := server.Handle(ctx, handoffRequest(opD, journal.Revision))
	if handoff.Error == nil || handoff.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("handoff ignored unknown execution = %+v", handoff.Error)
	}
	select {
	case <-server.Done():
		t.Fatal("handoff disabled the manager under unknown execution")
	default:
	}
}

func TestImmediateCommandReceiptsAndEveryErrorRoundTrips(t *testing.T) {
	opts := testOptions(t, nil)
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	replyAccepted(t, server.Handle(ctx, configureRequest(opA, 0, "candidate")))
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.RecentCommands[0].State != lifecycle.CommandCompleted {
		t.Fatalf("configure receipt = %+v", journal.RecentCommands[0])
	}
	replyAccepted(t, server.Handle(ctx, lifecycle.Request{
		V: 1, ID: opB, Method: lifecycle.MethodSetAutoPolicy, ExpectedRevision: revision(journal.Revision),
		Payload: &lifecycle.SetAutoPolicyPayload{Enabled: false},
	}))
	journal, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.RecentCommands[len(journal.RecentCommands)-1].State != lifecycle.CommandCompleted {
		t.Fatalf("policy receipt = %+v", journal.RecentCommands)
	}

	waitingOpts := testOptions(t, nil)
	waitingStore, err := NewJournalStore(waitingOpts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	waiting := testWaitingJournal()
	if err := waitingStore.Save(0, waiting); err != nil {
		t.Fatal(err)
	}
	waitingOpts.Store = waitingStore
	cancelServer, err := NewServer(waitingOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer cancelServer.Close()
	cancel := cancelServer.Handle(ctx, lifecycle.Request{
		V: 1, ID: opB, Method: lifecycle.MethodCancelIdleRestart, ExpectedRevision: revision(1),
		Payload: &lifecycle.CancelIdleRestartPayload{OperationID: opA},
	})
	replyAccepted(t, cancel)
	journal, err = waitingStore.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.RecentCommands[0].State != lifecycle.CommandCompleted {
		t.Fatalf("cancel receipt = %+v", journal.RecentCommands[0])
	}

	wrongOp := cancelServer.Handle(ctx, lifecycle.Request{
		V: 1, ID: opC, Method: lifecycle.MethodCancelIdleRestart, ExpectedRevision: revision(journal.Revision),
		Payload: &lifecycle.CancelIdleRestartPayload{OperationID: opD},
	})
	if wrongOp.Error == nil || wrongOp.Error.Code != lifecycle.CodeInvalidRequest {
		t.Fatalf("wrong cancel operation = %+v", wrongOp.Error)
	}
	roundtripReply(t, wrongOp)
	stale := cancelServer.Handle(ctx, lifecycle.Request{
		V: 1, ID: opD, Method: lifecycle.MethodCancelIdleRestart, ExpectedRevision: revision(1),
		Payload: &lifecycle.CancelIdleRestartPayload{OperationID: opA},
	})
	if stale.Error == nil || stale.Error.Code != lifecycle.CodeRevisionConflict ||
		stale.Error.CurrentStatus == nil || stale.Result != nil {
		t.Fatalf("stale cancel = %+v", stale)
	}
	roundtripReply(t, stale)
	conflict := server.Handle(ctx, configureRequest(opC, 0, "candidate"))
	roundtripReply(t, conflict)
	if conflict.Error == nil || conflict.Error.Code != lifecycle.CodeRevisionConflict || conflict.Error.CurrentStatus == nil {
		t.Fatalf("configure conflict = %+v", conflict.Error)
	}
}

func roundtripReply(t *testing.T, reply lifecycle.Reply) {
	t.Helper()
	raw, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := lifecycle.DecodeReply(raw)
	if err != nil {
		t.Fatalf("emitted reply did not decode: %v raw=%s", err, raw)
	}
	if decoded.ID != reply.ID || (decoded.Error == nil) != (reply.Error == nil) {
		t.Fatalf("roundtrip reply = %+v want %+v", decoded, reply)
	}
}

func TestUnverifiedOwnedCoreIsNeverReportedAbsent(t *testing.T) {
	opts := testOptions(t, nil)
	server, _ := newTestServer(t, opts)
	id, err := opts.Host.Start(context.Background(), helperCoreSpec(t, filepath.Join(opts.Paths.Root, "hb"), true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(id.PID)) })
	status := replyStatus(t, server.Handle(context.Background(), statusRequest()))
	if status.Core.State != lifecycle.CoreUnverified {
		t.Fatalf("unverified running Core = %+v", status.Core)
	}
	stop := server.Handle(context.Background(), stopRequest(opA, 0, id))
	if stop.Error == nil || stop.Error.Code != lifecycle.CodeCoreIdentityUnverified {
		t.Fatalf("unverified stop = %+v", stop.Error)
	}
}

func TestAllReplyErrorShapesRoundTrip(t *testing.T) {
	opts := testOptions(t, nil)
	server, _ := newTestServer(t, opts)
	status := replyStatus(t, server.Handle(context.Background(), statusRequest()))
	codes := []string{
		lifecycle.CodeInvalidRequest, lifecycle.CodeRequestIDConflict,
		lifecycle.CodeCoreIdentityUnverified, lifecycle.CodeCoreIdentityMismatch,
		lifecycle.CodeTransactionBusy, lifecycle.CodeCoreStopNotCurrent,
		lifecycle.CodeCoreNotOwned, lifecycle.CodeCoreStopUnverified,
		lifecycle.CodeCoreForceEarly, lifecycle.CodeCoreForceAlreadyRequested,
		lifecycle.CodeIO, lifecycle.CodeUnsupported,
	}
	for _, code := range codes {
		roundtripReply(t, errorReply(statusRequest(), code, nil))
	}
	roundtripReply(t, errorReply(statusRequest(), lifecycle.CodeRevisionConflict, &status))
}

func TestHandoffPersistenceFailureDoesNotAck(t *testing.T) {
	opts := testOptions(t, nil)
	server, _ := newTestServer(t, opts)
	server.testVerifyHandoffTarget = func(string) error { return nil }
	restore := journalRename
	journalRename = func(string, string) error { return errors.New("synthetic rename failure") }
	defer func() { journalRename = restore }()
	reply := server.Handle(context.Background(), handoffRequest(opA, 0))
	if reply.Error == nil || reply.Error.Code != lifecycle.CodeIO || reply.Result != nil {
		t.Fatalf("failed handoff = %+v", reply)
	}
	select {
	case <-server.Done():
		t.Fatal("failed handoff closed the manager")
	default:
	}
}

func TestStartupConservativelyAbortsRestartExecution(t *testing.T) {
	opts := testOptions(t, nil)
	store, err := NewJournalStore(opts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	journal, _ := testManualStopJournal(t, lifecycle.MethodRestartNow, "startup-restart")
	if journal.Execution == nil {
		t.Fatal("restart did not persist its execution intent")
	}
	if err := store.Save(0, journal); err != nil {
		t.Fatal(err)
	}
	opts.Store = store
	server, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ordinaryStartupForTest(t, server)
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Execution != nil || loaded.ManualStop == nil || !loaded.ManualStop.RestartAborted ||
		loaded.ManualStop.Command.ResultCode != lifecycle.ResultCoreRestartAborted {
		t.Fatalf("startup restart execution = %+v manual=%+v", loaded.Execution, loaded.ManualStop)
	}
}

func TestStartupLoadedCoordinationKeepsAdmissionReservation(t *testing.T) {
	for _, method := range []string{lifecycle.MethodRegisterCustom, lifecycle.MethodHandoffManagerV2} {
		t.Run(method, func(t *testing.T) {
			opts := testOptions(t, nil)
			core := lifecycle.Identity{PID: 6161, StartedAt: 1700000000001}
			var shutdowns atomic.Int32
			external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/api/v3/core/shutdown" {
					shutdowns.Add(1)
				}
				// An incorrectly admitted stop must finish without a real Core or drain wait.
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			t.Cleanup(external.Close)
			stateDir := filepath.Join(opts.Paths.Root, "state")
			if err := os.Mkdir(stateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stateDir, platform.SecretControlToken),
				[]byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"), 0o600); err != nil {
				t.Fatal(err)
			}
			dataAddr := freeLoopbackAddr(t)
			controlAddr := external.Listener.Addr().String()
			config := "schema_version = 4\n[server]\ndata_addr = " + strconv.Quote(dataAddr) +
				"\ncontrol_addr = " + strconv.Quote(controlAddr) + "\n"
			if err := os.WriteFile(filepath.Join(opts.Paths.Root, "config.toml"), []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			cleanup, err := platform.WriteTestInstance(opts.Paths.Root, platform.Instance{
				PID: int(core.PID), StartedAt: core.StartedAt, Version: "1.0.0",
				Commit: strings.Repeat("a", 40), ControlAddr: controlAddr, DataAddr: dataAddr,
				StateDir: stateDir, Test: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanup)
			store, err := NewJournalStore(opts.Paths.ManagerStatePath)
			if err != nil {
				t.Fatal(err)
			}
			base, err := store.MigrateV2(0)
			if err != nil {
				t.Fatal(err)
			}
			event := testAcceptCustomEvent(t, base, opA)
			if method == lifecycle.MethodHandoffManagerV2 {
				event = testAcceptHandoffEvent(t, base, opA)
			}
			accepted, _, err := Reduce(base, event)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Save(base.Revision, accepted); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(opts.Paths.ManagerStatePath)
			if err != nil {
				t.Fatal(err)
			}
			opts.Store = store
			server, err := NewServer(opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = server.Close()
				_ = server.WaitWorkers(context.Background())
			})
			response := server.Handle(context.Background(), stopRequest(opB, accepted.Revision, core))
			if response.Error == nil || response.Error.Code != lifecycle.CodeTransactionBusy {
				t.Errorf("stop alongside loaded %s = %+v, want transaction_busy", method, response)
			}
			if reserved := server.Reserved(); reserved != method {
				t.Errorf("loaded reservation = %q, want %q", reserved, method)
			}
			_ = server.Close()
			if err := server.WaitWorkers(context.Background()); err != nil {
				t.Fatal(err)
			}
			if calls := shutdowns.Load(); calls != 0 {
				t.Errorf("loaded coordination allowed %d Core shutdown requests", calls)
			}
			if _, owned := opts.Host.OwnershipIdentity(); owned || opts.Host.StartCount() != 0 || opts.Host.ForceSignalCount() != 0 {
				t.Error("loaded coordination recovered Child authority or executed a process effect")
			}
			if current := server.currentJournal(); !reflect.DeepEqual(current, accepted) {
				t.Error("loaded coordination or rejected stop changed the in-memory journal")
			}
			after, err := os.ReadFile(opts.Paths.ManagerStatePath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Error("loaded coordination or rejected stop changed the durable journal")
			}
		})
	}
}

// TestStartupV1PendingHandoffIsPreservedUnsupported replaces the old
// "matching build auto-completes the handoff" expectation. A v1 pending handoff
// is an explicit exception: the startup guard must recognize it before any
// generic recovery and never complete, clear or migrate it, even when this
// build is the recorded successor.
func TestStartupV1PendingHandoffIsPreservedUnsupported(t *testing.T) {
	for _, successor := range []bool{false, true} {
		t.Run(fmt.Sprintf("successor=%t", successor), func(t *testing.T) {
			opts := testOptions(t, nil)
			store, err := NewJournalStore(opts.Paths.ManagerStatePath)
			if err != nil {
				t.Fatal(err)
			}
			base := testEmptyJournal()
			candidate := "some-other-build"
			if successor {
				candidate = opts.Build.BuildID
			}
			receipt := lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("handoff-start"), State: lifecycle.CommandStateAccepted}
			next, _, err := Reduce(base, CommandAcceptanceEvent{
				ExpectedRevision: 0, Receipt: receipt,
				Intent: ReservationEvent{ExpectedRevision: 0, OperationID: opA, Kind: lifecycle.MethodHandoffManager, CandidateID: candidate},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Save(0, next); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(opts.Paths.ManagerStatePath)
			if err != nil {
				t.Fatal(err)
			}
			opts.Store = store
			server, err := NewServer(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			// Passive construction alone must not touch the record.
			journal, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if journal.Execution == nil || journal.Execution.Kind != lifecycle.MethodHandoffManager {
				t.Fatalf("passive construction consumed the v1 handoff: %+v", journal.Execution)
			}
			decision, err := server.prepareStartup(nil)
			if err != nil {
				t.Fatalf("v1 pending handoff startup error = %v", err)
			}
			if decision.Mode != startupModeExit {
				t.Fatalf("v1 pending handoff mode = %q, want exit", decision.Mode)
			}
			journal, err = store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if journal.Execution == nil || journal.Execution.Kind != lifecycle.MethodHandoffManager ||
				journal.Execution.CandidateID != candidate {
				t.Fatalf("v1 handoff intent was not preserved: %+v", journal.Execution)
			}
			for _, row := range journal.RecentCommands {
				if row.ID == opA && (row.State != lifecycle.CommandStateAccepted || row.ResultCode != "") {
					t.Fatalf("v1 handoff was auto-terminalized: %+v", row)
				}
			}
			if journal.Version != JournalVersion {
				t.Fatalf("v1 journal was migrated by a pending handoff start: version=%d", journal.Version)
			}
			after, err := os.ReadFile(opts.Paths.ManagerStatePath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatal("v1 pending handoff startup changed the durable journal")
			}
			select {
			case <-server.Done():
				t.Fatal("v1 pending handoff startup quiesced the manager")
			default:
			}
		})
	}
}

func TestCloseWaitsForAdmittedPersistBlockedHandler(t *testing.T) {
	opts := testOptions(t, nil)
	server, store := newTestServer(t, opts)
	entered := make(chan struct{})
	release := make(chan struct{})
	signalEntered := sync.Once{}
	restoreWrite := journalWrite
	journalWrite = func(file *os.File, raw []byte) (int, error) {
		signalEntered.Do(func() { close(entered) })
		<-release
		return restoreWrite(file, raw)
	}
	defer func() { journalWrite = restoreWrite }()
	handlerDone := make(chan lifecycle.Reply, 1)
	go func() { handlerDone <- server.Handle(context.Background(), configureRequest(opA, 0, "candidate")) }()
	<-entered
	closeDone := make(chan struct{})
	go func() {
		_ = server.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
		t.Fatal("Close returned while an admitted handler was persisting")
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	replyAccepted(t, <-handlerDone)
	select {
	case <-closeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not complete after the admitted handler")
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.LaunchTarget == nil || journal.LaunchTarget.CandidateID != "candidate" {
		t.Fatalf("admitted handler did not finish before Close: %+v", journal.LaunchTarget)
	}
}

func TestOwnedCoreReapingAndRootLockFacts(t *testing.T) {
	t.Run("verified crash is reaped without manual stop", func(t *testing.T) {
		opts := testOptions(t, nil)
		server, _ := newTestServer(t, opts)
		id, err := opts.Host.Start(context.Background(), helperCoreSpec(t, filepath.Join(opts.Paths.Root, "hb"), true))
		if err != nil {
			t.Fatal(err)
		}
		bindTestCoreFacts(t, opts.Host, id)
		if status := replyStatus(t, server.Handle(context.Background(), statusRequest())); status.Core.State != lifecycle.CoreVerified {
			t.Fatalf("pre-crash status = %+v", status.Core)
		}
		if err := syscall.Kill(int(id.PID), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		waitFor(t, 3*time.Second, func() bool {
			server.reconcileOnce()
			_, owned := opts.Host.OwnershipIdentity()
			return !owned
		})
		status := replyStatus(t, server.Handle(context.Background(), statusRequest()))
		if status.Core.State == lifecycle.CoreVerified {
			t.Fatalf("crashed owned Core remained verified: %+v", status.Core)
		}
	})

	t.Run("unverified late exit does not stale-block a new start", func(t *testing.T) {
		opts := testOptions(t, nil)
		server, store := newTestServer(t, opts)
		replyAccepted(t, server.Handle(context.Background(), configureRequest(opA, 0, "candidate")))
		journal, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		id, err := opts.Host.Start(context.Background(), helperCoreSpec(t, filepath.Join(opts.Paths.Root, "hb"), true))
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(int(id.PID), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		waitFor(t, 3*time.Second, func() bool {
			server.reconcileOnce()
			_, owned := opts.Host.OwnershipIdentity()
			return !owned
		})
		server.testStartCandidate = func(context.Context, string) error { return nil }
		start := server.Handle(context.Background(), lifecycle.Request{
			V: 1, ID: opB, Method: lifecycle.MethodStart, ExpectedRevision: revision(journal.Revision),
			Payload: &lifecycle.StartPayload{CandidateID: "candidate"},
		})
		replyAccepted(t, start)
	})

	t.Run("missing registry with held Core lock is unverified not absent", func(t *testing.T) {
		opts := testOptions(t, nil)
		release, err := platform.AcquireTestCoreLock(opts.Paths.Root)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		server, _ := newTestServer(t, opts)
		status := replyStatus(t, server.Handle(context.Background(), statusRequest()))
		if status.Core.State != lifecycle.CoreUnverified {
			t.Fatalf("held-lock/no-registry status = %+v", status.Core)
		}
	})
}

func TestHandoffRejectsUnverifiedTargetAndKeepsManagerReachable(t *testing.T) {
	opts := testOptions(t, nil)
	server, store := newTestServer(t, opts)
	reply := server.Handle(context.Background(), handoffRequest(opA, 0))
	if reply.Error == nil || reply.Error.Code != lifecycle.CodeInvalidRequest {
		t.Fatalf("unverified handoff target = %+v", reply)
	}
	select {
	case <-server.Done():
		t.Fatal("invalid handoff quiesced the manager")
	default:
	}
	status := replyStatus(t, server.Handle(context.Background(), statusRequest()))
	if status.Revision != 0 {
		t.Fatalf("invalid handoff changed revision: %d", status.Revision)
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Execution != nil {
		t.Fatalf("invalid handoff persisted execution: %+v", journal.Execution)
	}
}

func TestUnknownToolExecutionFencesWhileAcceptedSubprocessSurvives(t *testing.T) {
	opts := testOptions(t, nil)
	store, err := NewJournalStore(opts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	base := testEmptyJournal()
	receipt := lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("tool-crash"), State: lifecycle.CommandStateAccepted}
	next, _, err := Reduce(base, CommandAcceptanceEvent{
		ExpectedRevision: 0, Receipt: receipt,
		Intent: ReservationEvent{ExpectedRevision: 0, OperationID: opA, Kind: lifecycle.MethodRunTool,
			ToolKind: "migrate", CandidateID: "candidate", ConfigPath: "/tmp/router/config.toml", StateDir: "/tmp/router/state"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(0, next); err != nil {
		t.Fatal(err)
	}
	root := ownedTestRoot(t, "tool-")
	heartbeat := filepath.Join(root, "tool-heartbeat")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=TestSupervisorHelper")
	cmd.Env = append(os.Environ(), "SUPERVISOR_HELPER_MODE=core", "SUPERVISOR_HELPER_HEARTBEAT="+heartbeat, "SUPERVISOR_HELPER_ROOT="+root)
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	registerTestCommand(t, cmd, root)
	t.Cleanup(func() {
		if cleanupTestOwnedPID(t, cmd.Process.Pid) {
			_, _ = cmd.Process.Wait()
		}
	})
	waitFor(t, 2*time.Second, func() bool { _, err := os.Stat(heartbeat); return err == nil })
	ownershipRoot, err := testRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	records, err := allTestCreationRecords()
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.PID == cmd.Process.Pid && record.Root != ownershipRoot {
			t.Fatal("tool child direct and self-ACK ownership roots differ")
		}
	}
	before, err := os.ReadFile(heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	opts.Store = store
	toolCalls := atomic.Int32{}
	opts.ToolRunner = func(context.Context, ToolSpec) error { toolCalls.Add(1); return nil }
	server, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ordinaryStartupForTest(t, server)
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Execution == nil || !journal.Execution.Unknown || journal.Execution.ToolKind != "migrate" {
		t.Fatalf("unknown tool fence = %+v", journal.Execution)
	}
	waitFor(t, 2*time.Second, func() bool {
		after, err := os.ReadFile(heartbeat)
		return err == nil && string(after) != string(before)
	})
	status := replyStatus(t, server.Handle(context.Background(), statusRequest()))
	configured := server.Handle(context.Background(), lifecycle.Request{V: 1, ID: opB, Method: lifecycle.MethodConfigureTarget,
		ExpectedRevision: revision(status.Revision), Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: "/tmp/other/config.toml", StateDir: "/tmp/other/state", Source: "x", CandidateID: "candidate"}})
	if configured.Error == nil || configured.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("target retargeted under surviving tool = %+v", configured.Error)
	}
	if toolCalls.Load() != 0 {
		t.Fatal("startup auto-initialized the unknown tool")
	}
}

func TestManagerLockNotReleasedWhileAdmittedHandlerPersists(t *testing.T) {
	opts := testOptions(t, nil)
	opts.VerifyHandoffTarget = func(string) error { return nil }
	ready := make(chan struct{})
	opts.Ready = func() { close(ready) }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, opts) }()
	<-ready
	entered := make(chan struct{})
	release := make(chan struct{})
	once := sync.Once{}
	restoreWrite := journalWrite
	journalWrite = func(file *os.File, raw []byte) (int, error) {
		once.Do(func() { close(entered) })
		<-release
		return restoreWrite(file, raw)
	}
	defer func() { journalWrite = restoreWrite }()
	go func() {
		conn, err := net.Dial("unix", opts.Paths.ManagerSocketPath)
		if err == nil {
			defer conn.Close()
			writeFrame(t, conn, handoffRequest(opA, 0))
			_, _ = readFrame(conn)
		}
	}()
	<-entered
	cancel()
	time.Sleep(150 * time.Millisecond)
	if duplicate, err := platform.AcquireManagerLock(opts.Paths); err == nil {
		_ = duplicate()
		t.Fatal("manager lock released while an admitted handler was persisting")
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("manager did not exit after persistence")
	}
	lock, err := platform.AcquireManagerLock(opts.Paths)
	if err != nil {
		t.Fatalf("manager lock not released after handler completion: %v", err)
	}
	_ = lock()
}

func TestExternalVerifiedCoreManualStopUsesBoundedOnlineControl(t *testing.T) {
	paths := testRuntime(t)
	stateDir := filepath.Join(t.TempDir(), "external-state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	token := []byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if err := os.WriteFile(filepath.Join(stateDir, platform.SecretControlToken), token, 0o600); err != nil {
		t.Fatal(err)
	}
	dataListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dataAddr := dataListener.Addr().String()
	_ = dataListener.Close()

	var shutdownRequests int32
	var sawIdentity, sawOperation atomic.Bool
	identity := lifecycle.Identity{PID: 6161, StartedAt: 1700000000001}
	rawDigest := strings.Repeat("a", 64)
	externalBuild := lifecycle.Build{Version: "external", CodeSHA256: rawDigest, BinarySHA256: rawDigest, BuildID: "custom-" + rawDigest}
	var external *httptest.Server
	external = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == coreLifecyclePath {
			_ = json.NewEncoder(w).Encode(lifecycle.CoreLifecycle{
				Protocol: lifecycle.CoreProtocolVersion, Identity: identity, Build: externalBuild,
				Formats: actualFormats(), ControlContract: lifecycle.ControlContract{Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1},
				LaunchFingerprint: "external-launch-fingerprint", GateView: lifecycle.GateView{Phase: lifecycle.PhaseRunning, Ready: true},
				Capabilities: []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate},
			})
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api/v3/core/shutdown" {
			t.Errorf("unexpected external request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		atomic.AddInt32(&shutdownRequests, 1)
		if r.Header.Get("X-ModelRouter-Core-Identity") == "6161:1700000000001" {
			sawIdentity.Store(true)
		}
		if r.Header.Get("X-ModelRouter-Operation-ID") != "" {
			sawOperation.Store(true)
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"state":"draining","inflight":0}`)
		go func() {
			time.Sleep(30 * time.Millisecond)
			external.Close()
			_ = os.Remove(filepath.Join(paths.Root, platform.TestInstanceName))
		}()
	}))
	controlAddr := external.Listener.Addr().String()
	configPath := filepath.Join(t.TempDir(), "config.toml")
	raw := []byte("schema_version = 4\n[server]\ndata_addr = " + strconv.Quote(dataAddr) + "\ncontrol_addr = " + strconv.Quote(controlAddr) + "\n")
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	instance := platform.Instance{
		PID: int(identity.PID), StartedAt: identity.StartedAt, Version: "1.0.0",
		Commit: strings.Repeat("a", 40), ControlAddr: controlAddr, DataAddr: dataAddr,
		StateDir: stateDir, Test: true,
	}
	cleanup, err := platform.WriteTestInstance(paths.Root, instance)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	opts := testOptions(t, nil)
	opts.Paths = paths
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	replyAccepted(t, server.Handle(ctx, lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("abababababababababababababababab"),
		Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(0), ExpectedCore: &identity,
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: configPath, StateDir: stateDir, Source: "external-test", CandidateID: "external-candidate",
		},
	}))
	stopID := lifecycle.OperationID("cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd")
	replyAccepted(t, server.Handle(ctx, stopRequest(stopID, 1, identity)))
	waitFor(t, 5*time.Second, func() bool {
		journal, err := store.Load()
		if err != nil {
			return false
		}
		for _, receipt := range journal.RecentCommands {
			if receipt.ID == stopID && receipt.State == lifecycle.CommandCompleted &&
				receipt.ResultCode == ResultCoreStopRequested {
				return true
			}
		}
		return false
	})
	if atomic.LoadInt32(&shutdownRequests) != 1 {
		t.Fatalf("external shutdown requests=%d", shutdownRequests)
	}
	if !sawIdentity.Load() || !sawOperation.Load() {
		t.Fatalf("external shutdown lacked identity=%v operation=%v", sawIdentity.Load(), sawOperation.Load())
	}
	completed, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if completed.ManualStop != nil {
		t.Fatalf("successful external stop kept a manual reservation: %+v", completed.ManualStop)
	}
	// The exact external exit releases the reservation for a later usable start.
	start := server.Handle(ctx, lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("cececececececececececececececece"),
		Method: lifecycle.MethodStart, ExpectedRevision: revision(completed.Revision),
		Payload: &lifecycle.StartPayload{CandidateID: "external-candidate"},
	})
	if start.Error != nil {
		t.Fatalf("start after confirmed external stop = %+v", start.Error)
	}
	waitFor(t, 5*time.Second, func() bool {
		current, loadErr := store.Load()
		if loadErr != nil {
			return false
		}
		for _, receipt := range current.RecentCommands {
			if receipt.ID == "cececececececececececececececece" && receipt.State == lifecycle.CommandFailed {
				return true
			}
		}
		return false
	})
}

func TestLateExternalExitReconcilesTimedOutManualStop(t *testing.T) {
	paths := testRuntime(t)
	stateDir := filepath.Join(t.TempDir(), "late-external-state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, platform.SecretControlToken),
		[]byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"), 0o600); err != nil {
		t.Fatal(err)
	}
	dataAddr := freeLoopbackAddr(t)
	identity := lifecycle.Identity{PID: 7171, StartedAt: 1700000007777}
	rawDigest := strings.Repeat("b", 64)
	externalBuild := lifecycle.Build{Version: "external", CodeSHA256: rawDigest, BinarySHA256: rawDigest, BuildID: "custom-" + rawDigest}
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == coreLifecyclePath {
			_ = json.NewEncoder(w).Encode(lifecycle.CoreLifecycle{
				Protocol: lifecycle.CoreProtocolVersion, Identity: identity, Build: externalBuild,
				Formats: actualFormats(), ControlContract: lifecycle.ControlContract{Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1},
				LaunchFingerprint: "late-external-launch-fingerprint", GateView: lifecycle.GateView{Phase: lifecycle.PhaseRunning, Ready: true},
				Capabilities: []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	controlAddr := external.Listener.Addr().String()
	configPath := filepath.Join(t.TempDir(), "config.toml")
	raw := []byte("schema_version = 4\n[server]\ndata_addr = " + strconv.Quote(dataAddr) +
		"\ncontrol_addr = " + strconv.Quote(controlAddr) + "\n")
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	instance := platform.Instance{
		PID: int(identity.PID), StartedAt: identity.StartedAt, Version: "1.0.0",
		Commit: strings.Repeat("a", 40), ControlAddr: controlAddr, DataAddr: dataAddr,
		StateDir: stateDir, Test: true,
	}
	cleanupInstance, err := platform.WriteTestInstance(paths.Root, instance)
	if err != nil {
		t.Fatal(err)
	}
	cleanup := func() { external.Close(); cleanupInstance() }
	opts := testOptions(t, nil)
	opts.Paths = paths
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	replyAccepted(t, server.Handle(ctx, lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("efefefefefefefefefefefefefefefef"),
		Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(0), ExpectedCore: &identity,
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: configPath, StateDir: stateDir, Source: "external-test", CandidateID: "external-candidate",
		},
	}))
	stopID := lifecycle.OperationID("fafafafafafafafafafafafafafafafa")
	receipt := lifecycle.CommandReceipt{
		ID: stopID, RequestDigest: sha256HexForTest([]byte("late-stop")),
		State: lifecycle.CommandStateAccepted,
	}
	server.writeMu.Lock()
	current := server.currentJournal()
	_, _, err = server.commitLocked(CommandAcceptanceEvent{
		ExpectedRevision: current.Revision,
		Receipt:          receipt,
		Intent: ManualStopEvent{
			OperationID: stopID, ExpectedRevision: current.Revision, Kind: lifecycle.MethodStop,
			Identity: identity, ConfigPath: configPath, StateDir: stateDir, Command: receipt,
		},
	})
	server.writeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	// The bounded wait timed out; the reservation deliberately remains until an
	// exact exit proof exists.
	server.writeMu.Lock()
	current = server.currentJournal()
	timedOut := current.ManualStop.Command
	timedOut.State = lifecycle.CommandFailed
	timedOut.ResultCode = ResultCoreStopTimeout
	_, _, err = server.commitLocked(RecordCommandEvent{ExpectedRevision: current.Revision, Receipt: timedOut})
	server.writeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	server.reconcileOnce()
	live, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if live.ManualStop == nil {
		t.Fatal("live external stop reservation was cleared without exit proof")
	}

	cleanup()
	server.reconcileOnce()
	late, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if late.ManualStop != nil {
		t.Fatalf("late exact external exit left the manual reservation: %+v", late.ManualStop)
	}
	foundTimeout := false
	for _, row := range late.RecentCommands {
		if row.ID == stopID && row.State == lifecycle.CommandFailed && row.ResultCode == ResultCoreStopTimeout {
			foundTimeout = true
		}
	}
	if !foundTimeout {
		t.Fatal("late reconciliation rewrote or removed the timed-out command outcome")
	}
}

func TestConfigureTargetIsAtomicallyProtectedWhileManagerOwnsRunningCore(t *testing.T) {
	opts := testOptions(t, nil)
	server, _ := newTestServer(t, opts)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Each target lives under its own t.TempDir(). The production fail-closed
	// rule for an unusable state path (a host path such as a regular file
	// yielding ENOTDIR) is unchanged; the test must not depend on host /tmp
	// contents to observe ordinary target arbitration.
	targetDirA, targetDirB := t.TempDir(), t.TempDir()
	targetA := &lifecycle.ConfigureTargetPayload{
		ConfigPath: filepath.Join(targetDirA, "config.toml"), StateDir: filepath.Join(targetDirA, "state"),
		Source: "bundled", CandidateID: "candidate-a",
	}
	// The approved target precedes the Core. A running manager-owned child is
	// then protected from any target change, not from its own initial target.
	first := server.Handle(ctx, lifecycle.Request{V: 1, ID: lifecycle.OperationID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(0), Payload: targetA})
	if first.Error != nil || first.Result == nil {
		t.Fatalf("initial target = %+v", first)
	}
	running := startReadyCore(t, ctx, opts.Host)
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(running.PID)) })
	current := server.status()
	changed := server.Handle(ctx, lifecycle.Request{V: 1, ID: lifecycle.OperationID("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
		Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(current.Revision),
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: filepath.Join(targetDirB, "config.toml"), StateDir: filepath.Join(targetDirB, "state"),
			Source: "bundled", CandidateID: "candidate-b",
		}})
	if changed.Error == nil || changed.Error.Code != lifecycle.CodeTransactionBusy {
		t.Fatalf("owned Core target changed without arbitration = %+v", changed)
	}
	same := server.Handle(ctx, lifecycle.Request{V: 1, ID: lifecycle.OperationID("cccccccccccccccccccccccccccccccc"),
		Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(current.Revision), Payload: targetA})
	if same.Error != nil || same.Result == nil {
		t.Fatalf("same target was rejected = %+v", same)
	}
}

// writeTask9R3Config writes a private Core config naming two distinct,
// unprivileged loopback listeners. It never uses a privileged port to
// manufacture a host permission error.
func writeTask9R3Config(t *testing.T, configPath, controlAddr, dataAddr string) {
	t.Helper()
	if controlAddr == dataAddr {
		t.Fatalf("task9r3 fixture reused one loopback port: %s", controlAddr)
	}
	raw := []byte("schema_version = 4\n[server]\ndata_addr = " + strconv.Quote(dataAddr) +
		"\ncontrol_addr = " + strconv.Quote(controlAddr) + "\n")
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func task9R3TargetRequest(id lifecycle.OperationID, rev lifecycle.Revision, payload *lifecycle.ConfigureTargetPayload) lifecycle.Request {
	return lifecycle.Request{V: 1, ID: id, Method: lifecycle.MethodConfigureTarget,
		ExpectedRevision: revision(rev), Payload: payload}
}

func task9R3JournalBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatal(err)
	}
	return raw
}

// TestTask9R3ProbeErrorFailClosed proves that a target whose loopback
// listener probe returns any non-nil error is never treated as free. The
// decision caller is the real configure/transfer path; the assertions are the
// persisted journal bytes and the absence of any start/signal effect.
func TestTask9R3ProbeErrorFailClosed(t *testing.T) {
	ctx := context.Background()
	probeFailures := []struct {
		name string
		err  error
	}{
		{"eperm", syscall.EPERM},
		{"eacces", syscall.EACCES},
		{"other", errors.New("probe denied")},
	}
	for _, failure := range probeFailures {
		t.Run(failure.name, func(t *testing.T) {
			opts := testOptions(t, nil)
			server, store := newTestServer(t, opts)
			targetDir := t.TempDir()
			configPath := filepath.Join(targetDir, "config.toml")
			controlAddr, dataAddr := freeLoopbackAddr(t), freeLoopbackAddr(t)
			for dataAddr == controlAddr {
				dataAddr = freeLoopbackAddr(t)
			}
			writeTask9R3Config(t, configPath, controlAddr, dataAddr)
			target := &lifecycle.ConfigureTargetPayload{
				ConfigPath: configPath, StateDir: filepath.Join(targetDir, "state"),
				Source: "bundled", CandidateID: "probe-target",
			}
			beforeJournal, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			beforeBytes := task9R3JournalBytes(t, opts.Paths.ManagerStatePath)
			var probed []string
			server.testProbeListener = func(addr string) (bool, error) {
				probed = append(probed, addr)
				return false, failure.err
			}
			refused := server.Handle(ctx, task9R3TargetRequest(
				lifecycle.OperationID("9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a"), 0, target))
			if refused.Error == nil || refused.Error.Code != lifecycle.CodeTransactionBusy {
				t.Fatalf("probe error %v authorized target adoption: %+v", failure.err, refused)
			}
			if len(probed) == 0 {
				t.Fatal("target decision never consulted the listener probe")
			}
			afterJournal, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if afterJournal.Revision != beforeJournal.Revision || afterJournal.LaunchTarget != nil {
				t.Fatalf("probe error changed the journal: %+v", afterJournal.LaunchTarget)
			}
			if after := task9R3JournalBytes(t, opts.Paths.ManagerStatePath); !bytes.Equal(beforeBytes, after) {
				t.Fatalf("probe error rewrote journal bytes: before=%q after=%q", beforeBytes, after)
			}
			if opts.Host.StartCount() != 0 || opts.Host.ForceSignalCount() != 0 {
				t.Fatalf("probe error effects: starts=%d signals=%d", opts.Host.StartCount(), opts.Host.ForceSignalCount())
			}

			// The same request is admissible only when the probe proves the
			// unprivileged loopback ports free with no error.
			server.testProbeListener = nil
			accepted := server.Handle(ctx, task9R3TargetRequest(
				lifecycle.OperationID("9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b"), 0, target))
			replyAccepted(t, accepted)
			loaded, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if loaded.LaunchTarget == nil || loaded.LaunchTarget.ConfigPath != configPath {
				t.Fatalf("proven-free target was not adopted: %+v", loaded.LaunchTarget)
			}

			// A probe error still fences a later transfer away from that target.
			nextDir := t.TempDir()
			nextConfig := filepath.Join(nextDir, "config.toml")
			nextControl, nextData := freeLoopbackAddr(t), freeLoopbackAddr(t)
			for nextData == nextControl {
				nextData = freeLoopbackAddr(t)
			}
			writeTask9R3Config(t, nextConfig, nextControl, nextData)
			transferBytes := task9R3JournalBytes(t, opts.Paths.ManagerStatePath)
			server.testProbeListener = func(string) (bool, error) { return false, failure.err }
			transfer := server.Handle(ctx, task9R3TargetRequest(
				lifecycle.OperationID("9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c"), loaded.Revision,
				&lifecycle.ConfigureTargetPayload{
					ConfigPath: nextConfig, StateDir: filepath.Join(nextDir, "state"),
					Source: "bundled", CandidateID: "probe-target-b",
				}))
			if transfer.Error == nil || transfer.Error.Code != lifecycle.CodeTransactionBusy {
				t.Fatalf("probe error authorized target transfer: %+v", transfer)
			}
			if after := task9R3JournalBytes(t, opts.Paths.ManagerStatePath); !bytes.Equal(transferBytes, after) {
				t.Fatalf("probe error rewrote journal bytes during transfer")
			}
			server.testProbeListener = nil
		})
	}

	t.Run("host listeners and unusable paths stay protected", func(t *testing.T) {
		opts := testOptions(t, nil)
		server, store := newTestServer(t, opts)
		ctx := context.Background()
		targetDir := t.TempDir()
		configPath := filepath.Join(targetDir, "config.toml")
		controlListener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = controlListener.Close() })
		controlAddr := controlListener.Addr().String()
		dataAddr := freeLoopbackAddr(t)
		for dataAddr == controlAddr {
			dataAddr = freeLoopbackAddr(t)
		}
		writeTask9R3Config(t, configPath, controlAddr, dataAddr)
		target := &lifecycle.ConfigureTargetPayload{
			ConfigPath: configPath, StateDir: filepath.Join(targetDir, "state"),
			Source: "bundled", CandidateID: "probe-target",
		}
		beforeBytes := task9R3JournalBytes(t, opts.Paths.ManagerStatePath)
		before, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		refused := server.Handle(ctx, task9R3TargetRequest(
			lifecycle.OperationID("9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d"), 0, target))
		if refused.Error == nil || refused.Error.Code != lifecycle.CodeTransactionBusy {
			t.Fatalf("serving loopback listener was treated as free: %+v", refused)
		}
		after, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if after.Revision != before.Revision || after.LaunchTarget != nil {
			t.Fatalf("busy listener changed the journal: %+v", after.LaunchTarget)
		}
		if afterBytes := task9R3JournalBytes(t, opts.Paths.ManagerStatePath); !bytes.Equal(beforeBytes, afterBytes) {
			t.Fatal("busy listener rewrote journal bytes")
		}
	})
}

// TestTask9R3SnapshotBound proves the verified HTTP snapshot adoption accepts a
// valid snapshot above the 64 KiB lifecycle bound through the approved 512 KiB
// maximum, refuses one byte more, and leaves the lifecycle maintenance bound
// untouched.
func TestTask9R3SnapshotBound(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		size  int
		adopt bool
	}{
		{"above_lifecycle_bound", coreLifecycleBytes + 1, true},
		{"at_snapshot_bound", control.MaxSnapshotBytes, true},
		{"above_snapshot_bound", control.MaxSnapshotBytes + 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			paths := testRuntime(t)
			stateDir := filepath.Join(t.TempDir(), "state")
			if err := os.Mkdir(stateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			token := []byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
			if err := os.WriteFile(filepath.Join(stateDir, platform.SecretControlToken), token, 0o600); err != nil {
				t.Fatal(err)
			}
			identity := lifecycle.Identity{PID: 7373, StartedAt: 1_700_000_009_999}
			dataAddr := freeLoopbackAddr(t)
			var body []byte
			var snapshotReads atomic.Int32
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != coreSnapshotPath {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				snapshotReads.Add(1)
				if got := r.Header.Get("Authorization"); got != "Bearer "+string(token) {
					t.Errorf("snapshot authorization %q", got)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if got := r.Header.Get("X-ModelRouter-Core-Identity"); got != fmt.Sprintf("%d:%d", identity.PID, identity.StartedAt) {
					t.Errorf("snapshot identity header %q", got)
				}
				_, _ = w.Write(body)
			}))
			t.Cleanup(fake.Close)
			controlAddr := fake.Listener.Addr().String()
			configPath := filepath.Join(t.TempDir(), "config.toml")
			writeTask9R3Config(t, configPath, controlAddr, dataAddr)
			cleanupInstance, err := platform.WriteTestInstance(paths.Root, platform.Instance{
				PID: int(identity.PID), StartedAt: identity.StartedAt,
				Version: task9R3SnapshotVersion, Commit: strings.Repeat("a", 40),
				ControlAddr: controlAddr, DataAddr: dataAddr, StateDir: stateDir, Test: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanupInstance)
			opts := testOptions(t, nil)
			opts.Paths = paths
			server, store := newTestServer(t, opts)
			body = task9R3SnapshotJSON(t, configPath, controlAddr, dataAddr, identity, tc.size)
			if len(body) != tc.size {
				t.Fatalf("snapshot fixture size=%d want=%d", len(body), tc.size)
			}

			facts, factsErr := ReadCoreSnapshotFacts(ctx, configPath, stateDir, identity)
			if tc.adopt {
				if factsErr != nil {
					t.Fatalf("verified %d-byte snapshot refused: %v", tc.size, factsErr)
				}
				if facts.Identity != identity || facts.ConfigPath != configPath ||
					facts.ControlAddr != controlAddr || facts.DataAddr != dataAddr || facts.State != "running" {
					t.Fatalf("snapshot identity/paths lost: %+v", facts)
				}
			} else if !errors.Is(factsErr, ErrCoreFactsUnavailable) {
				t.Fatalf("oversized snapshot error=%v", factsErr)
			}
			snapshotReads.Store(0)
			beforeBytes := task9R3JournalBytes(t, opts.Paths.ManagerStatePath)
			before, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			reply := server.Handle(ctx, lifecycle.Request{
				V: 1, ID: lifecycle.OperationID("9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e"),
				Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(0),
				ExpectedCore: &identity,
				Payload: &lifecycle.ConfigureTargetPayload{
					ConfigPath: configPath, StateDir: stateDir,
					Source: "external-test", CandidateID: "snapshot-candidate",
				},
			})
			if snapshotReads.Load() != 1 {
				t.Fatalf("adoption snapshot reads=%d, want exactly one", snapshotReads.Load())
			}
			if tc.adopt {
				replyAccepted(t, reply)
				loaded, err := store.Load()
				if err != nil {
					t.Fatal(err)
				}
				if loaded.LaunchTarget == nil || loaded.LaunchTarget.ConfigPath != configPath ||
					loaded.LaunchTarget.StateDir != stateDir || loaded.LaunchTarget.CandidateID != "snapshot-candidate" {
					t.Fatalf("adopted snapshot target = %+v", loaded.LaunchTarget)
				}
				return
			}
			if reply.Error == nil || reply.Error.Code != lifecycle.CodeTransactionBusy {
				t.Fatalf("oversized snapshot authorized adoption: %+v", reply)
			}
			after, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if after.Revision != before.Revision || after.LaunchTarget != nil {
				t.Fatalf("oversized snapshot changed the journal: %+v", after.LaunchTarget)
			}
			if afterBytes := task9R3JournalBytes(t, opts.Paths.ManagerStatePath); !bytes.Equal(beforeBytes, afterBytes) {
				t.Fatal("oversized snapshot rewrote journal bytes")
			}
		})
	}

	t.Run("lifecycle_maintenance_stays_64k", func(t *testing.T) {
		testRuntime(t)
		stateDir := filepath.Join(t.TempDir(), "state")
		if err := os.Mkdir(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, platform.SecretControlToken),
			[]byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"), 0o600); err != nil {
			t.Fatal(err)
		}
		identity := lifecycle.Identity{PID: 7474, StartedAt: 1_700_000_009_998}
		var body []byte
		fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != coreLifecyclePath {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(body)
		}))
		t.Cleanup(fake.Close)
		controlAddr := fake.Listener.Addr().String()
		configPath := filepath.Join(t.TempDir(), "config.toml")
		writeTask9R3Config(t, configPath, controlAddr, freeLoopbackAddr(t))
		core := lifecycle.CoreLifecycle{
			Protocol:        lifecycle.CoreProtocolVersion,
			Identity:        identity,
			Build:           testBuild(4),
			Formats:         testFormats(),
			ControlContract: lifecycle.ControlContract{Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1},
			GateView:        lifecycle.GateView{Phase: lifecycle.PhaseRunning, Ready: true},
			Capabilities:    []string{lifecycle.CapabilityIdleStop},
		}
		base, err := json.Marshal(core)
		if err != nil {
			t.Fatal(err)
		}
		pad := coreLifecycleBytes - len(base) - 128
		if pad < 1 {
			t.Fatalf("lifecycle fixture has no headroom: %d", len(base))
		}
		core.LaunchFingerprint = strings.Repeat("f", pad)
		if body, err = json.Marshal(core); err != nil || len(body) >= coreLifecycleBytes {
			t.Fatalf("under-bound lifecycle fixture size=%d err=%v", len(body), err)
		}
		if _, err := ReadCoreFacts(ctx, configPath, stateDir); err != nil {
			t.Fatalf("under-bound lifecycle refused: %v", err)
		}
		core.LaunchFingerprint += strings.Repeat("f", 256)
		if body, err = json.Marshal(core); err != nil || len(body) <= coreLifecycleBytes {
			t.Fatalf("over-bound lifecycle fixture size=%d err=%v", len(body), err)
		}
		if _, err := ReadCoreFacts(ctx, configPath, stateDir); !errors.Is(err, ErrCoreFactsUnavailable) {
			t.Fatalf("lifecycle body above 64 KiB accepted: %v", err)
		}
	})
}
