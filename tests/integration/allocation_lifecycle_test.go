// Offline lifecycle acceptance for allocation routing: shared provider
// capacity across routes, the first-admission CAS and rule-epoch fence, the
// capacity/exit races of a frozen target, and terminal finalization recovery.
//
// Every subtest owns an isolated real Core with a synthetic HOME/config/state
// tree, env-referenced credentials and loopback fake upstreams. Only the real
// parser, dispatcher, capacity engine, session, store and control chain is
// exercised; no assertion reimplements the selector or classifier. Faults use
// the existing SQLite trigger and file-driven test clock seams. Every helper is
// t35-prefixed so the parallel T34 fixture file and the shared harness cannot
// collide.
package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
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
	"sluice/internal/session"
	"sluice/internal/store"
)

const (
	t35Endpoint       = "deepseek"
	t35SecondEndpoint = "second"
	t35Prompt         = "t35 synthetic allocation lifecycle prompt"

	t35ChatBody = `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"cached_tokens":0}}`
)

// t35TwoEndpointTemplate keeps the same three frozen provider templates as the
// hot fixture while exposing a second route that can share one provider scope.
const t35TwoEndpointTemplate = `schema_version = 3
[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"
[endpoints.deepseek]
model = "deepseek-v4.1-flash"
path_prefix = "/deepseek"
[endpoints.second]
model = "deepseek-v4.1-flash"
path_prefix = "/second"
`

type t35Reply struct {
	status  int
	headers map[string]string
	body    string
	gate    <-chan struct{}
}

type t35Upstream struct {
	mu        sync.Mutex
	replies   []t35Reply
	next      int
	count     int
	active    int
	maxActive int
	starts    []time.Time
}

func newT35Upstream(replies ...t35Reply) *t35Upstream {
	return &t35Upstream{replies: replies}
}

func (u *t35Upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	index := u.next
	if index >= len(u.replies) {
		index = len(u.replies) - 1
	}
	reply := u.replies[index]
	u.next++
	u.count++
	u.active++
	if u.active > u.maxActive {
		u.maxActive = u.active
	}
	u.starts = append(u.starts, time.Now())
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.active--
		u.mu.Unlock()
	}()
	if reply.gate != nil {
		select {
		case <-reply.gate:
		case <-r.Context().Done():
			return
		}
	}
	for name, value := range reply.headers {
		w.Header().Set(name, value)
	}
	w.Header().Set("Content-Type", "application/json")
	status := reply.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, reply.body)
}

func (u *t35Upstream) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.count
}

func (u *t35Upstream) peak() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.maxActive
}

func (u *t35Upstream) script(replies ...t35Reply) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.replies = replies
	u.next = 0
}

func (u *t35Upstream) waitCalls(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(10 * time.Second))
	for u.calls() < want {
		if time.Now().After(deadline) {
			t.Fatalf("upstream call barrier: got %d want %d", u.calls(), want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type t35Backends struct {
	f        *configuredCoreFixture
	a, b, c  *t35Upstream
	base     string
	stop     func()
	releases []func()
}

func t35NewFixture(t *testing.T, template string) *t35Backends {
	t.Helper()
	f := newConfiguredCoreFixture(t, template)
	tb := &t35Backends{f: f, a: newT35Upstream(t35OK()), b: newT35Upstream(t35OK()), c: newT35Upstream(t35OK())}
	f.spy.mu.Lock()
	defer f.spy.mu.Unlock()
	for label, upstream := range map[string]*t35Upstream{
		"chat.example.invalid": tb.a, "code.example.invalid": tb.b, "review.example.invalid": tb.c,
	} {
		server := httptest.NewServer(upstream)
		t.Cleanup(server.Close)
		f.spy.backendURL[label] = server.URL
	}
	return tb
}

func (tb *t35Backends) start(t *testing.T) {
	t.Helper()
	tb.base, tb.stop = startConfiguredCore(t, tb.f)
	t.Cleanup(tb.stop)
	// Release is registered after the stop cleanup so it runs first (LIFO): a
	// failed assertion may not leave an admitted request parked while Core
	// shutdown joins it.
	t.Cleanup(func() {
		for _, release := range tb.releases {
			release()
		}
	})
}

// gate returns a one-shot upstream barrier owned by this fixture.
func (tb *t35Backends) gate(t *testing.T) (chan struct{}, func()) {
	t.Helper()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	tb.releases = append(tb.releases, release)
	return gate, release
}

func (tb *t35Backends) restart(t *testing.T) {
	t.Helper()
	if tb.stop != nil {
		tb.stop()
	}
	tb.start(t)
}

func t35OK() t35Reply { return t35Reply{status: http.StatusOK, body: t35ChatBody} }

func t35Card(id string) routepolicy.Card { return routepolicy.Card{Provider: id} }

func t35Group(id, mode string, members ...routepolicy.Card) routepolicy.Group {
	return routepolicy.Group{ID: id, Name: id, Kind: routepolicy.KindAllocation, Mode: mode, Members: members}
}

// t35ConfigureDocument rewrites router.json, before Core startup, as a current
// version-6 document. Each link must be given an explicit route by mutate.
func t35ConfigureDocument(t *testing.T, f *configuredCoreFixture, mutate func(*credentials.RouterDocument)) {
	t.Helper()
	path := filepath.Join(f.StateDir, "router.json")
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatalf("read fixture router: %v", err)
	}
	doc.Version = credentials.RouterVersionCurrent
	doc.TargetGroups = nil
	doc.Groups = []routepolicy.Group{}
	doc.Schedules = []routepolicy.Schedule{}
	for i := range doc.Providers {
		doc.Providers[i].Protocol = protocol.OpenAIChat
		doc.Providers[i].Limits = nil
		for j := range doc.Providers[i].Models {
			doc.Providers[i].Models[j].Limits = nil
		}
	}
	for i := range doc.Links {
		doc.Links[i].Providers = nil
		doc.Links[i].Failover = nil
		doc.Links[i].TargetGroup = nil
		doc.Links[i].Route = nil
		doc.Links[i].Attempts = 2
	}
	mutate(&doc)
	if _, err := credentials.WriteRouter(path, doc); err != nil {
		t.Fatalf("write allocation router: %v", err)
	}
}

func t35DocRoute(doc *credentials.RouterDocument, link string, attempts int, route ...routepolicy.Card) {
	for i := range doc.Links {
		if doc.Links[i].ID != link {
			continue
		}
		doc.Links[i].Route = route
		doc.Links[i].Attempts = attempts
		return
	}
}

func t35DocGroup(doc *credentials.RouterDocument, group routepolicy.Group) {
	for i := range doc.Groups {
		if doc.Groups[i].ID == group.ID {
			doc.Groups[i] = group
			return
		}
	}
	doc.Groups = append(doc.Groups, group)
}

func t35DocLimits(doc *credentials.RouterDocument, provider string, concurrency int, rates ...credentials.RouterRate) {
	for i := range doc.Providers {
		if doc.Providers[i].ID != provider {
			continue
		}
		if concurrency == 0 && len(rates) == 0 {
			doc.Providers[i].Limits = nil
			return
		}
		limits := &credentials.RouterLimits{Rates: rates}
		if concurrency > 0 {
			value := concurrency
			limits.Concurrency = &value
		}
		doc.Providers[i].Limits = limits
	}
}

func t35DocTTL(doc *credentials.RouterDocument, provider string, seconds int) {
	for i := range doc.Providers {
		if doc.Providers[i].ID == provider {
			value := seconds
			doc.Providers[i].CacheTTLSeconds = &value
		}
	}
}

func t35ControlToken(t *testing.T, f *configuredCoreFixture) string {
	t.Helper()
	raw, err := platform.ReadSecret(f.StateDir, platform.SecretControlToken)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func t35SessionHash(t *testing.T, f *configuredCoreFixture, endpoint, value string) string {
	t.Helper()
	raw, err := platform.ReadSecret(f.StateDir, platform.SecretSessionHMACKey)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := session.IdentifyEndpoint(http.Header{"X-Session-Id": []string{value}}, endpoint, raw)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

type t35Result struct {
	status int
	body   string
	header http.Header
	err    error
}

func t35PostSync(t *testing.T, f *configuredCoreFixture, base, endpoint, sessionID, role string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(20*time.Second))
	defer cancel()
	result := t35Send(ctx, f, base, endpoint, sessionID, role)
	if result.err != nil {
		t.Fatalf("request failed: %v", result.err)
	}
	return result.status, result.body
}

// t35PostPendingSync is the bounded local client for a request that must wait
// out the production five-second finalize admission budget. The transport
// timeout is deliberately the repo wait budget above that gate, so a slow
// runner observes the server's own 503 instead of a client-side timeout.
func t35PostPendingSync(t *testing.T, f *configuredCoreFixture, base, endpoint, sessionID, role string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(20*time.Second))
	defer cancel()
	result := t35SendTimeout(ctx, f, base, endpoint, sessionID, role, waitBudget(10*time.Second))
	if result.err != nil {
		t.Fatalf("pending request failed: %v", result.err)
	}
	return result.status, result.body
}

func t35PostAsync(t *testing.T, f *configuredCoreFixture, base, endpoint, sessionID, role string) (context.CancelFunc, <-chan t35Result) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan t35Result, 1)
	go func() { done <- t35Send(ctx, f, base, endpoint, sessionID, role) }()
	return cancel, done
}

// t35Send builds the request before any goroutine starts; the returned error is
// data for the parent, never a testing.T failure from a worker.
func t35Send(ctx context.Context, f *configuredCoreFixture, base, endpoint, sessionID, role string) t35Result {
	return t35SendTimeout(ctx, f, base, endpoint, sessionID, role, 0)
}

func t35SendTimeout(ctx context.Context, f *configuredCoreFixture, base, endpoint, sessionID, role string, timeout time.Duration) t35Result {
	token, err := platform.ReadSecret(f.StateDir, platform.SecretDataToken)
	if err != nil {
		return t35Result{err: err}
	}
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":%q,"content":%q}]}`, endpoint, role, t35Prompt)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		return t35Result{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(token))
	req.Header.Set("X-Session-ID", sessionID)
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	if timeout > 0 {
		client.Timeout = timeout
	}
	resp, err := client.Do(req)
	if err != nil {
		return t35Result{err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return t35Result{status: resp.StatusCode, body: string(raw), header: resp.Header.Clone(), err: err}
}

func t35Await(t *testing.T, done <-chan t35Result, what string) t35Result {
	t.Helper()
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatalf("%s: %v", what, result.err)
		}
		return result
	case <-time.After(waitBudget(25 * time.Second)):
		t.Fatalf("%s did not finish", what)
		return t35Result{}
	}
}

func t35AwaitCancelled(t *testing.T, done <-chan t35Result, what string) {
	t.Helper()
	select {
	case result := <-done:
		if result.err != nil && !strings.Contains(result.err.Error(), "context canceled") {
			t.Fatalf("%s: %v", what, result.err)
		}
	case <-time.After(waitBudget(25 * time.Second)):
		t.Fatalf("%s did not finish", what)
	}
}

func t35Control(t *testing.T, f *configuredCoreFixture, method, path string, body []byte) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://"+f.ControlAddr+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+t35ControlToken(t, f))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.client.Do(req)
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

func t35GetConfig(t *testing.T, f *configuredCoreFixture) control.ConfigDocument {
	t.Helper()
	status, raw := t35Control(t, f, http.MethodGet, "/api/v3/config", nil)
	var doc control.ConfigDocument
	if status != http.StatusOK || json.Unmarshal(raw, &doc) != nil {
		t.Fatalf("config GET status=%d body=%s", status, raw)
	}
	return doc
}

func t35Auth(in control.ConfigAuth) credentials.RouterAuth {
	switch in.Type {
	case credentials.AuthTypeAPI:
		return credentials.RouterAuth{Type: "keep"}
	case credentials.AuthTypeEnv:
		return credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: in.Env}
	case credentials.AuthTypeOpenCode:
		return credentials.RouterAuth{Type: credentials.AuthTypeOpenCode, Ref: in.Ref}
	default:
		return credentials.RouterAuth{Type: in.Type}
	}
}

