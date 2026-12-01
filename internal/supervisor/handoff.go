package supervisor

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"reflect"
	"strings"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// Candidate verification limits. The manager manifest is the same bounded
// private object coreruntime already decodes, so this owner re-reads it with
// the identical ceiling instead of inventing a second size policy.
const maxManagerManifestBytes = 64 << 10

// managerCandidateIPC is the management IPC version this build speaks. A
// successor must be able to serve at least this major/minor; a larger minor is
// forward compatible, a different major is not.
func managerCandidateIPC() lifecycle.ManagerIPC {
	return lifecycle.ManagerIPC{Major: 1, Minor: 0}
}

// managerSuccessorCapabilities is the frozen B₀ successor set. Advertising a
// token only proves the manifest declares it, not that a release producer has
// been implemented; the successor handoff and result-query flows still have to
// prove their own behavior at their own gates.
func managerSuccessorCapabilities() []string {
	return []string{
		lifecycle.CapabilityManagerOwnedCustomV1,
		lifecycle.CapabilityManagerHandoffClaimV1,
		lifecycle.CapabilityManagerOperationResultV1,
	}
}

// VerifyManagerCandidate re-verifies one manager copy that is already published
// under the selected runtime's private versions tree and returns its complete
// manifest plus the SHA-256 of the actual manifest bytes, which is the value a
// handoff binding freezes.
//
// The manifest and binary digests stay owned by coreruntime: this function calls
// LoadCandidate (fixed layout, private modes, decoded manifest, raw and code
// digest re-verification) instead of restating that policy. It then applies only
// manager eligibility rules that coreruntime must not decide for a Core
// candidate: the copy must be this runtime's own official version, not a custom
// binary, and it must speak a compatible management IPC with the frozen B₀
// successor capabilities. Manager IPC major 1 or AutoEligible alone is never
// sufficient, and the returned digest is never reused as a binary digest.
func VerifyManagerCandidate(paths platform.RuntimePaths, path string) (coreruntime.Candidate, coreruntime.Manifest, string, error) {
	var candidate coreruntime.Candidate
	var manifest coreruntime.Manifest
	versions := filepath.Clean(paths.VersionsDir)
	if paths.Root == "" || versions == "." || !filepath.IsAbs(versions) || filepath.Base(versions) != platform.VersionsDirName {
		return candidate, manifest, "", managerCandidateError(coreruntime.CodeCandidateInvalid)
	}
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return candidate, manifest, "", managerCandidateError(coreruntime.CodeCandidateInvalid)
	}
	versionDir := filepath.Dir(path)
	if !platform.IsCoreExecutableName(filepath.Base(path)) || filepath.Dir(versionDir) != versions {
		return candidate, manifest, "", managerCandidateError(coreruntime.CodeCandidateInvalid)
	}

	// LoadExecutableCandidate repeats the digest check on the same handle it
	// inspects for the compiled module/command layout. Manager selection, the
	// handoff successor and the bound-start guard all reach this owner, so they
	// share one execution decision instead of restating it per path.
	loaded, loadedManifest, err := coreruntime.LoadExecutableCandidate(path)
	if err != nil {
		return candidate, manifest, "", managerCandidateError(coreruntime.CodeCandidateInvalid)
	}
	if loaded.Path != path || loaded.Build != loadedManifest.Build ||
		filepath.Dir(filepath.Dir(loaded.Path)) != versions {
		return candidate, manifest, "", managerCandidateError(coreruntime.CodeCandidateInvalid)
	}
	// A custom binary is a Core candidate only. Neither its raw identity nor a
	// matching manager IPC major grants manager eligibility.
	if strings.HasPrefix(loaded.Build.BuildID, "custom-") || !loaded.Build.Official() ||
		!loadedManifest.AutoEligible {
		return candidate, manifest, "", managerCandidateError(coreruntime.CodeCandidateInvalid)
	}
	ipc := managerCandidateIPC()
	if loadedManifest.ManagerIPC.Validate() != nil ||
		loadedManifest.ManagerIPC.Major != ipc.Major ||
		loadedManifest.ManagerIPC.Minor < ipc.Minor {
		return candidate, manifest, "", managerCandidateError(coreruntime.CodeCandidateInvalid)
	}
	for _, capability := range managerSuccessorCapabilities() {
		if !hasCapability(loadedManifest.Capabilities, capability) {
			return candidate, manifest, "", managerCandidateError(coreruntime.CodeCapabilityMissing)
		}
	}

	// Hash the bytes that are actually on disk now. LoadCandidate already
	// validated private permissions and decoded this manifest; re-decoding the
	// captured bytes proves the digest still describes that verified identity
	// instead of a replacement that appeared after verification.
	raw, err := platform.ReadPrivateFile(loaded.ManifestPath, maxManagerManifestBytes)
	if err != nil {
		return candidate, manifest, "", managerCandidateError(coreruntime.CodeCandidateInvalid)
	}
	current, err := coreruntime.DecodeRuntimeManifest(raw, path)
	if err != nil || !reflect.DeepEqual(current, loadedManifest) {
		return candidate, manifest, "", managerCandidateError(coreruntime.CodeCandidateInvalid)
	}
	sum := sha256.Sum256(raw)
	return loaded, loadedManifest, hex.EncodeToString(sum[:]), nil
}

