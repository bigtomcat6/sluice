package store

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestTurnRequiresExplicitModel(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	in := hotInput(1)
	in.Binding.ModelID = ""
	requireCode(t, s.StartTurn(context.Background(), in), CodeInvalidInput)
	if countRows(t, s, `SELECT COUNT(*) FROM session_bindings`)+countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 0 {
		t.Fatal("missing model mutated metadata")
	}
}

func TestTurnModelRoundTripAndFrozenHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	ctx := context.Background()
	a, b := hotInput(1), hotInput(2)
	a.Binding.ModelID = "qwen3-coder"
	b.Binding.ModelID = "0" + strings.Repeat("-", 63)
	b.Decision, b.TurnKind = "cache_expired", "continuation"
	b.Binding.CreatedAtMS, b.Binding.LastActivityAtMS = 2000, 2000
	for _, in := range []TurnStartInput{a, b} {
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Complete(ctx, Completion{RequestID: a.RequestID, Status: "completed", CommitState: "yes", FinishedAtMS: int64Ptr(3000)}); err != nil {
		t.Fatal(err)
	}
	// A duplicate request must roll back a model change as well as provider/activity.
	bad := b
	bad.Binding.ModelID = "wrong"
	requireCode(t, s.StartTurn(ctx, bad), CodeRequestExists)
	s.Close()
	s = openTestStore(t, path)
	binding, err := s.LoadTurnBinding(ctx, a.Binding.SessionHash, a.Binding.EndpointID)
	if err != nil || binding.ModelID != b.Binding.ModelID || binding.CreatedAtMS != 1000 {
		t.Fatalf("binding: %+v %v", binding, err)
	}
	for _, in := range []TurnStartInput{a, b} {
		r, err := s.LoadTurnRequest(ctx, in.RequestID)
		if err != nil || r.ModelID != in.Binding.ModelID || r.Decision != in.Decision {
			t.Fatalf("history: %+v %v", r, err)
		}
	}
	d, err := s.ReadRoutingSnapshot(ctx, 3000)
	if err != nil || len(d.Bindings) != 1 || d.Bindings[0].ModelID != b.Binding.ModelID || len(d.RecentRequests) != 2 || d.RecentRequests[0].ModelID != a.Binding.ModelID || d.RecentRequests[1].ModelID != b.Binding.ModelID {
		t.Fatalf("snapshot lost models: %+v %v", d, err)
	}
}

func TestTurnModelValidation(t *testing.T) {
	for _, model := range []string{"", "Bad", "-bad", "a/b", "a\x00b", "é", strings.Repeat("a", 65)} {
		t.Run(model, func(t *testing.T) {
			s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			in := hotInput(1)
			in.Binding.ModelID = model
			requireCode(t, s.StartTurn(context.Background(), in), CodeInvalidInput)
			if countRows(t, s, `SELECT COUNT(*) FROM session_bindings`)+countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 0 {
				t.Fatal("invalid model wrote rows")
			}
		})
	}
}

