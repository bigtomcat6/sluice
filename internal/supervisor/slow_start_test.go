//go:build darwin

package supervisor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// scaleStartBudgets shrinks the probe and migration budgets for one test. The
// relation under test is unchanged: the ordinary budget is far shorter than the
// time a first-start migration keeps the control listener closed.
func scaleStartBudgets(t *testing.T, probe, migration time.Duration) {
	t.Helper()
	oldProbe, oldMigration := coreProbeTotalLimit, coreStartMigrationLimit
	coreProbeTotalLimit, coreStartMigrationLimit = probe, migration
	t.Cleanup(func() { coreProbeTotalLimit, coreStartMigrationLimit = oldProbe, oldMigration })
}

var (
	silentRouterOnce sync.Once
	silentRouterRaw  []byte
	silentRouterErr  error
)

// silentRouter is a live child named like a Core that never serves until it is
// stopped: the stand-in for a Core still migrating before its listener opens.
func silentRouter(t *testing.T) []byte {
	t.Helper()
	silentRouterOnce.Do(func() {
		dir, err := os.MkdirTemp("", "silent-router-")
		if err != nil {
			silentRouterErr = err
			return
		}
		defer os.RemoveAll(dir)
		program := "package main\n\nimport (\n\t\"os\"\n\t\"os/signal\"\n\t\"syscall\"\n)\n\nfunc main() {\n\tc := make(chan os.Signal, 1)\n\tsignal.Notify(c, syscall.SIGTERM, os.Interrupt)\n\t<-c\n}\n"
		// The production execution gate accepts only a Core built from the
		// current module and command package, so this stand-in must carry both.
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module sluice\n\ngo 1.25.0\n"), 0o600); err != nil {
			silentRouterErr = err
			return
		}
		sourceDir := filepath.Join(dir, "cmd", "sluice")
		if err := os.MkdirAll(sourceDir, 0o700); err != nil {
			silentRouterErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(sourceDir, "main.go"), []byte(program), 0o600); err != nil {
			silentRouterErr = err
			return
		}
		binary := filepath.Join(dir, "router")
		build := exec.Command("go", "build", "-o", binary, "./cmd/sluice")
		build.Dir = dir
		if out, err := build.CombinedOutput(); err != nil {
			silentRouterErr = fmt.Errorf("build silent router: %w\n%s", err, out)
			return
		}
		silentRouterRaw, silentRouterErr = os.ReadFile(binary)
	})
	if silentRouterErr != nil {
		t.Fatal(silentRouterErr)
	}
	return silentRouterRaw
}

type slowStart struct {
	server    *Server
	candidate coreruntime.Candidate
	launch    lifecycle.LaunchTarget
	control   string
}

