package integration

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/app"
	"sluice/internal/catalog"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/platform"
	"sluice/internal/store"
)

// Test-only client harness: tools execute here, never inside Router. All data is
// synthetic; no workspace file, user credential, external DNS or paid provider.
const configuredSession = "T11_SHARED_HARNESS_SESSION"
const configuredArguments = `{"path":"合成.txt","exact":9007199254740993}`
const configuredPrivate = "T11_FAKE_PRIVATE_FIXTURE: synthetic file contents only"
const configuredFinalStream = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Synthetic review complete.\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":null,\"completion_tokens\":null}}\n\ndata: [DONE]\n\n"

func configuredWire(t testing.TB, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "fixtures", "wire", "openai-compatible", name))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Ext(name) == ".sse" {
		return string(b)
	}
	return strings.TrimRight(string(b), "\n")
}

type configuredCoreFixture struct {
	ConfigPath, StateDir, DataAddr, ControlAddr string
	StreamFirst, StreamRelease                  chan struct{}
	streamOnce                                  sync.Once
	stdout, stderr                              *syncBuffer
	expectedStopExit                            int
	client                                      *http.Client
	spy                                         *scriptedConfiguredTransport
	hot                                         bool
	seeded                                      bool
	// bindRetries counts pre-readiness bind failures retried with a fresh
	// address pair. The regression test asserts the real Core took this path.
	bindRetries int
}

type configuredAttempt struct {
	host, path, model       string
	auth                    bool
	url, body, key, session string
}
type scriptedConfiguredTransport struct {
	delegate                      http.RoundTripper
	destinations                  map[string]string // request host -> provider/data/control
	providerLabels                map[string]string // request host -> logical provider label
	backendURL                    map[string]string // logical provider label -> owned backend URL
	mu                            sync.Mutex
	attempts                      []configuredAttempt
	failHost                      string
	blockHost                     string
	started                       chan struct{}
	cancelled                     chan struct{}
	responses                     map[string]reply
	beforeAttempt, attemptRelease chan struct{}
}

func (s *scriptedConfiguredTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	target, allowed := s.destinations[r.URL.Host]
	if !allowed {
		return nil, errors.New("T11 undeclared destination rejected")
	}
	if target == "control" || target == "data" {
		return s.delegate.RoundTrip(r)
	}
	label := s.providerLabels[r.URL.Host]
	if label == "" {
		return nil, errors.New("T11 non-provider attempt rejected")
	}
	var captured []byte
	if r.Method == "POST" {
		if r.GetBody != nil {
			return nil, errors.New("T11 request replay enabled")
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		captured = b
		var body map[string]json.RawMessage
		if err := json.Unmarshal(b, &body); err != nil {
			return nil, err
		}
		var model string
		_ = json.Unmarshal(body["model"], &model)
		s.mu.Lock()
		s.attempts = append(s.attempts, configuredAttempt{host: label, path: r.URL.Path, model: model, auth: r.Header.Get("Authorization") != "", url: r.URL.String(), body: string(b), key: r.Header.Get("Authorization"), session: r.Header.Get("X-Opencode-Session")})
		fail, block := s.failHost == label, s.blockHost == label || s.blockHost == "*"
		before, release := s.beforeAttempt, s.attemptRelease
		override := s.responses[r.Header.Get("Authorization")]
		s.mu.Unlock()
		if before != nil {
			select {
			case before <- struct{}{}:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		if block {
			s.started <- struct{}{}
			<-r.Context().Done()
			s.cancelled <- struct{}{}
			return nil, r.Context().Err()
		}
		if fail {
			return &http.Response{StatusCode: 503, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":"synthetic upstream failure"}`)), Request: r}, nil
		}
		if override.reader != nil {
			body, ok := override.reader.(io.ReadCloser)
			if !ok {
				body = io.NopCloser(override.reader)
			}
			header := http.Header{}
			for k, v := range override.headers {
				header.Set(k, v)
			}
			header.Set("Content-Type", override.contentTypeOr())
			return &http.Response{StatusCode: override.statusOr(200), Header: header, Body: body, Request: r}, nil
		}
	}
	// The frozen catalog names public hosts; every provider attempt is rewritten
	// to an owned httptest loopback backend, so no public destination is dialed.
	backend, ok := s.backendURL[label]
	if !ok {
		return nil, errors.New("T11 provider has no owned backend")
	}
	u, err := url.Parse(backend)
	if err != nil {
		return nil, err
	}
	clone := r.Clone(r.Context())
	clone.URL.Scheme, clone.URL.Host = u.Scheme, u.Host
	clone.Host = ""
	if captured != nil {
		clone.Body = io.NopCloser(bytes.NewReader(captured))
	}
	return s.delegate.RoundTrip(clone)
}

func (s *scriptedConfiguredTransport) records() []configuredAttempt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]configuredAttempt(nil), s.attempts...)
}

func newConfiguredCoreFixture(t testing.TB, toml string) *configuredCoreFixture {
	t.Helper()
	coreTransportMu.Lock()
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old; coreTransportMu.Unlock() })
	// Share the checked Core's filesystem spelling, including the fault-hook DSN.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if os.Chmod(root, 0700) != nil {
		t.Fatal("synthetic container provisioning")
	}
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("APPDATA", filepath.Join(root, "appdata"))
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "localappdata"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data-home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config-home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state-home"))
	dataAddr, controlAddr := freeLoopbackPair(t)
	f := &configuredCoreFixture{ConfigPath: filepath.Join(root, "config.toml"), StateDir: filepath.Join(root, "state"), DataAddr: dataAddr, ControlAddr: controlAddr, StreamFirst: make(chan struct{}), StreamRelease: make(chan struct{})}
	if err := platform.EnsurePrivateDir(f.StateDir); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{platform.SecretDataToken: t16DataToken, platform.SecretControlToken: t16ControlToken, platform.SecretSessionHMACKey: t16HMACKey} {
		if err := platform.WritePrivateFile(filepath.Join(f.StateDir, name), []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("T11_CHAT_KEY", "synthetic-chat-key")
	t.Setenv("T11_CODE_KEY", "synthetic-code-key")
	t.Setenv("EXAMPLE_REVIEW_API_KEY", "synthetic-review-key")
	if toml == "" {
		raw, err := os.ReadFile(filepath.Join("..", "..", "configs", "example-v2.toml"))
		if err != nil {
			t.Fatal(err)
		}
		toml = string(raw)
	}
	// The hot fixture declares a single deepseek endpoint; the configured
	// fixture uses the three example endpoints. Both use the frozen catalog.
	f.hot = strings.Contains(toml, "[endpoints.deepseek]")
	tool, stream, final := configuredWire(t, "tool-response.json"), configuredWire(t, "tool-response.sse"), configuredWire(t, "final-response.json")
	backend := func(path, model, key string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				// The Core may read a vendor quota from the same origin after a
				// real quota rejection. These fixtures model inference only.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"quota_read_not_supported"}`))
				return
			}
			var body map[string]json.RawMessage
			b, err := io.ReadAll(r.Body)
			if err != nil || json.Unmarshal(b, &body) != nil {
				t.Error("invalid upstream JSON")
				w.WriteHeader(500)
				return
			}
			var actual string
			_ = json.Unmarshal(body["model"], &actual)
			if r.URL.Path != path || actual != model || r.Header.Get("Authorization") != key {
				t.Error("selected route/model/auth mismatch")
			}
			f.spy.mu.Lock()
			override, overridden := f.spy.responses[key]
			f.spy.mu.Unlock()
			if overridden {
				for k, v := range override.headers {
					w.Header().Set(k, v)
				}
				w.Header().Set("Content-Type", override.contentTypeOr())
				w.WriteHeader(override.statusOr(200))
				io.WriteString(w, override.body)
				return
			}
			// The router may add the frozen catalog's own x-opencode-session
			// HMAC header, but no raw client session header may be forwarded.
			for _, h := range []string{"Cookie", "Proxy-Authorization", "X-Session-ID"} {
				if r.Header.Get(h) != "" {
					t.Error("client/session header forwarded")
				}
			}
			if got := r.Header.Get("X-Opencode-Session"); got == configuredSession || got == "hot-session" {
				t.Error("raw client session value forwarded")
			}
			if body["tools"] != nil && !bytes.Contains(body["tools"], []byte("9007199254740993")) {
				t.Error("tool schema lost exact integer")
			}
			var messages []json.RawMessage
			_ = json.Unmarshal(body["messages"], &messages)
			follow := len(messages) >= 3
			if follow && !f.hot {
				var assistant struct {
					ToolCalls []struct {
						ID       string `json:"id"`
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				}
				var result struct {
					Role, Content string
					ID            string `json:"tool_call_id"`
				}
				_ = json.Unmarshal(messages[1], &assistant)
				_ = json.Unmarshal(messages[2], &result)
				if len(assistant.ToolCalls) != 1 || assistant.ToolCalls[0].ID != "read-1" || assistant.ToolCalls[0].Function.Name != "read_file" || assistant.ToolCalls[0].Function.Arguments != configuredArguments || result.Role != "tool" || result.ID != "read-1" || result.Content != configuredPrivate {
					t.Error("tool history/result mismatch")
				}
			} else if !f.hot && len(messages) != 1 {
				t.Error("unexpected history")
			}
			if string(body["stream"]) == "true" {
				w.Header().Set("Content-Type", "text/event-stream")
				if f.hot && key == "Bearer synthetic-chat-key" {
					gated := false
					f.streamOnce.Do(func() { gated = true })
					if gated {
						io.WriteString(w, hotFirst)
						w.(http.Flusher).Flush()
						close(f.StreamFirst)
						select {
						case <-f.StreamRelease:
						case <-r.Context().Done():
							return
						}
						io.WriteString(w, hotTail)
						return
					}
				}
				if follow || body["tools"] == nil {
					io.WriteString(w, configuredFinalStream)
				} else {
					io.WriteString(w, stream)
				}
			} else {
				w.Header().Set("Content-Type", "application/json")
				if follow || body["tools"] == nil {
					io.WriteString(w, final)
				} else {
					io.WriteString(w, tool)
				}
			}
		})
	}
	// Three accounts over three frozen templates. The first two are TLS
	// backends; the third is a plain loopback. Account IDs become provider IDs.
	type fixtureProvider struct {
		account, template, env, key, label string
	}
	fixtureProviders := []fixtureProvider{
		{account: "cloud-chat", template: "opencode-go", env: "T11_CHAT_KEY", key: "Bearer synthetic-chat-key", label: "chat.example.invalid"},
		{account: "cloud-code", template: "commandcode", env: "T11_CODE_KEY", key: "Bearer synthetic-code-key", label: "code.example.invalid"},
		{account: "local-review", template: "deepseek", env: "EXAMPLE_REVIEW_API_KEY", key: "Bearer synthetic-review-key", label: "review.example.invalid"},
	}
	if f.hot {
		fixtureProviders[0].account, fixtureProviders[1].account, fixtureProviders[2].account = "a", "b", "c"
	}
	tplByID := map[string]catalog.Template{}
	for _, tpl := range catalog.Builtins() {
		tplByID[tpl.ID] = tpl
	}
	var srv [3]*httptest.Server
	for i, fp := range fixtureProviders {
		tpl := tplByID[fp.template]
		u, err := url.Parse(tpl.BaseURL)
		if err != nil {
			t.Fatal(err)
		}
		chatPath := strings.TrimSuffix(u.Path, "/") + "/chat/completions"
		if i < 2 {
			srv[i] = httptest.NewTLSServer(backend(chatPath, tpl.WireModel, fp.key))
		} else {
			srv[i] = httptest.NewServer(backend(chatPath, tpl.WireModel, fp.key))
		}
		t.Cleanup(srv[i].Close)
	}
	roots := x509.NewCertPool()
	roots.AddCert(srv[0].Certificate())
	roots.AddCert(srv[1].Certificate())
	tr := old.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "example.com", MinVersion: tls.VersionTLS12}
	t.Cleanup(tr.CloseIdleConnections)
	destinations := map[string]string{f.DataAddr: "data", f.ControlAddr: "control"}
	providerLabels := map[string]string{}
	backendURL := map[string]string{}
	accounts := credentials.AccountFile{Version: 1, Accounts: make([]credentials.Account, 0, len(fixtureProviders)), Retired: []string{}}
	for i, fp := range fixtureProviders {
		tpl := tplByID[fp.template]
		u, _ := url.Parse(tpl.BaseURL)
		destinations[u.Host] = "provider"
		providerLabels[u.Host] = fp.label
		backendURL[fp.label] = srv[i].URL
		accounts.Accounts = append(accounts.Accounts, credentials.Account{ID: fp.account, Provider: fp.template, Auth: credentials.AccountAuth{Type: credentials.AuthTypeEnv, Env: fp.env}})
	}
	f.spy = &scriptedConfiguredTransport{delegate: tr, destinations: destinations, providerLabels: providerLabels, backendURL: backendURL, started: make(chan struct{}, 64), cancelled: make(chan struct{}, 64), responses: map[string]reply{}}
	http.DefaultTransport = f.spy
	f.client = &http.Client{Transport: tr, Timeout: waitBudget(5 * time.Second)}
	t.Cleanup(f.client.CloseIdleConnections)
	toml = strings.NewReplacer("127.0.0.1:8787", f.DataAddr, "127.0.0.1:8788", f.ControlAddr, "EXAMPLE_CHAT_API_KEY", "T11_CHAT_KEY", "EXAMPLE_CODE_API_KEY", "T11_CODE_KEY").Replace(toml)
	writeScenarioConfig(t, f.ConfigPath, f.StateDir, []byte(toml), accounts)
	return f
}

