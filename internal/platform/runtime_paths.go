package platform

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

// RuntimePaths is the private launch tree shared by bootstrap staging and the
// future supervisor. Paths are derived from one root; callers never receive an
// arbitrary executable path from this type.
type RuntimePaths struct {
	Root              string
	VersionsDir       string
	LogsDir           string
	ManagerLockPath   string
	ManagerSocketPath string
	ManagerStatePath  string
	ManagerLogPath    string
}

const (
	RuntimeDirName      = "runtime"
	VersionsDirName     = "versions"
	LogsDirName         = "logs"
	ManagerLockName     = "manager.lock"
	ManagerSocketName   = "manager.sock"
	ManagerStateName    = "manager-state.json"
	ManagerLogName      = "manager.log"
	RuntimeManifestName = "runtime-manifest.json"
	TestManagerLockName = "test-manager.lock"
	TestCoreLockName    = "core-instance.lock"
	TestInstanceName    = "test-instance.json"

	// CodeUnsupported is the stable category for a platform whose independent
	// Core lifecycle is intentionally not implemented in this release.
	CodeUnsupported = "platform_unsupported"
	// CodeRuntimeInvalid is a malformed or unsafe runtime-root request.
	CodeRuntimeInvalid = "platform_runtime_invalid"
)

// RuntimePathsAt derives the private runtime tree from one absolute root
// without creating or validating any directory. Migration and old-process
// inspection use it before deciding whether a root exists.
func RuntimePathsAt(root string) (RuntimePaths, error) {
	if root == "" || !filepath.IsAbs(root) {
		return RuntimePaths{}, platErr(CodeRuntimeInvalid, "runtime root must be absolute")
	}
	root = filepath.Clean(root)
	return RuntimePaths{
		Root:              root,
		VersionsDir:       filepath.Join(root, VersionsDirName),
		LogsDir:           filepath.Join(root, LogsDirName),
		ManagerLockPath:   filepath.Join(root, ManagerLockName),
		ManagerSocketPath: filepath.Join(root, ManagerSocketName),
		ManagerStatePath:  filepath.Join(root, ManagerStateName),
		ManagerLogPath:    filepath.Join(root, LogsDirName, ManagerLogName),
	}, nil
}

func runtimePathsForRoot(root string) (RuntimePaths, error) {
	paths, err := RuntimePathsAt(root)
	if err != nil {
		return RuntimePaths{}, err
	}
	for _, dir := range []string{paths.Root, paths.VersionsDir, paths.LogsDir} {
		if err := EnsurePrivateDir(dir); err != nil {
			return RuntimePaths{}, err
		}
	}
	return paths, nil
}

func canonicalRuntimeHome(home string) (string, error) {
	if home == "" {
		return "", platErr(CodeRuntimeInvalid, "home directory is not set")
	}
	absolute, err := filepath.Abs(home)
	if err != nil {
		return "", platErr(CodeRuntimeInvalid, "home directory is not absolute")
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", platErr(CodeRuntimeInvalid, "home directory is unavailable")
	}
	return filepath.Clean(resolved), nil
}

func productionRuntimeRoot(home string) string {
	return filepath.Join(home, "Library", "Application Support", AppDirNameDarwin, RuntimeDirName)
}

// ValidateTestRuntimeRoot applies the same canonical-home, symlink, official
// path overlap and alias isolation checks used by ResolveRuntimePaths. It is
// the Core-side validation boundary before any test lock or registry write.
func ValidateTestRuntimeRoot(home, testRoot string) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", platErr(CodeUnsupported, "independent Core lifecycle is supported only on macOS")
	}
	canonicalHome, err := canonicalRuntimeHome(home)
	if err != nil {
		return "", err
	}
	return validatedRuntimeTestRoot(canonicalHome, testRoot)
}

// pathWithin reports whether child is parent or lies beneath it. It compares
// existing ancestors by identity, so case-insensitive or symlinked aliases are
// not mistaken for distinct directories.
func pathWithin(parent, child string) (bool, error) {
	for current := filepath.Clean(child); ; current = filepath.Dir(current) {
		same, err := samePath(parent, current)
		if err != nil {
			return false, err
		}
		if same {
			return true, nil
		}
		if filepath.Dir(current) == current {
			return false, nil
		}
	}
}

func validatedRuntimeTestRoot(home, testRoot string) (string, error) {
	if os.Getenv("ROUTER_TEST_INSTANCE") != "1" {
		return "", platErr(CodeRuntimeInvalid, "test runtime root requires ROUTER_TEST_INSTANCE=1")
	}
	if testRoot == "" {
		return "", platErr(CodeRuntimeInvalid, "test runtime root is empty")
	}
	absolute, err := filepath.Abs(testRoot)
	if err != nil {
		return "", platErr(CodeRuntimeInvalid, "test runtime root is not absolute")
	}
	if info, err := os.Lstat(absolute); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", platErr(CodeUnsafePath, "test runtime root is a symlink")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	resolved, err := normalizedPath(absolute)
	if err != nil {
		return "", err
	}
	resolved = filepath.Clean(resolved)
	if resolved == string(filepath.Separator) {
		return "", platErr(CodeUnsafePath, "test runtime root is not isolated")
	}
	sameHome, err := samePath(home, resolved)
	if err != nil {
		return "", err
	}
	if sameHome {
		return "", platErr(CodeUnsafePath, "test runtime root aliases HOME")
	}
	base := filepath.Dir(productionRuntimeRoot(home))
	official := []string{
		productionRuntimeRoot(home),
		filepath.Join(base, "state"),
		filepath.Join(base, "config.toml"),
	}
	for _, tree := range official {
		insideTree, err := pathWithin(tree, resolved)
		if err != nil {
			return "", err
		}
		containsTree, err := pathWithin(resolved, tree)
		if err != nil {
			return "", err
		}
		if insideTree || containsTree {
			return "", platErr(CodeUnsafePath, "test runtime root overlaps official config/state/runtime paths")
		}
	}
	return resolved, nil
}
