//go:build !darwin

package coreruntime

import (
	"context"
	"errors"
	"os"
)

func provenanceSupported() bool { return false }

func defaultAppVerifier(ctx context.Context, path, bundleID, teamID string) (SignatureIdentity, error) {
	return SignatureIdentity{}, stageError(CodeRuntimeUnsupported)
}

func openSnapshotRead(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}

func removeCodeSignature(path string) error {
	return stageError(CodeRuntimeUnsupported)
}

func renameNoReplace(from, to string) error {
	return stageError(CodeRuntimeUnsupported)
}

func syncDirectory(path string) error {
	return errors.New("runtime_unsupported")
}
