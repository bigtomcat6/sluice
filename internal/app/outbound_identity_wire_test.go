package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/catalog/thinking"
	"sluice/internal/config"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/managedselection"
	"sluice/internal/mistralkey"
	"sluice/internal/outbound/outboundtest"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/strictselection"
)

// TestOutboundIdentityDispatchWire captures the real vendor request made by
// each dispatch edge on synthetic loopback. It starts from the authenticated
// data edge, uses the production preparation/transport path (including a real
// HTTP server), and asserts the local session, RPC identity and forwarding
// metadata never reach the vendor wire.
//
// Every assertion reads the request at the real httptest receiver, after the
// production transport has serialized it into HTTP. A header added between the
// dispatch request and the socket therefore cannot evade acceptance, as it
// would if the test inspected the http.Request handed to the transport.
//
// The table deliberately covers the same-protocol Chat path and the converted
// Responses-to-Chat path for legacy, managed and strict dispatch. Legacy also
// performs a real failure-triggered failover; managed and strict prove their
// one-send terminal behavior for an upstream rejection. The Mistral case uses
// the canonical Mistral Chat base with a fake local whoami so the approved
// legacy #4 attribution is observed at the vendor receiver only for a verified
// Vibe key, while the test transport redirects the actual HTTP request to
// loopback.
func TestOutboundIdentityDispatchWire(t *testing.T) {
	// The package shares one process-wide migrated fixture seed. Build it before
	// the subtest-scoped short TMPDIR is installed so its cleanup cannot remove
	// the seed while later cases still copy it.
	if _, err := fixtureSeed(); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		run  func(t *testing.T)
	}{
		{"legacy/chat-to-chat/initial-and-failover", func(t *testing.T) { wireRunLegacy(t, false) }},
		{"legacy/responses-to-chat/initial-and-failover", func(t *testing.T) { wireRunLegacy(t, true) }},
		{"legacy/mistral-vibe", func(t *testing.T) { wireRunMistral(t) }},
		{"managed/chat-to-chat/initial-and-rejection", func(t *testing.T) { wireRunManaged(t, false, true) }},
		{"managed/responses-to-chat/initial", func(t *testing.T) { wireRunManaged(t, true, false) }},
		{"strict/chat-to-chat/initial-and-rejection", func(t *testing.T) { wireRunStrict(t, false, true) }},
		{"strict/responses-to-chat/initial", func(t *testing.T) { wireRunStrict(t, true, false) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wireIsolate(t)
			tc.run(t)
		})
	}
}

const (
	wireDataHost  = "127.0.0.1:8787"
	wireUserAgent = "http-client/1.0"
	wireStaticA   = "wire-static-a"
	wireStaticB   = "wire-static-b"
)

// wireProtocolHeaders is the complete positive allowlist a converted Chat
// request may carry at the synthetic loopback receiver. Accept-Encoding and
// Content-Length are serialized by the HTTP transport itself; everything else
// is built by target preparation. A configured or first-hop header outside
// this set is a failure, so the assertion does not rely on a list of
// known-bad prefixes.
var wireProtocolHeaders = []string{"Accept", "Accept-Encoding", "Authorization", "Content-Length", "Content-Type", "User-Agent"}

// wireRecorder records every vendor attempt received by any synthetic loopback
// vendor, in one ordered stream, and labels which vendor received it. A shared
// recorder preserves the exact cross-vendor attempt order, including a failover
// from one provider to another.
type wireRecorder struct {
	mu       sync.Mutex
	captures []wireCapture
}

type wireCapture struct {
	vendor string
	wire   outboundtest.WireRequest
}

func (r *wireRecorder) add(vendor string, wire outboundtest.WireRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.captures = append(r.captures, wireCapture{vendor: vendor, wire: wire})
}

func (r *wireRecorder) snapshot() []wireCapture {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]wireCapture, len(r.captures))
	for i, capture := range r.captures {
		capture.wire.Header = capture.wire.Header.Clone()
		capture.wire.Body = append([]byte(nil), capture.wire.Body...)
		out[i] = capture
	}
	return out
}

// wireServer is the synthetic loopback vendor. It is a real httptest receiver:
// it captures the request as it arrived over HTTP, after the production
// transport serialized it, and returns a fixed status sequence. Capturing here
// rather than inside the RoundTripper catches a header the transport adds or a
// body it rewrites after dispatch.
type wireServer struct {
	srv      *httptest.Server
	statuses []int
	recorder *wireRecorder
	vendor   string

	mu    sync.Mutex
	calls int
}

