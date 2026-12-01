package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func routingExtV16Store(t *testing.T, path string) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, now: wallClockMS}
	for _, m := range migrations[:16] {
		if err := s.applyMigration(context.Background(), m); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	return s
}

func TestRoutingExtensionsMigration017(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "router.db")
	v16 := routingExtV16Store(t, path)
	legacy := hotInput(917)
	if _, err := v16.db.Exec(`INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,model_id,status,downstream_commit_state,attempt_count,failover_state,failover_skips) VALUES(?,?,?,?,?,?,?,?,?,?,?,'failed','no',0,'none','[]')`, legacy.RequestID, legacy.Binding.SessionHash, legacy.Binding.EndpointID, legacy.Binding.ProviderID, legacy.UpstreamModel, legacy.ConfigRevision, legacy.TurnKind, legacy.Decision, legacy.SelectionGeneration, legacy.StartedAtMS, legacy.Binding.ModelID); err != nil {
		t.Fatal(err)
	}
	if _, err := v16.db.Exec(`INSERT INTO usage_calendar_request_days(request_id,date) VALUES(?,?)`, legacy.RequestID, "2026-11-01"); err != nil {
		t.Fatal(err)
	}
	if _, err := v16.db.Exec(`INSERT INTO request_attempts(request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,status,downstream_commit_state) VALUES(?,1,?,?,?,?,'initial',?,'failed','no')`, legacy.RequestID, legacy.Binding.ProviderID, legacy.Binding.ModelID, legacy.UpstreamModel, legacy.ConfigRevision, legacy.StartedAtMS); err != nil {
		t.Fatal(err)
	}
	if err := validateSchemaSurface(ctx, v16.db, 16); err != nil {
		t.Fatalf("v16 fixture rejected: %v", err)
	}
	if err := v16.Close(); err != nil {
		t.Fatal(err)
	}

	s := openTestStore(t, path)
	if got := latestVersionApplied(t, s); got != 17 {
		t.Fatalf("upgraded version = %d, want 17", got)
	}
	if err := validateSchemaSurface(ctx, s.db, 17); err != nil {
		t.Fatalf("upgraded schema surface: %v", err)
	}
	row, err := s.LoadTurnRequest(ctx, legacy.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != "failed" || row.PatienceWaitMS != nil || row.ImageFallback != nil || row.CtxImageTokens != nil {
		t.Fatalf("legacy request changed: %+v", row)
	}
	attempts, err := s.ReadAttempts(ctx, legacy.RequestID)
	if err != nil || len(attempts) != 1 || attempts[0].FirstTokenDeadlineMS != nil || attempts[0].UpstreamWhole != nil {
		t.Fatalf("legacy attempt changed: %+v %v", attempts, err)
	}

	patience, described, cached := int64(8300), int64(2), int64(1)
	fallback, provider, model := "describe", "a", "deepseek-v4.1-flash"
	prompt, output, ms := int64(1200), int64(300), int64(900)
	system, tools, read := int64(10), int64(20), int64(30)
	result, conversation, image := int64(40), int64(50), int64(60)
	extras := RequestExtras{
		PatienceWaitMS: &patience, ImageFallback: &fallback, ImagesDescribed: &described, ImagesDescribedCached: &cached,
		DescriberProviderID: &provider, DescriberModelID: &model, DescriberPromptTokens: &prompt, DescriberOutputTokens: &output, DescriberMS: &ms,
		CtxSystemTokens: &system, CtxToolsTokens: &tools, CtxReadTokens: &read, CtxToolResultTokens: &result, CtxConversationTokens: &conversation, CtxImageTokens: &image,
	}
	if err := s.SetRequestExtras(ctx, legacy.RequestID, extras); err != nil {
		t.Fatal(err)
	}
	row, err = s.LoadTurnRequest(ctx, legacy.RequestID)
	if err != nil || row.PatienceWaitMS == nil || *row.PatienceWaitMS != 8300 || row.ImageFallback == nil || *row.ImageFallback != "describe" ||
		row.DescriberProviderID == nil || *row.DescriberProviderID != "a" || row.CtxImageTokens == nil || *row.CtxImageTokens != 60 {
		t.Fatalf("extras round trip: %+v %v", row, err)
	}

	next := hotInput(918)
	if err := s.StartTurn(ctx, next); err != nil {
		t.Fatal(err)
	}
	deadline, whole := int64(30000), true
	if err := s.StartAttempt(ctx, AttemptStart{RequestID: next.RequestID, Number: 1, ProviderID: next.Binding.ProviderID, ModelID: next.Binding.ModelID,
		UpstreamModel: next.UpstreamModel, ConfigRevision: next.ConfigRevision, StartedAtMS: next.StartedAtMS, Reason: "initial",
		FirstTokenDeadlineMS: &deadline, UpstreamWhole: &whole}); err != nil {
		t.Fatal(err)
	}
	attempts, err = s.ReadAttempts(ctx, next.RequestID)
	if err != nil || len(attempts) != 1 || attempts[0].FirstTokenDeadlineMS == nil || *attempts[0].FirstTokenDeadlineMS != 30000 ||
		attempts[0].UpstreamWhole == nil || !*attempts[0].UpstreamWhole {
		t.Fatalf("attempt extras round trip: %+v %v", attempts, err)
	}
}

func TestRequestExtrasValidation(t *testing.T) {
	bad := "guess"
	if err := validateRequestExtras(RequestExtras{ImageFallback: &bad}); err == nil {
		t.Fatal("unknown image fallback accepted")
	}
	negative := int64(-1)
	if err := validateRequestExtras(RequestExtras{CtxReadTokens: &negative}); err == nil {
		t.Fatal("negative token accepted")
	}
	provider := "a"
	if err := validateRequestExtras(RequestExtras{DescriberProviderID: &provider}); err == nil {
		t.Fatal("unpaired describer accepted")
	}
	high, low := int64(1), int64(2)
	if err := validateRequestExtras(RequestExtras{ImagesDescribed: &high, ImagesDescribedCached: &low}); err == nil {
		t.Fatal("cached description above total accepted")
	}
}
