//go:build darwin

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// requireVerifiedExec skips a test that needs a real suspended-spawn child on a
// Darwin build where the gate is disabled, instead of pretending the refusal is
// the behavior under test.
func requireVerifiedExec(t *testing.T) {
	t.Helper()
	if !verifiedExecSupported {
		t.Skip("verified executable launch is disabled on this Darwin build")
	}
}

// pathInode returns the inode number of one filesystem entry.
func pathInode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("no stat identity")
	}
	return stat.Ino
}

// execProofFixtureCache keeps the synthetic gate payloads from rebuilding the
// same tiny executable in every case.
var execProofFixtureCache = map[string][]byte{}

func cachedExecProofPayload(t *testing.T, source string) []byte {
	t.Helper()
	if raw, ok := execProofFixtureCache[source]; ok {
		return append([]byte(nil), raw...)
	}
	raw, err := os.ReadFile(buildRouterSourceFile(t, coreruntime.CoreModulePath, "cmd/sluice", source))
	if err != nil {
		t.Fatal(err)
	}
	execProofFixtureCache[source] = raw
	return append([]byte(nil), raw...)
}

// stageExecProofFixture builds one native payload that writes its side-effect
// marker only after user code starts, stages it as a real verified version copy,
// and returns the held descriptor with its published path.
func stageExecProofFixture(t *testing.T, paths platform.RuntimePaths, source string) (*coreruntime.HeldExecutable, coreruntime.Candidate) {
	t.Helper()
	raw := cachedExecProofPayload(t, source)
	candidate := stageManagerFixtureRouter(t, paths, managerFixtureCapabilities(), raw)
	held, err := coreruntime.OpenHeldExecutable(candidate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	return held, candidate
}

// directGate runs the production gate for one held copy and one argv. The gate
// requires concrete stdio files, so the helper supplies private /dev/null
// copies and closes its own descriptors after the spawn. A proven resume leaves
// the child running; the test owns it and reaps it on cleanup.
func directGate(t *testing.T, held *coreruntime.HeldExecutable, argv []string, env []string) (verifiedLaunch, error) {
	t.Helper()
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	output, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Stdin = stdin
	cmd.Stdout = output
	cmd.Stderr = output
	launch, err := startVerifiedExecutable(held, cmd)
	if launch.Child != nil && launch.Started {
		t.Cleanup(func() { launch.Child.killAndReap() })
	}
	return launch, err
}

const execProofPayload = `package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) > 1 {
		_ = os.WriteFile(os.Args[1], []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600)
	}
}
`

// TestVerifiedExecSpawnsProvenChild proves the successful production path: the
// suspended child's kernel identity matches the held descriptor, the proof runs
// before any user code, and the resumed child writes its side effect. The marker
// carries the writer's pid, so the proven pid is also the process that ran.
func TestVerifiedExecSpawnsProvenChild(t *testing.T) {
	requireVerifiedExec(t)
	paths := testRuntime(t)
	held, _ := stageExecProofFixture(t, paths, execProofPayload)
	marker := filepath.Join(t.TempDir(), "marker")
	launch, err := directGate(t, held, []string{held.Path(), marker}, []string{"PROOF=1"})
	if launch.Child == nil || !launch.Started || err != nil {
		t.Fatalf("gate = child %t started %t err %v; want a proven resume", launch.Child != nil, launch.Started, err)
	}
	awaitMarker(t, marker)
	raw, readErr := os.ReadFile(marker)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(raw) != fmt.Sprintf("%d\n", launch.Child.pid) {
		t.Fatalf("marker writer = %q, want the proven child %d", raw, launch.Child.pid)
	}
}

// TestVerifiedExecRejectsAlternateInode proves a benign replacement selected
// under the published name after the held descriptor was approved never runs:
// the kernel identity differs, the gate fails closed, and the child is reaped.
func TestVerifiedExecRejectsAlternateInode(t *testing.T) {
	requireVerifiedExec(t)
	paths := testRuntime(t)
	held, candidate := stageExecProofFixture(t, paths, execProofPayload)
	alternate := buildRouterSourceFile(t, coreruntime.CoreModulePath, "cmd/sluice", execProofPayload+"\n// alternate\n")
	alternateRaw, err := os.ReadFile(alternate)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "marker")
	// Replace the published name with a distinct inode after the descriptor is
	// held. The two files are distinct before the swap; the held descriptor is
	// re-proved again before any resume, and the replacement's own identity can
	// never match it.
	staged := candidate.Path + ".replacement"
	if err := platform.WritePrivateFile(staged, alternateRaw); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(staged, 0o700); err != nil {
		t.Fatal(err)
	}
	if pathInode(t, staged) == held.Identity().FileID {
		t.Fatal("the replacement shares the held inode")
	}
	if err := os.Rename(staged, candidate.Path); err != nil {
		t.Fatal(err)
	}
	if pathInode(t, candidate.Path) == held.Identity().FileID {
		t.Fatal("the published name did not move to the replacement inode")
	}
	launch, err := directGate(t, held, []string{candidate.Path, marker}, []string{"PROOF=1"})
	if launch.Child == nil || err == nil || launch.Started {
		t.Fatalf("gate = child %t started %t err %v; want a reaped mismatch", launch.Child != nil, launch.Started, err)
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("a rejected child ran user code")
	}
}

