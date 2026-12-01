package coreruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"sluice/internal/config"
	"sluice/internal/credentials"
	"sluice/internal/jsonstrict"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
	"sluice/internal/privacy/pii/guardort"
	"sluice/internal/session"
	"sluice/internal/store"
)

// Stable staging failure categories. They never contain source paths, digests
// or file content.
const (
	CodeRuntimeUnsupported   = "runtime_unsupported"
	CodeSourceInvalid        = "source_invalid"
	CodeSourceChanged        = "source_changed"
	CodeSignatureInvalid     = "signature_invalid"
	CodeBundleMismatch       = "bundle_mismatch"
	CodeTeamMismatch         = "team_mismatch"
	CodeReleaseInvalid       = "release_manifest_invalid"
	CodeContractInvalid      = "app_contract_invalid"
	CodeCodeDigestMismatch   = "code_digest_mismatch"
	CodeBinaryDigestMismatch = "binary_digest_mismatch"
	CodeRuntimeIO            = "runtime_io"
	CodeVersionExists        = "runtime_version_exists"
	CodeCandidateInvalid     = "candidate_invalid"
	CodeSettingsInvalid      = "settings_invalid"
)

// StageError is a fixed, redacted staging failure. Code and the reported text
// stay a closed, path-free vocabulary; an optional cause is never rendered and
// exists only so a caller can distinguish a cancelled staging pass from a
// genuine source change without trusting its own context state.
type StageError struct {
	Code  string
	cause error
}

func (e *StageError) Error() string { return e.Code }

// Unwrap exposes only the non-textual cause to errors.Is/errors.As.
func (e *StageError) Unwrap() error { return e.cause }

func stageError(code string) error { return &StageError{Code: code} }

// stageErrorCause keeps the redacted failure token while preserving the
// distinguishable cause of an interrupted staging pass.
func stageErrorCause(code string, cause error) error {
	return &StageError{Code: code, cause: cause}
}

// Production Bundle/Team anchors. They are public release facts, not keychain
// or signing credentials; the actual signature is still verified by codesign.
const (
	// The current Sluice bundle identity. The previous ModelRouter bundle is a
	// different product identity; it is never accepted as this App's signer.
	OfficialBundleID = "local.sluice.gui"
	OfficialTeamID   = "XD63JV858G"
)

// SignatureIdentity is the signed object identity returned by a verifier.
type SignatureIdentity struct {
	Identifier string
	TeamID     string
}

// SignatureVerifier is the narrow trust boundary. Production uses codesign on
// the actual app; tests may supply an explicit fixture verifier without turning
// any environment variable into a trust switch.
type SignatureVerifier func(context.Context, string) (SignatureIdentity, error)

// TrustPolicy binds an expected signed App identity to its verifier.
type TrustPolicy struct {
	BundleID string
	TeamID   string
	Verify   SignatureVerifier
	fixture  fixturePolicy
}

// ProductionTrustPolicy returns the release identity used by the bundled App.
func ProductionTrustPolicy() TrustPolicy {
	return TrustPolicy{BundleID: OfficialBundleID, TeamID: OfficialTeamID}
}

// AppSource is one canonical App bundle selected by the caller.
type AppSource struct{ Path string }

// Candidate is the bounded, publishable runtime version description. Path points
// only at the immutable private copy, never at the delivery App.
type Candidate struct {
	CandidateID      string              `json:"candidate_id"`
	Path             string              `json:"path"`
	ManifestPath     string              `json:"manifest_path"`
	Build            lifecycle.Build     `json:"build"`
	Formats          lifecycle.FormatSet `json:"formats"`
	AutoEligible     bool                `json:"auto_eligible"`
	SettingsRevision string              `json:"settings_revision,omitempty"`
}

const (
	maxContractBytes   = 256 << 10
	maxReleaseBytes    = 1 << 20
	maxManifestBytes   = 64 << 10
	maxSettingsBytes   = 64 << 10
	maxCandidateBytes  = 64 << 10
	maxRuntimeFileSize = maxMachOBytes
)

type releaseBuild struct {
	Version          string `json:"version"`
	Commit           string `json:"commit"`
	BinaryDigestKind string `json:"binary_digest_kind"`
	Verification     struct {
		Status      string          `json:"status"`
		Scope       string          `json:"scope"`
		Commit      string          `json:"commit"`
		SourceClean bool            `json:"source_clean"`
		Gates       json.RawMessage `json:"gates"`
	} `json:"verification"`
	Binaries map[string]string `json:"binaries"`
	// coreName is the one accepted Core key, derived from Binaries after the
	// decode. It is never read from JSON.
	coreName string
}

// Stage validates the actual signed App, copies the fixed Core executable
// into a new private version directory, verifies the copied bytes and publishes
// it atomically. An existing version directory is never overwritten.
func Stage(ctx context.Context, source AppSource, paths platform.RuntimePaths, trust TrustPolicy) (Candidate, error) {
	return withVerifiedApp(ctx, source, paths, trust, func(ctx context.Context, app verifiedApp) (Candidate, error) {
		return publishVersion(ctx, paths, app.router, app.size, app.manifest.Build.BinarySHA256, true, app.manifest, app.check, "", app.path, app.manifestRaw)
	})
}

type verifiedApp struct {
	path        string
	router      *os.File
	size        int64
	manifest    Manifest
	manifestRaw []byte
	check       func() error
}

