package app

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sync"

	"sluice/internal/config"
	"sluice/internal/coreruntime"
	"sluice/internal/credentials"
	"sluice/internal/lifecycle"
	"sluice/internal/session"
	"sluice/internal/store"
)

// lifecycleSurface is the startup-bound process/build/format identity shared by
// the lifecycle GET projection and the idle-stop binding. It never claims
// release-pair verification: no verifiable runtime manifest is available in
// this process, so the local raw digest is reported under a custom build ID.
type lifecycleSurface struct {
	identity          lifecycle.Identity
	build             lifecycle.Build
	formats           lifecycle.FormatSet
	controlContract   lifecycle.ControlContract
	capabilities      []string
	launchFingerprint string
	startup           lifecycle.Startup
	gate              *lifecycle.Gate
}

var executableDigest struct {
	sync.Once
	value string
	err   error
}

// executableRawSHA256 hashes the actual running executable bytes. The result is
// the local binary identity, not an unsigned Mach-O code hash.
func executableRawSHA256() (string, error) {
	executableDigest.Do(func() {
		path, err := os.Executable()
		if err != nil {
			executableDigest.err = err
			return
		}
		executableDigest.value, executableDigest.err = rawExecutableSHA256(path)
	})
	return executableDigest.value, executableDigest.err
}

func rawExecutableSHA256(path string) (string, error) {
	raw, _, err := rawExecutableFacts(path)
	return raw, err
}

func rawExecutableFacts(path string) (string, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	mode, _ := coreruntime.BinaryBuildMode(f)
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", "", err
	}
	return hex.EncodeToString(h.Sum(nil)), mode, nil
}

func lifecycleFormatSet() (lifecycle.FormatSet, error) {
	formats := lifecycle.FormatSet{
		ConfigTOML:            config.FormatIdentity(),
		RouterJSON:            credentials.FormatIdentity(),
		Credentials:           credentials.AccountsFormatIdentity(),
		SessionBinding:        session.FormatIdentity(),
		MigrationLedgerSHA256: store.MigrationLedgerSHA256(),
	}
	if err := formats.Validate(); err != nil {
		return lifecycle.FormatSet{}, err
	}
	return formats, nil
}

