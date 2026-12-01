package store

import (
	"context"
	"errors"
	"testing"
)

// FinalizeFailover's effective-target comparison may only turn proven durable
// evidence into a terminal conflict. A read failure keeps its own cause so the
// completion queue can still retry a deadline or IO error.
func TestFinalizeFailoverFinalAttemptReadKeepsTransientCause(t *testing.T) {
	s, in := attemptFixture(t)
	if e := s.StartAttempt(context.Background(), startedAttempt(in, 1, "a")); e != nil {
		t.Fatal(e)
	}
	tx, e := s.db.BeginTx(context.Background(), nil)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, e = finalAttemptTx(cancelled, tx, in.RequestID, 1)
	if !errors.Is(e, context.Canceled) || storeCode(e, CodeCompletionConflict) {
		t.Fatalf("transient final-attempt read = %v, want the cancelled cause", e)
	}
}

// A durable mismatch and a missing final-attempt row are both terminal: the
// frozen metadata can never change them.
func TestFinalizeFailoverFinalAttemptEvidenceIsTerminal(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	if e := s.StartAttempt(ctx, startedAttempt(in, 1, "a")); e != nil {
		t.Fatal(e)
	}
	out := attemptOutcome(in, 1, "completed")
	provider, upstream := "b", "upstream"
	f := FailoverFinalization{
		Completion:        Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes"},
		FinalAttempt:      &out,
		EffectiveProvider: &provider,
		EffectiveUpstream: &upstream,
		MoveBinding:       true,
		State:             "used",
	}
	if _, e := s.FinalizeFailover(ctx, f); e == nil {
		t.Fatal("effective target mismatch was accepted")
	} else {
		requireCode(t, e, CodeCompletionConflict)
	}
	if _, e := s.db.Exec(`DELETE FROM request_attempts WHERE request_id=?`, in.RequestID); e != nil {
		t.Fatal(e)
	}
	if _, e := s.FinalizeFailover(ctx, f); e == nil {
		t.Fatal("missing final attempt evidence was accepted")
	} else {
		requireCode(t, e, CodeCompletionConflict)
	}
}
