package integration

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
	"sluice/internal/app"
	"sluice/internal/control"
	"sluice/internal/platform"
	"sluice/internal/store"
)

const hotConfigTemplate = `schema_version = 3
[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"
[endpoints.deepseek]
model = "deepseek-v4.1-flash"
path_prefix = "/deepseek"
`

const hotFirst = "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"A-first\"},\"finish_reason\":null}]}\n\n"
const hotTail = "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"read-1\",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{\\\"path\\\":\\\"合成.txt\\\",\\\"exact\\\":9007199254740993}\"}},{\"index\":1,\"id\":\"sum-2\",\"type\":\"function\",\"function\":{\"name\":\"sum\",\"arguments\":\"{\\\"a\\\":1,\\\"b\\\":2}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":8,\"prompt_cache_hit_tokens\":40}}\n\ndata: [DONE]\n\n"

func assertSafeCoreLogs(t testing.TB, text string) {
	t.Helper()
	if text == "" {
		t.Fatal("startup/request logs missing")
	}
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		var entry map[string]json.RawMessage
		if json.Unmarshal([]byte(line), &entry) != nil || entry["msg"] == nil {
			t.Fatal("Core log is not structured JSON")
		}
		for _, s := range []string{t16DataToken, t16ControlToken, t16HMACKey, "synthetic-chat-key", "synthetic-code-key", "synthetic-review-key", "hot-session", configuredPrivate, configuredArguments} {
			if strings.Contains(line, s) {
				t.Fatal("private sentinel in Core log")
			}
		}
	}
}

func runFixtureUse(t testing.TB, f *configuredCoreFixture, provider string) control.SelectionResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(5*time.Second))
	defer cancel()
	var out, errout bytes.Buffer
	code := app.Run(ctx, []string{"--config", f.ConfigPath, "--state-dir", f.StateDir, "use", provider, "--endpoint", "deepseek", "--json"}, &out, &errout)
	var result control.SelectionResult
	if code != 0 || json.Unmarshal(out.Bytes(), &result) != nil {
		t.Fatalf("use exit=%d: %s", code, errout.String())
	}
	return result
}

