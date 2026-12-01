package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/opendesign"
	"sluice/internal/protocol"
	"sluice/internal/quota"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

const quotaAuthTestBase = "https://amr-link.open-design.ai/v1"

// quotaAuthWire is the offline OpenDesign control plane. It records every
// request so a test can prove the fixed origin, the absence of model calls and
// the network/lock ordering; it never dials a real host.
type quotaAuthWire struct {
	mu      sync.Mutex
	paths   []string
	denied  int
	control string

	deviceID string
	userCode string
	approved bool
	// forbidden makes both workspace reads reject the control key's scope, the
	// authoritative 403 case.
	forbidden bool

	workspaceGate    chan struct{}
	workspaceEntered chan struct{}
	walletGate       chan struct{}
	walletEntered    chan struct{}
	startGate        chan struct{}
	startEntered     chan struct{}
}

func newQuotaAuthWire() *quotaAuthWire {
	return &quotaAuthWire{
		control:          "CONTROL-KEY-SYNTHETIC",
		deviceID:         "device-synthetic-1",
		userCode:         "ABCD-EFGH",
		workspaceEntered: make(chan struct{}, 8),
		walletEntered:    make(chan struct{}, 8),
		startEntered:     make(chan struct{}, 1),
	}
}

func (w *quotaAuthWire) setApproved(approved bool) {
	w.mu.Lock()
	w.approved = approved
	w.mu.Unlock()
}

// blockWorkspace gates the workspace directory read, the poll network step.
func (w *quotaAuthWire) blockWorkspace() {
	w.mu.Lock()
	w.workspaceGate = make(chan struct{})
	w.mu.Unlock()
}

// blockWallet gates the wallet read of one quota query.
func (w *quotaAuthWire) blockWallet() {
	w.mu.Lock()
	w.walletGate = make(chan struct{})
	w.mu.Unlock()
}

func (w *quotaAuthWire) releaseWallet() {
	w.mu.Lock()
	gate := w.walletGate
	w.walletGate = nil
	w.mu.Unlock()
	if gate != nil {
		close(gate)
	}
}

func (w *quotaAuthWire) releaseWorkspace() {
	w.mu.Lock()
	gate := w.workspaceGate
	w.workspaceGate = nil
	w.mu.Unlock()
	if gate != nil {
		close(gate)
	}
}

// blockStart gates the anonymous device request.
func (w *quotaAuthWire) blockStart() {
	w.mu.Lock()
	w.startGate = make(chan struct{})
	w.mu.Unlock()
}

func (w *quotaAuthWire) releaseStart() {
	w.mu.Lock()
	gate := w.startGate
	w.startGate = nil
	w.mu.Unlock()
	if gate != nil {
		close(gate)
	}
}

func (w *quotaAuthWire) requests() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.paths...)
}

func (w *quotaAuthWire) deniedCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.denied
}

func (w *quotaAuthWire) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" || r.URL.Host != "amr-api.open-design.ai" || r.URL.RawQuery != "" || r.URL.User != nil {
		return nil, fmt.Errorf("undeclared control-plane destination")
	}
	if r.Header.Get("Cookie") != "" {
		return nil, fmt.Errorf("cookie sent to the control plane")
	}
	w.mu.Lock()
	w.paths = append(w.paths, r.Method+" "+r.URL.Path)
	startGate := w.startGate
	w.mu.Unlock()
	if startGate != nil && r.Method == http.MethodPost && r.URL.Path == "/api/v1/cli/device-authorizations" {
		w.startEntered <- struct{}{}
		<-startGate
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/cli/device-authorizations":
		return quotaAuthJSON(201, `{"deviceId":"`+w.deviceID+`","deviceSecret":"DEVICE-SECRET-SYNTHETIC","userCode":"`+w.userCode+`","activationUrl":"https://open-design.ai/cloud/cli/activate?deviceId=`+w.deviceID+`&userCode=`+w.userCode+`","pollIntervalSeconds":2,"expiresAt":"`+time.Now().Add(10*time.Minute).UTC().Format(time.RFC3339)+`"}`, r), nil
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/cli/device-authorizations/"+w.deviceID+"/token":
		w.mu.Lock()
		approved := w.approved
		w.mu.Unlock()
		if !approved {
			return quotaAuthJSON(200, `{"status":"pending"}`, r), nil
		}
		return quotaAuthJSON(200, `{"status":"approved","controlKey":"`+w.control+`"}`, r), nil
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workspaces/current":
		if r.Header.Get("Authorization") != "Bearer "+w.control {
			return quotaAuthJSON(401, `{"error":"unauthorized"}`, r), nil
		}
		w.mu.Lock()
		gate := w.workspaceGate
		w.mu.Unlock()
		if gate != nil {
			w.workspaceEntered <- struct{}{}
			<-gate
		}
		return quotaAuthJSON(200, `{"activeWorkspaceId":"ws-1","workspaceId":"ws-1","workspaceMemberId":"member-1","workspaceName":"Design team","userId":"user-1","name":"Ada Lovelace"}`, r), nil
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workspaces/ws-1/billing/preflight":
		w.mu.Lock()
		forbidden := w.forbidden
		w.mu.Unlock()
		if forbidden {
			return quotaAuthJSON(403, `{"error":"forbidden scope"}`, r), nil
		}
		if r.Header.Get("x-vela-workspace-id") != "ws-1" {
			return quotaAuthJSON(400, `{}`, r), nil
		}
		return quotaAuthJSON(200, `{"schemaVersion":1,"workspaceId":"ws-1","workspaceMemberId":"member-1","generatedAt":"2026-10-27T10:00:00Z","balanceUsd":"1.25","funding":"coding_plan","codingPlan":{"workspaceId":"ws-1","generatedAt":"2026-10-27T10:00:00Z","eligible":true,"tier":"pro","windows":[{"policyId":"p5h","durationSeconds":18000,"resetMode":"rolling","usedCredits":"9007199254740993","limitCredits":"10000000000000000","remainingCredits":"9990999999999999","resetsAt":"2026-10-27T15:00:00Z"}]}}`, r), nil
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workspaces/ws-1/wallet/balance":
		w.mu.Lock()
		forbidden := w.forbidden
		gate := w.walletGate
		w.mu.Unlock()
		if forbidden {
			return quotaAuthJSON(403, `{"error":"forbidden scope"}`, r), nil
		}
		if gate != nil {
			w.walletEntered <- struct{}{}
			<-gate
		}
		if r.Header.Get("x-vela-workspace-id") != "ws-1" {
			return quotaAuthJSON(400, `{}`, r), nil
		}
		return quotaAuthJSON(200, `{"workspaceId":"ws-1","workspaceMemberId":"member-1","balanceUsd":"0.00000001","billingScopeVersion":2,"updatedAt":"2026-10-27T10:00:00Z"}`, r), nil
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/billing/summary":
		return quotaAuthJSON(200, `{"membershipTier":"pro","subscriptionStatus":"active","availableActions":[]}`, r), nil
	}
	w.mu.Lock()
	w.denied++
	w.mu.Unlock()
	return nil, fmt.Errorf("undeclared OpenDesign request")
}

func quotaAuthJSON(status int, body string, r *http.Request) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

type quotaAuthFixture struct {
	path        string
	state       string
	runtime     *session.Runtime
	router      *session.Router
	legacy      *quota.Service
	api         control.ConfigurationAPI
	wrapped     control.ConfigurationAPI
	auth        control.QuotaAuthAPI
	switchRoute control.SelectionPinner
	handler     http.Handler
	manager     *opendesign.Manager
	coordinator *quotaCoordinator
	wire        *quotaAuthWire
	t           *testing.T

	clock  time.Time
	mu     sync.Mutex
	before func()
	// resolve is an optional test override for the router's local credential
	// preflight. It is read for every resolution and never called while a
	// routing or coordinator lock is held.
	resolve func(context.Context, credentials.Ref) (string, error)
}

// setResolve installs (or clears) the router credential preflight override.
func (f *quotaAuthFixture) setResolve(hook func(context.Context, credentials.Ref) (string, error)) {
	f.mu.Lock()
	f.resolve = hook
	f.mu.Unlock()
}

func (f *quotaAuthFixture) resolveCredential(ctx context.Context, ref credentials.Ref) (string, error) {
	f.mu.Lock()
	hook := f.resolve
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, ref)
	}
	return credentials.Resolve(ctx, ref)
}

