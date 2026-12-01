package app

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/platform"
)

// A second GUI/TUI keeps reading after the owner signals Core to stop. Neither
// subscriber may have to disconnect to make an otherwise idle Core drain.
func TestServeDrainClosesMultipleControlEvents(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	path, state := prepareTestRouterConfig(t, root)
	writeSecret(t, state, platform.SecretControlToken, testControlTokenSentinel)
	dataAddr, controlAddr := freeLoopbackPair(t)
	writeConfig(t, path, testConfigTOML(dataAddr, controlAddr))
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	transport := &recordingTransport{}
	var stderr bytes.Buffer
	r := &serveRuntime{
		loaded: cfg, configPath: path, stateDir: state,
		stdout: io.Discard, stderr: &stderr, grace: 2 * time.Second,
		newRoutingDispatcher: offlineDispatcherFactory(transport),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	joined := false
	t.Cleanup(func() {
		cancel()
		if !joined {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("serve goroutine not joined")
			}
		}
	})
	client := newOwnedHTTPClient(0) // No client timeout may end the SSE for Core.
	t.Cleanup(client.CloseIdleConnections)
	waitForHealthWithClient(t, client, dataAddr)
	readers := []<-chan error{
		readControlEventsUntilEnd(t, client, controlAddr, controlAddr),
		readControlEventsUntilEnd(t, client, controlAddr, controlAddr),
	}
	cancel()
	cancel() // Repeated cancellation must remain safe with multiple subscribers.
	select {
	case code := <-done:
		joined = true
		if code != ExitSuccess {
			t.Fatalf("idle Core with 2 reading SSE subscribers: exit=%d, want 0; %s", code, stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("idle Core did not drain within 3s with 2 reading SSE subscribers")
	}
	for i, reader := range readers {
		select {
		case err := <-reader:
			if err != nil {
				t.Fatalf("subscriber %d did not receive clean EOF: %v", i, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("subscriber %d is still reading after shutdown", i)
		}
	}
	if transport.callCount() != 0 {
		t.Fatal("idle drain contacted the upstream")
	}
	release, err := platform.AcquireLock(state)
	if err != nil {
		t.Fatalf("shutdown left the instance lock held: %v", err)
	}
	_ = release()
}

// Read the first complete SSE frame as the admission barrier, then keep reading
// until the server ends the response. Body.Close is failure cleanup only.
func readControlEventsUntilEnd(t *testing.T, client *http.Client, addr, host string) <-chan error {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/api/v3/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testControlTokenSentinel)
	req.Host = host
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("events status=%d content-type=%q", response.StatusCode, response.Header.Get("Content-Type"))
	}
	reader := bufio.NewReader(response.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "event: snapshot\n" {
		t.Fatalf("first SSE event=%q err=%v", line, err)
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("first SSE frame: %v", err)
		}
		if line == "\n" {
			break
		}
	}
	done := make(chan error, 1)
	go func() {
		defer close(done)
		_, err := io.Copy(io.Discard, reader)
		done <- err
	}()
	t.Cleanup(func() {
		_ = response.Body.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("SSE reader goroutine not joined")
		}
	})
	return done
}

func TestControlEventsDrainRacingAdmissionAndHandlerReuse(t *testing.T) {
	producer := &SnapshotProducer{}
	producer.latest.Store(&control.Snapshot{Sequence: "1"})
	const host = "127.0.0.1:8788"
	handler := control.NewHandler(producer, testControlTokenSentinel, host)
	ctx, drain := context.WithCancel(context.Background())
	defer drain()
	server := httptest.NewUnstartedServer(nil)
	server.Config = newControlHTTPServer(ctx, handler)
	// Pause a real accepted request immediately before the server's handler.
	entered, release := make(chan struct{}), make(chan struct{})
	wrapped := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		wrapped.ServeHTTP(w, r)
	})
	server.Start()
	t.Cleanup(server.Close)
	client := newOwnedHTTPClient(0)
	t.Cleanup(client.CloseIdleConnections)
	request, _ := http.NewRequest(http.MethodGet, server.URL+"/api/v3/events", nil)
	request.Host = host
	request.Header.Set("Authorization", "Bearer "+testControlTokenSentinel)
	readDone := make(chan error, 1)
	go func() {
		response, err := client.Do(request)
		if err == nil {
			_, err = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		}
		readDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("request did not reach admission barrier")
	}
	drain()
	close(release)
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatalf("racing SSE did not end cleanly: %v", err)
		}
	case <-time.After(time.Second):
		server.CloseClientConnections()
		<-readDone
		t.Fatal("SSE admitted during drain remained open")
	}

	// Reusing the control handler on another server must not retain the old
	// lifecycle's cancellation. Cancelling that new lifecycle must still end it.
	nextCtx, nextDrain := context.WithCancel(context.Background())
	defer nextDrain()
	next := httptest.NewUnstartedServer(nil)
	next.Config = newControlHTTPServer(nextCtx, handler)
	next.Start()
	t.Cleanup(next.Close)
	reader := readControlEventsUntilEnd(t, client, next.Listener.Addr().String(), host)
	select {
	case err := <-reader:
		t.Fatalf("reused handler inherited cancellation: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	nextDrain()
	select {
	case err := <-reader:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("reused handler's SSE did not end on its own drain")
	}
}

func TestControlDrainPreservesNonEventsRequestContext(t *testing.T) {
	for _, path := range []string{"/api/v3/snapshot", "/api/v3/endpoints/chat/selection"} {
		t.Run(path, func(t *testing.T) {
			ctx, drain := context.WithCancel(context.Background())
			defer drain()
			entered := make(chan context.Context, 1)
			release := make(chan struct{})
			server := httptest.NewUnstartedServer(nil)
			server.Config = newControlHTTPServer(ctx, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				entered <- r.Context()
				<-release
				_, _ = io.WriteString(w, "completed")
			}))
			server.Start()
			t.Cleanup(server.Close)
			client := newOwnedHTTPClient(3 * time.Second)
			defer client.CloseIdleConnections()
			done := make(chan error, 1)
			go func() {
				method := http.MethodGet
				if path != "/api/v3/snapshot" {
					method = http.MethodPost
				}
				req, _ := http.NewRequest(method, server.URL+path, nil)
				response, err := client.Do(req)
				if err == nil {
					var body []byte
					body, err = io.ReadAll(response.Body)
					_ = response.Body.Close()
					if string(body) != "completed" {
						err = io.ErrUnexpectedEOF
					}
				}
				done <- err
			}()
			var requestCtx context.Context
			select {
			case requestCtx = <-entered:
			case <-time.After(3 * time.Second):
				close(release)
				t.Fatal("ordinary request did not reach handler")
			}
			drain()
			select {
			case <-requestCtx.Done():
				t.Error("control drain cancelled a non-SSE request")
			case <-time.After(20 * time.Millisecond):
			}
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}
