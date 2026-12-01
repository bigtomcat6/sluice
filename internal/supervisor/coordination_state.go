package supervisor

import (
	"context"
	"encoding/json"
	"fmt"

	"sluice/internal/jsonstrict"
	"sluice/internal/lifecycle"
)

// HandoffBinding is the durable Go recovery-selection binding. It is not the
// lifecycle IPC HandoffOperationBinding and carries no live lock or process
// authority.
type HandoffBinding struct {
	OperationID      lifecycle.OperationID `json:"operation_id"`
	RequestDigest    string                `json:"request_digest"`
	AcceptedRevision lifecycle.Revision    `json:"accepted_revision"`
	SuccessorBuild   lifecycle.Build       `json:"successor_build"`
	ManifestSHA256   string                `json:"manifest_sha256"`
}

// CoordinationIntent is the strict v2 extension of the single ExecutionIntent.
// Claim fields exist only for a handoff claimed phase. They are durable identity
// evidence, never proof that the process that wrote them is still alive.
type CoordinationIntent struct {
	Binding          lifecycle.CoordinationBinding `json:"binding"`
	ExpectedRevision lifecycle.Revision            `json:"expected_revision"`
	AcceptedRevision lifecycle.Revision            `json:"accepted_revision"`
	Phase            string                        `json:"phase"`
	ClaimID          *lifecycle.OperationID        `json:"claim_id"`
	ClaimRevision    *lifecycle.Revision           `json:"claim_revision"`
}