// t35PutBody builds one whole-document control publication body. It preserves
// every field the current control document exposes, including provider/model
// capacity limits, so a test publication changes only what mutate selects.
// Separating the body lets a writer-lock barrier send it from a worker
// goroutine without any testing.T call there.
func t35PutBody(t *testing.T, f *configuredCoreFixture, mutate func(*control.ConfigDocument)) []byte {
	t.Helper()
	doc := t35GetConfig(t, f)
	if mutate != nil {
		mutate(&doc)
	}
	models := make([]credentials.RouterModel, 0, len(doc.Models))
	for _, m := range doc.Models {
		models = append(models, credentials.RouterModel{ID: m.ID, Name: m.Name, ContextLimit: m.ContextLimit, OutputLimit: m.OutputLimit, Thinking: m.Thinking})
	}
	providers := make([]credentials.RouterProvider, 0, len(doc.Providers))
	for _, p := range doc.Providers {
		ttl := p.CacheTTLSeconds
		rows := make([]credentials.RouterProviderModel, len(p.Models))
		for i, m := range p.Models {
			rows[i] = credentials.RouterProviderModel{Model: m.Model, Upstream: m.Upstream, Limits: m.Limits}
		}
		providers = append(providers, credentials.RouterProvider{
			ID: p.ID, Name: p.Name, Preset: p.Preset, BaseURL: p.BaseURL, CacheTTLSeconds: &ttl,
			Auth: t35Auth(p.Auth), Models: rows, Limits: p.Limits, Protocol: p.Protocol,
			OpenRouterQuantizations: p.OpenRouterQuantizations, ThinkingStyle: p.ThinkingStyle,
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
		t.Fatal(err)
	}
	return body
}

// t35Put is one whole-document control publication. It preserves every field
// the current control document exposes, including provider/model capacity
// limits, so a test publication changes only what mutate selects.
func t35Put(t *testing.T, f *configuredCoreFixture, mutate func(*control.ConfigDocument)) {
	t.Helper()
	body := t35PutBody(t, f, mutate)
	status, raw := t35Control(t, f, http.MethodPut, "/api/v3/config", body)
	if status != http.StatusOK {
		t.Fatalf("config PUT status=%d body=%s", status, raw)
	}
}

// t35PutAsync sends a prebuilt publication from a worker goroutine and returns
// its result as data. A writer-lock barrier cannot wait for a synchronous PUT
// while it still owns the lock.
func t35PutAsync(t *testing.T, f *configuredCoreFixture, body []byte) <-chan t35Result {
	t.Helper()
	token := t35ControlToken(t, f)
	done := make(chan t35Result, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPut, "http://"+f.ControlAddr+"/api/v3/config", bytes.NewReader(body))
		if err != nil {
			done <- t35Result{err: err}
			return
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := f.client.Do(req)
		if err != nil {
			done <- t35Result{err: err}
			return
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		done <- t35Result{status: resp.StatusCode, body: string(raw), err: err}
	}()
	return done
}

// t35HoldWriter takes the existing external SQLite writer lock. Core
// admissions that have already received a capacity ticket block in their next
// durable transaction, which is the only public seam between a real grant and
// the first upstream send. Release rolls the test transaction back.
func t35HoldWriter(t *testing.T, f *configuredCoreFixture) func() {
	t.Helper()
	db, err := sql.Open("sqlite", t35DatabasePath(f))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(waitBusyTimeoutPragma()); err != nil {
		db.Close()
		t.Fatal(err)
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		conn.Close()
		db.Close()
		t.Fatal(err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
			_ = conn.Close()
			_ = db.Close()
		})
	}
	t.Cleanup(release)
	return release
}

// t35WaitGrantUnsent proves one real capacity ticket belongs to a target that
// has not reached any fake upstream. The caller pins the SQLite writer, so the
// in-flight holder cannot have committed or dispatched its first attempt.
func t35WaitGrantUnsent(t *testing.T, f *configuredCoreFixture, provider string, upstream *t35Upstream, holderCalls int, waiting int) control.Snapshot {
	t.Helper()
	return t35WaitSnapshot(t, f, 3, "granted but unsent", func(s control.Snapshot) bool {
		scope := t35CapacityScope(s, provider, "")
		return scope != nil && scope.Concurrency != nil && scope.Concurrency.InFlight == 1 &&
			scope.Waiting == waiting && upstream.calls() == holderCalls
	})
}

// t35AssertUnsentTarget pins the terminal identity and the zero-send evidence
// of a granted target. The allocation state depends on whether the frozen
// admission committed before the trigger: "invalidated" means no commit,
// "bound" means the pre-send commit landed, and "granted" accepts either only
// for an independent publication that owns the reason. No state may carry an
// attempt or a send.
func t35AssertUnsentTarget(t *testing.T, data store.RoutingSnapshotData, hash, status, code, provider, allocationState string) store.TurnRequestRecord {
	t.Helper()
	record, allocation := t35LatestRecord(t, data, hash)
	if record.Status != status || record.ErrorCode == nil || *record.ErrorCode != code ||
		record.AttemptCount != 0 || record.DispatchStarted == nil || *record.DispatchStarted ||
		record.ProviderID != provider {
		t.Fatalf("unsent target record=%+v want status=%s code=%s provider=%s", record, status, code, provider)
	}
	stateAllowed := allocationState == "granted" && allocation != nil && (allocation.State == "bound" || allocation.State == "invalidated")
	if allocation == nil || allocation.State != allocationState && !stateAllowed {
		t.Fatalf("unsent target allocation=%+v want state=%s", allocation, allocationState)
	}
	if allocationState == "granted" && allocation.State == "invalidated" {
		allocationState = "invalidated"
	}
	if allocationState == "bound" {
		if allocation.Path == nil || len(allocation.Path.Nodes) != 1 ||
			allocation.Path.Nodes[0].Member != (store.AllocationMember{Kind: "provider", ID: provider}) {
			t.Fatalf("unsent bound target path=%+v", allocation.Path)
		}
	} else if allocation.Path != nil {
		if len(allocation.Path.Nodes) != 1 || allocation.Path.Nodes[0].Member != (store.AllocationMember{Kind: "provider", ID: provider}) {
			t.Fatalf("unsent target kept a foreign path=%+v", allocation.Path)
		}
	}
	return record
}

func t35ControlRoute(doc *control.ConfigDocument, link string, attempts int, route ...routepolicy.Card) {
	for i := range doc.Links {
		if doc.Links[i].ID != link {
			continue
		}
		doc.Links[i].Providers = nil
		doc.Links[i].Failover = nil
		doc.Links[i].TargetGroup = nil
		doc.Links[i].Route = route
		doc.Links[i].Attempts = attempts
		return
	}
}

func t35ControlGroup(doc *control.ConfigDocument, group routepolicy.Group) {
	for i := range doc.Groups {
		if doc.Groups[i].ID == group.ID {
			doc.Groups[i] = group
			return
		}
	}
	doc.Groups = append(doc.Groups, group)
}

func t35ControlLimits(doc *control.ConfigDocument, provider string, concurrency int, rates ...credentials.RouterRate) {
	for i := range doc.Providers {
		if doc.Providers[i].ID != provider {
			continue
		}
		if concurrency == 0 && len(rates) == 0 {
			doc.Providers[i].Limits = nil
			return
		}
		limits := &credentials.RouterLimits{Rates: rates}
		if concurrency > 0 {
			value := concurrency
			limits.Concurrency = &value
		}
		doc.Providers[i].Limits = limits
	}
}

func t35Snapshot(t *testing.T, f *configuredCoreFixture, providers int) control.Snapshot {
	t.Helper()
	return configuredSnapshot(t, f, providers)
}

func t35WaitSnapshot(t *testing.T, f *configuredCoreFixture, providers int, what string, ready func(control.Snapshot) bool) control.Snapshot {
	t.Helper()
	deadline := time.Now().Add(waitBudget(10 * time.Second))
	for {
		snapshot := t35Snapshot(t, f, providers)
		if ready(snapshot) {
			return snapshot
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s barrier never observed", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func t35WaitingCount(snapshot control.Snapshot, hash, endpoint string) int {
	if snapshot.AllocationWaiting == nil {
		return 0
	}
	count := 0
	for _, item := range snapshot.AllocationWaiting.Items {
		if item.SessionHash == hash && item.Endpoint == endpoint {
			count++
		}
	}
	return count
}

// t35ParkedAllocationWaits snapshots goroutines blocked in the real allocation
// capacity entry. A bound already-admitted turn may not publish a fresh
// pre-admission waiting row, so only the blocked call stack proves the wait.
func t35ParkedAllocationWaits() map[uint64]bool {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, len(buf)*2)
	}
	parked := make(map[uint64]bool)
	for _, stack := range strings.Split(string(buf), "\n\n") {
		header, _, _ := strings.Cut(stack, "\n")
		fields := strings.Fields(header)
		if len(fields) < 2 || fields[0] != "goroutine" || !strings.Contains(header, "[select") {
			continue
		}
		if !strings.Contains(stack, "internal/capacity.(*Engine).WaitSelect(") ||
			!strings.Contains(stack, "internal/app.(*Dispatcher).runAllocationCapacityWait(") {
			continue
		}
		if id, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
			parked[id] = true
		}
	}
	return parked
}

func t35WaitParkedAllocationWait(t *testing.T, before map[uint64]bool) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(10 * time.Second))
	for {
		fresh := 0
		for id := range t35ParkedAllocationWaits() {
			if !before[id] {
				fresh++
			}
		}
		if fresh == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("allocation capacity call-stack barrier: fresh=%d", fresh)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func t35WaitWaiting(t *testing.T, f *configuredCoreFixture, hash, endpoint string, want int) control.Snapshot {
	t.Helper()
	return t35WaitSnapshot(t, f, 3, "allocation waiting", func(snapshot control.Snapshot) bool {
		return t35WaitingCount(snapshot, hash, endpoint) >= want
	})
}

func t35CapacityScope(snapshot control.Snapshot, provider, model string) *control.CapacityScope {
	if snapshot.Capacity == nil {
		return nil
	}
	for i := range snapshot.Capacity.Scopes {
		scope := &snapshot.Capacity.Scopes[i]
		if scope.Provider != provider {
			continue
		}
		if model == "" && scope.Model == nil {
			return scope
		}
		if model != "" && scope.Model != nil && *scope.Model == model {
			return scope
		}
	}
	return nil
}

func t35Selection(snapshot control.Snapshot, endpoint string) *control.SelectionSummary {
	for i := range snapshot.Selections {
		if snapshot.Selections[i].Endpoint == endpoint {
			return &snapshot.Selections[i]
		}
	}
	return nil
}

// t35TreeHasProvider reports whether an allocation execution-tree preview
// reaches the named provider leaf.
func t35TreeHasProvider(nodes []control.AllocationNodeWire, provider string) bool {
	for i := range nodes {
		if nodes[i].Card.Provider == provider || t35TreeHasProvider(nodes[i].Children, provider) {
			return true
		}
	}
	return false
}

// t35WaitSelection waits for a publication's selection cell to settle before a
// follow-up request. An empty want accepts any real provider.
func t35WaitSelection(t *testing.T, f *configuredCoreFixture, providers int, endpoint, want string) {
	t.Helper()
	t35WaitSnapshot(t, f, providers, "published selection", func(snapshot control.Snapshot) bool {
		selection := t35Selection(snapshot, endpoint)
		if selection == nil || selection.Current == "" {
			return false
		}
		return want == "" || selection.Current == want
	})
}

func t35DatabasePath(f *configuredCoreFixture) string {
	return filepath.Join(f.StateDir, platform.DatabaseName)
}

func t35Durable(t *testing.T, f *configuredCoreFixture) store.RoutingSnapshotData {
	t.Helper()
	return configuredDurable(t, f)
}

func t35WaitDurable(t *testing.T, f *configuredCoreFixture, what string, ready func(store.RoutingSnapshotData) bool) store.RoutingSnapshotData {
	t.Helper()
	st, err := store.Open(t35DatabasePath(f))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	deadline := time.Now().Add(waitBudget(10 * time.Second))
	for {
		data, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if ready(data) {
			return data
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s durable barrier never observed", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func t35RecordsFor(t *testing.T, data store.RoutingSnapshotData, hash string) []store.TurnRequestRecord {
	t.Helper()
	var rows []store.TurnRequestRecord
	for _, record := range data.RecentRequests {
		if record.SessionHash == hash {
			rows = append(rows, record)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].StartedAtMS < rows[j].StartedAtMS })
	return rows
}

func t35Latest(data store.RoutingSnapshotData, hash string) (store.TurnRequestRecord, *store.AllocationRecord, bool) {
	var latest store.TurnRequestRecord
	found := false
	for _, record := range data.RecentRequests {
		if record.SessionHash != hash {
			continue
		}
		if !found || record.StartedAtMS > latest.StartedAtMS {
			latest, found = record, true
		}
	}
	if !found {
		return store.TurnRequestRecord{}, nil, false
	}
	return latest, data.Allocations[latest.RequestID], true
}

func t35LatestRecord(t *testing.T, data store.RoutingSnapshotData, hash string) (store.TurnRequestRecord, *store.AllocationRecord) {
	t.Helper()
	record, allocation, ok := t35Latest(data, hash)
	if !ok {
		t.Fatalf("no durable request for session hash %s", hash)
	}
	return record, allocation
}

// t35WaitSessionTerminal waits until every recorded turn of one session has
// left inflight. A relayed success only does so after its finalization
// transaction; a zero-send local end does so without a finalization hash.
func t35WaitSessionTerminal(t *testing.T, f *configuredCoreFixture, endpoint, sessionID string) {
	t.Helper()
	hash := t35SessionHash(t, f, endpoint, sessionID)
	t35WaitDurable(t, f, "session terminal", func(data store.RoutingSnapshotData) bool {
		rows := t35RecordsFor(t, data, hash)
		if len(rows) == 0 {
			return false
		}
		for _, record := range rows {
			if record.Status == "inflight" {
				return false
			}
		}
		return true
	})
}

func t35State(t *testing.T, f *configuredCoreFixture, endpoint, sessionID string) store.AllocationState {
	t.Helper()
	hash := t35SessionHash(t, f, endpoint, sessionID)
	st, err := store.Open(t35DatabasePath(f))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	state, err := st.LoadAllocationState(context.Background(), hash, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func t35DB(t *testing.T, f *configuredCoreFixture) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", t35DatabasePath(f))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(waitBusyTimeoutPragma()); err != nil {
		db.Close()
		t.Fatal(err)
	}
	return db
}

// t35FailTerminal is the existing metadata-only finalization barrier fault: it
// aborts the terminal hash write and therefore keeps the real reply delivered
// while the barrier and its bounded retry remain active.
func t35FailTerminal(t *testing.T, db *sql.DB, enabled bool) {
	t.Helper()
	if enabled {
		_, err := db.Exec(`CREATE TRIGGER t35_fail_terminal BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'t35'); END`)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := db.Exec(`DROP TRIGGER IF EXISTS t35_fail_terminal`); err != nil {
		t.Fatal(err)
	}
}

// t35FailTerminalCleanup owns the fault connection and registers its idempotent
// trigger drop in LIFO order behind the Core stop cleanup, so an assertion
// failure cannot leave the terminal write fenced while shutdown drains the
// retained finalization work.
func t35FailTerminalCleanup(t *testing.T, db *sql.DB) {
	t.Helper()
	t.Cleanup(func() { _ = db.Close() })
	t.Cleanup(func() { _, _ = db.Exec(`DROP TRIGGER IF EXISTS t35_fail_terminal`) })
}

func t35GroupEpoch(t *testing.T, f *configuredCoreFixture, endpoint, group string) int64 {
	t.Helper()
	db := t35DB(t, f)
	defer db.Close()
	var epoch int64
	if err := db.QueryRow(`SELECT epoch FROM allocation_rule_epochs WHERE endpoint_id=? AND group_id=?`, endpoint, group).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	return epoch
}

func t35History(t *testing.T, f *configuredCoreFixture, requestID string) control.HistoryDetail {
	t.Helper()
	status, raw := t35Control(t, f, http.MethodGet, "/api/v3/history/requests/"+requestID, nil)
	var detail control.HistoryDetail
	if status != http.StatusOK || json.Unmarshal(raw, &detail) != nil {
		t.Fatalf("history detail status=%d body=%s", status, raw)
	}
	return detail
}

func t35SetClock(t *testing.T, f *configuredCoreFixture, at time.Time) {
	t.Helper()
	path := filepath.Join(f.StateDir, "t35-test-clock")
	if err := os.WriteFile(path, []byte(at.UTC().Format(time.RFC3339Nano)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	t.Setenv("ROUTER_TEST_CLOCK_FILE", path)
}

func t35AssertPath(t *testing.T, allocation *store.AllocationRecord, group string, member store.AllocationMember) {
	t.Helper()
	if allocation == nil || allocation.Scope != "allocation" || allocation.State != "bound" || allocation.Path == nil || len(allocation.Path.Nodes) != 1 {
		t.Fatalf("allocation observation=%+v", allocation)
	}
	node := allocation.Path.Nodes[0]
	if node.GroupID != group || node.Member != member || node.RuleEpoch < 1 || node.BindingRevision < 1 {
		t.Fatalf("allocation path node=%+v", node)
	}
}

// ---------------------------------------------------------------------------
// Family 1: one provider scope shared by multiple routes/branches.
// ---------------------------------------------------------------------------

func TestAllocationOfflineSharedCapacity(t *testing.T) {
	t.Run("two routes share one provider slot", func(t *testing.T) {
		tb := t35NewFixture(t, t35TwoEndpointTemplate)
		gate, release := tb.gate(t)
		tb.a.script(t35Reply{status: http.StatusOK, body: t35ChatBody, gate: gate})
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 2, routepolicy.Card{Group: "pool"})
			t35DocRoute(doc, t35SecondEndpoint, 2, routepolicy.Card{Group: "mirror"})
			t35DocGroup(doc, t35Group("pool", "sequential", t35Card("a"), t35Card("b")))
			t35DocGroup(doc, t35Group("mirror", "sequential", t35Card("a")))
			t35DocLimits(doc, "a", 1)
		})
		tb.start(t)
		hash := t35SessionHash(t, tb.f, t35SecondEndpoint, "t35-shared-second")
		_, held := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-shared-first", "user")
		tb.a.waitCalls(t, 1)
		_, queued := t35PostAsync(t, tb.f, tb.base, t35SecondEndpoint, "t35-shared-second", "user")
		snapshot := t35WaitWaiting(t, tb.f, hash, t35SecondEndpoint, 1)
		if tb.a.calls() != 1 || tb.b.calls() != 0 {
			t.Fatalf("shared scope sent a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		scope := t35CapacityScope(snapshot, "a", "")
		if scope == nil || scope.Concurrency == nil || scope.Concurrency.Limit != 1 ||
			scope.Concurrency.InFlight != 1 || scope.Waiting != 1 {
			t.Fatalf("shared capacity scope=%+v", scope)
		}
		release()
		for _, done := range []<-chan t35Result{held, queued} {
			if result := t35Await(t, done, "shared capacity request"); result.status != http.StatusOK {
				t.Fatalf("shared status=%d body=%s", result.status, result.body)
			}
		}
		if tb.a.calls() != 2 || tb.b.calls() != 0 || tb.a.peak() != 1 {
			t.Fatalf("shared sends a=%d b=%d peak=%d", tb.a.calls(), tb.b.calls(), tb.a.peak())
		}
		final := t35WaitSnapshot(t, tb.f, 3, "capacity release", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Concurrency.InFlight == 0 && scope.Waiting == 0
		})
		if scope := t35CapacityScope(final, "a", ""); scope == nil || scope.Concurrency == nil || scope.Concurrency.InFlight != 0 {
			t.Fatalf("shared scope did not release: %+v", scope)
		}
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-shared-first")
		t35WaitSessionTerminal(t, tb.f, t35SecondEndpoint, "t35-shared-second")
		data := t35Durable(t, tb.f)
		firstRecord, firstAllocation := t35LatestRecord(t, data, t35SessionHash(t, tb.f, t35Endpoint, "t35-shared-first"))
		detail := t35History(t, tb.f, firstRecord.RequestID)
		if detail.Request.Allocation == nil || detail.Request.Allocation.Scope != "allocation" || detail.Request.Allocation.Path == nil ||
			len(detail.Attempts) != 1 || detail.Attempts[0].DispatchStarted == nil || !*detail.Attempts[0].DispatchStarted {
			t.Fatalf("shared history=%+v", detail)
		}
		t35AssertPath(t, firstAllocation, "pool", store.AllocationMember{Kind: "provider", ID: "a"})
		tb.stop()
		for _, row := range []struct{ endpoint, session, group string }{
			{t35Endpoint, "t35-shared-first", "pool"},
			{t35SecondEndpoint, "t35-shared-second", "mirror"},
		} {
			record, allocation := t35LatestRecord(t, data, t35SessionHash(t, tb.f, row.endpoint, row.session))
			if record.AttemptCount != 1 || record.Status != "completed" {
				t.Fatalf("shared record=%+v", record)
			}
			t35AssertPath(t, allocation, row.group, store.AllocationMember{Kind: "provider", ID: "a"})
		}
	})

	t.Run("publish observes an old unlimited request instead of resetting it", func(t *testing.T) {
		tb := t35NewFixture(t, t35TwoEndpointTemplate)
		gate, release := tb.gate(t)
		tb.a.script(t35Reply{status: http.StatusOK, body: t35ChatBody, gate: gate})
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 1, routepolicy.Card{Group: "pool"})
			t35DocRoute(doc, t35SecondEndpoint, 1, routepolicy.Card{Group: "mirror"})
			t35DocGroup(doc, t35Group("pool", "sequential", t35Card("a")))
			t35DocGroup(doc, t35Group("mirror", "sequential", t35Card("a")))
		})
		tb.start(t)
		// The unlimited request is admitted and dispatched before any limit is
		// published, so its real occupancy must already be observable.
		_, held := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-unlimited-old", "user")
		tb.a.waitCalls(t, 1)
		before := t35WaitSnapshot(t, tb.f, 3, "unlimited live load", func(s control.Snapshot) bool {
			selection := t35Selection(s, t35Endpoint)
			return selection != nil && selection.Allocation != nil && len(selection.Allocation.Loads) == 1 &&
				selection.Allocation.Loads[0].Known && selection.Allocation.Loads[0].Provider.Concurrency == nil &&
				selection.Allocation.Loads[0].Provider.Effective != nil && *selection.Allocation.Loads[0].Provider.Effective == "1"
		})
		if t35Selection(before, t35Endpoint).Allocation.Loads[0].Provider.Effective == nil {
			t.Fatal("unlimited target hid its real occupancy")
		}
		t35Put(t, tb.f, func(doc *control.ConfigDocument) {
			t35ControlLimits(doc, "a", 1)
		})
		limited := t35WaitSnapshot(t, tb.f, 3, "published limit", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Concurrency.Limit == 1 && scope.Concurrency.InFlight == 1
		})
		scope := t35CapacityScope(limited, "a", "")
		if scope == nil || scope.Concurrency.InFlight != 1 {
			t.Fatalf("publication reset live occupancy: %+v", scope)
		}
		t35WaitSelection(t, tb.f, 3, t35SecondEndpoint, "a")
		hash := t35SessionHash(t, tb.f, t35SecondEndpoint, "t35-unlimited-new")
		_, queued := t35PostAsync(t, tb.f, tb.base, t35SecondEndpoint, "t35-unlimited-new", "user")
		t35WaitWaiting(t, tb.f, hash, t35SecondEndpoint, 1)
		if tb.a.calls() != 1 {
			t.Fatalf("published limit did not gate the new selection: %d", tb.a.calls())
		}
		release()
		for _, done := range []<-chan t35Result{held, queued} {
			if result := t35Await(t, done, "published capacity request"); result.status != http.StatusOK {
				t.Fatalf("published status=%d body=%s", result.status, result.body)
			}
		}
		if tb.a.calls() != 2 || tb.a.peak() != 1 {
			t.Fatalf("published sends=%d peak=%d", tb.a.calls(), tb.a.peak())
		}
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-unlimited-old")
		t35WaitSessionTerminal(t, tb.f, t35SecondEndpoint, "t35-unlimited-new")
		data := t35Durable(t, tb.f)
		for _, row := range []struct{ endpoint, session, group string }{
			{t35Endpoint, "t35-unlimited-old", "pool"},
			{t35SecondEndpoint, "t35-unlimited-new", "mirror"},
		} {
			record, allocation := t35LatestRecord(t, data, t35SessionHash(t, tb.f, row.endpoint, row.session))
			if record.AttemptCount != 1 || record.Status != "completed" {
				t.Fatalf("published record=%+v", record)
			}
			t35AssertPath(t, allocation, row.group, store.AllocationMember{Kind: "provider", ID: "a"})
		}
	})
}

