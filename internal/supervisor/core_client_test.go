//go:build darwin

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

func coreClientFixture(t *testing.T, handler http.HandlerFunc) (*CoreClient, string, lifecycle.Identity) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	token := []byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if err := os.WriteFile(filepath.Join(stateDir, platform.SecretControlToken), token, 0o600); err != nil {
		t.Fatal(err)
	}
	addr := server.Listener.Addr().String()
	configPath := filepath.Join(base, "config.toml")
	raw := []byte("schema_version = 4\n[server]\ndata_addr = \"127.0.0.1:18080\"\ncontrol_addr = " + quoteTOML(addr) + "\n")
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	identity := lifecycle.Identity{PID: 4242, StartedAt: 1_700_000_000_123}
	client, err := NewCoreClient(configPath, stateDir, identity)
	if err != nil {
		t.Fatal(err)
	}
	return client, addr, identity
}

func quoteTOML(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func coreLifecycleJSON(t *testing.T, identity lifecycle.Identity, build lifecycle.Build, fp string) []byte {
	t.Helper()
	raw, err := json.Marshal(lifecycle.CoreLifecycle{
		Protocol:          lifecycle.CoreProtocolVersion,
		Identity:          identity,
		Build:             build,
		Formats:           testFormats(),
		ControlContract:   lifecycle.ControlContract{Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1},
		LaunchFingerprint: fp,
		GateView:          lifecycle.GateView{Phase: lifecycle.PhaseRunning, Ready: true},
		Capabilities:      []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCoreClientStrictBoundedLoopbackOnly(t *testing.T) {
	build := engineTestBuild("client")
	identity := lifecycle.Identity{PID: 4242, StartedAt: 1_700_000_000_123}
	var requests int32
	client, _, _ := coreClientFixture(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		if r.Method != http.MethodGet || r.URL.Path != coreLifecyclePath {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" {
			t.Errorf("authorization header %q", got)
		}
		if got := r.Header.Get("X-ModelRouter-Core-Identity"); got != "4242:1700000000123" {
			t.Errorf("identity header %q", got)
		}
		if r.Header.Get("Host") != "" {
			t.Errorf("unexpected Host header")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(coreLifecycleJSON(t, identity, build, "sha256:launch"))
	})
	transport, ok := client.http.Transport.(*http.Transport)
	if !ok || transport.Proxy != nil {
		t.Fatal("CoreClient transport must not use any proxy")
	}
	if client.http.Timeout != coreClientTimeout || coreClientTimeout != 3*time.Second {
		t.Fatalf("CoreClient timeout=%s", client.http.Timeout)
	}
	if client.http.CheckRedirect == nil {
		t.Fatal("CoreClient must reject redirects")
	}

	facts, err := client.Lifecycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if facts.Identity != identity || facts.Build != build || facts.LaunchFingerprint != "sha256:launch" {
		t.Fatalf("lifecycle facts %+v", facts)
	}
	if atomic.LoadInt32(&requests) != 1 {
		t.Fatalf("lifecycle made %d requests, want one", requests)
	}

	// A non-loopback configured listener is never contacted.
	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, platform.SecretControlToken), []byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"), 0o600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(base, "config.toml")
	raw := []byte("schema_version = 4\n[server]\ndata_addr = \"127.0.0.1:18080\"\ncontrol_addr = \"10.0.0.1:8080\"\n")
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewCoreClient(configPath, stateDir, identity); !errors.Is(err, ErrCoreFactsUnavailable) {
		t.Fatalf("non-loopback control address accepted: %v", err)
	}
}

func TestCoreClientRejectsRedirectsAndStrictBodies(t *testing.T) {
	targetHits := int32(0)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&targetHits, 1)
	}))
	defer target.Close()

	build := engineTestBuild("redirect")
	identity := lifecycle.Identity{PID: 4242, StartedAt: 1_700_000_000_123}
	client, _, _ := coreClientFixture(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/api/v3/core/lifecycle", http.StatusFound)
	})
	if _, err := client.Lifecycle(context.Background()); err == nil {
		t.Fatal("redirect was followed")
	}
	if atomic.LoadInt32(&targetHits) != 0 {
		t.Fatal("redirect target was contacted")
	}

	// Strict JSON rejects an unknown field without a second request.
	var stopRequests int32
	stopClient, _, identity := coreClientFixture(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&stopRequests, 1)
		if r.Header.Get("X-ModelRouter-Core-Identity") != "4242:1700000000123" {
			t.Errorf("stop identity header %q", r.Header.Get("X-ModelRouter-Core-Identity"))
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"state":"submitted","operation_id":"11111111111111111111111111111111","extra":true}`)
	})
	op := lifecycle.OperationID(strings.Repeat("1", 32))
	if _, err := stopClient.StopIfIdle(context.Background(), lifecycle.StopIfIdleRequest{OperationID: op, MinIdleSeconds: 30, LaunchFingerprint: "sha256:launch"}); err == nil {
		t.Fatal("unknown stop result field accepted")
	}
	if atomic.LoadInt32(&stopRequests) != 1 {
		t.Fatalf("stop requests=%d, want one", stopRequests)
	}

	// The Core's typed not-idle response is distinguishable from transport IO.
	notIdle, _, _ := coreClientFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{"code":"core_not_idle"}}`)
	})
	if _, err := notIdle.StopIfIdle(context.Background(), lifecycle.StopIfIdleRequest{OperationID: op, MinIdleSeconds: 30, LaunchFingerprint: "sha256:launch"}); !errors.Is(err, ErrCoreNotIdle) {
		t.Fatalf("not idle error=%v", err)
	}
	_ = identity
	_ = build
}

