package session

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

// allocationHarnessFromInput compiles one synthetic graph and wires the real
// SQLite store, capacity engine and session router. The graph fixtures come
// from the production compiler so every ExecutionNode key is real.
func allocationHarnessFromInput(t *testing.T, in configured.GraphInput) *admissionHarness {
	t.Helper()
	h := &admissionHarness{now: hotTime}
	g, err := configured.CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	h.view, err = configured.NewView(g, nil, strings.Repeat("8", 64))
	if err != nil {
		t.Fatal(err)
	}
	h.st, h.db = hotStore(t)
	h.r = h.newRouter(t)
	epochs, err := h.st.ResolveAllocationRules(context.Background(), strings.Repeat("d", 64), h.view.Graph().AllocationRules())
	if err != nil {
		t.Fatal(err)
	}
	h.r.storeAllocationPublication(AllocationPublicationReady, strings.Repeat("d", 64), epochs)
	return h
}

func (h *admissionHarness) prepareRequest(t *testing.T, endpoint, hash, role string) *AllocationAdmission {
	t.Helper()
	a, err := h.r.PrepareAllocation(context.Background(), endpoint, hash, hotRequest(t, role), h.now)
	if err != nil {
		t.Fatalf("prepare allocation: %v", err)
	}
	return a
}

func commitPreparedRouter(t *testing.T, r *Router, a *AllocationAdmission) (*RequestSelection, capacity.Selection) {
	t.Helper()
	pick, ticket, err := r.runtime.Capacity().SelectAcquire(admissionHolder(a), a.CapacityTree(nil))
	if err != nil {
		t.Fatalf("select admission leaf: %v", err)
	}
	sel, _, err := r.CommitAllocation(context.Background(), a, pick)
	if err != nil {
		finishTicket(t, ticket)
		t.Fatalf("commit allocation: %v", err)
	}
	finishTicket(t, ticket)
	return sel, pick
}

func commitPrepared(t *testing.T, h *admissionHarness, a *AllocationAdmission) (*RequestSelection, capacity.Selection) {
	t.Helper()
	return commitPreparedRouter(t, h.r, a)
}

func (h *admissionHarness) restarted(t *testing.T) *Router {
	t.Helper()
	r := h.newRouter(t)
	epochs, err := h.st.ResolveAllocationRules(context.Background(), strings.Repeat("d", 64), h.view.Graph().AllocationRules())
	if err != nil {
		t.Fatal(err)
	}
	r.storeAllocationPublication(AllocationPublicationReady, strings.Repeat("d", 64), epochs)
	return r
}

func selectedProvider(t *testing.T, r *Router, holder capacity.Holder, node capacity.SelectNode) string {
	t.Helper()
	pick, _, err := r.runtime.Capacity().InspectSelect(holder, node)
	if err != nil {
		t.Fatalf("inspect selection: %v", err)
	}
	return pick.Want.Provider
}

func loadStateBinding(t *testing.T, st *store.Store, hash, endpoint string) store.AllocationState {
	t.Helper()
	state, err := st.LoadAllocationState(context.Background(), hash, endpoint)
	if err != nil {
		t.Fatalf("load allocation state: %v", err)
	}
	return state
}

func stateBinding(t *testing.T, h *admissionHarness, hash, endpoint string) store.AllocationState {
	t.Helper()
	return loadStateBinding(t, h.st, hash, endpoint)
}

func providerForContinuation(t *testing.T, view *configured.View, endpoint string, path store.AllocationPath) string {
	t.Helper()
	provider, ok := allocationPathProvider(view.Graph(), endpoint, path)
	if !ok {
		t.Fatalf("continuation path does not resolve: %+v", path)
	}
	return provider
}

func continuationProvider(t *testing.T, h *admissionHarness, endpoint string, path store.AllocationPath) string {
	t.Helper()
	return providerForContinuation(t, h.view, endpoint, path)
}

// afternoon is inside the day window and leaves enough TTL budget to cross
// the 18:00 boundary without expiring provider A's cache.
func afternoon() time.Time {
	return time.Date(2026, 10, 7, 17, 59, 50, 0, time.UTC)
}

func evening(offset time.Duration) time.Time {
	return time.Date(2026, 10, 7, 18, 0, 0, 0, time.UTC).Add(offset)
}