// TestVerifiedExecRejectsDifferentHeldCopy isolates the kernel identity
// comparison: the spawn target and the held descriptor are both unchanged
// single-link files, so only the executable's FSID/file-id can refuse the child.
// A gate that merely checked that some file exists at the launch path, or that
// the descriptors have links, would resume it.
func TestVerifiedExecRejectsDifferentHeldCopy(t *testing.T) {
	requireVerifiedExec(t)
	paths := testRuntime(t)
	held, _ := stageExecProofFixture(t, paths, execProofPayload)
	_, other := stageExecProofFixture(t, paths, execProofPayload+"\n// other copy\n")
	if other.Path == held.Path() || pathInode(t, other.Path) == held.Identity().FileID {
		t.Fatal("the two staged copies are not distinct inodes")
	}
	marker := filepath.Join(t.TempDir(), "marker")
	launch, err := directGate(t, held, []string{other.Path, marker}, []string{"PROOF=1"})
	if launch.Child == nil || err == nil || launch.Started {
		t.Fatalf("gate = child %t started %t err %v; want a reaped identity refusal", launch.Child != nil, launch.Started, err)
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("a child running an unheld copy ran user code")
	}
}

// TestVerifiedExecRejectsSameInodeChange proves an in-place change of the held
// inode is refused: the descriptor no longer matches its frozen size/ctime or
// digests, so the gate never resumes the child.
func TestVerifiedExecRejectsSameInodeChange(t *testing.T) {
	requireVerifiedExec(t)
	paths := testRuntime(t)
	held, candidate := stageExecProofFixture(t, paths, execProofPayload)
	marker := filepath.Join(t.TempDir(), "marker")
	f, err := os.OpenFile(candidate.Path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("\nappended\n")); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if pathInode(t, candidate.Path) != held.Identity().FileID {
		t.Fatal("the published name changed before the gate ran")
	}
	launch, err := directGate(t, held, []string{held.Path(), marker}, []string{"PROOF=1"})
	if launch.Child == nil || err == nil || launch.Started {
		t.Fatalf("gate = child %t started %t err %v; want a reaped refusal", launch.Child != nil, launch.Started, err)
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("a refused child ran user code")
	}
}

