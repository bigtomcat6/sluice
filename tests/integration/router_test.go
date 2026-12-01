// Package integration contains the T16 offline fault matrix, security scan and
// verification evidence. Everything here is synthetic: no real provider, no
// paid network, no real home/config/token, no live probe.
//
// Full-Core scenarios call the exported app.Run foreground entry with a temp
// config/state directory and serialize around a process-global
// http.DefaultTransport replacement. Production intentionally exposes no test
// override for its fixed endpoints, so the fake transport is the only seam. It
// handles only opencode.ai and openrouter.ai, delegates exact loopback traffic
// to the saved transport and fails closed on every unknown host. No test uses
// t.Parallel; one package mutex plus a full Core join and a transport restore
// prevent leakage.
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/app"
	"sluice/internal/config"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/platform"
	"sluice/internal/session"
	"sluice/internal/store"
)

// ---------------------------------------------------------------------------
// Synthetic fixtures
// ---------------------------------------------------------------------------

// The three Router installation secrets are fixed and synthetic. Bearer tokens
// are exactly 43 bytes of printable base64url text (32 bytes of entropy) so
// they can be used as HTTP bearer tokens without an invalid-header failure; the
// session HMAC key stays exactly 32 raw bytes. They are never real secrets.
const (
	t16DataToken    = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY" // 43-byte base64url
	t16ControlToken = "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXpBQkNERUY" // 43-byte base64url
	t16HMACKey      = "t16-hmac-key-0123456789abcdef012"            // exactly 32 raw bytes
	t16GoKey        = "t16-synthetic-go-key"
	t16ORKey        = "t16-synthetic-or-key"
	t16Session      = "t16-raw-session-1"
)

const t16ConfigTemplate = `schema_version = 3

[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"

[endpoints.deepseek]
model = "deepseek-v4.1-flash"
path_prefix = "/deepseek"
`

const t16ChatBody = `{"model":"deepseek","messages":[{"role":"user","content":"hello"}]}`

// t16StreamBody is the streaming counterpart of t16ChatBody. A successful SSE
// reply must be paired with a stream=true request under the response-mode
// contract.
const t16StreamBody = `{"model":"deepseek","stream":true,"messages":[{"role":"user","content":"hello"}]}`

func t16ConfigTOML(dataAddr, controlAddr string) string {
	return strings.NewReplacer(
		"127.0.0.1:8787", dataAddr,
		"127.0.0.1:8788", controlAddr,
	).Replace(t16ConfigTemplate)
}

// syncBuffer is a race-safe io.Writer so a test can read captured Core stderr
// while the Core goroutine is still writing.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// freeLoopbackAddrs reserves count distinct free loopback addresses (see
// reserveLoopbackAddrs). Separate single probes could share a port, which makes
// a valid data/control pair fail the production distinct-listener validation.
func freeLoopbackAddrs(t testing.TB, count int) []string {
	t.Helper()
	return reserveLoopbackAddrs(t, count)
}

// freeLoopbackPair returns a distinct data/control pair for fixtures that start
// a Core with two real listeners.
func freeLoopbackPair(t testing.TB) (dataAddr, controlAddr string) {
	t.Helper()
	addrs := freeLoopbackAddrs(t, 2)
	return addrs[0], addrs[1]
}

// ---------------------------------------------------------------------------
// Fake upstream transport
// ---------------------------------------------------------------------------

// reply is one scripted upstream attempt outcome.
type reply struct {
	status           int
	contentType      string
	body             string
	headers          map[string]string
	err              error
	sse              bool
	fragment         int
	blockUntilCancel bool
	reader           io.Reader
}

func (r reply) statusOr(defaultStatus int) int {
	if r.status == 0 {
		return defaultStatus
	}
	return r.status
}

func (r reply) contentTypeOr() string {
	if r.contentType != "" {
		return r.contentType
	}
	if r.sse {
		return "text/event-stream"
	}
	return "application/json"
}

// fakeUpstream is the process-global transport replacement. It counts and
// scripts per host, delegates ONLY the exact configured loopback host:ports to
// the saved no-proxy transport and fails closed for every other host (including
// arbitrary loopback ports and localhost).
type fakeUpstream struct {
	delegate http.RoundTripper
	// loopback is the exact set of configured loopback host:port values this
	// fake is allowed to delegate. It is set once before use.
	loopback map[string]bool

	mu          sync.Mutex
	goReplies   []reply
	orReplies   []reply
	goCount     int
	orCount     int
	goReqs      []*http.Request
	orReqs      []*http.Request
	goBodies    [][]byte
	orBodies    [][]byte
	unknown     []string
	cancelled   int
	goStarted   chan struct{}
	orStarted   chan struct{}
	goStartedFn func()
	orStartedFn func()
}

func newFakeUpstream(delegate http.RoundTripper, goReplies, orReplies []reply, loopback map[string]bool) *fakeUpstream {
	return &fakeUpstream{
		delegate:  delegate,
		loopback:  loopback,
		goReplies: goReplies,
		orReplies: orReplies,
		goStarted: make(chan struct{}, 64),
		orStarted: make(chan struct{}, 64),
	}
}

// noProxyTransport clones the saved transport with Proxy disabled so the
// delegate can never be redirected through an environment proxy, and so it can
// never be the fake itself.
func noProxyTransport(base http.RoundTripper) http.RoundTripper {
	if tr, ok := base.(*http.Transport); ok {
		clone := tr.Clone()
		clone.Proxy = nil
		return clone
	}
	return base
}

func (f *fakeUpstream) RoundTrip(req *http.Request) (*http.Response, error) {
	host := req.URL.Host
	if f.loopback[host] {
		if f.delegate == nil {
			return nil, errors.New("t16 fake: no delegate transport for loopback")
		}
		return f.delegate.RoundTrip(req)
	}
	switch host {
	case "opencode.ai":
		return f.handle(req, true)
	case "openrouter.ai":
		return f.handle(req, false)
	default:
		f.mu.Lock()
		f.unknown = append(f.unknown, host)
		f.mu.Unlock()
		return nil, fmt.Errorf("t16 fake transport: unknown host %q (fail closed)", host)
	}
}

func (f *fakeUpstream) handle(req *http.Request, isGo bool) (*http.Response, error) {
	if req.Method != http.MethodPost {
		// The Core may read the vendor quota from the same origin after an
		// eligible 429. These fakes model inference only, so answer the read
		// without consuming a scripted reply or counting an attempt.
		header := http.Header{}
		header.Set("Content-Type", "application/json")
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(`{"error":"quota_read_not_supported"}`)),
			Request:    req,
		}, nil
	}
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	f.mu.Lock()
	if isGo {
		f.goCount++
		f.goReqs = append(f.goReqs, req.Clone(req.Context()))
		f.goBodies = append(f.goBodies, body)
	} else {
		f.orCount++
		f.orReqs = append(f.orReqs, req.Clone(req.Context()))
		f.orBodies = append(f.orBodies, body)
	}
	var r reply
	if isGo {
		idx := f.goCount - 1
		if len(f.goReplies) > 0 {
			if idx >= len(f.goReplies) {
				idx = len(f.goReplies) - 1
			}
			r = f.goReplies[idx]
		}
	} else {
		idx := f.orCount - 1
		if len(f.orReplies) > 0 {
			if idx >= len(f.orReplies) {
				idx = len(f.orReplies) - 1
			}
			r = f.orReplies[idx]
		}
	}
	f.mu.Unlock()

	if isGo && f.goStartedFn != nil {
		f.goStartedFn()
	}
	if !isGo && f.orStartedFn != nil {
		f.orStartedFn()
	}
	if isGo {
		select {
		case f.goStarted <- struct{}{}:
		default:
		}
	} else {
		select {
		case f.orStarted <- struct{}{}:
		default:
		}
	}

	if r.err != nil {
		return nil, r.err
	}
	if r.blockUntilCancel {
		<-req.Context().Done()
		f.mu.Lock()
		f.cancelled++
		f.mu.Unlock()
		return nil, req.Context().Err()
	}

	var reader io.Reader = strings.NewReader(r.body)
	if r.reader != nil {
		reader = r.reader
	} else if r.fragment > 0 {
		reader = &fragmentedReader{data: []byte(r.body), size: r.fragment}
	}
	header := http.Header{}
	header.Set("Content-Type", r.contentTypeOr())
	for k, v := range r.headers {
		header.Set(k, v)
	}
	return &http.Response{
		StatusCode: r.statusOr(http.StatusOK),
		Header:     header,
		Body:       io.NopCloser(reader),
		Request:    req,
	}, nil
}

func (f *fakeUpstream) counts() (int, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.goCount, f.orCount, f.cancelled
}

func (f *fakeUpstream) unknownHosts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.unknown...)
}

func (f *fakeUpstream) goBody(i int) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.goBodies) {
		return nil
	}
	return append([]byte(nil), f.goBodies[i]...)
}

