package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestTurnInputBoundaryRejectsWithoutMutation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*TurnStartInput)
	}{
		{"request", func(in *TurnStartInput) { in.RequestID = "raw session" }},
		{"request uppercase", func(in *TurnStartInput) { in.RequestID = strings.Repeat("A", 32) }},
		{"hash", func(in *TurnStartInput) { in.Binding.SessionHash = strings.Repeat("g", 64) }},
		{"endpoint", func(in *TurnStartInput) { in.Binding.EndpointID = "-bad" }},
		{"provider", func(in *TurnStartInput) { in.Binding.ProviderID = strings.Repeat("a", 65) }},
		{"model empty", func(in *TurnStartInput) { in.UpstreamModel = "" }},
		{"model size", func(in *TurnStartInput) { in.UpstreamModel = strings.Repeat("x", 257) }},
		{"model Unicode", func(in *TurnStartInput) { in.UpstreamModel = "é" }},
		{"model control", func(in *TurnStartInput) { in.UpstreamModel = "a\x00b" }},
		{"revision", func(in *TurnStartInput) { in.ConfigRevision = strings.Repeat("A", 64) }},
		{"turn", func(in *TurnStartInput) { in.TurnKind = "guess" }},
		{"decision", func(in *TurnStartInput) { in.Decision = "retry" }},
		{"generation", func(in *TurnStartInput) { in.SelectionGeneration = 0 }},
		{"start", func(in *TurnStartInput) { in.StartedAtMS = -1 }},
		{"created", func(in *TurnStartInput) { in.Binding.CreatedAtMS = -1 }},
		{"activity", func(in *TurnStartInput) { in.Binding.LastActivityAtMS = -1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			in := hotInput(1)
			tc.mutate(&in)
			err := s.StartTurn(context.Background(), in)
			requireCode(t, err, CodeInvalidInput)
			if countRows(t, s, `SELECT COUNT(*) FROM session_bindings`)+countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 0 {
				t.Fatal("invalid input mutated rows")
			}
		})
	}
}

// Bypass CHECK only on a foreign connection; every read must validate SQLite
// storage class, byte bounds and domain values without reflecting the row.
var hotCorruptions = []struct{ table, set string }{
	{"endpoint_selection", "provider_id=x'61'"}, {"endpoint_selection", "generation=1.5"},
	{"endpoint_selection", "selected_at_ms=-1"}, {"endpoint_selection", "provider_id=printf('%1000000s','SENTINEL')"},
	{"session_bindings", "provider_id='Bad'"}, {"session_bindings", "provider_id=x'61'"},
	{"session_bindings", "created_at_ms=1.5"}, {"session_bindings", "last_activity_at_ms=-1"},
	{"session_bindings", "provider_id=printf('%1000000s','SENTINEL')"},
	{"session_bindings", "model_id='Bad'"}, {"session_bindings", "model_id=x'61'"},
	{"session_bindings", "model_id=printf('%1000000s','SENTINEL')"},
	{"request_records", "model_id='Bad'"}, {"request_records", "model_id=x'61'"},
	{"request_records", "model_id=printf('%1000000s','SENTINEL')"},
	{"request_records", "provider_id=x'61'"}, {"request_records", "upstream_model=x'61'"},
	{"request_records", "upstream_model=printf('%1000000s','SENTINEL')"}, {"request_records", "upstream_model=char(127)"},
	{"request_records", "config_revision=printf('%64s','g')"}, {"request_records", "selection_generation=1.5"},
	{"request_records", "session_hash=printf('%64s','g')"},
	{"request_records", "started_at_ms=-1"}, {"request_records", "dispatch_at_ms=1.5"},
	{"request_records", "first_byte_at_ms=x'30'"}, {"request_records", "duration_ms=-1"},
	{"request_records", "status='SENTINEL'"}, {"request_records", "downstream_commit_state=x'6e6f'"},
	{"request_records", "error_code='SENTINEL'"}, {"request_records", "error_code=printf('%65s','x')"},
	{"request_records", "prompt_tokens=1,cached_tokens=2"}, {"request_records", "output_tokens=-1"},
	{"request_records", "usage_state='SENTINEL'"}, {"request_records", "usage_state=x'636f6d706c657465'"},
}

func TestTurnAllDecisionsAndInputBoundaries(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	for i, tc := range []struct{ turn, decision string }{
		{"new_turn", "new_session"}, {"new_turn", "same_provider"}, {"new_turn", "follow_selection"},
		{"continuation", "turn_continuation"}, {"continuation", "forced_switch"},
		{"continuation", "follow_after_failure"}, {"continuation", "cache_expired"},
	} {
		in := hotInput(i + 1)
		in.TurnKind, in.Decision = tc.turn, tc.decision
		in.Binding.EndpointID = "a" + strings.Repeat("-", 63)
		in.Binding.ProviderID = "0" + strings.Repeat(".", 63)
		in.UpstreamModel = strings.Repeat("~", 256)
		in.Binding.CreatedAtMS, in.Binding.LastActivityAtMS, in.StartedAtMS = 0, 0, 0
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal("legal boundary rejected", err)
		}
		got, err := s.LoadTurnRequest(ctx, in.RequestID)
		if err != nil || got.TurnKind != tc.turn || got.Decision != tc.decision || got.StartedAtMS != 0 || got.UpstreamModel != in.UpstreamModel {
			t.Fatal("legal metadata lost", err)
		}
	}
}

