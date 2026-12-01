package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

// instanceInput is a v7 ordered route for the session tests: a has two real
// models plus a local alias of the first wire model, b is a second provider,
// d is too small for the fixture request and e declares no tool support.
func instanceInput(route []routepolicy.Card, attempts int) configured.GraphInput {
	in := configured.GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788"}
	spec := func(contextLimit, outputLimit int64, tools bool) *configured.InstanceSpec {
		return &configured.InstanceSpec{Limit: configured.Limit{Context: contextLimit, Output: outputLimit}, Tools: tools}
	}
	model := func(wire string, contextLimit, outputLimit int64, tools bool) configured.ModelSpec {
		return configured.ModelSpec{WireModel: wire, Limit: configured.Limit{Context: contextLimit, Output: outputLimit}, Spec: spec(contextLimit, outputLimit, tools)}
	}
	in.Providers = []configured.ProviderSpec{
		{ID: "a", Name: "a", API: "openai-compatible", BaseURL: "https://a.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "A_KEY"}, Models: map[string]configured.ModelSpec{
			"m1": model("a-one", 8192, 4096, true),
			"m2": model("a-two", 8192, 4096, true),
			"m4": model("a-one", 8192, 4096, true),
		}},
		{ID: "b", Name: "b", API: "openai-compatible", BaseURL: "https://b.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "B_KEY"}, Models: map[string]configured.ModelSpec{
			"m1": model("b-one", 8192, 4096, true),
		}},
		{ID: "d", Name: "d", API: "openai-compatible", BaseURL: "https://d.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "D_KEY"}, Models: map[string]configured.ModelSpec{
			"m3": model("d-three", 1000, 1000, true),
		}},
		{ID: "e", Name: "e", API: "openai-compatible", BaseURL: "https://e.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "E_KEY"}, Models: map[string]configured.ModelSpec{
			"m1": model("e-one", 8192, 4096, false),
		}},
	}
	in.Endpoints = []configured.EndpointSpec{{ID: "route", SpecMode: routepolicy.SpecModeMin, Route: route, Attempts: attempts}}
	return in
}

func instanceRouter(t testing.TB, in configured.GraphInput) *Router {
	t.Helper()
	st, _ := hotStore(t)
	return hotNew(t, NewRuntime(capacityView(t, in, strings.Repeat("f", 64))), st)
}

func instanceTarget(provider, model string) configured.Upstream {
	return configured.Upstream{Provider: provider, Model: model}
}

func routeOrder(route []configured.Upstream) []string {
	out := make([]string, len(route))
	for i, target := range route {
		out[i] = target.Provider + "/" + target.Model
	}
	return out
}

