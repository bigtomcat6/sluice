package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/quota"
)

func quotaFingerprint(n byte) [32]byte {
	var f [32]byte
	for i := range f {
		f[i] = n
	}
	return f
}

func quotaReport(at int64, status string, windows ...quota.Window) quota.Report {
	return quota.Report{
		Provider:        "acme",
		Vendor:          "vendor",
		ConfigRevision:  "revision-1",
		BindingRevision: "binding-1",
		Status:          status,
		CheckedAt:       time.UnixMilli(at).UTC(),
		Windows:         windows,
	}
}

func quotaWindow(id string, used float64) quota.Window {
	return quota.Window{ID: id, Unit: "tokens", Used: &used}
}

func observeQuota(t *testing.T, s *Store, provider string, fingerprint [32]byte) int64 {
	t.Helper()
	id, err := s.ObserveQuotaScope(context.Background(), provider, fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func quotaAttempt(t *testing.T, s *Store, sequence int64, requestNumber int, provider string, startedAt int64, outcome *AttemptOutcome) TurnStartInput {
	t.Helper()
	ctx := context.Background()
	in := hotInput(requestNumber)
	in.Binding.ProviderID = provider
	in.Binding.CreatedAtMS = startedAt
	in.Binding.LastActivityAtMS = startedAt
	in.StartedAtMS = startedAt
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	a := AttemptStart{RequestID: in.RequestID, Number: 1, ProviderID: provider, ModelID: in.Binding.ModelID, UpstreamModel: "upstream", ConfigRevision: in.ConfigRevision, StartedAtMS: startedAt, Reason: "initial", QuotaSequenceID: sequence}
	if err := s.StartAttempt(ctx, a); err != nil {
		t.Fatal(err)
	}
	if outcome != nil {
		out := *outcome
		out.RequestID = in.RequestID
		out.Number = 1
		if err := s.FinishAttempt(ctx, out); err != nil {
			t.Fatal(err)
		}
	}
	return in
}

func intentUsage(prompt, cached, output *int64, state *string) CompletionUsage {
	return CompletionUsage{PromptTokens: prompt, CachedTokens: cached, OutputTokens: output, State: state}
}

func quotaToken(n int64) *int64 { return &n }
func quotaState(v string) *string {
	return &v
}

func TestQuotaSamplingKeyPersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	first, err := s.QuotaSamplingKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.QuotaSamplingKey(ctx)
	if err != nil || first != second {
		t.Fatalf("sampling key changed: %v", err)
	}
	if first == ([32]byte{}) {
		t.Fatal("sampling key is all zero")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_sampling_meta WHERE singleton=1 AND length(hmac_key)=32`) != 1 {
		t.Fatal("sampling key was not persisted once")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTestStore(t, path)
	third, err := reopened.QuotaSamplingKey(ctx)
	if err != nil || third != first {
		t.Fatalf("sampling key not durable: %v", err)
	}
	other := openTestStore(t, filepath.Join(t.TempDir(), "other.db"))
	fourth, err := other.QuotaSamplingKey(ctx)
	if err != nil || fourth == first {
		t.Fatal("independent installations shared a sampling key")
	}
}

func TestQuotaObserveAndBreakScopeIncarnations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	ctx := context.Background()
	fp := quotaFingerprint(1)
	first := observeQuota(t, s, "acme", fp)
	if again := observeQuota(t, s, "acme", fp); again != first {
		t.Fatal("matching fingerprint did not keep its sequence")
	}
	second := observeQuota(t, s, "acme", quotaFingerprint(2))
	if second <= first {
		t.Fatalf("changed fingerprint did not advance: %d -> %d", first, second)
	}
	if err := s.BreakQuotaScope(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	third := observeQuota(t, s, "acme", quotaFingerprint(2))
	if third <= second {
		t.Fatalf("broken scope did not advance: %d -> %d", second, third)
	}
	if err := s.BreakQuotaScope(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	if err := s.BreakQuotaScope(ctx, "acme"); err != nil {
		t.Fatal("repeated break is not idempotent")
	}
	fourth := observeQuota(t, s, "acme", quotaFingerprint(1))
	if fourth <= third {
		t.Fatalf("observation after repeated break did not advance: %d -> %d", third, fourth)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_sequences WHERE provider_id='acme' AND current=1`) != 1 {
		t.Fatal("provider has no unique current sequence")
	}
	if _, err := s.ObserveQuotaScope(ctx, "Not Valid", fp); !storeCode(err, CodeInvalidInput) {
		t.Fatal("invalid provider accepted")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, path)
	if reopened := observeQuota(t, s, "acme", fp); reopened != fourth {
		t.Fatalf("scope sequence changed across restart: %d -> %d", fourth, reopened)
	}
}

func TestQuotaRecordReadDedupesWindowsAndRetainsPartialObservations(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(1000, "ready", quotaWindow("five_hour", 10), quotaWindow("weekly", 20))); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_reads`) != 1 || countRows(t, s, `SELECT COUNT(*) FROM quota_window_changes`) != 2 || countRows(t, s, `SELECT COUNT(*) FROM quota_read_windows`) != 2 {
		t.Fatal("first observation did not record both windows")
	}
	// A partial report observes only five_hour and leaves the unchanged value.
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(2000, "partial", quotaWindow("five_hour", 10))); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_reads`) != 2 || countRows(t, s, `SELECT COUNT(*) FROM quota_window_changes`) != 2 {
		t.Fatal("unchanged partial window was duplicated")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_read_windows WHERE changed=0`) != 1 {
		t.Fatal("partial observed window was not retained")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_state WHERE window_id='weekly' AND used=20`) != 1 {
		t.Fatal("partial report erased the unobserved window")
	}
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(3000, "ready", quotaWindow("five_hour", 10), quotaWindow("weekly", 21))); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_changes`) != 3 {
		t.Fatal("changed window was not appended")
	}
	for _, status := range []string{"unsupported", "auth_required", "failed"} {
		if err := s.RecordQuotaRead(ctx, seq, quotaReport(4000, status, quotaWindow("five_hour", 99))); err != nil {
			t.Fatalf("%s read returned an error: %v", status, err)
		}
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_reads`) != 3 {
		t.Fatal("non-sampled status was stored")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_state WHERE window_id='five_hour' AND used=10`) != 1 {
		t.Fatal("non-sampled report changed window state")
	}
}

// An informational window is a display-only budget the saved key does not
// spend. Sampling it would make a later quota-value history charge an allowance
// the account never consumed. Informational windows are skipped before
// sample-specific validation, so an unusable secondary can never reject a valid
// primary observation.
func TestQuotaRecordReadSkipsInformationalWindowsBeforeValidation(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	main := quotaWindow("monthly-vibe", 10)
	info := quotaWindow("monthly-studio", 99)
	info.Informational = true
	inf, nan := math.Inf(1), math.NaN()
	info.Used, info.Limit, info.Remaining = &inf, &inf, &nan
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(1000, "ready", main, info)); err != nil {
		t.Fatalf("informational window rejected the primary sample: %v", err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_read_windows`) != 1 ||
		countRows(t, s, `SELECT COUNT(*) FROM quota_window_changes`) != 1 ||
		countRows(t, s, `SELECT COUNT(*) FROM quota_window_state`) != 1 {
		t.Fatal("informational window was sampled")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_state WHERE window_id='monthly-vibe' AND used=10`) != 1 {
		t.Fatal("primary window was not preserved")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_state WHERE window_id='monthly-studio'`) != 0 {
		t.Fatal("informational window left durable state")
	}
}

