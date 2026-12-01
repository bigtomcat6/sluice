// Command console is test-side native smoke tooling, never package payload.
// It owns a private console for the entire observation, including child exit.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var kernel = windows.NewLazySystemDLL("kernel32.dll")

const sentinel = "ROUTER_SMOKE_MAIN_BUFFER"

func main() {
	if err := run(); err != nil {
		// Only fixed diagnostic labels; never reflect child output or environment.
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func call(name string, args ...uintptr) error {
	r, _, err := kernel.NewProc(name).Call(args...)
	if r == 0 {
		return fmt.Errorf("console %s: %w", name, err)
	}
	return nil
}

func consoleFile(name string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil, errors.New("open private console failed")
	}
	return os.NewFile(uintptr(h), name), nil
}

// A malicious/noisy child cannot grow logs without bound or block a pipe drain.
type capture struct {
	bytes.Buffer
	overflow bool
}

// Failure diagnostics contain only fixed numeric/boolean observations. Reports
// describe lifecycle progress; they never substitute for an observed frame.
type frameDiagnostic struct {
	Samples             uint32 `json:"samples"`
	ElapsedMS           int64  `json:"elapsed_ms"`
	InitialColumns      int16  `json:"initial_columns"`
	InitialRows         int16  `json:"initial_rows"`
	LastColumns         int16  `json:"last_columns"`
	LastRows            int16  `json:"last_rows"`
	LastOutputVT        bool   `json:"last_output_vt"`
	ScreenChanged       bool   `json:"screen_changed"`
	ResizeBannerSeen    bool   `json:"resize_banner_seen"`
	NativeResolvedPhase bool   `json:"native_resolved_phase"`
	RenderedPhase       bool   `json:"rendered_phase"`
	NativeLoadedReport  bool   `json:"native_loaded_report"`
	RenderedReport      bool   `json:"rendered_report"`
	StderrBytes         int    `json:"stderr_bytes"`
	StderrOverflow      bool   `json:"stderr_overflow"`
}

func (b *capture) Write(p []byte) (int, error) {
	n := len(p)
	if b.Len()+n > 64*1024 {
		b.overflow = true
		return n, nil
	}
	b.Buffer.Write(p)
	return n, nil
}

func run() error {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "--h4-worker" {
		return runWorker(args[1:])
	}
	return supervise(args)
}

func runWorker(args []string) error {
	if len(args) > 0 && (args[0] == "--h4-test-native-worker" || args[0] == "--h4-test-breakaway-worker" || args[0] == "--h4-test-zero-live-worker") {
		return runJobFixtureWorker(args)
	}
	args, seed, err := parseCursorBaseline(args)
	if err != nil {
		return err
	}
	if len(args) < 2 {
		return errors.New("expected core or tui smoke arguments")
	}
	mode := args[0]
	args = args[1:]
	stop := ""
	synthetic := false
	if mode == "core" {
		if len(args) < 2 {
			return errors.New("missing core arguments")
		}
		stop, args = args[0], args[1:]
		if len(args) >= 3 && args[0] == "--synthetic-upstreams" {
			closeUpstreams, err := startSyntheticUpstreams(args[1])
			if err != nil {
				return err
			}
			defer closeUpstreams()
			args = args[2:]
			synthetic = true
		}
	} else if mode != "tui" {
		return errors.New("unknown console smoke mode")
	}
	// Detach only this helper, never the caller's console or any unrelated PID.
	kernel.NewProc("FreeConsole").Call()
	if err := call("AllocConsole"); err != nil {
		return err
	}
	defer kernel.NewProc("FreeConsole").Call()
	in, err := consoleFile("CONIN$")
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := consoleFile("CONOUT$")
	if err != nil {
		return err
	}
	defer out.Close()

	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = filepath.Dir(args[0])
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	// Only platform essentials; no inherited provider keys, proxy, Bun or user
	// configuration overrides. PATH is already stripped by the package smoke.
	for _, key := range []string{"SystemRoot", "WINDIR", "PATH", "TEMP", "TMP"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	if synthetic {
		cmd.Env = append(cmd.Env, "SMOKE_A_KEY=smoke-a", "SMOKE_B_KEY=smoke-b")
	}
	cmd.Stdin = in
	var logs capture
	cmd.Stderr = &logs
	cmd.Stdout = &logs
	cmd.WaitDelay = 2 * time.Second
	if mode == "core" {
		return core(cmd, stop)
	}
	cmd.Env = append(cmd.Env, "ROUTER_TUI_SELFTEST=1", "ROUTER_TUI_EXIT_MS=1200")
	cmd.Stdout = out // An actual console, not a pipe masquerading as a terminal.
	if _, err := out.WriteString(sentinel); err != nil {
		return errors.New("seed main buffer failed")
	}
	// TUI-only fixture seed, before baseline capture and child launch. No observer
	// or cleanup ever restores cursor state after the product runs.
	if seed != nil {
		if err := call("SetConsoleCursorInfo", out.Fd(), uintptr(unsafe.Pointer(seed))); err != nil {
			return errors.New("console cursor baseline seed failed")
		}
	}
	before, err := observe(in, out)
	if err != nil {
		return err
	}
	mainText, err := screenText(out)
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return errors.New("start TUI child failed")
	}
	started := time.Now()
	diagnostic := frameDiagnostic{
		InitialColumns: before.Window.Right - before.Window.Left + 1,
		InitialRows:    before.Window.Bottom - before.Window.Top + 1,
		LastOutputVT:   before.Output&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0,
	}
	diagnostic.LastColumns, diagnostic.LastRows = diagnostic.InitialColumns, diagnostic.InitialRows
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() {
		select {
		case <-done:
			return
		default:
		}
		cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}()
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	seenFrame := false
	// Retain the observed alternate buffer handle through exit, so destruction
	// of the child's last handle cannot stand in for product restoration.
	var frameHandle *os.File
	defer func() {
		if frameHandle != nil {
			frameHandle.Close()
		}
	}()
	for {
		select {
		case err := <-done:
			// Put the result back so the bounded cleanup never waits unnecessarily.
			done <- err
			if err != nil {
				return errors.New("TUI child exit was nonzero")
			}
			if !seenFrame {
				// Wait has completed the bounded stderr drain. Reflect no bytes
				// from it, only recognition of fixed selftest phase/report tokens.
				diagnostic.ElapsedMS = time.Since(started).Milliseconds()
				diagnostic.StderrBytes, diagnostic.StderrOverflow = logs.Len(), logs.overflow
				diagnostic.NativeResolvedPhase = bytes.Contains(logs.Bytes(), []byte(`"phase":"native-resolved"`))
				diagnostic.RenderedPhase = bytes.Contains(logs.Bytes(), []byte(`"phase":"rendered"`))
				diagnostic.NativeLoadedReport = bytes.Contains(logs.Bytes(), []byte(`"native_library_loaded":true`))
				diagnostic.RenderedReport = bytes.Contains(logs.Bytes(), []byte(`"rendered":true`))
				payload, _ := json.Marshal(diagnostic) // fixed primitive fields cannot fail
				return fmt.Errorf("TUI product frame not observed: %s", payload)
			}
			if logs.overflow || !bytes.Contains(logs.Bytes(), []byte(`"native_library_loaded":true`)) ||
				!bytes.Contains(logs.Bytes(), []byte(`"rendered":true`)) {
				return errors.New("TUI native/render report missing")
			}
			active, err := consoleFile("CONOUT$")
			if err != nil {
				return err
			}
			defer active.Close()
			after, err := observe(in, active)
			if err != nil {
				return err
			}
			text, err := screenText(active)
			if err != nil {
				return err
			}
			if before != after || text != mainText {
				return fmt.Errorf("TUI terminal not restored: changed=%s", restorationDifferences(before, after, text != mainText))
			}
			confirmed := time.Now()
			if err := checkDelayedCursor(before.Cursor, func(at time.Duration) {
				time.Sleep(time.Until(confirmed.Add(at)))
			}, func() (cursorState, error) {
				fresh, err := consoleFile("CONOUT$")
				if err != nil {
					return cursorState{}, err
				}
				defer fresh.Close()
				var cursor cursorState
				err = call("GetConsoleCursorInfo", fresh.Fd(), uintptr(unsafe.Pointer(&cursor)))
				return cursor, err
			}); err != nil {
				return err
			}
			fmt.Println("TUI_RESTORED zero_exit modes main_buffer cursor product_frame native_library")
			return nil
		case <-tick.C:
			active, err := consoleFile("CONOUT$")
			if err != nil {
				return err
			}
			text, err := screenText(active)
			if err != nil {
				active.Close()
				return err
			}
			sample, err := observe(in, active)
			if err != nil {
				active.Close()
				return err
			}
			diagnostic.Samples++
			diagnostic.LastColumns = sample.Window.Right - sample.Window.Left + 1
			diagnostic.LastRows = sample.Window.Bottom - sample.Window.Top + 1
			diagnostic.LastOutputVT = sample.Output&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0
			diagnostic.ScreenChanged = diagnostic.ScreenChanged || text != mainText
			diagnostic.ResizeBannerSeen = diagnostic.ResizeBannerSeen || strings.Contains(text, "Resize needed: terminal is ")
			if !seenFrame && strings.Contains(text, "Endpoint synthetic: current synthetic | default synthetic") {
				seenFrame, frameHandle = true, active
			} else {
				active.Close()
			}
		case <-deadline.C:
			return errors.New("TUI child timed out")
		}
	}
}

func core(cmd *exec.Cmd, stop string) error {
	if err := cmd.Start(); err != nil {
		return errors.New("start Core child failed")
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() {
		select {
		case <-done:
			return
		default:
		}
		cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}()
	deadline := time.NewTimer(120 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			done <- err
			return errors.New("Core exited before Ctrl+Break")
		case <-tick.C:
			if _, err := os.Stat(stop); err != nil {
				continue
			}
			if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(cmd.Process.Pid)); err != nil {
				return errors.New("Core Ctrl+Break delivery failed")
			}
			select {
			case err := <-done:
				done <- err
				if err != nil {
					return errors.New("Core child exit was nonzero")
				}
				fmt.Println("CORE_CLEAN_EXIT Ctrl+Break zero_exit")
				return nil
			case <-time.After(30 * time.Second):
				return errors.New("Core shutdown timed out")
			}
		case <-deadline.C:
			return errors.New("Core smoke timed out")
		}
	}
}

