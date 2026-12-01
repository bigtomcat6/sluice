package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"sluice/internal/coreruntime"
	"sluice/internal/jsonstrict"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

const (
	// ManagerRecoverySelectionSchemaVersion and ManagerRecoverySelectionKind are
	// the fixed CLI envelope identity. The native side mirrors them strictly.
	ManagerRecoverySelectionSchemaVersion = 1
	ManagerRecoverySelectionKind          = "manager_recovery_selection"

	// maxManagerRecoverySelectionBytes is the same bound the CLI applies to every
	// supervise document. A selection never grows into a log or history channel.
	maxManagerRecoverySelectionBytes = 64 << 10
)

var (
	// ErrManagerRecoveryUnavailable reports that no automatic manager start may
	// be chosen from the current facts. It never means "pick something else":
	// the caller must not fall back to a cached or differently built manager.
	ErrManagerRecoveryUnavailable = errors.New("supervisor manager recovery unavailable")
	// ErrManagerRecoveryUnsupported reports durable state this build must not
	// reinterpret, including a v1 unfinished handoff.
	ErrManagerRecoveryUnsupported = errors.New("supervisor manager recovery unsupported")
	// ErrManagerSelectionRequired reports that a legacy candidate-only bootstrap
	// would work around a pending manager handoff.
	ErrManagerSelectionRequired = errors.New("supervisor manager selection required")
	// ErrManagerSelectionInvalid reports a selection document that is not exactly
	// the fixed envelope shape.
	ErrManagerSelectionInvalid = errors.New("supervisor manager recovery selection invalid")
)

// ManagerRecoverySelection is the single Go-owned CLI recovery DTO. Candidate is
// the existing coreruntime.Candidate, and Handoff is the frozen durable binding
// that a successor start must present. The binding is review input only: it is
// never lock, claim or process authority.
type ManagerRecoverySelection struct {
	SchemaVersion int                   `json:"schema_version"`
	Kind          string                `json:"kind"`
	Candidate     coreruntime.Candidate `json:"candidate"`
	Handoff       *HandoffBinding       `json:"handoff"`
}

