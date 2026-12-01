package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

// benchFreezeFixture builds one instance endpoint with n real candidates and a
// roughly 400 KiB chat body. sameModel gives every candidate the same wire
// identity and overlays (several accounts of one provider); otherwise every
// candidate has a distinct upstream model.
func benchFreezeFixture(tb testing.TB, n int, sameModel bool) (*configured.Graph, routepolicy.Plan, gateway.ValidatedRequest) {
	tb.Helper()
	providers := make([]configured.ProviderSpec, 0, n)
	var groups []routepolicy.Group
	var route []routepolicy.Card
	base := "https://shared.example.invalid/v1"
	for i := 0; i < n; i++ {
		wire := "shared-wire"
		if !sameModel {
			wire = fmt.Sprintf("wire-%02d", i)
			base = fmt.Sprintf("https://account-%02d.example.invalid/v1", i)
		}
		id := fmt.Sprintf("account-%02d", i)
		providers = append(providers, reuseSessionProvider(id, "openai-compatible", base, fmt.Sprintf("BENCH_KEY_%02d", i), map[string]configured.ModelSpec{
			"m1": reuseSessionModel(wire, 8192, true, true),
		}))
		member := routepolicy.Card{Provider: id, Model: "m1"}
		groupIdx := i / routepolicy.MaxMembers
		if groupIdx == len(groups) {
			groups = append(groups, routepolicy.Group{
				ID: fmt.Sprintf("group-%02d", groupIdx), Name: fmt.Sprintf("Group %02d", groupIdx),
				Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMin,
			})
			route = append(route, routepolicy.Card{Group: groups[groupIdx].ID})
		}
		groups[groupIdx].Members = append(groups[groupIdx].Members, member)
	}
	in := configured.GraphInput{
		DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Providers: providers,
		Policy:    routepolicy.Policy{Groups: groups},
		Endpoints: []configured.EndpointSpec{{ID: "route", SpecMode: routepolicy.SpecModeMin, Route: route, Attempts: 4}},
	}
	graph, err := configured.CompileGraph(in)
	if err != nil {
		tb.Fatalf("CompileGraph: %v", err)
	}
	plan, err := graph.Plan("route", hotTime)
	if err != nil {
		tb.Fatalf("Plan: %v", err)
	}
	order, err := graph.ResolveInstanceOrder("route", plan.Items)
	if err != nil {
		tb.Fatalf("ResolveInstanceOrder: %v", err)
	}
	if len(plan.Items) != n || len(order) != n {
		tb.Fatalf("candidate fixture has plan=%d order=%d, want %d", len(plan.Items), len(order), n)
	}
	raw := `{"model":"router","messages":[{"role":"user","content":"` + strings.Repeat("x", 400<<10) + `"}],"max_tokens":1024}`
	req, err := gateway.ValidateRequest([]byte(raw))
	if err != nil {
		tb.Fatalf("ValidateRequest: %v", err)
	}
	return graph, plan, req
}

func BenchmarkFreezeInstanceAttemptsCandidateEvaluation(b *testing.B) {
	for _, n := range []int{1, 8, 32} {
		for _, sameModel := range []bool{true, false} {
			caseName := "distinct"
			if sameModel {
				caseName = "same"
			}
			graph, plan, request := benchFreezeFixture(b, n, sameModel)
			for _, impl := range []struct {
				name   string
				freeze func(gateway.ValidatedRequest, string, routepolicy.Plan, *configured.Graph, gateway.RequestBudget, int, *Router) (*failoverRequest, configured.Route, error)
			}{
				{"legacy", legacyFreezeInstanceAttempts},
				{"reuse", freezeInstanceAttempts},
			} {
				name := fmt.Sprintf("%s/%s/%d", impl.name, caseName, n)
				b.Run(name, func(b *testing.B) {
					b.ReportAllocs()
					b.SetBytes(int64(len(request.Body)))
					var sink int
					for i := 0; i < b.N; i++ {
						frozen, _, err := impl.freeze(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, nil)
						if err != nil {
							b.Fatalf("freeze: %v", err)
						}
						sink += len(frozen.targets)
					}
					sink++
				})
			}
		}
	}
}

