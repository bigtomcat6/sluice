package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestNativeConfiguredSyntheticUpstreams(t *testing.T) {
	root := t.TempDir()
	closeUpstreams, err := startSyntheticUpstreams(root)
	if err != nil {
		t.Fatal(err)
	}
	defer closeUpstreams()
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: time.Second}
	defer client.CloseIdleConnections()
	for i, provider := range []string{"a", "b", "c"} {
		for _, valid := range []bool{false, true} {
			req, err := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", 18881+i), strings.NewReader(`{"model":"same-model","messages":[{"role":"user","content":"first"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			if valid {
				req.Header.Set("Authorization", "Bearer smoke-"+provider)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if !valid {
				if resp.StatusCode != 500 {
					t.Fatal("fixture accepted wrong key")
				}
				continue
			}
			if resp.StatusCode != 200 || !bytes.Contains(raw, []byte(`tool_calls`)) || !bytes.Contains(raw, []byte(`9007199254740993`)) {
				t.Fatal("fixture changed tool response")
			}
		}
	}
	raw, err := os.ReadFile(filepath.Join(root, "counts.json"))
	if err != nil {
		t.Fatal(err)
	}
	var counts map[string]int
	if json.Unmarshal(raw, &counts) != nil || len(counts) != 3 || counts["a"] != 1 || counts["b"] != 1 || counts["c"] != 1 {
		t.Fatal("fixture recorded rejected request or lost counts")
	}
}

// Real console mutations, not marker-only mocks. The observer must reject every
// dirty zero-exit child before it frees its console or restores anything itself.
func TestNativeConsoleLifecycle(t *testing.T) {
	t.Run("diagnostics", testRestorationDifferences)
	root := filepath.Join(t.TempDir(), "console 测试")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(root, "observer.exe")
	if out, err := exec.Command("go", "build", "-o", helper, ".").CombinedOutput(); err != nil {
		t.Fatalf("build observer: %v: %s", err, out)
	}
	for _, mode := range []string{"clean", "dirty-input", "dirty-output", "dirty-cursor", "dirty-buffer", "marker-only", "nonzero"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, helper, "tui", os.Args[0], "-test.run=^TestConsoleFixture$", "--", mode)
			cmd.Env = consoleObserverEnv("OPENROUTER_API_KEY=synthetic-poison", "OPENCODE_GO_API_KEY=synthetic-poison", "ROUTER_CONTROL_TOKEN=synthetic-poison")
			out, err := cmd.CombinedOutput()
			if mode == "clean" {
				if err != nil || !strings.Contains(string(out), "TUI_RESTORED") {
					t.Fatalf("clean: %v: %s", err, out)
				}
			} else {
				// The worker retains its original fixed diagnostic; its supervisor
				// additionally reports the nonzero worker exit, never child text.
				detail, supervised := strings.CutSuffix(strings.TrimSpace(string(out)), "\nsupervisor worker exit nonzero")
				if !supervised {
					t.Fatalf("missing supervisor failure diagnostic: %v: %s", err, out)
				}
				want := "TUI terminal not restored: changed="
				switch mode {
				case "dirty-input":
					want += "input_mode"
				case "dirty-output":
					want += "output_mode"
				case "dirty-cursor":
					want += "cursor_visible"
				case "dirty-buffer":
					// Remaining in the alternate buffer can also change its size
					// and viewport, but must not conceal dirty modes or cursor state.
					fields, ok := strings.CutPrefix(detail, want)
					if !ok || !slices.Contains(strings.Split(fields, ","), "main_buffer") {
						t.Fatalf("dirty buffer must change main_buffer: %v: %s", err, out)
					}
					for _, field := range strings.Split(fields, ",") {
						switch field {
						case "buffer_width", "buffer_height", "window_left", "window_top", "window_right", "window_bottom", "main_buffer":
						default:
							t.Fatalf("dirty buffer also changed unrelated field %q", field)
						}
					}
					want += fields
				}
				if mode == "marker-only" {
					const prefix = "TUI product frame not observed: "
					payload, ok := strings.CutPrefix(detail, prefix)
					if !ok || len(payload) > 1024 {
						t.Fatalf("missing bounded frame diagnostic: %v", err)
					}
					var diagnostic frameDiagnostic
					if err := json.Unmarshal([]byte(payload), &diagnostic); err != nil {
						t.Fatal(err)
					}
					// Good report text and a product phrase on stderr must still
					// fail: none is a real screen sample or restoration evidence.
					if diagnostic.Samples == 0 || diagnostic.ScreenChanged || diagnostic.ResizeBannerSeen ||
						!diagnostic.NativeLoadedReport || !diagnostic.RenderedReport || diagnostic.StderrOverflow ||
						diagnostic.NativeResolvedPhase || diagnostic.RenderedPhase || diagnostic.StderrBytes == 0 ||
						diagnostic.InitialColumns <= 0 || diagnostic.InitialRows <= 0 ||
						diagnostic.LastColumns != diagnostic.InitialColumns || diagnostic.LastRows != diagnostic.InitialRows {
						t.Fatalf("marker-only diagnostic misclassified fixed evidence: %+v", diagnostic)
					}
					want = prefix + payload
				}
				if mode == "nonzero" {
					want = "TUI child exit was nonzero"
				}
				if err == nil || detail != want {
					t.Fatalf("observer must reject %s for %q: %v: %s", mode, want, err, out)
				}
			}
		})
	}
	for _, mode := range []string{"core-clean", "core-nonzero", "core-early"} {
		t.Run(mode, func(t *testing.T) {
			stop := filepath.Join(root, mode+".stop")
			ctx, cancel := context.WithTimeout(context.Background(), 160*time.Second)
			defer cancel()
			// Fixture installs its handler before announcing readiness in this file.
			ready := stop + ".ready"
			cmd := exec.CommandContext(ctx, helper, "core", stop, os.Args[0], "-test.run=^TestConsoleFixture$", "--", mode, ready)
			cmd.Env = consoleObserverEnv()
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					// Failure cleanup only; don't leave the fixture attached to an
					// orphaned console if readiness itself fails.
					if err := os.WriteFile(stop, nil, 0o600); err != nil {
						t.Errorf("signal owned fixture: %v", err)
					}
					// cmd.Process retains the launch-owned supervisor handle; its
					// private Job closes if this test has to stop it early.
					cmd.Process.Kill()
					cmd.Wait()
				}
			}()
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(ready); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("fixture readiness timed out")
				}
				time.Sleep(20 * time.Millisecond)
			}
			time.Sleep(100 * time.Millisecond)
			if err := os.WriteFile(stop, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			err := cmd.Wait()
			want := "CORE_CLEAN_EXIT Ctrl+Break zero_exit"
			if mode == "core-early" {
				want = "Core exited before Ctrl+Break"
			}
			if mode == "core-nonzero" {
				want = "Core child exit was nonzero"
			}
			if (err == nil) != (mode == "core-clean") || !strings.Contains(output.String(), want) {
				t.Fatalf("%s exit: %v: %s", mode, err, output.String())
			}
		})
	}
}

