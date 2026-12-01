package store

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func hotInput(n int) TurnStartInput {
	return TurnStartInput{RequestID: fmt.Sprintf("%032x", n), Binding: TurnBinding{SessionHash: strings.Repeat("a", 64), EndpointID: "deepseek", ProviderID: "a", ModelID: "deepseek-v4.1-flash", CreatedAtMS: 1000, LastActivityAtMS: 1000}, UpstreamModel: "deepseek/a", ConfigRevision: strings.Repeat("b", 64), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: 1000}
}

func TestHotOnlyInitialMigration(t *testing.T) {
	if latestVersion() != 17 || len(migrations) != int(latestVersion()) || migrations[0].version != 1 || migrations[1].version != 2 || migrations[2].version != 3 {
		t.Fatal("migration chain is not exactly 001 then 002 then 003 through 016")
	}
	for _, name := range []string{"allocation_bindings", "allocation_continuations", "allocation_publication", "allocation_rule_epochs", "endpoint_selection", "endpoint_settings", "quota_attempt_attributions", "quota_read_windows", "quota_reads", "quota_sampling_meta", "quota_sequences", "quota_usage_deltas", "quota_window_changes", "quota_window_state", "request_allocations", "request_attempt_overflow", "request_attempts", "request_decisions", "request_records", "route_pins", "schema_migrations", "session_bindings", "usage_calendar_days", "usage_calendar_groups", "usage_calendar_meta", "usage_calendar_request_days", "usage_calendar_units", "usage_day_cache", "usage_source_versions", "usage_utc_groups", "usage_utc_meta", "usage_utc_units"} {
		if _, ok := expectedColumns[name]; !ok {
			t.Fatalf("missing %s", name)
		}
	}
	if len(expectedColumns) != 32 {
		t.Fatal("current surface is not exactly thirty-two tables")
	}
	// The version-1 surface predates 002 and must never gain the settings table.
	if len(expectedColumnsV1) != 4 {
		t.Fatal("version-1 surface is not exactly four tables")
	}
	if _, ok := expectedColumnsV1["endpoint_settings"]; ok {
		t.Fatal("version-1 surface must not contain endpoint_settings")
	}
	// 001 bytes/checksum are explicitly frozen; 002 is the single addition.
	if migrations[0].checksum != frozenV1Checksum || migrations[1].checksum != frozenV2Checksum {
		t.Fatal("migration checksums are not frozen")
	}
}

