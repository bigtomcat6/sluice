//go:build darwin

package supervisor

import (
	"bytes"
	"context"
	"debug/macho"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sluice/internal/coreruntime"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// Manual-restart admission re-reads and hashes the complete frozen source and
// target bytes several times inside the production ACK budget. Staging this
// test binary (tens of MiB) as the candidate makes that work exceed the budget
// under a loaded full-suite run, so the fixture itself becomes a wall-clock
// flake. Build one small real executable per test process instead; candidate
// identity, full-byte freezing and mutation detection all remain real.
//
// The linker also ad-hoc signs every Go executable on Darwin. Core removes an
// embedded signature by spawning codesign each time it verifies the candidate,
// so a signed fixture keeps admission dependent on an external process and the
// production 2.75s ACK budget. This fixture is never executed: publish the same
// real Mach-O bytes unsigned so verification stays in-process.
var (
	restartProofRouterOnce sync.Once
	restartProofRouterRaw  []byte
	restartProofRouterErr  error
)

func restartProofRouter(t *testing.T) string {
	t.Helper()
	restartProofRouterOnce.Do(func() {
		dir, err := os.MkdirTemp("", "restart-proof-router-")
		if err != nil {
			restartProofRouterErr = err
			return
		}
		defer os.RemoveAll(dir)
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module sluice\n\ngo 1.25.0\n"), 0600); err != nil {
			restartProofRouterErr = err
			return
		}
		sourceDir := filepath.Join(dir, "cmd", "sluice")
		if err := os.MkdirAll(sourceDir, 0700); err != nil {
			restartProofRouterErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(sourceDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0600); err != nil {
			restartProofRouterErr = err
			return
		}
		binary := filepath.Join(dir, "router")
		build := exec.Command("go", "build", "-ldflags=-s -w", "-o", binary, "./cmd/sluice")
		build.Dir = dir
		if out, err := build.CombinedOutput(); err != nil {
			restartProofRouterErr = fmt.Errorf("build restart proof router: %w\n%s", err, out)
			return
		}
		if out, err := exec.Command("/usr/bin/codesign", "--remove-signature", binary).CombinedOutput(); err != nil {
			restartProofRouterErr = fmt.Errorf("strip restart proof signature: %w\n%s", err, out)
			return
		}
		restartProofRouterRaw, restartProofRouterErr = os.ReadFile(binary)
	})
	if restartProofRouterErr != nil {
		t.Fatal(restartProofRouterErr)
	}
	path := filepath.Join(t.TempDir(), "router")
	if err := os.WriteFile(path, restartProofRouterRaw, 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

// restartProofRouterSigned reports whether raw still carries an embedded
// LC_CODE_SIGNATURE. An unsigned fixture is what keeps every admission hash
// in-process instead of spawning codesign inside the ACK budget.
func restartProofRouterSigned(raw []byte) (bool, error) {
	file, err := macho.NewFile(bytes.NewReader(raw))
	if err != nil {
		return false, err
	}
	defer file.Close()
	const loadCommandCodeSignature = 0x1d
	for _, load := range file.Loads {
		command := load.Raw()
		if len(command) >= 4 && binary.LittleEndian.Uint32(command[:4]) == loadCommandCodeSignature {
			return true, nil
		}
	}
	return false, nil
}

// The helper child executes this exact test binary. Stage a small real candidate
// and bind complete protected facts; only the HTTP/exit boundary remains
// synthetic.
func bindOwnedRestartProof(t *testing.T, s *Server, ownership ChildIdentity) (CoreFacts, string) {
	t.Helper()
	a := stagePolicyCandidate(t, restartProofRouter(t), s.opts.Paths, strings.Repeat("a", 40), lifecycle.Pairing{})
	return bindOwnedRestartCandidate(t, s, ownership, a), a.CandidateID
}

func bindOwnedRestartCandidate(t *testing.T, s *Server, ownership ChildIdentity, a coreruntime.Candidate) CoreFacts {
	t.Helper()
	base := t.TempDir()
	config := filepath.Join(base, "config.toml")
	state := filepath.Join(base, "state")
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("schema_version = 4\n[server]\ndata_addr = \"127.0.0.1:1\"\ncontrol_addr = \"127.0.0.1:1\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	facts := CoreFacts{Identity: lifecycle.Identity{PID: ownership.PID, StartedAt: ownership.StartedAt + 1000}, Build: a.Build,
		Formats: a.Formats, ControlContract: lifecycle.ControlContract{Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1},
		Phase: lifecycle.PhaseRunning, Gate: lifecycle.GateView{Phase: lifecycle.PhaseRunning, Ready: true},
		LaunchFingerprint: lifecycle.LaunchFingerprint(a.Build.BinarySHA256, a.Build, a.Formats, config, state)}
	if err := s.host.BindCoreFacts(ownership, facts); err != nil {
		t.Fatal(err)
	}
	commitPolicyTarget(t, s, &lifecycle.LaunchTarget{ConfigPath: config, StateDir: state, Source: "verified-app", CandidateID: a.CandidateID})
	return facts
}

// TestRestartProofFixtureStaysWithinAdmissionBudget guards the fixture cost that
// manual-restart admission re-verifies inside its production ACK budget.
func TestRestartProofFixtureStaysWithinAdmissionBudget(t *testing.T) {
	paths, _ := actualRuntimeRoot(t)
	candidate := stagePolicyCandidate(t, restartProofRouter(t), paths, strings.Repeat("f", 40), lifecycle.Pairing{})
	info, err := os.Stat(candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	// The fixture must stay small enough that repeated full-byte verification
	// keeps its normal cost far below the 2.75s admission deadline. The former
	// 23 MiB test-binary fixture crossed that deadline on a loaded full suite.
	const maxRestartProofFixture = 4 << 20
	if info.Size() > maxRestartProofFixture {
		t.Fatalf("restart proof fixture is %d bytes (limit %d); admission will become wall-clock dependent",
			info.Size(), maxRestartProofFixture)
	}
	raw, err := os.ReadFile(candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := restartProofRouterSigned(raw)
	if err != nil {
		t.Fatal(err)
	}
	if signed {
		t.Fatal("restart proof fixture is signed; admission would spawn codesign inside the ACK budget")
	}
}

func stageCustomRestartProof(t *testing.T, router string, paths platform.RuntimePaths) coreruntime.Candidate {
	t.Helper()
	settings := filepath.Join(t.TempDir(), "settings.json")
	raw, err := json.Marshal(map[string]any{"schema_version": 1, "revision": "0", "router_path": router})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, raw, 0600); err != nil {
		t.Fatal(err)
	}
	candidate, err := coreruntime.StageCustom(context.Background(), settings, paths)
	if err != nil {
		t.Fatal(err)
	}
	return candidate
}

func TestFirstAEmptyIncomingPairSchedulesVerifiedB(t *testing.T) {
	router := buildActualRouter(t)
	paths, root := actualRuntimeRoot(t)
	a := stagePolicyCandidate(t, router, paths, strings.Repeat("1", 40), lifecycle.Pairing{})
	b := stagePolicyCandidate(t, router, paths, strings.Repeat("2", 40), lifecycle.Pairing{SourceBuildID: a.Build.BuildID, Evidence: "verified-A-B-and-B-A"})
	before, err := os.ReadFile(a.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	f := newPolicyCoreFixture(t, paths, a.Build)
	cleanup, err := platform.WriteTestInstance(root, f.instance())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	opts := testOptions(t, nil)
	opts.Paths = paths
	s, _ := newTestServer(t, opts)
	commitPolicyTarget(t, s, f.launchTarget(a))
	source, target, previous, _, err := s.buildSchedule(context.Background(), s.currentJournal(), b.CandidateID, &f.identity)
	if err != nil {
		t.Fatalf("first A cannot schedule paired B: %v", err)
	}
	if source.Build != a.Build || target.SourceBuildID != a.Build.BuildID || previous == nil || previous.SourceBuildID != a.Build.BuildID {
		t.Fatalf("wrong transaction source: source=%+v target=%+v previous=%+v", source, target, previous)
	}
	after, err := os.ReadFile(a.ManifestPath)
	if err != nil || string(before) != string(after) {
		t.Fatal("first A manifest changed")
	}
	// Real staged manifests and real Compatible, with only process/HTTP effects
	// scripted: B fails before activation, then the exact first A restores once.
	h := newEngineHarness(t)
	h.engine.loadTarget, h.engine.loadSource = loadVerifiedTarget, loadVerifiedSource
	h.engine.compatible, h.engine.configDigest = coreruntime.Compatible, readConfigDigest
	op := lifecycle.OperationID("77112233445566778899001122334503")
	_, _, err = h.commit(ScheduleIdleEvent{OperationID: op, ExpectedRevision: h.current().Revision, Source: source, Target: target, PreviousVersion: previous, LaunchTarget: f.launchTarget(a)})
	if err != nil {
		t.Fatal(err)
	}
	h.host.live = &source.Identity
	h.host.verified = true
	sourceLifecycle := liveLifecycle(source.Identity, source.Build, source.LaunchFingerprint, lifecycle.PhaseRunning, nil)
	sourceLifecycle.Formats = target.Formats
	h.setLifecycle(sourceLifecycle)
	h.step()
	h.host.exited = true
	h.release.Receipt = lifecycle.ExitReceipt{Version: ExitReceiptVersion, OperationID: op, Identity: source.Identity, Build: source.Build, LaunchFingerprint: source.LaunchFingerprint, Mode: lifecycle.ExitModeMaintenance, Clean: true}
	lc := liveLifecycle(testIdentity('t'), target.Build, target.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
	lc.Formats = target.Formats
	h.started[op] = lc
	h.step()
	h.host.exited = true
	h.release.TargetExited = true
	lc = liveLifecycle(testIdentity('p'), previous.Build, previous.LaunchFingerprint, lifecycle.PhaseAwaitingActivation, &op)
	lc.Formats = previous.Formats
	h.started[op] = lc
	h.step()
	h.step()
	h.step()
	if got := h.current(); got.Job.State != StateRestored || !got.Job.RestoreAttempted || h.host.StartCount() != 2 {
		t.Fatalf("first A restore=%+v starts=%d", got.Job, h.host.StartCount())
	}
	after, err = os.ReadFile(a.ManifestPath)
	if err != nil || string(before) != string(after) {
		t.Fatal("restore changed first A manifest")
	}
}

func TestManualDifferentBytesEqualVersionUnpairedRefusesBeforeAccept(t *testing.T) {
	router := buildActualRouter(t)
	// Both valid Mach-O fixtures receive the same package version/commit;
	// differing compiled bytes must still be treated as a replacement.
	other := buildActualRouterVersion(t, "0.1.0+different-bytes")
	paths, root := actualRuntimeRoot(t)
	a := stagePolicyCandidate(t, router, paths, strings.Repeat("1", 40), lifecycle.Pairing{})
	b := stagePolicyCandidate(t, other, paths, strings.Repeat("1", 40), lifecycle.Pairing{})
	if a.Build.BinarySHA256 == b.Build.BinarySHA256 || a.Build.Version != b.Build.Version || a.Build.Commit != b.Build.Commit {
		t.Fatal("fixture does not distinguish bytes at equal version/commit")
	}
	f := newPolicyCoreFixture(t, paths, a.Build)
	cleanup, err := platform.WriteTestInstance(root, f.instance())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	opts := testOptions(t, nil)
	opts.Paths = paths
	s, _ := newTestServer(t, opts)
	// The mutable journal already names B; actual authenticated A still owns
	// replacement compatibility and must not be inferred from that candidate ID.
	rev := commitPolicyTarget(t, s, f.launchTarget(b))
	r := s.Handle(context.Background(), restartRequest("77112233445566778899001122334455", rev, f.identity, b.CandidateID))
	if r.Error == nil || r.Error.Code != lifecycle.CodeUnsupported {
		t.Fatalf("unpaired equal-version different bytes accepted: %+v", r)
	}
	j := s.currentJournal()
	if j.Revision != rev || j.ManualStop != nil || j.Execution != nil || opts.Host.StartCount() != 0 {
		t.Fatalf("refusal changed source state: %+v", j)
	}
	if facts, err := ReadCoreFacts(context.Background(), f.configPath, f.stateDir); err != nil || facts.Identity != f.identity {
		t.Fatalf("source no longer serving: %+v %v", facts, err)
	}
}

func TestManualRestartFreezesProofAtEveryEffectBoundary(t *testing.T) {
	for _, boundary := range []string{"preaccept", "prestop", "postexit", "prelaunch"} {
		for _, changed := range []string{"manifest", "config", "binary", "target", "state-directory"} {
			t.Run(boundary+"/"+changed, func(t *testing.T) {
				opts := testOptions(t, nil)
				opts.WaitExit = func(context.Context, lifecycle.Identity, time.Duration) (int, error) { return 0, nil }
				s, _ := newTestServer(t, opts)
				child := startReadyCore(t, context.Background(), opts.Host)
				t.Cleanup(func() { cleanupTestOwnedPID(t, int(child.PID)) })
				facts, candidate := bindOwnedRestartProof(t, s, child)
				var starts atomic.Int32
				s.testStartCandidate = func(context.Context, string) error { starts.Add(1); return nil }
				s.testRestartBoundary = func(at string) {
					if at != boundary {
						return
					}
					j := s.currentJournal()
					switch changed {
					case "manifest":
						path := filepath.Join(opts.Paths.VersionsDir, candidate, platform.RuntimeManifestName)
						raw, err := os.ReadFile(path)
						if err != nil {
							t.Error(err)
							return
						}
						if err := os.WriteFile(path, append(raw, ' '), 0600); err != nil {
							t.Error(err)
						}
					case "binary":
						if err := os.WriteFile(filepath.Join(opts.Paths.VersionsDir, candidate, platform.CoreExecutableName), []byte("changed"), 0700); err != nil {
							t.Error(err)
						}
					case "config":
						raw, err := os.ReadFile(j.LaunchTarget.ConfigPath)
						if err != nil {
							t.Error(err)
							return
						}
						if err := os.WriteFile(j.LaunchTarget.ConfigPath, append(raw, '\n'), 0600); err != nil {
							t.Error(err)
						}
					case "target":
						seedServerJournal(t, s, func(j *Journal) { j.LaunchTarget.CandidateID = "changed-candidate" })
					case "state-directory":
						if err := os.Rename(j.LaunchTarget.StateDir, j.LaunchTarget.StateDir+"-old"); err != nil {
							t.Error(err)
							return
						}
						if err := os.Mkdir(j.LaunchTarget.StateDir, 0700); err != nil {
							t.Error(err)
						}
					}
				}
				rev := s.currentJournal().Revision
				req := restartRequest("77112233445566778899001122334466", rev, facts.Identity, candidate)
				r := s.Handle(context.Background(), req)
				if boundary == "preaccept" {
					if r.Error == nil {
						t.Fatal("changed preaccept proof accepted")
					}
					if s.currentJournal().ManualStop != nil {
						t.Fatal("refusal stopped source")
					}
				} else {
					replyAccepted(t, r)
					waitFor(t, 3*time.Second, func() bool {
						for _, row := range s.currentJournal().RecentCommands {
							if row.ID == req.ID {
								return row.State == lifecycle.CommandFailed
							}
						}
						return false
					})
				}
				if starts.Load() != 0 {
					t.Fatal("changed captured proof launched successor")
				}
				if boundary == "preaccept" || boundary == "prestop" {
					if _, sent := opts.Host.StopElapsed(req.ID, facts.Identity); sent {
						t.Fatal("invalid proof sent stop")
					}
				}
			})
		}
	}
}

func TestManualRestartDedupPrecedesProofAndConcurrentAcceptance(t *testing.T) {
	opts := testOptions(t, nil)
	s, _ := newTestServer(t, opts)
	child := startReadyCore(t, context.Background(), opts.Host)
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(child.PID)) })
	facts, candidate := bindOwnedRestartProof(t, s, child)
	entered, release := make(chan struct{}), make(chan struct{})
	var workers atomic.Int32
	s.testRestartBoundary = func(at string) {
		if at == "prestop" {
			workers.Add(1)
			close(entered)
			<-release
		}
	}
	req := restartRequest("77112233445566778899001122334477", s.currentJournal().Revision, facts.Identity, candidate)
	results := make(chan lifecycle.Reply, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); results <- s.Handle(context.Background(), req) }()
	}
	wg.Wait()
	close(results)
	var accepted lifecycle.Revision
	for r := range results {
		a := replyAccepted(t, r)
		if accepted != 0 && a.AcceptedRevision != accepted {
			t.Fatal("duplicate accepted twice")
		}
		accepted = a.AcceptedRevision
	}
	<-entered
	if err := os.Remove(filepath.Join(opts.Paths.VersionsDir, candidate, platform.CoreExecutableName)); err != nil {
		t.Fatal(err)
	}
	if a := replyAccepted(t, s.Handle(context.Background(), req)); a.AcceptedRevision != accepted {
		t.Fatal("retained ACK changed")
	}
	conflict := req
	copyPayload := *req.Payload.(*lifecycle.RestartNowPayload)
	copyPayload.CandidateID = "missing"
	conflict.Payload = &copyPayload
	if r := s.Handle(context.Background(), conflict); r.Error == nil || r.Error.Code != lifecycle.CodeRequestIDConflict {
		t.Fatalf("digest conflict lost precedence: %+v", r)
	}
	stale := req
	stale.ID = "77112233445566778899001122334488"
	if r := s.Handle(context.Background(), stale); r.Error == nil || r.Error.Code != lifecycle.CodeRevisionConflict {
		t.Fatalf("revision lost precedence: %+v", r)
	}
	close(release)
	waitFor(t, 3*time.Second, func() bool {
		return s.currentJournal().ManualStop != nil && s.currentJournal().ManualStop.RestartAborted
	})
	if workers.Load() != 1 {
		t.Fatalf("duplicate workers=%d", workers.Load())
	}
}

func TestManualRestartProofWaitDoesNotHoldArbitration(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0))
	opts := testOptions(t, clock)
	waitRelease := make(chan struct{})
	opts.WaitExit = func(context.Context, lifecycle.Identity, time.Duration) (int, error) { <-waitRelease; return 0, nil }
	s, _ := newTestServer(t, opts)
	child := startReadyCore(t, context.Background(), opts.Host)
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(child.PID)) })
	facts, candidate := bindOwnedRestartProof(t, s, child)
	entered, release := make(chan struct{}), make(chan struct{})
	s.testRestartBoundary = func(at string) {
		if at == "preaccept" {
			close(entered)
			<-release
		}
	}
	req := restartRequest("77112233445566778899001122334499", s.currentJournal().Revision, facts.Identity, candidate)
	done := make(chan lifecycle.Reply, 1)
	go func() { done <- s.Handle(context.Background(), req) }()
	<-entered
	status := replyStatus(t, s.Handle(context.Background(), statusRequest()))
	stopID := lifecycle.OperationID("77112233445566778899001122334500")
	replyAccepted(t, s.Handle(context.Background(), stopRequest(stopID, status.Revision, facts.Identity)))
	waitFor(t, 3*time.Second, func() bool { _, sent := opts.Host.StopElapsed(stopID, facts.Identity); return sent })
	clock.Advance(36 * time.Second)
	status = replyStatus(t, s.Handle(context.Background(), statusRequest()))
	replyAccepted(t, s.Handle(context.Background(), forceRequest("77112233445566778899001122334501", status.Revision, facts.Identity, stopID)))
	close(release)
	r := <-done
	if r.Error == nil || r.Error.Code != lifecycle.CodeRevisionConflict {
		t.Fatalf("late proof rebased: %+v", r)
	}
	close(waitRelease)
}

