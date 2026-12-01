//go:build lifecyclefixture && darwin

package coreruntime

import (
	"bytes"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"

	"sluice/internal/fixturecoord"
	"sluice/internal/platform"
)

const fixtureMarkerName = ".lifecycle-fixture.json"
const fixtureAppMetadataName = "lifecycle-fixture-build.json"

// Supplied only by the isolated fixture builder from its frozen source manifest.
// The value is also recorded by Go in -ldflags for independent byte inspection.
var fixtureSourceSHA256 string

func CompiledBuildMode() string { return BuildModeFixture }

// These fixed schemas deliberately live only in the compiled fixture branch.
// Neither ordinary release metadata nor Manifest/Build/wire DTOs gain fields.
type fixtureBinding struct {
	SchemaVersion int    `json:"schema_version"`
	Test          bool   `json:"test"`
	BuildMode     string `json:"build_mode"`
	Nonce         string `json:"nonce"`
	TrialRoot     string `json:"trial_root"`
	Home          string `json:"home"`
	RuntimeRoot   string `json:"runtime_root"`
	ConfigPath    string `json:"config_path"`
	StateDir      string `json:"state_dir"`
	Device        uint64 `json:"device"`
	Inode         uint64 `json:"inode"`
	UID           uint32 `json:"uid"`
	digest        string
}

func (*fixtureBinding) fixturePolicy() {}

type fixtureAppMetadata struct {
	SchemaVersion    int    `json:"schema_version"`
	Kind             string `json:"kind"`
	Test             bool   `json:"test"`
	BuildMode        string `json:"build_mode"`
	BindingSHA256    string `json:"binding_sha256"`
	Version          string `json:"version"`
	SourceCommit     string `json:"source_commit"`
	SourceTreeSHA256 string `json:"source_tree_sha256"`
	SourceDirty      bool   `json:"source_dirty"`
	BuildStamp       string `json:"build_stamp"`
	RouterSHA256     string `json:"router_sha256"`
	RouterCodeSHA256 string `json:"router_code_sha256"`
	GUISHA256        string `json:"gui_sha256"`
	ContractSHA256   string `json:"contract_sha256"`
	PairingSHA256    string `json:"pairing_sha256"`
}
type fixtureRuntimeEnvelope struct {
	SchemaVersion int                `json:"schema_version"`
	Kind          string             `json:"kind"`
	Test          bool               `json:"test"`
	BuildMode     string             `json:"build_mode"`
	Source        fixtureAppMetadata `json:"source"`
	Manifest      json.RawMessage    `json:"manifest"`
}
type fixturePairEvidence struct {
	SchemaVersion      int    `json:"schema_version"`
	Kind               string `json:"kind"`
	Test               bool   `json:"test"`
	BindingSHA256      string `json:"binding_sha256"`
	SourceBuildID      string `json:"source_build_id"`
	TargetBinarySHA256 string `json:"target_binary_sha256"`
	SourceTreeSHA256   string `json:"source_tree_sha256"`
	SeedSHA256         string `json:"seed_sha256"`
	ForwardReadable    bool   `json:"forward_readable"`
	BackwardReadable   bool   `json:"backward_readable"`
}