// newSlowStart starts nothing yet: it prepares a live-but-silent child and a
// launch target whose loopback control address is free.
func newSlowStart(t *testing.T) slowStart {
	t.Helper()
	opts := testOptions(t, nil)
	server, _ := newTestServer(t, opts)
	dir := t.TempDir()
	routerBytes := silentRouter(t)
	// The production execution gate verifies the frozen build digests against
	// these exact bytes, so the fixture must not keep the synthetic testBuild
	// digests it was named with.
	code, err := coreruntime.CodeSHA256(bytes.NewReader(routerBytes))
	if err != nil {
		t.Fatal(err)
	}
	build := testBuild(5)
	build.CodeSHA256 = code
	build.BinarySHA256 = sha256HexForTest(routerBytes)
	build.BuildID = build.Commit + "-" + build.BinarySHA256
	// The private version layout the owned-child harness attributes to this
	// server's runtime root.
	version := filepath.Join(server.opts.Paths.VersionsDir, build.BuildID)
	if err := os.MkdirAll(version, 0o700); err != nil {
		t.Fatal(err)
	}
	router := filepath.Join(version, platform.CoreExecutableName)
	if err := os.WriteFile(router, routerBytes, 0o700); err != nil {
		t.Fatal(err)
	}
	control := freeLoopbackAddr(t)
	data := freeLoopbackAddr(t)
	configPath := filepath.Join(dir, "config.toml")
	raw := []byte("schema_version = 4\n[server]\ndata_addr = " + strconv.Quote(data) + "\ncontrol_addr = " + strconv.Quote(control) + "\n")
	if err := platform.WritePrivateFile(configPath, raw); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(dir, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return slowStart{
		server:    server,
		candidate: coreruntime.Candidate{CandidateID: build.BuildID, Path: router, Build: build},
		launch: lifecycle.LaunchTarget{
			ConfigPath: configPath, StateDir: stateDir, Source: "slow-start-test", CandidateID: build.BuildID,
		},
		control: control,
	}
}

// facts answers like a Core: nothing until it serves, then its own identity.
func (s slowStart) facts(serving *atomic.Bool) func(context.Context, string, string) (CoreFacts, error) {
	return func(context.Context, string, string) (CoreFacts, error) {
		if !serving.Load() {
			return CoreFacts{}, ErrCoreFactsUnavailable
		}
		owned, ok := s.server.host.OwnershipIdentity()
		if !ok {
			return CoreFacts{}, ErrCoreFactsUnavailable
		}
		return CoreFacts{
			Identity: owned, Build: s.candidate.Build, LaunchFingerprint: "slow-start",
			Phase: lifecycle.PhaseRunning,
		}, nil
	}
}

func TestExplicitStartClaimsCoreThatServesAfterTheProbeBudget(t *testing.T) {
	scaleStartBudgets(t, 300*time.Millisecond, 20*time.Second)
	env := newSlowStart(t)
	var serving atomic.Bool
	env.server.testReadCoreFacts = env.facts(&serving)
	opened := make(chan net.Listener, 1)
	go func() {
		// The migration keeps the listener closed for several probe budgets.
		time.Sleep(1500 * time.Millisecond)
		listener, err := net.Listen("tcp4", env.control)
		if err != nil {
			opened <- nil
			return
		}
		serving.Store(true)
		opened <- listener
	}()
	started := time.Now()
	err := env.server.startVerifiedCandidate(context.Background(), env.candidate, env.launch)
	if listener := <-opened; listener != nil {
		defer listener.Close()
	} else {
		t.Fatal("control listener could not open")
	}
	if err != nil {
		t.Fatalf("slow start was abandoned after %s: %v", time.Since(started), err)
	}
	if elapsed := time.Since(started); elapsed < 1500*time.Millisecond {
		t.Fatalf("start returned before the Core served: %s", elapsed)
	}
	owned, _ := env.server.host.OwnershipIdentity()
	live := env.server.host.LiveObservation()
	if !live.Verified || live.Identity == nil || *live.Identity != owned {
		t.Fatalf("slow Core not claimed: %+v owned=%+v", live, owned)
	}
	raw, err := platform.ReadPrivateFile(env.server.opts.Paths.ManagerLogPath, managerLogLimit)
	if err != nil || !strings.Contains(string(raw), "core_start_waiting_for_listener") {
		t.Fatalf("manager log lacks the slow-start wait: %q %v", raw, err)
	}
}

func TestExplicitStartStillFailsWhenServingCoreNeverPublishesFacts(t *testing.T) {
	scaleStartBudgets(t, 300*time.Millisecond, 20*time.Second)
	env := newSlowStart(t)
	listener, err := net.Listen("tcp4", env.control)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var serving atomic.Bool
	env.server.testReadCoreFacts = env.facts(&serving)
	started := time.Now()
	err = env.server.startVerifiedCandidate(context.Background(), env.candidate, env.launch)
	if !errors.Is(err, ErrCoreFactsUnavailable) {
		t.Fatalf("serving Core without facts = %v", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("an open listener renewed the budget: %s", elapsed)
	}
}

func TestExplicitStartMigrationWaitIsBounded(t *testing.T) {
	scaleStartBudgets(t, 200*time.Millisecond, time.Second)
	env := newSlowStart(t)
	var serving atomic.Bool
	env.server.testReadCoreFacts = env.facts(&serving)
	started := time.Now()
	err := env.server.startVerifiedCandidate(context.Background(), env.candidate, env.launch)
	elapsed := time.Since(started)
	if !errors.Is(err, ErrCoreFactsUnavailable) {
		t.Fatalf("closed listener forever = %v", err)
	}
	if elapsed < time.Second || elapsed > 5*time.Second {
		t.Fatalf("migration wait not bounded by its limit: %s", elapsed)
	}
}
