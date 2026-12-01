package coreruntime

import (
	"debug/buildinfo"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"

	"sluice/internal/platform"
)

const BuildModeProduction = "production"
const BuildModeFixture = "lifecyclefixture"

// BinaryBuildMode inspects the same opened bytes used for digest validation.
// Unknown/non-Go custom executables retain their existing manual authority;
// an error never grants formal release or fixture provenance. This is not a
// guarantee against an adversary rewriting Go executable metadata.
func BinaryBuildMode(reader io.ReaderAt) (string, error) {
	info, err := buildinfo.Read(reader)
	if err != nil {
		return "", err
	}
	for _, setting := range info.Settings {
		if setting.Key == "-tags" {
			for _, tag := range strings.FieldsFunc(setting.Value, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
				if tag == BuildModeFixture {
					return BuildModeFixture, nil
				}
			}
		}
	}
	return BuildModeProduction, nil
}

// DecodeRuntimeManifest rechecks runtime provenance against actual executable
// bytes. The ordinary Manifest decoder is deliberately unchanged and cannot
// decode a fixture envelope. Callers freeze/hash the complete supplied bytes.
func DecodeRuntimeManifest(raw []byte, executablePath string) (Manifest, error) {
	f, _, err := openSourceExecutable(executablePath)
	if err != nil {
		return Manifest{}, err
	}
	defer f.Close()
	return decodeRuntimeManifest(raw, f, executablePath)
}

func decodeRuntimeManifest(raw []byte, f io.ReaderAt, executablePath string) (Manifest, error) {
	mode, _ := BinaryBuildMode(f)
	if mode == BuildModeFixture {
		return decodeFixtureRuntime(raw, f, executablePath)
	}
	return DecodeManifest(raw)
}

type fixturePolicy interface{ fixturePolicy() }

type stageMetadata struct {
	name       string
	raw        []byte
	codeSHA256 string
	verify     func() error
	encode     func(Manifest) ([]byte, error)
}

func readStageMetadata(sourceApp, snapshot string, paths platform.RuntimePaths, trust TrustPolicy, router *os.File, contract AppRuntimeContract) (stageMetadata, error) {
	if metadata, handled, err := fixtureStageMetadata(sourceApp, snapshot, paths, trust, router, contract); handled || err != nil {
		return metadata, err
	}
	mode, modeErr := BinaryBuildMode(router)
	if mode == BuildModeFixture || (modeErr != nil && trust.Verify == nil) {
		return stageMetadata{}, stageError(CodeReleaseInvalid)
	}
	raw, err := readSourceFile(filepath.Join(snapshot, "Contents", "Resources", "release-build.json"), maxReleaseBytes)
	if err != nil {
		return stageMetadata{}, err
	}
	release, err := decodeReleaseBuild(raw)
	if err != nil {
		return stageMetadata{}, err
	}
	coreSHA256 := release.Binaries[release.coreName]
	if release.Version != contract.Version || release.Commit != contract.Commit || coreSHA256 != contract.CodeSHA256 {
		return stageMetadata{}, stageError(CodeReleaseInvalid)
	}
	return stageMetadata{name: "release-build.json", raw: raw, codeSHA256: coreSHA256, encode: func(m Manifest) ([]byte, error) { return json.Marshal(m) }}, nil
}

// ValidateManagerRuntime keeps compiled fixture entry points from falling back
// to ordinary HOME state. Production returns before fixture path/env/file I/O.
func ValidateManagerRuntime(paths platform.RuntimePaths, test bool) error {
	if CompiledBuildMode() != BuildModeFixture {
		return nil
	}
	if !test {
		return stageError(CodeCandidateInvalid)
	}
	selected, active, err := FixtureRuntimePaths()
	if err != nil {
		return err
	}
	if !active || selected != paths {
		return stageError(CodeCandidateInvalid)
	}
	return nil
}
