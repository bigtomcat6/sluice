package lifecycle

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

const (
	// ProtocolVersion is the only management IPC protocol version accepted here.
	ProtocolVersion = 1
	// MaxFrameBytes bounds one request or reply frame, including its JSON text.
	MaxFrameBytes = 64 << 10
)

// Stable request/reply error codes from the approved lifecycle contract.
const (
	CodeInvalidRequest            = "invalid_request"
	CodeRequestIDConflict         = "request_id_conflict"
	CodeRevisionConflict          = "revision_conflict"
	CodeCoreIdentityUnverified    = "core_identity_unverified"
	CodeCoreIdentityMismatch      = "core_identity_mismatch"
	CodeTransactionBusy           = "transaction_busy"
	CodeCoreStopNotCurrent        = "core_stop_not_current"
	CodeCoreNotOwned              = "core_not_owned"
	CodeCoreStopUnverified        = "core_stop_unverified"
	CodeCoreForceEarly            = "core_force_early"
	CodeCoreForceAlreadyRequested = "core_force_already_requested"
	CodeIO                        = "io"
	CodeUnsupported               = "unsupported"
)

// Management IPC method names. There is deliberately no generic signal, PID or
// execution method.
const (
	MethodHello               = "hello"
	MethodStatus              = "status"
	MethodPrepareCandidate    = "prepare_candidate"
	MethodStart               = "start"
	MethodStop                = "stop"
	MethodForceStop           = "force_stop"
	MethodRestartNow          = "restart_now"
	MethodScheduleIdleRestart = "schedule_idle_restart"
	MethodCancelIdleRestart   = "cancel_idle_restart"
	MethodSetAutoPolicy       = "set_auto_policy"
	MethodHandoffManager      = "handoff_manager"
	MethodRegisterCustom      = "register_custom"
	MethodHandoffManagerV2    = "handoff_manager_v2"
	MethodOperationResult     = "operation_result"
	MethodConfigureTarget     = "configure_target"
	MethodRunTool             = "run_tool"
)

// Capabilities advertised by a current manager or Core manifest.
const (
	CapabilityIdleStop  = "idle_stop"
	CapabilityActivate  = "activate"
	CapabilityForceStop = "force_stop"

	CapabilityManagerOwnedCustomV1     = "manager_owned_custom_v1"
	CapabilityManagerHandoffClaimV1    = "manager_handoff_claim_v1"
	CapabilityManagerOperationResultV1 = "manager_operation_result_v1"
)

// Fixed initial control contract identifiers. Update eligibility and GUI API
// compatibility are separate decisions and are not inferred from these alone.
const (
	ControlSnapshotV1      = "snapshot-v3-configured-v1"
	ControlConfigurationV1 = "configuration-v3-v1"
)

// Reply result discriminators.
const (
	ResultKindHello           = "hello"
	ResultKindStatus          = "status"
	ResultKindAccepted        = "accepted"
	ResultKindOperationResult = "operation_result"
)

// Command receipt states and terminal force/restart result codes.
const (
	CommandStateAccepted = "accepted"
	CommandCompleted     = "completed"
	CommandFailed        = "failed"

	ResultCoreForceSent           = "core_force_sent"
	ResultCoreForceOutcomeUnknown = "core_force_outcome_unknown"
	ResultCoreRestartAborted      = "core_restart_aborted"
)

// ForceAvailability kinds and the only permitted blocked reasons.
const (
	ForceEligible = "eligible"
	ForceBlocked  = "blocked"
)

// Core ownership projection states used by ManagerStatus.
const (
	CoreVerified   = "verified"
	CoreUnverified = "unverified"
	CoreAbsent     = "absent"
)

// WireError is a redacted protocol/codec failure. Detail never carries input
// text, paths, operation IDs or JSON fragments.
type WireError struct{ Code string }

func (e *WireError) Error() string { return e.Code }

func invalidRequest() error { return &WireError{Code: CodeInvalidRequest} }

// OperationID is a 32-character lowercase hexadecimal random identifier.
type OperationID string