func newWireServer(t *testing.T, recorder *wireRecorder, vendor string, statuses ...int) *wireServer {
	t.Helper()
	s := &wireServer{statuses: append([]int(nil), statuses...), recorder: recorder, vendor: vendor}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Keep the received-order capture, this receiver's call index and its
		// scripted status under one lock, so a concurrent handler cannot record
		// an attempt against a different status slot. CaptureWire only reports
		// through Errorf and restores the body, so it is safe here; no Fatal.
		s.mu.Lock()
		index := s.calls
		s.calls++
		status := http.StatusOK
		if index < len(s.statuses) {
			status = s.statuses[index]
		}
		s.recorder.add(s.vendor, outboundtest.CaptureWire(t, r))
		s.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if status == http.StatusOK {
			_, _ = io.WriteString(w, hotOK)
			return
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"error":{"message":"synthetic wire rejection"}}`)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *wireServer) baseURL() string { return s.srv.URL + "/v1" }

// wireTransport redirects a canonical vendor destination, such as the Mistral
// Chat base, to the synthetic loopback receiver. It deliberately captures
// nothing: the receiver owns the wire observation, so every assertion sees the
// bytes and metadata that actually crossed HTTP, not the request struct that
// entered the transport.
type wireTransport struct {
	base     http.RoundTripper
	rewrites map[string]*url.URL
}

func newWireTransport(rewrites map[string]*url.URL) *wireTransport {
	return &wireTransport{base: http.DefaultTransport, rewrites: rewrites}
}

func (w *wireTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if target, ok := w.rewrites[strings.ToLower(req.URL.Hostname())]; ok {
		clone.URL.Scheme = target.Scheme
		clone.URL.Host = target.Host
	}
	return w.base.RoundTrip(clone)
}

type wireHarness struct {
	d       *Dispatcher
	runtime *session.Runtime
}

// newWireHarness compiles a private version-5 router document over synthetic
// catalog templates. It reuses the product store, queue, compiler and
// dispatcher; only the vendor destination and credential resolver are synthetic.
func newWireHarness(t *testing.T, templates []catalog.Template, cards []routepolicy.Card, attempts int, hooks seams) *wireHarness {
	t.Helper()
	root := t.TempDir()
	doc := wireDocument(t, templates, cards, attempts)
	if _, err := credentials.WriteRouter(filepath.Join(root, "router.json"), doc); err != nil {
		t.Fatal(err)
	}
	cfg := hotConfig(t)
	cfg.OpenCodeAuthFile = filepath.Join(root, "opencode-auth.json")
	view, err := routerView(cfg, root, templates)
	if err != nil {
		t.Fatal(err)
	}
	runtime := session.NewRuntime(view)
	st, err := openFixtureStore(t, filepath.Join(root, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = q.Shutdown(ctx)
		_ = q.Shutdown(context.Background())
		_ = st.Close()
	})
	if hooks.resolveCredential == nil {
		hooks.resolveCredential = func(_ context.Context, ref credentials.Ref) (string, error) {
			return "KEY-" + ref.Env, nil
		}
	}
	if hooks.roundTrip == nil {
		hooks.roundTrip = http.DefaultTransport
	}
	if hooks.newRequestID == nil {
		var sequence atomic.Int64
		hooks.newRequestID = func() (string, error) {
			return fmt.Sprintf("%032x", sequence.Add(1)), nil
		}
	}
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("s"), 32), runtime, hooks)
	if err != nil {
		t.Fatal(err)
	}
	return &wireHarness{d: d, runtime: runtime}
}

func wireDocument(t *testing.T, templates []catalog.Template, cards []routepolicy.Card, attempts int) credentials.RouterDocument {
	t.Helper()
	byPreset := make(map[string]catalog.Template, len(templates))
	for _, template := range templates {
		byPreset[template.ID] = template
	}
	accounts := hotAccounts()
	doc := credentials.EmptyRouter()
	doc.Version = 5
	doc.Models = []credentials.RouterModel{{
		ID: catalog.PublicModel, ContextLimit: config.DeclarationLimit.Context, OutputLimit: config.DeclarationLimit.Output,
	}}
	for _, account := range accounts.Accounts {
		template, ok := byPreset[account.Provider]
		if !ok {
			t.Fatalf("wire fixture has no template for account %q", account.ID)
		}
		preset := account.Provider
		doc.Providers = append(doc.Providers, credentials.RouterProvider{
			ID: account.ID, Name: template.Name, Preset: &preset,
			Auth:   credentials.RouterAuth{Type: account.Auth.Type, Env: account.Auth.Env},
			Models: []credentials.RouterProviderModel{{Model: catalog.PublicModel, Upstream: template.WireModel}},
		})
	}
	doc.Links = []credentials.RouterLink{{
		ID: "deepseek", Models: []string{catalog.PublicModel}, Model: catalog.PublicModel,
		Route: append([]routepolicy.Card(nil), cards...), Attempts: attempts,
	}}
	return doc
}

// wireTemplates configures both reserved session spellings, a mixed
// {session} literal and an arbitrary static header. The session-derived
// values and the arbitrary static value are first-hop configuration and must
// not reach a vendor; the transport's positive protocol allowlist is the final
// guard.
func wireTemplates(aURL, bURL string) []catalog.Template {
	headers := func(static string) map[string]string {
		return map[string]string{
			"x-opencode-session":    "{session}",
			"X-Opencode-Session-Id": "wire-configured-session-id",
			"X-Wire-Mixed":          "literal-{session}-suffix",
			"X-Wire-Static":         static,
		}
	}
	return []catalog.Template{
		{ID: "prof-a", Name: "Alpha", BaseURL: aURL, WireModel: "model-a", ReasoningField: "reasoning", Headers: headers(wireStaticA), Limit: config.DeclarationLimit},
		{ID: "prof-b", Name: "Beta", BaseURL: bURL, WireModel: "model-b", ReasoningField: "reasoning", Headers: headers(wireStaticB), Limit: config.DeclarationLimit},
	}
}

func wireIsolate(t *testing.T) {
	t.Helper()
	home := os.Getenv("HOME")
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
	}
	base := filepath.Join(home, ".sluice-work")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, fmt.Sprintf("outbound-identity-wire-%d-%d", os.Getpid(), time.Now().UnixNano()))
	paths := map[string]string{
		"HOME":            filepath.Join(root, "home"),
		"USERPROFILE":     filepath.Join(root, "home"),
		"XDG_CONFIG_HOME": filepath.Join(root, "xdg-config"),
		"XDG_STATE_HOME":  filepath.Join(root, "xdg-state"),
		"APPDATA":         filepath.Join(root, "appdata"),
		"LOCALAPPDATA":    filepath.Join(root, "localappdata"),
		"TMPDIR":          filepath.Join(root, "tmp"),
	}
	for _, path := range paths {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	for name, value := range paths {
		t.Setenv(name, value)
	}
}

type wireScenario struct {
	suffix        string
	prompt        string
	identity      string
	session       string
	clientSession string
	rpc           string
	tenant        string
	observation   string
	firstHopCred  string
	forward       []string
	dataToken     string
	// local collects every first-hop credential or capability value this case
	// sends. They are all forbidden on the vendor wire.
	local []string
}

func newWireScenario(name string) wireScenario {
	suffix := strings.NewReplacer("/", "-", " ", "-").Replace(name) + fmt.Sprintf("-%d-%d", os.Getpid(), time.Now().UnixNano())
	return wireScenario{
		suffix:        suffix,
		prompt:        "WIREPROMPT-" + suffix,
		identity:      "WIREIDENTITY-" + suffix,
		session:       "WIRESESSION-" + suffix,
		clientSession: "WIRESESSIONID-" + suffix,
		rpc:           "WIRERPC-" + suffix,
		tenant:        "WIRETENANT-" + suffix,
		observation:   "WIREOBSERVATION-" + suffix,
		firstHopCred:  "WIRECREDENTIAL-" + suffix,
		forward: []string{
			"referer-" + suffix,
			"via-" + suffix,
			"from-" + suffix,
			"fw-" + suffix,
			"203.0.113.10",
			"203.0.113.11",
			"203.0.113.12",
			"203.0.113.13",
			"203.0.113.14",
			"203.0.113.15",
		},
		dataToken: "WIREDATA-" + suffix,
	}
}

func (s wireScenario) headers(auth string) http.Header {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	h.Set("Authorization", "Bearer "+auth)
	h.Set("User-Agent", wireUserAgent)
	h.Set("X-Opencode-Session", s.session)
	h.Set("X-Opencode-Session-Id", s.clientSession)
	// Arbitrary first-hop-only names. They match no product prefix, so only a
	// positive protocol allowlist can prove they never reach a vendor.
	h.Set("X-First-Hop-Rpc-Id", s.rpc+"-request")
	h.Set("X-First-Hop-Tenant", s.tenant)
	h.Set("X-First-Hop-Observation", s.observation)
	h.Set("X-First-Hop-Credential", s.firstHopCred)
	h.Set("X-ModelRouter-Client", "opencode")
	h.Set("Origin", "http://"+wireDataHost)
	h.Set("Referer", "https://"+s.forward[0]+".invalid/path")
	h.Set("Forwarded", "for="+s.forward[4])
	h.Set("Via", "1.1 "+s.forward[1])
	h.Set("From", s.forward[2]+"@example.invalid")
	h.Set("X-Forwarded-For", s.forward[4])
	h.Set("X-Forwarded-Host", s.forward[3]+".invalid")
	h.Set("X-Forwarded-Proto", "https")
	h.Set("X-Real-IP", s.forward[5])
	h.Set("CF-Connecting-IP", s.forward[6])
	h.Set("True-Client-IP", s.forward[7])
	h.Set("X-Client-IP", s.forward[8])
	return h
}

func (s wireScenario) forbidden() []string {
	out := []string{
		s.session, s.clientSession, s.rpc + "-request", s.tenant, s.observation, s.firstHopCred, s.dataToken,
		s.identity + "-cache", s.identity + "-safety", s.identity + "-user", s.identity + "-meta",
	}
	out = append(out, s.forward...)
	out = append(out, s.local...)
	return out
}

func (s *wireScenario) addLocal(values ...string) {
	s.local = append(s.local, values...)
}

func wireChatBody(scenario wireScenario) string {
	return fmt.Sprintf(`{"model":"deepseek","prompt_cache_key":%q,"safety_identifier":%q,"user":%q,"metadata":{"user_id":%q,"wire_keep":"keep"},"messages":[{"role":"user","content":%q}],"stream":false}`,
		scenario.identity+"-cache", scenario.identity+"-safety", scenario.identity+"-user", scenario.identity+"-meta", scenario.prompt)
}

func wireResponsesBody(scenario wireScenario) string {
	return fmt.Sprintf(`{"model":"deepseek","prompt_cache_key":%q,"safety_identifier":%q,"user":%q,"metadata":{"user_id":%q,"wire_keep":"keep"},"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}],"stream":false}`,
		scenario.identity+"-cache", scenario.identity+"-safety", scenario.identity+"-user", scenario.identity+"-meta", scenario.prompt)
}

