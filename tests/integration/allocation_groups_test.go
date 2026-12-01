// Offline end-to-end acceptance for allocation routing: the spec §9 decision
// matrix, the day/night/continuation/restart lifecycle and the versioned
// control/wire surface.
//
// Every subtest owns one isolated real app.Run Core with a synthetic
// HOME/config/state tree, env-referenced credentials and loopback fake
// upstreams. Nothing here reads a real provider, user configuration, database or
// GUI state, and no assertion reimplements the production selector, classifier
// or ranking: only real delivered provider sequences, durable rows and control
// payloads are checked. Every helper name is prefixed so the shared harness and
// the T35 lifecycle file cannot collide.
package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/jsonstrict"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/targetgroup"
)

const (
	t34Session     = "t34-allocation-session"
	t34Endpoint    = "deepseek"
	t34Prompt      = "t34 synthetic allocation prompt"
	t34RawSentinel = "T34_RAW_UPSTREAM_SENTINEL"
)

// t34Reply is one scripted upstream outcome. A non-nil gate holds the response
// until it is closed or the client leaves.
type t34Reply struct {
	status  int
	headers map[string]string
	body    string
	gate    <-chan struct{}
}

// t34Upstream is one loopback backend with its own reply sequence.
type t34Upstream struct {
	mu      sync.Mutex
	replies []t34Reply
	next    int
	starts  []time.Time
}

func newT34Upstream(replies ...t34Reply) *t34Upstream {
	return &t34Upstream{replies: replies}
}

func (u *t34Upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		// The Core may read the vendor quota from the same origin after an
		// eligible 429. These fixtures model inference only, so answer the
		// read without consuming a scripted reply or counting a send.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"quota_read_not_supported"}`)
		return
	}
	u.mu.Lock()
	index := u.next
	if index >= len(u.replies) {
		index = len(u.replies) - 1
	}
	reply := u.replies[index]
	u.next++
	u.starts = append(u.starts, time.Now())
	u.mu.Unlock()
	if reply.gate != nil {
		select {
		case <-reply.gate:
		case <-r.Context().Done():
			return
		}
	}
	header := w.Header()
	for name, value := range reply.headers {
		header.Set(name, value)
	}
	header.Set("Content-Type", "application/json")
	status := reply.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, reply.body)
}

func (u *t34Upstream) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.next
}

func (u *t34Upstream) startsAt() []time.Time {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]time.Time(nil), u.starts...)
}

func (u *t34Upstream) callsNow() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.next
}

// waitStartedAt waits until this backend has served at least want+1 requests.
func (u *t34Upstream) waitStartedAt(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(15 * time.Second))
	for {
		if u.callsNow() > want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("upstream request never started beyond %d", want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

const t34ChatBody = `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"cached_tokens":0}}`

func t34OK() t34Reply { return t34Reply{status: http.StatusOK, body: t34ChatBody} }

func t34Status(status int, retryAfter string, sentinel bool) t34Reply {
	headers := map[string]string{}
	if retryAfter != "" {
		headers["Retry-After"] = retryAfter
	}
	body := `{"error":{"message":"synthetic upstream failure"}}`
	if sentinel {
		body = `{"error":{"message":"` + t34RawSentinel + `"}}`
	}
	return t34Reply{status: status, headers: headers, body: body}
}

// t34Backends is one isolated Core fixture plus its three per-provider fake
// backends. The hot fixture maps a/b/c to the three catalog templates, so each
// logical provider label owns exactly one scripted backend.
type t34Backends struct {
	f       *configuredCoreFixture
	a, b, c *t34Upstream
	base    string
	stop    func()
}

func t34NewFixture(t *testing.T) *t34Backends {
	t.Helper()
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	tb := &t34Backends{f: f, a: newT34Upstream(t34OK()), b: newT34Upstream(t34OK()), c: newT34Upstream(t34OK())}
	f.spy.mu.Lock()
	defer f.spy.mu.Unlock()
	for label, upstream := range map[string]*t34Upstream{
		"chat.example.invalid": tb.a, "code.example.invalid": tb.b, "review.example.invalid": tb.c,
	} {
		server := httptest.NewServer(upstream)
		t.Cleanup(server.Close)
		f.spy.backendURL[label] = server.URL
	}
	return tb
}

func (tb *t34Backends) start(t *testing.T) {
	t.Helper()
	tb.base, tb.stop = startConfiguredCore(t, tb.f)
	t.Cleanup(tb.stop)
}

func t34Card(id string) routepolicy.Card { return routepolicy.Card{Provider: id} }

func t34Sequential(id string, members ...routepolicy.Card) routepolicy.Group {
	return routepolicy.Group{ID: id, Name: id, Kind: routepolicy.KindAllocation, Mode: "sequential", Members: members}
}

func t34CardPtr(card routepolicy.Card) *routepolicy.Card { return &card }

// t34PublishGroupDocument rewrites router.json, before Core startup, as a real
// version-6 document whose single "deepseek" link carries the supplied route.
// mutate may add schedules, groups or provider limits.
func t34PublishGroupDocument(t *testing.T, tb *t34Backends, route []routepolicy.Card, groups []routepolicy.Group, mutate func(*credentials.RouterDocument)) {
	t.Helper()
	doc, err := credentials.ReadRouter(filepath.Join(tb.f.StateDir, "router.json"))
	if err != nil {
		t.Fatalf("read fixture router: %v", err)
	}
	doc.Version = credentials.RouterVersionCurrent
	doc.TargetGroups = nil
	if len(doc.Links) != 1 || doc.Links[0].ID != "deepseek" {
		t.Fatalf("fixture links=%+v", doc.Links)
	}
	link := &doc.Links[0]
	link.Providers = nil
	link.Failover = nil
	link.TargetGroup = nil
	link.Route = route
	link.Attempts = 2
	doc.Schedules = nil
	doc.Groups = groups
	for i := range doc.Providers {
		doc.Providers[i].Protocol = protocol.OpenAIChat
	}
	if mutate != nil {
		mutate(&doc)
	}
	if _, err := credentials.WriteRouter(filepath.Join(tb.f.StateDir, "router.json"), doc); err != nil {
		t.Fatalf("write allocation router: %v", err)
	}
}

func t34Post(t *testing.T, base, sessionID, lastRole string, extra map[string]string) (int, string) {
	t.Helper()
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":%q,"content":%q}]}`, t34Endpoint, lastRole, t34Prompt)
	req, err := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+t16DataToken)
	if sessionID != "" {
		req.Header.Set("X-Session-ID", sessionID)
	}
	for name, value := range extra {
		req.Header.Set(name, value)
	}
	tr := &http.Transport{Proxy: nil}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr, Timeout: waitBudget(30 * time.Second)}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(raw)
}

func t34PostOK(t *testing.T, base, sessionID, lastRole string) string {
	t.Helper()
	status, raw := t34Post(t, base, sessionID, lastRole, nil)
	if status != http.StatusOK {
		t.Fatalf("request status=%d body=%s", status, raw)
	}
	return raw
}

type t34Async struct {
	status int
	body   string
	err    error
}

// t34PostAsync sends one real inbound request without a client timeout, so a
// parked capacity wait can be observed and cancelled.
func t34PostAsync(base, sessionID, lastRole string) (context.CancelFunc, <-chan t34Async) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan t34Async, 1)
	go func() {
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":%q,"content":%q}]}`, t34Endpoint, lastRole, t34Prompt)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			done <- t34Async{err: err}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+t16DataToken)
		req.Header.Set("X-Session-ID", sessionID)
		tr := &http.Transport{Proxy: nil}
		defer tr.CloseIdleConnections()
		resp, err := (&http.Client{Transport: tr}).Do(req)
		if err != nil {
			done <- t34Async{err: err}
			return
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		done <- t34Async{status: resp.StatusCode, body: string(raw), err: err}
	}()
	return cancel, done
}

func t34Await(t *testing.T, done <-chan t34Async, what string) t34Async {
	t.Helper()
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatalf("%s: %v", what, result.err)
		}
		return result
	case <-time.After(waitBudget(25 * time.Second)):
		t.Fatalf("%s did not finish", what)
		return t34Async{}
	}
}

func t34Durable(t *testing.T, f *configuredCoreFixture) store.RoutingSnapshotData {
	t.Helper()
	return configuredDurable(t, f)
}

