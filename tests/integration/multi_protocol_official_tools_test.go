package integration

// Real-Core coverage for the official multi-protocol ChatTools switch. One
// provider declares Chat and Responses at the exact official address. A plain
// Chat request with function tools and no explicit effort must select the
// official table's Responses wire, carry the private reasoning include, leave
// effort to the model, and reach exactly one /v1/responses POST.
//
// The fixture is the isolated official-host pattern from
// reasoning_carry_test.go: synthetic private state and tokens, an env
// credential, and a transport that scripts only api.openai.com. Every other
// destination fails closed.

import (
	"encoding/json"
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
	"sluice/internal/routepolicy"
)

const (
	officialToolsEnv     = "OFFICIAL_TOOLS_CORE_KEY"
	officialToolsSession = "OFFICIAL_TOOLS_CORE_SESSION"
	officialToolsUser    = "synthetic official tool question"
	officialToolsAnswer  = "synthetic official tool answer"
	officialToolsModel   = "gpt-6.2-sol"
	officialToolsName    = "lookup_weather"
)

type officialToolsSend struct {
	host string
	path string
	body string
}

type officialToolsTransport struct {
	mu       sync.Mutex
	sends    []officialToolsSend
	refusals []string
}

func (t *officialToolsTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "api.openai.com" {
		t.mu.Lock()
		t.refusals = append(t.refusals, "unknown host "+r.URL.Host)
		t.mu.Unlock()
		return nil, io.ErrUnexpectedEOF
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.sends = append(t.sends, officialToolsSend{host: r.URL.Host, path: r.URL.Path, body: string(raw)})
	t.mu.Unlock()
	if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
		t.mu.Lock()
		t.refusals = append(t.refusals, r.Method+" "+r.URL.Path)
		t.mu.Unlock()
		return nil, io.ErrUnexpectedEOF
	}
	payload := `{"id":"resp_official_tools","object":"response","created_at":1,"model":"` + officialToolsModel + `","status":"completed","output":[` +
		`{"type":"message","id":"msg_official_tools","role":"assistant","status":"completed","content":[{"type":"output_text","text":"` + officialToolsAnswer + `","annotations":[]}]}],` +
		`"usage":{"input_tokens":16,"output_tokens":4,"total_tokens":20}}`
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(payload)), Request: r}, nil
}

func (t *officialToolsTransport) snapshot() ([]officialToolsSend, []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]officialToolsSend(nil), t.sends...), append([]string(nil), t.refusals...)
}

func officialToolsDocument() credentials.RouterDocument {
	return credentials.RouterDocument{
		Version: credentials.RouterVersionCurrent,
		Models:  []credentials.RouterModel{{ID: protocolPublicModel, ContextLimit: 1_000_000, OutputLimit: 128_000}},
		Providers: []credentials.RouterProvider{{
			ID: "official", Name: "Synthetic official", Protocol: protocol.OpenAIChat,
			AdditionalProtocols: []protocol.ID{protocol.OpenAIResponses},
			BaseURL:             "https://api.openai.com/v1",
			Auth:                credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: officialToolsEnv},
			Models:              []credentials.RouterProviderModel{{Model: protocolPublicModel, Upstream: officialToolsModel}},
		}},
		Links: []credentials.RouterLink{{
			ID: "build", Models: []string{protocolPublicModel}, Model: protocolPublicModel,
			Route: []routepolicy.Card{{Provider: "official"}}, Attempts: 1,
		}},
		Retired: credentials.RouterRetired{Providers: []string{}},
	}
}

