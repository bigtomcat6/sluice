package supervisor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"sluice/internal/fixturecoord"
	"sluice/internal/jsonstrict"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

const (
	// JournalVersion is the original, still writable v1 durable manager journal
	// format. Ordinary Save never changes it.
	JournalVersion = 1
	// JournalVersionV2 adds the strict coordination execution/results fields.
	// Only MigrateV2 may cross the 1 -> 2 boundary.
	JournalVersionV2 = 2
	// ExitReceiptVersion is the only clean maintenance exit receipt version.
	ExitReceiptVersion = 1

	maxJournalBytes          int64 = 256 << 10
	maxRecentCommandReceipts       = 32
	maxSkippedCandidates           = 256
)

var (
	// ErrJournalInvalid reports structurally invalid or corrupt durable state.
	ErrJournalInvalid = errors.New("supervisor journal invalid")
	// ErrJournalUnsupported reports a journal format this manager cannot read.
	ErrJournalUnsupported = errors.New("supervisor journal unsupported")
	// ErrJournalIO reports a read or atomic publication failure.
	ErrJournalIO = errors.New("supervisor journal io")
	// ErrJournalUncertain reports a durable publication fence or an
	// unverifiable publication. The files are preserved and Load fails closed.
	ErrJournalUncertain = errors.New("supervisor journal uncertain")
	// ErrRevisionConflict reports an expected-revision compare failure.
	ErrRevisionConflict = errors.New("supervisor journal revision conflict")
	// ErrRevisionOverflow reports a canonical u64 revision overflow.
	ErrRevisionOverflow = errors.New("supervisor journal revision overflow")
	// ErrTargetChanged reports an attempted silent source/target replacement.
	ErrTargetChanged = errors.New("supervisor journal target changed")
)

// Journal is the durable operation intent. It contains no live Child, timer,
// monotonic origin, signal proof, token, credential or request content.
type Journal struct {
	Version           int                        `json:"version"`
	Revision          lifecycle.Revision         `json:"revision"`
	Job               *Job                       `json:"job"`
	LaunchTarget      *lifecycle.LaunchTarget    `json:"launch_target"`
	PreviousVersion   *TargetRecord              `json:"previous_version"`
	AutoPolicy        lifecycle.AutoPolicy       `json:"auto_policy"`
	SkippedCandidates []string                   `json:"skipped_candidates"`
	RecentCommands    []lifecycle.CommandReceipt `json:"recent_commands"`
	ManualStop        *ManualStop                `json:"manual_stop"`
	Execution         *ExecutionIntent           `json:"execution"`
	// Candidate is the most recently prepared private runtime version. It is
	// additive (optional) so journals written before Task 8 stay readable.
	Candidate *CandidateRecord `json:"candidate,omitempty"`
	// CoordinationResults is the v2 terminal-only result projection. It is a
	// subset of RecentCommands and is omitted entirely from v1 writes.
	CoordinationResults map[lifecycle.OperationID]lifecycle.CoordinationResult `json:"coordination_results,omitempty"`
}

// MarshalJSON keeps v1 byte-compatible with the old field set while always
// emitting the v2 results object (including the empty object) for v2.
func (j Journal) MarshalJSON() ([]byte, error) {
	wire := struct {
		Version             int                                                     `json:"version"`
		Revision            lifecycle.Revision                                      `json:"revision"`
		Job                 *Job                                                    `json:"job"`
		LaunchTarget        *lifecycle.LaunchTarget                                 `json:"launch_target"`
		PreviousVersion     *TargetRecord                                           `json:"previous_version"`
		AutoPolicy          lifecycle.AutoPolicy                                    `json:"auto_policy"`
		SkippedCandidates   []string                                                `json:"skipped_candidates"`
		RecentCommands      []lifecycle.CommandReceipt                              `json:"recent_commands"`
		ManualStop          *ManualStop                                             `json:"manual_stop"`
		Execution           *ExecutionIntent                                        `json:"execution"`
		Candidate           *CandidateRecord                                        `json:"candidate,omitempty"`
		CoordinationResults *map[lifecycle.OperationID]lifecycle.CoordinationResult `json:"coordination_results,omitempty"`
	}{
		Version:           j.Version,
		Revision:          j.Revision,
		Job:               j.Job,
		LaunchTarget:      j.LaunchTarget,
		PreviousVersion:   j.PreviousVersion,
		AutoPolicy:        j.AutoPolicy,
		SkippedCandidates: j.SkippedCandidates,
		RecentCommands:    j.RecentCommands,
		ManualStop:        j.ManualStop,
		Execution:         j.Execution,
		Candidate:         j.Candidate,
	}
	if j.Version == JournalVersionV2 {
		results := j.CoordinationResults
		if results == nil {
			results = map[lifecycle.OperationID]lifecycle.CoordinationResult{}
		}
		wire.CoordinationResults = &results
	}
	return json.Marshal(wire)
}

// CandidateRecord is the durable prepared-version projection. It contains no
// executable argv and never authorizes running a non-verified path.
type CandidateRecord struct {
	CandidateID   string              `json:"candidate_id"`
	Path          string              `json:"path"`
	ManifestPath  string              `json:"manifest_path"`
	Build         lifecycle.Build     `json:"build"`
	Formats       lifecycle.FormatSet `json:"formats"`
	SourceBuildID string              `json:"source_build_id"`
	Source        string              `json:"source"`
	AutoEligible  bool                `json:"auto_eligible"`
}