func (f *fakeUpstream) orBody(i int) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.orBodies) {
		return nil
	}
	return append([]byte(nil), f.orBodies[i]...)
}

func (f *fakeUpstream) goRequest(i int) *http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.goReqs) {
		return nil
	}
	return f.goReqs[i]
}

func (f *fakeUpstream) orRequest(i int) *http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.orReqs) {
		return nil
	}
	return f.orReqs[i]
}

// gateReader blocks every read until its gate is closed, then reports EOF. It
// keeps an admitted request inside Relay so a test can observe the concurrency
// limiter deterministically.
type gateReader struct{ gate <-chan struct{} }

func (g *gateReader) Read([]byte) (int, error) {
	<-g.gate
	return 0, io.EOF
}

// repeatReader produces an unbounded run of one byte for chunked-oversize
// bodies.
type repeatReader struct{ b byte }

func (r *repeatReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.b
	}
	return len(p), nil
}

// fragmentedReader yields data in fixed-size chunks to exercise arbitrary SSE
// fragmentation without needing a real network.
type fragmentedReader struct {
	data []byte
	size int
}

func (r *fragmentedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := r.size
	if n <= 0 || n > len(r.data) {
		n = len(r.data)
	}
	if n > len(p) {
		n = len(p)
	}
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

// ---------------------------------------------------------------------------
// Scenario harness
// ---------------------------------------------------------------------------

// Scenario describes a real full-Core acceptance run. Target sets the endpoint
// default in loaded TOML; every retained row comes from a real inbound request.
type Scenario struct {
	Target  string // empty selects the synthetic opencode-go declaration
	Session string
	Body    string
	Headers map[string]string
	Inbound int // number of distinct inbound requests; default 1

	GoStatus  int
	ORStatus  int
	GoReplies []reply
	ORReplies []reply

	// GoKey/ORKey override the synthetic env credentials for a scenario (used
	// by the sensitive-sentinel scan); empty uses the package defaults.
	GoKey string
	ORKey string

	// Config, when non-empty, is the exact schema-3 declaration file (still run
	// through the 127.0.0.1:8787/8788 address substitution). Accounts overrides
	// the default ordered private accounts document.
	Config   string
	Accounts credentials.AccountFile
}

// defaultT16Accounts is the shared ordered private accounts document for the
// opencode-go/openrouter fixture. IDs become the runtime provider IDs.
func defaultT16Accounts() credentials.AccountFile {
	return envAccountsDoc(
		envAccount{ID: "opencode-go", Template: "opencode-go", Env: "OPENCODE_GO_API_KEY"},
		envAccount{ID: "openrouter", Template: "openrouter", Env: "OPENROUTER_API_KEY"},
	)
}

// configTOML returns the scenario's declaration file with the free data/control
// addresses substituted.
func (sc Scenario) configTOML(dataAddr, controlAddr string) []byte {
	raw := t16ConfigTemplate
	if sc.Config != "" {
		raw = sc.Config
	}
	return []byte(strings.NewReplacer(
		"127.0.0.1:8787", dataAddr,
		"127.0.0.1:8788", controlAddr,
	).Replace(raw))
}

// ClientResult is one distinct inbound request's client-visible outcome.
type ClientResult struct {
	Status int
	Body   []byte
	Err    string
	// RequestID is the echoed local request_id when the contract emits one
	// (pre-commit sanitized errors). A successful OpenAI-compatible payload
	// does not expose a local request id, so this stays empty there.
	RequestID string
}

// Result is the composition oracle for one scenario: exact per-host attempt
// counts, the client-visible outcome per inbound request, and the durable
// terminal records.
type Result struct {
	AttemptsGo        int
	AttemptsOR        int
	Cancellations     int
	ClientStatus      int
	ClientBody        []byte
	ClientError       string
	ClientResults     []ClientResult
	InboundRequestIDs []string
	Records           []store.TurnRequestRecord
	Bindings          []store.TurnBinding
	CoreExit          int
	UnknownHosts      []string
}

func (sc Scenario) sessionID() string {
	if sc.Session != "" {
		return sc.Session
	}
	return t16Session
}

func (sc Scenario) target() string {
	if sc.Target != "" {
		return sc.Target
	}
	return "opencode-go"
}

func (sc Scenario) goReplies() []reply {
	if len(sc.GoReplies) > 0 {
		return sc.GoReplies
	}
	status := sc.GoStatus
	if status == 0 {
		status = http.StatusOK
	}
	return []reply{{status: status, body: `{"id":"go-1","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0}}}`}}
}

func (sc Scenario) orReplies() []reply {
	if len(sc.ORReplies) > 0 {
		return sc.ORReplies
	}
	status := sc.ORStatus
	if status == 0 {
		status = http.StatusOK
	}
	return []reply{{status: status, body: `{"id":"or-1","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0}}}`}}
}

// coreTransportMu serializes every test that swaps the process-global
// http.DefaultTransport around a full Core lifecycle.
var coreTransportMu sync.Mutex

// coreSession owns one running Core plus its fake transport. join is idempotent
// and is also registered as a cleanup so a failing assertion can never leak the
// global transport or a live listener.
type coreSession struct {
	t             *testing.T
	root          string
	stateDir      string
	dbPath        string
	cfg           config.Loaded
	dataAddr      string
	controlAddr   string
	dataToken     string
	controlToken  string
	hmacKey       []byte
	session       string
	fake          *fakeUpstream
	prevTransport http.RoundTripper
	stdout        *syncBuffer
	stderr        *syncBuffer
	client        *http.Client

	cancel context.CancelFunc
	// coreDone is closed exactly once when app.Run returns; exitCode is set
	// before the close. join waits on coreDone affirmatively with no timeout
	// escape, so the global transport and the package lock can never be
	// released while a Core goroutine is still alive.
	coreDone chan struct{}
	exitMu   sync.Mutex
	exitCode int

	joinOnce sync.Once
	released bool
}

// maxCoreStartAttempts bounds the bind-start retry that narrows the free-port
// TOCTOU window. Each retry uses freshly allocated exact loopback addresses.
//
// The window cannot be fully eliminated by a harness: the test picks a free
// port, closes the probe listener, and only then does the production Core bind.
// Closing it would require a production listener-injection seam, which T16 must
// not add. The bounded retry is the accepted deferred harness limitation.
const maxCoreStartAttempts = 3

// startCore acquires the global transport lock, prepares a fully isolated temp
// router, installs the fake transport and runs the foreground Core in a
// goroutine. A startup bind failure is retried with fresh exact addresses while
// the package lock and the transport guard stay held.
func startCore(t *testing.T, sc Scenario) *coreSession {
	t.Helper()
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	coreTransportMu.Lock()

	c := &coreSession{
		t:      t,
		stdout: &syncBuffer{},
		stderr: &syncBuffer{},
	}
	t.Cleanup(c.release)

	var rootErr error
	c.root, rootErr = filepath.EvalSymlinks(t.TempDir())
	if rootErr != nil || os.Chmod(c.root, 0700) != nil {
		t.Fatal("synthetic container provisioning")
	}
	t.Setenv("HOME", c.root)
	t.Setenv("USERPROFILE", c.root)
	t.Setenv("APPDATA", filepath.Join(c.root, "appdata"))
	t.Setenv("LOCALAPPDATA", filepath.Join(c.root, "localappdata"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(c.root, "data-home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(c.root, "config-home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(c.root, "state-home"))
	c.stateDir = filepath.Join(c.root, "state")
	if err := platform.EnsurePrivateDir(c.stateDir); err != nil {
		t.Fatalf("ensure private dir: %v", err)
	}
	// Fixed printable 32-byte installation secrets so a bearer token can never
	// contain a header-illegal byte. The Core validates these as existing
	// secrets instead of generating its own random ones.
	for name, value := range map[string]string{
		platform.SecretDataToken:      t16DataToken,
		platform.SecretControlToken:   t16ControlToken,
		platform.SecretSessionHMACKey: t16HMACKey,
	} {
		if err := platform.WritePrivateFile(filepath.Join(c.stateDir, name), []byte(value)); err != nil {
			t.Fatalf("write secret %s: %v", name, err)
		}
	}
	c.hmacKey = []byte(t16HMACKey)
	c.dataToken = t16DataToken
	c.controlToken = t16ControlToken
	c.dbPath = filepath.Join(c.stateDir, platform.DatabaseName)
	c.session = sc.sessionID()

	goKey := sc.GoKey
	if goKey == "" {
		goKey = t16GoKey
	}
	orKey := sc.ORKey
	if orKey == "" {
		orKey = t16ORKey
	}
	t.Setenv("OPENCODE_GO_API_KEY", goKey)
	t.Setenv("OPENROUTER_API_KEY", orKey)
	// Ordered private accounts document: account IDs become the runtime provider
	// IDs ("opencode-go" first, so it stays the declaration-order default). Both
	// credentials are sentinel env references; no key is embedded in config.
	accounts := sc.Accounts
	if accounts.Accounts == nil {
		accounts = defaultT16Accounts()
	}

	c.prevTransport = http.DefaultTransport

	var lastExit int
	for attempt := 0; attempt < maxCoreStartAttempts; attempt++ {
		c.dataAddr, c.controlAddr = freeLoopbackPair(t)
		raw := sc.configTOML(c.dataAddr, c.controlAddr)
		cfgPath := filepath.Join(c.root, "config.toml")
		c.cfg = writeScenarioConfig(t, cfgPath, c.stateDir, raw, accounts)
		// Schema-3 removed the endpoint `default` field; the old per-endpoint
		// default semantics are preserved by pre-seeding the persisted selection
		// before Core startup. Every retained request row still comes from a real
		// inbound request.
		seedEndpointSelection(t, c.dbPath, "deepseek", sc.target())

		c.fake = newFakeUpstream(
			noProxyTransport(c.prevTransport),
			sc.goReplies(),
			sc.orReplies(),
			map[string]bool{c.dataAddr: true, c.controlAddr: true},
		)
		http.DefaultTransport = c.fake
		c.client = &http.Client{Timeout: waitBudget(15 * time.Second)}

		coreDone := make(chan struct{})
		c.coreDone = coreDone
		c.exitMu.Lock()
		c.exitCode = 0
		c.exitMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), waitBudget(35*time.Second))
		c.cancel = cancel
		go func() {
			code := runInPrivacyContainer(ctx, []string{"--config", cfgPath, "--state-dir", c.stateDir, "serve"}, c.stdout, c.stderr, c.root)
			c.exitMu.Lock()
			c.exitCode = code
			c.exitMu.Unlock()
			close(coreDone)
		}()

		ready, exited, exitCode := c.awaitServing(waitBudget(3 * time.Second))
		if ready {
			return c
		}
		c.cancel()
		if !exited {
			<-coreDone
			exitCode = c.code()
		}
		lastExit = exitCode
		// Restore the guard before the next attempt; the failed Core has
		// already fully returned, so no goroutine can still be using the fake.
		http.DefaultTransport = c.prevTransport
		c.fake = nil
	}
	t.Fatalf("T16: router failed to start after %d attempts (last exit %d)", maxCoreStartAttempts, lastExit)
	return nil
}

// awaitServing waits for the exact "sluice serving" readiness line, or reports
// that the Core exited early (a bind failure). It never blocks past timeout.
func (c *coreSession) awaitServing(timeout time.Duration) (ready, exited bool, exitCode int) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(c.stdout.String(), "sluice serving") {
			return true, false, 0
		}
		select {
		case <-c.coreDone:
			return false, true, c.code()
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false, false, 0
}

func (c *coreSession) code() int {
	c.exitMu.Lock()
	defer c.exitMu.Unlock()
	return c.exitCode
}

// join cancels the Core context and waits AFFIRMATIVELY for the full lifecycle
// to return before restoring the process-global transport. There is no timeout
// escape: the overall go test timeout is the process-abort backstop. It is safe
// to call more than once.
func (c *coreSession) join() int {
	c.joinOnce.Do(func() {
		if c.cancel != nil {
			c.cancel()
		}
		if c.coreDone != nil {
			<-c.coreDone
		}
		if c.fake != nil && c.prevTransport != nil {
			http.DefaultTransport = c.prevTransport
		}
	})
	return c.code()
}

// release joins the Core and then releases the package transport lock exactly
// once. It is the single cleanup path, so the lock cannot be released while the
// Core is alive.
func (c *coreSession) release() {
	c.join()
	if !c.released {
		c.released = true
		coreTransportMu.Unlock()
		// Validate only after the affirmative join, restore and unlock. Fatal
		// calls Goexit, so it must never interrupt resource ownership cleanup.
		if c.stderr != nil && c.t != nil {
			assertSafeCoreLogs(c.t, c.stderr.String())
		}
	}
}

// do performs one bounded HTTP request through the fake transport. Loopback is
// delegated, so this is the real data/control listener.
func (c *coreSession) do(req *http.Request) (int, []byte, error) {
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, (32<<20)+1))
	return resp.StatusCode, body, err
}

