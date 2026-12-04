package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/session"
	"sluice/internal/store"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const hotUseConfig = `schema_version=4
[server]
data_addr="127.0.0.1:18787"
control_addr="127.0.0.1:18788"
[endpoints.edited]
path_prefix="/edited"
model="deepseek-v4.1-flash"
`

func hotUsePaths(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	path, state := filepath.Join(root, "config.toml"), filepath.Join(root, "state")
	if err := os.WriteFile(path, []byte(hotUseConfig), 0600); err != nil {
		t.Fatal(err)
	}
	if err := platform.EnsureState(state); err != nil {
		t.Fatal(err)
	}
	return path, state
}

// Produce the real Task 7 envelope, including two provider-scoped models with
// the same model ID. Selection must not apply old offering/model identities.
// hotUseSnapshot produces the control wire the use/status clients consume. The
// shared API2 decoder still enforces the legacy min-across-upstreams limit
// contract (the formal nullable wire stays M2 Tasks 18-19), so the fixture
// builds a minimal decodable snapshot rather than a product snapshot with the
// fixed declaration advertisement.
func hotUseSnapshot(t *testing.T, multi bool) []byte {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	epoch, err := newEpoch()
	if err != nil {
		t.Fatal(err)
	}
	s := control.Snapshot{
		APIVersion: control.APIVersion, CoreBuild: control.CoreBuild{Version: Version, Commit: Commit}, ServerEpoch: epoch, Sequence: "1", GeneratedAt: now,
		ConfigRevision: strings.Repeat("a", 64), DataState: control.DataStateReady,
		Settings: control.Settings{ConfigPath: "synthetic.toml", DataAddr: "127.0.0.1:18787", ControlAddr: "127.0.0.1:18788"},
		Status:   control.Status{Ready: true},
		Providers: []control.ProviderConfig{
			{ID: "a", Name: "A", API: "openai-compatible", CredentialSource: "env", Models: []control.ModelConfig{{ID: catalog.PublicModel, ContextLimit: 8192, OutputLimit: 4096}}},
			{ID: "b", Name: "B", API: "openai-compatible", CredentialSource: "env", Models: []control.ModelConfig{{ID: catalog.PublicModel, ContextLimit: 4096, OutputLimit: 2048}}},
		},
		Sessions: []control.RoutingSession{}, RecentRequests: []control.RoutingRequest{}, RouteStats: []control.RouteStats{}, RouteStatsWindowSeconds: 900,
		Endpoints:  []control.EndpointConfig{{ID: "running", Default: "a", ContextLimit: 4096, OutputLimit: 2048, Upstreams: []control.UpstreamConfig{{Provider: "a", Model: catalog.PublicModel}, {Provider: "b", Model: catalog.PublicModel}}}},
		Selections: []control.SelectionSummary{{Endpoint: "running", Default: "a", Current: "a", Generation: "1", SelectedAt: now, FinishingSessions: map[string]int64{}}},
	}
	if multi {
		s.Endpoints = append(s.Endpoints, control.EndpointConfig{ID: "second", Default: "b", ContextLimit: 4096, OutputLimit: 2048, Upstreams: []control.UpstreamConfig{{Provider: "b", Model: catalog.PublicModel}}})
		s.Selections = append(s.Selections, control.SelectionSummary{Endpoint: "second", Default: "b", Current: "b", Generation: "1", SelectedAt: now, FinishingSessions: map[string]int64{}})
	}
	for i := range s.Providers {
		s.Providers[i].BaseURL = "https://example.invalid/v1"
		s.Providers[i].CacheTTLSeconds = 300
		for j := range s.Providers[i].Models {
			s.Providers[i].Models[j].Upstream = catalog.PublicModel
		}
	}
	for i := range s.Endpoints {
		s.Endpoints[i].Models = []string{catalog.PublicModel}
		s.Endpoints[i].Model = catalog.PublicModel
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestHotUseOffline(t *testing.T) {
	path, state := hotUsePaths(t)
	var out, stderr bytes.Buffer
	var posts atomic.Int32
	code := runWithDeps(context.Background(), []string{"--config", path, "--state-dir", state, "use", "a", "--endpoint", "running", "--json"}, &out, &stderr, cliDeps{
		controlFetch: func(context.Context, string, string) ([]byte, error) { return nil, errors.New("FILE_CONTENT_SENTINEL") },
		controlPost: func(context.Context, string, string, string, string) (control.SelectionResult, error) {
			posts.Add(1)
			return control.SelectionResult{}, errors.New("FILE_CONTENT_SENTINEL")
		},
	})
	if code != 3 || !strings.Contains(stderr.String(), "sluice serve") || out.Len() != 0 || posts.Load() != 0 || strings.Contains(stderr.String(), "SENTINEL") {
		t.Fatal(code, out.String(), stderr.String())
	}
	if _, err := os.Stat(filepath.Join(state, platform.DatabaseName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("CLI created DB")
	}
}

func TestHotUseAddressOnlyUnactivatedEdits(t *testing.T) {
	base := hotUseSnapshot(t, false)
	for _, tc := range []struct{ name, old, edit string }{
		{"unknown root key", `schema_version=4`, "schema_version=4\nbogus=1"},
		{"bad path prefix", `path_prefix="/edited"`, `path_prefix="bad prefix"`},
		{"unknown model", `model="deepseek-v4.1-flash"`, `model="absent"`},
		{"unknown endpoint field", `path_prefix="/edited"`, "path_prefix=\"/edited\"\nbogus=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, state := hotUsePaths(t)
			raw := []byte(strings.Replace(hotUseConfig, tc.old, tc.edit, 1))
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadRoutingConfig(path); err == nil {
				t.Fatal("full config parsing accepted invalid candidate")
			}
			var out, stderr bytes.Buffer
			var fetches, posts int
			code := runWithDeps(context.Background(), []string{"--config", path, "--state-dir", state, "use", "b", "--json"}, &out, &stderr, cliDeps{
				controlFetch: func(_ context.Context, addr, token string) ([]byte, error) {
					fetches++
					if addr != "127.0.0.1:18788" || token == "" {
						t.Fatal("unsafe fetch destination")
					}
					return base, nil
				},
				controlPost: func(_ context.Context, addr, token, ep, provider string) (control.SelectionResult, error) {
					posts++
					if addr != "127.0.0.1:18788" || token == "" || ep != "running" || provider != "b" {
						t.Fatal("candidate overrode running authority")
					}
					return control.SelectionResult{Endpoint: ep, Previous: "a", Current: provider, Changed: true, Generation: 2, SelectedAt: "2026-10-07T08:00:00Z", FinishingSessions: map[string]int64{}}, nil
				},
			})
			if code != 0 || fetches != 1 || posts != 1 || stderr.Len() != 0 {
				t.Fatal(code, fetches, posts, stderr.String())
			}
			var result control.SelectionResult
			if json.Unmarshal(out.Bytes(), &result) != nil || result.Endpoint != "running" || result.Current != "b" {
				t.Fatal(out.String())
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(after, raw) {
				t.Fatal("use edited candidate")
			}
			if _, err := os.Stat(filepath.Join(state, platform.DatabaseName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("use opened DB")
			}
		})
	}
}

func TestHotUseAddressProjectionRejectsBeforeIO(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"syntax", hotUseConfig + "\nprivate=\"SECRET_SENTINEL"},
		{"UTF8", hotUseConfig + "#\xff SECRET_SENTINEL"},
		{"capacity", "#" + strings.Repeat("x", maxConfigReadBytes)},
		{"missing schema", strings.Replace(hotUseConfig, "schema_version=4", "", 1)},
		{"wrong schema", strings.Replace(hotUseConfig, "schema_version=4", "schema_version=1", 1)},
		{"schema type", strings.Replace(hotUseConfig, "schema_version=4", "schema_version=2.0", 1)},
		{"missing server", "schema_version=3\n# SECRET_SENTINEL"},
		{"missing address", strings.Replace(hotUseConfig, `control_addr="127.0.0.1:18788"`, "", 1)},
		{"address type", strings.Replace(hotUseConfig, `control_addr="127.0.0.1:18788"`, "control_addr=18788", 1)},
		{"duplicate address", strings.Replace(hotUseConfig, `[server]`, "[server]\ncontrol_addr=\"SECRET_SENTINEL\"", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) { hotUseRejectAddress(t, tc.raw) })
	}
	for _, addr := range []string{"localhost:18788", "[::1]:18788", "0.0.0.0:18788", "127.0.0.2:18788", "example.invalid:18788", "127.0.0.1:80", "127.0.0.1:65536", "127.0.0.1:018788", "127.0.0.1:+18788", "http://127.0.0.1:18788", "127.0.0.1:18788/SECRET_SENTINEL"} {
		t.Run(addr, func(t *testing.T) { hotUseRejectAddress(t, strings.Replace(hotUseConfig, "127.0.0.1:18788", addr, 1)) })
	}
}

func hotUseRejectAddress(t *testing.T, raw string) {
	t.Helper()
	path, state := hotUsePaths(t)
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	code := runWithDeps(context.Background(), []string{"--config", path, "--state-dir", state, "use", "b"}, &out, &stderr, cliDeps{
		controlFetch: func(context.Context, string, string) ([]byte, error) {
			t.Fatal("fetch with invalid address/source")
			return nil, nil
		},
		controlPost: func(context.Context, string, string, string, string) (control.SelectionResult, error) {
			t.Fatal("POST with invalid address/source")
			return control.SelectionResult{}, nil
		},
	})
	if code != 2 || out.Len() != 0 || strings.Contains(stderr.String(), "SENTINEL") {
		t.Fatal(code, stderr.String())
	}
}

func TestHotUseTokenUnavailableDoesNotCreateState(t *testing.T) {
	root := t.TempDir()
	path, state := filepath.Join(root, "config.toml"), filepath.Join(root, "absent-state")
	if err := os.WriteFile(path, []byte(hotUseConfig), 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	code := runWithDeps(context.Background(), []string{"--config", path, "--state-dir", state, "use", "b", "--json"}, &out, &stderr, cliDeps{
		controlFetch: func(context.Context, string, string) ([]byte, error) {
			t.Fatal("fetch before private token validation")
			return nil, nil
		},
		controlPost: func(context.Context, string, string, string, string) (control.SelectionResult, error) {
			t.Fatal("POST before private token validation")
			return control.SelectionResult{}, nil
		},
	})
	if code != 3 || out.Len() != 0 || !strings.Contains(stderr.String(), "control token") || !strings.Contains(stderr.String(), "sluice serve") {
		t.Fatal(code, stderr.String())
	}
	if _, err := os.Stat(state); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("use created private state")
	}
}

func TestHotUseRunningEndpointsFlagsAndExits(t *testing.T) {
	path, state := hotUsePaths(t)
	single, multiple := hotUseSnapshot(t, false), hotUseSnapshot(t, true)
	for _, tc := range []struct {
		name        string
		args        []string
		multi       bool
		failure     *control.SelectionError
		changed     bool
		exit, posts int
	}{
		{"provider first", []string{"b", "--json"}, false, nil, true, 0, 1},
		{"flags first", []string{"--endpoint", "running", "--json", "b"}, true, nil, true, 0, 1},
		{"unchanged", []string{"b"}, false, nil, false, 0, 1},
		{"ambiguous", []string{"b"}, true, nil, false, 2, 0},
		{"two providers", []string{"a", "b"}, false, nil, false, 2, 0},
		{"no provider", []string{"--json"}, false, nil, false, 2, 0},
		{"unknown flag", []string{"b", "--oops"}, false, nil, false, 2, 0},
		{"endpoint missing", []string{"b", "--endpoint"}, false, nil, false, 2, 0},
		{"endpoint empty", []string{"b", "--endpoint", ""}, false, nil, false, 2, 0},
		{"404", []string{"b"}, false, &control.SelectionError{Status: 404, Code: "endpoint_not_found", Message: "endpoint is not configured"}, false, 2, 1},
		{"400", []string{"b"}, false, &control.SelectionError{Status: 400, Code: "provider_not_in_endpoint", Message: "provider is not an endpoint upstream"}, false, 2, 1},
		{"422", []string{"b", "--json"}, false, &control.SelectionError{Status: 422, Code: "credential_unavailable", Message: "provider b {env:HOT_TEST_B}: environment variable is missing or empty"}, false, 2, 1},
		{"503", []string{"b"}, false, &control.SelectionError{Status: 503, Code: "store_unavailable", Message: "selection persistence is unavailable"}, false, 3, 1},
		{"401", []string{"b"}, false, &control.SelectionError{Status: 401, Code: "unauthorized", Message: "a valid control token is required"}, false, 3, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			var posts int
			args := append([]string{"--config", path, "--state-dir", state, "use"}, tc.args...)
			code := runWithDeps(context.Background(), args, &out, &stderr, cliDeps{
				controlFetch: func(context.Context, string, string) ([]byte, error) {
					if tc.multi {
						return multiple, nil
					}
					return single, nil
				},
				controlPost: func(_ context.Context, addr, token, ep, p string) (control.SelectionResult, error) {
					posts++
					if ep != "running" || p != "b" || addr != "127.0.0.1:18788" || token == "" {
						t.Fatalf("wrong control arguments %s %s %s", addr, ep, p)
					}
					if tc.failure != nil {
						return control.SelectionResult{}, tc.failure
					}
					previous := "a"
					if !tc.changed {
						previous = p
					}
					return control.SelectionResult{Endpoint: ep, Previous: previous, Current: p, Changed: tc.changed, Generation: 2, SelectedAt: "2026-10-07T08:00:00Z", FinishingSessions: map[string]int64{"z": 1, "a": 2}}, nil
				},
			})
			if code != tc.exit || posts != tc.posts {
				t.Fatal(code, posts, stderr.String())
			}
			if code != 0 && out.Len() != 0 {
				t.Fatal("error stdout", out.String())
			}
			if code == 0 && strings.Contains(strings.Join(tc.args, " "), "--json") {
				var dto control.SelectionResult
				if json.Unmarshal(out.Bytes(), &dto) != nil || dto.Generation != 2 {
					t.Fatal("not DTO only", out.String())
				}
			}
			if code == 0 && !strings.Contains(strings.Join(tc.args, " "), "--json") {
				if !strings.Contains(out.String(), "代次 2") || strings.Index(out.String(), "a: 2") > strings.Index(out.String(), "z: 1") {
					t.Fatal("human generation/finishing", out.String())
				}
				if !tc.changed && !strings.Contains(out.String(), "已经是 b") {
					t.Fatal(out.String())
				}
			}
			if tc.failure != nil && !strings.Contains(stderr.String(), tc.failure.Message) {
				t.Fatal("lost safe error", stderr.String())
			}
		})
	}
}

func TestHotSelectionAdapterRealHTTPAndNoPublishOnFailure(t *testing.T) {
	var failure atomic.Bool
	d, st, q, dbPath, runtime := hotHarnessRT(t, seams{resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) {
		if failure.Load() {
			return "", &credentials.Error{Code: credentials.CodePermissionDenied, Detail: "FILE_CONTENT_SENTINEL actual-key-sentinel"}
		}
		return "actual-key-sentinel", nil
	}})
	p, err := newRoutingSnapshotProducer(hotConfig(t), "synthetic.toml", st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	p.generateRoutingSnapshot(context.Background(), time.Now())
	srv := httptest.NewServer(control.NewSelectionHandler(p, "control-token", "127.0.0.1:8788", switchForControl(d.router)))
	defer srv.Close()
	post := func(provider string) (int, []byte) {
		r, _ := http.NewRequest("POST", srv.URL+"/api/v3/endpoints/deepseek/selection", strings.NewReader(`{"provider":"`+provider+`"}`))
		r.Host = "127.0.0.1:8788"
		r.Header.Set("Authorization", "Bearer control-token")
		r.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}
	status, raw := post("b")
	if status != 200 {
		t.Fatal(status, string(raw))
	}
	var result control.SelectionResult
	json.Unmarshal(raw, &result)
	if result.Generation != 2 || !result.Changed {
		t.Fatal(result)
	}
	status, raw = post("b")
	json.Unmarshal(raw, &result)
	if status != 200 || result.Changed || result.Generation != 2 {
		t.Fatal(status, result)
	}
	failure.Store(true)
	status, raw = post("b")
	if status != 422 {
		t.Fatal(status, string(raw))
	}
	for _, required := range []string{"b", "{env:HOT_TEST_B}", "private", "permissions"} {
		if !strings.Contains(string(raw), required) {
			t.Fatal("missing useful diagnosis", required, string(raw))
		}
	}
	before, _ := d.router.CurrentSelection("deepseek")
	row, err := st.LoadEndpointSelection(context.Background(), "deepseek")
	if err != nil || row != before || before.ProviderID != "b" || before.Generation != 2 {
		t.Fatal("422 changed selection")
	}
	failure.Store(false)
	hotShutdown(t, q, false)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	status, raw = post("a")
	if status != 503 {
		t.Fatal(status, string(raw))
	}
	after, _ := d.router.CurrentSelection("deepseek")
	if after != before {
		t.Fatal("failed store published")
	}
	reopened, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := reopened.LoadEndpointSelection(context.Background(), "deepseek")
	reopened.Close()
	if err != nil || persisted != before {
		t.Fatal("failed API commit changed durable selection")
	}
	for _, provider := range []string{"INPUT_SENTINEL", "a"} {
		status, raw = post(provider)
		if provider == "INPUT_SENTINEL" && status != 400 {
			t.Fatal(status)
		}
		if strings.Contains(string(raw), "SENTINEL") || strings.Contains(string(raw), "actual-key-sentinel") {
			t.Fatal("secret echoed")
		}
	}
	p.generateRoutingSnapshot(context.Background(), time.Now())
	snap, _ := p.Latest(context.Background())
	raw, _ = json.Marshal(snap)
	if strings.Contains(string(raw), "HOT_TEST_B") || strings.Contains(string(raw), "SENTINEL") || strings.Contains(string(raw), "actual-key-sentinel") {
		t.Fatal("credential metadata leaked in cache")
	}
}

func TestHotSelectionCredentialHumanReasons(t *testing.T) {
	for _, tc := range []struct {
		ref                      credentials.Ref
		reason, reference, human string
	}{
		{credentials.Ref{Kind: "opencode", Path: "/synthetic/auth.json", ProviderID: "CommandCode2"}, "missing", "{opencode:CommandCode2}", "auth file or API-key entry is missing"},
		{credentials.Ref{Kind: "file", Path: "/Original/../Original/key"}, "permission_denied", "{file:/Original/../Original/key}", "private"},
		{credentials.Ref{Kind: "env", Env: "HOT_TEST_B"}, "file_invalid", "{env:HOT_TEST_B}", "invalid"},
	} {
		g, err := configured.CompileGraph(configured.GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", Providers: []configured.ProviderSpec{{ID: "validated", Name: "Test", API: "openai-compatible", BaseURL: "https://example.invalid/v1", Credential: tc.ref, Models: map[string]configured.ModelSpec{"m": {Limit: configured.Limit{Context: 2, Output: 1}}}}}, Endpoints: []configured.EndpointSpec{{ID: "ep", Default: "validated", Upstreams: []configured.Upstream{{Provider: "validated", Model: "m"}}}}})
		if err != nil {
			t.Fatal(err)
		}
		p, _ := g.Provider("validated")
		message := credentialFailureMessage(p.ID, p.Credential, tc.reason)
		for _, s := range []string{"validated", tc.reference, tc.human} {
			if !strings.Contains(message, s) {
				t.Fatal("missing diagnostic", s, message)
			}
		}
		if strings.Contains(credentialFailureMessage(p.ID, p.Credential, "FILE_CONTENT_SENTINEL"), "SENTINEL") {
			t.Fatal("unknown category echoed")
		}
	}
}

func TestHotUsePostTransportNoRedirectRetryAndStrictDTO(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		exit   int
	}{
		{"ok", 200, `{"endpoint":"ep","previous":"a","current":"b","changed":true,"generation":2,"selected_at":"2026-10-07T08:00:00Z","finishing_sessions":{},"pin":null}`, 0},
		{"int64 generation", 200, `{"endpoint":"ep","previous":"a","current":"b","changed":true,"generation":9223372036854775807,"selected_at":"2026-10-07T08:00:00Z","finishing_sessions":{},"pin":null}`, 0},
		{"incomplete", 200, `{"endpoint":"ep","current":"b"}`, 3},
		{"tail", 200, `{} {}`, 3},
		{"duplicate", 200, `{"endpoint":"ep","endpoint":"ep"}`, 3},
		{"null finishing count", 200, `{"endpoint":"ep","previous":"a","current":"b","changed":true,"generation":2,"selected_at":"2026-10-07T08:00:00Z","finishing_sessions":{"a":null},"pin":null}`, 3},
		{"unknown field", 200, `{"endpoint":"ep","previous":"a","current":"b","changed":true,"generation":2,"selected_at":"2026-10-07T08:00:00Z","finishing_sessions":{},"pin":null,"private":"FILE_CONTENT_SENTINEL"}`, 0},
		{"large", 200, strings.Repeat("x", control.MaxSnapshotBytes+1), 3},
		{"auth", 401, `{"error":{"code":"unauthorized","message":"a valid control token is required"}}`, 3},
		{"credential", 422, `{"error":{"code":"credential_unavailable","message":"provider b {env:HOT_TEST_B}: missing or empty environment variable"}}`, 2},
		{"redirect", 307, `{}`, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "POST" || r.URL.RequestURI() != "/api/v3/endpoints/ep/selection" || r.Header.Get("Authorization") != "Bearer synthetic-token" {
					t.Error("wrong request")
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.status == 307 {
					w.Header().Set("Location", "/redirected")
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			_, err := postSelection(context.Background(), strings.TrimPrefix(srv.URL, "http://"), "synthetic-token", "ep", "b")
			if (err == nil) != (tc.exit == 0) || calls.Load() != 1 {
				t.Fatal(err, calls.Load())
			}
			if tc.exit == 2 {
				se, ok := err.(*control.SelectionError)
				if !ok || se.Status != 422 {
					t.Fatal(err)
				}
			}
		})
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	}))
	defer srv.Close()
	_, err := postSelection(context.Background(), strings.TrimPrefix(srv.URL, "http://"), "synthetic-token", "ep", "b")
	if err == nil || calls.Load() != 1 {
		t.Fatal("lost response retried", err, calls.Load())
	}
}

