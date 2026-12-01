//go:build unix

package supervisor

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/fixturecoord"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

const managerIODeadline = 3 * time.Second

// beforeStaleSocketRemove is a deterministic race seam. Production leaves it
// nil; tests can replace the path entry between validation and removal.
var beforeStaleSocketRemove func()

// managerSuccessorLogName is the fixed private log for the one spawned
// successor. It carries no caller path or argv.
const managerSuccessorLogName = "manager-successor.log"

// Cleanup-order seams for deterministic exit-order tests. Production leaves
// them nil; they observe the real order instead of replacing it.
var (
	managerAfterSocketCleanup   func()
	managerAfterAuxiliaryUnlock func()
	// managerAfterClaimEndpointReady is a deterministic barrier between the
	// claimed successor's verified private endpoint and its terminal completion.
	// Production leaves it nil; the Task 8 matrix uses it to pause a live owner
	// at the exact socket-established-before-complete boundary.
	managerAfterClaimEndpointReady func()
)

// Run owns one manager lock and one private socket. It is the only production
// owner of startup authority: it takes the lock independently, revalidates its
// own private copy and the current journal under that lock, and only then
// reaches the final startup guard. A handoff successor additionally claims,
// establishes its private endpoint, completes the original operation and only
// then opens service and background work.
func Run(ctx context.Context, opts Options) error {
	if err := coreruntime.ValidateManagerRuntime(opts.Paths, opts.Test); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Test && os.Getenv("ROUTER_TEST_INSTANCE") != "1" {
		return ErrTestModeRequired
	}
	// A bound successor reuses the existing 10-second handoff wait; an ordinary
	// manager start keeps the non-blocking single-owner behavior. The budget is
	// a wait only: it never makes an accepted binding expire.
	wait := time.Duration(0)
	if opts.HandoffBinding != nil {
		wait = platform.ManagerLockMaxWait
	}
	releaseManager, err := platform.AcquireManagerLockUntil(ctx, opts.Paths, wait)
	if err != nil {
		return err
	}
	managerHeld := true
	defer func() {
		if managerHeld {
			_ = releaseManager()
		}
	}()

	var releaseCoreLock func() error
	if opts.Test {
		releaseCoreLock, err = platform.AcquireTestManagerLock(opts.Paths)
		if err != nil {
			return err
		}
		// The auxiliary test lock is released before manager.lock so a successor
		// can never see "authority taken but still blocked by the old test lock".
		defer func() {
			if releaseCoreLock != nil {
				_ = releaseCoreLock()
			}
		}()
	}
	// Revalidate this process's own private copy only after the lock is held.
	// Nothing reported by a caller (argv, environment or Options booleans) is
	// accepted as proof of ownership or identity.
	if err := revalidateLockedManager(opts); err != nil {
		return err
	}

	server, err := NewServer(opts)
	if err != nil {
		return err
	}
	// Only the real acquisition above authorizes a same-ID abandoned commit.
	server.markManagerLockHeld()
	defer server.Close()

	decision, err := server.prepareStartup(opts.HandoffBinding)
	if err != nil {
		return err
	}
	if decision.Mode == startupModeExit {
		// No service, no background writer and no Core effect beyond a dedicated
		// same-ID terminal commit. This process is not the manager: the caller
		// must obtain a fresh Go selection.
		return ErrHandoffStartupRefused
	}

	if decision.Mode == startupModeClaimed {
		if decision.ClaimID == nil {
			return ErrHandoffStartupRefused
		}
		listener, info, err := listenManagerSocket(opts.Paths, opts.PeerUID)
		if err != nil {
			// A live or unsafe endpoint is never removed, but this claimant's
			// own operation is now a determined endpoint failure.
			server.failClaimedHandoff(*decision.ClaimID, lifecycle.CoordinationResultHandoffEndpointFailed)
			return err
		}
		server.mu.Lock()
		server.listener = listener
		server.socketInfo = info
		server.mu.Unlock()
		if err := verifyOwnedEndpoint(opts.Paths.ManagerSocketPath, info); err != nil {
			_ = listener.Close()
			server.cleanupSocket()
			server.failClaimedHandoff(*decision.ClaimID, lifecycle.CoordinationResultHandoffEndpointFailed)
			return err
		}
		// The claimed successor's verified endpoint now exists while the claim is
		// durable and no result is written. The barrier is test-only.
		if managerAfterClaimEndpointReady != nil {
			managerAfterClaimEndpointReady()
		}
		// Only a live claim may finish, and only after a verified private
		// endpoint exists. A complete failure keeps the claim and must not open
		// service or background work.
		if err := server.completeHandoff(*decision.ClaimID); err != nil {
			_ = listener.Close()
			server.cleanupSocket()
			return err
		}
		// Ordinary requests and background changes open only after the original
		// operation's terminal commit is durable.
		server.startBackground()
		return server.serveOwned(ctx, listener, opts, &managerHeld, &releaseCoreLock, releaseManager)
	}

	// Ordinary start: establish the private endpoint first so a live or unsafe
	// endpoint never leaves background writers running behind a failed service.
	listener, info, err := listenManagerSocket(opts.Paths, opts.PeerUID)
	if err != nil {
		return err
	}
	server.mu.Lock()
	server.listener = listener
	server.socketInfo = info
	server.mu.Unlock()
	server.startBackground()
	return server.serveOwned(ctx, listener, opts, &managerHeld, &releaseCoreLock, releaseManager)
}

