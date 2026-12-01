package store

import (
	"context"
	"math"
	"path/filepath"
	"testing"
)

// Preserve the independent no-rounding/frozen association/null proofs. Legacy
// expense-group and snapshot list assertions disappeared with their schema.
func TestTurnMetadataFullInt64AndFrozenTuples(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	ctx := context.Background()
	for i := 1; i <= 101; i++ {
		in := hotInput(i)
		in.SelectionGeneration = math.MaxInt64
		if i%2 == 0 {
			in.Binding.ProviderID = "b"
			in.UpstreamModel = "deepseek/b"
		}
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		finish := int64(2000)
		if err := s.Complete(ctx, Completion{RequestID: in.RequestID, FinishedAtMS: &finish, Status: "completed", CommitState: "yes"}); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	s = openTestStore(t, path)
	if countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 101 {
		t.Fatal("metadata totals lost")
	}
	for i := 1; i <= 101; i++ {
		r, err := s.LoadTurnRequest(ctx, hotInput(i).RequestID)
		if err != nil {
			t.Fatal(err)
		}
		provider, model := "a", "deepseek/a"
		if i%2 == 0 {
			provider, model = "b", "deepseek/b"
		}
		if r.ProviderID != provider || r.UpstreamModel != model || r.SelectionGeneration != math.MaxInt64 || r.PromptTokens != nil || r.CachedTokens != nil || r.OutputTokens != nil || r.UsageState != nil {
			t.Fatal("tuple/precision/unknown changed")
		}
	}
}