// ---------------------------------------------------------------------------
// Family 2: first-admission CAS and the durable rule epoch.
// ---------------------------------------------------------------------------

func TestAllocationOfflineFirstCASAndEpoch(t *testing.T) {
	t.Run("concurrent first admissions keep one member and refund losers", func(t *testing.T) {
		tb := t35NewFixture(t, hotConfigTemplate)
		gate, release := tb.gate(t)
		tb.a.script(
			t35Reply{status: http.StatusOK, body: t35ChatBody, gate: gate},
			t35OK(), t35OK(), t35OK(), t35OK(),
		)
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 1, routepolicy.Card{Group: "pool"})
			t35DocGroup(doc, t35Group("pool", "sequential", t35Card("a")))
			t35DocLimits(doc, "a", 1, credentials.RouterRate{Unit: "requests", Per: "minute", Limit: 20})
		})
		tb.start(t)
		const sessionID = "t35-first-cas"
		hash := t35SessionHash(t, tb.f, t35Endpoint, sessionID)
		// An external holder owns the one slot while all four admissions of
		// this session are prepared and parked. Their durable head/binding view
		// is therefore stale when the first of them wins and commits.
		_, holder := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-first-holder", "user")
		tb.a.waitCalls(t, 1)
		var cancels []context.CancelFunc
		var pending []<-chan t35Result
		for i := 0; i < 4; i++ {
			cancel, done := t35PostAsync(t, tb.f, tb.base, t35Endpoint, sessionID, "user")
			cancels = append(cancels, cancel)
			pending = append(pending, done)
		}
		defer func() {
			for _, cancel := range cancels {
				cancel()
			}
		}()
		// The waiting collection publishes only the session's current
		// pre-admission owner; the capacity queue itself proves all four first
		// admissions are parked before the holder is released.
		t35WaitSnapshot(t, tb.f, 3, "first CAS queue", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Waiting >= 4
		})
		if tb.a.calls() != 1 || tb.a.peak() != 1 {
			t.Fatalf("first CAS oversubscribed: calls=%d peak=%d", tb.a.calls(), tb.a.peak())
		}
		release()
		if result := t35Await(t, holder, "first CAS holder"); result.status != http.StatusOK {
			t.Fatalf("first CAS holder status=%d body=%s", result.status, result.body)
		}
		for _, done := range pending {
			if result := t35Await(t, done, "first CAS request"); result.status != http.StatusOK {
				t.Fatalf("first CAS status=%d body=%s", result.status, result.body)
			}
		}
		if tb.a.calls() != 5 || tb.a.peak() != 1 || tb.b.calls() != 0 {
			t.Fatalf("first CAS sends a=%d b=%d peak=%d", tb.a.calls(), tb.b.calls(), tb.a.peak())
		}
		released := t35WaitSnapshot(t, tb.f, 3, "first CAS release", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Concurrency.InFlight == 0 && scope.Waiting == 0
		})
		scope := t35CapacityScope(released, "a", "")
		if scope == nil || len(scope.Rates) != 1 || scope.Rates[0].Used == nil || *scope.Rates[0].Used != 5 {
			t.Fatalf("CAS losers leaked a rate reservation: %+v", scope)
		}
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, sessionID)
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-first-holder")
		data := t35Durable(t, tb.f)
		latest, latestAllocation := t35LatestRecord(t, data, hash)
		detail := t35History(t, tb.f, latest.RequestID)
		if detail.Request.Allocation == nil || detail.Request.Allocation.Scope != "allocation" || detail.Request.Allocation.Path == nil ||
			len(detail.Attempts) != 1 || detail.Attempts[0].DispatchStarted == nil || !*detail.Attempts[0].DispatchStarted {
			t.Fatalf("first CAS history=%+v", detail)
		}
		t35AssertPath(t, latestAllocation, "pool", store.AllocationMember{Kind: "provider", ID: "a"})
		tb.stop()
		rows := t35RecordsFor(t, data, hash)
		if len(rows) != 4 {
			t.Fatalf("first CAS records=%d", len(rows))
		}
		var revisions []int64
		for _, row := range rows {
			if row.AttemptCount != 1 || row.Status != "completed" || row.ProviderID != "a" {
				t.Fatalf("first CAS record=%+v", row)
			}
			allocation := data.Allocations[row.RequestID]
			t35AssertPath(t, allocation, "pool", store.AllocationMember{Kind: "provider", ID: "a"})
			revisions = append(revisions, allocation.Path.Nodes[0].BindingRevision)
		}
		sort.Slice(revisions, func(i, j int) bool { return revisions[i] < revisions[j] })
		if fmt.Sprint(revisions) != "[1 2 3 4]" {
			t.Fatalf("CAS retries did not produce one revision per winner: %v", revisions)
		}
		state := t35State(t, tb.f, t35Endpoint, sessionID)
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) ||
			state.HeadRequestID == nil {
			t.Fatalf("first CAS durable state=%+v", state)
		}
	})

	t.Run("delete and identical rebuild fends off the late cursor", func(t *testing.T) {
		tb := t35NewFixture(t, hotConfigTemplate)
		gate, release := tb.gate(t)
		tb.a.script(t35Reply{status: http.StatusServiceUnavailable, body: `{"error":{"message":"synthetic 503"}}`, gate: gate})
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 2, routepolicy.Card{Group: "pool"})
			t35DocGroup(doc, t35Group("pool", "sequential", t35Card("a"), t35Card("b")))
		})
		tb.start(t)
		const sessionID = "t35-epoch"
		_, pending := t35PostAsync(t, tb.f, tb.base, t35Endpoint, sessionID, "user")
		tb.a.waitCalls(t, 1)
		state := t35State(t, tb.f, t35Endpoint, sessionID)
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
			t.Fatalf("pre-publication binding=%+v", state.Bindings)
		}
		first := state.Bindings[0]
		// A committed deletion, then an identical ID/hash rebuild, must issue a
		// fresh epoch. The request is still parked at the upstream gate, so the
		// publication lands before its next frozen cursor step.
		t35Put(t, tb.f, func(doc *control.ConfigDocument) {
			t35ControlRoute(doc, t35Endpoint, 1, t35Card("a"))
			doc.Groups = []routepolicy.Group{}
		})
		t35Put(t, tb.f, func(doc *control.ConfigDocument) {
			t35ControlRoute(doc, t35Endpoint, 2, routepolicy.Card{Group: "pool"})
			t35ControlGroup(doc, t35Group("pool", "sequential", t35Card("a"), t35Card("b")))
		})
		rebuilt := t35GroupEpoch(t, tb.f, t35Endpoint, "pool")
		if rebuilt <= first.RuleEpoch {
			t.Fatalf("rebuild kept the old epoch: first=%d rebuilt=%d", first.RuleEpoch, rebuilt)
		}
		t35WaitSelection(t, tb.f, 3, t35Endpoint, "")
		release()
		result := t35Await(t, pending, "fenced cursor request")
		if result.status != http.StatusServiceUnavailable || !bytes.Contains([]byte(result.body), []byte("config_changed")) {
			t.Fatalf("late cursor status=%d body=%s", result.status, result.body)
		}
		if tb.a.calls() != 1 || tb.b.calls() != 0 {
			t.Fatalf("late cursor sent a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		sessionHash := t35SessionHash(t, tb.f, t35Endpoint, sessionID)
		t35WaitDurable(t, tb.f, "fenced cursor terminal", func(data store.RoutingSnapshotData) bool {
			record, _, ok := t35Latest(data, sessionHash)
			return ok && record.Status == "failed" && record.FinalizationHash != nil
		})
		tb.a.script(t35OK())
		if status, body := t35PostSync(t, tb.f, tb.base, t35Endpoint, sessionID, "user"); status != http.StatusOK {
			t.Fatalf("post-rebuild status=%d body=%s", status, body)
		}
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, sessionID)
		tb.stop()
		data := t35Durable(t, tb.f)
		latest, allocation := t35LatestRecord(t, data, sessionHash)
		if allocation == nil || allocation.State != "bound" || allocation.Path == nil || len(allocation.Path.Nodes) != 1 {
			t.Fatalf("post-rebuild allocation=%+v", allocation)
		}
		node := allocation.Path.Nodes[0]
		member := node.Member
		switch member.ID {
		case "a":
			if tb.a.calls() != 2 || tb.b.calls() != 0 {
				t.Fatalf("post-rebuild evidence sent a=%d b=%d member=a", tb.a.calls(), tb.b.calls())
			}
		case "b":
			if tb.a.calls() != 1 || tb.b.calls() != 1 {
				t.Fatalf("post-rebuild evidence sent a=%d b=%d member=b", tb.a.calls(), tb.b.calls())
			}
		default:
			t.Fatalf("post-rebuild member=%+v", member)
		}
		if latest.ProviderID != member.ID || member.Kind != "provider" {
			t.Fatalf("post-rebuild record=%+v node=%+v", latest, node)
		}
		if node.RuleEpoch != rebuilt || node.BindingRevision != first.BindingRevision+1 {
			t.Fatalf("post-rebuild epoch/revision=%d/%d want=%d/%d", node.RuleEpoch, node.BindingRevision, rebuilt, first.BindingRevision+1)
		}
		state = t35State(t, tb.f, t35Endpoint, sessionID)
		if len(state.Bindings) != 1 || state.Bindings[0].Member != member || state.Bindings[0].RuleEpoch != rebuilt || state.Bindings[0].BindingRevision != first.BindingRevision+1 {
			t.Fatalf("post-rebuild durable binding=%+v", state.Bindings)
		}
		if state.HeadRequestID == nil || *state.HeadRequestID != latest.RequestID {
			t.Fatalf("post-rebuild head=%v latest=%s", state.HeadRequestID, latest.RequestID)
		}
	})
}