func t34RecordBySession(t *testing.T, data store.RoutingSnapshotData, sessionID string) store.TurnRequestRecord {
	t.Helper()
	hash, err := t34SessionHash("deepseek", sessionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range data.RecentRequests {
		if rec.SessionHash == hash {
			return rec
		}
	}
	t.Fatalf("no durable request for session %q", sessionID)
	return store.TurnRequestRecord{}
}

func t34ContinuationRecord(t *testing.T, data store.RoutingSnapshotData) store.TurnRequestRecord {
	t.Helper()
	for _, rec := range data.RecentRequests {
		if rec.TurnKind == "continuation" {
			return rec
		}
	}
	t.Fatal("no continuation row")
	return store.TurnRequestRecord{}
}

func t34LatestRecord(t *testing.T, data store.RoutingSnapshotData) store.TurnRequestRecord {
	t.Helper()
	var last store.TurnRequestRecord
	for _, rec := range data.RecentRequests {
		if rec.StartedAtMS >= last.StartedAtMS {
			last = rec
		}
	}
	if last.RequestID == "" {
		t.Fatal("no durable request rows")
	}
	return last
}

// t34AwaitRequestTerminal waits a bounded time for exactly one durable row
// with this session hash and request id, and returns it once terminal. A
// missing or duplicated row is a failure, never a skip: this exact identity is
// the only proof that the cold wait's own local end was recorded.
func t34AwaitRequestTerminal(t *testing.T, f *configuredCoreFixture, hash, requestID string) store.TurnRequestRecord {
	t.Helper()
	deadline := time.Now().Add(waitBudget(10 * time.Second))
	for {
		var found []store.TurnRequestRecord
		for _, rec := range t34Durable(t, f).RecentRequests {
			if rec.SessionHash == hash && rec.RequestID == requestID {
				found = append(found, rec)
			}
		}
		if len(found) > 1 {
			t.Fatalf("request %s owns %d durable rows", requestID, len(found))
		}
		if len(found) == 1 && found[0].Status != "inflight" {
			return found[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("request %s never reached one durable terminal row", requestID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func t34SessionHash(endpoint, sessionID string) (string, error) {
	return session.IdentifyEndpoint(http.Header{"X-Session-Id": []string{sessionID}}, endpoint, []byte(t16HMACKey))
}

func t34State(t *testing.T, f *configuredCoreFixture, sessionID string) store.AllocationState {
	t.Helper()
	hash, err := t34SessionHash("deepseek", sessionID)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(f.StateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	state, err := st.LoadAllocationState(context.Background(), hash, "deepseek")
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// t34ParkedAllocationWaits snapshots goroutines parked in the allocation
// capacity entry (Engine.WaitSelect reached through runAllocationCapacityWait).
// The request row cannot prove this: only the real blocked call stack can.
func t34ParkedAllocationWaits() map[uint64]bool {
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

// t34WaitParkedAllocationWait waits until one goroutine not present before this
// request is blocked in the allocation capacity wait.
func t34WaitParkedAllocationWait(t *testing.T, before map[uint64]bool) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(10 * time.Second))
	for {
		now := t34ParkedAllocationWaits()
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
			t.Fatalf("allocation capacity wait barrier: fresh waiters=%d parked=%d baseline=%d", fresh, len(now), len(before))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// t34AwailCancelled resolves a deliberately cancelled request: the client error
// is the expected local cancellation, not a test failure.
func t34AwaitCancelled(t *testing.T, done <-chan t34Async, what string) {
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

// ---------------------------------------------------------------------------
// Family 1: spec §9 decision matrix, one subtest per row.
// ---------------------------------------------------------------------------

func TestAllocationOfflineDecisionMatrix(t *testing.T) {
	t.Run("row1 ordered front sendable", func(t *testing.T) {
		tb := t34NewFixture(t)
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"), t34Card("c"))}, nil)
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		tb.stop()
		if tb.a.calls() != 1 || tb.b.calls() != 0 || tb.c.calls() != 0 {
			t.Fatalf("ordered sends a=%d b=%d c=%d", tb.a.calls(), tb.b.calls(), tb.c.calls())
		}
		data := t34Durable(t, tb.f)
		rec := t34RecordBySession(t, data, t34Session)
		if rec.AttemptCount != 1 || rec.Status != "completed" {
			t.Fatalf("row1 record=%+v", rec)
		}
		alloc := data.Allocations[rec.RequestID]
		if alloc == nil || alloc.State != "bound" || alloc.Path == nil || len(alloc.Path.Nodes) != 1 ||
			alloc.Path.Nodes[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
			t.Fatalf("row1 allocation=%+v", alloc)
		}
	})

	t.Run("row2 front full considers next", func(t *testing.T) {
		tb := t34NewFixture(t)
		gate := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(gate) }) }
		defer release()
		tb.a.replies = []t34Reply{{status: 200, body: t34ChatBody, gate: gate}}
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))},
			func(doc *credentials.RouterDocument) {
				for i := range doc.Providers {
					if doc.Providers[i].ID == "a" {
						one := 1
						doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &one}
					}
				}
			})
		tb.start(t)

		// S1 holds A's only slot; S2 is a fresh allocation, so A's local
		// fullness moves it to B without any fake upstream failure.
		_, held := t34PostAsync(tb.base, "t34-hold-a", "user")
		tb.a.waitStartedAt(t, 0)
		if status, body := t34Post(t, tb.base, "t34-overflow", "user", nil); status != http.StatusOK {
			t.Fatalf("row2 overflow status=%d body=%s", status, body)
		}
		if tb.b.calls() != 1 || tb.a.calls() != 1 {
			t.Fatalf("row2 sends a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		release()
		_ = t34Await(t, held, "held A request")
		tb.stop()
		data := t34Durable(t, tb.f)
		overflow := t34RecordBySession(t, data, "t34-overflow")
		// A was locally full, so the node chose B as its one member and sent
		// once: no fabricated upstream failure and no extra attempt.
		if overflow.AttemptCount != 1 || overflow.ProviderID != "b" ||
			overflow.EffectiveProvider == nil || *overflow.EffectiveProvider != "b" ||
			overflow.FailoverState != "not_needed" {
			t.Fatalf("row2 overflow record=%+v", overflow)
		}
		if data.Allocations[overflow.RequestID] == nil {
			t.Fatalf("row2 overflow lost its allocation observation")
		}
	})

	t.Run("row2b all full parks in the real wait", func(t *testing.T) {
		tb := t34NewFixture(t)
		gateA, gateB := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		release := func() {
			releaseOnce.Do(func() {
				close(gateA)
				close(gateB)
			})
		}
		defer release()
		tb.a.replies = []t34Reply{{status: 200, body: t34ChatBody, gate: gateA}}
		tb.b.replies = []t34Reply{{status: 200, body: t34ChatBody, gate: gateB}}
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))},
			func(doc *credentials.RouterDocument) {
				for i := range doc.Providers {
					if doc.Providers[i].ID == "a" || doc.Providers[i].ID == "b" {
						one := 1
						doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &one}
					}
				}
			})
		tb.start(t)
		_, heldA := t34PostAsync(tb.base, "t34-hold-a", "user")
		tb.a.waitStartedAt(t, 0)
		_, heldB := t34PostAsync(tb.base, "t34-hold-b", "user")
		tb.b.waitStartedAt(t, 0)
		before := t34ParkedAllocationWaits()
		cancel, parked := t34PostAsync(tb.base, "t34-parked", "user")
		t34WaitParkedAllocationWait(t, before)
		tb.a.mu.Lock()
		aCalls := tb.a.next
		tb.a.mu.Unlock()
		tb.b.mu.Lock()
		bCalls := tb.b.next
		tb.b.mu.Unlock()
		if aCalls != 1 || bCalls != 1 {
			t.Fatalf("row2b all-full sent a=%d b=%d", aCalls, bCalls)
		}
		cancel()
		t34AwaitCancelled(t, parked, "parked cancel")
		release()
		_ = t34Await(t, heldA, "held A request")
		_ = t34Await(t, heldB, "held B request")
		tb.stop()
	})

	t.Run("row3 bound full waits only its target", func(t *testing.T) {
		tb := t34NewFixture(t)
		gate := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(gate) }) }
		defer release()
		tb.a.replies = []t34Reply{t34OK(), {status: 200, body: t34ChatBody, gate: gate}}
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))},
			func(doc *credentials.RouterDocument) {
				for i := range doc.Providers {
					if doc.Providers[i].ID == "a" {
						one := 1
						doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &one}
					}
				}
			})
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		// The session is now bound to A; hold A's slot and prove the next turn
		// waits on that target instead of moving to B.
		_, held := t34PostAsync(tb.base, t34Session, "assistant")
		tb.a.waitStartedAt(t, 1)
		before := t34ParkedAllocationWaits()
		cancel, parked := t34PostAsync(tb.base, t34Session, "assistant")
		t34WaitParkedAllocationWait(t, before)
		if tb.a.calls() != 2 || tb.b.calls() != 0 {
			t.Fatalf("row3 bound wait sent a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		cancel()
		t34AwaitCancelled(t, parked, "bound cancel")
		state := t34State(t, tb.f, t34Session)
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
			t.Fatalf("row3 binding changed: %+v", state.Bindings)
		}
		release()
		_ = t34Await(t, held, "held bound request")
		tb.stop()
	})

	t.Run("row4 cooling entry is skipped by health", func(t *testing.T) {
		tb := t34NewFixture(t)
		tb.a.replies = []t34Reply{t34Status(http.StatusTooManyRequests, "", false)}
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))}, nil)
		tb.start(t)
		t34PostOK(t, tb.base, "t34-cool-1", "user") // A 429 -> legal fallback B
		// The real health projection keeps the reason before the next turn:
		// A is cooling with a retry instant, never a fabricated capacity skip.
		status, raw, err := c2HTTP(tb.f, "GET", "/api/v3/providers/a/health", nil)
		var report control.ProviderHealth
		if err != nil || status != http.StatusOK || json.Unmarshal(raw, &report) != nil {
			t.Fatalf("row4 health status=%d err=%v body=%s", status, err, raw)
		}
		cooling := false
		for _, observation := range report.Observations {
			if observation.State == "cooling" && observation.RetryAt != nil {
				cooling = true
			}
		}
		if !cooling {
			t.Fatalf("row4 health lost the cooling reason: %+v", report.Observations)
		}
		t34PostOK(t, tb.base, "t34-cool-2", "user") // A cooling -> skip, B
		tb.stop()
		if tb.a.calls() != 1 || tb.b.calls() != 2 {
			t.Fatalf("row4 sends a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		data := t34Durable(t, tb.f)
		second := t34RecordBySession(t, data, "t34-cool-2")
		if second.AttemptCount != 1 || second.EffectiveProvider == nil || *second.EffectiveProvider != "b" ||
			second.ProviderID != "b" {
			t.Fatalf("row4 second record=%+v", second)
		}
	})

	t.Run("row5 classified non-429 rejection falls back within N", func(t *testing.T) {
		tb := t34NewFixture(t)
		tb.a.replies = []t34Reply{t34Status(http.StatusServiceUnavailable, "", false)}
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))}, nil)
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		tb.stop()
		if tb.a.calls() != 1 || tb.b.calls() != 1 {
			t.Fatalf("row5 sends a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		data := t34Durable(t, tb.f)
		rec := t34RecordBySession(t, data, t34Session)
		if rec.AttemptCount != 2 || rec.FailoverState != "used" ||
			rec.EffectiveProvider == nil || *rec.EffectiveProvider != "b" {
			t.Fatalf("row5 record=%+v", rec)
		}
		alloc := data.Allocations[rec.RequestID]
		if alloc == nil || len(alloc.Attempts) != 2 || alloc.Attempts[0].Scope != "allocation" ||
			alloc.Attempts[0].Path == nil || alloc.Path == nil {
			t.Fatalf("row5 allocation=%+v", alloc)
		}
		// The confirmed switch names the member that actually answered.
		if alloc.Path.Nodes[0].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) {
			t.Fatalf("row5 confirmed member=%+v", alloc.Path.Nodes)
		}
		if alloc.Attempts[0].Path.Nodes[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
			t.Fatalf("row5 failed attempt path=%+v", alloc.Attempts[0].Path.Nodes)
		}
	})

	t.Run("row6 eligible 429 waits and resends the same provider", func(t *testing.T) {
		tb := t34NewFixture(t)
		tb.a.replies = []t34Reply{t34Status(http.StatusTooManyRequests, "1", true), t34OK()}
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))}, nil)
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		tb.stop()
		if tb.a.calls() != 2 || tb.b.calls() != 0 {
			t.Fatalf("row6 sends a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		starts := tb.a.startsAt()
		if len(starts) != 2 || starts[1].Sub(starts[0]) < 900*time.Millisecond {
			t.Fatalf("row6 wait interval=%v", starts)
		}
		data := t34Durable(t, tb.f)
		rec := t34RecordBySession(t, data, t34Session)
		alloc := data.Allocations[rec.RequestID]
		if rec.AttemptCount != 2 || alloc == nil || len(alloc.Attempts) != 2 || len(alloc.Waits) != 1 ||
			alloc.Waits[0].Kind != "upstream_429" || alloc.Waits[0].Attempt != 1 || alloc.Waits[0].ElapsedMS < 900 {
			t.Fatalf("row6 record/alloc=%+v/%+v", rec, alloc)
		}
		for _, attempt := range alloc.Attempts {
			if attempt.Scope != "allocation" || attempt.Path == nil {
				t.Fatalf("row6 attempt evidence=%+v", alloc.Attempts)
			}
		}
		if bytes.Contains([]byte(rec.FailoverSkips), []byte(t34RawSentinel)) {
			t.Fatalf("row6 skip leaked the raw upstream body")
		}
	})

	t.Run("row7 no reliable hint falls back without waiting", func(t *testing.T) {
		tb := t34NewFixture(t)
		tb.a.replies = []t34Reply{t34Status(http.StatusTooManyRequests, "", false)}
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))}, nil)
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		tb.stop()
		if tb.a.calls() != 1 || tb.b.calls() != 1 {
			t.Fatalf("row7 sends a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		data := t34Durable(t, tb.f)
		rec := t34RecordBySession(t, data, t34Session)
		if rec.AttemptCount != 2 || rec.EffectiveProvider == nil || *rec.EffectiveProvider != "b" {
			t.Fatalf("row7 record=%+v", rec)
		}
		alloc := data.Allocations[rec.RequestID]
		if alloc == nil || len(alloc.Waits) != 0 {
			t.Fatalf("row7 invented a 429 wait: %+v", alloc)
		}
	})

	t.Run("row7b wait beyond the shared budget falls back immediately", func(t *testing.T) {
		tb := t34NewFixture(t)
		tb.a.replies = []t34Reply{t34Status(http.StatusTooManyRequests, "61", false)}
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))}, nil)
		tb.start(t)
		started := time.Now()
		t34PostOK(t, tb.base, t34Session, "user")
		elapsed := time.Since(started)
		tb.stop()
		if elapsed > 5*time.Second {
			t.Fatalf("over-budget hint slept %v", elapsed)
		}
		if tb.a.calls() != 1 || tb.b.calls() != 1 {
			t.Fatalf("row7b sends a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		alloc := t34AllocationRecord(t, t34Durable(t, tb.f))
		if alloc == nil || len(alloc.Waits) != 0 {
			t.Fatalf("row7b charged a wait: %+v", alloc)
		}
	})

	t.Run("row8 N exhausted returns the last real 429", func(t *testing.T) {
		tb := t34NewFixture(t)
		tb.a.replies = []t34Reply{t34Status(http.StatusTooManyRequests, "1", false), t34Status(http.StatusTooManyRequests, "1", false)}
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))}, nil)
		tb.start(t)
		status, body := t34Post(t, tb.base, t34Session, "user", nil)
		tb.stop()
		if status != http.StatusTooManyRequests || clientErrorCode([]byte(body)) != "upstream_rate_limited" {
			t.Fatalf("row8 terminal status=%d body=%s", status, body)
		}
		if tb.a.calls() != 2 || tb.b.calls() != 0 {
			t.Fatalf("row8 sends a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		data := t34Durable(t, tb.f)
		alloc := data.Allocations[t34RecordBySession(t, data, t34Session).RequestID]
		if alloc == nil || len(alloc.Attempts) != 2 || len(alloc.Waits) != 1 {
			t.Fatalf("row8 N accounting=%+v", alloc)
		}
	})

	t.Run("row9 HTTP 200 shape failure adds no retry", func(t *testing.T) {
		tb := t34NewFixture(t)
		tb.a.replies = []t34Reply{{status: 200, body: `{"choices":[{"index":0,"message":{"role":"assistant","content":"a"}},{"index":1,"message":{"role":"assistant","content":"b"}}]}`}}
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))}, nil)
		tb.start(t)
		status, raw := t34Post(t, tb.base, t34Session, "user", nil)
		tb.stop()
		if status != http.StatusBadGateway {
			t.Fatalf("row9 status=%d body=%s", status, raw)
		}
		if tb.a.calls() != 1 || tb.b.calls() != 0 {
			t.Fatalf("row9 sends a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		data := t34Durable(t, tb.f)
		rec := t34RecordBySession(t, data, t34Session)
		if rec.Status != "failed" || rec.AttemptCount != 1 || rec.ErrorCode == nil {
			t.Fatalf("row9 record=%+v", rec)
		}
	})

	t.Run("row9b cancellation during a real capacity wait never replays", func(t *testing.T) {
		tb := t34NewFixture(t)
		gateA, gateB := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		release := func() {
			releaseOnce.Do(func() {
				close(gateA)
				close(gateB)
			})
		}
		defer release()
		tb.a.replies = []t34Reply{{status: 200, body: t34ChatBody, gate: gateA}}
		tb.b.replies = []t34Reply{{status: 200, body: t34ChatBody, gate: gateB}}
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))},
			func(doc *credentials.RouterDocument) {
				for i := range doc.Providers {
					if doc.Providers[i].ID == "a" || doc.Providers[i].ID == "b" {
						one := 1
						doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &one}
					}
				}
			})
		tb.start(t)
		_, heldA := t34PostAsync(tb.base, "t34-hold-a", "user")
		tb.a.waitStartedAt(t, 0)
		_, heldB := t34PostAsync(tb.base, "t34-hold-b", "user")
		tb.b.waitStartedAt(t, 0)
		before := t34ParkedAllocationWaits()
		cancel, parked := t34PostAsync(tb.base, "t34-cancel-wait", "user")
		t34WaitParkedAllocationWait(t, before)
		cancel()
		t34AwaitCancelled(t, parked, "cancel while parked")
		if tb.a.calls() != 1 || tb.b.calls() != 1 {
			t.Fatalf("row9b cancel sent a=%d b=%d", tb.a.calls(), tb.b.calls())
		}
		release()
		_ = t34Await(t, heldA, "held A request")
		_ = t34Await(t, heldB, "held B request")
		tb.stop()
		data := t34Durable(t, tb.f)
		hash, err := t34SessionHash("deepseek", "t34-cancel-wait")
		if err != nil {
			t.Fatal(err)
		}
		for _, rec := range data.RecentRequests {
			if rec.SessionHash != hash {
				continue
			}
			if rec.AttemptCount != 0 || rec.DispatchStarted != nil && *rec.DispatchStarted {
				t.Fatalf("row9b cancelled wait dispatched: %+v", rec)
			}
		}
	})

	t.Run("row9c read failure after headers never replays", func(t *testing.T) {
		tb := t34NewFixture(t)
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))}, nil)
		// The first backend announces a 200 response and then aborts the
		// connection before any body byte: an existing read failure, not a
		// classified HTTP rejection.
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
			panic(http.ErrAbortHandler)
		}))
		defer server.Close()
		tb.f.spy.mu.Lock()
		tb.f.spy.backendURL["chat.example.invalid"] = server.URL
		tb.f.spy.mu.Unlock()
		tb.start(t)
		status, raw := t34Post(t, tb.base, t34Session, "user", nil)
		tb.stop()
		if tb.b.calls() != 0 {
			t.Fatalf("row9c replayed the read failure to b=%d", tb.b.calls())
		}
		data := t34Durable(t, tb.f)
		rec := t34RecordBySession(t, data, t34Session)
		if rec.AttemptCount != 1 || rec.EffectiveProvider != nil {
			t.Fatalf("row9c record=%+v status=%d body=%s", rec, status, raw)
		}
		if rec.ErrorCode == nil || (*rec.ErrorCode != "upstream_read_failed" && *rec.ErrorCode != "upstream_unavailable") {
			t.Fatalf("row9c error code=%v", rec.ErrorCode)
		}
	})

	t.Run("row10 confirmed switch persists and restart does not replay", func(t *testing.T) {
		tb := t34NewFixture(t)
		tb.a.replies = []t34Reply{t34Status(http.StatusServiceUnavailable, "", false)}
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))}, nil)
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		data := t34Durable(t, tb.f)
		rec := t34RecordBySession(t, data, t34Session)
		if rec.EffectiveProvider == nil || *rec.EffectiveProvider != "b" {
			t.Fatalf("row10 effective provider=%v", rec.EffectiveProvider)
		}
		state := t34State(t, tb.f, t34Session)
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) {
			t.Fatalf("row10 durable binding=%+v", state.Bindings)
		}
		tb.stop()
		aCalls, bCalls := tb.a.calls(), tb.b.calls()
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		tb.stop()
		if tb.a.calls() != aCalls || tb.b.calls() != bCalls+1 {
			t.Fatalf("row10 restart sends a=%d b=%d want a=%d b=%d", tb.a.calls(), tb.b.calls(), aCalls, bCalls+1)
		}
	})

	t.Run("row11b changed rule invalidates the node binding", func(t *testing.T) {
		tb := t34NewFixture(t)
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}}, nil, t34DayNightDocument)
		path := filepath.Join(tb.f.StateDir, "router.json")
		doc, err := credentials.ReadRouter(path)
		if err != nil {
			t.Fatal(err)
		}
		ttl := 86400
		for i := range doc.Providers {
			doc.Providers[i].CacheTTLSeconds = &ttl
		}
		if _, err := credentials.WriteRouter(path, doc); err != nil {
			t.Fatal(err)
		}
		rpSetClock(t, tb.f, time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC))
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		state := t34State(t, tb.f, t34Session)
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "group", ID: "work"}) {
			t.Fatalf("row11b initial binding=%+v", state.Bindings)
		}
		// A substantive edit of the nested rule's window changes the rule
		// identity: the node binding must be invalidated and re-allocated.
		t34PutSchedules(t, tb.f, []routepolicy.Schedule{{ID: "day", Name: "day", Timezone: "Etc/UTC",
			When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "11:00", End: "18:00"}}}})
		t34PostOK(t, tb.base, t34Session, "user")
		tb.stop()
		data := t34Durable(t, tb.f)
		var changed *store.AllocationRecord
		for _, rec := range data.RecentRequests {
			if alloc := data.Allocations[rec.RequestID]; alloc != nil && alloc.Reason == "rules_changed" {
				changed = alloc
			}
		}
		if changed == nil || changed.Path == nil || len(changed.Path.Nodes) != 1 ||
			changed.Path.Nodes[0].Member != (store.AllocationMember{Kind: "group", ID: "work"}) {
			t.Fatalf("row11b allocation reason=%+v", changed)
		}
		// At 10:00 the new window no longer matches, so the rule yields B while
		// the outer member stays work.
		if tb.a.calls() != 1 || tb.b.calls() != 1 || tb.c.calls() != 0 {
			t.Fatalf("row11b sends a=%d b=%d c=%d", tb.a.calls(), tb.b.calls(), tb.c.calls())
		}
	})

	t.Run("row11 removed member rebinds instead of reviving", func(t *testing.T) {
		tb := t34NewFixture(t)
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{
				{ID: "old", Name: "old", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{t34Card("a"), t34Card("b")}},
				t34Sequential("pool", routepolicy.Card{Group: "old"}, t34Card("c")),
			}, nil)
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		if tb.a.calls() != 1 {
			t.Fatalf("row11 initial send a=%d", tb.a.calls())
		}
		// A substantive publication removes the bound direct member "old"; the
		// next turn must allocate freshly against the new member list.
		t34PutGroups(t, tb.f, []routepolicy.Group{t34Sequential("pool", t34Card("b"), t34Card("c"))})
		t34PostOK(t, tb.base, t34Session, "user")
		tb.stop()
		if tb.b.calls() != 1 || tb.c.calls() != 0 {
			t.Fatalf("row11 rebind sends a=%d b=%d c=%d", tb.a.calls(), tb.b.calls(), tb.c.calls())
		}
		state := t34State(t, tb.f, t34Session)
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) {
			t.Fatalf("row11 durable binding=%+v", state.Bindings)
		}
		data := t34Durable(t, tb.f)
		var last store.TurnRequestRecord
		for _, rec := range data.RecentRequests {
			if rec.Status == "completed" && rec.StartedAtMS > last.StartedAtMS {
				last = rec
			}
		}
		alloc := data.Allocations[last.RequestID]
		if alloc == nil || alloc.State != "bound" || alloc.Path == nil || len(alloc.Path.Nodes) != 1 ||
			alloc.Path.Nodes[0].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) {
			t.Fatalf("row11 allocation=%+v", alloc)
		}
	})
}

