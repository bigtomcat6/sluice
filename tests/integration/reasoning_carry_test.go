package integration

// Sealed reasoning carry across a real Core restart. The first foreground Core
// stores the official Responses ciphertext and hands the Chat client a
// replacement tool-call ID. A second, independently started foreground Core over
// the same private state must restore the ciphertext and the original call ID
// before the fake upstream sees the replay. Only api.openai.com is scripted; any
// other upstream destination fails closed.

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/reasoningcarry"
	"sluice/internal/routepolicy"
)

const (
	carryCoreSession  = "REASONING_CARRY_CORE_SESSION"
	carryCoreOriginal = "call_core_original"
	carryCoreOpaque   = "sealed_reasoning_core_synthetic"
	carryCoreEnv      = "REASONING_CARRY_CORE_KEY"
)

type carryCoreSend struct {
	body string
}

type carryCoreTransport struct {
	mu      sync.Mutex
	sends   []carryCoreSend
	unknown []string
}

func (t *carryCoreTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "api.openai.com" {
		t.mu.Lock()
		t.unknown = append(t.unknown, r.URL.Host)
		t.mu.Unlock()
		return nil, io.ErrUnexpectedEOF
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
		return nil, io.ErrUnexpectedEOF
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	body := string(raw)
	t.mu.Lock()
	t.sends = append(t.sends, carryCoreSend{body: body})
	first := len(t.sends) == 1
	t.mu.Unlock()
	payload := `{"id":"resp_carry_final","model":"gpt-5.2","status":"completed","output":[{"type":"message","id":"msg_final","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done","annotations":[]}]}]}`
	if first {
		payload = `{"id":"resp_carry_tool","model":"gpt-5.2","status":"completed","output":[` +
			`{"type":"reasoning","id":"rs_core","summary":[],"encrypted_content":"` + carryCoreOpaque + `"},` +
			`{"type":"function_call","id":"fc_core","call_id":"` + carryCoreOriginal + `","name":"look","arguments":"{}","status":"completed"}]}`
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(payload)), Request: r}, nil
}

func (t *carryCoreTransport) snapshot() ([]carryCoreSend, []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]carryCoreSend(nil), t.sends...), append([]string(nil), t.unknown...)
}

func carryCoreDocument() credentials.RouterDocument {
	return credentials.RouterDocument{
		Version: credentials.RouterVersionCurrent,
		Models:  []credentials.RouterModel{{ID: "large", ContextLimit: 1_000_000, OutputLimit: 128_000}},
		Providers: []credentials.RouterProvider{{
			ID: "official", Name: "Synthetic official", Protocol: protocol.OpenAIResponses,
			BaseURL: "https://api.openai.com/v1",
			Auth:    credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: carryCoreEnv},
			Models:  []credentials.RouterProviderModel{{Model: "large", Upstream: "gpt-5.2"}},
		}},
		Links: []credentials.RouterLink{{
			ID: "build", Models: []string{"large"}, Model: "large",
			Route: []routepolicy.Card{{Provider: "official"}}, Attempts: 1,
		}},
		Retired: credentials.RouterRetired{Providers: []string{}},
	}
}

func carryCoreReplacementID(t testing.TB, body []byte) string {
	t.Helper()
	var found []string
	for _, token := range strings.Split(string(body), `"`) {
		if reasoningcarry.ValidID(token) {
			found = append(found, token)
		}
	}
	if len(found) != 1 {
		t.Fatalf("client received %d replacement IDs, want 1: %s", len(found), body)
	}
	return found[0]
}

