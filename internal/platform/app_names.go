package platform

import "runtime"

// Sluice's OS directory names and the Core executable basenames are public
// compatibility constants. Legacy names exist only for the existing directory
// migration and for identifying processes started by an older installation; no
// new path is derived from them.

const (
	AppDirNameDarwin  = "Sluice"
	AppDirNameLinux   = "sluice"
	AppDirNameWindows = "Sluice"

	LegacyAppDirNameDarwin  = "LocalLLMRouter"
	LegacyAppDirNameLinux   = "local-llm-router"
	LegacyAppDirNameWindows = "LocalLLMRouter"

	CoreExecutableName       = "sluice"
	LegacyCoreExecutableName = "router"

	GUISettingsDirName  = "local.sluice.gui"
	GUISettingsFileName = "gui-settings.json"
)

// IsCoreExecutableName reports whether name is the current Core executable
// basename or the one used by an installation from before the rename. The
// legacy name is accepted only for reading existing state.
func IsCoreExecutableName(name string) bool {
	return name == CoreExecutableName || name == LegacyCoreExecutableName
}

func appDirNameForOS(goos string) string {
	switch goos {
	case "darwin":
		return AppDirNameDarwin
	case "linux":
		return AppDirNameLinux
	case "windows":
		return AppDirNameWindows
	default:
		return ""
	}
}

func legacyAppDirNameForOS(goos string) string {
	switch goos {
	case "darwin":
		return LegacyAppDirNameDarwin
	case "linux":
		return LegacyAppDirNameLinux
	case "windows":
		return LegacyAppDirNameWindows
	default:
		return ""
	}
}

// ApplicationDirName is the current OS's Sluice application directory.
func ApplicationDirName() string {
	return appDirNameForOS(runtime.GOOS)
}
