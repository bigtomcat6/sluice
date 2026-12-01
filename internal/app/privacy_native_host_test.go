//go:build darwin

package app

// Dormant native-trial host. This file is absent from every production binary.
// It is not a path override for Run: this trusted host validates and provisions
// its own fixed container, then lends that capability to the existing entry.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/privacy/pii"
)

const nativeHostParent = "/private/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode"

type nativeHostManifest struct {
	Version      int    `json:"version"`
	Nonce        string `json:"nonce"`
	Device       uint64 `json:"device"`
	Inode        uint64 `json:"inode"`
	Source       string `json:"source_sha256"`
	Host         string `json:"host_sha256"`
	GUI          string `json:"gui_sha256"`
	Artifacts    string `json:"artifact_sha256"`
	Config       string `json:"config"`
	State        string `json:"state"`
	DataPort     uint16 `json:"data_port"`
	ControlPort  uint16 `json:"control_port"`
	UpstreamPort uint16 `json:"upstream_port"`
	Parent       int    `json:"parent_pid"`
	Command      string `json:"command"`
}
type nativeHostGuard struct {
	root     string
	info     os.FileInfo
	manifest nativeHostManifest
	pins     map[string]os.FileInfo
	raw      []byte
}

func nativeHostConfig(m nativeHostManifest) string {
	return fmt.Sprintf("schema_version = 4\n[server]\ndata_addr = \"127.0.0.1:%d\"\ncontrol_addr = \"127.0.0.1:%d\"\n", m.DataPort, m.ControlPort)
}

