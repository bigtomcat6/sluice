package app

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/store"
)

// TestDrainRetentionArchivesFourAttemptsAndContinuesCalendarRetention proves the
// whole drain progression: a fourteen-day-old four-attempt request is archived
// and deleted, and the same drain reaches calendar retention and prunes an
// expired filter group. Before migration 010 the first archive failed on the
// third unit ordinal, so nothing was deleted and calendar retention never ran.
func TestDrainRetentionArchivesFourAttemptsAndContinuesCalendarRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	st, err := openFixtureStore(t, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	started := time.Date(2026, 5, 1, 12, 0, 0, 0, time.Local).UnixMilli()
	requestID := strings.Repeat("4", 32)
	in := store.TurnStartInput{
		RequestID: requestID,
		Binding: store.TurnBinding{
			SessionHash: strings.Repeat("d", 64), EndpointID: "retention", ProviderID: "ret-1",
			ModelID: "retention-model", CreatedAtMS: started, LastActivityAtMS: started,
		},
		UpstreamModel: "retention/upstream", ConfigRevision: strings.Repeat("b", 64),
		TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: started,
	}
	if err := st.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	prompt, cached, output := int64(10), int64(0), int64(5)
	usageState, dispatch := "complete", true
	usage := store.CompletionUsage{PromptTokens: &prompt, CachedTokens: &cached, OutputTokens: &output, State: &usageState}
	var last store.AttemptOutcome
	for n := int64(1); n <= 4; n++ {
		provider := strings.Repeat("p", 1) + string(rune('0'+n))
		if err := st.StartAttempt(ctx, store.AttemptStart{
			RequestID: requestID, Number: n, ProviderID: provider, ModelID: in.Binding.ModelID,
			UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision, Reason: "initial",
			StartedAtMS: started + n,
		}); err != nil {
			t.Fatal(err)
		}
		status, commit, upstream := "failed", "no", int64(503)
		attemptUsage, upstreamStatus := store.CompletionUsage{}, &upstream
		if n == 4 {
			status, commit, upstream = "completed", "yes", 200
			attemptUsage = usage
		}
		last = store.AttemptOutcome{
			RequestID: requestID, Number: n, FinishedAtMS: started + n + 1, Status: status,
			CommitState: commit, UpstreamStatus: upstreamStatus, Usage: attemptUsage, DispatchStarted: &dispatch,
		}
		if err := st.FinishAttempt(ctx, last); err != nil {
			t.Fatal(err)
		}
	}
	provider, upstream := strings.Repeat("p", 1)+"4", in.UpstreamModel
	if _, err := st.FinalizeFailover(ctx, store.FailoverFinalization{
		Completion: store.Completion{
			RequestID: requestID, FinishedAtMS: ptrInt64(started + 6), Status: "completed",
			CommitState: "yes", DispatchStarted: ptrBool(true), UpstreamStatus: ptrInt64(200),
			Usage: usage,
		},
		FinalAttempt: &last, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used",
	}); err != nil {
		t.Fatal(err)
	}

	nowMS := started + int64(15*24*time.Hour/time.Millisecond)
	expectedDay := time.UnixMilli(nowMS).In(time.Local).Format(time.DateOnly)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// An expired filter group proves the drain reached calendar retention; its
	// empty signature and matching zero-unit count keep the calendar coherent.
	if _, err := db.Exec(`UPDATE usage_calendar_meta SET enabled_date='1970-01-01',high_water_date='1970-01-01'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO usage_calendar_days(date,logical_requests,filtered_pruned,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown) VALUES('1999-01-01',1,0,0,0,0,0,0,0,0,0,0,0,0,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO usage_calendar_groups(date,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,logical_requests) VALUES('1999-01-01',zeroblob(32),'retention','completed',NULL,?, '[]',1)`, strings.Repeat("e", 64)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	now := func() time.Time { return time.UnixMilli(nowMS) }
	drainRetention(ctx, st, now)

	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var requests, units, groups, oldDays int
	var highWater string
	if err := db.QueryRow(`SELECT COUNT(*) FROM request_records`).Scan(&requests); err != nil {
		t.Fatal(err)
	}
	if requests != 0 {
		t.Fatalf("retained requests = %d, want 0", requests)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_utc_units`).Scan(&units); err != nil {
		t.Fatal(err)
	}
	if units != 4 {
		t.Fatalf("archived UTC units = %d, want 4", units)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_calendar_groups WHERE date='1999-01-01'`).Scan(&groups); err != nil {
		t.Fatal(err)
	}
	if groups != 0 {
		t.Fatal("expired calendar group was not pruned")
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_calendar_days WHERE date='1999-01-01'`).Scan(&oldDays); err != nil {
		t.Fatal(err)
	}
	if oldDays != 0 {
		t.Fatal("expired calendar day was not pruned")
	}
	if err := db.QueryRow(`SELECT high_water_date FROM usage_calendar_meta WHERE singleton=1`).Scan(&highWater); err != nil {
		t.Fatal(err)
	}
	if highWater != expectedDay {
		t.Fatalf("calendar high water = %q, want %q", highWater, expectedDay)
	}
}