// Holding the session lock across Relay would deadlock use until release.
func TestHotSwitchDuringStream(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(10*time.Second))
	defer cancel()
	var once sync.Once
	release := func() { once.Do(func() { close(f.StreamRelease) }) }
	defer release()
	type answer struct {
		status int
		body   string
		err    error
	}
	done := make(chan answer, 1)
	delivered := make(chan struct{})
	go func() {
		result := answer{}
		defer func() { done <- result }()
		req, err := http.NewRequestWithContext(ctx, "POST", base+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek","messages":[{"role":"user","content":"start"}],"stream":true}`))
		if err != nil {
			result.err = err
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-ID", "hot-session")
		req.Header.Set("Authorization", "Bearer "+t16DataToken)
		req.Header.Set("Cookie", "T11_INBOUND_COOKIE_ONLY")
		req.Header.Set("Proxy-Authorization", "Bearer T11_INBOUND_PROXY_ONLY")
		resp, err := f.client.Do(req)
		if err != nil {
			result.err = err
			return
		}
		defer resp.Body.Close()
		result.status = resp.StatusCode
		reader := bufio.NewReader(resp.Body)
		first, err := reader.ReadString('\n')
		if err != nil {
			result.err = err
			return
		}
		if !strings.Contains(first, "A-first") {
			result.err = io.ErrUnexpectedEOF
			return
		}
		close(delivered)
		rest, err := io.ReadAll(reader)
		result.body, result.err = first+string(rest), err
	}()
	defer func() {
		release()
		cancel()
		select {
		case <-done:
		case <-time.After(waitBudget(5 * time.Second)):
			t.Error("client join timeout")
		}
	}()
	select {
	case <-delivered:
	case got := <-done:
		done <- got
		t.Fatalf("stream stopped before real first event: status=%d err=%v", got.status, got.err)
	case <-ctx.Done():
		t.Fatal("A did not reach client")
	}
	switched := runFixtureUse(t, f, "b")
	if !switched.Changed || switched.Current != "b" {
		t.Fatal("switch did not finish while stream active")
	}
	release()
	var full string
	select {
	case got := <-done:
		done <- got
		if got.err != nil || got.status != 200 || got.body != hotFirst+hotTail {
			t.Fatal("old FULL stream/tool_calls/usage/DONE changed")
		}
		full = got.body
	case <-ctx.Done():
		t.Fatal("stream join")
	}
	follow := hotContinuation(t, full)
	if code, body := configuredPost(t, base+"/v1", "hot-session", t16DataToken, follow); code != 200 || body != configuredWire(t, "final-response.json") {
		t.Fatal("parallel tool continuation FULL response", code)
	}
	newTurn := hotNewTurn(t, follow)
	if code, body := configuredPost(t, base+"/v1", "hot-session", t16DataToken, newTurn); code != 200 || body != configuredWire(t, "final-response.json") {
		t.Fatal("new user FULL response", code)
	}
	hotAttempts(t, f, []string{"a", "a", "b"}, []string{`{"model":"deepseek","messages":[{"role":"user","content":"start"}],"stream":true}`, follow, newTurn}, "hot-session")
	waitForTerminalRecord(t, filepath.Join(f.StateDir, platform.DatabaseName), 3)
	deadline := time.Now().Add(waitBudget(5 * time.Second))
	for {
		s := configuredSnapshot(t, f)
		found := false
		if s.UsageTodayUTC != nil {
			for _, p := range s.UsageTodayUTC.Providers {
				if p.Provider == "a" && p.CachedTokens != nil && *p.CachedTokens == 40 && p.PromptTokens != nil && *p.PromptTokens == 100 && p.CacheHitRate != nil && *p.CacheHitRate == 0.4 {
					found = true
				}
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("predetermined fake usage not displayed in actual final DTO")
		}
		time.Sleep(time.Millisecond)
	}
	stop()
	data := configuredDurable(t, f)
	if data.RequestsRetainedTotal != 3 || len(data.Bindings) != 1 || data.Bindings[0].ProviderID != "b" {
		t.Fatal("turn/binding/request counts")
	}
	decisions := map[string]int{}
	fakeUsage := 0
	for _, r := range data.RecentRequests {
		if r.Status != "completed" || r.DispatchAtMS == nil {
			t.Fatal("terminal row")
		}
		decisions[r.Decision]++
		if r.CachedTokens != nil && *r.CachedTokens == 40 {
			fakeUsage++
			if r.PromptTokens == nil || *r.PromptTokens != 100 || r.OutputTokens == nil || *r.OutputTokens != 8 {
				t.Fatal("predetermined fake usage")
			}
		}
	}
	if fakeUsage != 1 {
		t.Fatal("predetermined fake cache usage not persisted")
	}
	if decisions["new_session"] != 1 || decisions["turn_continuation"] != 1 || decisions["follow_selection"] != 1 {
		t.Fatal("turn decisions", decisions)
	}
}

// Histories are assembled from the actual delivered parallel tool calls, with
// both results. A router that drops/renames/reencodes messages fails the spy.
func hotContinuation(t testing.TB, stream string) string {
	t.Helper()
	var calls []json.RawMessage
	for _, line := range strings.Split(stream, "\n") {
		if !strings.HasPrefix(line, "data: {") {
			continue
		}
		var event struct {
			Choices []struct {
				Delta struct {
					Calls []json.RawMessage `json:"tool_calls"`
				}
			}
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			t.Fatal(err)
		}
		for _, c := range event.Choices {
			calls = append(calls, c.Delta.Calls...)
		}
	}
	if len(calls) != 2 {
		t.Fatal("actual parallel tool calls missing")
	}
	var history []json.RawMessage
	history = append(history, json.RawMessage(`{"role":"user","content":"start"}`))
	clean := make([]json.RawMessage, 0, 2)
	for i, raw := range calls {
		var call map[string]json.RawMessage
		if err := json.Unmarshal(raw, &call); err != nil {
			t.Fatal(err)
		}
		delete(call, "index")
		encoded, _ := json.Marshal(call)
		clean = append(clean, encoded)
		var function struct{ Name, Arguments string }
		_ = json.Unmarshal(call["function"], &function)
		if i == 0 && (string(call["id"]) != `"read-1"` || function.Name != "read_file" || function.Arguments != configuredArguments) || i == 1 && (string(call["id"]) != `"sum-2"` || function.Name != "sum" || function.Arguments != `{"a":1,"b":2}`) {
			t.Fatal("tool fragments/UTF8/exact integer altered")
		}
	}
	assistant, _ := json.Marshal(map[string]any{"role": "assistant", "content": "A-first", "tool_calls": clean})
	history = append(history, assistant, json.RawMessage(`{"role":"tool","tool_call_id":"read-1","content":"`+configuredPrivate+`"}`), json.RawMessage(`{"role":"tool","tool_call_id":"sum-2","content":"3"}`))
	messages, _ := json.Marshal(history)
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, messages, "", "  "); err != nil {
		t.Fatal(err)
	}
	return `{"model":"deepseek","top_p":0.731,"messages":` + pretty.String() + `}`
}

func hotNewTurn(t testing.TB, follow string) string {
	t.Helper()
	var body map[string]json.RawMessage
	if err := json.Unmarshal([]byte(follow), &body); err != nil {
		t.Fatal(err)
	}
	var history []json.RawMessage
	_ = json.Unmarshal(body["messages"], &history)
	history = append(history, json.RawMessage(`{"role":"user","content":"next synthetic user"}`))
	body["messages"], _ = json.Marshal(history)
	raw, _ := json.Marshal(body)
	return string(raw)
}

func hotAttempts(t testing.TB, f *configuredCoreFixture, providers, bodies []string, rawSession string) {
	t.Helper()
	records := f.spy.records()
	if len(records) != len(providers) {
		t.Fatalf("attempts %d want %d", len(records), len(providers))
	}
	// Per-template route/model facts come straight from the frozen catalog. No
	// template carries a configured vendor session header: the only session
	// value on the wire is the Command Code header derived from the internal
	// HMAC and that target's provider ID.
	type wantAttempt struct {
		label, host, path, model string
	}
	wants := map[string]wantAttempt{
		"a": {label: "chat.example.invalid", host: "opencode.ai", path: "/zen/go/v1/chat/completions", model: "deepseek-v4.1-flash"},
		"b": {label: "code.example.invalid", host: "api.commandcode.ai", path: "/provider/v1/chat/completions", model: "deepseek/deepseek-v4.1-flash"},
		"c": {label: "review.example.invalid", host: "api.deepseek.com", path: "/chat/completions", model: "deepseek-flash"},
	}
	var commandCodeSessions []string
	for i, r := range records {
		provider := providers[i]
		want := wants[provider]
		key := map[string]string{"a": "Bearer synthetic-chat-key", "b": "Bearer synthetic-code-key", "c": "Bearer synthetic-review-key"}[provider]
		u, err := url.Parse(r.url)
		if err != nil {
			t.Fatal(err)
		}
		if r.host != want.label || u.Hostname() != want.host || r.path != want.path || r.model != want.model || r.key != key {
			t.Fatalf("provider route/model/key mismatch at %d: host=%q urlhost=%q path=%q model=%q key=%q want=%+v", i, r.host, u.Hostname(), r.path, r.model, r.key, want)
		}
		if r.session != "" {
			t.Fatalf("vendor session identity forwarded at %d", i)
		}
		if want.host == "api.commandcode.ai" {
			if !validCommandCodeSessionID(r.commandCodeSession) {
				t.Fatalf("command code session header at %d = %q", i, r.commandCodeSession)
			}
			commandCodeSessions = append(commandCodeSessions, r.commandCodeSession)
		} else if r.commandCodeSession != "" {
			t.Fatalf("command code session header reached %s at %d", want.host, i)
		}
		if bodies != nil {
			var in, out map[string]json.RawMessage
			_ = json.Unmarshal([]byte(bodies[i]), &in)
			_ = json.Unmarshal([]byte(r.body), &out)
			if !bytes.Equal(in["messages"], out["messages"]) || !bytes.Equal(in["top_p"], out["top_p"]) {
				t.Fatal("unknown top_p/raw history bytes changed")
			}
		}
	}
	if len(commandCodeSessions) > 1 {
		for _, value := range commandCodeSessions[1:] {
			if value != commandCodeSessions[0] {
				t.Fatalf("same session changed command code session header: %q != %q", value, commandCodeSessions[0])
			}
		}
	}
}

func validCommandCodeSessionID(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

func hotUseCode(t testing.TB, f *configuredCoreFixture, provider string, want int) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(5*time.Second))
	defer cancel()
	var out, errout bytes.Buffer
	code := app.Run(ctx, []string{"--config", f.ConfigPath, "--state-dir", f.StateDir, "use", provider, "--endpoint", "deepseek", "--json"}, &out, &errout)
	if code != want {
		t.Fatalf("use exit=%d want=%d: %s", code, want, errout.String())
	}
	return out.String() + errout.String()
}

