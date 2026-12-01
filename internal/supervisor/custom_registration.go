package supervisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/jsonstrict"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// Test seams for the manager-owned custom registration worker. Production
// always uses the existing coreruntime.StageCustom implementation; tests may
// replace these explicit package dependencies to hold I/O at a chosen
// boundary. No environment variable can turn staging into a different
// implementation.
var (
	customStage                = coreruntime.StageCustom
	customStageCancelBudget    = 30 * time.Second
	customSnapshotAfterCapture func(lifecycle.OperationID)
	customSnapshotAfterFailure func(lifecycle.OperationID)
	customBeforeFinishCommit   func()
	customAfterFinishAttempt   func(error)
)

const (
	customSnapshotsDirName    = "custom-snapshots"
	maxCustomSnapshotBytes    = 64 << 10
	managerCustomSnapshotGlob = ".manager-custom-*"
)

var errCustomSnapshotInvalid = errors.New("custom snapshot invalid")

// advertisedCapabilities is the effective manager declaration: the tokens this
// build implements, intersected with the verified manifest declaration carried
// in Options and the current durable mode. The coordination tokens are
// effective only on a v2 journal, and a token in Options never becomes an
// implementation by declaration alone.
func (s *Server) advertisedCapabilities() []string {
	s.mu.RLock()
	version := s.journal.Version
	s.mu.RUnlock()
	declared := make(map[string]bool, len(s.opts.Capabilities))
	for _, capability := range s.opts.Capabilities {
		declared[capability] = true
	}
	implemented := lifecycle.ManagerBuildCapabilities()
	out := make([]string, 0, len(implemented))
	for _, capability := range implemented {
		if !declared[capability] {
			continue
		}
		switch capability {
		case lifecycle.CapabilityManagerHandoffClaimV1:
			// The claim token is effective only when this build really can
			// launch the frozen successor (Darwin's proven exec gate) or a
			// deterministic test supplies the launch seam, and only on a v2
			// journal.
			launchable := spawnSuccessorOverride != nil || verifiedExecSupported
			if !launchable || version != JournalVersionV2 {
				continue
			}
		case lifecycle.CapabilityManagerOwnedCustomV1,
			lifecycle.CapabilityManagerOperationResultV1:
			// Every coordination capability is effective only on a v2
			// journal. Advertising it still proves only that this build and the
			// verified manifest support it, not that a release producer exists.
			if version != JournalVersionV2 {
				continue
			}
		}
		out = append(out, capability)
	}
	return out
}

// supportsHandoffClaim is the effective gate for the v2 handoff method: the
// journal must be v2 and the manager must actually implement both the claim and
// the result-query flows, because a successor that accepted a handoff owes a
// terminal result its peer can read. Declaring the claim token alone is never
// sufficient, exactly like custom registration.
func (s *Server) supportsHandoffClaim() bool {
	advertised := s.advertisedCapabilities()
	return hasCapability(advertised, lifecycle.CapabilityManagerHandoffClaimV1) &&
		hasCapability(advertised, lifecycle.CapabilityManagerOperationResultV1)
}

func (s *Server) supportsCustomRegistration() bool {
	advertised := s.advertisedCapabilities()
	return hasCapability(advertised, lifecycle.CapabilityManagerOwnedCustomV1) &&
		hasCapability(advertised, lifecycle.CapabilityManagerOperationResultV1)
}

func (s *Server) supportsOperationResult() bool {
	return hasCapability(s.advertisedCapabilities(), lifecycle.CapabilityManagerOperationResultV1)
}