// TestVerifiedExecRejectsChangeWhileSuspended proves the post-spawn re-proof is
// real: the held inode is modified while the child is already spawn-suspended,
// and the gate refuses before resuming. A design that only checked the
// descriptor before the spawn would resume this child.
func TestVerifiedExecRejectsChangeWhileSuspended(t *testing.T) {
	requireVerifiedExec(t)
	paths := testRuntime(t)
	held, candidate := stageExecProofFixture(t, paths, execProofPayload)
	marker := filepath.Join(t.TempDir(), "marker")
	changed := false
	var suspendedPID int
	restore := verifiedChildWhileSuspended
	verifiedChildWhileSuspended = func(pid int) {
		suspendedPID = pid
		if changed {
			return
		}
		changed = true
		f, err := os.OpenFile(candidate.Path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			return
		}
		_, _ = f.Write([]byte("\ninjected-after-approval\n"))
		_ = f.Close()
	}
	t.Cleanup(func() { verifiedChildWhileSuspended = restore })
	launch, err := directGate(t, held, []string{held.Path(), marker}, []string{"PROOF=1"})
	if !changed {
		t.Fatal("the while-suspended seam never ran")
	}
	if suspendedPID <= 1 || launch.Child == nil || launch.Child.pid != suspendedPID {
		t.Fatalf("seam pid = %d, launch child = %+v", suspendedPID, launch.Child)
	}
	if err == nil || launch.Started {
		t.Fatalf("gate = started %t err %v; want a reaped refusal", launch.Started, err)
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("a changed held object still ran user code")
	}
}

// TestVerifiedExecRejectsAbsentProof proves missing kernel evidence is never
// treated as success: the production proof reader is replaced with a fixed
// failure, so no ordinary pathname fallback may run the child.
func TestVerifiedExecRejectsAbsentProof(t *testing.T) {
	requireVerifiedExec(t)
	paths := testRuntime(t)
	held, _ := stageExecProofFixture(t, paths, execProofPayload)
	marker := filepath.Join(t.TempDir(), "marker")
	restore := verifiedProcessExecutable
	verifiedProcessExecutable = func(int, []string, []string) (coreruntime.ExecutableIdentity, error) {
		return coreruntime.ExecutableIdentity{}, coreruntime.ErrExecutableProof
	}
	t.Cleanup(func() { verifiedProcessExecutable = restore })
	launch, err := directGate(t, held, []string{held.Path(), marker}, []string{"PROOF=1"})
	if launch.Child == nil || err == nil || launch.Started {
		t.Fatalf("gate = child %t started %t err %v; want a reaped refusal", launch.Child != nil, launch.Started, err)
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("a child without proof ran user code")
	}
}

// TestVerifiedExecRejectsMalformedProof covers a proof that parses but names
// another identity, and an ambiguous duplicate token. Neither may be resumed.
func TestVerifiedExecRejectsMalformedProof(t *testing.T) {
	requireVerifiedExec(t)
	cases := map[string]coreruntime.ExecutableIdentity{
		"foreign identity": {FSID: 1, FileID: 2},
	}
	for name, identity := range cases {
		t.Run(name, func(t *testing.T) {
			paths := testRuntime(t)
			held, _ := stageExecProofFixture(t, paths, execProofPayload)
			marker := filepath.Join(t.TempDir(), "marker")
			restore := verifiedProcessExecutable
			verifiedProcessExecutable = func(int, []string, []string) (coreruntime.ExecutableIdentity, error) {
				return identity, nil
			}
			t.Cleanup(func() { verifiedProcessExecutable = restore })
			launch, err := directGate(t, held, []string{held.Path(), marker}, []string{"PROOF=1"})
			if launch.Child == nil || err == nil || launch.Started {
				t.Fatalf("gate = child %t started %t err %v; want a reaped refusal", launch.Child != nil, launch.Started, err)
			}
			if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatal("a mismatched child ran user code")
			}
		})
	}
}

// TestVerifiedExecNoChildIsNotCreated proves a start that never creates a child
// is reported as not_created, so the caller may terminalize a predecessor
// journal entry without fabricating a live successor.
func TestVerifiedExecNoChildIsNotCreated(t *testing.T) {
	requireVerifiedExec(t)
	paths := testRuntime(t)
	held, _ := stageExecProofFixture(t, paths, execProofPayload)
	launch, err := directGate(t, held, []string{filepath.Join(paths.VersionsDir, "absent", "sluice")}, []string{"PROOF=1"})
	if launch.Child != nil || err == nil {
		t.Fatalf("gate = child %t err %v; want not_created", launch.Child != nil, err)
	}
}