func hotSelection(t testing.TB, f *configuredCoreFixture, current, generation string, finishing int64, providers int) {
	t.Helper()
	s := configuredSnapshot(t, f, providers)
	if len(s.Selections) != 1 || s.Selections[0].Current != current || s.Selections[0].Generation != generation || s.Selections[0].FinishingSessions["a"] != finishing {
		t.Fatalf("actual selection/finishing: %+v", s.Selections)
	}
	if !s.Status.Ready {
		t.Fatal("Core not ready")
	}
}

func TestHotRestartSelectionAndContinuation(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	close(f.StreamRelease)
	code, stream := configuredPost(t, base+"/v1", "hot-session", t16DataToken, `{"model":"deepseek","messages":[{"role":"user","content":"start"}],"stream":true}`)
	if code != 200 || stream != hotFirst+hotTail {
		t.Fatal("tool response")
	}
	follow := hotContinuation(t, stream)
	use := runFixtureUse(t, f, "b")
	if use.FinishingSessions["a"] != 1 {
		t.Fatal("tool_calls finishing not observed")
	}
	stop()
	t.Setenv("T11_CHAT_KEY", "")
	t.Setenv("T11_CODE_KEY", "")
	base, stop = startConfiguredCore(t, f)
	hotSelection(t, f, "b", "2", 0, 3) // Startup did not read either missing key.
	t.Setenv("T11_CHAT_KEY", "synthetic-chat-key")
	t.Setenv("T11_CODE_KEY", "synthetic-code-key")
	if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, follow); code != 200 {
		t.Fatal("restart continuation")
	}
	if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, hotNewTurn(t, follow)); code != 200 {
		t.Fatal("restart new user")
	}
	stop()
	hotAttempts(t, f, []string{"a", "a", "b"}, nil, "hot-session")
	data := configuredDurable(t, f)
	if data.RequestsRetainedTotal != 3 || len(data.Bindings) != 1 || data.Bindings[0].ProviderID != "b" {
		t.Fatal("restart lost selection/binding")
	}
}

func TestHotRemovedBindingAndSavedSelection(t *testing.T) {
	for _, removedSaved := range []bool{false, true} {
		t.Run(map[bool]string{false: "saved-valid", true: "saved-removed"}[removedSaved], func(t *testing.T) {
			f := newConfiguredCoreFixture(t, hotConfigTemplate)
			base, stop := startConfiguredCore(t, f)
			if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, t16ChatBody); code != 200 {
				t.Fatal("initial A")
			}
			runFixtureUse(t, f, "b")
			stop()
			// Schema 3 removed per-endpoint upstreams/default: removal is an
			// edit of the ordered private accounts document. The removed IDs are
			// retired, never reused.
			doc, err := readScenarioAccounts(f.StateDir)
			if err != nil {
				t.Fatal(err)
			}
			remove := map[string]bool{"a": true}
			if removedSaved {
				remove["b"] = true
			}
			kept := doc.Accounts[:0]
			for _, acc := range doc.Accounts {
				if remove[acc.ID] {
					doc.Retired = append(doc.Retired, acc.ID)
					continue
				}
				kept = append(kept, acc)
			}
			doc.Accounts = kept
			writeAccountsFile(t, f.StateDir, doc)
			base, stop = startConfiguredCore(t, f)
			want, gen := "b", "2"
			providers := 2
			if removedSaved {
				want, gen, providers = "c", "3", 1
			}
			hotSelection(t, f, want, gen, 0, providers)
			s := configuredSnapshot(t, f, providers)
			if removedSaved {
				if s.Selections[0].ResetFrom == nil || *s.Selections[0].ResetFrom != "b" || !strings.Contains(f.stderr.String(), "reset") {
					t.Fatal("missing reset warning")
				}
			} else if s.Selections[0].ResetFrom != nil {
				t.Fatal("valid saved selection reset to default")
			}
			if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, `{"model":"deepseek","messages":[{"role":"assistant","content":"continue synthetic history"}]}`); code != 200 {
				t.Fatal("removed A returned 409", code)
			}
			stop()
			data := configuredDurable(t, f)
			if data.RequestsRetainedTotal != 2 || data.Bindings[0].ProviderID != want {
				t.Fatal("forced switch binding")
			}
			found := false
			for _, r := range data.RecentRequests {
				if r.TurnKind == "continuation" {
					found = true
					if r.ProviderID != want || r.Decision != "forced_switch" {
						t.Fatal("forced switch record")
					}
				}
			}
			if !found {
				t.Fatal("no continuation row")
			}
			hotAttempts(t, f, []string{"a", want}, nil, "hot-session")
		})
	}
}