func TestAllocationCloudflareFixedContinuationDoesNotRebind(t *testing.T) {
	ctx := context.Background()
	in := allocationReviewInput()
	for i := range in.Providers {
		p := &in.Providers[i]
		p.API, p.ReasoningField = "system-one", ""
		if p.ID == "a" {
			p.SystemOneUpstreamFormat = protocol.SystemOneUpstreamCloudflare
		}
	}
	h := allocationHarnessFromInput(t, in)
	hash := strings.Repeat("bc", 32)
	request, err := gateway.ValidateNativeRequest(configured.RequestContext{Protocol: protocol.SystemOne},
		[]byte(`{"model":"outside","state":"task","questions":{"q":{"type":"noul"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	a, err := h.r.PrepareAllocationRequest(ctx, "outside", hash, request, h.now)
	if err != nil {
		t.Fatal(err)
	}
	sel, _ := commitPrepared(t, h, a)
	if sel.Route.ProviderID != "a" {
		t.Fatalf("native binding selected %s, want a", sel.Route.ProviderID)
	}
	// Public decision handlers mark each request new_turn. Exercise the lower
	// routing boundary with an explicitly captured continuation instead.
	request.Protocol, request.TurnKind = protocol.OpenRouterDecisions, "continuation"
	h.r.resolve = func(context.Context, credentials.Ref) (string, error) {
		t.Error("fixed incompatible target reached credential resolution")
		return "", errors.New("unexpected credential lookup")
	}
	a, err = h.r.PrepareAllocationRequest(ctx, "outside", hash, request, h.now)
	var refusal *gateway.Error
	if a != nil || !errors.As(err, &refusal) || refusal.Code != gateway.CodeUnsupportedFeature {
		t.Fatalf("got admission=%v err=%v, want typed unsupported_feature on the bound target", a != nil, err)
	}
	state := stateBinding(t, h, hash, "outside")
	if state.HeadRequestID == nil || *state.HeadRequestID != sel.RequestID || state.Continuation == nil ||
		continuationProvider(t, h, "outside", *state.Continuation) != "a" {
		t.Fatalf("fixed continuation changed: %+v", state)
	}
}

func TestAllocationContinuationDayNight(t *testing.T) {
	t.Run("new night turn uses inner rules without reselecting the outer member", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("a", 64)
		h.now = afternoon()
		day := h.prepareRequest(t, "alpha", hash, "user")
		daySel, _ := commitPrepared(t, h, day)
		if daySel.Route.ProviderID != "a" || daySel.ActualScope() != allocationScope {
			t.Fatalf("day selection = %+v scope=%s", daySel.Route, daySel.ActualScope())
		}
		state := stateBinding(t, h, hash, "alpha")
		if len(state.Bindings) != 1 || state.Bindings[0].GroupID != "outer" ||
			state.Bindings[0].Member != (store.AllocationMember{Kind: "group", ID: "chooser"}) {
			t.Fatalf("day binding = %+v", state.Bindings)
		}

		h.now = evening(2 * time.Hour)
		night := h.prepareRequest(t, "alpha", hash, "user")
		if got := selectedProvider(t, h.r, admissionHolder(night), night.CapacityTree(nil)); got != "b" {
			t.Fatalf("night entry = %s, want the rules member leaf b (not outer c)", got)
		}
		nightSel, _ := commitPrepared(t, h, night)
		if nightSel.Route.ProviderID != "b" {
			t.Fatalf("night selection = %+v", nightSel.Route)
		}
		state = stateBinding(t, h, hash, "alpha")
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "group", ID: "chooser"}) {
			t.Fatalf("night turn reassigned the outer member: %+v", state.Bindings)
		}
		if state.Continuation == nil || continuationProvider(t, h, "alpha", *state.Continuation) != "b" {
			t.Fatalf("night continuation = %+v", state.Continuation)
		}
	})

	t.Run("valid continuation keeps the recorded day leaf", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("b", 64)
		h.now = afternoon()
		day := h.prepareRequest(t, "alpha", hash, "user")
		commitPrepared(t, h, day)

		h.now = evening(5 * time.Second)
		cont := h.prepareRequest(t, "alpha", hash, "assistant")
		if cont.continuation == nil || cont.continuation.provider != "a" {
			t.Fatalf("live continuation not captured: %+v", cont.continuation)
		}
		if got := selectedProvider(t, h.r, admissionHolder(cont), cont.CapacityTree(nil)); got != "a" {
			t.Fatalf("continuation entry = %s, want a", got)
		}
		sel, _ := commitPrepared(t, h, cont)
		if sel.Route.ProviderID != "a" || sel.ActualScope() != allocationScope {
			t.Fatalf("continuation selection = %+v scope=%s", sel.Route, sel.ActualScope())
		}
		state := stateBinding(t, h, hash, "alpha")
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "group", ID: "chooser"}) {
			t.Fatalf("continuation changed outer binding: %+v", state.Bindings)
		}
		if state.Continuation == nil || continuationProvider(t, h, "alpha", *state.Continuation) != "a" {
			t.Fatalf("continuation path = %+v", state.Continuation)
		}
	})

	t.Run("expired continuation uses the current rules leaf and keeps the member", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("c", 64)
		h.now = afternoon()
		day := h.prepareRequest(t, "alpha", hash, "user")
		commitPrepared(t, h, day)

		h.now = evening(5 * time.Minute)
		cont := h.prepareRequest(t, "alpha", hash, "assistant")
		if cont.continuation != nil {
			t.Fatalf("expired continuation captured: %+v", cont.continuation)
		}
		if got := selectedProvider(t, h.r, admissionHolder(cont), cont.CapacityTree(nil)); got != "b" {
			t.Fatalf("expired entry = %s, want b", got)
		}
		sel, _ := commitPrepared(t, h, cont)
		if sel.Route.ProviderID != "b" {
			t.Fatalf("expired continuation selection = %+v", sel.Route)
		}
		state := stateBinding(t, h, hash, "alpha")
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "group", ID: "chooser"}) {
			t.Fatalf("expired continuation reassigned the outer member: %+v", state.Bindings)
		}
	})
}

// A retained terminal barrier is authoritative even if the store becomes
// unavailable; source preflight must not read through it and relabel the error.
func TestAllocationContinuationPendingPrecedesMetadataReads(t *testing.T) {
	h := failoverHarness(t)
	sel := beginFailover(t, h)
	terminal, _ := failoverTerminal(t, h, sel, "b")
	job, err := h.r.PrepareFinalizeFailover(sel, terminal, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.r.RetainFinalizePending(job)
	h.r.End(sel, h.now, nil, false)
	if err := h.st.Close(); err != nil {
		t.Fatal(err)
	}
	request := hotRequest(t, "assistant")
	_, _, err = h.r.AllocationContinuationEntry(context.Background(), "build", sel.SessionHMAC, request, h.now)
	var sessionErr *Error
	if !errors.As(err, &sessionErr) || sessionErr.Code != CodeFinalizePending {
		t.Fatalf("pending source preflight read the store: %v", err)
	}
	_, _, err = h.r.Begin(context.Background(), "build", sel.SessionHMAC, request, h.now)
	if !errors.As(err, &sessionErr) || sessionErr.Code != CodeFinalizePending {
		t.Fatalf("pending Begin read the store: %v", err)
	}
}

func TestAllocationContinuationTTLAndClock(t *testing.T) {
	t.Run("boundary equal is live and one millisecond over is expired", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			offset  time.Duration
			want    string
			wantTTL bool
		}{
			{"equal", 300 * time.Second, "a", true},
			{"one_ms_over", 300*time.Second + time.Millisecond, "b", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newAdmissionHarness(t, nil)
				hash := strings.Repeat("d", 64)
				h.now = afternoon()
				commitPrepared(t, h, h.prepareRequest(t, "alpha", hash, "user"))
				h.now = afternoon().Add(tc.offset)
				a := h.prepareRequest(t, "alpha", hash, "assistant")
				if (a.continuation != nil) != tc.wantTTL {
					t.Fatalf("continuation capture = %+v, want live=%v", a.continuation, tc.wantTTL)
				}
				if got := selectedProvider(t, h.r, admissionHolder(a), a.CapacityTree(nil)); got != tc.want {
					t.Fatalf("ttl entry = %s, want %s", got, tc.want)
				}
			})
		}
	})

	t.Run("zero TTL never continues and a wall clock rollback stays live", func(t *testing.T) {
		in := admissionGraphInput(nil)
		zero := 0
		in.Providers[0].CacheTTLSeconds = zero
		h := allocationHarnessFromInput(t, in)
		hash := strings.Repeat("e", 64)
		h.now = afternoon()
		commitPrepared(t, h, h.prepareRequest(t, "alpha", hash, "user"))
		h.now = evening(5 * time.Second)
		a := h.prepareRequest(t, "alpha", hash, "assistant")
		if a.continuation != nil {
			t.Fatalf("zero TTL continued: %+v", a.continuation)
		}
		if got := selectedProvider(t, h.r, admissionHolder(a), a.CapacityTree(nil)); got != "b" {
			t.Fatalf("zero TTL entry = %s, want b", got)
		}

		h2 := newAdmissionHarness(t, nil)
		hash2 := strings.Repeat("f", 64)
		h2.now = afternoon()
		commitPrepared(t, h2, h2.prepareRequest(t, "alpha", hash2, "user"))
		h2.now = afternoon().Add(-time.Minute)
		a2 := h2.prepareRequest(t, "alpha", hash2, "assistant")
		if a2.continuation == nil || a2.continuation.provider != "a" {
			t.Fatalf("clock rollback expired the continuation: %+v", a2.continuation)
		}
	})

	t.Run("an in-flight admission keeps its frozen night target", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("0", 64)
		h.now = time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
		a := h.prepareRequest(t, "alpha", hash, "user")
		sel, pick := commitPrepared(t, h, a)
		h.now = evening(4 * time.Hour)
		next, err := sel.NextAllocation(AllocationAdvance{Key: pick.Path[len(pick.Path)-1], Cause: "http_rejection"})
		if err != nil {
			t.Fatalf("frozen advance: %v", err)
		}
		if got := selectedProvider(t, h.r, capacity.Holder{Session: hash, Route: "alpha"}, next); got != "b" {
			t.Fatalf("in-flight day tree advanced to %s after the clock crossed night", got)
		}
	})

	t.Run("a capacity wait cannot advance and a cancellation keeps the binding", func(t *testing.T) {
		h := newAdmissionHarness(t, map[string]int{"a": 1, "b": 1, "c": 1})
		hash := strings.Repeat("1", 64)
		h.now = afternoon()
		sel, pick := commitPrepared(t, h, h.prepareRequest(t, "alpha", hash, "user"))
		last := pick.Path[len(pick.Path)-1]
		for _, cause := range []string{"capacity_full", "capacity_expired", "rate_limited", ""} {
			if _, err := sel.NextAllocation(AllocationAdvance{Key: last, Cause: cause}); err == nil {
				t.Fatalf("capacity/unknown cause %q advanced the cursor", cause)
			}
		}

		h.now = evening(time.Hour)
		expired := h.prepareRequest(t, "alpha", hash, "user")
		holder := capacity.Holder{Session: "other", Route: "alpha"}
		_, ticket, err := h.r.runtime.Capacity().SelectAcquire(holder, capacity.SelectNode{
			Key: "fill-b", Kind: "leaf",
			Want: &capacity.Want{Provider: "b", Model: "m1", Tokens: 1},
		})
		if err != nil {
			t.Fatalf("fill b: %v", err)
		}
		_, _, err = h.r.runtime.Capacity().SelectAcquire(admissionHolder(expired), expired.CapacityTree(nil))
		var full *capacity.Full
		if !errors.As(err, &full) {
			finishTicket(t, ticket)
			t.Fatalf("full bound entry = %v, want capacity full instead of another member", err)
		}
		finishTicket(t, ticket)

		cancelled := h.prepareRequest(t, "alpha", hash, "user")
		if err := h.r.EndAllocationAdmission(context.Background(), cancelled, "cancelled"); err != nil {
			t.Fatal(err)
		}
		state := stateBinding(t, h, hash, "alpha")
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "group", ID: "chooser"}) {
			t.Fatalf("cancel cleared the direct member binding: %+v", state.Bindings)
		}
	})
}

func TestAllocationPinAndLegacyProvenance(t *testing.T) {
	t.Run("legacy pin and provider continuation stay outside allocation provenance", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("2", 64)
		first, _, err := h.r.Begin(context.Background(), "legacy", hash, hotRequest(t, "user"), h.now)
		if err != nil {
			t.Fatal(err)
		}
		if first.ActualScope() != "legacy" || first.AllocationPath() != nil {
			t.Fatalf("legacy scope=%s path=%+v", first.ActualScope(), first.AllocationPath())
		}
		if _, err := first.NextAllocation(AllocationAdvance{Key: "route[0]", Cause: "http_rejection"}); err == nil {
			t.Fatal("legacy selection advanced an allocation cursor")
		}
		cont, _, err := h.r.Begin(context.Background(), "legacy", hash, hotRequest(t, "assistant"), h.now.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if cont.ActualScope() != "legacy" || cont.AllocationPath() != nil {
			t.Fatalf("legacy continuation scope=%s path=%+v", cont.ActualScope(), cont.AllocationPath())
		}
		h.r.End(first, h.now, nil, false)
		h.r.End(cont, h.now, nil, false)
	})

	t.Run("a pin changes the selection but not the node binding", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("3", 64)
		h.now = afternoon()
		commitPrepared(t, h, h.prepareRequest(t, "alpha", hash, "user"))
		if _, err := h.r.Pin(context.Background(), "alpha", "c", ""); err != nil {
			t.Fatal(err)
		}
		state := stateBinding(t, h, hash, "alpha")
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "group", ID: "chooser"}) {
			t.Fatalf("pin rewrote the node binding: %+v", state.Bindings)
		}
		if state.Continuation == nil || continuationProvider(t, h, "alpha", *state.Continuation) != "a" {
			t.Fatalf("pin rewrote the continuation: %+v", state.Continuation)
		}
		next := h.prepareRequest(t, "alpha", hash, "user")
		if got := selectedProvider(t, h.r, admissionHolder(next), next.CapacityTree(nil)); got != "a" {
			t.Fatalf("recovered entry = %s, want the original bound node leaf a", got)
		}
		sel, _ := commitPrepared(t, h, next)
		if sel.Route.ProviderID != "a" {
			t.Fatalf("recovered selection = %+v", sel.Route)
		}
	})

	t.Run("a repeated provider is never used to infer a member", func(t *testing.T) {
		in := admissionGraphInput(nil)
		in.Policy.Groups = append(in.Policy.Groups,
			routepolicy.Group{ID: "left", Name: "Left", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Provider: "a"}}},
			routepolicy.Group{ID: "right", Name: "Right", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Provider: "a"}}},
			routepolicy.Group{ID: "dup", Name: "Dup", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Group: "left"}, {Group: "right"}, {Provider: "c"}}},
		)
		in.Endpoints = append(in.Endpoints, configured.EndpointSpec{ID: "dup", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Group: "dup"}}, Attempts: 2, Limit: configured.Limit{Context: 8192, Output: 4096}})
		h := allocationHarnessFromInput(t, in)
		hash := strings.Repeat("4", 64)
		first, _, err := h.r.Begin(context.Background(), "dup", hash, hotRequest(t, "user"), h.now)
		if err != nil {
			t.Fatalf("legacy begin on a repeated-provider route: %v", err)
		}
		if first.ActualScope() != "legacy" || first.AllocationPath() != nil {
			t.Fatalf("legacy scope=%s path=%+v", first.ActualScope(), first.AllocationPath())
		}
		cont, _, err := h.r.Begin(context.Background(), "dup", hash, hotRequest(t, "assistant"), h.now.Add(time.Second))
		if err != nil {
			t.Fatalf("legacy continuation: %v", err)
		}
		if cont.ActualScope() != "legacy" || cont.AllocationPath() != nil {
			t.Fatalf("legacy continuation inferred a member: scope=%s path=%+v", cont.ActualScope(), cont.AllocationPath())
		}
		lease, _, err := h.r.BeginAttempt(context.Background(), cont, "a")
		if err != nil {
			t.Fatalf("legacy attempt on the repeated provider: %v", err)
		}
		lease.End()
		late, err := h.r.PrepareAllocationEntry(context.Background(), cont)
		if err != nil || late == nil {
			t.Fatalf("prepare ambiguous late entry: %+v, %v", late, err)
		}
		cont.allocation.mu.Lock()
		cursor := append([]string(nil), cont.allocation.cursor...)
		cont.allocation.mu.Unlock()
		if len(cursor) != 0 {
			t.Fatalf("ambiguous provider invented a cursor: %v", cursor)
		}
		if node, err := cont.NextAllocation(AllocationAdvance{Key: "route[0]", Cause: "http_rejection"}); err == nil {
			t.Fatalf("ambiguous provider advanced into %+v", node)
		}
		h.r.End(first, h.now, nil, false)
		h.r.End(cont, h.now, nil, false)
	})
}

func TestAllocationFallbackOrder(t *testing.T) {
	in := configured.GraphInput{
		Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		DefaultLimit: configured.Limit{Context: 8192, Output: 4096},
	}
	for _, id := range []string{"a", "b", "c", "d"} {
		in.Providers = append(in.Providers, admissionProvider(id, 10))
	}
	in.Policy.Groups = []routepolicy.Group{
		{ID: "tail", Name: "Tail", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Provider: "b"}, {Provider: "c"}}},
		{ID: "head", Name: "Head", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Provider: "a"}, {Group: "tail"}}},
		{ID: "main", Name: "Main", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Group: "head"}, {Provider: "b"}, {Provider: "d"}}},
	}
	in.Endpoints = []configured.EndpointSpec{{ID: "order", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Group: "main"}}, Attempts: 4, Limit: configured.Limit{Context: 8192, Output: 4096}}}
	h := allocationHarnessFromInput(t, in)
	hash := strings.Repeat("5", 64)
	a := h.prepareRequest(t, "order", hash, "user")
	sel, pick := commitPrepared(t, h, a)
	if sel.ActualScope() != allocationScope || len(sel.AllocationPath().Nodes) != 1 || sel.AllocationPath().Nodes[0].GroupID != "main" {
		t.Fatalf("initial path = %+v scope=%s", sel.AllocationPath(), sel.ActualScope())
	}

	last := pick.Path[len(pick.Path)-1]
	want := []string{"b", "c", "d"}
	for i, provider := range want {
		next, err := sel.NextAllocation(AllocationAdvance{Key: last, Cause: "http_rejection"})
		if err != nil {
			t.Fatalf("advance %d: %v", i, err)
		}
		got := selectedProvider(t, h.r, capacity.Holder{Session: hash, Route: "order"}, next)
		if got != provider {
			t.Fatalf("advance %d = %s, want %s", i, got, provider)
		}
		inspection, _, err := h.r.runtime.Capacity().InspectSelect(capacity.Holder{Session: hash, Route: "order"}, next)
		if err != nil {
			t.Fatalf("inspect advance %d: %v", i, err)
		}
		last = inspection.Path[len(inspection.Path)-1]
	}
	if _, err := sel.NextAllocation(AllocationAdvance{Key: last, Cause: "http_rejection"}); err == nil {
		t.Fatal("fallback order did not exhaust")
	}
	if _, err := sel.NextAllocation(AllocationAdvance{Key: last, Cause: "capacity_full"}); err == nil {
		t.Fatal("capacity full advanced the cursor")
	}

	health := h.prepareRequest(t, "order", hash, "user")
	healthSel, healthPick := commitPrepared(t, h, health)
	healthKey := healthPick.Path[len(healthPick.Path)-1]
	next, err := healthSel.NextAllocation(AllocationAdvance{Key: healthKey, Cause: "health_skip"})
	if err != nil {
		t.Fatalf("health advance: %v", err)
	}
	if got := selectedProvider(t, h.r, capacity.Holder{Session: hash, Route: "order"}, next); got != "b" {
		t.Fatalf("health advance = %s, want b", got)
	}
	if healthSel.allocation == nil || healthSel.allocation.lastCause != "health_skip" {
		t.Fatalf("health cause was not recorded: %+v", healthSel.allocation)
	}
	if _, err := healthSel.NextAllocation(AllocationAdvance{Key: healthKey, Cause: "health_skip"}); err == nil {
		t.Fatal("a stale key advanced the cursor twice")
	}
}

func TestAllocationContinuationLegacyHeadRecovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		zeroTTL bool
		at      time.Time
	}{
		{"ttl boundary", false, afternoon().Add(300 * time.Second)},
		{"zero ttl", true, evening(5 * time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h *admissionHarness
			if tc.zeroTTL {
				in := admissionGraphInput(nil)
				zero := 0
				in.Providers[0].CacheTTLSeconds = zero
				h = allocationHarnessFromInput(t, in)
			} else {
				h = newAdmissionHarness(t, nil)
			}
			hash := strings.Repeat("ab", 32)
			h.now = afternoon()
			commitPrepared(t, h, h.prepareRequest(t, "alpha", hash, "user"))
			before := stateBinding(t, h, hash, "alpha")
			if before.Continuation == nil || len(before.Bindings) != 1 ||
				before.Bindings[0].Member != (store.AllocationMember{Kind: "group", ID: "chooser"}) {
				t.Fatalf("initial allocation state = %+v", before)
			}

			h.now = tc.at
			// The real legacy admission moves the durable head without taking an
			// allocation path. Its continuation must not be carried to this head.
			legacy, _, err := h.r.Begin(context.Background(), "alpha", hash, hotRequest(t, "assistant"), h.now)
			if err != nil {
				t.Fatalf("legacy begin: %v", err)
			}
			a, err := h.r.PrepareAllocation(context.Background(), "alpha", hash, hotRequest(t, "assistant"), h.now)
			if err != nil {
				h.r.End(legacy, h.now, nil, false)
				t.Fatalf("prepare after legacy head: %v", err)
			}
			if a.continuation != nil {
				t.Fatalf("legacy head continued the old allocation path: %+v", a.continuation)
			}
			if got := selectedProvider(t, h.r, admissionHolder(a), a.CapacityTree(nil)); got != "b" {
				t.Fatalf("recovered entry = %s, want the preserved outer member's night leaf b", got)
			}
			state := stateBinding(t, h, hash, "alpha")
			if state.HeadRequestID == nil || *state.HeadRequestID != legacy.RequestID ||
				state.Continuation != nil || len(state.Bindings) != 1 ||
				state.Bindings[0].Member != (store.AllocationMember{Kind: "group", ID: "chooser"}) {
				t.Fatalf("state after legacy head = %+v", state)
			}
			h.r.End(legacy, h.now, nil, false)
		})
	}
}

func TestAllocationContinuationRestartAndHeadLifecycle(t *testing.T) {
	t.Run("restart loads the durable member binding and live continuation", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("6", 64)
		h.now = afternoon()
		commitPrepared(t, h, h.prepareRequest(t, "alpha", hash, "user"))
		before := stateBinding(t, h, hash, "alpha")
		if before.Continuation == nil || len(before.Bindings) != 1 {
			t.Fatalf("durable state before restart = %+v", before)
		}

		restarted := h.restarted(t)
		after := stateBinding(t, h, hash, "alpha")
		if !equalAdmissionPath(after.Continuation, before.Continuation) ||
			len(after.Bindings) != 1 || after.Bindings[0].Member != before.Bindings[0].Member {
			t.Fatalf("restart changed durable state: before=%+v after=%+v", before, after)
		}
		h.now = evening(5 * time.Second)
		cont, err := restarted.PrepareAllocation(context.Background(), "alpha", hash, hotRequest(t, "assistant"), h.now)
		if err != nil {
			t.Fatalf("restarted prepare: %v", err)
		}
		if cont.continuation == nil || cont.continuation.provider != "a" {
			t.Fatalf("restart lost the live continuation: %+v", cont.continuation)
		}
		sel, _ := commitPreparedRouter(t, restarted, cont)
		if sel.Route.ProviderID != "a" || sel.ActualScope() != allocationScope {
			t.Fatalf("restarted continuation selection = %+v scope=%s", sel.Route, sel.ActualScope())
		}
		finalState := stateBinding(t, h, hash, "alpha")
		if finalState.HeadRequestID == nil || *finalState.HeadRequestID != sel.RequestID {
			t.Fatalf("new allocation head not maintained: %+v", finalState.HeadRequestID)
		}
		if finalState.Continuation == nil || continuationProvider(t, h, "alpha", *finalState.Continuation) != "a" {
			t.Fatalf("new head continuation = %+v", finalState.Continuation)
		}
	})

	t.Run("an old flush cannot overwrite the newer head live facts", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("7", 64)
		h.now = afternoon()
		old := h.prepareRequest(t, "alpha", hash, "user")
		commitPrepared(t, h, old)
		h.now = evening(5 * time.Second)
		fresh := h.prepareRequest(t, "alpha", hash, "assistant")
		freshSel, _ := commitPrepared(t, h, fresh)

		if err := h.r.FlushAllocationFacts(context.Background(), old.Facts()); err != nil {
			t.Fatalf("old flush: %v", err)
		}
		observations := h.r.Observations()
		if len(observations) != 1 || observations[0].AllocationRequestID != freshSel.RequestID ||
			observations[0].Allocation == nil || observations[0].Allocation.Path == nil {
			t.Fatalf("old flush replaced the new head live facts: %+v", observations)
		}
		state := stateBinding(t, h, hash, "alpha")
		if state.HeadRequestID == nil || *state.HeadRequestID != freshSel.RequestID ||
			state.Continuation == nil || continuationProvider(t, h, "alpha", *state.Continuation) != "a" {
			t.Fatalf("old flush changed the durable head: %+v", state)
		}
	})
}

func TestAllocationPublicationKeepsOrRejectsFrozenContinuation(t *testing.T) {
	t.Run("cosmetic publication keeps the epoch and continuation", func(t *testing.T) {
		doc := allocationConfigDocument()
		ttl := 300
		doc.Providers[0].CacheTTLSeconds = &ttl
		h := newAllocationConfigHarness(t, doc, strings.Repeat("9", 64))
		h.now = afternoon()
		hash := strings.Repeat("8", 64)
		a, err := h.r.PrepareAllocation(context.Background(), "alpha", hash, hotRequest(t, "user"), h.now)
		if err != nil {
			t.Fatal(err)
		}
		commitPreparedRouter(t, h.r, a)

		h.now = evening(5 * time.Second)
		cont, err := h.r.PrepareAllocation(context.Background(), "alpha", hash, hotRequest(t, "assistant"), h.now)
		if err != nil {
			t.Fatalf("prepare continuation: %v", err)
		}
		if cont.continuation == nil || cont.continuation.provider != "a" {
			t.Fatalf("continuation was not live before the cosmetic publication: %+v", cont.continuation)
		}
		old := allocationConfigDocument()
		for i := range old.Groups {
			old.Groups[i].Name = old.Groups[i].Name + " renamed"
		}
		newTTL := 123
		old.Providers[0].CacheTTLSeconds = &newTTL
		h.mustPut(t, old)
		sel, _ := commitPreparedRouter(t, h.r, cont)
		if sel.Route.ProviderID != "a" {
			t.Fatalf("cosmetic publication rejected the live continuation: %+v", sel.Route)
		}
	})

	t.Run("material epoch or target change rejects a stale admission", func(t *testing.T) {
		doc := allocationConfigDocument()
		ttl := 300
		doc.Providers[0].CacheTTLSeconds = &ttl
		h := newAllocationConfigHarness(t, doc, strings.Repeat("a1", 32))
		h.now = afternoon()
		hash := strings.Repeat("9", 64)
		a, err := h.r.PrepareAllocation(context.Background(), "alpha", hash, hotRequest(t, "user"), h.now)
		if err != nil {
			t.Fatal(err)
		}
		commitPreparedRouter(t, h.r, a)
		stale, err := h.r.PrepareAllocation(context.Background(), "alpha", hash, hotRequest(t, "user"), h.now)
		if err != nil {
			t.Fatalf("prepare stale: %v", err)
		}
		h.mustPut(t, allocationConfigWithoutProviderA())
		pick, ticket, err := h.r.runtime.Capacity().SelectAcquire(admissionHolder(stale), stale.CapacityTree(nil))
		if err != nil {
			finishTicket(t, ticket)
			t.Fatalf("stale select: %v", err)
		}
		defer finishTicket(t, ticket)
		if _, _, err := h.r.CommitAllocation(context.Background(), stale, pick); err == nil {
			t.Fatal("stale admission committed after a material target change")
		}
		state := loadStateBinding(t, h.st, hash, "alpha")
		if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "group", ID: "chooser"}) ||
			state.Continuation == nil || state.Continuation.Nodes[0].Member != (store.AllocationMember{Kind: "group", ID: "chooser"}) {
			t.Fatalf("failed stale commit changed durable state: %+v", state)
		}
	})
}

func TestAllocationRoutingObservationTree(t *testing.T) {
	h := newAdmissionHarness(t, nil)
	h.now = afternoon()
	h.r.runtime.DecisionRW.RLock()
	observed, ok := h.r.RoutingObservationAtLocked("alpha", h.now)
	legacy, legacyOK := h.r.RoutingObservationAtLocked("legacy", h.now)
	h.r.runtime.DecisionRW.RUnlock()
	if !ok || observed.Tree == nil || !observed.Tree.HasAllocation {
		t.Fatalf("allocation observation tree = %+v ok=%v", observed.Tree, ok)
	}
	if observed.Primary != "" || observed.PrimaryBy != "" {
		t.Fatalf("allocation route fabricated a global primary: %+v", observed)
	}
	if !legacyOK || legacy.Tree != nil {
		t.Fatalf("legacy route gained a tree: %+v ok=%v", legacy.Tree, legacyOK)
	}
	if legacy.Primary == "" {
		t.Fatalf("legacy route lost its existing primary: %+v", legacy)
	}
	if observed.Tree.EvaluatedAt != h.now {
		t.Fatalf("tree instant = %v, want %v", observed.Tree.EvaluatedAt, h.now)
	}
}

func TestAllocationLegacyFirstLateEntry(t *testing.T) {
	in := admissionGraphInput(nil)
	in.Policy.Groups = append(in.Policy.Groups, routepolicy.Group{
		ID: "solo", Name: "Solo", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Group: "inner"}},
	})
	in.Endpoints = append(in.Endpoints, configured.EndpointSpec{
		ID: "lateone", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Provider: "c"}, {Group: "solo"}},
		Attempts: 2, Limit: configured.Limit{Context: 8192, Output: 4096},
	})
	h := allocationHarnessFromInput(t, in)
	hash := strings.Repeat("b7", 32)
	legacy, _, err := h.r.Begin(context.Background(), "lateone", hash, hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatalf("legacy begin: %v", err)
	}
	if legacy.ActualScope() != "legacy" || legacy.AllocationPath() != nil {
		t.Fatalf("legacy start scope=%s path=%+v", legacy.ActualScope(), legacy.AllocationPath())
	}
	lease, _, err := h.r.BeginAttempt(context.Background(), legacy, "c")
	if err != nil {
		t.Fatalf("legacy attempt: %v", err)
	}
	lease.End()
	late, err := h.r.PrepareAllocationEntry(context.Background(), legacy)
	if err != nil {
		t.Fatalf("prepare late entry: %v", err)
	}
	legacy.allocation.mu.Lock()
	cursor := append([]string(nil), legacy.allocation.cursor...)
	legacy.allocation.mu.Unlock()
	if len(cursor) == 0 {
		t.Fatal("legacy attempt did not seed an explicit frozen cursor")
	}
	next, err := legacy.NextAllocation(AllocationAdvance{Key: cursor[len(cursor)-1], Cause: "http_rejection"})
	if err != nil {
		t.Fatalf("late advance: %v", err)
	}
	if got := selectedProvider(t, h.r, capacity.Holder{Session: hash, Route: "lateone"}, next); got != "a" {
		t.Fatalf("late advance = %s, want the bound member leaf a", got)
	}
	pick, ticket, err := h.r.runtime.Capacity().SelectAcquire(admissionHolder(late), next)
	if err != nil {
		t.Fatalf("late select: %v", err)
	}
	defer finishTicket(t, ticket)
	sel, _, err := h.r.CommitAllocation(context.Background(), late, pick)
	if err != nil {
		t.Fatalf("late entry commit: %v", err)
	}
	if sel != legacy {
		t.Fatal("late entry created a second request selection")
	}
	path := sel.AllocationPath()
	if sel.ActualScope() != allocationScope || path == nil || len(path.Nodes) != 2 || path.Nodes[0].GroupID != "solo" {
		t.Fatalf("late actual path = %+v scope=%s", path, sel.ActualScope())
	}
	assertAllocationGetterAttempt(t, h, sel, "a", late.actualPath)
	binding, err := h.st.LoadTurnBinding(context.Background(), hash, "lateone")
	if err != nil || binding.ProviderID != "c" {
		t.Fatalf("late entry changed the actual provider binding: %+v %v", binding, err)
	}
}

// allocationReviewInput builds the mixed/nested routes used by the continuation
// review fixes. The graphs come from the production compiler, so every node
// key and source is real.
func allocationReviewInput() configured.GraphInput {
	in := admissionGraphInput(map[string]int{"a": 10, "b": 1, "c": 10})
	in.Policy.Groups = []routepolicy.Group{
		{ID: "inner", Name: "Inner", Kind: routepolicy.KindAllocation, Mode: "balanced", Members: []routepolicy.Card{{Provider: "b"}, {Provider: "c"}}},
		{ID: "outer", Name: "Outer", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}, {Group: "inner"}}},
		{ID: "simple", Name: "Simple", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}},
	}
	in.Endpoints = []configured.EndpointSpec{
		{ID: "nested", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Group: "outer"}}, Attempts: 4, Limit: configured.Limit{Context: 8192, Output: 4096}},
		{ID: "outside", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Group: "simple"}, {Provider: "c"}}, Attempts: 4, Limit: configured.Limit{Context: 8192, Output: 4096}},
		{ID: "pinlast", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Provider: "a"}, {Group: "simple"}, {Provider: "c"}}, Attempts: 4, Limit: configured.Limit{Context: 8192, Output: 4096}},
	}
	return in
}

func allocationPathCursor(sel *RequestSelection) []string {
	sel.allocation.mu.Lock()
	defer sel.allocation.mu.Unlock()
	return append([]string(nil), sel.allocation.cursor...)
}

// selectOnlyProvider walks a frozen single-candidate chain. It returns "" when
// the node still exposes a real choice to the capacity selector.
func selectOnlyProvider(node capacity.SelectNode) string {
	for node.Kind != "leaf" {
		if len(node.Children) != 1 {
			return ""
		}
		node = node.Children[0]
	}
	if node.Want == nil {
		return ""
	}
	return node.Want.Provider
}

func TestAllocationContinuationRefreshAfterLegacyHead(t *testing.T) {
	ctx := context.Background()

	t.Run("a rewritten head clears the captured continuation", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("c1", 32)
		h.now = afternoon()
		daySel, _ := commitPrepared(t, h, h.prepareRequest(t, "alpha", hash, "user"))
		h.now = evening(5 * time.Second)
		pending := h.prepareRequest(t, "alpha", hash, "assistant")
		if pending.continuation == nil {
			t.Fatal("fixture has no live continuation")
		}
		limit := daySel.AttemptLimit()
		legacy, _, err := h.r.Begin(ctx, "alpha", hash, hotRequest(t, "assistant"), h.now)
		if err != nil {
			t.Fatal(err)
		}
		defer h.r.End(legacy, h.now, nil, false)
		if stateBinding(t, h, hash, "alpha").Continuation != nil {
			t.Fatal("legacy head did not clear the continuation")
		}
		pick, ticket := admissionPick(t, h.r, pending)
		defer finishTicket(t, ticket)
		if _, _, err := h.r.CommitAllocation(ctx, pending, pick); !errors.Is(err, store.ErrAllocationConflict) {
			t.Fatalf("expected stale-head conflict: %v", err)
		}
		if err := h.r.RefreshAllocation(ctx, pending); err != nil {
			t.Fatal(err)
		}
		if pending.continuation != nil {
			t.Fatalf("refresh kept the deleted continuation: %+v", pending.continuation)
		}
		if got := selectedProvider(t, h.r, admissionHolder(pending), pending.CapacityTree(nil)); got != "b" {
			t.Fatalf("refreshed entry = %s, want the current night leaf b", got)
		}
		freshPick, freshTicket := admissionPick(t, h.r, pending)
		defer finishTicket(t, freshTicket)
		resumed, _, err := h.r.CommitAllocation(ctx, pending, freshPick)
		if err != nil {
			t.Fatalf("refreshed commit: %v", err)
		}
		state := stateBinding(t, h, hash, "alpha")
		if resumed.Route.ProviderID != "b" || state.HeadRequestID == nil ||
			*state.HeadRequestID != resumed.RequestID || state.Continuation == nil ||
			continuationProvider(t, h, "alpha", *state.Continuation) != "b" {
			t.Fatalf("refreshed commit = %+v state=%+v", resumed.Route, state)
		}
		if resumed.AllocationPath() == nil || resumed.AllocationPath().Nodes[0].Member != (store.AllocationMember{Kind: "group", ID: "chooser"}) ||
			len(resumed.AllocationPath().Source) == 0 || resumed.AllocationPath().Source[len(resumed.AllocationPath().Source)-1].Kind != routepolicy.StepElse {
			t.Fatalf("refreshed commit wrote the old path: %+v", resumed.AllocationPath())
		}
		if resumed.AttemptLimit() != limit {
			t.Fatal("refresh changed the frozen attempt budget")
		}
	})

	t.Run("a valid refresh keeps the live continuation", func(t *testing.T) {
		ctx := context.Background()
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("c5", 32)
		h.now = afternoon()
		commitPrepared(t, h, h.prepareRequest(t, "alpha", hash, "user"))
		h.now = evening(5 * time.Second)
		pending := h.prepareRequest(t, "alpha", hash, "assistant")
		if pending.continuation == nil {
			t.Fatal("fixture has no live continuation")
		}
		if err := h.r.RefreshAllocation(ctx, pending); err != nil {
			t.Fatal(err)
		}
		if pending.continuation == nil || pending.continuation.provider != "a" {
			t.Fatalf("valid refresh cleared the continuation: %+v", pending.continuation)
		}
		sel, _ := commitPrepared(t, h, pending)
		if sel.Route.ProviderID != "a" {
			t.Fatalf("valid refresh changed the continuation target: %+v", sel.Route)
		}
	})
}

func TestAllocationUnvisitedAllocationUsesCapacity(t *testing.T) {
	h := allocationHarnessFromInput(t, allocationReviewInput())
	hash := strings.Repeat("c3", 32)
	_, busy, err := h.r.runtime.Capacity().SelectAcquire(capacity.Holder{Session: "other", Route: "nested"}, capacity.SelectNode{
		Key: "busy", Kind: "leaf",
		Want: &capacity.Want{Provider: "b", Model: "m1", Tokens: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer finishTicket(t, busy)
	sel, pick := commitPrepared(t, h, h.prepareRequest(t, "nested", hash, "user"))
	if sel.Route.ProviderID != "a" || sel.ActualScope() != allocationScope {
		t.Fatalf("initial selection = %+v scope=%s", sel.Route, sel.ActualScope())
	}
	node, err := sel.NextAllocation(AllocationAdvance{Key: pick.Path[len(pick.Path)-1], Cause: "http_rejection"})
	if err != nil {
		t.Fatalf("advance into the inner allocation: %v", err)
	}
	got, _, err := h.r.runtime.Capacity().InspectSelect(capacity.Holder{Session: hash, Route: "nested"}, node)
	if err != nil {
		t.Fatalf("new inner node with full b and free c was prematurely fixed: %v", err)
	}
	if got.Want.Provider != "c" {
		t.Fatalf("advanced entry = %s, want c", got.Want.Provider)
	}
	fallback, err := sel.NextAllocation(AllocationAdvance{Key: got.Path[len(got.Path)-1], Cause: "http_rejection"})
	if err != nil {
		t.Fatalf("advance inside the selected inner member: %v", err)
	}
	if selectOnlyProvider(fallback) != "b" {
		t.Fatalf("inner fallback after the selected c = %+v, want the frozen b leaf", fallback)
	}
	if sel.AttemptLimit() < 1 || sel.AttemptLimit() > 4 {
		t.Fatal("nested advance changed the frozen attempt budget")
	}
}

func TestAllocationProvisionalPreviewUsesFrozenHTTPAdvance(t *testing.T) {
	leaf := func(key, provider string) routepolicy.ExecutionNode {
		return routepolicy.ExecutionNode{Key: key, Kind: routepolicy.ExecutionKindProvider, Card: routepolicy.Card{Provider: provider}}
	}
	for _, tc := range []struct {
		name     string
		children []routepolicy.ExecutionNode
		want     bool
	}{
		{"wrapped_duplicate", []routepolicy.ExecutionNode{leaf("duplicate", "a")}, false},
		{"duplicate_then_unsent", []routepolicy.ExecutionNode{leaf("duplicate", "a"), leaf("next", "b")}, true},
		{"duplicate_then_started", []routepolicy.ExecutionNode{leaf("duplicate", "a"), leaf("started", "c")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := routepolicy.ExecutionTree{Items: []routepolicy.ExecutionNode{{
				Key: "pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Children: []routepolicy.ExecutionNode{leaf("current", "a"), {Key: "wrapper", Kind: routepolicy.KindFailover, Children: tc.children}},
			}}}
			cursor := []string{"pool", "current"}
			run := newAllocationRun(tree, nil, nil, "m", 1, nil, cursor)
			orders := maps.Clone(run.orders)
			sel := &RequestSelection{allocation: run, failover: &failoverRequest{started: map[string]bool{"c": true}}}
			if got := sel.HasNextAllocation(); got != tc.want {
				t.Fatalf("preview = %t, want %t", got, tc.want)
			}
			if !slices.Equal(run.cursor, cursor) || len(run.attempted) != 0 || run.lastCause != "" || !maps.EqualFunc(run.orders, orders, slices.Equal[[]string]) {
				t.Fatalf("preview mutated cursor/attempted/cause/order: %v %v %q %v", run.cursor, run.attempted, run.lastCause, run.orders)
			}
			node, err := sel.NextAllocation(AllocationAdvance{Key: "current", Cause: allocationAdvanceHTTP})
			if tc.want {
				if err != nil || selectOnlyProvider(node) != "b" {
					t.Fatalf("advancing the previewed route did not reach b: node=%+v err=%v", node, err)
				}
			} else if err == nil {
				t.Fatalf("already-sent provider escaped the frozen exclusions: %+v", node)
			}
		})
	}
}

func TestAllocationPinAndFrozenProvenance(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ start, next string }{{"c", "a"}, {"a", "c"}} {
		t.Run(tc.start+"_then_"+tc.next, func(t *testing.T) {
			in := allocationReviewInput()
			in.Endpoints[2].Route = []routepolicy.Card{{Provider: tc.next}, {Group: "simple"}, {Provider: tc.start}}
			h := allocationHarnessFromInput(t, in)
			if _, err := h.r.Pin(ctx, "pinlast", tc.start, ""); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 64; i++ {
				hash := fmt.Sprintf("%064x", i+1)
				sel := begunLegacyOn(t, h.r, h.now, "pinlast", hash)
				if sel.Route.ProviderID != tc.start || sel.ActualScope() != allocationScopeLegacy || sel.AllocationPath() != nil {
					t.Fatalf("pinned start = %+v scope=%s path=%+v", sel.Route, sel.ActualScope(), sel.AllocationPath())
				}
				limit := sel.AttemptLimit()
				if _, err := h.r.PrepareAllocationEntry(ctx, sel); err != nil {
					t.Fatal(err)
				}
				cursor := allocationPathCursor(sel)
				if len(cursor) == 0 {
					t.Fatal("pinned legacy attempt lost its frozen provenance")
				}
				node, err := sel.NextAllocation(AllocationAdvance{Key: cursor[len(cursor)-1], Cause: "http_rejection"})
				if err != nil {
					t.Fatal(err)
				}
				pick, _, err := h.r.runtime.Capacity().InspectSelect(capacity.Holder{Session: hash, Route: "pinlast"}, node)
				if err != nil {
					t.Fatal(err)
				}
				if pick.Want.Provider != tc.next || len(pick.Path) != 2 || pick.Path[1] != "route[0]" ||
					sel.ActualScope() != allocationScopeLegacy || sel.AllocationPath() != nil {
					t.Fatalf("iteration %d: frozen %v selected %+v scope=%s, want direct route[0] %s", i, sel.FailoverCandidates(), pick, sel.ActualScope(), tc.next)
				}
				if sel.AttemptLimit() != limit {
					t.Fatal("late entry changed the frozen attempt budget")
				}
				h.r.End(sel, h.now, nil, false)
			}
		})
	}
}

func TestUnlimitedOutOfPlanPinEntersFrozenAllocationTree(t *testing.T) {
	ctx := context.Background()
	in := allocationReviewInput()
	in.Endpoints[2].Route = []routepolicy.Card{{Group: "simple"}}
	in.Endpoints[2].Attempts = routepolicy.UnlimitedAttempts
	h := allocationHarnessFromInput(t, in)
	if _, err := h.r.Pin(ctx, "pinlast", "c", ""); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("e9", 32)
	sel := begunLegacyOn(t, h.r, h.now, "pinlast", hash)
	if sel.Route.ProviderID != "c" || sel.ActualScope() != allocationScopeLegacy || sel.AllocationPath() != nil {
		t.Fatalf("off-plan pin invented an allocation entry: %+v", sel.Route)
	}
	if _, err := h.r.PrepareAllocationEntry(ctx, sel); err != nil {
		t.Fatal(err)
	}
	key := sel.AllocationOutsidePinKey("c")
	node, err := sel.NextAllocation(AllocationAdvance{Key: key, Cause: allocationAdvanceHTTP})
	if err != nil {
		t.Fatal(err)
	}
	pick, _, err := h.r.runtime.Capacity().InspectSelect(capacity.Holder{Session: hash, Route: "pinlast"}, node)
	if err != nil || pick.Want.Provider != "a" || sel.ActualScope() != allocationScope || sel.AllocationPath() != nil {
		t.Fatalf("next leaf must be chosen from the frozen tree without confirming a binding: %+v %v", pick, err)
	}
	if _, err := sel.NextAllocation(AllocationAdvance{Key: key, Cause: allocationAdvanceHTTP}); err == nil {
		t.Fatal("off-plan pin advanced twice")
	}
	h.r.End(sel, h.now, nil, true)
}

func TestAllocationEntryRefreshDoesNotRetryUnchangedConflict(t *testing.T) {
	ctx := context.Background()
	h := newAdmissionHarness(t, nil)
	initial := h.prepare(t, "slotep", strings.Repeat("ea", 32))
	sel, _ := commitPrepared(t, h, initial)
	entry, err := h.r.PrepareAllocationEntry(ctx, sel)
	if err != nil {
		t.Fatal(err)
	}
	conflict := allocationConflict("test: evidence rejected the admission")
	if err := h.r.RefreshAllocationEntry(ctx, entry, conflict); err != conflict {
		t.Fatalf("unchanged bindings authorized a retry: %v", err)
	}
	h.r.End(sel, h.now, nil, true)
}

func TestAllocationActualScopeLeavesAndReenters(t *testing.T) {
	in := allocationReviewInput()
	in.Providers = append(in.Providers, admissionProvider("d", 10), admissionProvider("e", 10))
	in.Policy.Groups = append(in.Policy.Groups, routepolicy.Group{
		ID: "tail", Name: "Tail", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Provider: "d"}, {Provider: "e"}},
	})
	in.Endpoints = append(in.Endpoints, configured.EndpointSpec{
		ID: "reenter", Model: "m1", Models: []string{"m1"},
		Route:    []routepolicy.Card{{Group: "simple"}, {Provider: "c"}, {Group: "tail"}},
		Attempts: 4, Limit: configured.Limit{Context: 8192, Output: 4096},
	})
	h := allocationHarnessFromInput(t, in)
	hash := strings.Repeat("c2", 32)
	sel, pick := commitPrepared(t, h, h.prepareRequest(t, "reenter", hash, "user"))
	confirmed := sel.AllocationFacts().Snapshot().Path
	if sel.ActualScope() != allocationScope || confirmed == nil || len(confirmed.Nodes) != 1 || confirmed.Nodes[0].GroupID != "simple" {
		t.Fatalf("initial scope=%s confirmed=%+v", sel.ActualScope(), confirmed)
	}
	last := pick.Path[len(pick.Path)-1]
	for _, want := range []string{"b", "c"} {
		node, err := sel.NextAllocation(AllocationAdvance{Key: last, Cause: "http_rejection"})
		if err != nil {
			t.Fatalf("advance to %s: %v", want, err)
		}
		inspection, _, err := h.r.runtime.Capacity().InspectSelect(capacity.Holder{Session: hash, Route: "reenter"}, node)
		if err != nil {
			t.Fatalf("inspect %s: %v", want, err)
		}
		if inspection.Want.Provider != want {
			t.Fatalf("advance = %s, want %s", inspection.Want.Provider, want)
		}
		last = inspection.Path[len(inspection.Path)-1]
	}
	if sel.ActualScope() != allocationScopeLegacy || sel.AllocationPath() != nil {
		t.Fatalf("node-outside c still carries scope=%s path=%+v", sel.ActualScope(), sel.AllocationPath())
	}
	if !equalAdmissionPath(sel.AllocationFacts().Snapshot().Path, confirmed) {
		t.Fatalf("leaving allocation erased the confirmed path: %+v", sel.AllocationFacts().Snapshot().Path)
	}

	// The next legal rejection re-enters an allocation subtree. The current
	// scope/path follow the actual cursor while the confirmed path stays in
	// Facts/store until the entry transaction confirms a new one.
	node, err := sel.NextAllocation(AllocationAdvance{Key: last, Cause: "http_rejection"})
	if err != nil {
		t.Fatalf("re-enter allocation: %v", err)
	}
	if sel.ActualScope() != allocationScope || sel.AllocationPath() != nil {
		t.Fatalf("re-entered subtree scope=%s path=%+v", sel.ActualScope(), sel.AllocationPath())
	}
	inspection, _, err := h.r.runtime.Capacity().InspectSelect(capacity.Holder{Session: hash, Route: "reenter"}, node)
	if err != nil {
		t.Fatalf("inspect re-entered member: %v", err)
	}
	next, err := sel.NextAllocation(AllocationAdvance{Key: inspection.Path[len(inspection.Path)-1], Cause: "http_rejection"})
	if err != nil {
		t.Fatalf("advance inside re-entered allocation: %v", err)
	}
	if got := selectedProvider(t, h.r, capacity.Holder{Session: hash, Route: "reenter"}, next); got != "e" {
		t.Fatalf("re-entered fallback = %s, want e", got)
	}
	if sel.ActualScope() != allocationScope {
		t.Fatalf("re-entered target scope = %s", sel.ActualScope())
	}
	if path := sel.AllocationPath(); path != nil {
		t.Fatalf("uncommitted re-entry invented an authoritative path: %+v", path)
	}
	if !equalAdmissionPath(sel.AllocationFacts().Snapshot().Path, confirmed) {
		t.Fatalf("re-entering rewrote the confirmed path: %+v", sel.AllocationFacts().Snapshot().Path)
	}
}

func TestAllocationFallbackDuplicateWrapper(t *testing.T) {
	in := allocationReviewInput()
	in.Policy.Groups = append(in.Policy.Groups, routepolicy.Group{
		ID: "wrapped", Name: "Wrapped", Kind: routepolicy.KindFailover,
		Members: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}},
	})
	in.Policy.Groups[1].Members = []routepolicy.Card{{Provider: "a"}, {Group: "wrapped"}, {Provider: "c"}}
	h := allocationHarnessFromInput(t, in)
	hash := strings.Repeat("f2", 32)
	sel, pick := commitPrepared(t, h, h.prepareRequest(t, "nested", hash, "user"))
	// Persist a real, complete eligible HTTP rejection without relying on the
	// getter under review or adding the future ForAttempt/dispatcher bridge.
	record := sel.AllocationFacts().Snapshot()
	record.Sequence++
	record.Attempts = []store.AllocationAttempt{{Number: 1, Scope: allocationScope, Path: record.Path}}
	if err := h.st.StartAttempt(context.Background(), store.AttemptStart{
		RequestID: sel.RequestID, Number: 1, ProviderID: "a", ModelID: sel.Route.ModelID,
		UpstreamModel: sel.Route.UpstreamModel, ConfigRevision: sel.ViewRevision,
		StartedAtMS: h.now.UnixMilli(), Reason: "initial", Allocation: &record,
	}); err != nil {
		t.Fatal(err)
	}
	code := "upstream_503"
	if err := h.st.FinishAttempt(context.Background(), store.AttemptOutcome{
		RequestID: sel.RequestID, Number: 1, FinishedAtMS: h.now.Add(time.Millisecond).UnixMilli(),
		Status: "failed", CommitState: "no", ErrorCode: &code,
	}); err != nil {
		t.Fatal(err)
	}
	key := pick.Path[len(pick.Path)-1]
	for _, cause := range []string{"capacity_full", "capacity_expired", "cooling", ""} {
		if _, err := sel.NextAllocation(AllocationAdvance{Key: key, Cause: cause}); err == nil {
			t.Fatalf("%q activated a hidden HTTP backup", cause)
		}
	}
	next, err := sel.NextAllocation(AllocationAdvance{Key: key, Cause: "http_rejection"})
	if err != nil {
		t.Fatal(err)
	}
	if got := selectedProvider(t, h.r, capacity.Holder{Session: hash, Route: "nested"}, next); got != "b" {
		t.Fatalf("deduplicated wrapper skipped unsent b: got %s", got)
	}
	_, busy, err := h.r.runtime.Capacity().SelectAcquire(capacity.Holder{Session: "other", Route: "nested"}, capacity.SelectNode{
		Key: "fill-b", Kind: "leaf", Want: &capacity.Want{Provider: "b", Model: "m1", Tokens: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer finishTicket(t, busy)
	var full *capacity.Full
	if _, _, err := h.r.runtime.Capacity().InspectSelect(capacity.Holder{Session: hash, Route: "nested"}, next); !errors.As(err, &full) {
		t.Fatalf("full b did not remain the single target: %v", err)
	}
	rows, err := h.st.ReadAttempts(context.Background(), sel.RequestID)
	if err != nil || len(rows) != 1 || rows[0].Provider != "a" {
		t.Fatalf("dedup/capacity created a send: %+v %v", rows, err)
	}
	healthSel, healthPick := commitPrepared(t, h, h.prepareRequest(t, "nested", strings.Repeat("f6", 32), "user"))
	healthNext, err := healthSel.NextAllocation(AllocationAdvance{Key: healthPick.Path[len(healthPick.Path)-1], Cause: "health_skip"})
	if err != nil {
		t.Fatal(err)
	}
	if got := selectedProvider(t, h.r, capacity.Holder{Session: "health", Route: "nested"}, healthNext); got != "c" {
		t.Fatalf("health skip alone activated the duplicate wrapper's HTTP backup: %s", got)
	}
}

// Exercise the existing Store consumer directly; this does not implement T16's
// ForAttempt or mutate the selection's in-memory send budget.
func assertAllocationGetterAttempt(t *testing.T, h *admissionHarness, sel *RequestSelection, provider string, want *store.AllocationPath) {
	t.Helper()
	path := sel.AllocationPath()
	if !equalAdmissionPath(path, want) || path == nil {
		t.Errorf("getter path = %+v, authoritative result = %+v", path, want)
	}
	record, err := h.st.LoadAllocationRecord(context.Background(), sel.RequestID)
	if err != nil || record == nil {
		t.Fatalf("load record: %+v %v", record, err)
	}
	number := int64(len(record.Attempts) + 1)
	record.Sequence++
	record.Attempts = append(record.Attempts, store.AllocationAttempt{Number: number, Scope: allocationScope, Path: path})
	route, err := h.view.Graph().RouteModel(sel.Route.EndpointID, provider, sel.Route.ModelID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.st.StartAttempt(context.Background(), store.AttemptStart{
		RequestID: sel.RequestID, Number: number, ProviderID: provider, ModelID: route.ModelID,
		UpstreamModel: route.UpstreamModel, ConfigRevision: sel.ViewRevision,
		StartedAtMS: h.now.UnixMilli(), Reason: "initial", Allocation: record,
	}); err != nil {
		t.Fatalf("getter path rejected by StartAttempt: %v", err)
	}
	stored, err := h.st.LoadAllocationRecord(context.Background(), sel.RequestID)
	if err != nil || stored == nil || len(stored.Attempts) != int(number) ||
		stored.Attempts[number-1].Scope != allocationScope || !equalAdmissionPath(stored.Attempts[number-1].Path, want) {
		t.Fatalf("durable attempt lost actual path: %+v %v", stored, err)
	}
	rows, err := h.st.ReadAttempts(context.Background(), sel.RequestID)
	if err != nil || len(rows) != int(number) || rows[number-1].Provider != provider || rows[number-1].Number != number {
		t.Fatalf("attempt rows differ from the path evidence: %+v %v", rows, err)
	}
	if number == 2 && (stored.Attempts[0].Scope != allocationScopeLegacy || stored.Attempts[0].Path != nil) {
		t.Fatalf("entry relabelled the real legacy prefix: %+v", stored.Attempts)
	}
	path.Nodes[0].BindingRevision = 999
	path.Source[0].Index = 31
	if !equalAdmissionPath(sel.AllocationPath(), want) {
		t.Fatal("getter aliases the authoritative source/nodes")
	}
}

func TestAllocationCurrentPathAuthority(t *testing.T) {
	t.Run("initial committed revisions", func(t *testing.T) {
		h := allocationHarnessFromInput(t, allocationReviewInput())
		hash := strings.Repeat("f1", 32)
		sel, _ := commitPrepared(t, h, h.prepareRequest(t, "outside", hash, "user"))
		want := stateBinding(t, h, hash, "outside").Continuation
		if want == nil || want.Nodes[0].BindingRevision != 1 {
			t.Fatalf("initial durable revision = %+v", want)
		}
		assertAllocationGetterAttempt(t, h, sel, "a", want)
	})
	t.Run("valid continuation keeps the recorded day leaf", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("f4", 32)
		h.now = afternoon()
		commitPrepared(t, h, h.prepareRequest(t, "alpha", hash, "user"))
		h.now = evening(5 * time.Second)
		sel, _ := commitPrepared(t, h, h.prepareRequest(t, "alpha", hash, "assistant"))
		if sel.Route.ProviderID != "a" || sel.ActualScope() != allocationScope {
			t.Fatalf("continuation = %+v scope=%s", sel.Route, sel.ActualScope())
		}
		assertAllocationGetterAttempt(t, h, sel, "a", stateBinding(t, h, hash, "alpha").Continuation)
	})
	t.Run("entry result is not the old confirmed path", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		hash := strings.Repeat("f5", 32)
		sel, _ := commitPrepared(t, h, h.prepareRequest(t, "slotep", hash, "user"))
		confirmed := sel.AllocationFacts().Snapshot().Path
		entry, err := h.r.PrepareAllocationEntry(context.Background(), sel)
		if err != nil {
			t.Fatal(err)
		}
		proposal := allocationEntryPick(t, entry, []string{"slot", "inner"}, "b")
		if _, _, err := h.r.CommitAllocation(context.Background(), entry, proposal); err != nil {
			t.Fatal(err)
		}
		if !equalAdmissionPath(sel.AllocationFacts().Snapshot().Path, confirmed) {
			t.Fatal("entry replaced the confirmed facts with a proposal")
		}
		if entry.actualPath == nil || len(entry.actualPath.Nodes) != 2 || entry.actualPath.Nodes[1].BindingRevision != 1 {
			t.Fatalf("entry authority = %+v", entry.actualPath)
		}
		assertAllocationGetterAttempt(t, h, sel, "b", entry.actualPath)
	})
	t.Run("same provider at another occurrence is not the committed cursor", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		sel, _ := commitPrepared(t, h, h.prepareRequest(t, "slotep", strings.Repeat("f7", 32), "user"))
		confirmed := sel.AllocationPath()
		entry, err := h.r.PrepareAllocationEntry(context.Background(), sel)
		if err != nil {
			t.Fatal(err)
		}
		inner := allocationNodeForGroup(t, entry.tree.Items, "inner")
		sel.allocation.mu.Lock()
		node, _, ok := sel.allocation.entryNodeLocked(sel.allocation.paths[inner.Key])
		sel.allocation.mu.Unlock()
		if !ok {
			t.Fatal("inner entry unavailable")
		}
		pick, _, err := h.r.runtime.Capacity().InspectSelect(admissionHolder(entry), node)
		if err != nil || pick.Want.Provider != "a" {
			t.Fatalf("inner entry = %+v %v, want the second occurrence of a", pick, err)
		}
		// The real selector's different source must not borrow even a same-A
		// Start result while that new occurrence is still uncommitted.
		pending := &RequestSelection{allocation: newAllocationRun(entry.tree, entry.bindings, entry.epochs, entry.publicModel, entry.tokens, confirmed, pick.Path)}
		if pending.ActualScope() != allocationScope || pending.AllocationPath() != nil {
			t.Fatalf("same provider borrowed the old occurrence's path: %+v", pending.AllocationPath())
		}
		if _, _, err := h.r.CommitAllocation(context.Background(), entry, pick); err != nil {
			t.Fatal(err)
		}
		if equalAdmissionPath(entry.actualPath, confirmed) || !equalAdmissionPath(sel.AllocationFacts().Snapshot().Path, confirmed) {
			t.Fatal("entry failed to separate the new actual source and old confirmed source")
		}
		assertAllocationGetterAttempt(t, h, sel, "a", entry.actualPath)
	})
}
