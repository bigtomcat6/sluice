package coreruntime

import (
	"errors"
	"os"
	"path/filepath"

	"sluice/internal/platform"
)

// CoreExecutablePath resolves the Core payload in one private version
// directory. New installs publish sluice; a copy published before the
// rename remains addressable as router. A directory holding both names is
// ambiguous and rejected. When neither exists the current name is returned, so
// a caller that merely builds a lexical path still fails closed when it opens or
// verifies the executable.
func CoreExecutablePath(versionDir string) (string, error) {
	return coreExecutablePath(versionDir, CodeCandidateInvalid)
}

func coreExecutablePath(versionDir, code string) (string, error) {
	if versionDir == "" || !filepath.IsAbs(versionDir) || filepath.Clean(versionDir) != versionDir {
		return "", stageError(code)
	}
	current := filepath.Join(versionDir, platform.CoreExecutableName)
	legacy := filepath.Join(versionDir, platform.LegacyCoreExecutableName)
	currentPresent, err := coreNamePresent(current)
	if err != nil {
		return "", stageError(code)
	}
	legacyPresent, err := coreNamePresent(legacy)
	if err != nil {
		return "", stageError(code)
	}
	switch {
	case currentPresent && legacyPresent:
		return "", stageError(code)
	case legacyPresent:
		return legacy, nil
	default:
		return current, nil
	}
}

func coreNamePresent(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}
