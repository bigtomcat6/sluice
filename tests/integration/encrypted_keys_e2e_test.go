// Encrypted provider keys, end to end through the real binaries.
//
// One isolated disposable container owns a plaintext v6 router document with
// three loopback fake providers in one allocation group. A pre-feature baseline
// at schema 15, the current working-tree binary and, when the pinned commit is
// available, the original schema-14 build are run as child processes with an
// explicit synthetic privacy container. The current startup must seal every
// inline key before its listeners open; the pre-feature build must keep reading
// the plaintext form and must refuse the protected document without changing
// state. The current migration also makes the pre-feature build refuse the
// upgraded store, so its successful run uses the complete pre-current backup.
// Every upstream checks the exact Authorization
// credential, and no test message ever contains a key, token, ciphertext or
// digest.
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/app"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

const (
	// ekSameStateBaselineCommit is the last pre-encryption build at database
	// schema 15. It reads plaintext v6/v7 documents but has no key_enc or
	// key_protection support, so it can open the store only until the current
	// build's schema-16 migration (016) runs; after that only a restored
	// pre-current backup is usable, as the documented rollback requires.
	ekSameStateBaselineCommit = "da11fbc"

	// ekOldPinnedCommit is the original pinned pre-encryption build at schema
	// 14. It is only used by the separate pre-upgrade rollback check because
	// the current build upgrades that database and unprotect does not
	// downgrade it.
	ekOldPinnedCommit = "0293fc00a4b02eb206bf1abb740b309764a4aac7"

	ekModelID       = "ek-model"
	ekEndpointID    = "ek-work"
	ekGroupID       = "ek-pool"
	ekPrompt        = "ek synthetic prompt"
	ekReplySentinel = "EK_UPSTREAM_OK"
	ekSessionPrefix = "ek-session-"
)

var ekProviderOrder = []struct {
	ID  string
	Key string
}{
	{ID: "ek-alpha", Key: "EK_FAKE_PROVIDER_KEY_ALPHA"},
	{ID: "ek-beta", Key: "EK_FAKE_PROVIDER_KEY_BETA"},
	{ID: "ek-gamma", Key: "EK_FAKE_PROVIDER_KEY_GAMMA"},
}

// ekRotatedBeta is a second synthetic credential for the live rotation step.
// It is never a real key and is never printed.
const ekRotatedBeta = "EK_FAKE_PROVIDER_KEY_BETA_ROTATED"

const ekUpstreamBody = `{"choices":[{"index":0,"message":{"role":"assistant","content":"` + ekReplySentinel + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"cached_tokens":0}}`

// ekUpstream is one loopback fake provider with a strict credential check.
type ekUpstream struct {
	server *httptest.Server
	id     string
	mu     sync.Mutex
	key    string
	ok     int
	fail   bool
	bad    string
}

func newEKUpstream(t *testing.T, id, key string) *ekUpstream {
	t.Helper()
	u := &ekUpstream{id: id, key: key}
	u.server = httptest.NewServer(u)
	t.Cleanup(u.server.Close)
	return u
}

func (u *ekUpstream) setKey(key string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.key = key
}

func (u *ekUpstream) failNext() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.fail = true
}

func (u *ekUpstream) succeeded() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.ok
}

func (u *ekUpstream) failure() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.bad
}

func (u *ekUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	wantKey, fail := u.key, u.fail
	u.fail = false
	u.mu.Unlock()
	if r.URL.Path != "/v1/chat/completions" {
		u.mu.Lock()
		u.bad = "path mismatch"
		u.mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+wantKey {
		u.mu.Lock()
		u.bad = "credential mismatch"
		u.mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil || body.Model != ekModelID {
		u.mu.Lock()
		u.bad = "model mismatch"
		u.mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if fail {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"synthetic upstream failure"}}`)
		return
	}
	u.mu.Lock()
	u.ok++
	u.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, ekUpstreamBody)
}

// ekFixture is one isolated disposable container: fake home, explicit config,
// private state with fixed synthetic installation secrets, and one fake
// loopback upstream per provider.
type ekFixture struct {
	root, configPath, stateDir, dataAddr, controlAddr string
	upstreams                                         map[string]*ekUpstream
	dataToken, controlToken                           string
	client                                            *http.Client
}

