//go:build routertest

package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/session"
	"sluice/internal/store"
)

// publicationTransport is an owned in-process upstream: it captures every
// assembled body and blocks the first call until released. No public network or
// provider is used.
type publicationTransport struct {
	mu          sync.Mutex
	bodies      []string
	first       atomic.Bool
	entered     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

func (p *publicationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	raw := ""
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		raw = string(body)
	}
	p.mu.Lock()
	p.bodies = append(p.bodies, raw)
	p.mu.Unlock()
	if p.first.CompareAndSwap(false, true) {
		close(p.entered)
		<-p.release
	}
	return hotResponse(200, hotOK), nil
}

func (p *publicationTransport) body(i int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bodies[i]
}

func (p *publicationTransport) unblock() {
	p.releaseOnce.Do(func() { close(p.release) })
}

// publicationCatalog exposes three key-free templates so a fixture can build one
// view with accounts {a,b} and another with accounts {a,c}: a switch to "c" is
// only valid after the second view is published.
func publicationCatalog(aWire, cWire string) []catalog.Template {
	mk := func(id, name, host, wire string) catalog.Template {
		return catalog.Template{ID: id, Name: name, BaseURL: "https://" + host + ".example.invalid/v1", WireModel: wire, ReasoningField: "reasoning", Limit: config.DeclarationLimit}
	}
	return []catalog.Template{
		mk("tpa", "Alpha", "a", aWire),
		mk("tpb", "Bravo", "b", "model-b"),
		mk("tpc", "Charlie", "c", cWire),
	}
}

func publicationAccounts(ids ...string) credentials.AccountFile {
	accounts := make([]credentials.Account, 0, len(ids))
	for _, id := range ids {
		accounts = append(accounts, credentials.Account{ID: id, Provider: "tp" + id, Auth: credentials.AccountAuth{Type: credentials.AuthTypeEnv, Env: "HOT_" + strings.ToUpper(id)}})
	}
	return credentials.AccountFile{Version: 1, Accounts: accounts, Retired: []string{}}
}

type publicationFixture struct {
	cfg          config.Loaded
	st           *store.Store
	q            *store.CompletionQueue
	runtime      *session.Runtime
	d            *Dispatcher
	p            *SnapshotProducer
	h            *dataHandler
	transport    *publicationTransport
	viewOld      *configured.View
	viewNew      *configured.View
	accountsPath string
}