func wirePost(t *testing.T, handler *dataHandler, path, body string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "http://"+wireDataHost+path, strings.NewReader(body))
	request.Host = wireDataHost
	request.RequestURI = path
	request.Header = header.Clone()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func (h *wireHarness) handler(token string, managed *managedselection.Authority, strict *strictselection.Authority) *dataHandler {
	return &dataHandler{
		runtime: h.runtime, dispatcher: h.d, token: token,
		hostPort: wireDataHost, limiter: gateway.NewLimiter(8), processCtx: context.Background(),
		managed: managed, strict: strict,
	}
}

func wireRunLegacy(t *testing.T, converted bool) {
	t.Helper()
	scenario := newWireScenario("legacy")
	recorder := &wireRecorder{}
	srvA := newWireServer(t, recorder, "a", http.StatusOK, http.StatusServiceUnavailable)
	srvB := newWireServer(t, recorder, "b", http.StatusOK)
	templates := wireTemplates(srvA.baseURL(), srvB.baseURL())
	harness := newWireHarness(t, templates, []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}, 2, seams{})
	handler := harness.handler(scenario.dataToken, nil, nil)
	sessionMAC := wireHMAC(t, harness.d.secret, "deepseek", scenario.session)
	assertWireSessionHMAC(t, harness.d.secret, "deepseek", scenario.session, sessionMAC)
	path := "/v1/chat/completions"
	body := wireChatBody(scenario)
	if converted {
		path = "/v1/responses"
		body = wireResponsesBody(scenario)
	}
	header := scenario.headers(scenario.dataToken)
	first := wirePost(t, handler, path, body, header)
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "OK") {
		t.Fatalf("first legacy hop = %d %s", first.Code, first.Body.String())
	}
	second := wirePost(t, handler, path, body, header)
	if second.Code != http.StatusOK || !strings.Contains(second.Body.String(), "OK") {
		t.Fatalf("failover legacy hop = %d %s", second.Code, second.Body.String())
	}

	wireExpectCaptures(t, recorder.snapshot(), scenario, converted, nil, []wireHop{
		{vendor: "a", expect: wireExpect{credential: "KEY-HOT_TEST_A", model: "model-a"}},
		{vendor: "a", expect: wireExpect{credential: "KEY-HOT_TEST_A", model: "model-a"}},
		{vendor: "b", expect: wireExpect{credential: "KEY-HOT_TEST_B", model: "model-b"}},
	}, sessionMAC)
}