// Validate checks the envelope and the identity relations the two owners
// already define. It adds no eligibility policy of its own.
//
// The candidate and manifest paths are held to the same fixed lexical layout the
// staging and manager-candidate owners use: an already-canonical absolute
// <versions>/<build-id>/<core executable> with its sibling runtime manifest under
// the same build directory. The current sluice and the historical router
// basename are both accepted because an existing copy is never renamed. This is
// a pure string contract; the actual runtime root, private modes, file identity,
// uniqueness of the executable name and digests are still verified by the
// native/stage owners at run time.
func (s ManagerRecoverySelection) Validate() error {
	if s.SchemaVersion != ManagerRecoverySelectionSchemaVersion || s.Kind != ManagerRecoverySelectionKind {
		return fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	versionDir := filepath.Dir(s.Candidate.Path)
	versionsDir := filepath.Dir(versionDir)
	if s.Candidate.CandidateID == "" || s.Candidate.CandidateID != s.Candidate.Build.BuildID ||
		s.Candidate.Path == "" || s.Candidate.Build.Validate() != nil ||
		s.Candidate.Formats.Validate() != nil ||
		!filepath.IsAbs(s.Candidate.Path) || filepath.Clean(s.Candidate.Path) != s.Candidate.Path ||
		!platform.IsCoreExecutableName(filepath.Base(s.Candidate.Path)) ||
		filepath.Base(versionDir) != s.Candidate.Build.BuildID ||
		filepath.Base(versionsDir) != platform.VersionsDirName {
		return fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	if s.Candidate.ManifestPath == "" || !filepath.IsAbs(s.Candidate.ManifestPath) ||
		filepath.Clean(s.Candidate.ManifestPath) != s.Candidate.ManifestPath ||
		filepath.Base(s.Candidate.ManifestPath) != platform.RuntimeManifestName ||
		filepath.Dir(s.Candidate.ManifestPath) != versionDir {
		return fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	if s.Handoff == nil {
		return nil
	}
	if _, err := lifecycle.ParseOperationID(s.Handoff.OperationID.String()); err != nil ||
		!sha256Digest(s.Handoff.RequestDigest) || !sha256Digest(s.Handoff.ManifestSHA256) ||
		s.Handoff.SuccessorBuild.Validate() != nil {
		return fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	if s.Handoff.SuccessorBuild != s.Candidate.Build {
		return fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	return nil
}

// SelectManagerRecovery reads the durable journal under the one real manager
// lock and returns the single manager this start may use. It only selects, and
// for a cold/ordinary start it may publish an official App copy through the
// existing staging owner. It never migrates the journal, never claims, completes
// or clears a coordination record and never spawns or signals anything.
//
// A cached candidate ID and the App path are hints. The durable state decides:
// an accepted or claimed handoff always selects the frozen successor and no
// other build, while an ordinary journal selects one verified manager.
func SelectManagerRecovery(ctx context.Context, paths platform.RuntimePaths, sourceApp, cachedCandidateID string, trust coreruntime.TrustPolicy) (ManagerRecoverySelection, error) {
	var selection ManagerRecoverySelection
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return selection, err
	}
	release, err := platform.AcquireManagerLock(paths)
	if err != nil {
		return selection, err
	}
	selection, selectErr := selectManagerRecoveryLocked(ctx, paths, sourceApp, cachedCandidateID, trust)
	if releaseErr := release(); selectErr == nil && releaseErr != nil {
		return ManagerRecoverySelection{}, releaseErr
	}
	return selection, selectErr
}

// selectManagerRecoveryLocked is the locked decision. The caller must already
// hold the actual manager lock; every branch here is read-only apart from the
// official App staging an ordinary cold start already performs.
func selectManagerRecoveryLocked(ctx context.Context, paths platform.RuntimePaths, sourceApp, cachedCandidateID string, trust coreruntime.TrustPolicy) (ManagerRecoverySelection, error) {
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		return ManagerRecoverySelection{}, fmt.Errorf("%w: %w", ErrManagerRecoveryUnavailable, err)
	}
	journal, err := store.Load()
	if err != nil {
		// Corrupt, fenced or unsupported durable state stays exactly as it is and
		// yields no automatic start. The sentinel is preserved for the caller.
		return ManagerRecoverySelection{}, err
	}
	// Load deliberately reports a genuinely missing file as the empty v1 default.
	// That default is right for a read, but it is not an existing legacy state: a
	// cold start must satisfy the same manager eligibility verification as any v2
	// journal, so an ineligible cache or App can never be chosen merely because no
	// file existed. Load's fence/corruption/unsupported errors were already
	// decided above and take precedence over this probe. Both reads happen under
	// the one manager lock, and every correct journal writer needs that same lock,
	// so no journal can legitimately appear or disappear between them; a stat
	// error is never treated as absence.
	present, err := managerJournalPresent(paths.ManagerStatePath)
	if err != nil {
		return ManagerRecoverySelection{}, err
	}
	if !present {
		return selectOrdinaryManager(ctx, paths, sourceApp, cachedCandidateID, trust)
	}
	if journal.Execution != nil && journal.Execution.Kind == lifecycle.MethodHandoffManager &&
		journal.Execution.Coordination == nil {
		// A v1 unfinished handoff is an explicit exception: never complete,
		// clear, migrate or work around it.
		return ManagerRecoverySelection{}, fmt.Errorf("%w: v1 handoff", ErrManagerRecoveryUnsupported)
	}
	if journal.Execution != nil && journal.Execution.Kind == lifecycle.MethodHandoffManagerV2 &&
		journal.Execution.Coordination != nil {
		return selectHandoffSuccessor(paths, journal)
	}
	// A v1 journal that is not an unfinished handoff keeps the original recovery
	// rule: selection demands no v2 capability and does not decide whether the
	// locked start may later migrate. That decision stays with the final run
	// guard, which re-reads the same journal under the real lock.
	if journal.Version == JournalVersion {
		return selectLegacyManager(ctx, paths, sourceApp, cachedCandidateID, trust)
	}
	return selectOrdinaryManager(ctx, paths, sourceApp, cachedCandidateID, trust)
}

// managerJournalPresent distinguishes a genuinely missing journal from an
// existing one. JournalStore.Load deliberately reports both as a usable v1
// default, so the selection owner asks the filesystem instead of redefining the
// store contract. It uses the very same read primitive Load uses (O_NOFOLLOW
// private read), so "absent" means exactly what it means to Load, including a
// dangling link at the journal path. Only a definitive "not there" counts as
// absent; any other read failure is a durable-state read failure.
func managerJournalPresent(path string) (bool, error) {
	if _, err := platform.ReadPrivateFile(path, maxJournalBytes); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("%w: %w", ErrJournalIO, err)
	}
	return true, nil
}

// selectHandoffSuccessor re-verifies the exact frozen successor. A missing,
// corrupt or incompatible copy is unavailable; the caller may not substitute a
// cached or current-App build.
func selectHandoffSuccessor(paths platform.RuntimePaths, journal Journal) (ManagerRecoverySelection, error) {
	var selection ManagerRecoverySelection
	execution := journal.Execution
	coordination := execution.Coordination
	stored, ok := coordination.Binding.(*lifecycle.HandoffOperationBinding)
	if !ok || stored == nil || stored.Validate(lifecycle.MethodHandoffManagerV2) != nil ||
		coordination.Phase != lifecycle.CoordinationStateAccepted &&
			coordination.Phase != lifecycle.CoordinationStateClaimed {
		return selection, fmt.Errorf("%w: unsupported handoff record", ErrManagerRecoveryUnavailable)
	}
	if stored.CandidateID != stored.SuccessorBuild.BuildID {
		return selection, fmt.Errorf("%w: successor identity mismatch", ErrManagerRecoveryUnavailable)
	}
	path, err := recoveryCandidateExecutable(paths, stored.SuccessorBuild.BuildID)
	if err != nil {
		return selection, fmt.Errorf("%w: frozen successor unavailable", ErrManagerRecoveryUnavailable)
	}
	candidate, _, manifestSHA, err := VerifyManagerCandidate(paths, path)
	if err != nil || candidate.Build != stored.SuccessorBuild || manifestSHA != stored.ManifestSHA256 {
		return selection, fmt.Errorf("%w: frozen successor unavailable", ErrManagerRecoveryUnavailable)
	}
	binding := HandoffBinding{
		OperationID:      execution.OperationID,
		RequestDigest:    execution.RequestDigest,
		AcceptedRevision: coordination.AcceptedRevision,
		SuccessorBuild:   candidate.Build,
		ManifestSHA256:   manifestSHA,
	}
	return ManagerRecoverySelection{
		SchemaVersion: ManagerRecoverySelectionSchemaVersion,
		Kind:          ManagerRecoverySelectionKind,
		Candidate:     candidate,
		Handoff:       &binding,
	}, nil
}

// selectLegacyManager applies only the original bootstrap rule to an active v1
// journal: use a verified private copy of the cached/current build, otherwise
// stage the current App with the existing owner. It deliberately demands no v2
// capability and no new feature, because an active v1 journal is never migrated.
func selectLegacyManager(ctx context.Context, paths platform.RuntimePaths, sourceApp, cachedCandidateID string, trust coreruntime.TrustPolicy) (ManagerRecoverySelection, error) {
	var selection ManagerRecoverySelection
	if cachedCandidateID != "" {
		path, err := recoveryCandidateExecutable(paths, cachedCandidateID)
		if err == nil {
			if candidate, err := legacyVerifiedManager(paths, path); err == nil {
				return ordinarySelection(candidate), nil
			}
		}
	}
	if sourceApp == "" {
		return selection, fmt.Errorf("%w: no verified v1 manager copy and no App to stage", ErrManagerRecoveryUnavailable)
	}
	staged, err := coreruntime.Stage(ctx, coreruntime.AppSource{Path: sourceApp}, paths, trust)
	if err != nil {
		return selection, fmt.Errorf("%w: %w", ErrManagerRecoveryUnavailable, err)
	}
	candidate, err := legacyVerifiedManager(paths, staged.Path)
	if err != nil {
		return selection, err
	}
	return ordinarySelection(candidate), nil
}

// legacyVerifiedManager keeps the pre-existing candidate rules for the ordinary
// v1 journal: the fixed private layout re-verified by coreruntime, and no custom
// copy, but no v2 capability requirement. LoadExecutableCandidate applies the
// shared compiled-layout decision, so a retained pre-rename build remains
// readable yet never becomes the manager.
func legacyVerifiedManager(paths platform.RuntimePaths, path string) (coreruntime.Candidate, error) {
	versions := filepath.Clean(paths.VersionsDir)
	if versions == "." || !filepath.IsAbs(versions) || path == "" || !filepath.IsAbs(path) ||
		filepath.Clean(path) != path || !platform.IsCoreExecutableName(filepath.Base(path)) ||
		filepath.Dir(filepath.Dir(path)) != versions {
		return coreruntime.Candidate{}, fmt.Errorf("%w: manager layout", ErrManagerRecoveryUnavailable)
	}
	candidate, _, err := coreruntime.LoadExecutableCandidate(path)
	if err != nil {
		return coreruntime.Candidate{}, fmt.Errorf("%w: manager copy", ErrManagerRecoveryUnavailable)
	}
	if strings.HasPrefix(candidate.Build.BuildID, "custom-") {
		return coreruntime.Candidate{}, fmt.Errorf("%w: custom manager", ErrManagerRecoveryUnavailable)
	}
	return candidate, nil
}

// selectOrdinaryManager picks one verified manager for a journal that holds no
// pending handoff. The cached copy is a hint: it is used only after the existing
// manager-eligibility verification succeeds, otherwise the current verified App
// is staged by the existing owner.
func selectOrdinaryManager(ctx context.Context, paths platform.RuntimePaths, sourceApp, cachedCandidateID string, trust coreruntime.TrustPolicy) (ManagerRecoverySelection, error) {
	var selection ManagerRecoverySelection
	if cachedCandidateID != "" {
		path, err := recoveryCandidateExecutable(paths, cachedCandidateID)
		if err == nil {
			if candidate, _, _, err := VerifyManagerCandidate(paths, path); err == nil &&
				candidate.CandidateID == cachedCandidateID {
				return ordinarySelection(candidate), nil
			}
		}
	}
	if sourceApp == "" {
		return selection, fmt.Errorf("%w: no verified manager and no App to stage", ErrManagerRecoveryUnavailable)
	}
	staged, err := coreruntime.Stage(ctx, coreruntime.AppSource{Path: sourceApp}, paths, trust)
	if err != nil {
		return selection, fmt.Errorf("%w: %w", ErrManagerRecoveryUnavailable, err)
	}
	// The staged App is not a manager until the same eligibility rules pass. A
	// build that cannot be a successor is an unavailable choice, never a reason
	// to keep an older cached manager.
	candidate, _, _, err := VerifyManagerCandidate(paths, staged.Path)
	if err != nil {
		return selection, fmt.Errorf("%w: staged App is not a manager", ErrManagerRecoveryUnavailable)
	}
	return ordinarySelection(candidate), nil
}

// recoveryCandidateExecutable resolves the one Core payload published under a
// cached candidate's version directory. An ambiguous directory yields no
// automatic selection.
func recoveryCandidateExecutable(paths platform.RuntimePaths, candidateID string) (string, error) {
	if !codeToken(candidateID) {
		return "", fmt.Errorf("%w: manager layout", ErrManagerRecoveryUnavailable)
	}
	path, err := coreruntime.CoreExecutablePath(filepath.Join(paths.VersionsDir, candidateID))
	if err != nil {
		return "", fmt.Errorf("%w: manager layout", ErrManagerRecoveryUnavailable)
	}
	return path, nil
}

func ordinarySelection(candidate coreruntime.Candidate) ManagerRecoverySelection {
	return ManagerRecoverySelection{
		SchemaVersion: ManagerRecoverySelectionSchemaVersion,
		Kind:          ManagerRecoverySelectionKind,
		Candidate:     candidate,
		Handoff:       nil,
	}
}

// RequireLegacySelection reports whether a legacy candidate-only bootstrap must
// not run. A pending manager handoff (v1 or v2) may only be resolved through the
// explicit recovery selection, and unreadable durable state yields no automatic
// candidate at all. It reads; it never repairs or writes.
func RequireLegacySelection(paths platform.RuntimePaths) error {
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		return err
	}
	journal, err := store.Load()
	if err != nil {
		return err
	}
	if journal.Execution == nil {
		return nil
	}
	switch journal.Execution.Kind {
	case lifecycle.MethodHandoffManager, lifecycle.MethodHandoffManagerV2:
		return ErrManagerSelectionRequired
	}
	return nil
}

// DecodeManagerRecoverySelection is the strict reader for the shared fixture and
// a future native mirror check. It accepts exactly the fixed envelope, the
// existing Candidate fields and an optional frozen binding; aliases, unknown or
// duplicate keys, null-valued required fields and oversized documents fail.
//
// Raw Unicode validity is checked before any encoding/json decode. The standard
// library silently replaces malformed UTF-8 and unpaired UTF-16 escapes with
// U+FFFD, which would change path bytes and could make two different frames
// decode to one accepted selection.
func DecodeManagerRecoverySelection(raw []byte) (ManagerRecoverySelection, error) {
	var selection ManagerRecoverySelection
	if len(raw) == 0 || len(raw) > maxManagerRecoverySelectionBytes ||
		!isJSONObject(raw) || !jsonstrict.ValidUnicode(raw) ||
		jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return selection, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return selection, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	for key := range top {
		switch key {
		case "schema_version", "kind", "candidate", "handoff":
		default:
			return selection, fmt.Errorf("%w", ErrManagerSelectionInvalid)
		}
	}
	if len(top) != 4 || !isJSONNumber(top["schema_version"]) || !isJSONString(top["kind"]) ||
		!rawPresent(top["candidate"]) || !isJSONObject(top["candidate"]) ||
		!rawPresent(top["handoff"]) {
		return selection, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	var schemaVersion int
	if err := json.Unmarshal(top["schema_version"], &schemaVersion); err != nil ||
		schemaVersion != ManagerRecoverySelectionSchemaVersion {
		return selection, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	var kind string
	if err := json.Unmarshal(top["kind"], &kind); err != nil || kind != ManagerRecoverySelectionKind {
		return selection, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	candidate, err := decodeRecoveryCandidateStrict(top["candidate"])
	if err != nil {
		return selection, err
	}
	selection = ManagerRecoverySelection{
		SchemaVersion: schemaVersion,
		Kind:          kind,
		Candidate:     candidate,
	}
	if !isJSONNull(top["handoff"]) {
		binding, err := decodeHandoffBindingStrict(top["handoff"])
		if err != nil {
			return ManagerRecoverySelection{}, err
		}
		selection.Handoff = binding
	}
	if err := selection.Validate(); err != nil {
		return ManagerRecoverySelection{}, err
	}
	return selection, nil
}

func decodeRecoveryCandidateStrict(raw json.RawMessage) (coreruntime.Candidate, error) {
	var candidate coreruntime.Candidate
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return candidate, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	for key := range fields {
		switch key {
		case "candidate_id", "path", "manifest_path", "build", "formats", "auto_eligible":
		case "settings_revision":
			// Optional on the existing Go type; never null.
			if isJSONNull(fields[key]) {
				return candidate, fmt.Errorf("%w", ErrManagerSelectionInvalid)
			}
		default:
			return candidate, fmt.Errorf("%w", ErrManagerSelectionInvalid)
		}
	}
	required := []string{"candidate_id", "path", "manifest_path", "build", "formats", "auto_eligible"}
	for _, key := range required {
		if !rawPresent(fields[key]) || isJSONNull(fields[key]) {
			return candidate, fmt.Errorf("%w", ErrManagerSelectionInvalid)
		}
	}
	for _, key := range []string{"candidate_id", "path", "manifest_path"} {
		if !isJSONString(fields[key]) {
			return candidate, fmt.Errorf("%w", ErrManagerSelectionInvalid)
		}
	}
	if !isJSONObject(fields["build"]) || !isJSONObject(fields["formats"]) ||
		!isJSONBool(fields["auto_eligible"]) {
		return candidate, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	build, err := decodeSuccessorBuildStrict(fields["build"])
	if err != nil {
		return candidate, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	if err := json.Unmarshal(fields["candidate_id"], &candidate.CandidateID); err != nil {
		return coreruntime.Candidate{}, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	if err := json.Unmarshal(fields["path"], &candidate.Path); err != nil {
		return coreruntime.Candidate{}, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	if err := json.Unmarshal(fields["manifest_path"], &candidate.ManifestPath); err != nil {
		return coreruntime.Candidate{}, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	// Formats use the existing decoder and validator, so a strict selection can
	// never carry an incomplete or invented format identity.
	formats, err := decodeStrictFormats(fields["formats"])
	if err != nil {
		return coreruntime.Candidate{}, err
	}
	var autoEligible bool
	if err := json.Unmarshal(fields["auto_eligible"], &autoEligible); err != nil {
		return coreruntime.Candidate{}, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	candidate.Build = build
	candidate.Formats = formats
	candidate.AutoEligible = autoEligible
	if settings, ok := fields["settings_revision"]; ok {
		if !isJSONString(settings) {
			return coreruntime.Candidate{}, fmt.Errorf("%w", ErrManagerSelectionInvalid)
		}
		if err := json.Unmarshal(settings, &candidate.SettingsRevision); err != nil {
			return coreruntime.Candidate{}, fmt.Errorf("%w", ErrManagerSelectionInvalid)
		}
	}
	return candidate, nil
}

func decodeStrictFormats(raw json.RawMessage) (lifecycle.FormatSet, error) {
	var formats lifecycle.FormatSet
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return formats, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	for key := range fields {
		switch key {
		case "config_toml", "router_json", "credentials", "session_binding", "migration_ledger_sha256":
		default:
			return formats, fmt.Errorf("%w", ErrManagerSelectionInvalid)
		}
	}
	for _, key := range []string{"config_toml", "router_json", "credentials", "session_binding", "migration_ledger_sha256"} {
		if value, ok := fields[key]; !ok || isJSONNull(value) || !isJSONString(value) {
			return formats, fmt.Errorf("%w", ErrManagerSelectionInvalid)
		}
	}
	if err := json.Unmarshal(raw, &formats); err != nil || formats.Validate() != nil {
		return lifecycle.FormatSet{}, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	return formats, nil
}

func decodeHandoffBindingStrict(raw json.RawMessage) (*HandoffBinding, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	for key := range fields {
		switch key {
		case "operation_id", "request_digest", "accepted_revision", "successor_build", "manifest_sha256":
		default:
			return nil, fmt.Errorf("%w", ErrManagerSelectionInvalid)
		}
	}
	for _, key := range []string{"operation_id", "request_digest", "accepted_revision", "successor_build", "manifest_sha256"} {
		if value, ok := fields[key]; !ok || isJSONNull(value) {
			return nil, fmt.Errorf("%w", ErrManagerSelectionInvalid)
		}
	}
	for _, key := range []string{"operation_id", "request_digest", "accepted_revision", "manifest_sha256"} {
		if !isJSONString(fields[key]) {
			return nil, fmt.Errorf("%w", ErrManagerSelectionInvalid)
		}
	}
	if !isJSONObject(fields["successor_build"]) {
		return nil, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	var operationID lifecycle.OperationID
	if err := json.Unmarshal(fields["operation_id"], &operationID); err != nil {
		return nil, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	var digest string
	if err := json.Unmarshal(fields["request_digest"], &digest); err != nil || !sha256Digest(digest) {
		return nil, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	var revision lifecycle.Revision
	if err := json.Unmarshal(fields["accepted_revision"], &revision); err != nil {
		return nil, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	build, err := decodeSuccessorBuildStrict(fields["successor_build"])
	if err != nil {
		return nil, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	var manifestSHA string
	if err := json.Unmarshal(fields["manifest_sha256"], &manifestSHA); err != nil || !sha256Digest(manifestSHA) {
		return nil, fmt.Errorf("%w", ErrManagerSelectionInvalid)
	}
	binding := HandoffBinding{
		OperationID:      operationID,
		RequestDigest:    digest,
		AcceptedRevision: revision,
		SuccessorBuild:   build,
		ManifestSHA256:   manifestSHA,
	}
	return &binding, nil
}

// isJSONNumber reports a plain JSON number, so a quoted version is rejected
// instead of silently decoding through a string.
func isJSONNumber(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	switch raw[0] {
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		var value int64
		return json.Unmarshal(raw, &value) == nil
	default:
		return false
	}
}