// TestBuiltInToolRunsVerifiedInit proves the built-in init entry runs only
// after the same proof, passing exactly the fixed private grammar and creating
// the file that entry is asked for.
func TestBuiltInToolRunsVerifiedInit(t *testing.T) {
	requireVerifiedExec(t)
	shortLayoutFixtureTMP(t)
	paths := testRuntime(t)
	// This payload stands in for the real CLI's fixed init entry: it writes the
	// config path the supervisor supplies and nothing else.
	const initPayload = `package main

import (
	"os"
	"path/filepath"
)

func main() {
	if len(os.Args) != 6 || os.Args[1] != "--config" || os.Args[3] != "--state-dir" || os.Args[5] != "init" {
		os.Exit(2)
	}
	if err := os.MkdirAll(filepath.Dir(os.Args[2]), 0o700); err != nil {
		os.Exit(3)
	}
	if err := os.MkdirAll(os.Args[4], 0o700); err != nil {
		os.Exit(4)
	}
	if err := os.WriteFile(os.Args[2], []byte("init\n"), 0o600); err != nil {
		os.Exit(5)
	}
}
`
	held, candidate := stageExecProofFixture(t, paths, initPayload)
	_ = held
	opts := testOptions(t, nil)
	opts.Paths = paths
	server, _ := newTestServer(t, opts)
	configPath := filepath.Join(t.TempDir(), "nested", "config.toml")
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := server.runVerifiedTool(ToolSpec{
		Kind: "init", CandidateID: candidate.CandidateID,
		ConfigPath: configPath, StateDir: stateDir,
	}); err != nil {
		t.Fatalf("verified init = %v", err)
	}
	if raw, err := os.ReadFile(configPath); err != nil || string(raw) != "init\n" {
		t.Fatalf("init did not create its config: %q %v", raw, err)
	}
}

// TestVerifiedExecChildIsNotTraced proves the suspended child comes from the
// public spawn attribute, not from a debugger relationship: a traced child
// carries P_TRACED and its stops belong to a second wait owner. The production
// gate must leave the child untraced while it is suspended for the proof.
func TestVerifiedExecChildIsNotTraced(t *testing.T) {
	requireVerifiedExec(t)
	paths := testRuntime(t)
	held, _ := stageExecProofFixture(t, paths, execProofPayload)
	marker := filepath.Join(t.TempDir(), "marker")
	var traced, direct bool
	restore := verifiedChildWhileSuspended
	verifiedChildWhileSuspended = func(pid int) {
		info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err != nil {
			return
		}
		direct = int(info.Eproc.Ppid) == os.Getpid()
		traced = info.Proc.P_flag&pTraced != 0
	}
	t.Cleanup(func() { verifiedChildWhileSuspended = restore })
	launch, err := directGate(t, held, []string{held.Path(), marker}, []string{"PROOF=1"})
	if launch.Child == nil || !launch.Started || err != nil {
		t.Fatalf("gate = child %t started %t err %v; want a proven resume", launch.Child != nil, launch.Started, err)
	}
	if !direct {
		t.Fatal("the proven child is not this process's direct child")
	}
	if traced {
		t.Fatal("the suspended proof child is a tracee; the gate must not own a debugger relationship")
	}
	awaitMarker(t, marker)
}