func ParseOperationID(value string) (OperationID, error) {
	if len(value) != 32 {
		return "", invalidRequest()
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return "", invalidRequest()
		}
	}
	return OperationID(value), nil
}

func NewOperationID() (OperationID, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("operation id entropy unavailable")
	}
	return OperationID(hex.EncodeToString(raw[:])), nil
}

func (id OperationID) String() string { return string(id) }

func (id OperationID) MarshalJSON() ([]byte, error) {
	if _, err := ParseOperationID(string(id)); err != nil {
		return nil, err
	}
	return json.Marshal(string(id))
}

func (id *OperationID) UnmarshalJSON(raw []byte) error {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return invalidRequest()
	}
	parsed, err := ParseOperationID(value)
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

// Revision is a canonical decimal u64 carried as a JSON string. It never
// round-trips through a JSON number or a TypeScript Number.
type Revision uint64

func ParseRevision(value string) (Revision, error) {
	if value == "" || len(value) > 1 && value[0] == '0' {
		return 0, invalidRequest()
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, invalidRequest()
		}
	}
	parsed, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, invalidRequest()
	}
	return Revision(parsed), nil
}

func (r Revision) String() string { return strconv.FormatUint(uint64(r), 10) }

func (r Revision) MarshalJSON() ([]byte, error) {
	return json.Marshal(r.String())
}

func (r *Revision) UnmarshalJSON(raw []byte) error {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return invalidRequest()
	}
	parsed, err := ParseRevision(value)
	if err != nil {
		return err
	}
	*r = parsed
	return nil
}

// Identity is the exact live process binding. StartedAt is UTC milliseconds.
type Identity struct {
	PID       uint32 `json:"pid"`
	StartedAt int64  `json:"started_at"`
}

func (i Identity) Validate() error {
	if i.PID == 0 || i.StartedAt <= 0 {
		return invalidRequest()
	}
	return nil
}

// Build separates the code identity used for release provenance from the final
// signed file digest used for the private runtime copy identity.
type Build struct {
	Version      string `json:"version"`
	Commit       string `json:"commit"`
	CodeSHA256   string `json:"code_sha256"`
	BinarySHA256 string `json:"binary_sha256"`
	BuildID      string `json:"build_id"`
}

func (b Build) Validate() error {
	if !boundedText(b.Version, 128) || !sha256Hex(b.CodeSHA256) || !sha256Hex(b.BinarySHA256) {
		return invalidRequest()
	}
	if strings.HasPrefix(b.BuildID, "custom-") {
		if b.BuildID != "custom-"+b.BinarySHA256 || b.Commit != "" && !commitHex(b.Commit) {
			return invalidRequest()
		}
		return nil
	}
	if !commitHex(b.Commit) || b.BuildID != b.Commit+"-"+b.BinarySHA256 {
		return invalidRequest()
	}
	return nil
}

func (b Build) Official() bool {
	return commitHex(b.Commit) && b.BuildID == b.Commit+"-"+b.BinarySHA256
}

// ManagerIPC is the management protocol version carried by a runtime manifest.
type ManagerIPC struct {
	Major uint32 `json:"major"`
	Minor uint32 `json:"minor"`
}

func (m ManagerIPC) Validate() error {
	if m.Major == 0 {
		return invalidRequest()
	}
	return nil
}

// ControlContract freezes the initial v3 control API identities.
type ControlContract struct {
	Snapshot      string `json:"snapshot"`
	Configuration string `json:"configuration"`
}

func (c ControlContract) Validate() error {
	if c.Snapshot != ControlSnapshotV1 || c.Configuration != ControlConfigurationV1 {
		return invalidRequest()
	}
	return nil
}

// FormatSet is the complete data-format identity used to judge no-migration
// automatic update and recovery eligibility.
type FormatSet struct {
	ConfigTOML            string `json:"config_toml"`
	RouterJSON            string `json:"router_json"`
	Credentials           string `json:"credentials"`
	SessionBinding        string `json:"session_binding"`
	MigrationLedgerSHA256 string `json:"migration_ledger_sha256"`
}

