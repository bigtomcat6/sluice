package platform_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Executes the packaged smoke's actual identity gate; a wrong compiled TUI,
// wrong live Core, unknown known-shape key or coercive boolean must not pass.
func TestRegistryPackageIdentityValidator(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("NOT_RUN: python3 missing")
	}
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.sh")
	if err != nil {
		t.Fatal(err)
	}
	const marker = "# Native identity validator\n"
	start := strings.Index(string(raw), marker)
	if start < 0 {
		t.Fatal("native identity gate missing")
	}
	body := string(raw)[start:]
	end := strings.Index(body, "\nPY\n")
	if end < 0 {
		t.Fatal("native identity gate unterminated")
	}
	dir := t.TempDir()
	validator := filepath.Join(dir, "validator.py")
	if err = os.WriteFile(validator, []byte(body[:end]), 0600); err != nil {
		t.Fatal(err)
	}
	build := map[string]any{"version": "0.1.0-registry-readonly", "commit": strings.Repeat("a", 40)}
	for _, damage := range []string{"none", "tui-identity", "core-identity", "unknown-key", "bool-type", "duplicate", "missing-render"} {
		t.Run(damage, func(t *testing.T) {
			report := map[string]any{"phase": "rendered", "app": "router-tui", "core_build": build, "product": true, "platform": "darwin", "arch": "arm64", "bun": "1.3.14", "opentui_core": "0.5.11", "opentui_solid": "0.5.11", "solid_js": "1.9.15", "native_library_loaded": true, "rendered": true}
			snapshot := map[string]any{"core_build": build}
			if damage == "tui-identity" {
				report["core_build"] = map[string]any{"version": "wrong", "commit": build["commit"]}
			}
			if damage == "core-identity" {
				snapshot["core_build"] = map[string]any{"version": "wrong", "commit": build["commit"]}
			}
			if damage == "unknown-key" {
				report["private"] = "DO_NOT_REFLECT"
			}
			if damage == "bool-type" {
				report["native_library_loaded"] = 1
			}
			if damage == "missing-render" {
				report["rendered"] = false
			}
			write := func(name string, value any) string {
				blob, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				p := filepath.Join(dir, name)
				if err = os.WriteFile(p, blob, 0600); err != nil {
					t.Fatal(err)
				}
				return p
			}
			inventory := write("inventory", build)
			status := write("status", snapshot)
			blob, _ := json.Marshal(report)
			if damage == "duplicate" {
				blob = []byte(strings.Replace(string(blob), `"app":"router-tui"`, `"app":"router-tui","app":"router-tui"`, 1))
			}
			tui := filepath.Join(dir, "tui")
			if err = os.WriteFile(tui, append([]byte("ROUTER_TUI_SELFTEST "), blob...), 0600); err != nil {
				t.Fatal(err)
			}
			version := filepath.Join(dir, "version")
			if err = os.WriteFile(version, []byte("sluice 0.1.0-registry-readonly commit="+build["commit"].(string)+" built=test\n"), 0600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(python, validator, inventory, status, tui, version).CombinedOutput()
			if damage == "none" {
				if err != nil {
					t.Fatal("valid native identity rejected")
				}
			} else if err == nil || string(out) != "package-smoke: native identity check failed\n" {
				t.Fatal("unsafe or missing identity rejection")
			}
		})
	}
}
