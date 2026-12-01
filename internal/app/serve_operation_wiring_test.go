package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"sluice/internal/config"
	"sluice/internal/session"
	"sluice/internal/store"
)

func decodeSingleWiringEvent(t *testing.T, logs *bytes.Buffer) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 1 || lines[0] == "" {
		t.Fatalf("log lines = %q, want exactly one", logs.String())
	}
	var event map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &event); err != nil {
		t.Fatalf("decode log line %q: %v", lines[0], err)
	}
	return event
}

// TestWireFinalizeOperationCountersBindsDispatcherWindows proves the production
// composition helper hands the logger the dispatcher's two live seams: the
// gate wait window and the terminal-write outcomes are reported from one flush
// and drained for the next window.
func TestWireFinalizeOperationCountersBindsDispatcherWindows(t *testing.T) {
	dispatcher := &Dispatcher{}
	dispatcher.finalizeGate.record(session.FinalizeWaitTimeout)
	dispatcher.finalizeGate.record(session.FinalizeWaitCancelled)
	outcomes := dispatcher.finalizeOutcomeCounters()
	outcomes.timeout.Add(2)
	outcomes.retrySuccess.Add(3)
	outcomes.abandoned.Add(4)

	var logs bytes.Buffer
	logger := newStoreOperationLogger(newRequestLogger(&logs), func() []store.OperationTiming { return nil })
	wireFinalizeOperationCounters(logger, dispatcher)
	logger.flush()

	event := decodeSingleWiringEvent(t, &logs)
	want := map[string]any{
		"ready":                    float64(0),
		"timeout":                  float64(1),
		"cancel":                   float64(1),
		"finalize_timeout":         float64(2),
		"finalize_retry_success":   float64(3),
		"finalize_retry_abandoned": float64(4),
	}
	for key, value := range want {
		if event[key] != value {
			t.Fatalf("%s = %#v, want %#v in %v", key, event[key], value, event)
		}
	}

	// A second window with only an entrance wait reports drained finalize
	// counters, so the wiring takes exactly one window per flush.
	dispatcher.finalizeGate.record(session.FinalizeWaitReady)
	logs.Reset()
	logger.flush()
	second := decodeSingleWiringEvent(t, &logs)
	for key, value := range map[string]any{
		"ready":                    float64(1),
		"timeout":                  float64(0),
		"cancel":                   float64(0),
		"finalize_timeout":         float64(0),
		"finalize_retry_success":   float64(0),
		"finalize_retry_abandoned": float64(0),
	} {
		if second[key] != value {
			t.Fatalf("second window %s = %#v, want %#v", key, second[key], value)
		}
	}

	// A finalize-only window emits from the same wired providers, and the next
	// empty window stays silent instead of repeating counts.
	dispatcher.finalizeOutcomeCounters().retrySuccess.Add(2)
	logs.Reset()
	logger.flush()
	third := decodeSingleWiringEvent(t, &logs)
	for key, value := range map[string]any{
		"ready":                    float64(0),
		"timeout":                  float64(0),
		"cancel":                   float64(0),
		"finalize_timeout":         float64(0),
		"finalize_retry_success":   float64(2),
		"finalize_retry_abandoned": float64(0),
	} {
		if third[key] != value {
			t.Fatalf("third window %s = %#v, want %#v", key, third[key], value)
		}
	}
	logs.Reset()
	logger.flush()
	if lines := strings.TrimSpace(logs.String()); lines != "" {
		t.Fatalf("empty wired window logged: %s", lines)
	}
}

// TestWireFinalizeOperationCountersNilInputsAreSafe keeps partially composed
// runtimes on the existing nil-provider path instead of panicking.
func TestWireFinalizeOperationCountersNilInputsAreSafe(t *testing.T) {
	wireFinalizeOperationCounters(nil, &Dispatcher{})
	logger := newStoreOperationLogger(nil, func() []store.OperationTiming { return nil })
	wireFinalizeOperationCounters(logger, nil)
	if logger.gateWaits != nil || logger.finalize != nil {
		t.Fatal("nil dispatcher wired counter providers")
	}
	logger.flush()
}

// Use a channel-backed listener so the real Serve lifecycle can run on the
// synctest clock without waiting on network I/O.
type operationWiringListener struct{ closed chan struct{} }

func (l operationWiringListener) Accept() (net.Conn, error) {
	<-l.closed
	return nil, net.ErrClosed
}
func (l operationWiringListener) Close() error   { close(l.closed); return nil }
func (l operationWiringListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestServeOperationLoggerTicksDuringQueueDrain(t *testing.T) {
	path, state := prepareTestRouterConfig(t, t.TempDir())
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		writing, release, draining := make(chan struct{}), make(chan struct{}), make(chan struct{})
		finishWrite := sync.OnceFunc(func() { close(release) })
		defer finishWrite()
		var logs bytes.Buffer
		r := &serveRuntime{
			loaded: cfg, configPath: path, stateDir: state, stdout: io.Discard, stderr: &logs,
			grace: 2 * time.Minute, newPrivacyRuntime: testPrivacyRuntime,
			listen: func(string, string) (net.Listener, error) {
				return operationWiringListener{closed: make(chan struct{})}, nil
			},
			retention: func(bg context.Context, _ *store.Store, _ func() time.Time, done chan<- struct{}) {
				<-bg.Done()
				close(draining)
				close(done)
			},
			newRoutingDispatcher: func(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, secret []byte, rt *session.Runtime) (*Dispatcher, error) {
				d, err := offlineDispatcherFactory(&recordingTransport{})(cfg, st, q, secret, rt)
				if err != nil {
					return nil, err
				}
				outcomes := d.finalizeOutcomeCounters()
				err = q.EnqueueFinalizationOnce(strings.Repeat("a", 32), func(context.Context) error {
					outcomes.timeout.Add(1)
					close(writing)
					<-release
					outcomes.retrySuccess.Add(1)
					return nil
				})
				return d, err
			},
		}
		done := make(chan int, 1)
		go func() { done <- r.run(ctx) }()
		select {
		case <-writing:
		case code := <-done:
			t.Fatalf("Serve exited before queue write: %d: %s", code, &logs)
		}
		cancel()
		select {
		case <-draining:
		case code := <-done:
			t.Fatalf("Serve exited before background cancellation: %d: %s", code, &logs)
		}
		// Cross a tick after background cancellation while the queue is still
		// producing, then publish a distinct outcome for the final flush.
		time.Sleep(time.Minute + time.Second)
		synctest.Wait()
		finishWrite()
		if code := <-done; code != ExitSuccess {
			t.Fatalf("Serve shutdown = %d: %s", code, &logs)
		}

		var windows [][2]float64
		for _, event := range storeSlowEvents(t, &logs) {
			if event["msg"] == "store_slow" {
				windows = append(windows, [2]float64{event["finalize_timeout"].(float64), event["finalize_retry_success"].(float64)})
			}
		}
		if len(windows) != 2 || windows[0] != [2]float64{1, 0} || windows[1] != [2]float64{0, 1} {
			t.Fatalf("[timeout retry_success] windows = %v, want [[1 0] [0 1]]", windows)
		}
	})
}