type consoleState struct {
	Input, Output uint32
	Cursor        cursorState
	Position      windows.Coord
	Size          windows.Coord
	Window        windows.SmallRect
}

// Fixed field names only: bounded diagnostics without reflecting console cells,
// child logs, environment, or even arbitrary formatted state values.
func restorationDifferences(before, after consoleState, textChanged bool) string {
	var fields []string
	for _, field := range []struct {
		name    string
		changed bool
	}{
		{"input_mode", before.Input != after.Input},
		{"output_mode", before.Output != after.Output},
		{"cursor_size", before.Cursor.Size != after.Cursor.Size},
		{"cursor_visible", before.Cursor.Visible != after.Cursor.Visible},
		{"cursor_x", before.Position.X != after.Position.X},
		{"cursor_y", before.Position.Y != after.Position.Y},
		{"buffer_width", before.Size.X != after.Size.X},
		{"buffer_height", before.Size.Y != after.Size.Y},
		{"window_left", before.Window.Left != after.Window.Left},
		{"window_top", before.Window.Top != after.Window.Top},
		{"window_right", before.Window.Right != after.Window.Right},
		{"window_bottom", before.Window.Bottom != after.Window.Bottom},
		{"main_buffer", textChanged},
	} {
		if field.changed {
			fields = append(fields, field.name)
		}
	}
	return strings.Join(fields, ",")
}

