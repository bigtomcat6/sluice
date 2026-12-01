package platform

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const UserLockName = "instance.lock"
const InstanceName = "instance.json"

type Instance struct {
	PID         int    `json:"pid"`
	StartedAt   int64  `json:"started_at"`
	Version     string `json:"version"`
	Commit      string `json:"commit"`
	ControlAddr string `json:"control_addr"`
	DataAddr    string `json:"data_addr"`
	StateDir    string `json:"state_dir"`
	Test        bool   `json:"test"`
}

func UserInstanceDir() (string, error) {
	p, err := DefaultPaths()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "linux" {
		return p.StateDir, nil
	}
	return filepath.Dir(p.StateDir), nil
}

func AcquireUserLock() (func() error, error) {
	dir, err := UserInstanceDir()
	if err != nil {
		return nil, err
	}
	if err = EnsurePrivateDir(dir); err != nil {
		return nil, err
	}
	return lockFile(filepath.Join(dir, UserLockName), false)
}

// AcquireUserLockAt takes the user-instance lock for an already-existing root.
// It validates the root but never creates the root or its parents.
func AcquireUserLockAt(dir string) (func() error, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return nil, platErr(CodeUnsafePath, "user instance root must be absolute")
	}
	if err := VerifyPrivateDir(dir); err != nil {
		return nil, err
	}
	return lockFile(filepath.Join(dir, UserLockName), false)
}

// UserInstanceLockHeld probes the existing user-instance lock without
// retaining it. A held lock is evidence that a Core may exist even if the
// formal instance file is missing.
func UserInstanceLockHeld() (bool, error) {
	dir, err := UserInstanceDir()
	if err != nil {
		return false, err
	}
	return UserInstanceLockHeldAt(dir)
}

// UserInstanceLockHeldAt is UserInstanceLockHeld for an explicitly named root.
// A missing root reports false without creating anything.
func UserInstanceLockHeldAt(dir string) (bool, error) {
	if _, err := os.Lstat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	release, err := AcquireUserLockAt(dir)
	if err != nil {
		var perr *Error
		if errors.As(err, &perr) && perr.Code == CodeLocked {
			return true, nil
		}
		return false, err
	}
	if err := release(); err != nil {
		return false, err
	}
	return false, nil
}

func ReadInstance() (Instance, error) {
	dir, err := UserInstanceDir()
	if err != nil {
		return Instance{}, err
	}
	return ReadInstanceAt(dir)
}

// ReadInstanceAt reads instance.json from an explicitly named user-instance
// root. It applies the same private-file policy as ReadInstance.
func ReadInstanceAt(dir string) (Instance, error) {
	var i Instance
	raw, err := ReadPrivateFile(filepath.Join(dir, InstanceName), 16384)
	if err != nil {
		return i, err
	}
	err = json.Unmarshal(raw, &i)
	return i, err
}

// The caller holds the user lock through publication and cleanup.
func WriteInstance(i Instance) (func(), error) {
	dir, err := UserInstanceDir()
	if err != nil {
		return nil, err
	}
	if err := refuseUnisolatedTestRegistry(dir); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(i)
	if err != nil {
		return nil, err
	}
	f, err := CreatePrivateTemp(dir, "instance-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err != nil {
		f.Close()
		return nil, err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, InstanceName)
	if err = os.Rename(f.Name(), path); err != nil {
		return nil, err
	}
	return func() { _ = os.Remove(path) }, nil
}

// Resolve existing ancestors even when the final config/state does not exist yet.
func normalizedPath(path string) (string, error) {
	// Abs/Dir/Join clean '..'; do not use them until existing symlinks resolve.
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = cwd + string(filepath.Separator) + path
	}
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			for n := len(suffix) - 1; n >= 0; n-- {
				if suffix[n] == ".." {
					return "", platErr(CodeUnsafePath, "parent traversal after a missing directory")
				}
				resolved = filepath.Join(resolved, suffix[n])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if info, statErr := os.Lstat(path); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", platErr(CodeUnsafePath, "cannot resolve a dangling symlink")
		}
		if filepath.Dir(path) == path {
			return "", err
		}
		cut := len(path) - 1
		for cut >= 0 && !os.IsPathSeparator(path[cut]) {
			cut--
		}
		if cut < len(filepath.VolumeName(path)) {
			return "", err
		}
		suffix = append(suffix, path[cut+1:])
		path = path[:cut]
		if cut == len(filepath.VolumeName(path)) {
			path += string(filepath.Separator)
		}
	}
}

// samePath also compares missing tails on a case-insensitive filesystem. Existing
// ancestor identity, not lowercased strings, determines whether paths alias.
func samePath(a, b string) (bool, error) {
	ancestor := func(path string) (os.FileInfo, string, string, error) {
		tail := ""
		for {
			info, err := os.Stat(path)
			if err == nil {
				return info, path, tail, nil
			}
			if !errors.Is(err, os.ErrNotExist) {
				return nil, "", "", err
			}
			if filepath.Dir(path) == path {
				return nil, "", "", err
			}
			tail = filepath.Join(filepath.Base(path), tail)
			path = filepath.Dir(path)
		}
	}
	ai, ap, at, err := ancestor(a)
	if err != nil {
		return false, err
	}
	bi, _, bt, err := ancestor(b)
	if err != nil || !os.SameFile(ai, bi) {
		return false, err
	}
	if at == bt {
		return true, nil
	}
	// Probe an alternate spelling of the existing ancestor without creating files.
	for path := ap; filepath.Dir(path) != path; path = filepath.Dir(path) {
		name := filepath.Base(path)
		alias := strings.ToUpper(name)
		if alias == name {
			alias = strings.ToLower(name)
		}
		if alias != name {
			original, err := os.Stat(path)
			if err != nil {
				return false, err
			}
			other, err := os.Stat(filepath.Join(filepath.Dir(path), alias))
			return err == nil && os.SameFile(original, other) && strings.EqualFold(at, bt), nil
		}
	}
	return false, nil
}

// ResolveTestPaths returns the checked paths; callers must use these for I/O.
func ResolveTestPaths(config, state string, defaults Paths) (Paths, error) {
	if config == "" || state == "" {
		return Paths{}, platErr(CodeUnsafePath, "ROUTER_TEST_INSTANCE requires explicit --config and --state-dir")
	}
	paths := []*string{&config, &state}
	roots := []string{filepath.Dir(defaults.ConfigPath), defaults.StateDir}
	for _, path := range paths {
		normalized, err := normalizedPath(*path)
		if err != nil {
			return Paths{}, err
		}
		*path = normalized
		for _, root := range roots {
			base, err := normalizedPath(root)
			if err != nil {
				return Paths{}, err
			}
			for current := normalized; ; current = filepath.Dir(current) {
				same, err := samePath(base, current)
				if err != nil {
					return Paths{}, err
				}
				if same {
					return Paths{}, platErr(CodeUnsafePath, "ROUTER_TEST_INSTANCE paths must be outside default directories")
				}
				if filepath.Dir(current) == current {
					break
				}
			}
		}
	}
	return Paths{ConfigPath: config, StateDir: state}, nil
}
