package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRouteStatsIncludedInSnapshot(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	in := hotInput(1)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(context.Background(), Completion{RequestID: in.RequestID, Status: "completed", CommitState: "yes", FinishedAtMS: int64Ptr(2000)}); err != nil {
		t.Fatal(err)
	}
	d, err := s.ReadRoutingSnapshot(context.Background(), 3000)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.RouteStats) != 1 || d.RouteStats[0].Requests != 1 || d.RouteStatsWindowSeconds != 900 || d.RouteStatsTruncated {
		t.Fatalf("route aggregates absent: %+v", d)
	}
}

func statsCompletion(in TurnStartInput) Completion {
	return Completion{RequestID: in.RequestID, Status: "completed", CommitState: "yes", FinishedAtMS: int64Ptr(in.StartedAtMS + 1000), DurationMS: int64Ptr(1000), TTFTMS: int64Ptr(800), Usage: CompletionUsage{PromptTokens: int64Ptr(100), CachedTokens: int64Ptr(75), OutputTokens: int64Ptr(20), State: ptrStoreString("complete")}}
}

func TestRouteStatsWindowBoundariesAndEndedOnly(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	const now = int64(1_800_000)
	for i, at := range []int64{now - 900_001, now - 900_000, now, now + 1, now - 1, now - 2} {
		in := hotInput(i + 1)
		in.StartedAtMS = at
		if err := s.StartTurn(context.Background(), in); err != nil {
			t.Fatal(err)
		}
		if i == 4 {
			continue
		}
		if i == 5 {
			// Startup recovery is an ended request without a fabricated finished time.
			if err := s.RecoverInterrupted(context.Background()); err != nil {
				t.Fatal(err)
			}
			// Keep request 5 inflight to isolate it from the recovery fixture.
			if _, err := s.db.Exec(`UPDATE request_records SET status='inflight', recovered_at_ms=NULL WHERE request_id=?`, hotInput(5).RequestID); err != nil {
				t.Fatal(err)
			}
			continue
		}
		c := statsCompletion(in)
		if err := s.Complete(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	d, err := s.ReadRoutingSnapshot(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	want := []RouteStats{{EndpointID: "deepseek", ProviderID: "a", ModelID: "deepseek-v4.1-flash", Requests: 3, UsageCompleteRequests: 2, PromptTokens: 200, CachedTokens: 150, SpeedRequests: 2, SpeedOutputTokens: 40, GenerationMS: 400}}
	if !reflect.DeepEqual(d.RouteStats, want) {
		t.Fatalf("got %+v want %+v", d.RouteStats, want)
	}
}

func TestRouteStatsUsageAndSpeedFilters(t *testing.T) {
	for _, tc := range []struct {
		name            string
		mutate          func(*Completion)
		complete, speed int64
	}{
		{"success_200ms", func(c *Completion) {}, 1, 1},
		{"failed", func(c *Completion) { c.Status = "failed" }, 1, 0},
		{"cancelled", func(c *Completion) { c.Status = "cancelled" }, 1, 0},
		{"partial", func(c *Completion) { c.Usage.State = ptrStoreString("partial") }, 0, 0},
		{"missing", func(c *Completion) { c.Usage.State = ptrStoreString("missing") }, 0, 0},
		{"invalid", func(c *Completion) { c.Usage.State = ptrStoreString("invalid") }, 0, 0},
		{"null_state", func(c *Completion) { c.Usage.State = nil }, 0, 0},
		{"null_prompt", func(c *Completion) { c.Usage.PromptTokens = nil }, 0, 0},
		{"null_cached", func(c *Completion) { c.Usage.CachedTokens = nil }, 0, 0},
		{"null_output", func(c *Completion) { c.Usage.OutputTokens = nil }, 0, 0},
		{"no_ttft", func(c *Completion) { c.TTFTMS = nil }, 1, 0},
		{"no_duration", func(c *Completion) { c.DurationMS = nil }, 1, 0},
		{"zero_output", func(c *Completion) { c.Usage.OutputTokens = int64Ptr(0) }, 1, 0},
		{"199ms", func(c *Completion) { c.TTFTMS = int64Ptr(801) }, 1, 0},
		{"ttft_exceeds_duration", func(c *Completion) { c.TTFTMS = int64Ptr(1001) }, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			in := hotInput(1)
			if err := s.StartTurn(context.Background(), in); err != nil {
				t.Fatal(err)
			}
			c := statsCompletion(in)
			tc.mutate(&c)
			if err := s.Complete(context.Background(), c); err != nil {
				t.Fatal(err)
			}
			d, err := s.ReadRoutingSnapshot(context.Background(), 3000)
			if err != nil {
				t.Fatal(err)
			}
			want := RouteStats{EndpointID: "deepseek", ProviderID: "a", ModelID: "deepseek-v4.1-flash", Requests: 1, UsageCompleteRequests: tc.complete, PromptTokens: 100 * tc.complete, CachedTokens: 75 * tc.complete, SpeedRequests: tc.speed, SpeedOutputTokens: 20 * tc.speed, GenerationMS: 200 * tc.speed}
			if len(d.RouteStats) != 1 || d.RouteStats[0] != want {
				t.Fatalf("got %+v want %+v", d.RouteStats, want)
			}
		})
	}
}

func TestRouteStatsTupleGroupingAndAdditiveCounts(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	for i, tuple := range [][3]string{{"z", "a", "m"}, {"a", "b", "m"}, {"a", "a", "z"}, {"a", "a", "m"}, {"a", "a", "m"}} {
		in := hotInput(i + 1)
		in.Binding.EndpointID, in.Binding.ProviderID, in.Binding.ModelID = tuple[0], tuple[1], tuple[2]
		if err := s.StartTurn(context.Background(), in); err != nil {
			t.Fatal(err)
		}
		c := statsCompletion(in)
		if i == 4 {
			c.Usage.PromptTokens = int64Ptr(900)
			c.Usage.CachedTokens = int64Ptr(9)
			c.Usage.OutputTokens = int64Ptr(60)
			c.DurationMS = int64Ptr(1800)
		}
		if err := s.Complete(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	d, err := s.ReadRoutingSnapshot(context.Background(), 3000)
	if err != nil {
		t.Fatal(err)
	}
	want := []RouteStats{
		{EndpointID: "a", ProviderID: "a", ModelID: "m", Requests: 2, UsageCompleteRequests: 2, PromptTokens: 1000, CachedTokens: 84, SpeedRequests: 2, SpeedOutputTokens: 80, GenerationMS: 1200},
		{EndpointID: "a", ProviderID: "a", ModelID: "z", Requests: 1, UsageCompleteRequests: 1, PromptTokens: 100, CachedTokens: 75, SpeedRequests: 1, SpeedOutputTokens: 20, GenerationMS: 200},
		{EndpointID: "a", ProviderID: "b", ModelID: "m", Requests: 1, UsageCompleteRequests: 1, PromptTokens: 100, CachedTokens: 75, SpeedRequests: 1, SpeedOutputTokens: 20, GenerationMS: 200},
		{EndpointID: "z", ProviderID: "a", ModelID: "m", Requests: 1, UsageCompleteRequests: 1, PromptTokens: 100, CachedTokens: 75, SpeedRequests: 1, SpeedOutputTokens: 20, GenerationMS: 200},
	}
	if !reflect.DeepEqual(d.RouteStats, want) {
		t.Fatalf("got %+v want %+v", d.RouteStats, want)
	}
	var requests, prompt, cached, output, generation int64
	for _, r := range d.RouteStats {
		requests += r.Requests
		prompt += r.PromptTokens
		cached += r.CachedTokens
		output += r.SpeedOutputTokens
		generation += r.GenerationMS
	}
	if requests != 5 || prompt != 1300 || cached != 309 || output != 140 || generation != 1800 {
		t.Fatal("nonadditive counters")
	}
}

func TestRouteStatsCapAndIndex(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	for i := 201; i >= 1; i-- {
		if i == 1 {
			d, err := s.ReadRoutingSnapshot(context.Background(), 3000)
			if err != nil || len(d.RouteStats) != 200 || d.RouteStatsTruncated {
				t.Fatalf("exactly200 %+v %v", d, err)
			}
		}
		in := hotInput(i)
		in.Binding.ModelID = fmt.Sprintf("m%03d", i)
		if err := s.StartTurn(context.Background(), in); err != nil {
			t.Fatal(err)
		}
		if err := s.Complete(context.Background(), statsCompletion(in)); err != nil {
			t.Fatal(err)
		}
	}
	d, err := s.ReadRoutingSnapshot(context.Background(), 3000)
	if err != nil || len(d.RouteStats) != 200 || !d.RouteStatsTruncated || d.RouteStats[0].ModelID != "m001" || d.RouteStats[199].ModelID != "m200" {
		t.Fatalf("cap/sort %+v %v", d, err)
	}
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+routeStatsSQL, int64(0), int64(3000))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "USING INDEX idx_request_records_started_at (started_at_ms>? AND started_at_ms<?)") {
		t.Fatal("time index not used:", plan)
	}
	if !strings.Contains(plan, "USING INDEX idx_request_attempts_started_at (started_at_ms>? AND started_at_ms<?)") {
		t.Fatal("attempt time index not used:", plan)
	}
	t.Log(plan)
}

func TestRouteStatsSharesSnapshotTransaction(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	in := hotInput(1)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM request_records`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, statsCompletion(in)); err != nil {
		t.Fatal(err)
	}
	d, err := s.readRoutingProjection(ctx, tx, 3000)
	if err != nil || len(d.RouteStats) != 0 || d.RecentRequests[0].Status != "inflight" {
		t.Fatalf("mixed snapshots %+v %v", d, err)
	}
	d, err = s.ReadRoutingSnapshot(ctx, 3000)
	if err != nil || len(d.RouteStats) != 1 {
		t.Fatalf("new snapshot %+v %v", d, err)
	}
}

func TestRouteStatsOverflowAndInt64Availability(t *testing.T) {
	// Previous-day rows are inside the 15-minute window but outside day stats,
	// proving route SUM errors use the existing availability classification.
	const now = int64(86_400_000)
	for _, field := range []string{"prompt_tokens", "output_tokens", "duration_ms"} {
		t.Run(field, func(t *testing.T) {
			s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			for i := 1; i <= 2; i++ {
				in := hotInput(i)
				in.StartedAtMS = now - 1000
				if err := s.StartTurn(context.Background(), in); err != nil {
					t.Fatal(err)
				}
				c := statsCompletion(in)
				c.TTFTMS = int64Ptr(0)
				switch field {
				case "prompt_tokens":
					c.Usage.PromptTokens = int64Ptr(math.MaxInt64)
				case "output_tokens":
					c.Usage.OutputTokens = int64Ptr(math.MaxInt64)
				case "duration_ms":
					c.DurationMS = int64Ptr(math.MaxInt64)
				}
				if err := s.Complete(context.Background(), c); err != nil {
					t.Fatal(err)
				}
				if i == 1 {
					d, err := s.ReadRoutingSnapshot(context.Background(), now)
					if err != nil || len(d.RouteStats) != 1 {
						t.Fatalf("legal int64 rejected %+v %v", d, err)
					}
				}
			}
			d, err := s.ReadRoutingSnapshot(context.Background(), now)
			requireCode(t, err, CodeSnapshotOverflow)
			if len(d.RouteStats) != 0 || len(d.Bindings) != 0 {
				t.Fatal("partial snapshot escaped on overflow")
			}
		})
	}
}

func TestRouteStatsRejectsOldCorruptAggregateScalars(t *testing.T) {
	const now = int64(86_400_000)
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	for i := 1; i <= 60; i++ {
		in := hotInput(i)
		in.StartedAtMS = now - 1000 + int64(i)
		if err := s.StartTurn(context.Background(), in); err != nil {
			t.Fatal(err)
		}
		if err := s.Complete(context.Background(), statsCompletion(in)); err != nil {
			t.Fatal(err)
		}
	}
	// The damaged row is outside recent_requests and UTC-day stats.
	for _, assignment := range []string{
		`endpoint_id='Bad'`, `endpoint_id=x'61'`, `endpoint_id=printf('%1000000s','PRIVATE_SENTINEL')`,
		`provider_id='Bad'`, `model_id='Bad'`, `model_id=x'61'`, `model_id=printf('%1000000s','PRIVATE_SENTINEL')`,
		`usage_state='wrong'`, `prompt_tokens=1.5`, `cached_tokens=-1`, `prompt_tokens=1,cached_tokens=2`,
		`duration_ms=1.5`, `ttft_ms=-1`, `finished_at_ms=x'31'`, `status='wrong'`,
	} {
		t.Run(assignment, func(t *testing.T) {
			corruptHotRow(t, path, struct{ table, set string }{"request_records", `endpoint_id='deepseek',provider_id='a',model_id='deepseek-v4.1-flash',usage_state='complete',prompt_tokens=100,cached_tokens=75,duration_ms=1000,ttft_ms=800,finished_at_ms=86400000,status='completed' WHERE request_id='00000000000000000000000000000001'`})
			corruptHotRow(t, path, struct{ table, set string }{"request_records", assignment + ` WHERE request_id='00000000000000000000000000000001'`})
			_, err := s.ReadRoutingSnapshot(context.Background(), now)
			requireCode(t, err, CodeSchemaMalformed)
			if strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
				t.Fatal("unsafe aggregate error")
			}
		})
	}
}