func TestInstanceAdmissionKeepsSavedOrderAndDedupesAliases(t *testing.T) {
	in := instanceInput([]routepolicy.Card{
		{Provider: "a", Model: "m1"},
		{Provider: "a", Model: "m4"}, // local alias of a-one
		{Provider: "a", Model: "m2"},
		{Provider: "d", Model: "m3"}, // too small for the fixture request
		{Provider: "b", Model: "m1"},
	}, 4)
	r := instanceRouter(t, in)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "a" || sel.Route.ModelID != "m1" || sel.Decision != "new_session" {
		t.Fatalf("start=%+v decision=%s", sel.Route, sel.Decision)
	}
	want := []string{"a/m1", "a/m2", "b/m1"}
	if got := routeOrder(sel.FailoverTargets()); !reflectDeepEqual(got, want) {
		t.Fatalf("candidates %v, want %v", got, want)
	}
	budget, ok := sel.RequestBudget()
	if !ok || budget.Output != 1000 {
		t.Fatalf("budget=%+v present=%v", budget, ok)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(sel.Body, &body); err != nil {
		t.Fatal(err)
	}
	if string(body["max_tokens"]) != "1000" {
		t.Fatalf("admitted body budget = %s", body["max_tokens"])
	}

	first, _, err := r.BeginTargetAttempt(context.Background(), sel, instanceTarget("a", "m1"), nil)
	if err != nil || first.Number != 1 || first.Route.ModelID != "m1" {
		t.Fatalf("first attempt %+v err=%v", first, err)
	}
	first.End()
	// The same provider's second real model is a distinct attempt target.
	second, _, err := r.BeginTargetAttempt(context.Background(), sel, instanceTarget("a", "m2"), nil)
	if err != nil || second.Number != 2 || second.Route.ModelID != "m2" || second.Route.UpstreamModel != "a-two" {
		t.Fatalf("same-provider model attempt %+v err=%v", second, err)
	}
	second.End()
	if _, _, err := r.BeginTargetAttempt(context.Background(), sel, instanceTarget("a", "m1"), nil); err == nil {
		t.Fatal("duplicate instance send was allowed")
	}
	third, _, err := r.BeginTargetAttempt(context.Background(), sel, instanceTarget("b", "m1"), nil)
	if err != nil || third.Number != 3 {
		t.Fatalf("third attempt %+v err=%v", third, err)
	}
	third.End()
	rows, err := r.store.ReadAttempts(context.Background(), sel.RequestID)
	if err != nil || len(rows) != 3 || rows[0].Provider != "a" || rows[1].Model != "m2" || rows[2].Provider != "b" {
		t.Fatalf("attempt rows %+v err=%v", rows, err)
	}
}

func TestInstanceFreezeDoesNotRetainEveryRewrittenBody(t *testing.T) {
	const candidates, promptBytes = 16, 1 << 20
	in := instanceInput(nil, 4)
	for i := range candidates {
		id := fmt.Sprintf("wide-%02d", i)
		limit := configured.Limit{Context: 400_000, Output: 100}
		in.Providers[0].Models[id] = configured.ModelSpec{WireModel: id, Limit: limit, Spec: &configured.InstanceSpec{Limit: limit}}
		in.Endpoints[0].Route = append(in.Endpoints[0].Route, routepolicy.Card{Provider: "a", Model: id})
	}
	graph, err := configured.CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := graph.Plan("route", hotTime)
	if err != nil {
		t.Fatal(err)
	}
	request := hotRaw(t, `{"model":"router","messages":[{"role":"user","content":"`+strings.Repeat("x", promptBytes)+`"}]}`)
	previous := debug.SetGCPercent(10)
	defer debug.SetGCPercent(previous)
	runtime.GC()
	samples := []metrics.Sample{{Name: "/gc/heap/live:bytes"}, {Name: "/gc/cycles/total:gc-cycles"}}
	metrics.Read(samples)
	before, cycles := samples[0].Value.Uint64(), samples[1].Value.Uint64()

	frozen, first, err := freezeInstanceAttempts(request, "route", plan, graph, gateway.RequestBudget{Output: 100}, 4, nil)
	metrics.Read(samples) // Last collection during evaluation, not after discarded bodies become unreachable.
	if err != nil {
		t.Fatal(err)
	}
	if len(frozen.targets) != candidates || first.ModelID != "wide-00" || !strings.Contains(string(frozen.initialSelected.Body), `"model":"wide-00"`) {
		t.Fatalf("lost the first rewritten body or froze the wrong targets: %v", frozen.targets)
	}
	if samples[1].Value.Uint64() <= cycles {
		t.Fatal("no GC sampled during candidate evaluation")
	}
	// Allow generous room for the original, winner and one candidate's JSON
	// scratch space, but not 16 simultaneously retained rewrites.
	if live := samples[0].Value.Uint64(); live > before+12*promptBytes {
		t.Fatalf("candidate evaluation retained %d extra live bytes, want at most %d", live-before, 12*promptBytes)
	}
}

func TestInstanceAdmissionFiltersCapacityWithoutSpendingAttempts(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "d", Model: "m3"}, {Provider: "a", Model: "m1"}}, 2)
	r := instanceRouter(t, in)
	reads := 0
	r.resolve = func(context.Context, credentials.Ref) (string, error) { reads++; return "synthetic-key", nil }
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "a" || len(sel.FailoverTargets()) != 1 {
		t.Fatalf("small first member was not skipped: %+v", sel.FailoverTargets())
	}
	if rows, _ := r.store.ReadAttempts(context.Background(), sel.RequestID); len(rows) != 0 {
		t.Fatalf("capacity skip wrote attempts: %+v", rows)
	}
	if reads != 1 {
		t.Fatalf("credential reads=%d, want only the start point", reads)
	}
}

