package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"sluice/scripts/pkgbuild"
)

func TestTUIBuildCommandCarriesSameIdentity(t *testing.T) {
	t.Setenv("ROUTER_VERSION", "ambient")
	t.Setenv("ROUTER_COMMIT", "ambient")
	target, err := pkgbuild.ParseTarget("darwin/arm64")
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("a", 40)
	cmd := tuiBuildCommand("/tmp/repo", target, "/installed/bun", "/tmp/out", "/tmp/inventory", "0.1.0-registry-readonly", commit)
	for _, want := range []string{"ROUTER_VERSION=0.1.0-registry-readonly", "ROUTER_COMMIT=" + commit, "ROUTER_TUI_TARGET=bun-darwin-arm64", "ROUTER_TUI_OUTFILE=/tmp/out", "ROUTER_TUI_INVENTORY=/tmp/inventory"} {
		if !slices.Contains(cmd.Env, want) {
			t.Fatalf("missing %s", want)
		}
	}
	for _, entry := range cmd.Env {
		if entry == "ROUTER_VERSION=ambient" || entry == "ROUTER_COMMIT=ambient" {
			t.Fatal("ambient identity survived")
		}
	}
	if cmd.Dir != "/tmp/repo" || !slices.Equal(cmd.Args, []string{"/installed/bun", "/tmp/repo/scripts/build-tui.ts"}) {
		t.Fatal("build command changed")
	}
}

func TestReleaseIdentityValidation(t *testing.T) {
	for _, bad := range []string{"", "dev", "none", "unknown", strings.Repeat("a", 257), strings.Repeat("界", 86), "key\nsecret", "key\u0085secret"} {
		if err := validateReleaseIdentity(bad, "abc"); err == nil || err.Error() != "release_identity_required" {
			t.Fatalf("unsafe identity accepted or echoed: %q", bad)
		}
	}
	if err := validateReleaseIdentity(strings.Repeat("界", 85), strings.Repeat("a", 256)); err != nil {
		t.Fatal(err)
	}
	target, _ := pkgbuild.ParseTarget("darwin/arm64")
	cmd := tuiBuildCommand("/tmp/repo", target, "/installed/bun", "/tmp/out", "/tmp/inventory", "dev", "abc")
	if cmd.Err == nil || cmd.Err.Error() != "release_identity_required" {
		t.Fatal("invalid command must fail before execution")
	}
}

func TestCoreLDFlagsDoNotInjectOptions(t *testing.T) {
	flags, err := coreLDFlags("release -X attacker=value", "abc", "2026-10-05T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(flags, "-X 'sluice/internal/app.Version=release -X attacker=value'") {
		t.Fatal("identity not quoted as one operand")
	}
	if _, err := coreLDFlags("release ' \"", "abc", "date"); err == nil || err.Error() != "release_identity_not_linker_encodable" {
		t.Fatal("unencodable linker operand did not fail closed")
	}
}

func TestTUIInventoryIdentityParity(t *testing.T) {
	for _, raw := range []string{`{}`, `{"version":"release","commit":"other"}`, `{"version":"other","commit":"abc"}`, `{"version":"release","commit":"abc"}`} {
		var inv tuiInventory
		if err := json.Unmarshal([]byte(raw), &inv); err != nil {
			t.Fatal(err)
		}
		err := inv.validateIdentity("release", "abc")
		if (err == nil) != (raw == `{"version":"release","commit":"abc"}`) {
			t.Fatal("inventory parity not enforced")
		}
		if err != nil && err.Error() != "tui inventory identity mismatch" {
			t.Fatal("unsafe identity error")
		}
	}
}