func nativeHostError() error { return errors.New("native_host_invalid") }
func nativeHostHex(s string, n int) bool {
	return len(s) == n && strings.Trim(s, "0123456789abcdef") == ""
}
func nativeHostPrivate(info os.FileInfo, dir bool) bool {
	s, ok := info.Sys().(*syscall.Stat_t)
	return ok && s.Uid == uint32(os.Getuid()) && info.Mode()&os.ModeSymlink == 0 && info.Mode().Perm()&0077 == 0 && info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0 && ((dir && info.IsDir()) || (!dir && info.Mode().IsRegular() && s.Nlink == 1))
}
func nativeHostRead(root, name string, limit int64) ([]byte, error) {
	path := filepath.Join(root, name)
	if filepath.IsAbs(name) || filepath.Clean(name) != name || name == "." || strings.HasPrefix(name, "..") {
		return nil, nativeHostError()
	}
	for p := filepath.Dir(path); ; p = filepath.Dir(p) {
		i, e := os.Lstat(p)
		if e != nil || !nativeHostPrivate(i, true) {
			return nil, nativeHostError()
		}
		if p == root {
			break
		}
	}
	pin, e := os.OpenRoot(root)
	if e != nil {
		return nil, nativeHostError()
	}
	defer pin.Close()
	before, e := pin.Lstat(name)
	if e != nil || !nativeHostPrivate(before, false) || before.Size() > limit {
		return nil, nativeHostError()
	}
	f, e := pin.Open(name)
	if e != nil {
		return nil, nativeHostError()
	}
	defer f.Close()
	opened, e := f.Stat()
	if e != nil || !os.SameFile(before, opened) {
		return nil, nativeHostError()
	}
	raw, e := io.ReadAll(io.LimitReader(f, limit+1))
	after, a := pin.Lstat(name)
	if e != nil || a != nil || !os.SameFile(opened, after) || !nativeHostPrivate(after, false) || int64(len(raw)) > limit {
		return nil, nativeHostError()
	}
	return raw, nil
}
func nativeHostHash(raw []byte) string { h := sha256.Sum256(raw); return hex.EncodeToString(h[:]) }
func nativeHostCheck(root, nonce, parent string) (*nativeHostGuard, error) {
	if filepath.Dir(root) != parent || filepath.Clean(root) != root || !filepath.IsAbs(root) || filepath.Base(root) != "native-"+nonce || !nativeHostHex(nonce, 32) {
		return nil, nativeHostError()
	}
	parentInfo, e := os.Lstat(parent)
	if e != nil || !parentInfo.IsDir() || parentInfo.Mode().Perm()&0022 != 0 || parentInfo.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return nil, nativeHostError()
	}
	for p := root; ; p = filepath.Dir(p) {
		i, e := os.Lstat(p)
		if e != nil || !i.IsDir() || i.Mode()&os.ModeSymlink != 0 {
			return nil, nativeHostError()
		}
		if p == "/" {
			break
		}
	}
	info, e := os.Lstat(root)
	if e != nil || !nativeHostPrivate(info, true) {
		return nil, nativeHostError()
	}
	raw, e := nativeHostRead(root, "native-manifest.json", 16384)
	if e != nil {
		return nil, e
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var m nativeHostManifest
	if d.Decode(&m) != nil || d.Decode(new(any)) != io.EOF {
		return nil, nativeHostError()
	}
	s := info.Sys().(*syscall.Stat_t)
	if m.Version != 1 || m.Nonce != nonce || m.Device != uint64(s.Dev) || m.Inode != s.Ino || !nativeHostHex(m.Source, 64) || !nativeHostHex(m.Host, 64) || !nativeHostHex(m.GUI, 64) || !nativeHostHex(m.Artifacts, 64) || m.Config != "config/core.toml" || m.State != "container/application/state" || m.Command != "init-serve" || m.Parent < 2 || m.DataPort < 1024 || m.ControlPort < 1024 || m.UpstreamPort < 1024 || m.DataPort == m.ControlPort || m.DataPort == m.UpstreamPort || m.ControlPort == m.UpstreamPort {
		return nil, nativeHostError()
	}
	for _, name := range []string{"container", "config", "bin"} {
		// Guard validation precedes any provisioner or Run invocation.
		i, e := os.Lstat(filepath.Join(root, name))
		if e != nil || !nativeHostPrivate(i, true) {
			return nil, nativeHostError()
		}
	}
	for name, want := range map[string]string{"source-manifest.json": m.Source, "native-artifacts.json": m.Artifacts} {
		proof, e := nativeHostRead(root, name, 8<<20)
		if e != nil {
			return nil, nativeHostError()
		}
		var value map[string]json.RawMessage
		if json.Unmarshal(proof, &value) != nil {
			return nil, nativeHostError()
		}
		var hash string
		if json.Unmarshal(value["sha256"], &hash) != nil || hash != want {
			return nil, nativeHostError()
		}
		allowed := map[string]bool{"files": true, "sha256": true}
		if name == "source-manifest.json" {
			for _, key := range []string{"head", "dirty", "scope", "deleted"} {
				allowed[key] = true
			}
		}
		if len(value) != len(allowed) {
			return nil, nativeHostError()
		}
		for key := range value {
			if !allowed[key] {
				return nil, nativeHostError()
			}
		}
	}
	config, e := nativeHostRead(root, m.Config, 1024)
	if e != nil || string(config) != nativeHostConfig(m) {
		return nil, nativeHostError()
	}
	// Runtime state must be pristine; policy/key initialization deliberately
	// rejects a model-cache-only privacy directory as incomplete prior state.
	for _, scope := range []string{"container", "state"} {
		count := 0
		if e := filepath.WalkDir(filepath.Join(root, scope), func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nativeHostError()
			}
			count++
			if count > 256 {
				return nativeHostError()
			}
			rel, _ := filepath.Rel(filepath.Join(root, scope), path)
			info, e := entry.Info()
			if e != nil || !nativeHostPrivate(info, entry.IsDir()) {
				return nativeHostError()
			}
			allowed := rel == "."
			if scope == "container" {
				allowed = allowed || rel == "application" || rel == "application/state"
				if !entry.IsDir() {
					allowed = false
				}
			} else {
				allowed = allowed || rel == "privacy" || rel == "privacy/model-cache" || strings.HasPrefix(rel, "privacy/model-cache/")
			}
			if !allowed {
				return nativeHostError()
			}
			return nil
		}); e != nil {
			return nil, nativeHostError()
		}
	}
	for _, name := range []string{"state", "state/privacy", "state/privacy/model-cache"} {
		info, e := os.Lstat(filepath.Join(root, name))
		if e != nil || !nativeHostPrivate(info, true) {
			return nil, nativeHostError()
		}
	}
	for name, hash := range map[string]string{"bin/native-core": m.Host, "bin/privacy-gui": m.GUI} {
		b, e := nativeHostRead(root, name, 512<<20)
		if e != nil || nativeHostHash(b) != hash {
			return nil, nativeHostError()
		}
	}
	for _, name := range []string{"native-host-used", "native-ready.json", "native-ready-complete", "native-host-joined.json", "native-probe.json", "native-probe-complete", "native-host-failure.json"} {
		if _, e := os.Lstat(filepath.Join(root, name)); !os.IsNotExist(e) {
			return nil, nativeHostError()
		}
	}
	pins := make(map[string]os.FileInfo)
	for _, name := range []string{"container", "config", "bin", "config/core.toml", "bin/native-core", "bin/privacy-gui", "source-manifest.json", "native-artifacts.json", "state", "state/privacy", "state/privacy/model-cache"} {
		info, e := os.Lstat(filepath.Join(root, name))
		if e != nil {
			return nil, nativeHostError()
		}
		pins[name] = info
	}
	return &nativeHostGuard{root: root, info: info, manifest: m, pins: pins, raw: raw}, nil
}
func nativeHostActivation(root, nonce, parent string) (*nativeHostGuard, bool, error) {
	if root == "" && nonce == "" {
		return nil, false, nil
	}
	g, e := nativeHostCheck(root, nonce, parent)
	return g, e == nil, e
}
func nativeHostPorts(m nativeHostManifest) error {
	var listeners []net.Listener
	defer func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()
	for _, port := range []uint16{m.DataPort, m.ControlPort} {
		ln, e := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if e != nil {
			return errors.New("native_host_port_collision")
		}
		listeners = append(listeners, ln)
	}
	return nil
}
func nativeHostParentPipe(input *os.File, nonce string) (context.Context, func(), error) {
	info, e := input.Stat()
	if e != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return nil, nil, nativeHostError()
	}
	fd, e := syscall.Dup(int(input.Fd()))
	if e != nil {
		return nil, nil, nativeHostError()
	}
	if syscall.SetNonblock(fd, true) != nil {
		_ = syscall.Close(fd)
		return nil, nil, nativeHostError()
	}
	pipe := os.NewFile(uintptr(fd), "native-parent-pipe")
	if pipe == nil {
		_ = syscall.Close(fd)
		return nil, nil, nativeHostError()
	}
	if pipe.SetReadDeadline(time.Now().Add(5*time.Second)) != nil {
		_ = pipe.Close()
		return nil, nil, nativeHostError()
	}
	challenge := make([]byte, 33)
	if _, e = io.ReadFull(pipe, challenge); e != nil || string(challenge) != nonce+"\n" {
		_ = pipe.Close()
		return nil, nil, nativeHostError()
	}
	if pipe.SetReadDeadline(time.Time{}) != nil {
		_ = pipe.Close()
		return nil, nil, nativeHostError()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	done := make(chan struct{})
	go func() { defer close(done); var b [1]byte; _, _ = pipe.Read(b[:]); cancel() }()
	return ctx, func() { cancel(); _ = pipe.Close(); <-done }, nil
}
func (g *nativeHostGuard) check() error {
	for path := g.root; ; path = filepath.Dir(path) {
		info, e := os.Lstat(path)
		if e != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nativeHostError()
		}
		if path == "/" {
			break
		}
	}
	i, e := os.Lstat(g.root)
	if e != nil || !os.SameFile(g.info, i) || !nativeHostPrivate(i, true) {
		return nativeHostError()
	}
	for name, before := range g.pins {
		after, e := os.Lstat(filepath.Join(g.root, name))
		if e != nil || !os.SameFile(before, after) || !nativeHostPrivate(after, before.IsDir()) || !before.IsDir() && (before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || before.Mode() != after.Mode()) {
			return nativeHostError()
		}
	}
	raw, e := nativeHostRead(g.root, "native-manifest.json", 16384)
	if e != nil || !bytes.Equal(raw, g.raw) {
		return nativeHostError()
	}
	return nil
}