func carryCorePost(t testing.TB, base, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+protocolDataToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-Id", carryCoreSession)
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: waitBudget(15 * time.Second)}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func TestReasoningCarrySurvivesIsolatedCoreRestart(t *testing.T) {
	coreTransportMu.Lock()
	previous := http.DefaultTransport
	upstream := &carryCoreTransport{}
	http.DefaultTransport = upstream

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || os.Chmod(root, 0700) != nil {
		t.Fatal("synthetic container provisioning")
	}
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("APPDATA", filepath.Join(root, "appdata"))
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "localappdata"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data-home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config-home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state-home"))
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	t.Setenv(carryCoreEnv, "synthetic-carry-core-key")

	stateDir := filepath.Join(root, "state")
	if err := platform.EnsurePrivateDir(stateDir); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		platform.SecretDataToken:      protocolDataToken,
		platform.SecretControlToken:   protocolControlToken,
		platform.SecretSessionHMACKey: t16HMACKey,
	} {
		if err := platform.WritePrivateFile(filepath.Join(stateDir, name), []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := credentials.WriteRouter(filepath.Join(stateDir, "router.json"), carryCoreDocument()); err != nil {
		t.Fatal(err)
	}
	dataAddr, controlAddr := freeLoopbackPair(t)
	f := &protocolCoreFixture{
		ConfigPath:   filepath.Join(root, "config.toml"),
		StateDir:     stateDir,
		DataAddr:     dataAddr,
		ControlAddr:  controlAddr,
		DataToken:    protocolDataToken,
		ControlToken: protocolControlToken,
		Client:       &http.Client{Transport: noProxyTransport(previous), Timeout: waitBudget(10 * time.Second)},
		t:            t,
		root:         root,
		doc:          carryCoreDocument(),
	}
	t.Cleanup(func() {
		f.stop(t)
		http.DefaultTransport = previous
		coreTransportMu.Unlock()
	})
	f.start(t)
	base := "http://" + f.DataAddr

	firstReq := `{"model":"build","stream":false,"reasoning_effort":"high","messages":[{"role":"user","content":"synthetic carry turn"}]}`
	status, body := carryCorePost(t, base, firstReq)
	if status != http.StatusOK {
		t.Fatalf("first turn status=%d body=%s", status, body)
	}
	if bytes.Contains(body, []byte(carryCoreOpaque)) || bytes.Contains(body, []byte(carryCoreOriginal)) {
		t.Fatalf("first turn leaked sealed material: %s", body)
	}
	id := carryCoreReplacementID(t, body)
	sends, unknown := upstream.snapshot()
	if len(unknown) != 0 || len(sends) != 1 {
		t.Fatalf("first turn sends=%d unknown=%v", len(sends), unknown)
	}
	if !strings.Contains(sends[0].body, `"include":["reasoning.encrypted_content"]`) || !strings.Contains(sends[0].body, `"effort":"high"`) {
		t.Fatalf("first turn did not request sealed reasoning: %s", sends[0].body)
	}
	// The replacement ID exists only because its private record is already
	// durable: one private directory, one record file, no database row.
	recordDir := filepath.Join(stateDir, reasoningcarry.DirName)
	if info, err := os.Stat(recordDir); err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Fatalf("carry record directory = %v %v", info, err)
	}
	entries, err := os.ReadDir(recordDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("carry records before restart = %d %v", len(entries), err)
	}

	// A genuinely separate foreground Core over the same isolated state: its
	// listeners, goroutines and in-memory store were all torn down first.
	f.Restart(t)
	if entries, err := os.ReadDir(recordDir); err != nil || len(entries) != 1 {
		t.Fatalf("carry records after restart = %d %v", len(entries), err)
	}

	replay := `{"model":"build","stream":false,"reasoning_effort":"high","messages":[` +
		`{"role":"user","content":"synthetic carry turn"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"` + id + `","type":"function","function":{"name":"look","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"` + id + `","content":"ok"}]}`
	status, body = carryCorePost(t, base, replay)
	if status != http.StatusOK {
		t.Fatalf("post-restart replay status=%d body=%s", status, body)
	}
	sends, unknown = upstream.snapshot()
	if len(unknown) != 0 || len(sends) != 2 {
		t.Fatalf("post-restart sends=%d unknown=%v", len(sends), unknown)
	}
	replayed := sends[1].body
	if strings.Count(replayed, carryCoreOpaque) != 1 || strings.Count(replayed, `"call_id":"`+carryCoreOriginal+`"`) != 2 {
		t.Fatalf("restart did not restore ciphertext and original call ID: %s", replayed)
	}
	if strings.Contains(replayed, id) {
		t.Fatalf("restart sent the replacement ID upstream: %s", replayed)
	}
	if !strings.Contains(replayed, `"effort":"high"`) {
		t.Fatalf("restart lost the effective effort: %s", replayed)
	}
	assertSafeCoreLogs(t, f.stderr.String())
}