// managerCandidateError keeps the existing redacted staging vocabulary, so a
// caller cannot mistake a path, digest or file content for a stable code.
func managerCandidateError(code string) error {
	return &coreruntime.StageError{Code: code}
}

// spawnOutcome classifies the predecessor's one successor launch attempt. A
// spawn error is never assumed to mean "nothing was created": only
// spawnOutcomeNotCreated may be terminalized by the old sole writer.
type spawnOutcome string

const (
	spawnOutcomeNotCreated spawnOutcome = "not_created"
	spawnOutcomeStarted    spawnOutcome = "started"
	spawnOutcomeUnknown    spawnOutcome = "unknown"
)

// ErrHandoffSpawnFailed reports that the predecessor proved no live successor
// exists and terminalized the original operation as failed. It is a shared
// declaration so the CLI error mapping compiles on every platform.
var ErrHandoffSpawnFailed = errors.New("supervisor handoff successor spawn failed")

// spawnSuccessorOverride is a deterministic test seam for the exit path. It is
// nil in production, which always runs the platform successor launcher against
// the fixed private argv.
var spawnSuccessorOverride func(*Server, HandoffBinding) (spawnOutcome, error)

// SuccessorArgv builds the one fixed successor argv. It is deliberately built
// from the frozen binding, the selected private versions layout and whichever
// single Core payload that version directory publishes: no caller executable,
// argv tail, PID, FD or environment token is accepted, and the result is exactly
// what `supervise run` parses. The predecessor's spawnSuccessor and the
// process-level child proof use this same function, so a test cannot pass with
// an argv the real spawn would not produce.
func SuccessorArgv(paths platform.RuntimePaths, binding HandoffBinding, test bool) ([]string, error) {
	if _, err := lifecycle.ParseOperationID(binding.OperationID.String()); err != nil ||
		!sha256Digest(binding.RequestDigest) || binding.SuccessorBuild.Validate() != nil ||
		!binding.SuccessorBuild.Official() || !sha256Digest(binding.ManifestSHA256) {
		return nil, ErrHandoffStartupRefused
	}
	if paths.VersionsDir == "" || !filepath.IsAbs(paths.VersionsDir) {
		return nil, ErrHandoffStartupRefused
	}
	path, err := coreruntime.CoreExecutablePath(filepath.Join(paths.VersionsDir, binding.SuccessorBuild.BuildID))
	if err != nil || filepath.Dir(filepath.Dir(path)) != paths.VersionsDir {
		return nil, ErrHandoffStartupRefused
	}
	args := []string{
		path, "supervise", "run",
		"--handoff-operation-id", binding.OperationID.String(),
		"--handoff-request-digest", binding.RequestDigest,
		"--handoff-accepted-revision", binding.AcceptedRevision.String(),
	}
	if test {
		// The isolated root is a test-mode-only, absolute path argument; it
		// never carries an executable or an arbitrary argv tail.
		if paths.Root == "" || !filepath.IsAbs(paths.Root) {
			return nil, ErrHandoffStartupRefused
		}
		args = append(args, "--test-runtime-root", paths.Root)
	}
	return args, nil
}
