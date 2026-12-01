package store

import (
	"context"
	"path/filepath"
	"testing"
)

// Unknown/no replay/reopen/provider isolation is covered by TestHotRecovery.
// Retain the independent MAX-activity and atomic rollback regressions here.
func TestRecoverInterruptedActivityMaxAndTerminalUntouched(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	mustStart(t, s, "live", "s", fixtureTargetGo)
	mustStart(t, s, "terminal", "other", fixtureTargetOR)
	if err := s.Complete(context.Background(), fixtureCompletion("terminal", 1)); err != nil {
		t.Fatal(err)
	}
	s.now = func() int64 { return fixtureCreatedAtMS - 1000 }
	if err := s.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, err := loadTestBinding(s, "s")
	if err != nil || b.LastActivityAtMS != fixtureCreatedAtMS {
		t.Fatal("recovery lowered activity", err)
	}
	r, err := loadTestRequest(s, "terminal")
	if err != nil || r.Status != "completed" || r.RecoveredAtMS != nil {
		t.Fatal("terminal rewritten", err)
	}
}

func TestRecoverInterruptedRollback(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	mustStart(t, s, "live", "s", fixtureTargetGo)
	s.now = func() int64 { return fixtureCreatedAtMS + 1000 }
	mustExec(t, s, `CREATE TRIGGER fail_recovery BEFORE UPDATE ON request_records BEGIN SELECT RAISE(ABORT,'SENTINEL'); END`)
	requireCode(t, s.RecoverInterrupted(context.Background()), CodeTelemetryUnavailable)
	b, err := loadTestBinding(s, "s")
	if err != nil || b.LastActivityAtMS != fixtureCreatedAtMS {
		t.Fatal("activity partially committed", err)
	}
	r, err := loadTestRequest(s, "live")
	if err != nil || r.Status != "inflight" || r.RecoveredAtMS != nil {
		t.Fatal("request partially committed", err)
	}
}

func TestRecoverInterruptedNoInflightIsNoOp(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err := s.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, `SELECT COUNT(*) FROM session_bindings`)+countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 0 {
		t.Fatal("recovery manufactured rows")
	}
}

func TestRecoverInterruptedPreservesKnownDispatchZero(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	mustStart(t, s, "live", "s", fixtureTargetGo)
	mustExec(t, s, `UPDATE request_records SET dispatch_at_ms=0`)
	s.now = func() int64 { return fixtureCreatedAtMS + 1000 }
	if err := s.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	r, err := loadTestRequest(s, "live")
	if err != nil || r.DispatchAtMS == nil || *r.DispatchAtMS != 0 || r.FirstByteAtMS != nil || r.FinishedAtMS != nil {
		t.Fatal("known dispatch erased or completion fabricated", err)
	}
	if r.DispatchStarted != nil {
		t.Fatal("recovery inferred a dispatch observation from a legacy dispatch time")
	}
}
