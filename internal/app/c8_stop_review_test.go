package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/platform"
)

type c8StopPeer struct {
	identity platform.Instance
	ack      <-chan struct{}
	unlock   func()
	close    func()
}

// Keep lock ownership and listener lifetime independent so OR cannot pass as AND.
func c8NormalStopPeer(t *testing.T, changeBeforePost bool) c8StopPeer {
	t.Helper()
	root := task6PrivateHome(t)
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	state := root + "/private-state"
	if err := platform.EnsureState(state); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, state, platform.SecretControlToken, testControlTokenSentinel)
	var snapshot control.Snapshot
	if err := json.Unmarshal(hotUseSnapshot(t, false), &snapshot); err != nil {
		t.Fatal(err)
	}
	identity := platform.Instance{PID: 12345, StartedAt: 123456, Version: Version, Commit: Commit, StateDir: state}
	snapshot.Core = &control.CoreIdentity{PID: identity.PID, StartedAt: identity.StartedAt, Version: Version, Commit: Commit, State: "running"}
	if changeBeforePost {
		snapshot.Core.StartedAt++
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	ack := make(chan struct{}, 1)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testControlTokenSentinel {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/api/v3/snapshot":
			w.Write(raw)
		case "/api/v3/core/shutdown":
			if r.Method != "POST" || r.Header.Get("X-ModelRouter-Core-Identity") != "12345:123456" {
				w.WriteHeader(409)
				return
			}
			ack <- struct{}{}
			w.WriteHeader(202)
			io.WriteString(w, `{"state":"draining","inflight":1}`)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(peer.Close)
	identity.ControlAddr = strings.TrimPrefix(peer.URL, "http://")
	release, err := platform.AcquireUserLock()
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	unlock := func() { once.Do(func() { _ = release() }) }
	t.Cleanup(unlock)
	cleanup, err := platform.WriteInstance(identity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	return c8StopPeer{identity, ack, unlock, peer.Close}
}

func TestC8NormalStopWaitsForLockAndListener(t *testing.T) {
	for _, first := range []string{"lock", "listener"} {
		t.Run(first, func(t *testing.T) {
			peer := c8NormalStopPeer(t, false)
			var out, stderr bytes.Buffer
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			done := make(chan int, 1)
			joined := make(chan struct{})
			go func() { done <- Run(ctx, []string{"stop"}, &out, &stderr); close(joined) }()
			t.Cleanup(func() { cancel(); <-joined })
			select {
			case <-peer.ack:
			case code := <-done:
				t.Fatalf("no shutdown request: %d %s", code, stderr.String())
			case <-time.After(2 * time.Second):
				t.Fatal("no shutdown request")
			}
			if first == "lock" {
				peer.unlock()
			} else {
				peer.close()
			}
			select {
			case code := <-done:
				t.Fatalf("stop accepted only %s: %d %s %s", first, code, out.String(), stderr.String())
			case <-time.After(250 * time.Millisecond):
			}
			peer.unlock()
			peer.close()
			select {
			case code := <-done:
				if code != ExitSuccess || strings.TrimSpace(out.String()) != "已停止" || stderr.Len() != 0 {
					t.Fatalf("stop=%d %s %s", code, out.String(), stderr.String())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("stop failed to observe both conditions")
			}
		})
	}
}

func TestC8NormalStopProtectsReplacementIdentity(t *testing.T) {
	for _, phase := range []string{"before-post", "while-waiting"} {
		t.Run(phase, func(t *testing.T) {
			peer := c8NormalStopPeer(t, phase == "before-post")
			var out, stderr bytes.Buffer
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			done := make(chan int, 1)
			joined := make(chan struct{})
			go func() { done <- Run(ctx, []string{"stop"}, &out, &stderr); close(joined) }()
			t.Cleanup(func() { cancel(); <-joined })
			if phase == "while-waiting" {
				select {
				case <-peer.ack:
				case <-time.After(2 * time.Second):
					t.Fatal("no shutdown request")
				}
				replacement := peer.identity
				replacement.StartedAt++
				cleanup, err := platform.WriteInstance(replacement)
				if err != nil {
					t.Fatal(err)
				}
				defer cleanup()
			}
			select {
			case code := <-done:
				if code != ExitUnavailable || !strings.Contains(stderr.String(), "identity changed") || out.Len() != 0 {
					t.Fatalf("replacement not protected: %d %s %s", code, out.String(), stderr.String())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("replacement identity not observed")
			}
			select {
			case <-peer.ack:
				t.Fatal("shutdown sent to unverified replacement")
			default:
			}
		})
	}
}

func TestC8NormalStopTimesOutAt40Seconds(t *testing.T) {
	// Production keeps the 40-second wait; this test injects a much shorter one
	// per invocation so the timeout path is observable quickly. The context
	// value is invocation-scoped, never a package-level switch.
	if stopWaitTimeoutDefault != 40*time.Second {
		t.Fatalf("stop wait default = %s, want 40s", stopWaitTimeoutDefault)
	}
	if !strings.Contains(usageText, "stop") || !strings.Contains(usageText, "up to 40s") {
		t.Fatalf("CLI stop contract no longer states the 40s default:\n%s", usageText)
	}
	// runStop derives its wait from the invocation context, so a plain context
	// is exactly the production path Run uses.
	if got := stopWaitTimeout(context.Background()); got != 40*time.Second {
		t.Fatalf("default stop wait = %s, want 40s", got)
	}
	const wait = 1 * time.Second
	if got := stopWaitTimeout(context.WithValue(context.Background(), stopWaitTimeoutKey{}, wait)); got != wait {
		t.Fatalf("injected stop wait = %s, want %s", got, wait)
	}
	if got := stopWaitTimeout(context.WithValue(context.Background(), stopWaitTimeoutKey{}, time.Duration(0))); got != 40*time.Second {
		t.Fatalf("zero stop wait = %s, want 40s", got)
	}
	peer := c8NormalStopPeer(t, false)
	var out, stderr bytes.Buffer
	// The outer deadline only guards the fixed assertion window; a regression
	// back to the 40-second wait must fail the elapsed bound below, not hang.
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), stopWaitTimeoutKey{}, wait), 8*time.Second)
	defer cancel()
	start := time.Now()
	code := Run(ctx, []string{"stop"}, &out, &stderr)
	if code != ExitUnavailable || strings.TrimSpace(out.String()) != "超时，Core 仍在运行" || stderr.Len() != 0 {
		t.Fatalf("timeout=%d %s %s", code, out.String(), stderr.String())
	}
	if elapsed := time.Since(start); elapsed < wait || elapsed >= wait+2*time.Second {
		t.Fatalf("%s stop wait took %s", wait, elapsed)
	}
	// Timeout must neither kill the listener nor take ownership from its Core.
	if release, err := platform.AcquireUserLock(); err == nil {
		release()
		t.Fatal("timeout released the peer's lock")
	}
	resp, err := http.Get("http://" + peer.identity.ControlAddr)
	if err != nil {
		t.Fatal("timeout closed the peer's listener")
	}
	resp.Body.Close()
}
