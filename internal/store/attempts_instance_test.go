package store

import (
	"context"
	"testing"
)

func TestFinalizeSameProviderModelSwitchBindsRealModel(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	// The parent request keeps its admitted public model; this attempt sends a
	// different real model on the same provider.
	start := startedAttempt(in, 1, "a")
	start.Instance = true
	start.ModelID, start.UpstreamModel = "small", "small-wire"
	if e := s.StartAttempt(ctx, start); e != nil {
		t.Fatal(e)
	}
	out := attemptOutcome(in, 1, "completed")
	c := Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes"}
	provider, upstream := "a", "small-wire"
	f := FailoverFinalization{Completion: c, FinalAttempt: &out, EffectiveProvider: &provider, EffectiveUpstream: &upstream, MoveBinding: true, State: "used"}
	r, e := s.FinalizeFailover(ctx, f)
	if e != nil || !r.Owner || !r.Moved {
		t.Fatal(r, e)
	}
	binding, e := s.LoadTurnBinding(ctx, in.Binding.SessionHash, in.Binding.EndpointID)
	if e != nil || binding.ProviderID != "a" || binding.ModelID != "small" {
		t.Fatalf("binding did not move to the real model: %+v err=%v", binding, e)
	}
	// An idempotent retry reads the stored successful attempt's model; it does
	// not fall back to the parent request's model.
	r, e = s.FinalizeFailover(ctx, f)
	if e != nil || !r.Owner || !r.AlreadyFinalized {
		t.Fatalf("idempotent retry = %+v err=%v", r, e)
	}
	if binding, e = s.LoadTurnBinding(ctx, in.Binding.SessionHash, in.Binding.EndpointID); e != nil || binding.ModelID != "small" {
		t.Fatalf("retry changed binding: %+v err=%v", binding, e)
	}
}

func TestFinalizeWithoutNewAttemptUsesStoredSuccessfulModel(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	start := startedAttempt(in, 1, "a")
	start.Instance = true
	start.ModelID, start.UpstreamModel = "small", "small-wire"
	if e := s.StartAttempt(ctx, start); e != nil {
		t.Fatal(e)
	}
	out := attemptOutcome(in, 1, "completed")
	if e := s.FinishAttempt(ctx, out); e != nil {
		t.Fatal(e)
	}
	c := Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes"}
	provider, upstream := "a", "small-wire"
	f := FailoverFinalization{Completion: c, EffectiveProvider: &provider, EffectiveUpstream: &upstream, MoveBinding: true, State: "used"}
	r, e := s.FinalizeFailover(ctx, f)
	if e != nil || !r.Owner || !r.Moved {
		t.Fatalf("finalization without a new attempt = %+v err=%v", r, e)
	}
	binding, e := s.LoadTurnBinding(ctx, in.Binding.SessionHash, in.Binding.EndpointID)
	if e != nil || binding.ModelID != "small" {
		t.Fatalf("binding = %+v err=%v", binding, e)
	}
}
