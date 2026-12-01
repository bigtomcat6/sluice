package app

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/platform"
)

// A real HTTP request owns the drain, while its upstream is entirely offline.
func c8BlockedCore(t *testing.T, grace time.Duration) (string, string, *recordingTransport, <-chan struct{}, func(), <-chan struct{}, <-chan int) {
	t.Helper()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	path, state := prepareTestRouterConfig(t, t.TempDir())
	writeSecret(t, state, platform.SecretControlToken, testControlTokenSentinel)
	writeConfig(t, path, testConfigTOML(freeLoopbackPair(t)))
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	started, finish, canceled := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var startOnce, finishOnce, cancelOnce sync.Once
	release := func() { finishOnce.Do(func() { close(finish) }) }
	rt := &recordingTransport{}
	rt.set(func(req *http.Request, n int) (*http.Response, error) {
		startOnce.Do(func() { close(started) })
		select {
		case <-finish:
			return jsonResponse(200, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"finished offline"},"finish_reason":"stop"}]}`)(req, n)
		case <-req.Context().Done():
			cancelOnce.Do(func() { close(canceled) })
			return nil, req.Context().Err()
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	r := &serveRuntime{newPrivacyRuntime: testPrivacyRuntime, loaded: cfg, configPath: path, stateDir: state, stdout: io.Discard, stderr: io.Discard, grace: grace, listen: net.Listen, newRoutingDispatcher: offlineDispatcherFactory(rt)}
	done, joined := make(chan int, 1), make(chan struct{})
	go func() { done <- r.run(ctx); close(joined) }()
	t.Cleanup(func() {
		release()
		cancel()
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Error("offline Core cleanup timed out")
		}
	})
	waitForHealth(t, cfg.Server.DataAddr)
	return cfg.Server.DataAddr, cfg.Server.ControlAddr, rt, started, release, canceled, done
}

func c8ControlRequest(t *testing.T, client *http.Client, addr, method, path string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+addr+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testControlTokenSentinel)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestC8HTTPShutdownFreezesSnapshotAndFinishesInflight(t *testing.T) {
	data, ctl, rt, started, finish, canceled, done := c8BlockedCore(t, 3*time.Second)
	client := newOwnedHTTPClient(5 * time.Second)
	t.Cleanup(client.CloseIdleConnections)
	chat := make(chan string, 1)
	go func() {
		resp, err := postChatWithClient(client, data, testDataTokenSentinel)
		if err != nil {
			chat <- err.Error()
			return
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 {
			chat <- "request failed"
			return
		}
		chat <- string(raw)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("offline upstream was not entered")
	}
	events := c8ControlRequest(t, client, ctl, "GET", "/api/v3/events")
	defer events.Body.Close()
	reader := bufio.NewReader(events.Body)
	var initial control.Snapshot
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(line, "data: ") {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &initial); err != nil {
				t.Fatal(err)
			}
		}
		if line == "\n" {
			break
		}
	}
	var first control.ShutdownResult
	for i := 0; i < 2; i++ {
		resp := c8ControlRequest(t, client, ctl, "POST", "/api/v3/core/shutdown")
		var ack control.ShutdownResult
		err := json.NewDecoder(resp.Body).Decode(&ack)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 202 || ack.State != "draining" || ack.Inflight != 1 {
			t.Fatalf("shutdown %d: status=%d ack=%+v err=%v", i, resp.StatusCode, ack, err)
		}
		if i == 0 {
			first = ack
		} else if ack != first {
			t.Fatal("repeated shutdown changed acknowledgement")
		}
		resp = c8ControlRequest(t, client, ctl, "GET", "/api/v3/snapshot")
		var snapshot control.Snapshot
		err = json.NewDecoder(resp.Body).Decode(&snapshot)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || snapshot.Core == nil || snapshot.Core.State != "draining" || snapshot.Status.Ready || snapshot.Sequence == initial.Sequence {
			t.Errorf("snapshot after 202 is not terminal: core=%+v ready=%t seq=%s initial=%s err=%v", snapshot.Core, snapshot.Status.Ready, snapshot.Sequence, initial.Sequence, err)
		}
	}
	remaining, err := io.ReadAll(reader)
	if err != nil || strings.Count(string(remaining), "event: core_draining\n") != 1 {
		t.Fatalf("terminal SSE: %q %v", remaining, err)
	}
	if !strings.Contains(string(remaining), `"state":"draining"`) || !strings.Contains(string(remaining), `"ready":false`) {
		t.Errorf("SSE did not publish terminal snapshot before closing: %s", remaining)
	}
	// A closed listener or a 503 both refuse new HTTP admission; neither may dispatch.
	resp, err := postChatWithClient(client, data, testDataTokenSentinel)
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode != 503 {
			t.Errorf("new request admitted during drain: %d", resp.StatusCode)
		}
	}
	if rt.callCount() != 1 {
		t.Fatal("draining dispatched a new upstream request")
	}
	select {
	case <-canceled:
		t.Fatal("HTTP shutdown canceled active request before grace")
	default:
	}
	finish()
	select {
	case result := <-chat:
		if !strings.Contains(result, "finished offline") {
			t.Fatalf("in-flight HTTP request did not finish: %s", result)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("in-flight request stuck")
	}
	select {
	case code := <-done:
		if code != ExitSuccess {
			t.Fatalf("clean HTTP drain exit=%d", code)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("HTTP drain did not finish")
	}
}

func TestC8HTTPShutdownExpiresSharedGrace(t *testing.T) {
	// The existing per-runtime grace seam drives the exact production HTTP flow.
	data, ctl, _, started, _, canceled, done := c8BlockedCore(t, 300*time.Millisecond)
	client := newOwnedHTTPClient(3 * time.Second)
	t.Cleanup(client.CloseIdleConnections)
	chatDone := make(chan struct{})
	go func() {
		defer close(chatDone)
		resp, err := postChatWithClient(client, data, testDataTokenSentinel)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("offline upstream was not entered")
	}
	start := time.Now()
	resp := c8ControlRequest(t, client, ctl, "POST", "/api/v3/core/shutdown")
	resp.Body.Close()
	if resp.StatusCode != 202 {
		t.Fatal(resp.StatusCode)
	}
	select {
	case <-canceled:
		t.Fatal("shutdown canceled before grace")
	case <-time.After(80 * time.Millisecond):
	}
	select {
	case <-canceled:
		if time.Since(start) < 300*time.Millisecond {
			t.Fatal("grace expired early")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP shutdown did not cancel at grace expiry")
	}
	select {
	case code := <-done:
		if code != ExitUnavailable {
			t.Fatalf("expired HTTP drain exit=%d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expired drain did not join")
	}
	<-chatDone
}

func TestC8DrainFreezeDoesNotWaitForGenerationOrAllowOverwrite(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	p.core = func() control.CoreIdentity {
		return control.CoreIdentity{PID: 123, StartedAt: 456, Version: Version, Commit: Commit, State: "running"}
	}
	p.generate(context.Background())
	before, err := p.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// A generation may already be blocked on the store. Freezing must not join it.
	p.genMu.Lock()
	frozen := make(chan struct{})
	go func() { p.freezeDraining(1); close(frozen) }()
	select {
	case <-frozen:
		p.genMu.Unlock()
	case <-time.After(time.Second):
		p.genMu.Unlock()
		<-frozen
		t.Fatal("terminal cache publication waited for generation")
	}
	terminal, err := p.Latest(context.Background())
	if err != nil || terminal.Core.State != "draining" || terminal.Status.Ready || terminal.Status.InflightRequests != 1 || terminal.Sequence == before.Sequence {
		t.Fatalf("bad terminal snapshot: %+v %v", terminal, err)
	}
	// Even a late generation with unavailable SQL cannot overwrite the terminal cache.
	st.Close()
	p.generate(context.Background())
	p.freezeDraining(99)
	after, err := p.Latest(context.Background())
	if err != nil || after.Sequence != terminal.Sequence || after.GeneratedAt != terminal.GeneratedAt || after.Core.State != "draining" || after.Status.Ready || after.Status.InflightRequests != 1 || after.DataState != terminal.DataState {
		t.Fatalf("terminal cache overwritten: %+v %v", after, err)
	}
	terminal.Core.State = "running"
	after, _ = p.Latest(context.Background())
	if after.Core.State != "draining" {
		t.Fatal("terminal cache leaked mutable identity")
	}
}
