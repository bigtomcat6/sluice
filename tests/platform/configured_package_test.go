package platform_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/store"
	"sluice/scripts/pkgbuild"
)

// This is a process oracle, not a source-build harness. The developer Go
// process owns the fake servers; only extracted executables run as children.
// Provisional NOT_RUN packages are accepted to avoid a native-acceptance cycle.
func TestConfiguredActualPackageEndpoints(t *testing.T) {
	archive := os.Getenv("ROUTER_TEST_ARCHIVE")
	if archive == "" {
		t.Skip("NOT_RUN: set ROUTER_TEST_ARCHIVE to a matching native package")
	}
	dest := t.TempDir()
	if err := pkgbuild.ExtractArchive(archive, dest); err != nil {
		t.Fatal(err)
	}
	roots, err := os.ReadDir(dest)
	if err != nil || len(roots) != 1 {
		t.Fatal("archive root", err)
	}
	root := filepath.Join(dest, roots[0].Name())
	m, err := pkgbuild.ReadManifest(filepath.Join(root, pkgbuild.ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	if m.OS != runtime.GOOS || m.Arch != runtime.GOARCH {
		t.Skip("NOT_RUN: archive does not match native host")
	}
	if runtime.GOOS == "windows" {
		t.Skip("NOT_RUN: this process oracle requires Unix owned-child signals; Windows needs its native Job driver")
	}
	if err := pkgbuild.ValidateExtracted(root, nil); err != nil {
		t.Fatal(err)
	}
	// Product identity, not a fixed historical filename, owns the Core name.
	coreExe := ""
	for _, executable := range m.Executables {
		if executable.Name == "router-tui" {
			continue
		}
		if coreExe != "" {
			t.Fatal("manifest names more than one Core executable")
		}
		coreExe = filepath.Base(executable.Path)
	}
	if coreExe == "" {
		t.Fatal("manifest does not name a Core executable")
	}
	if m.RuntimeRequired {
		t.Fatal("package requires development runtime")
	}
	work := t.TempDir()
	if err := os.Chmod(work, 0700); err != nil {
		t.Fatal(err)
	}
	home, path := filepath.Join(work, "home"), filepath.Join(work, "empty-path")
	for _, dir := range []string{home, path} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"PATH=" + path, "HOME=" + home, "EXAMPLE_CHAT_API_KEY=T12_ARCHIVE_PLAN_KEY", "EXAMPLE_CODE_API_KEY=T12_ARCHIVE_CODE_KEY"}
	for _, name := range []string{"bun", "node", "go"} {
		if _, err := os.Stat(filepath.Join(path, name)); !os.IsNotExist(err) {
			t.Fatal("development runtime in child PATH")
		}
	}
	cfg, state := filepath.Join(work, "config.toml"), filepath.Join(work, "state")
	flags := []string{"--config", cfg, "--state-dir", state}
	run := func(exe string, extraEnv []string, args ...string) []byte {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, filepath.Join(root, exe), args...)
		cmd.Dir, cmd.Env, cmd.WaitDelay = root, append(append([]string{}, env...), extraEnv...), 2*time.Second
		var out []byte
		var err error
		if exe == coreExe {
			out, err = cmd.Output()
		} else {
			out, err = cmd.CombinedOutput()
		}
		if err != nil {
			t.Fatalf("packaged %s %v failed (output withheld): %v", exe, args, err)
		}
		return out
	}
	cli := func(args ...string) []byte {
		return run(coreExe, nil, append(append([]string{}, flags...), args...)...)
	}
	cli("init")
	readToken := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(state, name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	dataToken, controlToken := readToken("data-token"), readToken("control-token")
	freeAddr := func() string {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		ln.Close()
		return addr
	}
	dataAddr, controlAddr := freeAddr(), freeAddr()
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	// Opt-in controlled wire mutations prove oracle sensitivity through the
	// actual extracted process, without changing or re-signing archive bytes.
	if mutation := os.Getenv("ROUTER_TEST_ORACLE_MUTATION"); mutation != "" {
		transport := client.Transport
		defer transport.(*http.Transport).CloseIdleConnections()
		client.Transport = configuredOracleTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/chat/completions") {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				r.Body.Close()
				var body map[string]json.RawMessage
				if err := json.Unmarshal(raw, &body); err != nil {
					return nil, err
				}
				var messages []json.RawMessage
				json.Unmarshal(body["messages"], &messages)
				if mutation == "tools-missing" && len(messages) == 1 {
					delete(body, "tools")
				}
				if mutation == "tools-schema-follow" && len(messages) == 3 {
					body["tools"] = bytes.ReplaceAll(body["tools"], []byte("9007199254740993"), []byte("9007199254740992"))
				}
				raw, err = json.Marshal(body)
				if err != nil {
					return nil, err
				}
				r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
			}
			resp, err := transport.RoundTrip(r)
			if err == nil && mutation == "models-additional" && r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/v1/models") && resp.StatusCode == 200 {
				resp.Body.Close()
				b := strings.Replace(configuredModels, `}]}`, `},{"id":"extra","object":"model","owned_by":"local"}]}`, 1)
				resp.Body, resp.ContentLength = io.NopCloser(strings.NewReader(b)), int64(len(b))
			}
			return resp, err
		})
	}
	request := func(addr, method, urlPath, token, session string, body []byte) (int, []byte) {
		t.Helper()
		r, err := http.NewRequest(method, "http://"+addr+urlPath, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		if session != "" {
			r.Header.Set("X-Session-ID", session)
			r.Header.Set("Cookie", "synthetic-private-cookie")
			r.Header.Set("Proxy-Authorization", "synthetic-private-proxy")
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024+1))
		if err != nil || len(b) > 512*1024 {
			t.Fatal("bounded response", err)
		}
		return resp.StatusCode, b
	}
	var process *exec.Cmd
	var done chan error
	stop := func() {
		t.Helper()
		if process == nil {
			return
		}
		p, ch := process, done
		process = nil
		if err := p.Process.Signal(os.Interrupt); err != nil {
			t.Error("owned Core signal", err)
		}
		select {
		case err := <-ch:
			if err != nil {
				t.Error("owned Core clean exit", err)
			}
		case <-time.After(35 * time.Second):
			p.Process.Kill()
			select {
			case <-ch:
			case <-time.After(5 * time.Second):
				t.Error("owned Core reap timed out")
			}
			t.Error("owned Core stop timed out")
		}
	}
	t.Cleanup(stop)
	start := func() {
		t.Helper()
		log, err := os.CreateTemp(work, "core-*.log")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { log.Close() })
		process = exec.Command(filepath.Join(root, coreExe), append(append([]string{}, flags...), "serve")...)
		process.Dir, process.Env, process.Stdout, process.Stderr = root, env, log, log
		if err := process.Start(); err != nil {
			t.Fatal(err)
		}
		done = make(chan error, 1)
		p := process
		go func() { done <- p.Wait() }()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			r, _ := http.NewRequest("GET", "http://"+dataAddr+"/healthz", nil)
			resp, err := client.Do(r)
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					return
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("packaged Core did not become ready; private output withheld")
	}
	expected := control.CoreBuild{Version: m.Version, Commit: m.Commit}
	snapshot := func() control.Snapshot {
		t.Helper()
		code, b := request(controlAddr, "GET", "/api/v2/snapshot", controlToken, "", nil)
		if code != 200 {
			t.Fatal("authenticated API2", code)
		}
		s, err := control.DecodeSnapshot(b, expected)
		if err != nil {
			t.Fatal("strict API2 decode", err)
		}
		if s.CoreBuild != expected || s.APIVersion != 2 {
			t.Fatal("package/live identity mismatch")
		}
		for _, forbidden := range []string{dataToken, controlToken, "synthetic-private-cookie", "synthetic-private-proxy"} {
			if bytes.Contains(b, []byte(forbidden)) {
				t.Fatal("private value in control output")
			}
		}
		return s
	}
	writeConfig := func(b []byte) {
		if err := os.WriteFile(cfg, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Fresh V2 must be observed BEFORE any V1 seed.
	fixture := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("..", "fixtures", "wire", "openai-compatible", name))
		if err != nil {
			t.Fatal(err)
		}
		return bytes.TrimRight(b, "\n")
	}
	toolJSON, toolSSE, finalJSON := fixture("tool-response.json"), fixture("tool-response.sse"), fixture("final-response.json")
	toolSSE = append(toolSSE, '\n', '\n')
	const finalSSE = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Synthetic review complete.\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	const arguments = `{"path":"合成.txt","exact":9007199254740993}`
	const result = "synthetic in-memory read_file result"
	var mu sync.Mutex
	counts := map[string]int{}
	servers := map[string]*httptest.Server{}
	models := map[string]string{"plan": "same-model", "code": "same-model", "review": "same-model"}
	for _, id := range []string{"plan", "code", "review"} {
		id := id
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var b struct {
				Model    string
				Stream   bool
				Messages []json.RawMessage
				Tools    json.RawMessage
			}
			raw, err := io.ReadAll(io.LimitReader(r.Body, 65536))
			if err != nil || json.Unmarshal(raw, &b) != nil {
				t.Error("fake upstream body")
				w.WriteHeader(500)
				return
			}
			if r.URL.Path != "/private-"+id+"/v1/chat/completions" || b.Model != models[id] {
				t.Error("selected upstream path/model")
			}
			// Definitions remain present on BOTH message phases, for every route
			// and stream mode. Record failure independently of fixture HTTP status.
			if reason := configuredToolsReason(b.Tools); reason != "" {
				t.Error(reason)
			}
			if r.Header.Get("Authorization") != "Bearer T12_ARCHIVE_"+strings.ToUpper(id)+"_KEY" {
				t.Error("selected credential was not used")
			}
			for _, h := range []string{"Cookie", "Proxy-Authorization", "X-Session-ID", "X-Opencode-Session"} {
				if r.Header.Get(h) != "" {
					t.Error("private header forwarded", h)
				}
			}
			mu.Lock()
			counts[id]++
			mu.Unlock()
			follow := len(b.Messages) == 3
			if follow {
				var a struct {
					ToolCalls []struct {
						ID, Type string
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				}
				var v struct {
					Role, Content string
					ID            string `json:"tool_call_id"`
				}
				json.Unmarshal(b.Messages[1], &a)
				json.Unmarshal(b.Messages[2], &v)
				if len(a.ToolCalls) != 1 || a.ToolCalls[0].ID != "read-1" || a.ToolCalls[0].Type != "function" || a.ToolCalls[0].Function.Name != "read_file" || a.ToolCalls[0].Function.Arguments != arguments || v.Role != "tool" || v.ID != "read-1" || v.Content != result {
					t.Error("full tool history changed")
				}
			} else if len(b.Messages) != 1 {
				t.Error("unexpected tool history")
			}
			if b.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				if follow {
					io.WriteString(w, finalSSE)
				} else {
					w.Write(toolSSE)
				}
			} else {
				w.Header().Set("Content-Type", "application/json")
				if follow {
					w.Write(finalJSON)
				} else {
					w.Write(toolJSON)
				}
			}
		}))
		servers[id] = srv
		defer srv.Close()
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "configs", "example-v2.toml"))
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(home, "synthetic-key")
	if err := os.WriteFile(keyFile, []byte("T12_ARCHIVE_REVIEW_KEY\n"), 0600); err != nil {
		t.Fatal(err)
	}
	toml := strings.NewReplacer("127.0.0.1:8787", dataAddr, "127.0.0.1:8788", controlAddr,
		"https://chat.example.invalid/v1", servers["plan"].URL+"/private-plan/v1", "https://code.example.invalid/api/v1", servers["code"].URL+"/private-code/v1", "http://127.0.0.1:11434/v1", servers["review"].URL+"/private-review/v1",
		`"{env:EXAMPLE_REVIEW_API_KEY}"`, strconv.Quote("{file:"+keyFile+"}"),
		"example/chat-x", "same-model", "example/code-y", "same-model", "example-review:local", "same-model").Replace(string(raw))
	toml = strings.Replace(toml, `upstreams = [{ provider = "cloud-chat", model = "same-model" }]`, `upstreams = [{ provider = "cloud-chat", model = "same-model" }, { provider = "cloud-code", model = "same-model" }]`, 1)
	writeConfig([]byte(toml))
	start()
	s := snapshot()
	if s.DataState != "ready" || len(s.Providers) != 3 || len(s.Endpoints) != 3 || len(s.Selections) != 3 {
		t.Fatal("fresh V2 source/context")
	}
	if code, _ := request(controlAddr, "GET", "/api/v2/snapshot", "wrong-token", "", nil); code != 401 {
		t.Fatal("wrong control token accepted", code)
	}
	if code, _ := request(controlAddr, "GET", "/api/v1/snapshot", controlToken, "", nil); code != 404 {
		t.Fatal("API1 fallback", code)
	}
	version := run(coreExe, nil, "version")
	if !bytes.Contains(version, []byte(m.Version)) || !bytes.Contains(version, []byte(m.Commit)) {
		t.Fatal("Core version mismatch")
	}
	checkTUI := func() {
		report := run("router-tui", []string{"ROUTER_TUI_CONTROL_SELFTEST=1", "ROUTER_TUI_CONTROL_SELFTEST_TIMEOUT_MS=5000", "ROUTER_CONTROL_URL=http://" + controlAddr, "ROUTER_CONTROL_TOKEN=" + controlToken})
		prefix := []byte("ROUTER_TUI_CONTROL_SELFTEST ")
		var wire map[string]json.RawMessage
		if !bytes.HasPrefix(bytes.TrimSpace(report), prefix) || json.Unmarshal(bytes.TrimSpace(report)[len(prefix):], &wire) != nil || len(wire) != 4 || string(wire["connected"]) != "true" || string(wire["phase"]) != `"connected"` || string(wire["api_version"]) != "2" || string(wire["data_state"]) != `"ready"` {
			t.Fatal("actual TUI API2 four-key report")
		}
	}
	checkTUI()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	badTUI := exec.CommandContext(ctx, filepath.Join(root, "router-tui"))
	badTUI.Dir, badTUI.Env, badTUI.WaitDelay = root, append(append([]string{}, env...), "ROUTER_TUI_CONTROL_SELFTEST=1", "ROUTER_TUI_CONTROL_SELFTEST_TIMEOUT_MS=5000", "ROUTER_CONTROL_URL=http://"+controlAddr, "ROUTER_CONTROL_TOKEN=wrong-token"), 2*time.Second
	badOutput, badErr := badTUI.CombinedOutput()
	cancel()
	if exit, ok := badErr.(*exec.ExitError); !ok || exit.ExitCode() != 1 || len(badOutput) != 0 {
		t.Fatal("actual TUI wrong-token denial must be silent exit 1")
	}
	for _, noun := range []string{"provider", "endpoint"} {
		for _, format := range []string{"human", "json"} {
			args := []string{noun, "list"}
			if format == "json" {
				args = append(args, "--json")
			}
			out := cli(args...)
			if !bytes.Contains(out, []byte("cloud-chat")) {
				t.Fatal("CLI source context", noun, format)
			}
		}
	}
	fragment := cli("integrate", "opencode", "--print")
	var printed struct {
		Provider map[string]struct {
			Options struct{ BaseURL, APIKey string }
			Models  map[string]json.RawMessage
		}
	}
	if json.Unmarshal(fragment, &printed) != nil || len(printed.Provider) != 1 {
		t.Fatal("actual printed fragment shape")
	}
	baseURLs := map[string]string{}
	for _, id := range []string{"plan", "code", "review"} {
		if !bytes.Contains(fragment, []byte("http://"+dataAddr+"/v1")) || !bytes.Contains(fragment, []byte("sluice")) || bytes.Contains(fragment, []byte(dataToken)) {
			t.Fatal("print-only fragment", id)
		}
		p := printed.Provider["sluice"]
		if p.Options.BaseURL != "http://"+dataAddr+"/v1" || p.Options.APIKey != "{file:"+filepath.Join(state, "data-token")+"}" || len(p.Models) != 3 || p.Models[id] == nil {
			t.Fatal("printed endpoint selector/model/token reference", id)
		}
		baseURLs[id] = strings.TrimPrefix(p.Options.BaseURL, "http://"+dataAddr)
		code, b := request(dataAddr, "GET", "/v1/models", dataToken, "", nil)
		if code != 200 || !configuredModelsValid(b) {
			t.Error("artifact oracle: prefix models listing changed", id, code)
		}
		if code, _ := request(dataAddr, "GET", "/v1/models", "wrong-token", "", nil); code != 401 {
			t.Fatal("wrong data token", id, code)
		}
		if code, _ := request(dataAddr, "POST", "/v1/chat/completions", dataToken, "", []byte(`{"model":"wrong-model","messages":[{"role":"user","content":"synthetic"}]}`)); code != 404 {
			t.Fatal("wrong model accepted", id, code)
		}
	}
	for _, p := range []string{"/plan/v1/models", "/unknown/v1/models"} {
		if code, _ := request(dataAddr, "GET", p, dataToken, "", nil); code != 404 {
			t.Fatal("global/unknown V2 path", code)
		}
	}
	if code, _ := request(dataAddr, "GET", "/plan/v1/models", "wrong-token", "", nil); code != 401 {
		t.Fatal("wrong data token", code)
	}
	var continuationMu sync.Mutex
	continuations := map[string][]byte{}
	cycle := func(id, session string, stream bool) {
		t.Helper()
		body := map[string]any{"model": id, "stream": stream, "messages": []any{map[string]any{"role": "user", "content": "synthetic tool task"}}, "tools": json.RawMessage(configuredTools)}
		b, _ := json.Marshal(body)
		code, out := request(dataAddr, "POST", baseURLs[id]+"/chat/completions", dataToken, session, b)
		if code != 200 {
			t.Fatal("tool request", id, code)
		}
		var assistant json.RawMessage
		if !stream {
			var v struct {
				Choices []struct{ Message json.RawMessage }
			}
			if json.Unmarshal(out, &v) != nil || len(v.Choices) != 1 {
				t.Fatal("tool response JSON")
			}
			assistant = v.Choices[0].Message
			var call struct {
				Role  string
				Calls []struct {
					ID, Type string
					Function struct{ Name, Arguments string }
				} `json:"tool_calls"`
			}
			if json.Unmarshal(assistant, &call) != nil || call.Role != "assistant" || len(call.Calls) != 1 || call.Calls[0].ID != "read-1" || call.Calls[0].Type != "function" || call.Calls[0].Function.Name != "read_file" || call.Calls[0].Function.Arguments != arguments {
				t.Fatal("client JSON tool call changed")
			}
		} else {
			if !bytes.Equal(out, toolSSE) {
				t.Fatal("raw streamed tool fragments changed")
			}
			var arg, name, callID, callType string
			for _, line := range bytes.Split(out, []byte("\n")) {
				if !bytes.HasPrefix(line, []byte("data: {")) {
					continue
				}
				var v struct {
					Choices []struct {
						Delta struct {
							Calls []struct {
								ID, Type string
								Function struct{ Name, Arguments string }
							} `json:"tool_calls"`
						}
					}
				}
				if json.Unmarshal(line[6:], &v) != nil {
					t.Fatal("SSE fragment JSON")
				}
				for _, c := range v.Choices {
					for _, call := range c.Delta.Calls {
						arg += call.Function.Arguments
						name += call.Function.Name
						callID += call.ID
						callType += call.Type
					}
				}
			}
			if arg != arguments || name != "read_file" || callID != "read-1" || callType != "function" {
				t.Fatal("client assembled tool fragments")
			}
			assistant, _ = json.Marshal(map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": callID, "type": "function", "function": map[string]any{"name": name, "arguments": arg}}}})
		}
		body["messages"] = []any{map[string]any{"role": "user", "content": "synthetic tool task"}, assistant, map[string]any{"role": "tool", "tool_call_id": "read-1", "content": result}}
		b, _ = json.Marshal(body)
		continuationMu.Lock()
		continuations[id+"\x00"+session] = append([]byte(nil), b...)
		continuationMu.Unlock()
		code, out = request(dataAddr, "POST", baseURLs[id]+"/chat/completions", dataToken, session, b)
		if code != 200 {
			t.Fatal("tool result continuation", id, code)
		}
		if stream {
			if string(out) != finalSSE {
				t.Fatal("final SSE changed")
			}
		} else if !bytes.Equal(out, finalJSON) {
			t.Fatal("final JSON changed")
		}
	}
	for _, stream := range []bool{false, true} {
		var wg sync.WaitGroup
		for _, id := range []string{"plan", "code", "review"} {
			wg.Add(1)
			go func(id string) { defer wg.Done(); cycle(id, "T17_SHARED_RAW_SESSION", stream) }(id)
		}
		wg.Wait()
	}
	// Every tuple, not just the first visible row, is strictly decoded and sealed.
	waitRecords := func(n int) control.Snapshot {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			s := snapshot()
			if len(s.RecentRequests) == n {
				return s
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("durable completion count")
		return control.Snapshot{}
	}
	s = waitRecords(12)
	if len(s.Sessions) != 3 {
		t.Fatal("shared raw session namespace isolation")
	}
	before := map[string]control.RoutingSession{}
	for _, row := range s.Sessions {
		if row.Endpoint == "" || row.Provider == "" || len(row.SessionHash) != 64 {
			t.Fatal("session endpoint/provider identity")
		}
		before[row.Endpoint] = row
	}
	for _, row := range s.RecentRequests {
		if row.SelectionGeneration != "1" || row.Endpoint == "" || row.Provider == "" {
			t.Fatal("request identity/generation string")
		}
	}
	stop()
	start()
	checkTUI()
	for _, id := range []string{"plan", "code", "review"} {
		cycle(id, "T17_SHARED_RAW_SESSION", false)
	}
	s = waitRecords(18)
	for _, row := range s.Sessions {
		old := before[row.Endpoint]
		if row.SessionHash != old.SessionHash || row.Provider != old.Provider || row.CreatedAt != old.CreatedAt {
			t.Fatal("restart changed durable binding")
		}
	}
	// Real selection POST: continuation stays A; the next user turn selects B.
	use := cli("use", "cloud-code", "--endpoint", "plan", "--json")
	var selected control.SelectionResult
	if json.Unmarshal(use, &selected) != nil || selected.Endpoint != "plan" || selected.Current != "cloud-code" || selected.Generation != 2 || !selected.Changed {
		t.Fatal("actual use did not publish selection")
	}
	continuationMu.Lock()
	oldContinuation := append([]byte(nil), continuations["plan\x00T17_SHARED_RAW_SESSION"]...)
	continuationMu.Unlock()
	for range 2 {
		if code, _ := request(dataAddr, "POST", baseURLs["plan"]+"/chat/completions", dataToken, "T17_SHARED_RAW_SESSION", oldContinuation); code != 200 {
			t.Fatal("old turn continuation failed", code)
		}
	}
	cycle("plan", "T17_NEW_RAW_SESSION", false)
	s = waitRecords(22)
	if len(s.Sessions) != 4 {
		t.Fatal("new selected B binding")
	}
	for _, row := range s.Sessions {
		if row.Endpoint == "plan" {
			want := "cloud-chat"
			if row.SessionHash != before["plan"].SessionHash {
				want = "cloud-code"
			}
			if row.Provider != want {
				t.Fatal("selected A/B pinning")
			}
		}
	}
	mu.Lock()
	actual := map[string]int{}
	for k, v := range counts {
		actual[k] = v
	}
	mu.Unlock()
	if !reflect.DeepEqual(actual, map[string]int{"plan": 8, "code": 8, "review": 6}) {
		t.Fatal("single dispatch selected routes", actual)
	}
	stop()
	// Retained unconfigured history stays visible without inferring loaded facts.
	db, err := store.Open(filepath.Join(state, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	input := store.TurnStartInput{RequestID: strings.Repeat("b", 32), Binding: store.TurnBinding{SessionHash: strings.Repeat("a", 64), EndpointID: "historic", ProviderID: "gone", ModelID: "same-model", CreatedAtMS: now, LastActivityAtMS: now}, UpstreamModel: "same-model", ConfigRevision: strings.Repeat("c", 64), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: now}
	if err := db.StartTurn(context.Background(), input); err != nil {
		db.Close()
		t.Fatal(err)
	}
	finished := now + 1
	if err := db.Complete(context.Background(), store.Completion{RequestID: input.RequestID, FinishedAtMS: &finished, Status: "completed", CommitState: "yes"}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	writeConfig([]byte(toml))
	start()
	s = snapshot()
	if s.DataState != "ready" || len(s.Providers) != 3 || len(s.Endpoints) != 3 {
		t.Fatal("history replaced loaded config facts")
	}
	if len(s.Sessions) != 5 || len(s.RecentRequests) != 23 {
		t.Fatal("retained mixed history counts")
	}
	legacySessions, legacyRequests := 0, 0
	for _, row := range s.Sessions {
		if row.Endpoint == "historic" {
			legacySessions++
			if row.Provider != "gone" {
				t.Fatal("historical session inferred current provider")
			}
		}
	}
	for _, row := range s.RecentRequests {
		if row.SelectionGeneration != "1" && row.SelectionGeneration != "2" {
			t.Fatal("request generation string lost")
		}
		if row.Endpoint == "historic" {
			legacyRequests++
			if row.Provider != "gone" || row.RequestID != input.RequestID {
				t.Fatal("historical request inferred current provider")
			}
		}
	}
	if legacySessions != 1 || legacyRequests != 1 {
		t.Fatal("historical V1 null identity")
	}
	stop()
	t.Logf("actual extracted package PASS: version=%s commit=%s API2; 3 prefixes; concurrent full tools+raw stream+restart+use+continuation/new-turn; 22 dispatched requests, 4 durable namespace bindings + 1 retained historical provider; runtime_required=false", m.Version, m.Commit)
}