// wireRunMistral restores the canonical Mistral Chat case around a fake local
// whoami. Only a key the lookup verifies as Vibe (chat) may receive the
// approved legacy #4 attribution, and only on the canonical Chat base. Main,
// secondary and client-forged call tails are exercised; a Studio (api) key, an
// unknown key and a non-Mistral base must carry none of the four reserved
// members even when the client injects them, while their other metadata
// members survive.
func wireRunMistral(t *testing.T) {
	t.Helper()
	cases := []wireMistralCase{
		{name: "verified-vibe/main-call", keyKind: mistralkey.Chat, mistral: true, callType: "main_call"},
		{name: "verified-vibe/secondary-call", keyKind: mistralkey.Chat, mistral: true, secondary: true, callType: "secondary_call"},
		{name: "verified-vibe/injected-quartet", keyKind: mistralkey.Chat, mistral: true, injected: true, callType: "main_call"},
		{name: "studio-api-key/injected-quartet", keyKind: mistralkey.API, mistral: true, injected: true},
		{name: "unknown-key/injected-quartet", mistral: true, injected: true},
		{name: "non-mistral-base/injected-quartet", keyKind: mistralkey.Chat, injected: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { wireRunMistralCase(t, tc) })
	}
}

type wireMistralCase struct {
	name      string
	keyKind   string
	mistral   bool
	secondary bool
	callType  string
	injected  bool
}

