//go:build !windows

package pii

import "os"

// helperEnvNames is the explicit allowlist of OS runtime variables a helper
// may inherit: the temp directory the Metal/GGML shader cache may use, the home
// directory and the locale. Nothing else is copied, so no provider credential,
// router token, proxy variable or unrelated user environment reaches the child.
func helperEnvNames() []string {
	return []string{"HOME", "TMPDIR", "LANG", "LC_ALL"}
}

// helperEnvironment builds the complete helper environment: allowlisted OS
// values that already exist, the fixed Metal residency setting that stops
// ggml's idle heartbeat, and PF_DEVICE=cpu only in CPU mode.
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
