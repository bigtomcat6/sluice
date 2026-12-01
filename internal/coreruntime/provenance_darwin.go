//go:build darwin

package coreruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func provenanceSupported() bool { return true }

var runTrustCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// darwinDesignatedRequirement builds a code requirement that binds the exact
// bundle identifier, Apple's root anchor, the Developer ID intermediate and
// leaf certificate markers, and the expected Apple Team ID. It is passed to
// codesign with -R; display strings are never treated as proof.
func darwinDesignatedRequirement(bundleID, teamID string) (string, error) {
	if !validBundleIdentifier(bundleID) {
		return "", stageError(CodeBundleMismatch)
	}
	if !validDeveloperTeam(teamID) {
		return "", stageError(CodeTeamMismatch)
	}
	return fmt.Sprintf(`identifier %q and anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and certificate leaf[subject.OU] = %q`,
		bundleID, teamID), nil
}

func validBundleIdentifier(value string) bool {
	if value == "" || len(value) > 255 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z') && !(c >= '0' && c <= '9') && c != '.' && c != '-' {
			return false
		}
	}
	return true
}

func validDeveloperTeam(value string) bool {
	if len(value) != 10 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= 'A' && c <= 'Z') && !(c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

func defaultAppVerifier(ctx context.Context, path, bundleID, teamID string) (SignatureIdentity, error) {
	requirement, err := darwinDesignatedRequirement(bundleID, teamID)
	if err != nil {
		return SignatureIdentity{}, err
	}
	dir, err := os.MkdirTemp("", "router-requirement-")
	if err != nil {
		return SignatureIdentity{}, stageError(CodeSignatureInvalid)
	}
	defer os.RemoveAll(dir)
	requirementPath := filepath.Join(dir, "requirement.txt")
	if err := os.WriteFile(requirementPath, []byte(requirement), 0o600); err != nil {
		return SignatureIdentity{}, stageError(CodeSignatureInvalid)
	}
	out, err := runTrustCommand(ctx, "/usr/bin/codesign", "--verify", "--strict", "--deep", "-R", requirementPath, path)
	if err != nil || len(out) > maxReleaseBytes {
		return SignatureIdentity{}, stageError(CodeSignatureInvalid)
	}
	return SignatureIdentity{Identifier: bundleID, TeamID: teamID}, nil
}

func openSnapshotRead(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

func removeCodeSignature(path string) error {
	command := exec.Command("/usr/bin/codesign", "--remove-signature", path)
	if out, err := command.CombinedOutput(); err != nil || len(out) > maxReleaseBytes {
		return stageError(CodeSignatureInvalid)
	}
	return nil
}

func renameNoReplace(from, to string) error {
	err := unix.RenameatxNp(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_EXCL)
	if errors.Is(err, os.ErrExist) {
		return stageError(CodeVersionExists)
	}
	return err
}

func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.IsDir() {
		return errors.New("runtime_directory_invalid")
	}
	return f.Sync()
}