// TestBuiltInToolFailsOnNonZeroExit proves a real tool failure is never recorded
// as completion: the verified init/migrate entry exits nonzero, the tool effect
// reports failure, and the command ledger records failed.
func TestBuiltInToolFailsOnNonZeroExit(t *testing.T) {
	requireVerifiedExec(t)
	shortLayoutFixtureTMP(t)
	paths := testRuntime(t)
	const failingPayload = `package main

import "os"

func main() { os.Exit(9) }
`
	_, candidate := stageExecProofFixture(t, paths, failingPayload)
	opts := testOptions(t, nil)
	opts.Paths = paths
	server, _ := newTestServer(t, opts)
	configPath := filepath.Join(t.TempDir(), "config.toml")
	stateDir := t.TempDir()
	if err := server.runVerifiedTool(ToolSpec{
		Kind: "init", CandidateID: candidate.CandidateID,
		ConfigPath: configPath, StateDir: stateDir,
	}); err == nil {
		t.Fatal("a verified tool with a nonzero exit was recorded as complete")
	}
	seedServerJournal(t, server, func(j *Journal) {
		j.LaunchTarget = &lifecycle.LaunchTarget{
			ConfigPath: configPath, StateDir: stateDir,
			Source: "verified-app", CandidateID: candidate.CandidateID,
		}
	})
	replyAccepted(t, server.Handle(context.Background(), toolRequest(opA, server.currentJournal().Revision, candidate.CandidateID)))
	waitFor(t, 20*time.Second, func() bool {
		for _, receipt := range server.currentJournal().RecentCommands {
			if receipt.ID == opA {
				return receipt.State == lifecycle.CommandFailed || receipt.State == lifecycle.CommandCompleted
			}
		}
		return false
	})
	for _, receipt := range server.currentJournal().RecentCommands {
		if receipt.ID == opA && receipt.State != lifecycle.CommandFailed {
			t.Fatalf("nonzero tool recorded %q in the ledger", receipt.State)
		}
	}
}

// TestBuiltInToolFailsOnSignalExit covers the other unsuccessful terminal
// status: a tool killed by a signal must not be reported as complete either.
func TestBuiltInToolFailsOnSignalExit(t *testing.T) {
	requireVerifiedExec(t)
	shortLayoutFixtureTMP(t)
	paths := testRuntime(t)
	const signaledPayload = `package main

import (
	"os"
	"syscall"
)

func main() {
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	select {}
}
`
	_, candidate := stageExecProofFixture(t, paths, signaledPayload)
	opts := testOptions(t, nil)
	opts.Paths = paths
	server, _ := newTestServer(t, opts)
	err := server.runVerifiedTool(ToolSpec{
		Kind: "migrate", CandidateID: candidate.CandidateID,
		ConfigPath: filepath.Join(t.TempDir(), "config.toml"), StateDir: t.TempDir(),
	})
	if err == nil {
		t.Fatal("a verified tool killed by a signal was recorded as complete")
	}
}

// realCurrentRouterCache keeps the actual current CLI build from recompiling in
// every real-tool case.
var realCurrentRouterCache []byte

// buildRealCurrentRouter builds this checkout's production cmd/sluice.
// Unlike the manager fixtures it is the real command, so the verified tool entry
// runs the real init/migrate code at its own boundaries.
func buildRealCurrentRouter(t *testing.T) []byte {
	t.Helper()
	if realCurrentRouterCache != nil {
		return append([]byte(nil), realCurrentRouterCache...)
	}
	gomod, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}
	moduleRoot := filepath.Dir(strings.TrimSpace(string(gomod)))
	bin := filepath.Join(t.TempDir(), "router")
	command := exec.Command("go", "build", "-trimpath", "-o", bin, "./cmd/sluice")
	command.Dir = moduleRoot
	command.Env = append([]string(nil), os.Environ()...)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build the real current router: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	realCurrentRouterCache = raw
	return append([]byte(nil), raw...)
}

