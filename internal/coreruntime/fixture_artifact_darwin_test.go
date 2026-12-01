//go:build darwin

package coreruntime_test

import (
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

func actualFixtureArtifact(t *testing.T) string {
	t.Helper()
	if dir := os.Getenv("MODE_ARTIFACTS"); dir != "" {
		path := filepath.Join(dir, "router-fixture-final")
		if _, err := os.Stat(path); err == nil {
			return path
		}
		// Initial byte-rejection RED uses the preimplementation feasibility bytes.
		if !strings.Contains(t.Name(), "FixtureEnvelope") {
			return filepath.Join(dir, "router-fixture")
		}
	}
	_, file, _, _ := runtime.Caller(0)
	repo := filepath.Clean(filepath.Join(filepath.Dir(file), "../.."))
	cmd := exec.Command("/usr/bin/git", "-C", repo, "rev-parse", "HEAD")
	commit, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, dir := range []string{"cmd", "internal"} {
		if err := filepath.WalkDir(filepath.Join(repo, dir), func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && !strings.HasSuffix(p, "_test.go") {
				paths = append(paths, p)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	paths = append(paths, filepath.Join(repo, "go.mod"), filepath.Join(repo, "go.sum"))
	sort.Strings(paths)
	h := sha256.New()
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = h.Write([]byte(path[len(repo):]))
		_, _ = h.Write(raw)
	}
	path := filepath.Join(t.TempDir(), "router-fixture")
	flags := "-X sluice/internal/app.Version=0.0.0-lifecyclefixture -X sluice/internal/app.Commit=" + strings.TrimSpace(string(commit)) + " -X sluice/internal/coreruntime.fixtureSourceSHA256=" + hex.EncodeToString(h.Sum(nil))
	cmd = exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-tags", "lifecyclefixture", "-ldflags", flags, "-o", path, "./cmd/sluice")
	cmd.Dir = repo
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile actual fixture: %v: %s", err, output)
	}
	return path
}

func fixtureArtifactFacts(t *testing.T, path string) (string, string, string, bool) {
	t.Helper()
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := map[string]string{}
	for _, v := range info.Settings {
		s[v.Key] = v.Value
	}
	values := map[string]string{}
	f := strings.Fields(s["-ldflags"])
	for i := 0; i < len(f); i++ {
		if f[i] == "-X" && i+1 < len(f) {
			i++
			p := strings.SplitN(f[i], "=", 2)
			if len(p) == 2 {
				values[p[0]] = p[1]
			}
		}
	}
	return values["sluice/internal/app.Version"], s["vcs.revision"], values["sluice/internal/coreruntime.fixtureSourceSHA256"], s["vcs.modified"] == "true"
}