// ---------------------------------------------------------------------------
// Family 2: day/night, continuation TTL and restart.
// ---------------------------------------------------------------------------

func t34DayNightDocument(doc *credentials.RouterDocument) {
	ttl := 5
	doc.Schedules = []routepolicy.Schedule{{ID: "day", Name: "day", Timezone: "Etc/UTC",
		When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "18:00"}}}}
	doc.Groups = []routepolicy.Group{
		{ID: "work", Name: "work", Kind: routepolicy.KindRules,
			Rules: []routepolicy.Rule{{ID: "during-day", If: "day", Then: t34Card("a")}},
			Else:  t34CardPtr(t34Card("b"))},
		{ID: "pool", Name: "pool", Kind: routepolicy.KindAllocation, Mode: "balanced",
			Members: []routepolicy.Card{{Group: "work"}, t34Card("c")}},
	}
	for i := range doc.Providers {
		doc.Providers[i].CacheTTLSeconds = &ttl
	}
}

func TestAllocationOfflineDayNightRestart(t *testing.T) {
	t.Run("live continuation at night keeps A and never promotes C", func(t *testing.T) {
		tb := t34DayNightFixture(t, 86400)
		rpSetClock(t, tb.f, time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC))
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		if tb.a.calls() != 1 || tb.b.calls() != 0 || tb.c.calls() != 0 {
			t.Fatalf("day sends a=%d b=%d c=%d", tb.a.calls(), tb.b.calls(), tb.c.calls())
		}
		rpSetClock(t, tb.f, time.Date(2026, 10, 26, 20, 0, 0, 0, time.UTC))
		t34PostOK(t, tb.base, t34Session, "assistant")
		if tb.a.calls() != 2 || tb.b.calls() != 0 || tb.c.calls() != 0 {
			t.Fatalf("night continuation sends a=%d b=%d c=%d", tb.a.calls(), tb.b.calls(), tb.c.calls())
		}
		// A new session has no continuation: the night rule selects B inside
		// the already-bound outer member. C is never promoted.
		t34PostOK(t, tb.base, "t34-night-fresh", "user")
		if tb.a.calls() != 2 || tb.b.calls() != 1 || tb.c.calls() != 0 {
			t.Fatalf("night fresh sends a=%d b=%d c=%d", tb.a.calls(), tb.b.calls(), tb.c.calls())
		}
		tb.stop()
		data := t34Durable(t, tb.f)
		for _, rec := range data.RecentRequests {
			alloc := data.Allocations[rec.RequestID]
			if alloc == nil || alloc.Path == nil || len(alloc.Path.Nodes) != 1 ||
				alloc.Path.Nodes[0].Member != (store.AllocationMember{Kind: "group", ID: "work"}) {
				t.Fatalf("outer member changed: rec=%+v alloc=%+v", rec, alloc)
			}
		}
	})

	t.Run("expired continuation re-evaluates the current rule", func(t *testing.T) {
		tb := t34DayNightFixture(t, 5)
		rpSetClock(t, tb.f, time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC))
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		rpSetClock(t, tb.f, time.Date(2026, 10, 26, 20, 0, 0, 0, time.UTC))
		t34PostOK(t, tb.base, t34Session, "assistant")
		tb.stop()
		if tb.a.calls() != 1 || tb.b.calls() != 1 || tb.c.calls() != 0 {
			t.Fatalf("expired continuation sends a=%d b=%d c=%d", tb.a.calls(), tb.b.calls(), tb.c.calls())
		}
		data := t34Durable(t, tb.f)
		later := t34LatestRecord(t, data)
		if later.Decision == "turn_continuation" || later.ProviderID != "b" {
			t.Fatalf("expired continuation decision/provider=%q/%q", later.Decision, later.ProviderID)
		}
	})

	t.Run("TTL zero is not a live continuation", func(t *testing.T) {
		tb := t34DayNightFixture(t, 0)
		rpSetClock(t, tb.f, time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC))
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		t34PostOK(t, tb.base, t34Session, "assistant")
		tb.stop()
		if tb.a.calls() != 2 || tb.b.calls() != 0 || tb.c.calls() != 0 {
			t.Fatalf("TTL0 sends a=%d b=%d c=%d", tb.a.calls(), tb.b.calls(), tb.c.calls())
		}
		later := t34ContinuationRecord(t, t34Durable(t, tb.f))
		if later.TurnKind != "continuation" || later.Decision == "turn_continuation" {
			t.Fatalf("TTL0 kept a continuation: %+v", later)
		}
	})

	t.Run("in-flight request keeps its frozen day target", func(t *testing.T) {
		tb := t34DayNightFixture(t, 86400)
		gate := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(gate) }) }
		defer release()
		tb.a.replies = []t34Reply{{status: 200, body: t34ChatBody, gate: gate}}
		rpSetClock(t, tb.f, time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC))
		tb.start(t)
		_, pending := t34PostAsync(tb.base, t34Session, "user")
		tb.a.waitStartedAt(t, 0)
		rpSetClock(t, tb.f, time.Date(2026, 10, 26, 20, 0, 0, 0, time.UTC))
		release()
		result := t34Await(t, pending, "in-flight day request")
		if result.status != http.StatusOK {
			t.Fatalf("in-flight status=%d body=%s", result.status, result.body)
		}
		if tb.a.calls() != 1 || tb.b.calls() != 0 || tb.c.calls() != 0 {
			t.Fatalf("in-flight sends a=%d b=%d c=%d", tb.a.calls(), tb.b.calls(), tb.c.calls())
		}
		tb.stop()
	})

	t.Run("restart keeps the node member and drops memory holds", func(t *testing.T) {
		tb := t34DayNightFixture(t, 86400)
		// A real provider concurrency makes the first answer own a capacity
		// hold; restarting must keep the durable node member and lose the hold.
		path := filepath.Join(tb.f.StateDir, "router.json")
		doc, err := credentials.ReadRouter(path)
		if err != nil {
			t.Fatal(err)
		}
		four := 4
		for i := range doc.Providers {
			if doc.Providers[i].ID == "a" {
				doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &four}
			}
		}
		if _, err := credentials.WriteRouter(path, doc); err != nil {
			t.Fatal(err)
		}
		rpSetClock(t, tb.f, time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC))
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		before := configuredFinalSnapshot(t, tb.f)
		if before.Capacity == nil || len(before.Capacity.Holds) == 0 {
			t.Fatalf("first request left no live hold: %+v", before.Capacity)
		}
		tb.stop()
		state := t34State(t, tb.f, t34Session)
		if len(state.Bindings) != 1 || state.Bindings[0].GroupID != "pool" ||
			state.Bindings[0].Member != (store.AllocationMember{Kind: "group", ID: "work"}) {
			t.Fatalf("restart binding=%+v", state.Bindings)
		}
		rpSetClock(t, tb.f, time.Date(2026, 10, 26, 20, 0, 0, 0, time.UTC))
		tb.start(t)
		// The durable node member survives; the engine's memory-only hold does
		// not, so the fresh capacity block starts with no hold at all.
		after := configuredFinalSnapshot(t, tb.f)
		if after.Capacity == nil || len(after.Capacity.Holds) != 0 {
			t.Fatalf("restart kept a memory hold: %+v", after.Capacity)
		}
		t34PostOK(t, tb.base, t34Session, "user")
		tb.stop()
		if tb.a.calls() != 1 || tb.b.calls() != 1 || tb.c.calls() != 0 {
			t.Fatalf("restart sends a=%d b=%d c=%d", tb.a.calls(), tb.b.calls(), tb.c.calls())
		}
		state = t34State(t, tb.f, t34Session)
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "group", ID: "work"}) {
			t.Fatalf("restart changed the outer member: %+v", state.Bindings)
		}
	})
}