func TestInstanceAdmissionFreezesClientBudgetOnce(t *testing.T) {
	request := hotRaw(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"max_tokens":2000}`)
	in := instanceInput([]routepolicy.Card{{Provider: "d", Model: "m3"}, {Provider: "a", Model: "m1"}}, 2)
	r := instanceRouter(t, in)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), request, hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	budget, ok := sel.RequestBudget()
	if !ok || budget.Output != 2000 {
		t.Fatalf("client budget was not frozen: %+v", budget)
	}
	if got := routeOrder(sel.FailoverTargets()); !reflectDeepEqual(got, []string{"a/m1"}) {
		t.Fatalf("a member below the client budget was kept: %v", got)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(sel.Body, &body); err != nil {
		t.Fatal(err)
	}
	if string(body["max_tokens"]) != "2000" {
		t.Fatalf("admitted body budget = %s", body["max_tokens"])
	}
}

func TestInstanceAdmissionOutputBlockedMemberFailsBeforeCredentialIO(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "d", Model: "m3"}}, 2)
	r := instanceRouter(t, in)
	reads := 0
	r.resolve = func(context.Context, credentials.Ref) (string, error) { reads++; return "synthetic-key", nil }
	// The client output budget exceeds the only member's output cap, which is
	// a hard mismatch rather than a context estimate.
	request := hotRaw(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"max_tokens":2000}`)
	_, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), request, hotTime)
	var failure *gateway.Error
	if !errors.As(err, &failure) || failure.Code != gateway.CodeInvalidRequest || !strings.Contains(failure.SafeReason(), "output limit") {
		t.Fatalf("output-blocked member error = %v", err)
	}
	if reads != 0 {
		t.Fatalf("credential reads=%d, want none", reads)
	}
}

func TestInstanceFixedTargetOutputBlockedDoesNotFallBack(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "d", Model: "m3"}, {Provider: "a", Model: "m1"}}, 2)
	r := instanceRouter(t, in)
	request := hotRaw(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"max_tokens":2000}`)
	sel, _, err := r.BeginFixedEntry(context.Background(), "route", strings.Repeat("a", 64), request, hotTime, "d", "m3", r.runtime.Load().Revision())
	var failure *gateway.Error
	if sel != nil || !errors.As(err, &failure) || failure.Code != gateway.CodeInvalidRequest || !strings.Contains(failure.SafeReason(), "output limit") {
		t.Fatalf("fixed output-blocked member error = %v", err)
	}
}

func TestInstanceRebuiltAttemptRefusesExcessOutput(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "d", Model: "m3"}}, 2)
	r := instanceRouter(t, in)
	ctx := context.Background()
	request := hotRaw(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"max_tokens":2000}`)
	sel, _, err := r.Begin(ctx, "route", strings.Repeat("a", 64), request, hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	// Exercise the send-time guard independently of admission's output filter.
	target := instanceTarget("d", "m3")
	sel.failover.targets = append(sel.failover.targets, target)
	lease, _, err := r.BeginTargetAttempt(ctx, sel, target, nil)
	var failure *gateway.Error
	if lease != nil || !errors.As(err, &failure) || failure.Code != gateway.CodeInvalidRequest || !strings.Contains(failure.SafeReason(), "output limit") {
		t.Fatalf("rebuilt output-blocked attempt error = %v", err)
	}
	if rows, err := r.store.ReadAttempts(ctx, sel.RequestID); err != nil || len(rows) != 0 {
		t.Fatalf("attempts=%+v err=%v", rows, err)
	}
}