func (f FormatSet) Validate() error {
	for _, value := range []string{f.ConfigTOML, f.RouterJSON, f.Credentials, f.SessionBinding} {
		if !formatID(value) {
			return invalidRequest()
		}
	}
	if !sha256Hex(f.MigrationLedgerSHA256) {
		return invalidRequest()
	}
	return nil
}

// Pairing records an actually verified source/target A/B test.
type Pairing struct {
	SourceBuildID string `json:"source_build_id"`
	Evidence      string `json:"evidence"`
}

func (p Pairing) Validate() error {
	if p.SourceBuildID == "" || p.Evidence == "" {
		if p.SourceBuildID != "" || p.Evidence != "" {
			return invalidRequest()
		}
		return nil
	}
	if !boundedText(p.SourceBuildID, 256) || !boundedText(p.Evidence, 256) {
		return invalidRequest()
	}
	return nil
}

func (p Pairing) Verified() bool { return p.SourceBuildID != "" && p.Evidence != "" }

// CoreProtocolVersion is the lifecycle HTTP protocol discriminator.
const CoreProtocolVersion = 1

// PersistenceState is the completion-writer activity snapshot consumed by the
// idle gate. Pending includes queued and executing writes.
type PersistenceState struct {
	Pending  int64 `json:"pending"`
	Degraded bool  `json:"degraded"`
}

// ActivityKind separates business data requests from state mutations.
type ActivityKind string

const (
	Data     ActivityKind = "data"
	Mutation ActivityKind = "mutation"
)

// Phase is the Core lifecycle phase exposed by the closed control surface.
type Phase string

const (
	PhaseRunning            Phase = "running"
	PhaseDraining           Phase = "draining"
	PhaseAwaitingActivation Phase = "awaiting_activation"
)

// Startup binds a candidate to its activation operation and launch identity.
type Startup struct {
	AwaitActivation   OperationID `json:"await_activation,omitempty"`
	LaunchFingerprint string      `json:"launch_fingerprint"`
}

// GateView is the identity-free in-memory gate projection. Gate.Snapshot
// returns this type; process/build identity is added only by CoreLifecycle.
type GateView struct {
	Phase                Phase        `json:"phase"`
	Ready                bool         `json:"ready"`
	ActiveRequests       int64        `json:"active_requests"`
	ActiveMutations      int64        `json:"active_mutations"`
	PendingCompletions   int64        `json:"pending_completions"`
	IdleMS               int64        `json:"idle_ms"`
	OperationID          *OperationID `json:"operation_id"`
	ActivatedOperationID *OperationID `json:"activated_operation_id"`
}

// StopIfIdleRequest is the bounded POST body for an idle maintenance stop.
type StopIfIdleRequest struct {
	OperationID       OperationID `json:"operation_id"`
	MinIdleSeconds    int64       `json:"min_idle_seconds"`
	LaunchFingerprint string      `json:"launch_fingerprint"`
}

// StopResult is the typed outcome of an idle-stop attempt.
type StopResult struct {
	State       string      `json:"state"`
	OperationID OperationID `json:"operation_id"`
}

const (
	StopStateSubmitted = "submitted"
	StopStateNotIdle   = "not_idle"
)

// ExitReceipt is the clean maintenance-exit proof. Manual modes never
// authorize automatic update or recovery.
type ExitReceipt struct {
	Version           int         `json:"version"`
	OperationID       OperationID `json:"operation_id"`
	Identity          Identity    `json:"identity"`
	Build             Build       `json:"build"`
	LaunchFingerprint string      `json:"launch_fingerprint"`
	Mode              string      `json:"mode"`
	Clean             bool        `json:"clean"`
}

const (
	ExitModeMaintenance   = "maintenance"
	ExitModeManualStop    = "manual_stop"
	ExitModeManualRestart = "manual_restart"
)

// CoreLifecycle is the flattened Core HTTP lifecycle projection. GateView is
// embedded so its phase/activity fields appear at the root.
type CoreLifecycle struct {
	Protocol          int             `json:"protocol"`
	Identity          Identity        `json:"identity"`
	Build             Build           `json:"build"`
	Formats           FormatSet       `json:"formats"`
	ControlContract   ControlContract `json:"control_contract"`
	LaunchFingerprint string          `json:"launch_fingerprint"`
	GateView
	Capabilities []string `json:"capabilities"`
}