func ekNewFixture(t *testing.T) *ekFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || os.Chmod(root, 0700) != nil {
		t.Fatal("synthetic container provisioning")
	}
	state := filepath.Join(root, "state")
	if err := platform.EnsurePrivateDir(state); err != nil {
		t.Fatal("synthetic state provisioning")
	}
	for name, value := range map[string]string{
		platform.SecretDataToken:      t16DataToken,
		platform.SecretControlToken:   t16ControlToken,
		platform.SecretSessionHMACKey: t16HMACKey,
	} {
		if err := platform.WritePrivateFile(filepath.Join(state, name), []byte(value)); err != nil {
			t.Fatal("synthetic secret provisioning")
		}
	}
	port := func() string {
		return reserveLoopbackAddrs(t, 1)[0]
	}
	f := &ekFixture{
		root:         root,
		configPath:   filepath.Join(root, "config.toml"),
		stateDir:     state,
		dataAddr:     port(),
		controlAddr:  port(),
		upstreams:    map[string]*ekUpstream{},
		dataToken:    t16DataToken,
		controlToken: t16ControlToken,
	}
	cfg := fmt.Sprintf("schema_version = 4\n\n[server]\ndata_addr = %q\ncontrol_addr = %q\n", f.dataAddr, f.controlAddr)
	if err := os.WriteFile(f.configPath, []byte(cfg), 0600); err != nil {
		t.Fatal("synthetic config provisioning")
	}
	doc := credentials.EmptyRouter()
	doc.Models = []credentials.RouterModel{{ID: ekModelID, ContextLimit: 128000, OutputLimit: 8192}}
	members := make([]routepolicy.Card, 0, len(ekProviderOrder))
	for _, entry := range ekProviderOrder {
		upstream := newEKUpstream(t, entry.ID, entry.Key)
		f.upstreams[entry.ID] = upstream
		doc.Providers = append(doc.Providers, credentials.RouterProvider{
			ID:       entry.ID,
			Name:     entry.ID,
			BaseURL:  upstream.server.URL + "/v1",
			Protocol: protocol.OpenAIChat,
			Auth:     credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: entry.Key},
			Models:   []credentials.RouterProviderModel{{Model: ekModelID}},
		})
		members = append(members, routepolicy.Card{Provider: entry.ID})
	}
	doc.Groups = []routepolicy.Group{{
		ID: ekGroupID, Name: "EK pool", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: members,
	}}
	doc.Links = []credentials.RouterLink{{
		ID: ekEndpointID, Models: []string{ekModelID}, Model: ekModelID, Attempts: 2,
		Route: []routepolicy.Card{{Group: ekGroupID}},
	}}
	if _, err := credentials.WriteRouter(filepath.Join(state, "router.json"), doc); err != nil {
		t.Fatal("synthetic router provisioning")
	}
	f.client = &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: waitBudget(10 * time.Second)}
	t.Cleanup(f.client.CloseIdleConnections)
	return f
}

func (f *ekFixture) routerBytes(t testing.TB) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.stateDir, "router.json"))
	if err != nil {
		t.Fatal("router document unavailable")
	}
	return raw
}

func (f *ekFixture) credentialKey(t testing.TB) []byte {
	t.Helper()
	raw, err := platform.ReadPrivateFile(filepath.Join(f.stateDir, credentials.CredentialKeyFileName), 32)
	if err != nil {
		t.Fatal("credential key unavailable")
	}
	return raw
}

func (f *ekFixture) credentialKeyPresent() bool {
	_, err := os.Lstat(filepath.Join(f.stateDir, credentials.CredentialKeyFileName))
	return err == nil
}

// ekEnv is the complete child environment: a fake home inside the disposable
// container, the explicit test-instance paths, and the wrapper's container.
func ekEnv(f *ekFixture) []string {
	drop := map[string]bool{
		"HOME": true, "USERPROFILE": true, "APPDATA": true, "LOCALAPPDATA": true,
		"XDG_DATA_HOME": true, "XDG_CONFIG_HOME": true, "XDG_STATE_HOME": true,
		"ROUTER_TEST_INSTANCE": true, "STRICT_LOOP_CONTAINER": true,
		"ROUTER_EK_CURRENT_BINARY": true, "ROUTER_EK_BASELINE_BINARY": true,
		"ROUTER_EK_OLD_BINARY": true,
	}
	env := make([]string, 0, len(os.Environ())+10)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !drop[name] {
			env = append(env, entry)
		}
	}
	return append(env,
		"HOME="+f.root,
		"USERPROFILE="+f.root,
		"APPDATA="+filepath.Join(f.root, "appdata"),
		"LOCALAPPDATA="+filepath.Join(f.root, "localappdata"),
		"XDG_DATA_HOME="+filepath.Join(f.root, "data-home"),
		"XDG_CONFIG_HOME="+filepath.Join(f.root, "config-home"),
		"XDG_STATE_HOME="+filepath.Join(f.root, "state-home"),
		"ROUTER_TEST_INSTANCE=1",
		"STRICT_LOOP_CONTAINER="+f.root,
	)
}

func ekCLI(t *testing.T, f *ekFixture, binary string, args ...string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(45*time.Second))
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, append([]string{"--config", f.configPath, "--state-dir", f.stateDir}, args...)...)
	cmd.Env = ekEnv(f)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil && cmd.ProcessState == nil {
		return -1, "", ""
	}
	return cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()
}

// ekServer is one real serve child. It is always joined or killed by cleanup.
type ekServer struct {
	cmd     *exec.Cmd
	stdout  *syncBuffer
	stderr  *syncBuffer
	done    chan struct{}
	exitErr error
	exited  bool
}