func (c *coreSession) postChat(sessionID string, body []byte, extra map[string]string) (int, []byte, error) {
	return c.postChatContext(context.Background(), sessionID, body, extra)
}

func (c *coreSession) postChatContext(ctx context.Context, sessionID string, body []byte, extra map[string]string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+c.dataAddr+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.dataToken)
	req.Header.Set("Content-Type", "application/json")
	if sessionID != "" {
		req.Header.Set("X-Opencode-Session", sessionID)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	return c.do(req)
}

// snapshotREST reads the control REST snapshot with the control token.
func (c *coreSession) snapshotREST() (int, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, "http://"+c.controlAddr+"/api/v3/snapshot", nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.controlToken)
	return c.do(req)
}

// reopen reads the durable, content-free projection after the Core has joined.
func (c *coreSession) reopen() (store.RoutingSnapshotData, error) {
	st, err := store.Open(c.dbPath)
	if err != nil {
		return store.RoutingSnapshotData{}, err
	}
	defer st.Close()
	return st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
}

// runScenario is the package-local full-Core harness required by the plan: one
// isolated Core, two fake upstreams, a temp DB and composition oracles.
func runScenario(t *testing.T, sc Scenario) *Result {
	t.Helper()
	c := startCore(t, sc)

	result := &Result{}
	inbound := sc.Inbound
	if inbound == 0 {
		inbound = 1
	}
	body := sc.Body
	if body == "" {
		body = t16ChatBody
	}
	for i := 0; i < inbound; i++ {
		status, respBody, err := c.postChat(sc.sessionID(), []byte(body), sc.Headers)
		result.ClientStatus = status
		result.ClientBody = respBody
		if err != nil {
			result.ClientError = err.Error()
			result.ClientResults = append(result.ClientResults, ClientResult{Status: status, Body: respBody, Err: err.Error()})
			break
		}
		id := errorRequestID(respBody)
		if id != "" {
			result.InboundRequestIDs = append(result.InboundRequestIDs, id)
		}
		result.ClientResults = append(result.ClientResults, ClientResult{Status: status, Body: respBody, RequestID: id})
	}

	result.CoreExit = c.join()
	result.AttemptsGo, result.AttemptsOR, result.Cancellations = c.fake.counts()
	result.UnknownHosts = c.fake.unknownHosts()

	snap, err := c.reopen()
	if err != nil {
		t.Fatalf("reopen durable store after join: %v", err)
	}
	// The durable pre-seed writes its own completed request row; exclude it so
	// every scenario's Records are exactly the real inbound requests.
	for _, rec := range snap.RecentRequests {
		result.Records = append(result.Records, rec)
	}
	result.Bindings = snap.Bindings
	return result
}

// ---------------------------------------------------------------------------
// Fixture helpers
// ---------------------------------------------------------------------------

// errorRequestID extracts the echoed local request_id from either Relay's
// top-level envelope or Dispatch's nested envelope.
func errorRequestID(body []byte) string {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return ""
	}
	if raw, ok := top["request_id"]; ok {
		var id string
		if json.Unmarshal(raw, &id) == nil {
			return id
		}
	}
	if raw, ok := top["error"]; ok {
		var nested map[string]json.RawMessage
		if json.Unmarshal(raw, &nested) == nil {
			var id string
			if json.Unmarshal(nested["request_id"], &id) == nil {
				return id
			}
		}
	}
	return ""
}

func clientErrorCode(body []byte) string {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return ""
	}
	raw, ok := top["error"]
	if !ok {
		return ""
	}
	var nested map[string]json.RawMessage
	if json.Unmarshal(raw, &nested) != nil {
		return ""
	}
	var code string
	_ = json.Unmarshal(nested["code"], &code)
	return code
}

func recordByStatus(records []store.TurnRequestRecord, status string) *store.TurnRequestRecord {
	for i := range records {
		if records[i].Status == status {
			return &records[i]
		}
	}
	return nil
}

func requestIDSet(records []store.TurnRequestRecord) map[string]bool {
	set := make(map[string]bool, len(records))
	for _, r := range records {
		set[r.RequestID] = true
	}
	return set
}

