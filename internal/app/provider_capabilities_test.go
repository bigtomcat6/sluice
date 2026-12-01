package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/control"
	"sluice/internal/platform"
	"sluice/internal/providercapability"
)

const (
	providerCapabilitiesHeading = "Source capability inventory; not a list of runnable providers."
	providerCapabilitiesUsage   = "usage: sluice provider capabilities [--json]"
)

// capabilityRejectTransport fails the test on any attempted network dispatch.
// It proves the offline boundary without contacting a real or fake server.
type capabilityRejectTransport struct {
	t *testing.T
}

func (p capabilityRejectTransport) RoundTrip(*http.Request) (*http.Response, error) {
	p.t.Error("unexpected network")
	return nil, errors.New("capability test forbids network")
}

// capabilityOfflineDeps makes every pre-existing CLI boundary call fail the
// test. Provider capabilities may only read the embedded catalog and format it.
func capabilityOfflineDeps(t *testing.T) cliDeps {
	t.Helper()
	return cliDeps{
		defaultPaths: func() (platform.Paths, error) {
			t.Error("provider capabilities resolved default paths")
			return platform.Paths{}, errors.New("unexpected default paths")
		},
		controlFetch: func(context.Context, string, string) ([]byte, error) {
			t.Error("provider capabilities contacted the control endpoint")
			return nil, errors.New("unexpected control fetch")
		},
		controlPost: func(context.Context, string, string, string, string) (control.SelectionResult, error) {
			t.Error("provider capabilities posted a control selection")
			return control.SelectionResult{}, errors.New("unexpected control post")
		},
		loadCatalog: func() ([]catalog.Template, error) {
			t.Error("provider capabilities loaded the runtime provider catalog")
			return nil, errors.New("unexpected runtime catalog load")
		},
		probeTransport: capabilityRejectTransport{t: t},
	}
}

func runCapabilityCLI(t *testing.T, deps cliDeps, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = runWithDeps(context.Background(), args, &out, &errOut, deps)
	return code, out.String(), errOut.String()
}

func capabilityCLIArgs(configPath, stateDir string, args ...string) []string {
	return append([]string{"--config", configPath, "--state-dir", stateDir, "provider", "capabilities"}, args...)
}

func TestProviderCapabilitiesCLIJSON(t *testing.T) {
	root := t.TempDir()
	isolateTestHome(t, root)
	configPath := filepath.Join(root, "absent", "config.toml")
	stateDir := filepath.Join(root, "absent-state")
	want, err := providercapability.Load()
	if err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := runCapabilityCLI(t, capabilityOfflineDeps(t), capabilityCLIArgs(configPath, stateDir, "--json")...)
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("code = %d, stderr = %q", code, stderr)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stdout), &top); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if len(top) != 3 || top["schema_version"] == nil || top["source_revision"] == nil || top["entries"] == nil {
		t.Fatalf("JSON output has configuration or credential fields: %v", top)
	}
	var got providercapability.Catalog
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("decode catalog output: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("CLI catalog differs from providercapability.Load")
	}
}

func TestProviderCapabilitiesCLITextAndHelp(t *testing.T) {
	root := t.TempDir()
	isolateTestHome(t, root)
	configPath := filepath.Join(root, "absent", "config.toml")
	stateDir := filepath.Join(root, "absent-state")
	want, err := providercapability.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(want.Entries) != 78 {
		t.Fatalf("inventory entries = %d, want 78", len(want.Entries))
	}

	code, stdout, stderr := runCapabilityCLI(t, capabilityOfflineDeps(t), capabilityCLIArgs(configPath, stateDir)...)
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("code = %d, stderr = %q", code, stderr)
	}
	if !strings.HasSuffix(stdout, "\n") {
		t.Fatalf("text output does not end with a newline: %q", stdout)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) != 1+len(want.Entries) {
		t.Fatalf("text lines = %d, want %d", len(lines), 1+len(want.Entries))
	}
	if lines[0] != providerCapabilitiesHeading {
		t.Fatalf("heading = %q, want %q", lines[0], providerCapabilitiesHeading)
	}
	for i, entry := range want.Entries {
		preset := entry.RuntimePreset
		if preset == "" {
			preset = "-"
		}
		wantLine := fmt.Sprintf("source: magpie:%s group=%s runtime_preset=%s assessment=unverified", entry.ID, entry.Group, preset)
		if lines[i+1] != wantLine {
			t.Fatalf("line %d = %q, want %q", i+2, lines[i+1], wantLine)
		}
	}

	code, stdout, stderr = runCapabilityCLI(t, capabilityOfflineDeps(t), "--config", "never-read", "--state-dir", "never-created", "help")
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("help code = %d, stderr = %q", code, stderr)
	}
	for _, text := range []string{"provider capabilities [--json]", "provider list [--json]"} {
		if !strings.Contains(stdout, text) {
			t.Errorf("help missing %q", text)
		}
	}
}

