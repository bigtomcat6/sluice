package app

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"sluice/internal/config"
	"sluice/internal/control"
	"sluice/internal/platform"
	"sluice/internal/session"
	"sluice/internal/store"
)

// A failed read is display-only: the real producer publishes unavailable,
// while the same Core still dispatches once and joins/releases on shutdown.
func TestRegistryRuntimeTimeoutKeepsCoreLifecycle(t *testing.T) {
	path, state := prepareTestRouterConfig(t, t.TempDir())
	writeSecret(t, state, platform.SecretControlToken, testControlTokenSentinel)
	dataAddr, controlAddr := freeLoopbackPair(t)
	writeConfig(t, path, testConfigTOML(dataAddr, controlAddr))
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	rt := &recordingTransport{}
	rt.set(jsonResponse(200, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	r := &serveRuntime{newPrivacyRuntime: testPrivacyRuntime, loaded: cfg, configPath: path, stateDir: state, stdout: io.Discard, stderr: io.Discard,
		listen: net.Listen, newRoutingDispatcher: offlineDispatcherFactory(rt),
		newRoutingProducer: func(cfg config.Loaded, path string, st *store.Store, d *Dispatcher, q *store.CompletionQueue, runtime *session.Runtime) (snapshotProducer, error) {
			p, err := newRoutingSnapshotProducer(cfg, path, st, d, q, runtime)
			return cancelledReadProducer{p}, err
		},
	}
	go func() { done <- r.run(ctx) }()
	joined := false
	t.Cleanup(func() {
		cancel()
		if !joined {
			<-done
		}
	})
	waitForHealth(t, dataAddr)
	req, err := http.NewRequest(http.MethodGet, "http://"+controlAddr+"/api/v3/snapshot", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testControlTokenSentinel)
	resp, err := (&http.Client{Timeout: time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var s control.Snapshot
	err = json.NewDecoder(resp.Body).Decode(&s)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || s.DataState != control.DataStateUnavailable || !s.Status.Ready || s.Status.TelemetryDegraded || s.Counts.SessionsTotal != nil || s.Counts.RequestsRetainedTotal != nil || s.UsageTodayUTC != nil || len(s.Sessions)+len(s.RecentRequests) != 0 || len(s.Providers) != 2 || len(s.Selections) != 2 {
		t.Fatalf("failed read changed Core/static facts: status=%d err=%v snapshot=%+v", resp.StatusCode, err, s)
	}
	select {
	case <-done:
		joined = true
		t.Fatal("failed read stopped Core")
	default:
	}
	chat, err := postChat(dataAddr, testDataTokenSentinel)
	if err != nil {
		t.Fatal(err)
	}
	chat.Body.Close()
	if chat.StatusCode != 200 || rt.callCount() != 1 {
		t.Fatal("failed read changed traffic")
	}
	cancel()
	code := <-done
	joined = true
	if code != ExitSuccess {
		t.Fatal("failed read changed shutdown")
	}
	st, err := store.Open(filepath.Join(state, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	data, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil || len(data.RecentRequests) != 1 || data.RecentRequests[0].Status != "completed" {
		t.Fatal("terminal metadata not flushed", err)
	}
	release, err := platform.AcquireLock(state)
	if err != nil {
		t.Fatal("Core leaked instance lock", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

type cancelledReadProducer struct{ *SnapshotProducer }

func (p cancelledReadProducer) Start(context.Context) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p.SnapshotProducer.Start(ctx)
}
