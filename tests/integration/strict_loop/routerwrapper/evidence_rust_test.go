//go:build sluice_f2b_rust_response

package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func f2bTestRoot(t *testing.T) *os.Root {
	t.Helper()
	path, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

func f2bTestChannel(t *testing.T) (*f2bEvidenceChannel, *os.Root) {
	t.Helper()
	root := f2bTestRoot(t)
	channel, err := f2bOpenEvidence(root, filepath.Join(root.Name(), "proof.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = channel.close() })
	return channel, root
}

func TestF2bEvidencePerRequest(t *testing.T) {
	channel, root := f2bTestChannel(t)
	bind := func(values ...string) func(string, string, string) {
		r := httptest.NewRequest("POST", "/v1/messages", nil)
		for _, value := range values {
			r.Header.Add(f2bEvidenceHeader, value)
		}
		return channel.bind(r)
	}
	a := bind("nonce-a")
	b := bind("nonce-b")
	for _, values := range [][]string{nil, {""}, {"nonce-a", "nonce-b"}, {"nonce-a,nonce-b"}, {"bad nonce"}, {strings.Repeat("x", 257)}} {
		if bind(values...) != nil {
			t.Fatal("invalid or unmarked request acquired an observer")
		}
	}
	if a == nil || b == nil {
		t.Fatal("valid request did not acquire its observer")
	}
	b("response-events-decode", "openai-chat", "anthropic-messages")
	a("stream-events-encode", "anthropic-messages", "openai-chat")
	if err := channel.close(); err != nil {
		t.Fatal(err)
	}
	a("ignored after close", "", "")
	raw, err := root.ReadFile("proof.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	want := []f2bEvidenceRecord{
		{1, "nonce-b", "response-events-decode", "openai-chat", "anthropic-messages", false},
		{1, "nonce-a", "stream-events-encode", "anthropic-messages", "openai-chat", true},
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != len(want) {
		t.Fatalf("got %d evidence lines, want %d", len(lines), len(want))
	}
	for i, line := range lines {
		var got f2bEvidenceRecord
		if err := json.Unmarshal([]byte(line), &got); err != nil || got != want[i] {
			t.Fatalf("record %d: got %+v, want %+v, err=%v", i, got, want[i], err)
		}
	}
}

func TestF2bEvidenceCloseConcurrentCallbacks(t *testing.T) {
	channel, root := f2bTestChannel(t)
	r := httptest.NewRequest("POST", "/v1/messages", nil)
	r.Header.Set(f2bEvidenceHeader, "nonce-a")
	observe := channel.bind(r)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 32 {
		wg.Go(func() {
			<-start
			observe("response-events-decode", "openai-chat", "anthropic-messages")
		})
	}
	close(start)
	if err := channel.close(); err != nil {
		t.Fatal(err)
	}
	before, err := root.ReadFile("proof.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	after, err := root.ReadFile("proof.jsonl")
	if err != nil || string(after) != string(before) {
		t.Fatalf("evidence changed after close: %v", err)
	}
}

func TestF2bEvidenceWriteFailureIsReported(t *testing.T) {
	channel, _ := f2bTestChannel(t)
	if err := channel.file.Close(); err != nil {
		t.Fatal(err)
	}
	channel.observe(f2bEvidenceRecord{Version: 1, Nonce: "nonce-a"})
	if err := channel.close(); err == nil || !strings.Contains(err.Error(), "write F2b evidence") {
		t.Fatalf("write error was lost: %v", err)
	}
}

func TestF2bPrepareEvidenceFixtureOnly(t *testing.T) {
	root := f2bTestRoot(t)
	outside := f2bTestRoot(t)
	for _, name := range []string{"HOME", "USERPROFILE"} {
		t.Setenv(name, root.Name())
	}
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "APPDATA", "LOCALAPPDATA", "ROUTER_TEST_RUNTIME_ROOT"} {
		t.Setenv(name, "")
	}
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	const configContents = "# The wrapper must not parse or rewrite TOML.\n"
	if err := root.WriteFile("config.toml", []byte(configContents), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := root.Mkdir("state", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := root.Mkdir("public", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := root.Symlink(filepath.Join(outside.Name(), "config.toml"), "linked.toml"); err != nil {
		t.Fatal(err)
	}
	config, state := filepath.Join(root.Name(), "config.toml"), filepath.Join(root.Name(), "state")
	args := []string{"--config", config, "--state-dir", state, "serve"}
	for _, tc := range []struct {
		name, path string
		args       []string
	}{
		{"duplicate config", "proof.jsonl", []string{"--config", config, "--config", filepath.Join(outside.Name(), "config.toml"), "--state-dir", state, "serve"}},
		{"outside config", "proof.jsonl", []string{"--config", filepath.Join(outside.Name(), "config.toml"), "--state-dir", state, "serve"}},
		{"linked config", "proof.jsonl", []string{"--config", filepath.Join(root.Name(), "linked.toml"), "--state-dir", state, "serve"}},
		{"outside state", "proof.jsonl", []string{"--config", config, "--state-dir", outside.Name(), "serve"}},
		{"outside evidence", filepath.Join(outside.Name(), "proof.jsonl"), args},
		{"public evidence parent", "public/proof.jsonl", args},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path
			if !filepath.IsAbs(path) {
				path = filepath.Join(root.Name(), path)
			}
			t.Setenv(f2bEvidenceEnv, path)
			if _, finish, err := f2bPrepareEvidence(context.Background(), tc.args, root); err == nil {
				_ = finish()
				t.Fatal("unsafe trial invocation was accepted")
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("rejected invocation left evidence: %v", err)
			}
		})
	}

	t.Setenv(f2bEvidenceEnv, filepath.Join(root.Name(), "proof.jsonl"))
	_, finish, err := f2bPrepareEvidence(context.Background(), args, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	if got, err := root.ReadFile("config.toml"); err != nil || string(got) != configContents {
		t.Fatalf("original config changed: %v", err)
	}
	if !reflect.DeepEqual(args, []string{"--config", config, "--state-dir", state, "serve"}) {
		t.Fatal("Core arguments were rewritten")
	}
	if info, err := root.Stat("proof.jsonl"); err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("proof file is not private: %v", err)
	}
	if _, finish, err := f2bPrepareEvidence(context.Background(), args, root); err == nil {
		_ = finish()
		t.Fatal("reused an existing proof file")
	}
}
