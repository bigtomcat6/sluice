package coreruntime

import (
	"debug/buildinfo"
	"io"
	"os"
)

// Go module and main-package paths recorded in a Core executable's own build
// information. The main module alone is not enough: the intermediate rename
// already reused the current module name while still building the old command
// package and the pre-rename default layout. Only the exact current module and
// command package prove the bytes know the renamed layout. A manifest, the
// published file name, a caller argument or a self-reported version never
// substitutes for this compiled fact.
const (
	// The current Sluice module and command package. Only this exact compiled
	// identity may be executed as the bundled Core.
	CoreModulePath  = "sluice"
	CoreCommandPath = "sluice/cmd/sluice"

	// PreviousCoreModulePath and PreviousCoreCommandPath are the complete
	// ModelRouter identity. They remain readable on disk but are never a
	// current official execution layout.
	PreviousCoreModulePath  = "model-router"
	PreviousCoreCommandPath = "model-router/cmd/model-router"
	// InterimCoreCommandPath is the ModelRouter intermediate layout that reused
	// the ModelRouter module name with the pre-rename command package.
	InterimCoreCommandPath = "model-router/cmd/router"

	LegacyCoreModulePath  = "local-llm-router"
	LegacyCoreCommandPath = "local-llm-router/cmd/router"
)

// VerifyExecutableLayout checks the frozen build digests and compiled layout
// on one handle. Official candidates must be built from the current Sluice
// module and command package; an unreadable, previous or older build is not
// evidence that the binary understands the renamed paths. Custom candidates
// keep their existing manual authority unless the bytes are a ModelRouter or
// LocalLLMRouter build from a pre-Sluice command layout: such a Core would
// still acquire the old default user locks even when it receives explicit
// config and state paths.
func VerifyExecutableLayout(candidate Candidate) error {
	f, info, err := openSourceExecutable(candidate.Path)
	if err != nil {
		return stageError(CodeCandidateInvalid)
	}
	defer f.Close()
	if err := verifyCandidateDigest(candidate, f, info); err != nil {
		return err
	}
	return verifyExecutableLayout(f, candidate.Build.Official())
}

// LoadExecutableCandidate loads a published candidate and then requires that
// same opened artifact to be executable under the renamed default layout. The
// digest is checked again on the layout handle, so a replacement between the
// cold read and the metadata read cannot change which bytes were approved.
// Cold readers keep using LoadCandidate/VerifyCandidate.
func LoadExecutableCandidate(executablePath string) (Candidate, Manifest, error) {
	candidate, manifest, err := LoadCandidate(executablePath)
	if err != nil {
		return Candidate{}, Manifest{}, err
	}
	if err := VerifyExecutableLayout(candidate); err != nil {
		return Candidate{}, Manifest{}, err
	}
	return candidate, manifest, nil
}

// VerifyCandidateHandle re-verifies the frozen raw and code digests and the
// compiled Go module/command layout on one already-open executable handle.
// Callers that hold a descriptor across a spawn window use it to prove the
// approved bytes are still the bytes that descriptor names, without reopening
// the path.
func VerifyCandidateHandle(candidate Candidate, f *os.File, info os.FileInfo) error {
	if candidate.Build.Validate() != nil || f == nil || info == nil {
		return stageError(CodeCandidateInvalid)
	}
	if err := verifyCandidateDigest(candidate, f, info); err != nil {
		return err
	}
	return verifyExecutableLayout(f, candidate.Build.Official())
}

func verifyExecutableLayout(reader io.ReaderAt, official bool) error {
	info, err := buildinfo.Read(reader)
	if err != nil {
		if official {
			return stageError(CodeCandidateInvalid)
		}
		return nil
	}
	if info.Main.Path == CoreModulePath && info.Path == CoreCommandPath {
		return nil
	}
	if official {
		return stageError(CodeCandidateInvalid)
	}
	// A custom registration stays readable and may keep its existing manual
	// authority only when the bytes cannot be a pre-Sluice build that still
	// uses an old default layout.
	if info.Main.Path == PreviousCoreModulePath || info.Path == PreviousCoreCommandPath ||
		info.Path == InterimCoreCommandPath || info.Main.Path == LegacyCoreModulePath ||
		info.Path == LegacyCoreCommandPath {
		return stageError(CodeCandidateInvalid)
	}
	return nil
}