func TestStartTurnBatchMatchesPerTurnAndRollsBackWholeBatch(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	var ins []TurnStartInput
	for i := 1; i <= 64; i++ {
		in := hotInput(i)
		in.Binding.SessionHash = fmt.Sprintf("%064x", i)
		in.Binding.ProviderID = fmt.Sprintf("p%d", i%4)
		in.UpstreamModel = fmt.Sprintf("upstream/%d", i)
		ins = append(ins, in)
	}
	if err := s.StartTurnBatch(ctx, ins); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM session_bindings`); n != len(ins) {
		t.Fatalf("bindings = %d", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM request_records`); n != len(ins) {
		t.Fatalf("requests = %d", n)
	}
	for _, in := range ins {
		r, err := s.LoadTurnRequest(ctx, in.RequestID)
		if err != nil || r.Status != "inflight" || r.ProviderID != in.Binding.ProviderID || r.UpstreamModel != in.UpstreamModel || r.ModelID != in.Binding.ModelID {
			t.Fatalf("batch row differs from StartTurn: %+v %v", r, err)
		}
		b, err := s.LoadTurnBinding(ctx, in.Binding.SessionHash, in.Binding.EndpointID)
		if err != nil || b.ProviderID != in.Binding.ProviderID || b.CreatedAtMS != in.Binding.CreatedAtMS {
			t.Fatalf("batch binding differs: %+v %v", b, err)
		}
	}
	// A same-session batch keeps the StartTurn order: the last turn owns the
	// head and the MAX activity, exactly as sequential calls would.
	shared := hotInput(200)
	if err := s.StartTurnBatch(ctx, []TurnStartInput{shared, nextTurn(shared, 201)}); err != nil {
		t.Fatal(err)
	}
	binding, err := s.LoadTurnBinding(ctx, shared.Binding.SessionHash, shared.Binding.EndpointID)
	if err != nil || binding.ProviderID != shared.Binding.ProviderID || binding.CreatedAtMS != shared.Binding.CreatedAtMS {
		t.Fatalf("shared binding: %+v %v", binding, err)
	}
	// Any failure rolls back the whole batch, including rows already written
	// inside it.
	dup := hotInput(300)
	dup.RequestID = ins[0].RequestID
	err = s.StartTurnBatch(ctx, []TurnStartInput{hotInput(301), dup})
	requireCode(t, err, CodeRequestExists)
	if n := countRows(t, s, `SELECT COUNT(*) FROM request_records`); n != len(ins)+2 {
		t.Fatalf("failed batch committed a prefix: %d", n)
	}
	// Validation happens before the transaction opens, so no prefix is written.
	invalid := hotInput(400)
	invalid.SelectionGeneration = 0
	err = s.StartTurnBatch(ctx, []TurnStartInput{hotInput(401), invalid})
	requireCode(t, err, CodeInvalidInput)
	if n := countRows(t, s, `SELECT COUNT(*) FROM request_records`); n != len(ins)+2 {
		t.Fatalf("invalid batch wrote rows: %d", n)
	}
	// StartTurn still writes the same shape on its own path.
	if err := s.StartTurn(ctx, hotInput(500)); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM request_records`); n != len(ins)+3 {
		t.Fatalf("single turn regressed: %d", n)
	}
}

func nextTurn(prev TurnStartInput, n int) TurnStartInput {
	next := prev
	next.RequestID = fmt.Sprintf("%032x", n)
	next.Binding.LastActivityAtMS = prev.Binding.LastActivityAtMS + int64(n)
	next.StartedAtMS = prev.StartedAtMS + int64(n)
	return next
}

func TestDeleteEndpointRoutingStateAtomicAndLateCompletion(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	a, b := hotInput(1), hotInput(2)
	b.Binding.EndpointID = "other"
	for _, in := range []TurnStartInput{a, b} {
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		if err := s.PutEndpointSelection(ctx, EndpointSelection{in.Binding.EndpointID, "a", 1, 1000}); err != nil {
			t.Fatal(err)
		}
	}
	before := migrationState(t, s, 3)
	mustExec(t, s, `CREATE TRIGGER fail_delete BEFORE DELETE ON session_bindings BEGIN SELECT RAISE(ABORT,'PRIVATE_SENTINEL'); END`)
	err := s.DeleteEndpointRoutingState(ctx, "deepseek")
	requireCode(t, err, CodeTelemetryUnavailable)
	if strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
		t.Fatal("unsafe error")
	}
	mustExec(t, s, `DROP TRIGGER fail_delete`)
	if !reflect.DeepEqual(before, migrationState(t, s, 3)) {
		t.Fatal("cleanup failure partially committed")
	}
	for i := 0; i < 2; i++ {
		if err := s.DeleteEndpointRoutingState(ctx, "deepseek"); err != nil {
			t.Fatal(err)
		}
	}
	requireCode(t, s.DeleteEndpointRoutingState(ctx, "Bad"), CodeInvalidInput)
	if countRows(t, s, `SELECT COUNT(*) FROM session_bindings`) != 1 || countRows(t, s, `SELECT COUNT(*) FROM endpoint_selection`) != 1 || countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 2 {
		t.Fatal("wrong cleanup scope")
	}
	if err := s.Complete(ctx, Completion{RequestID: a.RequestID, Status: "completed", CommitState: "yes", FinishedAtMS: int64Ptr(4000)}); err != nil {
		t.Fatal(err)
	}
	_, err = s.LoadTurnBinding(ctx, a.Binding.SessionHash, "deepseek")
	requireCode(t, err, CodeBindingNotFound)
	// Reusing a link name starts fresh, without changing old history.
	c := hotInput(3)
	c.Binding.ModelID, c.Binding.ProviderID = "new-model", "new-provider"
	if err := s.StartTurn(ctx, c); err != nil {
		t.Fatal(err)
	}
	r, err := s.LoadTurnRequest(ctx, a.RequestID)
	if err != nil || r.ModelID != a.Binding.ModelID || r.ProviderID != "a" || r.Status != "completed" {
		t.Fatalf("history changed %+v %v", r, err)
	}
}