// serveOwned runs the accept loop until shutdown and then applies the fixed
// exit order: stop admission, join admitted handlers and workers, remove only
// this process's socket, spawn the exact successor while this process still
// owns manager.lock, release the auxiliary test lock, and finally release
// manager.lock.
func (s *Server) serveOwned(ctx context.Context, listener net.Listener, opts Options, managerHeld *bool, releaseCoreLock *func() error, releaseManager func() error) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- s.serve(listener) }()
	if opts.Ready != nil {
		opts.Ready()
	}

	var runErr error
	select {
	case <-ctx.Done():
	case <-s.Done():
	case err := <-serveErr:
		if err != nil && !errors.Is(err, net.ErrClosed) {
			runErr = err
		}
	}
	_ = listener.Close()
	s.Close()
	if err := s.WaitWorkers(context.Background()); err != nil && runErr == nil {
		runErr = err
	}
	s.cleanupSocket()
	if managerAfterSocketCleanup != nil {
		managerAfterSocketCleanup()
	}
	// The successor is launched only from this ordered exit path, while the
	// predecessor still holds manager.lock and after admission, handlers,
	// workers and this process's own endpoint are gone. No journal write may
	// follow a started/unknown outcome.
	if err := s.exitHandoffSuccessor(); err != nil && runErr == nil {
		runErr = err
	}
	if releaseCoreLock != nil && *releaseCoreLock != nil {
		release := *releaseCoreLock
		*releaseCoreLock = nil
		if err := release(); err != nil && runErr == nil {
			runErr = err
		}
	}
	if managerAfterAuxiliaryUnlock != nil {
		managerAfterAuxiliaryUnlock()
	}
	if *managerHeld {
		err := releaseManager()
		*managerHeld = false
		if err != nil && runErr == nil {
			runErr = err
		}
	}
	return runErr
}

// exitHandoffSuccessor performs the predecessor's single orderly exit step. It
// spawns the frozen successor exactly once when this process accepted a v2
// handoff, and it distinguishes the three outcomes instead of assuming an error
// means nothing was created:
//
//   - not_created: no live successor exists, so this sole lock owner may still
//     atomically record the same-ID failed result.
//   - started: the successor exists; no further journal write is allowed.
//   - unknown: the outcome cannot be proven, so the accepted record is kept
//     recoverable and no failed result is fabricated.
func (s *Server) exitHandoffSuccessor() error {
	s.mu.RLock()
	handoff := s.handoff
	s.mu.RUnlock()
	if !handoff {
		return nil
	}
	binding, ok := s.acceptedHandoffBinding()
	if !ok {
		// A legacy v1 handoff keeps its original exit behavior: no spawn and no
		// journal reinterpretation.
		return nil
	}
	outcome, err := s.spawnSuccessor(binding)
	if err != nil && outcome == spawnOutcomeNotCreated {
		if failErr := s.failAcceptedHandoff(binding); failErr != nil {
			s.logCode("handoff_spawn_failure_unrecorded")
			return failErr
		}
		s.logCode("handoff_spawn_failed")
		return ErrHandoffSpawnFailed
	}
	switch outcome {
	case spawnOutcomeStarted:
		return nil
	case spawnOutcomeUnknown:
		s.logCode("handoff_spawn_unknown")
		return ErrHandoffSpawnFailed
	default:
		// A not_created outcome without an error can still not be proven by
		// this code path; keep the accepted record and refuse to guess.
		s.logCode("handoff_spawn_unknown")
		return ErrHandoffSpawnFailed
	}
}

