package lifecycle

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// Fixed terminal result tokens for the new coordination operations. Staging
// failures keep their existing coreruntime StageError token instead.
const (
	CoordinationResultCustomRegistered          = "custom_registered"
	CoordinationResultCustomRegistrationAbandon = "custom_registration_abandoned"
	CoordinationResultCustomRegistrationCancel  = "custom_registration_cancelled"
	CoordinationResultHandoffCompleted          = "manager_handoff_completed"
	CoordinationResultHandoffAbandoned          = "manager_handoff_abandoned"
	CoordinationResultHandoffSpawnFailed        = "manager_handoff_spawn_failed"
	CoordinationResultHandoffEndpointFailed     = "manager_handoff_endpoint_failed"
)

// registrationFailureCode is the closed result vocabulary for a failed custom
// registration. The StageError values mirror internal/coreruntime/stage.go; the
// lifecycle package cannot import coreruntime without creating an import cycle.
// TestCoordWireRegistrationFailureVocabulary checks every actual StageError
// constant and rejects invented, core_force_sent and cross-method tokens.
func registrationFailureCode(code string) bool {
	switch code {
	case "runtime_unsupported",
		"source_invalid",
		"source_changed",
		"signature_invalid",
		"bundle_mismatch",
		"team_mismatch",
		"release_manifest_invalid",
		"app_contract_invalid",
		"code_digest_mismatch",
		"binary_digest_mismatch",
		"runtime_io",
		"runtime_version_exists",
		"candidate_invalid",
		"settings_invalid",
		CoordinationResultCustomRegistrationAbandon,
		CoordinationResultCustomRegistrationCancel:
		return true
	default:
		return false
	}
}

// Coordination operation states. Claimed exists only for handoff results and
// is never projected into the old status/receipt vocabulary.
const (
	CoordinationStateAccepted  = "accepted"
	CoordinationStateClaimed   = "claimed"
	CoordinationStateCompleted = "completed"
	CoordinationStateFailed    = "failed"
)

// RegisterCustomPayload is the bounded custom-registration request body.
type RegisterCustomPayload struct {
	SnapshotRef      OperationID `json:"snapshot_ref"`
	SnapshotSHA256   string      `json:"snapshot_sha256"`
	SettingsRevision Revision    `json:"settings_revision"`
}

func (*RegisterCustomPayload) payloadMethod() string { return MethodRegisterCustom }

// HandoffManagerV2Payload freezes the exact successor build selected by the
// caller before the old manager releases its lock.
type HandoffManagerV2Payload struct {
	CandidateID    string `json:"candidate_id"`
	SuccessorBuild Build  `json:"successor_build"`
}

func (*HandoffManagerV2Payload) payloadMethod() string { return MethodHandoffManagerV2 }

// OperationResultPayload is the read-only query body. Its operation ID is the
// original accepted operation, distinct from the query envelope ID.
type OperationResultPayload struct {
	OperationID OperationID `json:"operation_id"`
}

func (*OperationResultPayload) payloadMethod() string { return MethodOperationResult }

func (p RegisterCustomPayload) Validate(requestID OperationID) error {
	if _, err := ParseOperationID(string(p.SnapshotRef)); err != nil ||
		p.SnapshotRef != requestID || !sha256Hex(p.SnapshotSHA256) {
		return invalidRequest()
	}
	return nil
}

func (p HandoffManagerV2Payload) Validate() error {
	if !boundedText(p.CandidateID, 256) || p.SuccessorBuild.Validate() != nil {
		return invalidRequest()
	}
	return nil
}

// CoordinationBinding is the strict custom/handoff tagged union carried by a
// result record. There is no generic map form.
type CoordinationBinding interface {
	BindingKind() string
	Validate(method string) error
}

type CustomOperationBinding struct {
	Kind             string      `json:"kind"`
	SnapshotRef      OperationID `json:"snapshot_ref"`
	SnapshotSHA256   string      `json:"snapshot_sha256"`
	SettingsRevision Revision    `json:"settings_revision"`
}

func (*CustomOperationBinding) BindingKind() string { return "custom" }

func (b *CustomOperationBinding) Validate(method string) error {
	if b == nil || b.Kind != "custom" || method != MethodRegisterCustom {
		return invalidRequest()
	}
	return (RegisterCustomPayload{
		SnapshotRef:      b.SnapshotRef,
		SnapshotSHA256:   b.SnapshotSHA256,
		SettingsRevision: b.SettingsRevision,
	}).Validate(b.SnapshotRef)
}