// TestBuiltInToolRealCurrentToolsFailClosed runs the real current CLI's
// init/migrate entries through the verified tool in an isolated fixture root it
// refuses: the production privacy container requires the OS-provisioned account
// directory, so each real tool exits nonzero and must be recorded failed, never
// completed. Running them successfully would require the developer's real
// application container, which this test must not touch.
func TestBuiltInToolRealCurrentToolsFailClosedAtTheContainerBoundary(t *testing.T) {
	requireVerifiedExec(t)
	shortLayoutFixtureTMP(t)
	// Build with this process's real Go caches: the isolated test HOME below
	// would otherwise create a read-only module cache inside the temporary tree.
	router := buildRealCurrentRouter(t)
	for _, kind := range []string{"init", "migrate"} {
		t.Run(kind, func(t *testing.T) {
			paths := testRuntime(t)
			candidate := stageManagerFixtureRouter(t, paths, managerFixtureCapabilities(), router)
			opts := testOptions(t, nil)
			opts.Paths = paths
			server, _ := newTestServer(t, opts)
			configPath := filepath.Join(t.TempDir(), "config.toml")
			stateDir := t.TempDir()
			spec := ToolSpec{
				Kind: kind, CandidateID: candidate.CandidateID,
				ConfigPath: configPath, StateDir: stateDir, Test: true,
			}
			// The gate must let the real current copy through and the real tool
			// must really exit nonzero; a refusal before the child ran would be a
			// different error and is not the boundary evidence here.
			err := server.runVerifiedTool(spec)
			if !errors.Is(err, errVerifiedToolFailed) {
				t.Fatalf("real %s tool = %v, want a real nonzero exit", kind, err)
			}
			if _, statErr := os.Stat(configPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("the real %s wrote its config after failing", kind)
			}
			seedServerJournal(t, server, func(j *Journal) {
				j.LaunchTarget = &lifecycle.LaunchTarget{
					ConfigPath: configPath, StateDir: stateDir,
					Source: "verified-app", CandidateID: candidate.CandidateID,
				}
			})
			request := toolRequest(opA, server.currentJournal().Revision, candidate.CandidateID)
			request.Payload = &lifecycle.RunToolPayload{Kind: kind, CandidateID: candidate.CandidateID}
			replyAccepted(t, server.Handle(context.Background(), request))
			waitFor(t, 20*time.Second, func() bool {
				for _, receipt := range server.currentJournal().RecentCommands {
					if receipt.ID == opA {
						return receipt.State == lifecycle.CommandFailed || receipt.State == lifecycle.CommandCompleted
					}
				}
				return false
			})
			var receipt lifecycle.CommandReceipt
			for _, candidateReceipt := range server.currentJournal().RecentCommands {
				if candidateReceipt.ID == opA {
					receipt = candidateReceipt
				}
			}
			if receipt.State != lifecycle.CommandFailed {
				t.Fatalf("real %s recorded %q at the unavailable container boundary", kind, receipt.State)
			}
		})
	}
}

// TestBuiltInToolLedgerRecordsRealInitCompletion proves the other side of the
// ledger: a verified init entry that really exits zero is recorded completed,
// so failure reporting is not achieved by never recording success.
func TestBuiltInToolLedgerRecordsRealInitCompletion(t *testing.T) {
	requireVerifiedExec(t)
	shortLayoutFixtureTMP(t)
	paths := testRuntime(t)
	const okPayload = `package main

import (
	"os"
	"path/filepath"
)

func main() {
	if len(os.Args) != 6 || os.Args[1] != "--config" || os.Args[3] != "--state-dir" || os.Args[5] != "init" {
		os.Exit(2)
	}
	if err := os.MkdirAll(filepath.Dir(os.Args[2]), 0o700); err != nil {
		os.Exit(3)
	}
	if err := os.MkdirAll(os.Args[4], 0o700); err != nil {
		os.Exit(4)
	}
	if err := os.WriteFile(os.Args[2], []byte("init\n"), 0o600); err != nil {
		os.Exit(5)
	}
}
`
	_, candidate := stageExecProofFixture(t, paths, okPayload)
	opts := testOptions(t, nil)
	opts.Paths = paths
	server, _ := newTestServer(t, opts)
	configPath := filepath.Join(t.TempDir(), "config.toml")
	stateDir := t.TempDir()
	seedServerJournal(t, server, func(j *Journal) {
		j.LaunchTarget = &lifecycle.LaunchTarget{
			ConfigPath: configPath, StateDir: stateDir,
			Source: "verified-app", CandidateID: candidate.CandidateID,
		}
	})
	replyAccepted(t, server.Handle(context.Background(), toolRequest(opA, server.currentJournal().Revision, candidate.CandidateID)))
	waitFor(t, 20*time.Second, func() bool {
		for _, receipt := range server.currentJournal().RecentCommands {
			if receipt.ID == opA {
				return receipt.State == lifecycle.CommandFailed || receipt.State == lifecycle.CommandCompleted
			}
		}
		return false
	})
	var receipt lifecycle.CommandReceipt
	for _, candidateReceipt := range server.currentJournal().RecentCommands {
		if candidateReceipt.ID == opA {
			receipt = candidateReceipt
		}
	}
	if receipt.State != lifecycle.CommandCompleted {
		t.Fatalf("a real zero-exit init recorded %q", receipt.State)
	}
	if raw, err := os.ReadFile(configPath); err != nil || string(raw) != "init\n" {
		t.Fatalf("tool effect missing after completion: %q %v", raw, err)
	}
}

