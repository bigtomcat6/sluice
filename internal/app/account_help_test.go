package app

import (
	"strings"
	"testing"
)

func TestCLIHelpAccountSemantics(t *testing.T) {
	for _, args := range [][]string{{"help"}, {"--help"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			code, out, stderr := runCLI(t, args...)
			if code != ExitSuccess {
				t.Fatal(code, stderr)
			}
			text := out + stderr
			for _, want := range []string{"use <ACCOUNT>", "provider presets", "router.json", "migrate", "one request per account", "--provider is a compatibility account filter", "ID is an account ID"} {
				if !strings.Contains(text, want) {
					t.Errorf("help missing %q: %s", want, text)
				}
			}
			for _, old := range []string{"<PROVIDER>", "list TOML providers", "TOML endpoint declarations", "endpoint list", "one request per provider", "--account"} {
				if strings.Contains(text, old) {
					t.Errorf("help advertises obsolete/unsupported %q", old)
				}
			}
		})
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"use", "a", "b"}, "use <account>"},
		{[]string{"use"}, "valid account and endpoint ID"},
		{[]string{"doctor", "--help"}, "--provider is a compatibility account filter"},
		{[]string{"doctor", "extra"}, "ID is an account ID"},
		{[]string{"doctor", "--provider", "a"}, "valid account ID"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			code, _, stderr := runCLI(t, tc.args...)
			if code != ExitInput || !strings.Contains(stderr, tc.want) {
				t.Fatalf("code=%d stderr=%q; want %q", code, stderr, tc.want)
			}
		})
	}
}