func corruptHotRow(t *testing.T, path string, tc struct{ table, set string }) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA ignore_check_constraints=ON; UPDATE ` + tc.table + ` SET ` + tc.set); err != nil {
		t.Fatal(err)
	}
}

func TestTurnRuntimeRowGuards(t *testing.T) {
	for _, tc := range hotCorruptions {
		t.Run(tc.table+"/"+tc.set, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			s := openRawTestStore(t, path)
			ctx := context.Background()
			in := hotInput(1)
			if err := s.StartTurn(ctx, in); err != nil {
				t.Fatal(err)
			}
			if err := s.PutEndpointSelection(ctx, EndpointSelection{"deepseek", "a", 1, 0}); err != nil {
				t.Fatal(err)
			}
			corruptHotRow(t, path, tc)
			var err error
			switch tc.table {
			case "session_bindings":
				_, err = s.LoadTurnBinding(ctx, in.Binding.SessionHash, in.Binding.EndpointID)
				requireCode(t, err, CodeSchemaMalformed)
				in.RequestID = hotInput(2).RequestID
				err = s.StartTurn(ctx, in)
			case "request_records":
				_, err = s.LoadTurnRequest(ctx, in.RequestID)
				requireCode(t, err, CodeSchemaMalformed)
				finished := int64(5000)
				err = s.Complete(ctx, Completion{RequestID: in.RequestID, FinishedAtMS: &finished, Status: "completed", CommitState: "no"})
			case "endpoint_selection":
				_, err = s.LoadEndpointSelection(ctx, "deepseek")
			}
			requireCode(t, err, CodeSchemaMalformed)
			if strings.Contains(err.Error(), "SENTINEL") || strings.Contains(err.Error(), "SELECT") {
				t.Fatal("unsafe row error")
			}
			if countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 1 {
				t.Fatal("guard inserted request")
			}
		})
	}
}

func TestTurnRollbackConstraintAndCancellation(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	in := hotInput(1)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `CREATE TRIGGER break_request AFTER INSERT ON request_records BEGIN UPDATE request_records SET selection_generation=0 WHERE request_id=NEW.request_id; END`)
	next := hotInput(2)
	next.Binding.ProviderID = "b"
	next.Binding.LastActivityAtMS = 2000
	err := s.StartTurn(ctx, next)
	requireCode(t, err, CodeTelemetryUnavailable)
	b, e := s.LoadTurnBinding(ctx, in.Binding.SessionHash, in.Binding.EndpointID)
	if e != nil || b != in.Binding {
		t.Fatal("partial upsert", e)
	}
	next.Binding.SessionHash = strings.Repeat("c", 64)
	requireCode(t, s.StartTurn(ctx, next), CodeTelemetryUnavailable)
	_, err = s.LoadTurnBinding(ctx, next.Binding.SessionHash, next.Binding.EndpointID)
	requireCode(t, err, CodeBindingNotFound)
	mustExec(t, s, `DROP TRIGGER break_request`)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if s.StartTurn(canceled, next) == nil {
		t.Fatal("cancellation accepted")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 1 {
		t.Fatal("failed request inserted")
	}
	// A real trigger message must not escape through any write error.
	mustExec(t, s, `CREATE TRIGGER secret_error BEFORE INSERT ON request_records BEGIN SELECT RAISE(ABORT,'SENTINEL_secret'); END`)
	err = s.StartTurn(ctx, next)
	requireCode(t, err, CodeTelemetryUnavailable)
	if strings.Contains(err.Error(), "SENTINEL") {
		t.Fatal("driver text escaped")
	}
}

func TestTurnCompletionRollbackBindingFailure(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	mustStart(t, s, "r", "s", fixtureTargetGo)
	mustExec(t, s, `CREATE TRIGGER fail_activity BEFORE UPDATE ON session_bindings BEGIN SELECT RAISE(ABORT,'SENTINEL'); END`)
	err := s.Complete(context.Background(), fixtureCompletion("r", 1))
	requireCode(t, err, CodeTelemetryUnavailable)
	r, e := loadTestRequest(s, "r")
	if e != nil || r.Status != "inflight" || r.FinishedAtMS != nil {
		t.Fatal("request not rolled back", e)
	}
	if strings.Contains(err.Error(), "SENTINEL") {
		t.Fatal("unsafe write error")
	}
}

func TestTurnEndpointKeysAndIndependentHistory(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	a := hotInput(1)
	b := hotInput(2)
	b.Binding.EndpointID = "other"
	b.Binding.ProviderID = "b"
	for _, in := range []TurnStartInput{a, b} {
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.LoadTurnBinding(ctx, a.Binding.SessionHash, a.Binding.EndpointID)
	if err != nil || !reflect.DeepEqual(got, a.Binding) {
		t.Fatal("endpoint collision", err)
	}
	mustExec(t, s, `DELETE FROM session_bindings`)
	finished := int64(3000)
	if err := s.Complete(ctx, Completion{RequestID: a.RequestID, FinishedAtMS: &finished, Status: "completed", CommitState: "yes"}); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM session_bindings`) != 0 || countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 2 {
		t.Fatal("completion recreated binding or FK deleted history")
	}
}

func TestTurnReadCancellationAndClosedStore(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	in := hotInput(1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reads := []func(context.Context) error{
		func(ctx context.Context) error {
			_, err := s.LoadTurnBinding(ctx, in.Binding.SessionHash, in.Binding.EndpointID)
			return err
		},
		func(ctx context.Context) error { _, err := s.LoadTurnRequest(ctx, in.RequestID); return err },
		func(ctx context.Context) error {
			_, err := s.LoadEndpointSelection(ctx, in.Binding.EndpointID)
			return err
		},
	}
	for _, read := range reads {
		if err := read(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("caller cancellation lost: %v", err)
		}
	}
	s.Close()
	for _, read := range reads {
		requireCode(t, read(context.Background()), CodeTelemetryUnavailable)
	}
}