type HandoffOperationBinding struct {
	Kind           string `json:"kind"`
	CandidateID    string `json:"candidate_id"`
	SuccessorBuild Build  `json:"successor_build"`
	ManifestSHA256 string `json:"manifest_sha256"`
}

func (*HandoffOperationBinding) BindingKind() string { return "handoff" }

func (b *HandoffOperationBinding) Validate(method string) error {
	if b == nil || b.Kind != "handoff" || method != MethodHandoffManagerV2 ||
		!boundedText(b.CandidateID, 256) || b.SuccessorBuild.Validate() != nil ||
		!sha256Hex(b.ManifestSHA256) {
		return invalidRequest()
	}
	return nil
}

// validateResultBinding accepts only the two concrete lifecycle binding types.
// A foreign implementation cannot opt in by returning nil from Validate.
func validateResultBinding(binding CoordinationBinding, method string, operationID *OperationID) error {
	switch typed := binding.(type) {
	case *CustomOperationBinding:
		if typed == nil || typed.Validate(method) != nil {
			return invalidRequest()
		}
		if operationID != nil && typed.SnapshotRef != *operationID {
			return invalidRequest()
		}
		return nil
	case *HandoffOperationBinding:
		if typed == nil {
			return invalidRequest()
		}
		return typed.Validate(method)
	default:
		return invalidRequest()
	}
}

// RegisteredCandidateResult is the completed registration projection. The
// fixed versions layout derives the path; no executable argv is carried.
type RegisteredCandidateResult struct {
	CandidateID  string    `json:"candidate_id"`
	Build        Build     `json:"build"`
	Formats      FormatSet `json:"formats"`
	AutoEligible bool      `json:"auto_eligible"`
}

func (r RegisteredCandidateResult) Validate() error {
	if !boundedText(r.CandidateID, 256) || r.Build.Validate() != nil || r.Formats.Validate() != nil || r.AutoEligible {
		return invalidRequest()
	}
	return nil
}

// MarshalJSON refuses to emit a result the strict decoder would reject. The
// alias avoids recursing into this method.
func (r RegisteredCandidateResult) MarshalJSON() ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	type plain RegisteredCandidateResult
	return json.Marshal(plain(r))
}

// CoordinationResult is the independent operation result DTO. It never extends
// ManagerStatus or CommandReceipt.
type CoordinationResult struct {
	Method            string                     `json:"method"`
	RequestDigest     string                     `json:"request_digest"`
	ExpectedRevision  Revision                   `json:"expected_revision"`
	AcceptedRevision  Revision                   `json:"accepted_revision"`
	State             string                     `json:"state"`
	CompletedRevision *Revision                  `json:"completed_revision"`
	ResultCode        string                     `json:"result_code"`
	Binding           CoordinationBinding        `json:"binding"`
	Candidate         *RegisteredCandidateResult `json:"candidate"`
}

func (r CoordinationResult) Validate() error {
	if r.Method != MethodRegisterCustom && r.Method != MethodHandoffManagerV2 {
		return invalidRequest()
	}
	if !sha256Hex(r.RequestDigest) || validateResultBinding(r.Binding, r.Method, nil) != nil {
		return invalidRequest()
	}
	terminal := false
	switch r.Method {
	case MethodRegisterCustom:
		switch r.State {
		case CoordinationStateAccepted:
		case CoordinationStateCompleted, CoordinationStateFailed:
			terminal = true
		default:
			return invalidRequest()
		}
	case MethodHandoffManagerV2:
		switch r.State {
		case CoordinationStateAccepted, CoordinationStateClaimed:
		case CoordinationStateCompleted, CoordinationStateFailed:
			terminal = true
		default:
			return invalidRequest()
		}
	}
	if terminal != (r.CompletedRevision != nil) {
		return invalidRequest()
	}
	if r.Candidate != nil && (r.Method != MethodRegisterCustom || r.State != CoordinationStateCompleted || r.Candidate.Validate() != nil) {
		return invalidRequest()
	}
	switch r.State {
	case CoordinationStateAccepted, CoordinationStateClaimed:
		if r.ResultCode != "" || r.Candidate != nil {
			return invalidRequest()
		}
	case CoordinationStateCompleted:
		want := CoordinationResultCustomRegistered
		if r.Method == MethodHandoffManagerV2 {
			want = CoordinationResultHandoffCompleted
		}
		if r.ResultCode != want {
			return invalidRequest()
		}
		if r.Method == MethodRegisterCustom && r.Candidate == nil {
			return invalidRequest()
		}
	case CoordinationStateFailed:
		if r.Candidate != nil {
			return invalidRequest()
		}
		if r.Method == MethodRegisterCustom {
			if !registrationFailureCode(r.ResultCode) {
				return invalidRequest()
			}
			return nil
		}
		switch r.ResultCode {
		case CoordinationResultHandoffAbandoned,
			CoordinationResultHandoffSpawnFailed,
			CoordinationResultHandoffEndpointFailed:
		default:
			return invalidRequest()
		}
	}
	return nil
}