// t34DayNightFixture builds the day/night rule member inside one allocation
// node, with every provider TTL set before startup.
func t34DayNightFixture(t *testing.T, ttl int) *t34Backends {
	t.Helper()
	tb := t34NewFixture(t)
	t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}}, nil, t34DayNightDocument)
	path := filepath.Join(tb.f.StateDir, "router.json")
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range doc.Providers {
		doc.Providers[i].CacheTTLSeconds = &ttl
	}
	if _, err := credentials.WriteRouter(path, doc); err != nil {
		t.Fatal(err)
	}
	return tb
}

// ---------------------------------------------------------------------------
// Family 3: version/wire matrix against the real producers.
// ---------------------------------------------------------------------------

// t34Exact5Capabilities is the historical feature-5 response. Current Core
// accepts it but emits feature 6.
const t34Exact5Capabilities = `{"version":5,"max_attempts":4,"default_attempts":2,"retryable_statuses":[400,401,402,403,404,408,422,429,500,501,502,503,504,505,506,507,508,509,510,511,512,513,514,515,516,517,518,519,520,521,522,523,524,525,526,527,528,529,530,531,532,533,534,535,536,537,538,539,540,541,542,543,544,545,546,547,548,549,550,551,552,553,554,555,556,557,558,559,560,561,562,563,564,565,566,567,568,569,570,571,572,573,574,575,576,577,578,579,580,581,582,583,584,585,586,587,588,589,590,591,592,593,594,595,596,597,598,599],"limits":{"units":["requests","tokens"],"windows":["second","minute"],"max_rates":4,"max_concurrency":1024,"max_global_concurrency":128},"allocation":{"modes":["sequential","balanced"],"scope":"actual_path","retry_429":"shared_attempts"}}`