// BenchmarkFreezeInstanceAttemptsCandidateEvaluationPaired runs the untouched
// reference and the reused path in the same timed iteration, so ns and
// allocation samples share the same heap and CPU state. Allocations are the
// sum of both implementations; run the separate benchmarks above for per-path
// B/op.
func BenchmarkFreezeInstanceAttemptsCandidateEvaluationPaired(b *testing.B) {
	for _, n := range []int{1, 8, 32} {
		for _, sameModel := range []bool{true, false} {
			caseName := "distinct"
			if sameModel {
				caseName = "same"
			}
			graph, plan, request := benchFreezeFixture(b, n, sameModel)
			b.Run(fmt.Sprintf("paired/%s/%d", caseName, n), func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(request.Body)))
				var sink int
				for i := 0; i < b.N; i++ {
					legacy, _, err := legacyFreezeInstanceAttempts(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, nil)
					if err != nil {
						b.Fatalf("legacy freeze: %v", err)
					}
					reused, _, err := freezeInstanceAttempts(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, nil)
					if err != nil {
						b.Fatalf("reuse freeze: %v", err)
					}
					if len(legacy.targets) != len(reused.targets) || len(legacy.targets) != n {
						b.Fatalf("candidate count legacy=%d reused=%d want %d", len(legacy.targets), len(reused.targets), n)
					}
					sink += len(reused.targets)
				}
			})
		}
	}
}

// BenchmarkFreezeInstanceAttemptsProduction19Of10 measures one admission for
// the production shape: a 1 MiB body, 19 candidates and 10 distinct rewrite
// groups interleaved so identical groups are not adjacent. The legacy function
// is the untouched complete path; the reuse case is the request-level analysis.
func BenchmarkFreezeInstanceAttemptsProduction19Of10(b *testing.B) {
	for _, impl := range []struct {
		name   string
		freeze func(gateway.ValidatedRequest, string, routepolicy.Plan, *configured.Graph, gateway.RequestBudget, int, *Router) (*failoverRequest, configured.Route, error)
	}{
		{"main", mainFreezeInstanceAttempts},
		{"analysis", freezeInstanceAttempts},
	} {
		graph, plan, request := fastAdmissionFixture(b, fastProductionGroups, 1<<20)
		b.Run(impl.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(request.Body)))
			var sink int
			for i := 0; i < b.N; i++ {
				frozen, _, err := impl.freeze(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, nil)
				if err != nil {
					b.Fatalf("freeze: %v", err)
				}
				sink += len(frozen.targets)
			}
			sink++
		})
	}
}