func ekStartServe(t *testing.T, f *ekFixture, binary string) *ekServer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, binary, "--config", f.configPath, "--state-dir", f.stateDir, "serve")
	cmd.Env = ekEnv(f)
	stdout, stderr := &syncBuffer{}, &syncBuffer{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal("Core start failed")
	}
	s := &ekServer{cmd: cmd, stdout: stdout, stderr: stderr, done: make(chan struct{})}
	go func() {
		s.exitErr = cmd.Wait()
		close(s.done)
	}()
	t.Cleanup(func() {
		cancel()
		if !s.isExited() {
			_ = cmd.Process.Kill()
			<-s.done
		}
	})
	deadline := time.Now().Add(waitBudget(25 * time.Second))
	for time.Now().Before(deadline) {
		if strings.Contains(stdout.String(), "router serving data=") {
			return s
		}
		select {
		case <-s.done:
			t.Fatal("Core exited before readiness")
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("Core readiness timeout")
	return nil
}

func (s *ekServer) isExited() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *ekServer) waitExit(t *testing.T) int {
	t.Helper()
	select {
	case <-s.done:
		s.exited = true
		return s.cmd.ProcessState.ExitCode()
	case <-time.After(waitBudget(45 * time.Second)):
		_ = s.cmd.Process.Kill()
		<-s.done
		t.Fatal("Core did not stop")
		return -1
	}
}

func (s *ekServer) stop(t *testing.T, f *ekFixture, binary string) {
	t.Helper()
	code, _, _ := ekCLI(t, f, binary, "stop")
	if code != app.ExitSuccess {
		_ = s.cmd.Process.Kill()
		<-s.done
		t.Fatalf("Core stop command failed with exit=%d", code)
	}
	if code := s.waitExit(t); code != app.ExitSuccess {
		t.Fatalf("Core shutdown exit=%d", code)
	}
	ekAssertNoProtectedMaterial(t, s.stdout.String()+s.stderr.String())
}

func ekSecretValues() []string {
	values := []string{
		t16DataToken, t16ControlToken, t16HMACKey,
		ekRotatedBeta,
	}
	for _, entry := range ekProviderOrder {
		values = append(values, entry.Key)
	}
	return values
}

// ekAssertNoSecrets rejects any credential value in a child's output without
// ever echoing the output.
func ekAssertNoSecrets(t *testing.T, output string) {
	t.Helper()
	for _, value := range ekSecretValues() {
		if value != "" && strings.Contains(output, value) {
			t.Fatal("child output contained a credential")
		}
	}
}

// ekAssertNoProtectedMaterial additionally rejects state spelling that only a
// core or key command could leak. It is not used for the deliberate baseline
// config-check path assertion, which must name the rejected field.
func ekAssertNoProtectedMaterial(t *testing.T, output string) {
	t.Helper()
	ekAssertNoSecrets(t, output)
	for _, value := range []string{
		`"key_enc"`, `"key_protection"`, "credential-key", ".router-key-stage.tmp", "v1:",
	} {
		if strings.Contains(output, value) {
			t.Fatal("child output contained protected key material")
		}
	}
}

// ekErrorCode extracts only a machine-readable error code with the exact
// lowercase spelling used by the data plane. It never returns a message or any
// other response content, so a diagnostic cannot print credential material.
func ekErrorCode(raw []byte) string {
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return ""
	}
	code := envelope.Error.Code
	if len(code) < 1 || len(code) > 64 || code[0] < 'a' || code[0] > 'z' {
		return ""
	}
	for _, r := range code {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return ""
		}
	}
	return code
}