func TestHotSchema(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	wantTables := []string{"allocation_bindings", "allocation_continuations", "allocation_publication", "allocation_rule_epochs", "endpoint_selection", "endpoint_settings", "quota_attempt_attributions", "quota_read_windows", "quota_reads", "quota_sampling_meta", "quota_sequences", "quota_usage_deltas", "quota_window_changes", "quota_window_state", "request_allocations", "request_attempt_overflow", "request_attempts", "request_decisions", "request_records", "route_pins", "schema_migrations", "session_bindings", "usage_calendar_days", "usage_calendar_groups", "usage_calendar_meta", "usage_calendar_request_days", "usage_calendar_units", "usage_day_cache", "usage_source_versions", "usage_utc_groups", "usage_utc_meta", "usage_utc_units"}
	if !slices.Equal(userTableNames(t, s), wantTables) {
		t.Fatalf("not exactly the current tables: %v", userTableNames(t, s))
	}
	// Migration 015 replaces attempt_count in place, so SQLite appends the
	// widened definition at the end of the column list.
	want := []string{"request_id", "session_hash", "endpoint_id", "provider_id", "upstream_model", "config_revision", "turn_kind", "decision", "selection_generation", "started_at_ms", "dispatch_at_ms", "first_byte_at_ms", "finished_at_ms", "recovered_at_ms", "duration_ms", "ttft_ms", "status", "upstream_status", "error_code", "downstream_commit_state", "prompt_tokens", "cached_tokens", "output_tokens", "usage_state", "model_id", "effective_provider", "effective_upstream", "failover_state", "finalization_hash", "active_provider", "dispatch_started", "response_model", "failover_skips", "reasoning_tokens", "first_text_at_ms", "answer_generation_ms", "client_session_client", "client_session_id", "attempt_count", "patience_wait_ms", "image_fallback", "images_described", "images_described_cached", "describer_provider_id", "describer_model_id", "describer_prompt_tokens", "describer_output_tokens", "describer_ms", "ctx_system_tokens", "ctx_tools_tokens", "ctx_read_tokens", "ctx_tool_result_tokens", "ctx_conversation_tokens", "ctx_image_tokens"}
	if !slices.Equal(tableColumns(t, s, "request_records"), want) {
		t.Fatal("request surface differs")
	}
	if !slices.Equal(tableColumns(t, s, "endpoint_settings"), []string{"endpoint_id", "hundred_k", "last_written_hash"}) {
		t.Fatal("settings surface differs")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM schema_migrations`) != int(latestVersion()) || countRows(t, s, `SELECT MAX(version) FROM schema_migrations`) != int(latestVersion()) {
		t.Fatal("not exactly the 001 -> 003 chain plus later additions")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM schema_migrations WHERE version=1 AND checksum=?`, frozenV1Checksum) != 1 {
		t.Fatal("version 1 checksum is not frozen")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM schema_migrations WHERE version=2 AND checksum=?`, frozenV2Checksum) != 1 {
		t.Fatal("version 2 checksum is not frozen")
	}
}

func TestHotSelectionDurableIsolatedAndOverflow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	ctx := context.Background()
	a := EndpointSelection{EndpointID: "deepseek", ProviderID: "a", Generation: 1, SelectedAtMS: 0}
	b := EndpointSelection{EndpointID: "other", ProviderID: "b", Generation: 1, SelectedAtMS: 1000}
	for _, row := range []EndpointSelection{a, b} {
		if err := s.PutEndpointSelection(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	a.ProviderID, a.Generation, a.SelectedAtMS = "c", 2, 2000
	if err := s.PutEndpointSelection(ctx, a); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = openTestStore(t, path)
	for _, want := range []EndpointSelection{a, b} {
		got, err := s.LoadEndpointSelection(ctx, want.EndpointID)
		if err != nil || got != want {
			t.Fatal("selection changed", err)
		}
	}
	a.Generation = math.MinInt64 // incrementing MaxInt64 wraps here; must never persist.
	requireCode(t, s.PutEndpointSelection(ctx, a), CodeInvalidInput)
	a.Generation = 0
	requireCode(t, s.PutEndpointSelection(ctx, a), CodeInvalidInput)
	if countRows(t, s, `SELECT COUNT(*) FROM session_bindings`) != 0 {
		t.Fatal("selection manufactured binding")
	}
	a.Generation = math.MaxInt64
	if err := s.PutEndpointSelection(ctx, a); err != nil {
		t.Fatal("valid int64 ceiling rejected", err)
	}
	s.Close()
	s = openTestStore(t, path)
	got, err := s.LoadEndpointSelection(ctx, "deepseek")
	if err != nil || got.Generation != math.MaxInt64 {
		t.Fatal("selection generation rounded", err)
	}
}

// TestHotDeleteEndpointSelectionPreservesHistory proves the mutation
// consumption primitive: DeleteEndpointSelection expresses a real no-selection
// state without writing an illegal empty provider_id, keeps bindings and
// request history, and is idempotent for a missing row.
func TestHotDeleteEndpointSelectionPreservesHistory(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	row := EndpointSelection{EndpointID: "deepseek", ProviderID: "a", Generation: 1, SelectedAtMS: 1000}
	if err := s.PutEndpointSelection(ctx, row); err != nil {
		t.Fatal(err)
	}
	in := hotInput(1)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteEndpointSelection(ctx, "deepseek"); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM endpoint_selection`) != 0 {
		t.Fatal("delete left a selection row")
	}
	_, loadErr := s.LoadEndpointSelection(ctx, "deepseek")
	requireCode(t, loadErr, CodeBindingNotFound)
	if countRows(t, s, `SELECT COUNT(*) FROM session_bindings`) != 1 || countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 1 {
		t.Fatal("delete removed history")
	}
	if err := s.DeleteEndpointSelection(ctx, "deepseek"); err != nil {
		t.Fatal("missing-row delete is not idempotent", err)
	}
	if err := s.PutEndpointSelection(ctx, row); err != nil {
		t.Fatal("selection could not be restored after delete", err)
	}
	requireCode(t, s.PutEndpointSelection(ctx, EndpointSelection{EndpointID: "deepseek", ProviderID: "", Generation: 2, SelectedAtMS: 2000}), CodeInvalidInput)
}

