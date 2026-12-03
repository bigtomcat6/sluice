package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/imagecapability"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

type lifecycleCoreOptions struct {
	await              lifecycle.OperationID
	receipt            func(string, lifecycle.ExitReceipt) error
	afterIdleStop      func()
	afterDrainDecision func()
	imageTransport     http.RoundTripper
	catalogTransport   http.RoundTripper
	catalogAutoRefresh bool
	prepare            func(config.Loaded, string)
}

type lifecycleCoreFixture struct {
	t           *testing.T
	path        string
	state       string
	dataAddr    string
	controlAddr string
	clock       *admissionClock
	rt          *recordingTransport
	done        <-chan int
	joined      <-chan struct{}
	cancel      context.CancelFunc
	control     []byte
	data        []byte
}

func startLifecycleCore(t *testing.T, opts lifecycleCoreOptions) *lifecycleCoreFixture {
	t.Helper()
	// Production-mode fixtures (the catalog startup check) need the ordinary
	// active lifecycle to admit mutations; every other fixture keeps the
	// isolated test instance.
	testInstance := "1"
	if opts.catalogAutoRefresh {
		testInstance = ""
	}
	t.Setenv("ROUTER_TEST_INSTANCE", testInstance)
	path, state := prepareTestRouterConfig(t, t.TempDir())
	writeConfig(t, path, testConfigTOML(freeLoopbackPair(t)))
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if opts.prepare != nil {
		opts.prepare(cfg, state)
	}
	controlToken, err := platform.ReadSecret(state, platform.SecretControlToken)
	if err != nil {
		t.Fatal(err)
	}
	dataToken, err := platform.ReadSecret(state, platform.SecretDataToken)
	if err != nil {
		t.Fatal(err)
	}
	clock := newAdmissionClock()
	rt := &recordingTransport{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	joined := make(chan struct{})
	// prepareTestRouterConfig isolates HOME and re-enters test-instance mode;
	// apply the requested mode last so a catalog production-mode fixture keeps
	// the ordinary active lifecycle.
	t.Setenv("ROUTER_TEST_INSTANCE", testInstance)
	r := &serveRuntime{
		loaded:               cfg,
		configPath:           path,
		stateDir:             state,
		stdout:               io.Discard,
		stderr:               io.Discard,
		grace:                100 * time.Millisecond,
		now:                  clock.Now,
		listen:               net.Listen,
		awaitActivation:      opts.await,
		receiptWriter:        opts.receipt,
		afterIdleStop:        opts.afterIdleStop,
		afterDrainDecision:   opts.afterDrainDecision,
		newPrivacyRuntime:    testPrivacyRuntime,
		newRoutingDispatcher: offlineDispatcherFactory(rt),
		imageTransport:       opts.imageTransport,
		catalogTransport:     opts.catalogTransport,
		catalogAutoRefresh:   opts.catalogAutoRefresh,
	}
	if opts.prepare != nil {
		// A supplied configuration exercises the production publication hooks.
		r.newRoutingDispatcher = nil
	}
	go func() {
		done <- r.run(ctx)
		close(joined)
	}()
	f := &lifecycleCoreFixture{t: t, path: path, state: state, dataAddr: cfg.Server.DataAddr, controlAddr: cfg.Server.ControlAddr, clock: clock, rt: rt, done: done, joined: joined, cancel: cancel, control: controlToken, data: dataToken}
	t.Cleanup(func() {
		cancel()
		select {
		case <-joined:
		case <-time.After(10 * time.Second):
			t.Error("lifecycle core cleanup timed out")
		}
	})
	waitLifecycleControl(t, cfg.Server.ControlAddr)
	return f
}

func waitLifecycleControl(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(coreWaitBudget(5 * time.Second))
	client := &http.Client{Timeout: 500 * time.Millisecond, Transport: &http.Transport{DisableKeepAlives: true}}
	defer client.CloseIdleConnections()
	for {
		resp, err := client.Get("http://" + addr + "/api/v3/core/lifecycle")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("control listener %s never accepted: %v", addr, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *lifecycleCoreFixture) request(method, addr, path, body string, token []byte, identity string) (int, []byte) {
	f.t.Helper()
	req, err := http.NewRequest(method, "http://"+addr+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	if token != nil {
		req.Header.Set("Authorization", "Bearer "+string(token))
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if identity != "" {
		req.Header.Set("X-ModelRouter-Core-Identity", identity)
	}
	transport := &http.Transport{DisableKeepAlives: true}
	client := &http.Client{Timeout: 5 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	transport.CloseIdleConnections()
	return resp.StatusCode, raw
}

func (f *lifecycleCoreFixture) lifecycle() lifecycle.CoreLifecycle {
	f.t.Helper()
	status, raw := f.request(http.MethodGet, f.controlAddr, "/api/v3/core/lifecycle", "", f.control, "")
	if status != 200 {
		f.t.Fatalf("lifecycle status=%d body=%s", status, raw)
	}
	var view lifecycle.CoreLifecycle
	if err := json.Unmarshal(raw, &view); err != nil {
		f.t.Fatal(err)
	}
	return view
}

func (f *lifecycleCoreFixture) identityHeader() string {
	view := f.lifecycle()
	return fmt.Sprintf("%d:%d", view.Identity.PID, view.Identity.StartedAt)
}

func (f *lifecycleCoreFixture) stopIfIdle(operation string) (int, []byte) {
	f.t.Helper()
	view := f.lifecycle()
	body := fmt.Sprintf(`{"operation_id":%q,"min_idle_seconds":30,"launch_fingerprint":%q}`, operation, view.LaunchFingerprint)
	return f.request(http.MethodPost, f.controlAddr, "/api/v3/core/stop-if-idle", body, f.control, f.identityHeader())
}

func operationID(n byte) string { return strings.Repeat("a", 31) + string(n) }

func TestLifecycleControlBoundary(t *testing.T) {
	f := startLifecycleCore(t, lifecycleCoreOptions{})
	view := f.lifecycle()
	if view.Protocol != lifecycle.CoreProtocolVersion || view.Phase != lifecycle.PhaseRunning || !view.Ready || view.LaunchFingerprint == "" {
		t.Fatalf("lifecycle projection: %+v", view)
	}
	if view.Build.BinarySHA256 != executableSHA256ForTest(t) {
		t.Fatalf("binary digest is not the actual executable digest: %+v", view.Build)
	}
	if view.Build.BuildID != "custom-"+view.Build.BinarySHA256 {
		t.Fatalf("unverified build claimed an official identity: %+v", view.Build)
	}
	if view.Formats.MigrationLedgerSHA256 == "" || view.ControlContract.Snapshot != lifecycle.ControlSnapshotV1 {
		t.Fatalf("format identity missing: %+v", view.Formats)
	}

	if status, raw := f.request(http.MethodGet, f.controlAddr, "/api/v3/core/lifecycle", "", f.data, ""); status != 401 {
		t.Fatalf("data token reached lifecycle: %d %s", status, raw)
	}
	if status, raw := f.request(http.MethodGet, f.dataAddr, "/api/v3/core/lifecycle", "", f.data, ""); status != 404 {
		t.Fatalf("data port lifecycle=%d %s", status, raw)
	}
	if status, raw := f.request(http.MethodPost, f.dataAddr, "/api/v3/core/stop-if-idle", "{}", f.data, ""); status != 404 {
		t.Fatalf("data port stop=%d %s", status, raw)
	}
	if status, raw := f.request(http.MethodGet, f.controlAddr, "/api/v3/core/lifecycle?tail=1", "", f.control, ""); status != 400 {
		t.Fatalf("query reached lifecycle: %d %s", status, raw)
	}
	if status, raw := f.request(http.MethodGet, f.controlAddr, "/api/v3/core/lifec%79cle", "", f.control, ""); status != 404 {
		t.Fatalf("encoded path reached lifecycle: %d %s", status, raw)
	}
	if status, raw := f.request(http.MethodPost, f.controlAddr, "/api/v3/core/stop-if-idle", `{}`, f.control, ""); status != 409 || !bytes.Contains(raw, []byte("core_identity_changed")) {
		t.Fatalf("missing identity: %d %s", status, raw)
	}
	if status, raw := f.request(http.MethodPost, f.controlAddr, "/api/v3/core/stop-if-idle", `{}`, f.control, "1:2"); status != 409 || !bytes.Contains(raw, []byte("core_identity_changed")) {
		t.Fatalf("wrong identity: %d %s", status, raw)
	}
	req, _ := http.NewRequest(http.MethodGet, "http://"+f.controlAddr+"/api/v3/core/lifecycle", nil)
	req.Host = "127.0.0.1:1"
	req.Header.Set("Authorization", "Bearer "+string(f.control))
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("foreign Host=%d", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodGet, "http://"+f.controlAddr+"/api/v3/core/lifecycle", nil)
	req.Header.Set("Authorization", "Bearer "+string(f.control))
	req.Header.Set("Origin", "http://127.0.0.1:1")
	resp, err = (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("foreign Origin=%d", resp.StatusCode)
	}

	f.clock.Advance(31 * time.Second)
	status, raw := f.stopIfIdle(operationID('1'))
	if status != 202 {
		t.Fatalf("idle stop: %d %s", status, raw)
	}
	if f.rt.callCount() != 0 {
		t.Fatalf("dispatch after committed idle stop: %d", f.rt.callCount())
	}
	if status, raw := f.request(http.MethodGet, f.dataAddr, "/v1/models", "", f.data, ""); status != 0 && status != http.StatusServiceUnavailable {
		t.Fatalf("post-commit data status=%d %s", status, raw)
	}
	if f.rt.callCount() != 0 {
		t.Fatalf("post-commit dispatch: %d", f.rt.callCount())
	}
	select {
	case code := <-f.done:
		if code != ExitSuccess {
			t.Fatalf("automatic exit=%d", code)
		}
	case <-time.After(10 * time.Second):
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		t.Fatalf("automatic exit did not complete\n%s", buf[:n])
	}
}

func TestCandidateRequiresActivation(t *testing.T) {
	await := lifecycle.OperationID(operationID('c'))
	f := startLifecycleCore(t, lifecycleCoreOptions{await: await})
	view := f.lifecycle()
	if view.Phase != lifecycle.PhaseAwaitingActivation || view.Ready || view.OperationID == nil || *view.OperationID != await {
		t.Fatalf("awaiting projection: %+v", view)
	}

	var snapshot map[string]any
	deadline := time.Now().Add(3 * time.Second)
	for {
		status, raw := f.request(http.MethodGet, f.controlAddr, "/api/v3/snapshot", "", f.control, "")
		if status == 200 {
			if err := json.Unmarshal(raw, &snapshot); err != nil {
				t.Fatal(err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("snapshot unavailable: %d %s", status, raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
	core := snapshot["core"].(map[string]any)
	status := snapshot["status"].(map[string]any)
	if core["state"] != "running" || status["ready"] != false {
		t.Fatalf("candidate snapshot projection: core=%v status=%v", core, status)
	}

	if status, raw := f.request(http.MethodGet, f.dataAddr, "/v1/models", "", f.data, ""); status != 503 || !bytes.Contains(raw, []byte("router_draining")) {
		t.Fatalf("candidate data admission: %d %s", status, raw)
	}
	if status, raw := f.request(http.MethodPost, f.controlAddr, "/api/v3/endpoints/chat/selection", `{"provider":"a"}`, f.control, ""); status != 503 {
		t.Fatalf("candidate mutation admission: %d %s", status, raw)
	}
	if status, raw := f.stopIfIdle(operationID('d')); status != 409 || !bytes.Contains(raw, []byte("core_not_ready")) {
		t.Fatalf("candidate idle stop: %d %s", status, raw)
	}
	if status, raw := f.request(http.MethodPost, f.controlAddr, "/api/v3/core/activate", fmt.Sprintf(`{"operation_id":%q}`, operationID('e')), f.control, f.identityHeader()); status != 409 || !bytes.Contains(raw, []byte("core_activation_conflict")) {
		t.Fatalf("wrong activation: %d %s", status, raw)
	}
	if status, raw := f.request(http.MethodPost, f.controlAddr, "/api/v3/core/activate", fmt.Sprintf(`{"operation_id":%q}`, await), f.control, f.identityHeader()); status != 202 {
		t.Fatalf("activation: %d %s", status, raw)
	}
	if status, raw := f.request(http.MethodPost, f.controlAddr, "/api/v3/core/activate", fmt.Sprintf(`{"operation_id":%q}`, await), f.control, f.identityHeader()); status != 202 {
		t.Fatalf("idempotent activation: %d %s", status, raw)
	}
	view = f.lifecycle()
	if view.Phase != lifecycle.PhaseRunning || !view.Ready || view.ActivatedOperationID == nil || *view.ActivatedOperationID != await {
		t.Fatalf("activated projection: %+v", view)
	}
	if status, raw := f.request(http.MethodGet, f.dataAddr, "/v1/models", "", f.data, ""); status != 200 {
		t.Fatalf("activated data admission: %d %s", status, raw)
	}
	if status, raw := f.request(http.MethodPost, f.controlAddr, "/api/v3/endpoints/chat/selection", `{"provider":"a"}`, f.control, ""); status != 200 {
		t.Fatalf("activated mutation admission: %d %s", status, raw)
	}
}

func TestOrdinaryReadyCoreStartsImageRefreshOnce(t *testing.T) {
	t.Setenv("HOT_CLI_A", "synthetic-image-key-a")
	t.Setenv("HOT_CLI_B", "synthetic-image-key-b")
	rt := &recordingTransport{}
	rt.set(func(*http.Request, int) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"deepseek-flash","vision":true}]}`))}, nil
	})
	f := startLifecycleCore(t, lifecycleCoreOptions{imageTransport: rt})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if rt.callCount() == 2 {
			if _, err := os.Stat(filepath.Join(f.state, "image-capabilities.json")); err == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("ordinary ready refresh did not complete: calls=%d", rt.callCount())
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if rt.callCount() != 2 {
		t.Fatalf("ordinary ready refresh ran repeatedly: %d", rt.callCount())
	}
}

func TestImageEvidenceReloadAfterRealConfigurationRevertWithoutRefreshJobs(t *testing.T) {
	for _, tc := range []struct {
		name       string
		await      lifecycle.OperationID
		writeFault bool
	}{
		{name: "active startup"},
		{name: "standby activation", await: lifecycle.OperationID(operationID('c'))},
		{name: "active retry after write fault", writeFault: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const key = "synthetic-local-key"
			doc := task6RouterDocument() // custom loopback providers, no audited jobs
			doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: key}
			t.Setenv("TASK6_GROUP_B", "synthetic-env-key")
			var identity imagecapability.Identity
			rt := &recordingTransport{}
			f := startLifecycleCore(t, lifecycleCoreOptions{await: tc.await, imageTransport: rt, prepare: func(cfg config.Loaded, state string) {
				path := filepath.Join(state, "router.json")
				if _, err := credentials.WriteRouter(path, doc); err != nil {
					t.Fatal(err)
				}
				view, err := compileRouterDocument(cfg, path, catalog.Builtins(), doc, strings.Repeat("a", 64))
				if err != nil {
					t.Fatal(err)
				}
				identity = imagecapability.IdentityFor(view.Graph().Providers()[0])
				image := true
				if err := imagecapability.NewStore(state).ApplySuccess(identity, key, map[string]imagecapability.ModelEvidence{"vendor/large": {Image: &image}}, time.Now()); err != nil {
					t.Fatal(err)
				}
			}})
			trustedOnReload := func() bool {
				restarted := imagecapability.NewStore(f.state)
				if err := restarted.Load(); err != nil {
					t.Fatal(err)
				}
				return restarted.Activate(identity, key)
			}
			if !trustedOnReload() {
				t.Fatal("matching seed did not survive startup")
			}
			if tc.await != "" {
				if status, raw := f.request(http.MethodPost, f.controlAddr, "/api/v3/core/activate", fmt.Sprintf(`{"operation_id":%q}`, tc.await), f.control, f.identityHeader()); status != 202 {
					t.Fatalf("activate: %d %s", status, raw)
				}
			}
			status, raw := f.request(http.MethodGet, f.controlAddr, "/api/v3/config", "", f.control, "")
			var conf control.ConfigDocument
			if status != 200 || json.Unmarshal(raw, &conf) != nil {
				t.Fatalf("get config: %d %s", status, raw)
			}
			providers := doc.Providers
			providers[0].Auth = credentials.RouterAuth{Type: "keep"}
			putWire := func(revision, wire string) string {
				t.Helper()
				providers[0].Models[0].Upstream = wire
				body, err := json.Marshal(control.ConfigUpdate{BaseRevision: revision, RouterVersion: doc.Version, Models: doc.Models, Providers: providers, Links: doc.Links})
				if err != nil {
					t.Fatal(err)
				}
				status, raw := f.request(http.MethodPut, f.controlAddr, "/api/v3/config", string(body), f.control, "")
				var result control.ConfigResult
				if status != 200 || json.Unmarshal(raw, &result) != nil || result.Revision == revision {
					t.Fatalf("config publication: %d %s", status, raw)
				}
				return result.Revision
			}
			// Successful PUT B is the barrier: the new view and its invalidation
			// must be ordered before A can be published again. There is no HTTP job
			// that could have opportunistically loaded or overwritten the state.
			if tc.writeFault {
				// Leave the old bytes intact but make the destination unsafe to
				// replace until both config publications have finished.
				statePath := filepath.Join(f.state, "image-capabilities.json")
				savedFile := statePath + ".test-saved"
				if err := os.Rename(statePath, savedFile); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(savedFile, statePath); err != nil {
					t.Fatal(err)
				}
				putWire(putWire(conf.Revision, "vendor/changed"), "vendor/large")
				// Repair atomically, so the retry cannot succeed in a gap and
				// then be overwritten by this test restoring the stale snapshot.
				if err := os.Rename(savedFile, statePath); err != nil {
					t.Fatal(err)
				}
				// There is no subsequent publication to hide a missing retry.
				deadline := time.Now().Add(5 * time.Second)
				for trustedOnReload() && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
			} else {
				putWire(putWire(conf.Revision, "vendor/changed"), "vendor/large")
			}
			if trustedOnReload() {
				t.Fatal("A→B→A restored startup evidence after reload")
			}
			if rt.callCount() != 0 {
				t.Fatalf("custom providers made %d refresh requests", rt.callCount())
			}
		})
	}
}

func TestStartupImageRefreshStartsOnceOnActivationWithoutStandbyWork(t *testing.T) {
	t.Setenv("HOT_CLI_A", "synthetic-image-key-a")
	t.Setenv("HOT_CLI_B", "synthetic-image-key-b")
	rt := &recordingTransport{}
	rt.set(func(req *http.Request, n int) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"deepseek-flash","input_modalities":["text","image/jpeg"]}]}`))}, nil
	})
	await := lifecycle.OperationID(operationID('c'))
	f := startLifecycleCore(t, lifecycleCoreOptions{await: await, imageTransport: rt})
	// While awaiting activation there is no key read, upstream request or
	// image-state write.
	if rt.callCount() != 0 {
		t.Fatalf("standby sent %d requests", rt.callCount())
	}
	statePath := filepath.Join(f.state, "image-capabilities.json")
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("standby wrote image state")
	}
	readSnapshot := func() (control.Snapshot, bool) {
		status, raw := f.request(http.MethodGet, f.controlAddr, "/api/v3/snapshot", "", f.control, "")
		var s control.Snapshot
		ok := status == 200 && json.Unmarshal(raw, &s) == nil
		return s, ok
	}
	var standbyRevision string
	for deadline := time.Now().Add(5 * time.Second); standbyRevision == ""; {
		if s, ok := readSnapshot(); ok {
			standbyRevision = s.ConfigRevision
		}
		if time.Now().After(deadline) {
			t.Fatal("standby snapshot not published")
		}
		if standbyRevision == "" {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if status, raw := f.request(http.MethodPost, f.controlAddr, "/api/v3/core/activate", fmt.Sprintf(`{"operation_id":%q}`, await), f.control, f.identityHeader()); status != 202 {
		t.Fatalf("activation: %d %s", status, raw)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if rt.callCount() == 2 {
			if _, err := os.Stat(statePath); err == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("refresh did not complete: calls=%d", rt.callCount())
		}
		time.Sleep(10 * time.Millisecond)
	}
	for i := 0; i < 2; i++ {
		req := rt.request(i)
		if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/models") || req.Header.Get("Authorization") == "" {
			t.Fatalf("refresh request %d = %s %s auth=%q", i, req.Method, req.URL, req.Header.Get("Authorization"))
		}
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		if s, ok := readSnapshot(); ok {
			if s.ConfigRevision != standbyRevision {
				t.Fatal("refresh changed config revision")
			}
			for _, endpoint := range s.Endpoints {
				if endpoint.Capabilities != nil && endpoint.Capabilities.Images {
					t.Fatal("refresh changed endpoint advertisement")
				}
			}
			if len(s.Providers) > 0 && len(s.Providers[0].Models) > 0 {
				c := s.Providers[0].Models[0].Capabilities
				if c != nil && c.Images && c.ImageUpstream != nil && *c.ImageUpstream && c.RefreshedAt != nil {
					break
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("verified image evidence missing from control snapshot")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Repeated activation is idempotent and never starts a second refresh.
	if status, _ := f.request(http.MethodPost, f.controlAddr, "/api/v3/core/activate", fmt.Sprintf(`{"operation_id":%q}`, await), f.control, f.identityHeader()); status != 202 {
		t.Fatalf("idempotent activation status=%d", status)
	}
	time.Sleep(30 * time.Millisecond)
	if rt.callCount() != 2 {
		t.Fatalf("repeated activation sent %d requests", rt.callCount())
	}
}

func TestIdlePostDoesNotCancelActiveLongRequest(t *testing.T) {
	f := startLifecycleCore(t, lifecycleCoreOptions{})
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	f.rt.set(func(req *http.Request, n int) (*http.Response, error) {
		once.Do(func() { close(started) })
		select {
		case <-release:
			return hotResponse(200, hotOK), nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})
	finished := make(chan error, 1)
	go func() {
		resp, err := postChatWithClient(&http.Client{Timeout: 10 * time.Second}, f.dataAddr, string(f.data))
		if err != nil {
			finished <- err
			return
		}
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if err == nil && resp.StatusCode != 200 {
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		finished <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("request never reached the upstream")
	}
	f.clock.Advance(31 * time.Second)
	if status, raw := f.stopIfIdle(operationID('f')); status != 409 || !bytes.Contains(raw, []byte("core_not_idle")) {
		t.Fatalf("long request was scheduled for exit: %d %s", status, raw)
	}
	close(release)
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("long request did not complete: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("long request was cancelled")
	}
	if entries, err := os.ReadDir(filepath.Join(f.state, "maintenance")); err == nil && len(entries) != 0 {
		t.Fatalf("cancelled request produced an automatic receipt: %v", entries)
	}
}

func executableSHA256ForTest(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestManualShutdownHasNoAutomaticReceipt(t *testing.T) {
	receipts := make(chan lifecycle.ExitReceipt, 1)
	f := startLifecycleCore(t, lifecycleCoreOptions{receipt: func(state string, receipt lifecycle.ExitReceipt) error {
		receipts <- receipt
		return writeMaintenanceReceipt(state, receipt)
	}})
	status, raw := f.request(http.MethodPost, f.controlAddr, "/api/v3/core/shutdown", "", f.control, f.identityHeader())
	if status != 202 {
		t.Fatalf("manual shutdown: %d %s", status, raw)
	}
	select {
	case code := <-f.done:
		if code != ExitSuccess {
			t.Fatalf("manual exit=%d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("manual shutdown did not complete")
	}
	select {
	case receipt := <-receipts:
		t.Fatalf("manual shutdown wrote an automatic receipt: %+v", receipt)
	default:
	}
	if entries, err := os.ReadDir(filepath.Join(f.state, "maintenance")); err == nil && len(entries) != 0 {
		t.Fatalf("manual shutdown left maintenance receipts: %v", entries)
	}
}

func TestManualShutdownOperationReceiptIsNotAutomaticProof(t *testing.T) {
	f := startLifecycleCore(t, lifecycleCoreOptions{})
	operation := operationID('b')
	status, raw := f.request(http.MethodPost, f.controlAddr, "/api/v3/core/shutdown", "", f.control, f.identityHeader())
	if status != 202 {
		t.Fatalf("manual shutdown without ownership: %d %s", status, raw)
	}
	select {
	case code := <-f.done:
		if code != ExitSuccess {
			t.Fatalf("manual exit=%d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("manual shutdown did not complete")
	}

	f = startLifecycleCore(t, lifecycleCoreOptions{})
	req, err := http.NewRequest(http.MethodPost, "http://"+f.controlAddr+"/api/v3/core/shutdown", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+string(f.control))
	req.Header.Set("X-ModelRouter-Core-Identity", f.identityHeader())
	req.Header.Set("X-ModelRouter-Operation-ID", operation)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 202 {
		t.Fatalf("owned manual shutdown: %d", resp.StatusCode)
	}
	select {
	case code := <-f.done:
		if code != ExitSuccess {
			t.Fatalf("owned manual exit=%d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("owned manual shutdown did not complete")
	}
	raw, err = os.ReadFile(filepath.Join(f.state, "maintenance", operation+".json"))
	if err != nil {
		if entries, derr := os.ReadDir(filepath.Join(f.state, "maintenance")); derr == nil {
			t.Logf("maintenance entries: %v", entries)
		} else {
			t.Logf("maintenance dir: %v", derr)
		}
		t.Fatal(err)
	}
	var receipt lifecycle.ExitReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Mode != lifecycle.ExitModeManualStop || receipt.OperationID.String() != operation || !receipt.Clean {
		t.Fatalf("manual ownership receipt: %+v", receipt)
	}
	if receipt.Mode == lifecycle.ExitModeMaintenance {
		t.Fatal("manual receipt can authorize an automatic resume")
	}
}

func TestServeAwaitActivationFlagIsBounded(t *testing.T) {
	var stdout, stderr bytes.Buffer
	env := cliEnv{ctx: context.Background(), stdout: &stdout, stderr: &stderr}
	for _, args := range [][]string{
		{"--await-activation", "not-an-operation-id"},
		{"--await-activation", strings.ToUpper(operationID('a'))},
		{"--await-activation", operationID('a'), "extra"},
	} {
		if code := env.runServe(args); code != ExitInput {
			t.Fatalf("serve %v exit=%d, want %d", args, code, ExitInput)
		}
	}

	// An explicitly supplied empty value is invalid and must be distinguished
	// from an omitted flag. Both flag syntaxes are covered without starting a
	// process: path resolution would otherwise hit the missing fixture config.
	root := t.TempDir()
	env.deps.defaultPaths = func() (platform.Paths, error) {
		return platform.Paths{ConfigPath: filepath.Join(root, "missing.toml"), StateDir: filepath.Join(root, "state")}, nil
	}
	for _, args := range [][]string{
		{"--await-activation="},
		{"--await-activation", ""},
	} {
		stderr.Reset()
		if code := env.runServe(args); code != ExitInput {
			t.Fatalf("serve %v exit=%d, want %d", args, code, ExitInput)
		}
		if !strings.Contains(stderr.String(), "await-activation requires") {
			t.Fatalf("serve %v did not reject the explicit empty value: %q", args, stderr.String())
		}
	}

	// Omitting the flag preserves the normal serve path.
	stderr.Reset()
	if code := env.runServe(nil); code != ExitInput {
		t.Fatalf("normal serve with missing config exit=%d", code)
	}
	if !strings.Contains(stderr.String(), "does not exist") {
		t.Fatalf("normal serve path was not preserved: %q", stderr.String())
	}
}

func TestAutoIdleDecisionWinsManualRaceAndKeepsAutomaticProof(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	f := startLifecycleCore(t, lifecycleCoreOptions{afterIdleStop: func() {
		close(entered)
		<-release
	}})
	f.clock.Advance(31 * time.Second)
	operation := operationID('d')
	autoStatus := make(chan int, 1)
	autoBody := make(chan []byte, 1)
	go func() {
		status, raw := f.stopIfIdle(operation)
		autoStatus <- status
		autoBody <- raw
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("idle decision did not reach the deterministic barrier")
	}

	manualOperation := operationID('e')
	req, err := http.NewRequest(http.MethodPost, "http://"+f.controlAddr+"/api/v3/core/shutdown", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+string(f.control))
	req.Header.Set("X-ModelRouter-Core-Identity", f.identityHeader())
	req.Header.Set("X-ModelRouter-Operation-ID", manualOperation)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 202 {
		close(release)
		t.Fatalf("manual shutdown during idle publication: %d", resp.StatusCode)
	}
	close(release)
	if status := <-autoStatus; status != 202 {
		t.Fatalf("committed idle decision response=%d %s", status, <-autoBody)
	}
	select {
	case code := <-f.done:
		if code != ExitSuccess {
			t.Fatalf("automatic exit=%d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("automatic exit did not complete")
	}
	raw, err := os.ReadFile(filepath.Join(f.state, "maintenance", operation+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var receipt lifecycle.ExitReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Mode != lifecycle.ExitModeMaintenance || receipt.OperationID.String() != operation {
		t.Fatalf("Gate winner receipt was replaced by manual mode: %+v", receipt)
	}
	if _, err := os.Stat(filepath.Join(f.state, "maintenance", manualOperation+".json")); !os.IsNotExist(err) {
		t.Fatalf("manual operation wrote a competing receipt: %v", err)
	}
}

func TestManualDrainDecisionWinsAndRefusesLaterIdleStop(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	f := startLifecycleCore(t, lifecycleCoreOptions{afterDrainDecision: func() {
		close(entered)
		<-release
	}})
	manualOperation := operationID('f')
	manualStatus := make(chan int, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, "http://"+f.controlAddr+"/api/v3/core/shutdown", nil)
		if err != nil {
			manualStatus <- 0
			return
		}
		req.Header.Set("Authorization", "Bearer "+string(f.control))
		req.Header.Set("X-ModelRouter-Core-Identity", f.identityHeader())
		req.Header.Set("X-ModelRouter-Operation-ID", manualOperation)
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			manualStatus <- 0
			return
		}
		resp.Body.Close()
		manualStatus <- resp.StatusCode
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("manual drain decision did not reach the deterministic barrier")
	}
	autoOperation := operationID('1')
	if status, raw := f.stopIfIdle(autoOperation); status != 409 || !bytes.Contains(raw, []byte("core_stop_not_current")) {
		close(release)
		t.Fatalf("manual winner did not refuse the later idle stop: %d %s", status, raw)
	}
	close(release)
	if status := <-manualStatus; status != 202 {
		t.Fatalf("manual drain response=%d", status)
	}
	select {
	case code := <-f.done:
		if code != ExitSuccess {
			t.Fatalf("manual exit=%d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("manual exit did not complete")
	}
	raw, err := os.ReadFile(filepath.Join(f.state, "maintenance", manualOperation+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var receipt lifecycle.ExitReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Mode != lifecycle.ExitModeManualStop || receipt.OperationID.String() != manualOperation {
		t.Fatalf("manual winner receipt: %+v", receipt)
	}
	if _, err := os.Stat(filepath.Join(f.state, "maintenance", autoOperation+".json")); !os.IsNotExist(err) {
		t.Fatalf("losing idle operation wrote a receipt: %v", err)
	}
}

// A completed startup refresh reaches an instance max link's live
// advertisement and per-provider capability row without changing the
// configuration revision or rewriting router.json.
func TestImageRefreshUpdatesInstanceAdvertisementWithoutRevisionChange(t *testing.T) {
	t.Setenv("HOT_CLI_A", "synthetic-image-key-a")
	preset := "deepseek"
	doc := credentials.RouterDocument{
		Version: credentials.RouterVersionInstances,
		Models:  []credentials.RouterModel{{ID: "large", ContextLimit: 1000, OutputLimit: 200}},
		Providers: []credentials.RouterProvider{{
			ID: "a", Name: "A", Preset: &preset, Protocol: protocol.OpenAIChat,
			Auth:   credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "HOT_CLI_A"},
			Models: []credentials.RouterProviderModel{{Model: "large", Upstream: "deepseek-flash", Spec: &credentials.RouterInstanceSpec{ContextLimit: 1000, OutputLimit: 200, Tools: true}}},
		}},
		Links:   []credentials.RouterLink{{ID: "chat", Models: []string{"large"}, Model: "large", SpecMode: routepolicy.SpecModeMax, Route: []routepolicy.Card{{Provider: "a", Model: "large"}}, Attempts: 1}},
		Retired: credentials.RouterRetired{Providers: []string{}},
	}
	rt := &recordingTransport{}
	rt.set(func(*http.Request, int) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"deepseek-flash","vision":true}]}`))}, nil
	})
	await := lifecycle.OperationID(operationID('c'))
	f := startLifecycleCore(t, lifecycleCoreOptions{await: await, imageTransport: rt, prepare: func(cfg config.Loaded, state string) {
		if _, err := credentials.WriteRouter(filepath.Join(state, "router.json"), doc); err != nil {
			t.Fatal(err)
		}
	}})
	before, err := os.ReadFile(filepath.Join(f.state, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	var standbyRevision string
	readSnapshot := func() (control.Snapshot, bool) {
		status, raw := f.request(http.MethodGet, f.controlAddr, "/api/v3/snapshot", "", f.control, "")
		var s control.Snapshot
		ok := status == 200 && json.Unmarshal(raw, &s) == nil
		return s, ok
	}
	for deadline := time.Now().Add(5 * time.Second); standbyRevision == ""; {
		if s, ok := readSnapshot(); ok {
			standbyRevision = s.ConfigRevision
		}
		if time.Now().After(deadline) {
			t.Fatal("standby snapshot not published")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status, raw := f.request(http.MethodPost, f.controlAddr, "/api/v3/core/activate", fmt.Sprintf(`{"operation_id":%q}`, await), f.control, f.identityHeader()); status != 202 {
		t.Fatalf("activation: %d %s", status, raw)
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		s, ok := readSnapshot()
		if ok && s.ConfigRevision != standbyRevision {
			t.Fatalf("refresh changed config revision: %s -> %s", standbyRevision, s.ConfigRevision)
		}
		if ok && len(s.Endpoints) == 1 && s.Endpoints[0].Capabilities != nil && s.Endpoints[0].Capabilities.Images &&
			len(s.Providers) == 1 && len(s.Providers[0].Models) == 1 && s.Providers[0].Models[0].Capabilities != nil &&
			s.Providers[0].Models[0].Capabilities.Images && s.Providers[0].Models[0].Capabilities.ImageUpstream != nil &&
			*s.Providers[0].Models[0].Capabilities.ImageUpstream && s.Providers[0].Models[0].Capabilities.RefreshedAt != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("verified evidence did not reach the instance advertisement: %+v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
	after, err := os.ReadFile(filepath.Join(f.state, "router.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("refresh rewrote router.json: %v", err)
	}
}