// BenchmarkSendCallbackFirstAndFailover measures only the two durable sends
// after an admission. Its setup is excluded from the timer. The prepare callback
// is the real Mistral-aware request preparation, so the benchmark also reports
// what send preparation costs apart from the admission gate.
func BenchmarkSendCallbackFirstAndFailover(b *testing.B) {
	for _, impl := range []struct {
		name   string
		freeze func(gateway.ValidatedRequest, string, routepolicy.Plan, *configured.Graph, gateway.RequestBudget, int, *Router) (*failoverRequest, configured.Route, error)
	}{
		{"main", mainFreezeInstanceAttempts},
		{"analysis", freezeInstanceAttempts},
	} {
		b.Run(impl.name, func(b *testing.B) {
			graph, plan, request := fastAdmissionFixture(b, fastProductionGroups, 1<<20)
			view, err := configured.NewView(graph, nil, strings.Repeat("e", 64))
			if err != nil {
				b.Fatal(err)
			}
			runtime := NewRuntime(view)
			st, _ := hotStore(b)
			r := hotNew(b, runtime, st)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				id := fmt.Sprintf("%032x", i+1)
				hash := strings.Repeat("a", 64)
				if err := st.StartTurn(context.Background(), store.TurnStartInput{
					RequestID: id, Binding: store.TurnBinding{SessionHash: hash, EndpointID: "route", ProviderID: "account-00", ModelID: "m1", CreatedAtMS: hotTime.UnixMilli(), LastActivityAtMS: hotTime.UnixMilli()},
					UpstreamModel: "wire-00", ConfigRevision: view.Revision(), TurnKind: "new_turn", Decision: "new_session",
					SelectionGeneration: 1, StartedAtMS: hotTime.UnixMilli(),
				}); err != nil {
					b.Fatalf("StartTurn: %v", err)
				}
				frozen, route, err := impl.freeze(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, r)
				if err != nil {
					b.Fatalf("freeze: %v", err)
				}
				cell := r.selections[route.EndpointID]
				if cell == nil {
					cell = &selectionCell{}
					r.selections[route.EndpointID] = cell
				}
				frozen.initialKey = "synthetic-key"
				sel := &RequestSelection{
					SessionHMAC: hash, RequestID: id, Route: route, failover: frozen,
					frozenView: view, Body: frozen.initialSelected.Body, ThinkingRequirement: frozen.initialSelected.Thinking,
					completed: new(atomic.Bool), state: &turnState{}, cell: cell, ViewRevision: view.Revision(), StartedAt: hotTime,
				}
				prepare := func(route configured.Route, body json.RawMessage, stream bool, key string) error {
					_, err := upstream.PrepareNativeRequest(route, body, stream, key, hash)
					return err
				}
				b.StartTimer()
				first, _, err := r.BeginTargetAttempt(context.Background(), sel, frozen.targets[0], prepare)
				if err != nil {
					b.Fatalf("first attempt: %v", err)
				}
				first.End()
				second, _, err := r.BeginTargetAttempt(context.Background(), sel, frozen.targets[1], prepare)
				if err != nil {
					b.Fatalf("second attempt: %v", err)
				}
				second.End()
			}
		})
	}
}

// BenchmarkSendFirstCallback isolates the first durable send so a memory
// profile can prove it does not reassemble the admitted body or strip source
// thinking. Its setup (turn row and admission) is outside the timer.
func BenchmarkSendFirstCallback(b *testing.B) {
	graph, plan, request := fastAdmissionFixture(b, fastProductionGroups, 1<<20)
	view, err := configured.NewView(graph, nil, strings.Repeat("f", 64))
	if err != nil {
		b.Fatal(err)
	}
	runtime := NewRuntime(view)
	st, _ := hotStore(b)
	r := hotNew(b, runtime, st)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		id := fmt.Sprintf("%032x", i+1)
		hash := strings.Repeat("b", 64)
		if err := st.StartTurn(context.Background(), store.TurnStartInput{
			RequestID: id, Binding: store.TurnBinding{SessionHash: hash, EndpointID: "route", ProviderID: "account-00", ModelID: "m1", CreatedAtMS: hotTime.UnixMilli(), LastActivityAtMS: hotTime.UnixMilli()},
			UpstreamModel: "wire-00", ConfigRevision: view.Revision(), TurnKind: "new_turn", Decision: "new_session",
			SelectionGeneration: 1, StartedAtMS: hotTime.UnixMilli(),
		}); err != nil {
			b.Fatalf("StartTurn: %v", err)
		}
		frozen, route, err := freezeInstanceAttempts(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, r)
		if err != nil {
			b.Fatalf("freeze: %v", err)
		}
		cell := r.selections[route.EndpointID]
		if cell == nil {
			cell = &selectionCell{}
			r.selections[route.EndpointID] = cell
		}
		frozen.initialKey = "synthetic-key"
		sel := &RequestSelection{
			SessionHMAC: hash, RequestID: id, Route: route, failover: frozen,
			frozenView: view, Body: frozen.initialSelected.Body, ThinkingRequirement: frozen.initialSelected.Thinking,
			completed: new(atomic.Bool), state: &turnState{}, cell: cell, ViewRevision: view.Revision(), StartedAt: hotTime,
		}
		prepare := func(route configured.Route, body json.RawMessage, stream bool, key string) error {
			_, err := upstream.PrepareNativeRequest(route, body, stream, key, hash)
			return err
		}
		b.StartTimer()
		first, _, err := r.BeginTargetAttempt(context.Background(), sel, frozen.targets[0], prepare)
		if err != nil {
			b.Fatalf("first attempt: %v", err)
		}
		first.End()
	}
}