func ekDispatch(t *testing.T, f *ekFixture, session string) {
	t.Helper()
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]}`, ekEndpointID, ekPrompt)
	req, err := http.NewRequest(http.MethodPost, "http://"+f.dataAddr+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal("data request construction failed")
	}
	req.Header.Set("Authorization", "Bearer "+f.dataToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-ID", session)
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal("data request failed")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte(ekReplySentinel)) {
		detail := ""
		if code := ekErrorCode(raw); code != "" {
			detail = " error=" + code
		}
		for id, upstream := range f.upstreams {
			if failure := upstream.failure(); failure != "" {
				detail += fmt.Sprintf(" upstream_%s=%s", id, failure)
			}
		}
		t.Fatalf("data request status=%d%s", resp.StatusCode, detail)
	}
	for id, upstream := range f.upstreams {
		if failure := upstream.failure(); failure != "" {
			t.Fatalf("upstream %s rejected the request: %s", id, failure)
		}
	}
}

func ekAssertHits(t *testing.T, f *ekFixture, want map[string]int, message string) {
	t.Helper()
	for id, upstream := range f.upstreams {
		if got := upstream.succeeded(); got != want[id] {
			t.Fatalf("%s: provider %s successful sends=%d want=%d", message, id, got, want[id])
		}
	}
}

func (f *ekFixture) control(t *testing.T, method, path string, body []byte) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://"+f.controlAddr+path, reader)
	if err != nil {
		t.Fatal("control request construction failed")
	}
	req.Header.Set("Authorization", "Bearer "+f.controlToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal("control request failed")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		t.Fatal("control response read failed")
	}
	return resp.StatusCode, raw
}

func ekGetConfig(t *testing.T, f *ekFixture) control.ConfigDocument {
	t.Helper()
	status, raw := f.control(t, http.MethodGet, "/api/v3/config", nil)
	var doc control.ConfigDocument
	if status != http.StatusOK || json.Unmarshal(raw, &doc) != nil {
		t.Fatalf("control config GET status=%d", status)
	}
	return doc
}

// ekPutBody rebuilds the whole published document. Providers not named in
// rotate keep their existing credential; only rotate entries carry plaintext.
func ekPutBody(t *testing.T, f *ekFixture, rotate map[string]string, mutate func(*control.ConfigDocument)) []byte {
	t.Helper()
	doc := ekGetConfig(t, f)
	if mutate != nil {
		mutate(&doc)
	}
	models := make([]credentials.RouterModel, 0, len(doc.Models))
	for _, m := range doc.Models {
		models = append(models, credentials.RouterModel{
			ID: m.ID, Name: m.Name, ContextLimit: m.ContextLimit, OutputLimit: m.OutputLimit,
			Thinking: m.Thinking, Capabilities: m.Capabilities,
		})
	}
	providers := make([]credentials.RouterProvider, 0, len(doc.Providers))
	for _, p := range doc.Providers {
		auth := credentials.RouterAuth{Type: "keep"}
		if key, ok := rotate[p.ID]; ok {
			auth = credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: key}
		}
		ttl := p.CacheTTLSeconds
		rows := make([]credentials.RouterProviderModel, 0, len(p.Models))
		for _, m := range p.Models {
			rows = append(rows, credentials.RouterProviderModel{
				Model: m.Model, Upstream: m.Upstream, Limits: m.Limits,
				Spec: m.Spec, DeclaredCapabilities: m.DeclaredCapabilities,
			})
		}
		var amd *int
		if p.AmdDailyPtsLimit != 0 {
			value := p.AmdDailyPtsLimit
			amd = &value
		}
		providers = append(providers, credentials.RouterProvider{
			ID: p.ID, Name: p.Name, Preset: p.Preset, BaseURL: p.BaseURL, CacheTTLSeconds: &ttl,
			Protocol: p.Protocol, Auth: auth, Models: rows, Limits: p.Limits,
			OpenRouterQuantizations: p.OpenRouterQuantizations, AmdDailyPtsLimit: amd,
			ThinkingStyle: p.ThinkingStyle,
		})
	}
	schedules := append([]routepolicy.Schedule{}, doc.Schedules...)
	groups := append([]routepolicy.Group{}, doc.Groups...)
	links := append([]credentials.RouterLink(nil), doc.Links...)
	maxConcurrent := doc.MaxConcurrentRequests
	body, err := json.Marshal(control.ConfigUpdate{
		RouterVersion: doc.RouterVersion, BaseRevision: doc.Revision, Models: models, Providers: providers,
		Links: links, Schedules: &schedules, Groups: &groups, MaxConcurrentRequests: &maxConcurrent,
	})
	if err != nil {
		t.Fatal("control config body construction failed")
	}
	return body
}

func ekPut(t *testing.T, f *ekFixture, rotate map[string]string, mutate func(*control.ConfigDocument)) {
	t.Helper()
	body := ekPutBody(t, f, rotate, mutate)
	status, _ := f.control(t, http.MethodPut, "/api/v3/config", body)
	if status != http.StatusOK {
		t.Fatalf("control config PUT status=%d", status)
	}
}

// ekProtectedView parses only the protected spelling. The plaintext key field
// must be absent, every API auth must carry one token, and the root marker must
// be present.
func ekProtectedView(t *testing.T, raw []byte) (map[string]string, string) {
	t.Helper()
	var doc struct {
		KeyProtection *struct {
			Mode string `json:"mode"`
			Seal string `json:"seal"`
		} `json:"key_protection"`
		Providers []struct {
			ID   string `json:"id"`
			Auth struct {
				Type   string  `json:"type"`
				Key    *string `json:"key"`
				KeyEnc string  `json:"key_enc"`
			} `json:"auth"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc.KeyProtection == nil {
		t.Fatal("protected router marker missing")
	}
	if doc.KeyProtection.Mode != "aes-256-gcm-v1" || doc.KeyProtection.Seal == "" {
		t.Fatal("protected router marker invalid")
	}
	tokens := map[string]string{}
	for _, p := range doc.Providers {
		if p.Auth.Type != credentials.AuthTypeAPI || p.Auth.Key != nil || p.Auth.KeyEnc == "" {
			t.Fatalf("provider %s is not sealed", p.ID)
		}
		tokens[p.ID] = p.Auth.KeyEnc
	}
	return tokens, doc.KeyProtection.Seal
}

func ekTokensEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for id, token := range a {
		if b[id] != token {
			return false
		}
	}
	return true
}