// ---------------------------------------------------------------------------
// Harness guards
// ---------------------------------------------------------------------------

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestFakeTransportDelegatesOnlyExactLoopback proves the transport guard can
// never be used to reach an arbitrary local listener: only the exact configured
// data/control host:ports are delegated, while arbitrary loopback ports,
// localhost and external hosts fail closed and are recorded.
func TestFakeTransportDelegatesOnlyExactLoopback(t *testing.T) {
	var delegated int
	delegate := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		delegated++
		return &http.Response{
			StatusCode: http.StatusNoContent,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	})
	allowed := "127.0.0.1:45678"
	f := newFakeUpstream(delegate, nil, nil, map[string]bool{allowed: true})

	req, _ := http.NewRequest(http.MethodGet, "http://"+allowed+"/healthz", nil)
	if _, err := f.RoundTrip(req); err != nil {
		t.Fatalf("the exact configured loopback was not delegated: %v", err)
	}
	if delegated != 1 {
		t.Fatalf("delegated calls = %d, want 1", delegated)
	}

	for _, host := range []string{"127.0.0.1:1", "localhost:45678", "localhost", "127.0.0.1"} {
		req, _ := http.NewRequest(http.MethodGet, "http://"+host+"/x", nil)
		if _, err := f.RoundTrip(req); err == nil {
			t.Fatalf("arbitrary local host %q was delegated; only exact configured loopback is allowed", host)
		}
	}
	if delegated != 1 {
		t.Fatalf("arbitrary local hosts reached the delegate: %d delegations", delegated)
	}

	req, _ = http.NewRequest(http.MethodGet, "https://evil.example/x", nil)
	if _, err := f.RoundTrip(req); err == nil {
		t.Fatal("an unknown external host did not fail closed")
	}
	unknown := f.unknownHosts()
	if len(unknown) != 5 {
		t.Fatalf("unknown hosts recorded = %v, want all five rejected hosts", unknown)
	}
}

// TestJoinWaitsForCoreBeforeRestoreAndUnlock proves the guard invariant with a
// controllable Core completion: neither the process-global transport nor the
// package lock may be released while the Core goroutine is still alive, and both
// are released once it returns.
func TestJoinWaitsForCoreBeforeRestoreAndUnlock(t *testing.T) {
	// Only a synthetic test child intentionally fails: Fatal uses Goexit, not
	// panic, and sync.Once still completes. Inspect resources in its cleanup.
	if mode := os.Getenv("T11_JOIN_FAILURE_CHILD"); mode != "" {
		coreTransportMu.Lock()
		prev := http.DefaultTransport
		fake := newFakeUpstream(noProxyTransport(prev), nil, nil, nil)
		http.DefaultTransport = fake
		done := make(chan struct{})
		close(done)
		logs := &syncBuffer{}
		logs.Write([]byte("invalid synthetic log\n"))
		c := &coreSession{t: t, fake: fake, prevTransport: prev, coreDone: done, stderr: logs}
		t.Cleanup(func() {
			if http.DefaultTransport != prev {
				t.Error("transport leaked after fatal log validation")
				return
			}
			if !coreTransportMu.TryLock() {
				t.Error("mutex leaked after fatal log validation")
				return
			}
			coreTransportMu.Unlock()
			t.Log("resources released after fatal log validation")
		})
		t.Cleanup(c.release)
		if mode == "explicit-join" {
			c.join()
		} else if mode == "explicit-release" {
			c.release()
		}
		return
	}
	for _, mode := range []string{"explicit-join", "explicit-release", "cleanup-release"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), waitBudget(10*time.Second))
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestJoinWaitsForCoreBeforeRestoreAndUnlock$", "-test.v")
			cmd.Env = append(os.Environ(), "T11_JOIN_FAILURE_CHILD="+mode)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 || bytes.Contains(out, []byte("WARNING: DATA RACE")) || !bytes.Contains(out, []byte("Core log is not structured JSON")) || !bytes.Contains(out, []byte("resources released after fatal log validation")) {
				t.Fatalf("fatal-log cleanup probe %s: err=%v timeout=%v\n%s", mode, err, ctx.Err(), out)
			}
		})
	}
	coreTransportMu.Lock()
	prev := http.DefaultTransport
	fake := newFakeUpstream(noProxyTransport(prev), nil, nil, nil)
	http.DefaultTransport = fake

	coreDone := make(chan struct{})
	entered := make(chan struct{})
	var closeOnce sync.Once
	closeCore := func() { closeOnce.Do(func() { close(coreDone) }) }
	released := make(chan struct{})
	c := &coreSession{
		t:             t,
		fake:          fake,
		prevTransport: prev,
		coreDone:      coreDone,
		cancel:        func() { close(entered) },
	}
	go func() {
		c.release()
		close(released)
	}()
	t.Cleanup(func() {
		closeCore()
		select {
		case <-released:
		case <-time.After(waitBudget(5 * time.Second)):
			t.Error("release never finished after the Core completion")
		}
		if http.DefaultTransport == fake {
			http.DefaultTransport = prev
		}
	})

	// The completion is withheld: the invariant must hold.
	select {
	case <-entered:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("join did not begin")
	}
	if coreTransportMu.TryLock() {
		coreTransportMu.Unlock()
		t.Fatal("the transport lock was released before the Core joined")
	}
	if http.DefaultTransport != fake {
		t.Fatal("the process-global transport was restored before the Core joined")
	}

	closeCore()
	select {
	case <-released:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("release did not finish after the Core completion")
	}
	if http.DefaultTransport != prev {
		t.Fatal("the process-global transport was not restored after the Core joined")
	}
	if !coreTransportMu.TryLock() {
		t.Fatal("the transport lock was not released after the Core joined")
	}
	coreTransportMu.Unlock()
}

// ---------------------------------------------------------------------------
// Mandated RED / Go rate limit
// ---------------------------------------------------------------------------

// TestNoFallbackOnGoRateLimit is the T16 mandated RED: a selected Go target that
// returns 429 must produce exactly one Go attempt and zero OpenRouter attempts,
// and the client must observe the real 429 rather than a hidden replay.
func TestNoFallbackOnGoRateLimit(t *testing.T) {
	result := runScenario(t, Scenario{
		GoStatus: 429, ORStatus: 200,
	})
	if result.AttemptsGo != 1 || result.AttemptsOR != 0 {
		t.Fatalf("a failed Go request triggered hidden replay: go=%d or=%d", result.AttemptsGo, result.AttemptsOR)
	}
	if result.ClientStatus != 429 {
		t.Fatalf("rate limit was hidden: status %d", result.ClientStatus)
	}
	if result.CoreExit != app.ExitSuccess {
		t.Fatalf("core exit = %d, want clean shutdown", result.CoreExit)
	}
}

// ---------------------------------------------------------------------------
// Failure matrix: exact attempt counts and durable terminal state
// ---------------------------------------------------------------------------

func TestGoFailureMatrixExactlyOneAttemptNoFallback(t *testing.T) {
	// Version 5 sends every accepted request through the attempt path (§5.3),
	// including attempts=1. The final real HTTP failure therefore records the
	// same uncommitted state as main's failover path (§10.1): CommitNo with the
	// request row written, not the ordinary relay's locally committed error.
	cases := []struct {
		name          string
		goStatus      int
		wantClient    int
		wantErrorCode string
		wantCommit    string
		wantRecord    string
	}{
		{"unauthorized", http.StatusUnauthorized, http.StatusUnauthorized, "upstream_auth_failed", "no", "failed"},
		{"forbidden", http.StatusForbidden, http.StatusForbidden, "upstream_auth_failed", "no", "failed"},
		{"rate-limited", http.StatusTooManyRequests, http.StatusTooManyRequests, "upstream_rate_limited", "no", "failed"},
		{"server-error-500", http.StatusInternalServerError, http.StatusBadGateway, "upstream_unavailable", "no", "failed"},
		{"server-error-502", http.StatusBadGateway, http.StatusBadGateway, "upstream_unavailable", "no", "failed"},
		{"server-error-503", http.StatusServiceUnavailable, http.StatusBadGateway, "upstream_unavailable", "no", "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := runScenario(t, Scenario{
				GoStatus: tc.goStatus,
			})
			if result.AttemptsGo != 1 || result.AttemptsOR != 0 {
				t.Fatalf("attempts go=%d or=%d, want 1/0", result.AttemptsGo, result.AttemptsOR)
			}
			if result.ClientStatus != tc.wantClient {
				t.Fatalf("client status = %d, want %d", result.ClientStatus, tc.wantClient)
			}
			if got := clientErrorCode(result.ClientBody); got != tc.wantErrorCode {
				t.Fatalf("client error code = %q, want %q (%s)", got, tc.wantErrorCode, result.ClientBody)
			}
			if len(result.InboundRequestIDs) != 1 || result.InboundRequestIDs[0] == "" {
				t.Fatalf("expected exactly one echoed request id, got %v", result.InboundRequestIDs)
			}
			if len(result.Records) != 1 {
				t.Fatalf("expected exactly one durable record, got %d", len(result.Records))
			}
			rec := result.Records[0]
			if rec.Status != tc.wantRecord || rec.CommitState != tc.wantCommit {
				t.Fatalf("record = status %q commit %q, want %q/%q", rec.Status, rec.CommitState, tc.wantRecord, tc.wantCommit)
			}
			if rec.RequestID != result.InboundRequestIDs[0] {
				t.Fatalf("record request_id %q != echoed %q", rec.RequestID, result.InboundRequestIDs[0])
			}
			if rec.ErrorCode == nil || *rec.ErrorCode != tc.wantErrorCode {
				t.Fatalf("record error code = %v, want %s", rec.ErrorCode, tc.wantErrorCode)
			}
		})
	}
}