// t34Exact6Capabilities is the current feature-6 response: the exact feature-5
// shape plus the required negative-one unlimited sentinel.
const t34Exact6Capabilities = `{"version":6,"max_attempts":4,"default_attempts":2,"unlimited_attempts":-1,"retryable_statuses":[400,401,402,403,404,408,422,429,500,501,502,503,504,505,506,507,508,509,510,511,512,513,514,515,516,517,518,519,520,521,522,523,524,525,526,527,528,529,530,531,532,533,534,535,536,537,538,539,540,541,542,543,544,545,546,547,548,549,550,551,552,553,554,555,556,557,558,559,560,561,562,563,564,565,566,567,568,569,570,571,572,573,574,575,576,577,578,579,580,581,582,583,584,585,586,587,588,589,590,591,592,593,594,595,596,597,598,599],"limits":{"units":["requests","tokens"],"windows":["second","minute"],"max_rates":4,"max_concurrency":1024,"max_global_concurrency":128},"allocation":{"modes":["sequential","balanced"],"scope":"actual_path","retry_429":"shared_attempts"}}`

// t34Exact4Capabilities is the historical feature-4 shape. It must never carry
// allocation or unlimited_attempts; the exact-6 producer above is current.
const t34Exact4Capabilities = `{"version":4,"max_attempts":4,"default_attempts":2,"retryable_statuses":[400,401,402,403,404,408,422,429,500,501,502,503,504,505,506,507,508,509,510,511,512,513,514,515,516,517,518,519,520,521,522,523,524,525,526,527,528,529,530,531,532,533,534,535,536,537,538,539,540,541,542,543,544,545,546,547,548,549,550,551,552,553,554,555,556,557,558,559,560,561,562,563,564,565,566,567,568,569,570,571,572,573,574,575,576,577,578,579,580,581,582,583,584,585,586,587,588,589,590,591,592,593,594,595,596,597,598,599],"limits":{"units":["requests","tokens"],"windows":["second","minute"],"max_rates":4,"max_concurrency":1024,"max_global_concurrency":128}}`

// t34BaselineV5Document is the version-5 routing document from the baseline
// checkout, copied byte for byte from
// c42cddda:internal/credentials/router_policy_test.go routerV5Fixture. It is the
// positive control for the frozen baseline reader below: legal failover and
// rules groups at router version 5, with no allocation declaration anywhere.
const t34BaselineV5Document = `{
  "version": 5,
  "models": [{"id": "deepseek-v4.1-flash", "context_limit": 128000, "output_limit": 8192}],
  "providers": [
    {"id": "opendesign2", "preset": "deepseek", "auth": {"type": "api", "key": "FAKE_ONLY"},
     "models": [{"model": "deepseek-v4.1-flash"}]},
    {"id": "commandcode", "preset": "deepseek", "auth": {"type": "api", "key": "FAKE_ONLY"},
     "models": [{"model": "deepseek-v4.1-flash"}]},
    {"id": "opencode-go", "preset": "deepseek", "auth": {"type": "api", "key": "FAKE_ONLY"},
     "models": [{"model": "deepseek-v4.1-flash"}]},
    {"id": "opendesign", "preset": "deepseek", "auth": {"type": "api", "key": "FAKE_ONLY"},
     "models": [{"model": "deepseek-v4.1-flash"}]}
  ],
  "schedules": [
    {"id": "dp-peak", "name": "DeepSeek 高峰", "timezone": "Asia/Shanghai",
     "when": {"all": [{"weekday": [1, 2, 3, 4, 5]},
                      {"any": [{"time": {"start": "09:00", "end": "12:00"}},
                               {"time": {"start": "14:00", "end": "18:00"}}]}]}}
  ],
  "groups": [
    {"id": "group-1", "name": "dp高峰 - Cmd", "kind": "rules",
     "rules": [{"id": "r1", "if": "dp-peak", "then": {"provider": "opendesign2"}}],
     "else": {"provider": "commandcode"}},
    {"id": "od-pair", "name": "两个 Open Design", "kind": "failover",
     "members": [{"provider": "opendesign"}, {"provider": "opendesign2"}]}
  ],
  "links": [
    {"id": "implementer", "models": ["deepseek-v4.1-flash"], "model": "deepseek-v4.1-flash",
     "attempts": 2,
     "route": [{"group": "group-1"}, {"provider": "commandcode"},
               {"provider": "opencode-go"}, {"provider": "opendesign"}]}
  ],
  "retired": {"providers": []}
}`

