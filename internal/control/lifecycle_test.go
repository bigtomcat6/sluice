package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/lifecycle"
)

const (
	lifecycleTestIdentity = "4242:1700000000000"
	lifecycleTestToken    = "TEST_CONTROL_TOKEN"
)

type lifecycleTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func newLifecycleTestClock() *lifecycleTestClock {
	return &lifecycleTestClock{now: time.Now()}
}

func (c *lifecycleTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *lifecycleTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func lifecycleTestAPI(clock *lifecycleTestClock, gate **lifecycle.Gate) LifecycleAPI {
	startup := lifecycle.Startup{LaunchFingerprint: "sha256:launch"}
	*gate = lifecycle.NewGate(clock.Now, nil, startup)
	return LifecycleAPI{
		Get: func() lifecycle.CoreLifecycle {
			return lifecycle.CoreLifecycle{
				Protocol:          lifecycle.CoreProtocolVersion,
				Identity:          lifecycle.Identity{PID: 4242, StartedAt: 1700000000000},
				Build:             lifecycle.Build{Version: "dev", CodeSHA256: strings.Repeat("b", 64), BinarySHA256: strings.Repeat("c", 64), BuildID: "custom-" + strings.Repeat("c", 64)},
				Formats:           lifecycle.FormatSet{ConfigTOML: "toml-v4", RouterJSON: "router-json-v1", Credentials: "accounts-v1+router-auth-v1", SessionBinding: "configured-session-bindings-v1", MigrationLedgerSHA256: strings.Repeat("d", 64)},
				ControlContract:   lifecycle.ControlContract{Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1},
				LaunchFingerprint: "sha256:launch",
				GateView:          (*gate).Snapshot(),
				Capabilities:      []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate},
			}
		},
		StopIfIdle: (*gate).TryStopIfIdle,
		Activate:   (*gate).Activate,
	}
}

func boundaryHandler(t *testing.T, clock *lifecycleTestClock, gate **lifecycle.Gate) http.Handler {
	t.Helper()
	source := staticSource{snap: staticSnapshot()}
	h := WithCore(NewHandler(source, lifecycleTestToken, testHost), CoreAPI{Identity: func() string { return lifecycleTestIdentity }})
	return WithLifecycle(h, lifecycleTestAPI(clock, gate))
}

type lifecycleRequestOptions struct {
	token    string
	host     string
	origin   string
	identity string
	ctype    string
}

func lifecycleRequest(h http.Handler, method, target, body string, opts lifecycleRequestOptions) *httptest.ResponseRecorder {
	if opts.token == "" {
		opts.token = lifecycleTestToken
	}
	if opts.host == "" {
		opts.host = testHost
	}
	if opts.ctype == "" {
		opts.ctype = "application/json"
	}
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = opts.host
	if opts.token != "-" {
		req.Header.Set("Authorization", "Bearer "+opts.token)
	}
	if opts.origin != "" {
		req.Header.Set("Origin", opts.origin)
	}
	if opts.identity != "" {
		req.Header.Set("X-ModelRouter-Core-Identity", opts.identity)
	}
	if body != "" {
		req.Header.Set("Content-Type", opts.ctype)
	}
	out := httptest.NewRecorder()
	h.ServeHTTP(out, req)
	return out
}

func errorCode(t *testing.T, out *httptest.ResponseRecorder) string {
	t.Helper()
	var doc struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out.Body.Bytes(), &doc); err != nil {
		t.Fatalf("error body is not JSON: %q", out.Body.String())
	}
	return doc.Error.Code
}

func stoppedOperation(last string) string { return strings.Repeat("a", 31) + last }