// ---------------------------------------------------------------------------
// Family 3: wait exit races, bound migration, cancellation, publication, drain
// and the shared deadline.
// ---------------------------------------------------------------------------

func TestAllocationOfflineWaitExitRace(t *testing.T) {
	t.Run("balanced wake uses only the released member", func(t *testing.T) {
		tb := t35NewFixture(t, hotConfigTemplate)
		gateA, releaseA := tb.gate(t)
		gateB, releaseB := tb.gate(t)
		tb.a.script(t35Reply{status: http.StatusOK, body: t35ChatBody, gate: gateA})
		tb.b.script(t35Reply{status: http.StatusOK, body: t35ChatBody, gate: gateB}, t35OK())
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 2, routepolicy.Card{Group: "pool"})
			t35DocGroup(doc, t35Group("pool", "balanced", t35Card("a"), t35Card("b")))
			t35DocLimits(doc, "a", 1)
			t35DocLimits(doc, "b", 1)
		})
		tb.start(t)
		_, heldA := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-balanced-a", "user")
		tb.a.waitCalls(t, 1)
		_, heldB := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-balanced-b", "user")
		tb.b.waitCalls(t, 1)
		hash := t35SessionHash(t, tb.f, t35Endpoint, "t35-balanced-wait")
		_, waiter := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-balanced-wait", "user")
		t35WaitWaiting(t, tb.f, hash, t35Endpoint, 1)
		if tb.a.calls() != 1 || tb.b.calls() != 1 {
			t.Fatalf("balanced all-full sent a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		releaseB()
		result := t35Await(t, waiter, "balanced waiter")
		if result.status != http.StatusOK {
			t.Fatalf("balanced waiter status=%d body=%s", result.status, result.body)
		}
		if tb.b.calls() != 2 || tb.a.calls() != 1 || tb.b.peak() != 1 {
			t.Fatalf("balanced wake sent a=%d b=%d peak b=%d", tb.a.calls(), tb.b.calls(), tb.b.peak())
		}
		releaseA()
		for _, done := range []<-chan t35Result{heldA, heldB} {
			if result := t35Await(t, done, "balanced holder"); result.status != http.StatusOK {
				t.Fatalf("balanced holder status=%d body=%s", result.status, result.body)
			}
		}
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-balanced-a")
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-balanced-b")
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-balanced-wait")
		tb.stop()
		_, allocation := t35LatestRecord(t, t35Durable(t, tb.f), hash)
		t35AssertPath(t, allocation, "pool", store.AllocationMember{Kind: "provider", ID: "b"})
	})

	t.Run("bound target full waits and never migrates", func(t *testing.T) {
		tb := t35NewFixture(t, hotConfigTemplate)
		gateA, releaseA := tb.gate(t)
		tb.a.script(t35OK(), t35Reply{status: http.StatusOK, body: t35ChatBody, gate: gateA}, t35OK())
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 2, routepolicy.Card{Group: "pool"})
			t35DocGroup(doc, t35Group("pool", "balanced", t35Card("a"), t35Card("b")))
			t35DocLimits(doc, "a", 1)
			t35DocLimits(doc, "b", 1)
		})
		tb.start(t)
		const sessionID = "t35-bound"
		if status, body := t35PostSync(t, tb.f, tb.base, t35Endpoint, sessionID, "user"); status != http.StatusOK {
			t.Fatalf("bound first status=%d body=%s", status, body)
		}
		hash := t35SessionHash(t, tb.f, t35Endpoint, sessionID)
		t35WaitDurable(t, tb.f, "bound first terminal", func(data store.RoutingSnapshotData) bool {
			record, _, ok := t35Latest(data, hash)
			return ok && record.FinalizationHash != nil
		})
		state := t35State(t, tb.f, t35Endpoint, sessionID)
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
			t.Fatalf("bound first member=%+v", state.Bindings)
		}
		firstRevision := state.Bindings[0].BindingRevision
		_, holder := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-bound-holder", "user")
		tb.a.waitCalls(t, 2)
		before := t35ParkedAllocationWaits()
		_, waiting := t35PostAsync(t, tb.f, tb.base, t35Endpoint, sessionID, "assistant")
		t35WaitParkedAllocationWait(t, before)
		t35WaitSnapshot(t, tb.f, 3, "bound capacity queue", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Waiting >= 1
		})
		if tb.a.calls() != 2 || tb.b.calls() != 0 {
			t.Fatalf("bound full sent a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		releaseA()
		result := t35Await(t, waiting, "bound waiter")
		if result.status != http.StatusOK {
			t.Fatalf("bound waiter status=%d body=%s", result.status, result.body)
		}
		if tb.b.calls() != 0 || tb.a.calls() != 3 {
			t.Fatalf("bound waiter migrated: a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		if result := t35Await(t, holder, "bound holder"); result.status != http.StatusOK {
			t.Fatalf("bound holder status=%d body=%s", result.status, result.body)
		}
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, sessionID)
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-bound-holder")
		tb.stop()
		data := t35Durable(t, tb.f)
		latest, allocation := t35LatestRecord(t, data, hash)
		t35AssertPath(t, allocation, "pool", store.AllocationMember{Kind: "provider", ID: "a"})
		if latest.AttemptCount != 1 || allocation.Path.Nodes[0].BindingRevision != firstRevision+1 {
			t.Fatalf("bound rebind record=%+v node=%+v", latest, allocation.Path.Nodes[0])
		}
	})

	t.Run("queued cancellation and cancellation racing a grant leave no leak", func(t *testing.T) {
		tb := t35NewFixture(t, hotConfigTemplate)
		gateA, releaseA := tb.gate(t)
		gateB, releaseB := tb.gate(t)
		tb.a.script(t35Reply{status: http.StatusOK, body: t35ChatBody, gate: gateA}, t35OK())
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 1, routepolicy.Card{Group: "pool"})
			t35DocGroup(doc, t35Group("pool", "sequential", t35Card("a")))
			t35DocLimits(doc, "a", 1, credentials.RouterRate{Unit: "requests", Per: "minute", Limit: 10})
		})
		tb.start(t)
		// The external writer lock delays terminal metadata; this is the existing
		// degraded-shutdown outcome for a blocked SQLite writer.
		tb.f.expectedStopExit = app.ExitUnavailable
		_, holder := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-cancel-holder", "user")
		tb.a.waitCalls(t, 1)
		// Exit-first: the queued request cancels while the holder still owns the
		// only slot, so it never receives a ticket.
		queuedHash := t35SessionHash(t, tb.f, t35Endpoint, "t35-cancel-queued")
		cancelQueued, queued := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-cancel-queued", "user")
		t35WaitWaiting(t, tb.f, queuedHash, t35Endpoint, 1)
		cancelQueued()
		t35AwaitCancelled(t, queued, "queued cancellation")
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-cancel-queued")
		queuedRecord := t35AssertUnsentTarget(t, t35Durable(t, tb.f), queuedHash, "cancelled", "cancelled", "a", "invalidated")
		if queuedRecord.DispatchStarted == nil || *queuedRecord.DispatchStarted {
			t.Fatalf("queued cancellation dispatch=%v", queuedRecord.DispatchStarted)
		}
		t35WaitSnapshot(t, tb.f, 3, "queued cancellation observation", func(s control.Snapshot) bool {
			return t35WaitingCount(s, queuedHash, t35Endpoint) == 0
		})
		releaseA()
		if result := t35Await(t, holder, "cancel holder"); result.status != http.StatusOK {
			t.Fatalf("cancel holder status=%d body=%s", result.status, result.body)
		}
		// Grant-first: pin the writer, let the holder finish, prove the target
		// owns the real slot with no upstream call, cancel it, then unpin.
		tb.a.script(t35Reply{status: http.StatusOK, body: t35ChatBody, gate: gateB}, t35OK())
		_, holderB := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-cancel-holder-b", "user")
		tb.a.waitCalls(t, 2)
		raceHash := t35SessionHash(t, tb.f, t35Endpoint, "t35-cancel-race")
		cancelRace, racing := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-cancel-race", "user")
		t35WaitSnapshot(t, tb.f, 3, "cancel race queue", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Concurrency.InFlight == 1 && scope.Waiting >= 1
		})
		unpin := t35HoldWriter(t, tb.f)
		releaseB()
		t35WaitGrantUnsent(t, tb.f, "a", tb.a, 2, 0)
		cancelRace()
		unpin()
		t35AwaitCancelled(t, racing, "grant race cancellation")
		if result := t35Await(t, holderB, "cancel holder b"); result.status != http.StatusOK {
			t.Fatalf("cancel holder b status=%d body=%s", result.status, result.body)
		}
		raceRecord := t35AssertUnsentTarget(t, t35WaitDurable(t, tb.f, "grant race terminal", func(data store.RoutingSnapshotData) bool {
			record, allocation, ok := t35Latest(data, raceHash)
			return ok && record.Status != "inflight" && allocation != nil
		}), raceHash, "cancelled", "cancelled", "a", "invalidated")
		if raceRecord.RequestID == "" || raceRecord.ProviderID != "a" {
			t.Fatalf("grant race target=%+v", raceRecord)
		}
		if tb.a.calls() != 2 {
			t.Fatalf("cancel race sent target work: %d", tb.a.calls())
		}
		final := t35WaitSnapshot(t, tb.f, 3, "cancellation release", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Concurrency.InFlight == 0 &&
				scope.Waiting == 0 && len(scope.Rates) == 1 && scope.Rates[0].Used != nil && *scope.Rates[0].Used == 2
		})
		if scope := t35CapacityScope(final, "a", ""); scope == nil || scope.Concurrency == nil || scope.Concurrency.InFlight != 0 {
			t.Fatalf("cancelled ticket leaked: %+v", scope)
		}
		tb.a.script(t35OK())
		if status, body := t35PostSync(t, tb.f, tb.base, t35Endpoint, "t35-cancel-fresh", "user"); status != http.StatusOK {
			t.Fatalf("post-cancel fresh status=%d body=%s", status, body)
		}
		if tb.a.calls() != 3 {
			t.Fatalf("post-cancel fresh sent: %d", tb.a.calls())
		}
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-cancel-fresh")
		data := t35Durable(t, tb.f)
		for _, row := range []struct{ session, code string }{
			{"t35-cancel-queued", "cancelled"},
			{"t35-cancel-race", "cancelled"},
		} {
			hash := t35SessionHash(t, tb.f, t35Endpoint, row.session)
			t35AssertUnsentTarget(t, data, hash, "cancelled", row.code, "a", "invalidated")
		}
	})

	t.Run("publication wakes a queued request without a send", func(t *testing.T) {
		tb := t35NewFixture(t, hotConfigTemplate)
		gateA, releaseA := tb.gate(t)
		tb.a.script(t35Reply{status: http.StatusOK, body: t35ChatBody, gate: gateA})
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 1, routepolicy.Card{Group: "pool"})
			t35DocGroup(doc, t35Group("pool", "sequential", t35Card("a")))
			t35DocLimits(doc, "a", 1, credentials.RouterRate{Unit: "requests", Per: "minute", Limit: 10})
		})
		tb.start(t)
		_, holder := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-config-holder", "user")
		tb.a.waitCalls(t, 1)
		hash := t35SessionHash(t, tb.f, t35Endpoint, "t35-config-wait")
		_, waiting := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-config-wait", "user")
		t35WaitWaiting(t, tb.f, hash, t35Endpoint, 1)
		t35Put(t, tb.f, func(doc *control.ConfigDocument) {
			t35ControlRoute(doc, t35Endpoint, 1, t35Card("b"))
			doc.Groups = []routepolicy.Group{}
		})
		result := t35Await(t, waiting, "published waiter")
		if result.status != http.StatusServiceUnavailable || !bytes.Contains([]byte(result.body), []byte("config_changed")) {
			t.Fatalf("published waiter status=%d body=%s", result.status, result.body)
		}
		if tb.a.calls() != 1 || tb.b.calls() != 0 {
			t.Fatalf("published waiter sent a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-config-wait")
		queuedRecord := t35AssertUnsentTarget(t, t35Durable(t, tb.f), hash, "failed", "config_changed", "a", "invalidated")
		if queuedRecord.RequestID == "" {
			t.Fatal("published waiter lost its durable identity")
		}
		releaseA()
		if result := t35Await(t, holder, "config holder"); result.status != http.StatusOK {
			t.Fatalf("config holder status=%d body=%s", result.status, result.body)
		}
		t35WaitSelection(t, tb.f, 3, t35Endpoint, "b")
		if status, body := t35PostSync(t, tb.f, tb.base, t35Endpoint, "t35-config-fresh", "user"); status != http.StatusOK {
			t.Fatalf("post-config fresh status=%d body=%s", status, body)
		}
		if tb.b.calls() != 1 {
			t.Fatalf("post-config did not use the new target: %d", tb.b.calls())
		}
		scope := t35CapacityScope(t35WaitSnapshot(t, tb.f, 3, "config release", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Concurrency.InFlight == 0 &&
				len(scope.Rates) == 1 && scope.Rates[0].Used != nil && *scope.Rates[0].Used == 1
		}), "a", "")
		if scope == nil || scope.Waiting != 0 {
			t.Fatalf("config exit leaked capacity: %+v", scope)
		}
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-config-holder")
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-config-fresh")
	})

	t.Run("publication after a grant exits the target before a send", func(t *testing.T) {
		tb := t35NewFixture(t, hotConfigTemplate)
		gateA, releaseA := tb.gate(t)
		tb.a.script(t35Reply{status: http.StatusOK, body: t35ChatBody, gate: gateA})
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 1, routepolicy.Card{Group: "pool"})
			t35DocGroup(doc, t35Group("pool", "sequential", t35Card("a")))
			t35DocLimits(doc, "a", 1, credentials.RouterRate{Unit: "requests", Per: "minute", Limit: 10})
		})
		tb.start(t)
		// The external writer lock delays the holder's terminal metadata write;
		// the resulting degraded shutdown is the existing fault-injection outcome.
		tb.f.expectedStopExit = app.ExitUnavailable
		// Build the whole-document publication before the critical window; the
		// writer lock parks both the target transaction and the publication.
		publication := t35PutBody(t, tb.f, func(doc *control.ConfigDocument) {
			t35ControlRoute(doc, t35Endpoint, 1, t35Card("b"))
			doc.Groups = []routepolicy.Group{}
		})
		_, holder := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-grant-pub-holder", "user")
		tb.a.waitCalls(t, 1)
		targetHash := t35SessionHash(t, tb.f, t35Endpoint, "t35-grant-pub-target")
		_, target := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-grant-pub-target", "user")
		t35WaitSnapshot(t, tb.f, 3, "grant publication queue", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Concurrency.InFlight == 1 && scope.Waiting >= 1
		})
		unpin := t35HoldWriter(t, tb.f)
		releaseA()
		t35WaitGrantUnsent(t, tb.f, "a", tb.a, 1, 0)
		// A probe queued behind the granted target is the publication-pending
		// sensor: the real publication wake removes it from the capacity queue
		// before it can be granted, which proves the memory phase is pending.
		probeHash := t35SessionHash(t, tb.f, t35Endpoint, "t35-grant-pub-probe")
		_, probe := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-grant-pub-probe", "user")
		t35WaitSnapshot(t, tb.f, 3, "grant publication probe queue", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Concurrency.InFlight == 1 && scope.Waiting >= 1
		})
		published := t35PutAsync(t, tb.f, publication)
		t35WaitSnapshot(t, tb.f, 3, "grant publication pending", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Concurrency.InFlight == 1 &&
				scope.Waiting == 0 && tb.a.calls() == 1
		})
		unpin()
		pub := t35Await(t, published, "grant publication")
		if pub.err != nil || pub.status != http.StatusOK {
			t.Fatalf("grant publication status=%d err=%v body=%s", pub.status, pub.err, pub.body)
		}
		for _, done := range []<-chan t35Result{target, probe} {
			result := t35Await(t, done, "grant publication waiter")
			if result.status != http.StatusServiceUnavailable || !bytes.Contains([]byte(result.body), []byte("config_changed")) {
				t.Fatalf("grant publication waiter status=%d body=%s", result.status, result.body)
			}
		}
		if result := t35Await(t, holder, "grant publication holder"); result.status != http.StatusOK {
			t.Fatalf("grant publication holder status=%d body=%s", result.status, result.body)
		}
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-grant-pub-target")
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-grant-pub-probe")
		data := t35Durable(t, tb.f)
		// The probe saw the publication pending before unpin, so the target
		// cannot send. Its allocation commit may still have landed before the
		// publication journal; bound is that pre-send state, invalidated is the
		// conflict state, and neither may carry an attempt.
		targetRecord := t35AssertUnsentTarget(t, data, targetHash, "failed", "config_changed", "a", "granted")
		probeRecord := t35AssertUnsentTarget(t, data, probeHash, "failed", "config_changed", "a", "granted")
		if targetRecord.RequestID == "" || targetRecord.RequestID == probeRecord.RequestID {
			t.Fatalf("grant publication target identities=%s/%s", targetRecord.RequestID, probeRecord.RequestID)
		}
		if tb.a.calls() != 1 || tb.b.calls() != 0 {
			t.Fatalf("grant publication sent a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		scope := t35CapacityScope(t35WaitSnapshot(t, tb.f, 3, "grant publication release", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Concurrency.InFlight == 0 &&
				scope.Waiting == 0 && len(scope.Rates) == 1 && scope.Rates[0].Used != nil && *scope.Rates[0].Used == 1
		}), "a", "")
		if scope == nil || scope.Waiting != 0 {
			t.Fatalf("grant publication leaked capacity: %+v", scope)
		}
		t35WaitSelection(t, tb.f, 3, t35Endpoint, "b")
	})

	t.Run("drain wakes a queued request and joins admitted work", func(t *testing.T) {
		tb := t35NewFixture(t, hotConfigTemplate)
		gateA, release := tb.gate(t)
		tb.a.script(t35Reply{status: http.StatusOK, body: t35ChatBody, gate: gateA})
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 1, routepolicy.Card{Group: "pool"})
			t35DocGroup(doc, t35Group("pool", "sequential", t35Card("a")))
			t35DocLimits(doc, "a", 1)
		})
		tb.start(t)
		_, holder := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-drain-holder", "user")
		tb.a.waitCalls(t, 1)
		hash := t35SessionHash(t, tb.f, t35Endpoint, "t35-drain-wait")
		_, waiting := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-drain-wait", "user")
		t35WaitWaiting(t, tb.f, hash, t35Endpoint, 1)
		// Release the admitted request only after drain has ended the queued
		// one, so shutdown can join without a wall-clock grace penalty.
		forward := make(chan t35Result, 1)
		go func() {
			result := <-waiting
			forward <- result
			release()
		}()
		tb.stop()
		result := <-forward
		if result.err != nil || result.status != http.StatusServiceUnavailable || !bytes.Contains([]byte(result.body), []byte("router_draining")) {
			t.Fatalf("drain waiter status=%d err=%v body=%s", result.status, result.err, result.body)
		}
		held := t35Await(t, holder, "drain holder")
		if held.status != http.StatusOK {
			t.Fatalf("drain holder status=%d body=%s", held.status, held.body)
		}
		data := t35Durable(t, tb.f)
		waiterRecord, waiterAllocation := t35LatestRecord(t, data, hash)
		if (waiterRecord.Status != "cancelled" && waiterRecord.Status != "failed") ||
			waiterRecord.ErrorCode == nil || *waiterRecord.ErrorCode != "router_draining" ||
			waiterRecord.AttemptCount != 0 || waiterRecord.DispatchStarted == nil || *waiterRecord.DispatchStarted ||
			waiterAllocation == nil || waiterAllocation.State != "invalidated" || waiterAllocation.Path != nil {
			t.Fatalf("drain waiter record=%+v allocation=%+v", waiterRecord, waiterAllocation)
		}
		holderRecord, holderAllocation := t35LatestRecord(t, data, t35SessionHash(t, tb.f, t35Endpoint, "t35-drain-holder"))
		if holderRecord.Status != "completed" || holderRecord.AttemptCount != 1 || holderAllocation == nil || holderAllocation.State != "bound" {
			t.Fatalf("drain holder record=%+v allocation=%+v", holderRecord, holderAllocation)
		}
		if tb.a.calls() != 1 {
			t.Fatalf("drain dispatched the queued request: %d", tb.a.calls())
		}
	})

	t.Run("drain after a grant exits the target without a send", func(t *testing.T) {
		tb := t35NewFixture(t, hotConfigTemplate)
		gateA, releaseA := tb.gate(t)
		tb.a.script(t35Reply{status: http.StatusOK, body: t35ChatBody, gate: gateA})
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 1, routepolicy.Card{Group: "pool"})
			t35DocGroup(doc, t35Group("pool", "sequential", t35Card("a")))
			t35DocLimits(doc, "a", 1, credentials.RouterRate{Unit: "requests", Per: "minute", Limit: 10})
		})
		tb.start(t)
		tb.f.expectedStopExit = app.ExitUnavailable
		_, holder := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-drain-grant-holder", "user")
		tb.a.waitCalls(t, 1)
		targetHash := t35SessionHash(t, tb.f, t35Endpoint, "t35-drain-grant-target")
		_, target := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-drain-grant-target", "user")
		t35WaitSnapshot(t, tb.f, 3, "drain grant queue", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Concurrency.InFlight == 1 && scope.Waiting >= 1
		})
		unpin := t35HoldWriter(t, tb.f)
		releaseA()
		granted := t35WaitGrantUnsent(t, tb.f, "a", tb.a, 1, 0)
		// The drain freezes the snapshot producer, so post-shutdown capacity is
		// not observable. The live pre-drain projection pins the one real ticket
		// on the target; the durable terminal below proves no attempt or send.
		if scope := t35CapacityScope(granted, "a", ""); scope == nil || scope.Concurrency == nil ||
			scope.Concurrency.InFlight != 1 || scope.Waiting != 0 {
			t.Fatalf("drain grant snapshot=%+v", scope)
		}
		// The control shutdown response is produced after the Gate has committed
		// drain, so releasing the writer afterwards cannot hide a send.
		status, raw := t35Control(t, tb.f, http.MethodPost, "/api/v3/core/shutdown", nil)
		if status != http.StatusAccepted || !bytes.Contains(raw, []byte(`"draining"`)) {
			t.Fatalf("drain trigger status=%d body=%s", status, raw)
		}
		unpin()
		result := t35Await(t, target, "drain grant target")
		if result.status != http.StatusServiceUnavailable || !bytes.Contains([]byte(result.body), []byte("router_draining")) {
			t.Fatalf("drain grant target status=%d body=%s", result.status, result.body)
		}
		if held := t35Await(t, holder, "drain grant holder"); held.status != http.StatusOK {
			t.Fatalf("drain grant holder status=%d body=%s", held.status, held.body)
		}
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-drain-grant-target")
		data := t35WaitDurable(t, tb.f, "drain grant terminal", func(data store.RoutingSnapshotData) bool {
			record, allocation, ok := t35Latest(data, targetHash)
			return ok && record.Status != "inflight" && allocation != nil
		})
		record := t35AssertUnsentTarget(t, data, targetHash, "failed", "router_draining", "a", "bound")
		if record.RequestID == "" {
			t.Fatal("drain grant lost its durable identity")
		}
		if tb.a.calls() != 1 {
			t.Fatalf("drain granted a target send: %d", tb.a.calls())
		}
		tb.stop()
	})

	t.Run("shared deadline exits with provider capacity full", func(t *testing.T) {
		tb := t35NewFixture(t, hotConfigTemplate)
		gateA, releaseA := tb.gate(t)
		tb.a.script(t35Reply{status: http.StatusOK, body: t35ChatBody, gate: gateA})
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 1, routepolicy.Card{Group: "pool"})
			t35DocGroup(doc, t35Group("pool", "sequential", t35Card("a")))
			t35DocLimits(doc, "a", 1)
		})
		now := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
		t35SetClock(t, tb.f, now)
		tb.start(t)
		_, holder := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-deadline-holder", "user")
		tb.a.waitCalls(t, 1)
		hash := t35SessionHash(t, tb.f, t35Endpoint, "t35-deadline-wait")
		_, waiting := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-deadline-wait", "user")
		t35WaitWaiting(t, tb.f, hash, t35Endpoint, 1)
		// The request's one wait budget is 60 s. Advancing the existing test
		// clock expires it without shortening or extending any deadline.
		if err := os.WriteFile(filepath.Join(tb.f.StateDir, "t35-test-clock"), []byte(now.Add(61*time.Second).Format(time.RFC3339Nano)), 0600); err != nil {
			t.Fatal(err)
		}
		result := t35Await(t, waiting, "deadline waiter")
		if result.status != http.StatusTooManyRequests || !bytes.Contains([]byte(result.body), []byte("provider_capacity_full")) {
			t.Fatalf("deadline waiter status=%d body=%s", result.status, result.body)
		}
		if result.header.Get("Retry-After") == "" {
			t.Fatal("deadline waiter lost Retry-After")
		}
		if tb.a.calls() != 1 {
			t.Fatalf("deadline waiter sent: %d", tb.a.calls())
		}
		releaseA()
		if result := t35Await(t, holder, "deadline holder"); result.status != http.StatusOK {
			t.Fatalf("deadline holder status=%d body=%s", result.status, result.body)
		}
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-deadline-wait")
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-deadline-holder")
		tb.stop()
		data := t35Durable(t, tb.f)
		record := t35AssertUnsentTarget(t, data, hash, "failed", "provider_capacity_full", "a", "invalidated")
		if record.RequestID == "" || record.DispatchStarted == nil || *record.DispatchStarted {
			t.Fatalf("deadline record=%+v", record)
		}
	})

	t.Run("grant before the shared deadline still sends exactly once", func(t *testing.T) {
		tb := t35NewFixture(t, hotConfigTemplate)
		gateA, releaseA := tb.gate(t)
		tb.a.script(t35Reply{status: http.StatusOK, body: t35ChatBody, gate: gateA}, t35OK())
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 1, routepolicy.Card{Group: "pool"})
			t35DocGroup(doc, t35Group("pool", "sequential", t35Card("a")))
			t35DocLimits(doc, "a", 1)
		})
		now := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
		t35SetClock(t, tb.f, now)
		tb.start(t)
		tb.f.expectedStopExit = app.ExitUnavailable
		_, holder := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-deadline-grant-holder", "user")
		tb.a.waitCalls(t, 1)
		hash := t35SessionHash(t, tb.f, t35Endpoint, "t35-deadline-grant-target")
		_, target := t35PostAsync(t, tb.f, tb.base, t35Endpoint, "t35-deadline-grant-target", "user")
		t35WaitSnapshot(t, tb.f, 3, "deadline grant queue", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Concurrency.InFlight == 1 && scope.Waiting >= 1
		})
		unpin := t35HoldWriter(t, tb.f)
		releaseA()
		t35WaitGrantUnsent(t, tb.f, "a", tb.a, 1, 0)
		// The ticket was granted before the original 60 s wait budget expired;
		// advancing the same manual clock afterwards must not widen or rearm it.
		if err := os.WriteFile(filepath.Join(tb.f.StateDir, "t35-test-clock"), []byte(now.Add(61*time.Second).Format(time.RFC3339Nano)), 0600); err != nil {
			t.Fatal(err)
		}
		unpin()
		result := t35Await(t, target, "deadline grant target")
		if result.status != http.StatusOK {
			t.Fatalf("deadline grant target status=%d body=%s", result.status, result.body)
		}
		if held := t35Await(t, holder, "deadline grant holder"); held.status != http.StatusOK {
			t.Fatalf("deadline grant holder status=%d body=%s", held.status, held.body)
		}
		if tb.a.calls() != 2 || tb.a.peak() != 1 {
			t.Fatalf("deadline grant sends=%d peak=%d", tb.a.calls(), tb.a.peak())
		}
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, "t35-deadline-grant-target")
		data := t35WaitDurable(t, tb.f, "deadline grant terminal", func(data store.RoutingSnapshotData) bool {
			record, allocation, ok := t35Latest(data, hash)
			return ok && record.Status == "completed" && record.FinalizationHash != nil && allocation != nil && allocation.State == "bound"
		})
		record, allocation := t35LatestRecord(t, data, hash)
		if record.AttemptCount != 1 || allocation == nil || allocation.State != "bound" {
			t.Fatalf("deadline grant record=%+v allocation=%+v", record, allocation)
		}
		detail := t35History(t, tb.f, record.RequestID)
		if len(detail.Attempts) != 1 || detail.Attempts[0].DispatchStarted == nil || !*detail.Attempts[0].DispatchStarted {
			t.Fatalf("deadline grant history=%+v", detail)
		}
		scope := t35CapacityScope(t35WaitSnapshot(t, tb.f, 3, "deadline grant release", func(s control.Snapshot) bool {
			scope := t35CapacityScope(s, "a", "")
			return scope != nil && scope.Concurrency != nil && scope.Concurrency.InFlight == 0 && scope.Waiting == 0
		}), "a", "")
		if scope == nil || scope.Waiting != 0 {
			t.Fatalf("deadline grant leaked capacity: %+v", scope)
		}
		tb.stop()
	})
}

