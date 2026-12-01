// Allocation scope end-to-end coverage. Every subtest owns an isolated real
// app.Run Core, synthetic env credentials and loopback fake upstreams. No real
// provider, user configuration or GUI state is read or written.
//
// This file only consumes the frozen public boundaries: the real credentials
// reader, the real dispatcher/relay chain and the durable store. It never
// rebuilds a selector, classifier or part of the allocation decision logic.
package compatibility

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

// asReply is one scripted upstream response.
type asReply struct {
	status  int
	headers map[string]string
	body    string
}

// asUpstream is one loopback provider backend with its own reply sequence. It
// records real call counts and start instants so the test can state the exact
// provider sequence without an internal selector oracle.
type asUpstream struct {
	mu      sync.Mutex
	replies []asReply
	next    int
	starts  []time.Time
}

func newASUpstream(replies ...asReply) *asUpstream {
	return &asUpstream{replies: replies}
}

func (u *asUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	index := u.next
	if index >= len(u.replies) {
		index = len(u.replies) - 1
	}
	reply := u.replies[index]
	u.next++
	u.starts = append(u.starts, time.Now())
	u.mu.Unlock()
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

func (u *asUpstream) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.next
}

func (u *asUpstream) callStarts() []time.Time {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]time.Time(nil), u.starts...)
}

const asChatBody = `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"cached_tokens":0}}`

func as429(retryAfter string) asReply {
	headers := map[string]string{}
	if retryAfter != "" {
		headers["Retry-After"] = retryAfter
	}
	return asReply{status: http.StatusTooManyRequests, headers: headers, body: `{"error":{"message":"synthetic rate limit"}}`}
}

func asOK() asReply { return asReply{status: http.StatusOK, body: asChatBody} }

// asDocument builds the synthetic routing document used by every subtest:
//
//	old    failover  [a b]
//	pool   allocation sequential [{group old}, {provider c}]
//	self   allocation sequential [{group lone}, {provider a}]  (dedup case)
//	lone   failover  [a]
//
// The "old" group is a real shared occurrence: the "legacy" link references it
// at the route node outside every allocation (a true node-outside reference),
// while "inner" reaches the same group only as the first member of "pool".
// "chat" stays the direct [a b] legacy control. Every link is version 6 and
// every provider names openai-chat.
func asDocument(urls []string, mutate func(*credentials.RouterDocument)) credentials.RouterDocument {
	doc := compatibilityRouterDocument(urls)
	for i := range doc.Providers {
		doc.Providers[i].ID = []string{"a", "b", "c", "d"}[i]
		doc.Providers[i].Models[0].Model = compatModel
	}
	ttl := 2
	for i := range doc.Providers {
		doc.Providers[i].CacheTTLSeconds = &ttl
		doc.Providers[i].Protocol = protocol.OpenAIChat
	}
	card := func(id string) routepolicy.Card { return routepolicy.Card{Provider: id} }
	doc.Links = []credentials.RouterLink{
		{ID: "chat", Models: []string{compatModel}, Model: compatModel,
			Route: []routepolicy.Card{card("a"), card("b")}, Attempts: 2},
		{ID: "legacy", Models: []string{compatModel}, Model: compatModel,
			Route: []routepolicy.Card{{Group: "old"}}, Attempts: 2},
		{ID: "inner", Models: []string{compatModel}, Model: compatModel,
			Route: []routepolicy.Card{{Group: "pool"}}, Attempts: 2},
		{ID: "self", Models: []string{compatModel}, Model: compatModel,
			Route: []routepolicy.Card{{Group: "self"}}, Attempts: 2},
	}
	doc.Groups = []routepolicy.Group{
		{ID: "old", Name: "Legacy A then B", Kind: routepolicy.KindFailover,
			Members: []routepolicy.Card{card("a"), card("b")}},
		{ID: "lone", Name: "Legacy A", Kind: routepolicy.KindFailover,
			Members: []routepolicy.Card{card("a")}},
		{ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
			Members: []routepolicy.Card{{Group: "old"}, card("c")}},
		{ID: "self", Name: "Self reaching A twice", Kind: routepolicy.KindAllocation, Mode: "sequential",
			Members: []routepolicy.Card{{Group: "lone"}, card("a")}},
	}
	if mutate != nil {
		mutate(&doc)
	}
	return doc
}