func TestLifecycleControlBoundary(t *testing.T) {
	clock := newLifecycleTestClock()
	var gate *lifecycle.Gate
	h := boundaryHandler(t, clock, &gate)

	t.Run("auth and origin boundary", func(t *testing.T) {
		cases := []struct {
			name string
			opts lifecycleRequestOptions
			want int
		}{
			{"missing token", lifecycleRequestOptions{token: "-"}, 401},
			{"wrong token", lifecycleRequestOptions{token: "DATA_TOKEN"}, 401},
			{"wrong host", lifecycleRequestOptions{host: "127.0.0.1:9999"}, 403},
			{"wrong origin", lifecycleRequestOptions{origin: "http://127.0.0.1:9999"}, 403},
			{"valid", lifecycleRequestOptions{}, 200},
		}
		for _, tc := range cases {
			out := lifecycleRequest(h, http.MethodGet, "/api/v3/core/lifecycle", "", tc.opts)
			if out.Code != tc.want {
				t.Fatalf("%s status=%d want %d body=%s", tc.name, out.Code, tc.want, out.Body.String())
			}
		}
		var view lifecycle.CoreLifecycle
		out := lifecycleRequest(h, http.MethodGet, "/api/v3/core/lifecycle", "", lifecycleRequestOptions{})
		if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &view) != nil {
			t.Fatalf("lifecycle GET: %d %s", out.Code, out.Body.String())
		}
		if view.Protocol != lifecycle.CoreProtocolVersion || view.Identity.PID != 4242 || view.Phase != lifecycle.PhaseRunning || !view.Ready ||
			view.LaunchFingerprint != "sha256:launch" || len(view.Capabilities) != 2 {
			t.Fatalf("lifecycle projection: %+v", view)
		}
	})

	t.Run("exact URI only", func(t *testing.T) {
		for _, target := range []string{
			"/api/v3/core/lifecycle?x=1",
			"/api/v3/core/lifecycle?",
			"/api/v3/core/lifec%79cle",
		} {
			out := lifecycleRequest(h, http.MethodGet, target, "", lifecycleRequestOptions{})
			if out.Code != 400 && out.Code != 404 {
				t.Fatalf("%s status=%d body=%s", target, out.Code, out.Body.String())
			}
			if strings.Contains(out.Body.String(), "protocol") {
				t.Fatalf("%s was routed to the lifecycle projection", target)
			}
		}
	})

	t.Run("GET rejects body", func(t *testing.T) {
		out := lifecycleRequest(h, http.MethodGet, "/api/v3/core/lifecycle", "{}", lifecycleRequestOptions{})
		if out.Code != 400 || errorCode(t, out) != "invalid_request" {
			t.Fatalf("GET body: %d %s", out.Code, out.Body.String())
		}
	})

	t.Run("method and identity", func(t *testing.T) {
		if out := lifecycleRequest(h, http.MethodGet, "/api/v3/core/stop-if-idle", "", lifecycleRequestOptions{}); out.Code != 405 {
			t.Fatalf("GET stop=%d", out.Code)
		}
		if out := lifecycleRequest(h, http.MethodPost, "/api/v3/core/lifecycle", "", lifecycleRequestOptions{}); out.Code != 405 {
			t.Fatalf("POST lifecycle=%d", out.Code)
		}
		body := fmt.Sprintf(`{"operation_id":%q,"min_idle_seconds":30,"launch_fingerprint":"sha256:launch"}`, stoppedOperation("1"))
		if out := lifecycleRequest(h, http.MethodPost, "/api/v3/core/stop-if-idle", body, lifecycleRequestOptions{}); out.Code != 409 || errorCode(t, out) != "core_identity_changed" {
			t.Fatalf("missing identity: %d %s", out.Code, out.Body.String())
		}
		if out := lifecycleRequest(h, http.MethodPost, "/api/v3/core/stop-if-idle", body, lifecycleRequestOptions{identity: "1:2"}); out.Code != 409 || errorCode(t, out) != "core_identity_changed" {
			t.Fatalf("wrong identity: %d %s", out.Code, out.Body.String())
		}
	})

	t.Run("strict POST body", func(t *testing.T) {
		good := fmt.Sprintf(`{"operation_id":%q,"min_idle_seconds":30,"launch_fingerprint":"sha256:launch"}`, stoppedOperation("2"))
		cases := []struct {
			name   string
			body   string
			status int
			code   string
		}{
			{"missing operation", `{"min_idle_seconds":30,"launch_fingerprint":"sha256:launch"}`, 400, "invalid_request"},
			{"null operation", `{"operation_id":null,"min_idle_seconds":30,"launch_fingerprint":"sha256:launch"}`, 400, "invalid_request"},
			{"null idle", fmt.Sprintf(`{"operation_id":%q,"min_idle_seconds":null,"launch_fingerprint":"sha256:launch"}`, stoppedOperation("2")), 400, "invalid_request"},
			{"null fingerprint", fmt.Sprintf(`{"operation_id":%q,"min_idle_seconds":30,"launch_fingerprint":null}`, stoppedOperation("2")), 400, "invalid_request"},
			{"unknown field", strings.Replace(good, `}`, `,"extra":1}`, 1), 400, "invalid_request"},
			{"duplicate key", strings.Replace(good, `"min_idle_seconds":30`, `"min_idle_seconds":30,"min_idle_seconds":30`, 1), 400, "invalid_request"},
			{"trailing data", good + `{}`, 400, "invalid_request"},
			{"wrong idle", strings.Replace(good, `"min_idle_seconds":30`, `"min_idle_seconds":29`, 1), 400, "invalid_request"},
			{"wrong type", strings.Replace(good, `"min_idle_seconds":30`, `"min_idle_seconds":"30"`, 1), 400, "invalid_request"},
			{"lone surrogate", strings.Replace(good, `"sha256:launch"`, `"\ud800"`, 1), 400, "invalid_request"},
			{"invalid utf8", strings.Replace(good, `"sha256:launch"`, "\"\xff\"", 1), 400, "invalid_request"},
			{"too large", strings.Replace(good, `}`, `,"pad":"`+strings.Repeat("x", 4200)+`"}`, 1), 413, "request_too_large"},
		}
		for _, tc := range cases {
			out := lifecycleRequest(h, http.MethodPost, "/api/v3/core/stop-if-idle", tc.body, lifecycleRequestOptions{identity: lifecycleTestIdentity})
			if out.Code != tc.status || errorCode(t, out) != tc.code {
				t.Fatalf("%s: %d %s", tc.name, out.Code, out.Body.String())
			}
		}
		for _, target := range []string{"/api/v3/core/stop-if-idle?x=1", "/api/v3/core/stop-if-idl%65"} {
			out := lifecycleRequest(h, http.MethodPost, target, good, lifecycleRequestOptions{identity: lifecycleTestIdentity})
			if out.Code != 400 && out.Code != 404 {
				t.Fatalf("%s: %d %s", target, out.Code, out.Body.String())
			}
		}
	})

	t.Run("idle stop is atomic and idempotent", func(t *testing.T) {
		clock.Advance(31 * time.Second)
		body := fmt.Sprintf(`{"operation_id":%q,"min_idle_seconds":30,"launch_fingerprint":"sha256:launch"}`, stoppedOperation("1"))
		out := lifecycleRequest(h, http.MethodPost, "/api/v3/core/stop-if-idle", body, lifecycleRequestOptions{identity: lifecycleTestIdentity})
		if out.Code != 202 || !strings.Contains(out.Body.String(), `"state":"submitted"`) {
			t.Fatalf("stop: %d %s", out.Code, out.Body.String())
		}
		if gate.Ready() {
			t.Fatal("idle stop did not close admission")
		}
		if out := lifecycleRequest(h, http.MethodPost, "/api/v3/core/stop-if-idle", body, lifecycleRequestOptions{identity: lifecycleTestIdentity}); out.Code != 202 {
			t.Fatalf("same operation was not idempotent: %d %s", out.Code, out.Body.String())
		}
		other := fmt.Sprintf(`{"operation_id":%q,"min_idle_seconds":30,"launch_fingerprint":"sha256:launch"}`, stoppedOperation("2"))
		if out := lifecycleRequest(h, http.MethodPost, "/api/v3/core/stop-if-idle", other, lifecycleRequestOptions{identity: lifecycleTestIdentity}); out.Code != 409 || errorCode(t, out) != lifecycle.CodeCoreStopNotCurrent {
			t.Fatalf("different operation: %d %s", out.Code, out.Body.String())
		}
		if _, err := gate.Enter(lifecycle.Data); err == nil {
			t.Fatal("admission reopened after a committed stop")
		}
	})
}

