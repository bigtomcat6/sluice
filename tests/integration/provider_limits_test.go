// Provider-limit dispatch regressions. Each test owns an isolated real Core,
// private synthetic config/state, real credential parsing and loopback fake
// upstreams. No real provider, user configuration or network destination is
// read or written.
package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

// plUpstream is the per-provider fake upstream. It records real concurrent
// handlers, can hold one selected request until the test releases it, and can
// script finish_reason per provider. Provider identity comes from the synthetic
// fixture's env credential key, so no real credential is read.
type plUpstream struct {
	mu     sync.Mutex
	events chan struct{}
	active map[string]int
	max    map[string]int
	count  map[string]int
	starts map[string][]time.Time
	holds  map[string]int
	gates  map[string]<-chan struct{}
	finish map[string][]string
}

var plProviderKeys = map[string]string{
	"a": "Bearer synthetic-chat-key",
	"b": "Bearer synthetic-code-key",
	"c": "Bearer synthetic-review-key",
}

func newPLUpstream() *plUpstream {
	return &plUpstream{
		events: make(chan struct{}, 128),
		active: map[string]int{},
		max:    map[string]int{},
		count:  map[string]int{},
		starts: map[string][]time.Time{},
		holds:  map[string]int{},
		gates:  map[string]<-chan struct{}{},
		finish: map[string][]string{},
	}
}

func (u *plUpstream) signalLocked() {
	select {
	case u.events <- struct{}{}:
	default:
	}
}

func (u *plUpstream) holdNext(provider string, gate <-chan struct{}) {
	u.mu.Lock()
	u.holds[provider]++
	u.gates[provider] = gate
	u.mu.Unlock()
}

func (u *plUpstream) finishReasons(provider string, reasons ...string) {
	u.mu.Lock()
	u.finish[provider] = append(u.finish[provider], reasons...)
	u.mu.Unlock()
}

func (u *plUpstream) provider(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	for provider, key := range plProviderKeys {
		if auth == key {
			return provider
		}
	}
	return ""
}

func (u *plUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	provider := u.provider(r)
	if provider == "" {
		http.Error(w, "unknown synthetic provider", http.StatusBadRequest)
		return
	}
	now := time.Now()
	u.mu.Lock()
	u.count[provider]++
	u.active[provider]++
	if u.active[provider] > u.max[provider] {
		u.max[provider] = u.active[provider]
	}
	u.starts[provider] = append(u.starts[provider], now)
	var gate <-chan struct{}
	if u.holds[provider] > 0 {
		u.holds[provider]--
		gate = u.gates[provider]
	}
	reason := "stop"
	if reasons := u.finish[provider]; len(reasons) > 0 {
		reason = reasons[0]
		u.finish[provider] = reasons[1:]
	}
	u.signalLocked()
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.active[provider]--
		u.signalLocked()
		u.mu.Unlock()
	}()
	if gate != nil {
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, plReply(reason))
}

func plReply(reason string) string {
	if reason == "tool_calls" {
		return `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"pl-call-1","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`
	}
	return `{"choices":[{"index":0,"message":{"role":"assistant","content":"synthetic complete"},"finish_reason":"stop"}]}`
}

func (u *plUpstream) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(10 * time.Second))
	for {
		u.mu.Lock()
		ok := cond()
		u.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen", what)
		}
		select {
		case <-u.events:
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (u *plUpstream) waitCount(t *testing.T, provider string, want int) {
	t.Helper()
	u.waitFor(t, "upstream "+provider+" count", func() bool { return u.count[provider] >= want })
}

func (u *plUpstream) waitIdle(t *testing.T, provider string) {
	t.Helper()
	u.waitFor(t, "upstream "+provider+" idle", func() bool { return u.active[provider] == 0 })
}

func (u *plUpstream) maxActive(provider string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.max[provider]
}

func (u *plUpstream) attempts(provider string) []time.Time {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]time.Time(nil), u.starts[provider]...)
}

// plConfigure rewrites the fixture's startup router document as a real version
// 5 document. Limits are on disk before Core starts and are therefore loaded by
// the production credentials parser. The fake upstream replaces the catalog
// loopback delegate for each fixture provider.
func plConfigure(t *testing.T, f *configuredCoreFixture, providers []string, attempts int, mutate func(*credentials.RouterDocument)) *plUpstream {
	t.Helper()
	path := filepath.Join(f.StateDir, "router.json")
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	doc.Version = credentials.RouterVersionCurrent
	doc.TargetGroups = nil
	if len(doc.Links) != 1 {
		t.Fatalf("fixture links=%d", len(doc.Links))
	}
	link := &doc.Links[0]
	link.Providers = nil
	link.Failover = nil
	link.TargetGroup = nil
	link.Route = make([]routepolicy.Card, 0, len(providers))
	for _, provider := range providers {
		link.Route = append(link.Route, routepolicy.Card{Provider: provider})
	}
	link.Attempts = attempts
	for i := range doc.Providers {
		ttl := 300
		doc.Providers[i].CacheTTLSeconds = &ttl
	}
	if mutate != nil {
		mutate(&doc)
	}
	if _, err := credentials.WriteRouter(path, doc); err != nil {
		t.Fatal(err)
	}
	upstream := newPLUpstream()
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	f.spy.mu.Lock()
	for _, label := range []string{"chat.example.invalid", "code.example.invalid", "review.example.invalid"} {
		f.spy.backendURL[label] = server.URL
	}
	f.spy.mu.Unlock()
	return upstream
}