func asServers(t *testing.T, replies []*asUpstream) []string {
	t.Helper()
	urls := make([]string, len(replies))
	for i, upstream := range replies {
		server := httptest.NewServer(upstream)
		t.Cleanup(server.Close)
		urls[i] = server.URL
	}
	return urls
}

// asPost sends one real inbound request through the isolated data listener.
func asPost(t *testing.T, env *compatibilityEnvironment, session, model, lastRole string) (int, []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":%q,"content":"synthetic allocation scope"}]}`, model, lastRole)
	req, err := http.NewRequest(http.MethodPost, env.base+compatDataPath, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+compatDataToken)
	req.Header.Set("X-Session-ID", session)
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatalf("inbound request: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func asPostOK(t *testing.T, env *compatibilityEnvironment, session, model, lastRole string) []byte {
	t.Helper()
	status, raw := asPost(t, env, session, model, lastRole)
	if status != http.StatusOK {
		t.Fatalf("inbound status=%d body=%s", status, raw)
	}
	return raw
}

// asPin pins one endpoint selection through the real control API.
func asPin(t *testing.T, env *compatibilityEnvironment, endpoint, provider string) control.SelectionResult {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"provider": provider})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+env.controlAddr+"/api/v3/endpoints/"+endpoint+"/selection", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+compatControlToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("pin status=%d err=%v body=%s", resp.StatusCode, err, raw)
	}
	var result control.SelectionResult
	if err := json.Unmarshal(raw, &result); err != nil || result.Current != provider {
		t.Fatalf("pin receipt=%+v err=%v", result, err)
	}
	return result
}