type nativeReadyWriter struct {
	expected []byte
	ready    chan struct{}
	once     sync.Once
}

func (w *nativeReadyWriter) Write(p []byte) (int, error) {
	if bytes.Equal(p, w.expected) {
		w.once.Do(func() { close(w.ready) })
	}
	return len(p), nil
}
func nativeHostReadyWriter(data, control string) (io.Writer, <-chan struct{}) {
	w := &nativeReadyWriter{expected: []byte(fmt.Sprintf("sluice serving data=%s control=%s\n", data, control)), ready: make(chan struct{})}
	return w, w.ready
}

func TestPrivacyNativeCoreHost(t *testing.T) {
	root, nonce := os.Getenv("MODELROUTER_NATIVE_ROOT"), os.Getenv("MODELROUTER_NATIVE_NONCE")
	g, active, e := nativeHostActivation(root, nonce, nativeHostParent)
	if !active && e == nil {
		t.Skip("explicit_native_host_only")
	}
	if len(os.Args) != 3 || os.Args[1] != "-test.run=^TestPrivacyNativeCoreHost$" || os.Args[2] != "-test.timeout=12m" {
		t.Fatal("native_host_command")
	}
	if e != nil {
		t.Fatal("native_host_guard")
	}
	if g.manifest.Parent != os.Getppid() || os.Getenv("ROUTER_TEST_INSTANCE") != "1" {
		t.Fatal("native_host_parent")
	}
	executable, e := os.Executable()
	if e != nil {
		t.Fatal("native_host_executable")
	}
	actual, e := os.Stat(executable)
	expected, expectedErr := os.Stat(filepath.Join(root, "bin/native-core"))
	if e != nil || expectedErr != nil || !os.SameFile(actual, expected) {
		t.Fatal("native_host_executable")
	}
	// The private parent pipe carries only this invocation's nonce and EOF. It
	// never carries argv, credentials, settings or observations.
	ctx, stopParent, e := nativeHostParentPipe(os.Stdin, nonce)
	if e != nil {
		t.Fatal("native_host_challenge")
	}
	defer stopParent()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pin, e := os.OpenRoot(root)
	if e != nil {
		t.Fatal("native_host_root")
	}
	defer pin.Close()
	stage, exitCode := "preflight", -1
	defer func() {
		if t.Failed() && nativeHostWriteFailure(g, pin, stage, exitCode) != nil {
			t.Error("native_host_failure_receipt")
		}
	}()
	if g.check() != nil {
		t.Fatal("native_host_substitution")
	}
	// Exclusive binds detect collision without connecting to any competing
	// listener. Final ownership is signaled ONLY by this Core's post-bind writer.
	if nativeHostPorts(g.manifest) != nil {
		t.Fatal("native_host_port_collision")
	}
	container, e := pin.OpenRoot("container")
	if e != nil {
		t.Fatal("native_host_container")
	}
	defer container.Close()
	config, state := filepath.Join(root, g.manifest.Config), filepath.Join(root, g.manifest.State)
	args := []string{"--config", config, "--state-dir", state, "init"}
	for _, name := range []string{"container/application", "container/application/state"} {
		info, e := os.Lstat(filepath.Join(root, name))
		if e != nil || !nativeHostPrivate(info, true) {
			t.Fatal("native_host_state_identity")
		}
		g.pins[name] = info
	}
	// Only staging is verified before init. No launch occurs here, and the
	// initialized runtime performs another production Verify after cache move.
	stage = "staging_verify"
	staging := filepath.Join(root, "state")
	installer, e := pii.NewInstaller(ctx, staging, pii.PinnedManifest(), pii.InstallDeps{})
	if e != nil {
		t.Fatal("native_host_installer")
	}
	if _, e = installer.Verify(ctx); e != nil {
		t.Fatal("native_host_artifacts")
	}
	if installer.CancelAndWait(ctx) != nil {
		t.Fatal("native_host_installer_join")
	}
	used, e := pin.OpenFile("native-host-used", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		t.Fatal("native_host_replay")
	}
	_ = used.Close()
	stage = "init"
	if g.check() != nil {
		t.Fatal("native_host_substitution")
	}
	exitCode = RunWithPrivacyContainer(ctx, args, io.Discard, io.Discard, container)
	if exitCode != ExitSuccess {
		t.Fatal("native_host_init")
	}
	stage = "cache_handoff"
	if g.check() != nil || nativeHostMoveCache(pin) != nil {
		t.Fatal("native_host_cache_handoff")
	}
	cacheInfo := g.pins["state/privacy/model-cache"]
	delete(g.pins, "state/privacy/model-cache")
	moved, e := os.Lstat(filepath.Join(state, "privacy/model-cache"))
	if e != nil || !os.SameFile(cacheInfo, moved) {
		t.Fatal("native_host_cache_identity")
	}
	g.pins["container/application/state/privacy/model-cache"] = moved
	privacyInfo, e := os.Lstat(filepath.Join(state, "privacy"))
	if e != nil || !nativeHostPrivate(privacyInfo, true) {
		t.Fatal("native_host_state_identity")
	}
	g.pins["container/application/state/privacy"] = privacyInfo
	stage = "runtime_verify"
	runtimeInstaller, e := pii.NewInstaller(ctx, state, pii.PinnedManifest(), pii.InstallDeps{})
	if e != nil {
		t.Fatal("native_host_runtime_installer")
	}
	if _, e = runtimeInstaller.Verify(ctx); e != nil {
		t.Fatal("native_host_runtime_artifacts")
	}
	if runtimeInstaller.CancelAndWait(ctx) != nil {
		t.Fatal("native_host_runtime_installer_join")
	}
	stage = "routing"
	exitCode = -1
	// Synthetic fixed routing only; no user accounts, keys, URLs or argv are
	// accepted. No model/helper launch happens until the mounted UI enables it.
	doc := credentials.EmptyRouter()
	doc.Models = []credentials.RouterModel{{ID: "native", ContextLimit: 32768, OutputLimit: 1024}}
	doc.Providers = []credentials.RouterProvider{{ID: "native", BaseURL: fmt.Sprintf("http://127.0.0.1:%d/v1", g.manifest.UpstreamPort), Auth: credentials.RouterAuth{Type: "api", Key: "native-synthetic"}, Models: []credentials.RouterProviderModel{{Model: "native", Upstream: "native"}}}}
	doc.Links = []credentials.RouterLink{{ID: "native", Models: []string{"native"}, Model: "native", Providers: []string{"native"}}}
	if g.check() != nil {
		t.Fatal("native_host_substitution")
	}
	if _, e := credentials.WriteRouter(filepath.Join(state, "router.json"), doc); e != nil {
		t.Fatal("native_host_route")
	}
	stage = "serve"
	data, control := fmt.Sprintf("127.0.0.1:%d", g.manifest.DataPort), fmt.Sprintf("127.0.0.1:%d", g.manifest.ControlPort)
	writer, ready := nativeHostReadyWriter(data, control)
	done := make(chan int, 1)
	args[len(args)-1] = "serve"
	go func() { done <- RunWithPrivacyContainer(ctx, args, writer, io.Discard, container) }()
	select {
	case <-ready:
		stage = "readiness_receipt"
		if g.check() != nil {
			cancel()
			<-done
			t.Fatal("native_host_substitution")
		}
		f, e := pin.OpenFile("native-ready.json", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			cancel()
			<-done
			t.Fatal("native_host_receipt")
		}
		e = json.NewEncoder(f).Encode(struct {
			Nonce  string `json:"nonce"`
			Source string `json:"source_sha256"`
			Host   string `json:"host_sha256"`
			PID    int    `json:"pid"`
		}{nonce, g.manifest.Source, g.manifest.Host, os.Getpid()})
		if e == nil {
			e = f.Sync()
		}
		closeErr := f.Close()
		if e != nil || closeErr != nil {
			cancel()
			<-done
			t.Fatal("native_host_receipt")
		}
		complete, e := pin.OpenFile("native-ready-complete", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			cancel()
			<-done
			t.Fatal("native_host_receipt")
		}
		if complete.Close() != nil {
			cancel()
			<-done
			t.Fatal("native_host_receipt")
		}
	case exitCode = <-done:
		t.Fatal("native_host_start_failed")
	case <-ctx.Done():
		cancel()
		<-done
		t.Fatal("native_host_start_cancelled")
	}
	stage = "shutdown"
	code := <-done
	exitCode = code
	if code != ExitSuccess || g.check() != nil {
		t.Fatal("native_host_shutdown")
	}
	stage = "join_receipt"
	f, e := pin.OpenFile("native-host-joined.json", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		t.Fatal("native_host_join_receipt")
	}
	if json.NewEncoder(f).Encode(map[string]any{"nonce": nonce, "joined": true}) != nil || f.Close() != nil {
		t.Fatal("native_host_join_receipt")
	}
}