// MarshalJSON validates before encoding so a producer cannot serialize a
// record that DecodeReply/UnmarshalJSON would reject. The alias keeps the
// existing field order and avoids calling MarshalJSON recursively.
func (r CoordinationResult) MarshalJSON() ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	type plain CoordinationResult
	return json.Marshal(plain(r))
}

// OperationResult is the only new success shape and is carried inside the
// existing reply.result slot.
type OperationResult struct {
	Kind        string              `json:"kind"`
	OperationID OperationID         `json:"operation_id"`
	Record      *CoordinationResult `json:"record"`
}

func (*OperationResult) resultKind() string { return ResultKindOperationResult }

func (r OperationResult) Validate() error {
	if r.Kind != ResultKindOperationResult {
		return invalidRequest()
	}
	if _, err := ParseOperationID(string(r.OperationID)); err != nil {
		return invalidRequest()
	}
	if r.Record == nil {
		return nil
	}
	if r.Record.Validate() != nil {
		return invalidRequest()
	}
	if validateResultBinding(r.Record.Binding, r.Record.Method, &r.OperationID) != nil {
		return invalidRequest()
	}
	return nil
}

// MarshalJSON validates before encoding the reply result. The alias preserves
// the existing struct order without recursive MarshalJSON calls.
func (r OperationResult) MarshalJSON() ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	type plain OperationResult
	return json.Marshal(plain(r))
}

func decodeCoordinationBinding(raw []byte) (CoordinationBinding, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return nil, err
	}
	kind, err := textField(object, "kind")
	if err != nil {
		return nil, err
	}
	switch kind {
	case "custom":
		if exact(object, "kind", "snapshot_ref", "snapshot_sha256", "settings_revision") != nil {
			return nil, invalidRequest()
		}
		snapshotText, err := textField(object, "snapshot_ref")
		if err != nil {
			return nil, err
		}
		snapshot, err := ParseOperationID(snapshotText)
		if err != nil {
			return nil, err
		}
		sha, err := textField(object, "snapshot_sha256")
		if err != nil {
			return nil, err
		}
		revisionText, err := textField(object, "settings_revision")
		if err != nil {
			return nil, err
		}
		revision, err := ParseRevision(revisionText)
		if err != nil {
			return nil, err
		}
		binding := &CustomOperationBinding{Kind: kind, SnapshotRef: snapshot, SnapshotSHA256: sha, SettingsRevision: revision}
		if binding.Validate(MethodRegisterCustom) != nil {
			return nil, invalidRequest()
		}
		return binding, nil
	case "handoff":
		if exact(object, "kind", "candidate_id", "successor_build", "manifest_sha256") != nil {
			return nil, invalidRequest()
		}
		candidate, err := textField(object, "candidate_id")
		if err != nil {
			return nil, err
		}
		build, err := decodeBuild(object["successor_build"])
		if err != nil {
			return nil, err
		}
		manifest, err := textField(object, "manifest_sha256")
		if err != nil {
			return nil, err
		}
		binding := &HandoffOperationBinding{Kind: kind, CandidateID: candidate, SuccessorBuild: build, ManifestSHA256: manifest}
		if binding.Validate(MethodHandoffManagerV2) != nil {
			return nil, invalidRequest()
		}
		return binding, nil
	default:
		return nil, invalidRequest()
	}
}

func decodeRegisteredCandidate(raw []byte) (RegisteredCandidateResult, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return RegisteredCandidateResult{}, err
	}
	if exact(object, "candidate_id", "build", "formats", "auto_eligible") != nil {
		return RegisteredCandidateResult{}, invalidRequest()
	}
	candidate, err := textField(object, "candidate_id")
	if err != nil {
		return RegisteredCandidateResult{}, err
	}
	build, err := decodeBuild(object["build"])
	if err != nil {
		return RegisteredCandidateResult{}, err
	}
	formats, err := decodeFormatSet(object["formats"])
	if err != nil {
		return RegisteredCandidateResult{}, err
	}
	auto, err := boolean(object["auto_eligible"])
	if err != nil {
		return RegisteredCandidateResult{}, err
	}
	result := RegisteredCandidateResult{CandidateID: candidate, Build: build, Formats: formats, AutoEligible: auto}
	if result.Validate() != nil {
		return RegisteredCandidateResult{}, invalidRequest()
	}
	return result, nil
}