func TestQuotaRecordReadUsageBucketsAndExplicitUnknowns(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	base := int64(10) * quotaBucketMS
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(base-1, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	quotaAttempt(t, s, seq, 1, "acme", base+1, &AttemptOutcome{FinishedAtMS: base + 2, Status: "completed", CommitState: "yes", Usage: intentUsage(quotaToken(10), quotaToken(5), quotaToken(3), quotaState("complete"))})
	quotaAttempt(t, s, seq, 2, "acme", base+quotaBucketMS, &AttemptOutcome{FinishedAtMS: base + quotaBucketMS + 2, Status: "failed", CommitState: "no", Usage: intentUsage(quotaToken(4), nil, quotaToken(2), nil)})
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(base+2*quotaBucketMS, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas`) != 2 {
		t.Fatal("usage deltas were not split by the 30-minute start bucket")
	}
	var (
		requests, cachedUnknown, incomplete, failed int64
		prompt, cached, output                      sql.NullInt64
	)
	if err := s.db.QueryRow(`SELECT requests,prompt_tokens,cached_tokens,output_tokens,cached_unknown_requests,incomplete_usage_requests,failed_requests FROM quota_usage_deltas WHERE model_id=? AND bucket_start_ms=?`, hotInput(1).Binding.ModelID, base).Scan(&requests, &prompt, &cached, &output, &cachedUnknown, &incomplete, &failed); err != nil {
		t.Fatal(err)
	}
	if requests != 1 || !prompt.Valid || prompt.Int64 != 10 || !cached.Valid || cached.Int64 != 5 || !output.Valid || output.Int64 != 3 || cachedUnknown != 0 || incomplete != 0 || failed != 0 {
		t.Fatalf("complete bucket wrong: requests=%d prompt=%v cached=%v output=%v unknown=%d incomplete=%d failed=%d", requests, prompt, cached, output, cachedUnknown, incomplete, failed)
	}
	if err := s.db.QueryRow(`SELECT requests,prompt_tokens,cached_tokens,output_tokens,cached_unknown_requests,incomplete_usage_requests,failed_requests FROM quota_usage_deltas WHERE bucket_start_ms=?`, base+quotaBucketMS).Scan(&requests, &prompt, &cached, &output, &cachedUnknown, &incomplete, &failed); err != nil {
		t.Fatal(err)
	}
	if requests != 1 || !prompt.Valid || prompt.Int64 != 4 || cached.Valid || !output.Valid || output.Int64 != 2 || cachedUnknown != 1 || incomplete != 1 || failed != 1 {
		t.Fatalf("explicit-unknown bucket wrong: requests=%d prompt=%v cached=%v output=%v unknown=%d incomplete=%d failed=%d", requests, prompt, cached, output, cachedUnknown, incomplete, failed)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_attempt_attributions`) != 2 {
		t.Fatal("attempt attribution ledger is not exactly once")
	}
}

func TestQuotaIntervalBoundariesAreOpenClose(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	base := int64(20) * quotaBucketMS
	// A finish exactly at the previous boundary belongs to the preceding
	// (baseline) interval and is never rebucketed into the new one.
	quotaAttempt(t, s, seq, 20, "acme", base-10, &AttemptOutcome{FinishedAtMS: base, Status: "completed", CommitState: "yes", Usage: intentUsage(quotaToken(1), quotaToken(0), quotaToken(1), quotaState("complete"))})
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(base, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	// A finish exactly at the current read boundary belongs to (prev,current].
	quotaAttempt(t, s, seq, 21, "acme", base+1, &AttemptOutcome{FinishedAtMS: base + quotaBucketMS, Status: "completed", CommitState: "yes", Usage: intentUsage(quotaToken(2), quotaToken(0), quotaToken(2), quotaState("complete"))})
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(base+quotaBucketMS, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas`) != 1 {
		t.Fatal("interval boundary was open at both ends")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas WHERE requests=1 AND prompt_tokens=2 AND output_tokens=2 AND bucket_start_ms=?`, base) != 1 {
		t.Fatal("closed-boundary contribution was not recorded in its start bucket")
	}
}

func TestQuotaLateTerminalAndRecoveryUseClosedIntervalOnce(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	base := int64(10) * quotaBucketMS
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(base-1, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	// Sample commits while this attempt is still inflight; its later finish has
	// a timestamp inside the already-closed interval, so it must be added once.
	in := quotaAttempt(t, s, seq, 3, "acme", base+1, nil)
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(base+quotaBucketMS, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas`) != 0 {
		t.Fatal("inflight attempt was counted by the sample")
	}
	if err := s.FinishAttempt(ctx, AttemptOutcome{RequestID: in.RequestID, Number: 1, FinishedAtMS: base + quotaBucketMS - 1, Status: "failed", CommitState: "no", Usage: intentUsage(quotaToken(7), nil, quotaToken(1), quotaState("partial"))}); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas WHERE requests=1 AND prompt_tokens=7 AND output_tokens=1 AND cached_unknown_requests=1 AND incomplete_usage_requests=1 AND failed_requests=1`) != 1 {
		t.Fatal("late terminal was not folded into its closed interval")
	}
	if err := s.FinishAttempt(ctx, AttemptOutcome{RequestID: in.RequestID, Number: 1, FinishedAtMS: base + quotaBucketMS - 1, Status: "failed", CommitState: "no", Usage: intentUsage(quotaToken(7), nil, quotaToken(1), quotaState("partial"))}); err != nil {
		t.Fatal("equal terminal retry failed")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas WHERE requests=1`) != 1 {
		t.Fatal("late terminal was double counted")
	}

	// Recovery is the same terminal transition, including when it lands in an
	// interval that was already closed.
	recovering := quotaAttempt(t, s, seq, 4, "acme", base+quotaBucketMS+10, nil)
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(base+2*quotaBucketMS, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	s.now = func() int64 { return base + 2*quotaBucketMS - 1 }
	if err := s.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas WHERE failed_requests=1 AND incomplete_usage_requests=1`) != 2 {
		t.Fatalf("recovery did not add its closed-interval contribution: %d", countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas WHERE failed_requests=1`))
	}
	rows, err := s.ReadAttempts(ctx, recovering.RequestID)
	if err != nil || len(rows) != 1 || rows[0].Status != "interrupted" {
		t.Fatal("recovery did not mark the attempt", rows, err)
	}
	if err := s.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas WHERE failed_requests=1`) != 2 {
		t.Fatal("repeated recovery double counted")
	}
}

func TestQuotaInflightAfterReadCountsNextInterval(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	base := int64(30) * quotaBucketMS
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(base-1, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	in := quotaAttempt(t, s, seq, 40, "acme", base+1, nil)
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(base+quotaBucketMS, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas`) != 0 {
		t.Fatal("in-flight attempt was counted before it finished")
	}
	if err := s.FinishAttempt(ctx, AttemptOutcome{RequestID: in.RequestID, Number: 1, FinishedAtMS: base + quotaBucketMS + 1, Status: "completed", CommitState: "yes", Usage: intentUsage(quotaToken(8), quotaToken(3), quotaToken(4), quotaState("complete"))}); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas`) != 0 {
		t.Fatal("attempt finishing after the read was backdated into the closed interval")
	}
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(base+2*quotaBucketMS, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas d JOIN quota_reads r ON r.read_id=d.read_id WHERE r.checked_at_ms=? AND d.requests=1 AND d.prompt_tokens=8 AND d.cached_tokens=3 AND d.output_tokens=4`, base+2*quotaBucketMS) != 1 {
		t.Fatal("in-flight attempt did not land in the next interval")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas d JOIN quota_reads r ON r.read_id=d.read_id WHERE r.checked_at_ms=?`, base+quotaBucketMS) != 0 {
		t.Fatal("in-flight attempt was rebucketed into the earlier interval")
	}
}

func TestQuotaBaselineRestartGapAndRegressingClock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(1000, "ready", quotaWindow("five_hour", 5))); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas`) != 0 {
		t.Fatal("baseline read created a zero interval")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, path)
	// The durable predecessor survives a restart.
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(2000, "ready", quotaWindow("five_hour", 5))); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_reads WHERE checked_at_ms=2000 AND interval_from_ms=1000 AND interval_incomplete=0`) != 1 {
		t.Fatal("restart did not continue the durable interval")
	}
	// A duplicate and a regressed timestamp are kept as read evidence but do not
	// move the interval or replace newer window state.
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(2000, "ready", quotaWindow("five_hour", 99))); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(1500, "ready", quotaWindow("five_hour", 98))); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_reads WHERE interval_from_ms IS NULL`) != 3 {
		t.Fatal("duplicate/regressed reads manufactured an interval")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_sequences WHERE sequence_id=? AND last_read_ms=2000`, seq) != 1 {
		t.Fatal("duplicate/regressed read moved the durable boundary")
	}
	// The duplicate observation is retained in read order; the regressed one is
	// stale and must not overwrite it.
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_state WHERE sequence_id=? AND window_id='five_hour' AND used=99`, seq) != 1 {
		t.Fatal("duplicate observation was dropped or a regressed read replaced newer state")
	}
	// A >72h gap is marked incomplete and still records known contributions
	// rather than fabricating a zero interval or dropping surviving detail.
	quotaAttempt(t, s, seq, 7, "acme", 2500, &AttemptOutcome{FinishedAtMS: 2600, Status: "completed", CommitState: "yes", Usage: intentUsage(quotaToken(6), quotaToken(2), quotaToken(3), quotaState("complete"))})
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(2000+quotaIncompleteGapMS+1, "ready", quotaWindow("five_hour", 5))); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_reads WHERE checked_at_ms=? AND interval_from_ms=2000 AND interval_incomplete=1`, 2000+quotaIncompleteGapMS+1) != 1 {
		t.Fatal("72h gap was not marked incomplete")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas WHERE requests=1 AND prompt_tokens=6 AND cached_tokens=2 AND output_tokens=3 AND incomplete_usage_requests=0 AND failed_requests=0`) != 1 {
		t.Fatal("incomplete gap dropped its known contribution")
	}
}

func TestQuotaRotationKeepsExplicitOldSequence(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	oldSeq := observeQuota(t, s, "acme", quotaFingerprint(1))
	base := int64(10) * quotaBucketMS
	if err := s.RecordQuotaRead(ctx, oldSeq, quotaReport(base-1, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	// This attempt is stamped to the old sequence while it is current. The read
	// closes an interval containing its eventual finish time.
	in := quotaAttempt(t, s, oldSeq, 5, "acme", base+1, nil)
	if err := s.RecordQuotaRead(ctx, oldSeq, quotaReport(base+quotaBucketMS, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	newSeq := observeQuota(t, s, "acme", quotaFingerprint(2))
	if newSeq <= oldSeq {
		t.Fatal("rotation did not advance the sequence")
	}
	if err := s.RecordQuotaRead(ctx, oldSeq, quotaReport(base+2*quotaBucketMS, "ready", quotaWindow("five_hour", 1))); !storeCode(err, CodeQuotaSequenceStale) {
		t.Fatalf("obsolete read accepted: %v", err)
	}
	if err := s.FinishAttempt(ctx, AttemptOutcome{RequestID: in.RequestID, Number: 1, FinishedAtMS: base + quotaBucketMS - 1, Status: "completed", CommitState: "yes", Usage: intentUsage(quotaToken(9), quotaToken(1), quotaToken(2), quotaState("complete"))}); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas d JOIN quota_reads r ON r.read_id=d.read_id WHERE r.sequence_id=? AND d.requests=1 AND d.prompt_tokens=9`, oldSeq) != 1 {
		t.Fatal("explicit old sequence lost its late contribution")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas d JOIN quota_reads r ON r.read_id=d.read_id WHERE r.sequence_id=?`, newSeq) != 0 {
		t.Fatal("old attempt was attributed across rotation")
	}
	// Unclassified attempts never inherit a current sequence.
	unclassified := quotaAttempt(t, s, 0, 6, "acme", base+2*quotaBucketMS+1, &AttemptOutcome{FinishedAtMS: base + 2*quotaBucketMS + 2, Status: "completed", CommitState: "yes", Usage: intentUsage(quotaToken(5), quotaToken(0), quotaToken(1), quotaState("complete"))})
	if err := s.RecordQuotaRead(ctx, newSeq, quotaReport(base+3*quotaBucketMS, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas d JOIN quota_reads r ON r.read_id=d.read_id WHERE r.sequence_id=?`, newSeq) != 0 {
		t.Fatal("unclassified attempt was guessed into the current sequence")
	}
	var stored sql.NullInt64
	if err := s.db.QueryRow(`SELECT quota_sequence_id FROM request_attempts WHERE request_id=?`, unclassified.RequestID).Scan(&stored); err != nil || stored.Valid {
		t.Fatalf("unclassified attempt stamp = %v err=%v", stored, err)
	}
	if err := s.RecordQuotaRead(ctx, newSeq, quotaReport(base+4*quotaBucketMS, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
}

func TestQuotaAtomicSampleRollback(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(1000, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `CREATE TRIGGER block_quota_window BEFORE INSERT ON quota_window_changes BEGIN SELECT RAISE(ABORT,'synthetic'); END`)
	err := s.RecordQuotaRead(ctx, seq, quotaReport(2000, "ready", quotaWindow("five_hour", 2)))
	if err == nil {
		t.Fatal("interrupted sample succeeded")
	}
	mustExec(t, s, `DROP TRIGGER block_quota_window`)
	if countRows(t, s, `SELECT COUNT(*) FROM quota_reads`) != 1 || countRows(t, s, `SELECT COUNT(*) FROM quota_read_windows`) != 1 {
		t.Fatal("failed sample left a read or observation row")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_sequences WHERE sequence_id=? AND last_read_ms=1000`, seq) != 1 {
		t.Fatal("failed sample advanced the durable boundary")
	}
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(2000, "ready", quotaWindow("five_hour", 2))); err != nil {
		t.Fatal("retry after rollback failed")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_changes`) != 2 {
		t.Fatal("successful retry did not append the change")
	}
}

func TestQuotaPurgePreservesAnchorAndWindowState(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(1000, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= quotaRetentionBatch+5; i++ {
		if err := s.RecordQuotaRead(ctx, seq, quotaReport(1000+int64(i), "ready", quotaWindow("five_hour", 1))); err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := s.PurgeQuotaSamplesBefore(ctx, time.UnixMilli(10_000))
	if err != nil || deleted != quotaRetentionBatch {
		t.Fatalf("first purge = %d, %v", deleted, err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_reads`) != 6 {
		t.Fatalf("unexpected read count after first purge: %d", countRows(t, s, `SELECT COUNT(*) FROM quota_reads`))
	}
	deleted, err = s.PurgeQuotaSamplesBefore(ctx, time.UnixMilli(10_000))
	if err != nil || deleted != 5 {
		t.Fatalf("second purge = %d, %v", deleted, err)
	}
	deleted, err = s.PurgeQuotaSamplesBefore(ctx, time.UnixMilli(10_000))
	if err != nil || deleted != 0 {
		t.Fatalf("converged purge = %d, %v", deleted, err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_reads`) != 1 {
		t.Fatal("purge deleted the durable interval anchor")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_state WHERE sequence_id=? AND window_id='five_hour' AND used=1`, seq) != 1 {
		t.Fatal("purge lost window dedupe state")
	}
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(20_000, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_changes`) != 1 {
		t.Fatal("post-purge unchanged window was appended again")
	}
}

func TestQuotaPurgeWindowAbsentUntilUnchangedReappearance(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	for _, r := range []quota.Report{
		quotaReport(1000, "ready", quotaWindow("daily", 1)),
		quotaReport(2000, "partial"),
	} {
		if err := s.RecordQuotaRead(ctx, seq, r); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.PurgeQuotaSamplesBefore(ctx, time.UnixMilli(3000)); n != 1 || err != nil {
		t.Fatalf("purged %d: %v", n, err)
	}
	for _, r := range []quota.Report{
		quotaReport(4000, "ready", quotaWindow("daily", 1)),
		quotaReport(5000, "ready", quotaWindow("daily", 1)),
		quotaReport(6000, "ready", quotaWindow("daily", 2)),
	} {
		if err := s.RecordQuotaRead(ctx, seq, r); err != nil {
			t.Fatal(err)
		}
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_changes c JOIN quota_reads r ON r.read_id=c.read_id WHERE r.checked_at_ms=4000 AND c.used=1`) != 1 {
		t.Fatal("the first reappearing observation lost its historical value")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_changes`) != 2 {
		t.Fatal("unchanged duplicate produced a history row")
	}
}

func TestQuotaSchemaRejectsTamperedRows(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(1000, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`PRAGMA ignore_check_constraints=ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE quota_reads SET status='unsupported'`); err != nil {
		t.Fatal(err)
	}
	if err := validateSchemaSurface(ctx, s.db, latestVersion()); err == nil {
		t.Fatal("tampered quota read accepted")
	}
}

func TestQuotaMigration016UpgradeAndInterruption(t *testing.T) {
	ctx := context.Background()
	m := mustMigrationVersion(t, 16)
	stages := []string{
		"sampling_meta", "sequences", "reads", "read_windows", "window_state",
		"window_changes", "usage_deltas", "attempt_attribution", "attempt_stamp",
		"indexes", "ledger", "final_validation", "before_commit",
	}
	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			s := quotaV15Store(t, path)
			defer s.Close()
			if err := validateSchemaSurface(ctx, s.db, 15); err != nil {
				t.Fatal(err)
			}
			reached := false
			err := s.applyMigrationWithHook(ctx, m, func(at string) error {
				if at == stage {
					reached = true
					return fmt.Errorf("PRIVATE_SENTINEL")
				}
				return nil
			})
			if err == nil || !reached || strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
				t.Fatalf("stage=%s reached=%v err=%v", stage, reached, err)
			}
			if err := validateSchemaSurface(ctx, s.db, 15); err != nil {
				t.Fatalf("rollback damaged v15: %v", err)
			}
			if got := latestVersionApplied(t, s); got != 15 {
				t.Fatalf("failed migration advanced ledger to %d", got)
			}
		})
	}

	t.Run("upgrade", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "router.db")
		s := quotaV15Store(t, path)
		ctx2 := context.Background()
		in := hotInput(900)
		in.Binding.ProviderID = "acme"
		if err := s.StartTurn(ctx2, in); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO request_attempts(request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,status,downstream_commit_state) VALUES(?,1,'acme',?,?,?,'initial',1000,'inflight','no')`, in.RequestID, in.Binding.ModelID, in.UpstreamModel, in.ConfigRevision); err != nil {
			t.Fatal(err)
		}
		before := dumpRows(t, s.db, `SELECT request_id,attempt_no,status FROM request_attempts ORDER BY 1,2`)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		upgraded := openTestStore(t, path)
		if got := latestVersionApplied(t, upgraded); got != 17 {
			t.Fatalf("upgrade version = %d", got)
		}
		if err := validateSchemaSurface(ctx2, upgraded.db, 17); err != nil {
			t.Fatal(err)
		}
		if after := dumpRows(t, upgraded.db, `SELECT request_id,attempt_no,status FROM request_attempts ORDER BY 1,2`); !equalStringSlices(before, after) {
			t.Fatal("upgrade changed legacy attempt rows")
		}
		var sequence sql.NullInt64
		if err := upgraded.db.QueryRow(`SELECT quota_sequence_id FROM request_attempts WHERE request_id=?`, in.RequestID).Scan(&sequence); err != nil || sequence.Valid {
			t.Fatalf("legacy attempt stamp = %v err=%v", sequence, err)
		}
	})
}

func quotaV15Store(t *testing.T, path string) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, now: wallClockMS, path: path}
	for _, migration := range migrations[:15] {
		if err := s.applyMigration(context.Background(), migration); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	return s
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestQuotaAttemptStampValidation(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	in := hotInput(30)
	in.Binding.ProviderID = "beta"
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	start := AttemptStart{RequestID: in.RequestID, Number: 1, ProviderID: "beta", ModelID: in.Binding.ModelID, UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision, StartedAtMS: 1000, Reason: "initial", QuotaSequenceID: seq}
	if err := s.StartAttempt(ctx, start); !storeCode(err, CodeInvalidInput) {
		t.Fatalf("cross-provider quota stamp accepted: %v", err)
	}
	start.QuotaSequenceID = 999999
	if err := s.StartAttempt(ctx, start); !storeCode(err, CodeInvalidInput) {
		t.Fatalf("missing quota sequence accepted: %v", err)
	}
	start.QuotaSequenceID = 0
	if err := s.StartAttempt(ctx, start); err != nil {
		t.Fatal(err)
	}
	var stamp sql.NullInt64
	if err := s.db.QueryRow(`SELECT quota_sequence_id FROM request_attempts WHERE request_id=?`, in.RequestID).Scan(&stamp); err != nil || stamp.Valid {
		t.Fatalf("zero stamp was not stored NULL: %v %v", stamp, err)
	}
}

func TestQuotaPurgeKeepsAnchorWhenNewestReadRegressed(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(1000, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(2000, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(1500, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	for {
		deleted, err := s.PurgeQuotaSamplesBefore(ctx, time.UnixMilli(10_000))
		if err != nil {
			t.Fatal(err)
		}
		if deleted == 0 {
			break
		}
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_reads`) != 2 {
		t.Fatalf("purge lost the newer observation or the dormant interval anchor: %d", countRows(t, s, `SELECT COUNT(*) FROM quota_reads`))
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_reads WHERE checked_at_ms=2000`) != 1 || countRows(t, s, `SELECT COUNT(*) FROM quota_reads WHERE checked_at_ms=1500`) != 1 {
		t.Fatal("the boundary anchor and the newest read were not both preserved")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_sequences WHERE sequence_id=? AND last_read_ms=2000`, seq) != 1 {
		t.Fatal("purge changed the durable boundary")
	}
}