func (c CandidateRecord) Validate() error {
	if !boundedToken(c.CandidateID, 256) || c.CandidateID != c.Build.BuildID ||
		c.Build.Validate() != nil || c.Formats.Validate() != nil ||
		!boundedToken(c.SourceBuildID, 256) || !boundedToken(c.Source, 4096) ||
		!absolutePath(c.Path) || !absolutePath(c.ManifestPath) ||
		!platform.IsCoreExecutableName(filepath.Base(c.Path)) || filepath.Base(c.ManifestPath) != platform.RuntimeManifestName ||
		filepath.Dir(c.Path) != filepath.Dir(c.ManifestPath) ||
		filepath.Base(filepath.Dir(c.Path)) != c.Build.BuildID {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	return nil
}

// SourceRecord is the exact, immutable source instance captured before a job.
type SourceRecord struct {
	Identity          lifecycle.Identity `json:"identity"`
	Build             lifecycle.Build    `json:"build"`
	LaunchFingerprint string             `json:"launch_fingerprint"`
	Path              string             `json:"path,omitempty"`
	ManifestPath      string             `json:"manifest_path,omitempty"`
	ConfigPath        string             `json:"config_path"`
	StateDir          string             `json:"state_dir"`
	// ConfigSHA256 freezes the startup configuration content captured for this
	// reservation. It is optional for journals written before Task 8 and never
	// hashes business database content.
	ConfigSHA256 string `json:"config_sha256,omitempty"`
}

// TargetRecord is an immutable private runtime version and its captured launch
// identity. Activation state lives on Job, never on this record.
type TargetRecord struct {
	CandidateID       string              `json:"candidate_id"`
	Path              string              `json:"path"`
	ManifestPath      string              `json:"manifest_path"`
	Build             lifecycle.Build     `json:"build"`
	Formats           lifecycle.FormatSet `json:"formats"`
	SourceBuildID     string              `json:"source_build_id"`
	Source            string              `json:"source"`
	AutoEligible      bool                `json:"auto_eligible"`
	LaunchFingerprint string              `json:"launch_fingerprint"`
}

// ActivationBoundary records whether the candidate crossed the irreversible
// activation boundary. An activated target is never automatically downgraded.
type ActivationBoundary struct {
	Reached     bool                   `json:"reached"`
	OperationID *lifecycle.OperationID `json:"operation_id"`
}

// Job is the single automatic update transaction.
type Job struct {
	OperationID             lifecycle.OperationID `json:"operation_id"`
	Kind                    string                `json:"kind"`
	State                   State                 `json:"state"`
	Source                  SourceRecord          `json:"source"`
	Target                  TargetRecord          `json:"target"`
	TargetIdentity          *lifecycle.Identity   `json:"target_identity"`
	TargetLaunchFingerprint string                `json:"target_launch_fingerprint"`
	Activation              ActivationBoundary    `json:"activation"`
	// ActivationAttempted is persisted before the activation effect. A nil
	// marker on a loaded legacy verifying job means the activation outcome is
	// unknown; only an explicit false proves activation was never attempted.
	ActivationAttempted *bool `json:"activation_attempted,omitempty"`
	RestoreAttempted    bool  `json:"restore_attempted"`
	// RestoreLaunchAttempted is persisted before the one automatic restore
	// launch. A reopened manager treats an absent (legacy) or true attempt
	// without a recorded identity as an unknown outcome and never replays the
	// launch. Only an explicit false proves the restore was not started.
	RestoreLaunchAttempted   *bool               `json:"restore_launch_attempted,omitempty"`
	RestoreIdentity          *lifecycle.Identity `json:"restore_identity,omitempty"`
	RestoreLaunchFingerprint string              `json:"restore_launch_fingerprint,omitempty"`
	ResultCode               string              `json:"result_code,omitempty"`
}

// ForceAttempt is the private marker independent of the bounded recent-command
// table. NotSent may become true only for a terminal pre-signal failure.
type ForceAttempt struct {
	Receipt lifecycle.CommandReceipt `json:"receipt"`
	NotSent bool                     `json:"not_sent"`
}

// ManualStop is the current manual stop or manual restart source-stop ownership
// record. It contains no live Child, elapsed time or signal success proof.
type ManualStop struct {
	OperationID    lifecycle.OperationID    `json:"operation_id"`
	Kind           string                   `json:"kind"`
	Core           lifecycle.Identity       `json:"core"`
	ConfigPath     string                   `json:"config_path"`
	StateDir       string                   `json:"state_dir"`
	Command        lifecycle.CommandReceipt `json:"command"`
	ForceAttempt   *ForceAttempt            `json:"force_attempt"`
	RestartAborted bool                     `json:"restart_aborted"`
	Recovered      bool                     `json:"recovered"`
}

// ExecutionIntent is the single bounded external-work reservation. It is
// persisted with its accepted receipt in one revision and never contains an
// arbitrary argv, token, secret or request body.
type ExecutionIntent struct {
	OperationID   lifecycle.OperationID `json:"operation_id"`
	Kind          string                `json:"kind"`
	ToolKind      string                `json:"tool_kind,omitempty"`
	RequestDigest string                `json:"request_digest"`
	CandidateID   string                `json:"candidate_id,omitempty"`
	ConfigPath    string                `json:"config_path,omitempty"`
	StateDir      string                `json:"state_dir,omitempty"`
	// SourceApp is the exact App bundle captured for a prepare_candidate
	// reservation. It is never a general executable path.
	SourceApp string `json:"source_app,omitempty"`
	Unknown   bool   `json:"unknown"`
	// Coordination is the v2-only strict extension. It is absent for every old
	// execution kind and never labels a second reservation.
	Coordination *CoordinationIntent `json:"coordination,omitempty"`
}

// JournalFence is the private durable publication marker. Its presence means
// the journal file may not be authoritative.
type JournalFence struct {
	Version  int                `json:"version"`
	Expected lifecycle.Revision `json:"expected"`
	Next     lifecycle.Revision `json:"next"`
}

// JournalStore owns one private manager-state.json path. Save is a durable
// compare-and-swap; Load never creates or rewrites the file.
type JournalStore struct {
	mu             sync.Mutex
	path           string
	fixtureHook    func(context.Context, fixturecoord.CheckpointFact) error // test-only, receives the exact checkpoint context
	fixtureAborted atomic.Bool
	fixtureReplies sync.Map
}

// NewJournalStore validates the path shape without touching the filesystem.
func NewJournalStore(path string) (*JournalStore, error) {
	if path == "" || !filepath.IsAbs(path) || filepath.Base(path) != platform.ManagerStateName {
		return nil, fmt.Errorf("%w", ErrJournalInvalid)
	}
	return &JournalStore{path: filepath.Clean(path)}, nil
}

// Load reads and strictly validates the journal. A missing file is the zero
// revision, but an unreadable or invalid existing file is preserved and failed
// closed; it is never replaced by a fresh state.
func (s *JournalStore) Load() (Journal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, _, _, err := s.loadLocked()
	return current, err
}

// Save durably publishes next only after expected matches the current revision
// and every structural and monotonicity check passes. The file, its directory
// and the rename are synchronously committed. On failure the previous bytes are
// restored or retained, so a caller must not acknowledge or execute effects.
func (s *JournalStore) Save(expected lifecycle.Revision, next Journal) error {
	return s.saveContext(context.Background(), expected, next)
}
func (s *JournalStore) saveContext(ctx context.Context, expected lifecycle.Revision, next Journal) error {
	ctx, cancel := s.fixtureContext(ctx)
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fixtureFence(); err != nil {
		return err
	}

	current, oldRaw, exists, err := s.loadLocked()
	if err != nil {
		return err
	}
	if current.Revision != expected {
		return fmt.Errorf("%w", ErrRevisionConflict)
	}
	if uint64(expected) == math.MaxUint64 {
		return fmt.Errorf("%w", ErrRevisionOverflow)
	}
	if next.Revision != expected+1 {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if next.Version != current.Version {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	normalizeJournal(&next)
	if err := next.Validate(); err != nil {
		return err
	}
	if exists {
		if err := validatePersistedTransition(current, next); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(next)
	if err != nil || int64(len(raw)) > maxJournalBytes {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if err := s.publishContext(ctx, raw, oldRaw, exists, expected, next.Revision, next); err != nil {
		return err
	}
	return nil
}

func (s *JournalStore) loadLocked() (Journal, []byte, bool, error) {
	for _, marker := range []string{s.recoveryPath(), s.fencePath()} {
		if _, err := os.Lstat(marker); err == nil {
			return Journal{}, nil, false, fmt.Errorf("%w", ErrJournalUncertain)
		} else if !errors.Is(err, os.ErrNotExist) {
			return Journal{}, nil, false, fmt.Errorf("%w", ErrJournalIO)
		}
	}
	raw, err := platform.ReadPrivateFile(s.path, maxJournalBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return emptyJournal(), nil, false, nil
		}
		return Journal{}, nil, false, fmt.Errorf("%w", ErrJournalIO)
	}
	journal, err := decodeJournal(raw)
	if err != nil {
		return Journal{}, raw, true, err
	}
	return journal, raw, true, nil
}

func emptyJournal() Journal {
	return Journal{
		Version:           JournalVersion,
		Revision:          0,
		AutoPolicy:        lifecycle.AutoPolicy{},
		SkippedCandidates: []string{},
		RecentCommands:    []lifecycle.CommandReceipt{},
	}
}

func decodeJournal(raw []byte) (Journal, error) {
	if len(raw) == 0 || !json.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return Journal{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	var head struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return Journal{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	if head.Version != JournalVersion && head.Version != JournalVersionV2 {
		if head.Version == 0 {
			return Journal{}, fmt.Errorf("%w", ErrJournalInvalid)
		}
		return Journal{}, fmt.Errorf("%w", ErrJournalUnsupported)
	}
	envelope, err := decodeJournalEnvelope(raw)
	if err != nil {
		return Journal{}, err
	}
	if !rawPresent(envelope.Version) || !rawPresent(envelope.Revision) ||
		!rawPresent(envelope.Job) || !rawPresent(envelope.LaunchTarget) ||
		!rawPresent(envelope.PreviousVersion) || !rawPresent(envelope.AutoPolicy) ||
		!rawPresent(envelope.SkippedCandidates) || !rawPresent(envelope.RecentCommands) ||
		!rawPresent(envelope.ManualStop) || !rawPresent(envelope.Execution) {
		return Journal{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	if isJSONNull(envelope.Revision) || isJSONNull(envelope.AutoPolicy) ||
		isJSONNull(envelope.SkippedCandidates) || isJSONNull(envelope.RecentCommands) {
		return Journal{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	if !isJSONObject(envelope.AutoPolicy) || !isJSONArray(envelope.SkippedCandidates) ||
		!isJSONArray(envelope.RecentCommands) {
		return Journal{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	if head.Version == JournalVersionV2 {
		if !rawPresent(envelope.CoordinationResults) || !isJSONObject(envelope.CoordinationResults) {
			return Journal{}, fmt.Errorf("%w", ErrJournalInvalid)
		}
	} else if rawPresent(envelope.CoordinationResults) {
		return Journal{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	for _, optional := range []json.RawMessage{envelope.Job, envelope.LaunchTarget, envelope.PreviousVersion, envelope.ManualStop, envelope.Execution} {
		if !isJSONNull(optional) && !isJSONObject(optional) {
			return Journal{}, fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	var policy struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal(envelope.AutoPolicy, &policy); err != nil || policy.Enabled == nil {
		return Journal{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	if err := validateNestedJournalSchema(envelope, head.Version); err != nil {
		return Journal{}, err
	}

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var journal Journal
	if err := decoder.Decode(&journal); err != nil {
		return Journal{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Journal{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	normalizeJournal(&journal)
	if err := journal.Validate(); err != nil {
		return Journal{}, err
	}
	return journal, nil
}

type journalEnvelope struct {
	Version             json.RawMessage `json:"version"`
	Revision            json.RawMessage `json:"revision"`
	Job                 json.RawMessage `json:"job"`
	LaunchTarget        json.RawMessage `json:"launch_target"`
	PreviousVersion     json.RawMessage `json:"previous_version"`
	AutoPolicy          json.RawMessage `json:"auto_policy"`
	SkippedCandidates   json.RawMessage `json:"skipped_candidates"`
	RecentCommands      json.RawMessage `json:"recent_commands"`
	ManualStop          json.RawMessage `json:"manual_stop"`
	Execution           json.RawMessage `json:"execution"`
	Candidate           json.RawMessage `json:"candidate"`
	CoordinationResults json.RawMessage `json:"coordination_results"`
}

func decodeJournalEnvelope(raw []byte) (journalEnvelope, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var envelope journalEnvelope
	if err := decoder.Decode(&envelope); err != nil {
		return journalEnvelope{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return journalEnvelope{}, fmt.Errorf("%w", ErrJournalInvalid)
	}
	return envelope, nil
}

func rawPresent(raw json.RawMessage) bool { return len(raw) != 0 }

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func isJSONObject(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 1 && raw[0] == '{' && raw[len(raw)-1] == '}'
}

func isJSONBool(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return bytes.Equal(raw, []byte("true")) || bytes.Equal(raw, []byte("false"))
}

func isJSONArray(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 1 && raw[0] == '[' && raw[len(raw)-1] == ']'
}

type commandPresence struct {
	ID               json.RawMessage `json:"id"`
	RequestDigest    json.RawMessage `json:"request_digest"`
	AcceptedRevision json.RawMessage `json:"accepted_revision"`
	State            json.RawMessage `json:"state"`
	ResultCode       json.RawMessage `json:"result_code"`
}

type forceAttemptPresence struct {
	Receipt json.RawMessage `json:"receipt"`
	NotSent json.RawMessage `json:"not_sent"`
}

type executionPresence struct {
	OperationID   json.RawMessage `json:"operation_id"`
	Kind          json.RawMessage `json:"kind"`
	ToolKind      json.RawMessage `json:"tool_kind"`
	RequestDigest json.RawMessage `json:"request_digest"`
	CandidateID   json.RawMessage `json:"candidate_id"`
	Unknown       json.RawMessage `json:"unknown"`
	ConfigPath    json.RawMessage `json:"config_path"`
	StateDir      json.RawMessage `json:"state_dir"`
	SourceApp     json.RawMessage `json:"source_app"`
	Coordination  json.RawMessage `json:"coordination"`
}

type manualStopPresence struct {
	OperationID    json.RawMessage `json:"operation_id"`
	Kind           json.RawMessage `json:"kind"`
	Core           json.RawMessage `json:"core"`
	ConfigPath     json.RawMessage `json:"config_path"`
	StateDir       json.RawMessage `json:"state_dir"`
	Command        json.RawMessage `json:"command"`
	ForceAttempt   json.RawMessage `json:"force_attempt"`
	RestartAborted json.RawMessage `json:"restart_aborted"`
	Recovered      json.RawMessage `json:"recovered"`
}

type activationPresence struct {
	Reached     json.RawMessage `json:"reached"`
	OperationID json.RawMessage `json:"operation_id"`
}

type sourcePresence struct {
	Identity          json.RawMessage `json:"identity"`
	Build             json.RawMessage `json:"build"`
	LaunchFingerprint json.RawMessage `json:"launch_fingerprint"`
	Path              json.RawMessage `json:"path"`
	ManifestPath      json.RawMessage `json:"manifest_path"`
	ConfigPath        json.RawMessage `json:"config_path"`
	StateDir          json.RawMessage `json:"state_dir"`
	ConfigSHA256      json.RawMessage `json:"config_sha256"`
}

type targetPresence struct {
	CandidateID       json.RawMessage `json:"candidate_id"`
	Path              json.RawMessage `json:"path"`
	ManifestPath      json.RawMessage `json:"manifest_path"`
	Build             json.RawMessage `json:"build"`
	Formats           json.RawMessage `json:"formats"`
	SourceBuildID     json.RawMessage `json:"source_build_id"`
	Source            json.RawMessage `json:"source"`
	AutoEligible      json.RawMessage `json:"auto_eligible"`
	LaunchFingerprint json.RawMessage `json:"launch_fingerprint"`
}

type jobPresence struct {
	OperationID              json.RawMessage `json:"operation_id"`
	Kind                     json.RawMessage `json:"kind"`
	State                    json.RawMessage `json:"state"`
	Source                   json.RawMessage `json:"source"`
	Target                   json.RawMessage `json:"target"`
	TargetIdentity           json.RawMessage `json:"target_identity"`
	TargetLaunchFingerprint  json.RawMessage `json:"target_launch_fingerprint"`
	Activation               json.RawMessage `json:"activation"`
	ActivationAttempted      json.RawMessage `json:"activation_attempted"`
	RestoreAttempted         json.RawMessage `json:"restore_attempted"`
	RestoreLaunchAttempted   json.RawMessage `json:"restore_launch_attempted"`
	RestoreIdentity          json.RawMessage `json:"restore_identity"`
	RestoreLaunchFingerprint json.RawMessage `json:"restore_launch_fingerprint"`
	ResultCode               json.RawMessage `json:"result_code"`
}

type launchTargetPresence struct {
	ConfigPath  json.RawMessage `json:"config_path"`
	StateDir    json.RawMessage `json:"state_dir"`
	Source      json.RawMessage `json:"source"`
	CandidateID json.RawMessage `json:"candidate_id"`
}

func validateNestedJournalSchema(envelope journalEnvelope, version int) error {
	if !isJSONNull(envelope.Job) {
		var job jobPresence
		if err := decodePresence(envelope.Job, &job); err != nil {
			return err
		}
		required := []json.RawMessage{job.OperationID, job.Kind, job.State, job.Source, job.Target, job.TargetLaunchFingerprint, job.Activation, job.RestoreAttempted}
		if !allPresentNonNull(required) || !rawPresent(job.TargetIdentity) || !isJSONObject(job.Source) || !isJSONObject(job.Target) ||
			!isJSONObject(job.Activation) || job.ResultCode != nil && isJSONNull(job.ResultCode) ||
			job.RestoreLaunchFingerprint != nil && !isJSONString(job.RestoreLaunchFingerprint) ||
			job.ActivationAttempted != nil && !isJSONBool(job.ActivationAttempted) ||
			job.RestoreLaunchAttempted != nil && !isJSONBool(job.RestoreLaunchAttempted) ||
			job.RestoreIdentity != nil && !isJSONNull(job.RestoreIdentity) && !isJSONObject(job.RestoreIdentity) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if !isJSONNull(job.TargetIdentity) && !isJSONObject(job.TargetIdentity) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		var source sourcePresence
		if err := decodePresence(job.Source, &source); err != nil {
			return err
		}
		if !allPresentNonNull([]json.RawMessage{source.Identity, source.Build, source.LaunchFingerprint, source.ConfigPath, source.StateDir}) ||
			!optionalString(source.Path) || !optionalString(source.ManifestPath) || !optionalString(source.ConfigSHA256) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if err := validateTargetPresence(job.Target); err != nil {
			return err
		}
		var activation activationPresence
		if err := decodePresence(job.Activation, &activation); err != nil {
			return err
		}
		if !rawPresent(activation.Reached) || isJSONNull(activation.Reached) || !rawPresent(activation.OperationID) ||
			(!isJSONNull(activation.OperationID) && !isJSONString(activation.OperationID)) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	if !isJSONNull(envelope.LaunchTarget) {
		var launch launchTargetPresence
		if err := decodePresence(envelope.LaunchTarget, &launch); err != nil {
			return err
		}
		if !allPresentNonNull([]json.RawMessage{launch.ConfigPath, launch.StateDir, launch.Source, launch.CandidateID}) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	if !isJSONNull(envelope.PreviousVersion) {
		if err := validateTargetPresence(envelope.PreviousVersion); err != nil {
			return err
		}
	}
	if !isJSONNull(envelope.ManualStop) {
		var manual manualStopPresence
		if err := decodePresence(envelope.ManualStop, &manual); err != nil {
			return err
		}
		if !allPresentNonNull([]json.RawMessage{manual.OperationID, manual.Kind, manual.Core, manual.ConfigPath, manual.StateDir, manual.Command, manual.RestartAborted, manual.Recovered}) ||
			!rawPresent(manual.ForceAttempt) ||
			!isJSONObject(manual.Command) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if err := requireCommandPresence(manual.Command); err != nil {
			return err
		}
		if !isJSONNull(manual.ForceAttempt) {
			if !isJSONObject(manual.ForceAttempt) {
				return fmt.Errorf("%w", ErrJournalInvalid)
			}
			var force forceAttemptPresence
			if err := decodePresence(manual.ForceAttempt, &force); err != nil {
				return err
			}
			if !allPresentNonNull([]json.RawMessage{force.Receipt, force.NotSent}) || !isJSONObject(force.Receipt) {
				return fmt.Errorf("%w", ErrJournalInvalid)
			}
			if err := requireCommandPresence(force.Receipt); err != nil {
				return err
			}
		}
	}
	if rawPresent(envelope.Candidate) && !isJSONNull(envelope.Candidate) {
		if !isJSONObject(envelope.Candidate) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		var candidate struct {
			CandidateID   json.RawMessage `json:"candidate_id"`
			Path          json.RawMessage `json:"path"`
			ManifestPath  json.RawMessage `json:"manifest_path"`
			Build         json.RawMessage `json:"build"`
			Formats       json.RawMessage `json:"formats"`
			SourceBuildID json.RawMessage `json:"source_build_id"`
			Source        json.RawMessage `json:"source"`
			AutoEligible  json.RawMessage `json:"auto_eligible"`
		}
		if err := decodePresence(envelope.Candidate, &candidate); err != nil {
			return err
		}
		if !allPresentNonNull([]json.RawMessage{candidate.CandidateID, candidate.Path, candidate.ManifestPath,
			candidate.Build, candidate.Formats, candidate.SourceBuildID, candidate.Source, candidate.AutoEligible}) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	if !isJSONNull(envelope.Execution) {
		var execution executionPresence
		if err := decodePresence(envelope.Execution, &execution); err != nil {
			return err
		}
		if !allPresentNonNull([]json.RawMessage{execution.OperationID, execution.Kind, execution.RequestDigest, execution.Unknown}) ||
			!optionalString(execution.ToolKind) || !optionalString(execution.CandidateID) ||
			!optionalString(execution.ConfigPath) || !optionalString(execution.StateDir) ||
			!optionalString(execution.SourceApp) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if version == JournalVersionV2 {
			if rawPresent(execution.Coordination) {
				if err := validateCoordinationPresence(execution.Coordination); err != nil {
					return err
				}
			}
		} else if rawPresent(execution.Coordination) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	if version == JournalVersionV2 {
		var results map[string]json.RawMessage
		if err := json.Unmarshal(envelope.CoordinationResults, &results); err != nil {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		for id, result := range results {
			if _, err := lifecycle.ParseOperationID(id); err != nil || !isJSONObject(result) {
				return fmt.Errorf("%w", ErrJournalInvalid)
			}
		}
	}
	var commands []json.RawMessage
	if err := json.Unmarshal(envelope.RecentCommands, &commands); err != nil {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	for _, command := range commands {
		if !isJSONObject(command) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if err := requireCommandPresence(command); err != nil {
			return err
		}
	}
	return nil
}

func validateCoordinationPresence(raw json.RawMessage) error {
	if _, err := decodeCoordinationIntent(raw); err != nil {
		return err
	}
	return nil
}

func validateTargetPresence(raw json.RawMessage) error {
	if !isJSONObject(raw) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	var target targetPresence
	if err := decodePresence(raw, &target); err != nil {
		return err
	}
	required := []json.RawMessage{target.CandidateID, target.Path, target.ManifestPath, target.Build, target.Formats, target.SourceBuildID, target.Source, target.AutoEligible, target.LaunchFingerprint}
	if !allPresentNonNull(required) || !isJSONObject(target.Build) || !isJSONObject(target.Formats) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	return nil
}

func requireCommandPresence(raw json.RawMessage) error {
	var command commandPresence
	if err := decodePresence(raw, &command); err != nil {
		return err
	}
	if !allPresentNonNull([]json.RawMessage{command.ID, command.RequestDigest, command.AcceptedRevision, command.State, command.ResultCode}) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	return nil
}

func decodePresence(raw json.RawMessage, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	return nil
}

func allPresentNonNull(values []json.RawMessage) bool {
	for _, value := range values {
		if !rawPresent(value) || isJSONNull(value) {
			return false
		}
	}
	return true
}

func optionalString(raw json.RawMessage) bool {
	if !rawPresent(raw) {
		return true
	}
	return !isJSONNull(raw) && isJSONString(raw)
}

func isJSONString(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"'
}

func boolPointer(value bool) *bool { return &value }

func boolValue(value *bool) bool { return value != nil && *value }

func normalizeJournal(journal *Journal) {
	if journal.SkippedCandidates == nil {
		journal.SkippedCandidates = []string{}
	}
	if journal.RecentCommands == nil {
		journal.RecentCommands = []lifecycle.CommandReceipt{}
	}
	if journal.Version == JournalVersionV2 {
		if journal.CoordinationResults == nil {
			journal.CoordinationResults = map[lifecycle.OperationID]lifecycle.CoordinationResult{}
		}
	} else if len(journal.CoordinationResults) == 0 {
		journal.CoordinationResults = nil
	}
}

// Validate checks every durable structural invariant without touching disk.
func (j Journal) Validate() error {
	if j.Version != JournalVersion && j.Version != JournalVersionV2 {
		if j.Version == 0 {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		return fmt.Errorf("%w", ErrJournalUnsupported)
	}
	if len(j.SkippedCandidates) > maxSkippedCandidates || len(j.RecentCommands) > maxRecentCommandReceipts ||
		len(j.CoordinationResults) > maxRecentCommandReceipts {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if j.Version == JournalVersion {
		if len(j.CoordinationResults) != 0 {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if j.Execution != nil && j.Execution.Coordination != nil {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	for _, candidate := range j.SkippedCandidates {
		if !boundedToken(candidate, 256) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	seenReceipts := make(map[lifecycle.OperationID]string, len(j.RecentCommands))
	receiptsByID := make(map[lifecycle.OperationID]lifecycle.CommandReceipt, len(j.RecentCommands))
	for _, receipt := range j.RecentCommands {
		if receipt.Validate() != nil {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if digest, ok := seenReceipts[receipt.ID]; ok {
			if digest != receipt.RequestDigest {
				return fmt.Errorf("%w", ErrJournalInvalid)
			}
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		seenReceipts[receipt.ID] = receipt.RequestDigest
		receiptsByID[receipt.ID] = receipt
	}
	if j.LaunchTarget != nil && j.LaunchTarget.Validate() != nil {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if j.PreviousVersion != nil && j.PreviousVersion.Validate() != nil {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if j.Job != nil && j.Job.RestoreLaunchFingerprint != "" &&
		(j.PreviousVersion == nil || j.PreviousVersion.LaunchFingerprint != j.Job.RestoreLaunchFingerprint) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if j.Job != nil {
		if err := j.Job.Validate(); err != nil {
			return err
		}
	}
	if j.ManualStop != nil {
		if err := j.ManualStop.Validate(); err != nil {
			return err
		}
	}
	if j.Execution != nil {
		if err := j.Execution.Validate(); err != nil {
			return err
		}
	}
	if j.Candidate != nil {
		if err := j.Candidate.Validate(); err != nil {
			return err
		}
	}
	if j.Execution != nil && j.Execution.Coordination != nil {
		receipt, ok := receiptsByID[j.Execution.OperationID]
		if !ok || receipt.State != lifecycle.CommandStateAccepted ||
			receipt.RequestDigest != j.Execution.RequestDigest ||
			receipt.AcceptedRevision != j.Execution.Coordination.AcceptedRevision {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if _, terminal := j.CoordinationResults[j.Execution.OperationID]; terminal {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	for id, result := range j.CoordinationResults {
		if _, err := lifecycle.ParseOperationID(id.String()); err != nil || result.Validate() != nil {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if custom, ok := result.Binding.(*lifecycle.CustomOperationBinding); ok {
			if custom == nil || custom.SnapshotRef != id {
				return fmt.Errorf("%w", ErrJournalInvalid)
			}
		}
		receipt, ok := receiptsByID[id]
		if !ok || result.CompletedRevision == nil ||
			receipt.RequestDigest != result.RequestDigest ||
			receipt.AcceptedRevision != result.AcceptedRevision ||
			receipt.State != coordinationReceiptState(result.State) ||
			receipt.ResultCode != result.ResultCode ||
			*result.CompletedRevision <= result.AcceptedRevision {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	return nil
}

func (e ExecutionIntent) Validate() error {
	if _, err := lifecycle.ParseOperationID(e.OperationID.String()); err != nil {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if e.Kind == lifecycle.MethodRegisterCustom || e.Kind == lifecycle.MethodHandoffManagerV2 {
		if e.Coordination == nil || e.ToolKind != "" || e.CandidateID != "" ||
			e.ConfigPath != "" || e.StateDir != "" || e.SourceApp != "" || e.Unknown ||
			!sha256Digest(e.RequestDigest) || e.Coordination.Validate(e.Kind) != nil {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if custom, ok := e.Coordination.Binding.(*lifecycle.CustomOperationBinding); ok &&
			(custom == nil || custom.SnapshotRef != e.OperationID) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if e.Coordination.ClaimID != nil && *e.Coordination.ClaimID == e.OperationID {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		return nil
	}
	if e.Coordination != nil {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	switch e.Kind {
	case lifecycle.MethodRunTool:
		if e.ToolKind != "init" && e.ToolKind != "migrate" {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	case lifecycle.MethodStart, lifecycle.MethodRestartNow, lifecycle.MethodHandoffManager:
		if e.ToolKind != "" {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	case lifecycle.MethodPrepareCandidate:
		if e.ToolKind != "" || e.CandidateID != "" || e.ConfigPath != "" || e.StateDir != "" || !absolutePath(e.SourceApp) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	default:
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if !sha256Digest(e.RequestDigest) || (e.CandidateID != "" && !boundedToken(e.CandidateID, 256)) ||
		(e.CandidateID == "" && e.Kind != lifecycle.MethodRestartNow && e.Kind != lifecycle.MethodPrepareCandidate) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if e.Kind != lifecycle.MethodPrepareCandidate && e.SourceApp != "" {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if (e.ConfigPath == "") != (e.StateDir == "") {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if e.ConfigPath != "" && (!absolutePath(e.ConfigPath) || !absolutePath(e.StateDir)) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if e.Kind == lifecycle.MethodHandoffManager && e.ConfigPath != "" {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	return nil
}

func (s SourceRecord) Validate() error {
	if s.Identity.Validate() != nil || s.Build.Validate() != nil ||
		!boundedToken(s.LaunchFingerprint, 256) ||
		!absolutePath(s.ConfigPath) || !absolutePath(s.StateDir) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if (s.Path == "") != (s.ManifestPath == "") {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if s.Path != "" && (!absolutePath(s.Path) || !platform.IsCoreExecutableName(filepath.Base(s.Path))) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if s.ManifestPath != "" && (!absolutePath(s.ManifestPath) || filepath.Base(s.ManifestPath) != platform.RuntimeManifestName) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if s.ConfigSHA256 != "" && !sha256Digest(s.ConfigSHA256) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	return nil
}

func (t TargetRecord) Validate() error {
	if !boundedToken(t.CandidateID, 256) || t.Build.Validate() != nil || t.Formats.Validate() != nil ||
		!boundedToken(t.SourceBuildID, 256) || !boundedToken(t.Source, 4096) ||
		!boundedToken(t.LaunchFingerprint, 256) ||
		!absolutePath(t.Path) || !absolutePath(t.ManifestPath) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if !platform.IsCoreExecutableName(filepath.Base(t.Path)) || filepath.Base(t.ManifestPath) != platform.RuntimeManifestName {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if filepath.Dir(t.Path) != filepath.Dir(t.ManifestPath) || filepath.Base(filepath.Dir(t.Path)) != t.Build.BuildID {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if t.CandidateID != t.Build.BuildID {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if !t.AutoEligible && !strings.HasPrefix(t.Build.BuildID, "custom-") {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	return nil
}

func (j Job) Validate() error {
	if _, err := lifecycle.ParseOperationID(j.OperationID.String()); err != nil || j.Kind != JobKindIdleRestart {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if !validState(j.State) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if j.Source.Validate() != nil || j.Target.Validate() != nil {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if j.ResultCode != "" && !boundedToken(j.ResultCode, 128) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if j.TargetIdentity != nil && j.TargetIdentity.Validate() != nil {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if j.TargetLaunchFingerprint != "" && !boundedToken(j.TargetLaunchFingerprint, 256) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if (j.TargetIdentity == nil) != (j.TargetLaunchFingerprint == "") {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if j.TargetLaunchFingerprint != "" && j.TargetLaunchFingerprint != j.Target.LaunchFingerprint {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if (j.RestoreIdentity == nil) != (j.RestoreLaunchFingerprint == "") {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if j.ActivationAttempted != nil && *j.ActivationAttempted {
		switch j.State {
		case StateVerifying, StateCompleted:
		default:
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	if j.Activation.Reached && j.ActivationAttempted != nil && !*j.ActivationAttempted {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if j.RestoreIdentity != nil {
		if j.RestoreIdentity.Validate() != nil || !boolValue(j.RestoreLaunchAttempted) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	if j.RestoreLaunchAttempted != nil {
		switch j.State {
		case StateRestoring, StateRestored, StateFailed:
		default:
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if !*j.RestoreLaunchAttempted && j.RestoreIdentity != nil {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	if j.Activation.Reached {
		if j.Activation.OperationID == nil ||
			*j.Activation.OperationID != j.OperationID {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if _, err := lifecycle.ParseOperationID(j.Activation.OperationID.String()); err != nil {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if j.State != StateCompleted {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	} else if j.Activation.OperationID != nil {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	switch j.State {
	case StateCompleted:
		if !j.Activation.Reached || j.TargetIdentity == nil || j.TargetLaunchFingerprint == "" || j.RestoreAttempted {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	case StateRestoring, StateRestored:
		if !j.RestoreAttempted || j.Activation.Reached {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	case StateStarting:
		if j.Activation.Reached {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	case StateVerifying:
		if j.Activation.Reached || j.TargetIdentity == nil || j.TargetLaunchFingerprint == "" {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	case StateWaitingIdle, StateStopRequested:
		if j.Activation.Reached || j.TargetIdentity != nil || j.TargetLaunchFingerprint != "" {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	case StateFailed, StateCancelled:
		if j.Activation.Reached {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	default:
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	return nil
}

func (m ManualStop) Validate() error {
	if _, err := lifecycle.ParseOperationID(m.OperationID.String()); err != nil {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if m.Kind != lifecycle.MethodStop && m.Kind != lifecycle.MethodRestartNow {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if m.Core.Validate() != nil || !absolutePath(m.ConfigPath) || !absolutePath(m.StateDir) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if m.Command.Validate() != nil || m.Command.ID != m.OperationID {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if m.Command.State == lifecycle.CommandStateAccepted && m.Command.ResultCode != "" {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if m.RestartAborted && m.Kind != lifecycle.MethodRestartNow {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if m.RestartAborted {
		if m.Kind != lifecycle.MethodRestartNow || m.Command.State != lifecycle.CommandFailed ||
			!restartAbortCode(m.Command.ResultCode) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	if restartAbortCode(m.Command.ResultCode) && (m.Kind != lifecycle.MethodRestartNow || !m.RestartAborted) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if m.Recovered && m.Kind == lifecycle.MethodRestartNow && !m.RestartAborted {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if m.ForceAttempt != nil {
		receipt := m.ForceAttempt.Receipt
		if receipt.Validate() != nil {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if m.ForceAttempt.NotSent && receipt.State != lifecycle.CommandFailed {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if receipt.State == lifecycle.CommandStateAccepted && receipt.ResultCode != "" {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if receipt.State == lifecycle.CommandCompleted && receipt.ResultCode != lifecycle.ResultCoreForceSent {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if receipt.State == lifecycle.CommandFailed && receipt.ResultCode == lifecycle.ResultCoreForceSent {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if m.Recovered && receipt.State == lifecycle.CommandStateAccepted {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	return nil
}

func (a ActivationBoundary) Validate() error {
	if a.Reached {
		if a.OperationID == nil {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if _, err := lifecycle.ParseOperationID(a.OperationID.String()); err != nil {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	} else if a.OperationID != nil {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	return nil
}

func validatePersistedTransition(old Journal, next Journal) error {
	if old.Version != next.Version {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if err := validateReceiptRetention(old, next); err != nil {
		return err
	}
	if err := validateCoordinationResultTransition(old, next); err != nil {
		return err
	}
	if old.Job != nil && next.Job != nil && old.Job.OperationID == next.Job.OperationID {
		if old.Job.Source != next.Job.Source || old.Job.Kind != next.Job.Kind {
			return fmt.Errorf("%w", ErrTargetChanged)
		}
		if old.Job.Target != next.Job.Target &&
			!(old.Job.State == StateWaitingIdle && next.Job.State == StateWaitingIdle) {
			return fmt.Errorf("%w", ErrTargetChanged)
		}
		if old.Job.RestoreAttempted && !next.Job.RestoreAttempted {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if old.Job.ActivationAttempted != nil {
			if next.Job.ActivationAttempted == nil ||
				(boolValue(old.Job.ActivationAttempted) && !boolValue(next.Job.ActivationAttempted)) {
				return fmt.Errorf("%w", ErrJournalInvalid)
			}
		}
		if old.Job.RestoreLaunchAttempted != nil {
			if next.Job.RestoreLaunchAttempted == nil ||
				(boolValue(old.Job.RestoreLaunchAttempted) && !boolValue(next.Job.RestoreLaunchAttempted)) {
				return fmt.Errorf("%w", ErrJournalInvalid)
			}
		}
		if old.Job.RestoreIdentity != nil {
			if next.Job.RestoreIdentity == nil || *old.Job.RestoreIdentity != *next.Job.RestoreIdentity ||
				old.Job.RestoreLaunchFingerprint != next.Job.RestoreLaunchFingerprint {
				return fmt.Errorf("%w", ErrJournalInvalid)
			}
		}
		if old.Job.Activation.Reached && !next.Job.Activation.Reached {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if isTerminalJob(old.Job.State) && old.Job.State != next.Job.State {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if old.Job.State != StateWaitingIdle && !targetPointersEqual(old.PreviousVersion, next.PreviousVersion) {
			return fmt.Errorf("%w", ErrTargetChanged)
		}
	}
	if old.Job != nil && next.Job == nil && !isTerminalJob(old.Job.State) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if old.Job != nil && next.Job != nil && old.Job.OperationID != next.Job.OperationID && !isTerminalJob(old.Job.State) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if old.ManualStop != nil && restartAbortCode(old.ManualStop.Command.ResultCode) {
		for _, receipt := range next.RecentCommands {
			if receipt.ID == old.ManualStop.Command.ID &&
				(receipt.State != lifecycle.CommandFailed || !restartAbortCode(receipt.ResultCode)) {
				return fmt.Errorf("%w", ErrJournalInvalid)
			}
		}
	}
	oldCoordination := old.Execution != nil && old.Execution.Coordination != nil
	newCoordination := next.Execution != nil && next.Execution.Coordination != nil
	if oldCoordination || newCoordination {
		if err := validateCoordinationExecutionTransition(old, next); err != nil {
			return err
		}
	}
	if old.Execution != nil && next.Execution == nil && !oldCoordination {
		if old.Execution.Unknown || !executionTerminalized(old, next) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	if old.Execution != nil && next.Execution != nil && !oldCoordination && !newCoordination {
		oldCopy, nextCopy := *old.Execution, *next.Execution
		oldCopy.Unknown, nextCopy.Unknown = false, false
		if oldCopy != nextCopy {
			return fmt.Errorf("%w", ErrTargetChanged)
		}
		if old.Execution.Unknown && !next.Execution.Unknown {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	if old.ManualStop != nil && next.ManualStop != nil {
		if old.ManualStop.OperationID != next.ManualStop.OperationID ||
			old.ManualStop.Kind != next.ManualStop.Kind ||
			old.ManualStop.Core != next.ManualStop.Core ||
			old.ManualStop.ConfigPath != next.ManualStop.ConfigPath ||
			old.ManualStop.StateDir != next.ManualStop.StateDir {
			return fmt.Errorf("%w", ErrTargetChanged)
		}
		if old.ManualStop.RestartAborted && !next.ManualStop.RestartAborted {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if old.ManualStop.Recovered && !next.ManualStop.Recovered {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if old.ManualStop.Command.ID != next.ManualStop.Command.ID ||
			old.ManualStop.Command.RequestDigest != next.ManualStop.Command.RequestDigest ||
			old.ManualStop.Command.AcceptedRevision != next.ManualStop.Command.AcceptedRevision {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if old.ManualStop.Command.State == lifecycle.CommandFailed &&
			old.ManualStop.Command != next.ManualStop.Command {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if restartAbortCode(old.ManualStop.Command.ResultCode) &&
			old.ManualStop.Command != next.ManualStop.Command {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if err := validateForceTransition(old.ManualStop.ForceAttempt, next.ManualStop.ForceAttempt); err != nil {
			return err
		}
	}
	return nil
}

func validateReceiptRetention(old Journal, next Journal) error {
	if len(next.RecentCommands) < len(old.RecentCommands) {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	missing := 0
	for _, oldReceipt := range old.RecentCommands {
		found := false
		for _, nextReceipt := range next.RecentCommands {
			if nextReceipt.ID != oldReceipt.ID {
				continue
			}
			found = true
			if nextReceipt.RequestDigest != oldReceipt.RequestDigest {
				return fmt.Errorf("%w", ErrJournalInvalid)
			}
			break
		}
		if !found {
			missing++
		}
	}
	allowed := 0
	if len(old.RecentCommands) >= maxRecentCommandReceipts {
		allowed = 1
	}
	if missing > allowed {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	return nil
}

func validateCoordinationResultTransition(old Journal, next Journal) error {
	for id, oldResult := range old.CoordinationResults {
		if nextResult, ok := next.CoordinationResults[id]; ok {
			if !coordinationResultsEqual(oldResult, nextResult) {
				return fmt.Errorf("%w", ErrJournalInvalid)
			}
			continue
		}
		for _, receipt := range next.RecentCommands {
			if receipt.ID == id {
				return fmt.Errorf("%w", ErrJournalInvalid)
			}
		}
	}
	for id, result := range next.CoordinationResults {
		if _, existed := old.CoordinationResults[id]; existed {
			continue
		}
		if old.Execution == nil || old.Execution.Coordination == nil ||
			old.Execution.OperationID != id || next.Execution != nil ||
			result.CompletedRevision == nil || *result.CompletedRevision != next.Revision {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
	}
	return nil
}

func validateCoordinationExecutionTransition(old Journal, next Journal) error {
	oldExecution, nextExecution := old.Execution, next.Execution
	if oldExecution == nil {
		if nextExecution == nil || nextExecution.Coordination == nil ||
			nextExecution.Coordination.Phase != lifecycle.CoordinationStateAccepted ||
			nextExecution.Coordination.AcceptedRevision != next.Revision {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if _, ok := next.CoordinationResults[nextExecution.OperationID]; ok {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		return nil
	}
	if oldExecution.Coordination == nil {
		return fmt.Errorf("%w", ErrTargetChanged)
	}
	oldCoordination := *oldExecution.Coordination
	if nextExecution == nil {
		result, ok := next.CoordinationResults[oldExecution.OperationID]
		if !ok || result.CompletedRevision == nil || *result.CompletedRevision != next.Revision ||
			result.Method != oldExecution.Kind || result.RequestDigest != oldExecution.RequestDigest ||
			result.ExpectedRevision != oldCoordination.ExpectedRevision ||
			result.AcceptedRevision != oldCoordination.AcceptedRevision ||
			!coordinationBindingsEqual(result.Binding, oldCoordination.Binding) ||
			!coordinationTerminalAllowed(oldExecution, oldCoordination, result) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		return nil
	}
	if nextExecution.Coordination == nil || nextExecution.OperationID != oldExecution.OperationID ||
		nextExecution.Kind != oldExecution.Kind || nextExecution.RequestDigest != oldExecution.RequestDigest {
		return fmt.Errorf("%w", ErrTargetChanged)
	}
	nextCoordination := *nextExecution.Coordination
	if oldCoordination.Phase == lifecycle.CoordinationStateAccepted &&
		nextCoordination.Phase == lifecycle.CoordinationStateClaimed {
		if oldCoordination.ExpectedRevision != nextCoordination.ExpectedRevision ||
			oldCoordination.AcceptedRevision != nextCoordination.AcceptedRevision ||
			!coordinationBindingsEqual(oldCoordination.Binding, nextCoordination.Binding) ||
			nextCoordination.ClaimID == nil || nextCoordination.ClaimRevision == nil ||
			*nextCoordination.ClaimRevision != next.Revision {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		if _, ok := next.CoordinationResults[nextExecution.OperationID]; ok {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		return nil
	}
	if oldCoordination.Phase == lifecycle.CoordinationStateAccepted &&
		nextCoordination.Phase == lifecycle.CoordinationStateAccepted {
		if !coordinationIntentsEqual(oldCoordination, nextCoordination) {
			return fmt.Errorf("%w", ErrTargetChanged)
		}
		if _, ok := next.CoordinationResults[nextExecution.OperationID]; ok {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		return nil
	}
	if oldCoordination.Phase == lifecycle.CoordinationStateClaimed &&
		nextCoordination.Phase == lifecycle.CoordinationStateClaimed {
		if !coordinationIntentsEqual(oldCoordination, nextCoordination) {
			return fmt.Errorf("%w", ErrTargetChanged)
		}
		return nil
	}
	return fmt.Errorf("%w", ErrJournalInvalid)
}

// coordinationTerminalAllowed mirrors the dedicated reducer's durable terminal
// matrix. An accepted handoff may only record a definite pre-claim spawn
// failure; completion, endpoint failure, and abandonment require a claim.
func coordinationTerminalAllowed(execution *ExecutionIntent, coordination CoordinationIntent, result lifecycle.CoordinationResult) bool {
	switch execution.Kind {
	case lifecycle.MethodRegisterCustom:
		return coordination.Phase == lifecycle.CoordinationStateAccepted &&
			result.Method == lifecycle.MethodRegisterCustom
	case lifecycle.MethodHandoffManagerV2:
		if result.Method != lifecycle.MethodHandoffManagerV2 {
			return false
		}
		switch coordination.Phase {
		case lifecycle.CoordinationStateAccepted:
			return result.State == lifecycle.CoordinationStateFailed &&
				result.ResultCode == lifecycle.CoordinationResultHandoffSpawnFailed
		case lifecycle.CoordinationStateClaimed:
			switch result.State {
			case lifecycle.CoordinationStateCompleted:
				return result.ResultCode == lifecycle.CoordinationResultHandoffCompleted
			case lifecycle.CoordinationStateFailed:
				return result.ResultCode == lifecycle.CoordinationResultHandoffEndpointFailed ||
					result.ResultCode == lifecycle.CoordinationResultHandoffAbandoned
			}
		}
	}
	return false
}

func coordinationIntentsEqual(left, right CoordinationIntent) bool {
	if left.ExpectedRevision != right.ExpectedRevision || left.AcceptedRevision != right.AcceptedRevision ||
		left.Phase != right.Phase || !coordinationBindingsEqual(left.Binding, right.Binding) {
		return false
	}
	switch {
	case left.ClaimID == nil && right.ClaimID == nil:
	case left.ClaimID == nil || right.ClaimID == nil || *left.ClaimID != *right.ClaimID:
		return false
	}
	switch {
	case left.ClaimRevision == nil && right.ClaimRevision == nil:
		return true
	case left.ClaimRevision == nil || right.ClaimRevision == nil:
		return false
	default:
		return *left.ClaimRevision == *right.ClaimRevision
	}
}

func executionTerminalized(old Journal, next Journal) bool {
	id := old.Execution.OperationID
	for _, receipt := range next.RecentCommands {
		if receipt.ID == id && (receipt.State == lifecycle.CommandCompleted || receipt.State == lifecycle.CommandFailed) {
			return true
		}
	}
	if next.ManualStop != nil && next.ManualStop.OperationID == id &&
		(next.ManualStop.Command.State == lifecycle.CommandCompleted || next.ManualStop.Command.State == lifecycle.CommandFailed) {
		return true
	}
	return false
}

func validateForceTransition(old *ForceAttempt, next *ForceAttempt) error {
	if old == nil || next == nil {
		return nil
	}
	if old.Receipt.ID != next.Receipt.ID {
		if !(old.NotSent && old.Receipt.State == lifecycle.CommandFailed && !next.NotSent) {
			return fmt.Errorf("%w", ErrJournalInvalid)
		}
		return nil
	}
	if old.Receipt.RequestDigest != next.Receipt.RequestDigest {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	if old.NotSent && !next.NotSent {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	return nil
}

func restartAbortCode(code string) bool {
	return code == lifecycle.ResultCoreRestartAborted || code == "core_restart_timeout"
}

func targetPointersEqual(left, right *TargetRecord) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func isTerminalJob(state State) bool {
	switch state {
	case StateCompleted, StateFailed, StateRestored, StateCancelled:
		return true
	default:
		return false
	}
}

func validState(state State) bool {
	switch state {
	case StateWaitingIdle, StateStopRequested, StateStarting, StateVerifying,
		StateCompleted, StateFailed, StateRestoring, StateRestored, StateCancelled:
		return true
	default:
		return false
	}
}

func absolutePath(value string) bool {
	return boundedToken(value, 4096) && filepath.IsAbs(value)
}

func boundedToken(value string, max int) bool {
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

// The following seams are package-private so deterministic failure tests can
// exercise the exact atomic publication steps; production always uses the OS.
var (
	journalCreateTemp = platform.CreatePrivateTemp
	journalWrite      = func(file *os.File, raw []byte) (int, error) { return file.Write(raw) }
	journalFileSync   = func(file *os.File) error { return file.Sync() }
	journalRename     = os.Rename
	journalRemove     = os.Remove
	journalVerifyDir  = platform.VerifyRuntimeDir
	journalVerifyFile = platform.VerifyPrivateFile
	journalDirSync    = func(dir string) error {
		handle, err := os.Open(dir)
		if err != nil {
			return err
		}
		defer handle.Close()
		return handle.Sync()
	}
)

func (s *JournalStore) fencePath() string    { return s.path + ".pending" }
func (s *JournalStore) recoveryPath() string { return s.path + ".recovery" }

func (s *JournalStore) publishContext(ctx context.Context, raw, oldRaw []byte, exists bool, expected, next lifecycle.Revision, facts Journal) error {
	operation, digest := fixtureJournalIdentity(facts)
	var prior Journal
	if len(oldRaw) > 0 {
		_ = json.Unmarshal(oldRaw, &prior)
	}
	for _, receipt := range facts.RecentCommands {
		unchanged := false
		for _, old := range prior.RecentCommands {
			if old == receipt {
				unchanged = true
				break
			}
		}
		if !unchanged {
			operation = receipt.ID.String()
			digest = receipt.RequestDigest
			break
		}
	}
	boundary := func(name string, ordinal uint64) error {
		return s.fixtureBoundaryContext(ctx, fixturecoord.CheckpointFact{Name: name, Purpose: "main", OperationID: operation, ExpectedRevision: uint64(expected), NextRevision: uint64(next), ContentSHA256: fixtureHash(raw), Ordinal: ordinal, RequestDigest: digest})
	}

	dir := filepath.Dir(s.path)
	if err := journalVerifyDir(dir); err != nil {
		return fmt.Errorf("%w", ErrJournalIO)
	}
	tempPath, err := writeJournalTempWithBarrier(dir, raw, func(before bool) error {
		if before {
			return boundary("journal.main.before_fsync", 1)
		}
		return boundary("journal.main.after_fsync", 2)
	})
	if err != nil {
		return err
	}
	defer func() {
		if tempPath != "" && !s.fixtureAborted.Load() {
			_ = journalRemove(tempPath)
		}
	}()

	var backupPath string
	if exists {
		backupPath, err = writeJournalTemp(dir, oldRaw)
		if err != nil {
			return err
		}
		defer func() {
			if backupPath != "" && !s.fixtureAborted.Load() {
				_ = journalRemove(backupPath)
			}
		}()
	}

	// The recovery marker is durable before the journal can move. It is the
	// second evidence source that survives even when the pending marker is
	// missing or its re-publication fails.
	if err := s.writeMarker(s.recoveryPath(), dir, expected, next); err != nil {
		return err
	}
	if err := journalDirSync(dir); err != nil {
		return fmt.Errorf("%w", ErrJournalIO)
	}
	if err := s.writeMarker(s.fencePath(), dir, expected, next); err != nil {
		return fmt.Errorf("%w", ErrJournalIO)
	}
	if err := journalDirSync(dir); err != nil {
		return fmt.Errorf("%w", ErrJournalIO)
	}

	if err := boundary("journal.main.before_rename", 3); err != nil {
		return err
	}
	if err := journalRename(tempPath, s.path); err != nil {
		// Old journal and both markers remain as evidence.
		return fmt.Errorf("%w", ErrJournalIO)
	}
	tempPath = ""
	if err := boundary("journal.main.after_rename_before_dirsync", 4); err != nil {
		return err
	}
	if err := journalDirSync(dir); err != nil {
		// Best-effort restore of the previous authority, but never remove the
		// recovery/pending evidence on an uncertain publication.
		if exists && backupPath != "" {
			if restoreErr := journalRename(backupPath, s.path); restoreErr == nil {
				backupPath = ""
				_ = journalDirSync(dir)
			} else {
				backupPath = ""
			}
		} else {
			_ = journalRemove(s.path)
			_ = journalDirSync(dir)
		}
		return fmt.Errorf("%w", ErrJournalIO)
	}

	if err := boundary("journal.main.after_dirsync_before_marker_clear", 5); err != nil {
		return err
	}
	// The new journal is durable. The pending marker must now clear durably
	// before the recovery marker may be removed.
	if err := removeMarkerDurably(s.fencePath(), dir); err != nil {
		return fmt.Errorf("%w", ErrJournalIO)
	}
	if err := removeMarkerDurably(s.recoveryPath(), dir); err != nil {
		_ = s.writeMarker(s.recoveryPath(), dir, expected, next)
		_ = journalDirSync(dir)
		return fmt.Errorf("%w", ErrJournalIO)
	}
	if err := boundary("journal.main.after_marker_clear", 6); err != nil {
		return err
	}
	return nil
}

// One private budget covers a whole publication or effect pair, never an idle
// job/stream lifetime. Normal builds retain their original durable I/O semantics.
func (s *JournalStore) fixtureContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.fixtureHook == nil && !fixturecoord.IsFixture() {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, fixturecoord.Budget)
}
func fixtureHash(raw []byte) string   { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }
func fixtureContent(value any) string { raw, _ := json.Marshal(value); return fixtureHash(raw) }
func fixtureJournalIdentity(j Journal) (string, string) {
	operation := ""
	digest := ""
	if j.Execution != nil {
		operation = j.Execution.OperationID.String()
		digest = j.Execution.RequestDigest
	} else if j.Job != nil {
		operation = j.Job.OperationID.String()
	} else if j.ManualStop != nil {
		operation = j.ManualStop.OperationID.String()
	}
	for _, r := range j.RecentCommands {
		if r.ID.String() == operation || (operation == "" && r.AcceptedRevision == j.Revision) {
			operation = r.ID.String()
			digest = r.RequestDigest
		}
	}
	return operation, digest
}
func (s *JournalStore) fixtureFence() error {
	if s.fixtureAborted.Load() {
		return fixturecoord.ErrAbort
	}
	if err := fixturecoord.Fence(); err != nil {
		s.fixtureAborted.Store(true)
		return err
	}
	return nil
}
func (s *JournalStore) fixtureBoundaryContext(ctx context.Context, fact fixturecoord.CheckpointFact) error {
	if err := s.fixtureFence(); err != nil {
		return err
	}
	var err error
	if s.fixtureHook != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		} else {
			err = s.fixtureHook(ctx, fact)
		}
	} else {
		err = fixturecoord.Checkpoint(ctx, fact)
	}
	// Returning from a fixture boundary cannot admit expired work. Keep the
	// normal/unsupported no-op path independent of durable-I/O cancellation.
	if (s.fixtureHook != nil || fixturecoord.IsFixture()) && ctx.Err() != nil {
		err = ctx.Err()
	}
	if errors.Is(err, fixturecoord.ErrDropReply) && fact.Name == "manager.reply.before_send" {
		return fixturecoord.ErrDropReply
	}
	if err != nil {
		s.fixtureAborted.Store(true)
		return fmt.Errorf("%w: %s", fixturecoord.ErrAbort, fact.Name)
	}
	return nil
}
func (s *JournalStore) fixtureEffect(ctx context.Context, j Journal, operation, purpose string, before bool, content any) error {
	ordinal := uint64(2)
	phase := "after_call"
	if before {
		ordinal = 1
		phase = "before_call"
	}
	_, digest := fixtureJournalIdentity(j)
	return s.fixtureBoundaryContext(ctx, fixturecoord.CheckpointFact{Name: "engine." + purpose + "." + phase, Purpose: purpose, OperationID: operation, ExpectedRevision: uint64(j.Revision), NextRevision: uint64(j.Revision), ContentSHA256: fixtureContent(content), Ordinal: ordinal, RequestDigest: digest})
}

func (s *JournalStore) writeMarker(path, dir string, expected, next lifecycle.Revision) error {
	fence := JournalFence{Version: JournalVersion, Expected: expected, Next: next}
	raw, err := json.Marshal(fence)
	if err != nil {
		return fmt.Errorf("%w", ErrJournalInvalid)
	}
	tempPath, err := writeJournalTemp(dir, raw)
	if err != nil {
		return err
	}
	if err := journalRename(tempPath, path); err != nil {
		_ = journalRemove(tempPath)
		return fmt.Errorf("%w", ErrJournalIO)
	}
	return nil
}

func removeMarkerDurably(path, dir string) error {
	if err := journalRemove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w", ErrJournalIO)
	}
	if err := journalDirSync(dir); err != nil {
		return fmt.Errorf("%w", ErrJournalIO)
	}
	return nil
}

func writeJournalTemp(dir string, raw []byte) (string, error) {
	return writeJournalTempWithBarrier(dir, raw, nil)
}

// Only the main publication passes a fixed before/after fsync boundary. Backup
// and marker writes retain their existing owner and cannot masquerade as main.
func writeJournalTempWithBarrier(dir string, raw []byte, boundary func(bool) error) (string, error) {
	file, err := journalCreateTemp(dir, ".manager-state-*")
	if err != nil {
		return "", fmt.Errorf("%w", ErrJournalIO)
	}
	path := file.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = journalRemove(path)
		}
	}()
	if _, err := journalWrite(file, raw); err != nil {
		file.Close()
		return "", fmt.Errorf("%w", ErrJournalIO)
	}
	if boundary != nil {
		if err := boundary(true); err != nil {
			cleanup = false
			_ = file.Close()
			return path, err
		}
	}
	if err := journalFileSync(file); err != nil {
		file.Close()
		return "", fmt.Errorf("%w", ErrJournalIO)
	}
	if boundary != nil {
		if err := boundary(false); err != nil {
			cleanup = false
			_ = file.Close()
			return path, err
		}
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("%w", ErrJournalIO)
	}
	if err := journalVerifyFile(path); err != nil {
		return "", fmt.Errorf("%w", ErrJournalIO)
	}
	cleanup = false
	return path, nil
}