func newPublicationFixture(t *testing.T) *publicationFixture {
	t.Helper()
	root := t.TempDir()
	cfg := hotConfig(t)
	accountsPath := filepath.Join(root, "accounts.json")
	viewOld, err := buildView(cfg, publicationCatalog("model-a", "model-c"), publicationAccounts("a", "b"), accountsPath)
	if err != nil {
		t.Fatal(err)
	}
	viewNew, err := buildView(cfg, publicationCatalog("model-a-next", "model-c"), publicationAccounts("a", "c"), accountsPath)
	if err != nil {
		t.Fatal(err)
	}
	if viewOld.Revision() == viewNew.Revision() {
		t.Fatal("fixture did not advance the view revision")
	}
	st, err := openFixtureStore(t, filepath.Join(root, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = q.Shutdown(ctx)
		_ = q.Shutdown(context.Background())
		_ = st.Close()
	})
	runtime := session.NewRuntime(viewOld)
	var ids atomic.Int64
	transport := &publicationTransport{entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(transport.unblock)
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("s"), 32), runtime, seams{
		roundTrip:         transport,
		newRequestID:      func() (string, error) { return fmt.Sprintf("%032x", ids.Add(1)), nil },
		resolveCredential: func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := newRoutingSnapshotProducer(cfg, filepath.Join(root, "config.toml"), st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	h := &dataHandler{runtime: runtime, hostPort: cfg.Server.DataAddr, token: testDataTokenSentinel, dispatcher: d, limiter: gateway.NewLimiter(gateway.MaxConcurrentRequests)}
	return &publicationFixture{cfg: cfg, st: st, q: q, runtime: runtime, d: d, p: p, h: h, transport: transport, viewOld: viewOld, viewNew: viewNew, accountsPath: accountsPath}
}

func publicationRequest(sessionID string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/v1/chat/completions", bytes.NewReader(hotBody))
	r.RequestURI = "/v1/chat/completions"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+testDataTokenSentinel)
	r.Header.Set("X-Session-Id", sessionID)
	return r
}

func publicationSelection(s control.Snapshot, endpoint string) control.SelectionSummary {
	for _, selection := range s.Selections {
		if selection.Endpoint == endpoint {
			return selection
		}
	}
	return control.SelectionSummary{}
}

func publicationViewForRevision(t *testing.T, revision string, views ...*configured.View) *configured.View {
	t.Helper()
	for _, view := range views {
		if view.Revision() == revision {
			return view
		}
	}
	t.Fatalf("no captured view matches revision %q", revision)
	return nil
}

// TestRuntimeSinglePublicationAllConsumers proves one publication is observed
// by three actual consumers that share the same Runtime: the data-handler HTTP
// edge dispatcher (an in-flight request through the real edge, stalled in an
// owned upstream transport), the snapshot producer's real bounded generation,
// and the router decision persisted in SQLite. It also deterministically wedges
// the snapshot capture under the decision read lock, then interleaves a
// publication and a switch to a provider only the new view has, proving the
// captured (view, selection) pair can never mix an old view with a new
// selection. The publication hook exists only under the routertest build.
func TestRuntimeSinglePublicationAllConsumers(t *testing.T) {
	f := newPublicationFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	now := time.Now().UTC()

	var captureOnce sync.Once
	captureEntered := make(chan struct{})
	captureRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseCapture := func() { releaseOnce.Do(func() { close(captureRelease) }) }
	defer releaseCapture()
	f.p.ready = func() bool {
		captureOnce.Do(func() {
			close(captureEntered)
			<-captureRelease
		})
		return true
	}

	// Consumer 1: an actual data-handler HTTP request, stalled upstream.
	done1 := make(chan struct{})
	go func() {
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, publicationRequest("publication-session-1"))
		close(done1)
	}()
	select {
	case <-f.transport.entered:
	case <-ctx.Done():
		t.Fatal("in-flight request never reached the upstream")
	}
	inFlight, err := f.st.LoadTurnRequest(ctx, fmt.Sprintf("%032x", 1))
	if err != nil || inFlight.ConfigRevision != f.viewOld.Revision() || inFlight.UpstreamModel != "model-a" || !strings.Contains(f.transport.body(0), `"model":"model-a"`) {
		t.Fatalf("in-flight router decision not frozen on the old view: %+v body=%s err=%v", inFlight, f.transport.body(0), err)
	}

	// Consumer 2: start the snapshot capture and wedge it on its decision read.
	type captureResult struct {
		snapshot control.Snapshot
		err      error
	}
	captureDone := make(chan captureResult, 1)
	go func() {
		snapshot, err := f.p.readRoutingSnapshotCandidate(ctx, now)
		captureDone <- captureResult{snapshot: snapshot, err: err}
	}()
	select {
	case <-captureEntered:
	case <-ctx.Done():
		t.Fatal("snapshot capture never started")
	}

	// A switch to the provider only the new view has must return while the
	// snapshot capture holds the decision read lock. Start the switch before a
	// pending publication so Go's writer-preference cannot queue it behind the
	// writer; that ordering would test scheduler timing, not reader-reader
	// progress.
	switchDone := make(chan error, 1)
	go func() {
		_, err := f.d.router.Pin(ctx, "deepseek", "c", "")
		switchDone <- err
	}()
	var switchErr error
	select {
	case switchErr = <-switchDone:
	case <-ctx.Done():
		t.Fatal("switch did not return during the capture barrier")
	}

	// One publication cannot replace the view while the capture holds the read
	// lock, so an old-view snapshot can never pair with a new selection.
	publishDone := make(chan struct{})
	go func() {
		f.runtime.PublishForTest(f.viewNew)
		close(publishDone)
	}()
	select {
	case <-publishDone:
		t.Fatal("publication completed while the snapshot capture held the decision read lock")
	case <-time.After(100 * time.Millisecond):
	}
	if f.runtime.Load() != f.viewOld {
		t.Fatal("view changed during the capture barrier")
	}

	releaseCapture()
	captured := <-captureDone
	if captured.err != nil {
		t.Fatalf("snapshot capture: %v", captured.err)
	}
	capturedView := publicationViewForRevision(t, captured.snapshot.ConfigRevision, f.viewOld, f.viewNew)
	if err := validateRoutingSnapshotMetadata(*f.p.loaded, capturedView, f.p.configPath, captured.snapshot); err != nil {
		t.Fatalf("snapshot captured an old view with a new selection: revision=%s current=%s err=%v", captured.snapshot.ConfigRevision, captured.snapshot.Selections[0].Current, err)
	}

	select {
	case <-publishDone:
	case <-ctx.Done():
		t.Fatal("publication did not complete after the capture released")
	}
	if f.runtime.Load() != f.viewNew {
		t.Fatal("published view is not the runtime authority")
	}
	if switchErr != nil {
		// The switch was correctly rejected against the old view; it must now
		// succeed against the published view.
		if _, err := f.d.router.Pin(ctx, "deepseek", "c", ""); err != nil {
			t.Fatalf("switch against the published view: %v", err)
		}
	}

	// Consumer 2 continued: the real bounded generation/validation observes it.
	if err := f.p.generateRoutingSnapshot(ctx, now.Add(time.Second)); err != nil {
		t.Fatalf("snapshot generation: %v", err)
	}
	snapshot, err := f.p.Latest(ctx)
	if err != nil || snapshot.ConfigRevision != f.viewNew.Revision() || snapshot.DataState != control.DataStateReady {
		t.Fatalf("snapshot consumer did not observe the publication: %+v err=%v", snapshot, err)
	}
	if selection := publicationSelection(snapshot, "deepseek"); selection.Current != "c" {
		t.Fatalf("snapshot selection did not track the publication: %+v", selection)
	}

	// Consumer 3: a post-publication HTTP request uses the new view.
	f.h.ServeHTTP(httptest.NewRecorder(), publicationRequest("publication-session-2"))
	after, err := f.st.LoadTurnRequest(ctx, fmt.Sprintf("%032x", 2))
	if err != nil || after.ConfigRevision != f.viewNew.Revision() || after.UpstreamModel != "model-c" || !strings.Contains(f.transport.body(1), `"model":"model-c"`) {
		t.Fatalf("post-publication decision did not use the new view: %+v body=%s err=%v", after, f.transport.body(1), err)
	}

	// The already-started request still uses its frozen old body.
	f.transport.unblock()
	select {
	case <-done1:
	case <-ctx.Done():
		t.Fatal("in-flight dispatch did not finish")
	}
	if !strings.Contains(f.transport.body(0), `"model":"model-a"`) {
		t.Fatalf("publication rewrote an in-flight request: %s", f.transport.body(0))
	}
}