// seedConfiguredSelections pre-seeds the persisted endpoint selections once,
// before the first Core start, preserving the removed per-endpoint `default`
// declaration without creating any state for offline-only tests.
func seedConfiguredSelections(t testing.TB, f *configuredCoreFixture) {
	t.Helper()
	if f.seeded {
		return
	}
	f.seeded = true
	dbPath := filepath.Join(f.StateDir, platform.DatabaseName)
	if f.hot {
		seedEndpointSelection(t, dbPath, "deepseek", "a")
	} else {
		seedEndpointSelection(t, dbPath, "plan", "cloud-chat")
		seedEndpointSelection(t, dbPath, "code", "cloud-code")
		seedEndpointSelection(t, dbPath, "review", "local-review")
	}
}

const (
	configuredDataBindDiagnostic    = "sluice: the data listener could not be bound\n"
	configuredControlBindDiagnostic = "sluice: the control listener could not be bound\n"
)

// configuredCoreBindFailure recognizes only the exact pre-readiness bind
// diagnostics internal/app/serve.go emits when it loses the free-port race. Any
// other startup failure, including the same text with a different exit code,
// stays final and is never retried.
func configuredCoreBindFailure(code int, stderr string) bool {
	return code == app.ExitUnavailable &&
		(strings.Contains(stderr, configuredDataBindDiagnostic) || strings.Contains(stderr, configuredControlBindDiagnostic))
}

// writeConfiguredServerAddrs rewrites only the fixture's schema-4 server
// document, mirroring writeScenarioConfig. Router, accounts, database, and
// selection state from fixture setup stay untouched, so a bind retry reuses the
// same durable state.
func writeConfiguredServerAddrs(t testing.TB, path, dataAddr, controlAddr string) {
	t.Helper()
	server := fmt.Sprintf("schema_version=4\n[server]\ndata_addr=%q\ncontrol_addr=%q\n", dataAddr, controlAddr)
	if err := os.WriteFile(path, []byte(server), 0600); err != nil {
		t.Fatal(err)
	}
}