func TestManualRestartCustomOwnedExactBytesNeedsNoPair(t *testing.T) {
	opts := testOptions(t, nil)
	opts.WaitExit = func(context.Context, lifecycle.Identity, time.Duration) (int, error) { return 0, nil }
	s, _ := newTestServer(t, opts)
	child := startReadyCore(t, context.Background(), opts.Host)
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(child.PID)) })
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	a := stageCustomRestartProof(t, executable, opts.Paths)
	facts := bindOwnedRestartCandidate(t, s, child, a)
	seedServerJournal(t, s, func(j *Journal) { j.LaunchTarget.CandidateID = "prepared-other-build" })
	var starts atomic.Int32
	s.testStartCandidate = func(context.Context, string) error { starts.Add(1); return nil }
	id := lifecycle.OperationID("77112233445566778899001122334502")
	replyAccepted(t, s.Handle(context.Background(), restartRequest(id, s.currentJournal().Revision, facts.Identity, a.CandidateID)))
	waitFor(t, 3*time.Second, func() bool {
		for _, row := range s.currentJournal().RecentCommands {
			if row.ID == id {
				return row.State == lifecycle.CommandCompleted
			}
		}
		return false
	})
	if a.AutoEligible || starts.Load() != 1 {
		t.Fatal("same-byte custom restart required official pairing")
	}
}

