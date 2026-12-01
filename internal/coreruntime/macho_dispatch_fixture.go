//go:build lifecyclefixture

package coreruntime

import (
	"errors"
	"io"
	"sluice/internal/fixturecoord"
)

func dispatchSignedCopy(r io.ReaderAt) (string, error) {
	normalized, closeSnapshot, err := fixturecoord.Inspect(r)
	if err != nil {
		if errors.Is(err, fixturecoord.ErrUnsupported) {
			return "", stageError(CodeRuntimeUnsupported)
		}
		return "", err
	}
	defer closeSnapshot()
	// The guardian returns a raw-linked readonly snapshot after the fixed direct
	// tool joins. Reuse the exact existing unsigned owner; never hash raw signed
	// bytes or silently send this fixture down the ambient platform-tool path.
	header, commands, signed, err := machoLoadCommands(normalized)
	if err != nil || signed {
		return "", errInvalidMachO
	}
	code, err := hashUnsigned(header, commands, normalized, int64(len(header)+len(commands)))
	if snapshot, ok := normalized.(*fixturecoord.InspectedSnapshot); !ok || snapshot.DeclaredCodeSHA256 != code {
		return "", errInvalidMachO
	}
	return code, err
}