// ---------------------------------------------------------------------------
// Family 4: terminal write barrier, metadata-only recovery and restart.
// ---------------------------------------------------------------------------

func TestAllocationOfflineFinalizeRecovery(t *testing.T) {
	t.Run("terminal fault keeps the barrier and repair sends no network", func(t *testing.T) {
		tb := t35NewFixture(t, hotConfigTemplate)
		// A real HTTP fallback makes the completed target B different from the
		// admitted A, so the terminal barrier remains gate-critical ("used").
		tb.a.script(t35Reply{status: http.StatusServiceUnavailable, body: `{"error":"synthetic upstream failure"}`}, t35OK())
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 2, routepolicy.Card{Group: "pool"})
			t35DocGroup(doc, t35Group("pool", "sequential", t35Card("a"), t35Card("b")))
			t35DocLimits(doc, "a", 2)
			t35DocLimits(doc, "b", 2)
			t35DocTTL(doc, "a", 300)
			t35DocTTL(doc, "b", 300)
		})
		tb.start(t)
		const sessionID = "t35-finalize"
		hash := t35SessionHash(t, tb.f, t35Endpoint, sessionID)
		db := t35DB(t, tb.f)
		t35FailTerminalCleanup(t, db)
		t35FailTerminal(t, db, true)
		if status, body := t35PostSync(t, tb.f, tb.base, t35Endpoint, sessionID, "user"); status != http.StatusOK {
			t.Fatalf("finalize first status=%d body=%s", status, body)
		}
		if tb.a.calls() != 1 || tb.b.calls() != 1 {
			t.Fatalf("failover send counts a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		pending := t35WaitSnapshot(t, tb.f, 3, "finalize pending observation", func(s control.Snapshot) bool {
			for _, request := range s.RecentRequests {
				if request.SessionHash == hash && request.Allocation != nil && request.Allocation.State == "finalize_pending" {
					return true
				}
			}
			return false
		})
		var pendingRequest *control.RoutingRequest
		for i := range pending.RecentRequests {
			request := &pending.RecentRequests[i]
			if request.SessionHash == hash && request.Allocation != nil && request.Allocation.State == "finalize_pending" {
				pendingRequest = request
			}
		}
		if pendingRequest == nil {
			t.Fatal("pending request disappeared from the wire")
		}
		if path := pendingRequest.Allocation.Path; path == nil || len(path.Nodes) != 1 ||
			path.Nodes[0].Member != (control.AllocationMemberWire{Kind: "provider", ID: "a"}) {
			t.Fatalf("pending lost its confirmed path: %+v", pendingRequest.Allocation.Path)
		}
		attempts := pendingRequest.Allocation.Attempts
		if len(attempts) != 2 || attempts[0].Path == nil || len(attempts[0].Path.Nodes) != 1 ||
			attempts[0].Path.Nodes[0].Member != (control.AllocationMemberWire{Kind: "provider", ID: "a"}) ||
			attempts[1].Path == nil || len(attempts[1].Path.Nodes) != 1 ||
			attempts[1].Path.Nodes[0].Member != (control.AllocationMemberWire{Kind: "provider", ID: "b"}) {
			t.Fatalf("pending attempt wire paths=%+v", attempts)
		}
		// The production entrance waits its one absolute admission budget for
		// the barrier, so the probe needs a local client bounded above five
		// seconds. No request may reach the network while that barrier holds.
		if status, body := t35PostPendingSync(t, tb.f, tb.base, t35Endpoint, sessionID, "assistant"); status != http.StatusServiceUnavailable || !bytes.Contains([]byte(body), []byte("session_finalize_pending")) {
			t.Fatalf("pending admission status=%d body=%s", status, body)
		}
		if tb.a.calls() != 1 || tb.b.calls() != 1 {
			t.Fatalf("pending barrier replayed the network: a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		t35FailTerminal(t, db, false)
		data := t35WaitDurable(t, tb.f, "metadata retry", func(data store.RoutingSnapshotData) bool {
			record, allocation, ok := t35Latest(data, hash)
			return ok && record.Status == "completed" && record.FinalizationHash != nil &&
				allocation != nil && allocation.State == "bound"
		})
		record, allocation := t35LatestRecord(t, data, hash)
		t35AssertPath(t, allocation, "pool", store.AllocationMember{Kind: "provider", ID: "b"})
		if tb.a.calls() != 1 || tb.b.calls() != 1 {
			t.Fatalf("metadata retry sent a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		t35WaitSnapshot(t, tb.f, 3, "repaired wire observation", func(s control.Snapshot) bool {
			for _, request := range s.RecentRequests {
				if request.SessionHash == hash && request.Allocation != nil &&
					request.Allocation.State == "bound" && request.Allocation.Path != nil &&
					len(request.Allocation.Path.Nodes) == 1 &&
					request.Allocation.Path.Nodes[0].Member == (control.AllocationMemberWire{Kind: "provider", ID: "b"}) {
					return true
				}
			}
			return false
		})
		detail := t35History(t, tb.f, record.RequestID)
		if detail.Request.Allocation == nil || detail.Request.Allocation.State != "bound" ||
			detail.Request.Allocation.Scope != "allocation" || detail.Request.Allocation.Path == nil ||
			len(detail.Request.Allocation.Path.Nodes) != 1 ||
			detail.Request.Allocation.Path.Nodes[0].Member != (control.AllocationMemberWire{Kind: "provider", ID: "b"}) ||
			detail.Request.EffectiveProvider == nil || *detail.Request.EffectiveProvider != "b" || detail.Request.FailoverState != "used" ||
			len(detail.Attempts) != 2 ||
			detail.Attempts[0].Provider != "a" || detail.Attempts[0].Status != "failed" ||
			detail.Attempts[0].UpstreamStatus == nil || *detail.Attempts[0].UpstreamStatus != http.StatusServiceUnavailable ||
			detail.Attempts[0].DispatchStarted == nil || !*detail.Attempts[0].DispatchStarted ||
			detail.Attempts[1].Provider != "b" || detail.Attempts[1].Status != "completed" ||
			detail.Attempts[1].DispatchStarted == nil || !*detail.Attempts[1].DispatchStarted {
			t.Fatalf("repaired history=%+v", detail)
		}
		// A repaired session admits its next turn on the durable rebound
		// target; the old reply was never overwritten or resent.
		if status, body := t35PostSync(t, tb.f, tb.base, t35Endpoint, sessionID, "assistant"); status != http.StatusOK {
			t.Fatalf("post-repair status=%d body=%s", status, body)
		}
		if tb.a.calls() != 1 || tb.b.calls() != 2 {
			t.Fatalf("post-repair sent a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		t35WaitDurable(t, tb.f, "second terminal", func(data store.RoutingSnapshotData) bool {
			completed := 0
			for _, record := range t35RecordsFor(t, data, hash) {
				if record.Status == "completed" && record.FinalizationHash != nil {
					completed++
				}
			}
			return completed >= 2
		})
		t35WaitSnapshot(t, tb.f, 3, "live hold", func(s control.Snapshot) bool {
			if s.Capacity == nil {
				return false
			}
			for _, hold := range s.Capacity.Holds {
				if hold.Provider == "b" {
					return true
				}
			}
			return false
		})
		// The injected terminal failure is the existing degraded telemetry
		// outcome; the repaired metadata does not erase that shutdown receipt.
		tb.f.expectedStopExit = app.ExitUnavailable
		tb.stop()
		state := t35State(t, tb.f, t35Endpoint, sessionID)
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) {
			t.Fatalf("pre-restart binding=%+v", state.Bindings)
		}
		tb.restart(t)
		after := t35WaitSnapshot(t, tb.f, 3, "restart capacity", func(s control.Snapshot) bool {
			return s.Capacity != nil
		})
		if after.Capacity == nil || len(after.Capacity.Holds) != 0 {
			t.Fatalf("restart kept a memory hold: %+v", after.Capacity)
		}
		if tb.a.calls() != 1 || tb.b.calls() != 2 {
			t.Fatalf("restart replayed the network: a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		state = t35State(t, tb.f, t35Endpoint, sessionID)
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) {
			t.Fatalf("restart changed the durable binding=%+v", state.Bindings)
		}
	})

	t.Run("publication first target removal invalidates and never revives it", func(t *testing.T) {
		tb := t35NewFixture(t, hotConfigTemplate)
		// The completed request must actually fail over from A to B so the
		// terminal stays a gated "used" finalization: only that target change
		// holds a barrier a publication can invalidate.
		tb.a.script(t35Reply{status: http.StatusServiceUnavailable, body: `{"error":"synthetic upstream failure"}`}, t35OK())
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 2, routepolicy.Card{Group: "pool"})
			t35DocGroup(doc, t35Group("pool", "sequential", t35Card("a"), t35Card("b")))
		})
		tb.start(t)
		const sessionID = "t35-publication-first"
		hash := t35SessionHash(t, tb.f, t35Endpoint, sessionID)
		db := t35DB(t, tb.f)
		t35FailTerminalCleanup(t, db)
		t35FailTerminal(t, db, true)
		if status, body := t35PostSync(t, tb.f, tb.base, t35Endpoint, sessionID, "user"); status != http.StatusOK {
			t.Fatalf("publication-first first status=%d body=%s", status, body)
		}
		if tb.a.calls() != 1 || tb.b.calls() != 1 {
			t.Fatalf("publication-first failover send counts a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		pending := t35WaitSnapshot(t, tb.f, 3, "publication-first pending", func(s control.Snapshot) bool {
			for _, request := range s.RecentRequests {
				if request.SessionHash == hash && request.Allocation != nil && request.Allocation.State == "finalize_pending" {
					return true
				}
			}
			return false
		})
		var pendingRequest *control.RoutingRequest
		for i := range pending.RecentRequests {
			request := &pending.RecentRequests[i]
			if request.SessionHash == hash && request.Allocation != nil && request.Allocation.State == "finalize_pending" {
				pendingRequest = request
			}
		}
		if pendingRequest == nil {
			t.Fatal("publication-first pending request disappeared from the wire")
		}
		if path := pendingRequest.Allocation.Path; path == nil || len(path.Nodes) != 1 ||
			path.Nodes[0].Member != (control.AllocationMemberWire{Kind: "provider", ID: "a"}) {
			t.Fatalf("publication-first pending lost its confirmed path: %+v", pendingRequest.Allocation.Path)
		}
		attempts := pendingRequest.Allocation.Attempts
		if len(attempts) != 2 || attempts[0].Path == nil || len(attempts[0].Path.Nodes) != 1 ||
			attempts[0].Path.Nodes[0].Member != (control.AllocationMemberWire{Kind: "provider", ID: "a"}) ||
			attempts[1].Path == nil || len(attempts[1].Path.Nodes) != 1 ||
			attempts[1].Path.Nodes[0].Member != (control.AllocationMemberWire{Kind: "provider", ID: "b"}) {
			t.Fatalf("publication-first pending attempt wire paths=%+v", attempts)
		}
		// Remove the winning B and move the route to C while the terminal write
		// is still fenced. The retry must publish only the real terminal
		// history and invalidate the old binding reason.
		t35Put(t, tb.f, func(doc *control.ConfigDocument) {
			providers := doc.Providers[:0]
			for _, provider := range doc.Providers {
				if provider.ID != "b" {
					providers = append(providers, provider)
				}
			}
			doc.Providers = providers
			t35ControlRoute(doc, t35Endpoint, 1, routepolicy.Card{Group: "pool"})
			t35ControlGroup(doc, t35Group("pool", "sequential", t35Card("c")))
		})
		t35FailTerminal(t, db, false)
		data := t35WaitDurable(t, tb.f, "publication-first invalidation", func(data store.RoutingSnapshotData) bool {
			record, allocation, ok := t35Latest(data, hash)
			return ok && record.Status == "completed" && record.FinalizationHash != nil &&
				allocation != nil && allocation.State == "invalidated" && allocation.Reason == "target_removed"
		})
		record, allocation := t35LatestRecord(t, data, hash)
		if record.Status != "completed" || allocation.State != "invalidated" || allocation.Reason != "target_removed" ||
			allocation.Path == nil || len(allocation.Path.Nodes) != 1 ||
			allocation.Path.Nodes[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
			t.Fatalf("publication-first terminal=%+v allocation=%+v", record, allocation)
		}
		t35WaitSnapshot(t, tb.f, 2, "invalidated wire observation", func(s control.Snapshot) bool {
			for _, request := range s.RecentRequests {
				if request.SessionHash == hash && request.Allocation != nil &&
					request.Allocation.State == "invalidated" && request.Allocation.Reason == "target_removed" &&
					request.Allocation.Path != nil && len(request.Allocation.Path.Nodes) == 1 &&
					request.Allocation.Path.Nodes[0].Member == (control.AllocationMemberWire{Kind: "provider", ID: "a"}) {
					return true
				}
			}
			return false
		})
		if tb.a.calls() != 1 || tb.b.calls() != 1 {
			t.Fatalf("publication-first sends a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		state := t35State(t, tb.f, t35Endpoint, sessionID)
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
			t.Fatalf("invalidated terminal moved the binding=%+v", state.Bindings)
		}
		detail := t35History(t, tb.f, record.RequestID)
		if detail.Request.EffectiveProvider == nil || *detail.Request.EffectiveProvider != "b" ||
			detail.Request.FailoverState != "used" ||
			len(detail.Attempts) != 2 ||
			detail.Attempts[0].Provider != "a" || detail.Attempts[0].Status != "failed" ||
			detail.Attempts[0].UpstreamStatus == nil || *detail.Attempts[0].UpstreamStatus != http.StatusServiceUnavailable ||
			detail.Attempts[1].Provider != "b" || detail.Attempts[1].Status != "completed" {
			t.Fatalf("publication-first history=%+v", detail)
		}
		// The publication must expose the new pool leaf before a follow-up
		// request; the persisted primary may legitimately stay the still-live
		// A while the allocation tree names C.
		t35WaitSnapshot(t, tb.f, 2, "post-removal route publication", func(s control.Snapshot) bool {
			selection := t35Selection(s, t35Endpoint)
			return selection != nil && selection.Allocation != nil && selection.Allocation.Tree != nil &&
				t35TreeHasProvider(selection.Allocation.Tree.Items, "c") &&
				!t35TreeHasProvider(selection.Allocation.Tree.Items, "b")
		})
		if status, body := t35PostSync(t, tb.f, tb.base, t35Endpoint, sessionID, "user"); status != http.StatusOK {
			t.Fatalf("post-removal status=%d body=%s", status, body)
		}
		if tb.a.calls() != 1 || tb.b.calls() != 1 || tb.c.calls() != 1 {
			t.Fatalf("post-removal sent a=%d b=%d c=%d", tb.a.calls(), tb.b.calls(), tb.c.calls())
		}
		t35WaitDurable(t, tb.f, "post-removal terminal", func(data store.RoutingSnapshotData) bool {
			completed := 0
			for _, record := range t35RecordsFor(t, data, hash) {
				if record.Status == "completed" && record.FinalizationHash != nil {
					completed++
				}
			}
			return completed >= 2
		})
		tb.f.expectedStopExit = app.ExitUnavailable
		tb.stop()
		data = t35Durable(t, tb.f)
		latest, newAllocation := t35LatestRecord(t, data, hash)
		if latest.RequestID == record.RequestID || newAllocation == nil || newAllocation.State != "bound" {
			t.Fatalf("post-removal record=%+v allocation=%+v", latest, newAllocation)
		}
		t35AssertPath(t, newAllocation, "pool", store.AllocationMember{Kind: "provider", ID: "c"})
		if invalidated := data.Allocations[record.RequestID]; invalidated == nil || invalidated.State != "invalidated" ||
			invalidated.Reason != "target_removed" || invalidated.Path == nil || len(invalidated.Path.Nodes) != 1 ||
			invalidated.Path.Nodes[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
			t.Fatalf("removed winning target revived the invalidated terminal: %+v", invalidated)
		}
		for _, anyAllocation := range data.Allocations {
			if anyAllocation == nil || anyAllocation.Path == nil {
				continue
			}
			for _, node := range anyAllocation.Path.Nodes {
				if node.Member == (store.AllocationMember{Kind: "provider", ID: "b"}) {
					t.Fatalf("removed winning target rebinds: %+v", anyAllocation.Path)
				}
			}
		}
		state = t35State(t, tb.f, t35Endpoint, sessionID)
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "c"}) {
			t.Fatalf("post-removal binding=%+v", state.Bindings)
		}
		tb.restart(t)
		after := t35WaitSnapshot(t, tb.f, 2, "restart capacity", func(s control.Snapshot) bool {
			return s.Capacity != nil
		})
		if after.Capacity == nil || len(after.Capacity.Holds) != 0 {
			t.Fatalf("restart kept a memory hold: %+v", after.Capacity)
		}
		if tb.a.calls() != 1 || tb.b.calls() != 1 || tb.c.calls() != 1 {
			t.Fatalf("restart replayed the network: a=%d b=%d c=%d", tb.a.calls(), tb.b.calls(), tb.c.calls())
		}
		state = t35State(t, tb.f, t35Endpoint, sessionID)
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "c"}) {
			t.Fatalf("restart changed the durable binding=%+v", state.Bindings)
		}
		data = t35Durable(t, tb.f)
		if revived := data.Allocations[record.RequestID]; revived == nil || revived.State != "invalidated" ||
			revived.Reason != "target_removed" {
			t.Fatalf("restart revived the invalidated terminal: %+v", revived)
		}
	})

	t.Run("finalize first keeps a cosmetic publication legal", func(t *testing.T) {
		tb := t35NewFixture(t, hotConfigTemplate)
		t35ConfigureDocument(t, tb.f, func(doc *credentials.RouterDocument) {
			t35DocRoute(doc, t35Endpoint, 1, routepolicy.Card{Group: "pool"})
			t35DocGroup(doc, t35Group("pool", "sequential", t35Card("a")))
		})
		tb.start(t)
		const sessionID = "t35-cosmetic"
		hash := t35SessionHash(t, tb.f, t35Endpoint, sessionID)
		if status, body := t35PostSync(t, tb.f, tb.base, t35Endpoint, sessionID, "user"); status != http.StatusOK {
			t.Fatalf("cosmetic first status=%d body=%s", status, body)
		}
		data := t35WaitDurable(t, tb.f, "cosmetic finalized", func(data store.RoutingSnapshotData) bool {
			record, allocation, ok := t35Latest(data, hash)
			return ok && record.Status == "completed" && record.FinalizationHash != nil && allocation != nil && allocation.State == "bound"
		})
		record, _ := t35LatestRecord(t, data, hash)
		// Finalization already succeeded, so an unrelated group addition is a
		// legal publication and may not invalidate the confirmed binding.
		t35Put(t, tb.f, func(doc *control.ConfigDocument) {
			t35ControlGroup(doc, t35Group("unrelated", "sequential", t35Card("b")))
		})
		if tb.a.calls() != 1 || tb.b.calls() != 0 {
			t.Fatalf("cosmetic publication sent a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		t35WaitSelection(t, tb.f, 3, t35Endpoint, "a")
		if status, body := t35PostSync(t, tb.f, tb.base, t35Endpoint, sessionID, "assistant"); status != http.StatusOK {
			t.Fatalf("post-cosmetic status=%d body=%s", status, body)
		}
		if tb.a.calls() != 2 || tb.b.calls() != 0 {
			t.Fatalf("post-cosmetic sent a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		t35WaitSessionTerminal(t, tb.f, t35Endpoint, sessionID)
		tb.stop()
		data = t35Durable(t, tb.f)
		latest, allocation := t35LatestRecord(t, data, hash)
		if latest.RequestID == record.RequestID {
			t.Fatal("cosmetic publication lost the second turn")
		}
		if first := data.Allocations[record.RequestID]; first == nil || first.State != "bound" {
			t.Fatalf("cosmetic publication invalidated the finalized terminal: %+v", first)
		}
		t35AssertPath(t, allocation, "pool", store.AllocationMember{Kind: "provider", ID: "a"})
	})
}