func TestProviderCapabilitiesCLIRejectsArguments(t *testing.T) {
	root := t.TempDir()
	isolateTestHome(t, root)
	configPath := filepath.Join(root, "absent", "config.toml")
	stateDir := filepath.Join(root, "absent-state")
	cases := []struct {
		name string
		args []string
	}{
		{"duplicate-json", []string{"--json", "--json"}},
		{"refresh", []string{"--refresh"}},
		{"live", []string{"--live"}},
		{"extra-id", []string{"openrouter"}},
		{"unknown-flag", []string{"--unknown"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runCapabilityCLI(t, capabilityOfflineDeps(t), capabilityCLIArgs(configPath, stateDir, tc.args...)...)
			if code != ExitInput || stdout != "" || stderr != providerCapabilitiesUsage+"\n" {
				t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout, stderr)
			}
		})
	}
}

func TestProviderCapabilitiesCLIOfflineNoStateAccess(t *testing.T) {
	root := t.TempDir()
	isolateTestHome(t, root)
	configPath := filepath.Join(root, "absent", "config.toml")
	stateDir := filepath.Join(root, "absent-state")
	sentinelPath := filepath.Join(root, "sentinel.bin")
	sentinel := []byte("capability-sentinel-unchanged\x00\x01")
	if err := os.WriteFile(sentinelPath, sentinel, 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"text", nil},
		{"json", []string{"--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runCapabilityCLI(t, capabilityOfflineDeps(t), capabilityCLIArgs(configPath, stateDir, tc.args...)...)
			if code != ExitSuccess || stdout == "" || stderr != "" {
				t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout, stderr)
			}
			for _, path := range []string{filepath.Dir(configPath), configPath, stateDir} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("offline command touched %s: %v", path, err)
				}
			}
			got, err := os.ReadFile(sentinelPath)
			if err != nil || !bytes.Equal(got, sentinel) {
				t.Fatalf("sentinel changed: %q, %v", got, err)
			}
		})
	}
}

func TestProviderCapabilitiesPreservesProviderList(t *testing.T) {
	root := t.TempDir()
	isolateTestHome(t, root)
	configPath := filepath.Join(root, "absent", "config.toml")
	stateDir := filepath.Join(root, "absent-state")
	listArgs := []string{"--config", configPath, "--state-dir", stateDir, "provider", "list", "--json"}
	deps := capabilityOfflineDeps(t)

	code, before, stderr := runCapabilityCLI(t, deps, listArgs...)
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("provider list before: code = %d, stderr = %q", code, stderr)
	}
	code, _, stderr = runCapabilityCLI(t, deps, capabilityCLIArgs(configPath, stateDir, "--json")...)
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("provider capabilities: code = %d, stderr = %q", code, stderr)
	}
	code, after, stderr := runCapabilityCLI(t, deps, listArgs...)
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("provider list after: code = %d, stderr = %q", code, stderr)
	}
	if before != after {
		t.Fatal("provider list output changed after provider capabilities")
	}

	var list struct {
		Providers []routingCLIProvider `json:"providers"`
	}
	if err := json.Unmarshal([]byte(after), &list); err != nil {
		t.Fatalf("decode provider list: %v", err)
	}
	builtins := catalog.Builtins()
	if len(list.Providers) != len(builtins) {
		t.Fatalf("providers = %d, want %d", len(list.Providers), len(builtins))
	}
	for i, want := range builtins {
		got := list.Providers[i]
		if got.ID != want.ID || got.Verified != want.Verified || got.API != "openai-compatible" {
			t.Fatalf("provider %d = %+v, want id=%s verified=%t", i, got, want.ID, want.Verified)
		}
		if len(got.Models) != 1 || got.Models[0].ID != catalog.PublicModel || got.Models[0].Limit.Context != want.Limit.Context || got.Models[0].Limit.Output != want.Limit.Output {
			t.Fatalf("provider %s models = %+v, want %s %+v", got.ID, got.Models, catalog.PublicModel, want.Limit)
		}
	}
	for _, fragment := range []string{"source_revision", `"entries"`, `"group"`, `"runtime_preset"`, `"capabilities"`} {
		if strings.Contains(after, fragment) {
			t.Fatalf("provider list output contains capability field %q", fragment)
		}
	}
}