func fixtureJSON(raw []byte, value any, keys ...string) error {
	object, err := decodeObject(raw)
	if err != nil || len(object) != len(keys) || exact(object, keys...) != nil {
		return stageError(CodeContractInvalid)
	}
	for _, value := range object {
		if isNull(value) {
			return stageError(CodeContractInvalid)
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(value) != nil {
		return stageError(CodeContractInvalid)
	}
	return nil
}
func fixtureDigest(raw []byte) string { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }
func fixtureWithin(root, path string) bool {
	if root == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
func fixtureCanonical(path string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	return err == nil && filepath.IsAbs(path) && resolved == path
}
func fixturePrivate(path string, limit int64) ([]byte, error) {
	if !fixtureCanonical(path) {
		return nil, stageError(CodeCandidateInvalid)
	}
	f, err := platform.OpenRegularNoFollow(path)
	if err != nil {
		return nil, stageError(CodeCandidateInvalid)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, stageError(CodeCandidateInvalid)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 || stat.Uid != uint32(os.Getuid()) || info.Mode().Perm() != 0600 || info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return nil, stageError(CodeCandidateInvalid)
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	entry, entryErr := os.Lstat(path)
	if err != nil || int64(len(raw)) > limit || entryErr != nil || !os.SameFile(info, entry) || entry.Mode()&os.ModeSymlink != 0 {
		return nil, stageError(CodeCandidateInvalid)
	}
	return raw, nil
}
func readFixtureBinding(root string) (*fixtureBinding, error) {
	if os.Getenv("ROUTER_TEST_INSTANCE") != "1" || os.Getenv("ROUTER_TEST_RUNTIME_ROOT") != root {
		return nil, stageErrorCause(CodeCandidateInvalid, errors.New("fixture_test_mode"))
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, stageErrorCause(CodeCandidateInvalid, errors.New("fixture_home"))
	}
	validated, err := platform.ValidateTestRuntimeRoot(home, root)
	if err != nil || validated != root || !fixtureCanonical(root) {
		return nil, stageErrorCause(CodeCandidateInvalid, errors.New("fixture_runtime_root"))
	}
	raw, err := fixturePrivate(filepath.Join(root, fixtureMarkerName), 8192)
	if err != nil {
		return nil, err
	}
	var b fixtureBinding
	if fixtureJSON(raw, &b, "schema_version", "test", "build_mode", "nonce", "trial_root", "home", "runtime_root", "config_path", "state_dir", "device", "inode", "uid") != nil {
		return nil, stageErrorCause(CodeCandidateInvalid, errors.New("fixture_marker_schema"))
	}
	if b.SchemaVersion != 1 || !b.Test || b.BuildMode != BuildModeFixture || !hexDigits(b.Nonce, 32) || b.Home != home || b.RuntimeRoot != root || b.UID != uint32(os.Getuid()) {
		return nil, stageErrorCause(CodeCandidateInvalid, errors.New("fixture_marker_binding"))
	}
	for _, path := range []string{b.TrialRoot, b.Home, b.RuntimeRoot, b.StateDir} {
		if !fixtureWithin(b.TrialRoot, path) || !fixtureCanonical(path) || platform.VerifyRuntimeDir(path) != nil {
			return nil, stageErrorCause(CodeCandidateInvalid, errors.New("fixture_private_directories"))
		}
	}
	if b.TrialRoot == b.Home || !fixtureWithin(b.Home, root) || root == b.Home || !fixtureWithin(b.TrialRoot, b.ConfigPath) || !fixtureCanonical(b.ConfigPath) {
		return nil, stageErrorCause(CodeCandidateInvalid, errors.New("fixture_path_overlap"))
	}
	if _, err := fixturePrivate(b.ConfigPath, maxSettingsBytes); err != nil {
		return nil, err
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, stageErrorCause(CodeCandidateInvalid, errors.New("fixture_stat_root"))
	}
	stat := info.Sys().(*syscall.Stat_t)
	if b.Device != uint64(stat.Dev) || b.Inode != stat.Ino {
		return nil, stageErrorCause(CodeCandidateInvalid, errors.New("fixture_root_identity"))
	}
	b.digest = fixtureDigest(raw)
	return &b, nil
}

// RuntimeTrustPolicy is selected by the actual CLI and manager prepare owner.
// A tagged binary, marker or environment flag alone never grants this trust.
func RuntimeTrustPolicy(paths platform.RuntimePaths) (TrustPolicy, error) {
	b, err := readFixtureBinding(paths.Root)
	if err != nil {
		return TrustPolicy{}, err
	}
	return TrustPolicy{fixture: b}, nil
}
func FixtureRuntimePaths() (platform.RuntimePaths, bool, error) {
	root := os.Getenv("ROUTER_TEST_RUNTIME_ROOT")
	if root == "" {
		return platform.RuntimePaths{}, true, stageError(CodeCandidateInvalid)
	}
	b, err := readFixtureBinding(root)
	if err != nil {
		return platform.RuntimePaths{}, true, err
	}
	paths, err := platform.ResolveRuntimePaths(b.Home, b.RuntimeRoot)
	return paths, true, err
}
func ValidateFixtureCorePaths(configPath, stateDir string) error {
	b, err := readFixtureBinding(os.Getenv("ROUTER_TEST_RUNTIME_ROOT"))
	if err != nil {
		return err
	}
	if configPath != b.ConfigPath || stateDir != b.StateDir {
		return stageError(CodeCandidateInvalid)
	}
	return nil
}

func decodeFixtureMetadata(raw []byte) (fixtureAppMetadata, error) {
	var m fixtureAppMetadata
	err := fixtureJSON(raw, &m, "schema_version", "kind", "test", "build_mode", "binding_sha256", "version", "source_commit", "source_tree_sha256", "source_dirty", "build_stamp", "router_sha256", "router_code_sha256", "gui_sha256", "contract_sha256", "pairing_sha256")
	if err != nil || m.SchemaVersion != 1 || m.Kind != "lifecycle_fixture_app" || !m.Test || m.BuildMode != BuildModeFixture || !boundedText(m.Version, 128) || !hex40(m.SourceCommit) || !boundedText(m.BuildStamp, 128) {
		return m, stageError(CodeContractInvalid)
	}
	for _, hash := range []string{m.BindingSHA256, m.SourceTreeSHA256, m.RouterSHA256, m.RouterCodeSHA256, m.GUISHA256, m.ContractSHA256} {
		if !hex64(hash) {
			return m, stageError(CodeContractInvalid)
		}
	}
	if m.PairingSHA256 != "" && !hex64(m.PairingSHA256) {
		return m, stageError(CodeContractInvalid)
	}
	return m, nil
}

// fixtureBuildModule maps the complete command paths a fixture Core may record
// to the module that owns its linker facts. A path and its module always move
// together, so a binary from either side of the rename stays verifiable without
// accepting a mixed identity.
func fixtureBuildModule(path string) (string, bool) {
	switch path {
	case "sluice/cmd/sluice":
		return "sluice", true
	case "model-router/cmd/model-router", "model-router/cmd/router":
		return "model-router", true
	case "local-llm-router/cmd/router":
		return "local-llm-router", true
	default:
		return "", false
	}
}

func fixtureCompiledFacts(router io.ReaderAt, m fixtureAppMetadata) error {
	info, err := buildinfo.Read(router)
	if err != nil {
		return stageError(CodeCandidateInvalid)
	}
	return validateFixtureCompiledInfo(info, m)
}

func validateFixtureCompiledInfo(info *debug.BuildInfo, m fixtureAppMetadata) error {
	module, ok := fixtureBuildModule(info.Path)
	if !ok {
		return stageError(CodeCandidateInvalid)
	}
	settings := map[string]string{}
	for _, s := range info.Settings {
		settings[s.Key] = s.Value
	}
	if settings["vcs.revision"] != m.SourceCommit || settings["vcs.modified"] != map[bool]string{true: "true", false: "false"}[m.SourceDirty] {
		return stageError(CodeCandidateInvalid)
	}
	values := map[string]string{}
	flags := strings.Fields(settings["-ldflags"])
	for i := 0; i < len(flags); i++ {
		var value string
		if flags[i] == "-X" {
			i++
			if i >= len(flags) {
				return stageError(CodeCandidateInvalid)
			}
			value = flags[i]
		} else if strings.HasPrefix(flags[i], "-X=") {
			value = strings.TrimPrefix(flags[i], "-X=")
		}
		if value == "" {
			continue
		}
		pair := strings.SplitN(value, "=", 2)
		if len(pair) != 2 {
			return stageError(CodeCandidateInvalid)
		}
		if _, exists := values[pair[0]]; exists {
			return stageError(CodeCandidateInvalid)
		}
		values[pair[0]] = pair[1]
	}
	if values[module+"/internal/app.Version"] != m.Version || values[module+"/internal/app.Commit"] != m.SourceCommit || values[module+"/internal/coreruntime.fixtureSourceSHA256"] != m.SourceTreeSHA256 {
		return stageError(CodeCandidateInvalid)
	}
	return nil
}
func validateFixturePair(b *fixtureBinding, m fixtureAppMetadata, manifest Manifest) error {
	if !manifest.Pairing.Verified() {
		if m.PairingSHA256 != "" {
			return stageError(CodeContractInvalid)
		}
		return nil
	}
	if m.PairingSHA256 == "" || manifest.Pairing.Evidence != m.PairingSHA256 {
		return stageError(CodeContractInvalid)
	}
	raw, err := fixturePrivate(filepath.Join(b.RuntimeRoot, "fixture-pairing", m.PairingSHA256+".json"), 16384)
	if err != nil || fixtureDigest(raw) != m.PairingSHA256 {
		return stageError(CodeContractInvalid)
	}
	var pair fixturePairEvidence
	if fixtureJSON(raw, &pair, "schema_version", "kind", "test", "binding_sha256", "source_build_id", "target_binary_sha256", "source_tree_sha256", "seed_sha256", "forward_readable", "backward_readable") != nil || pair.SchemaVersion != 1 || pair.Kind != "lifecycle_fixture_pair" || !pair.Test || pair.BindingSHA256 != b.digest || pair.SourceBuildID != manifest.Pairing.SourceBuildID || pair.TargetBinarySHA256 != manifest.Build.BinarySHA256 || pair.SourceTreeSHA256 != m.SourceTreeSHA256 || !hex64(pair.SeedSHA256) || !pair.ForwardReadable || !pair.BackwardReadable {
		return stageError(CodeContractInvalid)
	}
	return nil
}
func fixtureStageMetadata(sourceApp, snapshot string, paths platform.RuntimePaths, trust TrustPolicy, router *os.File, contract AppRuntimeContract) (stageMetadata, bool, error) {
	mode, _ := BinaryBuildMode(router)
	b, ok := trust.fixture.(*fixtureBinding)
	if mode != BuildModeFixture {
		if ok {
			return stageMetadata{}, true, stageError(CodeCandidateInvalid)
		}
		return stageMetadata{}, false, nil
	}
	if !ok {
		return stageMetadata{}, true, stageError(CodeCandidateInvalid)
	}
	current, err := readFixtureBinding(paths.Root)
	if err != nil || current.digest != b.digest || !fixtureWithin(b.TrialRoot, sourceApp) || !fixtureWithin(b.TrialRoot, snapshot) {
		return stageMetadata{}, true, stageError(CodeCandidateInvalid)
	}
	raw, err := fixturePrivate(filepath.Join(snapshot, "Contents", "Resources", fixtureAppMetadataName), maxReleaseBytes)
	if err != nil {
		return stageMetadata{}, true, err
	}
	sourceRaw, sourceErr := fixturePrivate(filepath.Join(sourceApp, "Contents", "Resources", fixtureAppMetadataName), maxReleaseBytes)
	if sourceErr != nil || !bytes.Equal(sourceRaw, raw) {
		return stageMetadata{}, true, stageError(CodeSourceChanged)
	}
	m, err := decodeFixtureMetadata(raw)
	if err != nil || m.BindingSHA256 != b.digest || m.Version != contract.Version || m.SourceCommit != contract.Commit || m.RouterCodeSHA256 != contract.CodeSHA256 {
		return stageMetadata{}, true, stageError(CodeContractInvalid)
	}
	if err := fixtureCompiledFacts(router, m); err != nil {
		return stageMetadata{}, true, err
	}
	info, err := router.Stat()
	if err != nil {
		return stageMetadata{}, true, stageError(CodeCandidateInvalid)
	}
	routerHash, err := hashRawReader(router, info.Size())
	contractRaw, readErr := readSourceFile(filepath.Join(snapshot, "Contents", "Resources", "core-runtime-contract.json"), maxContractBytes)
	gui, guiInfo, guiErr := openSourceExecutable(filepath.Join(snapshot, "Contents", "MacOS", "sluice-gui"))
	if err != nil || routerHash != m.RouterSHA256 || readErr != nil || fixtureDigest(contractRaw) != m.ContractSHA256 || guiErr != nil {
		return stageMetadata{}, true, stageError(CodeCandidateInvalid)
	}
	guiHash, guiErr := hashRawReader(gui, guiInfo.Size())
	_ = gui.Close()
	if guiErr != nil || guiHash != m.GUISHA256 {
		return stageMetadata{}, true, stageError(CodeCandidateInvalid)
	}
	metadata := stageMetadata{name: fixtureAppMetadataName, raw: raw, codeSHA256: m.RouterCodeSHA256, verify: func() error {
		current, err := readFixtureBinding(paths.Root)
		if err != nil || current.digest != b.digest {
			return stageError(CodeCandidateInvalid)
		}
		return nil
	}}
	metadata.encode = func(manifest Manifest) ([]byte, error) {
		if err := validateFixturePair(b, m, manifest); err != nil {
			return nil, err
		}
		inner, err := json.Marshal(manifest)
		if err != nil {
			return nil, err
		}
		return json.Marshal(fixtureRuntimeEnvelope{SchemaVersion: 1, Kind: "lifecycle_fixture_runtime", Test: true, BuildMode: BuildModeFixture, Source: m, Manifest: inner})
	}
	return metadata, true, nil
}
func decodeFixtureRuntime(raw []byte, router io.ReaderAt, executablePath string) (Manifest, error) {
	root := filepath.Dir(filepath.Dir(filepath.Dir(executablePath)))
	b, err := readFixtureBinding(root)
	if err != nil {
		return Manifest{}, err
	}
	var envelope fixtureRuntimeEnvelope
	if fixtureJSON(raw, &envelope, "schema_version", "kind", "test", "build_mode", "source", "manifest") != nil || envelope.SchemaVersion != 1 || envelope.Kind != "lifecycle_fixture_runtime" || !envelope.Test || envelope.BuildMode != BuildModeFixture {
		return Manifest{}, stageError(CodeCandidateInvalid)
	}
	object, _ := decodeObject(raw)
	m, err := decodeFixtureMetadata(object["source"])
	if err != nil || m.BindingSHA256 != b.digest {
		return Manifest{}, stageError(CodeCandidateInvalid)
	}
	if err := fixtureCompiledFacts(router, m); err != nil {
		return Manifest{}, err
	}
	manifest, err := DecodeManifest(envelope.Manifest)
	if err != nil || manifest.Build.Commit != m.SourceCommit || manifest.Build.Version != m.Version || manifest.Build.BinarySHA256 != m.RouterSHA256 || manifest.Build.CodeSHA256 != m.RouterCodeSHA256 {
		return Manifest{}, stageError(CodeCandidateInvalid)
	}
	if err := validateFixturePair(b, m, manifest); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}
func sameRuntimeAuthority(a, b []byte) bool {
	// Ordinary metadata retains semantic reuse; fixture metadata must retain its
	// complete source/mode/root binding, not merely the inner official shape.
	var object map[string]json.RawMessage
	_ = json.Unmarshal(b, &object)
	if _, ok := object["kind"]; ok {
		return bytes.Equal(a, b)
	}
	return true
}

// Introspection bootstrap consumes only compiled facts and the private binding.
// It never reads AppRuntimeContract or Source15 to admit its own Describe.
func fixtureNativeBuild(info *debug.BuildInfo) error {
	if info == nil {
		return fixturecoord.ErrUnsupported
	}
	if _, ok := fixtureBuildModule(info.Path); !ok {
		return fixturecoord.ErrUnsupported
	}
	for _, setting := range info.Settings {
		if setting.Key == "CGO_ENABLED" && setting.Value == "1" {
			return nil
		}
	}
	return fixturecoord.ErrUnsupported
}

// AdmitFixtureEntry runs before fixture CLI effects, independently of ordinary
// Test observation. Pure rootless Describe may reach only its digest guard.
func AdmitFixtureEntry(version, commit string, pureDescribe bool) error {
	if pureDescribe && os.Getenv("ROUTER_FIXTURE_LAUNCH_ID") == "" {
		return nil
	}
	info, ok := debug.ReadBuildInfo()
	if !ok || fixtureNativeBuild(info) != nil {
		return fixturecoord.ErrUnsupported
	}
	binding, err := readFixtureBinding(os.Getenv("ROUTER_TEST_RUNTIME_ROOT"))
	if err != nil {
		return err
	}
	path, err := os.Executable()
	if err != nil {
		return err
	}
	if !fixtureCanonical(path) || !fixtureWithin(binding.TrialRoot, path) {
		return stageError(CodeCandidateInvalid)
	}
	f, _, err := openSourceExecutable(path)
	if err != nil {
		return err
	}
	defer f.Close()
	mode, err := BinaryBuildMode(f)
	if err != nil || mode != BuildModeFixture || !hex64(fixtureSourceSHA256) {
		return stageError(CodeCandidateInvalid)
	}
	info, err = buildinfo.Read(f)
	if err != nil {
		return err
	}
	dirty := false
	for _, s := range info.Settings {
		if s.Key == "vcs.modified" {
			dirty = s.Value == "true"
		}
	}
	if fixtureCompiledFacts(f, fixtureAppMetadata{Version: version, SourceCommit: commit, SourceTreeSHA256: fixtureSourceSHA256, SourceDirty: dirty}) != nil {
		return stageError(CodeCandidateInvalid)
	}
	raw, err := io.ReadAll(io.NewSectionReader(f, 0, (256<<20)+1))
	if err != nil || len(raw) > 256<<20 {
		return stageError(CodeCandidateInvalid)
	}
	return fixturecoord.Admit(fixturecoord.Admission{Root: binding.RuntimeRoot, BindingSHA256: binding.digest, SourceSHA256: fixtureSourceSHA256, Executable: path, RawSHA256: fixtureDigest(raw)})
}