// Foreign errors' Error/As/Unwrap methods must not be inspected by the adapter.
type hotForeignCredential struct{}

func (hotForeignCredential) Error() string { panic("foreign Error invoked") }
func (hotForeignCredential) Unwrap() error { panic("foreign Unwrap invoked") }
func TestHotSelectionForeignCredentialFallback(t *testing.T) {
	d, _, _, _ := hotHarness(t, seams{resolveCredential: func(context.Context, credentials.Ref) (string, error) { return "", hotForeignCredential{} }})
	_, err := switchForControl(d.router).Pin(context.Background(), "deepseek", "b", "")
	e, ok := err.(*control.SelectionError)
	if !ok || e.Status != 422 || !strings.Contains(e.Message, "{env:HOT_TEST_B}") || !strings.Contains(e.Message, "credential is unavailable") {
		t.Fatal("fallback")
	}
}

func TestHotUseSnapshotContractBeforePOST(t *testing.T) {
	path, state := hotUsePaths(t)
	base := hotUseSnapshot(t, false)
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"missing version", func(s map[string]any) { delete(s, "api_version") }},
		{"wrong version", func(s map[string]any) { s["api_version"] = 9 }},
		{"null endpoint id", func(s map[string]any) {
			s["endpoints"].([]any)[0].(map[string]any)["id"] = nil
		}},
		{"duplicate ids", func(s map[string]any) {
			e := s["endpoints"].([]any)
			s["endpoints"] = append(e, e[0])
		}},
		{"wrong source", func(s map[string]any) {
			s["providers"].([]any)[0].(map[string]any)["credential_source"] = "PRIVATE_REF"
		}},
		{"missing build", func(s map[string]any) { delete(s, "core_build") }},
		{"invalid build", func(s map[string]any) { s["core_build"].(map[string]any)["version"] = nil }},
		{"invalid epoch", func(s map[string]any) { s["server_epoch"] = "not-an-epoch" }},
		{"invalid revision", func(s map[string]any) { s["config_revision"] = strings.Repeat("x", 64) }},
		{"version alias only", func(s map[string]any) { s["API_VERSION"] = s["api_version"]; delete(s, "api_version") }},
		{"null ready", func(s map[string]any) { s["status"].(map[string]any)["ready"] = nil }},
		{"missing settings key", func(s map[string]any) { delete(s["settings"].(map[string]any), "control_addr") }},
		{"null provider list", func(s map[string]any) { s["providers"] = nil }},
		{"endpoint alias only", func(s map[string]any) {
			ep := s["endpoints"].([]any)[0].(map[string]any)
			ep["ID"] = ep["id"]
			delete(ep, "id")
		}},
		{"wrong endpoint limit type", func(s map[string]any) {
			s["endpoints"].([]any)[0].(map[string]any)["context_limit"] = "8192"
		}},
		{"null upstream provider", func(s map[string]any) {
			s["endpoints"].([]any)[0].(map[string]any)["upstreams"].([]any)[0].(map[string]any)["provider"] = nil
		}},
		{"wrong nullable reset type", func(s map[string]any) {
			s["selections"].([]any)[0].(map[string]any)["reset_from"] = 1
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s map[string]any
			json.Unmarshal(base, &s)
			tc.mutate(s)
			raw, _ := json.Marshal(s)
			var out, stderr bytes.Buffer
			var posts int
			code := runWithDeps(context.Background(), []string{"--config", path, "--state-dir", state, "use", "b", "--json"}, &out, &stderr, cliDeps{controlFetch: func(context.Context, string, string) ([]byte, error) { return raw, nil }, controlPost: func(context.Context, string, string, string, string) (control.SelectionResult, error) {
				posts++
				return control.SelectionResult{}, nil
			}})
			if code != 3 || posts != 0 || out.Len() != 0 || strings.Contains(stderr.String(), "SENTINEL") {
				t.Fatal(code, posts, stderr.String())
			}
		})
	}
}