// A lone candidate that the decoded estimate calls too small is still sent:
// only the upstream's real refusal may reject it.
func TestInstanceAdmissionSendsLoneEstimatedSmallMember(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "d", Model: "m3"}}, 2)
	r := instanceRouter(t, in)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "d" || sel.Route.ModelID != "m3" {
		t.Fatalf("lone small member was not admitted: %+v", sel.Route)
	}
	if got := routeOrder(sel.FailoverTargets()); !reflectDeepEqual(got, []string{"d/m3"}) {
		t.Fatalf("candidates %v", got)
	}
	route, err := r.graph().RouteInstance("route", "d", "m3")
	if err != nil {
		t.Fatal(err)
	}
	budget, ok := sel.RequestBudget()
	if !ok {
		t.Fatal("admitted selection has no frozen budget")
	}
	evaluation, err := gateway.EvaluateCandidate(hotRequest(t, "user"), route, budget)
	if err != nil {
		t.Fatal(err)
	}
	if evaluation.Fit.Mismatch != gateway.MismatchContextEstimate {
		t.Fatalf("fixture no longer estimates the lone member as small: %+v", evaluation.Fit)
	}
}

// When every eligible candidate is estimated too small, none is discarded and
// the saved order survives, so the original first candidate still starts.
func TestInstanceAdmissionAllEstimatedSmallKeepsSavedOrder(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "d", Model: "m3"}, {Provider: "b", Model: "m1"}}, 2)
	in.Providers[1].Models["m1"] = configured.ModelSpec{
		WireModel: "b-one",
		Limit:     configured.Limit{Context: 1000, Output: 1000},
		Spec:      &configured.InstanceSpec{Limit: configured.Limit{Context: 1000, Output: 1000}, Tools: true},
	}
	r := instanceRouter(t, in)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "d" || sel.Route.ModelID != "m3" {
		t.Fatalf("all-small admission changed the start: %+v", sel.Route)
	}
	if got := routeOrder(sel.FailoverTargets()); !reflectDeepEqual(got, []string{"d/m3", "b/m1"}) {
		t.Fatalf("all-small candidates %v", got)
	}
	// The frozen small target must still pass the later per-attempt authority
	// check; a context estimate never becomes a hard refusal there.
	lease, _, err := r.BeginTargetAttempt(context.Background(), sel, instanceTarget("d", "m3"), nil)
	if err != nil {
		t.Fatalf("frozen small target was refused: %v", err)
	}
	lease.End()
}

// A continuation whose decoded content is estimated over its frozen target is
// still bound to that exact target. A managed/fixed target has no alternative,
// and the estimate may never replace it with another candidate.
func TestInstanceContinuationKeepsEstimatedSmallFixedTarget(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "d", Model: "m3"}, {Provider: "a", Model: "m1"}}, 2)
	r := instanceRouter(t, in)
	// The last role is a tool result, so this is a continuation turn.
	request := hotRaw(t, `{"model":"router","max_tokens":1000,"messages":[
		{"role":"user","content":"x"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_1","content":"`+strings.Repeat("中", 500)+`"}]}`)
	if request.TurnKind != "continuation" {
		t.Fatalf("fixture turn kind = %q", request.TurnKind)
	}
	sel, _, err := r.BeginFixedEntry(context.Background(), "route", strings.Repeat("a", 64), request, hotTime, "d", "m3", r.runtime.Load().Revision())
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "d" || sel.Route.ModelID != "m3" {
		t.Fatalf("continuation target was replaced: %+v", sel.Route)
	}
	if got := routeOrder(sel.FailoverTargets()); !reflectDeepEqual(got, []string{"d/m3"}) {
		t.Fatalf("continuation candidates %v", got)
	}
	route, err := r.graph().RouteInstance("route", "d", "m3")
	if err != nil {
		t.Fatal(err)
	}
	budget, ok := sel.RequestBudget()
	if !ok {
		t.Fatal("admitted continuation has no frozen budget")
	}
	evaluation, err := gateway.EvaluateCandidate(request, route, budget)
	if err != nil {
		t.Fatal(err)
	}
	if evaluation.Fit.Mismatch != gateway.MismatchContextEstimate {
		t.Fatalf("fixture no longer estimates the fixed target as small: %+v", evaluation.Fit)
	}
	lease, _, err := r.BeginTargetAttempt(context.Background(), sel, instanceTarget("d", "m3"), nil)
	if err != nil {
		t.Fatalf("frozen continuation target was refused: %v", err)
	}
	lease.End()
}

