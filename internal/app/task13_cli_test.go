package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/platform"
)

func TestConfiguredCLIInputBeforeIO(t *testing.T) {
	deps := cliDeps{defaultPaths: func() (platform.Paths, error) { t.Fatal("invalid args resolved paths"); return platform.Paths{}, nil }}
	for _, args := range [][]string{
		{"provider"}, {"provider", "show", "a"}, {"model", "list"}, {"offering", "list"},
		{"provider", "list", "--source", "SECRET"}, {"endpoint", "show", "BAD"},
		{"endpoint", "list", "extra"}, {"provider", "list", "--json", "extra"}, {"provider", "list", "--provider"},
		{"doctor", "--provider", "a"}, {"doctor", "--live", "--provider"}, {"doctor", "--live", "--provider="},
	} {
		code, out, stderr := runCLIWithDeps(t, deps, args...)
		if code != ExitInput || out != "" || stderr == "" || strings.Contains(stderr, "SECRET") || strings.Contains(stderr, "BAD") {
			t.Fatal(args, code, out, stderr)
		}
	}
}

func TestAPI2ControlClient404DoesNotFallback(t *testing.T) {
	for _, status := range []int{404, 405} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if r.URL.Path != "/api/v3/snapshot" || r.Method != "GET" {
				t.Error("fallback or write")
			}
			w.WriteHeader(status)
			w.Write([]byte("PRIVATE_SENTINEL"))
		}))
		_, err := fetchSnapshot(context.Background(), strings.TrimPrefix(srv.URL, "http://"), "control-only")
		srv.Close()
		if err == nil || err.Error() != "control_api_incompatible" || calls != 1 {
			t.Fatal(calls, err)
		}
	}
}

func TestConfiguredCLIListsTOMLWithoutCoreOrDB(t *testing.T) {
	path, state := hotCLIPaths(t)
	db := filepath.Join(state, platform.DatabaseName)
	if err := os.WriteFile(db, []byte("NOT_SQLITE"), 0600); err != nil {
		t.Fatal(err)
	}
	deps := cliDeps{controlFetch: func(context.Context, string, string) ([]byte, error) { t.Fatal("list contacted Core"); return nil, nil }}
	for _, noun := range []string{"provider", "endpoint"} {
		for _, format := range []bool{false, true} {
			args := []string{"--config", path, "--state-dir", state, noun, "list"}
			if format {
				args = append(args, "--json")
			}
			code, out, stderr := runCLIWithDeps(t, deps, args...)
			if noun == "endpoint" {
				if code != ExitInput || out != "" || !strings.Contains(stderr, "unknown command") {
					t.Fatal("removed endpoint command performed I/O", code, out, stderr)
				}
				continue
			}
			if code != 0 || stderr != "" || !strings.Contains(out, map[string]string{"provider": "DeepSeek", "endpoint": "chat"}[noun]) {
				t.Fatal(code, out, stderr)
			}
			for _, s := range []string{"HOT_CLI_A", "HOT_CLI_B", "a.example.invalid", "selected", "current", "registry"} {
				if strings.Contains(out+stderr, s) {
					t.Fatal("private/observational metadata leaked", s)
				}
			}
		}
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(db + suffix); !os.IsNotExist(err) {
			t.Fatal("DB opened")
		}
	}
	b, err := os.ReadFile(db)
	if err != nil || string(b) != "NOT_SQLITE" {
		t.Fatal("DB changed")
	}
}