func asDurable(t *testing.T, env *compatibilityEnvironment) store.RoutingSnapshotData {
	t.Helper()
	st, err := store.Open(filepath.Join(env.stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	data, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func asAllocationState(t *testing.T, env *compatibilityEnvironment, sessionID, endpoint string) store.AllocationState {
	t.Helper()
	hash, err := session.IdentifyEndpoint(http.Header{"X-Session-Id": []string{sessionID}}, endpoint, []byte(compatHMACKey))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(env.stateDir, platform.DatabaseName))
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

func asSingleRecord(t *testing.T, data store.RoutingSnapshotData) store.TurnRequestRecord {
	t.Helper()
	if len(data.RecentRequests) != 1 {
		t.Fatalf("retained requests=%d want exactly one", len(data.RecentRequests))
	}
	return data.RecentRequests[0]
}

// TestAllocationOfflineLegacyScopeControl compares one old group outside and
// inside an allocation node. A legacy route keeps its distinct-provider
// fallback; only the actual allocation path may resend the same provider for an
// eligible 429. Pins, continuation TTL and ordinary dedup keep their old
// semantics.
func TestAllocationOfflineLegacyScopeControl(t *testing.T) {
	t.Run("legacy 429 falls back to a distinct provider", func(t *testing.T) {
		a := newASUpstream(as429("1"), asOK())
		b := newASUpstream(asOK())
		c := newASUpstream(asOK())
		env := startCompatibilityEnvironment(t, asDocument(asServers(t, []*asUpstream{a, b, c}), nil))
		asPostOK(t, env, "legacy-distinct", "chat", "user")
		env.stop()
		if a.calls() != 1 || b.calls() != 1 || c.calls() != 0 {
			t.Fatalf("legacy sends a=%d b=%d c=%d", a.calls(), b.calls(), c.calls())
		}
		data := asDurable(t, env)
		record := asSingleRecord(t, data)
		if record.AttemptCount != 2 || record.FailoverState != "used" {
			t.Fatalf("legacy record attempts/state=%d/%q", record.AttemptCount, record.FailoverState)
		}
		if alloc := data.Allocations[record.RequestID]; alloc != nil {
			t.Fatalf("legacy route gained allocation facts: %+v", alloc)
		}
	})

	t.Run("shared old group outside allocation keeps distinct 429 fallback", func(t *testing.T) {
		a := newASUpstream(as429("1"), asOK())
		b := newASUpstream(asOK())
		c := newASUpstream(asOK())
		env := startCompatibilityEnvironment(t, asDocument(asServers(t, []*asUpstream{a, b, c}), nil))
		asPostOK(t, env, "legacy-group-429", "legacy", "user")
		env.stop()
		// The same "old" group is reachable inside "pool" in this document.
		// Referenced at the route node it stays legacy: A's eligible 429 moves
		// to distinct B once and is never resent to A.
		if a.calls() != 1 || b.calls() != 1 || c.calls() != 0 {
			t.Fatalf("outside old group sends a=%d b=%d c=%d", a.calls(), b.calls(), c.calls())
		}
		data := asDurable(t, env)
		record := asSingleRecord(t, data)
		if record.EndpointID != "legacy" || record.AttemptCount != 2 || record.FailoverState != "used" ||
			record.EffectiveProvider == nil || *record.EffectiveProvider != "b" {
			t.Fatalf("outside old group record=%+v", record)
		}
		if alloc := data.Allocations[record.RequestID]; alloc != nil {
			t.Fatalf("outside old group gained allocation facts: %+v", alloc)
		}
		state := asAllocationState(t, env, "legacy-group-429", "legacy")
		if len(state.Bindings) != 0 || state.Continuation != nil {
			t.Fatalf("outside old group gained allocation state: %+v", state)
		}
	})

	t.Run("shared old group continuation stays legacy and scope-free", func(t *testing.T) {
		a := newASUpstream(asOK(), asOK(), asOK())
		b := newASUpstream(asOK(), asOK())
		c := newASUpstream(asOK())
		env := startCompatibilityEnvironment(t, asDocument(asServers(t, []*asUpstream{a, b, c}), nil))
		asPostOK(t, env, "legacy-group-ttl", "legacy", "user")
		asPin(t, env, "legacy", "b")
		asPostOK(t, env, "legacy-group-ttl", "legacy", "assistant")
		time.Sleep(2300 * time.Millisecond)
		asPostOK(t, env, "legacy-group-ttl", "legacy", "assistant")
		env.stop()
		// The direct "chat" control above keeps the same legacy pin/TTL counts;
		// the shared group outside allocation must not inherit allocation scope.
		if a.calls() != 2 || b.calls() != 1 || c.calls() != 0 {
			t.Fatalf("outside old group pin/ttl sends a=%d b=%d c=%d", a.calls(), b.calls(), c.calls())
		}
		data := asDurable(t, env)
		if len(data.RecentRequests) != 3 {
			t.Fatalf("outside old group continuation rows=%d", len(data.RecentRequests))
		}
		for _, record := range data.RecentRequests {
			if record.EndpointID != "legacy" {
				t.Fatalf("outside old group row endpoint=%q", record.EndpointID)
			}
			if alloc := data.Allocations[record.RequestID]; alloc != nil {
				t.Fatalf("outside old group continuation gained allocation facts: %+v", alloc)
			}
		}
		state := asAllocationState(t, env, "legacy-group-ttl", "legacy")
		if len(state.Bindings) != 0 || state.Continuation != nil {
			t.Fatalf("outside old group continuation gained allocation state: %+v", state)
		}
	})

	t.Run("shared old group inside and outside keeps query isolation", func(t *testing.T) {
		a := newASUpstream(asOK(), as429("1"))
		b := newASUpstream(asOK())
		c := newASUpstream(asOK())
		env := startCompatibilityEnvironment(t, asDocument(asServers(t, []*asUpstream{a, b, c}), nil))
		asPostOK(t, env, "shared-isolation", "inner", "user")
		asPostOK(t, env, "shared-isolation", "legacy", "user")
		env.stop()
		if a.calls() != 2 || b.calls() != 1 || c.calls() != 0 {
			t.Fatalf("shared isolation sends a=%d b=%d c=%d", a.calls(), b.calls(), c.calls())
		}
		data := asDurable(t, env)
		if len(data.RecentRequests) != 2 || len(data.Allocations) != 1 {
			t.Fatalf("shared isolation rows/allocations=%d/%d", len(data.RecentRequests), len(data.Allocations))
		}
		var inside, outside store.TurnRequestRecord
		for _, record := range data.RecentRequests {
			switch record.EndpointID {
			case "inner":
				inside = record
			case "legacy":
				outside = record
			}
		}
		if inside.RequestID == "" || outside.RequestID == "" || inside.RequestID == outside.RequestID {
			t.Fatalf("shared isolation identities=%+v/%+v", inside, outside)
		}
		if data.Allocations[inside.RequestID] == nil || data.Allocations[outside.RequestID] != nil {
			t.Fatalf("shared isolation allocation map=%+v", data.Allocations)
		}
		if outside.AttemptCount != 2 || inside.AttemptCount != 1 {
			t.Fatalf("shared isolation attempts=%d/%d", outside.AttemptCount, inside.AttemptCount)
		}
		insideState := asAllocationState(t, env, "shared-isolation", "inner")
		if len(insideState.Bindings) != 1 || insideState.Bindings[0].GroupID != "pool" ||
			insideState.Bindings[0].Member != (store.AllocationMember{Kind: "group", ID: "old"}) {
			t.Fatalf("shared isolation inside state=%+v", insideState.Bindings)
		}
		outsideState := asAllocationState(t, env, "shared-isolation", "legacy")
		if len(outsideState.Bindings) != 0 || outsideState.Continuation != nil {
			t.Fatalf("shared isolation outside state=%+v", outsideState)
		}
	})

	t.Run("allocation 429 resends the same provider and spends N", func(t *testing.T) {
		a := newASUpstream(as429("1"), asOK())
		b := newASUpstream(asOK())
		c := newASUpstream(asOK())
		env := startCompatibilityEnvironment(t, asDocument(asServers(t, []*asUpstream{a, b, c}), nil))
		asPostOK(t, env, "inner-retry", "inner", "user")
		env.stop()
		if a.calls() != 2 || b.calls() != 0 || c.calls() != 0 {
			t.Fatalf("allocation sends a=%d b=%d c=%d", a.calls(), b.calls(), c.calls())
		}
		callStarts := a.callStarts()
		if len(callStarts) != 2 || callStarts[1].Sub(callStarts[0]) < 900*time.Millisecond {
			t.Fatalf("same-provider retry interval=%v", callStarts)
		}
		data := asDurable(t, env)
		record := asSingleRecord(t, data)
		if record.AttemptCount != 2 {
			t.Fatalf("allocation record attempts=%d", record.AttemptCount)
		}
		alloc := data.Allocations[record.RequestID]
		if alloc == nil || alloc.Scope != "allocation" || alloc.Path == nil || len(alloc.Attempts) != 2 || len(alloc.Waits) != 1 {
			t.Fatalf("allocation observation=%+v", alloc)
		}
		if alloc.Waits[0].Kind != "upstream_429" || alloc.Waits[0].Attempt != 1 || alloc.Waits[0].ElapsedMS < 900 {
			t.Fatalf("allocation 429 wait=%+v", alloc.Waits[0])
		}
		// The durable path records the real inside occurrence of the shared
		// "old" group: route -> pool -> member 0 -> old -> member 0 (A).
		wantSource := []routepolicy.Step{
			{Kind: routepolicy.StepRoute, Index: 0},
			{Kind: routepolicy.StepGroup, ID: "pool"},
			{Kind: routepolicy.StepMember, Index: 0},
			{Kind: routepolicy.StepGroup, ID: "old"},
			{Kind: routepolicy.StepMember, Index: 0},
		}
		if !slices.Equal(alloc.Path.Source, wantSource) || len(alloc.Path.Nodes) != 1 ||
			alloc.Path.Nodes[0].Member != (store.AllocationMember{Kind: "group", ID: "old"}) {
			t.Fatalf("allocation inside source/nodes=%+v/%+v", alloc.Path.Source, alloc.Path.Nodes)
		}
		for _, attempt := range alloc.Attempts {
			if attempt.Scope != "allocation" || attempt.Path == nil || !slices.Equal(attempt.Path.Source, wantSource) {
				t.Fatalf("attempt scope/path=%+v", alloc.Attempts)
			}
		}
		state := asAllocationState(t, env, "inner-retry", "inner")
		if len(state.Bindings) != 1 || state.Bindings[0].GroupID != "pool" || state.Bindings[0].Member != (store.AllocationMember{Kind: "group", ID: "old"}) {
			t.Fatalf("allocation binding=%+v", state.Bindings)
		}
	})

	t.Run("pin and continuation TTL keep legacy semantics", func(t *testing.T) {
		a := newASUpstream(asOK())
		b := newASUpstream(asOK())
		c := newASUpstream(asOK())
		env := startCompatibilityEnvironment(t, asDocument(asServers(t, []*asUpstream{a, b, c}), nil))
		asPostOK(t, env, "legacy-ttl", "chat", "user")
		asPin(t, env, "chat", "b")
		asPostOK(t, env, "legacy-ttl", "chat", "assistant")
		time.Sleep(2300 * time.Millisecond)
		asPostOK(t, env, "legacy-ttl", "chat", "assistant")
		env.stop()
		if a.calls() != 2 || b.calls() != 1 {
			t.Fatalf("legacy pin/ttl sends a=%d b=%d", a.calls(), b.calls())
		}
	})

	t.Run("outside pin does not rewrite an allocation binding", func(t *testing.T) {
		a := newASUpstream(asOK())
		b := newASUpstream(asOK())
		c := newASUpstream(asOK())
		d := newASUpstream(asOK())
		env := startCompatibilityEnvironment(t, asDocument(asServers(t, []*asUpstream{a, b, c, d}), nil))
		asPostOK(t, env, "inner-pin", "inner", "user")
		asPin(t, env, "inner", "d")
		asPostOK(t, env, "inner-pin", "inner", "user")
		env.stop()
		if a.calls() != 1 || b.calls() != 0 || c.calls() != 0 || d.calls() != 1 {
			t.Fatalf("pin sends a=%d b=%d c=%d d=%d", a.calls(), b.calls(), c.calls(), d.calls())
		}
		data := asDurable(t, env)
		if len(data.RecentRequests) != 2 {
			t.Fatalf("pin requests=%d", len(data.RecentRequests))
		}
		for _, record := range data.RecentRequests {
			if record.ProviderID == "d" && data.Allocations[record.RequestID] != nil {
				t.Fatalf("outside direct pin gained allocation facts: %+v", data.Allocations[record.RequestID])
			}
		}
		state := asAllocationState(t, env, "inner-pin", "inner")
		if len(state.Bindings) != 1 || state.Bindings[0].Member.ID != "old" {
			t.Fatalf("outside pin changed allocation binding: %+v", state.Bindings)
		}
	})

	t.Run("ordinary dedup prevents a second send outside the 429 exception", func(t *testing.T) {
		a := newASUpstream(as429(""))
		b := newASUpstream(asOK())
		c := newASUpstream(asOK())
		env := startCompatibilityEnvironment(t, asDocument(asServers(t, []*asUpstream{a, b, c}), nil))
		status, raw := asPost(t, env, "self-dedup", "self", "user")
		env.stop()
		if status != http.StatusTooManyRequests || !bytes.Contains(raw, []byte(`"upstream_rate_limited"`)) {
			t.Fatalf("dedup terminal status=%d body=%s", status, raw)
		}
		if a.calls() != 1 || b.calls() != 0 || c.calls() != 0 {
			t.Fatalf("dedup sends a=%d b=%d c=%d", a.calls(), b.calls(), c.calls())
		}
		data := asDurable(t, env)
		record := asSingleRecord(t, data)
		if record.AttemptCount != 1 {
			t.Fatalf("dedup attempts=%d", record.AttemptCount)
		}
		if alloc := data.Allocations[record.RequestID]; alloc == nil || len(alloc.Attempts) != 1 || len(alloc.Waits) != 0 {
			t.Fatalf("dedup allocation observation=%+v", alloc)
		}
	})
}
