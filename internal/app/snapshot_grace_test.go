package app

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/store"
)

func completeSnapshotTurn(t *testing.T, st *store.Store, requestID string, finishedAtMS, prompt, cached, output int64) {
	t.Helper()
	if err := st.Complete(context.Background(), store.Completion{RequestID: requestID, Status: "completed", CommitState: "yes", FinishedAtMS: ptrInt64(finishedAtMS), Usage: store.CompletionUsage{PromptTokens: ptrInt64(prompt), CachedTokens: ptrInt64(cached), OutputTokens: ptrInt64(output), State: ptrString("complete")}}); err != nil {
		t.Fatal(err)
	}
}

func requireUnavailableSnapshot(t *testing.T, s control.Snapshot) {
	t.Helper()
	if s.DataState != control.DataStateUnavailable || s.Counts.SessionsTotal != nil || s.Counts.RequestsRetainedTotal != nil || s.UsageTodayUTC != nil || len(s.Sessions)+len(s.RecentRequests)+len(s.RouteStats) != 0 || s.Truncated.Sessions || s.Truncated.Requests || s.Truncated.RouteStats {
		t.Fatalf("failed read without grace was not wholly unavailable: %+v", s)
	}
}

func TestSnapshotReadFailureGraceAndRecovery(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	ctx := context.Background()
	started := time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC)
	clock := started
	p.graceNow = func() time.Time { return clock }
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	// No successful read yet: the first tick must stay explicitly unavailable.
	if err := p.generateRoutingSnapshot(canceled, started); !errors.Is(err, context.Canceled) {
		t.Fatalf("initial failed read cause = %v", err)
	}
	before, err := p.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	requireUnavailableSnapshot(t, before)

	first := snapshotTurn(t, st, 1, "a", started.UnixMilli())
	completeSnapshotTurn(t, st, first.RequestID, started.UnixMilli()+1, 10, 5, 2)
	successAt := started.Add(time.Second)
	clock = successAt
	if err := p.generateRoutingSnapshot(ctx, successAt); err != nil {
		t.Fatal(err)
	}
	ready, err := p.Latest(ctx)
	if err != nil || ready.DataState != control.DataStateReady || len(ready.Sessions) != 1 || len(ready.RecentRequests) != 1 || len(ready.RouteStats) != 1 || ready.Counts.SessionsTotal == nil || *ready.Counts.SessionsTotal != 1 || ready.Counts.RequestsRetainedTotal == nil || *ready.Counts.RequestsRetainedTotal != 1 || ready.UsageTodayUTC == nil || ready.UsageTodayUTC.Day != "2026-11-24" || len(ready.UsageTodayUTC.Providers) != 1 {
		t.Fatalf("successful read not ready with history: %v %+v", err, ready)
	}

	// A read failure within 10s of the read that accepted the history keeps
	// every history field; only the static tick timestamp/sequence may change.
	failedAt := started.Add(5 * time.Second)
	clock = failedAt
	if err := p.generateRoutingSnapshot(canceled, failedAt); !errors.Is(err, context.Canceled) {
		t.Fatalf("recent failed read cause = %v", err)
	}
	grace, err := p.Latest(ctx)
	if err != nil || grace.DataState != control.DataStateReady {
		t.Fatalf("grace snapshot not ready: %v %s", err, grace.DataState)
	}
	if grace.GeneratedAt != failedAt.Format(time.RFC3339Nano) || grace.Sequence == ready.Sequence {
		t.Fatalf("grace snapshot did not advance its tick: %+v", grace)
	}
	if !reflect.DeepEqual(grace.Sessions, ready.Sessions) || !reflect.DeepEqual(grace.RecentRequests, ready.RecentRequests) || !reflect.DeepEqual(grace.RouteStats, ready.RouteStats) || grace.RouteStatsWindowSeconds != ready.RouteStatsWindowSeconds || !reflect.DeepEqual(grace.Counts, ready.Counts) || !reflect.DeepEqual(grace.UsageTodayUTC, ready.UsageTodayUTC) || grace.Truncated != ready.Truncated {
		t.Fatalf("grace snapshot changed previous history:\nready: %+v\ngrace: %+v", ready, grace)
	}

	// Once the fallback decision lies more than the grace window after that
	// read completed, the same failure becomes unavailable.
	expiredAt := successAt.Add(10*time.Second + time.Millisecond)
	clock = expiredAt
	if err := p.generateRoutingSnapshot(canceled, expiredAt); !errors.Is(err, context.Canceled) {
		t.Fatalf("expired failed read cause = %v", err)
	}
	expired, _ := p.Latest(ctx)
	requireUnavailableSnapshot(t, expired)

	// A later successful read restores live data, including rows added while
	// the snapshot was unavailable.
	recoveredAt := expiredAt.Add(time.Second)
	clock = recoveredAt
	second := snapshotTurn(t, st, 2, "a", recoveredAt.UnixMilli())
	completeSnapshotTurn(t, st, second.RequestID, recoveredAt.UnixMilli()+1, 20, 10, 4)
	if err := p.generateRoutingSnapshot(ctx, recoveredAt); err != nil {
		t.Fatal(err)
	}
	recovered, err := p.Latest(ctx)
	if err != nil || recovered.DataState != control.DataStateReady || len(recovered.Sessions) != 2 || len(recovered.RecentRequests) != 2 || recovered.Counts.SessionsTotal == nil || *recovered.Counts.SessionsTotal != 2 || recovered.Counts.RequestsRetainedTotal == nil || *recovered.Counts.RequestsRetainedTotal != 2 || recovered.UsageTodayUTC == nil || len(recovered.UsageTodayUTC.Providers) != 1 || recovered.UsageTodayUTC.Providers[0].Requests != 2 {
		t.Fatalf("successful recovery did not restore live history: %v %+v", err, recovered)
	}
}