func (f *quotaAuthFixture) advance(d time.Duration) {
	f.mu.Lock()
	f.clock = f.clock.Add(d)
	f.mu.Unlock()
}

func (f *quotaAuthFixture) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clock
}

func (f *quotaAuthFixture) setKey(name, value string) {
	f.t.Helper()
	f.t.Setenv(name, value)
}

// unsetKey removes the variable for the rest of the test, simulating a
// credential source that a user deleted.
func (f *quotaAuthFixture) unsetKey(name string) {
	f.t.Helper()
	previous, existed := os.LookupEnv(name)
	if err := os.Unsetenv(name); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		if existed {
			_ = os.Setenv(name, previous)
		}
	})
}

func (f *quotaAuthFixture) setBeforePut(hook func()) {
	f.mu.Lock()
	f.before = hook
	f.mu.Unlock()
}

func (f *quotaAuthFixture) revision() string { return f.runtime.Load().Revision() }

// newQuotaAuthFixture composes one real Runtime, Router, quota service, private
// manager and coordinator over an exclusive temporary state directory. The
// OpenDesign client's own RoundTripper is the package-level default, so the
// fixture swaps it only for the duration of the test and restores it.
func newQuotaAuthFixture(t *testing.T, mutate func(*credentials.RouterDocument)) *quotaAuthFixture {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data-home"))
	state := filepath.Join(home, "state")
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	doc := credentials.RouterDocument{
		Version: credentials.RouterVersionCurrent,
		Models:  []credentials.RouterModel{{ID: "large", ContextLimit: 1000, OutputLimit: 200}},
		Providers: []credentials.RouterProvider{{
			ID:       "od",
			Name:     "OpenDesign",
			BaseURL:  quotaAuthTestBase,
			Protocol: protocol.OpenAIChat,
			Auth:     credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "TASK5_OD_KEY"},
			Models:   []credentials.RouterProviderModel{{Model: "large", Upstream: "design/large"}},
		}},
		Links:   []credentials.RouterLink{{ID: "build", Models: []string{"large"}, Model: "large", Route: []routepolicy.Card{{Provider: "od"}}, Attempts: 2}},
		Retired: credentials.RouterRetired{Providers: []string{}},
	}
	if mutate != nil {
		mutate(&doc)
	}
	path := filepath.Join(state, "router.json")
	if _, err := credentials.WriteRouter(path, doc); err != nil {
		t.Fatal(err)
	}
	view, err := compileRouterDocument(cfg, path, catalog.Builtins(), doc, strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	runtime := session.NewRuntime(view)
	st, err := openFixtureStore(t, filepath.Join(state, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() {
		_ = q.Shutdown(context.Background())
		_ = st.Close()
	})
	t.Setenv("TASK5_OD_KEY", "INFERENCE-KEY-ORIGINAL")
	f := &quotaAuthFixture{
		path:    path,
		state:   state,
		runtime: runtime,
		wire:    newQuotaAuthWire(),
		t:       t,
		clock:   time.Date(2026, 10, 27, 10, 0, 0, 0, time.UTC),
	}
	previousTransport := http.DefaultTransport
	http.DefaultTransport = f.wire
	t.Cleanup(func() { http.DefaultTransport = previousTransport })

	hooks := routerMutationHooks(cfg, path, filepath.Join(home, "config.toml"), catalog.Builtins(), nil, func() *SnapshotProducer { return nil })
	hooks.validateCandidate = nil
	hooks.now = f.now
	hooks.resolveCredential = f.resolveCredential
	hooks.roundTrip = roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, context.Canceled })
	dispatcher, err := newRoutingDispatcher(cfg, st, q, []byte(strings.Repeat("s", 32)), runtime, hooks)
	if err != nil {
		t.Fatal(err)
	}
	f.router = dispatcher.router

	client := opendesign.NewClient()
	f.legacy = quota.New()
	manager, err := opendesign.NewManager(opendesign.ManagerDeps{
		Client:     client,
		StateDir:   state,
		Now:        f.now,
		Invalidate: f.legacy.Invalidate,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	f.manager = manager
	coordinator := newQuotaCoordinator(runtime, f.legacy, manager, client)
	f.coordinator = coordinator
	f.auth = coordinator.AuthAPI()
	f.switchRoute = coordinator.WrapSelection(switchForControl(f.router))
	f.api = configurationForControl(f.router, runtime, path, catalog.Builtins(), nil)
	original := f.api
	original.Put = func(ctx context.Context, in control.ConfigUpdate) (control.ConfigResult, error) {
		f.mu.Lock()
		hook := f.before
		f.mu.Unlock()
		if hook != nil {
			hook()
		}
		return f.api.Put(ctx, in)
	}
	f.wrapped = coordinator.WrapConfiguration(original)
	f.handler = control.NewConfigurationHandler(task6ControlSource{}, "control-token", "127.0.0.1:8788", coordinator.WrapSelection(switchForControl(f.router)), f.wrapped)
	f.handler = control.WithQuotaAuth(f.handler, f.auth)
	return f
}

func (f *quotaAuthFixture) update(mutate func(*credentials.RouterDocument)) control.ConfigUpdate {
	doc, err := credentials.ReadRouter(f.path)
	if err != nil {
		panic(err)
	}
	mutate(&doc)
	return control.ConfigUpdate{RouterVersion: 6, BaseRevision: f.revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}
}

func (f *quotaAuthFixture) put(t *testing.T, mutate func(*credentials.RouterDocument)) control.ConfigResult {
	t.Helper()
	result, err := f.wrapped.Put(context.Background(), f.update(mutate))
	if err != nil {
		t.Fatalf("config put: %v", err)
	}
	return result
}

func (f *quotaAuthFixture) status(t *testing.T) opendesign.AuthState {
	t.Helper()
	state, err := f.auth.Status(context.Background(), "od")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	return state
}

func (f *quotaAuthFixture) spec(t *testing.T) (p configured.ProviderSpec, revision string) {
	t.Helper()
	f.runtime.DecisionRW.RLock()
	defer f.runtime.DecisionRW.RUnlock()
	p, ok := f.runtime.Load().Graph().Provider("od")
	if !ok {
		t.Fatal("fixture provider missing")
	}
	return p, f.runtime.Load().Revision()
}

// begin creates one attempt and returns its public ID.
func (f *quotaAuthFixture) begin(t *testing.T) string {
	t.Helper()
	state, err := f.auth.Start(context.Background(), "od", f.revision())
	if err != nil || state.Attempt == nil {
		t.Fatalf("start=%+v err=%v", state, err)
	}
	return state.Attempt.ID
}

// awaiting drives one attempt to awaiting_binding.
func (f *quotaAuthFixture) awaiting(t *testing.T) string {
	t.Helper()
	f.wire.setApproved(true)
	attempt := f.begin(t)
	f.advance(3 * time.Second)
	state, err := f.auth.Poll(context.Background(), "od", attempt)
	if err != nil || state.Status != opendesign.AuthStatusAwaitingBinding {
		t.Fatalf("poll=%+v err=%v", state, err)
	}
	return attempt
}

// bind performs start + poll + confirm against the fake control plane.
func (f *quotaAuthFixture) bind(t *testing.T) opendesign.AuthState {
	t.Helper()
	attempt := f.awaiting(t)
	f.advance(time.Second)
	confirmed, err := f.auth.Confirm(context.Background(), "od", attempt, f.revision())
	if err != nil || confirmed.Status != opendesign.AuthStatusBound || confirmed.BindingRevision == "" {
		t.Fatalf("confirm=%+v err=%v", confirmed, err)
	}
	return confirmed
}

func quotaAuthCode(t *testing.T, err error) string {
	t.Helper()
	var cfg *control.ConfigError
	if errors.As(err, &cfg) && cfg != nil {
		return cfg.Code
	}
	var fixed *opendesign.Error
	if errors.As(err, &fixed) && fixed != nil {
		return fixed.Code
	}
	return ""
}

func quotaAuthDigest(value string) [32]byte { return sha256.Sum256([]byte(value)) }

// TestQuotaAuthRevision proves network work never holds the routing lock, the
// coordinator gate or a callback, and that a captured revision is revalidated
// before the response is trusted.
func TestQuotaAuthRevision(t *testing.T) {
	f := newQuotaAuthFixture(t, nil)
	ctx := context.Background()

	// A blocked device request leaves the routing lock and the commit gate free.
	f.wire.blockStart()
	type result struct {
		state opendesign.AuthState
		err   error
	}
	started := make(chan result, 1)
	go func() {
		state, err := f.auth.Start(ctx, "od", f.revision())
		started <- result{state, err}
	}()
	<-f.wire.startEntered
	if !f.runtime.DecisionRW.TryLock() {
		t.Fatal("device request holds the routing lock")
	}
	f.runtime.DecisionRW.Unlock()
	if f.runtime.MutationMu.TryLock() {
		f.runtime.MutationMu.Unlock()
	} else {
		t.Fatal("device request holds the router mutation lock")
	}
	f.put(t, func(doc *credentials.RouterDocument) { doc.Models[0].Name = "Renamed while authorizing" })
	f.wire.releaseStart()
	if got := <-started; quotaAuthCode(t, got.err) != "config_changed" || got.state.Status != "" {
		t.Fatalf("stale start=%+v err=%v", got.state, got.err)
	}

	// A poll blocked in the workspace read leaves both locks free and is never
	// trusted after the revision moved.
	f.wire.setApproved(true)
	attempt := f.begin(t)
	f.advance(3 * time.Second)
	f.wire.blockWorkspace()
	polled := make(chan result, 1)
	go func() {
		state, err := f.auth.Poll(ctx, "od", attempt)
		polled <- result{state, err}
	}()
	<-f.wire.workspaceEntered
	if !f.runtime.DecisionRW.TryLock() {
		t.Fatal("workspace read holds the routing lock")
	}
	f.runtime.DecisionRW.Unlock()
	f.put(t, func(doc *credentials.RouterDocument) { doc.Models[0].Name = "Renamed during poll" })
	f.wire.releaseWorkspace()
	if got := <-polled; quotaAuthCode(t, got.err) != "config_changed" {
		t.Fatalf("stale poll=%+v err=%v", got.state, got.err)
	}

	// The old attempt can no longer be confirmed at the new revision.
	_, err := f.auth.Confirm(ctx, "od", attempt, f.revision())
	if code := quotaAuthCode(t, err); code != "config_changed" {
		t.Fatalf("stale confirm err=%v", err)
	}
	if state := f.status(t); state.Status != opendesign.AuthStatusNone || state.BindingRevision != "" {
		t.Fatalf("stale attempt left state %+v", state)
	}
}

// TestQuotaAuthReferenceRotation keeps an unrelated revision from destroying a
// binding while the same reference name with new content makes it unusable.
func TestQuotaAuthReferenceRotation(t *testing.T) {
	f := newQuotaAuthFixture(t, nil)
	ctx := context.Background()
	bound := f.bind(t)
	bindingRevision := bound.BindingRevision
	original := f.revision()

	f.put(t, func(doc *credentials.RouterDocument) { doc.Models[0].Name = "Unrelated rename" })
	if f.revision() == original {
		t.Fatal("unrelated rename did not publish a new revision")
	}
	state := f.status(t)
	if state.Status != opendesign.AuthStatusBound || state.BindingRevision != bindingRevision {
		t.Fatalf("unrelated revision dropped the binding: %+v", state)
	}
	query := quotaForControl(f.runtime, newQuotaCoordinator(f.runtime, f.legacy, f.manager, opendesign.NewClient()).Query)
	got, err := query(ctx, "od", false)
	if err != nil || got.BindingRevision != bindingRevision || got.Status != "ready" {
		t.Fatalf("bound quota=%+v err=%v", got, err)
	}
	if len(got.Balances) != 1 || got.Balances[0].ExactDecimal != "0.00000001" || len(got.Windows) != 1 || got.Windows[0].UsedExact != "9007199254740993" {
		t.Fatalf("scoped quota projection=%+v", got)
	}
	if got.Windows[0].Used != nil {
		t.Fatal("unsafe exact count was converted to float64")
	}

	// Same env name, new content: the stored inference digest no longer matches.
	f.setKey("TASK5_OD_KEY", "INFERENCE-KEY-ROTATED")
	rotated, err := query(ctx, "od", true)
	if err != nil || rotated.Status != "auth_required" || rotated.BindingRevision != "" || len(rotated.Windows) != 0 || len(rotated.Balances) != 0 {
		t.Fatalf("rotated quota=%+v err=%v", rotated, err)
	}
	state = f.status(t)
	if state.Status == opendesign.AuthStatusBound || state.BindingRevision != "" {
		t.Fatalf("rotated reference still bound: %+v", state)
	}
	if _, err := f.manager.Binding(ctx, opendesign.Identity{Provider: "od", BaseURL: quotaAuthTestBase, InferenceDigest: quotaAuthDigest("INFERENCE-KEY-ROTATED")}); quotaAuthCode(t, err) != opendesign.CodeConfigChanged {
		t.Fatalf("rotated reference resolved a binding: %v", err)
	}
	// No external request was made for quota reads the binding could not scope.
	if denied := f.wire.deniedCount(); denied != 0 {
		t.Fatalf("undeclared control-plane requests: %d", denied)
	}
}

// TestQuotaAuthBindingChangeDuringRead discards a quota projection whose binding
// was removed while the billing read was still in flight.
func TestQuotaAuthBindingChangeDuringRead(t *testing.T) {
	f := newQuotaAuthFixture(t, nil)
	ctx := context.Background()
	bound := f.bind(t)
	query := quotaForControl(f.runtime, newQuotaCoordinator(f.runtime, f.legacy, f.manager, opendesign.NewClient()).Query)

	f.wire.blockWallet()
	type result struct {
		report quota.Report
		err    error
	}
	done := make(chan result, 1)
	go func() {
		report, err := query(ctx, "od", true)
		done <- result{report, err}
	}()
	<-f.wire.walletEntered
	// Remove commits while the read holds no coordinator, routing or manager lock.
	removed, err := f.auth.Remove(ctx, "od", bound.BindingRevision)
	if err != nil || removed.BindingRevision != "" {
		t.Fatalf("remove during read=%+v err=%v", removed, err)
	}
	f.wire.releaseWallet()
	got := <-done
	if got.err != nil || got.report.Status != "auth_required" || got.report.BindingRevision != "" || len(got.report.Balances) != 0 || len(got.report.Windows) != 0 {
		t.Fatalf("in-flight binding change leaked a projection: %+v %v", got.report, got.err)
	}
}

// TestQuotaAuthWorkspaceForbiddenReauthorization proves a workspace-wide 403 is
// authoritative for the whole account: the previously ready windows and wallet
// are cleared, no other side is used as a fallback, and the cached good report
// cannot be revived by a later network failure.
func TestQuotaAuthWorkspaceForbiddenReauthorization(t *testing.T) {
	f := newQuotaAuthFixture(t, nil)
	ctx := context.Background()
	f.bind(t)
	query := quotaForControl(f.runtime, f.coordinator.Query)
	read := func(refresh bool) quota.Report {
		report, err := query(ctx, "od", refresh)
		if err != nil {
			t.Fatalf("quota query refresh=%v: %v", refresh, err)
		}
		return report
	}

	ready := read(false)
	if ready.Status != "ready" || len(ready.Windows) == 0 || len(ready.Balances) != 1 {
		t.Fatalf("initial report=%+v", ready)
	}

	f.wire.mu.Lock()
	f.wire.forbidden = true
	f.wire.mu.Unlock()
	t.Cleanup(func() {
		f.wire.mu.Lock()
		f.wire.forbidden = false
		f.wire.mu.Unlock()
	})

	// A manual refresh bypasses the cache and reaches the rejected scope.
	f.advance(6 * time.Second)
	f.legacy.Invalidate("od")
	forbidden := read(true)
	if forbidden.Status != "auth_required" || forbidden.ErrorCode != "forbidden" {
		t.Fatalf("403 report=%+v", forbidden)
	}
	// The whole-account rejection clears every displayable value; only the
	// still-current binding revision may remain (the account needs re-login, the
	// record itself is intact).
	if len(forbidden.Windows) != 0 || len(forbidden.Balances) != 0 || forbidden.Plan != nil || forbidden.UpdatedAt != nil {
		t.Fatalf("403 retained displayable data: %+v", forbidden)
	}

	// A cached read must not resurrect the previous good projection.
	if cached := read(false); cached.Status != "auth_required" || len(cached.Windows) != 0 || len(cached.Balances) != 0 {
		t.Fatalf("cache revived rejected data: %+v", cached)
	}

	// Relogin with a fresh binding permits reading again.
	f.wire.mu.Lock()
	f.wire.forbidden = false
	f.wire.mu.Unlock()
	f.advance(time.Minute)
	rebound := f.bind(t)
	if rebound.BindingRevision == "" || rebound.BindingRevision == ready.BindingRevision {
		t.Fatalf("rebind=%+v", rebound)
	}
	f.advance(time.Minute)
	after := read(true)
	if after.Status != "ready" || after.BindingRevision != rebound.BindingRevision || len(after.Windows) == 0 || len(after.Balances) != 1 {
		t.Fatalf("rebound report=%+v", after)
	}
}

// TestQuotaAuthProviderReuse proves a deleted provider never revives its disk
// binding, including after a fresh process reads the same state directory.
func TestQuotaAuthProviderReuse(t *testing.T) {
	f := newQuotaAuthFixture(t, nil)
	f.bind(t)
	f.put(t, func(doc *credentials.RouterDocument) {
		doc.Providers = doc.Providers[:0]
		doc.Links[0].Route = []routepolicy.Card{}
	})
	if _, err := f.auth.Status(context.Background(), "od"); quotaAuthCode(t, err) != "provider_not_found" {
		t.Fatalf("deleted provider still authorizable: %v", err)
	}
	raw, readErr := os.ReadFile(filepath.Join(f.state, "quota-accounts.json"))
	if readErr != nil || strings.Contains(string(raw), "CONTROL-KEY-SYNTHETIC") || strings.Contains(string(raw), `"provider":"od"`) {
		t.Fatalf("binding document survived delete: %v %s", readErr, raw)
	}
	// The config contract retires deleted IDs, so an identical re-add is refused.
	_, err := f.wrapped.Put(context.Background(), f.update(func(doc *credentials.RouterDocument) {
		doc.Providers = append(doc.Providers, credentials.RouterProvider{
			ID:       "od",
			Name:     "OpenDesign",
			BaseURL:  quotaAuthTestBase,
			Protocol: protocol.OpenAIChat,
			Auth:     credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "TASK5_OD_KEY"},
			Models:   []credentials.RouterProviderModel{{Model: "large", Upstream: "design/large"}},
		})
		doc.Links[0].Providers = []string{"od"}
	}))
	var cfgErr *control.ConfigError
	if !errors.As(err, &cfgErr) || !strings.Contains(cfgErr.Reason, "retired") {
		t.Fatalf("re-add of a retired id err=%v", err)
	}
	// Even a fresh manager over the same state cannot recover the binding.
	restart, err := opendesign.NewManager(opendesign.ManagerDeps{Client: opendesign.NewClient(), StateDir: f.state, Now: f.now})
	if err != nil {
		t.Fatal(err)
	}
	defer restart.Close()
	if _, err := restart.Binding(context.Background(), opendesign.Identity{Provider: "od", BaseURL: quotaAuthTestBase, InferenceDigest: quotaAuthDigest("INFERENCE-KEY-ORIGINAL")}); quotaAuthCode(t, err) != opendesign.CodeNotFound {
		t.Fatalf("restart recovered a deleted binding: %v", err)
	}
}