func TestHotUseAdditiveSnapshotAndCaseAliases(t *testing.T) {
	base := hotUseSnapshot(t, false)
	for _, aliases := range []bool{false, true} {
		t.Run(map[bool]string{false: "additive", true: "case aliases"}[aliases], func(t *testing.T) {
			var s map[string]any
			if json.Unmarshal(base, &s) != nil {
				t.Fatal("fixture")
			}
			// Walk every populated DTO nesting, including configured rows/upstreams.
			var add func(any)
			add = func(v any) {
				switch v := v.(type) {
				case map[string]any:
					if _, isMap := v["future"]; isMap {
						return
					}
					for key, value := range v {
						add(value)
						if aliases {
							v[strings.ToUpper(key)] = "ALIAS_SECRET_SENTINEL"
						}
					}
					v["future"] = map[string]any{"private": "ADDITIVE_SECRET_SENTINEL"}
				case []any:
					for _, value := range v {
						add(value)
					}
				}
			}
			add(s)
			// Dynamic finishing keys are provider IDs, not additive DTO fields.
			for _, row := range s["selections"].([]any) {
				row.(map[string]any)["finishing_sessions"] = map[string]any{}
			}
			raw, _ := json.Marshal(s)
			path, state := hotUsePaths(t)
			var out, stderr bytes.Buffer
			var posts int
			code := runWithDeps(context.Background(), []string{"--config", path, "--state-dir", state, "use", "b", "--json"}, &out, &stderr, cliDeps{
				controlFetch: func(context.Context, string, string) ([]byte, error) { return raw, nil },
				controlPost: func(_ context.Context, _, _, ep, p string) (control.SelectionResult, error) {
					posts++
					return control.SelectionResult{Endpoint: ep, Previous: "a", Current: p, Changed: true, Generation: 2, SelectedAt: "2026-10-07T08:00:00Z", FinishingSessions: map[string]int64{}}, nil
				},
			})
			var result control.SelectionResult
			if code != 0 || posts != 1 || json.Unmarshal(out.Bytes(), &result) != nil || result.Endpoint != "running" || stderr.Len() != 0 {
				t.Fatal(code, posts, stderr.String())
			}
			if strings.Contains(out.String(), "SENTINEL") {
				t.Fatal("unknown field exposed")
			}
		})
	}
}

