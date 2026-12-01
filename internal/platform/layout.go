package platform

import (
	"path/filepath"
	"runtime"
)

// AppLayout names the directory units that move together when the product
// directory is renamed. StateRoot is the renamed state unit; StateDir is the
// actual Core state directory and may be a child of it. RuntimeRoot is empty on
// platforms without the independent Core lifecycle. LogRoot is the separate
// macOS application-log directory; it is empty on platforms that keep logs
// inside the state or runtime root. LayoutFor cannot derive LogRoot from a
// config/state pair, so the default-path migration entry fills it.
type AppLayout struct {
	ConfigRoot  string
	StateRoot   string
	StateDir    string
	UserRoot    string
	RuntimeRoot string
	LogRoot     string
}

// LayoutFor derives the rename and lock roots from a resolved Paths value. It
// follows the same OS split as DefaultPaths and creates nothing.
func LayoutFor(paths Paths) AppLayout {
	switch runtime.GOOS {
	case "darwin":
		root := filepath.Dir(paths.StateDir)
		return AppLayout{
			ConfigRoot:  filepath.Dir(paths.ConfigPath),
			StateRoot:   root,
			StateDir:    paths.StateDir,
			UserRoot:    root,
			RuntimeRoot: filepath.Join(root, RuntimeDirName),
		}
	case "linux":
		return AppLayout{
			ConfigRoot: filepath.Dir(paths.ConfigPath),
			StateRoot:  paths.StateDir,
			StateDir:   paths.StateDir,
			UserRoot:   paths.StateDir,
		}
	case "windows":
		stateRoot := filepath.Dir(paths.StateDir)
		return AppLayout{
			ConfigRoot: filepath.Dir(paths.ConfigPath),
			StateRoot:  stateRoot,
			StateDir:   paths.StateDir,
			UserRoot:   stateRoot,
		}
	default:
		return AppLayout{
			ConfigRoot: filepath.Dir(paths.ConfigPath),
			StateRoot:  paths.StateDir,
			StateDir:   paths.StateDir,
			UserRoot:   paths.StateDir,
		}
	}
}