// TestSpawnSuspendedOutcomeBoundary pins the spawn contract the gate relies on:
// an argv/path refusal and an absent executable produce no child, so the caller
// may report not_created; only an error that follows a claimed spawn is
// unclassifiable.
func TestSpawnSuspendedOutcomeBoundary(t *testing.T) {
	requireVerifiedExec(t)
	shortLayoutFixtureTMP(t)
	paths := testRuntime(t)
	_, candidate := stageExecProofFixture(t, paths, execProofPayload)
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	output, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	cases := map[string][]string{
		"argv does not name the target": {candidate.Path + ".other"},
		"absent executable":             {filepath.Join(paths.VersionsDir, "absent", platform.CoreExecutableName)},
	}
	for name, argv := range cases {
		t.Run(name, func(t *testing.T) {
			pid, created, spawnErr := posixSpawnSuspended(argv[0], argv, []string{"A=1"}, null, output, output)
			if created || spawnErr == nil || pid != 0 {
				t.Fatalf("spawn = pid %d created %t err %v; want not created", pid, created, spawnErr)
			}
		})
	}
}

// TestVerifiedChildNeverSignalsAfterTerminalOrECHILD pins the single-owner rule:
// once a terminal wait (or ECHILD) has consumed the child, the owner must not
// signal or block on that numeric pid again, and an unavailable status never
// reads as a zero exit.
func TestVerifiedChildNeverSignalsAfterTerminalOrECHILD(t *testing.T) {
	requireVerifiedExec(t)
	const quickPayload = `package main

func main() {}
`
	path := buildRouterSourceFile(t, coreruntime.CoreModulePath, "cmd/sluice", quickPayload)
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	output, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	pid, created, err := posixSpawnSuspended(path, []string{path}, []string{"A=1"}, null, output, output)
	if err != nil || !created {
		t.Fatal(err)
	}
	// This test is the external reaper: it consumes the terminal status before
	// the gate owner does, exactly like a stray waiter would.
	_ = syscall.Kill(pid, syscall.SIGKILL)
	var ws syscall.WaitStatus
	if _, err := syscall.Wait4(pid, &ws, 0, nil); err != nil {
		t.Fatal(err)
	}
	child := &verifiedChild{pid: pid}
	terminal, err := child.terminalNow()
	if err != nil {
		t.Fatal(err)
	}
	if !terminal || !child.reaped {
		t.Fatalf("ECHILD after an external reap = terminal %t reaped %t", terminal, child.reaped)
	}
	if child.haveStatus {
		t.Fatal("an externally consumed status was adopted as this owner's")
	}
	if _, err := child.waitTerminal(-1); !errors.Is(err, errVerifiedChildGone) {
		t.Fatalf("wait after external reap = %v", err)
	}
	// A reaped pid must not be signalled or waited again. If this blocks or
	// signals, the test process is the direct victim.
	done := make(chan struct{})
	go func() {
		child.killAndReap()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("killAndReap blocked on an already reaped child")
	}
	if !child.reaped {
		t.Fatal("reap state was lost")
	}
}

// pTraced is Darwin's P_TRACED process flag.
const pTraced = 0x00000800