func TestHotUseSnapshotAdditiveDoesNotRelaxSourceBoundary(t *testing.T) {
	base := hotUseSnapshot(t, false)
	for _, raw := range [][]byte{
		append(append([]byte{}, base...), []byte(` {}`)...),
		[]byte(strings.TrimSuffix(string(base), "}") + `,"future":{"x":1,"x":2}}`),
		[]byte(strings.TrimSuffix(string(base), "}") + ",\"future\":\"\xff\"}"),
		[]byte(strings.TrimSuffix(string(base), "}") + `,"future":"` + strings.Repeat("x", control.MaxSnapshotBytes) + `"}`),
	} {
		if _, err := selectionSnapshotEndpoints(raw, control.CoreBuild{Version: Version, Commit: Commit}); err == nil {
			t.Fatal("accepted malformed/oversized snapshot")
		}
	}
}

func TestHotUseAdditiveResultErrorAndCanonicalFields(t *testing.T) {
	const result = `{"endpoint":"running","previous":"a","current":"b","changed":true,"generation":9223372036854775807,"selected_at":"2026-10-07T08:00:00Z","finishing_sessions":{"a":9223372036854775807},"pin":null}`
	const diagnostic = `{"error":{"code":"credential_unavailable","message":"provider b: credential is unavailable"}}`
	for _, tc := range []struct {
		name, body   string
		status, exit int
	}{
		{"result extras", strings.TrimSuffix(result, "}") + `,"private":"ADDITIVE_SECRET_SENTINEL"}`, 200, 0},
		{"result aliases", strings.TrimSuffix(result, "}") + `,"CURRENT":"ALIAS_SECRET_SENTINEL","GENERATION":1,"SELECTED_AT":"bad","CHANGED":false,"ENDPOINT":"wrong","PREVIOUS":"wrong","FINISHING_SESSIONS":{}}`, 200, 0},
		{"error extras", `{"future":"ADDITIVE_SECRET_SENTINEL","error":{"code":"credential_unavailable","message":"provider b: credential is unavailable","future":"ADDITIVE_SECRET_SENTINEL"}}`, 422, 2},
		{"error aliases", `{"error":{"code":"credential_unavailable","message":"provider b: credential is unavailable","CODE":"unauthorized","MESSAGE":"ALIAS_SECRET_SENTINEL"},"ERROR":{"code":"unauthorized","message":"ALIAS_SECRET_SENTINEL"}}`, 422, 2},
		{"missing canonical current", strings.Replace(result, `"current":`, `"CURRENT":`, 1), 200, 3},
		{"null current", strings.Replace(result, `"current":"b"`, `"current":null`, 1), 200, 3},
		{"wrong generation type", strings.Replace(result, `9223372036854775807`, `"2"`, 1), 200, 3},
		{"null changed", strings.Replace(result, `"changed":true`, `"changed":null`, 1), 200, 3},
		{"missing canonical error", strings.Replace(diagnostic, `"error":`, `"ERROR":`, 1), 422, 3},
		{"missing canonical code", strings.Replace(diagnostic, `"code":`, `"CODE":`, 1), 422, 3},
		{"null message", strings.Replace(diagnostic, `"provider b: credential is unavailable"`, `null`, 1), 422, 3},
		{"wrong message type", strings.Replace(diagnostic, `"provider b: credential is unavailable"`, `1`, 1), 422, 3},
		{"fractional count", strings.Replace(result, `"a":9223372036854775807`, `"a":1.5`, 1), 200, 3},
		{"negative count", strings.Replace(result, `"a":9223372036854775807`, `"a":-1`, 1), 200, 3},
		{"invalid provider key", strings.Replace(result, `"a":9223372036854775807`, `"A":1`, 1), 200, 3},
		{"null finishing map", strings.Replace(result, `{"a":9223372036854775807}`, `null`, 1), 200, 3},
		{"duplicate unknown", strings.TrimSuffix(result, "}") + `,"future":1,"future":2}`, 200, 3},
		{"nested duplicate", strings.Replace(diagnostic, `"code":"credential_unavailable"`, `"code":"credential_unavailable","code":"credential_unavailable"`, 1), 422, 3},
		{"trailing error", diagnostic + ` {}`, 422, 3},
		{"invalid UTF8", strings.TrimSuffix(result, "}") + ",\"future\":\"\xff\"}", 200, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				body, _ := io.ReadAll(r.Body)
				if r.Method != "POST" || r.URL.Path != "/api/v3/endpoints/running/selection" || string(body) != `{"provider":"b"}` {
					t.Error("unexpected selection request")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			path, state := hotUsePaths(t)
			if err := os.WriteFile(path, []byte(strings.Replace(hotUseConfig, "127.0.0.1:18788", strings.TrimPrefix(srv.URL, "http://"), 1)), 0600); err != nil {
				t.Fatal(err)
			}
			snapshot := hotUseSnapshot(t, false)
			var out, stderr bytes.Buffer
			code := runWithDeps(context.Background(), []string{"--config", path, "--state-dir", state, "use", "b", "--json"}, &out, &stderr, cliDeps{controlFetch: func(context.Context, string, string) ([]byte, error) { return snapshot, nil }})
			if code != tc.exit || calls.Load() != 1 {
				t.Fatal(code, calls.Load(), stderr.String())
			}
			if tc.exit == 0 {
				var dto control.SelectionResult
				if json.Unmarshal(out.Bytes(), &dto) != nil || dto.Current != "b" || dto.Generation != 9223372036854775807 || dto.SelectedAt != "2026-10-07T08:00:00Z" || dto.FinishingSessions["a"] != 9223372036854775807 {
					t.Fatal("canonical values/precision", out.String())
				}
			} else if out.Len() != 0 {
				t.Fatal("error stdout", out.String())
			}
			if tc.exit == 2 && !strings.Contains(stderr.String(), "provider b: credential is unavailable") {
				t.Fatal("lost diagnostic", stderr.String())
			}
			if strings.Contains(out.String()+stderr.String(), "SENTINEL") {
				t.Fatal("unknown field exposed")
			}
		})
	}
}