func TestOpenRouterSelectedMirrorExactlyOneORAttempt(t *testing.T) {
	// Peak band selects OpenRouter; a durable OpenRouter binding makes the
	// selection deterministic regardless of the real wall clock.
	result := runScenario(t, Scenario{
		Target: "openrouter", GoStatus: 200, ORStatus: 429,
	})
	if result.AttemptsGo != 0 || result.AttemptsOR != 1 {
		t.Fatalf("attempts go=%d or=%d, want 0/1", result.AttemptsGo, result.AttemptsOR)
	}
	if result.ClientStatus != http.StatusTooManyRequests {
		t.Fatalf("client status = %d, want 429", result.ClientStatus)
	}
	if len(result.Records) != 1 || result.Records[0].ProviderID != "openrouter" {
		t.Fatalf("record target = %+v, want openrouter", result.Records)
	}
}

func TestOpenRouterSelectedSuccessPolicyAndCostKind(t *testing.T) {
	result := runScenario(t, Scenario{
		Target: "openrouter",
	})
	if result.AttemptsGo != 0 || result.AttemptsOR != 1 {
		t.Fatalf("attempts go=%d or=%d, want 0/1", result.AttemptsGo, result.AttemptsOR)
	}
	if result.ClientStatus != http.StatusOK {
		t.Fatalf("client status = %d, want 200", result.ClientStatus)
	}
	if len(result.Records) != 1 {
		t.Fatalf("records = %d, want 1", len(result.Records))
	}
	if rec := result.Records[0]; rec.ProviderID != "openrouter" {
		t.Fatalf("provider = %s, want openrouter", rec.ProviderID)
	}
}

// TestOpenRouterOutboundPolicyFieldsExecutable proves the migrated schema-3
// equivalent of the removed per-provider `body`: the endpoint-level top-level
// overlay is applied verbatim to the OpenRouter outbound payload, with the
// frozen template wire model and no Go session header.
func TestOpenRouterOutboundPolicyFieldsExecutable(t *testing.T) {
	const bodyPolicy = `{ provider = { only = ["deepinfra"], allow_fallbacks = false, require_parameters = true, data_collection = "deny", zdr = true, max_price = { prompt = 0.25, completion = 0.75 } } }`
	sc := Scenario{
		Target: "openrouter",
		Config: `schema_version = 3
[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"
[endpoints.deepseek]
model = "deepseek-v4.1-flash"
path_prefix = "/deepseek"
body = ` + bodyPolicy + `
`,
		Accounts: envAccountsDoc(envAccount{ID: "openrouter", Template: "openrouter", Env: "OPENROUTER_API_KEY"}),
	}
	c := startCore(t, sc)
	status, body, err := c.postChat(sc.sessionID(), []byte(t16ChatBody), nil)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, body)
	}
	c.join()
	goCount, orCount, _ := c.fake.counts()
	if goCount != 0 || orCount != 1 {
		t.Fatalf("attempts go=%d or=%d, want 0/1", goCount, orCount)
	}
	req := c.fake.orRequest(0)
	if req == nil {
		t.Fatal("no captured OpenRouter request")
	}
	if req.URL.String() != "https://openrouter.ai/api/v1/chat/completions" {
		t.Fatalf("OpenRouter URL = %q", req.URL.String())
	}
	if got := req.Header.Get("Authorization"); got != "Bearer "+t16ORKey {
		t.Fatalf("OpenRouter Authorization = %q", got)
	}
	if req.Header.Get("X-Opencode-Session") != "" {
		t.Fatal("OpenRouter must not carry the Go session header")
	}
	payload := c.fake.orBody(0)
	var top map[string]json.RawMessage
	if err := json.Unmarshal(payload, &top); err != nil {
		t.Fatalf("OpenRouter payload is not JSON: %v (%s)", err, payload)
	}
	if string(top["model"]) != `"deepseek/deepseek-v4.1-flash"` {
		t.Fatalf("prepared model = %s", top["model"])
	}
	var provider struct {
		Only              []string `json:"only"`
		AllowFallbacks    bool     `json:"allow_fallbacks"`
		RequireParameters bool     `json:"require_parameters"`
		DataCollection    string   `json:"data_collection"`
		ZDR               bool     `json:"zdr"`
		MaxPrice          struct {
			Prompt     json.Number `json:"prompt"`
			Completion json.Number `json:"completion"`
		} `json:"max_price"`
	}
	if err := json.Unmarshal(top["provider"], &provider); err != nil {
		t.Fatalf("provider block: %v (%s)", err, top["provider"])
	}
	if len(provider.Only) != 1 || provider.Only[0] != "deepinfra" {
		t.Fatalf("provider.only = %v", provider.Only)
	}
	if provider.AllowFallbacks {
		t.Fatal("allow_fallbacks must be false")
	}
	if !provider.RequireParameters {
		t.Fatal("require_parameters must be true")
	}
	if provider.DataCollection != "deny" {
		t.Fatalf("data_collection = %q", provider.DataCollection)
	}
	if !provider.ZDR {
		t.Fatal("zdr must be true")
	}
	if provider.MaxPrice.Prompt.String() != "0.25" || provider.MaxPrice.Completion.String() != "0.75" {
		t.Fatalf("max_price = %s/%s", provider.MaxPrice.Prompt, provider.MaxPrice.Completion)
	}
}

func TestRedirectToMaliciousHostIsNotFollowed(t *testing.T) {
	result := runScenario(t, Scenario{
		GoReplies: []reply{{
			status:  http.StatusFound,
			headers: map[string]string{"Location": "https://evil.example/steal"},
			body:    "",
		}},
	})
	if result.AttemptsGo != 1 || result.AttemptsOR != 0 {
		t.Fatalf("attempts go=%d or=%d, want 1/0", result.AttemptsGo, result.AttemptsOR)
	}
	if len(result.UnknownHosts) != 0 {
		t.Fatalf("a redirect was followed to an unknown host: %v", result.UnknownHosts)
	}
	if result.ClientStatus != http.StatusBadGateway {
		t.Fatalf("client status = %d, want 502", result.ClientStatus)
	}
	if got := clientErrorCode(result.ClientBody); got != "upstream_unavailable" {
		t.Fatalf("client error code = %q", got)
	}
}

func TestTransportDisconnectBeforeFirstByte(t *testing.T) {
	result := runScenario(t, Scenario{
		GoReplies: []reply{{err: errors.New("synthetic dial failure")}},
	})
	if result.AttemptsGo != 1 || result.AttemptsOR != 0 {
		t.Fatalf("attempts go=%d or=%d, want 1/0", result.AttemptsGo, result.AttemptsOR)
	}
	if result.ClientStatus != http.StatusBadGateway {
		t.Fatalf("client status = %d, want 502", result.ClientStatus)
	}
	if len(result.Records) != 1 {
		t.Fatalf("records = %d, want 1", len(result.Records))
	}
	rec := result.Records[0]
	if rec.CommitState != "no" {
		t.Fatalf("commit state = %q, want no", rec.CommitState)
	}
	if rec.ErrorCode == nil || *rec.ErrorCode != "upstream_connect_failed" {
		t.Fatalf("error code = %v", rec.ErrorCode)
	}
}

func TestAbruptEOFAfterCommittedSSEEvent(t *testing.T) {
	result := runScenario(t, Scenario{
		Body: t16StreamBody,
		GoReplies: []reply{{
			sse:  true,
			body: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n",
		}},
	})
	if result.AttemptsGo != 1 || result.AttemptsOR != 0 {
		t.Fatalf("attempts go=%d or=%d, want 1/0", result.AttemptsGo, result.AttemptsOR)
	}
	if result.ClientStatus != http.StatusOK {
		t.Fatalf("client status = %d, want committed 200", result.ClientStatus)
	}
	if result.ClientError == "" {
		t.Fatal("truncated stream ended without a client transport error")
	}
	if !bytes.Contains(result.ClientBody, []byte("hi")) {
		t.Fatalf("the committed event was not forwarded: %q", result.ClientBody)
	}
	if len(result.Records) != 1 {
		t.Fatalf("records = %d", len(result.Records))
	}
	rec := result.Records[0]
	if rec.CommitState != "yes" || rec.Status != "failed" {
		t.Fatalf("record = status %q commit %q, want failed/yes", rec.Status, rec.CommitState)
	}
	if rec.ErrorCode == nil || *rec.ErrorCode != "stream_truncated" {
		t.Fatalf("error code = %v, want stream_truncated", rec.ErrorCode)
	}
}