func consoleObserverEnv(extra ...string) []string {
	return append(os.Environ(), extra...)
}

// Same independently verified inherited seed: a clean fixture must pass the
// unchanged full native equality; visibility AND size mutations must fail it.
// Delayed observations never rescue dirty zero-exit children.
func TestNativeConsoleSeededCursor(t *testing.T) {
	root := t.TempDir()
	helper := filepath.Join(root, "observer.exe")
	if out, err := exec.Command("go", "build", "-o", helper, ".").CombinedOutput(); err != nil {
		t.Fatalf("build observer: %v: %s", err, out)
	}
	for _, seed := range []struct {
		token         string
		size, visible uint32
	}{{"25", 25, 1}, {"60", 60, 0}, {"1", 1, 1}, {"100", 100, 0}} {
		for _, mode := range []string{"clean", "dirty-cursor", "dirty-cursor-size"} {
			t.Run(seed.token+"/"+mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, helper, "--cursor-baseline", strconv.FormatUint(uint64(seed.size), 10), strconv.FormatUint(uint64(seed.visible), 10),
					"tui", os.Args[0], "-test.run=^TestConsoleFixture$", "--", mode,
					strconv.FormatUint(uint64(seed.size), 10), strconv.FormatUint(uint64(seed.visible), 10))
				cmd.Env = consoleObserverEnv("OPENROUTER_API_KEY=synthetic-poison", "ROUTER_CONTROL_TOKEN=synthetic-poison")
				out, err := cmd.CombinedOutput()
				if mode == "clean" {
					if err != nil || strings.TrimSpace(string(out)) != "TUI_RESTORED zero_exit modes main_buffer cursor product_frame native_library" {
						t.Fatalf("clean seeded fixture failed: %v: %s", err, out)
					}
					return
				}
				field := "cursor_visible"
				if mode == "dirty-cursor-size" {
					field = "cursor_size"
				}
				if err == nil || strings.TrimSpace(string(out)) != "TUI terminal not restored: changed="+field+"\nsupervisor worker exit nonzero" {
					t.Fatalf("dirty seed accepted or unrelated failure: %v: %s", err, out)
				}
			})
		}
	}
}