// TestQuotaAuthCommitRace serializes confirmation, removal and configuration
// commits without serializing network work, and recovers a lost Confirm answer
// by reading Status with the same revision.
func TestQuotaAuthCommitRace(t *testing.T) {
	f := newQuotaAuthFixture(t, nil)
	ctx := context.Background()
	attempt := f.awaiting(t)

	// Hold the commit gate inside an unrelated configuration commit and prove
	// Confirm, Remove and SwitchModel wait while Status does not.
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.setBeforePut(func() {
		once.Do(func() {
			close(entered)
			<-release
		})
	})
	putDone := make(chan error, 1)
	go func() {
		_, err := f.wrapped.Put(ctx, f.update(func(doc *credentials.RouterDocument) {
			doc.Providers[0].Name = "Renamed"
			doc.Models[0].Name = "Renamed model"
		}))
		putDone <- err
	}()
	<-entered

	if state, err := f.auth.Status(ctx, "od"); err != nil || state.Status != opendesign.AuthStatusAwaitingBinding {
		t.Fatalf("status blocked by the commit gate: %+v %v", state, err)
	}
	type result struct {
		state opendesign.AuthState
		err   error
	}
	confirmDone := make(chan result, 1)
	go func() {
		state, err := f.auth.Confirm(ctx, "od", attempt, f.revision())
		confirmDone <- result{state, err}
	}()
	select {
	case got := <-confirmDone:
		t.Fatalf("confirm escaped the commit gate: %+v %v", got.state, got.err)
	case <-time.After(50 * time.Millisecond):
	}
	removeDone := make(chan result, 1)
	go func() {
		state, err := f.auth.Remove(ctx, "od", strings.Repeat("f", 32))
		removeDone <- result{state, err}
	}()
	switchDone := make(chan result, 1)
	go func() {
		_, err := f.wrapped.SwitchModel(ctx, "build", "large")
		switchDone <- result{err: err}
	}()
	select {
	case got := <-removeDone:
		t.Fatalf("remove escaped the commit gate: %+v %v", got.state, got.err)
	case got := <-switchDone:
		t.Fatalf("switch escaped the commit gate: %v", got.err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-putDone; err != nil {
		t.Fatal(err)
	}
	if got := <-confirmDone; quotaAuthCode(t, got.err) != "config_changed" {
		t.Fatalf("confirm of a revision-changed attempt=%+v err=%v", got.state, got.err)
	}
	<-removeDone
	<-switchDone
	f.setBeforePut(nil)

	// A lost Confirm response is recovered by Status at the same revision.
	f.advance(time.Second)
	bound := f.bind(t)
	recovered := f.status(t)
	if recovered.Status != opendesign.AuthStatusBound || recovered.BindingRevision != bound.BindingRevision {
		t.Fatalf("lost response not recovered: %+v", recovered)
	}

	// A canceled confirmation never replaces the existing binding.
	next := f.awaiting(t)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if state, err := f.auth.Confirm(canceled, "od", next, f.revision()); err == nil && state.BindingRevision != bound.BindingRevision {
		t.Fatalf("canceled confirm changed the binding: %+v", state)
	}
	if state := f.status(t); state.BindingRevision != bound.BindingRevision {
		t.Fatalf("canceled confirm replaced the binding: %+v", state)
	}
}

// TestQuotaAuthUnavailableStore keeps a corrupt/unsafe binding document from
// disabling inference configuration or the legacy quota readers.
func TestQuotaAuthUnavailableStore(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed func(t *testing.T, path string)
	}{
		{"corrupt", func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte(`{"version":1,"bindings":[`), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"insecure", func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte(`{"version":1,"bindings":[]}`), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0644); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			state := filepath.Join(dir, "quota")
			if err := os.Mkdir(state, 0700); err != nil {
				t.Fatal(err)
			}
			tc.seed(t, filepath.Join(state, "quota-accounts.json"))
			manager, err := opendesign.NewManager(opendesign.ManagerDeps{Client: opendesign.NewClient(), StateDir: state})
			if err == nil {
				manager.Close()
				t.Fatal("unsafe document accepted")
			}

			// Startup keeps inference: the Core composes without the feature.
			f := newQuotaAuthFixture(t, nil)
			coordinator := newQuotaCoordinator(f.runtime, quota.New(), nil, nil)
			api := coordinator.AuthAPI()
			if _, err := api.Status(context.Background(), "od"); quotaAuthCode(t, err) != "quota_auth_unavailable" {
				t.Fatalf("disabled status err=%v", err)
			}
			spec, revision := f.spec(t)
			report := coordinator.Query(context.Background(), spec, revision, false)
			if report.Status != "unavailable" || report.ErrorCode != "quota_auth_unavailable" || len(report.Windows) != 0 || len(report.Balances) != 0 {
				t.Fatalf("disabled quota=%+v", report)
			}
			wrapped := coordinator.WrapConfiguration(f.api)
			before := f.revision()
			result, err := wrapped.Put(context.Background(), f.update(func(doc *credentials.RouterDocument) { doc.Models[0].Name = "Still editable" }))
			if err != nil || result.Revision == before {
				t.Fatalf("configuration unavailable without the feature: %v %+v", err, result)
			}
			legacy := quota.New()
			if got := legacy.Get(context.Background(), spec, revision, false); got.Vendor != "opendesign" && got.Status == "" {
				t.Fatalf("legacy reader path changed: %+v", got)
			}
			if calls := f.wire.requests(); len(calls) != 0 {
				t.Fatalf("disabled feature reached the network: %v", calls)
			}
		})
	}
}

