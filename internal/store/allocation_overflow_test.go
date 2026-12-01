package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func overflowRequest(t *testing.T, s *Store, n int) TurnStartInput {
	t.Helper()
	in := hotInput(n)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	return in
}

// TestAllocationOverflowAcrossBaseBoundaryAndReplay proves the persistence
// split: request_allocations keeps the bounded fourth-send prefix while the
// fifth attempt's scope/path and cumulative waits live in their own overflow
// row. An omitted delta must reconstruct the durable prefix instead of deleting
// it, and a replay may repeat facts but never move them.
func TestAllocationOverflowAcrossBaseBoundaryAndReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	ctx := context.Background()
	in := overflowRequest(t, s, 910)
	pathA := allocationPathFixture("route[0]/group:g", "g", "a")

	startAttempt := func(number, sequence, capacityWait int64) {
		t.Helper()
		record := AllocationRecord{
			Version: 1, Sequence: sequence, Scope: "allocation", State: "bound", Reason: "initial",
			Path: pathA, Attempts: []AllocationAttempt{{Number: number, Scope: "allocation", Path: pathA}},
		}
		if capacityWait > 0 {
			record.Waits = []AllocationWait{{Attempt: number, Kind: "capacity", ElapsedMS: capacityWait}}
		}
		if err := s.StartAttempt(ctx, AttemptStart{
			RequestID: in.RequestID, Number: number, ProviderID: "a", ModelID: in.Binding.ModelID,
			UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision, StartedAtMS: in.StartedAtMS,
			Reason: "initial", Allocation: &record,
		}); err != nil {
			t.Fatalf("start attempt %d: %v", number, err)
		}
	}
	for number := int64(1); number <= allocationBaseAttempts; number++ {
		startAttempt(number, number, 0)
		if got := countRows(t, s, `SELECT COUNT(*) FROM request_attempt_overflow WHERE request_id=?`, in.RequestID); got != 0 {
			t.Fatalf("attempt %d wrote %d overflow rows below the base bound", number, got)
		}
	}
	// A capacity wait can be durable before its attempt starts; that row has
	// no scope/path and is not an attempt fact yet.
	if err := s.RecordAllocation(ctx, in.RequestID, AllocationRecord{
		Version: 1, Sequence: 5, Scope: "allocation", State: "bound", Reason: "initial",
		Path: pathA, Waits: []AllocationWait{{Attempt: 5, Kind: "capacity", ElapsedMS: 10}},
	}); err != nil {
		t.Fatalf("pre-send wait: %v", err)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM request_attempt_overflow WHERE request_id=? AND attempt_no=5 AND scope IS NULL AND path_json IS NULL AND capacity_wait_ms=10`, in.RequestID); got != 1 {
		t.Fatalf("pre-send wait row = %d, want one wait-only row", got)
	}

	// The start supplies only the current ordinal, with the cumulative wait.
	startAttempt(5, 6, 25)
	if got := countRows(t, s, `SELECT COUNT(*) FROM request_attempt_overflow WHERE request_id=? AND attempt_no=5 AND scope='allocation' AND path_json IS NOT NULL AND capacity_wait_ms=25`, in.RequestID); got != 1 {
		t.Fatalf("fifth attempt overflow row = %d, want the allocation path and 25 ms", got)
	}
	var raw string
	if err := s.db.QueryRow(`SELECT record_json FROM request_allocations WHERE request_id=?`, in.RequestID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var base AllocationRecord
	if err := json.Unmarshal([]byte(raw), &base); err != nil {
		t.Fatal(err)
	}
	if len(base.Attempts) != allocationBaseAttempts || len(base.Waits) != 0 {
		t.Fatalf("base record = %d attempts %d waits, want the first four attempts and no fifth-send wait", len(base.Attempts), len(base.Waits))
	}
	for i, attempt := range base.Attempts {
		if attempt.Number != int64(i+1) || attempt.Scope != "allocation" || attempt.Path == nil {
			t.Fatalf("base attempt %d = %+v", i, attempt)
		}
	}
	if len(raw) > maxAllocationRecordBytes {
		t.Fatalf("base record = %d bytes, want <= %d", len(raw), maxAllocationRecordBytes)
	}

	replay := AllocationRecord{
		Version: 1, Sequence: 6, Scope: "allocation", State: "bound", Reason: "initial",
		Path: pathA, Attempts: []AllocationAttempt{{Number: 5, Scope: "allocation", Path: pathA}},
		Waits: []AllocationWait{{Attempt: 5, Kind: "capacity", ElapsedMS: 25}},
	}
	if err := s.RecordAllocation(ctx, in.RequestID, replay); err != nil {
		t.Fatalf("exact replay: %v", err)
	}
	if got := countRows(t, s, `SELECT capacity_wait_ms FROM request_attempt_overflow WHERE request_id=? AND attempt_no=5`, in.RequestID); got != 25 {
		t.Fatalf("exact replay moved the wait to %d", got)
	}
	changedWait := replay
	changedWait.Waits = []AllocationWait{{Attempt: 5, Kind: "capacity", ElapsedMS: 30}}
	if err := s.RecordAllocation(ctx, in.RequestID, changedWait); err == nil {
		t.Fatal("equal-sequence wait change was accepted")
	} else {
		requireCode(t, err, CodeCompletionConflict)
	}
	laterScope := replay
	laterScope.Sequence = 7
	laterScope.Attempts = []AllocationAttempt{{Number: 5, Scope: "legacy"}}
	if err := s.RecordAllocation(ctx, in.RequestID, laterScope); err == nil {
		t.Fatal("later attempt scope change was accepted")
	} else if !errors.Is(err, ErrAllocationConflict) {
		t.Fatalf("later attempt scope change = %v, want allocation conflict", err)
	}

	// An omitted attempt/wait delta updates metadata only; the durable fifth
	// scope/path and cumulative wait survive as the authoritative prefix.
	if err := s.RecordAllocation(ctx, in.RequestID, AllocationRecord{
		Version: 1, Sequence: 7, Scope: "allocation", State: "bound", Reason: "initial", Path: pathA,
	}); err != nil {
		t.Fatalf("omitted delta: %v", err)
	}
	stored, err := s.LoadAllocationRecord(ctx, in.RequestID)
	if err != nil || stored == nil || len(stored.Attempts) != 5 {
		t.Fatalf("omitted delta record = %+v, %v", stored, err)
	}
	if stored.Attempts[allocationBaseAttempts].Number != 5 || stored.Attempts[allocationBaseAttempts].Scope != "allocation" ||
		stored.Attempts[allocationBaseAttempts].Path == nil {
		t.Fatalf("omitted delta lost the fifth attempt: %+v", stored.Attempts)
	}
	if len(stored.Waits) != 1 || stored.Waits[0].Attempt != 5 || stored.Waits[0].ElapsedMS != 25 {
		t.Fatalf("omitted delta waits = %+v, want the durable 25 ms", stored.Waits)
	}

	// A restart must accept the overflow row and reassemble the same prefix
	// from the bounded base plus the extra row.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen after overflow write: %v", err)
	}
	defer reopened.Close()
	restored, err := reopened.LoadAllocationRecord(ctx, in.RequestID)
	if err != nil || restored == nil || len(restored.Attempts) != 5 {
		t.Fatalf("reopened record = %+v, %v", restored, err)
	}
	if restored.Attempts[allocationBaseAttempts].Scope != "allocation" || restored.Attempts[allocationBaseAttempts].Path == nil {
		t.Fatalf("reopened fifth attempt = %+v", restored.Attempts[allocationBaseAttempts])
	}
	if len(restored.Waits) != 1 || restored.Waits[0].ElapsedMS != 25 {
		t.Fatalf("reopened waits = %+v", restored.Waits)
	}
}

// TestAllocationOverflowValidatorRejectsBypass guards the startup validator
// against a foreign writer that disables CHECK constraints: a non-text or
// oversized scope must still be refused instead of being read as an integer.
func TestAllocationOverflowValidatorRejectsBypass(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		scope any
	}{
		{"non-text scope", 7},
		{"oversized scope", strings.Repeat("x", 65)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			in := overflowRequest(t, s, 930)
			conn, err := s.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints=ON`); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(ctx, `INSERT INTO request_attempt_overflow(request_id,attempt_no,scope,capacity_wait_ms) VALUES(?,5,?,10)`, in.RequestID, tc.scope); err != nil {
				t.Fatalf("seed bypassed overflow row: %v", err)
			}
			if err := validateAllocationOverflowRows(ctx, conn); err == nil {
				t.Fatal("bypassed overflow scope was accepted at startup")
			} else {
				requireCode(t, err, CodeSchemaMalformed)
			}
		})
	}
}