// startConfiguredCoreAttempt runs one foreground Core invocation. It returns
// the data URL and stop closure once "sluice serving" appears; otherwise the
// invocation exited before readiness and its code and stderr are returned. A
// startup timeout fails the test after cancelling and joining.
func startConfiguredCoreAttempt(t testing.TB, f *configuredCoreFixture) (string, func(), int, *syncBuffer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(35*time.Second))
	done := make(chan int, 1)
	stdout, stderr := &syncBuffer{}, &syncBuffer{}
	f.stdout, f.stderr = stdout, stderr
	go func() {
		done <- runInPrivacyContainer(ctx, []string{"--config", f.ConfigPath, "--state-dir", f.StateDir, "serve"}, stdout, stderr, filepath.Dir(f.StateDir))
	}()
	var once sync.Once
	startupFailed := false
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case code := <-done:
				if startupFailed {
					// The startup failure is reported by the caller with the exit
					// code and stderr; a Core that never became ready has no
					// structured shutdown log to validate.
					return
				}
				if code != f.expectedStopExit {
					t.Errorf("Core shutdown exit=%d want=%d stderr=%s", code, f.expectedStopExit, stderr.String())
				}
				logs := stderr.String()
				if f.expectedStopExit == app.ExitUnavailable {
					const shutdownMessage = "sluice: the router did not stop cleanly\n"
					if !strings.HasSuffix(logs, shutdownMessage) {
						t.Error("missing safe degraded-shutdown diagnostic")
					}
					logs = strings.TrimSuffix(logs, shutdownMessage)
				}
				assertSafeCoreLogs(t, logs)
				for _, sentinel := range []string{configuredPrivate, configuredArguments, configuredSession, "synthetic-chat-key", "synthetic-code-key"} {
					if strings.Contains(stdout.String()+stderr.String(), sentinel) {
						t.Error("private content in Core logs")
					}
				}
			case <-time.After(waitBudget(8 * time.Second)):
				t.Fatal("Core join timeout; must not restore transport")
			}
		})
	}
	deadline := time.Now().Add(waitBudget(5 * time.Second))
	for time.Now().Before(deadline) {
		if strings.Contains(stdout.String(), "sluice serving") {
			t.Cleanup(stop)
			return "http://" + f.DataAddr, stop, 0, stderr
		}
		select {
		case code := <-done:
			// The invocation fully returned, so its state directory and the
			// global transport are no longer in use.
			cancel()
			return "", nil, code, stderr
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	startupFailed = true
	stop()
	t.Fatalf("Core start timeout; stderr=%s", stderr.String())
	return "", nil, 0, nil
}

// startConfiguredCore starts the fixture Core. The fixture releases its probe
// listeners before the production Core binds, so a clean pre-readiness bind
// failure is retried with a fresh distinct pair. Any other startup failure is
// final; the failed invocation has already exited before the config and
// transport allowlist are updated, so nothing is mutated concurrently.
func startConfiguredCore(t testing.TB, f *configuredCoreFixture) (string, func()) {
	t.Helper()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	seedConfiguredSelections(t, f)
	f.expectedStopExit = 0
	for attempt := 0; attempt < maxCoreStartAttempts; attempt++ {
		base, stop, exitCode, stderr := startConfiguredCoreAttempt(t, f)
		if stop != nil {
			return base, stop
		}
		if !configuredCoreBindFailure(exitCode, stderr.String()) || attempt == maxCoreStartAttempts-1 {
			t.Fatalf("Core exited during startup: exit=%d stderr=%s", exitCode, stderr.String())
		}
		// The failed invocation has fully returned. Replace only the config
		// address pair and the transport allowlist; router.json, accounts and
		// the database stay exactly as the fixture and test created them.
		oldData, oldControl := f.DataAddr, f.ControlAddr
		f.DataAddr, f.ControlAddr = freeLoopbackPair(t)
		writeConfiguredServerAddrs(t, f.ConfigPath, f.DataAddr, f.ControlAddr)
		delete(f.spy.destinations, oldData)
		delete(f.spy.destinations, oldControl)
		f.spy.destinations[f.DataAddr] = "data"
		f.spy.destinations[f.ControlAddr] = "control"
		f.bindRetries++
	}
	t.Fatalf("Core failed to start after %d attempts", maxCoreStartAttempts)
	return "", nil
}

func TestConfiguredCoreBindFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   int
		stderr string
		want   bool
	}{
		{name: "data", code: app.ExitUnavailable, stderr: configuredDataBindDiagnostic, want: true},
		{name: "control", code: app.ExitUnavailable, stderr: configuredControlBindDiagnostic, want: true},
		{name: "non-bind", code: app.ExitUnavailable, stderr: "sluice: the router core could not be composed\n", want: false},
		{name: "wrong exit", code: app.ExitInput, stderr: configuredDataBindDiagnostic, want: false},
		{name: "inexact text", code: app.ExitUnavailable, stderr: "the data listener could not be bound\n", want: false},
		{name: "empty", code: app.ExitUnavailable, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := configuredCoreBindFailure(tc.code, tc.stderr); got != tc.want {
				t.Fatalf("configuredCoreBindFailure(%d, %q)=%t want=%t", tc.code, tc.stderr, got, tc.want)
			}
		})
	}
}

func occupyConfiguredDataAddr(t testing.TB, f *configuredCoreFixture) {
	t.Helper()
	occupied, err := net.Listen("tcp4", f.DataAddr)
	if err != nil {
		t.Fatalf("occupy fixture data address %s: %v", f.DataAddr, err)
	}
	t.Cleanup(func() { _ = occupied.Close() })
}

// TestConfiguredCoreBindRetry forces the first real Core invocation to fail
// its bind; only the bounded retry can make it ready on a fresh pair.
func TestConfiguredCoreBindRetry(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	initialData := f.DataAddr
	occupyConfiguredDataAddr(t, f)

	base, stop := startConfiguredCore(t, f)
	defer stop()

	if f.bindRetries < 1 {
		t.Fatal("occupied initial data address did not force a bind retry")
	}
	if f.DataAddr == initialData {
		t.Fatal("retry reused the occupied data address")
	}
	if base != "http://"+f.DataAddr {
		t.Fatalf("ready base=%q data=%q", base, f.DataAddr)
	}
	configuredSnapshot(t, f)
}

func configuredFragments(t testing.TB, f *configuredCoreFixture) map[string]string {
	t.Helper()
	var out, errout bytes.Buffer
	if app.Run(context.Background(), []string{"--config", f.ConfigPath, "--state-dir", f.StateDir, "integrate", "opencode", "--print"}, &out, &errout) != 0 {
		t.Fatal("fragment print failed")
	}
	var fragment struct {
		Provider map[string]struct {
			NPM     string
			Options struct{ BaseURL, APIKey string }
			Models  map[string]json.RawMessage
		}
	}
	if json.Unmarshal(out.Bytes(), &fragment) != nil || len(fragment.Provider) != 1 {
		t.Fatal("single provider fragment contract")
	}
	result := map[string]string{}
	p := fragment.Provider["sluice"]
	if p.NPM != "@ai-sdk/openai-compatible" || len(p.Models) != 3 || p.Options.APIKey != "{file:"+filepath.Join(f.StateDir, platform.SecretDataToken)+"}" {
		t.Fatal("fragment SDK/model/token contract")
	}
	for id := range p.Models {
		result[id] = p.Options.BaseURL
	}
	return result
}

func configuredPost(t testing.TB, base, session, token, body string) (int, string) {
	t.Helper()
	status, response, err := configuredPostRead(t, base, session, token, body)
	if err != nil {
		t.Fatal(err)
	}
	return status, response
}

func configuredPostRead(t testing.TB, base, session, token, body string) (int, string, error) {
	t.Helper()
	req, err := http.NewRequest("POST", base+"/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-ID", session)
	req.Header.Set("Authorization", "Bearer "+token)
	// The client transport is independent of the upstream global fixture.
	tr := &http.Transport{Proxy: nil}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr, Timeout: waitBudget(5 * time.Second)}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