func TestHotLateCompletionFrozenMetadata(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	a := hotInput(1)
	if err := s.StartTurn(ctx, a); err != nil {
		t.Fatal(err)
	}
	b := hotInput(2)
	b.Binding.ProviderID = "b"
	b.Binding.CreatedAtMS = 2000
	b.Binding.LastActivityAtMS = 2000
	b.StartedAtMS = 2000
	b.SelectionGeneration = 2
	b.Decision = "follow_selection"
	b.UpstreamModel = "deepseek/b"
	if err := s.StartTurn(ctx, b); err != nil {
		t.Fatal(err)
	}
	finished, zero := int64(3000), int64(0)
	c := Completion{RequestID: a.RequestID, FinishedAtMS: &finished, Status: "completed", CommitState: "yes", DispatchAtMS: &zero, Usage: CompletionUsage{PromptTokens: &zero, CachedTokens: &zero, OutputTokens: &zero}}
	if err := s.Complete(ctx, c); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadTurnRequest(ctx, a.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProviderID != "a" || got.UpstreamModel != "deepseek/a" || got.Decision != "new_session" || got.SelectionGeneration != 1 || got.ConfigRevision != strings.Repeat("b", 64) || got.DispatchAtMS == nil || *got.DispatchAtMS != 0 || got.PromptTokens == nil || *got.PromptTokens != 0 || got.FirstByteAtMS != nil || got.UsageState != nil {
		t.Fatal("frozen/null metadata lost")
	}
	if got.StartedAtMS != 1000 || got.FinishedAtMS == nil || *got.FinishedAtMS != 3000 || got.Status != "completed" {
		t.Fatal("request start/completion metadata lost")
	}
	binding, err := s.LoadTurnBinding(ctx, a.Binding.SessionHash, a.Binding.EndpointID)
	if err != nil || binding.ProviderID != "b" || binding.CreatedAtMS != 1000 || binding.LastActivityAtMS != 2000 {
		t.Fatalf("late completion rewrote binding: %+v %v", binding, err)
	}
	c.Status = "failed"
	finished = 4000
	if err := s.Complete(ctx, c); err != nil {
		t.Fatal(err)
	}
	again, err := s.LoadTurnRequest(ctx, a.RequestID)
	if err != nil || !reflect.DeepEqual(got, again) {
		t.Fatal("duplicate overwrote terminal metadata", err)
	}
}

func TestHotRecoveryReopenUnknownNoReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	ctx := context.Background()
	a := hotInput(1)
	b := hotInput(2)
	b.Binding.ProviderID = "b"
	for _, in := range []TurnStartInput{a, b} {
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	s = openTestStore(t, path)
	s.now = func() int64 { return 5000 }
	if err := s.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadTurnRequest(ctx, a.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "interrupted" || got.CommitState != "unknown" || got.ProviderID != "a" || got.RecoveredAtMS == nil || *got.RecoveredAtMS != 5000 || got.DispatchAtMS != nil || got.FirstByteAtMS != nil || got.FinishedAtMS != nil || got.DurationMS != nil || got.TTFTMS != nil || got.PromptTokens != nil || got.CachedTokens != nil || got.OutputTokens != nil || got.UsageState != nil || got.ErrorCode != nil || got.UpstreamStatus != nil {
		t.Fatal("recovery fabricated metadata")
	}
	s.now = func() int64 { return 6000 }
	if err := s.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	again, err := s.LoadTurnRequest(ctx, a.RequestID)
	if err != nil || !reflect.DeepEqual(got, again) {
		t.Fatal("non-idempotent recovery", err)
	}
	binding, err := s.LoadTurnBinding(ctx, a.Binding.SessionHash, a.Binding.EndpointID)
	if err != nil || binding.ProviderID != "b" {
		t.Fatal("recovery changed provider", err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 2 {
		t.Fatal("recovery replayed")
	}
}

// A duplicate insert must roll back the preceding provider/activity UPSERT.
func TestHotStartRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	st := openTestStore(t, path)
	ctx := context.Background()
	b := TurnBinding{SessionHash: strings.Repeat("a", 64), EndpointID: "deepseek", ProviderID: "a", ModelID: "deepseek-v4.1-flash", CreatedAtMS: 1000, LastActivityAtMS: 1000}
	in := TurnStartInput{RequestID: strings.Repeat("1", 32), Binding: b, UpstreamModel: "deepseek/a", ConfigRevision: strings.Repeat("b", 64), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: 1000}
	if err := st.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	in.Binding.ProviderID = "b"
	in.Binding.LastActivityAtMS = 2000
	in.Decision, in.SelectionGeneration = "follow_selection", 2
	requireCode(t, st.StartTurn(ctx, in), CodeRequestExists)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openTestStore(t, path)
	got, err := st.LoadTurnBinding(ctx, b.SessionHash, b.EndpointID)
	if err != nil || got != b {
		t.Fatalf("partial binding mutation: %+v, %v", got, err)
	}
}

func TestContinuationFailureDecisionSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	ctx := context.Background()
	a := hotInput(1)
	if err := s.StartTurn(ctx, a); err != nil {
		t.Fatal(err)
	}
	b := hotInput(2)
	b.Binding.ProviderID, b.Decision, b.SelectionGeneration = "b", "follow_after_failure", 2
	if err := s.StartTurn(ctx, b); err != nil {
		t.Fatal("frozen 002 does not accept actual failure-follow decision", err)
	}
	s.Close()
	s = openTestStore(t, path)
	row, err := s.LoadTurnRequest(ctx, b.RequestID)
	if err != nil || row.Decision != "follow_after_failure" || row.ProviderID != "b" || row.SelectionGeneration != 2 {
		t.Fatal("failure-follow decision lost on restart", row, err)
	}
	binding, err := s.LoadTurnBinding(ctx, a.Binding.SessionHash, "deepseek")
	if err != nil || binding.ProviderID != "b" {
		t.Fatal("failure-follow binding lost", binding, err)
	}
	old, err := s.LoadTurnRequest(ctx, a.RequestID)
	if err != nil || old.Decision != "new_session" || old.ProviderID != "a" {
		t.Fatal("follow rewrote old history")
	}
}