// TestQuotaAuthDegradedConfigurationCoordination proves configuration and
// selection coordination stay active when the private binding document is
// unreadable. A real binding remains on disk, so an uncoordinated delete or
// identity change could revive it after the file is repaired or the Core
// restarts. Those writes are refused with the fixed invalidation failure, the
// inference document and the unsafe bytes stay untouched, unrelated edits keep
// working, and a repaired store still owns exactly the provider it did before.
func TestQuotaAuthDegradedConfigurationCoordination(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed func(t *testing.T, path string, intact []byte)
	}{
		{"insecure", func(t *testing.T, path string, intact []byte) {
			if err := os.WriteFile(path, intact, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"corrupt", func(t *testing.T, path string, _ []byte) {
			if err := os.WriteFile(path, []byte(`{"version":1,"bindings":[`), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQuotaAuthFixture(t, nil)
			ctx := context.Background()
			bound := f.bind(t)
			path := filepath.Join(f.state, "quota-accounts.json")
			intact, err := os.ReadFile(path)
			if err != nil || !bytes.Contains(intact, []byte(`"provider":"od"`)) {
				t.Fatalf("fixture binding missing: %v %s", err, intact)
			}
			tc.seed(t, path, intact)
			unsafe, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := opendesign.NewManager(opendesign.ManagerDeps{Client: opendesign.NewClient(), StateDir: f.state, Now: f.now}); err == nil {
				t.Fatal("unsafe document accepted")
			}

			// Degraded composition: the feature is unavailable, inference and
			// configuration are not.
			coordinator := newQuotaCoordinator(f.runtime, f.legacy, nil, nil)
			if _, err := coordinator.AuthAPI().Status(ctx, "od"); quotaAuthCode(t, err) != codeQuotaAuthUnavailable {
				t.Fatalf("degraded status err=%v", err)
			}
			spec, revision := f.spec(t)
			if report := coordinator.Query(ctx, spec, revision, false); report.Status != "unavailable" || report.ErrorCode != codeQuotaAuthUnavailable {
				t.Fatalf("degraded quota=%+v", report)
			}
			wrapped := coordinator.WrapConfiguration(f.api)

			// An unrelated rename keeps working.
			before := f.revision()
			result, err := wrapped.Put(ctx, f.update(func(doc *credentials.RouterDocument) {
				doc.Models[0].Name = "Still editable"
				doc.Providers[0].Name = "Still renamed"
			}))
			if err != nil || result.Revision == before {
				t.Fatalf("unrelated edit unavailable without the manager: %v %+v", err, result)
			}
			kept := result.Revision

			// The base-revision guard still runs before the degraded invalidation
			// check, so a stale write is a conflict rather than a false 503 and it
			// cannot touch the document either.
			stale := f.update(func(doc *credentials.RouterDocument) { doc.Models[0].Name = "stale" })
			stale.BaseRevision = strings.Repeat("0", 64)
			if _, err := wrapped.Put(ctx, stale); quotaAuthCode(t, err) != "config_revision_conflict" {
				t.Fatalf("stale write bypassed the revision guard: %v", err)
			}
			if f.revision() != kept {
				t.Fatal("stale write changed the published revision")
			}

			// Deleting the provider, moving its identity or reusing the official
			// base as a new provider all need a persistent invalidation that cannot
			// be written, so they are refused and nothing changes.
			for name, mutate := range map[string]func(*credentials.RouterDocument){
				"delete": func(doc *credentials.RouterDocument) {
					doc.Providers = doc.Providers[:0]
					doc.Links[0].Providers = []string{}
				},
				"base change": func(doc *credentials.RouterDocument) {
					doc.Providers[0].BaseURL = quotaAuthTestBase + "/"
				},
				"credential source change": func(doc *credentials.RouterDocument) {
					doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "TASK5_OD_OTHER_KEY"}
				},
				"reuse as new provider": func(doc *credentials.RouterDocument) {
					reused := doc.Providers[0]
					reused.ID = "od2"
					reused.Name = "OpenDesign reused"
					doc.Providers = append(doc.Providers, reused)
					doc.Links[0].Providers = append(doc.Links[0].Providers, "od2")
				},
			} {
				_, err := wrapped.Put(ctx, f.update(mutate))
				if code := quotaAuthCode(t, err); code != codeQuotaInvalFailed {
					t.Fatalf("%s was accepted without a persistent invalidation: %v", name, err)
				}
				doc, readErr := credentials.ReadRouter(f.path)
				if readErr != nil || len(doc.Providers) != 1 || doc.Providers[0].ID != "od" || f.revision() != kept {
					t.Fatalf("%s changed the inference document: %v %+v", name, readErr, doc.Providers)
				}
				after, readErr := os.ReadFile(path)
				if readErr != nil || !bytes.Equal(after, unsafe) {
					t.Fatalf("%s repaired or rewrote the unsafe document: %v %s", name, readErr, after)
				}
			}

			// Selection coordination is still installed while degraded; it is the
			// same gate as the configuration commit.
			selected := make(chan error, 1)
			selectRoute := coordinator.WrapSelection(switchForControl(f.router))
			if selectRoute == nil {
				t.Fatal("selection wrapper disappeared with the manager")
			}
			coordinator.gate.Lock()
			go func() { _, err := selectRoute.Pin(ctx, "build", "od", ""); selected <- err }()
			select {
			case err := <-selected:
				coordinator.gate.Unlock()
				t.Fatalf("selection escaped the degraded commit gate: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			coordinator.gate.Unlock()
			select {
			case <-selected:
			case <-time.After(3 * time.Second):
				t.Fatal("selection never completed")
			}

			// Repairing the document and restarting must not re-attribute a stale
			// record: the provider was never deleted and never re-added, so the
			// surviving binding still belongs to it.
			if err := os.WriteFile(path, intact, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o600); err != nil {
				t.Fatal(err)
			}
			restart, err := opendesign.NewManager(opendesign.ManagerDeps{Client: opendesign.NewClient(), StateDir: f.state, Now: f.now})
			if err != nil {
				t.Fatal(err)
			}
			defer restart.Close()
			binding, err := restart.Binding(ctx, opendesign.Identity{Provider: "od", BaseURL: quotaAuthTestBase, InferenceDigest: quotaAuthDigest("INFERENCE-KEY-ORIGINAL")})
			if err != nil || binding.Revision != bound.BindingRevision {
				t.Fatalf("repaired restart lost the original binding: %+v %v", binding, err)
			}
			if doc, readErr := credentials.ReadRouter(f.path); readErr != nil || len(doc.Providers) != 1 || strings.Join(doc.Retired.Providers, ",") != "" {
				t.Fatalf("repair could re-attribute a deleted provider: %v %+v", readErr, doc)
			}
		})
	}
}

// TestQuotaAuthConfigInvalidation proves the conservative ordering: identity
// changes persist invalidation first, and a later config failure keeps the
// inference configuration while requiring a new login.
func TestQuotaAuthConfigInvalidation(t *testing.T) {
	f := newQuotaAuthFixture(t, nil)
	ctx := context.Background()
	bound := f.bind(t)

	// An unrelated provider field change keeps the binding.
	f.put(t, func(doc *credentials.RouterDocument) { doc.Providers[0].CacheTTLSeconds = intPtr(120) })
	if state := f.status(t); state.BindingRevision != bound.BindingRevision {
		t.Fatalf("unrelated change dropped the binding: %+v", state)
	}

	// A new API key is an identity change: invalidate before the document commit.
	f.put(t, func(doc *credentials.RouterDocument) {
		doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "ROTATED-API-KEY"}
	})
	if state := f.status(t); state.Status != opendesign.AuthStatusNone || state.BindingRevision != "" {
		t.Fatalf("api key change kept the binding: %+v", state)
	}

	// Failed invalidation rejects the identity change and keeps the document.
	f2 := newQuotaAuthFixture(t, nil)
	f2.bind(t)
	f2.manager.Close()
	_, err := f2.wrapped.Put(ctx, f2.update(func(doc *credentials.RouterDocument) { doc.Providers[0].BaseURL = quotaAuthTestBase + "/" }))
	if code := quotaAuthCode(t, err); code != codeQuotaInvalFailed {
		t.Fatalf("failed invalidation accepted the change: %v", err)
	}
	if doc, readErr := credentials.ReadRouter(f2.path); readErr != nil || doc.Providers[0].BaseURL != quotaAuthTestBase {
		t.Fatalf("config changed after a failed invalidation: %v %+v", readErr, doc.Providers)
	}

	// Committed invalidation plus a failing config commit keeps the inference
	// configuration but requires a new login, with a fixed warning.
	f3 := newQuotaAuthFixture(t, nil)
	f3.bind(t)
	bad := f3.update(func(doc *credentials.RouterDocument) {
		doc.Providers[0].BaseURL = quotaAuthTestBase + "/"
		doc.Models[0].ContextLimit = 0
	})
	_, err = f3.wrapped.Put(ctx, bad)
	var cfg *control.ConfigError
	if !errors.As(err, &cfg) || cfg.Reason != quotaBindingInvalidated {
		t.Fatalf("missing fixed invalidation warning: %v", err)
	}
	if doc, readErr := credentials.ReadRouter(f3.path); readErr != nil || doc.Providers[0].BaseURL != quotaAuthTestBase {
		t.Fatalf("failed commit changed inference configuration: %v %+v", readErr, doc.Providers)
	}
	if state := f3.status(t); state.Status != opendesign.AuthStatusNone {
		t.Fatalf("binding survived a committed invalidation: %+v", state)
	}
	spec, revision := f3.spec(t)
	if report := f3.legacy.Get(ctx, spec, revision, false); report.Status == "ready" {
		t.Fatalf("quota survived a committed invalidation: %+v", report)
	}
	// A stale base revision is refused before any binding is invalidated.
	f4 := newQuotaAuthFixture(t, nil)
	kept := f4.bind(t)
	stale := f4.update(func(doc *credentials.RouterDocument) { doc.Providers[0].BaseURL = quotaAuthTestBase + "/" })
	stale.BaseRevision = strings.Repeat("0", 64)
	_, err = f4.wrapped.Put(ctx, stale)
	var staleErr *control.ConfigError
	if !errors.As(err, &staleErr) || staleErr.Code != "config_revision_conflict" {
		t.Fatalf("stale revision err=%v", err)
	}
	if state := f4.status(t); state.BindingRevision != kept.BindingRevision {
		t.Fatalf("stale revision dropped a usable binding: %+v", state)
	}
}

func intPtr(value int) *int { return &value }

// TestQuotaAuthRotationDuringBlockedIO rotates the content behind the same
// env reference while a poll or billing read is blocked. The router revision is
// unchanged, so only a fresh credential resolution can reject the older account
// result; neither path may surface it.
func TestQuotaAuthRotationDuringBlockedIO(t *testing.T) {
	f := newQuotaAuthFixture(t, nil)
	ctx := context.Background()

	// Poll: the token is approved, the workspace read is blocked, and the
	// inference reference rotates underneath it.
	f.wire.setApproved(true)
	attempt := f.begin(t)
	f.advance(3 * time.Second)
	f.wire.blockWorkspace()
	type authResult struct {
		state opendesign.AuthState
		err   error
	}
	polled := make(chan authResult, 1)
	go func() {
		state, err := f.auth.Poll(ctx, "od", attempt)
		polled <- authResult{state, err}
	}()
	<-f.wire.workspaceEntered
	revisionDuringPoll := f.revision()
	f.setKey("TASK5_OD_KEY", "INFERENCE-KEY-ROTATED")
	f.wire.releaseWorkspace()
	got := <-polled
	if code := quotaAuthCode(t, got.err); code != "config_changed" {
		t.Fatalf("rotated poll accepted: %+v err=%v", got.state, got.err)
	}
	if got.state.Attempt != nil || got.state.AccountLabel != "" || got.state.WorkspaceLabel != "" {
		t.Fatalf("rotated poll leaked an account projection: %+v", got.state)
	}
	if current := f.revision(); current != revisionDuringPoll {
		t.Fatalf("rotation published a revision: %s != %s", current, revisionDuringPoll)
	}
	if state := f.status(t); state.BindingRevision != "" || state.Attempt != nil || state.AccountLabel != "" || state.WorkspaceLabel != "" {
		t.Fatalf("rotated reference reported a usable state: %+v", state)
	}

	// Restore the original content and bind again, then rotate during billing.
	f.setKey("TASK5_OD_KEY", "INFERENCE-KEY-ORIGINAL")
	f.advance(3 * time.Second)
	f.bind(t)
	query := quotaForControl(f.runtime, f.coordinator.Query)
	f.wire.blockWallet()
	type reportResult struct {
		report quota.Report
		err    error
	}
	read := make(chan reportResult, 1)
	go func() {
		report, err := query(ctx, "od", true)
		read <- reportResult{report, err}
	}()
	<-f.wire.walletEntered
	f.setKey("TASK5_OD_KEY", "INFERENCE-KEY-ROTATED-AGAIN")
	f.wire.releaseWallet()
	result := <-read
	if result.err != nil || result.report.Status != "auth_required" || result.report.BindingRevision != "" || len(result.report.Windows) != 0 || len(result.report.Balances) != 0 {
		t.Fatalf("rotated billing leaked a projection: %+v %v", result.report, result.err)
	}
	if strings.Contains(fmt.Sprintf("%+v", result.report), "CONTROL-KEY-SYNTHETIC") {
		t.Fatal("quota report exposed the control key")
	}
	if state := f.status(t); state.BindingRevision != "" || state.Status == opendesign.AuthStatusBound || state.AccountLabel != "" || state.WorkspaceLabel != "" {
		t.Fatalf("rotation left a usable binding: %+v", state)
	}
}

// TestQuotaAuthLocalTeardown proves cancellation and local removal stay possible
// after an unrelated configuration publication, after the inference reference is
// rotated, and after it disappears entirely. Neither path may delete a newer
// attempt or a newer binding.
func TestQuotaAuthLocalTeardown(t *testing.T) {
	f := newQuotaAuthFixture(t, nil)
	ctx := context.Background()

	// An unrelated publication changes the configuration revision.
	attempt := f.begin(t)
	f.put(t, func(doc *credentials.RouterDocument) { doc.Models[0].Name = "Unrelated rename" })
	if state, err := f.auth.Cancel(ctx, "od", attempt); err != nil {
		t.Fatalf("cancel after unrelated revision: %v", err)
	} else if state.Status != opendesign.AuthStatusNone {
		t.Fatalf("cancel state after unrelated revision: %+v", state)
	}

	// The exact attempt is still selectable while the reference is rotated.
	rotatedAttempt := f.begin(t)
	f.setKey("TASK5_OD_KEY", "INFERENCE-KEY-ROTATED")
	if _, err := f.auth.Cancel(ctx, "od", rotatedAttempt); err != nil {
		t.Fatalf("cancel with a rotated reference: %v", err)
	}

	// A missing source is equally irrelevant for local teardown.
	missingAttempt := func() string {
		f.setKey("TASK5_OD_KEY", "INFERENCE-KEY-ORIGINAL")
		return f.begin(t)
	}()
	f.unsetKey("TASK5_OD_KEY")
	if _, err := f.auth.Cancel(ctx, "od", missingAttempt); err != nil {
		t.Fatalf("cancel with a missing reference: %v", err)
	}
	if state, err := f.auth.Status(ctx, "od"); err != nil || state.Status != opendesign.AuthStatusError || state.ErrorCode != "auth_required" {
		t.Fatalf("status with a missing reference: %+v %v", state, err)
	}

	// Remove works with a missing reference, and refuses a stale revision.
	f.setKey("TASK5_OD_KEY", "INFERENCE-KEY-ORIGINAL")
	f.advance(time.Second)
	bound := f.bind(t)
	f.unsetKey("TASK5_OD_KEY")
	f.put(t, func(doc *credentials.RouterDocument) { doc.Models[0].Name = "Another rename" })
	removed, err := f.auth.Remove(ctx, "od", bound.BindingRevision)
	if err != nil || removed.Status != opendesign.AuthStatusNone || removed.BindingRevision != "" {
		t.Fatalf("remove without a resolvable reference: %+v %v", removed, err)
	}
	if _, err := f.auth.Remove(ctx, "od", bound.BindingRevision); quotaAuthCode(t, err) != opendesign.CodeNotFound {
		t.Fatalf("second remove err=%v", err)
	}

	// Cancel after a newer attempt replaced the named one, and remove of a
	// stale revision, never touch the current record.
	f.setKey("TASK5_OD_KEY", "INFERENCE-KEY-ORIGINAL")
	stale := f.begin(t)
	newer := f.begin(t)
	if stale == newer {
		t.Fatal("replacement reused the attempt id")
	}
	if _, err := f.auth.Cancel(ctx, "od", stale); quotaAuthCode(t, err) != "authorization_expired" {
		t.Fatalf("stale cancel err=%v", err)
	}
	if state, err := f.auth.Status(ctx, "od"); err != nil || state.Attempt == nil || state.Attempt.ID != newer {
		t.Fatalf("stale cancel touched the newer attempt: %+v %v", state, err)
	}
	f.advance(time.Second)
	first := f.bind(t)
	f.advance(time.Second)
	second := f.bind(t)
	if first.BindingRevision == second.BindingRevision {
		t.Fatal("rebind reused the binding revision")
	}
	if _, err := f.auth.Remove(ctx, "od", first.BindingRevision); quotaAuthCode(t, err) != "config_changed" {
		t.Fatalf("stale remove err=%v", err)
	}
	if state := f.status(t); state.BindingRevision != second.BindingRevision {
		t.Fatalf("stale remove deleted the newer binding: %+v", state)
	}
}

// revalidationBarrier holds the second (post-response) credential read of one
// operation open, so a publication or deletion can be placed exactly between the
// local resolution and the final publication guard.
func (f *quotaAuthFixture) revalidationBarrier(t *testing.T) (entered chan struct{}, release chan struct{}) {
	t.Helper()
	entered, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.coordinator.revalidateResolve = func(ctx context.Context, ref credentials.Ref) (string, error) {
		once.Do(func() {
			close(entered)
			<-release
		})
		return credentials.Resolve(ctx, ref)
	}
	t.Cleanup(func() { f.coordinator.revalidateResolve = nil })
	return entered, release
}

// assertNoRoutingLock proves the blocked revalidation read holds neither the
// routing decision lock nor the router mutation lock, so the publication below
// can commit while the operation is in flight.
func (f *quotaAuthFixture) assertNoRoutingLock(t *testing.T) {
	t.Helper()
	if !f.runtime.DecisionRW.TryLock() {
		t.Fatal("revalidation holds the routing lock")
	}
	f.runtime.DecisionRW.Unlock()
	if f.runtime.MutationMu.TryLock() {
		f.runtime.MutationMu.Unlock()
	} else {
		t.Fatal("revalidation holds the router mutation lock")
	}
}

// TestQuotaAuthRevalidationPublication places a configuration publication or a
// provider deletion between the local credential read and the final publication
// guard of Status, Start, Poll and Confirm. The captured response describes a
// provider that no longer exists at that revision, so it must be refused with
// 409 config_changed rather than returned. That includes the credential-change
// and resolution-error paths: a "safe" cleared state that still echoes the
// captured revision is itself stale.
func TestQuotaAuthRevalidationPublication(t *testing.T) {
	const rename = "Published during revalidation"
	publish := func(t *testing.T, f *quotaAuthFixture) func() {
		return func() { f.put(t, func(doc *credentials.RouterDocument) { doc.Models[0].Name = rename }) }
	}
	deleteProvider := func(t *testing.T, f *quotaAuthFixture) func() {
		return func() {
			f.put(t, func(doc *credentials.RouterDocument) {
				doc.Providers = doc.Providers[:0]
				doc.Links[0].Route = []routepolicy.Card{}
			})
		}
	}

	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, f *quotaAuthFixture) string // returns the attempt id
		call    func(f *quotaAuthFixture, attempt string) (opendesign.AuthState, error)
		change  func(t *testing.T, f *quotaAuthFixture) func()
	}{
		{
			name:    "status rejects a publication during revalidation",
			prepare: func(t *testing.T, f *quotaAuthFixture) string { f.bind(t); return "" },
			call: func(f *quotaAuthFixture, _ string) (opendesign.AuthState, error) {
				return f.auth.Status(context.Background(), "od")
			},
			change: publish,
		},
		{
			name: "status rejects a rotation published during revalidation",
			prepare: func(t *testing.T, f *quotaAuthFixture) string {
				f.bind(t)
				return ""
			},
			call: func(f *quotaAuthFixture, _ string) (opendesign.AuthState, error) {
				return f.auth.Status(context.Background(), "od")
			},
			change: func(t *testing.T, f *quotaAuthFixture) func() {
				return func() {
					f.setKey("TASK5_OD_KEY", "INFERENCE-KEY-ROTATED")
					f.put(t, func(doc *credentials.RouterDocument) { doc.Models[0].Name = rename })
				}
			},
		},
		{
			// A resolution error after a publication takes the same final
			// guard: the cleared state may not echo the captured revision.
			name: "status rejects a missing source published during revalidation",
			prepare: func(t *testing.T, f *quotaAuthFixture) string {
				f.bind(t)
				return ""
			},
			call: func(f *quotaAuthFixture, _ string) (opendesign.AuthState, error) {
				return f.auth.Status(context.Background(), "od")
			},
			change: func(t *testing.T, f *quotaAuthFixture) func() {
				return func() {
					f.unsetKey("TASK5_OD_KEY")
					f.put(t, func(doc *credentials.RouterDocument) { doc.Models[0].Name = rename })
				}
			},
		},
		{
			name:    "start rejects a publication during revalidation",
			prepare: func(t *testing.T, f *quotaAuthFixture) string { return "" },
			call: func(f *quotaAuthFixture, _ string) (opendesign.AuthState, error) {
				return f.auth.Start(context.Background(), "od", f.revision())
			},
			change: publish,
		},
		{
			name:    "poll rejects a publication during revalidation",
			prepare: func(t *testing.T, f *quotaAuthFixture) string { return f.awaiting(t) },
			call: func(f *quotaAuthFixture, attempt string) (opendesign.AuthState, error) {
				return f.auth.Poll(context.Background(), "od", attempt)
			},
			change: publish,
		},
		{
			name:    "poll rejects a deletion during revalidation",
			prepare: func(t *testing.T, f *quotaAuthFixture) string { return f.awaiting(t) },
			call: func(f *quotaAuthFixture, attempt string) (opendesign.AuthState, error) {
				return f.auth.Poll(context.Background(), "od", attempt)
			},
			change: deleteProvider,
		},
		{
			name:    "confirm rejects an ungated publication during revalidation",
			prepare: func(t *testing.T, f *quotaAuthFixture) string { return f.awaiting(t) },
			call: func(f *quotaAuthFixture, attempt string) (opendesign.AuthState, error) {
				return f.auth.Confirm(context.Background(), "od", attempt, f.revision())
			},
			change: func(t *testing.T, f *quotaAuthFixture) func() {
				return func() {
					// Bypass the coordinator gate, as a future ungated writer
					// would, so the revision moves inside this operation.
					if _, err := f.api.Put(context.Background(), f.update(func(doc *credentials.RouterDocument) {
						doc.Models[0].Name = rename
					})); err != nil {
						t.Fatalf("ungated publication: %v", err)
					}
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQuotaAuthFixture(t, nil)
			attempt := tc.prepare(t, f)
			entered, release := f.revalidationBarrier(t)

			type result struct {
				state opendesign.AuthState
				err   error
			}
			done := make(chan result, 1)
			go func() {
				state, err := tc.call(f, attempt)
				done <- result{state, err}
			}()
			<-entered
			f.assertNoRoutingLock(t)
			// The provider moves while the operation only holds a captured
			// identity, so its response is already obsolete.
			tc.change(t, f)()

			select {
			case got := <-done:
				close(release)
				t.Fatalf("revalidation returned before the publication completed: %+v %v", got.state, got.err)
			default:
			}
			close(release)
			got := <-done
			if code := quotaAuthCode(t, got.err); code != "config_changed" {
				t.Fatalf("obsolete revalidation result=%+v err=%v (code %q)", got.state, got.err, code)
			}
			if got.state.Status == opendesign.AuthStatusBound || got.state.BindingRevision != "" || got.state.Attempt != nil {
				t.Fatalf("obsolete revalidation leaked a usable state: %+v", got.state)
			}
		})
	}
}

// quotaAuthGroupDocument adds a second official provider so a manual pin can
// leave the plan order and publish a new configuration revision.
func quotaAuthGroupDocument(doc *credentials.RouterDocument) {
	doc.Version = credentials.RouterVersionCurrent
	doc.Providers = append(doc.Providers, credentials.RouterProvider{
		ID:       "alt",
		Name:     "OpenDesign Alt",
		BaseURL:  quotaAuthTestBase,
		Protocol: protocol.OpenAIChat,
		Auth:     credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "TASK5_OD_ALT_KEY"},
		Models:   []credentials.RouterProviderModel{{Model: "large", Upstream: "design/large"}},
	})
	doc.Links[0].Providers = nil
	doc.Links[0].Route = []routepolicy.Card{{Provider: "od"}, {Provider: "alt"}}
	doc.Links[0].Attempts = 2
}

