//go:build unix

package supervisor

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// TestSupervisorHelper is not a product entry point. It is the real subprocess
// fixture used by the process and detachment tests.
func TestSupervisorHelper(t *testing.T) {
	mode := os.Getenv("SUPERVISOR_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "exit":
		os.Exit(0)
	case "core":
		heartbeat := os.Getenv("SUPERVISOR_HELPER_HEARTBEAT")
		if os.Getenv("SUPERVISOR_HELPER_IGNORE_TERM") == "1" {
			signalIgnoreTerm()
		}
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			_ = os.WriteFile(heartbeat, []byte(strconv.FormatInt(time.Now().UnixNano(), 10)), 0o600)
			time.Sleep(25 * time.Millisecond)
		}
		os.Exit(0)
	case "launcher":
		candidate := os.Getenv("SUPERVISOR_HELPER_CANDIDATE")
		configPath := os.Getenv("SUPERVISOR_HELPER_CONFIG")
		stateDir := os.Getenv("SUPERVISOR_HELPER_STATE")
		runtimeRoot := os.Getenv("SUPERVISOR_HELPER_ROOT")
		result := os.Getenv("SUPERVISOR_HELPER_RESULT")
		host, err := NewProcessHost(ProcessHostOptions{Now: time.Now})
		if err != nil {
			os.Exit(94)
		}
		id, err := host.Start(context.Background(), LaunchSpec{
			Path:       candidate,
			Args:       []string{"--config", configPath, "--state-dir", stateDir, "serve"},
			Env:        coreProcessEnv(true, runtimeRoot),
			ConfigPath: configPath, StateDir: stateDir,
			LogPath: filepath.Join(runtimeRoot, "logs", "launcher-core.log"),
		})
		if err != nil {
			_ = os.WriteFile(result, []byte("error:"+err.Error()), 0o600)
			os.Exit(95)
		}
		_ = os.WriteFile(result, []byte(fmt.Sprintf("%d %d", id.PID, id.StartedAt)), 0o600)
		if release := os.Getenv("SUPERVISOR_HELPER_RELEASE"); release != "" {
			deadline := time.Now().Add(30 * time.Second)
			for {
				if _, err := os.Stat(release); err == nil {
					break
				}
				if time.Now().After(deadline) {
					os.Exit(96)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		if os.Getenv("SUPERVISOR_HELPER_ABNORMAL") == "1" {
			os.Exit(7)
		}
		os.Exit(0)
	case "manager":
		root := os.Getenv("SUPERVISOR_HELPER_ROOT")
		result := os.Getenv("SUPERVISOR_HELPER_RESULT")
		host, err := NewProcessHost(ProcessHostOptions{
			Now:    time.Now,
			Verify: func(string) error { return nil },
		})
		if err != nil {
			os.Exit(90)
		}
		env := append(os.Environ(),
			"SUPERVISOR_HELPER_MODE=core",
			"SUPERVISOR_HELPER_HEARTBEAT="+filepath.Join(root, "heartbeat"),
		)
		executable, err := os.Executable()
		if err != nil {
			os.Exit(93)
		}
		id, err := host.Start(context.Background(), LaunchSpec{
			Path: executable,
			Args: []string{"-test.run=TestSupervisorHelper"},
			Env:  env,
		})
		if err != nil {
			_ = os.WriteFile(result, []byte("error:"+err.Error()), 0o600)
			os.Exit(91)
		}
		_ = os.WriteFile(result, []byte(fmt.Sprintf("%d %d", id.PID, id.StartedAt)), 0o600)
		if release := os.Getenv("SUPERVISOR_HELPER_RELEASE"); release != "" {
			deadline := time.Now().Add(30 * time.Second)
			for {
				if _, err := os.Stat(release); err == nil {
					break
				}
				if time.Now().After(deadline) {
					os.Exit(96)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		if os.Getenv("SUPERVISOR_HELPER_ABNORMAL") == "1" {
			os.Exit(7)
		}
		os.Exit(0)
	case "orphan-core":
		// The stand-in for a Core whose manager exited before claiming it: it
		// holds the same kernel evidence a real Core publishes (test runtime
		// lock, state-directory lock, both configured loopback listeners) and
		// stays alive until asked to stop. No lifecycle endpoint is served, so
		// identity stays unreadable and the manager must not invent one. It
		// binds ephemeral ports itself and reports them, so the caller never
		// has to reserve and re-bind an address.
		root := os.Getenv("SUPERVISOR_HELPER_ROOT")
		stateDir := os.Getenv("SUPERVISOR_HELPER_STATE")
		result := os.Getenv("SUPERVISOR_HELPER_RESULT")
		fail := func(code int) {
			_ = os.WriteFile(result, []byte("error"), 0o600)
			os.Exit(code)
		}
		releaseRoot, err := platform.AcquireTestCoreLock(root)
		if err != nil {
			fail(80)
		}
		releaseState, err := platform.AcquireLock(stateDir)
		if err != nil {
			_ = releaseRoot()
			fail(81)
		}
		var listeners []net.Listener
		for range 2 {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				_ = releaseState()
				_ = releaseRoot()
				fail(82)
			}
			listeners = append(listeners, listener)
		}
		report := strconv.Itoa(os.Getpid()) + "\n" + listeners[0].Addr().String() + "\n" + listeners[1].Addr().String()
		if err := os.WriteFile(result, []byte(report), 0o600); err != nil {
			fail(83)
		}
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGTERM, os.Interrupt)
		select {
		case <-stop:
		case <-time.After(60 * time.Second):
		}
		for _, listener := range listeners {
			_ = listener.Close()
		}
		_ = releaseState()
		_ = releaseRoot()
		os.Exit(0)
	default:
		os.Exit(92)
	}
}

func signalIgnoreTerm() { signal.Ignore(syscall.SIGTERM) }

func TestProcessHostDefaultVerifierRejectsUnverifiedExecutable(t *testing.T) {
	host, err := NewProcessHost(ProcessHostOptions{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	executable, executableErr := os.Executable()
	if executableErr != nil {
		t.Fatal(executableErr)
	}
	_, err = host.Start(context.Background(), LaunchSpec{Path: executable, Args: []string{"-test.run=TestSupervisorHelper"}})
	if err == nil || !strings.Contains(err.Error(), "candidate") && !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("unverified executable start = %v", err)
	}
}

func bindTestCoreFacts(t *testing.T, host *ProcessHost, ownership ChildIdentity) CoreFacts {
	t.Helper()
	facts := CoreFacts{
		Identity:          lifecycle.Identity{PID: ownership.PID, StartedAt: ownership.StartedAt + 1000},
		Build:             testBuild(5),
		LaunchFingerprint: "verified-test-fingerprint",
	}
	if err := host.BindCoreFacts(ownership, facts); err != nil {
		t.Fatal(err)
	}
	return facts
}

func helperCoreSpec(t *testing.T, heartbeat string, ignoreTerm bool) LaunchSpec {
	t.Helper()
	env := append(os.Environ(),
		"SUPERVISOR_HELPER_MODE=core",
		"SUPERVISOR_HELPER_HEARTBEAT="+heartbeat,
		"SUPERVISOR_HELPER_ROOT="+filepath.Dir(heartbeat),
	)
	if ignoreTerm {
		env = append(env, "SUPERVISOR_HELPER_IGNORE_TERM=1")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return LaunchSpec{
		Path: executable,
		Args: []string{"-test.run=TestSupervisorHelper"},
		Env:  env,
	}
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(now time.Time) *fakeClock { return &fakeClock{now: now} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}