func TestCoreClientActivateAndShutdownAreTypedSingleCalls(t *testing.T) {
	op := lifecycle.OperationID(strings.Repeat("2", 32))
	shutdownOp := lifecycle.OperationID(strings.Repeat("3", 32))
	var activateCalls, shutdownCalls int32
	client, _, identity := coreClientFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case activatePathForTest:
			atomic.AddInt32(&activateCalls, 1)
			var body struct {
				OperationID lifecycle.OperationID `json:"operation_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.OperationID != op {
				t.Errorf("activate body %+v err=%v", body, err)
			}
			if r.Header.Get("X-ModelRouter-Core-Identity") != "4242:1700000000123" {
				t.Errorf("activate identity header %q", r.Header.Get("X-ModelRouter-Core-Identity"))
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"state":"activated","operation_id":"`+op.String()+`"}`)
		case "/api/v3/core/shutdown":
			atomic.AddInt32(&shutdownCalls, 1)
			if r.Header.Get("X-ModelRouter-Operation-ID") != shutdownOp.String() {
				t.Errorf("shutdown operation header %q", r.Header.Get("X-ModelRouter-Operation-ID"))
			}
			if r.Header.Get("X-ModelRouter-Core-Identity") != "4242:1700000000123" {
				t.Errorf("shutdown identity header %q", r.Header.Get("X-ModelRouter-Core-Identity"))
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"state":"draining","inflight":0}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	if err := client.Activate(context.Background(), op); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&activateCalls) != 1 {
		t.Fatalf("activate calls=%d", activateCalls)
	}
	if _, err := client.Shutdown(context.Background(), &shutdownOp); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&shutdownCalls) != 1 {
		t.Fatalf("shutdown calls=%d", shutdownCalls)
	}
	_ = identity
}

const activatePathForTest = "/api/v3/core/activate"

func TestCoreFactsIncludesFormatsAndPhase(t *testing.T) {
	build := engineTestBuild("facts")
	identity := lifecycle.Identity{PID: 4242, StartedAt: 1_700_000_000_123}
	client, _, _ := coreClientFixture(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(coreLifecycleJSON(t, identity, build, "sha256:launch"))
	})
	facts, err := client.Lifecycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if facts.Formats != testFormats() || facts.Phase != lifecycle.PhaseRunning ||
		!hasCapability(facts.Capabilities, lifecycle.CapabilityActivate) {
		t.Fatalf("formats/phase/capabilities lost: %+v", facts)
	}
	_ = net.IPv4len
}

func lifecycleJSONMap(t *testing.T, identity lifecycle.Identity, build lifecycle.Build, fp string) map[string]any {
	t.Helper()
	raw := coreLifecycleJSON(t, identity, build, fp)
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	return object
}

func TestCoreClientRequiresLifecycleGateFieldsAndBounds(t *testing.T) {
	build := engineTestBuild("strict-gate")
	identity := lifecycle.Identity{PID: 4242, StartedAt: 1_700_000_000_123}
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"missing ready", func(object map[string]any) { delete(object, "ready") }},
		{"null ready", func(object map[string]any) { object["ready"] = nil }},
		{"missing active_requests", func(object map[string]any) { delete(object, "active_requests") }},
		{"null active_requests", func(object map[string]any) { object["active_requests"] = nil }},
		{"null idle_ms", func(object map[string]any) { object["idle_ms"] = nil }},
		{"missing active_mutations", func(object map[string]any) { delete(object, "active_mutations") }},
		{"missing pending_completions", func(object map[string]any) { delete(object, "pending_completions") }},
		{"missing idle_ms", func(object map[string]any) { delete(object, "idle_ms") }},
		{"negative active_requests", func(object map[string]any) { object["active_requests"] = -1 }},
		{"negative active_mutations", func(object map[string]any) { object["active_mutations"] = -1 }},
		{"negative pending_completions", func(object map[string]any) { object["pending_completions"] = -1 }},
		{"negative idle_ms", func(object map[string]any) { object["idle_ms"] = -1 }},
		{"missing operation_id", func(object map[string]any) { delete(object, "operation_id") }},
		{"missing activated_operation_id", func(object map[string]any) { delete(object, "activated_operation_id") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			object := lifecycleJSONMap(t, identity, build, "sha256:launch")
			tc.mutate(object)
			raw, err := json.Marshal(object)
			if err != nil {
				t.Fatal(err)
			}
			client, _, _ := coreClientFixture(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(raw)
			})
			if _, err := client.Lifecycle(context.Background()); err == nil {
				t.Fatalf("lifecycle accepted malformed gate response: %s", raw)
			}
		})
	}
}

func TestCoreClientRequiresShutdownInflight(t *testing.T) {
	for _, body := range []string{
		`{"state":"draining"}`,
		`{"state":"draining","inflight":-1}`,
	} {
		client, _, _ := coreClientFixture(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, body)
		})
		if _, err := client.Shutdown(context.Background(), nil); err == nil {
			t.Fatalf("shutdown accepted malformed acknowledgement %s", body)
		}
	}
}