func observe(in, out *os.File) (s consoleState, err error) {
	if err = windows.GetConsoleMode(windows.Handle(in.Fd()), &s.Input); err != nil {
		return
	}
	if err = windows.GetConsoleMode(windows.Handle(out.Fd()), &s.Output); err != nil {
		return
	}
	if err = call("GetConsoleCursorInfo", out.Fd(), uintptr(unsafe.Pointer(&s.Cursor))); err != nil {
		return
	}
	var info windows.ConsoleScreenBufferInfo
	err = windows.GetConsoleScreenBufferInfo(windows.Handle(out.Fd()), &info)
	s.Position = info.CursorPosition
	s.Size, s.Window = info.Size, info.Window
	return
}

func screenText(out *os.File) (string, error) {
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(windows.Handle(out.Fd()), &info); err != nil {
		return "", err
	}
	// Read the visible rows, not a potentially enormous scrollback buffer.
	n := int(info.Size.X) * int(info.Window.Bottom-info.Window.Top+1)
	if n <= 0 || n > 64*1024 {
		return "", errors.New("console buffer outside smoke bound")
	}
	buf := make([]uint16, n)
	var read uint32
	origin := uintptr(uint32(uint16(info.Window.Top)) << 16)
	if err := call("ReadConsoleOutputCharacterW", out.Fd(), uintptr(unsafe.Pointer(&buf[0])), uintptr(n), origin, uintptr(unsafe.Pointer(&read))); err != nil {
		return "", err
	}
	return string(utf16.Decode(buf[:read])), nil
}

// Test-side loopback fixtures live inside the existing owned worker/Job. No
// provider network, child runner, inherited credential or user state is used.
func startSyntheticUpstreams(root string) (func(), error) {
	var mu sync.Mutex
	counts := map[string]int{"a": 0, "b": 0, "c": 0}
	var servers []*http.Server
	var done []chan struct{}
	closeAll := func() {
		for _, server := range servers {
			_ = server.Close()
		}
		for _, joined := range done {
			<-joined
		}
	}
	for i, provider := range []string{"a", "b", "c"} {
		listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", 18881+i))
		if err != nil {
			closeAll()
			return nil, errors.New("synthetic upstream bind failed")
		}
		server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Model    string
				Messages []struct{ Role, Content string }
			}
			if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer smoke-"+provider || json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536)).Decode(&body) != nil || body.Model != "same-model" || len(body.Messages) == 0 {
				w.WriteHeader(500)
				return
			}
			mu.Lock()
			counts[provider]++
			raw, _ := json.Marshal(counts)
			err := os.WriteFile(filepath.Join(root, "counts.json"), raw, 0600)
			mu.Unlock()
			if err != nil {
				w.WriteHeader(500)
				return
			}
			message := map[string]any{"role": "assistant", "content": "ok"}
			finish := "stop"
			if body.Messages[len(body.Messages)-1].Content == "first" {
				message = map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "smoke-call", "type": "function", "function": map[string]any{"name": "read", "arguments": `{"value":9007199254740993}`}}}}
				finish = "tool_calls"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}}, "usage": map[string]int{"prompt_tokens": 10, "completion_tokens": 1, "prompt_cache_hit_tokens": 0}})
		})}
		joined := make(chan struct{})
		servers, done = append(servers, server), append(done, joined)
		go func() { defer close(joined); _ = server.Serve(listener) }()
	}
	return closeAll, nil
}
