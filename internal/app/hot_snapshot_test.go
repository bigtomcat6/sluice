package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/store"
)

func TestHotRequestLogPrevalidationAndFrozenFacts(t *testing.T) {
	d, st, q, _ := hotHarness(t, seams{})
	var logs bytes.Buffer
	d.logger = newRequestLogger(&logs)
	header := http.Header{"X-Opencode-Session-Id": []string{"RAW_SESSION_SENTINEL"}}
	_ = d.DispatchRequest(context.Background(), httptest.NewRecorder(), configured.RequestContext{EndpointID: "deepseek"}, header, json.RawMessage(`{"model":"router","provider":"PRIVATE_BODY_SENTINEL","messages":[]}`))
	var line map[string]any
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatal("missing JSON request line", err)
	}
	if line["provider"] != "" || line["session"] != "" || line["prompt_tokens"] != nil || line["status"] != "failed" {
		t.Fatal("prevalidation guessed identity/usage", line)
	}
	for _, secret := range []string{"RAW_SESSION_SENTINEL", "PRIVATE_BODY_SENTINEL"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatal("request log leaked content")
		}
	}
	_ = st
	_ = q
}

func TestHotSnapshotDurableProviderDayProjection(t *testing.T) {
	d, st, q, _, runtime := hotHarnessRT(t, seams{})
	now := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC)
	ctx := context.Background()
	for i, tokens := range [][2]int64{{10, 5}, {30, 15}, {-1, -1}} {
		id := fmt.Sprintf("%032x", i+1)
		in := store.TurnStartInput{RequestID: id, Binding: store.TurnBinding{ModelID: "deepseek-v4.1-flash", SessionHash: strings.Repeat("a", 64), EndpointID: "deepseek", ProviderID: "a", CreatedAtMS: now.UnixMilli(), LastActivityAtMS: now.UnixMilli()}, UpstreamModel: "deepseek/a", ConfigRevision: strings.Repeat("b", 64), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: now.UnixMilli()}
		if err := st.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		c := store.Completion{RequestID: id, Status: "completed", CommitState: "yes", FinishedAtMS: ptrInt64(now.UnixMilli() + 1), Usage: store.CompletionUsage{State: ptrString("missing")}}
		if tokens[0] >= 0 {
			c.Usage = store.CompletionUsage{PromptTokens: ptrInt64(tokens[0]), CachedTokens: ptrInt64(tokens[1]), OutputTokens: ptrInt64(2), State: ptrString("complete")}
		}
		if err := st.Complete(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	p, err := newRoutingSnapshotProducer(hotConfig(t), "synthetic.toml", st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	if p.runtime != runtime || reflect.ValueOf(d.router).Elem().FieldByName("runtime").Pointer() != reflect.ValueOf(runtime).Pointer() {
		t.Fatal("snapshot producer and dispatcher must share exactly one runtime authority")
	}
	p.now = func() time.Time { return now }
	p.generate(ctx)
	s, err := p.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s.DataState != "ready" {
		t.Fatalf("real retained rows unavailable: %s", s.DataState)
	}
	blob, _ := json.Marshal(s)
	var wire map[string]any
	if err := json.Unmarshal(blob, &wire); err != nil {
		t.Fatal(err)
	}
	u := wire["usage_today_utc"].(map[string]any)
	stats := u["providers"].([]any)[0].(map[string]any)
	for k, want := range map[string]float64{"requests": 3, "errors": 0, "complete_usage_requests": 2, "unknown_usage_requests": 1, "prompt_tokens": 40, "cached_tokens": 20, "cache_hit_rate": 0.5} {
		if stats[k] != want {
			t.Fatalf("%s = %v, want %v", k, stats[k], want)
		}
	}
	for _, forbidden := range []string{"registry", "configured", "routing_mode", "legacy_settings"} {
		if _, ok := wire[forbidden]; ok {
			t.Fatalf("old wire %s", forbidden)
		}
	}
}

// This exercises a legal retained history independent of the current graph's
// provider count. It is the capacity conflict, not a synthetic oversized DTO.
func TestHotSnapshotHistoricalProviderBudget(t *testing.T) {
	d, st, q, _, runtime := hotHarnessRT(t, seams{})
	ctx := context.Background()
	// Run close to the UTC boundary so a failed tick six seconds later crosses
	// midnight while still inside the 10s grace window.
	now := time.Date(2026, 10, 7, 23, 59, 55, 0, time.UTC)
	// Max-length legal IDs and JS-safe complete token widths overflow the
	// envelope with fewer groups while retaining the real bounded Store read.
	const historyGroups = 1800
	var inputs []store.TurnStartInput
	for i := 0; i < historyGroups; i++ {
		id := fmt.Sprintf("%032x", i+1)
		inputs = append(inputs, store.TurnStartInput{RequestID: id, Binding: store.TurnBinding{ModelID: "deepseek-v4.1-flash", SessionHash: strings.Repeat("a", 64), EndpointID: "deepseek", ProviderID: fmt.Sprintf("historic-%04d-%s", i, strings.Repeat("p", 50)), CreatedAtMS: now.UnixMilli(), LastActivityAtMS: now.UnixMilli()}, UpstreamModel: "model", ConfigRevision: strings.Repeat("b", 64), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: now.UnixMilli()})
	}
	// One transaction for the durable admission rows; completions stay in the
	// original per-request order so the retained history is identical.
	if err := st.StartTurnBatch(ctx, inputs); err != nil {
		t.Fatal(err)
	}
	for _, in := range inputs {
		if err := st.Complete(ctx, store.Completion{RequestID: in.RequestID, Status: "completed", CommitState: "yes", FinishedAtMS: ptrInt64(now.UnixMilli() + 1), Usage: store.CompletionUsage{State: ptrString("complete"), PromptTokens: ptrInt64(9007199254740990), CachedTokens: ptrInt64(3002399751580330), OutputTokens: ptrInt64(9007199254740991)}}); err != nil {
			t.Fatal(err)
		}
	}
	p, err := newRoutingSnapshotProducer(hotConfig(t), "synthetic.toml", st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return now }
	// Require first-read success: a timeout-only unavailable publication cannot
	// prove SIZE overflow. Wall time includes projection/publication after Tx.
	requireRead := func(label string, read func() error) {
		t.Helper()
		started := time.Now()
		err := read()
		t.Logf("historical %s wall time: %s, err=%v", label, time.Since(started), err)
		if err != nil {
			t.Fatal("successful real Store read not observed", err)
		}
	}
	var candidate control.Snapshot
	requireRead("candidate", func() (err error) {
		candidate, err = p.readRoutingSnapshotCandidate(ctx, now)
		return err
	})
	if candidate.DataState != "ready" || candidate.UsageTodayUTC == nil || len(candidate.UsageTodayUTC.Providers) != historyGroups || candidate.Counts.RequestsRetainedTotal == nil || *candidate.Counts.RequestsRetainedTotal != historyGroups || len(candidate.Sessions) != 1 || len(candidate.RecentRequests) != 50 {
		t.Fatal("real complete candidate was not projected")
	}
	if len(candidate.Providers) != 2 || candidate.Providers[0].ID != "a" || candidate.Providers[1].ID != "b" {
		t.Fatal("historical groups must remain independent of the loaded providers")
	}
	for i, row := range candidate.UsageTodayUTC.Providers {
		if row.Provider != fmt.Sprintf("historic-%04d-%s", i, strings.Repeat("p", 50)) || row.Requests != 1 || row.Errors != 0 || row.CompleteUsageRequests != 1 || row.UnknownUsageRequests != 0 || row.PromptTokens == nil || *row.PromptTokens != 9007199254740990 || row.CachedTokens == nil || *row.CachedTokens != 3002399751580330 || row.OutputTokens == nil || *row.OutputTokens != 9007199254740991 || row.CacheHitRate == nil || *row.CacheHitRate != 1.0/3.0 {
			t.Fatal("a historical group was dropped/coerced", i, row)
		}
	}
	complete, err := json.Marshal(candidate)
	if err != nil || len(complete) <= control.MaxSnapshotBytes {
		t.Fatal("complete real candidate did not overflow SIZE", len(complete), err)
	}
	t.Logf("complete real candidate: %d bytes > %d", len(complete), control.MaxSnapshotBytes)
	if bounded := boundRoutingSnapshot(candidate); bounded.DataState != "unavailable" || bounded.UsageTodayUTC != nil || bounded.Counts.RequestsRetainedTotal != nil || len(bounded.Sessions)+len(bounded.RecentRequests) != 0 {
		t.Fatal("successful-read candidate did not take whole SIZE fallback")
	}
	// Also observe the actual producer's read result and cache publication;
	// a timeout-only unavailable snapshot cannot satisfy this success oracle.
	requireRead("publication", func() error { return p.generateRoutingSnapshot(ctx, now) })
	s, err := p.Latest(ctx)
	if err != nil || s.DataState != "unavailable" || s.UsageTodayUTC != nil || s.Counts.SessionsTotal != nil || s.Counts.RequestsRetainedTotal != nil || len(s.Sessions)+len(s.RecentRequests) != 0 || s.Truncated.Sessions || s.Truncated.Requests || !s.Status.Ready || s.Status.TelemetryDegraded {
		t.Fatal("oversized history was not wholly unavailable", err)
	}
	if len(s.Selections) != 1 || s.Selections[0].Current != "a" || s.Selections[0].Generation != "1" {
		t.Fatal("SIZE fallback changed actual selection truth")
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > control.MaxSnapshotBytes {
		t.Fatalf("fallback too large: %d", len(raw))
	}
	var data store.RoutingSnapshotData
	requireRead("Store read", func() (err error) {
		data, err = st.ReadRoutingSnapshot(ctx, now.UnixMilli())
		return err
	})
	if err != nil || len(data.Providers) != historyGroups || data.RequestsRetainedTotal != historyGroups {
		t.Fatal("history changed", err)
	}
	// Even the actual complete usage section alone exceeds the WHOLE envelope
	// budget: no need to fabricate dynamic rows to prove the size fallback.
	for i, row := range data.Providers {
		if row.ProviderID != fmt.Sprintf("historic-%04d-%s", i, strings.Repeat("p", 50)) || row.Requests != 1 || row.Errors != 0 || row.CompleteUsageRequests != 1 || row.UnknownUsageRequests != 0 || row.PromptTokens != 9007199254740990 || row.CachedTokens != 3002399751580330 || row.OutputTokens != 9007199254740991 {
			t.Fatal("a historical group was dropped/coerced", i, row)
		}
	}
	allGroups, err := json.Marshal(candidate.UsageTodayUTC)
	if err != nil || len(allGroups) <= control.MaxSnapshotBytes {
		t.Fatal("not an actual SIZE-overflow fixture", len(allGroups), err)
	}
	t.Logf("actual whole-history usage section: %d bytes > %d", len(allGroups), control.MaxSnapshotBytes)
	// An actual failed Store read is independently unavailable, never counted
	// as the successful-read SIZE proof above, and never an admission failure.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.generateRoutingSnapshot(canceled, now); !errors.Is(err, context.Canceled) {
		t.Fatal("real canceled read cause lost", err)
	}
	failedRead, err := p.Latest(ctx)
	if err != nil || failedRead.DataState != "unavailable" || failedRead.UsageTodayUTC != nil || failedRead.Counts.RequestsRetainedTotal != nil || len(failedRead.Sessions)+len(failedRead.RecentRequests) != 0 || !failedRead.Status.Ready || failedRead.Status.TelemetryDegraded {
		t.Fatal("read failure escaped whole-unavailable/display-only semantics", err)
	}
	// The rejected SIZE overflow was not accepted history: after midnight drops
	// the stale usage, a failed tick must not revive its sessions/requests.
	if err := p.generateRoutingSnapshot(canceled, now.Add(6*time.Second)); !errors.Is(err, context.Canceled) {
		t.Fatal("post-midnight failed read cause lost", err)
	}
	revived, _ := p.Latest(ctx)
	if revived.DataState != "unavailable" || revived.UsageTodayUTC != nil || revived.Counts.RequestsRetainedTotal != nil || len(revived.Sessions)+len(revived.RecentRequests) != 0 {
		t.Fatal("rejected oversized history revived after midnight", revived.DataState, len(revived.Sessions), len(revived.RecentRequests))
	}
	if _, err := d.router.Pin(ctx, "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return now.Add(24 * time.Hour) }
	requireRead("recovery", func() error { return p.generateRoutingSnapshot(ctx, p.now()) })
	recovered, _ := p.Latest(ctx)
	if recovered.DataState != "ready" || recovered.Selections[0].Current != "b" || recovered.Counts.RequestsRetainedTotal == nil || *recovered.Counts.RequestsRetainedTotal != historyGroups || recovered.UsageTodayUTC == nil || len(recovered.UsageTodayUTC.Providers) != 0 {
		t.Fatal("next fitting UTC day failed to recover")
	}
}

func TestHotSnapshotRealSelectionCacheAndLifecycle(t *testing.T) {
	d, st, q, _, runtime := hotHarnessRT(t, seams{})
	p, err := newRoutingSnapshotProducer(hotConfig(t), "synthetic.toml", st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	t.Cleanup(func() {
		p.Stop()
		join, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := p.Wait(join); err != nil {
			t.Error(err)
		}
	})
	if _, err := p.Latest(ctx); !errors.Is(err, control.ErrSnapshotUnavailable) {
		t.Fatal("uncached producer pretended ready")
	}
	p.Start(ctx)
	p.Start(ctx)
	before, err := p.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if before.Sequence != "1" || before.ServerEpoch == "" || before.DataState != "ready" || before.Counts.SessionsTotal == nil || *before.Counts.SessionsTotal != 0 || before.Counts.RequestsRetainedTotal == nil || *before.Counts.RequestsRetainedTotal != 0 || before.UsageTodayUTC == nil || len(before.Sessions) != 0 || len(before.RecentRequests) != 0 {
		t.Fatal("durable snapshot missing actual empty-store counts")
	}
	if len(before.Providers) != 2 || len(before.Providers[0].Models) != 1 || len(before.Endpoints) != 1 {
		t.Fatal("loaded graph not projected")
	}
	ep := before.Endpoints[0]
	if ep.ID != "deepseek" || before.Selections[0].Current != "a" || before.Selections[0].Generation != "1" || ep.Default != "a" || ep.ContextLimit != 1000000 || ep.OutputLimit != 384000 || len(ep.Upstreams) != 2 {
		t.Fatalf("wrong endpoint selection: %+v", ep)
	}
	if _, err := d.router.Pin(ctx, "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	cached, _ := p.Latest(ctx)
	if cached.Sequence != "1" || cached.Selections[0].Current != "a" {
		t.Fatal("Latest rebuilt outside heartbeat")
	}
	cached.Endpoints[0].Upstreams[0].Provider = "mutated"
	independent, _ := p.Latest(ctx)
	if independent.Endpoints[0].Upstreams[0].Provider != "a" {
		t.Fatal("cache shares mutable data")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	for {
		after, _ := p.Latest(ctx)
		if after.Sequence == "2" {
			// The read failure is recent, so the heartbeat keeps the previous
			// empty-store history and stays ready while the selection updates.
			if after.ServerEpoch != before.ServerEpoch || after.Selections[0].Current != "b" || after.Selections[0].Generation != "2" || !after.Status.Ready || after.DataState != "ready" || after.Status.TelemetryDegraded || after.Counts.SessionsTotal == nil || *after.Counts.SessionsTotal != 0 || after.Counts.RequestsRetainedTotal == nil || *after.Counts.RequestsRetainedTotal != 0 || after.UsageTodayUTC == nil || len(after.UsageTodayUTC.Providers) != 0 {
				t.Fatal("heartbeat missed real selection or grace history")
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("heartbeat did not publish")
		case <-time.After(5 * time.Millisecond):
		}
	}
	p.Stop()
	if err := p.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	last, _ := p.Latest(ctx)
	p.Start(ctx)
	again, _ := p.Latest(ctx)
	if again.Sequence != last.Sequence {
		t.Fatal("stopped producer restarted")
	}
	raw, _ := json.Marshal(again)
	// C1 exposes resolved base URLs, never credential references or values.
	for _, private := range []string{"HOT_TEST_A", "HOT_TEST_B", "synthetic-key"} {
		if strings.Contains(string(raw), private) {
			t.Fatal("private graph field leaked")
		}
	}
}

func TestHotSnapshotDegradedIsDisplayOnly(t *testing.T) {
	d, st, q, _, runtime := hotHarnessRT(t, seams{})
	_ = q.Enqueue(store.Completion{RequestID: "invalid"})
	deadline := time.Now().Add(5 * time.Second)
	for !q.TelemetryDegraded() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !q.TelemetryDegraded() {
		t.Fatal("missing degraded latch")
	}
	p, err := newRoutingSnapshotProducer(hotConfig(t), "synthetic.toml", st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	p.Start(context.Background())
	p.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	s, err := p.Latest(ctx)
	if err != nil || !s.Status.Ready || !s.Status.TelemetryDegraded {
		t.Fatal("snapshot used telemetry admission gate")
	}
}

func TestHotSnapshotWeightedCacheUnknownAndZero(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	now := time.Now().UnixMilli()
	for i, row := range []struct {
		provider       string
		prompt, cached int64
	}{{"weighted", 10, 5}, {"weighted", 30, 0}, {"known-zero", 10, 0}, {"zero-prompt", 0, 0}, {"unknown", -1, -1}} {
		in := snapshotTurn(t, st, i+1, row.provider, now)
		c := store.Completion{RequestID: in.RequestID, Status: "completed", CommitState: "yes", FinishedAtMS: ptrInt64(now + 1), Usage: store.CompletionUsage{State: ptrString("missing")}}
		if row.prompt >= 0 {
			c.Usage = store.CompletionUsage{PromptTokens: ptrInt64(row.prompt), CachedTokens: ptrInt64(row.cached), OutputTokens: ptrInt64(0), State: ptrString("complete")}
		}
		if err := st.Complete(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	p.generate(context.Background())
	s, _ := p.Latest(context.Background())
	for _, v := range s.UsageTodayUTC.Providers {
		switch v.Provider {
		case "weighted":
			if v.Requests != 2 || v.CompleteUsageRequests != 2 || v.PromptTokens == nil || *v.PromptTokens != 40 || *v.CachedTokens != 5 || v.CacheHitRate == nil || *v.CacheHitRate != 0.125 {
				t.Fatal("averaged per-request ratios")
			}
		case "known-zero":
			if v.CacheHitRate == nil || *v.CacheHitRate != 0 {
				t.Fatal("known cached zero unknown")
			}
		case "zero-prompt":
			if v.CacheHitRate != nil || v.PromptTokens == nil || *v.PromptTokens != 0 {
				t.Fatal("zero prompt divided")
			}
		case "unknown":
			if v.CacheHitRate != nil || v.PromptTokens != nil || v.CachedTokens != nil || v.OutputTokens != nil || v.UnknownUsageRequests != 1 {
				t.Fatal("unknown became zero")
			}
		}
	}
}

func TestHotSnapshotInvalidHistoricalTimeIsUnavailable(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	snapshotTurn(t, st, 1, "historic", math.MaxInt64)
	p.generate(context.Background())
	s, _ := p.Latest(context.Background())
	if s.DataState != "unavailable" || s.Counts.SessionsTotal != nil || s.UsageTodayUTC != nil || len(s.Sessions)+len(s.RecentRequests) != 0 || !s.Status.Ready || s.Status.TelemetryDegraded {
		t.Fatal("invalid wire time projected as complete")
	}
}
