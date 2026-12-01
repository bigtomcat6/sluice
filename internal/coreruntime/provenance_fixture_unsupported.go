//go:build lifecyclefixture && !darwin

package coreruntime

import (
	"io"
	"sluice/internal/platform"
	"os"
)

func CompiledBuildMode() string { return BuildModeFixture }
func RuntimeTrustPolicy(platform.RuntimePaths) (TrustPolicy, error) {
	return TrustPolicy{}, stageError(CodeRuntimeUnsupported)
}
func FixtureRuntimePaths() (platform.RuntimePaths, bool, error) {
	return platform.RuntimePaths{}, true, stageError(CodeRuntimeUnsupported)
}
func ValidateFixtureCorePaths(string, string) error { return stageError(CodeRuntimeUnsupported) }
func fixtureStageMetadata(string, string, platform.RuntimePaths, TrustPolicy, *os.File, AppRuntimeContract) (stageMetadata, bool, error) {
	return stageMetadata{}, true, stageError(CodeRuntimeUnsupported)
}
func decodeFixtureRuntime([]byte, io.ReaderAt, string) (Manifest, error) {
	return Manifest{}, stageError(CodeRuntimeUnsupported)
}
func sameRuntimeAuthority([]byte, []byte) bool { return false }

func AdmitFixtureEntry(string, string, bool) error { return stageError(CodeRuntimeUnsupported) }
