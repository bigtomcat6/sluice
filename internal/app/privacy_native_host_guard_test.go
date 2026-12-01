//go:build darwin

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func nativeHostFixtureManifest(root string) (nativeHostManifest, error) {
	i, e := os.Stat(root)
	if e != nil {
		return nativeHostManifest{}, e
	}
	s := i.Sys().(*syscall.Stat_t)
	return nativeHostManifest{Version: 1, Nonce: strings.Repeat("a", 32), Device: uint64(s.Dev), Inode: s.Ino, Source: strings.Repeat("a", 64), Host: nativeHostHash([]byte("fixture")), GUI: nativeHostHash([]byte("fixture")), Artifacts: strings.Repeat("b", 64), Config: "config/core.toml", State: "container/application/state", DataPort: 21001, ControlPort: 21002, UpstreamPort: 21003, Parent: os.Getpid(), Command: "init-serve"}, nil
}

// These tests never execute the dormant host or start Core/listeners/helpers.
func TestPrivacyNativeHostActivation(t *testing.T) {
	for _, mode := range []string{"inactive", "invalid", "nonce", "unknown", "outside", "permissions", "symlink", "replaced", "used", "command", "config", "state", "hardlink", "cache_before_init", "valid"} {
		t.Run(mode, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil || os.Chmod(base, 0700) != nil {
				t.Fatal("fixture_root")
			}
			root := filepath.Join(base, "native-"+strings.Repeat("a", 32))
			if os.Mkdir(root, 0700) != nil {
				t.Fatal("fixture_root")
			}
			for _, dir := range []string{"container", "config", "bin", "state", "state/privacy", "state/privacy/model-cache"} {
				if os.Mkdir(filepath.Join(root, dir), 0700) != nil {
					t.Fatal("fixture_dir")
				}
			}
			for _, name := range []string{"bin/native-core", "bin/privacy-gui"} {
				if os.WriteFile(filepath.Join(root, name), []byte("fixture"), 0700) != nil {
					t.Fatal("fixture_exe")
				}
			}
			m, err := nativeHostFixtureManifest(root)
			if err != nil {
				t.Fatal("fixture_manifest")
			}
			if os.WriteFile(filepath.Join(root, "config/core.toml"), []byte(nativeHostConfig(m)), 0600) != nil {
				t.Fatal("fixture_config")
			}
			for name, value := range map[string]any{"source-manifest.json": map[string]any{"sha256": m.Source, "files": []any{}, "head": strings.Repeat("a", 40), "dirty": true, "scope": "fixture", "deleted": []string{}}, "native-artifacts.json": map[string]any{"sha256": m.Artifacts, "files": []any{}}} {
				raw, _ := json.Marshal(value)
				if os.WriteFile(filepath.Join(root, name), raw, 0600) != nil {
					t.Fatal("fixture_proof")
				}
			}
			raw, _ := json.Marshal(m)
			if os.WriteFile(filepath.Join(root, "native-manifest.json"), raw, 0600) != nil {
				t.Fatal("fixture_manifest")
			}
			locator, nonce := root, m.Nonce
			switch mode {
			case "inactive":
				locator, nonce = "", ""
			case "invalid":
				locator = "relative"
			case "nonce":
				nonce = strings.Repeat("b", 32)
			case "unknown":
				raw = append(raw[:len(raw)-1], []byte(`,"secret":true}`)...)
				_ = os.WriteFile(filepath.Join(root, "native-manifest.json"), raw, 0600)
			case "outside":
				m.State = "/outside"
				raw, _ = json.Marshal(m)
				_ = os.WriteFile(filepath.Join(root, "native-manifest.json"), raw, 0600)
			case "permissions":
				_ = os.Chmod(filepath.Join(root, "container"), 0755)
			case "symlink":
				_ = os.Remove(filepath.Join(root, "bin/native-core"))
				_ = os.Symlink("privacy-gui", filepath.Join(root, "bin/native-core"))
			case "replaced":
				_ = os.Rename(root, root+"-old")
				_ = os.Mkdir(root, 0700)
			case "used":
				_ = os.WriteFile(filepath.Join(root, "native-host-used"), nil, 0600)
			case "command":
				m.Command = "arbitrary"
				raw, _ = json.Marshal(m)
				_ = os.WriteFile(filepath.Join(root, "native-manifest.json"), raw, 0600)
			case "config":
				_ = os.WriteFile(filepath.Join(root, "config/core.toml"), []byte("invalid"), 0600)
			case "state":
				_ = os.Symlink(base, filepath.Join(root, "container/application"))
			case "cache_before_init":
				if os.MkdirAll(filepath.Join(root, "container/application/state/privacy/model-cache"), 0o700) != nil {
					t.Fatal("fixture_cache")
				}
			case "hardlink":
				_ = os.Link(filepath.Join(root, "bin/native-core"), filepath.Join(root, "bin/linked"))
			}
			_, active, activationErr := nativeHostActivation(locator, nonce, base)
			err = activationErr
			if mode == "valid" {
				if err != nil {
					t.Fatal("valid_rejected")
				}
			} else if mode != "inactive" && err == nil {
				t.Fatal("invalid_accepted")
			}
			if active != (mode == "valid") {
				t.Fatal("activation_mismatch")
			}
			if _, err := os.Stat(filepath.Join(root, "container/application")); mode != "state" && mode != "cache_before_init" && !os.IsNotExist(err) {
				t.Fatal("guard_provisioned")
			}
		})
	}
}