func TestHotUseBuildPairing(t *testing.T) {
	raw := hotUseSnapshot(t, false)
	var s map[string]any
	json.Unmarshal(raw, &s)
	s["core_build"] = map[string]string{"version": "foreign-synthetic-release", "commit": "foreign-synthetic-commit"}
	raw, _ = json.Marshal(s)
	ids, err := selectionSnapshotEndpoints(raw, control.CoreBuild{Version: Version, Commit: Commit})
	development := Version == "dev" || Version == "none" || Version == "unknown" || Commit == "dev" || Commit == "none" || Commit == "unknown"
	if development {
		if err != nil || len(ids) != 1 || ids[0] != "running" {
			t.Fatal("development build should be unverified, not incompatible", err)
		}
	} else if err == nil {
		t.Fatal("release CLI accepted mismatched Core")
	}
}

func TestHotSelectionActualPrivateSourcesUsefulAndSecretFree(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	root := t.TempDir()
	auth := filepath.Join(root, "Original-auth.json")
	contents := `{"other":{"type":"api","key":"ACTUAL_KEY_SENTINEL"},"private":"FILE_CONTENT_SENTINEL"}`
	if err := os.WriteFile(auth, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	ref := credentials.Ref{Kind: credentials.KindOpenCode, Path: auth, ProviderID: "CommandCode2"}
	cfg := schema3Config(t, "127.0.0.1:8787", "127.0.0.1:8788", configured.EndpointSpec{ID: "ep", Model: "m"})
	templates := []configured.ProviderSpec{{ID: "prof-cc", Name: "Test", API: "openai-compatible", BaseURL: "https://example.invalid/v1", Credential: ref, Models: map[string]configured.ModelSpec{"m": {Limit: configured.Limit{Context: 2, Output: 1}}}}}
	accounts := []configured.AccountMetadata{{ID: "commandcode2", Provider: "prof-cc", AuthType: credentials.AuthTypeOpenCode, OpenCodeRef: "CommandCode2", Credential: ref}}
	runtime := testViewFromProviders(t, cfg, templates, accounts)
	st, err := openFixtureStore(t, filepath.Join(root, "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	q := store.NewCompletionQueue(st)
	defer q.Shutdown(context.Background())
	d, err := newRoutingDispatcher(cfg, st, q, testSecret(), runtime, seams{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := newRoutingSnapshotProducer(cfg, "synthetic.toml", st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	p.generateRoutingSnapshot(context.Background(), time.Now())
	srv := httptest.NewServer(control.NewSelectionHandler(p, "synthetic-token", "127.0.0.1:8788", switchForControl(d.router)))
	defer srv.Close()
	for _, permission := range []bool{false, true} {
		if permission {
			if err := os.Chmod(auth, 0644); err != nil {
				t.Fatal(err)
			}
		}
		req, _ := http.NewRequest("POST", srv.URL+"/api/v3/endpoints/ep/selection", strings.NewReader(`{"provider":"commandcode2"}`))
		req.Host = "127.0.0.1:8788"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer synthetic-token")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 422 {
			t.Fatal(resp.StatusCode)
		}
		for _, required := range []string{"commandcode2", "{opencode:CommandCode2}"} {
			if !strings.Contains(string(raw), required) {
				t.Fatal("not useful", string(raw))
			}
		}
		if permission && !strings.Contains(string(raw), "permissions are not private") {
			t.Fatal(string(raw))
		}
		if !permission && !strings.Contains(string(raw), "auth file or API-key entry is missing") {
			t.Fatal(string(raw))
		}
		var wire struct {
			Error control.SelectionError `json:"error"`
		}
		json.Unmarshal(raw, &wire)
		wire.Error.Status = 422
		path, state := hotUsePaths(t)
		snapshot := hotUseSnapshot(t, false)
		var out, stderr bytes.Buffer
		code := runWithDeps(context.Background(), []string{"--config", path, "--state-dir", state, "use", "commandcode2", "--endpoint", "ep", "--json"}, &out, &stderr, cliDeps{controlFetch: func(context.Context, string, string) ([]byte, error) { return snapshot, nil }, controlPost: func(context.Context, string, string, string, string) (control.SelectionResult, error) {
			return control.SelectionResult{}, &wire.Error
		}})
		if code != 2 || out.Len() != 0 || !strings.Contains(stderr.String(), "{opencode:CommandCode2}") {
			t.Fatal(code, stderr.String())
		}
		for _, surface := range []string{string(raw), out.String(), stderr.String()} {
			for _, secret := range []string{"ACTUAL_KEY_SENTINEL", "FILE_CONTENT_SENTINEL", contents} {
				if strings.Contains(surface, secret) {
					t.Fatal("secret exposed")
				}
			}
		}
		p.generateRoutingSnapshot(context.Background(), time.Now())
		for _, uri := range []string{"/api/v3/snapshot", "/api/v3/events"} {
			req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+uri, nil)
			req.Host = "127.0.0.1:8788"
			req.Header.Set("Authorization", "Bearer synthetic-token")
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var body []byte
			if uri == "/api/v3/events" {
				reader := bufio.NewReader(resp.Body)
				for i := 0; i < 3; i++ {
					line, err := reader.ReadBytes('\n')
					if err != nil {
						t.Fatal(err)
					}
					body = append(body, line...)
				}
			} else {
				body, _ = io.ReadAll(resp.Body)
			}
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatal(resp.StatusCode)
			}
			for _, secret := range []string{"ACTUAL_KEY_SENTINEL", "FILE_CONTENT_SENTINEL", "{opencode:CommandCode2}", auth} {
				if strings.Contains(string(body), secret) {
					t.Fatal("private source leaked in snapshot/events")
				}
			}
		}
		current, _ := d.router.CurrentSelection("ep")
		row, err := st.LoadEndpointSelection(context.Background(), "ep")
		if err != nil || row != current || row.Generation != 1 {
			t.Fatal("idempotent 422 published")
		}
	}
}

func TestHotUseTimeoutOutcomeUnknownNeverRetries(t *testing.T) {
	path, state := hotUsePaths(t)
	raw := hotUseSnapshot(t, false)
	var out, stderr bytes.Buffer
	var posts int
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	code := runWithDeps(ctx, []string{"--config", path, "--state-dir", state, "use", "b", "--json"}, &out, &stderr, cliDeps{controlFetch: func(context.Context, string, string) ([]byte, error) { return raw, nil }, controlPost: func(ctx context.Context, _ string, _ string, _ string, _ string) (control.SelectionResult, error) {
		posts++
		<-ctx.Done()
		return control.SelectionResult{}, ctx.Err()
	}})
	if code != 3 || posts != 1 || out.Len() != 0 || !strings.Contains(stderr.String(), "outcome is unknown") || !strings.Contains(stderr.String(), "sluice status") {
		t.Fatal(code, posts, stderr.String())
	}
}

func TestHotUseRunningCoreImmediateStatusSameRouterAndSafeChangeLog(t *testing.T) {
	dataAddr, controlAddr := freeLoopbackPair(t)
	path, state := writeDocumentFixture(t, []byte(fmt.Sprintf("schema_version=3\n[server]\ndata_addr=%q\ncontrol_addr=%q\n[endpoints.deepseek]\npath_prefix=\"/deepseek\"\nmodel=%q\n", dataAddr, controlAddr, catalog.PublicModel)))
	seedAccounts(t, state, hotCLIAccounts())
	raw := fmt.Sprintf("schema_version=4\n[server]\ndata_addr=%q\ncontrol_addr=%q\n", dataAddr, controlAddr)
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	var core *Dispatcher
	var constructors, dispatches atomic.Int32
	var unavailable atomic.Bool
	bound := make(chan struct{})
	var logs bytes.Buffer
	listens := 0
	runtime := &serveRuntime{newPrivacyRuntime: testPrivacyRuntime, loaded: cfg, configPath: path, stateDir: state, stdout: io.Discard, stderr: &logs, grace: 2 * time.Second,
		loadCatalog: func() ([]catalog.Template, error) { return doctorCatalog(), nil },
		listen: func(network, addr string) (net.Listener, error) {
			ln, err := net.Listen(network, addr)
			listens++
			if listens == 2 {
				close(bound)
			}
			return ln, err
		},
		newRoutingDispatcher: func(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, key []byte, runtime *session.Runtime) (*Dispatcher, error) {
			constructors.Add(1)
			var err error
			core, err = newRoutingDispatcher(cfg, st, q, key, runtime, seams{resolveCredential: func(context.Context, credentials.Ref) (string, error) {
				if unavailable.Load() {
					return "", &credentials.Error{Code: credentials.CodeFileInvalid, Detail: "FILE_CONTENT_SENTINEL ACTUAL_KEY_SENTINEL"}
				}
				return "ACTUAL_KEY_SENTINEL", nil
			}, roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				dispatches.Add(1)
				if r.URL.Host != "b.example.invalid" {
					t.Error("API changed another router", r.URL.Host)
				}
				return hotResponse(200, hotOK), nil
			})})
			return core, err
		}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- runtime.run(ctx) }()
	joined := false
	t.Cleanup(func() {
		cancel()
		if !joined {
			select {
			case <-done:
			case <-time.After(coreWaitBudget(5 * time.Second)):
				t.Error("runtime not joined")
			}
		}
	})
	select {
	case <-bound:
	case code := <-done:
		joined = true
		t.Fatal("startup", code)
	case <-time.After(coreWaitBudget(5 * time.Second)):
		t.Fatal("startup timeout")
	}
	// Even an invalid unactivated candidate cannot block the running Core.
	edited := raw + "bogus = 1\n"
	if err := os.WriteFile(path, []byte(edited), 0600); err != nil {
		t.Fatal(err)
	}
	for i, account := range []string{"b", "a", "b", "b"} {
		var out, stderr bytes.Buffer
		code := runWithDeps(context.Background(), []string{"--config", path, "--state-dir", state, "use", account, "--json"}, &out, &stderr, cliDeps{})
		var result control.SelectionResult
		generation := int64(2 + min(i, 2))
		if code != 0 || json.Unmarshal(out.Bytes(), &result) != nil || result.Endpoint != "deepseek" || result.Current != account || result.Generation != generation || result.Changed != (i < 3) {
			t.Fatal(code, out.String(), stderr.String())
		}
		// No sleeps or polling: status is the very next CLI invocation.
		out.Reset()
		stderr.Reset()
		code = runWithDeps(context.Background(), []string{"--config", path, "--state-dir", state, "status", "--json"}, &out, &stderr, cliDeps{})
		var snapshot control.Snapshot
		if code != 0 || json.Unmarshal(out.Bytes(), &snapshot) != nil || len(snapshot.Selections) != 1 {
			t.Fatal("immediate status", code, out.String(), stderr.String())
		}
		selection := snapshot.Selections[0]
		if selection.Current != account || selection.Generation != strconv.FormatInt(generation, 10) || selection.SelectedAt != result.SelectedAt {
			t.Fatalf("immediate status after use %s: got %+v, want generation %d at %s", account, selection, generation, result.SelectedAt)
		}
	}
	unavailable.Store(true)
	var errorOut, errorStderr bytes.Buffer
	if code := runWithDeps(context.Background(), []string{"--config", path, "--state-dir", state, "use", "b", "--json"}, &errorOut, &errorStderr, cliDeps{}); code != 2 || errorOut.Len() != 0 || !strings.Contains(errorStderr.String(), "{env:HOT_CLI_B}") || !strings.Contains(errorStderr.String(), "invalid") || strings.Contains(errorStderr.String(), "SENTINEL") {
		t.Fatal("failed idempotent switch diagnosis", code, errorStderr.String())
	}
	unavailable.Store(false)
	if constructors.Load() != 1 {
		t.Fatal("second dispatcher")
	}
	current, _ := core.router.CurrentSelection("deepseek")
	if current.ProviderID != "b" || current.Generation != 4 {
		t.Fatal("wrong router published")
	}
	dataToken, err := platform.ReadSecret(state, platform.SecretDataToken)
	if err != nil {
		t.Fatal(err)
	}
	controlToken, err := platform.ReadSecret(state, platform.SecretControlToken)
	if err != nil {
		t.Fatal(err)
	}
	client := newOwnedHTTPClient(3 * time.Second)
	defer client.CloseIdleConnections()
	for i, token := range []string{string(controlToken), string(dataToken)} {
		req, _ := http.NewRequest("POST", "http://"+dataAddr+"/v1/chat/completions", strings.NewReader(string(hotBody)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-Id", "synthetic-session")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		want := 401
		if i == 1 {
			want = 200
		}
		if resp.StatusCode != want {
			t.Fatal(resp.StatusCode)
		}
	}
	if dispatches.Load() != 1 {
		t.Fatal("control token dispatched")
	}
	cancel()
	select {
	case code := <-done:
		joined = true
		if code != 0 {
			t.Fatal(code, logs.String())
		}
	case <-time.After(coreWaitBudget(5 * time.Second)):
		t.Fatal("shutdown timeout")
	}
	changes, startups, requests := 0, 0, 0
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var event map[string]any
		if json.Unmarshal([]byte(line), &event) != nil {
			t.Fatal("non-JSON log")
		}
		switch event["msg"] {
		case "selection":
			changes++
			previous, next := "a", "b"
			if changes == 2 {
				previous, next = "b", "a"
			}
			if event["endpoint"] != "deepseek" || event["previous"] != previous || event["current"] != next || event["generation"] != float64(changes+1) {
				t.Fatal("inconsistent changed row", event)
			}
		case "startup_selection":
			startups++
		case "request":
			requests++
		}
	}
	if changes != 3 || startups != 1 || requests != 2 {
		t.Fatalf("duplicate/missing logs changes=%d startups=%d requests=%d", changes, startups, requests)
	}
	for _, secret := range []string{"ACTUAL_KEY_SENTINEL", "FILE_CONTENT_SENTINEL", "HOT_TEST_B", string(dataToken), string(controlToken)} {
		if strings.Contains(logs.String(), secret) {
			t.Fatal("secret log")
		}
	}
}

func TestHotUseRendersSafeSuccessWarnings(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		path, state := hotUsePaths(t)
		snapshot := hotUseSnapshot(t, false)
		now := time.Now().UTC().Format(time.RFC3339Nano)
		args := []string{"--config", path, "--state-dir", state, "use", "b", "--endpoint", "running"}
		if asJSON {
			args = append(args, "--json")
		}
		var out, stderr bytes.Buffer
		code := runWithDeps(context.Background(), args, &out, &stderr, cliDeps{
			controlFetch: func(context.Context, string, string) ([]byte, error) { return snapshot, nil },
			controlPost: func(context.Context, string, string, string, string) (control.SelectionResult, error) {
				return control.SelectionResult{Endpoint: "running", Previous: "a", Current: "b", Changed: true, Generation: 2, SelectedAt: now, FinishingSessions: map[string]int64{}, Warnings: []string{"accounts_directory_sync_failed"}}, nil
			},
		})
		if code != 0 || !strings.Contains(stderr.String(), "sluice: selection warning: accounts_directory_sync_failed") {
			t.Fatalf("success warning render: code=%d out=%q err=%q", code, out.String(), stderr.String())
		}
		if asJSON {
			var receipt control.SelectionResult
			if json.Unmarshal(out.Bytes(), &receipt) != nil || len(receipt.Warnings) != 1 || receipt.Warnings[0] != "accounts_directory_sync_failed" {
				t.Fatalf("JSON warning retention: %s", out.String())
			}
		} else if !strings.Contains(out.String(), "切换") && !strings.Contains(out.String(), "running") {
			t.Fatalf("success output missing: %q", out.String())
		}
	}
}
