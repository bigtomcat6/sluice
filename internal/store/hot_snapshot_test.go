package store

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const millisPerUTCDay = int64(24 * 60 * 60 * 1000)

func TestHotRoutingSnapshotDayAndUnknown(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	now := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC).UnixMilli()
	for i, tokens := range [][2]int64{{10, 5}, {30, 15}, {-1, -1}, {90, 45}} {
		in := hotInput(i + 1)
		in.StartedAtMS = now
		in.Binding.CreatedAtMS = now
		in.Binding.LastActivityAtMS = now
		if i == 3 {
			in.StartedAtMS -= millisPerUTCDay
			in.Binding.ProviderID = "historic"
		}
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		state, finished, output := "missing", in.StartedAtMS+1, int64(2)
		c := Completion{RequestID: in.RequestID, Status: "completed", CommitState: "yes", FinishedAtMS: &finished, Usage: CompletionUsage{State: &state}}
		if tokens[0] >= 0 {
			state = "complete"
			c.Usage = CompletionUsage{PromptTokens: &tokens[0], CachedTokens: &tokens[1], OutputTokens: &output, State: &state}
		}
		if err := s.Complete(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ReadRoutingSnapshot(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.UsageDay != "2026-10-07" || got.SessionsTotal != 1 || got.RequestsRetainedTotal != 4 || len(got.RecentRequests) != 4 || len(got.Providers) != 1 {
		t.Fatalf("wrong projection: %+v", got)
	}
	a := got.Providers[0]
	if a.ProviderID != "a" || a.Requests != 3 || a.Errors != 0 || a.CompleteUsageRequests != 2 || a.UnknownUsageRequests != 1 || a.PromptTokens != 40 || a.CachedTokens != 20 || a.OutputTokens != 4 {
		t.Fatalf("unknown counted as zero or wrong day: %+v", a)
	}
	got.RecentRequests[0].ProviderID = "mutated"
	again, err := s.ReadRoutingSnapshot(ctx, now)
	if err != nil || again.RecentRequests[0].ProviderID == "mutated" {
		t.Fatal("projection borrowed memory", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.ReadRoutingSnapshot(cancelled, now); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation lost", err)
	}
}

func TestHotRoutingSnapshotHistoryCorruptionAndReadTimeout(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	for i := 1; i <= 60; i++ {
		in := hotInput(i)
		in.StartedAtMS = int64(i)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`PRAGMA ignore_check_constraints=ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE request_records SET provider_id=? WHERE request_id=?`, strings.Repeat("PRIVATE_SENTINEL", 1000), hotInput(1).RequestID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadRoutingSnapshot(ctx, 1000); err == nil {
		t.Fatal("old corruption outside newest 50 was trusted")
	}
	holdSnapshotPool(t, s)
	started := time.Now()
	_, err := s.ReadRoutingSnapshot(ctx, 1000)
	requireCode(t, err, CodeSnapshotTimeout)
	if time.Since(started) > 3*time.Second {
		t.Fatal("read pool wait not bounded")
	}
}

func TestHotRoutingSnapshotEveryOldAggregateScalar(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	for i := 1; i <= 60; i++ {
		in := hotInput(i)
		in.StartedAtMS = int64(i)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`PRAGMA ignore_check_constraints=ON`); err != nil {
		t.Fatal(err)
	}
	for _, assignment := range []string{
		`provider_id='Bad'`, `provider_id=x'61'`, `provider_id=printf('%1000000s','PRIVATE_SENTINEL')`,
		`status='not-a-status'`, `status=x'6661696c6564'`, `usage_state=x'636f6d706c657465'`, `usage_state='wrong'`,
		`prompt_tokens=1.5`, `prompt_tokens=x'31'`, `prompt_tokens=-1`, `cached_tokens=-1`, `output_tokens=1.5`,
		`prompt_tokens=1,cached_tokens=2,usage_state='missing'`, `started_at_ms=1.5`,
		`prompt_tokens=1.5,cached_tokens=0,output_tokens=0,usage_state='complete'`,
	} {
		t.Run(assignment, func(t *testing.T) {
			if _, err := s.db.Exec(`UPDATE request_records SET provider_id='a',status='inflight',usage_state=NULL,prompt_tokens=NULL,cached_tokens=NULL,output_tokens=NULL,started_at_ms=1 WHERE request_id=?`, hotInput(1).RequestID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE request_records SET `+assignment+` WHERE request_id=?`, hotInput(1).RequestID); err != nil {
				t.Fatal(err)
			}
			_, err := s.ReadRoutingSnapshot(ctx, 1000)
			requireCode(t, err, CodeSchemaMalformed)
		})
	}
}

func TestHotRoutingSnapshotUTCAndTerminalErrors(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	day := time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC).UnixMilli()
	for i, status := range []string{"failed", "cancelled", "inflight", "completed"} {
		in := hotInput(i + 1)
		in.StartedAtMS = day
		if i == 3 {
			in.StartedAtMS = day + millisPerUTCDay
		}
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		if status != "inflight" {
			finished := in.StartedAtMS + 1
			if err := s.Complete(ctx, Completion{RequestID: in.RequestID, Status: status, CommitState: "no", FinishedAtMS: &finished, Usage: CompletionUsage{State: ptrStoreString("missing")}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	d, err := s.ReadRoutingSnapshot(ctx, day+1)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Providers) != 1 || d.Providers[0].Requests != 3 || d.Providers[0].Errors != 2 || d.Providers[0].UnknownUsageRequests != 3 {
		t.Fatal("range/terminal errors", d.Providers)
	}
	if err := s.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	d, err = s.ReadRoutingSnapshot(ctx, day+1)
	if err != nil || d.Providers[0].Errors != 3 {
		t.Fatal("interrupted not counted", err)
	}
}
func ptrStoreString(s string) *string { return &s }

func TestHotRoutingSnapshotMissingBindingHistoryAndNullableRates(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	for i, usage := range [][2]int64{{0, 0}, {10, 0}, {-1, -1}} {
		in := hotInput(i + 1)
		in.Binding.ProviderID = []string{"zero", "known-zero", "unknown"}[i]
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		finished, output, state := int64(2000), int64(0), "missing"
		c := Completion{RequestID: in.RequestID, FinishedAtMS: &finished, Status: "completed", CommitState: "yes", Usage: CompletionUsage{State: &state}}
		if usage[0] >= 0 {
			state = "complete"
			c.Usage = CompletionUsage{PromptTokens: &usage[0], CachedTokens: &usage[1], OutputTokens: &output, State: &state}
		}
		if err := s.Complete(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`DELETE FROM session_bindings`); err != nil {
		t.Fatal(err)
	}
	d, err := s.ReadRoutingSnapshot(ctx, 1000)
	if err != nil || d.SessionsTotal != 0 || len(d.Bindings) != 0 || d.RequestsRetainedTotal != 3 || len(d.Providers) != 3 {
		t.Fatal("missing binding lost history", err)
	}
	for _, p := range d.Providers {
		if p.ProviderID == "unknown" && p.UnknownUsageRequests != 1 || p.ProviderID != "unknown" && p.CompleteUsageRequests != 1 {
			t.Fatal("null usage confused with zero")
		}
	}
}

func TestHotRoutingSnapshotOverflowAndInflight(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		in := hotInput(i)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		if i == 3 {
			continue
		}
		prompt, cached, output, finished, state := int64(math.MaxInt64), int64(0), int64(0), int64(2000), "complete"
		if err := s.Complete(ctx, Completion{RequestID: in.RequestID, Status: "failed", CommitState: "no", FinishedAtMS: &finished, Usage: CompletionUsage{PromptTokens: &prompt, CachedTokens: &cached, OutputTokens: &output, State: &state}}); err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.ReadRoutingSnapshot(ctx, 1000)
	requireCode(t, err, CodeSnapshotOverflow)
}