func TestHotAdmissionPolicyAndMissingKeys(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	for _, field := range []string{"provider", "models", "route", "transforms", "plugins", "base_url", "api_key", "n"} {
		t.Run(field, func(t *testing.T) {
			value := `"synthetic-policy"`
			if field == "n" {
				value = "2"
			}
			body := strings.Replace(t16ChatBody, `"model":"deepseek"`, `"model":"deepseek","`+field+`":`+value, 1)
			if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, body); code != 400 {
				t.Fatal("policy bypass", code)
			}
		})
	}
	if len(f.spy.records()) != 0 || configuredDurable(t, f).RequestsRetainedTotal != 0 || len(configuredDurable(t, f).Bindings) != 0 {
		t.Fatal("denials dispatched/wrote")
	}
	t.Setenv("T11_CHAT_KEY", "")
	if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, t16ChatBody); code != 503 {
		t.Fatal("unbound credential")
	}
	if configuredDurable(t, f).RequestsRetainedTotal != 0 || len(configuredDurable(t, f).Bindings) != 0 || len(f.spy.records()) != 0 {
		t.Fatal("missing key wrote/attempted")
	}
	hotUseCode(t, f, "a", 2) // Idempotent use must still validate the missing key.
	req, _ := http.NewRequest("POST", "http://"+f.ControlAddr+"/api/v3/endpoints/deepseek/selection", strings.NewReader(`{"provider":"a"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+t16ControlToken)
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := drainBody(resp)
	if err != nil || resp.StatusCode != 422 || !bytes.Contains(body, []byte("credential_unavailable")) {
		t.Fatal("control idempotent credential check")
	}
	t.Setenv("T11_CHAT_KEY", "synthetic-chat-key")
	if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, t16ChatBody); code != 200 {
		t.Fatal("bind A")
	}
	runFixtureUse(t, f, "b")
	nowMS := time.Now().UnixMilli()
	before := configuredDurableAt(t, f, nowMS)
	t.Setenv("T11_CHAT_KEY", "")
	t.Setenv("T11_CODE_KEY", "")
	for _, request := range []string{t16ChatBody, `{"model":"deepseek","messages":[{"role":"assistant","content":"continue"}]}`} {
		if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, request); code != 503 {
			t.Fatal("missing key switched turn")
		}
	}
	assertConfiguredDurableUnchanged(t, f, nowMS, before, "credential failure changed binding/request/completion")
	if len(f.spy.records()) != 1 {
		t.Fatal("credential failure changed binding/request/completion")
	}
	stop()
}

func TestHotOfflineUseDoesNotCreateDatabase(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	// Addresses were allocated/closed by the fixture: actual unbound loopback,
	// not an injected client transport failure or fake CLI exit.
	text := hotUseCode(t, f, "b", 3)
	if !strings.Contains(text, "serve") {
		t.Fatal("offline use guidance missing")
	}
	if _, err := os.Stat(filepath.Join(f.StateDir, platform.DatabaseName)); !os.IsNotExist(err) {
		t.Fatal("offline use created DB", err)
	}
}

// Owns a real streaming client. Cleanups release and join BEFORE Core shutdown.
func beginHotStream(t testing.TB, f *configuredCoreFixture, base string) func() string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(15*time.Second))
	type result struct {
		body   string
		status int
		err    error
	}
	done := make(chan result, 1)
	first := make(chan struct{})
	go func() {
		got := result{}
		defer func() { done <- got }()
		req, err := http.NewRequestWithContext(ctx, "POST", base+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek","messages":[{"role":"user","content":"start"}],"stream":true}`))
		if err != nil {
			got.err = err
			return
		}
		req.Header.Set("Authorization", "Bearer "+t16DataToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-ID", "hot-session")
		resp, err := f.client.Do(req)
		if err != nil {
			got.err = err
			return
		}
		defer resp.Body.Close()
		got.status = resp.StatusCode
		br := bufio.NewReader(resp.Body)
		line, err := br.ReadString('\n')
		if err != nil {
			got.err = err
			return
		}
		if !strings.Contains(line, "A-first") {
			got.err = io.ErrUnexpectedEOF
			return
		}
		close(first)
		rest, err := io.ReadAll(br)
		got.body, got.err = line+string(rest), err
	}()
	var releaseOnce, joinOnce sync.Once
	var got result
	release := func() { releaseOnce.Do(func() { close(f.StreamRelease) }) }
	join := func() {
		joinOnce.Do(func() {
			select {
			case got = <-done:
			case <-ctx.Done():
				cancel()
				select {
				case got = <-done:
				case <-time.After(waitBudget(5 * time.Second)):
					t.Error("stream client join")
				}
			}
		})
	}
	t.Cleanup(func() { release(); cancel(); join() })
	select {
	case <-first:
	case got := <-done:
		done <- got
		t.Fatalf("first event missing status=%d err=%v", got.status, got.err)
	case <-ctx.Done():
		t.Fatal("client first event deadline")
	}
	return func() string {
		release()
		join()
		if got.status != 200 || got.err != nil || got.body != hotFirst+hotTail {
			t.Fatal("old complete A response lost")
		}
		return got.body
	}
}

func TestHotTitleNewTurnDuringAStream(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	finish := beginHotStream(t, f, base)
	sw := runFixtureUse(t, f, "b")
	if sw.Current != "b" || sw.FinishingSessions["a"] != 1 {
		t.Fatal("switch while actual A stream active")
	}
	if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, `{"model":"deepseek","messages":[{"role":"user","content":"synthetic title request"}]}`); code != 200 {
		t.Fatal("title new turn")
	}
	// Title updated binding while A remained active. The main loop consumes the
	// complete old A response, then derives BOTH tool results from those bytes.
	full := finish()
	follow := hotContinuation(t, full)
	if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, follow); code != 200 {
		t.Fatal("title exception continuation")
	}
	stop()
	hotAttempts(t, f, []string{"a", "b", "b"}, nil, "hot-session")
	data := configuredDurable(t, f)
	if len(data.Bindings) != 1 || data.Bindings[0].ProviderID != "b" || data.RequestsRetainedTotal != 3 {
		t.Fatal("delayed A completion rolled provider back")
	}
	for _, r := range data.RecentRequests {
		if r.Status != "completed" {
			t.Fatal("title/main terminal row")
		}
		if r.ProviderID == "a" && r.SelectionGeneration != 1 {
			t.Fatal("Begin A generation was not frozen")
		}
		if r.TurnKind == "continuation" && (r.ProviderID != "b" || r.Decision != "turn_continuation") {
			t.Fatal("main-loop exception")
		}
	}
}