func TestQuotaUnknownSequenceMarksIntervalIncompleteWithoutCharging(t *testing.T) {
	ctx := context.Background()
	base := int64(40) * quotaBucketMS

	t.Run("sample after terminal", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		seq := observeQuota(t, s, "acme", quotaFingerprint(1))
		// Pre-baseline unknown usage must not penalize the baseline itself.
		quotaAttempt(t, s, 0, 50, "acme", base-100, &AttemptOutcome{FinishedAtMS: base - 99, Status: "completed", CommitState: "yes", Usage: intentUsage(quotaToken(1), quotaToken(0), quotaToken(1), quotaState("complete"))})
		if err := s.RecordQuotaRead(ctx, seq, quotaReport(base, "ready", quotaWindow("five_hour", 1))); err != nil {
			t.Fatal(err)
		}
		quotaAttempt(t, s, 0, 51, "acme", base+1, &AttemptOutcome{FinishedAtMS: base + 2, Status: "completed", CommitState: "yes", Usage: intentUsage(quotaToken(2), quotaToken(0), quotaToken(2), quotaState("complete"))})
		if err := s.RecordQuotaRead(ctx, seq, quotaReport(base+quotaBucketMS, "ready", quotaWindow("five_hour", 1))); err != nil {
			t.Fatal(err)
		}
		if countRows(t, s, `SELECT COUNT(*) FROM quota_reads WHERE checked_at_ms=? AND interval_incomplete=1`, base+quotaBucketMS) != 1 {
			t.Fatal("unknown sample terminal did not mark the interval incomplete")
		}
		if countRows(t, s, `SELECT COUNT(*) FROM quota_reads WHERE checked_at_ms=? AND interval_incomplete=0`, base) != 1 {
			t.Fatal("baseline was penalized for pre-baseline unknown usage")
		}
		if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas`) != 0 {
			t.Fatal("unknown attempt was charged")
		}
	})

	t.Run("late finish", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		seq := observeQuota(t, s, "acme", quotaFingerprint(1))
		if err := s.RecordQuotaRead(ctx, seq, quotaReport(base, "ready", quotaWindow("five_hour", 1))); err != nil {
			t.Fatal(err)
		}
		in := quotaAttempt(t, s, 0, 52, "acme", base+1, nil)
		if err := s.RecordQuotaRead(ctx, seq, quotaReport(base+quotaBucketMS, "ready", quotaWindow("five_hour", 1))); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishAttempt(ctx, AttemptOutcome{RequestID: in.RequestID, Number: 1, FinishedAtMS: base + quotaBucketMS - 1, Status: "failed", CommitState: "no"}); err != nil {
			t.Fatal(err)
		}
		if countRows(t, s, `SELECT COUNT(*) FROM quota_reads WHERE checked_at_ms=? AND interval_incomplete=1`, base+quotaBucketMS) != 1 {
			t.Fatal("late unknown terminal did not mark the closed interval incomplete")
		}
		if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas`) != 0 {
			t.Fatal("late unknown terminal was charged")
		}
	})

	t.Run("recovery", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		seq := observeQuota(t, s, "acme", quotaFingerprint(1))
		if err := s.RecordQuotaRead(ctx, seq, quotaReport(base, "ready", quotaWindow("five_hour", 1))); err != nil {
			t.Fatal(err)
		}
		quotaAttempt(t, s, 0, 53, "acme", base+1, nil)
		if err := s.RecordQuotaRead(ctx, seq, quotaReport(base+quotaBucketMS, "ready", quotaWindow("five_hour", 1))); err != nil {
			t.Fatal(err)
		}
		s.now = func() int64 { return base + quotaBucketMS - 1 }
		if err := s.RecoverInterrupted(ctx); err != nil {
			t.Fatal(err)
		}
		if countRows(t, s, `SELECT COUNT(*) FROM quota_reads WHERE checked_at_ms=? AND interval_incomplete=1`, base+quotaBucketMS) != 1 {
			t.Fatal("recovered unknown terminal did not mark the closed interval incomplete")
		}
		if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas`) != 0 {
			t.Fatal("recovered unknown terminal was charged")
		}
	})

	t.Run("explicit other sequence is not unknown", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		oldSeq := observeQuota(t, s, "acme", quotaFingerprint(1))
		if err := s.RecordQuotaRead(ctx, oldSeq, quotaReport(base, "ready", quotaWindow("five_hour", 1))); err != nil {
			t.Fatal(err)
		}
		newSeq := observeQuota(t, s, "acme", quotaFingerprint(2))
		if err := s.RecordQuotaRead(ctx, newSeq, quotaReport(base+quotaBucketMS, "ready", quotaWindow("five_hour", 1))); err != nil {
			t.Fatal(err)
		}
		quotaAttempt(t, s, oldSeq, 54, "acme", base+quotaBucketMS+1, &AttemptOutcome{FinishedAtMS: base + quotaBucketMS + 2, Status: "completed", CommitState: "yes", Usage: intentUsage(quotaToken(3), quotaToken(0), quotaToken(3), quotaState("complete"))})
		if err := s.RecordQuotaRead(ctx, newSeq, quotaReport(base+2*quotaBucketMS, "ready", quotaWindow("five_hour", 1))); err != nil {
			t.Fatal(err)
		}
		if countRows(t, s, `SELECT COUNT(*) FROM quota_reads WHERE checked_at_ms=? AND interval_incomplete=1`, base+2*quotaBucketMS) != 0 {
			t.Fatal("explicit other sequence was treated as unknown")
		}
		if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas`) != 0 {
			t.Fatal("explicit other sequence was charged to the current interval")
		}
	})
}

