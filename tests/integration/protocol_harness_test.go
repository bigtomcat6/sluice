package integration

// Real-Core harness for the five conversation protocols. Every fixture owns an
// isolated HOME, private state directory, SQLite database, configuration file,
// data/control listeners and one httptest upstream. Requests enter through the
// production data listener and traverse the real admission, session, privacy,
// conversion, relay and persistence path. There is deliberately no Dispatch or
// codec shortcut here.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

const (
	protocolProviderKey = "synthetic-protocol-key"
	protocolWireModel   = "wire-large"
	protocolPublicModel = "large"
	protocolRouteID     = "build"
	protocolSessionID   = "PROTOCOL_CORE_SESSION"
)

// protocolSend is one upstream request observed by the owned fake. Header and
// Body are deep copies; callers may retain them after later sends.
type protocolSend struct {
	URL    string
	Header http.Header
	Body   []byte
}

// protocolFake is a loopback upstream with a replaceable response script.
// T24-T26 consume SetReply and Sends and never edit this file.
type protocolFake struct {
	URL string

	mu    sync.Mutex
	reply func(http.ResponseWriter, *http.Request)
	sends []protocolSend
	srv   *http.Server
	done  chan struct{}
}

func newProtocolFake(t testing.TB) *protocolFake {
	t.Helper()
	f := &protocolFake{done: make(chan struct{})}
	srv := &http.Server{Handler: http.HandlerFunc(f.serve)}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.srv = srv
	f.URL = "http://" + ln.Addr().String()
	go func() {
		defer close(f.done)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() { f.close() })
	return f
}