func TestHotConcurrentNewTurnsAndEndpointIsolation(t *testing.T) {
	other := `[endpoints.other]
model = "deepseek-v4.1-flash"
path_prefix = "/other"
`
	f := newConfiguredCoreFixture(t, hotConfigTemplate+other)
	base, stop := startConfiguredCore(t, f)
	runFixtureUse(t, f, "b")
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(10*time.Second))
	defer cancel()
	start := make(chan struct{})
	type result struct {
		status int
		err    error
	}
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			select {
			case <-start:
			case <-ctx.Done():
				results <- result{err: ctx.Err()}
				return
			}
			req, err := http.NewRequestWithContext(ctx, "POST", base+"/v1/chat/completions", strings.NewReader(t16ChatBody))
			if err != nil {
				results <- result{err: err}
				return
			}
			req.Header.Set("Authorization", "Bearer "+t16DataToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Session-ID", "hot-session")
			resp, err := f.client.Do(req)
			if err != nil {
				results <- result{err: err}
				return
			}
			_, err = drainBody(resp)
			results <- result{status: resp.StatusCode, err: err}
		}()
	}
	close(start)
	var gotResults []result
	for i := 0; i < 2; i++ {
		select {
		case got := <-results:
			gotResults = append(gotResults, got)
		case <-ctx.Done():
			cancel()
			for len(gotResults) < 2 {
				select {
				case got := <-results:
					gotResults = append(gotResults, got)
				case <-time.After(waitBudget(5 * time.Second)):
					t.Fatal("parallel new turn join")
				}
			}
		}
	}
	for _, got := range gotResults {
		if got.err != nil || got.status != 200 {
			t.Fatal("parallel new turn", got)
		}
	}
	if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, strings.Replace(t16ChatBody, `"deepseek"`, `"other"`, 1)); code != 200 {
		t.Fatal("other endpoint")
	}
	stop()
	data := configuredDurable(t, f)
	if data.RequestsRetainedTotal != 3 || len(data.Bindings) != 2 {
		t.Fatal("partial new-turn transactions")
	}
	bindings := map[string]store.TurnBinding{}
	for _, b := range data.Bindings {
		bindings[b.EndpointID] = b
	}
	if bindings["deepseek"].ProviderID != "b" || bindings["other"].ProviderID != "a" || bindings["deepseek"].SessionHash == bindings["other"].SessionHash {
		t.Fatal("raw session crossed endpoint selection/HMAC")
	}
	decisions := map[string]int{}
	for _, r := range data.RecentRequests {
		if r.Status != "completed" {
			t.Fatal("parallel request terminal")
		}
		decisions[r.EndpointID+":"+r.Decision]++
	}
	if decisions["deepseek:new_session"] != 1 || decisions["deepseek:same_provider"] != 1 || decisions["other:new_session"] != 1 {
		t.Fatal("session transaction did not serialize", decisions)
	}
	records := f.spy.records()
	if len(records) != 3 || records[0].key != "Bearer synthetic-code-key" || records[1].key != "Bearer synthetic-code-key" || records[2].key != "Bearer synthetic-chat-key" || records[0].session != "" || records[2].session != "" {
		t.Fatal("parallel network/endpoint dispatch")
	}
}

func TestHotUpstreamErrorsClientOnlyAndControlSplit(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status, want int
		code         string
	}{
		{"400", 400, 400, "upstream_rejected"}, {"500", 500, 502, "upstream_unavailable"}, {"401", 401, 401, "upstream_auth_failed"}, {"403", 403, 403, "upstream_auth_failed"}, {"429", 429, 429, "upstream_rate_limited"}, {"redirect", 307, 502, "upstream_unavailable"}, {"key-redaction", 400, 400, "upstream_rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConfiguredCoreFixture(t, hotConfigTemplate)
			const sentinel = "T11_ERROR_CLIENT_ONLY_SENTINEL"
			errorText := sentinel + "\n" + strings.Repeat("中", 900) + "synthetic-chat-key"
			if tc.name == "key-redaction" {
				errorText = sentinel + " synthetic-chat-key rejected"
			}
			payload, _ := json.Marshal(map[string]any{"error": map[string]string{"message": errorText}})
			f.spy.responses["Bearer synthetic-chat-key"] = reply{status: tc.status, body: string(payload), headers: map[string]string{"Retry-After": "7", "Location": "https://never.example.invalid/steal"}}
			base, stop := startConfiguredCore(t, f)
			req, _ := http.NewRequest("POST", base+"/v1/chat/completions", strings.NewReader(t16ChatBody))
			req.Header.Set("Authorization", "Bearer "+t16DataToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Session-ID", "hot-session")
			resp, err := f.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := drainBody(resp)
			if err != nil || resp.StatusCode != tc.want || clientErrorCode(body) != tc.code {
				t.Fatal("upstream mapping", resp.StatusCode, err, string(body))
			}
			if tc.status == 429 && resp.Header.Get("Retry-After") != "7" {
				t.Fatal("Retry-After lost")
			}
			// The shared safe template never reflects the bounded upstream
			// message; only the provider prefix and real status/class remain.
			// A real 307 uses the same fixed template as the default relay.
			wantMessage := map[int]string{
				400: "[a] 上游拒绝了该请求，请检查请求内容",
				500: "[a] 上游暂时不可用，请稍后重试",
				401: "[a] 上游返回 HTTP 401，具体原因未确认",
				403: "[a] 上游返回 HTTP 403，具体原因未确认",
				429: "[a] 上游触发速率限制，请稍后重试",
				307: "[a] 上游返回 HTTP 307，具体原因未确认",
			}[tc.status]
			var local struct{ Error struct{ Message string } }
			if json.Unmarshal(body, &local) != nil || local.Error.Message != wantMessage || len(local.Error.Message) > 2052 || strings.Contains(local.Error.Message, "\n") || strings.Contains(local.Error.Message, sentinel) || strings.Contains(local.Error.Message, "synthetic-chat-key") {
				t.Fatalf("bounded/client error extraction/redaction: %q", local.Error.Message)
			}
			// Write route shares actual HTTP control auth; data token cannot switch.
			req, _ = http.NewRequest("POST", "http://"+f.ControlAddr+"/api/v3/endpoints/deepseek/selection", strings.NewReader(`{"provider":"b"}`))
			req.Header.Set("Authorization", "Bearer "+t16DataToken)
			req.Header.Set("Content-Type", "application/json")
			resp, err = f.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = drainBody(resp)
			if resp.StatusCode != 401 {
				t.Fatal("data token authorized control write")
			}
			waitForTerminalRecord(t, filepath.Join(f.StateDir, platform.DatabaseName), 1)
			snapshot := configuredSnapshot(t, f)
			ctx, cancel := context.WithTimeout(context.Background(), waitBudget(5*time.Second))
			var out, errout bytes.Buffer
			code := app.Run(ctx, []string{"--config", f.ConfigPath, "--state-dir", f.StateDir, "status", "--json"}, &out, &errout)
			cancel()
			if code != 0 {
				t.Fatal("actual status", errout.String())
			}
			wire, _ := json.Marshal(snapshot)
			stop()
			all := string(readDBBytes(t, filepath.Join(f.StateDir, platform.DatabaseName))) + strings.Join(decodedDBStrings(t, filepath.Join(f.StateDir, platform.DatabaseName)), " ") + f.stderr.String() + string(wire) + out.String() + errout.String()
			if strings.Contains(all, sentinel) || strings.Contains(all, "synthetic-chat-key") || strings.Contains(all, "hot-session") {
				t.Fatal("client-only error/key/session escaped into persistence/log/status/snapshot")
			}
			hotAttempts(t, f, []string{"a"}, []string{t16ChatBody}, "hot-session")
			data := configuredDurable(t, f)
			if data.RequestsRetainedTotal != 1 || data.RecentRequests[0].Status != "failed" || snapshot.Selections[0].Current != "a" {
				t.Fatal("error fallback/terminal record")
			}
		})
	}
}