func wireRunMistralCase(t *testing.T, tc wireMistralCase) {
	t.Helper()
	scenario := newWireScenario("legacy-mistral-" + tc.name)
	wires := &wireRecorder{}
	srv := newWireServer(t, wires, "a", http.StatusOK)
	canonical, err := url.Parse(thinking.MistralChatBaseURL)
	if err != nil {
		t.Fatal(err)
	}
	key := "WIRE-MISTRAL-KEY-" + scenario.suffix
	var lookups atomic.Int64
	restoreLookup := mistralkey.SetLookup(func(_ context.Context, got string) (string, error) {
		lookups.Add(1)
		if got == key && tc.keyKind != "" {
			return tc.keyKind, nil
		}
		return "", fmt.Errorf("synthetic whoami rejection")
	})
	t.Cleanup(func() { mistralkey.SetLookup(restoreLookup) })

	var templates []catalog.Template
	hooks := seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) {
			if ref.Env == "HOT_TEST_A" {
				return key, nil
			}
			return "KEY-" + ref.Env, nil
		},
	}
	if tc.mistral {
		templates = wireTemplates(thinking.MistralChatBaseURL, srv.baseURL())
		target, err := url.Parse(srv.srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		hooks.roundTrip = newWireTransport(map[string]*url.URL{strings.ToLower(canonical.Hostname()): target})
	} else {
		templates = wireTemplates(srv.baseURL(), srv.baseURL())
	}
	harness := newWireHarness(t, templates, []routepolicy.Card{{Provider: "a"}}, 1, hooks)
	handler := harness.handler(scenario.dataToken, nil, nil)
	sessionMAC := wireHMAC(t, harness.d.secret, "deepseek", scenario.session)
	assertWireSessionHMAC(t, harness.d.secret, "deepseek", scenario.session, sessionMAC)

	metadata := map[string]string{"keep": "keep", "user_id": scenario.identity + "-meta"}
	if tc.injected {
		metadata = scenario.injectedQuartet()
	}
	body := wireMistralBody(t, scenario, metadata, tc.secondary)
	recorder := wirePost(t, handler, "/v1/chat/completions", body, scenario.headers(scenario.dataToken))
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "OK") {
		t.Fatalf("mistral legacy hop = %d %s", recorder.Code, recorder.Body.String())
	}
	if tc.mistral && lookups.Load() == 0 {
		t.Errorf("Mistral Chat preparation never consulted the fake local whoami")
	}
	surviving := make(map[string]string, len(metadata))
	for name, value := range metadata {
		if name == "user_id" || wireVibeReservedMember(name) {
			continue
		}
		surviving[name] = value
	}
	wireExpectCaptures(t, wires.snapshot(), scenario, false, &wireMistralExpect{callType: tc.callType, client: surviving}, []wireHop{
		{vendor: "a", expect: wireExpect{credential: key, model: "model-a"}},
	}, sessionMAC)
}

// wireVibeReservedMember reports whether name is one of the four direct
// metadata members owned by the Mistral Vibe exception. A non-Vibe send must
// carry none of them; a verified Vibe send must carry exactly one canonical
// value for each.
func wireVibeReservedMember(name string) bool {
	switch name {
	case "version", "call_type", "call_source", "host_kind":
		return true
	}
	return false
}

// injectedQuartet is a client-forged Vibe-looking metadata object. A non-Vibe
// final body must carry only the unrelated keep member; a verified Vibe body
// must replace the four forged members with one canonical value each.
func (s wireScenario) injectedQuartet() map[string]string {
	return map[string]string{
		"keep":        "keep",
		"user_id":     s.identity + "-meta",
		"version":     "9.9.9",
		"call_source": "client_source",
		"host_kind":   "client_host",
		"call_type":   "client_call",
	}
}

func wireMistralBody(t *testing.T, scenario wireScenario, metadata map[string]string, secondary bool) string {
	t.Helper()
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	messages := fmt.Sprintf(`[{"role":"user","content":%q}]`, scenario.prompt)
	if secondary {
		messages = fmt.Sprintf(`[{"role":"user","content":%q},{"role":"assistant","content":"prefill"}]`, scenario.prompt)
	}
	return fmt.Sprintf(`{"model":"deepseek","prompt_cache_key":%q,"safety_identifier":%q,"user":%q,"metadata":%s,"messages":%s,"stream":false}`,
		scenario.identity+"-cache", scenario.identity+"-safety", scenario.identity+"-user", encoded, messages)
}

func wireRunManaged(t *testing.T, converted, rejection bool) {
	t.Helper()
	scenario := newWireScenario("managed")
	wires := &wireRecorder{}
	srv := newWireServer(t, wires, "a", http.StatusOK, http.StatusInternalServerError)
	templates := wireTemplates(srv.baseURL(), srv.baseURL())
	harness := newWireHarness(t, templates, []routepolicy.Card{{Provider: "a"}}, 1, seams{})
	handler := harness.handler(scenario.dataToken, nil, nil)
	authority, pair, _ := managedTestSetup(t, harness.d, harness.runtime)
	handler.managed = authority
	sessionMAC := wireHMAC(t, harness.d.secret, "deepseek", "managed-session")
	assertWireSessionHMAC(t, harness.d.secret, "deepseek", "managed-session", sessionMAC)

	path := "/v1/chat/completions"
	body := wireChatBody(scenario)
	if converted {
		path = "/v1/responses"
		body = wireResponsesBody(scenario)
	}
	_, firstPermit := managedClaimAndPermit(t, harness.d, authority, pair, "wire-managed-success")
	scenario.addLocal(firstPermit.Receipt)
	header := scenario.headers(firstPermit.Receipt)
	first := wirePost(t, handler, path, body, header)
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "OK") {
		t.Fatalf("managed hop = %d %s", first.Code, first.Body.String())
	}

	expects := []wireHop{{vendor: "a", expect: wireExpect{credential: "KEY-HOT_TEST_A", model: "model-a"}}}
	if rejection {
		_, secondPermit := managedClaimAndPermit(t, harness.d, authority, pair, "wire-managed-reject")
		scenario.addLocal(secondPermit.Receipt)
		recorder := wirePost(t, handler, path, body, scenario.headers(secondPermit.Receipt))
		if recorder.Code < 400 {
			t.Fatalf("managed rejection hop = %d %s", recorder.Code, recorder.Body.String())
		}
		expects = append(expects, wireHop{vendor: "a", expect: wireExpect{credential: "KEY-HOT_TEST_A", model: "model-a"}})
	}
	wireExpectCaptures(t, wires.snapshot(), scenario, converted, nil, expects, sessionMAC)
}