// Validate checks the phase/claim shape and the tagged binding. The method is
// the durable Execution kind, so a custom binding can never masquerade as a
// handoff execution.
func (c CoordinationIntent) Validate(method string) error {
	if c.Binding == nil || c.AcceptedRevision <= c.ExpectedRevision {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	switch binding := c.Binding.(type) {
	case *lifecycle.CustomOperationBinding:
		if binding == nil || method != lifecycle.MethodRegisterCustom ||
			c.Phase != lifecycle.CoordinationStateAccepted ||
			binding.Validate(method) != nil {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	case *lifecycle.HandoffOperationBinding:
		if binding == nil || method != lifecycle.MethodHandoffManagerV2 || binding.Validate(method) != nil {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	default:
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	switch c.Phase {
	case lifecycle.CoordinationStateAccepted:
		if c.ClaimID != nil || c.ClaimRevision != nil {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	case lifecycle.CoordinationStateClaimed:
		if method != lifecycle.MethodHandoffManagerV2 || c.ClaimID == nil || c.ClaimRevision == nil {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if _, err := lifecycle.ParseOperationID(c.ClaimID.String()); err != nil ||
			*c.ClaimRevision <= c.AcceptedRevision {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	default:
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	return nil
}

// UnmarshalJSON decodes the strict durable shape. The binding interface cannot
// be decoded by encoding/json directly, so the concrete kind is selected before
// the common document decoder sees the execution.
func (c *CoordinationIntent) UnmarshalJSON(raw []byte) error {
	decoded, err := decodeCoordinationIntent(raw)
	if err != nil {
		return err
	}
	*c = decoded
	return nil
}

func (c CoordinationIntent) MarshalJSON() ([]byte, error) {
	method := ""
	switch c.Binding.(type) {
	case *lifecycle.CustomOperationBinding:
		method = lifecycle.MethodRegisterCustom
	case *lifecycle.HandoffOperationBinding:
		method = lifecycle.MethodHandoffManagerV2
	}
	if err := c.Validate(method); err != nil {
		return nil, err
	}
	type plain CoordinationIntent
	return json.Marshal(plain(c))
}

type coordinationIntentPresence struct {
	Binding          json.RawMessage `json:"binding"`
	ExpectedRevision json.RawMessage `json:"expected_revision"`
	AcceptedRevision json.RawMessage `json:"accepted_revision"`
	Phase            json.RawMessage `json:"phase"`
	ClaimID          json.RawMessage `json:"claim_id"`
	ClaimRevision    json.RawMessage `json:"claim_revision"`
}

func decodeCoordinationIntent(raw []byte) (CoordinationIntent, error) {
	if !isJSONObject(raw) {
		return CoordinationIntent{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	var presence coordinationIntentPresence
	if err := decodePresence(raw, &presence); err != nil {
		return CoordinationIntent{}, err
	}
	if !allPresentNonNull([]json.RawMessage{presence.Binding, presence.ExpectedRevision,
		presence.AcceptedRevision, presence.Phase}) ||
		!rawPresent(presence.ClaimID) || !rawPresent(presence.ClaimRevision) ||
		!isJSONObject(presence.Binding) || !isJSONString(presence.Phase) {
		return CoordinationIntent{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	binding, method, err := decodeCoordinationBindingStrict(presence.Binding)
	if err != nil {
		return CoordinationIntent{}, err
	}
	var expected, accepted lifecycle.Revision
	if err := json.Unmarshal(presence.ExpectedRevision, &expected); err != nil {
		return CoordinationIntent{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	if err := json.Unmarshal(presence.AcceptedRevision, &accepted); err != nil {
		return CoordinationIntent{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	var phase string
	if err := json.Unmarshal(presence.Phase, &phase); err != nil {
		return CoordinationIntent{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	intent := CoordinationIntent{
		Binding:          binding,
		ExpectedRevision: expected,
		AcceptedRevision: accepted,
		Phase:            phase,
	}
	if !isJSONNull(presence.ClaimID) {
		var claimID lifecycle.OperationID
		if err := json.Unmarshal(presence.ClaimID, &claimID); err != nil {
			return CoordinationIntent{}, fmt.Errorf("%w", ErrJournalInvalid)
		}
		intent.ClaimID = &claimID
	}
	if !isJSONNull(presence.ClaimRevision) {
		var claimRevision lifecycle.Revision
		if err := json.Unmarshal(presence.ClaimRevision, &claimRevision); err != nil {
			return CoordinationIntent{}, fmt.Errorf("%w", ErrJournalInvalid)
		}
		intent.ClaimRevision = &claimRevision
	}
	if intent.Validate(method) != nil {
		return CoordinationIntent{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	return intent, nil
}

func decodeCoordinationBindingStrict(raw json.RawMessage) (lifecycle.CoordinationBinding, string, error) {
	var fields map[string]json.RawMessage
	if !isJSONObject(raw) || json.Unmarshal(raw, &fields) != nil {
		return nil, "", fmt.Errorf("%w", ErrJournalInvalid)
	}
	kindRaw, ok := fields["kind"]
	if !ok || !isJSONString(kindRaw) {
		return nil, "", fmt.Errorf("%w", ErrJournalInvalid)
	}
	var kind string
	if err := json.Unmarshal(kindRaw, &kind); err != nil {
		return nil, "", fmt.Errorf("%w", ErrJournalInvalid)
	}
	switch kind {
	case "custom":
		var presence struct {
			Kind             json.RawMessage `json:"kind"`
			SnapshotRef      json.RawMessage `json:"snapshot_ref"`
			SnapshotSHA256   json.RawMessage `json:"snapshot_sha256"`
			SettingsRevision json.RawMessage `json:"settings_revision"`
		}
		if err := decodePresence(raw, &presence); err != nil {
			return nil, "", err
		}
		if !allPresentNonNull([]json.RawMessage{presence.Kind, presence.SnapshotRef,
			presence.SnapshotSHA256, presence.SettingsRevision}) {
			return nil, "", fmt.Errorf("%w", ErrJournalInvalid)
		}
		var binding lifecycle.CustomOperationBinding
		if err := json.Unmarshal(raw, &binding); err != nil || binding.Validate(lifecycle.MethodRegisterCustom) != nil {
			return nil, "", fmt.Errorf("%w", ErrJournalInvalid)
		}
		return &binding, lifecycle.MethodRegisterCustom, nil
	case "handoff":
		var presence struct {
			Kind           json.RawMessage `json:"kind"`
			CandidateID    json.RawMessage `json:"candidate_id"`
			SuccessorBuild json.RawMessage `json:"successor_build"`
			ManifestSHA256 json.RawMessage `json:"manifest_sha256"`
		}
		if err := decodePresence(raw, &presence); err != nil {
			return nil, "", err
		}
		if !allPresentNonNull([]json.RawMessage{presence.Kind, presence.CandidateID,
			presence.SuccessorBuild, presence.ManifestSHA256}) {
			return nil, "", fmt.Errorf("%w", ErrJournalInvalid)
		}
		build, err := decodeSuccessorBuildStrict(presence.SuccessorBuild)
		if err != nil {
			return nil, "", err
		}
		var binding lifecycle.HandoffOperationBinding
		if err := json.Unmarshal(raw, &binding); err != nil {
			return nil, "", fmt.Errorf("%w", ErrJournalInvalid)
		}
		binding.SuccessorBuild = build
		if binding.Validate(lifecycle.MethodHandoffManagerV2) != nil {
			return nil, "", fmt.Errorf("%w", ErrJournalInvalid)
		}
		return &binding, lifecycle.MethodHandoffManagerV2, nil
	default:
		return nil, "", fmt.Errorf("%w", ErrJournalInvalid)
	}
}

// decodeSuccessorBuildStrict mirrors the Task 1 owner decoder: exact field set,
// every field present and non-null, duplicate keys rejected, then the shared
// Build validator decides the value contract. It does not widen Build itself.
func decodeSuccessorBuildStrict(raw json.RawMessage) (lifecycle.Build, error) {
	if !isJSONObject(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return lifecycle.Build{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	// encoding/json matches struct fields case-insensitively, so aliases such as
	// VERSION would otherwise decode into version. Require the exact raw keys
	// before any struct decode, mirroring the Task 1 owner decoder.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return lifecycle.Build{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	for key := range fields {
		switch key {
		case "version", "commit", "code_sha256", "binary_sha256", "build_id":
		default:
			return lifecycle.Build{}, fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	var presence struct {
		Version      json.RawMessage `json:"version"`
		Commit       json.RawMessage `json:"commit"`
		CodeSHA256   json.RawMessage `json:"code_sha256"`
		BinarySHA256 json.RawMessage `json:"binary_sha256"`
		BuildID      json.RawMessage `json:"build_id"`
	}
	if err := decodePresence(raw, &presence); err != nil {
		return lifecycle.Build{}, err
	}
	if !allPresentNonNull([]json.RawMessage{presence.Version, presence.Commit,
		presence.CodeSHA256, presence.BinarySHA256, presence.BuildID}) {
		return lifecycle.Build{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	var build lifecycle.Build
	if err := json.Unmarshal(raw, &build); err != nil || build.Validate() != nil {
		return lifecycle.Build{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	return build, nil
}

func cloneCoordinationIntent(intent *CoordinationIntent) *CoordinationIntent {
	if intent == nil {
		return nil
	}
	out := *intent
	out.Binding = cloneCoordinationBinding(intent.Binding)
	if intent.ClaimID != nil {
		out.ClaimID = operationIDPointer(*intent.ClaimID)
	}
	if intent.ClaimRevision != nil {
		revision := *intent.ClaimRevision
		out.ClaimRevision = &revision
	}
	return &out
}

func cloneCoordinationBinding(binding lifecycle.CoordinationBinding) lifecycle.CoordinationBinding {
	switch typed := binding.(type) {
	case *lifecycle.CustomOperationBinding:
		if typed == nil {
			return (*lifecycle.CustomOperationBinding)(nil)
		}
		copy := *typed
		return &copy
	case *lifecycle.HandoffOperationBinding:
		if typed == nil {
			return (*lifecycle.HandoffOperationBinding)(nil)
		}
		copy := *typed
		return &copy
	default:
		return nil
	}
}

func cloneRegisteredCandidate(candidate *lifecycle.RegisteredCandidateResult) *lifecycle.RegisteredCandidateResult {
	if candidate == nil {
		return nil
	}
	copy := *candidate
	return &copy
}

func cloneCoordinationResult(result lifecycle.CoordinationResult) lifecycle.CoordinationResult {
	out := result
	out.Binding = cloneCoordinationBinding(result.Binding)
	out.Candidate = cloneRegisteredCandidate(result.Candidate)
	if result.CompletedRevision != nil {
		revision := *result.CompletedRevision
		out.CompletedRevision = &revision
	}
	return out
}

func coordinationBindingsEqual(left, right lifecycle.CoordinationBinding) bool {
	switch typed := left.(type) {
	case *lifecycle.CustomOperationBinding:
		other, ok := right.(*lifecycle.CustomOperationBinding)
		return ok && typed != nil && other != nil && *typed == *other
	case *lifecycle.HandoffOperationBinding:
		other, ok := right.(*lifecycle.HandoffOperationBinding)
		return ok && typed != nil && other != nil && *typed == *other
	default:
		return left == nil && right == nil
	}
}

func coordinationCandidatesEqual(left, right *lifecycle.RegisteredCandidateResult) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func coordinationResultsEqual(left, right lifecycle.CoordinationResult) bool {
	if left.Method != right.Method || left.RequestDigest != right.RequestDigest ||
		left.ExpectedRevision != right.ExpectedRevision || left.AcceptedRevision != right.AcceptedRevision ||
		left.State != right.State || left.ResultCode != right.ResultCode ||
		!coordinationBindingsEqual(left.Binding, right.Binding) ||
		!coordinationCandidatesEqual(left.Candidate, right.Candidate) {
		return false
	}
	if left.CompletedRevision == nil || right.CompletedRevision == nil {
		return left.CompletedRevision == right.CompletedRevision
	}
	return *left.CompletedRevision == *right.CompletedRevision
}

// Event kinds for the single durable coordination state machine. These events
// never return an external Effect.
const (
	EventAcceptCoordination  EventKind = "accept_coordination"
	EventClaimHandoff        EventKind = "claim_handoff"
	EventFinishCoordination  EventKind = "finish_coordination"
	EventAbandonCoordination EventKind = "abandon_coordination"
)

type AcceptCoordinationEvent struct {
	ExpectedRevision lifecycle.Revision
	Receipt          lifecycle.CommandReceipt
	Method           string
	Binding          lifecycle.CoordinationBinding
}

func (AcceptCoordinationEvent) eventKind() EventKind                   { return EventAcceptCoordination }
func (e AcceptCoordinationEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

type ClaimHandoffEvent struct {
	ExpectedRevision lifecycle.Revision
	OperationID      lifecycle.OperationID
	RequestDigest    string
	Binding          lifecycle.CoordinationBinding
	ClaimID          lifecycle.OperationID
}

func (ClaimHandoffEvent) eventKind() EventKind                   { return EventClaimHandoff }
func (e ClaimHandoffEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

type FinishCoordinationEvent struct {
	ExpectedRevision lifecycle.Revision
	OperationID      lifecycle.OperationID
	RequestDigest    string
	Binding          lifecycle.CoordinationBinding
	ClaimID          *lifecycle.OperationID
	State            string
	ResultCode       string
	Candidate        *lifecycle.RegisteredCandidateResult
}

func (FinishCoordinationEvent) eventKind() EventKind                   { return EventFinishCoordination }
func (e FinishCoordinationEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

type AbandonCoordinationEvent struct {
	ExpectedRevision lifecycle.Revision
	OperationID      lifecycle.OperationID
	RequestDigest    string
	Binding          lifecycle.CoordinationBinding
}

func (AbandonCoordinationEvent) eventKind() EventKind                   { return EventAbandonCoordination }
func (e AbandonCoordinationEvent) expectedRevision() lifecycle.Revision { return e.ExpectedRevision }

func applyAcceptCoordination(journal *Journal, event AcceptCoordinationEvent, candidateRevision lifecycle.Revision) ([]Effect, bool, error) {
	if journal.Version != JournalVersionV2 || event.Receipt.Validate() != nil ||
		event.Receipt.State != lifecycle.CommandStateAccepted || event.Receipt.ResultCode != "" {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if event.Method != lifecycle.MethodRegisterCustom && event.Method != lifecycle.MethodHandoffManagerV2 {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if event.Binding == nil || event.Binding.Validate(event.Method) != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if custom, ok := event.Binding.(*lifecycle.CustomOperationBinding); ok &&
		(custom == nil || custom.SnapshotRef != event.Receipt.ID) {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if journal.ManualStop != nil || journal.Execution != nil ||
		(journal.Job != nil && !isTerminalJob(journal.Job.State)) || hasAcceptedReceipt(*journal) {
		return nil, false, fmt.Errorf("%w", ErrTransactionBusy)
	}
	if journal.CoordinationResults == nil {
		journal.CoordinationResults = map[lifecycle.OperationID]lifecycle.CoordinationResult{}
	}
	receipt := event.Receipt
	receipt.AcceptedRevision = candidateRevision
	journal.RecentCommands = upsertReceipt(journal.RecentCommands, receipt)
	journal.Execution = &ExecutionIntent{
		OperationID:   receipt.ID,
		Kind:          event.Method,
		RequestDigest: receipt.RequestDigest,
		Coordination: &CoordinationIntent{
			Binding:          cloneCoordinationBinding(event.Binding),
			ExpectedRevision: event.ExpectedRevision,
			AcceptedRevision: candidateRevision,
			Phase:            lifecycle.CoordinationStateAccepted,
		},
	}
	return nil, true, nil
}

func hasAcceptedReceipt(journal Journal) bool {
	for _, receipt := range journal.RecentCommands {
		if receipt.State == lifecycle.CommandStateAccepted {
			return true
		}
	}
	return false
}

func applyClaimHandoff(journal *Journal, event ClaimHandoffEvent) ([]Effect, bool, error) {
	// Reducing this event only records the durable claim identity. The Task 4
	// host must already hold the real manager lock and be the exact process
	// that acquired it; a ClaimID read back from disk is not lock authority.
	if journal.Version != JournalVersionV2 {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if _, err := lifecycle.ParseOperationID(event.OperationID.String()); err != nil ||
		!sha256Digest(event.RequestDigest) {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if _, err := lifecycle.ParseOperationID(event.ClaimID.String()); err != nil ||
		event.ClaimID == event.OperationID || event.Binding == nil ||
		event.Binding.Validate(lifecycle.MethodHandoffManagerV2) != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	execution := journal.Execution
	if execution == nil || execution.OperationID != event.OperationID ||
		execution.Kind != lifecycle.MethodHandoffManagerV2 || execution.Coordination == nil ||
		execution.RequestDigest != event.RequestDigest ||
		!coordinationBindingsEqual(execution.Coordination.Binding, event.Binding) {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	claimID := event.ClaimID
	claimRevision := journal.Revision + 1
	execution.Coordination.Phase = lifecycle.CoordinationStateClaimed
	execution.Coordination.ClaimID = &claimID
	execution.Coordination.ClaimRevision = &claimRevision
	return nil, true, nil
}

func applyFinishCoordination(journal *Journal, event FinishCoordinationEvent, candidateRevision lifecycle.Revision) ([]Effect, bool, error) {
	// Matching a persisted ClaimID is necessary but not sufficient authority.
	// The Task 4 host must additionally prove the live claimant under the
	// actual manager lock before persisting this transition.
	if journal.Version != JournalVersionV2 {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if _, err := lifecycle.ParseOperationID(event.OperationID.String()); err != nil ||
		!sha256Digest(event.RequestDigest) || event.Binding == nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	execution := journal.Execution
	if execution == nil || execution.OperationID != event.OperationID || execution.Coordination == nil ||
		execution.RequestDigest != event.RequestDigest ||
		!coordinationBindingsEqual(execution.Coordination.Binding, event.Binding) {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	coordination := execution.Coordination
	switch execution.Kind {
	case lifecycle.MethodRegisterCustom:
		if coordination.Phase != lifecycle.CoordinationStateAccepted || event.ClaimID != nil ||
			(event.State == lifecycle.CoordinationStateFailed &&
				event.ResultCode == lifecycle.CoordinationResultCustomRegistrationAbandon) {
			return nil, false, fmt.Errorf("%w", ErrEventInvalid)
		}
	case lifecycle.MethodHandoffManagerV2:
		if coordination.Phase == lifecycle.CoordinationStateAccepted {
			if event.ClaimID != nil || event.State != lifecycle.CoordinationStateFailed ||
				event.ResultCode != lifecycle.CoordinationResultHandoffSpawnFailed {
				return nil, false, fmt.Errorf("%w", ErrEventInvalid)
			}
		} else if coordination.Phase == lifecycle.CoordinationStateClaimed {
			if event.ClaimID == nil || coordination.ClaimID == nil ||
				*event.ClaimID != *coordination.ClaimID {
				return nil, false, fmt.Errorf("%w", ErrStaleEvent)
			}
			if event.State == lifecycle.CoordinationStateCompleted {
				if event.ResultCode != lifecycle.CoordinationResultHandoffCompleted {
					return nil, false, fmt.Errorf("%w", ErrEventInvalid)
				}
			} else if event.State != lifecycle.CoordinationStateFailed ||
				event.ResultCode != lifecycle.CoordinationResultHandoffEndpointFailed {
				return nil, false, fmt.Errorf("%w", ErrEventInvalid)
			}
		} else {
			return nil, false, fmt.Errorf("%w", ErrStaleEvent)
		}
	default:
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	result := lifecycle.CoordinationResult{
		Method:            execution.Kind,
		RequestDigest:     execution.RequestDigest,
		ExpectedRevision:  coordination.ExpectedRevision,
		AcceptedRevision:  coordination.AcceptedRevision,
		State:             event.State,
		CompletedRevision: revisionPointer(candidateRevision),
		ResultCode:        event.ResultCode,
		Binding:           cloneCoordinationBinding(coordination.Binding),
		Candidate:         cloneRegisteredCandidate(event.Candidate),
	}
	if err := result.Validate(); err != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	receipt := lifecycle.CommandReceipt{
		ID:               execution.OperationID,
		RequestDigest:    execution.RequestDigest,
		AcceptedRevision: coordination.AcceptedRevision,
		State:            coordinationReceiptState(result.State),
		ResultCode:       result.ResultCode,
	}
	if receipt.Validate() != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if journal.CoordinationResults == nil {
		journal.CoordinationResults = map[lifecycle.OperationID]lifecycle.CoordinationResult{}
	}
	appendTerminalReceipt(journal, receipt)
	journal.CoordinationResults[execution.OperationID] = cloneCoordinationResult(result)
	journal.Execution = nil
	return nil, true, nil
}

func applyAbandonCoordination(journal *Journal, event AbandonCoordinationEvent, candidateRevision lifecycle.Revision) ([]Effect, bool, error) {
	// This reducer cannot prove a writer is gone. Task 4 may emit this event for
	// an accepted registration only after an actual exclusive-lock proof, and
	// for a claimed handoff only after a new instance actually took the lock.
	if journal.Version != JournalVersionV2 {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if _, err := lifecycle.ParseOperationID(event.OperationID.String()); err != nil ||
		!sha256Digest(event.RequestDigest) || event.Binding == nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	execution := journal.Execution
	if execution == nil || execution.OperationID != event.OperationID || execution.Coordination == nil ||
		execution.RequestDigest != event.RequestDigest {
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	if !coordinationBindingsEqual(execution.Coordination.Binding, event.Binding) {
		return nil, false, fmt.Errorf("%w", ErrTargetChanged)
	}
	coordination := execution.Coordination
	resultCode := ""
	switch execution.Kind {
	case lifecycle.MethodRegisterCustom:
		if coordination.Phase != lifecycle.CoordinationStateAccepted {
			return nil, false, fmt.Errorf("%w", ErrStaleEvent)
		}
		resultCode = lifecycle.CoordinationResultCustomRegistrationAbandon
	case lifecycle.MethodHandoffManagerV2:
		if coordination.Phase != lifecycle.CoordinationStateClaimed {
			return nil, false, fmt.Errorf("%w", ErrStaleEvent)
		}
		resultCode = lifecycle.CoordinationResultHandoffAbandoned
	default:
		return nil, false, fmt.Errorf("%w", ErrStaleEvent)
	}
	result := lifecycle.CoordinationResult{
		Method:            execution.Kind,
		RequestDigest:     execution.RequestDigest,
		ExpectedRevision:  coordination.ExpectedRevision,
		AcceptedRevision:  coordination.AcceptedRevision,
		State:             lifecycle.CoordinationStateFailed,
		CompletedRevision: revisionPointer(candidateRevision),
		ResultCode:        resultCode,
		Binding:           cloneCoordinationBinding(coordination.Binding),
	}
	if err := result.Validate(); err != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	receipt := lifecycle.CommandReceipt{
		ID:               execution.OperationID,
		RequestDigest:    execution.RequestDigest,
		AcceptedRevision: coordination.AcceptedRevision,
		State:            lifecycle.CommandFailed,
		ResultCode:       resultCode,
	}
	if receipt.Validate() != nil {
		return nil, false, fmt.Errorf("%w", ErrEventInvalid)
	}
	if journal.CoordinationResults == nil {
		journal.CoordinationResults = map[lifecycle.OperationID]lifecycle.CoordinationResult{}
	}
	appendTerminalReceipt(journal, receipt)
	journal.CoordinationResults[execution.OperationID] = cloneCoordinationResult(result)
	journal.Execution = nil
	return nil, true, nil
}

func appendTerminalReceipt(journal *Journal, receipt lifecycle.CommandReceipt) {
	retained := make([]lifecycle.CommandReceipt, 0, len(journal.RecentCommands)+1)
	for _, existing := range journal.RecentCommands {
		if existing.ID != receipt.ID {
			retained = append(retained, existing)
		}
	}
	journal.RecentCommands = append(retained, receipt)
}

func coordinationReceiptState(state string) string {
	switch state {
	case lifecycle.CoordinationStateCompleted:
		return lifecycle.CommandCompleted
	case lifecycle.CoordinationStateFailed:
		return lifecycle.CommandFailed
	default:
		return ""
	}
}

func revisionPointer(revision lifecycle.Revision) *lifecycle.Revision {
	return &revision
}

func retainedCoordinationReplay(current Journal, event Event) (Journal, bool, error) {
	switch event := event.(type) {
	case AcceptCoordinationEvent:
		id := event.Receipt.ID
		if current.Execution != nil && current.Execution.OperationID == id {
			execution := current.Execution
			if execution.Coordination == nil || execution.Kind != event.Method ||
				execution.RequestDigest != event.Receipt.RequestDigest ||
				execution.Coordination.ExpectedRevision != event.ExpectedRevision ||
				!coordinationBindingsEqual(execution.Coordination.Binding, event.Binding) {
				return current, true, fmt.Errorf("%w", ErrReceiptConflict)
			}
			return cloneJournal(current), true, nil
		}
		if result, ok := current.CoordinationResults[id]; ok {
			if result.Method != event.Method || result.RequestDigest != event.Receipt.RequestDigest ||
				result.ExpectedRevision != event.ExpectedRevision ||
				!coordinationBindingsEqual(result.Binding, event.Binding) {
				return current, true, fmt.Errorf("%w", ErrReceiptConflict)
			}
			return cloneJournal(current), true, nil
		}
		if _, found, err := lookupRetained(current, id); err != nil {
			return current, true, err
		} else if found {
			return current, true, fmt.Errorf("%w", ErrReceiptConflict)
		}
	case ClaimHandoffEvent:
		if result, ok := current.CoordinationResults[event.OperationID]; ok {
			if result.RequestDigest != event.RequestDigest ||
				!coordinationBindingsEqual(result.Binding, event.Binding) {
				return current, true, fmt.Errorf("%w", ErrReceiptConflict)
			}
			return cloneJournal(current), true, nil
		}
		if current.Execution != nil && current.Execution.OperationID == event.OperationID {
			execution := current.Execution
			if execution.Coordination == nil || execution.RequestDigest != event.RequestDigest ||
				!coordinationBindingsEqual(execution.Coordination.Binding, event.Binding) {
				return current, true, fmt.Errorf("%w", ErrReceiptConflict)
			}
			if execution.Coordination.Phase == lifecycle.CoordinationStateClaimed {
				if execution.Coordination.ClaimID != nil && *execution.Coordination.ClaimID == event.ClaimID {
					return cloneJournal(current), true, nil
				}
				return current, true, fmt.Errorf("%w", ErrReceiptConflict)
			}
		}
	case FinishCoordinationEvent:
		if result, ok := current.CoordinationResults[event.OperationID]; ok {
			if result.RequestDigest != event.RequestDigest ||
				result.State != event.State || result.ResultCode != event.ResultCode ||
				!coordinationBindingsEqual(result.Binding, event.Binding) ||
				!coordinationCandidatesEqual(result.Candidate, event.Candidate) {
				return current, true, fmt.Errorf("%w", ErrReceiptConflict)
			}
			return cloneJournal(current), true, nil
		}
	case AbandonCoordinationEvent:
		if result, ok := current.CoordinationResults[event.OperationID]; ok {
			if result.RequestDigest != event.RequestDigest ||
				result.State != lifecycle.CoordinationStateFailed ||
				(result.ResultCode != lifecycle.CoordinationResultCustomRegistrationAbandon &&
					result.ResultCode != lifecycle.CoordinationResultHandoffAbandoned) ||
				!coordinationBindingsEqual(result.Binding, event.Binding) {
				return current, true, fmt.Errorf("%w", ErrReceiptConflict)
			}
			return cloneJournal(current), true, nil
		}
	}
	return current, false, nil
}

func retainBoundedReceipts(journal *Journal) {
	if len(journal.RecentCommands) > maxRecentCommandReceipts {
		pinned := lifecycle.OperationID("")
		if journal.Execution != nil {
			pinned = journal.Execution.OperationID
		}
		selected := make([]bool, len(journal.RecentCommands))
		kept := 0
		pinnedIndex := -1
		for i := len(journal.RecentCommands) - 1; i >= 0 && kept < maxRecentCommandReceipts; i-- {
			selected[i] = true
			kept++
		}
		for i, receipt := range journal.RecentCommands {
			if receipt.ID == pinned {
				pinnedIndex = i
				break
			}
		}
		if pinnedIndex >= 0 && !selected[pinnedIndex] {
			for i := 0; i < len(selected); i++ {
				if selected[i] && journal.RecentCommands[i].ID != pinned {
					selected[i] = false
					break
				}
			}
			selected[pinnedIndex] = true
		}
		retained := make([]lifecycle.CommandReceipt, 0, maxRecentCommandReceipts)
		for i, receipt := range journal.RecentCommands {
			if selected[i] {
				retained = append(retained, receipt)
			}
		}
		journal.RecentCommands = retained
	}
	if len(journal.CoordinationResults) == 0 {
		return
	}
	retainedIDs := make(map[lifecycle.OperationID]struct{}, len(journal.RecentCommands))
	for _, receipt := range journal.RecentCommands {
		retainedIDs[receipt.ID] = struct{}{}
	}
	for id := range journal.CoordinationResults {
		if _, ok := retainedIDs[id]; !ok {
			delete(journal.CoordinationResults, id)
		}
	}
}

// CanMigrateV2 reports whether v1 is fully quiescent. It never clears durable
// records to manufacture quiescence.
func CanMigrateV2(journal Journal) bool {
	if journal.Version != JournalVersion || journal.Validate() != nil {
		return false
	}
	if journal.Execution != nil || journal.ManualStop != nil {
		return false
	}
	if journal.Job != nil && !isTerminalJob(journal.Job.State) {
		return false
	}
	return !hasAcceptedReceipt(journal)
}

// MigrateV2 is the only version transition: one v1 -> v2 CAS commit at R+1. It
// preserves every existing intent and receipt and never clears records.
func (s *JournalStore) MigrateV2(expected lifecycle.Revision) (Journal, error) {
	ctx, cancel := s.fixtureContext(context.Background())
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fixtureFence(); err != nil {
		return Journal{}, err
	}

	current, oldRaw, exists, err := s.loadLocked()
	if err != nil {
		return Journal{}, err
	}
	if current.Revision != expected {
		return Journal{}, fmt.Errorf("%w", ErrRevisionConflict)
	}
	if current.Version == JournalVersionV2 {
		return cloneJournal(current), nil
	}
	if current.Version != JournalVersion {
		return Journal{}, fmt.Errorf("%w", ErrJournalUnsupported)
	}
	if !CanMigrateV2(current) {
		return Journal{}, fmt.Errorf("%w", ErrTransactionBusy)
	}
	if uint64(expected) == ^uint64(0) {
		return Journal{}, fmt.Errorf("%w", ErrRevisionOverflow)
	}
	next := cloneJournal(current)
	next.Version = JournalVersionV2
	next.Revision = expected + 1
	next.CoordinationResults = map[lifecycle.OperationID]lifecycle.CoordinationResult{}
	normalizeJournal(&next)
	if err := next.Validate(); err != nil {
		return Journal{}, err
	}
	raw, err := json.Marshal(next)
	if err != nil || int64(len(raw)) > maxJournalBytes {
		return Journal{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	if err := s.publishContext(ctx, raw, oldRaw, exists, expected, next.Revision, next); err != nil {
		return Journal{}, err
	}
	return next, nil
}

// CoordinationResultFor projects one consistent snapshot. It never rereads the
// global candidate and never mutates the journal.
func CoordinationResultFor(journal Journal, id lifecycle.OperationID) (lifecycle.OperationResult, error) {
	if _, err := lifecycle.ParseOperationID(id.String()); err != nil {
		return lifecycle.OperationResult{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	if err := journal.Validate(); err != nil {
		return lifecycle.OperationResult{}, err
	}
	result := lifecycle.OperationResult{Kind: lifecycle.ResultKindOperationResult, OperationID: id}
	if journal.Execution != nil && journal.Execution.OperationID == id && journal.Execution.Coordination != nil {
		coordination := journal.Execution.Coordination
		result.Record = &lifecycle.CoordinationResult{
			Method:            journal.Execution.Kind,
			RequestDigest:     journal.Execution.RequestDigest,
			ExpectedRevision:  coordination.ExpectedRevision,
			AcceptedRevision:  coordination.AcceptedRevision,
			State:             coordination.Phase,
			CompletedRevision: nil,
			ResultCode:        "",
			Binding:           cloneCoordinationBinding(coordination.Binding),
			Candidate:         nil,
		}
		if result.Record.Validate() != nil {
			return lifecycle.OperationResult{}, fmt.Errorf("%w", ErrJournalInvalid)
		}
		return result, nil
	}
	if terminal, ok := journal.CoordinationResults[id]; ok {
		cloned := cloneCoordinationResult(terminal)
		result.Record = &cloned
		return result, nil
	}
	return result, nil
}