// t34StrictFailure is one frozen schema rejection: path plus a fixed reason,
// never an echoed value.
type t34StrictFailure struct{ Path, Reason string }

func (e *t34StrictFailure) Error() string { return e.Path + ": " + e.Reason }

// t34BaselineV5Groups is a minimal frozen reader of the version-5 group union
// exactly as shipped at baseline commit c42cddda
// (internal/routepolicy/decode.go decodeGroup): allowed fields
// id/name/kind/members/rules/else, kinds failover and rules, and every other
// kind refused at groups[i].kind as "unknown kind". It is a compatibility
// fixture only, contains no selector, classifier or routing algorithm, and no
// current production code calls it.
func t34BaselineV5Groups(raw []byte) error {
	if jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return &t34StrictFailure{"groups", "must be strict JSON"}
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || items == nil {
		return &t34StrictFailure{"groups", "must be an array"}
	}
	allowed := map[string]bool{"id": true, "name": true, "kind": true, "members": true, "rules": true, "else": true}
	for i, item := range items {
		path := fmt.Sprintf("groups[%d]", i)
		var obj map[string]json.RawMessage
		if json.Unmarshal(item, &obj) != nil || obj == nil {
			return &t34StrictFailure{path, "must be an object"}
		}
		for field := range obj {
			if !allowed[field] {
				return &t34StrictFailure{path, "unknown field"}
			}
		}
		if _, ok := obj["id"]; !ok {
			return &t34StrictFailure{path + ".id", "required field"}
		}
		var kind string
		if json.Unmarshal(obj["kind"], &kind) != nil {
			return &t34StrictFailure{path + ".kind", "must be a string"}
		}
		switch kind {
		case routepolicy.KindFailover:
			if _, ok := obj["rules"]; ok {
				return &t34StrictFailure{path + ".rules", "not allowed for this kind"}
			}
			if _, ok := obj["else"]; ok {
				return &t34StrictFailure{path + ".else", "not allowed for this kind"}
			}
			if _, ok := obj["members"]; !ok {
				return &t34StrictFailure{path + ".members", "required field"}
			}
		case routepolicy.KindRules:
			if _, ok := obj["members"]; ok {
				return &t34StrictFailure{path + ".members", "not allowed for this kind"}
			}
			if _, ok := obj["else"]; !ok {
				return &t34StrictFailure{path + ".else", "required field"}
			}
		default:
			return &t34StrictFailure{path + ".kind", "unknown kind"}
		}
	}
	return nil
}

// t34EnvelopeField returns one top-level member of a strict JSON document.
func t34EnvelopeField(t *testing.T, raw []byte, field string) json.RawMessage {
	t.Helper()
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope == nil {
		t.Fatalf("document envelope: %v", err)
	}
	value, ok := envelope[field]
	if !ok {
		t.Fatalf("document has no %s member", field)
	}
	return value
}

// t34BaselineV4Capabilities is the frozen capability gate of the baseline GUI
// (c42cddda:apps/gui/src/control/routing-decode.ts decodeCapabilities): the
// exact feature-4 member set at version 4, with no allocation member. The
// independently maintained consumer fixture lives in
// apps/gui/tests/capability-fixture.ts (v4Capabilities).
func t34BaselineV4Capabilities(raw []byte) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return &t34StrictFailure{"capabilities", "must be an object"}
	}
	for _, key := range []string{"version", "max_attempts", "default_attempts", "retryable_statuses", "limits"} {
		if _, ok := obj[key]; !ok {
			return &t34StrictFailure{"capabilities." + key, "required field"}
		}
	}
	if len(obj) != 5 {
		return &t34StrictFailure{"capabilities", "unknown field"}
	}
	var version int
	if json.Unmarshal(obj["version"], &version) != nil || version != 4 {
		return &t34StrictFailure{"capabilities.version", "must be 4"}
	}
	return nil
}

// t34PutGroups is one whole-document control PUT that replaces only groups.

func t34AllocationRecord(t *testing.T, data store.RoutingSnapshotData) *store.AllocationRecord {
	t.Helper()
	for _, rec := range data.RecentRequests {
		if alloc := data.Allocations[rec.RequestID]; alloc != nil {
			return alloc
		}
	}
	return nil
}

// t34PutSchedules is one whole-document control PUT that replaces only
// schedules while keeping groups and links intact.
func t34PutSchedules(t *testing.T, f *configuredCoreFixture, schedules []routepolicy.Schedule) {
	t.Helper()
	doc := rpConfig(t, f)
	models := make([]credentials.RouterModel, 0, len(doc.Models))
	for _, m := range doc.Models {
		models = append(models, credentials.RouterModel{ID: m.ID, Name: m.Name, ContextLimit: m.ContextLimit, OutputLimit: m.OutputLimit, Thinking: m.Thinking})
	}
	providers := make([]credentials.RouterProvider, 0, len(doc.Providers))
	for _, p := range doc.Providers {
		ttl := p.CacheTTLSeconds
		pmodels := make([]credentials.RouterProviderModel, len(p.Models))
		for i, m := range p.Models {
			pmodels[i] = credentials.RouterProviderModel{Model: m.Model, Upstream: m.Upstream}
		}
		providers = append(providers, credentials.RouterProvider{
			ID: p.ID, Name: p.Name, Preset: p.Preset, BaseURL: p.BaseURL, CacheTTLSeconds: &ttl,
			Auth: rpPutAuth(p.Auth), Models: pmodels, Protocol: p.Protocol,
			OpenRouterQuantizations: p.OpenRouterQuantizations,
		})
	}
	groups := doc.Groups
	body, err := json.Marshal(control.ConfigUpdate{RouterVersion: doc.RouterVersion, BaseRevision: doc.Revision,
		Models: models, Providers: providers, Links: doc.Links, Schedules: &schedules, Groups: &groups})
	if err != nil {
		t.Fatal(err)
	}
	status, raw := rpControl(t, f, "PUT", "/api/v3/config", string(body))
	if status != http.StatusOK {
		t.Fatalf("schedules PUT status=%d body=%s", status, raw)
	}
}

func t34PutGroups(t *testing.T, f *configuredCoreFixture, groups []routepolicy.Group) {
	t.Helper()
	doc := rpConfig(t, f)
	models := make([]credentials.RouterModel, 0, len(doc.Models))
	for _, m := range doc.Models {
		models = append(models, credentials.RouterModel{ID: m.ID, Name: m.Name, ContextLimit: m.ContextLimit, OutputLimit: m.OutputLimit, Thinking: m.Thinking})
	}
	providers := make([]credentials.RouterProvider, 0, len(doc.Providers))
	for _, p := range doc.Providers {
		ttl := p.CacheTTLSeconds
		pmodels := make([]credentials.RouterProviderModel, len(p.Models))
		for i, m := range p.Models {
			pmodels[i] = credentials.RouterProviderModel{Model: m.Model, Upstream: m.Upstream}
		}
		providers = append(providers, credentials.RouterProvider{
			ID: p.ID, Name: p.Name, Preset: p.Preset, BaseURL: p.BaseURL, CacheTTLSeconds: &ttl,
			Auth: rpPutAuth(p.Auth), Models: pmodels, Protocol: p.Protocol,
			OpenRouterQuantizations: p.OpenRouterQuantizations,
		})
	}
	schedules := doc.Schedules
	body, err := json.Marshal(control.ConfigUpdate{RouterVersion: doc.RouterVersion, BaseRevision: doc.Revision,
		Models: models, Providers: providers, Links: doc.Links, Schedules: &schedules, Groups: &groups})
	if err != nil {
		t.Fatal(err)
	}
	status, raw := rpControl(t, f, "PUT", "/api/v3/config", string(body))
	if status != http.StatusOK {
		t.Fatalf("groups PUT status=%d body=%s", status, raw)
	}
}