// captureCustomSnapshot validates one fixed custom-snapshots/<ID>.json input
// and copies the exact validated bytes into a manager-owned private file before
// any ACK. The returned cleanup removes only this call's file and never a
// replacement inode. I/O runs outside the write arbitration lock.
func captureCustomSnapshot(paths platform.RuntimePaths, id lifecycle.OperationID, p lifecycle.RegisterCustomPayload) (string, func(), error) {
	dir := filepath.Join(paths.Root, customSnapshotsDirName)
	if err := platform.VerifyRuntimeDir(dir); err != nil {
		return "", nil, err
	}
	inputPath := filepath.Join(dir, id.String()+".json")
	raw, err := platform.ReadPrivateFile(inputPath, maxCustomSnapshotBytes)
	if err != nil {
		return "", nil, err
	}
	if err := validateCustomSnapshot(raw, p); err != nil {
		return "", nil, err
	}
	f, err := platform.CreatePrivateTemp(dir, managerCustomSnapshotGlob)
	if err != nil {
		return "", nil, err
	}
	privatePath := f.Name()
	info, err := f.Stat()
	if err != nil {
		f.Close()
		removeOwnedCustomSnapshot(privatePath, nil)
		return "", nil, err
	}
	cleanup := func() { removeOwnedCustomSnapshot(privatePath, info) }
	if _, err := f.Write(raw); err != nil {
		f.Close()
		cleanup()
		return "", nil, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		cleanup()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, err
	}
	if err := platform.VerifyPrivateFile(privatePath); err != nil {
		cleanup()
		return "", nil, err
	}
	if customSnapshotAfterCapture != nil {
		customSnapshotAfterCapture(id)
	}
	return privatePath, cleanup, nil
}

func removeOwnedCustomSnapshot(path string, info os.FileInfo) {
	if info == nil {
		return
	}
	current, err := os.Lstat(path)
	if err != nil || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, current) {
		return
	}
	_ = os.Remove(path)
}