func configuredToolTurn(t testing.TB, base, session, model string, stream bool) string {
	t.Helper()
	request := configuredWire(t, "tool-request.json")
	expected, final := configuredWire(t, "tool-response.json"), configuredWire(t, "final-response.json")
	if stream {
		request = strings.Replace(request, `"model":"plan"`, `"model":"plan","stream":true`, 1)
		expected, final = configuredWire(t, "tool-response.sse"), configuredFinalStream
	}
	body, err := configuredToolTurnResult(base, session, model, stream, request, expected, final)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// No testing.T in workers: every branch returns a result to the parent.
func configuredToolTurnResult(base, session, model string, stream bool, request, expected, final string) (string, error) {
	return configuredToolTurnWithHeadersResult(base, session, model, stream, request, expected, final, nil)
}

func configuredToolTurnWithHeadersResult(base, session, model string, stream bool, request, expected, final string, headers http.Header) (string, error) {
	request = strings.Replace(request, `"model":"plan"`, `"model":"`+model+`"`, 1)
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(10*time.Second))
	defer cancel()
	tr := &http.Transport{Proxy: nil}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	post := func(body string) (int, string, error) {
		req, err := http.NewRequestWithContext(ctx, "POST", base+"/chat/completions", strings.NewReader(body))
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("Authorization", "Bearer "+t16DataToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-ID", session)
		for name, values := range headers {
			req.Header[name] = append([]string(nil), values...)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw), err
	}
	code, b, err := post(request)
	if err != nil {
		return "", err
	}
	if code != 200 || b != expected {
		at := 0
		for at < len(b) && at < len(expected) && b[at] == expected[at] {
			at++
		}
		return "", fmt.Errorf("tool response/opaque bytes status=%d stream=%t actual_len=%d expected_len=%d mismatch_offset=%d", code, stream, len(b), len(expected), at)
	}
	// Accumulate exactly the protocol fragments received, rather than inserting
	// a preselected fake history. No tool opens a file: only a fixed fixture.
	var id, name, args string
	consume := func(raw string, delta bool) {
		var frame struct {
			Choices []struct {
				Message json.RawMessage
				Delta   json.RawMessage
			}
		}
		if json.Unmarshal([]byte(raw), &frame) != nil || len(frame.Choices) == 0 {
			return
		}
		message := frame.Choices[0].Message
		if delta {
			message = frame.Choices[0].Delta
		}
		var m struct {
			Calls []struct {
				ID       string
				Function struct{ Name, Arguments string }
			} `json:"tool_calls"`
		}
		_ = json.Unmarshal(message, &m)
		for _, c := range m.Calls {
			id += c.ID
			name += c.Function.Name
			args += c.Function.Arguments
		}
	}
	if stream {
		for _, line := range strings.Split(b, "\n") {
			if strings.HasPrefix(line, "data: {") {
				consume(strings.TrimPrefix(line, "data: "), true)
			}
		}
	} else {
		consume(b, false)
	}
	if id != "read-1" || name != "read_file" || args != configuredArguments {
		return "", errors.New("tool id/name/UTF8/exact arguments fragments lost")
	}
	var follow map[string]json.RawMessage
	_ = json.Unmarshal([]byte(request), &follow)
	var history []json.RawMessage
	_ = json.Unmarshal(follow["messages"], &history)
	assistant, _ := json.Marshal(map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]string{"name": name, "arguments": args}}}})
	result, _ := json.Marshal(map[string]string{"role": "tool", "tool_call_id": id, "content": configuredPrivate})
	history = append(history, assistant, result)
	follow["messages"], _ = json.Marshal(history)
	body, _ := json.Marshal(follow)
	code, b, err = post(string(body))
	if err != nil {
		return "", err
	}
	if code != 200 || b != final {
		return "", fmt.Errorf("tool result final completion: %d", code)
	}
	return string(body), nil
}