func TestQuotaPurgeRetiredSequenceKeepsFirstRetainedWindowValue(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(1000, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(3000, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(4000, "ready", quotaWindow("five_hour", 2))); err != nil {
		t.Fatal(err)
	}
	if err := s.BreakQuotaScope(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	for {
		deleted, err := s.PurgeQuotaSamplesBefore(ctx, time.UnixMilli(2000))
		if err != nil {
			t.Fatal(err)
		}
		if deleted == 0 {
			break
		}
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_reads`) != 2 || countRows(t, s, `SELECT COUNT(*) FROM quota_reads WHERE checked_at_ms=1000`) != 0 {
		t.Fatal("retired expired read was not deleted or retained reads were lost")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_changes c JOIN quota_reads r ON r.read_id=c.read_id WHERE r.checked_at_ms=3000 AND c.used=1`) != 1 {
		t.Fatal("pre-cutoff window value was not retained on the first retained read")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_read_windows w JOIN quota_reads r ON r.read_id=w.read_id WHERE r.checked_at_ms=3000 AND w.changed=1`) != 1 {
		t.Fatal("retained baseline observation was not marked changed")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_changes`) != 2 {
		t.Fatalf("old change facts did not expire cleanly: %d", countRows(t, s, `SELECT COUNT(*) FROM quota_window_changes`))
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_state WHERE sequence_id=? AND used=2`, seq) != 1 {
		t.Fatal("retired sequence with retained reads lost its latest window state")
	}
	if err := validateSchemaSurface(ctx, s.db, latestVersion()); err != nil {
		t.Fatalf("purged baseline broke the schema relations: %v", err)
	}
}

func TestQuotaPurgeDropsExpiredRetiredHistoryInBatches(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := observeQuota(t, s, "acme", quotaFingerprint(1))
	for i := 0; i <= quotaRetentionBatch; i++ {
		if err := s.RecordQuotaRead(ctx, seq, quotaReport(1000+int64(i), "ready", quotaWindow("five_hour", 1))); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.BreakQuotaScope(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	deleted, err := s.PurgeQuotaSamplesBefore(ctx, time.UnixMilli(10_000))
	if err != nil || deleted != quotaRetentionBatch {
		t.Fatalf("first retired purge = %d, %v", deleted, err)
	}
	deleted, err = s.PurgeQuotaSamplesBefore(ctx, time.UnixMilli(10_000))
	if err != nil || deleted != 1 {
		t.Fatalf("second retired purge = %d, %v", deleted, err)
	}
	deleted, err = s.PurgeQuotaSamplesBefore(ctx, time.UnixMilli(10_000))
	if err != nil || deleted != 0 {
		t.Fatalf("converged retired purge = %d, %v", deleted, err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_reads`) != 0 {
		t.Fatal("retired sequence kept an expired anchor forever")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_state`) != 0 {
		t.Fatal("empty retired sequence kept window state")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_window_changes`) != 0 || countRows(t, s, `SELECT COUNT(*) FROM quota_read_windows`) != 0 {
		t.Fatal("empty retired sequence kept window history")
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_sequences WHERE sequence_id=? AND current=0`, seq) != 1 {
		t.Fatal("retired sequence identity was lost")
	}
	if err := validateSchemaSurface(ctx, s.db, latestVersion()); err != nil {
		t.Fatalf("empty retired purge broke the schema relations: %v", err)
	}
}