func TestAllocationOfflineWireMatrix(t *testing.T) {
	t.Run("v5 document converts to v6 keeping allocation", func(t *testing.T) {
		tb := t34NewFixture(t)
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))}, nil)
		path := filepath.Join(tb.f.StateDir, "router.json")
		doc, err := credentials.ReadRouter(path)
		if err != nil {
			t.Fatal(err)
		}
		// Rewrite the same graph as a version-5 document, which has no protocol.
		doc.Version = 5
		for i := range doc.Providers {
			doc.Providers[i].Protocol = ""
		}
		converted, err := credentials.ConvertRouterToV6(doc)
		if err != nil {
			t.Fatalf("v5 graph does not convert: %v", err)
		}
		if converted.Version != credentials.RouterVersionCurrent || len(converted.Groups) != 1 ||
			converted.Groups[0].Kind != routepolicy.KindAllocation || converted.Groups[0].Mode != "sequential" {
			t.Fatalf("converted graph=%+v", converted)
		}
		if _, err := credentials.WriteRouter(path, converted); err != nil {
			t.Fatal(err)
		}
		reread, err := credentials.ReadRouter(path)
		if err != nil || reread.Version != 6 || len(reread.Groups) != 1 || len(reread.Groups[0].Members) != 2 {
			t.Fatalf("reread=%+v err=%v", reread, err)
		}
	})

	t.Run("capabilities are exactly feature 6", func(t *testing.T) {
		tb := t34NewFixture(t)
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))}, nil)
		tb.start(t)
		defer tb.stop()
		status, raw, err := c2HTTP(tb.f, "GET", control.FailoverCapabilitiesPath, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("capabilities status=%d err=%v", status, err)
		}
		if string(raw) != t34Exact6Capabilities {
			t.Fatalf("capabilities bytes drift:\n got=%s\nwant=%s", raw, t34Exact6Capabilities)
		}
		if len(raw) > 4<<10 {
			t.Fatalf("capabilities size=%d", len(raw))
		}
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil || len(object) != 7 {
			t.Fatalf("capability shape changed: %s", raw)
		}
		// The frozen baseline GUI capability gate accepts exactly the
		// historical feature-4 bytes and therefore refuses this real feature-6
		// payload (version 6 plus allocation and unlimited_attempts). That is
		// the old-GUI rejection this fixture protects; the consumer-side gate
		// itself is covered by the GUI suite (allocation-save-gate).
		if err := t34BaselineV4Capabilities([]byte(t34Exact4Capabilities)); err != nil {
			t.Fatalf("feature-4 fixture is not readable by the frozen baseline GUI gate: %v", err)
		}
		err = t34BaselineV4Capabilities(raw)
		var strict *t34StrictFailure
		if !errors.As(err, &strict) || strict.Path != "capabilities" || strict.Reason != "unknown field" {
			t.Fatalf("frozen baseline GUI gate accepted feature 6: %v", err)
		}
	})

	t.Run("config keeps allocation shape and rejects old writers", func(t *testing.T) {
		tb := t34NewFixture(t)
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{
				{ID: "old", Name: "old", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{t34Card("a"), t34Card("b")}},
				t34Sequential("pool", routepolicy.Card{Group: "old"}, t34Card("c")),
			}, nil)
		tb.start(t)
		defer tb.stop()
		doc := rpConfig(t, tb.f)
		if doc.RouterVersion != 6 || len(doc.Groups) != 2 {
			t.Fatalf("config version/groups=%d/%+v", doc.RouterVersion, doc.Groups)
		}
		var pool routepolicy.Group
		for _, group := range doc.Groups {
			if group.ID == "pool" {
				pool = group
			}
		}
		if pool.Kind != routepolicy.KindAllocation || pool.Mode != "sequential" || len(pool.Members) != 2 ||
			pool.Members[0] != (routepolicy.Card{Group: "old"}) || pool.Members[1] != (routepolicy.Card{Provider: "c"}) {
			t.Fatalf("allocation group lost shape: %+v", pool)
		}
		// A v5-era writer (no router_version) must not reach the mutation.
		payload := []byte(`{"base_revision":"` + doc.Revision + `","models":[],"providers":[],"links":[]}`)
		status, raw := rpControl(t, tb.f, "PUT", "/api/v3/config", string(payload))
		if status != http.StatusConflict || !bytes.Contains(raw, []byte("config_upgrade_required")) {
			t.Fatalf("old writer status=%d body=%s", status, raw)
		}
		// The strict group union must also refuse an unknown kind before save.
		unknown := fmt.Sprintf(`{"router_version":6,"base_revision":%q,"models":[],"providers":[],"links":[],"groups":[{"id":"rotation","name":"rotation","kind":"rotation","members":[{"provider":"a"},{"provider":"b"}]}]}`, rpConfig(t, tb.f).Revision)
		status, raw = rpControl(t, tb.f, "PUT", "/api/v3/config", unknown)
		if status != http.StatusBadRequest || !bytes.Contains(raw, []byte("unknown kind")) {
			t.Fatalf("unknown kind status=%d body=%s", status, raw)
		}
		// A baseline v5 strict reader must not read the new allocation kind as
		// a failover group or ignore its mode. The control pair stays at router
		// version 5: first the frozen baseline document with legal failover and
		// rules groups is readable, then only the allocation declaration is
		// added. Provenance for both sides is the baseline checkout
		// c42cddda (internal/routepolicy/decode.go decodeGroup and
		// internal/credentials/router_policy_test.go routerV5Fixture).
		baseline := []byte(t34BaselineV5Document)
		baseDoc, err := credentials.ParseRouter(baseline)
		if err != nil || baseDoc.Version != 5 || len(baseDoc.Groups) != 2 ||
			baseDoc.Groups[0].Kind != routepolicy.KindRules || baseDoc.Groups[1].Kind != routepolicy.KindFailover {
			t.Fatalf("baseline v5 failover/rules document: version=%d groups=%+v err=%v", baseDoc.Version, baseDoc.Groups, err)
		}
		if err := t34BaselineV5Groups(t34EnvelopeField(t, baseline, "groups")); err != nil {
			t.Fatalf("baseline v5 reader rejected its own valid failover/rules groups: %v", err)
		}
		withAllocation := bytes.Replace(baseline,
			[]byte(`"kind": "failover"`),
			[]byte(`"kind": "allocation", "mode": "sequential"`), 1)
		if bytes.Equal(withAllocation, baseline) {
			t.Fatal("baseline v5 fixture lost its failover group")
		}
		if _, err := credentials.ParseRouter(withAllocation); err != nil {
			t.Fatalf("current v5 reader rejected the allocation kind: %v", err)
		}
		err = t34BaselineV5Groups(t34EnvelopeField(t, withAllocation, "groups"))
		var strict *t34StrictFailure
		if !errors.As(err, &strict) || strict.Path != "groups[1]" || strict.Reason != "unknown field" {
			t.Fatalf("baseline v5 reader allocation rejection=%v", err)
		}
		// Kind-only replacement (no allocation-only mode field) isolates the
		// closed kind union itself: this is the specific new-kind refusal, not
		// a router-version or unrelated-field gate.
		kindOnly := bytes.Replace(baseline,
			[]byte(`"kind": "failover"`),
			[]byte(`"kind": "allocation"`), 1)
		err = t34BaselineV5Groups(t34EnvelopeField(t, kindOnly, "groups"))
		if !errors.As(err, &strict) || strict.Path != "groups[1].kind" || strict.Reason != "unknown kind" {
			t.Fatalf("baseline v5 kind-union rejection=%v", err)
		}
	})

	t.Run("preview is pure and bounded", func(t *testing.T) {
		tb := t34NewFixture(t)
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))}, nil)
		tb.start(t)
		defer tb.stop()
		body := fmt.Sprintf(`{"at":%q,"draft":{"groups":[{"id":"pool","name":"pool","kind":"allocation","mode":"sequential","members":[{"provider":"a"},{"provider":"b"}]}],"links":[{"id":"deepseek","route":[{"group":"pool"}],"attempts":2}]},"subject":{"route":"deepseek"}}`,
			time.Now().UTC().Format(time.RFC3339Nano))
		status, raw, err := c2HTTP(tb.f, "POST", "/api/v3/routing/preview", []byte(body))
		if err != nil || status != http.StatusOK {
			t.Fatalf("preview status=%d err=%v body=%s", status, err, raw)
		}
		if len(raw) > control.MaxRoutingPreviewBytes {
			t.Fatalf("preview size=%d", len(raw))
		}
		var result control.RoutingPreviewResult
		if err := json.Unmarshal(raw, &result); err != nil || result.Route == nil || result.Route.Allocation == nil {
			t.Fatalf("preview result=%+v err=%v", result, err)
		}
		alloc := result.Route.Allocation
		if alloc.State != "complete" || alloc.Tree == nil || !alloc.Tree.HasAllocation || len(result.Route.Order) != 0 {
			t.Fatalf("allocation preview=%+v order=%+v", alloc, result.Route.Order)
		}
		for _, load := range alloc.Loads {
			if !load.Known && (load.Provider.Concurrency != nil || load.Provider.Effective != nil ||
				load.Model.Concurrency != nil || load.Model.Effective != nil) {
				t.Fatalf("unknown load fabricated a numeric value: %+v", load)
			}
		}
		if tb.a.calls() != 0 || tb.b.calls() != 0 || tb.c.calls() != 0 {
			t.Fatalf("preview contacted an upstream")
		}
		data := t34Durable(t, tb.f)
		if data.RequestsRetainedTotal != 0 || len(data.Allocations) != 0 {
			t.Fatalf("preview created durable state: requests=%d allocations=%d", data.RequestsRetainedTotal, len(data.Allocations))
		}
	})

	t.Run("cold pre-admission wait is visible without rows", func(t *testing.T) {
		tb := t34NewFixture(t)
		gateA, gateB := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		release := func() {
			releaseOnce.Do(func() {
				close(gateA)
				close(gateB)
			})
		}
		defer release()
		tb.a.replies = []t34Reply{{status: 200, body: t34ChatBody, gate: gateA}}
		tb.b.replies = []t34Reply{{status: 200, body: t34ChatBody, gate: gateB}}
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))},
			func(doc *credentials.RouterDocument) {
				for i := range doc.Providers {
					if doc.Providers[i].ID == "a" || doc.Providers[i].ID == "b" {
						one := 1
						doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &one}
					}
				}
			})
		tb.start(t)
		_, heldA := t34PostAsync(tb.base, "t34-hold-a", "user")
		tb.a.waitStartedAt(t, 0)
		_, heldB := t34PostAsync(tb.base, "t34-hold-b", "user")
		tb.b.waitStartedAt(t, 0)
		before := t34ParkedAllocationWaits()
		cancel, parked := t34PostAsync(tb.base, "t34-cold-wait", "user")
		t34WaitParkedAllocationWait(t, before)
		// The real control snapshot (decoded by the production strict decoder)
		// must carry exactly this one cold wait, with no provider, attempt,
		// path, usage or durable row invented for it.
		var snap control.Snapshot
		deadline := time.Now().Add(waitBudget(5 * time.Second))
		for {
			snap = configuredSnapshot(t, tb.f)
			waiting := snap.AllocationWaiting
			if waiting != nil && len(waiting.Items) == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("cold wait never became observable: %+v", waiting)
			}
			time.Sleep(10 * time.Millisecond)
		}
		item := snap.AllocationWaiting.Items[0]
		if item.Model != catalog.PublicModel || item.Allocation.State != "waiting_capacity" ||
			item.Allocation.Scope != "allocation" || item.Allocation.Path != nil || len(item.Allocation.Attempts) != 0 ||
			item.SessionHash == "" || item.RequestID == "" {
			t.Fatalf("cold wait item=%+v", item)
		}
		// The two held sends own their rows; the cold wait adds none and holds
		// no closed interval yet, so it stays outside counts and usage.
		if snap.AllocationWaiting.Truncated || snap.Counts.RequestsRetainedTotal == nil || *snap.Counts.RequestsRetainedTotal != 2 {
			t.Fatalf("cold wait changed durable counts: %+v counts=%+v", snap.AllocationWaiting, snap.Counts)
		}
		if len(item.Allocation.Waits) != 0 {
			t.Fatalf("cold wait invented a closed interval: %+v", item.Allocation.Waits)
		}
		hash, err := t34SessionHash("deepseek", "t34-cold-wait")
		if err != nil {
			t.Fatal(err)
		}
		if item.SessionHash != hash {
			t.Fatalf("cold wait session hash=%q want %q", item.SessionHash, hash)
		}
		for _, rec := range t34Durable(t, tb.f).RecentRequests {
			if rec.SessionHash == hash || rec.RequestID == item.RequestID {
				t.Fatalf("cold wait owned a durable row before cancel: %+v", rec)
			}
		}
		cancel()
		t34AwaitCancelled(t, parked, "cold wait cancel")
		release()
		_ = t34Await(t, heldA, "held A request")
		_ = t34Await(t, heldB, "held B request")
		tb.stop()
		// The local end is the real asynchronous terminal fact. Require the
		// one row that exactly matches the waiting item's SessionHash and
		// RequestID; skipping any row would let a missing local end pass.
		rec := t34AwaitRequestTerminal(t, tb.f, hash, item.RequestID)
		data := t34Durable(t, tb.f)
		sessionRows := 0
		for _, candidate := range data.RecentRequests {
			if candidate.SessionHash == hash {
				sessionRows++
			}
		}
		if sessionRows != 1 {
			t.Fatalf("cold wait owns %d durable rows, want exactly one", sessionRows)
		}
		if rec.Status != "cancelled" || rec.CommitState != "no" || rec.AttemptCount != 0 ||
			rec.DispatchStarted == nil || *rec.DispatchStarted ||
			rec.ActiveProvider != nil || rec.EffectiveProvider != nil || rec.EffectiveUpstream != nil ||
			rec.DispatchAtMS != nil || rec.FirstByteAtMS != nil || rec.FinishedAtMS == nil ||
			rec.ErrorCode == nil || *rec.ErrorCode != "cancelled" {
			t.Fatalf("cold wait terminal record=%+v", rec)
		}
		// ProviderID and UpstreamModel are the required frozen admission
		// description of the start route; they are not an actual effective
		// binding. Only ActiveProvider/EffectiveProvider could prove a real
		// provider answered.
		if rec.ProviderID != "a" || rec.ModelID != catalog.PublicModel || rec.UpstreamModel == "" {
			t.Fatalf("cold wait lost its frozen admission metadata: %+v", rec)
		}
		if alloc := data.Allocations[item.RequestID]; alloc == nil {
			t.Fatal("cold wait has no durable local-end observation")
		} else if alloc.Scope != "allocation" || alloc.State != "invalidated" || alloc.Path != nil || len(alloc.Attempts) != 0 {
			t.Fatalf("cold wait confirmed allocation facts: %+v", alloc)
		}
		state := t34State(t, tb.f, "t34-cold-wait")
		if len(state.Bindings) != 0 || state.HeadRequestID != nil {
			t.Fatalf("cold wait published a binding/head: %+v", state)
		}
	})

	t.Run("history, snapshot and waiting collection expose no secrets", func(t *testing.T) {
		tb := t34NewFixture(t)
		tb.a.replies = []t34Reply{t34Status(http.StatusTooManyRequests, "1", true), t34OK()}
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))}, nil)
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		rec := t34RecordBySession(t, t34Durable(t, tb.f), t34Session)
		status, raw, err := c2HTTP(tb.f, "GET", "/api/v3/history/requests/"+rec.RequestID, nil)
		if err != nil || status != http.StatusOK || len(raw) > control.MaxHistoryDetailBytes {
			t.Fatalf("history status=%d err=%v size=%d", status, err, len(raw))
		}
		var detail control.HistoryDetail
		if json.Unmarshal(raw, &detail) != nil || detail.Request.Allocation == nil {
			t.Fatalf("history detail has no allocation: %s", raw)
		}
		alloc := detail.Request.Allocation
		if alloc.Scope != "allocation" || len(alloc.Attempts) != 2 || len(alloc.Waits) != 1 ||
			alloc.Waits[0].Kind != "upstream_429" || alloc.Path == nil {
			t.Fatalf("history allocation=%+v", alloc)
		}
		if len(detail.Attempts) != 2 || detail.Attempts[0].Provider != "a" || detail.Attempts[1].Provider != "a" {
			t.Fatalf("history attempts collapsed: %+v", detail.Attempts)
		}
		// The production strict decoder is the consumer of this same payload.
		snap := configuredSnapshot(t, tb.f)
		if len(snap.RecentRequests) != 1 || snap.RecentRequests[0].Allocation == nil {
			t.Fatalf("snapshot request allocation missing: %+v", snap.RecentRequests)
		}
		if snap.AllocationWaiting == nil || len(snap.AllocationWaiting.Items) != 0 || snap.AllocationWaiting.Truncated {
			t.Fatalf("known-empty allocation waiting changed: %+v", snap.AllocationWaiting)
		}
		snapshotRaw, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		assertHistoryDetailPrivacy(t, "history DTO", raw, map[int]string{0: t34RawSentinel})
		// The snapshot is a list surface: it never carries the detail-only
		// upstream message.
		for _, sentinel := range []string{t34RawSentinel, t34Prompt, t34Session, "synthetic-chat-key", "synthetic-code-key"} {
			if bytes.Contains(snapshotRaw, []byte(sentinel)) {
				t.Fatalf("private sentinel %q leaked through the snapshot wire", sentinel)
			}
		}
		tb.stop()
	})

	t.Run("DB011 reopens, refuses a future schema and never downgrades", func(t *testing.T) {
		tb := t34NewFixture(t)
		t34PublishGroupDocument(t, tb, []routepolicy.Card{{Group: "pool"}},
			[]routepolicy.Group{t34Sequential("pool", t34Card("a"), t34Card("b"))}, nil)
		tb.start(t)
		t34PostOK(t, tb.base, t34Session, "user")
		// A configuration edit that removes the allocation group must not
		// downgrade or rewrite the applied schema.
		doc, err := credentials.ReadRouter(filepath.Join(tb.f.StateDir, "router.json"))
		if err != nil {
			t.Fatal(err)
		}
		doc.Groups = nil
		doc.Links[0].Route = []routepolicy.Card{t34Card("a")}
		if _, err := credentials.WriteRouter(filepath.Join(tb.f.StateDir, "router.json"), doc); err != nil {
			t.Fatal(err)
		}
		tb.stop()
		dbPath := filepath.Join(tb.f.StateDir, platform.DatabaseName)
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatalf("DB011 reopen: %v", err)
		}
		st.Close()
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		var maxVersion int64
		if err := rawDB.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&maxVersion); err != nil {
			t.Fatal(err)
		}
		rawDB.Close()
		// Migration 017 appends routing-extension request and attempt columns;
		// the ledger must still be exactly at the current latest version, never
		// ahead of it.
		if maxVersion != 17 {
			t.Fatalf("schema ledger max version=%d want 17", maxVersion)
		}
		// A future unknown migration row is refused by the non-mutating
		// preflight and its bytes stay unchanged.
		before, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		future := filepath.Join(t.TempDir(), platform.DatabaseName)
		if err := os.WriteFile(future, before, 0o600); err != nil {
			t.Fatal(err)
		}
		rawDB, err = sql.Open("sqlite", future)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.Exec(`INSERT INTO schema_migrations(version,applied_at_ms,checksum) VALUES(?,0,?)`, maxVersion+1, strings.Repeat("a", 64)); err != nil {
			t.Fatal(err)
		}
		rawDB.Close()
		beforeFuture, err := os.ReadFile(future)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Open(future); err == nil {
			t.Fatal("future schema was accepted")
		}
		afterFuture, err := os.ReadFile(future)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(beforeFuture, afterFuture) {
			t.Fatal("preflight mutated the refused database")
		}
	})
}