func wireRunStrict(t *testing.T, converted, rejection bool) {
	t.Helper()
	scenario := newWireScenario("strict")
	wires := &wireRecorder{}
	srv := newWireServer(t, wires, "a", http.StatusOK, http.StatusInternalServerError)
	templates := wireTemplates(srv.baseURL(), srv.baseURL())
	harness := newWireHarness(t, templates, []routepolicy.Card{{Provider: "a"}}, 1, seams{})
	authority := strictselection.NewAuthority()
	pair, err := authority.Register("wire-"+scenario.suffix, "/workspace/"+scenario.suffix)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authority.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", harness.runtime.Load()); err != nil {
		t.Fatal(err)
	}
	handler := harness.handler(scenario.dataToken, nil, authority)
	sessionMAC := wireHMAC(t, harness.d.secret, "deepseek", "strict-session")
	assertWireSessionHMAC(t, harness.d.secret, "deepseek", "strict-session", sessionMAC)

	path := "/v1/chat/completions"
	body := wireChatBody(scenario)
	if converted {
		path = "/v1/responses"
		body = wireResponsesBody(scenario)
	}
	firstClaim := strictClaim(t, authority, pair, "wire-strict-success", harness.d)
	scenario.addLocal(firstClaim.Handle)
	header := scenario.headers(scenario.dataToken)
	header.Set("X-ModelRouter-Strict-Handle", firstClaim.Handle)
	first := wirePost(t, handler, path, body, header)
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "OK") {
		t.Fatalf("strict hop = %d %s", first.Code, first.Body.String())
	}

	expects := []wireHop{{vendor: "a", expect: wireExpect{credential: "KEY-HOT_TEST_A", model: "model-a"}}}
	if rejection {
		secondClaim := strictClaim(t, authority, pair, "wire-strict-reject", harness.d)
		scenario.addLocal(secondClaim.Handle)
		rejectHeader := scenario.headers(scenario.dataToken)
		rejectHeader.Set("X-ModelRouter-Strict-Handle", secondClaim.Handle)
		recorder := wirePost(t, handler, path, body, rejectHeader)
		if recorder.Code < 400 {
			t.Fatalf("strict rejection hop = %d %s", recorder.Code, recorder.Body.String())
		}
		expects = append(expects, wireHop{vendor: "a", expect: wireExpect{credential: "KEY-HOT_TEST_A", model: "model-a"}})
	}
	wireExpectCaptures(t, wires.snapshot(), scenario, converted, nil, expects, sessionMAC)
}

type wireExpect struct {
	credential string
	model      string
}

// wireMistralExpect selects the attribution assertion for one Mistral Chat
// capture. An empty callType proves no reserved member is present at all;
// client lists the legitimate non-reserved metadata members that must survive
// exactly once.
type wireMistralExpect struct {
	callType string
	client   map[string]string
}

// wireHop names the vendor receiver a captured attempt must have reached and
// what that attempt must carry.
type wireHop struct {
	vendor string
	expect wireExpect
}

// wireExpectCaptures checks the ordered captures received at the real loopback
// vendors. The shared recorder preserves the exact cross-provider attempt
// order, so initial, failover and rejection sends cannot be reordered or merged
// without detection. The hmac is generated by this test from the known
// installation secret, endpoint and raw session; it must not appear in any
// spelling on any vendor hop. A nil mistral expectation applies the ordinary
// Chat identity checks instead of the canonical Mistral case.
func wireExpectCaptures(t *testing.T, captures []wireCapture, scenario wireScenario, converted bool, mistral *wireMistralExpect, expects []wireHop, sessionMAC string) {
	t.Helper()
	if len(captures) != len(expects) {
		t.Fatalf("vendor sends = %d, want %d", len(captures), len(expects))
	}
	for i, capture := range captures {
		if capture.vendor != expects[i].vendor {
			t.Errorf("vendor send %d reached %q, want %q", i, capture.vendor, expects[i].vendor)
		}
		wireCheckCapture(t, capture.wire, scenario, converted, mistral, expects[i].expect, sessionMAC)
	}
}

