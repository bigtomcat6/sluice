//go:build darwin

package supervisor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

const actualCommit = "cccccccccccccccccccccccccccccccccccccccc"

func buildActualRouter(t *testing.T) string {
	t.Helper()
	return buildActualRouterVersion(t, "0.1.0")
}

// This fixture builds the production cmd/sluice package path so the
// execution gate sees the current module and command package, while an overlay
// supplies the existing private-container entry. The tests then run real
// process behavior without touching the host account container.
func buildActualRouterVersion(t *testing.T, version string) string {
	t.Helper()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	gomod, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}
	moduleRoot := filepath.Dir(strings.TrimSpace(string(gomod)))
	bin := filepath.Join(t.TempDir(), "router")
	overlayPath := filepath.Join(t.TempDir(), "overlay.json")
	overlay, err := json.Marshal(map[string]any{"Replace": map[string]string{
		filepath.Join(moduleRoot, "cmd", "sluice", "main.go"): filepath.Join(moduleRoot, "scripts", "release", "tests", "testhost", "main.go"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlayPath, overlay, 0o600); err != nil {
		t.Fatal(err)
	}
	ldflags := "-X sluice/internal/app.Version=" + version + " -X sluice/internal/app.Commit=" + actualCommit
	cmd := exec.Command("go", "build", "-overlay", overlayPath, "-ldflags", ldflags, "-o", bin, "./cmd/sluice")
	cmd.Dir = moduleRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build actual router: %v\n%s", err, out)
	}
	return bin
}

func stageActualCandidate(t *testing.T, router string, paths platform.RuntimePaths) coreruntime.Candidate {
	t.Helper()
	return stageActualCandidateVersion(t, router, paths, "0.1.0", lifecycle.Pairing{})
}

func stageActualCandidateVersion(t *testing.T, router string, paths platform.RuntimePaths, version string, pairing lifecycle.Pairing) coreruntime.Candidate {
	t.Helper()
	raw, err := os.ReadFile(router)
	if err != nil {
		t.Fatal(err)
	}
	code, err := coreruntime.CodeSHA256(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(t.TempDir(), "Sluice Actual.app")
	for _, dir := range []string{
		filepath.Join(app, "Contents", "MacOS"),
		filepath.Join(app, "Contents", "Resources"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(app, "Contents", "MacOS", "router"), raw, 0o755); err != nil {
		t.Fatal(err)
	}
	contract := coreruntime.AppRuntimeContract{
		SchemaVersion: 1, Version: version, Commit: actualCommit, CodeSHA256: code,
		OS: "darwin", Arch: "arm64", MinSystem: "26.0",
		ManagerIPC:   lifecycle.ManagerIPC{Major: 1, Minor: 0},
		Capabilities: lifecycle.RuntimeCapabilities(),
		ControlContract: lifecycle.ControlContract{
			Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1,
		},
		Formats: actualFormats(), Pairing: pairing,
	}
	contractRaw, _ := json.Marshal(contract)
	if err := os.WriteFile(filepath.Join(app, "Contents", "Resources", "core-runtime-contract.json"), contractRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	release := map[string]any{
		"version": version, "commit": actualCommit, "binary_digest_kind": "unsigned_macho_sha256",
		"verification": map[string]any{"status": "passed", "commit": actualCommit, "source_clean": true},
		"binaries":     map[string]string{"router": code, "sluice-gui": strings.Repeat("d", 64)},
		"toolchains":   map[string]string{},
	}
	releaseRaw, _ := json.Marshal(release)
	if err := os.WriteFile(filepath.Join(app, "Contents", "Resources", "release-build.json"), releaseRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	trust := coreruntime.TrustPolicy{
		BundleID: "local.modelrouter.gui", TeamID: "TESTTEAM01",
		Verify: func(context.Context, string) (coreruntime.SignatureIdentity, error) {
			return coreruntime.SignatureIdentity{Identifier: "local.modelrouter.gui", TeamID: "TESTTEAM01"}, nil
		},
	}
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: app}, paths, trust)
	if err != nil {
		t.Fatal(err)
	}
	return candidate
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

const actualRouterDocument = `{"version":1,"models":[{"id":"large","context_limit":1000,"output_limit":200},{"id":"small","context_limit":500,"output_limit":100}],"providers":[{"id":"fake","name":"Fake","preset":null,"base_url":"%s","auth":{"type":"api","key":"synthetic"},"models":[{"model":"large","upstream":"vendor/large"},{"model":"small"}]}],"links":[{"id":"build","models":["large","small"],"model":"large","providers":["fake"]}],"retired":{"providers":[]}}`

type actualCoreState struct {
	configPath  string
	stateDir    string
	dataAddr    string
	controlAddr string
	dataToken   string
}

func prepareActualCoreState(t *testing.T, router string, paths platform.RuntimePaths, upstreamURL string) actualCoreState {
	t.Helper()
	// The existing testhost borrows the fixture-owned private HOME as its
	// explicit privacy container. Keep this state's entire parent chain inside
	// that container; this is not production trust in HOME or a CLI override.
	home, err := filepath.EvalSymlinks(os.Getenv("HOME"))
	if err != nil || !filepath.IsAbs(home) || platform.VerifyPrivateDir(home) != nil {
		t.Fatal("private synthetic Core container unavailable")
	}
	base, err := os.MkdirTemp(home, "actual-core-state-")
	if err != nil {
		t.Fatal(err)
	}
	resolvedBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	base = resolvedBase
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(base, "config.toml")
	stateDir := filepath.Join(base, "state")
	cmd := exec.Command(router, "--config", configPath, "--state-dir", stateDir, "init")
	cmd.Env = coreProcessEnv(true, paths.Root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("init actual Core: %v\n%s", err, out)
	}
	dataAddr, controlAddr := freeAddr(t), freeAddr(t)
	configRaw := []byte(fmt.Sprintf("schema_version = 4\n[server]\ndata_addr = %q\ncontrol_addr = %q\n", dataAddr, controlAddr))
	if err := os.WriteFile(configPath, configRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	document := fmt.Sprintf(actualRouterDocument, upstreamURL)
	if err := os.WriteFile(filepath.Join(stateDir, "router.json"), []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	token, err := platform.ReadSecret(stateDir, platform.SecretDataToken)
	if err != nil {
		t.Fatal(err)
	}
	return actualCoreState{configPath: configPath, stateDir: stateDir, dataAddr: dataAddr, controlAddr: controlAddr, dataToken: string(token)}
}

func actualRuntimeRoot(t *testing.T) (platform.RuntimePaths, string) {
	t.Helper()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	// TempDir's numbered leaf is created as 0777 subject to umask. Create this
	// case's explicit private container below it rather than changing any HOME.
	base := t.TempDir()
	home := filepath.Join(base, "private-home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	// Anything populating a module cache under this HOME writes deliberately
	// read-only 0555 directories, which TempDir's RemoveAll cleanup cannot
	// unlink. Undo the read-only bits before that cleanup runs; files may stay
	// read-only, only parent directories need the write.
	t.Cleanup(func() {
		_ = filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
	})
	root := ownedTestRoot(t, "a-")
	t.Setenv("HOME", home)
	paths, err := platform.ResolveRuntimePaths(home, root)
	if err != nil {
		t.Fatal(err)
	}
	return paths, root
}

func startActualCoreLauncher(t *testing.T, candidate string, core actualCoreState, root string, abnormal bool) (*exec.Cmd, string, int) {
	t.Helper()
	base := t.TempDir()
	result := filepath.Join(base, "launcher-result")
	release := filepath.Join(base, "launcher-release")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=TestSupervisorHelper")
	cmd.Env = append(os.Environ(),
		"SUPERVISOR_HELPER_MODE=launcher",
		"SUPERVISOR_HELPER_CANDIDATE="+candidate,
		"SUPERVISOR_HELPER_CONFIG="+core.configPath,
		"SUPERVISOR_HELPER_STATE="+core.stateDir,
		"SUPERVISOR_HELPER_ROOT="+root,
		"SUPERVISOR_HELPER_RESULT="+result,
		"SUPERVISOR_HELPER_RELEASE="+release,
	)
	if abnormal {
		cmd.Env = append(cmd.Env, "SUPERVISOR_HELPER_ABNORMAL=1")
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	registerTestCommand(t, cmd, root)
	waited := false
	t.Cleanup(func() {
		_ = os.WriteFile(release, []byte("release"), 0o600)
		if !waited && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		raw, err := os.ReadFile(result)
		if err == nil && len(raw) > 0 {
			if strings.HasPrefix(string(raw), "error:") {
				t.Fatalf("launcher core start = %s", raw)
			}
			fields := strings.Fields(string(raw))
			if len(fields) != 2 {
				t.Fatalf("launcher result = %q", raw)
			}
			pid, err := strconv.Atoi(fields[0])
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cleanupTestOwnedPID(t, pid) })
			return cmd, release, pid
		}
		if time.Now().After(deadline) {
			t.Fatal("launcher did not publish Core ownership")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitLauncherTerminated(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	err := cmd.Wait()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("launcher termination = %v", err)
	}
}

func waitLauncherExit(t *testing.T, cmd *exec.Cmd, abnormal bool) {
	t.Helper()
	err := cmd.Wait()
	if abnormal {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
			t.Fatalf("abnormal launcher = %v", err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
}

func waitActualCore(t *testing.T, paths platform.RuntimePaths, core actualCoreState, pid int) (platform.Instance, CoreFacts) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var instance platform.Instance
	var facts CoreFacts
	for time.Now().Before(deadline) {
		var err error
		instance, err = platform.ReadTestInstance(paths.Root)
		if err == nil && int(instance.PID) == pid && instance.Test {
			facts, err = ReadCoreFacts(context.Background(), core.configPath, core.stateDir)
			if err == nil && facts.Identity.PID == uint32(pid) {
				return instance, facts
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("actual Core did not publish verified facts: instance=%+v facts=%+v", instance, facts)
	return instance, facts
}

func startFakeStreamUpstream(t *testing.T) (*httptest.Server, *atomic.Int32, func()) {
	t.Helper()
	var calls atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"one\"},\"finish_reason\":null}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		<-release
		_, _ = io.WriteString(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"two\"},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	return server, &calls, func() { releaseOnce.Do(func() { close(release) }) }
}

func openActualStream(t *testing.T, core actualCoreState) (*http.Response, *bufio.Reader) {
	t.Helper()
	body := `{"model":"build","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	req, err := http.NewRequest(http.MethodPost, "http://"+core.dataAddr+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = core.dataAddr
	req.Header.Set("Authorization", "Bearer "+core.dataToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-Id", "actual-core-stream-fixture")
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		t.Fatalf("stream status %d body %s", resp.StatusCode, raw)
	}
	return resp, bufio.NewReader(resp.Body)
}

func readActualStreamUntil(t *testing.T, reader *bufio.Reader, lines *[]string, needle string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		line, err := reader.ReadString('\n')
		if line != "" {
			*lines = append(*lines, line)
			if strings.Contains(line, needle) {
				return
			}
		}
		if err != nil {
			t.Fatalf("stream ended before %q: %v lines=%v", needle, err, *lines)
		}
		if time.Now().After(deadline) {
			t.Fatalf("stream timeout before %q: %v", needle, *lines)
		}
	}
}

func readActualStreamDone(t *testing.T, reader *bufio.Reader, lines *[]string) {
	t.Helper()
	readActualStreamUntil(t, reader, lines, "[DONE]")
}

func managerRequest(t *testing.T, socket string, request lifecycle.Request) lifecycle.Reply {
	t.Helper()
	conn, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	writeFrame(t, conn, request)
	reply, err := readFrame(conn)
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func waitManagerSocket(t *testing.T, socket string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("unix", socket, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("actual manager subprocess did not publish its private IPC socket")
}

func TestRealManagerSubprocessCoreStreamSurvivesManagerLoss(t *testing.T) {
	router := buildActualRouter(t)
	for _, mode := range []string{"clean", "kill"} {
		t.Run(mode, func(t *testing.T) {
			upstream, streamCalls, releaseChunks := startFakeStreamUpstream(t)
			t.Cleanup(func() { releaseChunks(); upstream.Close() })
			paths, root := actualRuntimeRoot(t)
			candidate := stageActualCandidate(t, router, paths)
			core := prepareActualCoreState(t, router, paths, upstream.URL+"/v1")
			logPath := filepath.Join(t.TempDir(), "manager-stdio.log")
			logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(candidate.Path, "supervise", "run", "--test-runtime-root", root)
			cmd.Env = append(os.Environ(), "ROUTER_TEST_INSTANCE=1")
			cmd.Stdin = nil
			cmd.Stdout = logFile
			cmd.Stderr = logFile
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			registerTestCommand(t, cmd, root)
			waited := false
			t.Cleanup(func() {
				_ = logFile.Close()
				if !waited && cmd.Process != nil {
					_ = cmd.Process.Kill()
					_, _ = cmd.Process.Wait()
				}
			})
			waitManagerSocket(t, paths.ManagerSocketPath)
			current := replyStatus(t, managerRequest(t, paths.ManagerSocketPath, statusRequest()))
			configured := replyAccepted(t, managerRequest(t, paths.ManagerSocketPath, lifecycle.Request{
				V: 1, ID: opA, Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(current.Revision),
				Payload: &lifecycle.ConfigureTargetPayload{ConfigPath: core.configPath, StateDir: core.stateDir,
					Source: "actual-manager-test", CandidateID: candidate.CandidateID},
			}))
			replyAccepted(t, managerRequest(t, paths.ManagerSocketPath, lifecycle.Request{
				V: 1, ID: opB, Method: lifecycle.MethodStart, ExpectedRevision: revision(configured.AcceptedRevision),
				Payload: &lifecycle.StartPayload{CandidateID: candidate.CandidateID},
			}))
			var status lifecycle.ManagerStatus
			deadline := time.Now().Add(30 * time.Second)
			for time.Now().Before(deadline) {
				status = replyStatus(t, managerRequest(t, paths.ManagerSocketPath, statusRequest()))
				completed := false
				for _, receipt := range status.RecentCommands {
					if receipt.ID == opB && receipt.State == lifecycle.CommandCompleted {
						completed = true
					}
				}
				if status.Core.State == lifecycle.CoreVerified && completed {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if status.Core.State != lifecycle.CoreVerified || status.Core.Identity == nil {
				raw, _ := os.ReadFile(logPath)
				t.Fatalf("manager did not verify actual Core: %+v log=%s", status.Core, raw)
			}
			corePID := int(status.Core.Identity.PID)
			instance, err := platform.ReadTestInstance(root)
			if err != nil || instance.PID != corePID || instance.StartedAt != status.Core.Identity.StartedAt {
				t.Fatalf("manager Core instance = %+v, %v", instance, err)
			}
			registerTestExternalChild(t, corePID, cmd.Process.Pid, candidate.Path, root)
			t.Cleanup(func() { cleanupTestOwnedPID(t, corePID) })
			facts, err := ReadCoreFacts(context.Background(), core.configPath, core.stateDir)
			if err != nil || facts.Identity != *status.Core.Identity {
				t.Fatalf("manager Core facts = %+v, %v", facts, err)
			}
			resp, reader := openActualStream(t, core)
			defer resp.Body.Close()
			var lines []string
			readActualStreamUntil(t, reader, &lines, "one")
			if cmd.ProcessState != nil {
				t.Fatal("manager exited before the first streamed chunk")
			}
			done := make(chan error, 1)
			switch mode {
			case "clean":
				if err := syscall.Kill(cmd.Process.Pid, syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			case "kill":
				if err := cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
			}
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				waited = true
				if mode == "clean" && err != nil {
					t.Fatalf("normal manager exit = %v", err)
				}
				if mode == "kill" {
					var exitErr *exec.ExitError
					if !errors.As(err, &exitErr) {
						t.Fatalf("SIGKILL manager wait = %v", err)
					}
				}
			case <-time.After(15 * time.Second):
				t.Fatal("manager subprocess did not exit")
			}
			if err := syscall.Kill(corePID, 0); err != nil {
				t.Fatalf("Core died with its manager: %v", err)
			}
			releaseChunks()
			readActualStreamUntil(t, reader, &lines, "two")
			readActualStreamDone(t, reader, &lines)
			if streamCalls.Load() != 1 {
				t.Fatalf("upstream dispatch count = %d", streamCalls.Load())
			}
			afterFacts, err := ReadCoreFacts(context.Background(), core.configPath, core.stateDir)
			if err != nil || afterFacts.Identity != facts.Identity {
				t.Fatalf("Core identity changed across manager loss: before=%+v after=%+v err=%v", facts.Identity, afterFacts.Identity, err)
			}
		})
	}
}

func TestActualCoreParentLossStreamAndRootOwnership(t *testing.T) {
	router := buildActualRouter(t)
	for _, mode := range []string{"normal", "abnormal", "terminate"} {
		t.Run("parent_"+mode, func(t *testing.T) {
			abnormal := mode == "abnormal"
			upstream, streamCalls, releaseChunks := startFakeStreamUpstream(t)
			t.Cleanup(func() { releaseChunks(); upstream.Close() })
			paths, root := actualRuntimeRoot(t)
			candidate := stageActualCandidate(t, router, paths)
			core := prepareActualCoreState(t, router, paths, upstream.URL+"/v1")
			launcher, releasePath, pid := startActualCoreLauncher(t, candidate.Path, core, root, abnormal)
			instance, facts := waitActualCore(t, paths, core, pid)
			if instance.StartedAt != facts.Identity.StartedAt || instance.ControlAddr != core.controlAddr ||
				facts.Build != candidate.Build || !facts.Build.Official() {
				t.Fatalf("actual identity mismatch: instance=%+v facts=%+v candidate=%+v", instance, facts, candidate.Build)
			}
			resp, reader := openActualStream(t, core)
			defer resp.Body.Close()
			var lines []string
			readActualStreamUntil(t, reader, &lines, "one")
			if launcher.ProcessState != nil {
				t.Fatal("launcher exited before the stream's first chunk")
			}
			if mode == "terminate" {
				if err := launcher.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				waitLauncherTerminated(t, launcher)
			} else {
				if err := os.WriteFile(releasePath, []byte("release"), 0o600); err != nil {
					t.Fatal(err)
				}
				waitLauncherExit(t, launcher, abnormal)
			}
			releaseChunks()
			readActualStreamUntil(t, reader, &lines, "two")
			readActualStreamDone(t, reader, &lines)
			if streamCalls.Load() != 1 {
				t.Fatalf("upstream dispatch count = %d", streamCalls.Load())
			}
			afterFacts, err := ReadCoreFacts(context.Background(), core.configPath, core.stateDir)
			if err != nil || afterFacts.Identity != facts.Identity {
				t.Fatalf("Core identity changed across parent loss/stream: before=%+v after=%+v err=%v", facts.Identity, afterFacts.Identity, err)
			}

			// A new manager sees the Core-owned test registry as unverified, not
			// absent, and refuses to start a second Core.
			opts := Options{Paths: paths, Build: candidate.Build, ManagerIPC: lifecycle.ManagerIPC{Major: 1, Minor: 0},
				Capabilities: lifecycle.RuntimeCapabilities(),
				Now:          time.Now, Log: io.Discard, Test: true}
			server, err := NewServer(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			status := replyStatus(t, server.Handle(context.Background(), statusRequest()))
			if status.Core.State != lifecycle.CoreUnverified || status.Core.Identity == nil || *status.Core.Identity != facts.Identity {
				t.Fatalf("manager without Child status = %+v", status.Core)
			}
			start := server.Handle(context.Background(), lifecycle.Request{
				V: 1, ID: opA, Method: lifecycle.MethodStart, ExpectedRevision: revision(status.Revision),
				Payload: &lifecycle.StartPayload{CandidateID: candidate.CandidateID},
			})
			if start.Error == nil || start.Error.Code != lifecycle.CodeCoreNotOwned {
				t.Fatalf("start on uncertain root = %+v", start.Error)
			}

			// A different state directory cannot acquire a second Core for the
			// same runtime root even after manager loss.
			second := prepareActualCoreState(t, router, paths, upstream.URL+"/v1")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, candidate.Path, "--config", second.configPath, "--state-dir", second.stateDir, "serve")
			cmd.Env = coreProcessEnv(true, root)
			out, runErr := cmd.CombinedOutput()
			if runErr == nil || ctx.Err() != nil {
				t.Fatalf("second Core same root did not fail: err=%v out=%s", runErr, out)
			}
			instanceAfter, err := platform.ReadTestInstance(root)
			if err != nil || instanceAfter.PID != instance.PID {
				t.Fatalf("root registry changed after second start: %+v %v", instanceAfter, err)
			}
			if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := platform.ReadTestInstance(root); errors.Is(err, os.ErrNotExist) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("test registry survived Core exit")
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}

// seedServerJournal publishes a test-authored durable journal revision through
// the same store and in-memory server view used by production commits. It seeds
// only the pre-launch boundary; the upgrade launch, binding, verification and
// activation below remain production Engine/ProcessHost effects.
func seedServerJournal(t *testing.T, server *Server, mutate func(*Journal)) Journal {
	t.Helper()
	server.writeMu.Lock()
	defer server.writeMu.Unlock()
	current := server.currentJournal()
	next := cloneJournal(current)
	mutate(&next)
	next.Revision = current.Revision + 1
	if err := next.Validate(); err != nil {
		t.Fatalf("seeded journal invalid: %v", err)
	}
	if err := server.store.Save(current.Revision, next); err != nil {
		t.Fatalf("seeded journal save: %v", err)
	}
	server.mu.Lock()
	server.journal = next
	server.mu.Unlock()
	return next
}

func TestComposedActualHostEngineUpgradeBindsAndActivates(t *testing.T) {
	router := buildActualRouter(t)
	targetRouter := buildActualRouterVersion(t, "0.1.1")
	upstream, _, _ := startFakeStreamUpstream(t)
	defer upstream.Close()
	opts := testOptions(t, nil)
	paths, root := actualRuntimeRoot(t)
	sourceCandidate := stageActualCandidateVersion(t, router, paths, "0.1.0",
		lifecycle.Pairing{SourceBuildID: "composed-source", Evidence: "composed-source-pair"})
	targetCandidate := stageActualCandidateVersion(t, targetRouter, paths, "0.1.1",
		lifecycle.Pairing{SourceBuildID: sourceCandidate.Build.BuildID, Evidence: "composed-target-pair"})
	_, sourceManifest, err := coreruntime.LoadCandidate(sourceCandidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	_, targetManifest, err := coreruntime.LoadCandidate(targetCandidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := coreruntime.Compatible(sourceManifest, targetManifest, sourceManifest.Formats); err != nil {
		t.Fatalf("real candidate pairing/compatibility was weakened: %v", err)
	}
	core := prepareActualCoreState(t, router, paths, upstream.URL+"/v1")
	opts.Paths, opts.Build, opts.Test = paths, sourceCandidate.Build, true
	opts.Now = time.Now
	opts.Capabilities = lifecycle.RuntimeCapabilities()
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	productionHealth := server.engine.dataHealth
	server.engine.dataHealth = func(ctx context.Context, configPath string) error {
		var err error
		for i := 0; i < 200; i++ {
			if err = productionHealth(ctx, configPath); err == nil {
				return nil
			}
			time.Sleep(10 * time.Millisecond)
		}
		return err
	}
	status, sourceInstance := configureAndStartActualCore(t, server, store, sourceCandidate, core)
	if status.Core.State != lifecycle.CoreVerified || status.Core.Identity == nil {
		journal, _ := store.Load()
		logRaw, _ := os.ReadFile(filepath.Join(paths.Root, "logs", "core-stdio.log"))
		t.Fatalf("actual source was not verified: %+v receipts=%+v log=%s", status.Core, journal.RecentCommands, logRaw)
	}
	sourceIdentity := *status.Core.Identity
	sourceLaunch := lifecycle.LaunchFingerprint(sourceCandidate.Build.BinarySHA256, sourceCandidate.Build,
		sourceCandidate.Formats, core.configPath, core.stateDir)
	configDigest, err := readConfigDigest(core.configPath)
	if err != nil {
		t.Fatal(err)
	}
	source := SourceRecord{
		Identity: sourceIdentity, Build: sourceCandidate.Build, LaunchFingerprint: sourceLaunch,
		Path: sourceCandidate.Path, ManifestPath: sourceCandidate.ManifestPath,
		ConfigPath: core.configPath, StateDir: core.stateDir, ConfigSHA256: configDigest,
	}
	previous := TargetRecord{
		CandidateID: sourceCandidate.CandidateID, Path: sourceCandidate.Path, ManifestPath: sourceCandidate.ManifestPath,
		Build: sourceCandidate.Build, Formats: sourceCandidate.Formats, SourceBuildID: sourceManifest.Pairing.SourceBuildID,
		Source: "verified-app", AutoEligible: sourceManifest.AutoEligible, LaunchFingerprint: sourceLaunch,
	}
	target := TargetRecord{
		CandidateID: targetCandidate.CandidateID, Path: targetCandidate.Path, ManifestPath: targetCandidate.ManifestPath,
		Build: targetCandidate.Build, Formats: targetCandidate.Formats, SourceBuildID: sourceCandidate.Build.BuildID,
		Source: "verified-app", AutoEligible: targetManifest.AutoEligible,
		LaunchFingerprint: lifecycle.LaunchFingerprint(targetCandidate.Build.BinarySHA256, targetCandidate.Build,
			targetCandidate.Formats, core.configPath, core.stateDir),
	}

	// Stop the actual source outside the upgrade job so the durable start phase
	// begins from a real released process and the empty manager ownership map.
	if err := syscall.Kill(int(sourceInstance.PID), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 15*time.Second, func() bool {
		observation, observeErr := opts.Host.Observe(ctx)
		if observeErr != nil || observation.State != ObservationExited {
			return false
		}
		if _, readErr := platform.ReadTestInstance(root); !errors.Is(readErr, os.ErrNotExist) {
			return false
		}
		return portsFree(core.controlAddr) && portsFree(core.dataAddr)
	})

	op, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	seedServerJournal(t, server, func(journal *Journal) {
		journal.Job = &Job{
			OperationID: op, Kind: JobKindIdleRestart, State: StateStarting,
			Source: source, Target: target,
		}
		journal.PreviousVersion = &previous
		journal.LaunchTarget = &lifecycle.LaunchTarget{
			ConfigPath: core.configPath, StateDir: core.stateDir,
			Source: "verified-app", CandidateID: sourceCandidate.CandidateID,
		}
	})

	var activated lifecycle.ManagerStatus
	deadline := time.Now().Add(20 * time.Second)
	for {
		if err := server.engine.Step(ctx, time.Now()); err != nil {
			t.Fatalf("engine step: %v", err)
		}
		activated = replyStatus(t, server.Handle(ctx, statusRequest()))
		if activated.Job != nil && activated.Job.State == string(StateCompleted) &&
			activated.Core.State == lifecycle.CoreVerified {
			break
		}
		if time.Now().After(deadline) {
			journal, _ := store.Load()
			logRaw, _ := os.ReadFile(filepath.Join(paths.Root, "logs", "core-stdio.log"))
			t.Fatalf("composed upgrade did not activate: status=%+v job=%+v receipts=%+v log=%s",
				activated.Core, journal.Job, journal.RecentCommands, logRaw)
		}
		time.Sleep(50 * time.Millisecond)
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journal.Job == nil || journal.Job.TargetIdentity == nil || !journal.Job.Activation.Reached {
		t.Fatalf("upgrade activation boundary missing: %+v", journal.Job)
	}
	instance, err := platform.ReadTestInstance(root)
	if err != nil {
		t.Fatal(err)
	}
	targetIdentity := *journal.Job.TargetIdentity
	if instance.PID == sourceInstance.PID || uint32(instance.PID) != targetIdentity.PID ||
		activated.Core.Identity == nil || *activated.Core.Identity != targetIdentity ||
		activated.Core.Build == nil || *activated.Core.Build != targetCandidate.Build {
		t.Fatalf("engine did not bind the real spawned target PID: job=%+v instance=%+v status=%+v", targetIdentity, instance, activated.Core)
	}
	if live, ok := opts.Host.LiveIdentity(); !ok || live != targetIdentity {
		t.Fatalf("verified target is not bound to the real ProcessHost: %+v %v", live, ok)
	}
	// The bound target remains reachable by the production manual control path.
	stopID := lifecycle.OperationID("abababababababababababababababab")
	replyAccepted(t, server.Handle(ctx, stopRequest(stopID, activated.Revision, targetIdentity)))
	waitFor(t, 15*time.Second, func() bool {
		current, loadErr := store.Load()
		if loadErr != nil {
			return false
		}
		if current.ManualStop != nil {
			return false
		}
		for _, receipt := range current.RecentCommands {
			if receipt.ID == stopID && receipt.State == lifecycle.CommandCompleted &&
				receipt.ResultCode == ResultCoreStopRequested {
				return true
			}
		}
		return false
	})
	if _, err := platform.ReadTestInstance(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manual stop did not remove the target registry: %v", err)
	}
}

func TestManagerBindsActualCoreIdentity(t *testing.T) {
	router := buildActualRouter(t)
	upstream, _, _ := startFakeStreamUpstream(t)
	defer upstream.Close()
	opts := testOptions(t, nil)
	paths, root := actualRuntimeRoot(t)
	candidate := stageActualCandidate(t, router, paths)
	core := prepareActualCoreState(t, router, paths, upstream.URL+"/v1")
	opts.Paths = paths
	opts.Build = candidate.Build
	opts.Capabilities = lifecycle.RuntimeCapabilities()
	opts.Test = true
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	startRevision := replyStatus(t, server.Handle(ctx, statusRequest())).Revision
	// A startup that fails before the Core publishes verified lifecycle facts is
	// terminalized and reaped, so a later explicit start is not blocked.
	replyAccepted(t, server.Handle(ctx, lifecycle.Request{
		V: 1, ID: opA, Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(startRevision),
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: filepath.Join(t.TempDir(), "missing.toml"), StateDir: filepath.Join(t.TempDir(), "missing-state"),
			Source: "actual-test", CandidateID: candidate.CandidateID,
		},
	}))
	configured, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	replyAccepted(t, server.Handle(ctx, lifecycle.Request{
		V: 1, ID: opB, Method: lifecycle.MethodStart, ExpectedRevision: revision(configured.Revision),
		Payload: &lifecycle.StartPayload{CandidateID: candidate.CandidateID},
	}))
	waitFor(t, 10*time.Second, func() bool {
		journal, err := store.Load()
		if err != nil {
			return false
		}
		for _, row := range journal.RecentCommands {
			if row.ID == opB && row.State == lifecycle.CommandFailed {
				_, owned := opts.Host.OwnershipIdentity()
				return !owned
			}
		}
		return false
	})
	journalAfterFailure, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	replyAccepted(t, server.Handle(ctx, lifecycle.Request{
		V: 1, ID: opC, Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(journalAfterFailure.Revision),
		Payload: &lifecycle.ConfigureTargetPayload{
			ConfigPath: core.configPath, StateDir: core.stateDir,
			Source: "actual-test", CandidateID: candidate.CandidateID,
		},
	}))
	configured, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	start := server.Handle(ctx, lifecycle.Request{
		V: 1, ID: opD, Method: lifecycle.MethodStart, ExpectedRevision: revision(configured.Revision),
		Payload: &lifecycle.StartPayload{CandidateID: candidate.CandidateID},
	})
	replyAccepted(t, start)
	var status lifecycle.ManagerStatus
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		status = replyStatus(t, server.Handle(ctx, statusRequest()))
		if status.Core.State == lifecycle.CoreVerified {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if status.Core.State != lifecycle.CoreVerified || status.Core.Identity == nil || status.Core.Build == nil {
		journal, _ := store.Load()
		logRaw, _ := os.ReadFile(filepath.Join(paths.Root, "logs", "core-stdio.log"))
		t.Fatalf("manager did not bind actual Core = %+v receipts=%+v log=%s", status.Core, journal.RecentCommands, logRaw)
	}
	instance, err := platform.ReadTestInstance(root)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := ReadCoreFacts(ctx, core.configPath, core.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if status.Core.Identity.PID != uint32(instance.PID) || facts.Identity != *status.Core.Identity ||
		instance.StartedAt != status.Core.Identity.StartedAt || *status.Core.Build != candidate.Build {
		t.Fatalf("bound identity = %+v instance=%+v facts=%+v build=%+v", status.Core, instance, facts, candidate.Build)
	}
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(instance.PID)) })
	// Manager loss leaves Core alive; a new manager cannot claim absence.
	_ = server.Close()
	if err := server.WaitWorkers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(int(instance.PID), 0); err != nil {
		t.Fatalf("manager close killed Core: %v", err)
	}
	restartOpts := opts
	restartOpts.Host, err = NewProcessHost(ProcessHostOptions{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	restartOpts.Store = store
	restart, err := NewServer(restartOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer restart.Close()
	status = replyStatus(t, restart.Handle(ctx, statusRequest()))
	if status.Core.State != lifecycle.CoreUnverified || status.Core.Identity == nil || status.Core.Identity.PID != uint32(instance.PID) {
		t.Fatalf("new manager without Child = %+v", status.Core)
	}
	// The migrated v2 manager keeps the legacy method recognisable but refuses
	// it without a receipt, lock release or Core effect. Only the new handoff
	// flow is allowed to move a v2 journal.
	handoff := restart.Handle(ctx, lifecycle.Request{
		V: 1, ID: lifecycle.OperationID("eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"), Method: lifecycle.MethodHandoffManager,
		ExpectedRevision: revision(status.Revision),
		Payload:          &lifecycle.HandoffManagerPayload{CandidateID: candidate.CandidateID},
	})
	if handoff.Error == nil || handoff.Error.Code != lifecycle.CodeUnsupported {
		t.Fatalf("v2 manager accepted the legacy handoff method: %+v", handoff)
	}
	select {
	case <-restart.Done():
		t.Fatal("legacy handoff stopped the v2 manager")
	case <-time.After(200 * time.Millisecond):
	}
	if err := syscall.Kill(int(instance.PID), 0); err != nil {
		t.Fatalf("legacy handoff stopped Core: %v", err)
	}
}

func TestManagerRejectsSemanticManifestMismatchAsVerified(t *testing.T) {
	router := buildActualRouter(t)
	upstream, _, _ := startFakeStreamUpstream(t)
	defer upstream.Close()
	opts := testOptions(t, nil)
	paths, root := actualRuntimeRoot(t)
	candidate := stageActualCandidate(t, router, paths)
	core := prepareActualCoreState(t, router, paths, upstream.URL+"/v1")
	manifestRaw, err := os.ReadFile(candidate.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatal(err)
	}
	capabilities := manifest["capabilities"].([]any)
	manifest["capabilities"] = append(capabilities, "force_stop")
	changed, _ := json.Marshal(manifest)
	if err := os.WriteFile(candidate.ManifestPath, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	opts.Paths, opts.Build, opts.Test = paths, candidate.Build, true
	server, store := newTestServer(t, opts)
	ctx := context.Background()
	replyAccepted(t, server.Handle(ctx, lifecycle.Request{
		V: 1, ID: opA, Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(0),
		Payload: &lifecycle.ConfigureTargetPayload{ConfigPath: core.configPath, StateDir: core.stateDir,
			Source: "actual-test", CandidateID: candidate.CandidateID},
	}))
	configured, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	replyAccepted(t, server.Handle(ctx, lifecycle.Request{
		V: 1, ID: opB, Method: lifecycle.MethodStart, ExpectedRevision: revision(configured.Revision),
		Payload: &lifecycle.StartPayload{CandidateID: candidate.CandidateID},
	}))
	waitFor(t, 10*time.Second, func() bool {
		journal, err := store.Load()
		if err != nil {
			return false
		}
		for _, row := range journal.RecentCommands {
			if row.ID == opB && row.State == lifecycle.CommandFailed {
				return true
			}
		}
		return false
	})
	status := replyStatus(t, server.Handle(ctx, statusRequest()))
	if status.Core.State == lifecycle.CoreVerified {
		t.Fatalf("manifest mismatch was reported verified: %+v", status.Core)
	}
	instance, err := platform.ReadTestInstance(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(instance.PID)) })
	for _, row := range status.RecentCommands {
		if row.ID == opB && row.State == lifecycle.CommandCompleted {
			t.Fatalf("manifest mismatch completed the start command: %+v", row)
		}
	}
}

func configureAndStartActualCore(t *testing.T, server *Server, store *JournalStore, candidate coreruntime.Candidate, core actualCoreState) (lifecycle.ManagerStatus, platform.Instance) {
	t.Helper()
	ctx := context.Background()
	startRevision := replyStatus(t, server.Handle(ctx, statusRequest())).Revision
	replyAccepted(t, server.Handle(ctx, lifecycle.Request{
		V: 1, ID: opA, Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(startRevision),
		Payload: &lifecycle.ConfigureTargetPayload{ConfigPath: core.configPath, StateDir: core.stateDir,
			Source: "actual-test", CandidateID: candidate.CandidateID},
	}))
	configured, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	replyAccepted(t, server.Handle(ctx, lifecycle.Request{
		V: 1, ID: opB, Method: lifecycle.MethodStart, ExpectedRevision: revision(configured.Revision),
		Payload: &lifecycle.StartPayload{CandidateID: candidate.CandidateID},
	}))
	var status lifecycle.ManagerStatus
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		status = replyStatus(t, server.Handle(ctx, statusRequest()))
		if status.Core.State == lifecycle.CoreVerified {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status.Core.State != lifecycle.CoreVerified {
		t.Fatalf("actual Core not verified: %+v", status.Core)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		journal, err := store.Load()
		if err == nil {
			completed := false
			for _, row := range journal.RecentCommands {
				if row.ID == opB && row.State == lifecycle.CommandCompleted {
					completed = true
				}
			}
			if completed {
				status = replyStatus(t, server.Handle(context.Background(), statusRequest()))
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("initial actual Core start did not complete")
		}
		time.Sleep(20 * time.Millisecond)
	}
	instance, err := platform.ReadTestInstance(server.opts.Paths.Root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupTestOwnedPID(t, int(instance.PID)) })
	return status, instance
}

func waitRegistryRemoved(t *testing.T, root string) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for {
		if _, err := platform.ReadTestInstance(root); errors.Is(err, os.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("stale Core registry was not reconciled")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestActualCustomCoreSameByteRestartPreservesRuntimeIdentity(t *testing.T) {
	router := buildActualRouter(t)
	otherRouter := buildActualRouterVersion(t, "0.1.1")
	upstream, _, _ := startFakeStreamUpstream(t)
	defer upstream.Close()
	for _, external := range []bool{false, true} {
		t.Run(fmt.Sprintf("external=%t", external), func(t *testing.T) {
			opts := testOptions(t, nil)
			paths, root := actualRuntimeRoot(t)
			candidate := stageCustomRestartProof(t, router, paths)
			other := stageCustomRestartProof(t, otherRouter, paths)
			core := prepareActualCoreState(t, router, paths, upstream.URL+"/v1")
			opts.Paths = paths
			server, store := newTestServer(t, opts)
			var actual CoreFacts
			if external {
				owner, err := NewProcessHost(ProcessHostOptions{})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { cleanupTestHost(t, owner) })
				token, err := owner.Start(context.Background(), LaunchSpec{Path: candidate.Path, Args: []string{"--config", core.configPath, "--state-dir", core.stateDir, "serve"}, Env: coreProcessEnv(true, root), ConfigPath: core.configPath, StateDir: core.stateDir})
				if err != nil {
					t.Fatal(err)
				}
				_, actual = waitActualCore(t, paths, core, int(token.PID))
				if err := owner.BindCoreFacts(token, actual); err != nil {
					t.Fatal(err)
				}
				replyAccepted(t, server.Handle(context.Background(), lifecycle.Request{V: 1, ID: opA, Method: lifecycle.MethodConfigureTarget, ExpectedRevision: revision(server.currentJournal().Revision), ExpectedCore: &actual.Identity, Payload: &lifecycle.ConfigureTargetPayload{ConfigPath: core.configPath, StateDir: core.stateDir, Source: "external-custom-test", CandidateID: candidate.CandidateID}}))
			} else {
				configureAndStartActualCore(t, server, store, candidate, core)
				var err error
				actual, err = ReadCoreFacts(context.Background(), core.configPath, core.stateDir)
				if err != nil {
					t.Fatal(err)
				}
			}
			if actual.Build == candidate.Build || actual.Build.Version == candidate.Build.Version || !candidateFactsMatch(candidate.Build, actual.Build) {
				t.Fatal("custom fixture masks actual runtime versus staging identity")
			}
			refused := server.Handle(context.Background(), restartRequest("77112233445566778899001122334511", server.currentJournal().Revision, actual.Identity, other.CandidateID))
			if refused.Error == nil || refused.Error.Code != lifecycle.CodeUnsupported {
				t.Fatalf("different custom bytes acquired pair authority: %+v", refused)
			}
			still, err := ReadCoreFacts(context.Background(), core.configPath, core.stateDir)
			if err != nil || still.Identity != actual.Identity {
				t.Fatal("different custom replacement stopped A")
			}
			id := lifecycle.OperationID("77112233445566778899001122334510")
			replyAccepted(t, server.Handle(context.Background(), restartRequest(id, server.currentJournal().Revision, actual.Identity, candidate.CandidateID)))
			waitFor(t, 15*time.Second, func() bool {
				for _, row := range server.currentJournal().RecentCommands {
					if row.ID == id {
						return row.State == lifecycle.CommandCompleted
					}
				}
				return false
			})
			after, err := ReadCoreFacts(context.Background(), core.configPath, core.stateDir)
			if err != nil || after.Build != actual.Build || after.Identity == actual.Identity || after.Formats != actual.Formats || after.LaunchFingerprint != actual.LaunchFingerprint {
				t.Fatalf("custom restart rewrote runtime authority: %+v %v", after, err)
			}
		})
	}
}

func TestActualCoreManualRestartBindsExactBytesAndRefusesUnpairedReplacement(t *testing.T) {
	router := buildActualRouter(t)
	upstream, _, _ := startFakeStreamUpstream(t)
	defer upstream.Close()
	opts := testOptions(t, nil)
	paths, _ := actualRuntimeRoot(t)
	a := stageActualCandidate(t, router, paths)
	core := prepareActualCoreState(t, router, paths, upstream.URL+"/v1")
	opts.Paths, opts.Build = paths, a.Build
	server, store := newTestServer(t, opts)
	status, instance := configureAndStartActualCore(t, server, store, a, core)
	// A full-Build difference never becomes a same-byte restart merely because
	// package version strings match or the journal was already prepared for B.
	b := stagePolicyCandidate(t, router, paths, strings.Repeat("d", 40), lifecycle.Pairing{})
	refused := server.Handle(context.Background(), restartRequest("77112233445566778899001122334504", status.Revision, *status.Core.Identity, b.CandidateID))
	if refused.Error == nil || refused.Error.Code != lifecycle.CodeUnsupported {
		t.Fatalf("actual unpaired replacement=%+v", refused)
	}
	facts, err := ReadCoreFacts(context.Background(), core.configPath, core.stateDir)
	if err != nil || facts.Identity != *status.Core.Identity || opts.Host.StartCount() != 1 {
		t.Fatalf("replacement stopped actual A: %+v %v", facts, err)
	}
	id := lifecycle.OperationID("77112233445566778899001122334505")
	admissionStarted := time.Now()
	reply := server.Handle(context.Background(), restartRequest(id, status.Revision, *status.Core.Identity, a.CandidateID))
	if reply.Error != nil {
		t.Fatalf("accepted restart admission after %s = %+v; observation=%+v receipts=%+v",
			time.Since(admissionStarted), reply.Error, opts.Host.LiveObservation(), server.currentJournal().RecentCommands)
	}
	replyAccepted(t, reply)
	// The restart worker stops the real Core, re-verifies both frozen
	// candidates and starts the successor. Bound it by the manager's own
	// manual wait instead of a tighter wall-clock assumption under shard load.
	waitFor(t, ManagerManualWait, func() bool {
		for _, row := range server.currentJournal().RecentCommands {
			if row.ID == id {
				return row.State == lifecycle.CommandCompleted
			}
		}
		return false
	})
	newFacts, err := ReadCoreFacts(context.Background(), core.configPath, core.stateDir)
	if err != nil || newFacts.Identity.PID == uint32(instance.PID) || newFacts.Build != a.Build || opts.Host.StartCount() != 2 {
		t.Fatalf("actual restart did not bind exact successor: %+v %v starts=%d", newFacts, err, opts.Host.StartCount())
	}
	stopID := lifecycle.OperationID("77112233445566778899001122334506")
	replyAccepted(t, server.Handle(context.Background(), stopRequest(stopID, server.currentJournal().Revision, newFacts.Identity)))
	waitFor(t, ManagerManualWait, func() bool {
		for _, row := range server.currentJournal().RecentCommands {
			if row.ID == stopID {
				return row.State == lifecycle.CommandCompleted
			}
		}
		return false
	})
	if observation, err := opts.Host.Observe(context.Background()); err != nil || observation.State == ObservationRunning {
		t.Fatalf("owned successor residue: %+v %v", observation, err)
	}
}

func TestActualCoreCrashAndForceAllowFreshExplicitStart(t *testing.T) {
	router := buildActualRouter(t)
	upstream, _, _ := startFakeStreamUpstream(t)
	defer upstream.Close()
	for _, force := range []bool{false, true} {
		name := "crash"
		if force {
			name = "force"
		}
		t.Run(name, func(t *testing.T) {
			clock := newFakeClock(time.Unix(1700000000, 0))
			opts := testOptions(t, clock)
			paths, _ := actualRuntimeRoot(t)
			candidate := stageActualCandidate(t, router, paths)
			core := prepareActualCoreState(t, router, paths, upstream.URL+"/v1")
			opts.Paths, opts.Build, opts.Test = paths, candidate.Build, true
			server, store := newTestServer(t, opts)
			status, instance := configureAndStartActualCore(t, server, store, candidate, core)
			ctx := context.Background()
			stopID := lifecycle.OperationID("aaaa0000bbbb1111cccc2222dddd3333")
			forceID := lifecycle.OperationID("eeee4444ffff5555aaaa6666bbbb7777")
			if force {
				if err := syscall.Kill(int(instance.PID), syscall.SIGSTOP); err != nil {
					t.Fatal(err)
				}
				replyAccepted(t, server.Handle(ctx, stopRequest(stopID, status.Revision, *status.Core.Identity)))
				waitFor(t, 5*time.Second, func() bool {
					_, ok := opts.Host.StopElapsed(stopID, *status.Core.Identity)
					return ok
				})
				clock.Advance(36 * time.Second)
				status = replyStatus(t, server.Handle(ctx, statusRequest()))
				replyAccepted(t, server.Handle(ctx, forceRequest(forceID, status.Revision, *status.Core.Identity, stopID)))
			} else {
				if err := syscall.Kill(int(instance.PID), syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
			}
			waitRegistryRemoved(t, paths.Root)
			waitFor(t, 5*time.Second, func() bool {
				current := replyStatus(t, server.Handle(ctx, statusRequest()))
				if current.Core.State == lifecycle.CoreVerified || current.ManualStop != nil || server.Reserved() != "" {
					return false
				}
				if !force {
					return true
				}
				// Exit reconciliation can clear ManualStop before the stop worker
				// records its terminal receipt and advances the revision again.
				stopCompleted, forceCompleted := false, false
				for _, receipt := range current.RecentCommands {
					if receipt.ID == stopID {
						stopCompleted = receipt.State == lifecycle.CommandCompleted
					}
					if receipt.ID == forceID {
						forceCompleted = receipt.State == lifecycle.CommandCompleted
					}
				}
				return stopCompleted && forceCompleted
			})
			if opts.Host.StartCount() != 1 {
				t.Fatalf("automatic Core revival occurred: starts=%d", opts.Host.StartCount())
			}
			foreign, err := net.Listen("tcp4", core.controlAddr)
			if err != nil {
				t.Fatal(err)
			}
			portStatus := replyStatus(t, server.Handle(ctx, statusRequest()))
			if portStatus.Core.State != lifecycle.CoreUnverified {
				t.Fatalf("busy captured port status = %+v", portStatus.Core)
			}
			blocked := server.Handle(ctx, lifecycle.Request{
				V: 1, ID: lifecycle.OperationID("12121212121212121212121212121212"), Method: lifecycle.MethodStart,
				ExpectedRevision: revision(portStatus.Revision),
				Payload:          &lifecycle.StartPayload{CandidateID: candidate.CandidateID},
			})
			if blocked.Error == nil || blocked.Error.Code != lifecycle.CodeCoreNotOwned {
				t.Fatalf("start with busy/foreign port = %+v", blocked.Error)
			}
			_ = foreign.Close()
			journal, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if journal.Job != nil {
				t.Fatalf("reconciliation created an update job: %+v", journal.Job)
			}
			status = replyStatus(t, server.Handle(ctx, statusRequest()))
			replyAccepted(t, server.Handle(ctx, lifecycle.Request{
				V: 1, ID: opC, Method: lifecycle.MethodStart, ExpectedRevision: revision(status.Revision),
				Payload: &lifecycle.StartPayload{CandidateID: candidate.CandidateID},
			}))
			waitFor(t, 20*time.Second, func() bool {
				current := replyStatus(t, server.Handle(ctx, statusRequest()))
				return current.Core.State == lifecycle.CoreVerified && current.Core.Identity != nil &&
					current.Core.Identity.PID != uint32(instance.PID)
			})
			if opts.Host.StartCount() != 2 {
				t.Fatalf("fresh explicit start count = %d", opts.Host.StartCount())
			}
			replacement, err := platform.ReadTestInstance(paths.Root)
			if err != nil || replacement.PID == instance.PID {
				t.Fatalf("fresh instance = %+v, %v", replacement, err)
			}
			t.Cleanup(func() { cleanupTestOwnedPID(t, int(replacement.PID)) })
		})
	}
}

func TestFormalRegistryExactReconcileUnblocksExplicitStart(t *testing.T) {
	opts := testOptions(t, nil)
	opts.Test = false
	server, _ := newTestServer(t, opts)
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := platform.EnsurePrivateDir(stateDir); err != nil {
		t.Fatal(err)
	}
	build := testBuild(4)
	instance := platform.Instance{
		PID: 6161, StartedAt: 1700000000001, Version: build.Version, Commit: build.Commit,
		ControlAddr: freeAddr(t), DataAddr: freeAddr(t), StateDir: stateDir,
	}
	dir, err := platform.UserInstanceDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := platform.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	cleanup, err := platform.WriteInstance(instance)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	facts := CoreFacts{Identity: lifecycle.Identity{PID: uint32(instance.PID), StartedAt: instance.StartedAt}, Build: build}
	server.captureFormalRegistry(facts, instance.ControlAddr, instance.DataAddr, instance.StateDir)
	server.mu.RLock()
	captured := server.capturedFormal
	server.mu.RUnlock()
	if captured == nil || *captured != instance {
		t.Fatalf("formal registry not captured exactly: %+v", captured)
	}
	status := replyStatus(t, server.Handle(context.Background(), statusRequest()))
	if status.Core.State != lifecycle.CoreUnverified || status.Core.Identity == nil ||
		status.Core.Identity.PID != uint32(instance.PID) {
		t.Fatalf("stale formal registry status = %+v", status.Core)
	}
	before := server.Handle(context.Background(), lifecycle.Request{
		V: 1, ID: opA, Method: lifecycle.MethodStart, ExpectedRevision: revision(status.Revision),
		Payload: &lifecycle.StartPayload{CandidateID: "candidate"},
	})
	if before.Error == nil || before.Error.Code != lifecycle.CodeCoreNotOwned {
		t.Fatalf("start under stale formal registry = %+v", before.Error)
	}
	server.reconcileFormalRegistry(facts.Identity)
	if _, err := platform.ReadInstance(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("exact formal registry was not reconciled: %v", err)
	}
	if identity, uncertain := server.externalInstance(); uncertain || identity.Validate() == nil {
		t.Fatalf("reconciled formal registry still uncertain: identity=%+v uncertain=%t", identity, uncertain)
	}
	status = replyStatus(t, server.Handle(context.Background(), statusRequest()))
	if status.Core.State != lifecycle.CoreAbsent {
		t.Fatalf("reconciled formal registry status = %+v", status.Core)
	}
	after := server.Handle(context.Background(), lifecycle.Request{
		V: 1, ID: opB, Method: lifecycle.MethodStart, ExpectedRevision: revision(status.Revision),
		Payload: &lifecycle.StartPayload{CandidateID: "candidate"},
	})
	if after.Error != nil && after.Error.Code == lifecycle.CodeCoreNotOwned {
		t.Fatalf("explicit start remained blocked after exact reconcile: %+v", after.Error)
	}
}

func TestFormalRegistryTrailingSeparatorReconcileUnblocksExplicitStart(t *testing.T) {
	opts := testOptions(t, nil)
	opts.Test = false
	server, _ := newTestServer(t, opts)
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := platform.EnsurePrivateDir(stateDir); err != nil {
		t.Fatal(err)
	}
	build := testBuild(4)
	instance := platform.Instance{
		PID: 6162, StartedAt: 1700000000002, Version: build.Version, Commit: build.Commit,
		ControlAddr: freeAddr(t), DataAddr: freeAddr(t), StateDir: stateDir,
	}
	dir, err := platform.UserInstanceDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := platform.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	cleanup, err := platform.WriteInstance(instance)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	facts := CoreFacts{Identity: lifecycle.Identity{PID: uint32(instance.PID), StartedAt: instance.StartedAt}, Build: build}
	server.captureFormalRegistry(facts, instance.ControlAddr, instance.DataAddr, stateDir+string(os.PathSeparator))
	server.mu.RLock()
	captured := server.capturedFormal
	server.mu.RUnlock()
	if captured == nil || *captured != instance {
		t.Fatalf("trailing-separator launch path was not captured exactly: %+v", captured)
	}
	status := replyStatus(t, server.Handle(context.Background(), statusRequest()))
	if status.Core.State != lifecycle.CoreUnverified || status.Core.Identity == nil ||
		status.Core.Identity.PID != uint32(instance.PID) {
		t.Fatalf("stale formal registry status = %+v", status.Core)
	}
	before := server.Handle(context.Background(), lifecycle.Request{
		V: 1, ID: opA, Method: lifecycle.MethodStart, ExpectedRevision: revision(status.Revision),
		Payload: &lifecycle.StartPayload{CandidateID: "candidate"},
	})
	if before.Error == nil || before.Error.Code != lifecycle.CodeCoreNotOwned {
		t.Fatalf("start under stale formal registry = %+v", before.Error)
	}
	server.reconcileFormalRegistry(facts.Identity)
	if _, err := platform.ReadInstance(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("exact formal registry was not reconciled: %v", err)
	}
	status = replyStatus(t, server.Handle(context.Background(), statusRequest()))
	if status.Core.State != lifecycle.CoreAbsent {
		t.Fatalf("reconciled formal registry status = %+v", status.Core)
	}
	after := server.Handle(context.Background(), lifecycle.Request{
		V: 1, ID: opB, Method: lifecycle.MethodStart, ExpectedRevision: revision(status.Revision),
		Payload: &lifecycle.StartPayload{CandidateID: "candidate"},
	})
	if after.Error != nil && after.Error.Code == lifecycle.CodeCoreNotOwned {
		t.Fatalf("explicit start remained blocked after exact reconcile: %+v", after.Error)
	}
}

func TestActualCoreReconcilePreservesReplacementRegistry(t *testing.T) {
	router := buildActualRouter(t)
	upstream, _, _ := startFakeStreamUpstream(t)
	defer upstream.Close()
	opts := testOptions(t, nil)
	paths, _ := actualRuntimeRoot(t)
	candidate := stageActualCandidate(t, router, paths)
	core := prepareActualCoreState(t, router, paths, upstream.URL+"/v1")
	opts.Paths, opts.Build, opts.Test = paths, candidate.Build, true
	server, store := newTestServer(t, opts)
	_, instance := configureAndStartActualCore(t, server, store, candidate, core)
	replacement := instance
	replacement.PID++
	replacement.StartedAt++
	replacement.ControlAddr = "127.0.0.1:1"
	replacement.DataAddr = "127.0.0.1:2"
	path := filepath.Join(paths.Root, platform.TestInstanceName)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(replacement)
	if err := platform.WritePrivateFile(path, raw); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(int(instance.PID), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		_, owned := opts.Host.OwnershipIdentity()
		return !owned
	})
	server.reconcileOnce()
	kept, err := platform.ReadTestInstance(paths.Root)
	if err != nil || kept.PID != replacement.PID {
		t.Fatalf("replacement registry was not preserved: %+v %v", kept, err)
	}
	status := replyStatus(t, server.Handle(context.Background(), statusRequest()))
	if status.Core.State != lifecycle.CoreUnverified {
		t.Fatalf("replacement registry status = %+v", status.Core)
	}
	start := server.Handle(context.Background(), lifecycle.Request{
		V: 1, ID: opC, Method: lifecycle.MethodStart, ExpectedRevision: revision(status.Revision),
		Payload: &lifecycle.StartPayload{CandidateID: candidate.CandidateID},
	})
	if start.Error == nil || start.Error.Code != lifecycle.CodeCoreNotOwned {
		t.Fatalf("start under replacement registry = %+v", start.Error)
	}
}
