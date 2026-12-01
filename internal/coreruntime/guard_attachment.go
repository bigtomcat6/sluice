package coreruntime

import (
	"context"
	"os"
	"path/filepath"
	"reflect"

	"sluice/internal/platform"
	"sluice/internal/privacy/pii/guardort"
)

// EnsureGuardAttachment repairs a version staged by an older updater. Only the
// staged candidate may request repair, and the supplying App must pass the same
// signed-snapshot verification as fresh staging. No selection or lock is taken.
func EnsureGuardAttachment(ctx context.Context, sourceApp, versionDir string) (bool, error) {
	if !guardort.PinsAvailable() {
		return false, nil
	}
	paths, err := guardort.AuthorizedRuntimePaths()
	if err != nil {
		return false, stageError(CodeCandidateInvalid)
	}
	executable, err := os.Executable()
	if err != nil {
		return false, stageError(CodeCandidateInvalid)
	}
	return ensureGuardAttachment(ctx, sourceApp, versionDir, executable, paths, ProductionTrustPolicy())
}

func ensureGuardAttachment(ctx context.Context, sourceApp, versionDir, executable string, paths platform.RuntimePaths, trust TrustPolicy) (bool, error) {
	if guardort.VerifyRuntimeVersion(paths, versionDir) != nil {
		return false, stageError(CodeCandidateInvalid)
	}
	core, err := CoreExecutablePath(versionDir)
	if err != nil || core != executable {
		return false, stageError(CodeCandidateInvalid)
	}
	candidate, manifest, err := LoadCandidate(core)
	if err != nil {
		return false, err
	}
	if !candidate.AutoEligible {
		return false, stageError(CodeCandidateInvalid)
	}
	var attached bool
	_, err = withVerifiedApp(ctx, AppSource{Path: sourceApp}, paths, trust, func(ctx context.Context, app verifiedApp) (Candidate, error) {
		if !reflect.DeepEqual(manifest, app.manifest) {
			return Candidate{}, stageError(CodeCandidateInvalid)
		}
		resource, err := guardort.ReadAuthenticatedAppAttachment(app.path)
		if err != nil {
			return Candidate{}, stageError(CodeSourceInvalid)
		}
		if resource == nil {
			return candidate, nil
		}
		// Repair publishes only authenticated candidate metadata. Resolve, not
		// staging or repair, decides whether the installed pair matches the pins.
		attached, err = publishGuardAttachment(ctx, versionDir, app.path, resource)
		return candidate, err
	})
	return attached, err
}

// publishGuardAttachment publishes all three members together, never replaces
// an existing attachment, and accepts a race winner only if it matches the
// authenticated snapshot. A malformed existing directory is left untouched.
func publishGuardAttachment(ctx context.Context, versionDir, snapshot string, resource []byte) (bool, error) {
	attachment := filepath.Join(versionDir, guardort.AttachmentDirName)
	verifyExisting := func() (bool, error) {
		if guardort.VerifyCopiedAttachment(versionDir, resource) != nil {
			return false, stageError(CodeCandidateInvalid)
		}
		return true, nil
	}
	if _, err := os.Lstat(attachment); err == nil {
		return verifyExisting()
	} else if !os.IsNotExist(err) {
		return false, stageError(CodeCandidateInvalid)
	}
	temp, err := os.MkdirTemp(versionDir, ".guard-stage-")
	if err != nil {
		return false, stageError(CodeRuntimeIO)
	}
	defer stageRemoveAll(temp)
	if err := os.Chmod(temp, 0o700); err != nil {
		return false, stageError(CodeRuntimeIO)
	}
	if err := copyGuardAttachment(temp, snapshot, resource); err != nil {
		return false, stageError(CodeBinaryDigestMismatch)
	}
	if err := guardort.VerifyCopiedAttachment(temp, resource); err != nil {
		return false, stageError(CodeBinaryDigestMismatch)
	}
	copied := filepath.Join(temp, guardort.AttachmentDirName)
	if err := stageDirSync(copied); err != nil {
		return false, stageError(CodeRuntimeIO)
	}
	if err := ctx.Err(); err != nil {
		return false, stageErrorCause(CodeSourceChanged, err)
	}
	if err := stageRename(copied, attachment); err != nil {
		if _, statErr := os.Lstat(attachment); statErr == nil {
			return verifyExisting()
		}
		return false, stageError(CodeRuntimeIO)
	}
	if err := stageDirSync(versionDir); err != nil {
		return false, stageError(CodeRuntimeIO)
	}
	return true, nil
}