// acceptedHandoffBinding re-reads the durable accepted handoff this process
// just accepted. It returns the frozen binding only for a v2 handoff still in
// the accepted phase; a claimed/completed/failed record belongs to someone
// else's successor and is never re-spawned here.
func (s *Server) acceptedHandoffBinding() (HandoffBinding, bool) {
	var binding HandoffBinding
	journal := s.currentJournal()
	execution := journal.Execution
	if execution == nil || execution.Kind != lifecycle.MethodHandoffManagerV2 || execution.Coordination == nil ||
		execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
		return binding, false
	}
	stored, ok := execution.Coordination.Binding.(*lifecycle.HandoffOperationBinding)
	if !ok || stored == nil || stored.Validate(lifecycle.MethodHandoffManagerV2) != nil {
		return binding, false
	}
	return HandoffBinding{
		OperationID:      execution.OperationID,
		RequestDigest:    execution.RequestDigest,
		AcceptedRevision: execution.Coordination.AcceptedRevision,
		SuccessorBuild:   stored.SuccessorBuild,
		ManifestSHA256:   stored.ManifestSHA256,
	}, true
}

// failAcceptedHandoff is the only allowed terminal write after a proven
// not_created spawn. It runs while this process is still the sole writer under
// manager.lock, so a stale record cannot be overwritten.
func (s *Server) failAcceptedHandoff(binding HandoffBinding) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	journal := s.currentJournal()
	execution := journal.Execution
	if execution == nil || execution.OperationID != binding.OperationID ||
		execution.Kind != lifecycle.MethodHandoffManagerV2 || execution.Coordination == nil ||
		execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
		return ErrHandoffStartupRefused
	}
	if _, _, err := s.commitLocked(FinishCoordinationEvent{
		ExpectedRevision: journal.Revision,
		OperationID:      execution.OperationID,
		RequestDigest:    execution.RequestDigest,
		Binding:          cloneCoordinationBinding(execution.Coordination.Binding),
		State:            lifecycle.CoordinationStateFailed,
		ResultCode:       lifecycle.CoordinationResultHandoffSpawnFailed,
	}); err != nil {
		return err
	}
	s.releaseReservation(execution.OperationID)
	return nil
}

// revalidateLockedManager re-verifies that a bound start really is the exact
// successor copy it claims to be. Every field comes from this process's own
// verified private version copy; no caller-supplied build or digest is trusted
// and no CLI flag supplies them.
func revalidateLockedManager(opts Options) error {
	binding := opts.HandoffBinding
	if binding == nil {
		// An ordinary start keeps the existing caller-side LoadCandidate check.
		// A stray digest without a binding proves nothing and is ignored.
		return nil
	}
	if opts.ManagerPath == "" || opts.ManifestSHA256 == "" {
		return ErrHandoffStartupRefused
	}
	candidate, manifest, manifestSHA, err := VerifyManagerCandidate(opts.Paths, opts.ManagerPath)
	if err != nil {
		return err
	}
	if candidate.Build != opts.Build || manifest.Build != candidate.Build ||
		manifestSHA != opts.ManifestSHA256 {
		return ErrHandoffStartupRefused
	}
	if binding.SuccessorBuild != candidate.Build || binding.ManifestSHA256 != manifestSHA {
		return ErrHandoffStartupRefused
	}
	return nil
}

