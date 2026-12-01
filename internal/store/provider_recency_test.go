package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestProviderRecencyCountsCompletedAttemptsAndLegacyRows(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "provider-recency.db"))
	ctx := context.Background()
	revision := strings.Repeat("b", 64)

	start := func(label, provider, model string, at int64) {
		t.Helper()
		if err := s.StartTurn(ctx, TurnStartInput{
			RequestID: testID(label),
			Binding: TurnBinding{
				SessionHash: testHash(label), EndpointID: "deepseek", ProviderID: provider, ModelID: model,
				CreatedAtMS: at, LastActivityAtMS: at,
			},
			UpstreamModel: "vendor/model", ConfigRevision: revision, TurnKind: "new_turn", Decision: "new_session",
			SelectionGeneration: 1, StartedAtMS: at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	complete := func(label, status string, at int64) {
		t.Helper()
		finished := at + 1
		var code *string
		if status == "failed" {
			value := "upstream_error"
			code = &value
		}
		if err := s.Complete(ctx, Completion{RequestID: testID(label), FinishedAtMS: &finished, Status: status, CommitState: "no", ErrorCode: code}); err != nil {
			t.Fatal(err)
		}
	}
	attempt := func(label, provider, model string, parentAt, attemptAt int64, status string) {
		t.Helper()
		start(label, "parent", model, parentAt)
		if err := s.StartAttempt(ctx, AttemptStart{
			RequestID: testID(label), Number: 1, ProviderID: provider, ModelID: model,
			UpstreamModel: "vendor/model", ConfigRevision: revision, StartedAtMS: attemptAt, Reason: "initial",
		}); err != nil {
			t.Fatal(err)
		}
		finished := attemptAt + 1
		var code *string
		if status == "failed" {
			value := "upstream_error"
			code = &value
		}
		if err := s.FinishAttempt(ctx, AttemptOutcome{RequestID: testID(label), Number: 1, FinishedAtMS: finished, Status: status, CommitState: "no", ErrorCode: code}); err != nil {
			t.Fatal(err)
		}
		complete(label, status, parentAt+2)
	}

	// One attempt-free completed legacy row, one failed legacy row that must not
	// count, and completed/failed attempt rows. The failed attempt's provider
	// and model never appear; the completed attempt's parent must not appear as
	// a second legacy row.
	start("legacy-completed", "a", "m1", 1000)
	complete("legacy-completed", "completed", 1000)
	start("legacy-failed", "a", "m1", 9000)
	complete("legacy-failed", "failed", 9000)
	attempt("attempt-completed-old", "b", "m2", 3000, 4000, "completed")
	attempt("attempt-failed", "c", "m3", 5000, 6000, "failed")
	attempt("attempt-completed-new", "b", "m2", 7000, 8000, "completed")

	rows, oldest, truncated, err := s.ProviderRecency(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if truncated {
		t.Fatal("small result was truncated")
	}
	want := []ProviderRecencyRow{{Model: "m2", Provider: "b", LastUsedMS: 8000}, {Model: "m1", Provider: "a", LastUsedMS: 1000}}
	if len(rows) != len(want) {
		t.Fatalf("rows=%+v want=%+v", rows, want)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Fatalf("row %d=%+v want=%+v", i, rows[i], want[i])
		}
	}
	if oldest == nil || *oldest != 1000 {
		t.Fatalf("oldest=%v want 1000", oldest)
	}

	rows, oldest, truncated, err = s.ProviderRecency(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated || len(rows) != 1 || rows[0] != want[0] || oldest == nil || *oldest != 1000 {
		t.Fatalf("limit/truncated rows=%+v oldest=%v truncated=%v", rows, oldest, truncated)
	}
}