// configuredDurableAt reads the durable routing projection against an explicit
// UTC day/window anchor. Callers comparing two reads must reuse one anchor:
// ReadRoutingSnapshot derives UsageDay, the provider day aggregates and the
// 900-second route window from nowMS, so separate wall-clock reads can straddle
// UTC midnight and change otherwise identical data.
func configuredDurableAt(t testing.TB, f *configuredCoreFixture, nowMS int64) store.RoutingSnapshotData {
	t.Helper()
	st, err := store.Open(filepath.Join(f.StateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	data, err := st.ReadRoutingSnapshot(context.Background(), nowMS)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func configuredDurable(t testing.TB, f *configuredCoreFixture) store.RoutingSnapshotData {
	t.Helper()
	return configuredDurableAt(t, f, time.Now().UnixMilli())
}

// assertConfiguredDurableUnchanged re-reads the durable projection with the
// baseline's anchor and requires full equality. Reusing nowMS keeps the current
// day's rows and the rolling 900-second route window exactly as captured while
// removing the UTC-midnight boundary between the two reads.
func assertConfiguredDurableUnchanged(t testing.TB, f *configuredCoreFixture, nowMS int64, before store.RoutingSnapshotData, message string) {
	t.Helper()
	if current := configuredDurableAt(t, f, nowMS); !reflect.DeepEqual(before, current) {
		t.Fatal(message)
	}
}

// TestConfiguredDurableFixedPastDay pins the comparison read to a fixed past UTC
// day, so any fallback to the wall clock changes UsageDay deterministically.
func TestConfiguredDurableFixedPastDay(t *testing.T) {
	f := newConfiguredCoreFixture(t, "")
	nowMS := time.Date(2024, time.January, 1, 12, 0, 0, 0, time.UTC).UnixMilli()
	before := configuredDurableAt(t, f, nowMS)
	assertConfiguredDurableUnchanged(t, f, nowMS, before, "fixed past-day durable read changed")
}

func configuredSnapshot(t testing.TB, f *configuredCoreFixture, expectedProviders ...int) control.Snapshot {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://"+f.ControlAddr+"/api/v3/snapshot", nil)
	req.Header.Set("Authorization", "Bearer "+t16ControlToken)
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 {
		t.Fatal("actual control snapshot unavailable")
	}
	for _, sentinel := range []string{configuredPrivate, configuredArguments, configuredSession, "synthetic-chat-key", "synthetic-code-key", "chat.example.invalid", "code.example.invalid", "T11_CHAT_KEY", "T11_CODE_KEY"} {
		if bytes.Contains(b, []byte(sentinel)) {
			t.Fatal("private content in actual snapshot")
		}
	}
	s, err := control.DecodeSnapshot(b, control.CoreBuild{Version: app.Version, Commit: app.Commit})
	if err != nil {
		t.Fatal(err)
	}
	wantProviders := 3
	if len(expectedProviders) != 0 {
		wantProviders = expectedProviders[0]
	}
	if len(s.Endpoints) == 0 || len(s.Providers) != wantProviders {
		t.Fatal("actual configured/source snapshot")
	}
	return s
}

// configuredStaticEqual compares the loaded static declaration surface AND the
// revision. Schema 3 assigns a random View revision per startup, so this is only
// valid for two snapshots from the SAME run; the single restart boundary uses
// configuredStaticSurfaceEqual.
func configuredStaticEqual(before, after control.Snapshot) bool {
	return before.ConfigRevision == after.ConfigRevision && configuredStaticSurfaceEqual(before, after)
}

// configuredStaticSurfaceEqual compares only the declaration surface (endpoints,
// providers, models, limits) and intentionally ignores the revision, which
// changes across a real restart, and runtime credential observations.
func configuredStaticSurfaceEqual(before, after control.Snapshot) bool {
	providers := func(rows []control.ProviderConfig) []control.ProviderConfig {
		owned := append([]control.ProviderConfig(nil), rows...)
		for i := range owned {
			owned[i].CredentialState = ""
		}
		return owned
	}
	return len(before.Endpoints) > 0 && len(before.Providers) > 0 && reflect.DeepEqual(before.Endpoints, after.Endpoints) && reflect.DeepEqual(providers(before.Providers), providers(after.Providers))
}

// REST reads the at-most-1-Hz cache. Wait for a generation produced after the
// activity, rather than comparing the same pre-activity cached DTO twice.
func configuredFinalSnapshot(t testing.TB, f *configuredCoreFixture, expectedProviders ...int) control.Snapshot {
	t.Helper()
	return configuredFreshSnapshot(t, f, nil, waitBudget(5*time.Second), expectedProviders...)
}

// configuredNewestRequestID reads the request row that the newest snapshot slot
// will carry. Admission persists the row before dispatch, so it is durable even
// while the 1 Hz snapshot cache still holds a generation captured before this
// request began. The ordering matches readRoutingProjection's newest-first sort.
func configuredNewestRequestID(t testing.TB, f *configuredCoreFixture) string {
	t.Helper()
	path := filepath.Join(f.StateDir, platform.DatabaseName)
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(waitBusyTimeoutPragma()); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := db.QueryRow(`SELECT request_id FROM request_records ORDER BY started_at_ms DESC, request_id ASC LIMIT 1`).Scan(&id); err != nil {
		t.Fatalf("landed request record unavailable: %v", err)
	}
	return id
}

func configuredRequestByID(s control.Snapshot, id string) (control.RoutingRequest, bool) {
	for _, request := range s.RecentRequests {
		if request.RequestID == id {
			return request, true
		}
	}
	return control.RoutingRequest{}, false
}

// configuredRequestTerminal reports that this exact request left the
// asynchronous in-flight 'attempting' state. Associating by request ID rejects
// a cached generation that still only carries the previous request's terminal
// row, which a newest-row check cannot distinguish from this request's final
// row. A completed client response does not imply the completion writer
// published the final row yet.
func configuredRequestTerminal(s control.Snapshot, id string) bool {
	request, ok := configuredRequestByID(s, id)
	return ok && request.Status != "inflight" && request.FailoverState != "attempting"
}

func configuredRequestState(s control.Snapshot, id string) string {
	request, ok := configuredRequestByID(s, id)
	if !ok {
		return "request not in snapshot"
	}
	return fmt.Sprintf("status=%s failover=%s attempts=%d", request.Status, request.FailoverState, request.AttemptCount)
}

// configuredWaitSnapshot waits until a published snapshot satisfies accept.
// Unlike configuredFreshSnapshot it does not require a newer sequence, so a
// cache generation that already contains this request's final row returns
// immediately.
func configuredWaitSnapshot(t testing.TB, fetch func() control.Snapshot, accept func(control.Snapshot) bool, budget time.Duration, timeout func(control.Snapshot) string) control.Snapshot {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		s := fetch()
		if accept(s) {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatal(timeout(s))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func configuredWaitTerminal(t testing.TB, fetch func() control.Snapshot, id string, budget time.Duration) control.Snapshot {
	t.Helper()
	return configuredWaitSnapshot(t, fetch, func(s control.Snapshot) bool {
		return configuredRequestTerminal(s, id)
	}, budget, func(s control.Snapshot) string {
		return fmt.Sprintf("request %s never reached its final record: %s", id, configuredRequestState(s, id))
	})
}

func configuredTerminalSnapshot(t testing.TB, f *configuredCoreFixture, expectedProviders ...int) control.Snapshot {
	t.Helper()
	id := configuredNewestRequestID(t, f)
	return configuredWaitTerminal(t, func() control.Snapshot {
		return configuredSnapshot(t, f, expectedProviders...)
	}, id, waitBudget(8*time.Second))
}

func configuredFreshSnapshot(t testing.TB, f *configuredCoreFixture, accept func(control.Snapshot) bool, budget time.Duration, expectedProviders ...int) control.Snapshot {
	t.Helper()
	before := configuredSnapshot(t, f, expectedProviders...)
	deadline := time.Now().Add(budget)
	for {
		s := configuredSnapshot(t, f, expectedProviders...)
		if (s.ServerEpoch != before.ServerEpoch || s.Sequence != before.Sequence) && (accept == nil || accept(s)) {
			return s
		}
		if time.Now().After(deadline) {
			if accept == nil {
				t.Fatal("fresh final static snapshot never became observable")
			}
			t.Fatalf("newest request never reached its final record: requests=%+v", s.RecentRequests)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func assertConfiguredStaticUnchanged(t testing.TB, before, after control.Snapshot, wantProviders, wantUpstreams int) {
	t.Helper()
	assertConfiguredStaticCounts(t, before, wantProviders, wantUpstreams)
	assertConfiguredStaticCounts(t, after, wantProviders, wantUpstreams)
	if !configuredStaticEqual(before, after) {
		t.Fatal("user activity changed loaded static endpoints/providers/models/limits/revision")
	}
}

// assertConfiguredStaticRestartUnchanged permits only the revision to differ,
// which schema 3 assigns per startup. It is used for the single restart boundary;
// every subsequent same-run comparison uses assertConfiguredStaticUnchanged with
// the post-restart baseline.
func assertConfiguredStaticRestartUnchanged(t testing.TB, before, after control.Snapshot, wantProviders, wantUpstreams int) {
	t.Helper()
	assertConfiguredStaticCounts(t, before, wantProviders, wantUpstreams)
	assertConfiguredStaticCounts(t, after, wantProviders, wantUpstreams)
	if !configuredStaticSurfaceEqual(before, after) {
		t.Fatal("restart changed loaded static endpoints/providers/models/limits")
	}
}

func assertConfiguredStaticCounts(t testing.TB, s control.Snapshot, wantProviders, wantUpstreams int) {
	t.Helper()
	models, upstreams := 0, 0
	for _, p := range s.Providers {
		models += len(p.Models)
		if len(p.Models) != 1 {
			t.Fatal("expected one populated model per fixture provider")
		}
		for _, m := range p.Models {
			if m.ID == "" || m.ContextLimit <= 0 || m.OutputLimit <= 0 {
				t.Fatal("static provider model/limits empty")
			}
		}
	}
	for _, e := range s.Endpoints {
		upstreams += len(e.Upstreams)
		if len(e.Upstreams) == 0 || e.ContextLimit <= 0 || e.OutputLimit <= 0 {
			t.Fatal("static endpoint upstreams/limits empty")
		}
	}
	// Counts come from the fixture declarations, never the actual producer.
	if len(s.Endpoints) != 3 || len(s.Providers) != wantProviders || models != wantProviders || upstreams != wantUpstreams {
		t.Fatalf("static counts endpoints/providers/models/upstreams=%d/%d/%d/%d want=3/%d/%d/%d", len(s.Endpoints), len(s.Providers), models, upstreams, wantProviders, wantProviders, wantUpstreams)
	}
}

// Independently authored from the schema-3 example declaration plus the frozen
// catalog, not from a producer clone. Every call owns fresh nested slices. In
// schema 3 every endpoint receives every ordered account; the persisted
// selections preserve the old per-endpoint defaults.
func configuredExpectedMetadata() control.Snapshot {
	model := catalog.PublicModel
	// The fixture accounts declare no instance spec and no imported capability
	// snapshot, so the compatibility default is tools on, images and reasoning
	// off. Its isolated test instance disables the startup model-list refresh, so
	// upstream evidence stays unknown: every optional pointer and the failure
	// text are expected to be null/empty, not merely absent from the comparison.
	capabilities := func() *control.ModelCapabilities {
		return &control.ModelCapabilities{Tools: true, Images: false, Reasoning: false}
	}
	upstreams := func() []control.UpstreamConfig {
		return []control.UpstreamConfig{
			{Provider: "cloud-chat", Model: model},
			{Provider: "cloud-code", Model: model},
			{Provider: "local-review", Model: model},
		}
	}
	s := control.Snapshot{
		Providers: []control.ProviderConfig{
			{ID: "cloud-chat", Name: "OpenCode Go", API: "openai-compatible", CredentialSource: "env", Models: []control.ModelConfig{{ID: model, ContextLimit: 1000000, OutputLimit: 384000, Capabilities: capabilities()}}},
			{ID: "cloud-code", Name: "Command Code", API: "openai-compatible", CredentialSource: "env", Models: []control.ModelConfig{{ID: model, ContextLimit: 1000000, OutputLimit: 384000, Capabilities: capabilities()}}},
			{ID: "local-review", Name: "DeepSeek", API: "openai-compatible", CredentialSource: "env", Models: []control.ModelConfig{{ID: model, ContextLimit: 1000000, OutputLimit: 384000, Capabilities: capabilities()}}},
		},
		// The declaration carries the endpoint's advertised capability set: every
		// fixture upstream advertises tools only, so the legacy-mode intersection
		// is {tools: true, images: false, reasoning: false}.
		Endpoints: []control.EndpointConfig{
			{ID: "code", Default: "cloud-chat", ContextLimit: 1000000, OutputLimit: 384000, Upstreams: upstreams(), Capabilities: &control.EndpointCapabilities{Tools: true}},
			{ID: "plan", Default: "cloud-chat", ContextLimit: 1000000, OutputLimit: 384000, Upstreams: upstreams(), Capabilities: &control.EndpointCapabilities{Tools: true}},
			{ID: "review", Default: "cloud-chat", ContextLimit: 1000000, OutputLimit: 384000, Upstreams: upstreams(), Capabilities: &control.EndpointCapabilities{Tools: true}},
		},
	}
	presets := []string{"opencode-go", "commandcode", "deepseek"}
	urls := []string{"https://opencode.ai/zen/go/v1", "https://api.commandcode.ai/provider/v1", "https://api.deepseek.com"}
	wires := []string{model, "deepseek/" + model, "deepseek-flash"}
	for i := range s.Providers {
		s.Providers[i].Preset = &presets[i]
		s.Providers[i].BaseURL = urls[i]
		s.Providers[i].CacheTTLSeconds = 300
		s.Providers[i].Models[0].Upstream = wires[i]
	}
	for i := range s.Endpoints {
		s.Endpoints[i].Models = []string{model}
		s.Endpoints[i].Model = model
		// Every selectable instance declares the same 1M/384K limits and no
		// independent input limit, so the conservative client budget is the
		// endpoint declaration with input absent.
		s.Endpoints[i].OpenCodeLimit = &control.OpenCodeLimit{Context: 1000000, Output: 384000}
	}
	return s
}

func TestConfiguredStaticCredentialObservationDoesNotMutateDeclarations(t *testing.T) {
	for _, state := range []string{"", "locally_available", "unavailable"} {
		t.Run(state, func(t *testing.T) {
			before, after := configuredExpectedMetadata(), configuredExpectedMetadata()
			before.ConfigRevision, after.ConfigRevision = "same-revision", "same-revision"
			for i := range before.Providers {
				before.Providers[i].CredentialState = "not_checked"
				after.Providers[i].CredentialState = state
			}
			beforeJSON, _ := json.Marshal(before)
			afterJSON, _ := json.Marshal(after)
			if !configuredStaticEqual(before, after) || !configuredStaticSurfaceEqual(after, before) {
				t.Error("credential observation changed static declaration equality")
			}
			gotBefore, _ := json.Marshal(before)
			gotAfter, _ := json.Marshal(after)
			if !bytes.Equal(beforeJSON, gotBefore) || !bytes.Equal(afterJSON, gotAfter) {
				t.Fatal("static comparison mutated credential observations or declarations")
			}
			after.Providers[0].BaseURL = "https://changed.invalid"
			if configuredStaticSurfaceEqual(before, after) {
				t.Fatal("static comparison ignored provider URL drift")
			}
			after.Providers[0].BaseURL = before.Providers[0].BaseURL
			after.ConfigRevision = "different-revision"
			if configuredStaticEqual(before, after) || !configuredStaticSurfaceEqual(before, after) {
				t.Fatal("same-run revision or restart surface contract changed")
			}
		})
	}
}

func TestConfiguredThreeAgentsToolCyclesSharedSessionRestart(t *testing.T) {
	f := newConfiguredCoreFixture(t, "")
	_, stop := startConfiguredCore(t, f)
	fragments := configuredFragments(t, f)
	staticBefore := configuredSnapshot(t, f)
	t.Run("static-metadata-oracle", func(t *testing.T) {
		for _, mutation := range []string{"unchanged", "model", "model-context", "model-output", "model-capabilities", "provider", "endpoint", "upstream", "endpoint-context", "endpoint-output", "open-code-limit", "open-code-input", "empty"} {
			t.Run(mutation, func(t *testing.T) {
				expected := configuredExpectedMetadata()
				switch mutation {
				case "model":
					expected.Providers[0].Models[0].ID = "changed-model"
				case "model-context":
					expected.Providers[0].Models[0].ContextLimit--
				case "model-output":
					expected.Providers[0].Models[0].OutputLimit--
				case "model-capabilities":
					// The capability projection is part of the compared surface:
					// it must neither be ignored nor be copied from the actual.
					expected.Providers[0].Models[0].Capabilities.Tools = false
				case "provider":
					expected.Providers[0].Name = "Changed provider"
				case "endpoint":
					expected.Endpoints[0].ID = "changed"
				case "upstream":
					expected.Endpoints[0].Upstreams[0].Model = "changed-model"
				case "endpoint-context":
					expected.Endpoints[0].ContextLimit--
				case "endpoint-output":
					expected.Endpoints[0].OutputLimit--
				case "open-code-limit":
					expected.Endpoints[0].OpenCodeLimit.Context--
				case "open-code-input":
					input := int64(900000)
					expected.Endpoints[0].OpenCodeLimit.Input = &input
				case "empty":
					expected.Endpoints, expected.Providers = nil, nil
				}
				// Compare the independently authored declaration surface only:
				// the revision is compared by the same-run assertions below, not
				// by copying the current snapshot's revision back into the oracle.
				if got := configuredStaticSurfaceEqual(staticBefore, expected); got != (mutation == "unchanged") {
					t.Fatalf("static metadata oracle accepted=%t mutation=%s", got, mutation)
				}
			})
		}
	})
	type savedTurn struct {
		model, body string
		stream      bool
	}
	var saved []savedTurn
	cycles := func(stream bool) {
		request := configuredWire(t, "tool-request.json")
		expected, final := configuredWire(t, "tool-response.json"), configuredWire(t, "final-response.json")
		if stream {
			request = strings.Replace(request, `"model":"plan"`, `"model":"plan","stream":true`, 1)
			expected, final = configuredWire(t, "tool-response.sse"), configuredFinalStream
		}
		type result struct {
			turn savedTurn
			err  error
		}
		results := make(chan result, len(fragments))
		for model, base := range fragments {
			go func(model, base string) {
				body, err := configuredToolTurnResult(base, configuredSession, model, stream, request, expected, final)
				results <- result{savedTurn{model, body, stream}, err}
			}(model, base)
		}
		var outcomes []result
		for range fragments {
			select {
			case got := <-results:
				outcomes = append(outcomes, got)
			case <-time.After(waitBudget(15 * time.Second)):
				t.Fatal("parallel tool cycles join")
			}
		}
		for _, got := range outcomes {
			if got.err != nil {
				t.Fatal(got.err)
			}
			saved = append(saved, got.turn)
		}
	}
	cycles(false)
	cycles(true)
	staticAfter := configuredFinalSnapshot(t, f)
	assertConfiguredStaticUnchanged(t, staticBefore, staticAfter, 3, 9)
	stop()
	before := configuredDurable(t, f)
	if len(before.Bindings) != 3 || before.RequestsRetainedTotal != 12 {
		t.Fatal("namespace/request count")
	}
	identities := map[string]store.TurnBinding{}
	for _, b := range before.Bindings {
		if b.EndpointID == "" || b.ProviderID == "" {
			t.Fatal("durable identity/generation")
		}
		identities[b.EndpointID] = b
	}
	if identities["plan"].SessionHash == identities["code"].SessionHash || identities["plan"].SessionHash == identities["review"].SessionHash || identities["code"].SessionHash == identities["review"].SessionHash {
		t.Fatal("shared session reused across endpoint")
	}
	// Force a new data address on restart so the saved histories cannot be
	// resumed through pre-shutdown client URLs.
	beforeRestartAddr := f.DataAddr
	occupyConfiguredDataAddr(t, f)
	_, stop = startConfiguredCore(t, f)
	if f.DataAddr == beforeRestartAddr {
		t.Fatal("restart reused the occupied data address")
	}
	fragments = configuredFragments(t, f)
	staticRestart := configuredSnapshot(t, f)
	assertConfiguredStaticRestartUnchanged(t, staticBefore, staticRestart, 3, 9)
	// Resume actual client-assembled histories from before shutdown; these bytes
	// were derived from received tool calls, not a prebound routing expectation.
	for _, turn := range saved {
		code, b := configuredPost(t, fragments[turn.model], configuredSession, t16DataToken, turn.body)
		expected := configuredWire(t, "final-response.json")
		if turn.stream {
			expected = configuredFinalStream
		}
		if code != 200 || b != expected {
			t.Fatal("restart could not continue original tool history", code)
		}
	}
	cycles(false)
	cycles(true)
	// Compare the post-restart activity against the actual post-restart baseline,
	// not the pre-restart snapshot whose revision is legitimately different.
	assertConfiguredStaticUnchanged(t, staticRestart, configuredFinalSnapshot(t, f), 3, 9)
	stop()
	after := configuredDurable(t, f)
	if after.RequestsRetainedTotal != 30 || len(f.spy.records()) != 30 {
		t.Fatal("one selected dispatch per HTTP")
	}
	for _, b := range after.Bindings {
		old := identities[b.EndpointID]
		if old.SessionHash != b.SessionHash || old.ProviderID != b.ProviderID {
			t.Fatal("restart changed binding identity")
		}
	}
	for _, r := range after.RecentRequests {
		if r.Status != "completed" || r.PromptTokens != nil || r.CachedTokens != nil || r.OutputTokens != nil || r.SelectionGeneration != 1 || r.UsageState == nil || *r.UsageState != "missing" {
			t.Fatal("completion/unknown usage identity")
		}
		old := identities[r.EndpointID]
		actualModel := map[string]string{"plan": "deepseek-v4.1-flash", "code": "deepseek/deepseek-v4.1-flash", "review": "deepseek-flash"}[r.EndpointID]
		if r.UpstreamModel != actualModel || r.ProviderID != old.ProviderID {
			t.Fatal("request source model/offering/fingerprint not frozen binding")
		}
	}
	for _, r := range f.spy.records() {
		want := map[string]string{"chat.example.invalid": "deepseek-v4.1-flash", "code.example.invalid": "deepseek/deepseek-v4.1-flash", "review.example.invalid": "deepseek-flash"}[r.host]
		if want == "" || r.model != want || !r.auth {
			t.Fatal("outbound route pinning")
		}
	}
	for _, name := range []string{platform.DatabaseName, platform.DatabaseName + "-wal"} {
		b, err := os.ReadFile(filepath.Join(f.StateDir, name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for _, sentinel := range []string{configuredPrivate, configuredArguments, configuredSession, "synthetic-chat-key", "synthetic-code-key", "Review the synthetic file."} {
			if bytes.Contains(b, []byte(sentinel)) {
				t.Fatal("private content persisted")
			}
		}
	}
}

func TestConfiguredSelectedFailureNoFallback(t *testing.T) {
	f := newConfiguredCoreFixture(t, "")
	_, stop := startConfiguredCore(t, f)
	staticBefore := configuredSnapshot(t, f)
	bases := configuredFragments(t, f)
	body := configuredWire(t, "tool-request.json")
	for _, tc := range []struct {
		base, token, body string
		code              int
	}{{bases["plan"], "wrong", body, 401}, {bases["review"], t16ControlToken, body, 401}, {bases["plan"], t16DataToken, strings.Replace(body, `"plan"`, `"pretend-model"`, 1), 404}, {"http://" + f.DataAddr + "/unknown/v1", t16DataToken, body, 404}} {
		code, _ := configuredPost(t, tc.base, configuredSession, tc.token, tc.body)
		if code != tc.code {
			t.Fatal("rejection", code)
		}
	}
	if len(f.spy.records()) != 0 {
		t.Fatal("rejected input dispatched")
	}
	t.Setenv("T11_CHAT_KEY", "")
	code, _ := configuredPost(t, bases["plan"], configuredSession, t16DataToken, body)
	if code != 503 || len(f.spy.records()) != 0 {
		t.Fatal("missing selected credential fallback")
	}
	staticAfterFailure := configuredFinalSnapshot(t, f)
	assertConfiguredStaticUnchanged(t, staticBefore, staticAfterFailure, 3, 9)
	t.Setenv("T11_CHAT_KEY", "synthetic-chat-key")
	f.spy.mu.Lock()
	f.spy.failHost = "chat.example.invalid"
	f.spy.mu.Unlock()
	code, _ = configuredPost(t, bases["plan"], configuredSession, t16DataToken, body)
	if code != 502 || len(f.spy.records()) != 1 {
		t.Fatal("upstream 503 single attempt/no fallback", code)
	}
	assertConfiguredStaticUnchanged(t, staticBefore, configuredFinalSnapshot(t, f), 3, 9)
	stop()
	data := configuredDurable(t, f)
	if len(data.Bindings) != 1 || data.RequestsRetainedTotal != 1 || data.RecentRequests[0].Status != "failed" {
		t.Fatal("failed/rejected atomic records")
	}
}

func TestConfiguredThreeAgentsCancelAndRebind(t *testing.T) {
	f := newConfiguredCoreFixture(t, "")
	_, stop := startConfiguredCore(t, f)
	bases := configuredFragments(t, f)
	f.spy.mu.Lock()
	f.spy.blockHost = "chat.example.invalid"
	f.spy.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(10*time.Second))
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", bases["plan"]+"/chat/completions", strings.NewReader(configuredWire(t, "tool-request.json")))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+t16DataToken)
	req.Header.Set("X-Session-ID", configuredSession)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		resp, _ := f.client.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-f.spy.started:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("cancel attempt not started")
	}
	configuredToolTurn(t, bases["code"], configuredSession, "code", false)
	configuredToolTurn(t, bases["review"], configuredSession, "review", false)
	cancel()
	select {
	case <-finished:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("client cancel timeout")
	}
	select {
	case <-f.spy.cancelled:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("upstream cancellation missing")
	}
	stop()
	before := configuredDurable(t, f)
	if len(before.Bindings) != 3 || before.RequestsRetainedTotal != 5 {
		t.Fatal("cancel endpoint isolation")
	}
	cancelled := 0
	for _, r := range before.RecentRequests {
		if r.Status == "cancelled" {
			cancelled++
		}
		if r.SelectionGeneration != 1 {
			t.Fatal("cancel changed generation")
		}
	}
	if cancelled != 1 {
		t.Fatal("cancel completion not durable")
	}
	f.spy.mu.Lock()
	f.spy.blockHost = ""
	f.spy.mu.Unlock()
	// Schema 3 removed per-endpoint upstream lists and defaults: the persisted
	// selection survives a restart, so no config edit is required here.
	_, stop = startConfiguredCore(t, f)
	bases = configuredFragments(t, f)
	// Same state selection survives; cancellation does not expire a turn.
	staticBeforeUse := configuredSnapshot(t, f)
	oldFollow := strings.Replace(configuredWire(t, "tool-followup.json"), `"model":"plan"`, `"model":"plan","max_tokens":8192`, 1)
	if code, _ := configuredPost(t, bases["plan"], configuredSession, t16DataToken, oldFollow); code != 200 {
		t.Fatal("old A limit replaced by B", code)
	}
	ctx, cancelUse := context.WithTimeout(context.Background(), waitBudget(5*time.Second))
	var out, errout bytes.Buffer
	codeUse := app.Run(ctx, []string{"--config", f.ConfigPath, "--state-dir", f.StateDir, "use", "cloud-code", "--endpoint", "plan", "--json"}, &out, &errout)
	cancelUse()
	if codeUse != 0 {
		t.Fatal("switch after cancel", errout.String())
	}
	staticAfterUse := configuredFinalSnapshot(t, f)
	assertConfiguredStaticUnchanged(t, staticBeforeUse, staticAfterUse, 3, 9)
	selected := false
	for _, s := range staticAfterUse.Selections {
		if s.Endpoint == "plan" && s.Current == "cloud-code" && s.Generation == "2" {
			selected = true
		}
	}
	if !selected || reflect.DeepEqual(staticBeforeUse.Selections, staticAfterUse.Selections) {
		t.Fatal("use did not change selection independently of static configuration")
	}
	// The newly selected Command Code (cloud-code) template advertises 384000 at
	// the endpoint but its own frozen output bound is 393216. A request above the
	// selected bound is rejected 400 before any binding/request/dispatch; a
	// request exactly at the bound is accepted even though it exceeds the
	// advertised limit. The rejected request uses a DISTINCT session id, so a
	// binding-only leak can never be hidden by the accepted request reusing the
	// same session: the final 4-binding/7-request total would rise (5/7 for a
	// binding-only leak, 4/8 for a request-only leak).
	rejected := strings.Replace(configuredWire(t, "tool-request.json"), `"model":"plan"`, `"model":"plan","max_tokens":384001`, 1)
	dispatchedBefore := len(f.spy.records())
	const rejectedLimitSession = "T11_REJECTED_LIMIT_SESSION"
	if code, _ := configuredPost(t, bases["plan"], rejectedLimitSession, t16DataToken, rejected); code != 400 {
		t.Fatal("above selected output bound not rejected", code)
	}
	if len(f.spy.records()) != dispatchedBefore {
		t.Fatal("rejected selected-limit request dispatched upstream")
	}
	plain := `{"model":"plan","max_tokens":384000,"messages":[{"role":"user","content":"Synthetic text only"}]}`
	if code, _ := configuredPost(t, bases["plan"], "T11_NEW_SESSION", t16DataToken, plain); code != 200 {
		t.Fatal("selected output bound rejected", code)
	}
	assertConfiguredStaticUnchanged(t, staticBeforeUse, configuredFinalSnapshot(t, f), 3, 9)
	stop()
	nowMS := time.Now().UnixMilli()
	after := configuredDurableAt(t, f, nowMS)
	if len(after.Bindings) != 4 || after.RequestsRetainedTotal != 7 {
		t.Fatal("default selection did not preserve/new-bind", len(after.Bindings), after.RequestsRetainedTotal)
	}
	for _, old := range before.Bindings {
		found := false
		for _, current := range after.Bindings {
			if current.SessionHash == old.SessionHash {
				found = true
				if current.ProviderID != old.ProviderID {
					t.Fatal("default change rebound existing durable identity")
				}
			}
		}
		if !found {
			t.Fatal("default change removed old binding")
		}
	}
	records := f.spy.records()
	if records[5].model != "deepseek-v4.1-flash" || records[6].model != "deepseek/deepseek-v4.1-flash" {
		t.Fatal("selection switch did not change the outbound wire model")
	}
	// Provider removal is an edit of the ordered accounts document. The original
	// schema-2 metadata mutations (model/caps/limits) changed per-provider TOML,
	// which schema 3 freezes in the catalog. They are SUPERSEDED here (recorded,
	// not deleted) and their actual template-mutation-plus-credential-failure
	// transaction is relocated to the injected-catalog app restart fixture
	// TestSchema3TemplateMutationCredentialFailureTransaction over the same real
	// temporary database (0 dispatch, byte-exact durable equality). The remaining
	// integration rows below keep the same accounts document and must still fail
	// closed on the missing credential with no partial binding/request write.
	fullAccounts, err := readScenarioAccounts(f.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []string{"model", "caps", "limits", "disabled", "missing"} {
		t.Run(mutation, func(t *testing.T) {
			removed := mutation == "disabled" || mutation == "missing"
			doc := credentials.AccountFile{Version: fullAccounts.Version, Retired: append([]string{}, fullAccounts.Retired...), Accounts: []credentials.Account{}}
			for _, acc := range fullAccounts.Accounts {
				if removed && acc.ID == "cloud-chat" {
					doc.Retired = append(doc.Retired, acc.ID)
					continue
				}
				doc.Accounts = append(doc.Accounts, acc)
			}
			writeAccountsFile(t, f.StateDir, doc)
			t.Setenv("T11_CHAT_KEY", "")
			// Task11 permits unavailable-old follow to the current account.
			// Keep the original negative transaction assertions by making that
			// target unavailable too; removed bindings still force the valid B.
			if removed {
				t.Setenv("T11_CODE_KEY", "synthetic-code-key")
			} else {
				t.Setenv("T11_CODE_KEY", "")
			}
			_, stop := startConfiguredCore(t, f)
			bases := configuredFragments(t, f)
			providers, upstreams := 3, 9
			if removed {
				providers, upstreams = 2, 6
			}
			staticBefore := configuredSnapshot(t, f, providers)
			n := len(f.spy.records())
			code, _ := configuredPost(t, bases["plan"], configuredSession, t16DataToken, configuredWire(t, "tool-followup.json"))
			if removed && (code != 200 || len(f.spy.records()) != n+1) || !removed && (code != 503 || len(f.spy.records()) != n) {
				t.Fatal("continuation credential/forced selection", code)
			}
			assertConfiguredStaticUnchanged(t, staticBefore, configuredFinalSnapshot(t, f, providers), providers, upstreams)
			stop()
			if !removed {
				assertConfiguredDurableUnchanged(t, f, nowMS, after, "credential failure partially changed binding/request transaction")
			}
		})
	}
}

func TestConfiguredGlobalAdmissionAcrossEndpoints(t *testing.T) {
	f := newConfiguredCoreFixture(t, "")
	_, stop := startConfiguredCore(t, f)
	bases := configuredFragments(t, f)
	f.spy.mu.Lock()
	f.spy.blockHost = "*"
	f.spy.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(10*time.Second))
	defer cancel()
	var wg sync.WaitGroup
	for i := 0; i < gateway.MaxConcurrentRequests; i++ {
		model := []string{"plan", "code", "review"}[i%3]
		base := bases[model]
		body := strings.Replace(configuredWire(t, "tool-request.json"), `"model":"plan"`, `"model":"`+model+`"`, 1)
		req, _ := http.NewRequestWithContext(ctx, "POST", base+"/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+t16DataToken)
		req.Header.Set("X-Session-ID", configuredSession)
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, _ := f.client.Do(req)
			if resp != nil {
				resp.Body.Close()
			}
		}()
	}
	for i := 0; i < gateway.MaxConcurrentRequests; i++ {
		select {
		case <-f.spy.started:
		case <-time.After(waitBudget(5 * time.Second)):
			cancel()
			t.Fatal("global inflight not reached")
		}
	}
	// The running capacity is one global counter shared by every endpoint, not a
	// per-endpoint multiplier. With all global slots held, another request on
	// each endpoint waits in the bounded queue and never reaches upstream; its
	// short client context ends the wait without a durable request row.
	var probes sync.WaitGroup
	for _, base := range bases {
		req, _ := http.NewRequestWithContext(ctx, "POST", base+"/chat/completions", strings.NewReader(configuredWire(t, "tool-request.json")))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-ID", "T11_REJECTED_SESSION")
		req.Header.Set("Authorization", "Bearer "+t16DataToken)
		probeCtx, probeCancel := context.WithTimeout(ctx, 200*time.Millisecond)
		req = req.WithContext(probeCtx)
		probes.Add(1)
		go func() {
			defer probes.Done()
			resp, _ := f.client.Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			probeCancel()
		}()
	}
	probes.Wait()
	if got := len(f.spy.records()); got != gateway.MaxConcurrentRequests {
		t.Fatalf("queued probes dispatched upstream: %d attempts, want %d", got, gateway.MaxConcurrentRequests)
	}
	cancel()
	wg.Wait()
	for i := 0; i < gateway.MaxConcurrentRequests; i++ {
		select {
		case <-f.spy.cancelled:
		case <-time.After(waitBudget(5 * time.Second)):
			t.Fatal("inflight cancellation timeout")
		}
	}
	stop()
	data := configuredDurable(t, f)
	if len(data.Bindings) != 3 || data.RequestsRetainedTotal != gateway.MaxConcurrentRequests {
		t.Fatal("admission left partial binding/request")
	}
	for _, r := range data.RecentRequests {
		if r.Status != "cancelled" {
			t.Fatal("cancel terminal completion")
		}
	}
}
