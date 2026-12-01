package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestSnapshotUsageWarmCutReadFencesNewWrite(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rollback bool
	}{
		{name: "advance"},
		{name: "cold-clock-rollback", rollback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			snapshotUsageEnable(t, s)
			if !tc.rollback {
				snapshotUsageWarmAt(t, s, snapshotUsageNoon) // published cut 11:55
			}
			later := snapshotUsageNoon + (10 * time.Minute).Milliseconds() // proposed cut 12:05
			clock := later
			s.now = func() int64 { return clock }
			ctx := context.WithValue(context.Background(), snapshotUsageWarmHookKey{}, func(stage string) {
				if stage == "cut-read" {
					if tc.rollback {
						clock = snapshotUsageNoon - (10 * time.Minute).Milliseconds()
					}
					// Both writes commit after the first cutoff query pins the WAL.
					snapshotUsageLegacy(t, s, 40, "alpha", snapshotUsageNoon, usageCompleteUsage(ptrI(10), ptrI(2), ptrI(3), "complete"))
				}
			})
			if err := s.WarmSnapshotUsage(ctx); err != nil {
				t.Fatal(err)
			}
			if got := snapshotUsageRead(t, s, later); !got.UsageTodayOmitted && (len(got.Providers) != 1 || got.Providers[0].PromptTokens != 10) {
				t.Fatalf("warm froze the insert out of both prefix and tail: %+v", got.Providers)
			}
			snapshotUsageWarmAt(t, s, later)
			if got := snapshotUsageRequireMatchesWhole(t, s, later); len(got.Providers) != 1 || got.Providers[0].PromptTokens != 10 {
				t.Fatalf("retry did not include the insert: %+v", got.Providers)
			}
		})
	}
}

func TestSnapshotUsageWarmSeesWriteRegisteredBeforeClaim(t *testing.T) {
	later := snapshotUsageNoon + (10 * time.Minute).Milliseconds()
	advancedCut := snapshotUsageNoon + (5 * time.Minute).Milliseconds()
	for _, tc := range []struct {
		name             string
		started, wantCut int64
	}{
		{"newly-frozen-band", snapshotUsageNoon, snapshotUsageFrozenCut},
		{"tail", advancedCut, advancedCut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			snapshotUsageEnable(t, s)
			snapshotUsageWarmAt(t, s, snapshotUsageNoon) // published cut 11:55
			ctx := context.Background()
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			in := usageStartInput(41, "snapshot-usage-endpoint", "alpha", "snapshot-usage-model", tc.started)
			if err := s.startTurnTx(ctx, tx, in); err != nil {
				t.Fatal(err)
			}
			// StartTurn's pre-commit registration: the row is in the current
			// tail but may overlap the next warm's cutoff.
			fence := s.beginSnapshotUsageWrite(ctx, in.StartedAtMS)
			defer fence.rollback()
			snapshotUsageWarmAt(t, s, later)
			if got := s.snapshotUsagePublished(); got == nil || got.cut != tc.wantCut {
				t.Fatalf("prefix during pending insert = %+v, want cut %d", got, tc.wantCut)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			fence.commit()
			if got := snapshotUsageRequireMatchesWhole(t, s, later); len(got.Providers) != 1 || got.Providers[0].Requests != 1 {
				t.Fatalf("pending insert not visible in the tail after commit: %+v", got.Providers)
			}
		})
	}
}

