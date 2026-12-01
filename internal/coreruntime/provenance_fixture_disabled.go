//go:build !lifecyclefixture

package coreruntime

import (
	"io"
	"os"

	"sluice/internal/platform"
)

// CompiledBuildMode is immutable; environment/metadata cannot select it.
func CompiledBuildMode() string { return BuildModeProduction }

// RuntimeTrustPolicy performs no fixture-root/marker/environment I/O in an
// ordinary build. Existing Test observation is a different, independent route.
func RuntimeTrustPolicy(platform.RuntimePaths) (TrustPolicy, error) {
	return ProductionTrustPolicy(), nil
}
func FixtureRuntimePaths() (platform.RuntimePaths, bool, error) {
	return platform.RuntimePaths{}, false, nil
}
func ValidateFixtureCorePaths(string, string) error { return nil }

func fixtureStageMetadata(string, string, platform.RuntimePaths, TrustPolicy, *os.File, AppRuntimeContract) (stageMetadata, bool, error) {
	return stageMetadata{}, false, nil
}
func decodeFixtureRuntime([]byte, io.ReaderAt, string) (Manifest, error) {
	return Manifest{}, stageError(CodeCandidateInvalid)
}
func sameRuntimeAuthority([]byte, []byte) bool { return true }

func AdmitFixtureEntry(string, string, bool) error { return nil }