// Test-host-only handoff. Fixed paths and descriptor-relative rename preserve
// initialized policy/key files; no token, settings or credential is imported.
func nativeHostMoveCache(pin *os.Root) error {
	if pin == nil {
		return nativeHostError()
	}
	for _, name := range []string{"container/application/state/privacy.json", "container/application/state/privacy.key"} {
		info, e := pin.Lstat(name)
		if e != nil || !nativeHostPrivate(info, false) {
			return nativeHostError()
		}
	}
	for _, name := range []string{"state", "state/privacy", "state/privacy/model-cache"} {
		info, e := pin.Lstat(name)
		if e != nil || !nativeHostPrivate(info, true) {
			return nativeHostError()
		}
	}
	runtime, e := pin.OpenRoot("container/application/state")
	if e != nil {
		return nativeHostError()
	}
	defer runtime.Close()
	if _, e = runtime.Lstat("privacy"); os.IsNotExist(e) {
		if platform.CreatePrivateDirAt(runtime, "privacy") != nil {
			return nativeHostError()
		}
	} else if e != nil {
		return nativeHostError()
	}
	info, e := runtime.Lstat("privacy")
	if e != nil || !nativeHostPrivate(info, true) {
		return nativeHostError()
	}
	if _, e = runtime.Lstat("privacy/model-cache"); !os.IsNotExist(e) {
		return nativeHostError()
	}
	if pin.Rename("state/privacy/model-cache", "container/application/state/privacy/model-cache") != nil {
		return nativeHostError()
	}
	return nil
}
func nativeHostWriteFailure(g *nativeHostGuard, pin *os.Root, stage string, code int) error {
	allowed := map[string]bool{"preflight": true, "staging_verify": true, "init": true, "cache_handoff": true, "runtime_verify": true, "routing": true, "serve": true, "readiness_receipt": true, "shutdown": true, "join_receipt": true}
	if g == nil || pin == nil || !allowed[stage] || code < -1 || code > 4 || g.check() != nil {
		return nativeHostError()
	}
	file, e := pin.OpenFile("native-host-failure.json", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if e != nil {
		return nativeHostError()
	}
	e = json.NewEncoder(file).Encode(struct {
		Version int    `json:"version"`
		Nonce   string `json:"nonce"`
		Source  string `json:"source_sha256"`
		Host    string `json:"host_sha256"`
		Stage   string `json:"stage"`
		Exit    int    `json:"exit_code"`
	}{1, g.manifest.Nonce, g.manifest.Source, g.manifest.Host, stage, code})
	if e == nil {
		e = file.Sync()
	}
	closed := file.Close()
	if e != nil || closed != nil {
		return nativeHostError()
	}
	return nil
}