// Every compared field must have a distinct safe diagnostic. No arbitrary
// child text is accepted by this formatter, even for the screen mismatch.
func testRestorationDifferences(t *testing.T) {
	for _, tc := range []struct {
		field  string
		change func(*consoleState)
	}{
		{"input_mode", func(s *consoleState) { s.Input = 1 }},
		{"output_mode", func(s *consoleState) { s.Output = 1 }},
		{"cursor_size", func(s *consoleState) { s.Cursor.Size = 1 }},
		{"cursor_visible", func(s *consoleState) { s.Cursor.Visible = 1 }},
		{"cursor_x", func(s *consoleState) { s.Position.X = 1 }},
		{"cursor_y", func(s *consoleState) { s.Position.Y = 1 }},
		{"buffer_width", func(s *consoleState) { s.Size.X = 1 }},
		{"buffer_height", func(s *consoleState) { s.Size.Y = 1 }},
		{"window_left", func(s *consoleState) { s.Window.Left = 1 }},
		{"window_top", func(s *consoleState) { s.Window.Top = 1 }},
		{"window_right", func(s *consoleState) { s.Window.Right = 1 }},
		{"window_bottom", func(s *consoleState) { s.Window.Bottom = 1 }},
	} {
		var before, after consoleState
		tc.change(&after)
		if got := restorationDifferences(before, after, false); got != tc.field {
			t.Errorf("field %s reported as %q", tc.field, got)
		}
		if got := restorationDifferences(before, after, true); got != tc.field+",main_buffer" {
			t.Errorf("field plus screen %s reported as %q", tc.field, got)
		}
	}
	if got := restorationDifferences(consoleState{}, consoleState{}, false); got != "" {
		t.Errorf("equal state reported as %q", got)
	}
	if got := restorationDifferences(consoleState{}, consoleState{}, true); got != "main_buffer" {
		t.Errorf("screen difference reported as %q", got)
	}
}

func TestConsoleFixture(t *testing.T) {
	args := os.Args
	i := slices.Index(args, "--")
	if i < 0 || len(args) <= i+1 {
		return
	}
	mode := args[i+1]
	for _, name := range []string{"OPENROUTER_API_KEY", "OPENCODE_GO_API_KEY", "ROUTER_CONTROL_TOKEN"} {
		if _, ok := os.LookupEnv(name); ok {
			os.Exit(9)
		}
	}
	if strings.HasPrefix(mode, "core-") {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, os.Interrupt)
		if err := os.WriteFile(args[i+2], nil, 0o600); err != nil {
			os.Exit(9)
		}
		if mode == "core-early" {
			os.Exit(0)
		}
		<-ch
		if mode == "core-nonzero" {
			os.Exit(7)
		}
		os.Exit(0)
	}
	in := windows.Handle(os.Stdin.Fd())
	out := windows.Handle(os.Stdout.Fd())
	var im, om uint32
	if windows.GetConsoleMode(in, &im) != nil || windows.GetConsoleMode(out, &om) != nil {
		os.Exit(9)
	}
	var savedCursor struct{ Size, Visible uint32 }
	var savedBuffer windows.ConsoleScreenBufferInfo
	if call("GetConsoleCursorInfo", uintptr(out), uintptr(unsafe.Pointer(&savedCursor))) != nil ||
		windows.GetConsoleScreenBufferInfo(out, &savedBuffer) != nil {
		os.Exit(9)
	}
	if len(args) > i+2 {
		if len(args) != i+4 {
			os.Exit(9)
		}
		size, e1 := strconv.ParseUint(args[i+2], 10, 32)
		visible, e2 := strconv.ParseUint(args[i+3], 10, 32)
		if e1 != nil || e2 != nil || savedCursor.Size != uint32(size) || savedCursor.Visible != uint32(visible) {
			os.Exit(9)
		}
	}
	if mode != "marker-only" {
		if windows.SetConsoleMode(out, om|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) != nil {
			os.Exit(9)
		}
		fmt.Print("\x1b[?1049h\x1b[?25lEndpoint synthetic: current synthetic | default synthetic")
		if windows.SetConsoleMode(in, im^windows.ENABLE_ECHO_INPUT) != nil {
			os.Exit(9)
		}
	}
	fmt.Fprintln(os.Stderr, `ROUTER_TUI_SELFTEST {"native_library_loaded":true,"rendered":true}`)
	if mode == "marker-only" {
		fmt.Fprintln(os.Stderr, "Endpoint synthetic: current synthetic | default synthetic")
	}
	time.Sleep(400 * time.Millisecond)
	if mode != "marker-only" {
		if mode != "dirty-buffer" {
			fmt.Print("\x1b[?1049l")
		}
		if mode != "dirty-input" {
			if windows.SetConsoleMode(in, im) != nil {
				os.Exit(9)
			}
		}
		if mode == "dirty-output" {
			if windows.SetConsoleMode(out, om^windows.ENABLE_WRAP_AT_EOL_OUTPUT) != nil {
				os.Exit(9)
			}
		} else {
			if windows.SetConsoleMode(out, om) != nil {
				os.Exit(9)
			}
		}
		// Conhost UseMainScreenBuffer copies the alternate cursor's style and
		// visibility back; ?1049l does not undo ?25l. Restore what we saved,
		// rather than assuming a default visible cursor or position.
		cursor := savedCursor
		if mode == "dirty-cursor" {
			cursor.Visible ^= 1
		}
		if mode == "dirty-cursor-size" {
			cursor.Size = cursor.Size%100 + 1
		}
		if call("SetConsoleCursorInfo", uintptr(out), uintptr(unsafe.Pointer(&cursor))) != nil ||
			windows.SetConsoleCursorPosition(out, savedBuffer.CursorPosition) != nil {
			os.Exit(9)
		}
	}
	if mode == "nonzero" {
		os.Exit(7)
	}
	os.Exit(0)
}