// wireCheckCapture inspects one request captured at the real httptest receiver,
// after the production transport serialized it into HTTP. It therefore covers
// the method, target, headers and body that actually reached the vendor,
// including anything a transport adds after dispatch. The header assertion is
// a positive protocol allowlist: any name outside wireProtocolHeaders fails,
// including arbitrary configured or first-hop values that match no banned
// prefix.
func wireCheckCapture(t *testing.T, capture outboundtest.WireRequest, scenario wireScenario, converted bool, mistral *wireMistralExpect, expect wireExpect, sessionMAC string) {
	t.Helper()
	outboundtest.AssertVendorWire(t, capture, outboundtest.WireOptions{InboundUserAgent: wireUserAgent, AllowedHeaders: wireProtocolHeaders})
	parsed, err := url.Parse(capture.URL)
	if err != nil {
		t.Fatal(err)
	}
	if capture.Method != http.MethodPost {
		t.Errorf("vendor method = %s, want POST", capture.Method)
	}
	if parsed.Path != "/v1/chat/completions" {
		t.Errorf("vendor path = %q, want /v1/chat/completions", parsed.Path)
	}
	if parsed.RawQuery != "" {
		t.Errorf("vendor query = %q, want empty", parsed.RawQuery)
	}
	if got := capture.Header.Get("Authorization"); got != "Bearer "+expect.credential {
		t.Errorf("vendor Authorization = %q, want provider credential", got)
	}
	if got := capture.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("vendor Content-Type = %q, want application/json", got)
	}
	if got := capture.Header.Get("Accept"); got != "application/json" {
		t.Errorf("vendor Accept = %q, want application/json", got)
	}
	// An arbitrary configured header is not protocol material: the transport
	// must omit it rather than forward the static value.
	if got := capture.Header.Get("X-Wire-Static"); got != "" {
		t.Errorf("vendor static configured header = %q, want omission", got)
	}
	for name, values := range capture.Header {
		lower := strings.ToLower(name)
		switch lower {
		case "x-session", "x-session-affinity", "x-session-id", "x-router-session", "x-wire-mixed":
			t.Errorf("vendor carries session-derived header %s", name)
		}
		for _, value := range values {
			if strings.Contains(strings.ToLower(value), "{session}") {
				t.Errorf("vendor header %s retains an uninterpolated session placeholder", name)
			}
			for _, forbidden := range scenario.forbidden() {
				if strings.Contains(value, forbidden) {
					t.Errorf("vendor header %s carries local canary %q: %q", name, forbidden, value)
				}
			}
			if strings.Contains(strings.ToLower(value), strings.ToLower(sessionMAC)) {
				t.Errorf("vendor header %s carries the independently computed session HMAC", name)
			}
		}
	}
	lowerURL := strings.ToLower(capture.URL)
	if strings.Contains(lowerURL, strings.ToLower(sessionMAC)) {
		t.Errorf("vendor URL carries the independently computed session HMAC")
	}
	for _, forbidden := range scenario.forbidden() {
		if strings.Contains(lowerURL, strings.ToLower(forbidden)) {
			t.Errorf("vendor URL carries local canary %q", forbidden)
		}
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(capture.Body, &top); err != nil {
		t.Fatalf("vendor body is not JSON: %v", err)
	}
	var model string
	if err := json.Unmarshal(top["model"], &model); err != nil || model != expect.model {
		t.Errorf("vendor model = %q (err=%v), want %q", model, err, expect.model)
	}
	if converted {
		if _, exists := top["input"]; exists {
			t.Errorf("converted vendor body retained Responses input")
		}
	}
	if _, exists := top["messages"]; !exists {
		t.Errorf("vendor body has no Chat messages")
	}
	// The inbound first hop carries distinct identity canaries. Sluice must
	// remove the standalone upstream identity fields and metadata.user_id from
	// the final vendor body while keeping the prompt.
	for _, field := range []string{"prompt_cache_key", "safety_identifier", "user"} {
		if _, exists := top[field]; exists {
			t.Errorf("vendor body carries standalone identity field %q", field)
		}
	}
	rawMetadata, hasMetadata := top["metadata"]
	if mistral != nil {
		wireCheckMistralMetadata(t, rawMetadata, hasMetadata, *mistral)
	} else if hasMetadata {
		var metadata map[string]json.RawMessage
		if json.Unmarshal(rawMetadata, &metadata) == nil {
			if _, ok := metadata["user_id"]; ok {
				t.Errorf("vendor body carries metadata.user_id")
			}
			// A same-wire body keeps non-identity metadata; only the direct
			// identity member may be removed.
			if !converted && string(metadata["wire_keep"]) != `"keep"` {
				t.Errorf("vendor body over-removed metadata sibling: %s", rawMetadata)
			}
		}
	} else if !converted {
		t.Errorf("vendor body lost the non-identity metadata object")
	}
	var decoded any
	if err := json.Unmarshal(capture.Body, &decoded); err != nil {
		t.Fatal(err)
	}
	if !wireJSONHasString(decoded, scenario.prompt) {
		t.Errorf("vendor body lost the prompt canary %q", scenario.prompt)
	}
	bodyText := string(capture.Body)
	for _, forbidden := range scenario.forbidden() {
		if strings.Contains(bodyText, forbidden) {
			t.Errorf("vendor body carries local canary %q", forbidden)
		}
	}
	if strings.Contains(strings.ToLower(bodyText), strings.ToLower(sessionMAC)) {
		t.Errorf("vendor body carries the independently computed session HMAC")
	}
	if strings.Contains(bodyText, expect.credential) {
		t.Errorf("vendor body carries the provider credential instead of only the auth header")
	}
}