func boundedText(value string, max int) bool {
	if value == "" || len(value) > max {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] == 0x7f {
			return false
		}
	}
	return true
}

func formatID(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '.' && c != '_' && c != '+' && c != '-' {
			return false
		}
	}
	return true
}

func sha256Hex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func commitHex(value string) bool {
	if len(value) != 40 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Payload is the closed tagged-union request payload.
type Payload interface{ payloadMethod() string }

type HelloPayload struct{}

func (*HelloPayload) payloadMethod() string { return MethodHello }

type StatusPayload struct{}

func (*StatusPayload) payloadMethod() string { return MethodStatus }

type PrepareCandidatePayload struct {
	SourceApp string `json:"source_app"`
}

func (*PrepareCandidatePayload) payloadMethod() string { return MethodPrepareCandidate }

type StartPayload struct {
	CandidateID string `json:"candidate_id"`
}

func (*StartPayload) payloadMethod() string { return MethodStart }

type StopPayload struct {
	ConfirmedInflight bool `json:"confirmed_inflight"`
}

func (*StopPayload) payloadMethod() string { return MethodStop }

// ForceStopPayload is the only force operation. It binds an escalation to an
// existing manual stop or manual restart source-stop request.
type ForceStopPayload struct {
	StopOperationID OperationID `json:"stop_operation_id"`
}

func (*ForceStopPayload) payloadMethod() string { return MethodForceStop }

type RestartNowPayload struct {
	CandidateID       string `json:"candidate_id"`
	ConfirmedInflight bool   `json:"confirmed_inflight"`
}

func (*RestartNowPayload) payloadMethod() string { return MethodRestartNow }

type ScheduleIdleRestartPayload struct {
	CandidateID        string       `json:"candidate_id"`
	ReplaceOperationID *OperationID `json:"replace_operation_id,omitempty"`
}

func (*ScheduleIdleRestartPayload) payloadMethod() string { return MethodScheduleIdleRestart }

type CancelIdleRestartPayload struct {
	OperationID OperationID `json:"operation_id"`
}

func (*CancelIdleRestartPayload) payloadMethod() string { return MethodCancelIdleRestart }

type SetAutoPolicyPayload struct {
	Enabled bool `json:"enabled"`
}

func (*SetAutoPolicyPayload) payloadMethod() string { return MethodSetAutoPolicy }

type HandoffManagerPayload struct {
	CandidateID string `json:"candidate_id"`
}

func (*HandoffManagerPayload) payloadMethod() string { return MethodHandoffManager }

type ConfigureTargetPayload struct {
	ConfigPath  string `json:"config_path"`
	StateDir    string `json:"state_dir"`
	Source      string `json:"source"`
	CandidateID string `json:"candidate_id"`
}

func (*ConfigureTargetPayload) payloadMethod() string { return MethodConfigureTarget }

type RunToolPayload struct {
	Kind        string `json:"kind"`
	CandidateID string `json:"candidate_id"`
}

func (*RunToolPayload) payloadMethod() string { return MethodRunTool }

// Request is one strict management IPC request frame.
type Request struct {
	V                int         `json:"v"`
	ID               OperationID `json:"id"`
	Method           string      `json:"method"`
	ExpectedRevision *Revision   `json:"expected_revision,omitempty"`
	ExpectedCore     *Identity   `json:"expected_core,omitempty"`
	Payload          Payload     `json:"payload"`
}

// Result is the closed success result union.
type Result interface{ resultKind() string }

type HelloResult struct {
	Kind         string     `json:"kind"`
	ManagerBuild Build      `json:"manager_build"`
	ManagerIPC   ManagerIPC `json:"manager_ipc"`
	Capabilities []string   `json:"capabilities"`
}

func (*HelloResult) resultKind() string { return ResultKindHello }

type StatusResult struct {
	Kind   string        `json:"kind"`
	Status ManagerStatus `json:"status"`
}

func (*StatusResult) resultKind() string { return ResultKindStatus }

// CommandAccepted acknowledges persisted intent. It is not evidence that a
// Core has exited or that a signal was delivered.
type CommandAccepted struct {
	Kind             string      `json:"kind"`
	OperationID      OperationID `json:"operation_id"`
	AcceptedRevision Revision    `json:"accepted_revision"`
}

func (*CommandAccepted) resultKind() string { return ResultKindAccepted }

// ReplyError carries the typed current status only for revision_conflict.
type ReplyError struct {
	Code          string         `json:"code"`
	CurrentStatus *ManagerStatus `json:"current_status,omitempty"`
}

// Reply is one strict management IPC response frame.
type Reply struct {
	V      int         `json:"v"`
	ID     OperationID `json:"id"`
	Result Result      `json:"result"`
	Error  *ReplyError `json:"error"`
}

// CoreStatus is the manager's observation of the actual Core. It never invents
// identity or build facts for an absent/unverified instance.
type CoreStatus struct {
	State    string    `json:"state"`
	Identity *Identity `json:"identity"`
	Build    *Build    `json:"build"`
}

type LaunchTarget struct {
	ConfigPath  string `json:"config_path"`
	StateDir    string `json:"state_dir"`
	Source      string `json:"source"`
	CandidateID string `json:"candidate_id"`
}

type CandidateStatus struct {
	CandidateID   string `json:"candidate_id"`
	Build         Build  `json:"build"`
	SourceBuildID string `json:"source_build_id"`
	State         string `json:"state"`
}

type JobStatus struct {
	OperationID OperationID `json:"operation_id"`
	Kind        string      `json:"kind"`
	State       string      `json:"state"`
	ResultCode  *string     `json:"result_code"`
}

type CommandReceipt struct {
	ID               OperationID `json:"id"`
	RequestDigest    string      `json:"request_digest"`
	AcceptedRevision Revision    `json:"accepted_revision"`
	State            string      `json:"state"`
	ResultCode       string      `json:"result_code"`
}

type AutoPolicy struct {
	Enabled bool `json:"enabled"`
}

// ForceAvailability is a strict union: eligible has no code; blocked carries
// one of the fixed reasons.
type ForceAvailability struct {
	Kind string `json:"kind"`
	Code string `json:"code,omitempty"`
}

type ManualStopStatus struct {
	OperationID   OperationID       `json:"operation_id"`
	Core          Identity          `json:"core"`
	StopElapsedMS *uint64           `json:"stop_elapsed_ms"`
	Force         ForceAvailability `json:"force"`
}

// ManagerStatus is the typed current arbitration view returned by status and by
// revision_conflict. It contains no token or arbitrary argv.
type ManagerStatus struct {
	Revision          Revision          `json:"revision"`
	ManagerBuild      Build             `json:"manager_build"`
	Core              CoreStatus        `json:"core"`
	LaunchTarget      *LaunchTarget     `json:"launch_target"`
	Candidate         *CandidateStatus  `json:"candidate"`
	Job               *JobStatus        `json:"job"`
	RecentCommands    []CommandReceipt  `json:"recent_commands"`
	AutoPolicy        AutoPolicy        `json:"auto_policy"`
	SkippedCandidates []string          `json:"skipped_candidates"`
	ManualStop        *ManualStopStatus `json:"manual_stop"`
}

var blockedForceCodes = map[string]bool{
	CodeCoreNotOwned:              true,
	CodeCoreStopUnverified:        true,
	CodeCoreForceEarly:            true,
	CodeCoreForceAlreadyRequested: true,
	CodeCoreIdentityUnverified:    true,
	CodeCoreIdentityMismatch:      true,
	CodeTransactionBusy:           true,
	CodeIO:                        true,
}

var validErrorCodes = map[string]bool{
	CodeInvalidRequest:            true,
	CodeRequestIDConflict:         true,
	CodeRevisionConflict:          true,
	CodeCoreIdentityUnverified:    true,
	CodeCoreIdentityMismatch:      true,
	CodeTransactionBusy:           true,
	CodeCoreStopNotCurrent:        true,
	CodeCoreNotOwned:              true,
	CodeCoreStopUnverified:        true,
	CodeCoreForceEarly:            true,
	CodeCoreForceAlreadyRequested: true,
	CodeIO:                        true,
	CodeUnsupported:               true,
}

func (s ManagerStatus) Validate() error {
	if s.ManagerBuild.Validate() != nil || s.Core.Validate() != nil || !boundedStrings(s.SkippedCandidates, 256) {
		return invalidRequest()
	}
	if s.LaunchTarget != nil && s.LaunchTarget.Validate() != nil {
		return invalidRequest()
	}
	if s.Candidate != nil && s.Candidate.Validate() != nil {
		return invalidRequest()
	}
	if s.Job != nil && s.Job.Validate() != nil {
		return invalidRequest()
	}
	for _, receipt := range s.RecentCommands {
		if receipt.Validate() != nil {
			return invalidRequest()
		}
	}
	if s.ManualStop != nil && s.ManualStop.Validate() != nil {
		return invalidRequest()
	}
	return nil
}

func (c CoreStatus) Validate() error {
	switch c.State {
	case CoreAbsent:
		if c.Identity != nil || c.Build != nil {
			return invalidRequest()
		}
	case CoreVerified:
		if c.Identity == nil || c.Identity.Validate() != nil || c.Build == nil || c.Build.Validate() != nil {
			return invalidRequest()
		}
	case CoreUnverified:
		if c.Build != nil || c.Identity != nil && c.Identity.Validate() != nil {
			return invalidRequest()
		}
	default:
		return invalidRequest()
	}
	return nil
}

func (l LaunchTarget) Validate() error {
	if !boundedText(l.ConfigPath, 4096) || !boundedText(l.StateDir, 4096) || !boundedText(l.Source, 256) || !boundedText(l.CandidateID, 256) {
		return invalidRequest()
	}
	return nil
}

func (c CandidateStatus) Validate() error {
	if !boundedText(c.CandidateID, 256) || c.Build.Validate() != nil || !boundedText(c.SourceBuildID, 256) {
		return invalidRequest()
	}
	if c.State != "prepared" && c.State != "verified" && c.State != "stale" {
		return invalidRequest()
	}
	return nil
}

func (j JobStatus) Validate() error {
	if _, err := ParseOperationID(string(j.OperationID)); err != nil || !formatID(j.Kind) {
		return invalidRequest()
	}
	switch j.State {
	case "waiting_idle", "stop_requested", "starting", "verifying", "completed", "failed", "restoring", "restored", "cancelled":
	default:
		return invalidRequest()
	}
	if j.ResultCode != nil && !formatID(*j.ResultCode) {
		return invalidRequest()
	}
	return nil
}

func (c CommandReceipt) Validate() error {
	if _, err := ParseOperationID(string(c.ID)); err != nil || !sha256Hex(c.RequestDigest) {
		return invalidRequest()
	}
	if c.State != CommandStateAccepted && c.State != CommandCompleted && c.State != CommandFailed {
		return invalidRequest()
	}
	if c.ResultCode != "" && !formatID(c.ResultCode) {
		return invalidRequest()
	}
	return nil
}

func (m ManualStopStatus) Validate() error {
	if _, err := ParseOperationID(string(m.OperationID)); err != nil || m.Core.Validate() != nil || m.Force.Validate() != nil {
		return invalidRequest()
	}
	return nil
}

func (f ForceAvailability) Validate() error {
	switch f.Kind {
	case ForceEligible:
		if f.Code != "" {
			return invalidRequest()
		}
	case ForceBlocked:
		if !blockedForceCodes[f.Code] {
			return invalidRequest()
		}
	default:
		return invalidRequest()
	}
	return nil
}

func (h HelloResult) Validate() error {
	if h.ManagerBuild.Validate() != nil || h.ManagerIPC.Validate() != nil || !validTextArray(h.Capabilities) {
		return invalidRequest()
	}
	return nil
}

func validTextArray(values []string) bool {
	for _, value := range values {
		if !formatID(value) {
			return false
		}
	}
	return true
}

func boundedStrings(values []string, max int) bool {
	for _, value := range values {
		if !boundedText(value, max) {
			return false
		}
	}
	return true
}