func TestHotStreamErrorNeverInventsDone(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	f.spy.responses["Bearer synthetic-chat-key"] = reply{sse: true, body: hotFirst + "event: error\ndata: {\"error\":{\"message\":\"T11_STREAM_ERROR_PRIVATE\"}}\n\n"}
	base, stop := startConfiguredCore(t, f)
	code, body, err := configuredPostRead(t, base+"/v1", "hot-session", t16DataToken, t16StreamBody)
	if code != 200 || body != hotFirst || strings.Contains(body, "[DONE]") || err == nil {
		t.Fatal("failed stream rewritten/fake DONE")
	}
	stop()
	data := configuredDurable(t, f)
	if len(f.spy.records()) != 1 || data.RequestsRetainedTotal != 1 || data.RecentRequests[0].Status != "failed" || data.RecentRequests[0].CommitState != "yes" || data.RecentRequests[0].ErrorCode == nil || *data.RecentRequests[0].ErrorCode != "stream_failed" {
		t.Fatal("stream error terminal/no retry")
	}
}

// TestHotActualCoreStartSQLiteFullHasRoom is the positive control for the
// physical fault fixture: the same per-connection cap still admits a real
// Start while the database has room, so the fault test's 503 comes from the
// filled pages rather than from the cap or the connection hook.
func TestHotActualCoreStartSQLiteFullHasRoom(t *testing.T) {
	installSQLiteFullHook()
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	path := filepath.Join(f.StateDir, platform.DatabaseName)
	limit := baselinePageCount(t) + 16
	activateSQLiteFullPath(path, limit)
	t.Cleanup(func() { deactivateSQLiteFullPath(path) })
	base, stop := startConfiguredCore(t, f)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var effective int64
	if err := db.QueryRow("PRAGMA max_page_count").Scan(&effective); err != nil || effective != limit {
		t.Fatalf("per-connection cap effective=%d want=%d err=%v", effective, limit, err)
	}
	if code, body := configuredPost(t, base+"/v1", "hot-session", t16DataToken, t16ChatBody); code != 200 {
		t.Fatalf("capped Start with free pages HTTP %d: %s", code, body)
	}
	hotAttempts(t, f, []string{"a"}, nil, "hot-session")
	stop()
}

func TestHotActualCoreStartSQLiteFullZeroAttempts(t *testing.T) {
	installSQLiteFullHook()
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	path := filepath.Join(f.StateDir, platform.DatabaseName)
	limit := baselinePageCount(t) + 16
	activateSQLiteFullPath(path, limit)
	t.Cleanup(func() { deactivateSQLiteFullPath(path) })
	base, stop := startConfiguredCore(t, f)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Fill every remaining page slot. The padded passes fill quickly, then the
	// final pass repeats the exact request_records insert shape used by
	// Store.StartTurn (including model_id and the short real upstream model, no
	// response_model). A SQLITE_FULL for that row proves admission's own insert
	// cannot fit; the previous wider filler could fail while still leaving room
	// for the smaller start row.
	var sqle *sqlite.Error
	nextID := 1
	for _, padding := range []int{4096, 2048, 1024, 512, 256, 128, 64} {
		for {
			_, err = db.Exec(`INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,model_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,status,downstream_commit_state,response_model) VALUES(?,?,'deepseek','a','deepseek-v4.1-flash','deepseek-v4.1-flash',?,'new_turn','new_session',1,1,'completed','no',?)`, fmtHotID(nextID), strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("x", padding))
			nextID++
			if err != nil {
				break
			}
		}
		if !errors.As(err, &sqle) || sqle.Code()&0xff != sqlite3.SQLITE_FULL {
			t.Fatalf("actual Core DSN not capped at padding %d: %v", padding, err)
		}
	}
	for {
		_, err = db.Exec(`INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,model_id,status,downstream_commit_state) VALUES(?,?,'deepseek','a','deepseek-v4.1-flash',?,'new_turn','new_session',1,1,'deepseek-v4.1-flash','inflight','no')`, fmtHotID(nextID), strings.Repeat("a", 64), strings.Repeat("b", 64))
		nextID++
		if err != nil {
			break
		}
	}
	if !errors.As(err, &sqle) || sqle.Code()&0xff != sqlite3.SQLITE_FULL {
		t.Fatalf("admission-shaped fill did not reach SQLITE_FULL: %v", err)
	}
	var maxPages, pageCount, freePages int64
	if err := db.QueryRow("PRAGMA max_page_count").Scan(&maxPages); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("PRAGMA page_count").Scan(&pageCount); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("PRAGMA freelist_count").Scan(&freePages); err != nil {
		t.Fatal(err)
	}
	if maxPages != limit || pageCount != maxPages || freePages != 0 {
		t.Fatalf("not at the physical page limit: max=%d want=%d page_count=%d freelist=%d", maxPages, limit, pageCount, freePages)
	}
	var before, after int
	if err := db.QueryRow("SELECT COUNT(*) FROM request_records").Scan(&before); err != nil {
		t.Fatal(err)
	}
	code, faultBody := configuredPost(t, base+"/v1", "hot-session", t16DataToken, t16ChatBody)
	if code != 503 || clientErrorCode([]byte(faultBody)) != "store_unavailable" {
		t.Fatalf("physical Start fault HTTP=%d code=%q body=%s", code, clientErrorCode([]byte(faultBody)), faultBody)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM request_records").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != after || len(f.spy.records()) != 0 {
		t.Fatal("Start failure partial row/upstream attempt")
	}
	req, _ := http.NewRequest("GET", base+"/healthz", nil)
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	healthBody, err := drainBody(resp)
	if err != nil || resp.StatusCode != 200 || !bytes.Contains(healthBody, []byte(`"ready":true`)) {
		t.Fatal("actual Core health changed after Start failure")
	}
	// Release the per-connection cap before shutdown so any connection opened
	// by the drain path can create pages. Core's already-open pool keeps its
	// cap, so this does not erase the fault under which Start was rejected.
	deactivateSQLiteFullPath(path)
	stop()
}