func validateCustomSnapshot(raw []byte, p lifecycle.RegisterCustomPayload) error {
	if !jsonstrict.ValidUnicode(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return errCustomSnapshotInvalid
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil || len(object) != 3 {
		return errCustomSnapshotInvalid
	}
	for _, key := range []string{"schema_version", "revision", "router_path"} {
		if _, ok := object[key]; !ok {
			return errCustomSnapshotInvalid
		}
	}
	var schema int
	if json.Unmarshal(object["schema_version"], &schema) != nil || schema != 1 {
		return errCustomSnapshotInvalid
	}
	var revisionText string
	if json.Unmarshal(object["revision"], &revisionText) != nil {
		return errCustomSnapshotInvalid
	}
	revision, err := lifecycle.ParseRevision(revisionText)
	if err != nil || revision != p.SettingsRevision {
		return errCustomSnapshotInvalid
	}
	var routerPath string
	if json.Unmarshal(object["router_path"], &routerPath) != nil || !validCustomRouterPath(routerPath) {
		return errCustomSnapshotInvalid
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != p.SnapshotSHA256 {
		return errCustomSnapshotInvalid
	}
	return nil
}

func validCustomRouterPath(path string) bool {
	if path == "" || !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return false
	}
	for _, r := range path {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	for _, part := range strings.Split(filepath.Clean(path), string(filepath.Separator)) {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

func customSnapshotErrorCode(err error) string {
	if errors.Is(err, errCustomSnapshotInvalid) {
		return lifecycle.CodeInvalidRequest
	}
	var platformErr *platform.Error
	if errors.As(err, &platformErr) {
		switch platformErr.Code {
		case platform.CodeFileTooLarge, platform.CodeUnsafePath, platform.CodeInsecurePermissions:
			return lifecycle.CodeInvalidRequest
		}
	}
	return lifecycle.CodeIO
}

func (s *Server) handleRegisterCustom(req lifecycle.Request) lifecycle.Reply {
	payload, ok := req.Payload.(*lifecycle.RegisterCustomPayload)
	if !ok || req.ExpectedRevision == nil || payload.Validate(req.ID) != nil {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	if !s.supportsCustomRegistration() {
		return errorReply(req, lifecycle.CodeUnsupported, nil)
	}
	// A retained same-ID request is answered before touching the input again
	// and before any closed-mutation rejection: another GUI's handoff may have
	// closed admission after this handler passed Handle's earlier closed check,
	// and the duplicate must still get its original ACK (or request_id_conflict
	// for another round) instead of transaction_busy. This check reads one
	// journal snapshot and takes no arbitration lock, so no input I/O is
	// repeated. The locked re-checks after capture keep their original order.
	if dedup := s.precheck(req); dedup != nil {
		return *dedup
	}
	if admission := s.mutationAdmission(req); admission != nil {
		return *admission
	}

	privatePath, cleanup, captureErr := captureCustomSnapshot(s.opts.Paths, req.ID, *payload)
	if captureErr != nil && customSnapshotAfterFailure != nil {
		customSnapshotAfterFailure(req.ID)
	}
	defer func() {
		if cleanup != nil {
			cleanup()
		}
	}()

	// Both capture outcomes arbitrate against the same locked view. A retained
	// binding or concurrent revision/admission change takes precedence over I/O.
	s.writeMu.Lock()
	if dedup := s.precheck(req); dedup != nil {
		s.writeMu.Unlock()
		return *dedup
	}
	if status := s.revisionConflict(req); status != nil {
		s.writeMu.Unlock()
		return errorReply(req, lifecycle.CodeRevisionConflict, status)
	}
	if admission := s.mutationAdmission(req); admission != nil {
		s.writeMu.Unlock()
		return *admission
	}
	if s.reservation() != "" || s.journal.ManualStop != nil || s.journal.Execution != nil ||
		(s.journal.Job != nil && !isTerminalJob(s.journal.Job.State)) {
		s.writeMu.Unlock()
		return errorReply(req, lifecycle.CodeTransactionBusy, nil)
	}
	if captureErr != nil {
		s.writeMu.Unlock()
		return errorReply(req, customSnapshotErrorCode(captureErr), nil)
	}
	binding := &lifecycle.CustomOperationBinding{
		Kind:             "custom",
		SnapshotRef:      payload.SnapshotRef,
		SnapshotSHA256:   payload.SnapshotSHA256,
		SettingsRevision: payload.SettingsRevision,
	}
	digest := requestDigest(req)
	receipt := lifecycle.CommandReceipt{ID: req.ID, RequestDigest: digest, State: lifecycle.CommandStateAccepted}
	next, _, err := s.commitLocked(AcceptCoordinationEvent{
		ExpectedRevision: *req.ExpectedRevision,
		Receipt:          receipt,
		Method:           lifecycle.MethodRegisterCustom,
		Binding:          binding,
	})
	if err != nil {
		s.writeMu.Unlock()
		return s.errorFromCommit(req, err)
	}
	s.reserve(lifecycle.MethodRegisterCustom, req.ID)
	workerCleanup := cleanup
	cleanup = nil // The accepted worker now owns the immutable copy.
	s.startWorker(func() { s.runRegisterCustom(req.ID, digest, privatePath, workerCleanup) })
	acceptedRevision := next.Revision
	s.writeMu.Unlock()
	s.logCode("custom_registration_accepted")
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: acceptedRevision})
}

func (s *Server) runRegisterCustom(id lifecycle.OperationID, digest, snapshotPath string, cleanup func()) {
	if cleanup != nil {
		defer cleanup()
	}
	ctx, cancel := context.WithTimeout(context.Background(), customStageCancelBudget)
	defer cancel()
	candidate, stageErr := customStage(ctx, snapshotPath, s.opts.Paths)
	state := lifecycle.CoordinationStateFailed
	resultCode := ""
	var registered *lifecycle.RegisteredCandidateResult
	if stageErr == nil {
		registered, stageErr = revalidateCustomCandidate(candidate)
	}
	if stageErr == nil {
		state = lifecycle.CoordinationStateCompleted
		resultCode = lifecycle.CoordinationResultCustomRegistered
	} else {
		resultCode = stageResultCode(stageErr)
		// The classification uses the cause carried by the actual returned
		// failure, never this worker's own context state: a genuine source
		// change that happens to overlap an expired budget must stay
		// source_changed.
		if errors.Is(stageErr, context.DeadlineExceeded) || errors.Is(stageErr, context.Canceled) {
			resultCode = lifecycle.CoordinationResultCustomRegistrationCancel
		}
	}
	if err := s.finishCustomRegistration(id, digest, state, resultCode, registered); err != nil {
		if customAfterFinishAttempt != nil {
			customAfterFinishAttempt(err)
		}
		// An uncertain publication or an unexpected arbitration failure keeps
		// the accepted execution and its reservation intact. The timer itself
		// never terminalizes or releases the active writer.
		s.logCode("custom_registration_finish_failed")
		return
	}
	if customAfterFinishAttempt != nil {
		customAfterFinishAttempt(nil)
	}
	s.releaseReservation(id)
	if state == lifecycle.CoordinationStateCompleted {
		s.logCode("custom_registration_completed")
	} else {
		s.logCode("custom_registration_failed")
	}
}

func revalidateCustomCandidate(candidate coreruntime.Candidate) (*lifecycle.RegisteredCandidateResult, error) {
	loaded, manifest, err := coreruntime.LoadCandidate(candidate.Path)
	if err != nil || loaded.CandidateID != candidate.CandidateID || loaded.Build != candidate.Build ||
		loaded.Formats != candidate.Formats || manifest.Build != candidate.Build ||
		loaded.CandidateID != loaded.Build.BuildID {
		return nil, &coreruntime.StageError{Code: coreruntime.CodeCandidateInvalid}
	}
	return &lifecycle.RegisteredCandidateResult{
		CandidateID:  loaded.CandidateID,
		Build:        loaded.Build,
		Formats:      loaded.Formats,
		AutoEligible: false,
	}, nil
}

func (s *Server) finishCustomRegistration(id lifecycle.OperationID, digest, state, resultCode string, candidate *lifecycle.RegisteredCandidateResult) error {
	if customBeforeFinishCommit != nil {
		customBeforeFinishCommit()
	}
	var lastErr error = ErrStaleEvent
	for attempts := 0; attempts < 8; attempts++ {
		s.writeMu.Lock()
		journal := s.currentJournal()
		execution := journal.Execution
		if execution == nil || execution.OperationID != id ||
			execution.Kind != lifecycle.MethodRegisterCustom || execution.Coordination == nil {
			s.writeMu.Unlock()
			return ErrStaleEvent
		}
		_, _, err := s.commitLocked(FinishCoordinationEvent{
			ExpectedRevision: journal.Revision,
			OperationID:      id,
			RequestDigest:    digest,
			Binding:          cloneCoordinationBinding(execution.Coordination.Binding),
			State:            state,
			ResultCode:       resultCode,
			Candidate:        cloneRegisteredCandidate(candidate),
		})
		s.writeMu.Unlock()
		if err == nil {
			return nil
		}
		lastErr = err
		if !errors.Is(err, ErrStaleEvent) && !errors.Is(err, ErrRevisionConflict) {
			return err
		}
	}
	return lastErr
}

func (s *Server) handleOperationResult(req lifecycle.Request) lifecycle.Reply {
	payload, ok := req.Payload.(*lifecycle.OperationResultPayload)
	if !ok {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	if _, err := lifecycle.ParseOperationID(payload.OperationID.String()); err != nil {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	if !s.supportsOperationResult() {
		return errorReply(req, lifecycle.CodeUnsupported, nil)
	}
	// One consistent journal snapshot backs the whole projection. This path
	// never writes a receipt, revision or result.
	result, err := CoordinationResultFor(s.currentJournal(), payload.OperationID)
	if err != nil {
		return errorReply(req, lifecycle.CodeIO, nil)
	}
	return reply(req, &result)
}
