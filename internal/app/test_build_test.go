package app

import (
	"bytes"
	"context"
	"fmt"
	"runtime/debug"
	"strings"
	"testing"
)

// TestTestBuildIdentity asserts the version output carries the build identity and
// that the identity matches the build tags the toolchain actually used. The
// expectation is derived from runtime/debug build settings, not from the
// testBuild constant under test, so a product build must report false and a
// routertest build must report true.
func TestTestBuildIdentity(t *testing.T) {
	want := buildTagsRequestRouterTest()
	if testBuild != want {
		t.Fatalf("test_build constant = %v, but build tags imply %v", testBuild, want)
	}

	var out, errOut bytes.Buffer
	env := cliEnv{ctx: context.Background(), stdout: &out, stderr: &errOut}
	if code := env.runVersion(nil); code != ExitSuccess {
		t.Fatalf("version exit = %d, stderr=%q", code, errOut.String())
	}
	marker := fmt.Sprintf("test_build=%t", want)
	if line := out.String(); !strings.Contains(line, marker) {
		t.Fatalf("version output %q missing %q", line, marker)
	}
	if errOut.Len() != 0 {
		t.Fatalf("version wrote stderr: %q", errOut.String())
	}
}

// buildTagsRequestRouterTest reports whether the running test binary was built
// with the routertest tag, read from the toolchain's recorded build settings.
func buildTagsRequestRouterTest() bool {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, setting := range bi.Settings {
		if setting.Key != "-tags" {
			continue
		}
		for _, tag := range strings.FieldsFunc(setting.Value, func(r rune) bool { return r == ',' || r == ' ' }) {
			if tag == "routertest" {
				return true
			}
		}
	}
	return false
}