// wireCheckMistralMetadata pins the approved legacy #4 attribution at the
// real vendor receiver. On a verified Vibe (chat) key at the canonical Mistral
// Chat target, Core scrubs any reserved quartet the client supplied and writes
// exactly one canonical value for each member; every legitimate sibling is
// preserved except the ordinary direct metadata.user_id identity member. Every
// other key kind, unknown key and base carries none of the four names even when
// the client injected them, so a forged value never survives. The assertion
// counts direct members instead of only comparing values, so a retained forged
// member or a duplicate generated member both fail.
func wireCheckMistralMetadata(t *testing.T, raw json.RawMessage, hasMetadata bool, want wireMistralExpect) {
	t.Helper()
	if !hasMetadata {
		t.Errorf("Mistral vendor body lost its metadata object")
		return
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("Mistral vendor metadata is not an object: %s", raw)
	}
	counts := wireObjectKeyCounts(t, raw)
	if counts["user_id"] != 0 {
		t.Errorf("Mistral vendor metadata retains user_id")
	}
	for name, value := range want.client {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if string(got[name]) != string(encoded) {
			t.Errorf("Mistral vendor metadata member %q = %s, want %s", name, got[name], encoded)
		}
		if counts[name] != 1 {
			t.Errorf("Mistral vendor metadata member %q occurs %d times, want once", name, counts[name])
		}
	}
	if want.callType == "" {
		for _, name := range []string{"version", "call_type", "call_source", "host_kind"} {
			if counts[name] != 0 {
				t.Errorf("non-Vibe Mistral wire metadata retains reserved Vibe member %q", name)
			}
		}
		if len(got) != len(want.client) {
			t.Errorf("non-Vibe Mistral wire metadata has %d members, want only the %d legitimate client members", len(got), len(want.client))
		}
		return
	}
	generated := map[string]string{"version": "3.2.0", "call_source": "vibe_code", "host_kind": "local", "call_type": want.callType}
	for name, value := range generated {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if string(got[name]) != string(encoded) {
			t.Errorf("Mistral vendor metadata %s = %s, want %s", name, got[name], encoded)
		}
		if counts[name] != 1 {
			t.Errorf("Mistral vendor metadata member %q occurs %d times, want once", name, counts[name])
		}
	}
	if len(got) != len(want.client)+len(generated) {
		t.Errorf("Mistral vendor metadata has %d members, want exactly four generated additions plus %d preserved", len(got), len(want.client))
	}
}

// wireObjectKeyCounts decodes one JSON object and counts every member name, so
// a duplicate generated member cannot hide behind map assignment.
func wireObjectKeyCounts(t *testing.T, raw json.RawMessage) map[string]int {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		t.Fatalf("decode metadata object: %v", err)
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		t.Fatalf("metadata is not a JSON object: %s", raw)
	}
	counts := make(map[string]int)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			t.Fatalf("decode metadata key: %v", err)
		}
		name, ok := keyToken.(string)
		if !ok {
			t.Fatalf("metadata key is not a string")
		}
		counts[name]++
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			t.Fatalf("decode metadata value for %q: %v", name, err)
		}
	}
	if _, err := decoder.Token(); err != nil {
		t.Fatalf("decode metadata end: %v", err)
	}
	return counts
}

func wireJSONHasString(value any, want string) bool {
	switch typed := value.(type) {
	case string:
		return typed == want
	case []any:
		for _, item := range typed {
			if wireJSONHasString(item, want) {
				return true
			}
		}
	case map[string]any:
		for _, item := range typed {
			if wireJSONHasString(item, want) {
				return true
			}
		}
	}
	return false
}

// wireHMAC independently computes the endpoint session HMAC with the same
// length-prefixed tuple the session package documents. Tests compare it with
// session.IdentifyEndpoint and then assert it is absent from the vendor wire.
func wireHMAC(t *testing.T, secret []byte, endpoint, raw string) string {
	t.Helper()
	mac := hmac.New(sha256.New, secret)
	write := func(value string) {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		_, _ = mac.Write(length[:])
		_, _ = mac.Write([]byte(value))
	}
	write("local-llm-router/v2/endpoint-session")
	write(endpoint)
	write(raw)
	return hex.EncodeToString(mac.Sum(nil))
}

func assertWireSessionHMAC(t *testing.T, secret []byte, endpoint, raw, want string) {
	t.Helper()
	got, err := session.IdentifyEndpoint(http.Header{"X-Opencode-Session": {raw}}, endpoint, secret)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("session identity changed: got %s want %s", got, want)
	}
}