func plLimitConcurrency(doc *credentials.RouterDocument, provider string, concurrency int) {
	for i := range doc.Providers {
		if doc.Providers[i].ID == provider {
			doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &concurrency}
		}
	}
}

func plLimitRate(doc *credentials.RouterDocument, provider, unit, per string, limit int64) {
	for i := range doc.Providers {
		if doc.Providers[i].ID == provider {
			doc.Providers[i].Limits = &credentials.RouterLimits{Rates: []credentials.RouterRate{{Unit: unit, Per: per, Limit: limit}}}
		}
	}
}

type plHTTPResult struct {
	status int
	body   string
	err    error
}

func plPost(base, session, body string) plHTTPResult {
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(20*time.Second))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", base+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		return plHTTPResult{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-ID", session)
	req.Header.Set("Authorization", "Bearer "+t16DataToken)
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return plHTTPResult{err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return plHTTPResult{status: resp.StatusCode, body: string(raw), err: err}
}

func plPostAsync(base, session, body string) <-chan plHTTPResult {
	done := make(chan plHTTPResult, 1)
	go func() { done <- plPost(base, session, body) }()
	return done
}

func plAwait(t *testing.T, done <-chan plHTTPResult, what string) plHTTPResult {
	t.Helper()
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatalf("%s: %v", what, result.err)
		}
		return result
	case <-time.After(waitBudget(15 * time.Second)):
		t.Fatalf("%s did not finish", what)
		return plHTTPResult{}
	}
}

func plFinishReason(t *testing.T, body string) string {
	t.Helper()
	var reply struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil || len(reply.Choices) != 1 {
		t.Fatalf("reply shape: %q", body)
	}
	return reply.Choices[0].FinishReason
}