func TestLifecycleStopNotIdleKeepsAdmission(t *testing.T) {
	clock := newLifecycleTestClock()
	var gate *lifecycle.Gate
	h := boundaryHandler(t, clock, &gate)
	body := fmt.Sprintf(`{"operation_id":%q,"min_idle_seconds":30,"launch_fingerprint":"sha256:launch"}`, stoppedOperation("3"))
	out := lifecycleRequest(h, http.MethodPost, "/api/v3/core/stop-if-idle", body, lifecycleRequestOptions{identity: lifecycleTestIdentity})
	if out.Code != 409 || errorCode(t, out) != "core_not_idle" {
		t.Fatalf("not idle: %d %s", out.Code, out.Body.String())
	}
	if !gate.Ready() {
		t.Fatal("a rejected idle stop changed admission")
	}
	lease, err := gate.Enter(lifecycle.Data)
	if err != nil {
		t.Fatalf("admission was closed by a rejected stop: %v", err)
	}
	lease.End()
}

func TestLifecycleActivationBoundary(t *testing.T) {
	clock := newLifecycleTestClock()
	await := lifecycle.OperationID(stoppedOperation("4"))
	gate := lifecycle.NewGate(clock.Now, nil, lifecycle.Startup{AwaitActivation: await, LaunchFingerprint: "sha256:launch"})
	source := staticSource{snap: staticSnapshot()}
	api := LifecycleAPI{
		Get: func() lifecycle.CoreLifecycle {
			return lifecycle.CoreLifecycle{Protocol: 1, Identity: lifecycle.Identity{PID: 4242, StartedAt: 1700000000000}, GateView: gate.Snapshot()}
		},
		StopIfIdle: gate.TryStopIfIdle,
		Activate:   gate.Activate,
	}
	h := WithLifecycle(WithCore(NewHandler(source, lifecycleTestToken, testHost), CoreAPI{Identity: func() string { return lifecycleTestIdentity }}), api)

	var view lifecycle.CoreLifecycle
	out := lifecycleRequest(h, http.MethodGet, "/api/v3/core/lifecycle", "", lifecycleRequestOptions{})
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &view) != nil || view.Phase != lifecycle.PhaseAwaitingActivation || view.Ready {
		t.Fatalf("awaiting projection: %d %s", out.Code, out.Body.String())
	}
	if _, err := gate.Enter(lifecycle.Data); !errors.Is(err, lifecycle.ErrNotReady) {
		t.Fatalf("candidate admitted data before activation: %v", err)
	}
	if _, err := gate.Enter(lifecycle.Mutation); !errors.Is(err, lifecycle.ErrNotReady) {
		t.Fatalf("candidate admitted mutation before activation: %v", err)
	}
	stop := fmt.Sprintf(`{"operation_id":%q,"min_idle_seconds":30,"launch_fingerprint":"sha256:launch"}`, stoppedOperation("5"))
	if out := lifecycleRequest(h, http.MethodPost, "/api/v3/core/stop-if-idle", stop, lifecycleRequestOptions{identity: lifecycleTestIdentity}); out.Code != 409 || errorCode(t, out) != "core_not_ready" {
		t.Fatalf("candidate idle stop: %d %s", out.Code, out.Body.String())
	}
	wrong := fmt.Sprintf(`{"operation_id":%q}`, stoppedOperation("6"))
	if out := lifecycleRequest(h, http.MethodPost, "/api/v3/core/activate", wrong, lifecycleRequestOptions{identity: lifecycleTestIdentity}); out.Code != 409 || errorCode(t, out) != "core_activation_conflict" {
		t.Fatalf("wrong activation: %d %s", out.Code, out.Body.String())
	}
	if gate.Ready() {
		t.Fatal("wrong activation released the candidate")
	}
	right := fmt.Sprintf(`{"operation_id":%q}`, await)
	if out := lifecycleRequest(h, http.MethodPost, "/api/v3/core/activate", right, lifecycleRequestOptions{identity: lifecycleTestIdentity}); out.Code != 202 {
		t.Fatalf("activation: %d %s", out.Code, out.Body.String())
	}
	if out := lifecycleRequest(h, http.MethodPost, "/api/v3/core/activate", right, lifecycleRequestOptions{identity: lifecycleTestIdentity}); out.Code != 202 {
		t.Fatalf("same activation was not idempotent: %d %s", out.Code, out.Body.String())
	}
	if !gate.Ready() {
		t.Fatal("activation did not open admission")
	}
	if out := lifecycleRequest(h, http.MethodPost, "/api/v3/core/activate", wrong, lifecycleRequestOptions{identity: lifecycleTestIdentity}); out.Code != 409 {
		t.Fatalf("different activation after success: %d %s", out.Code, out.Body.String())
	}
}