// withVerifiedApp keeps the bounded private snapshot alive through its only
// consumers: Core staging and candidate-bound optional attachment repair.
func withVerifiedApp(ctx context.Context, source AppSource, paths platform.RuntimePaths, trust TrustPolicy, use func(context.Context, verifiedApp) (Candidate, error)) (Candidate, error) {
	if !provenanceSupported() {
		return Candidate{}, stageError(CodeRuntimeUnsupported)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateRuntimePaths(paths); err != nil {
		return Candidate{}, err
	}
	if err := ctx.Err(); err != nil {
		return Candidate{}, stageErrorCause(CodeSourceChanged, err)
	}
	sourceApp, _, err := canonicalAppSource(source.Path)
	if err != nil {
		return Candidate{}, err
	}
	appPath, cleanupSnapshot, err := snapshotApp(ctx, sourceApp, paths)
	if err != nil {
		return Candidate{}, err
	}
	defer cleanupSnapshot()
	routerPath, err := coreExecutablePath(filepath.Join(appPath, "Contents", "MacOS"), CodeSourceInvalid)
	if err != nil {
		return Candidate{}, err
	}
	router, routerInfo, err := openSourceExecutable(routerPath)
	if err != nil {
		return Candidate{}, err
	}
	defer router.Close()

	contractRaw, err := readSourceFile(filepath.Join(appPath, "Contents", "Resources", "core-runtime-contract.json"), maxContractBytes)
	if err != nil {
		return Candidate{}, err
	}
	contract, err := DecodeAppContract(contractRaw)
	if err != nil {
		return Candidate{}, stageError(CodeContractInvalid)
	}
	metadata, err := readStageMetadata(sourceApp, appPath, paths, trust, router, contract)
	if err != nil {
		return Candidate{}, err
	}
	preCodeHash, err := CodeSHA256(router)
	if err != nil || preCodeHash != contract.CodeSHA256 || preCodeHash != metadata.codeSHA256 {
		return Candidate{}, stageError(CodeCodeDigestMismatch)
	}
	preRawHash, err := hashRawReader(router, routerInfo.Size())
	if err != nil {
		return Candidate{}, stageError(CodeBinaryDigestMismatch)
	}

	if metadata.verify != nil {
		if err := metadata.verify(); err != nil {
			return Candidate{}, err
		}
	} else {
		if trust.BundleID == "" || trust.TeamID == "" {
			return Candidate{}, stageError(CodeBundleMismatch)
		}
		var identity SignatureIdentity
		if trust.Verify != nil {
			identity, err = trust.Verify(ctx, appPath)
		} else {
			identity, err = defaultAppVerifier(ctx, appPath, trust.BundleID, trust.TeamID)
		}
		if err != nil {
			return Candidate{}, err
		}
		if identity.Identifier != trust.BundleID {
			return Candidate{}, stageError(CodeBundleMismatch)
		}
		if identity.TeamID != trust.TeamID {
			return Candidate{}, stageError(CodeTeamMismatch)
		}
	}

	if err := ctx.Err(); err != nil {
		return Candidate{}, stageErrorCause(CodeSourceChanged, err)
	}
	postContract, err := readSourceFile(filepath.Join(appPath, "Contents", "Resources", "core-runtime-contract.json"), maxContractBytes)
	if err != nil || !bytes.Equal(postContract, contractRaw) {
		return Candidate{}, stageError(CodeSourceChanged)
	}
	postRelease, err := readSourceFile(filepath.Join(appPath, "Contents", "Resources", metadata.name), maxReleaseBytes)
	if err != nil || !bytes.Equal(postRelease, metadata.raw) {
		return Candidate{}, stageError(CodeSourceChanged)
	}
	codeHash, err := CodeSHA256(router)
	if err != nil || codeHash != preCodeHash {
		return Candidate{}, stageError(CodeSourceChanged)
	}
	rawHash, err := hashRawReader(router, routerInfo.Size())
	if err != nil || rawHash != preRawHash {
		return Candidate{}, stageError(CodeSourceChanged)
	}
	build := lifecycle.Build{
		Version:      contract.Version,
		Commit:       contract.Commit,
		CodeSHA256:   contract.CodeSHA256,
		BinarySHA256: rawHash,
		BuildID:      contract.Commit + "-" + rawHash,
	}
	if build.Validate() != nil {
		return Candidate{}, stageError(CodeContractInvalid)
	}
	manifest := Manifest{
		SchemaVersion:   manifestSchemaVersion,
		Build:           build,
		OS:              contract.OS,
		Arch:            contract.Arch,
		MinSystem:       contract.MinSystem,
		ManagerIPC:      contract.ManagerIPC,
		Capabilities:    append([]string(nil), contract.Capabilities...),
		ControlContract: contract.ControlContract,
		Formats:         contract.Formats,
		AutoEligible:    true,
		Pairing:         contract.Pairing,
	}
	if manifest.Validate() != nil {
		return Candidate{}, stageError(CodeContractInvalid)
	}
	snapshotCheck := func() error {
		info, err := os.Lstat(routerPath)
		if err != nil || info.Mode()&os.ModeSymlink != 0 ||
			!os.SameFile(info, routerInfo) || info.Size() != routerInfo.Size() ||
			!info.ModTime().Equal(routerInfo.ModTime()) {
			return stageError(CodeSourceChanged)
		}
		current, err := router.Stat()
		if err != nil || current.Size() != routerInfo.Size() || !current.ModTime().Equal(routerInfo.ModTime()) {
			return stageError(CodeSourceChanged)
		}
		return nil
	}
	if err := snapshotCheck(); err != nil {
		return Candidate{}, err
	}
	manifestRaw, err := metadata.encode(manifest)
	if err != nil {
		return Candidate{}, err
	}
	return use(ctx, verifiedApp{
		path: appPath, router: router, size: routerInfo.Size(),
		manifest: manifest, manifestRaw: manifestRaw, check: snapshotCheck,
	})
}

// StageCustom reads one native-captured private settings snapshot, stages its
// existing absolute router_path and marks the result non-official. It accepts no
// argv, command or arbitrary path other than that captured field.
func StageCustom(ctx context.Context, source string, paths platform.RuntimePaths) (Candidate, error) {
	if !provenanceSupported() {
		return Candidate{}, stageError(CodeRuntimeUnsupported)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateRuntimePaths(paths); err != nil {
		return Candidate{}, err
	}
	settings, revision, err := readCustomSettings(source)
	if err != nil {
		return Candidate{}, err
	}
	routerPath, err := canonicalCustomRouter(settings.RouterPath)
	if err != nil {
		return Candidate{}, err
	}
	router, routerInfo, err := openSourceExecutable(routerPath)
	if err != nil {
		return Candidate{}, err
	}
	defer router.Close()
	if mode, _ := BinaryBuildMode(router); mode == BuildModeFixture {
		return Candidate{}, stageError(CodeCandidateInvalid)
	}

	rawHash, err := hashRawReader(router, routerInfo.Size())
	if err != nil {
		return Candidate{}, stageError(CodeBinaryDigestMismatch)
	}
	build := lifecycle.Build{
		Version:      "custom",
		Commit:       "",
		CodeSHA256:   rawHash,
		BinarySHA256: rawHash,
		BuildID:      "custom-" + rawHash,
	}
	if build.Validate() != nil {
		return Candidate{}, stageError(CodeSettingsInvalid)
	}
	manifest := Manifest{
		SchemaVersion: manifestSchemaVersion,
		Build:         build,
		OS:            "darwin",
		Arch:          "arm64",
		MinSystem:     "26.0",
		ManagerIPC:    lifecycle.ManagerIPC{Major: 1, Minor: 0},
		Capabilities:  []string{"custom"},
		ControlContract: lifecycle.ControlContract{
			Snapshot:      lifecycle.ControlSnapshotV1,
			Configuration: lifecycle.ControlConfigurationV1,
		},
		Formats:      runtimeFormats(),
		AutoEligible: false,
		Pairing:      lifecycle.Pairing{},
	}
	if manifest.Validate() != nil {
		return Candidate{}, stageError(CodeSettingsInvalid)
	}
	snapshot := func() error {
		info, err := os.Lstat(routerPath)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return stageError(CodeSourceChanged)
		}
		current, err := os.Stat(routerPath)
		if err != nil || !os.SameFile(routerInfo, current) || current.Size() != routerInfo.Size() ||
			!current.ModTime().Equal(routerInfo.ModTime()) {
			return stageError(CodeSourceChanged)
		}
		return nil
	}
	if err := snapshot(); err != nil {
		return Candidate{}, err
	}
	manifestRaw, err := json.Marshal(manifest)
	if err != nil {
		return Candidate{}, stageError(CodeRuntimeIO)
	}
	return publishVersion(ctx, paths, router, routerInfo.Size(), rawHash, false, manifest, snapshot, revision.String(), "", manifestRaw)
}

// VerifyCandidate revalidates one published private version without executing
// it. It checks the fixed layout, private modes, manifest identity and both
// raw/code digests from the actual file.
// LoadCandidate reads and fully re-verifies one executable published in the
// private versions/<build-id>/ layout. A version published before the rename
// keeps the historical router basename; exactly one Core payload must exist.
// It returns the complete manifest so the Core startup seam can adopt verified
// formats/control/capabilities without reimplementing staging or digest logic.
func LoadCandidate(executablePath string) (Candidate, Manifest, error) {
	if !provenanceSupported() {
		return Candidate{}, Manifest{}, stageError(CodeRuntimeUnsupported)
	}
	if executablePath == "" || !filepath.IsAbs(executablePath) ||
		filepath.Clean(executablePath) != executablePath ||
		!platform.IsCoreExecutableName(filepath.Base(executablePath)) {
		return Candidate{}, Manifest{}, stageError(CodeCandidateInvalid)
	}
	versionDir := filepath.Dir(executablePath)
	if filepath.Base(filepath.Dir(versionDir)) != platform.VersionsDirName {
		return Candidate{}, Manifest{}, stageError(CodeCandidateInvalid)
	}
	resolved, err := CoreExecutablePath(versionDir)
	if err != nil || resolved != executablePath {
		return Candidate{}, Manifest{}, stageError(CodeCandidateInvalid)
	}
	manifestPath := filepath.Join(versionDir, platform.RuntimeManifestName)
	raw, err := platform.ReadPrivateFile(manifestPath, maxManifestBytes)
	if err != nil {
		return Candidate{}, Manifest{}, stageError(CodeCandidateInvalid)
	}
	manifest, err := DecodeRuntimeManifest(raw, executablePath)
	if err != nil {
		return Candidate{}, Manifest{}, stageError(CodeCandidateInvalid)
	}
	candidate := Candidate{
		CandidateID:  manifest.Build.BuildID,
		Path:         executablePath,
		ManifestPath: manifestPath,
		Build:        manifest.Build,
		Formats:      manifest.Formats,
		AutoEligible: manifest.AutoEligible,
	}
	if err := VerifyCandidate(candidate); err != nil {
		return Candidate{}, Manifest{}, err
	}
	return candidate, manifest, nil
}

func VerifyCandidate(candidate Candidate) error {
	if !provenanceSupported() {
		return stageError(CodeRuntimeUnsupported)
	}
	if candidate.Build.Validate() != nil || candidate.CandidateID != candidate.Build.BuildID ||
		candidate.Path == "" || !filepath.IsAbs(candidate.Path) ||
		filepath.Clean(candidate.Path) != candidate.Path ||
		!platform.IsCoreExecutableName(filepath.Base(candidate.Path)) ||
		filepath.Base(filepath.Dir(candidate.Path)) != candidate.Build.BuildID ||
		filepath.Base(filepath.Dir(filepath.Dir(candidate.Path))) != platform.VersionsDirName {
		return stageError(CodeCandidateInvalid)
	}
	resolved, err := CoreExecutablePath(filepath.Dir(candidate.Path))
	if err != nil || resolved != candidate.Path {
		return stageError(CodeCandidateInvalid)
	}
	manifestPath := filepath.Join(filepath.Dir(candidate.Path), platform.RuntimeManifestName)
	if candidate.ManifestPath != manifestPath {
		return stageError(CodeCandidateInvalid)
	}
	if err := platform.VerifyRuntimeDir(filepath.Dir(candidate.Path)); err != nil {
		return stageError(CodeCandidateInvalid)
	}
	if err := platform.VerifyRuntimeDir(filepath.Dir(filepath.Dir(candidate.Path))); err != nil {
		return stageError(CodeCandidateInvalid)
	}
	if err := platform.VerifyRuntimeExecutable(candidate.Path); err != nil {
		return stageError(CodeCandidateInvalid)
	}
	raw, err := platform.ReadPrivateFile(manifestPath, maxManifestBytes)
	if err != nil {
		return stageError(CodeCandidateInvalid)
	}
	manifest, err := DecodeRuntimeManifest(raw, candidate.Path)
	if err != nil {
		return stageError(CodeCandidateInvalid)
	}
	if manifest.Build != candidate.Build || manifest.AutoEligible != candidate.AutoEligible ||
		manifest.Formats != candidate.Formats {
		return stageError(CodeCandidateInvalid)
	}
	f, info, err := openSourceExecutable(candidate.Path)
	if err != nil {
		return stageError(CodeCandidateInvalid)
	}
	defer f.Close()
	if _, err := decodeRuntimeManifest(raw, f, candidate.Path); err != nil {
		return err
	}
	return verifyCandidateDigest(candidate, f, info)
}

// verifyCandidateDigest rechecks the recorded build digests against one open
// artifact handle. Callers that also make a decision from the bytes must share
// the handle, so the approved bytes cannot be swapped between checks.
func verifyCandidateDigest(candidate Candidate, f io.ReaderAt, info os.FileInfo) error {
	binaryHash, err := hashRawReader(f, info.Size())
	if err != nil || binaryHash != candidate.Build.BinarySHA256 {
		return stageError(CodeBinaryDigestMismatch)
	}
	if candidate.Build.Official() {
		codeHash, err := CodeSHA256(f)
		if err != nil || codeHash != candidate.Build.CodeSHA256 {
			return stageError(CodeCodeDigestMismatch)
		}
	} else if candidate.Build.CodeSHA256 != binaryHash {
		return stageError(CodeBinaryDigestMismatch)
	}
	return nil
}

func validateRuntimePaths(paths platform.RuntimePaths) error {
	if paths.Root == "" || paths.VersionsDir == "" || !filepath.IsAbs(paths.Root) ||
		filepath.Dir(paths.VersionsDir) != paths.Root ||
		filepath.Base(paths.VersionsDir) != platform.VersionsDirName {
		return stageError(CodeRuntimeIO)
	}
	if err := platform.VerifyRuntimeDir(paths.Root); err != nil {
		return stageError(CodeRuntimeIO)
	}
	if err := platform.VerifyRuntimeDir(paths.VersionsDir); err != nil {
		return stageError(CodeRuntimeIO)
	}
	return nil
}

func canonicalAppSource(path string) (string, os.FileInfo, error) {
	if path == "" || !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return "", nil, stageError(CodeSourceInvalid)
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() ||
		info.Mode().Perm()&0o022 != 0 {
		return "", nil, stageError(CodeSourceInvalid)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || !strings.HasSuffix(strings.ToLower(resolved), ".app") {
		return "", nil, stageError(CodeSourceInvalid)
	}
	resolved = filepath.Clean(resolved)
	stat, err := os.Stat(resolved)
	if err != nil || !stat.IsDir() || stat.Mode().Perm()&0o022 != 0 {
		return "", nil, stageError(CodeSourceInvalid)
	}
	return resolved, stat, nil
}

func canonicalCustomRouter(path string) (string, error) {
	if path == "" || !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return "", stageError(CodeSettingsInvalid)
	}
	for _, r := range path {
		if r < 0x20 || r == 0x7f {
			return "", stageError(CodeSettingsInvalid)
		}
	}
	for _, part := range strings.Split(filepath.Clean(path), string(filepath.Separator)) {
		if part == "." || part == ".." {
			return "", stageError(CodeSettingsInvalid)
		}
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", stageError(CodeSourceInvalid)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", stageError(CodeSourceInvalid)
	}
	return filepath.Clean(resolved), nil
}

func openSourceExecutable(path string) (*os.File, os.FileInfo, error) {
	f, err := platform.OpenRegularNoFollow(path)
	if err != nil {
		return nil, nil, stageError(CodeSourceInvalid)
	}
	info, err := f.Stat()
	if err != nil || info.Size() <= 0 || info.Size() > maxRuntimeFileSize ||
		info.Mode().Perm()&0o022 != 0 || info.Mode().Perm()&0o111 == 0 {
		f.Close()
		return nil, nil, stageError(CodeSourceInvalid)
	}
	return f, info, nil
}

func readSourceFile(path string, max int64) ([]byte, error) {
	f, err := platform.OpenRegularNoFollow(path)
	if err != nil {
		return nil, stageError(CodeSourceInvalid)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() > max || info.Mode().Perm()&0o022 != 0 {
		return nil, stageError(CodeSourceInvalid)
	}
	raw, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(raw)) > max {
		return nil, stageError(CodeSourceInvalid)
	}
	return raw, nil
}

func decodeReleaseBuild(raw []byte) (releaseBuild, error) {
	if len(raw) == 0 || len(raw) > maxReleaseBytes || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return releaseBuild{}, stageError(CodeReleaseInvalid)
	}
	var release releaseBuild
	if json.Unmarshal(raw, &release) != nil {
		return releaseBuild{}, stageError(CodeReleaseInvalid)
	}
	verified := release.Verification.Status == "passed"
	if release.Verification.Status == "not_run" && release.Verification.Scope == "external" {
		// Distribution builds can run regression outside Cloud. This marker
		// makes no claim of test success; signature, source and digest checks
		// still establish runtime provenance. Publication verifies regression.
		var gates []json.RawMessage
		verified = json.Unmarshal(release.Verification.Gates, &gates) == nil && gates != nil && len(gates) == 0
	}
	coreName, coreOK := releaseCoreName(release.Binaries)
	if !boundedText(release.Version, 128) || !hex40(release.Commit) ||
		release.BinaryDigestKind != "unsigned_macho_sha256" ||
		!verified || release.Verification.Commit != release.Commit ||
		!release.Verification.SourceClean || !coreOK || len(release.Binaries) != 2 ||
		!hex64(release.Binaries[coreName]) || !hex64(release.Binaries["sluice-gui"]) {
		return releaseBuild{}, stageError(CodeReleaseInvalid)
	}
	release.coreName = coreName
	return release, nil
}