func TestHotActualRestartInterruptedDoesNotReplay(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	path := filepath.Join(f.StateDir, platform.DatabaseName)
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	id := fmtHotID(1)
	if err := st.StartTurn(context.Background(), store.TurnStartInput{RequestID: id, Binding: store.TurnBinding{ModelID: "deepseek-v4.1-flash", SessionHash: strings.Repeat("a", 64), EndpointID: "deepseek", ProviderID: "a", CreatedAtMS: time.Now().UnixMilli(), LastActivityAtMS: time.Now().UnixMilli()}, UpstreamModel: "deepseek-v4.1-flash", ConfigRevision: strings.Repeat("b", 64), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: time.Now().UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	_, stop := startConfiguredCore(t, f)
	stop()
	data := configuredDurable(t, f)
	if len(f.spy.records()) != 0 || data.RequestsRetainedTotal != 1 || data.RecentRequests[0].Status != "interrupted" || data.RecentRequests[0].RecoveredAtMS == nil || data.RecentRequests[0].DispatchAtMS != nil {
		t.Fatal("actual restart replayed inflight request")
	}
}

func fmtHotID(i int) string { return fmt.Sprintf("%032x", i) }

func TestHotFrozenBeginBeforeSwitchStillDispatchesA(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	f.spy.beforeAttempt = make(chan struct{}, 1)
	f.spy.attemptRelease = make(chan struct{})
	base, stop := startConfiguredCore(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(10*time.Second))
	defer cancel()
	var once sync.Once
	release := func() { once.Do(func() { close(f.spy.attemptRelease) }) }
	type result struct {
		status int
		err    error
	}
	done := make(chan result, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, "POST", base+"/v1/chat/completions", strings.NewReader(t16ChatBody))
		if err != nil {
			done <- result{err: err}
			return
		}
		req.Header.Set("Authorization", "Bearer "+t16DataToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-ID", "hot-session")
		resp, err := f.client.Do(req)
		if err != nil {
			done <- result{err: err}
			return
		}
		_, err = drainBody(resp)
		done <- result{status: resp.StatusCode, err: err}
	}()
	defer func() {
		release()
		cancel()
		select {
		case <-done:
		case <-time.After(waitBudget(5 * time.Second)):
			t.Error("frozen request join")
		}
	}()
	select {
	case <-f.spy.beforeAttempt:
	case <-ctx.Done():
		t.Fatal("Begin barrier")
	}
	data := configuredDurable(t, f)
	if data.RequestsRetainedTotal != 1 || data.RecentRequests[0].ProviderID != "a" || data.RecentRequests[0].SelectionGeneration != 1 || data.RecentRequests[0].Status != "inflight" {
		t.Fatal("not frozen after Begin A")
	}
	runFixtureUse(t, f, "b")
	release()
	select {
	case got := <-done:
		done <- got
		if got.err != nil || got.status != 200 {
			t.Fatal("frozen A dispatch", got)
		}
	case <-ctx.Done():
		t.Fatal("frozen request deadline")
	}
	stop()
	hotAttempts(t, f, []string{"a"}, []string{t16ChatBody}, "hot-session")
	data = configuredDurable(t, f)
	if data.RecentRequests[0].SelectionGeneration != 1 || data.RecentRequests[0].ProviderID != "a" || data.RecentRequests[0].Status != "completed" {
		t.Fatal("Switch reloaded frozen request")
	}
}

type hotEndlessError struct {
	read   atomic.Int64
	closed atomic.Bool
}

func (r *hotEndlessError) Read(p []byte) (int, error) {
	if r.closed.Load() {
		return 0, io.EOF
	}
	for i := range p {
		p[i] = 'x'
	}
	r.read.Add(int64(len(p)))
	return len(p), nil
}
func (r *hotEndlessError) Close() error { r.closed.Store(true); return nil }

func TestHotUpstreamErrorReadIsBoundedAndClosed(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status         int
		wantStatus     int
		wantCode       string
		wantMessage    string
		wantRetryAfter string
	}{
		{"400", 400, 400, "upstream_rejected", "[a] 上游拒绝了该请求，请检查请求内容", ""},
		{"429", 429, 429, "upstream_rate_limited", "[a] 上游触发速率限制，请稍后重试", "7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConfiguredCoreFixture(t, hotConfigTemplate)
			reader := &hotEndlessError{}
			// The only override is the selected fake provider's endless body reader.
			// Real app.Run data/control HTTP, Begin, error mapping and Close stay real.
			response := reply{status: tc.status, contentType: "text/plain", reader: reader}
			if tc.wantRetryAfter != "" {
				response.headers = map[string]string{"Retry-After": tc.wantRetryAfter}
			}
			f.spy.responses["Bearer synthetic-chat-key"] = response
			base, stop := startConfiguredCore(t, f)
			req, err := http.NewRequest("POST", base+"/v1/chat/completions", strings.NewReader(t16ChatBody))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+t16DataToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Session-ID", "hot-session")
			resp, err := f.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := drainBody(resp)
			retryAfter := resp.Header.Get("Retry-After")
			if err != nil || resp.StatusCode != tc.wantStatus || clientErrorCode(body) != tc.wantCode || retryAfter != tc.wantRetryAfter || reader.read.Load() != 65537 || !reader.closed.Load() {
				t.Fatalf("unbounded/unclosed upstream error (64KiB + overflow probe): status=%d retry=%q bytes=%d closed=%v", resp.StatusCode, retryAfter, reader.read.Load(), reader.closed.Load())
			}
			var local struct{ Error struct{ Message string } }
			if json.Unmarshal(body, &local) != nil || local.Error.Message != tc.wantMessage {
				t.Fatalf("client error message: %q", local.Error.Message)
			}
			stop()
			hotAttempts(t, f, []string{"a"}, nil, "hot-session")
			// The durable parent and attempt rows keep the real received status
			// and the mapped error code, exactly like the default relay path.
			data := configuredDurable(t, f)
			if data.RequestsRetainedTotal != 1 || data.RecentRequests[0].Status != "failed" || data.RecentRequests[0].ErrorCode == nil ||
				*data.RecentRequests[0].ErrorCode != tc.wantCode || data.RecentRequests[0].UpstreamStatus == nil || *data.RecentRequests[0].UpstreamStatus != int64(tc.status) {
				t.Fatalf("request record did not keep the real status mapping: %+v", data.RecentRequests[0])
			}
		})
	}
}