// TestAllocationLegacyWinAboveBasePrefix proves a winning outer send above the
// bounded base prefix still supplies its own legacy evidence, so the terminal
// clears the inapplicable allocation path and continuation.
func TestAllocationLegacyWinAboveBasePrefix(t *testing.T) {
	ctx := context.Background()
	s, in, confirmed := t11MixedSetup(t, "clear-wide")
	pathA := confirmed
	rejected := attemptOutcome(in, 2, "failed")
	rejected.CommitState = "no"
	rejected.UpstreamStatus = ptrI(503)
	rejected.ErrorCode = t11StringPtr("upstream_error")
	if err := s.FinishAttempt(ctx, rejected); err != nil {
		t.Fatalf("finish attempt 2: %v", err)
	}
	providers := map[int64]string{3: "c", 4: "d", 5: "e"}
	for number := int64(3); number <= 5; number++ {
		if err := s.StartAttempt(ctx, AttemptStart{
			RequestID: in.RequestID, Number: number, ProviderID: providers[number], ModelID: in.Binding.ModelID,
			UpstreamModel: "upstream", ConfigRevision: in.ConfigRevision, StartedAtMS: in.StartedAtMS,
			Reason: "retryable_http",
			Allocation: &AllocationRecord{
				Version: 1, Sequence: number + 1, Scope: "allocation", State: "bound", Reason: "http_failover",
				Path: &pathA, Attempts: []AllocationAttempt{{Number: number, Scope: "legacy"}},
			},
		}); err != nil {
			t.Fatalf("start attempt %d: %v", number, err)
		}
	}
	out := attemptOutcome(in, 5, "completed")
	record := AllocationRecord{
		Version: 1, Sequence: 7, Scope: "allocation", State: "bound", Reason: "http_failover",
		Path: &pathA,
		Attempts: []AllocationAttempt{
			{Number: 1, Scope: "allocation", Path: &pathA},
			{Number: 2, Scope: "legacy"},
			{Number: 3, Scope: "legacy"},
			{Number: 4, Scope: "legacy"},
			{Number: 5, Scope: "legacy"},
		},
	}
	result, err := s.FinalizeFailover(ctx, FailoverFinalization{
		Completion: Completion{
			RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes",
		},
		FinalAttempt:          &out,
		EffectiveProvider:     t11StringPtr("e"),
		EffectiveUpstream:     t11StringPtr("upstream"),
		MoveBinding:           true,
		AllocationTargetGuard: t11StableTarget,
		State:                 "used",
		AllocationRecord:      &record,
	})
	if err != nil || !result.Moved || !result.Owner {
		t.Fatalf("wide legacy finalize = %+v, %v", result, err)
	}
	binding, err := s.LoadTurnBinding(ctx, in.Binding.SessionHash, in.Binding.EndpointID)
	if err != nil || binding.ProviderID != "e" {
		t.Fatalf("legacy provider move lost: %+v, %v", binding, err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM allocation_continuations WHERE session_hash=? AND endpoint_id=?`, in.Binding.SessionHash, in.Binding.EndpointID); n != 0 {
		t.Fatalf("continuation rows = %d, want 0 after the outer legacy win", n)
	}
	stored, err := s.LoadAllocationRecord(ctx, in.RequestID)
	if err != nil || stored == nil || stored.Path != nil || len(stored.Attempts) != 5 {
		t.Fatalf("terminal record = %+v, %v", stored, err)
	}
	if stored.Attempts[0].Scope != "allocation" || stored.Attempts[0].Path == nil {
		t.Fatalf("first attempt evidence = %+v", stored.Attempts[0])
	}
	for _, attempt := range stored.Attempts[1:] {
		if attempt.Scope != "legacy" || attempt.Path != nil {
			t.Fatalf("outer attempt evidence = %+v", attempt)
		}
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM request_attempt_overflow WHERE request_id=? AND attempt_no=5 AND scope='legacy' AND path_json IS NULL`, in.RequestID); got != 1 {
		t.Fatalf("fifth attempt overflow evidence changed: %d", got)
	}
}

// TestAllocationOverflowWideArchiveAndReopen records a full 1041-attempt
// request, archives it through retention, and restarts the store. The archive
// must read every attempt row and write the widest 141577-byte signature, and
// the startup validator must accept it.
func TestAllocationOverflowWideArchiveAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	ctx := context.Background()
	in := usageStartInput(940, "wide-archive", "a", "wide-model", usageFixtureBaseMS)
	in.Binding.ModelID = fmt.Sprintf("%064d", 1)
	in.UpstreamModel = "wide-upstream"
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := s.StartAttempt(ctx, AttemptStart{
		RequestID: in.RequestID, Number: 1, ProviderID: fmt.Sprintf("%064d", 1), ModelID: in.Binding.ModelID,
		UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision, StartedAtMS: in.StartedAtMS,
		Reason: "initial",
	}); err != nil {
		t.Fatal(err)
	}
	success := AttemptOutcome{
		RequestID: in.RequestID, Number: 1, FinishedAtMS: in.StartedAtMS + 5,
		Status: "completed", CommitState: "yes", UpstreamStatus: ptrI(200), TTFTMS: ptrI(5),
		Usage: usageCompleteUsage(ptrI(10), ptrI(2), ptrI(5), "complete"), DispatchStarted: boolPtr(true),
	}
	if err := s.FinishAttempt(ctx, success); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO request_attempts(request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,finished_at_ms,ttft_ms,upstream_status,status,downstream_commit_state,prompt_tokens,cached_tokens,output_tokens,usage_state,dispatch_started) VALUES(?,?,?,?,?,?,'retryable_http',?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	defer stmt.Close()
	for number := int64(2); number <= MaxAttempts; number++ {
		provider := fmt.Sprintf("%064d", number)
		status, commit, upstream := "failed", "no", any(int64(503))
		prompt, cached, output, usageState := any(nil), any(nil), any(nil), any(nil)
		if number == MaxAttempts {
			status, commit, upstream = "completed", "yes", any(int64(200))
			prompt, cached, output, usageState = any(int64(10)), any(int64(2)), any(int64(5)), any("complete")
		}
		if _, err := stmt.Exec(in.RequestID, number, provider, in.Binding.ModelID, in.UpstreamModel, in.ConfigRevision, in.StartedAtMS+number*10, in.StartedAtMS+number*10+5, int64(5), upstream, status, commit, prompt, cached, output, usageState, int64(1)); err != nil {
			tx.Rollback()
			t.Fatalf("attempt %d: %v", number, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE request_records SET finished_at_ms=?,duration_ms=?,status='completed',upstream_status=200,downstream_commit_state='yes',prompt_tokens=10,cached_tokens=2,output_tokens=5,usage_state='complete',dispatch_started=1,attempt_count=?,failover_state='used',effective_provider=?,effective_upstream=? WHERE request_id=?`,
		in.StartedAtMS+MaxAttempts*10+5, MaxAttempts*10+5, MaxAttempts, fmt.Sprintf("%064d", MaxAttempts), in.UpstreamModel, in.RequestID); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM request_attempts WHERE request_id=?`, in.RequestID); got != int(MaxAttempts) {
		t.Fatalf("attempt rows = %d, want %d", got, MaxAttempts)
	}
	now := int64(usageFixtureBaseMS + usageDetailRetentionMS + 2*usageFactBucketMS)
	for {
		n, err := s.RunRetention(ctx, now)
		if err != nil {
			t.Fatalf("wide retention: %v", err)
		}
		if n == 0 {
			break
		}
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM request_records`); got != 0 {
		t.Fatalf("retained wide request rows = %d, want 0", got)
	}
	bucket := usageFactBucketStart(usageFixtureBaseMS)
	if got := countRows(t, s, `SELECT COUNT(*) FROM usage_utc_groups WHERE bucket_start_ms=?`, bucket); got != 1 {
		t.Fatalf("wide archive groups = %d, want 1", got)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM usage_utc_units WHERE bucket_start_ms=?`, bucket); got != int(MaxAttempts) {
		t.Fatalf("wide archive units = %d, want %d", got, MaxAttempts)
	}
	var signature string
	if err := s.db.QueryRow(`SELECT unit_signature FROM usage_utc_groups WHERE bucket_start_ms=?`, bucket).Scan(&signature); err != nil {
		t.Fatal(err)
	}
	if got := len(signature); got != 141577 {
		t.Fatalf("wide signature bytes = %d, want 141577", got)
	}
	var pairs [][]*string
	if err := json.Unmarshal([]byte(signature), &pairs); err != nil {
		t.Fatal(err)
	}
	if len(pairs) != int(MaxAttempts) {
		t.Fatalf("wide signature pairs = %d, want %d", len(pairs), MaxAttempts)
	}
	for i, pair := range pairs {
		if len(pair) != 2 || pair[0] == nil || pair[1] == nil || *pair[0] != fmt.Sprintf("%064d", i+1) {
			t.Fatalf("signature pair %d = %v", i, pair)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen after wide archive: %v", err)
	}
	defer reopened.Close()
	all := UsageSelector{Mode: "all"}
	day := time.UnixMilli(usageFixtureBaseMS).UTC().Format(time.DateOnly)
	data, err := reopened.ReadUsageCalendar(ctx, UsageCalendarQuery{Timezone: "UTC", Endpoint: all, Provider: all, Model: all}, time.UnixMilli(now))
	if err != nil {
		t.Fatalf("calendar after wide archive: %v", err)
	}
	for _, item := range data.Days {
		if item.Date != day {
			continue
		}
		if item.LogicalRequests == nil || *item.LogicalRequests != 1 {
			t.Fatalf("wide calendar logical requests = %+v, want 1", item.LogicalRequests)
		}
		return
	}
	t.Fatalf("date %s missing after the wide archive", day)
}
