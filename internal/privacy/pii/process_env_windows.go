//go:build windows

package pii

import "os"

// helperEnvNames is the explicit allowlist of OS runtime variables a Windows
// helper may inherit: the system root and loader search path the DLL/Vulkan
// loader needs, plus the temp directory. Never a provider credential, router
// token, proxy or the rest of the user environment.
func helperEnvNames() []string {
	return []string{"SystemRoot", "SystemDrive", "windir", "PATH", "TEMP", "TMP"}
}

// helperEnvironment builds the complete helper environment: allowlisted OS
// values that already exist, the fixed Metal residency setting (harmless where
// Metal is absent), and PF_DEVICE=cpu only in CPU mode.
func helperEnvironment(cpu bool) []string {
	env := make([]string, 0, len(helperEnvNames())+2)
	for _, name := range helperEnvNames() {
		if value, ok := os.LookupEnv(name); ok && value != "" {
			env = append(env, name+"="+value)
		}
	}
	env = append(env, "GGML_METAL_NO_RESIDENCY=1")
	if cpu {
		env = append(env, "PF_DEVICE=cpu")
	}
	return env
}
