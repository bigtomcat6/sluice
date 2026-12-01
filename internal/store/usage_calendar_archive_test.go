package store

import (
	"context"
	"path/filepath"
	"testing"
)

// usageArchiveEligible writes one terminal compat parent, advances the
// maintenance clock past both D2 conditions and archives it into UTC facts.
func usageArchiveEligible(t *testing.T, s *Store, n int, started int64, prompt, cached, output int64) int64 {
	t.Helper()
	ctx := context.Background()
	in := hotInput(n)
	in.StartedAtMS = started
	in.Binding.CreatedAtMS = started
	in.Binding.LastActivityAtMS = started
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	finish := started + 1000
	if err := s.Complete(ctx, Completion{
		RequestID: in.RequestID, FinishedAtMS: &finish, Status: "completed", CommitState: "yes",
		DispatchStarted: boolPtr(true), UpstreamStatus: ptrI(200),
		Usage: usageCompleteUsage(ptrI(prompt), ptrI(cached), ptrI(output), "complete"),
	}); err != nil {
		t.Fatal(err)
	}
	now := usageFactBucketStart(started) + 4*usageFactBucketMS + usageDetailRetentionMS
	if _, err := s.RunRetention(ctx, now); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, "SELECT COUNT(*) FROM request_records") != 0 {
		t.Fatal("eligible request not archived")
	}
	return now
}

func TestUsageUTCArchiveOnceAndIdempotent(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := usageFixtureBaseMS
	now := usageArchiveEligible(t, s, 1, started, 10, 4, 3)
	if countRows(t, s, "SELECT COUNT(*) FROM usage_utc_groups") != 1 ||
		countRows(t, s, "SELECT COUNT(*) FROM usage_utc_units") != 1 {
		t.Fatal("archive rows missing")
	}
	var parent string
	if err := s.db.QueryRow("SELECT parent_stats FROM usage_utc_groups").Scan(&parent); err != nil {
		t.Fatal(err)
	}
	fact, err := decodeUsageParentFact(parent)
	if err != nil || fact.Logical != 1 || fact.Completed != 1 {
		t.Fatalf("parent stats = %+v %v", fact, err)
	}
	if _, err := s.RunRetention(ctx, now); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, "SELECT COUNT(*) FROM usage_utc_groups") != 1 || countRows(t, s, "SELECT COUNT(*) FROM usage_utc_units") != 1 {
		t.Fatal("rerun duplicated archive")
	}
}

func TestUsageUTCArchiveRejectsChangedGroupIdentity(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := usageFixtureBaseMS
	now := usageArchiveEligible(t, s, 1, started, 10, 4, 3)
	if _, err := s.db.Exec("UPDATE usage_utc_groups SET endpoint_id='altered'"); err != nil {
		t.Fatal(err)
	}
	in := hotInput(2)
	in.StartedAtMS = started
	in.Binding.CreatedAtMS = started
	in.Binding.LastActivityAtMS = started
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	finish := started + 1000
	if err := s.Complete(ctx, Completion{
		RequestID: in.RequestID, FinishedAtMS: &finish, Status: "completed", CommitState: "yes",
		DispatchStarted: boolPtr(true), UpstreamStatus: ptrI(200),
		Usage: usageCompleteUsage(ptrI(10), ptrI(4), ptrI(3), "complete"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunRetention(ctx, now); err == nil {
		t.Fatal("changed group identity silently merged")
	}
	if countRows(t, s, "SELECT COUNT(*) FROM request_records") != 1 ||
		countRows(t, s, "SELECT COUNT(*) FROM usage_utc_groups") != 1 {
		t.Fatal("conflicting archive partly committed")
	}
}

func TestUsageUTCArchiveRejectsChangedUnitIdentity(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := usageFixtureBaseMS
	now := usageArchiveEligible(t, s, 1, started, 10, 4, 3)
	if _, err := s.db.Exec("UPDATE usage_utc_units SET provider_id='altered'"); err != nil {
		t.Fatal(err)
	}
	in := hotInput(2)
	in.StartedAtMS = started
	in.Binding.CreatedAtMS = started
	in.Binding.LastActivityAtMS = started
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	finish := started + 1000
	if err := s.Complete(ctx, Completion{
		RequestID: in.RequestID, FinishedAtMS: &finish, Status: "completed", CommitState: "yes",
		DispatchStarted: boolPtr(true), UpstreamStatus: ptrI(200),
		Usage: usageCompleteUsage(ptrI(10), ptrI(4), ptrI(3), "complete"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunRetention(ctx, now); err == nil {
		t.Fatal("changed unit identity silently merged")
	}
	if countRows(t, s, "SELECT COUNT(*) FROM request_records") != 1 ||
		countRows(t, s, "SELECT COUNT(*) FROM usage_utc_groups") != 1 {
		t.Fatal("conflicting archive partly committed")
	}
}