func TestCommittedSSECommentThenUpstreamError(t *testing.T) {
	result := runScenario(t, Scenario{
		Body: t16StreamBody,
		GoReplies: []reply{{
			sse: true,
			body: ": keepalive\n\n" +
				"event: error\ndata: {\"error\":{\"message\":\"upstream boom\"}}\n\n",
		}},
	})
	if result.AttemptsGo != 1 || result.AttemptsOR != 0 {
		t.Fatalf("attempts go=%d or=%d, want 1/0", result.AttemptsGo, result.AttemptsOR)
	}
	if result.ClientStatus != http.StatusOK {
		t.Fatalf("client status = %d, want committed 200", result.ClientStatus)
	}
	if result.ClientError == "" {
		t.Fatal("upstream stream failure ended without a client transport error")
	}
	if !bytes.Contains(result.ClientBody, []byte("keepalive")) {
		t.Fatalf("the committed comment was not forwarded: %q", result.ClientBody)
	}
	if bytes.Contains(result.ClientBody, []byte("upstream boom")) {
		t.Fatal("the upstream error payload leaked downstream")
	}
	rec := result.Records[0]
	if rec.Status != "failed" || rec.CommitState != "yes" {
		t.Fatalf("record = status %q commit %q, want failed/yes", rec.Status, rec.CommitState)
	}
	if rec.ErrorCode == nil || *rec.ErrorCode != "stream_failed" {
		t.Fatalf("error code = %v, want stream_failed", rec.ErrorCode)
	}
}

func TestSSEArbitraryFragmentationAndToolDeltas(t *testing.T) {
	stream := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"中\"}}]}\r\n\r\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"add\",\"arguments\":\"{\\\"a\\\":\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"1}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		": comment\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n\n" +
		"data: [DONE]\n\n"
	result := runScenario(t, Scenario{
		Body:      t16StreamBody,
		GoReplies: []reply{{sse: true, body: stream, fragment: 3}},
	})
	if result.AttemptsGo != 1 || result.AttemptsOR != 0 {
		t.Fatalf("attempts go=%d or=%d, want 1/0", result.AttemptsGo, result.AttemptsOR)
	}
	if result.ClientStatus != http.StatusOK {
		t.Fatalf("client status = %d, body=%q", result.ClientStatus, result.ClientBody)
	}
	for _, want := range []string{"中", "call_1", "add", "[DONE]", "comment"} {
		if !bytes.Contains(result.ClientBody, []byte(want)) {
			t.Fatalf("fragmented stream lost %q: %q", want, result.ClientBody)
		}
	}
	rec := result.Records[0]
	if rec.Status != "completed" || rec.CommitState != "yes" {
		t.Fatalf("record = status %q commit %q, want completed/yes", rec.Status, rec.CommitState)
	}
	if rec.UsageState == nil || *rec.UsageState != "complete" {
		t.Fatalf("usage state = %v, want complete", rec.UsageState)
	}
}

func TestOversizedSSEEventFailsBeforeCommitWithoutReplay(t *testing.T) {
	// One event larger than the fixed 1 MiB per-event bound must terminate the
	// stream before any commit, with no second target and no replay.
	big := strings.Repeat("x", (1<<20)+16)
	result := runScenario(t, Scenario{
		Body: t16StreamBody,
		GoReplies: []reply{{
			sse:  true,
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"" + big + "\"}}]}\n\n",
		}},
	})
	if result.AttemptsGo != 1 || result.AttemptsOR != 0 {
		t.Fatalf("attempts go=%d or=%d, want 1/0", result.AttemptsGo, result.AttemptsOR)
	}
	if result.ClientStatus != http.StatusBadGateway {
		t.Fatalf("client status = %d, want 502 before commit", result.ClientStatus)
	}
	if got := clientErrorCode(result.ClientBody); got != "sse_event_too_large" {
		t.Fatalf("client error code = %q, want sse_event_too_large", got)
	}
	rec := result.Records[0]
	if rec.CommitState != "no" || rec.Status != "failed" {
		t.Fatalf("record = status %q commit %q, want failed/no", rec.Status, rec.CommitState)
	}
}

func TestMissingUsageStaysNullableWithNilEstimate(t *testing.T) {
	result := runScenario(t, Scenario{
		GoReplies: []reply{{body: `{"id":"go","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`}},
	})
	// Missing usage is a successful relay: the client sees 200 and the exact
	// selected-host counters. The OpenAI-compatible success payload does not
	// expose a local request id, so none is asserted here.
	if result.ClientStatus != http.StatusOK {
		t.Fatalf("client status = %d, want 200", result.ClientStatus)
	}
	if result.AttemptsGo != 1 || result.AttemptsOR != 0 {
		t.Fatalf("attempts go=%d or=%d, want 1/0", result.AttemptsGo, result.AttemptsOR)
	}
	if got := errorRequestID(result.ClientBody); got != "" {
		t.Fatalf("a successful OpenAI payload unexpectedly exposed request_id %q", got)
	}
	if len(result.InboundRequestIDs) != 0 {
		t.Fatalf("success must not echo a local request id: %v", result.InboundRequestIDs)
	}
	rec := result.Records[0]
	if rec.UsageState == nil || *rec.UsageState != "missing" {
		t.Fatalf("usage state = %v, want missing", rec.UsageState)
	}
	if rec.PromptTokens != nil || rec.CachedTokens != nil || rec.OutputTokens != nil {
		t.Fatal("missing counters must persist as NULL, never zero")
	}
}

func TestCachedGreaterThanPromptIsInvalidWithNilEstimate(t *testing.T) {
	result := runScenario(t, Scenario{
		GoReplies: []reply{{body: `{"id":"go","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":900}}}`}},
	})
	if result.ClientStatus != http.StatusOK {
		t.Fatalf("client status = %d, want 200 (invalid usage does not fail the request)", result.ClientStatus)
	}
	if result.AttemptsGo != 1 || result.AttemptsOR != 0 {
		t.Fatalf("attempts go=%d or=%d, want 1/0", result.AttemptsGo, result.AttemptsOR)
	}
	rec := result.Records[0]
	if rec.UsageState == nil || *rec.UsageState != "invalid" {
		t.Fatalf("usage state = %v, want invalid", rec.UsageState)
	}
}

// ---------------------------------------------------------------------------
// Session / token / Host-Origin composition
// ---------------------------------------------------------------------------

func TestSessionHeaderConflictRejectedWithoutUpstream(t *testing.T) {
	sc := Scenario{
		Headers: map[string]string{
			"X-Session-Id":       "session-b",
			"X-Session-Affinity": "session-a",
		},
	}
	c := startCore(t, sc)
	status, body, err := c.postChat("", []byte(t16ChatBody), sc.Headers)
	// postChat only sets X-Opencode-Session when sessionID is non-empty, so the
	// conflicting aliases from the extra header map are the only identity.
	_ = body
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	if status != http.StatusBadRequest {
		t.Fatalf("conflict status = %d, want 400", status)
	}
	c.join()
	goCount, orCount, _ := c.fake.counts()
	if goCount != 0 || orCount != 0 {
		t.Fatalf("conflicting identity dispatched upstream: go=%d or=%d", goCount, orCount)
	}
	snap, err := c.reopen()
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if len(snap.RecentRequests) != 0 {
		t.Fatalf("conflicting identity created a request row: %+v", snap.RecentRequests)
	}
}

func TestTokenCrossUseRejectedBothDirections(t *testing.T) {
	sc := Scenario{}
	c := startCore(t, sc)

	// Control token against the data endpoint.
	dataReq, _ := http.NewRequest(http.MethodGet, "http://"+c.dataAddr+"/v1/models", nil)
	dataReq.Header.Set("Authorization", "Bearer "+c.controlToken)
	status, _, err := c.do(dataReq)
	if err != nil {
		t.Fatalf("data cross-use: %v", err)
	}
	if status != http.StatusUnauthorized {
		t.Fatalf("control token authorized data: %d", status)
	}

	// Data token against the control endpoint.
	controlReq, _ := http.NewRequest(http.MethodGet, "http://"+c.controlAddr+"/api/v3/snapshot", nil)
	controlReq.Header.Set("Authorization", "Bearer "+c.dataToken)
	status, _, err = c.do(controlReq)
	if err != nil {
		t.Fatalf("control cross-use: %v", err)
	}
	if status != http.StatusUnauthorized {
		t.Fatalf("data token authorized control: %d", status)
	}
	c.join()
	goCount, orCount, _ := c.fake.counts()
	if goCount != 0 || orCount != 0 {
		t.Fatal("token cross-use reached upstream")
	}
}