func TestPrivacyNativeHostPipeAndPortOwnership(t *testing.T) {
	for _, valid := range []bool{false, true} {
		read, write, e := os.Pipe()
		if e != nil {
			t.Fatal("pipe_fixture")
		}
		defer read.Close()
		nonce := strings.Repeat("a", 32)
		challenge := nonce
		if !valid {
			challenge = strings.Repeat("b", 32)
		}
		if _, e = write.Write([]byte(challenge + "\n")); e != nil {
			t.Fatal("pipe_fixture")
		}
		ctx, stop, e := nativeHostParentPipe(read, nonce)
		if !valid {
			_ = write.Close()
			if e == nil {
				stop()
				t.Fatal("foreign_pipe_accepted")
			}
			continue
		}
		if e != nil {
			t.Fatal("owned_pipe_rejected")
		}
		_ = write.Close()
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("parent_loss_not_cancelled")
		}
		stop()
	}
	listener, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal("port_fixture")
	}
	defer listener.Close()
	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	free, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal("port_fixture")
	}
	dataPort := uint16(free.Addr().(*net.TCPAddr).Port)
	_ = free.Close()
	if nativeHostPorts(nativeHostManifest{DataPort: dataPort, ControlPort: port}) == nil {
		t.Fatal("collision_accepted")
	}
	released, e := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", dataPort))
	if e != nil {
		t.Fatal("owned_reservation_retained")
	}
	_ = released.Close()
	_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(20 * time.Millisecond))
	connection, e := listener.Accept()
	if e == nil {
		_ = connection.Close()
		t.Fatal("competing_listener_contacted")
	}
}

func TestPrivacyNativeHostReadyWriter(t *testing.T) {
	w, ready := nativeHostReadyWriter("127.0.0.1:21001", "127.0.0.1:21002")
	_, _ = w.Write([]byte("untrusted output"))
	select {
	case <-ready:
		t.Fatal("forged_readiness")
	default:
	}
	_, _ = w.Write([]byte("sluice serving data=127.0.0.1:21001 control=127.0.0.1:21002\n"))
	select {
	case <-ready:
	default:
		t.Fatal("missing_readiness")
	}
}