func (f *protocolFake) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20+1))
	if err != nil {
		http.Error(w, `{"error":"synthetic upstream read failure"}`, http.StatusInternalServerError)
		return
	}
	header := r.Header.Clone()
	f.mu.Lock()
	f.sends = append(f.sends, protocolSend{URL: r.URL.String(), Header: header, Body: bytes.Clone(body)})
	reply := f.reply
	f.mu.Unlock()
	// Keep the request body readable by the response script as well as by Sends.
	r.Body = io.NopCloser(bytes.NewReader(body))
	if reply == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"synthetic upstream has no reply"}}`)
		return
	}
	reply(w, r)
}

// SetReply installs the response script. A nil reply restores the explicit
// synthetic 500. The function runs outside the fake's lock.
func (f *protocolFake) SetReply(reply func(http.ResponseWriter, *http.Request)) {
	f.mu.Lock()
	f.reply = reply
	f.mu.Unlock()
}

// Sends returns owned copies of every upstream request in arrival order.
func (f *protocolFake) Sends() []protocolSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]protocolSend, len(f.sends))
	for i, send := range f.sends {
		out[i] = protocolSend{URL: send.URL, Header: send.Header.Clone(), Body: bytes.Clone(send.Body)}
	}
	return out
}

func (f *protocolFake) close() {
	if f.srv != nil {
		_ = f.srv.Close()
		<-f.done
	}
}

// protocolCoreFixture owns exactly one running Core and its upstream. Addresses
// and the HTTP client stay valid across Restart; only the foreground Core
// process is replaced.
type protocolCoreFixture struct {
	ConfigPath   string
	StateDir     string
	DataAddr     string
	ControlAddr  string
	DataToken    string
	ControlToken string
	Client       *http.Client
	Upstream     *protocolFake

	t      testing.TB
	root   string
	stdout *syncBuffer
	stderr *syncBuffer

	mu       sync.Mutex
	doc      credentials.RouterDocument
	cancel   context.CancelFunc
	done     chan int
	stopping bool
	// expectedStopExit lets a case that deliberately leaves degraded telemetry
	// pending assert the safe degraded shutdown instead of a clean exit. It is
	// zero for every ordinary fixture.
	expectedStopExit int
}

// newProtocolCore builds the complete v6 document for the requested inbound
// entry (which only checks the fixture contract; routing is target-selected)
// and outbound provider protocol, then starts the real Core.
func newProtocolCore(t testing.TB, in, out protocol.ID) *protocolCoreFixture {
	t.Helper()
	return newProtocolCoreWithModel(t, in, out, protocolWireModel)
}

// newProtocolCoreWithModel is newProtocolCore with the provider's upstream
// wire model selected by the caller. It still starts the real Core and writes
// the routing document before boot, so a fixture's upstream_model is the route
// fact rather than a later control update.
func newProtocolCoreWithModel(t testing.TB, in, out protocol.ID, upstreamModel string) *protocolCoreFixture {
	t.Helper()
	return newProtocolCoreWithModelRead(t, in, out, upstreamModel, protocolReadDefault)
}

// newProtocolCoreWithModelRead is newProtocolCoreWithModel with a test-only
// outbound read boundary. The boundary wraps the Core's upstream response body,
// so the decoder sees deterministic read sizes instead of relying on TCP write
// or flush timing.
func newProtocolCoreWithModelRead(t testing.TB, in, out protocol.ID, upstreamModel string, readMode protocolReadMode) *protocolCoreFixture {
	t.Helper()
	if _, err := protocol.Parse(string(in)); err != nil {
		t.Fatalf("inbound protocol: %v", err)
	}
	if _, err := protocol.Parse(string(out)); err != nil {
		t.Fatalf("outbound protocol: %v", err)
	}
	if upstreamModel == "" {
		t.Fatal("upstream model is required")
	}
	coreTransportMu.Lock()
	released := false
	release := func() {
		if !released {
			released = true
			coreTransportMu.Unlock()
		}
	}
	t.Cleanup(release)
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
	t.Setenv("PROTOCOL_FAKE_KEY", protocolProviderKey)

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
	upstream := newProtocolFake(t)
	dataAddr, controlAddr := protocolFreeLoopback(t), protocolFreeLoopback(t)
	for controlAddr == dataAddr {
		// Each probe port is released before the next bind, so the OS may
		// return the same ephemeral port twice; CompileGraph rejects that pair.
		controlAddr = protocolFreeLoopback(t)
	}
	f := &protocolCoreFixture{
		ConfigPath:   filepath.Join(root, "config.toml"),
		StateDir:     stateDir,
		DataAddr:     dataAddr,
		ControlAddr:  controlAddr,
		DataToken:    protocolDataToken,
		ControlToken: protocolControlToken,
		Upstream:     upstream,
		Client:       &http.Client{Transport: noProxyTransport(http.DefaultTransport), Timeout: waitBudget(10 * time.Second)},
		t:            t,
		root:         root,
		doc:          protocolRouterDocumentWithModel(out, protocolBaseURL(out, upstream.URL), upstreamModel),
	}
	if _, err := credentials.WriteRouter(filepath.Join(stateDir, "router.json"), f.doc); err != nil {
		t.Fatal(err)
	}
	restoreTransport := func() {}
	if readMode != protocolReadDefault {
		base := noProxyTransport(http.DefaultTransport)
		f.Client.Transport = base
		previous := http.DefaultTransport
		http.DefaultTransport = &protocolReadTransport{base: base, mode: readMode, upstream: out}
		restoreTransport = func() { http.DefaultTransport = previous }
	}
	t.Cleanup(func() {
		f.stop(t)
		upstream.close()
		restoreTransport()
		release()
	})
	f.start(t)
	return f
}

// protocolDataToken and protocolControlToken reuse the established printable
// integration secrets; they never leave the isolated fixture.
const (
	protocolDataToken    = t16DataToken
	protocolControlToken = t16ControlToken
)

func protocolFreeLoopback(t testing.TB) string {
	t.Helper()
	return reserveLoopbackAddrs(t, 1)[0]
}

func protocolBaseURL(out protocol.ID, upstream string) string {
	switch out {
	case protocol.OpenAIChat, protocol.OpenAIResponses, protocol.SystemOne, protocol.OpenAIDecisions:
		return upstream + "/v1"
	case protocol.Gemini, protocol.GeminiDecisions:
		return upstream + "/v1beta"
	case protocol.OpenRouterDecisions:
		return upstream + "/api"
	default:
		return upstream
	}
}

func protocolRouterDocument(out protocol.ID, base string) credentials.RouterDocument {
	return protocolRouterDocumentWithModel(out, base, protocolWireModel)
}

// protocolRouterDocumentWithModel is the same synthetic document with an
// explicit upstream wire model for the provider.
func protocolRouterDocumentWithModel(out protocol.ID, base, upstreamModel string) credentials.RouterDocument {
	images := out == protocol.OpenAIChat || out == protocol.OpenAIResponses || out == protocol.AnthropicMessages || out == protocol.Gemini
	provider := func(id string) credentials.RouterProvider {
		return credentials.RouterProvider{
			ID:       id,
			Name:     "Synthetic " + id,
			Protocol: out,
			BaseURL:  base,
			Auth:     credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "PROTOCOL_FAKE_KEY"},
			Models:   []credentials.RouterProviderModel{{Model: protocolPublicModel, Upstream: upstreamModel}},
		}
	}
	return credentials.RouterDocument{
		Version: credentials.RouterVersionCurrent,
		Models: []credentials.RouterModel{{
			ID: protocolPublicModel, Name: "Synthetic Large",
			ContextLimit: 1_000_000, OutputLimit: 384_000,
			Capabilities: &credentials.CapabilityValues{Images: &images},
		}},
		Providers: []credentials.RouterProvider{provider("target"), provider("backup")},
		Links: []credentials.RouterLink{{
			ID:       protocolRouteID,
			Models:   []string{protocolPublicModel},
			Model:    protocolPublicModel,
			Route:    []routepolicy.Card{{Provider: "target"}, {Provider: "backup"}},
			Attempts: 1,
		}},
		Retired: credentials.RouterRetired{Providers: []string{}},
	}
}

func (f *protocolCoreFixture) writeServerConfig(t testing.TB) {
	t.Helper()
	raw := fmt.Sprintf("schema_version = 4\n[server]\ndata_addr = %q\ncontrol_addr = %q\n", f.DataAddr, f.ControlAddr)
	if err := os.WriteFile(f.ConfigPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
}

func (f *protocolCoreFixture) start(t testing.TB) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeServerConfig(t)
	f.stdout, f.stderr = &syncBuffer{}, &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	f.cancel = cancel
	f.done = make(chan int, 1)
	go func() {
		f.done <- runInPrivacyContainer(ctx, []string{"--config", f.ConfigPath, "--state-dir", f.StateDir, "serve"}, f.stdout, f.stderr, f.root)
	}()
	deadline := time.Now().Add(waitBudget(15 * time.Second))
	for time.Now().Before(deadline) {
		if strings.Contains(f.stdout.String(), "sluice serving") {
			return
		}
		select {
		case code := <-f.done:
			f.done <- code
			t.Fatalf("Core exited during startup: exit=%d stderr=%s", code, f.stderr.String())
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if f.done != nil {
		select {
		case <-f.done:
		case <-time.After(waitBudget(15 * time.Second)):
			t.Errorf("Core did not exit after a startup timeout")
		}
	}
	t.Fatalf("Core start timeout; stderr=%s", f.stderr.String())
}

// Stop gracefully joins this fixture's Core. It is idempotent and safe to call
// before Restart or from cleanup.
func (f *protocolCoreFixture) Stop() {
	f.stop(f.t)
}

func (f *protocolCoreFixture) stop(t testing.TB) {
	t.Helper()
	// Retire keep-alive connections on every exit path: once the foreground
	// Core is gone, a request written on one of its pooled connections races a
	// dead or reset peer socket, and net/http does not replay a POST.
	defer f.Client.CloseIdleConnections()
	f.mu.Lock()
	if f.stopping || f.cancel == nil {
		f.mu.Unlock()
		return
	}
	f.stopping = true
	cancel, done := f.cancel, f.done
	f.mu.Unlock()

	cancel()
	select {
	case code := <-done:
		logs := f.stderr.String()
		if code != f.expectedStopExit {
			t.Errorf("Core shutdown exit=%d want=%d stderr=%s", code, f.expectedStopExit, logs)
		}
		if f.expectedStopExit != 0 {
			const shutdownMessage = "sluice: the router did not stop cleanly\n"
			if !strings.HasSuffix(logs, shutdownMessage) {
				t.Errorf("missing safe degraded-shutdown diagnostic for exit=%d", f.expectedStopExit)
			}
			logs = strings.TrimSuffix(logs, shutdownMessage)
		}
		assertSafeCoreLogs(t, logs)
	case <-time.After(waitBudget(15 * time.Second)):
		// Errorf, not Fatal: cleanup must still close the owned upstream and
		// release the package transport lock so one broken fixture cannot wedge
		// every later test.
		t.Errorf("Core join timeout")
		return
	}
	f.mu.Lock()
	f.cancel, f.done, f.stopping = nil, nil, false
	f.mu.Unlock()
}

// Restart stops the current foreground Core and starts a fresh one over the
// same private state, configuration and owned upstream.
func (f *protocolCoreFixture) Restart(t testing.TB) {
	t.Helper()
	f.stop(t)
	f.start(t)
}

// A restart must never let the new Core's first request reuse an HTTP/1.1
// connection that belonged to the stopped Core. The stopped incarnation's
// socket is gone, so a request written on the pooled connection either fails
// with a read-side "connection reset by peer" (net/http does not replay a POST)
// or reaches a peer that cannot answer it. stoppedCoreStall pins the exact
// window: net/http hands the connection back to the idle pool and then peeks
// for the next response, and the peek's EOF is withheld, so the read loop has
// not retired the connection yet. Retiring the client's idle connections in
// stop closes that connection before the new Core starts.
func TestProtocolRestartDropsStoppedConnections(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	stall := installStoppedCoreStall(t, f)
	setJSONReply(t, f, []byte(`{"id":"chatcmpl-restart","object":"chat.completion","created":1,"model":"wire-large","choices":[{"index":0,"message":{"role":"assistant","content":"restart probe"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	body := wireJSON(map[string]any{
		"model": protocolRouteID, "stream": false,
		"messages": []any{map[string]any{"role": "user", "content": "restart connection probe"}},
	})
	status, raw := protocolTracedPost(t, f, body, &httptrace.ClientTrace{
		// A successful PutIdleConn means the connection is pooled and about to
		// be peeked: withhold that one EOF so the stop leaves it pooled.
		PutIdleConn: func(err error) {
			if err == nil {
				stall.withhold()
			}
		},
	})
	if status != http.StatusOK {
		t.Fatalf("warm request status=%d body=%s", status, raw)
	}

	f.Stop()
	select {
	case <-stall.held:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("the client did not keep the stopped Core's connection pooled")
	}
	f.Restart(t)

	var reused atomic.Bool
	status, raw = protocolTracedPost(t, f, body, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Reused {
				reused.Store(true)
				// Let the withheld read reach the kernel instead of hanging;
				// the reuse is the failure under test, not the error text.
				stall.releaseHeld()
			}
		},
	})
	if reused.Load() {
		t.Fatalf("request after restart reused a connection from the stopped Core: body=%s", raw)
	}
	if status != http.StatusOK {
		t.Fatalf("request after restart status=%d body=%s", status, raw)
	}
}

// protocolTracedPost sends one data request through the fixture client and
// returns the status and body. A transport error fails the test.
func protocolTracedPost(t testing.TB, f *protocolCoreFixture, body []byte, trace *httptrace.ClientTrace) (int, []byte) {
	t.Helper()
	ctx := httptrace.WithClientTrace(context.Background(), trace)
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+f.DataAddr+protocolRoutes(protocol.OpenAIChat, false), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range protocolHeaders(protocol.OpenAIChat, protocolSessionID) {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		t.Fatalf("POST through the fixture client: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20+1))
	if err != nil {
		t.Fatalf("POST through the fixture client body: %v", err)
	}
	return resp.StatusCode, raw
}

// installStoppedCoreStall wraps only the first dial to the fixture's data
// address. Later dials stay ordinary, so a restarted Core is reachable while
// the pre-restart connection is still observable.
func installStoppedCoreStall(t testing.TB, f *protocolCoreFixture) *stoppedCoreStall {
	t.Helper()
	base, ok := f.Client.Transport.(*http.Transport)
	if !ok || base.DialContext == nil {
		t.Fatal("fixture client does not use a dialing *http.Transport")
	}
	stall := &stoppedCoreStall{dataAddr: f.DataAddr, held: make(chan struct{})}
	transport := base.Clone()
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil || addr != stall.dataAddr {
			return conn, err
		}
		return stall.admit(conn), nil
	}
	f.Client.Transport = transport
	return stall
}

// stoppedCoreStall owns the first data connection and the withheld idle EOF.
type stoppedCoreStall struct {
	dataAddr string
	// held closes once the idle EOF is actually being withheld.
	held chan struct{}

	mu      sync.Mutex
	first   *stalledIdleConn
	release sync.Once
}

func (s *stoppedCoreStall) admit(conn net.Conn) net.Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.first != nil {
		return conn
	}
	s.first = &stalledIdleConn{Conn: conn, release: make(chan struct{}), closed: make(chan struct{}), held: s.held}
	return s.first
}

// withhold arms the next idle EOF for holding. It runs in the transport's read
// loop, at the moment the connection returns to the idle pool.
func (s *stoppedCoreStall) withhold() {
	s.mu.Lock()
	conn := s.first
	s.mu.Unlock()
	if conn != nil {
		conn.holdNextEOF.Store(true)
	}
}

func (s *stoppedCoreStall) releaseHeld() {
	s.release.Do(func() {
		s.mu.Lock()
		conn := s.first
		s.mu.Unlock()
		if conn != nil {
			close(conn.release)
		}
	})
}

// stalledIdleConn withholds one EOF after its peer closed: net/http then keeps
// the connection in the idle pool, which is exactly the state a request can
// still be dispatched on.
type stalledIdleConn struct {
	net.Conn
	holdNextEOF atomic.Bool
	release     chan struct{}
	closed      chan struct{}
	held        chan struct{}
	holdOnce    sync.Once
	closeOnce   sync.Once
}

func (c *stalledIdleConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if errors.Is(err, io.EOF) && c.holdNextEOF.CompareAndSwap(true, false) {
		c.holdOnce.Do(func() { close(c.held) })
		select {
		case <-c.release:
			// Everything the kernel reports now is what a real request on a
			// connection whose peer is gone would see.
			return c.Conn.Read(p)
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	return n, err
}

func (c *stalledIdleConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// Do sends one absolute request through the fixture's private HTTP client. The
// caller owns the request headers and URI; nothing is inferred.
func (f *protocolCoreFixture) Do(t testing.TB, addr, method, uri string, header http.Header, body []byte) (int, http.Header, []byte) {
	t.Helper()
	status, respHeader, raw, err := f.DoRaw(t, addr, method, uri, header, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, uri, err)
	}
	return status, respHeader, raw
}

// DoRaw is Do without fatal conversion of transport or truncated-body errors.
// Lifecycle tests use it when a committed stream may be aborted.
func (f *protocolCoreFixture) DoRaw(t testing.TB, addr, method, uri string, header http.Header, body []byte) (int, http.Header, []byte, error) {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+addr+uri, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	for name, values := range header {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20+1))
	return resp.StatusCode, resp.Header.Clone(), raw, readErr
}

// Control performs one authenticated control request.
func (f *protocolCoreFixture) Control(t testing.TB, method, uri string, body []byte) (int, []byte) {
	t.Helper()
	header := http.Header{"Authorization": {"Bearer " + f.ControlToken}, "Content-Type": {"application/json"}}
	status, _, raw := f.Do(t, f.ControlAddr, method, uri, header, body)
	return status, raw
}

// Configure applies a real control GET/PUT cycle to the fixture's v6 document.
// The revision is observed from GET and the complete model/provider/link lists
// are required on PUT. Schedules and groups are omitted, which preserves them.
func (f *protocolCoreFixture) Configure(t testing.TB, mutate func(*credentials.RouterDocument)) {
	t.Helper()
	status, raw := f.Control(t, "GET", "/api/v3/config", nil)
	if status != 200 {
		t.Fatalf("config GET status=%d body=%s", status, raw)
	}
	var published control.ConfigDocument
	if err := json.Unmarshal(raw, &published); err != nil || published.RouterVersion != credentials.RouterVersionCurrent {
		t.Fatalf("config GET document: %v %s", err, raw)
	}
	f.mu.Lock()
	blob, err := json.Marshal(f.doc)
	f.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var next credentials.RouterDocument
	if err := json.Unmarshal(blob, &next); err != nil {
		t.Fatal(err)
	}
	mutate(&next)
	update, err := json.Marshal(control.ConfigUpdate{
		RouterVersion:         credentials.RouterVersionCurrent,
		BaseRevision:          published.Revision,
		Models:                next.Models,
		Providers:             next.Providers,
		Links:                 next.Links,
		MaxConcurrentRequests: next.MaxConcurrentRequests,
	})
	if err != nil {
		t.Fatal(err)
	}
	status, raw = f.Control(t, "PUT", "/api/v3/config", update)
	if status != 200 {
		t.Fatalf("config PUT status=%d body=%s", status, raw)
	}
	var receipt control.ConfigResult
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.Revision == "" || receipt.Revision == published.Revision {
		t.Fatalf("config PUT receipt: %v %s", err, raw)
	}
	f.mu.Lock()
	f.doc = next
	f.mu.Unlock()
}

// protocolDescriptorsByFamily returns the registered protocols of one family
// in stable order. Conversation matrices stay at the original five pairs and
// never grow to include the decision entry.
func protocolDescriptorsByFamily(family protocol.Family) []protocol.Descriptor {
	all := protocol.All()
	out := make([]protocol.Descriptor, 0, len(all))
	for _, descriptor := range all {
		if descriptor.Family == family {
			out = append(out, descriptor)
		}
	}
	return out
}

// protocolConversationDescriptors is the fixed five-protocol conversation set
// used by conversion, privacy and observation matrices.
func protocolConversationDescriptors() []protocol.Descriptor {
	return protocolDescriptorsByFamily(protocol.FamilyConversation)
}

// protocolRoutes returns the exact production inbound URI for one protocol and
// stream mode.
func protocolRoutes(in protocol.ID, stream bool) string {
	switch in {
	case protocol.OpenAIChat:
		return "/v1/chat/completions"
	case protocol.OpenAIResponses:
		return "/v1/responses"
	case protocol.AnthropicMessages:
		return "/v1/messages"
	case protocol.Gemini:
		if stream {
			return "/v1beta/models/" + protocolRouteID + ":streamGenerateContent?alt=sse"
		}
		return "/v1beta/models/" + protocolRouteID + ":generateContent"
	case protocol.Ollama:
		return "/api/chat"
	case protocol.SystemOne:
		return "/v1/systemone"
	case protocol.OpenAIDecisions:
		return "/v1/decisions"
	case protocol.GeminiDecisions:
		return "/v1beta/decisions"
	case protocol.OpenRouterDecisions:
		return "/api/alpha/decisions"
	}
	return ""
}

// protocolHeaders supplies the protocol-native data carrier and the mandatory
// session alias. All values are synthetic.
func protocolHeaders(in protocol.ID, session string) http.Header {
	h := http.Header{
		"Content-Type": {"application/json"},
		"X-Session-Id": {session},
	}
	switch in {
	case protocol.AnthropicMessages:
		h.Set("x-api-key", protocolDataToken)
		h.Set("anthropic-version", "2023-06-01")
	case protocol.Gemini:
		h.Set("x-goog-api-key", protocolDataToken)
	default:
		h.Set("Authorization", "Bearer "+protocolDataToken)
	}
	return h
}

// SendClient performs one complete data-plane request for the fixture input
// protocol and returns the status, headers and body.
func (f *protocolCoreFixture) SendClient(t testing.TB, in protocol.ID, stream bool, session string, body []byte) (int, http.Header, []byte) {
	t.Helper()
	return f.Do(t, f.DataAddr, "POST", protocolRoutes(in, stream), protocolHeaders(in, session), body)
}
