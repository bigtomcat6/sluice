package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/config"
	"sluice/internal/memorywatch"
	"sluice/internal/platform"
	"sluice/internal/privacy"
	"sluice/internal/privacy/journal"
	"sluice/internal/session"
	"sluice/internal/store"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMemoryStatsCarryNoRequestContent(t *testing.T) {
	const sentinel = "SYNTHETIC_MEMORY_STATS_SENTINEL_2f7c"
	ctx := context.Background()
	rt, err := testPrivacyRuntime(ctx, t.TempDir()+"/state")
	if err != nil || rt == nil {
		t.Fatal("privacy runtime")
	}
	defer func() {
		if err := rt.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}()

	snap := rt.service.Inspect()
	settings := snap.Settings
	settings.Enabled, settings.Words = true, []string{sentinel}
	if _, err := rt.service.Update(ctx, privacy.UpdateRequest{BaseRevision: snap.Revision, Settings: settings}); err != nil {
		t.Fatalf("policy update: %v", err)
	}
	policy := rt.service.Freeze()
	meta := privacy.RequestMeta{
		RequestID:   "req-memory-stats",
		SessionHMAC: strings.Repeat("a", 64),
		LinkID:      "synthetic-link",
		ProviderID:  "synthetic-provider",
		PublicModel: "synthetic-model",
		StartedAt:   time.Now(),
	}
	body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"%s %s"}]}`, sentinel, strings.Repeat("q", 1<<20))
	prep, err := rt.service.Prepare(ctx, policy, meta, json.RawMessage(body))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	ticket := rt.journal.Begin(meta, policy)
	ticket.Prepared(prep)
	ticket.Dispatched()
	prep.Close()
	ticket.Finish(journal.Outcome{FinishedAt: time.Now(), DispatchAttempted: true})

	clock := time.Now()
	var clockMu sync.Mutex
	logs := &lockedBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			a.Key = "ts"
		}
		return a
	}}))
	watch := memorywatch.New(memorywatch.Deps{
		Logger:   logger,
		Now:      func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock },
		StateDir: t.TempDir() + "/logs-state",
		Sample:   coreMemoryStats(rt),
		Idle: func() memorywatch.IdleState {
			return memorywatch.IdleState{Ready: true, Active: 1, Epoch: 1}
		},
		Reclaim: func(context.Context, func() bool) error { return nil },
	})
	watch.Start(ctx)
	defer watch.StopAndWait()
	// First tick only establishes the cadence; advance the injected clock past
	// five minutes so the second tick emits one memory_stats line.
	time.Sleep(1200 * time.Millisecond)
	clockMu.Lock()
	clock = clock.Add(5 * time.Minute)
	clockMu.Unlock()

	deadline := time.Now().Add(4 * time.Second)
	var statsLine string
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(logs.String(), "\n") {
			var object map[string]any
			if json.Unmarshal([]byte(line), &object) == nil && object["msg"] == "memory_stats" {
				statsLine = line
				break
			}
		}
		if statsLine != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if statsLine == "" {
		t.Fatal("memory_stats line did not appear")
	}
	if strings.Contains(statsLine, sentinel) || strings.Contains(statsLine, meta.SessionHMAC) ||
		strings.Contains(statsLine, meta.RequestID) || strings.Contains(statsLine, meta.ProviderID) ||
		strings.Contains(statsLine, meta.PublicModel) || strings.Contains(statsLine, meta.LinkID) {
		t.Fatalf("memory_stats leaked request content: %s", statsLine)
	}
	var object map[string]any
	if err := json.Unmarshal([]byte(statsLine), &object); err != nil {
		t.Fatal(err)
	}
	for key, value := range object {
		if key == "msg" || key == "level" || key == "ts" || key == "time" {
			continue
		}
		if _, ok := value.(float64); !ok {
			t.Fatalf("memory_stats field %q is not numeric: %v", key, value)
		}
	}
	for _, key := range []string{"privacy_detail_records", "privacy_detail_bodies", "privacy_detail_bytes", "guard_model_loaded"} {
		if _, ok := object[key]; !ok {
			t.Fatalf("memory_stats missing %s: %s", key, statsLine)
		}
	}
	if records, _ := object["privacy_detail_records"].(float64); records < 1 {
		t.Fatalf("privacy detail records = %v", object["privacy_detail_records"])
	}
	if loaded, _ := object["guard_model_loaded"].(float64); loaded != 0 {
		t.Fatalf("guard_model_loaded = %v, want 0", object["guard_model_loaded"])
	}
}

type blockingMemoryWatcher struct {
	delay time.Duration
	once  sync.Once
}

func (w *blockingMemoryWatcher) Start(context.Context) {}
func (w *blockingMemoryWatcher) Stop()                 {}
func (w *blockingMemoryWatcher) StopAndWait() {
	w.once.Do(func() { time.Sleep(w.delay) })
}

func TestMemoryWatchCancelDoesNotDelayShutdownGrace(t *testing.T) {
	root := t.TempDir()
	configPath, stateDir := prepareTestRouterConfig(t, root)
	dataAddr, controlAddr := freeLoopbackPair(t)
	writeConfig(t, configPath, testConfigTOML(dataAddr, controlAddr))
	cfg, err := loadRoutingConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	rt := &recordingTransport{}
	started := make(chan struct{})
	unblocked := make(chan struct{})
	var startedOnce, unblockedOnce sync.Once
	rt.set(func(req *http.Request, _ int) (*http.Response, error) {
		startedOnce.Do(func() { close(started) })
		<-req.Context().Done()
		unblockedOnce.Do(func() { close(unblocked) })
		return nil, req.Context().Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	r := &serveRuntime{
		memoryWatch:          &blockingMemoryWatcher{delay: 300 * time.Millisecond},
		newPrivacyRuntime:    testPrivacyRuntime,
		loaded:               cfg,
		configPath:           configPath,
		stateDir:             stateDir,
		stdout:               io.Discard,
		stderr:               io.Discard,
		grace:                200 * time.Millisecond,
		now:                  time.Now,
		listen:               net.Listen,
		newRoutingDispatcher: offlineDispatcherFactory(rt),
	}
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	waitForHealth(t, dataAddr)
	chatDone := make(chan struct{})
	go func() {
		resp, err := postChat(dataAddr, testDataTokenSentinel)
		if err == nil {
			_ = resp.Body.Close()
		}
		close(chatDone)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("request never reached the upstream")
	}
	startedAt := time.Now()
	cancel()
	select {
	case <-unblocked:
		if elapsed := time.Since(startedAt); elapsed > 400*time.Millisecond {
			t.Fatalf("memory watch join delayed the shutdown grace: elapsed=%s", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("active request was not canceled at the grace deadline")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("serve did not shut down")
	}
	<-chatDone
}

type heldMemoryWatcher struct {
	stopped, joining, release chan struct{}
	stopOnce, joinOnce        sync.Once
}

func (*heldMemoryWatcher) Start(context.Context) {}
func (w *heldMemoryWatcher) Stop()               { w.stopOnce.Do(func() { close(w.stopped) }) }
func (w *heldMemoryWatcher) StopAndWait() {
	w.joinOnce.Do(func() { close(w.joining) })
	<-w.release
}

func TestMemoryWatchJoinDoesNotDelayDurableCompletions(t *testing.T) {
	configPath, stateDir := prepareTestRouterConfig(t, t.TempDir())
	dataAddr, controlAddr := freeLoopbackPair(t)
	writeConfig(t, configPath, testConfigTOML(dataAddr, controlAddr))
	cfg, err := loadRoutingConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	transport := &recordingTransport{}
	transport.set(jsonResponse(200, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	watch := &heldMemoryWatcher{stopped: make(chan struct{}), joining: make(chan struct{}), release: make(chan struct{})}
	watchReleased := sync.OnceFunc(func() { close(watch.release) })
	writeStarted, writeRelease := make(chan struct{}), make(chan struct{})
	writeReleased := sync.OnceFunc(func() { close(writeRelease) })
	privacyStarted := make(chan struct{})
	privacyTeardown := sync.OnceFunc(func() { close(privacyStarted) })
	queues := make(chan *store.CompletionQueue, 1)
	ctx, cancel := context.WithCancel(context.Background())
	r := &serveRuntime{
		memoryWatch:       watch,
		newPrivacyRuntime: testPrivacyRuntime,
		privacyControlObserve: func(event string, _ *http.Request) {
			if event == "runtime_close" {
				privacyTeardown()
			}
		},
		loaded:     cfg,
		configPath: configPath,
		stateDir:   stateDir,
		stdout:     io.Discard,
		stderr:     io.Discard,
		grace:      2 * time.Second,
		now:        time.Now,
		listen:     net.Listen,
		newRoutingDispatcher: func(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, secret []byte, runtime *session.Runtime) (*Dispatcher, error) {
			queues <- q
			return offlineDispatcherFactory(transport)(cfg, st, q, secret, runtime)
		},
	}
	done := make(chan int, 1)
	go func() { done <- r.run(ctx); close(done) }()
	t.Cleanup(func() { writeReleased(); watchReleased(); cancel(); <-done })
	await := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	client := newOwnedHTTPClient(5 * time.Second)
	defer client.CloseIdleConnections()
	waitForHealthWithClient(t, client, dataAddr)
	q := <-queues
	if err := q.EnqueueFinalizationOnce(strings.Repeat("a", 32), func(ctx context.Context) error {
		close(writeStarted)
		select {
		case <-writeRelease:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}); err != nil {
		t.Fatal(err)
	}
	await(writeStarted, "blocked completion writer")
	resp, err := postChatWithClient(client, dataAddr, testDataTokenSentinel)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || q.Activity().Pending != 2 {
		t.Fatalf("expected a completion queued behind the blocked writer: status=%d activity=%+v", resp.StatusCode, q.Activity())
	}
	client.CloseIdleConnections()
	cancel()
	await(watch.stopped, "watcher cancellation")

	// The queue drain must start independently while the watcher join is still
	// held by this test. Otherwise a slow watcher would consume the shared
	// shutdown deadline before terminal metadata begins flushing.
	probe := time.NewTicker(10 * time.Millisecond)
	defer probe.Stop()
	limit := time.NewTimer(r.grace)
	defer limit.Stop()
draining:
	for {
		select {
		case <-limit.C:
			t.Fatal("queue did not start flushing within the shutdown grace")
		case <-probe.C:
			if q.EnqueueFinalizationOnce(strings.Repeat("b", 32), func(context.Context) error { return nil }) != nil {
				break draining
			}
		}
	}
	// Privacy teardown waits for the watcher but never for the queue drain. The
	// writer stays blocked until after privacy has started and the queue still
	// has pending work.
	select {
	case <-privacyStarted:
		t.Fatal("privacy teardown started before the watcher join")
	default:
	}
	watchReleased()
	await(watch.joining, "watcher join")
	await(privacyStarted, "privacy teardown with the completion queue held")
	if activity := q.Activity(); activity.Pending == 0 {
		t.Fatalf("privacy teardown was observed only after the queue drained: %+v", activity)
	}
	writeReleased()
	select {
	case code := <-done:
		if code != ExitSuccess {
			t.Fatalf("serve shutdown code=%d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not shut down")
	}
	if activity := q.Activity(); activity.Pending != 0 || activity.Degraded {
		t.Fatalf("completion queue was not flushed cleanly: %+v", activity)
	}
	reopened, err := store.Open(filepath.Join(stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	data, err := reopened.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if len(data.RecentRequests) != 1 || data.RecentRequests[0].Status != "completed" {
		t.Fatal("accepted chat completion was not durable after shutdown")
	}
}