func TestInstanceAdmissionRequiresDeclaredToolCapability(t *testing.T) {
	request := hotRaw(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}]}`)
	in := instanceInput([]routepolicy.Card{{Provider: "e", Model: "m1"}, {Provider: "a", Model: "m1"}}, 2)
	r := instanceRouter(t, in)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), request, hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if got := routeOrder(sel.FailoverTargets()); !reflectDeepEqual(got, []string{"a/m1"}) {
		t.Fatalf("tool-incapable member was kept: %v", got)
	}

	only := instanceRouter(t, instanceInput([]routepolicy.Card{{Provider: "e", Model: "m1"}}, 2))
	reads := 0
	only.resolve = func(context.Context, credentials.Ref) (string, error) { reads++; return "synthetic-key", nil }
	_, _, err = only.Begin(context.Background(), "route", strings.Repeat("a", 64), request, hotTime)
	var failure *gateway.Error
	if !errors.As(err, &failure) || failure.Code != gateway.CodeUnsupportedFeature {
		t.Fatalf("unsupported tools error = %v", err)
	}
	if reads != 0 {
		t.Fatalf("credential reads=%d, want none", reads)
	}
}

func TestInstanceContinuationHotAndLegacyPinDoNotReorder(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, 2)
	r := instanceRouter(t, in)
	hash := strings.Repeat("a", 64)
	if err := r.store.PutRoutePin(context.Background(), store.RoutePin{EndpointID: "route", ProviderID: "b", PinnedAtMS: hotTime.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if err := r.RestorePins(context.Background(), hotTime); err != nil {
		t.Fatal(err)
	}
	first, _, err := r.Begin(context.Background(), "route", hash, hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	r.RecordAnswered(first, "b", hotTime.Add(-time.Second))
	r.End(first, hotTime, nil, false)
	next, _, err := r.Begin(context.Background(), "route", hash, hotRequest(t, "assistant"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(next, hotTime, nil, false)
	if next.Route.ProviderID != "a" || next.Route.ModelID != "m1" {
		t.Fatalf("continuation/hot/pin reordered the instance route: %+v", next.Route)
	}
	if next.Decision != "new_session" || next.HotProvider() != "" {
		t.Fatalf("decision=%s hot=%q", next.Decision, next.HotProvider())
	}
	if pin, pinned := loadCellPin(next.cell); pinned {
		t.Fatalf("legacy pin entered an instance cell: %+v", pin)
	}
	if pins, err := r.store.LoadRoutePins(context.Background()); err != nil || len(pins) != 1 {
		t.Fatalf("legacy pin row was changed: %+v err=%v", pins, err)
	}
}

func TestInstancePinIsRejectedWithoutWritesOrCredentialIO(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "a", Model: "m1"}}, 2)
	r := instanceRouter(t, in)
	reads := 0
	r.resolve = func(context.Context, credentials.Ref) (string, error) { reads++; return "synthetic-key", nil }
	_, err := r.Pin(context.Background(), "route", "a", "")
	hotCode(t, err, CodePinUnsupported)
	if reads != 0 {
		t.Fatalf("pin rejection resolved a credential %d times", reads)
	}
	if pins, err := r.store.LoadRoutePins(context.Background()); err != nil || len(pins) != 0 {
		t.Fatalf("pin rejection wrote a row: %+v err=%v", pins, err)
	}

	// An explicit unpin may clear a converted legacy row, but it never
	// reconciles or invents a durable selection.
	if err := r.store.PutRoutePin(context.Background(), store.RoutePin{EndpointID: "route", ProviderID: "a", PinnedAtMS: hotTime.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if err := r.RestorePins(context.Background(), hotTime); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Unpin(context.Background(), "route"); err != nil {
		t.Fatal(err)
	}
	if pins, err := r.store.LoadRoutePins(context.Background()); err != nil || len(pins) != 0 {
		t.Fatalf("explicit unpin did not remove the legacy row: %+v err=%v", pins, err)
	}
	if _, ok := r.CurrentSelection("route"); ok {
		t.Fatal("unpin invented a durable selection")
	}
}

func TestInstancePrimaryIsObservationOnly(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, 2)
	r := instanceRouter(t, in)
	cell := r.selections["route"]
	if cell == nil {
		t.Fatal("instance cell missing")
	}
	// A stale legacy coordination record must neither block nor redirect the
	// ordered instance admission.
	r.storePrimaryRecord(cell, primaryRecord{configRevision: "stale", model: "m1", desired: "b", state: "error", errorCode: "no_available_provider", evaluatedAt: hotTime, checkedAt: hotTime, recordedAt: hotTime})
	reads := 0
	r.resolve = func(context.Context, credentials.Ref) (string, error) { reads++; return "synthetic-key", nil }
	if err := r.EnsurePrimary(context.Background(), "route"); err != nil {
		t.Fatal(err)
	}
	if reads != 0 {
		t.Fatal("instance primary coordination resolved a credential")
	}
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "a" || sel.Decision != "new_session" {
		t.Fatalf("stale primary redirected admission: %+v", sel.Route)
	}
}

func TestInstanceFrozenOrderSurvivesPublication(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "a", Model: "m2"}, {Provider: "b", Model: "m1"}}, 3)
	r := instanceRouter(t, in)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	before := routeOrder(sel.FailoverTargets())
	// A later publication reorders the route and removes the admitted start
	// member. The already-admitted order is frozen; a removed member is revoked
	// at its next authority check.
	next := instanceInput([]routepolicy.Card{{Provider: "b", Model: "m1"}, {Provider: "a", Model: "m2"}}, 3)
	r.runtime.publishCandidate(capacityView(t, next, strings.Repeat("e", 64)))
	if got := routeOrder(sel.FailoverTargets()); !reflectDeepEqual(got, before) {
		t.Fatalf("publication rewrote frozen order: %v -> %v", before, got)
	}
	if _, _, err := r.BeginTargetAttempt(context.Background(), sel, instanceTarget("a", "m1"), nil); err == nil {
		t.Fatal("removed instance was not revoked")
	}
	lease, _, err := r.BeginTargetAttempt(context.Background(), sel, instanceTarget("a", "m2"), nil)
	if err != nil {
		t.Fatalf("surviving instance was blocked by a reorder: %v", err)
	}
	lease.End()
	r.End(sel, hotTime, nil, true)
}

func TestInstanceFinalizeRecordsVerifiedModel(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "a", Model: "m2"}}, 2)
	r := instanceRouter(t, in)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	first, _, err := r.BeginTargetAttempt(context.Background(), sel, instanceTarget("a", "m1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	first.End()
	second, _, err := r.BeginTargetAttempt(context.Background(), sel, instanceTarget("a", "m2"), nil)
	if err != nil {
		t.Fatal(err)
	}
	second.End()
	finished := hotTime.UnixMilli()
	if err := r.FinishAttempt(context.Background(), store.AttemptOutcome{RequestID: sel.RequestID, Number: second.Number, FinishedAtMS: finished, Status: "completed", CommitState: "yes"}); err != nil {
		t.Fatal(err)
	}
	provider, upstream := "a", "a-two"
	f := store.FailoverFinalization{
		Completion:        store.Completion{RequestID: sel.RequestID, FinishedAtMS: &finished, Status: "completed", CommitState: "yes"},
		FinalAttempt:      &store.AttemptOutcome{RequestID: sel.RequestID, Number: second.Number, FinishedAtMS: finished, Status: "completed", CommitState: "yes"},
		EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used",
	}
	job, err := r.PrepareFinalizeFailover(sel, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	if job.target == nil || job.target.route.ProviderID != "a" || job.target.route.ModelID != "m2" {
		t.Fatalf("final target %+v", job.target)
	}
	if err := r.RetryFinalizeFailover(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if err := r.RetryFinalizeFailover(context.Background(), job); err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}
	binding, err := r.store.LoadTurnBinding(context.Background(), sel.SessionHMAC, "route")
	if err != nil || binding.ProviderID != "a" || binding.ModelID != "m2" {
		t.Fatalf("binding %+v err=%v", binding, err)
	}
	r.End(sel, hotTime, nil, false)
	observations := r.Observations()
	if len(observations) != 1 || observations[0].ProviderID != "a" || observations[0].ResultModel != "m2" {
		t.Fatalf("runtime observation %+v", observations)
	}
}

func TestInstanceAttemptLimitStillBoundsRealSends(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "a", Model: "m2"}, {Provider: "b", Model: "m1"}}, 1)
	r := instanceRouter(t, in)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, true)
	lease, _, err := r.BeginTargetAttempt(context.Background(), sel, instanceTarget("a", "m1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	lease.End()
	if _, _, err := r.BeginTargetAttempt(context.Background(), sel, instanceTarget("a", "m2"), nil); err == nil {
		t.Fatal("attempt limit did not bound the instance path")
	}
}

func TestInstanceWaitCapacityUsesModelScope(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "a", Model: "m2"}}, 2)
	in.Providers[0].Models["m2"] = configured.ModelSpec{
		WireModel: "a-two",
		Limit:     configured.Limit{Context: 8192, Output: 4096},
		Spec:      &configured.InstanceSpec{Limit: configured.Limit{Context: 8192, Output: 4096}, Tools: true},
		Capacity:  capacity.Limits{Concurrency: 1},
	}
	clock := &stallClock{at: hotTime}
	st, _ := hotStore(t)
	runtime := NewRuntime(capacityView(t, in, strings.Repeat("f", 64)))
	r, err := NewRouter(RouterDeps{Runtime: runtime, Store: st, Now: clock.now, AfterFunc: clock.after})
	if err != nil {
		t.Fatal(err)
	}
	route, err := r.graph().RouteInstance("route", "a", "m2")
	if err != nil {
		t.Fatal(err)
	}
	holder := capacitySelection("holder", route)
	held, err := r.AcquireCapacity(holder, route)
	if err != nil || held == nil {
		t.Fatalf("model ticket %v %v", held, err)
	}
	other := capacitySelection("other", route)
	if _, err := r.AcquireCapacity(other, route); err == nil {
		t.Fatal("the model-scope ticket was not shared across requests")
	}
	// A different model of the same provider is a different scope.
	m1, err := r.graph().RouteInstance("route", "a", "m1")
	if err != nil {
		t.Fatal(err)
	}
	otherModel := capacitySelection("other-model", m1)
	if ticket, err := r.AcquireCapacity(otherModel, m1); err != nil {
		t.Fatalf("same-provider other model was scoped together: %v %v", ticket, err)
	} else {
		ticket.Finish(capacity.Finish{})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type waitResult struct {
		target configured.Upstream
		ticket *capacity.Ticket
		err    error
	}
	got := make(chan waitResult, 1)
	go func() {
		target, ticket, err := r.WaitTargetCapacity(ctx, capacitySelection("wait", route), []configured.Upstream{instanceTarget("a", "m2")}, clock.now().Add(10*time.Second))
		got <- waitResult{target: target, ticket: ticket, err: err}
	}()
	waitForTimers(t, clock, 1)
	held.Finish(capacity.Finish{})
	result := <-got
	if result.err != nil || result.ticket == nil || result.target.Provider != "a" || result.target.Model != "m2" {
		t.Fatalf("wait grant %+v err=%v", result.target, result.err)
	}
	result.ticket.Finish(capacity.Finish{})
	waitForTimers(t, clock, 0)
}