func TestManualReplacementRequiresActualSourceAndCompatibleManifest(t *testing.T) {
	router := restartProofRouter(t)
	for _, changed := range []string{"missing-pair", "wrong-pair", "format", "router-target-old", "router-target-new", "migration", "target-capability", "source-missing", "fingerprint", "source-class"} {
		t.Run(changed, func(t *testing.T) {
			paths, root := actualRuntimeRoot(t)
			a := stagePolicyCandidate(t, router, paths, strings.Repeat("1", 40), lifecycle.Pairing{})
			b := stagePolicyCandidate(t, router, paths, strings.Repeat("2", 40), lifecycle.Pairing{SourceBuildID: a.Build.BuildID, Evidence: "verified-pair"})
			fixture := newPolicyCoreFixture(t, paths, a.Build)
			cleanup, err := platform.WriteTestInstance(root, fixture.instance())
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			candidate, manifest, err := coreruntime.LoadCandidate(b.Path)
			if err != nil {
				t.Fatal(err)
			}
			path := candidate.ManifestPath
			switch changed {
			case "missing-pair":
				manifest.Pairing = lifecycle.Pairing{}
			case "wrong-pair":
				manifest.Pairing.SourceBuildID = b.Build.BuildID
			case "format":
				manifest.Formats.ConfigTOML = "different-config-format"
			case "router-target-old":
				// The previous build's router identity must not be accepted as
				// the replacement target: an automatic downgrade is refused.
				manifest.Formats.RouterJSON = "router-json-v7+system-one-v1"
			case "router-target-new":
				// A future identity is not silently accepted either; only the
				// exact build formats may replace the running source.
				manifest.Formats.RouterJSON = "router-json-v7+system-one-v1+key-enc-v2"
			case "migration":
				manifest.Formats.MigrationLedgerSHA256 = strings.Repeat("f", 64)
			case "target-capability":
				manifest.Capabilities = []string{lifecycle.CapabilityIdleStop}
			case "source-missing":
				if err := os.Remove(a.Path); err != nil {
					t.Fatal(err)
				}
			case "fingerprint":
				fixture.fingerprint = "unbound-fingerprint"
			case "source-class":
				_, manifest, err = coreruntime.LoadCandidate(a.Path)
				if err != nil {
					t.Fatal(err)
				}
				manifest.AutoEligible = false
				path = a.ManifestPath
			}
			if changed != "source-missing" && changed != "fingerprint" {
				raw, err := json.Marshal(manifest)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			opts := testOptions(t, nil)
			opts.Paths = paths
			s, _ := newTestServer(t, opts)
			rev := commitPolicyTarget(t, s, fixture.launchTarget(b))
			r := s.Handle(context.Background(), restartRequest("77112233445566778899001122334507", rev, fixture.identity, b.CandidateID))
			want := lifecycle.CodeUnsupported
			if changed == "fingerprint" {
				want = lifecycle.CodeCoreIdentityMismatch
			}
			if r.Error == nil || r.Error.Code != want || s.currentJournal().Revision != rev || s.currentJournal().ManualStop != nil {
				t.Fatalf("unsafe replacement accepted/mutated: error_code=%s revision_unchanged=%t manual_stop_absent=%t", func() string {
					if r.Error == nil {
						return "<nil>"
					}
					return r.Error.Code
				}(), s.currentJournal().Revision == rev, s.currentJournal().ManualStop == nil)
			}
		})
	}
}

func TestRetainedRestartFactsAreExactRunningOwnedAndIndependent(t *testing.T) {
	opts := testOptions(t, nil)
	s, _ := newTestServer(t, opts)
	child := startReadyCore(t, context.Background(), opts.Host)
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(child.PID)) })
	facts, _ := bindOwnedRestartProof(t, s, child)
	id := lifecycle.OperationID("77112233445566778899001122334508")
	facts.Gate.ActivatedOperationID = &id
	facts.Capabilities = []string{lifecycle.CapabilityIdleStop}
	if err := opts.Host.BindCoreFacts(child, facts); err != nil {
		t.Fatal(err)
	}
	wrong := facts.Identity
	wrong.StartedAt++
	if _, ok := opts.Host.retainedCoreFacts(wrong); ok {
		t.Fatal("retained facts accepted wrong identity")
	}
	snapshot, ok := opts.Host.retainedCoreFacts(facts.Identity)
	if !ok {
		t.Fatal("running owned facts unavailable")
	}
	*snapshot.Gate.ActivatedOperationID = "77112233445566778899001122334509"
	snapshot.Capabilities[0] = "changed"
	again, ok := opts.Host.retainedCoreFacts(facts.Identity)
	if !ok || *again.Gate.ActivatedOperationID != "77112233445566778899001122334508" || again.Capabilities[0] != lifecycle.CapabilityIdleStop {
		t.Fatal("snapshot aliases retained authority")
	}
	facts.Phase = lifecycle.PhaseAwaitingActivation
	if err := opts.Host.BindCoreFacts(child, facts); err != nil {
		t.Fatal(err)
	}
	if _, ok := opts.Host.retainedCoreFacts(facts.Identity); ok {
		t.Fatal("non-running retained facts authorized restart")
	}
}
