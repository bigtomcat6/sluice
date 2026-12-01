//go:build darwin

package coreruntime_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/platform"
)

// buildLayoutExecutable builds one real Go executable whose recorded main
// module and main package are the supplied paths. Compiled build information,
// not a manifest or file name, is what the execution gate inspects. A module
// that reused its module name with the old command package is the transitional
// identity an earlier rename step could produce.
func buildLayoutExecutable(t *testing.T, module, commandPath string) []byte {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+module+"\n\ngo 1.25.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sourceDir := filepath.Join(dir, filepath.FromSlash(commandPath))
	if err := os.MkdirAll(sourceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "router")
	command := exec.Command("go", "build", "-trimpath", "-o", binary, "./"+commandPath)
	command.Dir = dir
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build %s/%s layout fixture: %v\n%s", module, commandPath, err, out)
	}
	raw, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func stageOfficialLayoutCandidate(t *testing.T, paths platform.RuntimePaths, raw []byte) coreruntime.Candidate {
	t.Helper()
	code, err := coreruntime.CodeSHA256(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: appFixture(t, raw, code)}, paths, testTrust())
	if err != nil {
		t.Fatalf("stage official layout fixture: %v", err)
	}
	return candidate
}

func stageCustomLayoutCandidate(t *testing.T, paths platform.RuntimePaths, raw []byte) coreruntime.Candidate {
	t.Helper()
	router := filepath.Join(t.TempDir(), "router")
	if err := os.WriteFile(router, raw, 0o700); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(t.TempDir(), "settings.json")
	raw, err := json.Marshal(map[string]any{"schema_version": 1, "revision": "1", "router_path": router})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	candidate, err := coreruntime.StageCustom(context.Background(), settings, paths)
	if err != nil {
		t.Fatalf("stage custom layout fixture: %v", err)
	}
	return candidate
}

func requireLayoutCandidateInvalid(t *testing.T, err error) {
	t.Helper()
	var stage *coreruntime.StageError
	if !errors.As(err, &stage) || stage.Code != coreruntime.CodeCandidateInvalid {
		t.Fatalf("layout refusal = %v, want %s", err, coreruntime.CodeCandidateInvalid)
	}
}

// TestExecutableLayoutSeparatesCurrentFromHistoricalOfficialCandidates pins that
// an official candidate remains cold-readable and digest-verified after
// migration while only a build from the current Sluice module may be executed.
func TestExecutableLayoutSeparatesCurrentFromHistoricalOfficialCandidates(t *testing.T) {
	paths := runtimePaths(t)
	current := stageOfficialLayoutCandidate(t, paths, buildLayoutExecutable(t, "sluice", "cmd/sluice"))
	// The previous ModelRouter rename reused its module name but still built
	// the older command package, which keeps the pre-ModelRouter default layout.
	transitional := stageOfficialLayoutCandidate(t, paths, buildLayoutExecutable(t, "model-router", "cmd/router"))
	previous := stageOfficialLayoutCandidate(t, paths, buildLayoutExecutable(t, "model-router", "cmd/model-router"))
	legacy := stageOfficialLayoutCandidate(t, paths, buildLayoutExecutable(t, "local-llm-router", "cmd/router"))
	unknown := stageOfficialLayoutCandidate(t, paths, buildLayoutExecutable(t, "example.com/other", "cmd/other"))

	if _, _, err := coreruntime.LoadExecutableCandidate(current.Path); err != nil {
		t.Fatalf("current command candidate refused: %v", err)
	}
	for name, candidate := range map[string]coreruntime.Candidate{
		"transitional": transitional, "previous": previous, "legacy": legacy, "unknown": unknown,
	} {
		t.Run(name, func(t *testing.T) {
			beforeManifest, err := os.ReadFile(candidate.ManifestPath)
			if err != nil {
				t.Fatal(err)
			}
			beforeBinary, err := os.ReadFile(candidate.Path)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := coreruntime.LoadCandidate(candidate.Path); err != nil {
				t.Fatalf("cold read refused: %v", err)
			}
			_, _, err = coreruntime.LoadExecutableCandidate(candidate.Path)
			requireLayoutCandidateInvalid(t, err)
			afterManifest, err := os.ReadFile(candidate.ManifestPath)
			if err != nil || !bytes.Equal(beforeManifest, afterManifest) {
				t.Fatalf("refused candidate changed manifest: %v", err)
			}
			afterBinary, err := os.ReadFile(candidate.Path)
			if err != nil || !bytes.Equal(beforeBinary, afterBinary) {
				t.Fatalf("refused candidate changed bytes: %v", err)
			}
		})
	}
}

// TestExecutableLayoutKeepsCustomManualAuthorityExceptHistoricalRouters
// pins the custom rule: a non-Go or unrelated-module custom executable keeps its
// existing manual authority, while a ModelRouter or LocalLLMRouter build from a
// pre-Sluice command layout is refused execution because it would still acquire
// the old default locks.
func TestExecutableLayoutKeepsCustomManualAuthorityExceptHistoricalRouters(t *testing.T) {
	paths := runtimePaths(t)
	allowed := map[string][]byte{
		"non-go":       []byte("#!/bin/sh\nexit 0\n"),
		"current":      buildLayoutExecutable(t, "sluice", "cmd/sluice"),
		"other-module": buildLayoutExecutable(t, "example.com/custom", "cmd/custom"),
		"command-line": buildCommandLineExecutable(t),
	}
	for name, raw := range allowed {
		t.Run(name, func(t *testing.T) {
			candidate := stageCustomLayoutCandidate(t, paths, raw)
			if _, _, err := coreruntime.LoadExecutableCandidate(candidate.Path); err != nil {
				t.Fatalf("custom candidate refused execution: %v", err)
			}
		})
	}
	for name, raw := range map[string][]byte{
		"legacy-local-llm-router":   buildLayoutExecutable(t, "local-llm-router", "cmd/router"),
		"transitional-model-router": buildLayoutExecutable(t, "model-router", "cmd/router"),
		"previous-model-router":     buildLayoutExecutable(t, "model-router", "cmd/model-router"),
	} {
		t.Run(name, func(t *testing.T) {
			candidate := stageCustomLayoutCandidate(t, paths, raw)
			if _, _, err := coreruntime.LoadCandidate(candidate.Path); err != nil {
				t.Fatalf("custom registration is no longer readable: %v", err)
			}
			_, _, err := coreruntime.LoadExecutableCandidate(candidate.Path)
			requireLayoutCandidateInvalid(t, err)
		})
	}
}

// buildCommandLineExecutable covers the file-list build shape: Go records an
// empty main module, which is unknown layout support and therefore executable
// only under the existing custom authority.
func buildCommandLineExecutable(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	if err := os.WriteFile(source, []byte("package main\n\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "router")
	command := exec.Command("go", "build", "-o", binary, source)
	command.Dir = dir
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build command-line fixture: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