func TestSnapshotUsageWarmAllowsWriteAtResolvedCut(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	cut := snapshotUsageNoon - (2 * time.Minute).Milliseconds()
	in := usageStartInput(42, "snapshot-usage-endpoint", "alpha", "snapshot-usage-model", cut)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	later := snapshotUsageNoon + (10 * time.Minute).Milliseconds()
	s.now = func() int64 { return later }
	ctx := context.WithValue(context.Background(), snapshotUsageWarmHookKey{}, func(stage string) {
		if stage == "prefix" {
			snapshotUsageLegacy(t, s, 43, "beta", cut, usageCompleteUsage(ptrI(10), ptrI(2), ptrI(3), "complete"))
		}
	})
	if err := s.WarmSnapshotUsage(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.snapshotUsagePublished(); got == nil || got.cut != cut {
		t.Fatalf("write in the tail stopped the warm from advancing to the inflight cut: %+v", got)
	}
	if got := snapshotUsageRequireMatchesWhole(t, s, later); len(got.Providers) != 2 || got.Providers[1].PromptTokens != 10 {
		t.Fatalf("tail write not visible: %+v", got.Providers)
	}
}

// A warm that reads the pre-commit WAL must never publish a prefix that skips a
// range-overlapping write. The write is held open after its fence is registered
// and before its commit; the warm that runs inside that window must publish
// nothing, so the later tick can never undercount the completed row.
func TestSnapshotUsageWarmRejectedWhileOverlappingWritePending(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	before := s.snapshotUsagePublished()
	if before == nil || before.cut != snapshotUsageFrozenCut {
		t.Fatalf("initial prefix: %+v", before)
	}

	// A backdated admission below the published cut is exactly the row the
	// published prefix cannot contain. Hold it open before its commit.
	entered := make(chan struct{})
	release := make(chan struct{})
	writeCtx := context.WithValue(context.Background(), snapshotUsageWriteHookKey{}, func(stage string) {
		if stage == "overlap" {
			close(entered)
			<-release
		}
	})
	long := usageStartInput(30, "snapshot-usage-endpoint", "alpha", "snapshot-usage-model", snapshotUsageMorning)
	done := make(chan error, 1)
	go func() { done <- s.StartTurn(writeCtx, long) }()
	fail := func(format string, args ...any) {
		close(release)
		<-done
		t.Fatalf(format, args...)
	}
	<-entered

	// The warm runs strictly after the fence is visible and before the commit,
	// so it could fold a prefix that predates the pending row.
	later := snapshotUsageNoon + int64(10*time.Minute/time.Millisecond)
	s.now = func() int64 { return later }
	if err := s.warmSnapshotUsage(context.Background()); err != nil {
		fail("warm: %v", err)
	}
	if got := s.snapshotUsagePublished(); got != before {
		fail("warm published %+v across a pending write; want the old prefix", got)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// The commit discards the prefix; a later warm rebuilds the whole day.
	if got := snapshotUsageRead(t, s, snapshotUsageNoon); !got.UsageTodayOmitted {
		t.Fatalf("tick reused a prefix built before the pending row: %+v", got)
	}
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	got := snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	if len(got.Providers) != 1 || got.Providers[0].Requests != 1 {
		t.Fatalf("backdated admission not projected: %+v", got.Providers)
	}
}

// A bulk writer (recovery, retention) has no start range, so a warm must not
// publish at all while it is pending, and a tick must not serve the prefix.
func TestSnapshotUsageWarmRejectedWhileBulkWritePending(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	in := usageStartInput(31, "snapshot-usage-endpoint", "alpha", "snapshot-usage-model", snapshotUsageMorning)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	before := s.snapshotUsagePublished()
	if before == nil {
		t.Fatal("no initial prefix")
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	writeCtx := context.WithValue(context.Background(), snapshotUsageWriteHookKey{}, func(stage string) {
		if stage == "bulk" {
			close(entered)
			<-release
		}
	})
	done := make(chan error, 1)
	go func() { done <- s.RecoverInterrupted(writeCtx) }()
	<-entered

	// The warm cannot know which rows the pending transaction changes, so even
	// an unchanged cut must not publish.
	s.now = func() int64 { return snapshotUsageNoon + int64(10*time.Minute/time.Millisecond) }
	if err := s.warmSnapshotUsage(context.Background()); err != nil {
		close(release)
		<-done
		t.Fatal(err)
	}
	if got := s.snapshotUsagePublished(); got != before {
		close(release)
		<-done
		t.Fatalf("warm published %+v across a pending bulk write", got)
	}
	// A tick must not merge the prefix while the bulk write is pending.
	s.now = func() int64 { return snapshotUsageNoon }
	if got := snapshotUsageRead(t, s, snapshotUsageNoon); !got.UsageTodayOmitted {
		close(release)
		<-done
		t.Fatalf("tick reused a prefix across a pending bulk write: %+v", got)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Recovery changed the row's contribution, so the old prefix is stale and
	// the tick must not serve it.
	if got := snapshotUsageRead(t, s, snapshotUsageNoon); !got.UsageTodayOmitted {
		t.Fatalf("tick reused a prefix built before the bulk write: %+v", got)
	}
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	got := snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	if len(got.Providers) != 1 || got.Providers[0].Errors != 1 {
		t.Fatalf("recovered contribution: %+v", got.Providers)
	}
}

// The tick pins the prefix before its first SQLite read and rechecks after the
// tail read. A prefix published in between must not be merged (it would double
// count the newly frozen range), and a write that commits during the read
// invalidates the pinned prefix even though its row is invisible to this
// snapshot, so the tick must omit today rather than undercount.
func TestSnapshotUsageTickIgnoresPrefixPublishedAfterPin(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageLegacy(t, s, 32, "alpha", snapshotUsageMorning, usageCompleteUsage(ptrI(10), ptrI(2), ptrI(3), "complete"))
	snapshotUsageEnable(t, s)
	first := snapshotUsageNoon
	snapshotUsageWarmAt(t, s, first)
	if p := s.snapshotUsagePublished(); p == nil || p.cut != snapshotUsageFrozenCut {
		t.Fatalf("initial prefix: %+v", p)
	}

	// A terminal row lands after the pinned cut but inside the range a warm
	// publishing during the read would freeze.
	late := snapshotUsageNoon - int64(2*time.Minute/time.Millisecond)
	snapshotUsageLegacy(t, s, 33, "beta", late, usageCompleteUsage(ptrI(4), ptrI(1), ptrI(2), "complete"))

	// A warm publishes an advanced prefix in the window between the pin and the
	// first read. Merging both that prefix and a tail read from the older cut
	// would double count [old cut, new cut).
	later := first + int64(10*time.Minute/time.Millisecond)
	ctx := context.WithValue(context.Background(), snapshotUsagePinHookKey{}, func() {
		s.now = func() int64 { return later }
		if err := s.warmSnapshotUsage(context.Background()); err != nil {
			t.Errorf("concurrent warm: %v", err)
		}
	})
	s.now = func() int64 { return later }
	got, err := s.ReadRoutingSnapshot(ctx, later)
	if err != nil {
		t.Fatal(err)
	}
	if !got.UsageTodayOmitted {
		if want := snapshotUsageWhole(t, s, later); !reflect.DeepEqual(got.Providers, want) {
			t.Fatalf("tick merged a prefix published after its pin: got %+v, want %+v", got.Providers, want)
		}
	}

	// A backdated admission commits while the tick's read is in flight. Its row
	// is invisible to the tick's snapshot and the commit invalidates the pinned
	// prefix, so a merge would silently undercount.
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	if p := s.snapshotUsagePublished(); p == nil {
		t.Fatal("no prefix before mid-read write")
	}
	ctx = context.WithValue(context.Background(), snapshotUsageTickHookKey{}, func(_, _ int64) {
		snapshotUsageLegacy(t, s, 34, "gamma", snapshotUsageMorning, usageCompleteUsage(ptrI(7), ptrI(1), ptrI(2), "complete"))
	})
	if got, err := s.ReadRoutingSnapshot(ctx, snapshotUsageNoon); err != nil {
		t.Fatal(err)
	} else if !got.UsageTodayOmitted {
		t.Fatal("tick merged a prefix invalidated by a write committed during its read")
	}
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
}

// A write below an already-published cut must be fenced even when the wall
// clock rolls back behind that cut. A wall-clock lookback would fence nothing,
// and the tail read would skip the row forever.
func TestSnapshotUsageFenceTracksPublishedCutAcrossClockRollback(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	// The inflight parent pins the published cut at its own start.
	in := usageStartInput(34, "snapshot-usage-endpoint", "beta", "snapshot-usage-model", snapshotUsageNoon-int64(2*time.Hour/time.Millisecond))
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	p := s.snapshotUsagePublished()
	if p == nil || p.cut != in.StartedAtMS {
		t.Fatalf("inflight parent must pin the cut at its start: %+v", p)
	}
	// The wall clock rolls back well behind the published cut and its own
	// lookback horizon, which still sits above the backdated attempt below.
	s.now = func() int64 { return p.cut - int64(2*time.Hour/time.Millisecond) }
	attemptStart := p.cut - int64(time.Hour/time.Millisecond)
	if err := s.StartAttempt(context.Background(), AttemptStart{
		RequestID: in.RequestID, Number: 1, ProviderID: "beta", ModelID: "snapshot-usage-model",
		UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision,
		StartedAtMS: attemptStart, Reason: "initial",
	}); err != nil {
		t.Fatal(err)
	}
	// The attempt lands below the published cut, so the old prefix cannot be
	// served: the tick must rebuild the whole day.
	s.now = func() int64 { return snapshotUsageNoon }
	if got := snapshotUsageRead(t, s, snapshotUsageNoon); !got.UsageTodayOmitted {
		t.Fatalf("rolled-back fence published a stale prefix: got %+v", got)
	}
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	final := snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	if len(final.Providers) != 1 || final.Providers[0].ProviderID != "beta" || final.Providers[0].Requests != 1 {
		t.Fatalf("backdated attempt not rebuilt: %+v", final.Providers)
	}
}

// Recovery can change only attempt rows when the parent is already terminal.
// That still changes the provider error contribution, so the prefix must be
// discarded even though the parent UPDATE affected no rows.
func TestSnapshotUsageRecoveryAttemptOnlyInvalidates(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	in := usageStartInput(35, "snapshot-usage-endpoint", "alpha", "snapshot-usage-model", snapshotUsageMorning)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	attemptStart := snapshotUsageMorning + int64(time.Minute/time.Millisecond)
	if err := s.StartAttempt(context.Background(), AttemptStart{
		RequestID: in.RequestID, Number: 1, ProviderID: "alpha", ModelID: "snapshot-usage-model",
		UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision,
		StartedAtMS: attemptStart, Reason: "initial",
	}); err != nil {
		t.Fatal(err)
	}
	// The parent can be terminal while its last attempt is still inflight.
	if _, err := s.db.Exec(`UPDATE request_records SET status='cancelled',finished_at_ms=?,downstream_commit_state='no' WHERE request_id=?`, attemptStart+50, in.RequestID); err != nil {
		t.Fatal(err)
	}
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	if got := snapshotUsageRead(t, s, snapshotUsageNoon); got.UsageTodayOmitted {
		t.Fatal("warm prefix missing before recovery")
	}
	if err := s.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := snapshotUsageRead(t, s, snapshotUsageNoon); !got.UsageTodayOmitted {
		t.Fatalf("recovery of an attempt-only inflight row reused a stale prefix: %+v", got)
	}
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	got := snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	if len(got.Providers) != 1 || got.Providers[0].Errors != 1 {
		t.Fatalf("attempt recovery not projected: %+v", got.Providers)
	}
}

// A same-day malformed row is a semantic failure: the tick must fail closed
// with the validation error, not silently omit today as if the cache were cold.
// The row is older than the recent-request projection so only the day aggregate
// observes it; otherwise an unrelated projection failure would mask this path.
func TestSnapshotUsageMalformedCurrentDayFailsClosed(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	s.now = func() int64 { return snapshotUsageNoon }
	in := usageStartInput(36, "snapshot-usage-endpoint", "alpha", "snapshot-usage-model", snapshotUsageMorning)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`PRAGMA ignore_check_constraints=ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE request_records SET status='not-a-status' WHERE request_id=?`, in.RequestID); err != nil {
		t.Fatal(err)
	}
	// Fill the recent-request projection so the malformed morning row is not
	// re-validated there; the day aggregate still covers it.
	for n := 0; n < maxSnapshotRequests; n++ {
		row := usageStartInput(100+n, "snapshot-usage-endpoint", "beta", "snapshot-usage-model",
			snapshotUsageMorning+int64(time.Hour/time.Millisecond)+int64(n)*int64(time.Minute/time.Millisecond))
		if err := s.StartTurn(context.Background(), row); err != nil {
			t.Fatal(err)
		}
	}
	snapshotUsageEnable(t, s)
	if err := s.warmSnapshotUsage(context.Background()); err == nil {
		t.Fatal("malformed current-day row was accepted by the warm")
	} else {
		requireCode(t, err, CodeSchemaMalformed)
	}
	// Nothing was published, so only the recorded same-day failure can make the
	// tick fail closed instead of returning a cold day.
	if _, err := s.ReadRoutingSnapshot(context.Background(), snapshotUsageNoon); err == nil {
		t.Fatal("tick omitted a malformed current day instead of failing closed")
	} else {
		requireCode(t, err, CodeSchemaMalformed)
	}
}

// A transient warm failure must not poison the day: a valid published prefix
// still serves the tick, because availability is not a data-semantic failure.
func TestSnapshotUsageTransientWarmFailureKeepsPrefix(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	snapshotUsageLegacy(t, s, 37, "alpha", snapshotUsageMorning, usageCompleteUsage(ptrI(10), ptrI(2), ptrI(3), "complete"))
	snapshotUsageEnable(t, s)
	snapshotUsageWarmAt(t, s, snapshotUsageNoon)
	before := s.snapshotUsagePublished()
	if before == nil {
		t.Fatal("no prefix")
	}
	// A cancelled parent context is transient unavailability, never bad data.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	s.now = func() int64 { return snapshotUsageNoon + int64(10*time.Minute/time.Millisecond) }
	if err := s.warmSnapshotUsage(canceled); err == nil {
		t.Fatal("cancelled warm reported success")
	}
	if got := s.snapshotUsagePublished(); got != before {
		t.Fatalf("transient warm failure discarded the prefix: %+v", got)
	}
	got := snapshotUsageRequireMatchesWhole(t, s, snapshotUsageNoon)
	if len(got.Providers) != 1 || got.Providers[0].PromptTokens != 10 {
		t.Fatalf("prefix after transient failure: %+v", got.Providers)
	}
}