func TestSnapshotReadFailureGraceOmitsUsageAcrossUTCDate(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	ctx := context.Background()
	day := time.Date(2026, 11, 24, 23, 59, 59, 500_000_000, time.UTC)
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	first := snapshotTurn(t, st, 1, "a", day.UnixMilli())
	completeSnapshotTurn(t, st, first.RequestID, day.UnixMilli()+1, 10, 5, 2)
	if err := p.generateRoutingSnapshot(ctx, day); err != nil {
		t.Fatal(err)
	}
	ready, _ := p.Latest(ctx)
	if ready.DataState != control.DataStateReady || ready.UsageTodayUTC == nil || ready.UsageTodayUTC.Day != "2026-11-24" {
		t.Fatalf("pre-midnight history not ready: %+v", ready)
	}

	// The read fails one second later, after the UTC day changed. Other
	// history stays, but the prior day's usage must not be labelled as today.
	afterMidnight := time.Date(2026, 11, 25, 0, 0, 0, 500_000_000, time.UTC)
	if err := p.generateRoutingSnapshot(canceled, afterMidnight); !errors.Is(err, context.Canceled) {
		t.Fatalf("cross-midnight failed read cause = %v", err)
	}
	grace, _ := p.Latest(ctx)
	if grace.DataState != control.DataStateReady || grace.UsageTodayUTC != nil {
		t.Fatalf("cross-midnight grace kept prior usage: %+v", grace.UsageTodayUTC)
	}
	if !reflect.DeepEqual(grace.Sessions, ready.Sessions) || !reflect.DeepEqual(grace.RecentRequests, ready.RecentRequests) || !reflect.DeepEqual(grace.RouteStats, ready.RouteStats) || !reflect.DeepEqual(grace.Counts, ready.Counts) || grace.Truncated != ready.Truncated {
		t.Fatalf("cross-midnight grace dropped other history:\nready: %+v\ngrace: %+v", ready, grace)
	}
}