// plWaitRequestRows observes durable admission rows, not a fixed delay. The
// start row is written before dispatch, so seeing it proves the request reached
// the real Core handler.
func plWaitRequestRows(t *testing.T, f *configuredCoreFixture, want int) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(f.StateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	deadline := time.Now().Add(waitBudget(10 * time.Second))
	for {
		var total, inflight int
		err := db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN status='inflight' THEN 1 ELSE 0 END),0) FROM request_records`).Scan(&total, &inflight)
		if err == nil && total >= want && inflight >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("request rows total=%d inflight=%d err=%v want=%d", total, inflight, err, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// plBlockedCapacityWaits snapshots goroutines parked in the capacity engine's
// wait select. A goroutine parked there has already appended its waiter and
// completed a full grant pass without a slot: a grant leaves a buffered result
// and it never parks. The parent request row is written before dispatch, so it
// cannot prove this; only the real blocked call stack can.
func plBlockedCapacityWaits() map[uint64]bool {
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
		if len(fields) < 2 || fields[0] != "goroutine" {
			continue
		}
		// Only the select wait after registration counts. [running],
		// [runnable], [sync.Mutex.Lock] and pre-select work do not.
		if !strings.Contains(header, "[select") {
			continue
		}
		if !strings.Contains(stack, "internal/capacity.(*Engine).Wait(") ||
			!strings.Contains(stack, "internal/app.(*Dispatcher).awaitCapacity") {
			continue
		}
		if id, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
			parked[id] = true
		}
	}
	return parked
}

// plWaitBlockedCapacityWait waits until exactly one goroutine not present
// before this request is blocked in Engine.Wait. The snapshot excludes any
// waiter from an earlier Core; requiring one fresh match keeps another
// process-wide queue from satisfying the gate.
func plWaitBlockedCapacityWait(t *testing.T, before map[uint64]bool) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(10 * time.Second))
	for {
		now := plBlockedCapacityWaits()
		fresh := 0
		for id := range now {
			if !before[id] {
				fresh++
			}
		}
		if fresh == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("capacity wait barrier: fresh waiters=%d parked=%d baseline=%d", fresh, len(now), len(before))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func plSkips(t *testing.T, raw string) []store.FailoverSkip {
	t.Helper()
	if raw == "" {
		return nil
	}
	var skips []store.FailoverSkip
	if err := json.Unmarshal([]byte(raw), &skips); err != nil {
		t.Fatalf("skip rows %q: %v", raw, err)
	}
	return skips
}

func plWaitCapacityLog(t *testing.T, f *configuredCoreFixture) int64 {
	t.Helper()
	deadline := time.Now().Add(waitBudget(10 * time.Second))
	for {
		for _, line := range strings.Split(strings.TrimSpace(f.stderr.String()), "\n") {
			var entry struct {
				Message        string `json:"msg"`
				CapacityWaitMS *int64 `json:"capacity_wait_ms"`
			}
			if json.Unmarshal([]byte(line), &entry) != nil || entry.Message != "request" || entry.CapacityWaitMS == nil {
				continue
			}
			if *entry.CapacityWaitMS > 0 {
				return *entry.CapacityWaitMS
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no request log recorded capacity_wait_ms > 0")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestProviderLimitsSoloProvider(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	upstream := plConfigure(t, f, []string{"a", "b"}, 2, func(doc *credentials.RouterDocument) {
		plLimitConcurrency(doc, "a", 1)
	})
	gate := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	upstream.holdNext("a", gate)
	upstream.finishReasons("a", "tool_calls", "stop")
	base, stop := startConfiguredCore(t, f)
	defer func() { release(); stop() }()

	s1 := plPostAsync(base, "pl-solo-1", `{"model":"deepseek","messages":[{"role":"user","content":"solo one"}]}`)
	upstream.waitCount(t, "a", 1)
	s2 := plPostAsync(base, "pl-solo-2", `{"model":"deepseek","messages":[{"role":"user","content":"solo two"}]}`)
	s3 := plPostAsync(base, "pl-solo-3", `{"model":"deepseek","messages":[{"role":"user","content":"solo three"}]}`)
	upstream.waitCount(t, "b", 2)
	for name, result := range map[string]plHTTPResult{"S2": plAwait(t, s2, "S2"), "S3": plAwait(t, s3, "S3")} {
		if result.status != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", name, result.status, result.body)
		}
	}

	release()
	first := plAwait(t, s1, "S1")
	if first.status != http.StatusOK || plFinishReason(t, first.body) != "tool_calls" {
		t.Fatalf("S1 status=%d body=%s", first.status, first.body)
	}
	upstream.waitIdle(t, "a")
	waitForTerminalRecord(t, filepath.Join(f.StateDir, platform.DatabaseName), 3)

	continuation := plPostAsync(base, "pl-solo-1", `{"model":"deepseek","messages":[{"role":"assistant","content":"continue synthetic tool result"}]}`)
	upstream.waitCount(t, "a", 2)
	second := plAwait(t, continuation, "S1 continuation")
	if second.status != http.StatusOK || plFinishReason(t, second.body) != "stop" {
		t.Fatalf("continuation status=%d body=%s", second.status, second.body)
	}
	waitForTerminalRecord(t, filepath.Join(f.StateDir, platform.DatabaseName), 4)
	stop()
	if got := upstream.maxActive("a"); got != 1 {
		t.Fatalf("provider a max concurrent requests=%d want 1", got)
	}
	if got := len(upstream.attempts("a")); got != 2 {
		t.Fatalf("provider a attempts=%d want 2", got)
	}

	durable := configuredDurable(t, f)
	if len(durable.RecentRequests) != 4 {
		t.Fatalf("request rows=%d want 4", len(durable.RecentRequests))
	}
	effectiveB := 0
	continuations := 0
	for _, record := range durable.RecentRequests {
		if record.TurnKind == "continuation" {
			continuations++
			if record.EffectiveProvider == nil || *record.EffectiveProvider != "a" {
				t.Fatalf("S1 continuation provider=%v", record.EffectiveProvider)
			}
		}
		if record.EffectiveProvider == nil || *record.EffectiveProvider != "b" {
			continue
		}
		effectiveB++
		if record.AttemptCount != 1 {
			t.Fatalf("capacity-skipped attempt_count=%d want 1", record.AttemptCount)
		}
		skips := plSkips(t, record.FailoverSkips)
		if len(skips) != 1 || skips[0].Provider != "a" || skips[0].Reason != store.SkipReasonCapacity {
			t.Fatalf("S2/S3 skips=%+v", skips)
		}
	}
	if effectiveB != 2 || continuations != 1 {
		t.Fatalf("effective-b=%d continuations=%d", effectiveB, continuations)
	}
}

func TestProviderLimitsQueuedSessionTakesOver(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	upstream := plConfigure(t, f, []string{"a", "b"}, 2, func(doc *credentials.RouterDocument) {
		plLimitConcurrency(doc, "a", 1)
		plLimitConcurrency(doc, "b", 1)
	})
	gateA := make(chan struct{})
	gateB := make(chan struct{})
	var releaseA, releaseB sync.Once
	releaseGateA := func() { releaseA.Do(func() { close(gateA) }) }
	releaseGateB := func() { releaseB.Do(func() { close(gateB) }) }
	upstream.holdNext("a", gateA)
	upstream.holdNext("b", gateB)
	base, stop := startConfiguredCore(t, f)
	defer func() { releaseGateA(); releaseGateB(); stop() }()

	s1 := plPostAsync(base, "pl-queued-1", `{"model":"deepseek","messages":[{"role":"user","content":"queued one"}]}`)
	upstream.waitCount(t, "a", 1)
	s2 := plPostAsync(base, "pl-queued-2", `{"model":"deepseek","messages":[{"role":"user","content":"queued two"}]}`)
	upstream.waitCount(t, "b", 1)
	baseline := plBlockedCapacityWaits()
	s3 := plPostAsync(base, "pl-queued-3", `{"model":"deepseek","messages":[{"role":"user","content":"queued three"}]}`)
	plWaitRequestRows(t, f, 3)
	if attempts := append(upstream.attempts("a"), upstream.attempts("b")...); len(attempts) != 2 {
		t.Fatalf("S3 dispatched before a slot freed: a=%d b=%d", len(upstream.attempts("a")), len(upstream.attempts("b")))
	}
	// The parent row only proves admission, which precedes dispatch. S3 must
	// reach its real engine wait before A is freed, or the release legitimately
	// becomes a direct no-wait admission and capacity_wait_ms stays zero.
	plWaitBlockedCapacityWait(t, baseline)

	releaseGateA()
	first := plAwait(t, s1, "S1")
	if first.status != http.StatusOK || plFinishReason(t, first.body) != "stop" {
		t.Fatalf("S1 status=%d body=%s", first.status, first.body)
	}
	upstream.waitCount(t, "a", 2)
	third := plAwait(t, s3, "S3")
	if third.status != http.StatusOK {
		t.Fatalf("S3 status=%d body=%s", third.status, third.body)
	}
	if got := len(upstream.attempts("a")); got != 2 {
		t.Fatalf("provider a attempts=%d want S1 then S3", got)
	}
	if got := len(upstream.attempts("b")); got != 1 {
		t.Fatalf("provider b attempts=%d want only S2", got)
	}
	if waited := plWaitCapacityLog(t, f); waited <= 0 {
		t.Fatalf("capacity_wait_ms=%d want positive", waited)
	}

	releaseGateB()
	second := plAwait(t, s2, "S2")
	if second.status != http.StatusOK {
		t.Fatalf("S2 status=%d body=%s", second.status, second.body)
	}
	stop()
}

func TestProviderLimitsRPSWaitsThenSends(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	upstream := plConfigure(t, f, []string{"a"}, 1, func(doc *credentials.RouterDocument) {
		plLimitRate(doc, "a", "requests", "second", 1)
	})
	base, stop := startConfiguredCore(t, f)
	defer stop()

	// The control PUT omits private limits; the production candidate builder
	// must preserve the on-disk provider limits rather than dropping them.
	cfg := c2Get(t, f)
	rpPutConfig(t, f, rpConfigUpdateBody(t, cfg, nil))
	saved, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if err != nil || len(saved.Providers) == 0 || saved.Providers[0].Limits == nil || len(saved.Providers[0].Limits.Rates) != 1 {
		t.Fatalf("omitted-limits PUT dropped provider limits: %+v err=%v", saved.Providers, err)
	}

	first := plPostAsync(base, "pl-rps-1", `{"model":"deepseek","messages":[{"role":"user","content":"rps one"}]}`)
	upstream.waitCount(t, "a", 1)
	firstResult := plAwait(t, first, "first RPS request")
	if firstResult.status != http.StatusOK {
		t.Fatalf("first status=%d body=%s", firstResult.status, firstResult.body)
	}

	second := plPostAsync(base, "pl-rps-2", `{"model":"deepseek","messages":[{"role":"user","content":"rps two"}]}`)
	upstream.waitCount(t, "a", 2)
	secondResult := plAwait(t, second, "second RPS request")
	if secondResult.status != http.StatusOK {
		t.Fatalf("second status=%d body=%s", secondResult.status, secondResult.body)
	}
	attempts := upstream.attempts("a")
	if len(attempts) != 2 {
		t.Fatalf("provider a attempts=%d want 2", len(attempts))
	}
	elapsed := attempts[1].Sub(attempts[0])
	t.Logf("RPS upstream interval=%v", elapsed)
	// The first admission counts from its 10 ms segment end for a full second;
	// 900 ms is the safe wall-clock lower bound with real transport timestamps.
	if elapsed < 900*time.Millisecond {
		t.Fatalf("RPS window too short: %v", elapsed)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("RPS request waited too long: %v", elapsed)
	}
	stop()
}
