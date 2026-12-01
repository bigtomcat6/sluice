package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/session"
	"sluice/internal/store"
)

func TestC2SnapshotProjectsHistoricalModelAndRouteStats(t *testing.T) {
	d, st, q, runtime, cfg, path := c1Runtime(t, c1Document)
	now := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC)
	in := store.TurnStartInput{RequestID: strings.Repeat("b", 32), Binding: store.TurnBinding{SessionHash: strings.Repeat("a", 64), EndpointID: "removed-link", ProviderID: "removed-provider", ModelID: "removed-model", CreatedAtMS: now.UnixMilli(), LastActivityAtMS: now.UnixMilli()}, UpstreamModel: "vendor/old", ConfigRevision: runtime.Load().Revision(), TurnKind: "continuation", Decision: "cache_expired", SelectionGeneration: 1, StartedAtMS: now.UnixMilli()}
	if err := st.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if err := st.Complete(context.Background(), store.Completion{RequestID: in.RequestID, Status: "completed", CommitState: "yes", FinishedAtMS: ptrInt64(now.UnixMilli() + 1000), DurationMS: ptrInt64(1000), TTFTMS: ptrInt64(200), Usage: store.CompletionUsage{State: ptrString("complete"), PromptTokens: ptrInt64(10), CachedTokens: ptrInt64(5), OutputTokens: ptrInt64(8)}}); err != nil {
		t.Fatal(err)
	}
	p, err := newRoutingSnapshotProducer(cfg, path, st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return now.Add(time.Second) }
	p.generate(context.Background())
	s, err := p.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(s)
	var wire map[string]any
	_ = json.Unmarshal(raw, &wire)
	if s.DataState != "ready" || len(s.Sessions) != 1 || wire["sessions"].([]any)[0].(map[string]any)["model"] != "removed-model" || wire["recent_requests"].([]any)[0].(map[string]any)["model"] != "removed-model" {
		t.Fatal("historical public model missing", string(raw))
	}
	rows, ok := wire["route_stats"].([]any)
	if !ok || len(rows) != 1 || wire["route_stats_window_seconds"] != float64(900) {
		t.Fatal("missing route aggregates", string(raw))
	}
	r := rows[0].(map[string]any)
	for k, want := range map[string]float64{"requests": 1, "usage_complete_requests": 1, "prompt_tokens": 10, "cached_tokens": 5, "speed_requests": 1, "speed_output_tokens": 8, "generation_ms": 800} {
		if r[k] != want {
			t.Fatal("aggregate", k, r[k])
		}
	}
	if _, err := control.DecodeSnapshot(raw, s.CoreBuild); err != nil {
		t.Fatal("current v3 decoder refused C2 history", err)
	}
}

func TestC2RouteStatsSafeBoundsAndWholeHistoryFallback(t *testing.T) {
	s := populatedOwnershipSnapshot()
	if !validRoutingHistory(s) {
		t.Fatal("fixture invalid")
	}
	s.RouteStats[0].PromptTokens = jsMaxSafeInteger + 1
	bounded := boundRoutingSnapshot(s)
	if bounded.DataState != "unavailable" || len(bounded.RouteStats)+len(bounded.Sessions)+len(bounded.RecentRequests) != 0 || bounded.Truncated.RouteStats || bounded.RouteStatsWindowSeconds != 900 || bounded.UsageTodayUTC != nil {
		t.Fatal("unsafe route aggregate rounded or partially published")
	}
	s = populatedOwnershipSnapshot()
	s.RouteStats[0].PromptTokens = jsMaxSafeInteger
	if boundRoutingSnapshot(s).DataState != "ready" {
		t.Fatal("safe boundary refused")
	}
}

func TestC2SnapshotCountsInflightAfterLinkDeletion(t *testing.T) {
	d, runtime, _, path, p := c2MutationCompositionFull(t)
	request, err := gateway.ValidateRequest([]byte(`{"model":"router","messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	sel, _, err := d.router.Begin(context.Background(), "build", strings.Repeat("a", 64), request, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: []credentials.RouterProvider{}, Links: []credentials.RouterLink{}})
	if err != nil {
		t.Fatal(err)
	}
	if got := p.routingStaticSnapshot(time.Now()).Status.InflightRequests; got != 1 {
		t.Errorf("deleted link lost active frozen request: got %d want 1", got)
	}
	d.router.End(sel, time.Now(), nil, false)
	if got := p.routingStaticSnapshot(time.Now()).Status.InflightRequests; got != 0 {
		t.Errorf("late End did not clear global inflight: %d", got)
	}
}