func decodeCoordinationResult(raw []byte) (CoordinationResult, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return CoordinationResult{}, err
	}
	if exact(object, "method", "request_digest", "expected_revision", "accepted_revision", "state",
		"completed_revision", "result_code", "binding", "candidate") != nil {
		return CoordinationResult{}, invalidRequest()
	}
	method, err := textField(object, "method")
	if err != nil {
		return CoordinationResult{}, err
	}
	digest, err := textField(object, "request_digest")
	if err != nil {
		return CoordinationResult{}, err
	}
	expectedText, err := textField(object, "expected_revision")
	if err != nil {
		return CoordinationResult{}, err
	}
	expected, err := ParseRevision(expectedText)
	if err != nil {
		return CoordinationResult{}, err
	}
	acceptedText, err := textField(object, "accepted_revision")
	if err != nil {
		return CoordinationResult{}, err
	}
	accepted, err := ParseRevision(acceptedText)
	if err != nil {
		return CoordinationResult{}, err
	}
	state, err := textField(object, "state")
	if err != nil {
		return CoordinationResult{}, err
	}
	result := CoordinationResult{
		Method:           method,
		RequestDigest:    digest,
		ExpectedRevision: expected,
		AcceptedRevision: accepted,
		State:            state,
	}
	if completedRaw, null, err := nullableField(object, "completed_revision"); err != nil {
		return CoordinationResult{}, err
	} else if !null {
		completedText, err := text(completedRaw)
		if err != nil {
			return CoordinationResult{}, err
		}
		completed, err := ParseRevision(completedText)
		if err != nil {
			return CoordinationResult{}, err
		}
		result.CompletedRevision = &completed
	}
	result.ResultCode, err = textField(object, "result_code")
	if err != nil {
		return CoordinationResult{}, err
	}
	result.Binding, err = decodeCoordinationBinding(object["binding"])
	if err != nil {
		return CoordinationResult{}, err
	}
	if candidateRaw, null, err := nullableField(object, "candidate"); err != nil {
		return CoordinationResult{}, err
	} else if !null {
		candidate, err := decodeRegisteredCandidate(candidateRaw)
		if err != nil {
			return CoordinationResult{}, err
		}
		result.Candidate = &candidate
	}
	if result.Validate() != nil {
		return CoordinationResult{}, invalidRequest()
	}
	return result, nil
}

// UnmarshalJSON applies the same strict shape, null and union rules as replies.
func (r *CoordinationResult) UnmarshalJSON(raw []byte) error {
	decoded, err := decodeCoordinationResult(raw)
	if err != nil {
		return err
	}
	*r = decoded
	return nil
}

func decodeOperationResult(raw []byte) (OperationResult, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return OperationResult{}, err
	}
	if exact(object, "kind", "operation_id", "record") != nil {
		return OperationResult{}, invalidRequest()
	}
	kind, err := textField(object, "kind")
	if err != nil || kind != ResultKindOperationResult {
		return OperationResult{}, invalidRequest()
	}
	operationText, err := textField(object, "operation_id")
	if err != nil {
		return OperationResult{}, err
	}
	operation, err := ParseOperationID(operationText)
	if err != nil {
		return OperationResult{}, err
	}
	result := OperationResult{Kind: kind, OperationID: operation}
	if recordRaw, null, err := nullableField(object, "record"); err != nil {
		return OperationResult{}, err
	} else if !null {
		record, err := decodeCoordinationResult(recordRaw)
		if err != nil {
			return OperationResult{}, err
		}
		result.Record = &record
	}
	if result.Validate() != nil {
		return OperationResult{}, invalidRequest()
	}
	return result, nil
}

// UnmarshalJSON applies the same strict operation-result shape as replies.
func (r *OperationResult) UnmarshalJSON(raw []byte) error {
	decoded, err := decodeOperationResult(raw)
	if err != nil {
		return err
	}
	*r = decoded
	return nil
}

// CanonicalRequestDigest preserves the existing Go typed-DTO SHA-256 rule: the
// encoding/json struct order used by manager receipts, with no alternate
// normalization.
func CanonicalRequestDigest(req Request) (string, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