func ekAssertPlaintext(t *testing.T, raw []byte, want map[string]string) {
	t.Helper()
	var doc struct {
		KeyProtection json.RawMessage `json:"key_protection"`
		Providers     []struct {
			ID   string `json:"id"`
			Auth struct {
				Key    string          `json:"key"`
				KeyEnc json.RawMessage `json:"key_enc"`
			} `json:"auth"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc.KeyProtection != nil {
		t.Fatal("unprotected router still carries key protection")
	}
	got := map[string]string{}
	for _, p := range doc.Providers {
		if p.Auth.KeyEnc != nil {
			t.Fatalf("provider %s still carries ciphertext", p.ID)
		}
		got[p.ID] = p.Auth.Key
	}
	if !maps.Equal(got, want) {
		t.Fatal("unprotected credentials do not match")
	}
}

// ekBuild builds one wrapper from the given source root. The wrapper is the
// normal application plus the explicitly provisioned synthetic container.
func ekBuild(t *testing.T, source, output string) {
	t.Helper()
	cmd := exec.Command("go", "build", "-trimpath", "-o", output, "./tests/integration/strict_loop/routerwrapper")
	cmd.Dir = source
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture binary build failed: %v\n%s", err, out)
	}
}

// ekSourceAtCommit extracts the exact committed tree through git archive. It
// uses the local object store and never fetches.
func ekSourceAtCommit(t *testing.T, repo, commit string) string {
	t.Helper()
	source := filepath.Join(t.TempDir(), "source")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal("baseline source provisioning")
	}
	archive := exec.Command("git", "-C", repo, "archive", "--format=tar", commit)
	payload, err := archive.Output()
	if err != nil {
		t.Fatal("baseline archive unavailable")
	}
	tar := exec.Command("tar", "-x", "-C", source)
	tar.Stdin = bytes.NewReader(payload)
	if out, err := tar.CombinedOutput(); err != nil {
		t.Fatalf("baseline extract failed: %v\n%s", err, out)
	}
	return source
}

func ekCommitAvailable(t *testing.T, repo, commit string) bool {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "cat-file", "-t", commit).Output()
	return err == nil && strings.TrimSpace(string(out)) == "commit"
}

// ekBinaries are the three real child binaries the lifecycle uses. The pinned
// schema-14 build is optional: a source tree without that old object skips only
// the separate pre-upgrade rollback check.
type ekBinaries struct {
	current, baseline, old string
}

// ekFixtureBinaries resolves the child binaries. The default path builds them
// from this repository's working tree and from local committed baseline trees.
// A disposable guest without Go, Git or history may instead supply prebuilt
// fixtures through the environment variables; the assertions and transitions
// are identical either way.
func ekFixtureBinaries(t *testing.T) ekBinaries {
	t.Helper()
	current := os.Getenv("ROUTER_EK_CURRENT_BINARY")
	baseline := os.Getenv("ROUTER_EK_BASELINE_BINARY")
	old := os.Getenv("ROUTER_EK_OLD_BINARY")
	if current != "" || baseline != "" || old != "" {
		if current == "" || baseline == "" {
			t.Fatal("prebuilt fixtures require the current and same-state baseline binary variables")
		}
		for _, path := range []string{current, baseline, old} {
			if path == "" {
				continue
			}
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
				t.Fatal("prebuilt fixture is not an executable regular file")
			}
		}
		return ekBinaries{current: current, baseline: baseline, old: old}
	}
	repo := t26RepoRoot(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("NOT_RUN: git unavailable")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("NOT_RUN: Go toolchain unavailable")
	}
	if !ekCommitAvailable(t, repo, ekSameStateBaselineCommit) {
		t.Skip("NOT_RUN: same-state baseline commit unavailable")
	}
	binDir := t.TempDir()
	built := ekBinaries{
		current:  filepath.Join(binDir, "router-current"),
		baseline: filepath.Join(binDir, "router-baseline"),
	}
	ekBuild(t, repo, built.current)
	ekBuild(t, ekSourceAtCommit(t, repo, ekSameStateBaselineCommit), built.baseline)
	if ekCommitAvailable(t, repo, ekOldPinnedCommit) {
		built.old = filepath.Join(binDir, "router-old")
		ekBuild(t, ekSourceAtCommit(t, repo, ekOldPinnedCommit), built.old)
	}
	return built
}

func ekStateEntryNames(t testing.TB, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal("state inspection failed")
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func ekSameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ekAssertCredentialKeyPresent checks only the private key file's shape. The
// key bytes are never printed or compared across fixtures.
func ekAssertCredentialKeyPresent(t testing.TB, f *ekFixture) {
	t.Helper()
	key := f.credentialKey(t)
	if len(key) != 32 {
		t.Fatal("credential key size is not 32 bytes")
	}
	info, err := os.Stat(filepath.Join(f.stateDir, credentials.CredentialKeyFileName))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("credential key is not private")
	}
}

// ekAssertAutoProtected checks the exact protected spelling on disk. The
// control API never exposes key_enc, so the document itself is the only proof
// that automatic protection happened before the first request.
func ekAssertAutoProtected(t *testing.T, f *ekFixture) (map[string]string, string) {
	t.Helper()
	raw := f.routerBytes(t)
	tokens, seal := ekProtectedView(t, raw)
	ekAssertNoSecrets(t, string(raw))
	for _, entry := range ekProviderOrder {
		if bytes.Contains(raw, []byte(entry.Key)) {
			t.Fatal("protected router still contains a plaintext provider key")
		}
	}
	ekAssertCredentialKeyPresent(t, f)
	return tokens, seal
}

// ekCopyPrivateTree reproduces a stopped synthetic container's state exactly:
// private directories and the same file modes, after the owner has stopped.
func ekCopyPrivateTree(t testing.TB, src, dst string) {
	t.Helper()
	if err := platform.EnsurePrivateDir(dst); err != nil {
		t.Fatal("backup state provisioning")
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal("backup source unavailable")
	}
	for _, entry := range entries {
		source := filepath.Join(src, entry.Name())
		target := filepath.Join(dst, entry.Name())
		info, err := os.Lstat(source)
		if err != nil {
			t.Fatal("backup source inspection failed")
		}
		if info.IsDir() {
			ekCopyPrivateTree(t, source, target)
			continue
		}
		if !info.Mode().IsRegular() {
			t.Fatal("backup source is not a regular file")
		}
		raw, err := os.ReadFile(source)
		if err != nil {
			t.Fatal("backup source read failed")
		}
		if err := os.WriteFile(target, raw, info.Mode().Perm()); err != nil {
			t.Fatal("backup destination write failed")
		}
	}
}

// ekCloneFixture makes a fresh container from a stopped fixture's config and
// state directory. The clone keeps the same addresses and shares the fake
// upstreams; only one clone is served at a time.
func ekCloneFixture(t *testing.T, src *ekFixture) *ekFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || os.Chmod(root, 0700) != nil {
		t.Fatal("backup container provisioning")
	}
	state := filepath.Join(root, "state")
	ekCopyPrivateTree(t, src.stateDir, state)
	config := filepath.Join(root, "config.toml")
	raw, err := os.ReadFile(src.configPath)
	if err != nil {
		t.Fatal("backup config unavailable")
	}
	if err := os.WriteFile(config, raw, 0600); err != nil {
		t.Fatal("backup config provisioning")
	}
	return &ekFixture{
		root: root, configPath: config, stateDir: state,
		dataAddr: src.dataAddr, controlAddr: src.controlAddr,
		upstreams: src.upstreams, dataToken: src.dataToken, controlToken: src.controlToken,
		client: src.client,
	}
}

func TestEncryptedProviderKeysRealBinaryLifecycle(t *testing.T) {
	binaries := ekFixtureBinaries(t)
	t.Run("same-state automatic protection", func(t *testing.T) {
		ekSameStateLifecycle(t, binaries)
	})
	t.Run("old schema-14 rollback", func(t *testing.T) {
		if binaries.old == "" {
			t.Skip("NOT_RUN: pinned schema-14 baseline binary unavailable")
		}
		ekOldSchemaRollback(t, binaries)
	})
}

func ekSameStateLifecycle(t *testing.T, binaries ekBinaries) {
	f := ekNewFixture(t)
	plaintext := f.routerBytes(t)

	// 1. The pre-feature baseline starts and stops on the plaintext document
	// without rewriting it or creating protected state. It creates the schema-15
	// store that the current build migrates past; only the complete backup
	// retained above stays readable by this schema-15 build after that.
	baseline := ekStartServe(t, f, binaries.baseline)
	ekDispatch(t, f, ekSessionPrefix+"baseline-plain")
	baseline.stop(t, f, binaries.baseline)
	if !bytes.Equal(f.routerBytes(t), plaintext) {
		t.Fatal("baseline startup rewrote the plaintext router document")
	}
	if f.credentialKeyPresent() {
		t.Fatal("baseline startup created protected key state")
	}

	// The pre-current complete backup is the documented manual-rollback source:
	// once the current build migrates this store past schema 15, the baseline
	// can only run against the schema it shipped.
	preCurrent := ekCloneFixture(t, f)

	// 2. Current startup seals every inline key before any listener admits a
	// request. Assert the document on disk after readiness and before the first
	// dispatch; the control API does not expose key_enc.
	current := ekStartServe(t, f, binaries.current)
	tokens, seal := ekAssertAutoProtected(t, f)
	ekDispatch(t, f, ekSessionPrefix+"protected-a")
	ekAssertHits(t, f, map[string]int{"ek-alpha": 2, "ek-beta": 0, "ek-gamma": 0}, "initial group dispatch")

	// 3. Keep and unrelated saves preserve every ciphertext byte exactly.
	ekPut(t, f, nil, nil)
	ekPut(t, f, nil, func(doc *control.ConfigDocument) {
		doc.Models[0].Name = "ek-model-renamed"
		doc.Providers[0].Name = "ek-alpha-renamed"
	})
	if after, afterSeal := ekProtectedView(t, f.routerBytes(t)); !ekTokensEqual(tokens, after) || afterSeal != seal {
		t.Fatal("unrelated save changed existing ciphertext")
	}
	// An explicit same-plaintext replacement is a key keep as well; only a
	// changed key may consume a fresh nonce.
	same := map[string]string{}
	for _, entry := range ekProviderOrder {
		same[entry.ID] = entry.Key
	}
	ekPut(t, f, same, nil)
	if after, afterSeal := ekProtectedView(t, f.routerBytes(t)); !ekTokensEqual(tokens, after) || afterSeal != seal {
		t.Fatal("same-key replace changed existing ciphertext")
	}

	// 4. A live key rotation is sealed and used by the group's fallback member.
	ekPut(t, f, map[string]string{"ek-beta": ekRotatedBeta}, nil)
	rotated, rotatedSeal := ekProtectedView(t, f.routerBytes(t))
	if rotatedSeal != seal || rotated["ek-beta"] == tokens["ek-beta"] {
		t.Fatal("live rotation did not seal a fresh ciphertext")
	}
	if rotated["ek-alpha"] != tokens["ek-alpha"] || rotated["ek-gamma"] != tokens["ek-gamma"] {
		t.Fatal("live rotation changed an unrelated ciphertext")
	}
	f.upstreams["ek-beta"].setKey(ekRotatedBeta)

	f.upstreams["ek-alpha"].failNext()
	ekDispatch(t, f, ekSessionPrefix+"protected-fallback")
	ekAssertHits(t, f, map[string]int{"ek-alpha": 2, "ek-beta": 1, "ek-gamma": 0}, "protected group fallback")
	current.stop(t, f, binaries.current)

	// 5. The rotated ciphertext survives restart and still decrypts.
	current = ekStartServe(t, f, binaries.current)
	if after, afterSeal := ekProtectedView(t, f.routerBytes(t)); !ekTokensEqual(rotated, after) || afterSeal != seal {
		t.Fatal("protected restart changed rotated ciphertext")
	}
	f.upstreams["ek-alpha"].failNext()
	ekDispatch(t, f, ekSessionPrefix+"protected-restart")
	ekAssertHits(t, f, map[string]int{"ek-alpha": 2, "ek-beta": 2, "ek-gamma": 0}, "protected restart dispatch")
	current.stop(t, f, binaries.current)

	// 6. The pre-feature baseline must refuse the actual protected document
	// without changing the document, credential key, database or state entries.
	routerBefore := f.routerBytes(t)
	credentialBefore := f.credentialKey(t)
	dbBefore := t26DatabaseSnapshot(t, f.stateDir)
	entriesBefore := ekStateEntryNames(t, f.stateDir)
	code, _, stderr := ekCLI(t, f, binaries.baseline, "serve")
	if code != app.ExitInput {
		t.Fatalf("baseline protected serve exit=%d", code)
	}
	ekAssertNoProtectedMaterial(t, stderr)
	if !bytes.Equal(f.routerBytes(t), routerBefore) || !bytes.Equal(f.credentialKey(t), credentialBefore) {
		t.Fatal("baseline refusal changed protected state")
	}
	t26AssertDatabase(t, dbBefore, f.stateDir)
	if !ekSameStrings(ekStateEntryNames(t, f.stateDir), entriesBefore) {
		t.Fatal("baseline refusal changed the state directory")
	}

	// 7. Offline unprotect restores plaintext and retains the private key. The
	// current build migrated the store to the schema that owns quota sampling, so
	// the schema-15 baseline must refuse that store without downgrading it; the
	// documented manual rollback runs the unprotected document on the complete
	// pre-current backup instead.
	code, stdout, stderr := ekCLI(t, f, binaries.current, "keys", "unprotect", "--confirm")
	if code != app.ExitSuccess || stdout != "provider keys unprotected\n" {
		t.Fatalf("keys unprotect exit=%d", code)
	}
	ekAssertNoProtectedMaterial(t, stdout+stderr)
	unprotected := f.routerBytes(t)
	ekAssertPlaintext(t, unprotected, map[string]string{
		"ek-alpha": "EK_FAKE_PROVIDER_KEY_ALPHA",
		"ek-beta":  ekRotatedBeta,
		"ek-gamma": "EK_FAKE_PROVIDER_KEY_GAMMA",
	})
	if !f.credentialKeyPresent() {
		t.Fatal("unprotect removed the retained credential key")
	}
	if strings.Contains(string(unprotected), `"key_enc"`) || strings.Contains(string(unprotected), `"key_protection"`) {
		t.Fatal("unprotected router still carries protected metadata")
	}

	// The pre-feature build cannot open the migrated store; refusal must leave
	// the document, retained key, database and state entries byte-identical.
	routerBefore = f.routerBytes(t)
	credentialBefore = f.credentialKey(t)
	dbBefore = t26DatabaseSnapshot(t, f.stateDir)
	entriesBefore = ekStateEntryNames(t, f.stateDir)
	code, _, stderr = ekCLI(t, f, binaries.baseline, "serve")
	if code != app.ExitUnavailable {
		t.Fatalf("baseline migrated serve exit=%d", code)
	}
	ekAssertNoProtectedMaterial(t, stderr)
	if !bytes.Equal(f.routerBytes(t), routerBefore) || !bytes.Equal(f.credentialKey(t), credentialBefore) {
		t.Fatal("baseline migrated refusal changed protected state")
	}
	t26AssertDatabase(t, dbBefore, f.stateDir)
	if !ekSameStrings(ekStateEntryNames(t, f.stateDir), entriesBefore) {
		t.Fatal("baseline migrated refusal changed the state directory")
	}

	// A full restore of the complete backup starts the pre-feature build on the
	// exact unprotected document the current build wrote.
	if err := os.WriteFile(filepath.Join(preCurrent.stateDir, "router.json"), unprotected, 0600); err != nil {
		t.Fatal("restored router provisioning failed")
	}
	baseline = ekStartServe(t, preCurrent, binaries.baseline)
	f.upstreams["ek-alpha"].failNext()
	ekDispatch(t, preCurrent, ekSessionPrefix+"baseline-unprotected")
	ekAssertHits(t, preCurrent, map[string]int{"ek-alpha": 2, "ek-beta": 3, "ek-gamma": 0}, "baseline unprotected dispatch")
	baseline.stop(t, preCurrent, binaries.baseline)
	if !bytes.Equal(preCurrent.routerBytes(t), unprotected) {
		t.Fatal("baseline startup rewrote the unprotected router document")
	}
	if _, err := os.Lstat(filepath.Join(f.stateDir, ".router-key-stage.tmp")); err == nil {
		t.Fatal("key stage was not cleaned up")
	}
}

func ekOldSchemaRollback(t *testing.T, binaries ekBinaries) {
	f := ekNewFixture(t)
	plaintext := f.routerBytes(t)

	// 1. The pinned schema-14 build creates its own store and accepts the
	// plaintext document. This stopped state is the full pre-upgrade backup a
	// manual rollback restores.
	old := ekStartServe(t, f, binaries.old)
	ekDispatch(t, f, ekSessionPrefix+"old-plain")
	old.stop(t, f, binaries.old)
	if !bytes.Equal(f.routerBytes(t), plaintext) {
		t.Fatal("pinned baseline startup rewrote the plaintext router document")
	}
	if f.credentialKeyPresent() {
		t.Fatal("pinned baseline startup created protected key state")
	}
	backup := ekCloneFixture(t, f)

	// 2. The current build upgrades that copy to the current schema and seals
	// the document before the first request.
	current := ekStartServe(t, f, binaries.current)
	ekAssertAutoProtected(t, f)
	ekDispatch(t, f, ekSessionPrefix+"old-upgraded")
	current.stop(t, f, binaries.current)

	// 3. Put the actual protected document and its master key into a copy of
	// the pre-upgrade schema-14 state. The pinned build must refuse it before
	// opening the store or modifying any protected file.
	protected := f.routerBytes(t)
	reject := ekCloneFixture(t, backup)
	if err := os.WriteFile(filepath.Join(reject.stateDir, "router.json"), protected, 0600); err != nil {
		t.Fatal("protected router provisioning failed")
	}
	if err := platform.WritePrivateFile(filepath.Join(reject.stateDir, credentials.CredentialKeyFileName), f.credentialKey(t)); err != nil {
		t.Fatal("credential key provisioning failed")
	}
	routerBefore := reject.routerBytes(t)
	credentialBefore := reject.credentialKey(t)
	dbBefore := t26DatabaseSnapshot(t, reject.stateDir)
	entriesBefore := ekStateEntryNames(t, reject.stateDir)
	code, _, stderr := ekCLI(t, reject, binaries.old, "serve")
	if code != app.ExitInput {
		t.Fatalf("pinned baseline protected serve exit=%d", code)
	}
	ekAssertNoProtectedMaterial(t, stderr)
	if !bytes.Equal(reject.routerBytes(t), routerBefore) || !bytes.Equal(reject.credentialKey(t), credentialBefore) {
		t.Fatal("pinned baseline refusal changed protected state")
	}
	t26AssertDatabase(t, dbBefore, reject.stateDir)
	if !ekSameStrings(ekStateEntryNames(t, reject.stateDir), entriesBefore) {
		t.Fatal("pinned baseline refusal changed the state directory")
	}

	// 4. A full restore of the pre-upgrade backup starts under the pinned build.
	restore := ekCloneFixture(t, backup)
	old = ekStartServe(t, restore, binaries.old)
	f.upstreams["ek-alpha"].failNext()
	ekDispatch(t, restore, ekSessionPrefix+"old-restored")
	ekAssertHits(t, restore, map[string]int{"ek-alpha": 2, "ek-beta": 1, "ek-gamma": 0}, "pinned baseline restored dispatch")
	old.stop(t, restore, binaries.old)
	if !bytes.Equal(restore.routerBytes(t), plaintext) {
		t.Fatal("pinned baseline rewrote the restored plaintext router document")
	}
}