// TestQuotaAuthSelectionBoundary proves the real control handler wiring covers
// the pin route with the coordinator gate: a concurrent configuration PUT waits
// for an in-flight pin preflight, then remains valid because a pin does not
// change the configuration revision or destroy the binding.
func TestQuotaAuthSelectionBoundary(t *testing.T) {
	f := newQuotaAuthFixture(t, quotaAuthGroupDocument)
	f.setKey("TASK5_OD_ALT_KEY", "INFERENCE-KEY-ALT")
	f.bind(t)
	bound := f.status(t)

	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.setResolve(func(ctx context.Context, ref credentials.Ref) (string, error) {
		if ref.Env == "TASK5_OD_ALT_KEY" {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		return credentials.Resolve(ctx, ref)
	})
	t.Cleanup(func() { f.setResolve(nil) })

	selectionDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		selectionDone <- task6ControlRequest(f.handler, "POST", "/api/v3/endpoints/build/selection", `{"provider":"alt"}`)
	}()
	<-entered

	stale := f.update(func(doc *credentials.RouterDocument) {
		doc.Links[0].Body = map[string]json.RawMessage{"inline_test": json.RawMessage(`true`)}
	})
	body, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	putDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		putDone <- task6ControlRequest(f.handler, "PUT", "/api/v3/config", string(body))
	}()
	select {
	case w := <-putDone:
		close(release)
		t.Fatalf("HTTP configuration PUT escaped the selection gate: %d %s", w.Code, w.Body.String())
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case w := <-selectionDone:
		if w.Code != 200 {
			t.Fatalf("selection: %d %s", w.Code, w.Body.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("selection did not finish")
	}
	select {
	case w := <-putDone:
		if w.Code != 200 {
			t.Fatalf("concurrent PUT after pin: %d %s", w.Code, w.Body.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("configuration PUT never returned")
	}
	if state := f.status(t); state.BindingRevision != bound.BindingRevision {
		t.Fatalf("concurrent HTTP PUT destroyed the binding: %+v", state)
	}
}

// publish a new configuration revision is serialized by the same coordinator
// gate as Confirm, Remove and configuration writes. A stale configuration PUT
// therefore observes the new revision and is refused with 409 before it can
// invalidate a usable binding, and no lock is held across an external call.
func TestQuotaAuthSelectionSerialization(t *testing.T) {
	f := newQuotaAuthFixture(t, quotaAuthGroupDocument)
	ctx := context.Background()
	f.setKey("TASK5_OD_ALT_KEY", "INFERENCE-KEY-ALT")
	bound := f.bind(t)
	if revision := f.revision(); revision == "" {
		t.Fatal("fixture has no revision")
	}

	// Gate the local credential preflight of the selection, which runs before
	// any routing mutation lock and outside the coordinator gate's work.
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.setResolve(func(ctx context.Context, ref credentials.Ref) (string, error) {
		if ref.Env == "TASK5_OD_ALT_KEY" {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		return credentials.Resolve(ctx, ref)
	})
	t.Cleanup(func() { f.setResolve(nil) })

	switched := make(chan error, 1)
	go func() {
		_, err := f.switchRoute.Pin(ctx, "build", "alt", "")
		switched <- err
	}()
	<-entered

	// The switch may not hold the routing lock or the mutation lock while its
	// local preflight runs.
	if !f.runtime.DecisionRW.TryLock() {
		close(release)
		t.Fatal("selection holds the routing lock during preflight")
	}
	f.runtime.DecisionRW.Unlock()
	if f.runtime.MutationMu.TryLock() {
		f.runtime.MutationMu.Unlock()
	} else {
		close(release)
		t.Fatal("selection holds the router mutation lock during preflight")
	}

	// A configuration write prepared before the pin must serialize with it, but
	// a pin does not change the configuration revision, so the write stays valid
	// and must not touch the binding.
	stale := f.update(func(doc *credentials.RouterDocument) {
		doc.Links[0].Body = map[string]json.RawMessage{"inline_test": json.RawMessage(`true`)}
	})
	putDone := make(chan error, 1)
	go func() {
		_, err := f.wrapped.Put(ctx, stale)
		putDone <- err
	}()
	select {
	case err := <-putDone:
		close(release)
		t.Fatalf("configuration PUT escaped the selection commit gate: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-switched; err != nil {
		t.Fatalf("selection: %v", err)
	}
	err := <-putDone
	if err != nil {
		t.Fatalf("concurrent configuration PUT after pin: %v", err)
	}
	if state, statusErr := f.auth.Status(ctx, "od"); statusErr != nil || state.BindingRevision != bound.BindingRevision {
		t.Fatalf("concurrent PUT destroyed the binding: %+v %v", state, statusErr)
	}
	if doc, readErr := credentials.ReadRouter(f.path); readErr != nil || doc.Providers[0].BaseURL != quotaAuthTestBase {
		t.Fatalf("concurrent PUT changed the inference document: %v %+v", readErr, doc.Providers)
	}
}

// TestQuotaAuthRemoveWireKeepsWarningsArray drives the real manager and
// coordinator through the control DELETE route. A successful removal has no
// warnings, and the public contract still requires warnings to be a JSON array;
// a nil internal slice must not reach the wire as null.
func TestQuotaAuthRemoveWireKeepsWarningsArray(t *testing.T) {
	f := newQuotaAuthFixture(t, nil)
	bound := f.bind(t)

	w := task6ControlRequest(f.handler, "DELETE", "/api/v3/providers/od/quota-auth", `{"binding_revision":"`+bound.BindingRevision+`"}`)
	if w.Code != 200 {
		t.Fatalf("remove status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"warnings":[]`) {
		t.Fatalf("remove body lost the warnings array: %s", w.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("remove body=%s err=%v", w.Body.String(), err)
	}
	var warnings []string
	if err := json.Unmarshal(body["warnings"], &warnings); err != nil || warnings == nil {
		t.Fatalf("warnings=%s err=%v", body["warnings"], err)
	}
	// The same projection shape holds for a read and for a nil callback state.
	status := task6ControlRequest(f.handler, "GET", "/api/v3/providers/od/quota-auth", "")
	if status.Code != 200 || !strings.Contains(status.Body.String(), `"warnings":[]`) {
		t.Fatalf("status body=%d %s", status.Code, status.Body.String())
	}
}

// TestQuotaAuthConfirmationRejectsMismatchedDigest proves the OpenDesign path
// binds the credential it actually resolved to the freeze's rejected account
// before it consults a binding or sends any vendor request.
func TestQuotaAuthConfirmationRejectsMismatchedDigest(t *testing.T) {
	f := newQuotaAuthFixture(t, nil)
	ctx := quota.WithExpectedCredentialDigest(context.Background(), credentials.CredentialDigest("a-different-inference-key"))
	view := f.runtime.Load()
	spec, ok := view.Graph().Provider("od")
	if !ok {
		t.Fatal("fixture provider missing")
	}
	report := f.coordinator.Query(ctx, spec, view.Revision(), true)
	if report.Status != "unavailable" || report.ErrorCode != "identity_mismatch" || len(report.Windows) != 0 || len(report.Balances) != 0 {
		t.Fatalf("mismatched OpenDesign confirmation = %+v", report)
	}
	if denied := f.wire.deniedCount(); denied != 0 {
		t.Fatalf("mismatched confirmation made %d vendor requests", denied)
	}
}
