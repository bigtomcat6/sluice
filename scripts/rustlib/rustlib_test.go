package rustlib

import (
	"strings"
	"testing"
)

func TestTargetTriplesAndPaths(t *testing.T) {
	for _, row := range []struct {
		text   string
		triple string
	}{
		{"darwin/arm64", "aarch64-apple-darwin"},
		{"darwin/amd64", "x86_64-apple-darwin"},
		{"linux/amd64", "x86_64-unknown-linux-gnu"},
		{"windows/amd64", "x86_64-pc-windows-gnu"},
	} {
		target, err := ParseTarget(row.text)
		if err != nil {
			t.Fatal(err)
		}
		triple, err := target.Triple()
		if err != nil || triple != row.triple {
			t.Fatalf("%s: %q %v", row.text, triple, err)
		}
	}
	if _, err := ParseTarget("darwin/386"); err == nil {
		t.Fatal("unsupported target accepted")
	}
	if got := Path("/repo", Target{OS: "linux", Arch: "amd64"}); !strings.HasSuffix(got, "build/rust-lib/linux-amd64/libsluice_ffi.a") {
		t.Fatalf("path = %q", got)
	}
}

func TestBuildWithoutCargoNamesTheCommand(t *testing.T) {
	t.Setenv("PATH", "")
	_, err := Build(Options{RepoRoot: "/repo", Target: Target{OS: "darwin", Arch: "arm64"}})
	if err == nil || !strings.Contains(err.Error(), "no cargo on PATH") || !strings.Contains(err.Error(), PinnedVersion) {
		t.Fatalf("error = %v", err)
	}
}