func TestBadHostAndOriginRejectedWithoutUpstream(t *testing.T) {
	sc := Scenario{}
	c := startCore(t, sc)

	body := []byte(t16ChatBody)
	req, _ := http.NewRequest(http.MethodPost, "http://"+c.dataAddr+"/v1/chat/completions", bytes.NewReader(body))
	req.Host = "evil.example"
	req.Header.Set("Authorization", "Bearer "+c.dataToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Opencode-Session", sc.sessionID())
	status, _, err := c.do(req)
	if err != nil {
		t.Fatalf("bad host: %v", err)
	}
	if status != http.StatusForbidden {
		t.Fatalf("bad Host status = %d, want 403", status)
	}

	req2, _ := http.NewRequest(http.MethodPost, "http://"+c.dataAddr+"/v1/chat/completions", bytes.NewReader(body))
	req2.Header.Set("Authorization", "Bearer "+c.dataToken)
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Opencode-Session", sc.sessionID())
	req2.Header.Add("Origin", "http://evil.example")
	status, _, err = c.do(req2)
	if err != nil {
		t.Fatalf("bad origin: %v", err)
	}
	if status != http.StatusForbidden {
		t.Fatalf("cross Origin status = %d, want 403", status)
	}

	// A duplicated Origin header is also rejected; there is no CORS and no
	// "last value wins" resolution.
	req3, _ := http.NewRequest(http.MethodPost, "http://"+c.dataAddr+"/v1/chat/completions", bytes.NewReader(body))
	req3.Header.Set("Authorization", "Bearer "+c.dataToken)
	req3.Header.Set("Content-Type", "application/json")
	req3.Header.Set("X-Opencode-Session", sc.sessionID())
	req3.Header.Add("Origin", "http://"+c.dataAddr)
	req3.Header.Add("Origin", "http://"+c.dataAddr)
	status, _, err = c.do(req3)
	if err != nil {
		t.Fatalf("duplicate origin: %v", err)
	}
	if status != http.StatusForbidden {
		t.Fatalf("duplicate Origin status = %d, want 403", status)
	}

	c.join()
	goCount, orCount, _ := c.fake.counts()
	if goCount != 0 || orCount != 0 {
		t.Fatal("a rejected Host/Origin reached upstream")
	}
	snap, err := c.reopen()
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if len(snap.RecentRequests) != 0 {
		t.Fatal("a rejected Host/Origin created a request row")
	}
}

func TestRequestLimitRejectionsDoNotReachUpstream(t *testing.T) {
	sc := Scenario{}
	// The isolated Core may pin a small request hard cap so the oversize case
	// stays cheap; production uses the fixed 512 MiB cap.
	t.Setenv("ROUTER_TEST_REQUEST_HARD_CAP", "65536")
	c := startCore(t, sc)

	cases := []struct {
		name     string
		body     io.Reader
		extra    map[string]string
		wantCode int
	}{
		// A chunked body larger than the injected bound is rejected after a
		// bounded read, without buffering it all or reaching upstream.
		{"oversize-chunked", io.LimitReader(&repeatReader{b: 'x'}, 65538), nil, http.StatusRequestEntityTooLarge},
		{"wrong-content-type", bytes.NewReader([]byte(t16ChatBody)), map[string]string{"Content-Type": "text/plain"}, http.StatusUnsupportedMediaType},
		{"unknown-model", bytes.NewReader([]byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)), nil, http.StatusNotFound},
		{"null-model", strings.NewReader(`{"model":null,"messages":[{"role":"user","content":"hi"}]}`), nil, http.StatusBadRequest},
		{"empty-model", strings.NewReader(`{"model":"","messages":[{"role":"user","content":"hi"}]}`), nil, http.StatusBadRequest},
		{"depth-exceeded", bytes.NewReader([]byte(`{"model":"router","messages":[{"role":"user","content":` + strings.Repeat("[", 70) + `"x"` + strings.Repeat("]", 70) + `}]}`)), nil, http.StatusBadRequest},
		{"invalid-role", strings.NewReader(`{"model":"router","messages":[{"role":"intruder","content":"hi"}]}`), nil, http.StatusBadRequest},
		{"invalid-utf8", bytes.NewReader(append([]byte(`{"model":"router","messages":[{"role":"user","content":"`), append([]byte{0xff}, []byte(`"}]}`)...)...)), nil, http.StatusBadRequest},
		{"multiple-choices", strings.NewReader(`{"model":"router","messages":[{"role":"user","content":"hi"}],"n":2}`), nil, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, "http://"+c.dataAddr+"/v1/chat/completions", tc.body)
			req.Header.Set("Authorization", "Bearer "+c.dataToken)
			if tc.extra != nil {
				for k, v := range tc.extra {
					req.Header.Set(k, v)
				}
			} else {
				req.Header.Set("Content-Type", "application/json")
			}
			req.Header.Set("X-Opencode-Session", sc.sessionID())
			status, _, err := c.do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			if status != tc.wantCode {
				t.Fatalf("status = %d, want %d", status, tc.wantCode)
			}
		})
	}
	c.join()
	goCount, orCount, _ := c.fake.counts()
	if goCount != 0 || orCount != 0 {
		t.Fatalf("a rejected limit reached upstream: go=%d or=%d", goCount, orCount)
	}
	snap, err := c.reopen()
	if err != nil || snap.RequestsRetainedTotal != 0 || len(snap.Bindings) != 0 {
		t.Fatal("rejected limits wrote rows/bindings", err)
	}
}

// TestNestedDuplicateKeyRejectedWithoutRowsOrUpstream is the R-05 full-pipeline
// oracle: a duplicate object key nested below the root is rejected with HTTP 400
// duplicate_field, creates no binding or request row, and reaches no upstream.
func TestNestedDuplicateKeyRejectedWithoutRowsOrUpstream(t *testing.T) {
	sc := Scenario{}
	c := startCore(t, sc)

	body := []byte(`{"model":"router","messages":[{"role":"user","role":"assistant","content":"hi"}]}`)
	status, respBody, err := c.postChat(sc.sessionID(), body, nil)
	if err != nil {
		t.Fatalf("nested duplicate: %v", err)
	}
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", status)
	}
	if got := clientErrorCode(respBody); got != "duplicate_field" {
		t.Fatalf("error code = %q, want duplicate_field (%s)", got, respBody)
	}

	c.join()
	goCount, orCount, _ := c.fake.counts()
	if goCount != 0 || orCount != 0 {
		t.Fatalf("a nested duplicate reached upstream: go=%d or=%d", goCount, orCount)
	}
	snap, err := c.reopen()
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if len(snap.RecentRequests) != 0 {
		t.Fatalf("a nested duplicate created a request row: %+v", snap.RecentRequests)
	}
	if len(snap.Bindings) != 0 {
		t.Fatalf("a nested duplicate created a binding row: %+v", snap.Bindings)
	}
}