func lowerHex40(value string) bool {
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

func localCoreBuild(version, _commit, raw string) lifecycle.Build {
	if version == "" {
		version = "dev"
	}
	// CodeSHA256 cannot be recovered from a signed file without a verifiable
	// runtime manifest. Fallback identity is always local custom, regardless of
	// embedded release metadata, so it can never masquerade as a verified pair.
	return lifecycle.Build{
		Version:      version,
		CodeSHA256:   raw,
		BinarySHA256: raw,
		BuildID:      "custom-" + raw,
	}
}

func lifecycleLaunchFingerprint(raw string, build lifecycle.Build, formats lifecycle.FormatSet, configPath, stateDir string) string {
	return lifecycle.LaunchFingerprint(raw, build, formats, configPath, stateDir)
}

type coreActualIdentity struct {
	version             string
	commit              string
	managerIPC          lifecycle.ManagerIPC
	control             lifecycle.ControlContract
	formats             lifecycle.FormatSet
	capabilities        []string
	managerCapabilities []string
}

func productionCoreActualIdentity() (coreActualIdentity, error) {
	formats, err := lifecycleFormatSet()
	if err != nil {
		return coreActualIdentity{}, err
	}
	version := Version
	if version == "" {
		version = "dev"
	}
	return coreActualIdentity{
		version:             version,
		commit:              Commit,
		managerIPC:          lifecycle.ManagerIPC{Major: 1, Minor: 0},
		control:             lifecycle.ControlContract{Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1},
		formats:             formats,
		capabilities:        lifecycle.CoreMaintenanceCapabilities(),
		managerCapabilities: lifecycle.ManagerBuildCapabilities(),
	}, nil
}

func newLifecycleSurface(configPath, stateDir string, started int64, await lifecycle.OperationID) (*lifecycleSurface, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return newLifecycleSurfaceForExecutable(executable, configPath, stateDir, started, await)
}

// newLifecycleSurfaceForExecutable is the startup identity seam. It adopts the
// private runtime manifest only after coreruntime.LoadCandidate re-verifies the
// actual executable, manifest, raw/code digest and private permissions. Any
// unknown, invalid, corrupt or custom version falls back to the conservative
// local custom identity.
func newLifecycleSurfaceForExecutable(executablePath, configPath, stateDir string, started int64, await lifecycle.OperationID) (*lifecycleSurface, error) {
	actual, err := productionCoreActualIdentity()
	if err != nil {
		return nil, err
	}
	return newLifecycleSurfaceWithActualIdentity(executablePath, actual, configPath, stateDir, started, await)
}

// newLifecycleSurfaceWithActualIdentity is the private constructor that accepts
// the running binary's real embedded metadata and implemented owner identities.
// Tests inject them explicitly; production always uses the values above.
func newLifecycleSurfaceWithActualIdentity(executablePath string, actual coreActualIdentity, configPath, stateDir string, started int64, await lifecycle.OperationID) (*lifecycleSurface, error) {
	raw, mode, err := rawExecutableFacts(executablePath)
	if err != nil {
		return nil, err
	}
	build := localCoreBuild(actual.version, actual.commit, raw)
	formats := actual.formats
	control := actual.control
	capabilities := append([]string(nil), actual.capabilities...)
	if candidate, manifest, loadErr := coreruntime.LoadCandidate(executablePath); loadErr == nil &&
		candidate.Build.Official() && manifestMatchesActual(manifest, actual) {
		build = candidate.Build
		formats = actual.formats
		control = actual.control
		capabilities = append([]string(nil), actual.capabilities...)
	} else if mode == coreruntime.BuildModeFixture {
		return nil, fmt.Errorf("fixture runtime identity is unavailable")
	}
	if err := build.Validate(); err != nil {
		return nil, fmt.Errorf("invalid local build identity")
	}
	identity := lifecycle.Identity{PID: uint32(os.Getpid()), StartedAt: started}
	if err := identity.Validate(); err != nil {
		return nil, err
	}
	fingerprint := lifecycleLaunchFingerprint(raw, build, formats, configPath, stateDir)
	return &lifecycleSurface{
		identity:          identity,
		build:             build,
		formats:           formats,
		controlContract:   control,
		capabilities:      capabilities,
		launchFingerprint: fingerprint,
		startup:           lifecycle.Startup{AwaitActivation: await, LaunchFingerprint: fingerprint},
	}, nil
}

func manifestMatchesActual(manifest coreruntime.Manifest, actual coreActualIdentity) bool {
	return manifest.Build.Version == actual.version &&
		manifest.Build.Commit == actual.commit &&
		manifest.ManagerIPC == actual.managerIPC &&
		manifest.ControlContract == actual.control &&
		manifest.Formats == actual.formats &&
		sameCapabilitySet(manifest.Capabilities, actualCapabilityCombination(actual))
}

// actualCapabilityCombination is the complete release declaration this binary
// implements. The manifest must match both domains exactly: an unknown, missing
// or substituted token is not filtered away to keep a formal identity.
func actualCapabilityCombination(actual coreActualIdentity) []string {
	out := append([]string(nil), actual.capabilities...)
	return append(out, actual.managerCapabilities...)
}

func sameCapabilitySet(left, right []string) bool {
	leftSet := make(map[string]struct{}, len(left))
	rightSet := make(map[string]struct{}, len(right))
	for _, value := range left {
		leftSet[value] = struct{}{}
	}
	for _, value := range right {
		rightSet[value] = struct{}{}
	}
	// Duplicate tokens make the declaration ambiguous, so they are not an exact
	// match even when the set of names is equal.
	if len(leftSet) != len(rightSet) || len(leftSet) != len(left) || len(rightSet) != len(right) {
		return false
	}
	for value := range leftSet {
		if _, ok := rightSet[value]; !ok {
			return false
		}
	}
	return true
}

func (s *lifecycleSurface) attach(gate *lifecycle.Gate) { s.gate = gate }

func (s *lifecycleSurface) core() lifecycle.CoreLifecycle {
	view := lifecycle.GateView{}
	if s.gate != nil {
		view = s.gate.Snapshot()
	}
	return lifecycle.CoreLifecycle{
		Protocol:          lifecycle.CoreProtocolVersion,
		Identity:          s.identity,
		Build:             s.build,
		Formats:           s.formats,
		ControlContract:   s.controlContract,
		LaunchFingerprint: s.launchFingerprint,
		GateView:          view,
		Capabilities:      append([]string(nil), s.capabilities...),
	}
}