func officialToolsPost(t testing.TB, base, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+protocolDataToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-Id", officialToolsSession)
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

func TestOfficialChatToolsSelectResponsesWithPrivateCarry(t *testing.T) {
	coreTransportMu.Lock()
	previous := http.DefaultTransport
	upstream := &officialToolsTransport{}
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
	t.Setenv(officialToolsEnv, "synthetic-official-tools-key")

	stateDir := filepath.Join(root, "state")
	if err := platform.EnsurePrivateDir(stateDir); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		platform.SecretDataToken:      protocolDataToken,
		platform.SecretControlToken:   protocolControlToken,
		platform.SecretSessionHMACKey: "synthetic-official-tools-hmac-32",
	} {
		if err := platform.WritePrivateFile(filepath.Join(stateDir, name), []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	document := officialToolsDocument()
	if _, err := credentials.WriteRouter(filepath.Join(stateDir, "router.json"), document); err != nil {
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
		doc:          document,
	}
	t.Cleanup(func() {
		f.stop(t)
		http.DefaultTransport = previous
		coreTransportMu.Unlock()
	})
	f.start(t)
	base := "http://" + f.DataAddr

	// A real Chat client request with a function declaration and no explicit
	// effort. The model's own default must stay model-owned.
	request := `{"model":"build","stream":false,"messages":[{"role":"user","content":"` + officialToolsUser + `"}],` +
		`"tools":[{"type":"function","function":{"name":"` + officialToolsName + `","description":"Look up synthetic weather",` +
		`"parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]}`
	status, raw := officialToolsPost(t, base, request)
	requireClientSuccess(t, status, raw)
	view := protocolResponseView(t, protocol.OpenAIChat, raw)
	requireText(t, view.Text, officialToolsAnswer)

	sends, refusals := upstream.snapshot()
	if len(refusals) != 0 {
		t.Fatalf("upstream refusals = %v", refusals)
	}
	if len(sends) != 1 {
		t.Fatalf("official upstream sends = %d, want exactly 1: %+v", len(sends), sends)
	}
	if sends[0].host != "api.openai.com" || sends[0].path != "/v1/responses" {
		t.Fatalf("official send = %s %s, want api.openai.com /v1/responses", sends[0].host, sends[0].path)
	}
	if !strings.Contains(sends[0].body, officialToolsUser) {
		t.Fatalf("official send lost the client input: %s", sends[0].body)
	}

	var sent map[string]json.RawMessage
	if err := json.Unmarshal([]byte(sends[0].body), &sent); err != nil {
		t.Fatalf("official send is not JSON: %v\n%s", err, sends[0].body)
	}
	var model string
	if json.Unmarshal(sent["model"], &model) != nil || model != officialToolsModel {
		t.Fatalf("official send model = %s, want %q", sent["model"], officialToolsModel)
	}
	var include []string
	if json.Unmarshal(sent["include"], &include) != nil || len(include) != 1 || include[0] != "reasoning.encrypted_content" {
		t.Fatalf("official send include = %s, want the private reasoning include", sent["include"])
	}
	if _, exists := sent["reasoning"]; exists {
		t.Fatalf("official send injected a reasoning control: %s", sends[0].body)
	}
	if _, exists := sent["reasoning_effort"]; exists {
		t.Fatalf("official send leaked a Chat effort control: %s", sends[0].body)
	}

	var tools []struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Strict      *bool           `json:"strict"`
		Function    json.RawMessage `json:"function"`
		Parameters  struct {
			Type       string                     `json:"type"`
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(sent["tools"], &tools); err != nil {
		t.Fatalf("official send tools = %s: %v", sent["tools"], err)
	}
	if len(tools) != 1 {
		t.Fatalf("official send tools = %d, want 1: %s", len(tools), sent["tools"])
	}
	tool := tools[0]
	if tool.Type != "function" || tool.Name != officialToolsName || tool.Description != "Look up synthetic weather" {
		t.Fatalf("official send tool = %+v", tool)
	}
	if tool.Function != nil {
		t.Fatalf("official send kept the Chat-nested tool envelope: %s", sent["tools"])
	}
	if tool.Strict == nil || *tool.Strict {
		t.Fatalf("official send tool strict = %v, want explicit false", tool.Strict)
	}
	if tool.Parameters.Type != "object" || len(tool.Parameters.Properties) != 1 || len(tool.Parameters.Required) != 1 || tool.Parameters.Required[0] != "city" {
		t.Fatalf("official send tool schema was not preserved: %s", sent["tools"])
	}
}