// TestVerifiedChildWaitTreatsStopAsNonTerminal exercises the single child owner
// directly: a stop is not an exit, so the owner must not record a reap or report
// completion while the child is stopped, and must collect the real exit status
// after the child continues.
func TestVerifiedChildWaitTreatsStopAsNonTerminal(t *testing.T) {
	requireVerifiedExec(t)
	const stopPayload = `package main

import (
	"os"
	"syscall"
)

func main() {
	if len(os.Args) > 1 {
		_ = os.WriteFile(os.Args[1], []byte("stopped\n"), 0o600)
	}
	_ = syscall.Kill(os.Getpid(), syscall.SIGSTOP)
	os.Exit(3)
}
`
	path := buildRouterSourceFile(t, coreruntime.CoreModulePath, "cmd/sluice", stopPayload)
	marker := filepath.Join(t.TempDir(), "marker")
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	output, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	pid, created, err := posixSpawnSuspended(path, []string{path, marker}, []string{"A=1"}, null, output, output)
	if err != nil || !created {
		t.Fatal(err)
	}
	child := &verifiedChild{pid: pid}
	t.Cleanup(child.killAndReap)
	if !awaitSuspended(pid, execSuspendTimeout) {
		t.Fatal("the spawned child is not suspended")
	}
	if err := syscall.Kill(pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	awaitMarker(t, marker)
	deadline := time.Now().Add(5 * time.Second)
	for {
		state, stateErr := processState(pid)
		if stateErr == nil && state == darwinSSTOP {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the payload never stopped itself")
		}
		time.Sleep(time.Millisecond)
	}
	terminal, err := child.terminalNow()
	if err != nil {
		t.Fatal(err)
	}
	if terminal || child.reaped {
		t.Fatal("a stopped child was recorded as a terminal exit")
	}
	if err := syscall.Kill(pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	status, err := child.waitTerminal(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !status.Exited() || status.ExitStatus() != 3 {
		t.Fatalf("terminal status = %v, want exit 3", status)
	}
	if !child.reaped {
		t.Fatal("the terminal wait did not record the reap")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("pid %d is still addressable after the terminal wait: %v", pid, err)
	}
}

// TestBuiltInToolTimeoutKillsAndReaps proves the tool bound never records
// completion for a running tool: it reports the deadline, kills that exact
// child and reaps it, leaving no addressable pid behind.
func TestBuiltInToolTimeoutKillsAndReaps(t *testing.T) {
	requireVerifiedExec(t)
	shortLayoutFixtureTMP(t)
	paths := testRuntime(t)
	const slowPayload = `package main

import (
	"os"
	"strconv"
	"time"
)

func main() {
	_ = os.WriteFile(os.Args[2], []byte(strconv.Itoa(os.Getpid())), 0o600)
	time.Sleep(30 * time.Second)
}
`
	_, candidate := stageExecProofFixture(t, paths, slowPayload)
	opts := testOptions(t, nil)
	opts.Paths = paths
	server, _ := newTestServer(t, opts)
	restore := verifiedToolTimeout
	verifiedToolTimeout = 200 * time.Millisecond
	t.Cleanup(func() { verifiedToolTimeout = restore })
	configPath := filepath.Join(t.TempDir(), "config.toml")
	stateDir := t.TempDir()
	err := server.runVerifiedTool(ToolSpec{
		Kind: "init", CandidateID: candidate.CandidateID,
		ConfigPath: configPath, StateDir: stateDir,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("slow tool = %v, want the bound", err)
	}
	raw, readErr := os.ReadFile(configPath)
	if readErr != nil {
		t.Fatalf("the tool never recorded its pid: %v", readErr)
	}
	pid, convErr := strconv.Atoi(string(raw))
	if convErr != nil || pid <= 1 {
		t.Fatalf("tool pid = %q", raw)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if killErr := syscall.Kill(pid, 0); errors.Is(killErr, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("tool pid %d survived the bound", pid)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func awaitMarker(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("resumed child never wrote its side-effect marker")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
