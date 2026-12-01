package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

const concurrencyTestHourMS = int64(time.Hour / time.Millisecond)

func concurrencyAttemptStart(t *testing.T, s *Store, n int, provider string, started int64) TurnStartInput {
	t.Helper()
	in := usageStartInput(n, "e", provider, "m", started)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if err := s.StartAttempt(context.Background(), AttemptStart{
		RequestID: in.RequestID, Number: 1, ProviderID: provider, ModelID: in.Binding.ModelID,
		UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision, StartedAtMS: started, Reason: "initial",
	}); err != nil {
		t.Fatal(err)
	}
	return in
}

func concurrencyAttemptFinish(t *testing.T, s *Store, in TurnStartInput, number int64, finished int64, status string) {
	t.Helper()
	outcome := AttemptOutcome{
		RequestID: in.RequestID, Number: number, FinishedAtMS: finished, Status: status, CommitState: "yes",
	}
	if status == "completed" {
		outcome.UpstreamStatus = ptrI(200)
		outcome.TTFTMS = ptrI(100)
		outcome.Usage = usageCompleteUsage(ptrI(10), nil, ptrI(100), "complete")
		outcome.DispatchStarted = boolPtr(true)
	}
	if err := s.FinishAttempt(context.Background(), outcome); err != nil {
		t.Fatal(err)
	}
}

func TestReadConcurrencyEvidenceUsesInclusiveLookbackAndCutsRowsPastTo(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "concurrency-evidence.db"))
	now := int64(100 * concurrencyTestHourMS)
	from := now - 72*concurrencyTestHourMS

	atFloor := concurrencyAttemptStart(t, s, 1, "a", from-concurrencyTestHourMS)
	concurrencyAttemptFinish(t, s, atFloor, 1, from-concurrencyTestHourMS+5000, "completed")
	tooOld := concurrencyAttemptStart(t, s, 2, "a", from-concurrencyTestHourMS-1)
	concurrencyAttemptFinish(t, s, tooOld, 1, from-concurrencyTestHourMS+4000, "completed")
	future := concurrencyAttemptStart(t, s, 3, "a", now+1)
	concurrencyAttemptFinish(t, s, future, 1, now+2, "completed")
	open := concurrencyAttemptStart(t, s, 4, "a", from+concurrencyTestHourMS)

	attempts, err := s.ReadConcurrencyEvidence(context.Background(), "a", from, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 2 {
		t.Fatalf("attempts = %+v, want the floor row and the open row", attempts)
	}
	if attempts[0].StartedAtMS != from-concurrencyTestHourMS || attempts[0].Status != "completed" {
		t.Fatalf("first attempt = %+v", attempts[0])
	}
	if attempts[1].StartedAtMS != open.StartedAtMS || attempts[1].FinishedAtMS != nil {
		t.Fatalf("second attempt = %+v", attempts[1])
	}
	if _, err := s.ReadConcurrencyEvidence(context.Background(), "", from, now); err == nil {
		t.Fatal("empty provider must be rejected")
	}
	if _, err := s.ReadConcurrencyEvidence(context.Background(), "a", now, from); err == nil {
		t.Fatal("reversed range must be rejected")
	}
}

func TestListConcurrencyProvidersCountsOnlyNonzeroOverlapAtBoundaries(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "concurrency-choices-now.db"))
	now := int64(100 * concurrencyTestHourMS)
	from := now - 72*concurrencyTestHourMS
	// The floor is inclusive, and a row that starts exactly at `to` has no
	// clipped overlap inside [from,to), so it must not make the account
	// selectable even when its recorded finish is later.
	atFloor := concurrencyAttemptStart(t, s, 50, "floor", from-concurrencyTestHourMS)
	concurrencyAttemptFinish(t, s, atFloor, 1, from+5000, "completed")
	atNow := concurrencyAttemptStart(t, s, 51, "now", now)
	concurrencyAttemptFinish(t, s, atNow, 1, now+5000, "completed")
	// A finish exactly at the window start is zero overlap too.
	endsAtFrom := concurrencyAttemptStart(t, s, 52, "ended", from-concurrencyTestHourMS)
	concurrencyAttemptFinish(t, s, endsAtFrom, 1, from, "completed")
	inside := concurrencyAttemptStart(t, s, 53, "inside", now-1000)
	concurrencyAttemptFinish(t, s, inside, 1, now, "completed")

	choices, err := s.ListConcurrencyProviders(context.Background(), from, now)
	if err != nil {
		t.Fatal(err)
	}
	want := []ConcurrencyProviderCount{{Provider: "floor", Count: 1}, {Provider: "inside", Count: 1}}
	if len(choices) != len(want) {
		t.Fatalf("choices = %+v", choices)
	}
	for i := range want {
		if choices[i] != want[i] {
			t.Fatalf("choices[%d] = %+v, want %+v", i, choices[i], want[i])
		}
	}
}

func TestListConcurrencyProvidersCountsOnlyCountedOverlappingAttempts(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "concurrency-choices.db"))
	now := int64(100 * concurrencyTestHourMS)
	from := now - 72*concurrencyTestHourMS
	floor := from - concurrencyTestHourMS

	// a: two counted attempts, including one clipped by the lookback boundary.
	first := concurrencyAttemptStart(t, s, 10, "a", floor+1)
	concurrencyAttemptFinish(t, s, first, 1, from+5000, "completed")
	second := concurrencyAttemptStart(t, s, 11, "a", from+concurrencyTestHourMS)
	concurrencyAttemptFinish(t, s, second, 1, from+2*concurrencyTestHourMS, "failed")
	// e ties a and wins the provider-ascending tie break over b.
	for n := int64(0); n < 2; n++ {
		in := concurrencyAttemptStart(t, s, 20+int(n), "e", from+n*concurrencyTestHourMS)
		concurrencyAttemptFinish(t, s, in, 1, from+(n+1)*concurrencyTestHourMS, "completed")
	}
	third := concurrencyAttemptStart(t, s, 30, "b", from+3*concurrencyTestHourMS)
	concurrencyAttemptFinish(t, s, third, 1, from+4*concurrencyTestHourMS, "completed")
	// Interrupted, open and too-old rows never make a provider selectable.
	interrupted := concurrencyAttemptStart(t, s, 40, "c", from+concurrencyTestHourMS)
	if _, err := s.db.Exec(`UPDATE request_attempts SET status='interrupted',finished_at_ms=? WHERE request_id=? AND attempt_no=1`, from+2*concurrencyTestHourMS, interrupted.RequestID); err != nil {
		t.Fatal(err)
	}
	_ = concurrencyAttemptStart(t, s, 41, "c", from+2*concurrencyTestHourMS)
	old := concurrencyAttemptStart(t, s, 42, "d", floor-1)
	concurrencyAttemptFinish(t, s, old, 1, floor-2, "completed")
	// A zero-length/nonpositive interval is not counted traffic.
	zero := concurrencyAttemptStart(t, s, 43, "f", from+5*concurrencyTestHourMS)
	concurrencyAttemptFinish(t, s, zero, 1, from+5*concurrencyTestHourMS, "completed")

	choices, err := s.ListConcurrencyProviders(context.Background(), from, now)
	if err != nil {
		t.Fatal(err)
	}
	want := []ConcurrencyProviderCount{{Provider: "a", Count: 2}, {Provider: "e", Count: 2}, {Provider: "b", Count: 1}}
	if len(choices) != len(want) {
		t.Fatalf("choices = %+v", choices)
	}
	for i := range want {
		if choices[i] != want[i] {
			t.Fatalf("choices[%d] = %+v, want %+v", i, choices[i], want[i])
		}
	}
}
