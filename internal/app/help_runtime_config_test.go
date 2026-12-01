package app

import (
	"strings"
	"testing"
)

// TestCLIHelpDescribesGUIConfigApplyAndDiskRestart is the regression for help
// that claimed no hot reload and told users to edit router.json and restart.
// GUI saves apply provider configuration to the running Core; edits to
// config.toml still require a restart. Both supported help aliases must agree.
func TestCLIHelpDescribesGUIConfigApplyAndDiskRestart(t *testing.T) {
	for _, args := range [][]string{{"help"}, {"--help"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			code, stdout, stderr := runCLI(t, args...)
			if code != ExitSuccess {
				t.Fatalf("help exit=%d stderr=%q", code, stderr)
			}
			text := strings.Join(strings.Fields(stdout+stderr), " ")
			for _, want := range []string{
				"Provider configuration saved in the GUI",
				"without a restart",
				"config.toml",
				"require a restart",
			} {
				if !strings.Contains(text, want) {
					t.Errorf("help missing %q: %s", want, text)
				}
			}
			for _, stale := range []string{"no hot reload", "edit the router.json configuration and restart"} {
				if strings.Contains(text, stale) {
					t.Errorf("help still advertises stale %q: %s", stale, text)
				}
			}
		})
	}
}