// releaseCoreNames are the one Core executable key each App generation writes
// into release-build.json. They are stable release identities, not the current
// runtime layout: Sluice writes sluice, ModelRouter wrote model-router, and the
// oldest LocalLLMRouter wrote router. Every generation stays readable, but one
// manifest may name exactly one of them.
var releaseCoreNames = [...]string{"sluice", "model-router", "router"}

// releaseCoreName accepts exactly one Core executable key. A manifest naming
// more than one generation is ambiguous, and one naming none carries no Core
// identity.
func releaseCoreName(binaries map[string]string) (string, bool) {
	found := ""
	for _, name := range releaseCoreNames {
		if _, ok := binaries[name]; ok {
			if found != "" {
				return "", false
			}
			found = name
		}
	}
	return found, found != ""
}

func hashRawReader(r io.ReaderAt, size int64) (string, error) {
	if size <= 0 || size > maxRuntimeFileSize {
		return "", stageError(CodeBinaryDigestMismatch)
	}
	digest := sha256.New()
	n, err := io.Copy(digest, io.NewSectionReader(r, 0, size))
	if err != nil || n != size {
		return "", stageError(CodeBinaryDigestMismatch)
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

const (
	maxSnapshotFiles = 200000
	maxSnapshotBytes = 4 << 30
)

var (
	stageCopy      = func(dst io.Writer, src io.Reader) (int64, error) { return io.Copy(dst, src) }
	stageFileSync  = func(f *os.File) error { return f.Sync() }
	stageDirSync   = func(path string) error { return syncDirectory(path) }
	stageRename    = func(from, to string) error { return renameNoReplace(from, to) }
	stageRemoveAll = func(path string) error { return os.RemoveAll(path) }

	// Snapshot budgets and the pre-open barrier are unexported dependencies for
	// deterministic replacement/growth tests. Production uses the fixed limits
	// and a nil barrier.
	snapshotFileBudget = maxSnapshotFiles
	snapshotByteBudget = int64(maxSnapshotBytes)
	snapshotBeforeOpen func(string)
	snapshotBeforeCopy func(string)
)

type snapshotBudget struct {
	files int
	bytes int64
	links []snapshotLink
}

type snapshotLink struct {
	rel    string
	target string
}

func snapshotApp(ctx context.Context, sourceApp string, paths platform.RuntimePaths) (string, func(), error) {
	root, err := os.MkdirTemp(paths.Root, ".app-snapshot-")
	if err != nil {
		return "", nil, stageError(CodeRuntimeIO)
	}
	cleanup := func() { _ = stageRemoveAll(root) }
	if err := os.Chmod(root, 0o700); err != nil {
		cleanup()
		return "", nil, stageError(CodeRuntimeIO)
	}
	if err := platform.VerifyRuntimeDir(root); err != nil {
		cleanup()
		return "", nil, stageError(CodeRuntimeIO)
	}
	app := filepath.Join(root, "App.app")
	if err := os.Mkdir(app, 0o700); err != nil {
		cleanup()
		return "", nil, stageError(CodeRuntimeIO)
	}
	if err := copyAppTree(ctx, sourceApp, app); err != nil {
		cleanup()
		return "", nil, err
	}
	return app, cleanup, nil
}

// copyAppTree traverses the source with os.Root handles and writes only through
// a destination os.Root. No path-string check is followed by an unrooted open.
func copyAppTree(ctx context.Context, sourceApp, destApp string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	source, err := os.OpenRoot(sourceApp)
	if err != nil {
		return stageError(CodeSourceInvalid)
	}
	defer source.Close()
	dest, err := os.OpenRoot(destApp)
	if err != nil {
		return stageError(CodeRuntimeIO)
	}
	defer dest.Close()
	budget := &snapshotBudget{}
	if err := copySnapshotRoot(ctx, source, dest, ".", budget); err != nil {
		return err
	}
	return validateSnapshotLinks(dest, budget.links)
}

// validateSnapshotLinks resolves every copied link through the destination Root
// before any external codesign access. It follows relative link chains without
// ever opening an unrooted path and rejects any composition that would ascend
// above the snapshot root or resolve to a special file.
func validateSnapshotLinks(root *os.Root, links []snapshotLink) error {
	for _, link := range links {
		if err := resolveSnapshotLink(root, link.rel, link.target); err != nil {
			return err
		}
	}
	return nil
}

func resolveSnapshotLink(root *os.Root, rel, target string) error {
	if target == "" || filepath.IsAbs(target) || strings.ContainsRune(target, 0) {
		return stageError(CodeSourceInvalid)
	}
	separator := string(filepath.Separator)
	components := splitSnapshotPath(filepath.Dir(rel))
	components = append(components, splitSnapshotPath(target)...)
	var resolved []string
	steps := 0
	for i := 0; i < len(components); i++ {
		component := components[i]
		switch component {
		case "", ".":
			continue
		case "..":
			if len(resolved) == 0 {
				return stageError(CodeSourceInvalid)
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}
		next := append(append([]string(nil), resolved...), component)
		candidate := strings.Join(next, separator)
		info, err := root.Lstat(candidate)
		if err != nil {
			return stageError(CodeSourceInvalid)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			steps++
			if steps > 64 {
				return stageError(CodeSourceInvalid)
			}
			linkTarget, err := root.Readlink(candidate)
			if err != nil || linkTarget == "" || filepath.IsAbs(linkTarget) || strings.ContainsRune(linkTarget, 0) {
				return stageError(CodeSourceInvalid)
			}
			rest := append([]string(nil), components[i+1:]...)
			components = append(splitSnapshotPath(linkTarget), rest...)
			i = -1
			continue
		}
		if i < len(components)-1 && !info.IsDir() {
			return stageError(CodeSourceInvalid)
		}
		if i == len(components)-1 && !info.IsDir() && !info.Mode().IsRegular() {
			return stageError(CodeSourceInvalid)
		}
		resolved = append(resolved, component)
	}
	return nil
}

func splitSnapshotPath(value string) []string {
	if value == "" {
		return nil
	}
	// Do not clean: "a/../outside" must be resolved component by component so a
	// symlink named "a" is honored before the following ".." is applied.
	return strings.Split(value, string(filepath.Separator))
}

func copySnapshotRoot(ctx context.Context, source, dest *os.Root, rel string, budget *snapshotBudget) error {
	dir, err := source.Open(".")
	if err != nil {
		return stageError(CodeSourceInvalid)
	}
	entries, err := dir.ReadDir(-1)
	closeErr := dir.Close()
	if err != nil || closeErr != nil {
		return stageError(CodeSourceInvalid)
	}
	for _, entry := range entries {
		name := entry.Name()
		childRel := name
		if rel != "." {
			childRel = filepath.Join(rel, name)
		}
		if err := copySnapshotEntry(ctx, source, dest, childRel, name, budget); err != nil {
			return err
		}
	}
	return nil
}

func copySnapshotEntry(ctx context.Context, source, dest *os.Root, rel, name string, budget *snapshotBudget) error {
	before, err := source.Lstat(name)
	if err != nil {
		return stageError(CodeSourceInvalid)
	}
	if snapshotBeforeOpen != nil {
		snapshotBeforeOpen(rel)
	}
	switch {
	case before.Mode()&os.ModeSymlink != 0:
		target, err := source.Readlink(name)
		if err != nil || !safeInternalSymlink(rel, target) {
			return stageError(CodeSourceInvalid)
		}
		after, err := source.Lstat(name)
		if err != nil || after.Mode()&os.ModeSymlink == 0 || !os.SameFile(before, after) {
			return stageError(CodeSourceChanged)
		}
		if err := dest.Symlink(target, name); err != nil {
			return stageError(CodeRuntimeIO)
		}
		budget.links = append(budget.links, snapshotLink{rel: rel, target: target})
		return nil
	case before.IsDir():
		if before.Mode().Perm()&0o022 != 0 {
			return stageError(CodeSourceInvalid)
		}
		childSource, err := source.OpenRoot(name)
		if err != nil {
			return stageError(CodeSourceChanged)
		}
		defer childSource.Close()
		opened, err := childSource.Open(".")
		if err != nil {
			return stageError(CodeSourceChanged)
		}
		openedInfo, statErr := opened.Stat()
		closeErr := opened.Close()
		if statErr != nil || closeErr != nil || !openedInfo.IsDir() || !os.SameFile(before, openedInfo) {
			return stageError(CodeSourceChanged)
		}
		if err := dest.Mkdir(name, 0o700); err != nil {
			return stageError(CodeRuntimeIO)
		}
		childDest, err := dest.OpenRoot(name)
		if err != nil {
			return stageError(CodeRuntimeIO)
		}
		defer childDest.Close()
		return copySnapshotRoot(ctx, childSource, childDest, rel, budget)
	case before.Mode().IsRegular():
		if before.Mode().Perm()&0o022 != 0 {
			return stageError(CodeSourceInvalid)
		}
		reader, err := openSnapshotRead(source, name)
		if err != nil {
			return stageError(CodeSourceChanged)
		}
		defer reader.Close()
		openedInfo, statErr := reader.Stat()
		if statErr != nil || !openedInfo.Mode().IsRegular() || !os.SameFile(before, openedInfo) ||
			openedInfo.Size() != before.Size() {
			return stageError(CodeSourceChanged)
		}
		if snapshotBeforeCopy != nil {
			snapshotBeforeCopy(rel)
		}
		budget.files++
		if budget.files > snapshotFileBudget {
			return stageError(CodeSourceInvalid)
		}
		remaining := snapshotByteBudget - budget.bytes
		if remaining <= 0 || openedInfo.Size() > remaining {
			return stageError(CodeSourceInvalid)
		}
		mode := os.FileMode(0o600)
		if openedInfo.Mode().Perm()&0o111 != 0 {
			mode = 0o700
		}
		writer, err := dest.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return stageError(CodeRuntimeIO)
		}
		if err := writer.Chmod(mode); err != nil {
			writer.Close()
			return stageError(CodeRuntimeIO)
		}
		limited := io.LimitReader(contextReader{ctx: ctx, reader: reader}, remaining+1)
		copied, copyErr := stageCopy(writer, limited)
		syncErr := writer.Sync()
		closeWriter := writer.Close()
		if copyErr != nil {
			if errors.Is(copyErr, context.Canceled) || errors.Is(copyErr, context.DeadlineExceeded) {
				return copyErr
			}
			return stageError(CodeRuntimeIO)
		}
		if syncErr != nil || closeWriter != nil || copied != openedInfo.Size() || copied > remaining {
			return stageError(CodeRuntimeIO)
		}
		budget.bytes += copied
		return nil
	default:
		return stageError(CodeSourceInvalid)
	}
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func safeInternalSymlink(rel, target string) bool {
	if target == "" || filepath.IsAbs(target) || strings.ContainsRune(target, 0) {
		return false
	}
	resolved := filepath.Clean(filepath.Join(filepath.Dir(rel), target))
	if resolved == ".." || strings.HasPrefix(resolved, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

func reuseExistingCandidate(target, versionsDir string, manifest Manifest, manifestRaw []byte, settingsRevision string) (Candidate, bool, error) {
	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return Candidate{}, false, nil
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return Candidate{}, false, stageError(CodeVersionExists)
	}
	manifestPath := filepath.Join(target, platform.RuntimeManifestName)
	raw, err := platform.ReadPrivateFile(manifestPath, maxManifestBytes)
	if err != nil {
		return Candidate{}, false, stageError(CodeVersionExists)
	}
	storedPath, err := CoreExecutablePath(target)
	if err != nil {
		return Candidate{}, false, stageError(CodeVersionExists)
	}
	stored, err := DecodeRuntimeManifest(raw, storedPath)
	if err != nil || !reflect.DeepEqual(stored, manifest) || !sameRuntimeAuthority(raw, manifestRaw) {
		return Candidate{}, false, stageError(CodeVersionExists)
	}
	candidate := Candidate{
		CandidateID:      manifest.Build.BuildID,
		Path:             storedPath,
		ManifestPath:     manifestPath,
		Build:            manifest.Build,
		Formats:          manifest.Formats,
		AutoEligible:     manifest.AutoEligible,
		SettingsRevision: settingsRevision,
	}
	if err := VerifyCandidate(candidate); err != nil {
		return Candidate{}, false, stageError(CodeVersionExists)
	}
	if err := confirmPublishedDurability(target, versionsDir); err != nil {
		return Candidate{}, false, err
	}
	return candidate, true, nil
}

func confirmPublishedDurability(target, versionsDir string) error {
	executable, err := CoreExecutablePath(target)
	if err != nil {
		return stageError(CodeRuntimeIO)
	}
	for _, path := range []string{executable, filepath.Join(target, platform.RuntimeManifestName)} {
		// Read-only on purpose: opening an executable that has already run for write
		// makes macOS kill its next exec for an invalid code signature.
		f, err := os.Open(path)
		if err != nil {
			return stageError(CodeRuntimeIO)
		}
		syncErr := stageFileSync(f)
		closeErr := f.Close()
		if syncErr != nil || closeErr != nil {
			return stageError(CodeRuntimeIO)
		}
	}
	if err := stageDirSync(target); err != nil {
		return stageError(CodeRuntimeIO)
	}
	if err := stageDirSync(versionsDir); err != nil {
		return stageError(CodeRuntimeIO)
	}
	return nil
}

func publishVersion(ctx context.Context, paths platform.RuntimePaths, source *os.File, size int64, rawHash string, official bool, manifest Manifest, sourceCheck func() error, settingsRevision string, guardApp string, encoded ...[]byte) (Candidate, error) {
	manifestRaw, err := json.Marshal(manifest)
	if err != nil || len(encoded) > 1 {
		return Candidate{}, stageError(CodeRuntimeIO)
	}
	if len(encoded) == 1 {
		manifestRaw = encoded[0]
	}

	if err := validateRuntimePaths(paths); err != nil {
		return Candidate{}, err
	}
	target := filepath.Join(paths.VersionsDir, manifest.Build.BuildID)
	if existing, ok, err := reuseExistingCandidate(target, paths.VersionsDir, manifest, manifestRaw, settingsRevision); err != nil {
		return Candidate{}, err
	} else if ok {
		return existing, nil
	}
	temp, err := os.MkdirTemp(paths.VersionsDir, ".stage-")
	if err != nil {
		return Candidate{}, stageError(CodeRuntimeIO)
	}
	temp = filepath.Clean(temp)
	if err := os.Chmod(temp, 0o700); err != nil {
		os.RemoveAll(temp)
		return Candidate{}, stageError(CodeRuntimeIO)
	}
	published := false
	defer func() {
		if !published {
			_ = stageRemoveAll(temp)
		}
	}()

	routerPath := filepath.Join(temp, platform.CoreExecutableName)
	router, err := os.OpenFile(routerPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return Candidate{}, stageError(CodeRuntimeIO)
	}
	if err := router.Chmod(0o700); err != nil {
		router.Close()
		return Candidate{}, stageError(CodeRuntimeIO)
	}
	digest := sha256.New()
	n, copyErr := stageCopy(io.MultiWriter(router, digest), io.NewSectionReader(source, 0, size))
	syncErr := stageFileSync(router)
	closeErr := router.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil || n != size ||
		hex.EncodeToString(digest.Sum(nil)) != rawHash {
		return Candidate{}, stageError(CodeBinaryDigestMismatch)
	}
	if err := platform.VerifyRuntimeExecutable(routerPath); err != nil {
		return Candidate{}, stageError(CodeRuntimeIO)
	}

	// The verified candidate App supplies this release's metadata. The staging
	// process can be from another release and has no authority over its pins.
	// An invalid optional pair leaves a Go-only version, not an invalid Core.
	if guardApp != "" {
		if resource, err := guardort.ReadAuthenticatedAppAttachment(guardApp); err == nil && resource != nil {
			_, _ = publishGuardAttachment(ctx, temp, guardApp, resource)
		}
	}

	if len(manifestRaw) > maxManifestBytes {
		return Candidate{}, stageError(CodeRuntimeIO)
	}
	manifestPath := filepath.Join(temp, platform.RuntimeManifestName)
	if err := writePrivateFileExact(manifestPath, manifestRaw); err != nil {
		return Candidate{}, stageError(CodeRuntimeIO)
	}
	if err := stageDirSync(temp); err != nil {
		return Candidate{}, stageError(CodeRuntimeIO)
	}

	staged, stagedInfo, err := openSourceExecutable(routerPath)
	if err != nil {
		return Candidate{}, stageError(CodeRuntimeIO)
	}
	stagedHash, hashErr := hashRawReader(staged, stagedInfo.Size())
	if hashErr != nil || stagedHash != rawHash {
		staged.Close()
		return Candidate{}, stageError(CodeBinaryDigestMismatch)
	}
	if official {
		codeHash, codeErr := CodeSHA256(staged)
		staged.Close()
		if codeErr != nil || codeHash != manifest.Build.CodeSHA256 {
			return Candidate{}, stageError(CodeCodeDigestMismatch)
		}
	} else {
		staged.Close()
		if manifest.Build.CodeSHA256 != rawHash {
			return Candidate{}, stageError(CodeBinaryDigestMismatch)
		}
	}
	stagedManifest, err := platform.ReadPrivateFile(manifestPath, maxManifestBytes)
	if err != nil {
		return Candidate{}, stageError(CodeRuntimeIO)
	}
	decoded, err := DecodeRuntimeManifest(stagedManifest, routerPath)
	if err != nil || decoded.Build != manifest.Build || decoded.AutoEligible != manifest.AutoEligible {
		return Candidate{}, stageError(CodeCandidateInvalid)
	}
	if err := ctx.Err(); err != nil {
		return Candidate{}, stageErrorCause(CodeSourceChanged, err)
	}
	if err := sourceCheck(); err != nil {
		return Candidate{}, err
	}
	if err := stageRename(temp, target); err != nil {
		if _, statErr := os.Lstat(target); statErr == nil {
			return Candidate{}, stageError(CodeVersionExists)
		}
		return Candidate{}, stageError(CodeRuntimeIO)
	}
	published = true
	if err := stageDirSync(paths.VersionsDir); err != nil {
		_ = stageRemoveAll(target)
		_ = stageDirSync(paths.VersionsDir)
		return Candidate{}, stageError(CodeRuntimeIO)
	}
	return Candidate{
		CandidateID:      manifest.Build.BuildID,
		Path:             filepath.Join(target, platform.CoreExecutableName),
		ManifestPath:     filepath.Join(target, platform.RuntimeManifestName),
		Build:            manifest.Build,
		Formats:          manifest.Formats,
		AutoEligible:     manifest.AutoEligible,
		SettingsRevision: settingsRevision,
	}, nil
}

// copyGuardAttachment copies the verified pair and the exact sealed resource
// into the new version's private guard-ort-v1 directory. The source files are
// opened without following a final symlink; each destination is created
// exclusively with the private mode Core re-verifies before publish.
func copyGuardAttachment(versionDir, app string, resource []byte) error {
	dir := filepath.Join(versionDir, guardort.AttachmentDirName)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	macOS := filepath.Join(app, "Contents", "MacOS")
	for _, member := range []struct {
		name string
		mode os.FileMode
		max  int64
	}{
		{guardort.HelperFileName, 0o700, guardort.MaxHelperBytes},
		{guardort.RuntimeFileName, 0o600, guardort.MaxDylibBytes},
	} {
		if err := copyGuardMember(dir, filepath.Join(macOS, member.name), member.name, member.mode, member.max); err != nil {
			return err
		}
	}
	return writePrivateFileExact(filepath.Join(dir, guardort.PinsName), resource)
}

// copyGuardMember copies one fixed pair member into the attachment directory.
func copyGuardMember(dir, sourcePath, name string, mode os.FileMode, max int64) error {
	source, err := platform.OpenRegularNoFollow(sourcePath)
	if err != nil {
		return err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil || info.Size() <= 0 || info.Size() > max {
		return errors.New("guard member invalid")
	}
	path := filepath.Join(dir, name)
	destination, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if err := destination.Chmod(mode); err != nil {
		destination.Close()
		return err
	}
	n, copyErr := stageCopy(destination, io.NewSectionReader(source, 0, info.Size()))
	syncErr := stageFileSync(destination)
	closeErr := destination.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil || n != info.Size() {
		return errors.New("guard member copy failed")
	}
	return nil
}

func writePrivateFileExact(path string, raw []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return err
	}
	if err := stageFileSync(f); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return platform.VerifyPrivateFile(path)
}

func runtimeFormats() lifecycle.FormatSet {
	return lifecycle.FormatSet{
		ConfigTOML:            config.FormatIdentity(),
		RouterJSON:            credentials.FormatIdentity(),
		Credentials:           credentials.AccountsFormatIdentity(),
		SessionBinding:        session.FormatIdentity(),
		MigrationLedgerSHA256: store.MigrationLedgerSHA256(),
	}
}

type customSettings struct {
	SchemaVersion int
	Revision      lifecycle.Revision
	RouterPath    string
}

func readCustomSettings(path string) (customSettings, lifecycle.Revision, error) {
	if path == "" || !filepath.IsAbs(path) {
		return customSettings{}, 0, stageError(CodeSettingsInvalid)
	}
	raw, err := platform.ReadPrivateFile(path, maxSettingsBytes)
	if err != nil {
		return customSettings{}, 0, stageError(CodeSettingsInvalid)
	}
	if jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return customSettings{}, 0, stageError(CodeSettingsInvalid)
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return customSettings{}, 0, stageError(CodeSettingsInvalid)
	}
	allowed := map[string]bool{"schema_version": true, "revision": true, "router_path": true}
	for key := range object {
		if !allowed[key] {
			return customSettings{}, 0, stageError(CodeSettingsInvalid)
		}
	}
	if len(object) != len(allowed) {
		return customSettings{}, 0, stageError(CodeSettingsInvalid)
	}
	var schema int
	if json.Unmarshal(object["schema_version"], &schema) != nil || schema != 1 {
		return customSettings{}, 0, stageError(CodeSettingsInvalid)
	}
	var revisionText string
	if json.Unmarshal(object["revision"], &revisionText) != nil {
		return customSettings{}, 0, stageError(CodeSettingsInvalid)
	}
	revision, err := lifecycle.ParseRevision(revisionText)
	if err != nil {
		return customSettings{}, 0, stageError(CodeSettingsInvalid)
	}
	var routerPath string
	if json.Unmarshal(object["router_path"], &routerPath) != nil || routerPath == "" {
		return customSettings{}, 0, stageError(CodeSettingsInvalid)
	}
	return customSettings{SchemaVersion: schema, Revision: revision, RouterPath: routerPath}, revision, nil
}