func TestPrivacyNativeHostInitBeforeCacheHandoff(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	root, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil || os.Chmod(root, 0o700) != nil {
		t.Fatal("fixture_root")
	}
	for _, name := range []string{"container/application/state", "state/privacy/model-cache", "config"} {
		if os.MkdirAll(filepath.Join(root, name), 0o700) != nil {
			t.Fatal("fixture_layout")
		}
	}
	if os.WriteFile(filepath.Join(root, "state/privacy/model-cache/fixture"), []byte("synthetic-pinned-bytes"), 0o600) != nil {
		t.Fatal("fixture_artifact")
	}
	pin, e := os.OpenRoot(root)
	if e != nil {
		t.Fatal("fixture_pin")
	}
	defer pin.Close()
	if nativeHostMoveCache(pin) == nil {
		t.Fatal("cache_admitted_before_policy_pair")
	}
	container, e := openAbsolutePrivacyRoot(pin, "container")
	if e != nil {
		t.Fatal("fixture_container")
	}
	defer container.Close()
	args := []string{"--config", filepath.Join(root, "config/core.toml"), "--state-dir", filepath.Join(root, "container/application/state"), "init"}
	if RunWithPrivacyContainer(context.Background(), args, io.Discard, io.Discard, container) != ExitSuccess {
		t.Fatal("pristine_init_failed")
	}
	before, e := pin.Lstat("container/application/state/privacy.key")
	if e != nil {
		t.Fatal("policy_pair_missing")
	}
	if nativeHostMoveCache(pin) != nil {
		t.Fatal("initialized_cache_handoff_failed")
	}
	raw, e := pin.ReadFile("container/application/state/privacy/model-cache/fixture")
	if e != nil || string(raw) != "synthetic-pinned-bytes" {
		t.Fatal("cache_handoff_bytes")
	}
	if _, e = pin.Lstat("state/privacy/model-cache"); !os.IsNotExist(e) {
		t.Fatal("staging_cache_retained")
	}
	if RunWithPrivacyContainer(context.Background(), args, io.Discard, io.Discard, container) != ExitSuccess {
		t.Fatal("initialized_policy_unavailable_after_handoff")
	}
	after, e := pin.Lstat("container/application/state/privacy.key")
	if e != nil || !os.SameFile(before, after) {
		t.Fatal("policy_key_replaced_by_handoff")
	}
}
func TestPrivacyNativeHostFailureReceiptClosedAndExclusive(t *testing.T) {
	root, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil || os.Chmod(root, 0o700) != nil {
		t.Fatal("fixture_root")
	}
	raw := []byte("{}")
	if os.WriteFile(filepath.Join(root, "native-manifest.json"), raw, 0o600) != nil {
		t.Fatal("fixture_manifest")
	}
	info, _ := os.Lstat(root)
	g := &nativeHostGuard{root: root, info: info, raw: raw, manifest: nativeHostManifest{Nonce: strings.Repeat("a", 32), Source: strings.Repeat("b", 64), Host: strings.Repeat("c", 64)}}
	pin, e := os.OpenRoot(root)
	if e != nil {
		t.Fatal("fixture_pin")
	}
	defer pin.Close()
	if nativeHostWriteFailure(g, pin, "SYNTHETIC_PRIVATE_SENTINEL", ExitUnavailable) == nil {
		t.Fatal("arbitrary_stage_written")
	}
	if _, e := pin.Lstat("native-host-failure.json"); !os.IsNotExist(e) {
		t.Fatal("invalid_stage_side_effect")
	}
	if nativeHostWriteFailure(g, pin, "init", ExitUnavailable) != nil {
		t.Fatal("failure_receipt_missing")
	}
	value, e := nativeHostRead(root, "native-host-failure.json", 4096)
	if e != nil {
		t.Fatal("failure_receipt_permissions")
	}
	var record map[string]json.RawMessage
	if json.Unmarshal(value, &record) != nil || len(record) != 6 || string(record["stage"]) != `"init"` || string(record["exit_code"]) != "3" {
		t.Fatal("failure_receipt_shape")
	}
	if nativeHostWriteFailure(g, pin, "serve", ExitInput) == nil {
		t.Fatal("failure_receipt_overwritten")
	}
}