// verifyOwnedEndpoint re-checks the endpoint this process just created. A
// replaced path is never treated as its own and never removed.
func verifyOwnedEndpoint(path string, info os.FileInfo) error {
	if info == nil {
		return ErrSocketUnsafe
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(info, current) {
		return ErrSocketActive
	}
	if current.Mode()&os.ModeSocket == 0 || current.Mode().Perm() != 0o600 {
		return ErrSocketUnsafe
	}
	if stat, ok := current.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Getuid() {
		return ErrSocketUnsafe
	}
	return nil
}

func listenManagerSocket(paths platform.RuntimePaths, peer func(*net.UnixConn) (uint32, error)) (net.Listener, os.FileInfo, error) {
	if err := platform.EnsurePrivateDir(paths.Root); err != nil {
		return nil, nil, err
	}
	if err := platform.VerifyRuntimeDir(paths.Root); err != nil {
		return nil, nil, err
	}
	path := paths.ManagerSocketPath
	if filepath.Dir(path) != paths.Root || filepath.Base(path) != platform.ManagerSocketName {
		return nil, nil, ErrSocketUnsafe
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeSocket == 0 {
			return nil, nil, ErrSocketUnsafe
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Getuid() {
			return nil, nil, ErrSocketUnsafe
		}
		conn, dialErr := net.DialTimeout("unix", path, 250*time.Millisecond)
		if dialErr == nil {
			conn.Close()
			return nil, nil, ErrSocketActive
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, os.ErrNotExist) {
			return nil, nil, ErrSocketActive
		}
		if info.Mode().Perm() != 0o600 {
			return nil, nil, ErrSocketUnsafe
		}
		if beforeStaleSocketRemove != nil {
			beforeStaleSocketRemove()
		}
		current, statErr := os.Lstat(path)
		if statErr != nil || !os.SameFile(info, current) {
			return nil, nil, ErrSocketActive
		}
		if err := os.Remove(path); err != nil {
			return nil, nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return nil, nil, ErrSocketActive
		}
		return nil, nil, err
	}
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		_ = os.Remove(path)
		return nil, nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		listener.Close()
		return nil, nil, err
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
		listener.Close()
		_ = os.Remove(path)
		return nil, nil, ErrSocketUnsafe
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Getuid() {
		listener.Close()
		_ = os.Remove(path)
		return nil, nil, ErrSocketUnsafe
	}
	_ = peer
	return listener, info, nil
}

func (s *Server) serve(listener net.Listener) error {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		go s.handleConn(conn)
	}
}

func (s *Server) handleConn(conn net.Conn) {
	defer conn.Close()
	unix, ok := conn.(*net.UnixConn)
	if !ok {
		return
	}
	peer := s.opts.PeerUID
	if peer == nil {
		peer = peerUID
	}
	uid, err := peer(unix)
	if err != nil || uid != uint32(os.Getuid()) {
		return
	}
	deadline := time.Now().Add(managerIODeadline)
	_ = conn.SetDeadline(deadline)
	var header [4]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return
	}
	length := binary.BigEndian.Uint32(header[:])
	if length == 0 || length > lifecycle.MaxFrameBytes {
		return
	}
	raw := make([]byte, length)
	if _, err := io.ReadFull(conn, raw); err != nil {
		return
	}
	request, err := lifecycle.DecodeRequest(raw)
	if err != nil {
		return
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	replies := make(chan lifecycle.Reply, 1)
	go func() { replies <- s.Handle(ctx, request) }()
	var reply lifecycle.Reply
	select {
	case reply = <-replies:
		if !time.Now().Before(deadline) {
			return
		}
	case <-ctx.Done():
		return
	}
	_ = s.writeReply(ctx, request, reply, func(encoded []byte) error {
		_ = conn.SetWriteDeadline(deadline)
		binary.BigEndian.PutUint32(header[:], uint32(len(encoded)))
		if _, err := conn.Write(header[:]); err != nil {
			return err
		}
		_, err := conn.Write(encoded)
		return err
	})
}

// Single response-emission owner after Handle. The callback is the actual
// original connection writer; tests replace only that transport boundary.
func (s *Server) writeReply(ctx context.Context, request lifecycle.Request, response lifecycle.Reply, send func([]byte) error) error {
	encoded, err := json.Marshal(response)
	if err != nil || len(encoded) == 0 || len(encoded) > lifecycle.MaxFrameBytes {
		return io.ErrShortWrite
	}
	if accepted, ok := response.Result.(*lifecycle.CommandAccepted); ok && response.Error == nil && (s.store.fixtureHook != nil || fixturecoord.IsFixture()) {
		if accepted.OperationID != request.ID {
			return s.store.fixtureBoundaryContext(ctx, fixturecoord.CheckpointFact{Name: "invalid"})
		}
		checkpointCtx, cancel := s.store.fixtureContext(ctx)
		defer cancel()
		fact := fixturecoord.CheckpointFact{Name: "manager.reply.before_send", Purpose: "accepted_reply", OperationID: request.ID.String(), ExpectedRevision: uint64(accepted.AcceptedRevision), NextRevision: uint64(accepted.AcceptedRevision), ContentSHA256: fixtureHash(encoded), Ordinal: 1, RequestDigest: requestDigest(request)}
		key := fixtureContent(fact)
		if _, loaded := s.store.fixtureReplies.LoadOrStore(key, struct{}{}); loaded {
			s.store.fixtureAborted.Store(true)
			return fixturecoord.ErrAbort
		}
		err := s.store.fixtureBoundaryContext(checkpointCtx, fact)
		if errors.Is(err, fixturecoord.ErrDropReply) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return send(encoded)
}

func (s *Server) cleanupSocket() {
	s.mu.Lock()
	info := s.socketInfo
	s.socketInfo = nil
	s.mu.Unlock()
	if info == nil {
		return
	}
	current, err := os.Lstat(s.opts.Paths.ManagerSocketPath)
	if err != nil || !os.SameFile(info, current) {
		return
	}
	_ = os.Remove(s.opts.Paths.ManagerSocketPath)
}