func TestManualShutdownOperationHeaderIsTyped(t *testing.T) {
	source := staticSource{snap: staticSnapshot()}
	calls := 0
	h := WithCore(NewHandler(source, lifecycleTestToken, testHost), CoreAPI{
		Identity: func() string { return lifecycleTestIdentity },
		Shutdown: func() ShutdownResult { calls++; return ShutdownResult{State: "draining"} },
	})
	valid := stoppedOperation("7")
	out := lifecycleRequest(h, http.MethodPost, "/api/v3/core/shutdown", "", lifecycleRequestOptions{})
	if out.Code != 202 || calls != 1 {
		t.Fatalf("legacy shutdown: %d %s", out.Code, out.Body.String())
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v3/core/shutdown", nil)
	req.Host = testHost
	req.Header.Set("Authorization", "Bearer "+lifecycleTestToken)
	req.Header.Set("X-ModelRouter-Core-Identity", lifecycleTestIdentity)
	req.Header.Set("X-ModelRouter-Operation-ID", valid)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 202 || calls != 2 {
		t.Fatalf("operation header shutdown: %d %s", rec.Code, rec.Body.String())
	}
	for _, value := range []string{"", "NOT-AN-OPERATION-ID", strings.ToUpper(valid)} {
		req := httptest.NewRequest(http.MethodPost, "/api/v3/core/shutdown", nil)
		req.Host = testHost
		req.Header.Set("Authorization", "Bearer "+lifecycleTestToken)
		req.Header.Set("X-ModelRouter-Core-Identity", lifecycleTestIdentity)
		req.Header.Set("X-ModelRouter-Operation-ID", value)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 400 || errorCode(t, rec) != "invalid_request" {
			t.Fatalf("invalid operation header %q: %d %s", value, rec.Code, rec.Body.String())
		}
	}
	req = httptest.NewRequest(http.MethodPost, "/api/v3/core/shutdown", nil)
	req.Host = testHost
	req.Header.Set("Authorization", "Bearer "+lifecycleTestToken)
	req.Header.Set("X-ModelRouter-Core-Identity", lifecycleTestIdentity)
	req.Header.Add("X-ModelRouter-Operation-ID", valid)
	req.Header.Add("X-ModelRouter-Operation-ID", valid)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("duplicate operation header: %d %s", rec.Code, rec.Body.String())
	}
}
