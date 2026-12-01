package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"sluice/internal/quota"
	"sluice/internal/quotavalue"
)

func quotaValueFloat(v float64) *float64 { return &v }
func quotaValueInt(v int64) *int64       { return &v }
func quotaValueTime(ms int64) *time.Time {
	t := time.UnixMilli(ms).UTC()
	return &t
}

// quotaValueSequence pins the store clock only long enough to open the
// incarnation at a synthetic time; read timestamps come from the report.
func quotaValueSequence(t *testing.T, s *Store, provider string, openedAt int64, fingerprint [32]byte) int64 {
	t.Helper()
	previous := s.now
	s.now = func() int64 { return openedAt }
	defer func() { s.now = previous }()
	sequence, err := s.ObserveQuotaScope(context.Background(), provider, fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	return sequence
}

func quotaValueReport(at int64, provider, vendor string, windows ...quota.Window) quota.Report {
	out := quotaReport(at, "ready", windows...)
	out.Provider = provider
	out.Vendor = vendor
	return out
}

func requireQuotaObservation(t *testing.T, read quotavalue.Read, used *float64, limit *float64, pct *float64, reset *int64) {
	t.Helper()
	if read.Observation == nil {
		t.Fatalf("read %d has no observation", read.AtMS)
	}
	checkFloat := func(name string, got, want *float64) {
		t.Helper()
		if (got == nil) != (want == nil) || got != nil && *got != *want {
			t.Fatalf("read %d %s = %v, want %v", read.AtMS, name, got, want)
		}
	}
	checkFloat("used", read.Observation.Used, used)
	checkFloat("limit", read.Observation.Limit, limit)
	checkFloat("used_percent", read.Observation.UsedPercent, pct)
	if (read.Observation.ResetMS == nil) != (reset == nil) || reset != nil && *read.Observation.ResetMS != *reset {
		t.Fatalf("read %d reset = %v, want %v", read.AtMS, read.Observation.ResetMS, reset)
	}
}

func TestQuotaValueEvidenceObservations(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := quotaValueSequence(t, s, "acme", 1000, quotaFingerprint(1))
	zero, twentyFive, one, hundred, pct0, pct25, pct30 := 0.0, 25.0, 1.0, 100.0, 0.0, 25.0, 30.0
	fiveHour := func(used, limit, pct *float64, reset *int64) quota.Window {
		return quota.Window{ID: "five_hour", Unit: "percent", Used: used, Limit: limit, UsedPercent: pct, ResetsAt: quotaValueTime(*reset), Currency: "USD"}
	}
	write := func(at int64, status string, windows ...quota.Window) {
		t.Helper()
		report := quotaReport(at, status, windows...)
		if err := s.RecordQuotaRead(ctx, seq, report); err != nil {
			t.Fatal(err)
		}
	}
	// The first value is a real zero: Used/Limit/UsedPercent must stay zero
	// pointers, not become unknown.
	write(1000, "ready", fiveHour(&zero, &hundred, &pct0, quotaValueInt(9000)), quotaWindow("weekly", 20))
	// An unchanged observation still has a presence row and must reconstruct the
	// earlier value rather than disappearing from the history.
	write(2000, "partial", fiveHour(&zero, &hundred, &pct0, quotaValueInt(9000)))
	// A partial report that omits the window is explicitly absent at this read.
	write(3000, "partial", quotaWindow("weekly", 20))
	write(4000, "ready", fiveHour(&twentyFive, &hundred, &pct25, quotaValueInt(19000)))
	// Unknown numeric fields stay nil even while the window is present.
	write(5000, "ready", fiveHour(nil, nil, &pct30, quotaValueInt(19000)))
	// A reset jump is returned as raw observations; cycle donation is the
	// estimator's decision, not this adapter's.
	write(6000, "ready", fiveHour(&one, &hundred, &pct0, quotaValueInt(29000)))

	evidence, err := s.ReadQuotaEvidence(ctx, "acme", "five_hour", 1000, 6000)
	if err != nil {
		t.Fatal(err)
	}
	if !evidence.Active || evidence.SequenceID != seq {
		t.Fatalf("selected sequence=%d active=%v, want %d active", evidence.SequenceID, evidence.Active, seq)
	}
	if evidence.Provider != "acme" || evidence.Vendor != "vendor" || evidence.Window != "five_hour" {
		t.Fatalf("unexpected evidence identity: %+v", evidence)
	}
	if len(evidence.Reads) != 6 {
		t.Fatalf("reads = %d, want 6", len(evidence.Reads))
	}
	wantAt := []int64{1000, 2000, 3000, 4000, 5000, 6000}
	for i, read := range evidence.Reads {
		if read.AtMS != wantAt[i] {
			t.Fatalf("read %d at %d, want %d", i, read.AtMS, wantAt[i])
		}
		if read.Deltas == nil {
			t.Fatalf("read %d has nil deltas", i)
		}
	}
	if evidence.Reads[0].FromMS != nil || evidence.Reads[0].Incomplete {
		t.Fatalf("first read interval = %v incomplete=%v", evidence.Reads[0].FromMS, evidence.Reads[0].Incomplete)
	}
	for i, want := range []int64{1000, 2000, 3000, 4000, 5000} {
		from := evidence.Reads[i+1].FromMS
		if from == nil || *from != want {
			t.Fatalf("read %d from = %v, want %d", i+1, from, want)
		}
	}
	zeroReset, secondReset, thirdReset := int64(9000), int64(19000), int64(29000)
	requireQuotaObservation(t, evidence.Reads[0], &zero, &hundred, &pct0, &zeroReset)
	requireQuotaObservation(t, evidence.Reads[1], &zero, &hundred, &pct0, &zeroReset)
	if evidence.Reads[2].Observation != nil {
		t.Fatal("absent window was not explicit")
	}
	requireQuotaObservation(t, evidence.Reads[3], &twentyFive, &hundred, &pct25, &secondReset)
	requireQuotaObservation(t, evidence.Reads[4], nil, nil, &pct30, &secondReset)
	requireQuotaObservation(t, evidence.Reads[5], &one, &hundred, &pct0, &thirdReset)
	if evidence.Reads[0].Observation.Unit != "percent" || evidence.Reads[0].Observation.Currency != "USD" {
		t.Fatalf("unit/currency lost: %+v", evidence.Reads[0].Observation)
	}
}

func TestQuotaValueEvidenceSequenceCutoff(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	first := quotaValueSequence(t, s, "acme", 1000, quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, first, quotaReport(1000, "ready", quotaWindow("five_hour", 5))); err != nil {
		t.Fatal(err)
	}
	if err := s.BreakQuotaScope(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	second := quotaValueSequence(t, s, "acme", 2000, quotaFingerprint(1))
	if second <= first {
		t.Fatalf("incarnation did not advance: %d -> %d", first, second)
	}
	if err := s.RecordQuotaRead(ctx, second, quotaReport(3000, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}

	// Before the new incarnation opened, the old one owned the account. It is
	// now retired, so its readings remain readable but are not live evidence.
	evidence, err := s.ReadQuotaEvidence(ctx, "acme", "five_hour", 1000, 1500)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Active {
		t.Fatal("retired sequence still reported active")
	}
	if len(evidence.Reads) != 1 || evidence.Reads[0].AtMS != 1000 || *evidence.Reads[0].Observation.Used != 5 {
		t.Fatalf("pre-cutoff evidence bridged or lost reads: %+v", evidence.Reads)
	}
	// At the cutoff the newest incarnation owns the account even though it has
	// no read yet; an older sequence's window row must never satisfy the query.
	if _, err := s.ReadQuotaEvidence(ctx, "acme", "five_hour", 1000, 2500); !errors.Is(err, ErrQuotaWindowNotFound) {
		t.Fatalf("newest incarnation was bypassed: %v", err)
	}
	// Once the new incarnation has a read, only its reads are returned and it
	// alone is live.
	evidence, err = s.ReadQuotaEvidence(ctx, "acme", "five_hour", 1000, 3500)
	if err != nil {
		t.Fatal(err)
	}
	if !evidence.Active || len(evidence.Reads) != 1 || evidence.Reads[0].AtMS != 3000 || *evidence.Reads[0].Observation.Used != 1 {
		t.Fatalf("incarnations were bridged or activity lost: %+v", evidence)
	}
}

func TestQuotaValueEvidenceRetirementKeepsHistoryInactive(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	old := quotaValueSequence(t, s, "acme", 1000, quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, old, quotaValueReport(1500, "acme", "vendor-a", quotaWindow("five_hour", 5))); err != nil {
		t.Fatal(err)
	}
	// Deleting/changing the account retires the incarnation without a
	// successor; its evidence must stay readable and explicitly inactive.
	if err := s.BreakQuotaScope(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	evidence, err := s.ReadQuotaEvidence(ctx, "acme", "five_hour", 1000, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Active || evidence.Vendor != "vendor-a" || len(evidence.Reads) != 1 || *evidence.Reads[0].Observation.Used != 5 {
		t.Fatalf("retired evidence=%+v", evidence)
	}
	// A changed account under the same provider id opens a new sequence with a
	// different vendor. Now only the new sequence is live.
	replacement := quotaValueSequence(t, s, "acme", 3000, quotaFingerprint(2))
	if err := s.RecordQuotaRead(ctx, replacement, quotaValueReport(3500, "acme", "vendor-b", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	evidence, err = s.ReadQuotaEvidence(ctx, "acme", "five_hour", 1000, 4000)
	if err != nil {
		t.Fatal(err)
	}
	if !evidence.Active || evidence.Vendor != "vendor-b" || len(evidence.Reads) != 1 || *evidence.Reads[0].Observation.Used != 1 {
		t.Fatalf("replacement evidence=%+v", evidence)
	}
	// A historical query ending before the replacement opened still serves the
	// old readings, still marked inactive so no caller can price them as the
	// current identity.
	evidence, err = s.ReadQuotaEvidence(ctx, "acme", "five_hour", 1000, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Active || evidence.Vendor != "vendor-a" || len(evidence.Reads) != 1 || *evidence.Reads[0].Observation.Used != 5 {
		t.Fatalf("historical retired evidence=%+v", evidence)
	}
}

func TestQuotaValueEvidenceUsageDeltas(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	base := int64(100) * quotaBucketMS
	seq := quotaValueSequence(t, s, "acme", base-1000, quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(base-1, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	quotaAttempt(t, s, seq, 60, "acme", base+1, &AttemptOutcome{
		FinishedAtMS: base + 100, Status: "completed", CommitState: "yes",
		Usage: intentUsage(quotaToken(10), quotaToken(5), quotaToken(3), quotaState("complete")),
	})
	quotaAttempt(t, s, seq, 61, "acme", base+quotaBucketMS+1, &AttemptOutcome{
		FinishedAtMS: base + quotaBucketMS + 100, Status: "failed", CommitState: "no",
		Usage: intentUsage(quotaToken(4), nil, quotaToken(2), nil),
	})
	closeAt := base + 2*quotaBucketMS
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(closeAt, "ready", quotaWindow("five_hour", 2))); err != nil {
		t.Fatal(err)
	}
	lastAt := closeAt + quotaIncompleteGapMS + 1
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(lastAt, "ready", quotaWindow("five_hour", 3))); err != nil {
		t.Fatal(err)
	}

	evidence, err := s.ReadQuotaEvidence(ctx, "acme", "five_hour", base, lastAt)
	if err != nil {
		t.Fatal(err)
	}
	if len(evidence.Reads) != 3 {
		t.Fatalf("reads = %d, want baseline plus two samples", len(evidence.Reads))
	}
	closed := evidence.Reads[1]
	if closed.AtMS != closeAt || closed.FromMS == nil || *closed.FromMS != base-1 {
		t.Fatalf("closed read boundary = %+v", closed)
	}
	if len(closed.Deltas) != 2 {
		t.Fatalf("deltas = %d, want 2", len(closed.Deltas))
	}
	first, second := closed.Deltas[0], closed.Deltas[1]
	if first.BucketMS != base || second.BucketMS != base+quotaBucketMS {
		t.Fatalf("delta bucket order = %d,%d", first.BucketMS, second.BucketMS)
	}
	if first.ModelID != hotInput(60).Binding.ModelID || first.Upstream != "upstream" || first.Requests != 1 ||
		first.Prompt == nil || *first.Prompt != 10 || first.Cached == nil || *first.Cached != 5 ||
		first.Output == nil || *first.Output != 3 || first.CachedUnknown != 0 || first.IncompleteUsage != 0 || first.Failed != 0 {
		t.Fatalf("complete delta wrong: %+v", first)
	}
	if second.Requests != 1 || second.Prompt == nil || *second.Prompt != 4 || second.Cached != nil ||
		second.Output == nil || *second.Output != 2 || second.CachedUnknown != 1 ||
		second.IncompleteUsage != 1 || second.Failed != 1 {
		t.Fatalf("unknown-usage delta wrong: %+v", second)
	}
	last := evidence.Reads[2]
	if !last.Incomplete || last.FromMS == nil || *last.FromMS != closeAt {
		t.Fatalf("gap interval = %+v", last)
	}
	if len(evidence.Reads[0].Deltas) != 0 {
		t.Fatal("baseline read carried deltas")
	}
}

func TestQuotaValueEvidencePredecessorAndDeltas(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	feb := time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	mar := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	from := time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	oct := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	to := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	seq := quotaValueSequence(t, s, "acme", feb-1000, quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(feb, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	// This attempt closes in the March interval, so its delta belongs to the
	// March read. That read is loaded only as the predecessor, and its delta
	// must not leak into the requested range.
	quotaAttempt(t, s, seq, 70, "acme", mar-60_000, &AttemptOutcome{
		FinishedAtMS: mar - 30_000, Status: "completed", CommitState: "yes",
		Usage: intentUsage(quotaToken(7), quotaToken(0), quotaToken(1), quotaState("complete")),
	})
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(mar, "ready", quotaWindow("five_hour", 2))); err != nil {
		t.Fatal(err)
	}
	quotaAttempt(t, s, seq, 71, "acme", oct-60_000, &AttemptOutcome{
		FinishedAtMS: oct - 30_000, Status: "completed", CommitState: "yes",
		Usage: intentUsage(quotaToken(9), quotaToken(1), quotaToken(2), quotaState("complete")),
	})
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(oct, "ready", quotaWindow("five_hour", 3))); err != nil {
		t.Fatal(err)
	}

	// The effective load boundary is seven calendar months before "to" (April),
	// so March is the predecessor and October is the only in-range read.
	evidence, err := s.ReadQuotaEvidence(ctx, "acme", "five_hour", from, to)
	if err != nil {
		t.Fatal(err)
	}
	if len(evidence.Reads) != 2 {
		t.Fatalf("reads = %d, want predecessor plus in-range read", len(evidence.Reads))
	}
	if evidence.Reads[0].AtMS != mar || evidence.Reads[0].Observation == nil || *evidence.Reads[0].Observation.Used != 2 {
		t.Fatalf("predecessor wrong: %+v", evidence.Reads[0])
	}
	if len(evidence.Reads[0].Deltas) != 0 {
		t.Fatal("predecessor delta leaked into the range")
	}
	if evidence.Reads[1].AtMS != oct || len(evidence.Reads[1].Deltas) != 1 ||
		evidence.Reads[1].Deltas[0].Prompt == nil || *evidence.Reads[1].Deltas[0].Prompt != 9 {
		t.Fatalf("in-range read wrong: %+v", evidence.Reads[1])
	}
}

func TestQuotaValueEvidenceRetentionBaseline(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	seq := quotaValueSequence(t, s, "acme", 1000, quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(1000, "ready", quotaWindow("five_hour", 5))); err != nil {
		t.Fatal(err)
	}
	quotaAttempt(t, s, seq, 80, "acme", 1500, &AttemptOutcome{
		FinishedAtMS: 1900, Status: "completed", CommitState: "yes",
		Usage: intentUsage(quotaToken(3), quotaToken(0), quotaToken(1), quotaState("complete")),
	})
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(2000, "partial", quotaWindow("five_hour", 5))); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(3000, "partial", quotaWindow("five_hour", 5))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PurgeQuotaSamplesBefore(ctx, time.UnixMilli(2500).UTC()); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM quota_usage_deltas`) != 0 {
		t.Fatal("purge left an old usage bucket")
	}
	evidence, err := s.ReadQuotaEvidence(ctx, "acme", "five_hour", 1000, 3000)
	if err != nil {
		t.Fatal(err)
	}
	if len(evidence.Reads) != 1 || evidence.Reads[0].AtMS != 3000 {
		t.Fatalf("purged reads were resurrected: %+v", evidence.Reads)
	}
	requireQuotaObservation(t, evidence.Reads[0], quotaValueFloat(5), nil, nil, nil)
	if len(evidence.Reads[0].Deltas) != 0 {
		t.Fatal("purged delta survived")
	}
}

func TestQuotaWindowChoices(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	first := quotaValueSequence(t, s, "acme", 1000, quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, first, quotaValueReport(1000, "acme", "vendor-a", quotaWindow("five_hour", 1), quotaWindow("weekly", 2))); err != nil {
		t.Fatal(err)
	}
	if err := s.BreakQuotaScope(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	second := quotaValueSequence(t, s, "acme", 2000, quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, second, quotaValueReport(2000, "acme", "vendor-b", quotaWindow("five_hour", 3))); err != nil {
		t.Fatal(err)
	}
	bob := quotaValueSequence(t, s, "bob", 3000, quotaFingerprint(2))
	if err := s.RecordQuotaRead(ctx, bob, quotaValueReport(3000, "bob", "vendor-c", quotaWindow("weekly", 4))); err != nil {
		t.Fatal(err)
	}

	choices, err := s.ListQuotaWindows(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []quotavalue.Choice{
		{Provider: "acme", Vendor: "vendor-b", Window: "five_hour"},
		{Provider: "bob", Vendor: "vendor-c", Window: "weekly"},
	}
	if len(choices) != len(want) {
		t.Fatalf("choices = %+v, want %+v", choices, want)
	}
	for i := range want {
		if choices[i] != want[i] {
			t.Fatalf("choice %d = %+v, want %+v", i, choices[i], want[i])
		}
	}

	empty := openTestStore(t, filepath.Join(t.TempDir(), "empty.db"))
	got, err := empty.ListQuotaWindows(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("empty list = %#v", got)
	}
}

func TestQuotaValueEvidenceBounds(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	day := int64(24 * 60 * 60 * 1000)
	cases := []struct {
		provider, window string
		from, to         int64
	}{
		{"Bad", "five_hour", 0, 1},
		{"acme", "", 0, 1},
		{"acme", "five_hour", -1, 1},
		{"acme", "five_hour", 100, 100},
		{"acme", "five_hour", 0, 367 * day},
	}
	for _, tc := range cases {
		if _, err := s.ReadQuotaEvidence(ctx, tc.provider, tc.window, tc.from, tc.to); !storeCode(err, CodeInvalidInput) {
			t.Fatalf("%+v was not invalid: %v", tc, err)
		}
	}
	if _, err := s.ReadQuotaEvidence(ctx, "acme", "five_hour", 0, 1000); !errors.Is(err, ErrQuotaWindowNotFound) {
		t.Fatalf("unknown provider = %v", err)
	}
	seq := quotaValueSequence(t, s, "acme", 1000, quotaFingerprint(1))
	if err := s.RecordQuotaRead(ctx, seq, quotaReport(1000, "ready", quotaWindow("five_hour", 1))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadQuotaEvidence(ctx, "acme", "weekly", 1000, 2000); !errors.Is(err, ErrQuotaWindowNotFound) {
		t.Fatalf("unobserved window = %v", err)
	}
	// The incarnation opened after this query end.
	if _, err := s.ReadQuotaEvidence(ctx, "acme", "five_hour", 0, 500); !errors.Is(err, ErrQuotaWindowNotFound) {
		t.Fatalf("future incarnation = %v", err)
	}
}