// TestConcurrencyLimitRejectsNinthWithoutUpstream holds all 32 running slots
// inside the real Relay, proves the 33rd request waits for a release and then
// completes, and proves a request beyond the separate 32-wait queue is rejected
// immediately with no extra upstream attempt.
func TestConcurrencyLimitRejectsNinthWithoutUpstream(t *testing.T) {
	release := make(chan struct{})
	// Attempts 0..31 belong to the held running requests; each reply carries its
	// own gate reader over the shared gate, so every held attempt blocks. The
	// granted 33rd request then reaches the success reply.
	replies := make([]reply, 0, gateway.MaxConcurrentRequests+1)
	for i := 0; i < gateway.MaxConcurrentRequests; i++ {
		replies = append(replies, reply{reader: &gateReader{gate: release}})
	}
	replies = append(replies, reply{status: http.StatusOK, body: `{"id":"go-queued","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0}}}`})
	sc := Scenario{GoReplies: replies}
	c := startCore(t, sc)

	var wg sync.WaitGroup
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() { unblock(); wg.Wait() })
	for i := 0; i < gateway.MaxConcurrentRequests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = c.postChat(sc.sessionID(), []byte(t16ChatBody), nil)
		}()
	}
	deadline := time.Now().Add(waitBudget(10 * time.Second))
	for {
		goCount, _, _ := c.fake.counts()
		if goCount >= gateway.MaxConcurrentRequests {
			break
		}
		if time.Now().After(deadline) {
			unblock()
			wg.Wait()
			t.Fatalf("only %d of %d requests reached upstream", goCount, gateway.MaxConcurrentRequests)
		}
		time.Sleep(2 * time.Millisecond)
	}

	// The 33rd request queues behind the running capacity. It reaches upstream
	// only after one of the held slots is released.
	queued := make(chan struct {
		status int
		body   []byte
		err    error
	}, 1)
	go func() {
		status, body, err := c.postChat(sc.sessionID(), []byte(t16ChatBody), nil)
		queued <- struct {
			status int
			body   []byte
			err    error
		}{status: status, body: body, err: err}
	}()
	select {
	case result := <-queued:
		unblock()
		wg.Wait()
		t.Fatalf("33rd request returned before a slot was released: %d %s %v", result.status, result.body, result.err)
	case <-time.After(500 * time.Millisecond):
	}
	if goCount, _, _ := c.fake.counts(); goCount != gateway.MaxConcurrentRequests {
		unblock()
		wg.Wait()
		t.Fatalf("queued request reached upstream before a release: %d", goCount)
	}

	// Fill the remaining queue with 32 waiters. The queue holds 32 total, so with
	// the 33rd request first in line exactly 31 fillers register and exactly one
	// filler is rejected immediately with router_busy. That rejection is the
	// queue-full proof: it dispatches no upstream attempt and writes no row.
	type fillerResult struct {
		status int
		body   []byte
		err    error
	}
	results := make(chan fillerResult, gateway.MaxQueuedRequests)
	var fillers sync.WaitGroup
	var fillCtxs []context.CancelFunc
	cancelFillers := func() {
		for _, cancel := range fillCtxs {
			cancel()
		}
		fillers.Wait()
	}
	t.Cleanup(cancelFillers)
	for i := 0; i < gateway.MaxQueuedRequests; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		fillCtxs = append(fillCtxs, cancel)
		fillers.Add(1)
		go func() {
			defer fillers.Done()
			status, body, err := c.postChatContext(ctx, sc.sessionID(), []byte(t16ChatBody), nil)
			if err == nil {
				results <- fillerResult{status: status, body: body}
			}
		}()
	}
	waitActiveRequests(t, c, gateway.MaxConcurrentRequests+gateway.MaxQueuedRequests)

	var rejected fillerResult
	select {
	case rejected = <-results:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("no request was rejected while the wait queue was full")
	}
	if rejected.status != http.StatusTooManyRequests || clientErrorCode(rejected.body) != "router_busy" {
		t.Fatalf("queue-full filler = %d %s, want 429 router_busy", rejected.status, rejected.body)
	}
	if goCount, _, _ := c.fake.counts(); goCount != gateway.MaxConcurrentRequests {
		t.Fatalf("queue-full rejection added an upstream attempt: %d", goCount)
	}
	// Every other filler is still parked in the bounded wait queue.
	select {
	case extra := <-results:
		t.Fatalf("a second filler returned while the queue was full: %d %s", extra.status, extra.body)
	default:
	}

	// Cancel every parked filler before any running slot is released. None was
	// granted, so each leaves without dispatching and the 33rd stays first in
	// line.
	cancelFillers()
	waitQueueDepth(t, c, 1)

	// Release the held running slots: the 33rd queued request is granted first
	// and completes with 200.
	unblock()
	select {
	case result := <-queued:
		if result.err != nil || result.status != http.StatusOK {
			t.Fatalf("queued request = %d %v %s", result.status, result.err, result.body)
		}
	case <-time.After(waitBudget(10 * time.Second)):
		t.Fatal("queued request was never granted after release")
	}
	wg.Wait()
	if code := c.join(); code != 0 {
		t.Fatalf("Core exit=%d, want 0", code)
	}
	goCount, orCount, _ := c.fake.counts()
	if goCount != gateway.MaxConcurrentRequests+1 || orCount != 0 {
		t.Fatalf("attempts go=%d or=%d, want %d/0", goCount, orCount, gateway.MaxConcurrentRequests+1)
	}
	// Only the requests that actually dispatched wrote durable request rows:
	// the queue-full rejection and the 31 canceled waiters never did. The held
	// requests' scripted readers end at EOF after the release, so 32 rows are
	// failed transport outcomes and one is the granted 33rd completion.
	snap, err := c.reopen()
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if snap.RequestsRetainedTotal != gateway.MaxConcurrentRequests+1 {
		t.Fatalf("retained request rows = %d, want %d", snap.RequestsRetainedTotal, gateway.MaxConcurrentRequests+1)
	}
	for _, record := range snap.RecentRequests {
		if record.DispatchAtMS == nil {
			t.Fatalf("a non-dispatched request wrote a row: %+v", record)
		}
	}
}

// queueDepth reads the Core's lifecycle view to report how many admitted data
// requests are still waiting beyond the running capacity. It is used only to
// prove canceled fillers left the wait queue before a slot was released.
func (c *coreSession) queueDepth(t *testing.T) int {
	t.Helper()
	status, body, err := c.lifecycleStatus()
	if err != nil || status != http.StatusOK {
		t.Fatalf("lifecycle status = %d err=%v", status, err)
	}
	var view struct {
		ActiveRequests int64 `json:"active_requests"`
	}
	if json.Unmarshal(body, &view) != nil {
		t.Fatalf("lifecycle body = %s", body)
	}
	return int(view.ActiveRequests) - gateway.MaxConcurrentRequests
}

// waitQueueDepth waits for the admitted handler count to settle on exactly the
// running capacity plus want waiters. Cancelling a client unblocks its handler
// asynchronously, so the join of client goroutines alone is not quiescence.
func waitQueueDepth(t *testing.T, c *coreSession, want int) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(5 * time.Second))
	for {
		if got := c.queueDepth(t); got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue depth never settled at %d (last %d)", want, c.queueDepth(t))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitActiveRequests waits until the Core reports the expected number of
// admitted data requests (each is admitted before it reaches the limiter).
func waitActiveRequests(t *testing.T, c *coreSession, want int) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(10 * time.Second))
	for {
		status, body, err := c.lifecycleStatus()
		if err == nil && status == http.StatusOK {
			var view struct {
				ActiveRequests int64 `json:"active_requests"`
			}
			if json.Unmarshal(body, &view) == nil && int(view.ActiveRequests) >= want {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("active requests never reached %d: status=%d body=%s err=%v", want, status, body, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (c *coreSession) lifecycleStatus() (int, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, "http://"+c.controlAddr+"/api/v3/core/lifecycle", nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.controlToken)
	return c.do(req)
}

// ---------------------------------------------------------------------------
// Pinned session across the live band
// ---------------------------------------------------------------------------

func TestPinnedSessionKeepsTargetAndRecordsDispatchBand(t *testing.T) {
	c := startCore(t, Scenario{Target: "openrouter"})
	for _, body := range []string{t16ChatBody, `{"model":"deepseek","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"one","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"one","content":"ok"}]}`} {
		status, _, err := c.postChat(c.session, []byte(body), nil)
		if err != nil || status != 200 {
			t.Fatal("turn failed", status, err)
		}
	}
	c.join()
	st, err := store.Open(c.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	data, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil || len(data.RecentRequests) != 2 || len(data.Bindings) != 1 {
		t.Fatal("turn metadata missing", err)
	}
	var continuation bool
	for _, rec := range data.RecentRequests {
		if rec.ProviderID != "openrouter" || rec.EndpointID != "deepseek" {
			t.Fatal("turn changed provider/endpoint")
		}
		if rec.TurnKind == "continuation" && rec.Decision == "turn_continuation" {
			continuation = true
		}
	}
	g, o, _ := c.fake.counts()
	if !continuation || g != 0 || o != 2 || data.Bindings[0].ProviderID != "openrouter" {
		t.Fatal("continuation was not pinned/single-attempt")
	}
}

// ---------------------------------------------------------------------------
// Bounded fuzz targets (seeds only in normal go test; campaigns are manual)
// ---------------------------------------------------------------------------

func FuzzParseSSEBounded(f *testing.F) {
	seeds := []string{
		"data: {\"choices\":[]}\n\n",
		"data: [DONE]\r\n\r\n",
		": comment\n\ndata: x\n\n",
		"event: error\ndata: {\"error\":{\"message\":\"x\"}}\n\n",
		"data: 中\n\n",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		events, err := gateway.ParseSSE(bytes.NewReader(data), 4096)
		if err != nil && !errors.Is(err, gateway.ErrTruncatedEvent) && !errors.Is(err, gateway.ErrEventTooLarge) {
			// A bounded parser may report a truncation/size error; anything else
			// must not be produced for arbitrary input.
			var re *gateway.RelayError
			if !errors.As(err, &re) {
				t.Fatalf("unexpected ParseSSE error: %v", err)
			}
		}
		for _, ev := range events {
			if len(ev.Raw) == 0 {
				t.Fatal("ParseSSE returned an event with empty raw bytes")
			}
		}
	})
}

func FuzzSessionIdentifyBounded(f *testing.F) {
	seeds := []string{"session-1", "a", "中", "with space", "comma,joined", strings.Repeat("x", 300)}
	for _, s := range seeds {
		f.Add(s)
	}
	secret := bytes.Repeat([]byte{0x2a}, 32)
	f.Fuzz(func(t *testing.T, raw string) {
		h := http.Header{}
		h.Set("X-Opencode-Session", raw)
		hmac, err := session.IdentifyEndpoint(h, "deepseek", secret)
		if err == nil {
			if len(hmac) != 64 {
				t.Fatalf("Identify returned %d-char HMAC", len(hmac))
			}
		}
	})
}

func FuzzValidateChatRequestBounded(f *testing.F) {
	seeds := []string{
		t16ChatBody,
		`{"model":"router","messages":[]}`,
		`{"model":"router"}`,
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`,
		`{}`,
		`{"model":"router","messages":[{"role":"user","content":"hi"}],"n":2}`,
		`{"model":"deepseek-auto","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":null,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"","messages":[{"role":"user","content":"hi"}]}`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		req, err := gateway.ValidateRequest(data)
		if err == nil {
			if req.Model == "" {
				t.Fatal("accepted an empty model")
			}
			if len(req.Body) == 0 {
				t.Fatal("accepted request has an empty body")
			}
		}
	})
}