// A read failure within the window replays exactly the accepted projection:
// a live turn and a moved selection after acceptance must not recompute the
// stale binding, while the tick's own metadata/selections still refresh.
func TestSnapshotGraceReplaysAcceptedProjectionWithoutLiveRecompute(t *testing.T) {
	p, d, st, _ := hotProducer(t)
	ctx := context.Background()
	at := time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC)
	clock := at
	p.graceNow = func() time.Time { return clock }
	first := snapshotTurn(t, st, 7, "a", at.UnixMilli())
	completeSnapshotTurn(t, st, first.RequestID, at.UnixMilli()+1, 10, 5, 2)
	if err := p.generateRoutingSnapshot(ctx, at); err != nil {
		t.Fatal(err)
	}
	accepted, _ := p.Latest(ctx)
	request, err := d.validate([]byte(`{"model":"router","messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	sel, _, err := d.router.Begin(ctx, "deepseek", first.Binding.SessionHash, request, at.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer d.router.End(sel, at.Add(4*time.Second), nil, false)
	if _, err := d.router.Pin(ctx, "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	clock = at.Add(2 * time.Second)
	if err := p.generateRoutingSnapshot(canceled, at.Add(2*time.Second)); !errors.Is(err, context.Canceled) {
		t.Fatalf("replayed failed read cause = %v", err)
	}
	grace, _ := p.Latest(ctx)
	if grace.DataState != control.DataStateReady || !reflect.DeepEqual(grace.Sessions, accepted.Sessions) || !reflect.DeepEqual(grace.RecentRequests, accepted.RecentRequests) || !reflect.DeepEqual(grace.RouteStats, accepted.RouteStats) || !reflect.DeepEqual(grace.Counts, accepted.Counts) {
		t.Fatalf("stale history recomputed from live facts:\naccepted: %+v\ngrace: %+v", accepted, grace)
	}
	if grace.Selections[0].Current != "b" || grace.Selections[0].Generation != "2" || grace.GeneratedAt != at.Add(2*time.Second).Format(time.RFC3339Nano) {
		t.Fatal("grace tick did not refresh live metadata/selections")
	}
	// The next successful read reports the live turn the replay suppressed.
	clock = at.Add(3 * time.Second)
	if err := p.generateRoutingSnapshot(ctx, at.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	live, _ := p.Latest(ctx)
	if live.Sessions[0].InflightRequests != 1 || len(live.RecentRequests) != 2 {
		t.Fatal("live facts missing after recovery", live.Sessions, len(live.RecentRequests))
	}
}

// The grace window starts when the read completes, not when the tick started,
// and a negative or non-monotonic instant can never extend it.
func TestSnapshotGraceUsesReadCompletionAndRejectsNonMonotonic(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	ctx := context.Background()
	started := time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC)
	clock := started
	p.graceNow = func() time.Time { return clock }
	first := snapshotTurn(t, st, 1, "a", started.UnixMilli())
	completeSnapshotTurn(t, st, first.RequestID, started.UnixMilli()+1, 10, 5, 2)
	if err := p.generateRoutingSnapshot(ctx, started); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	// The tick starts 30s after the accepted read, but the read completes only
	// 9s after it and the decision 0.5s later: still inside the window.
	calls := 0
	p.graceNow = func() time.Time {
		calls++
		if calls == 1 {
			return started.Add(9 * time.Second)
		}
		return started.Add(9500 * time.Millisecond)
	}
	if err := p.generateRoutingSnapshot(canceled, started.Add(30*time.Second)); !errors.Is(err, context.Canceled) {
		t.Fatalf("late-tick failed read cause = %v", err)
	}
	grace, _ := p.Latest(ctx)
	if grace.DataState != control.DataStateReady || len(grace.Sessions) != 1 {
		t.Fatalf("completion-relative window rejected: %+v", grace)
	}

	// A decision instant before the accepted read must fail closed rather than
	// re-anchor (extend) the window.
	p.graceNow = func() time.Time { return started.Add(-time.Second) }
	if err := p.generateRoutingSnapshot(canceled, started.Add(31*time.Second)); !errors.Is(err, context.Canceled) {
		t.Fatalf("non-monotonic failed read cause = %v", err)
	}
	expired, _ := p.Latest(ctx)
	requireUnavailableSnapshot(t, expired)
}

// A successful read rejected by row validation is not retained: the following
// ordinary outage must not revive the pre-rejection history inside the window.
func TestSnapshotRejectedReadIsNotRetainedForGrace(t *testing.T) {
	d, st, q, path, runtime := hotHarnessRT(t, seams{})
	p, err := newRoutingSnapshotProducer(hotConfig(t), producerConfigPath, st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	at := time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC)
	first := snapshotTurn(t, st, 1, "a", at.UnixMilli())
	completeSnapshotTurn(t, st, first.RequestID, at.UnixMilli()+1, 10, 5, 2)
	if err := p.generateRoutingSnapshot(ctx, at); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA ignore_check_constraints=ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE request_records SET session_hash=? WHERE request_id=?`, strings.Repeat("PRIVATE_SENTINEL", 10), first.RequestID); err != nil {
		t.Fatal(err)
	}
	readErr := p.generateRoutingSnapshot(ctx, at.Add(time.Second))
	var se *store.Error
	if !errors.As(readErr, &se) || se.Code != store.CodeSchemaMalformed {
		t.Fatalf("malformed read was not classified: %v", readErr)
	}
	rejected, _ := p.Latest(ctx)
	requireUnavailableSnapshot(t, rejected)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.generateRoutingSnapshot(canceled, at.Add(2*time.Second)); !errors.Is(err, context.Canceled) {
		t.Fatalf("post-rejection outage cause = %v", err)
	}
	afterOutage, _ := p.Latest(ctx)
	requireUnavailableSnapshot(t, afterOutage)
	if _, err := db.Exec(`UPDATE request_records SET session_hash=? WHERE request_id=?`, first.Binding.SessionHash, first.RequestID); err != nil {
		t.Fatal(err)
	}
	if err := p.generateRoutingSnapshot(ctx, at.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	recovered, _ := p.Latest(ctx)
	if recovered.DataState != control.DataStateReady || len(recovered.Sessions) != 1 {
		t.Fatalf("restored rows did not recover: %+v", recovered)
	}
}

// Only an ordinary read outage may reuse accepted history. Schema/aggregate
// corruption and the existing bounds stay fail-closed without grace; an
// unclassified driver failure is the store's outage class.
func TestSnapshotHistoryGraceClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"internal timeout", &store.Error{Code: store.CodeSnapshotTimeout}, true},
		{"raw driver failure", errors.New("database is closed"), true},
		{"malformed row", &store.Error{Code: store.CodeSchemaMalformed}, false},
		{"aggregate overflow", &store.Error{Code: store.CodeSnapshotOverflow}, false},
		{"not a database", &store.Error{Code: store.CodeNotADatabase}, false},
		{"missing snapshot pool", &store.Error{Code: store.CodeOpenFailed}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := snapshotHistoryGraceEligible(tc.err); got != tc.want {
				t.Fatalf("grace eligible = %v, want %v for %v", got, tc.want, tc.err)
			}
		})
	}
}

// A successful read whose incremental usage cache is still cold reports no UTC
// day. The snapshot must omit usage rather than publish a zero-valued today.
func TestSnapshotSuccessfulReadWithoutUsageDayOmitsUsage(t *testing.T) {
	p, _, _, _ := hotProducer(t)
	now := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
	view, s := p.captureRoutingStatic(now)
	s.Sequence = "1"
	projected := p.projectRoutingSnapshotHistory(view, s, store.RoutingSnapshotData{UsageTodayOmitted: true, RouteStats: []store.RouteStats{}, RouteStatsWindowSeconds: 900, Providers: []store.ProviderDayStats{}})
	if projected.DataState != control.DataStateReady || projected.UsageTodayUTC != nil || projected.Counts.SessionsTotal == nil || projected.Counts.RequestsRetainedTotal == nil {
		t.Fatalf("cold usage cache published a false today: %+v", projected)
	}
}