// A real external lock makes Core's own completion worker fail physically.
// Unlike the direct composition tests, this probes actual app.Run HTTP health,
// snapshot degradation, future admission and the same-target retry that must
// settle the original request once the physical write block is gone.
func TestHotActualCoreCompletionWriteFailureKeepsReady(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	finish := beginHotStream(t, f, base)
	runFixtureUse(t, f, "b")
	releaseLock := holdWriteLock(t, filepath.Join(f.StateDir, platform.DatabaseName))
	defer releaseLock()
	full := finish()
	deadline := time.Now().Add(waitBudget(12 * time.Second))
	for {
		s := configuredSnapshot(t, f)
		if s.Status.TelemetryDegraded {
			if !s.Status.Ready {
				t.Fatal("telemetry stopped ready")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("actual completion worker did not report write failure")
		}
		time.Sleep(time.Millisecond)
	}
	req, _ := http.NewRequest("GET", base+"/healthz", nil)
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := drainBody(resp)
	if err != nil || resp.StatusCode != 200 || !bytes.Contains(body, []byte(`"ready":true`)) {
		t.Fatal("degraded actual Core health")
	}
	before := configuredDurable(t, f)
	if before.RequestsRetainedTotal != 1 || before.RecentRequests[0].Status != "inflight" || before.RecentRequests[0].FinishedAtMS != nil || before.RecentRequests[0].UsageState != nil {
		t.Fatal("physical completion failure fabricated terminal metadata")
	}
	firstID, sessionHash := before.RecentRequests[0].RequestID, before.RecentRequests[0].SessionHash
	releaseLock()
	follow := hotContinuation(t, full)
	if code, reply := configuredPost(t, base+"/v1", "hot-session", t16DataToken, follow); code != 200 || reply != configuredWire(t, "final-response.json") {
		t.Fatal("degraded blocked future HTTP request", code)
	}
	var futureID string
	for _, r := range configuredDurable(t, f).RecentRequests {
		if r.RequestID != firstID {
			futureID = r.RequestID
		}
	}
	if futureID == "" {
		t.Fatal("future request row missing")
	}
	// The physical failure was transient, so the same target retries its own
	// metadata after unlock. Wait for both exact admissions to settle before
	// shutdown; no new upstream send is allowed to produce either terminal.
	first := t34AwaitRequestTerminal(t, f, sessionHash, firstID)
	future := t34AwaitRequestTerminal(t, f, sessionHash, futureID)
	if first.Status != "completed" || future.Status != "completed" {
		t.Fatalf("same-target retry did not settle both requests: first=%s future=%s", first.Status, future.Status)
	}
	if first.ProviderID != "a" || first.SelectionGeneration != 1 || first.AttemptCount != 1 ||
		first.DispatchAtMS == nil || first.FinishedAtMS == nil ||
		first.UsageState == nil || *first.UsageState != "complete" ||
		first.PromptTokens == nil || *first.PromptTokens != 100 ||
		first.CachedTokens == nil || *first.CachedTokens != 40 ||
		first.OutputTokens == nil || *first.OutputTokens != 8 {
		t.Fatalf("first A terminal facts: %+v", first)
	}
	if future.ProviderID != "a" || future.TurnKind != "continuation" || future.AttemptCount != 1 ||
		future.DispatchAtMS == nil || future.FinishedAtMS == nil ||
		future.PromptTokens != nil || future.CachedTokens != nil || future.OutputTokens != nil ||
		future.UsageState == nil || *future.UsageState != "missing" {
		t.Fatalf("future continuation terminal facts: %+v", future)
	}
	// Usage aggregates are wall-clock dependent, so anchor every read to the
	// exact UTC day of these two admissions. A midnight crossing during the
	// test must not change either side of the restart comparison.
	firstDay := time.UnixMilli(first.StartedAtMS).UTC().Format(time.DateOnly)
	futureDay := time.UnixMilli(future.StartedAtMS).UTC().Format(time.DateOnly)
	terminal, futureDayData := configuredDurableAt(t, f, first.StartedAtMS), configuredDurableAt(t, f, future.StartedAtMS)
	if terminal.RequestsRetainedTotal != 2 || terminal.UsageDay != firstDay || futureDayData.UsageDay != futureDay {
		t.Fatalf("anchored terminal rows/days: rows=%d days=%q/%q want %q/%q", terminal.RequestsRetainedTotal, terminal.UsageDay, futureDayData.UsageDay, firstDay, futureDay)
	}
	// The retried terminal owns the stream's single complete usage; the
	// continuation fixture has none, so its state stays explicitly missing.
	// Same-day admissions share one aggregate; otherwise each contributes
	// once to its own UTC day.
	assertProvider := func(where string, data store.RoutingSnapshotData, want store.ProviderDayStats) {
		t.Helper()
		if len(data.Providers) != 1 || data.Providers[0] != want {
			t.Fatalf("%s provider usage: %+v want %+v", where, data.Providers, want)
		}
	}
	streamUsage := store.ProviderDayStats{ProviderID: "a", PromptTokens: 100, CachedTokens: 40, OutputTokens: 8}
	if firstDay == futureDay {
		want := streamUsage
		want.Requests, want.CompleteUsageRequests, want.UnknownUsageRequests = 2, 1, 1
		assertProvider("same-day terminal", terminal, want)
		assertProvider("same-day future", futureDayData, want)
	} else {
		wantFirst := streamUsage
		wantFirst.Requests, wantFirst.CompleteUsageRequests = 1, 1
		assertProvider("first-day terminal", terminal, wantFirst)
		assertProvider("future-day terminal", futureDayData, store.ProviderDayStats{ProviderID: "a", Requests: 1, UnknownUsageRequests: 1})
	}
	f.expectedStopExit = app.ExitUnavailable // Settled queue shutdown reports degraded.
	stop()
	// Restart keeps both terminal rows byte-for-byte: neither request is
	// replayed, no usage is written twice and no completion is rewritten.
	_, stop = startConfiguredCore(t, f)
	stop()
	recovered, recoveredFutureDay := configuredDurableAt(t, f, first.StartedAtMS), configuredDurableAt(t, f, future.StartedAtMS)
	if recovered.RequestsRetainedTotal != 2 || len(f.spy.records()) != 2 ||
		recovered.UsageDay != terminal.UsageDay || recoveredFutureDay.UsageDay != futureDayData.UsageDay ||
		!reflect.DeepEqual(terminal.Providers, recovered.Providers) ||
		!reflect.DeepEqual(futureDayData.Providers, recoveredFutureDay.Providers) {
		t.Fatal("Core restart replayed, rewrote or recounted a completed request")
	}
	for _, r := range recovered.RecentRequests {
		var prior store.TurnRequestRecord
		for _, old := range terminal.RecentRequests {
			if old.RequestID == r.RequestID {
				prior = old
			}
		}
		if prior.RequestID == "" || !reflect.DeepEqual(prior, r) {
			t.Fatalf("Core restart rewrote terminal request %s", r.RequestID)
		}
	}
	hotAttempts(t, f, []string{"a", "a"}, nil, "hot-session")
}
