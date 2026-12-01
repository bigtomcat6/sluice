//go:build !darwin

package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSuperviseDescribeUnsupported(t *testing.T) {
	var stdout, stderr strings.Builder
	code := runWithDeps(context.Background(), []string{"supervise", "describe"}, &stdout, &stderr, cliDeps{})
	if code == ExitSuccess {
		t.Fatal("describe succeeded on a platform without provenance support")
	}
	if !strings.Contains(stderr.String(), "runtime_unsupported") {
		t.Fatalf("unsupported describe was not typed: %q", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("unsupported describe wrote output: %q", stdout.String())
	}
	path := filepath.Join(t.TempDir(), "not-macho")
	if err := os.WriteFile(path, []byte("payload"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := describeBuildFor(path, "dev", "none"); err == nil {
		t.Fatal("describe accepted a non-Mach-O executable on an unsupported platform")
	}
}
