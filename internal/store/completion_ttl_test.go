package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestCompleteBindingActivityUsesStoredRequestStart(t *testing.T) {
	for _, tc := range []struct {
		name                string
		initialActivity     int64
		replacementActivity int64
		wantActivity        int64
	}{
		{"same_request", 1000, 0, 1000},
		{"advance_to_stored_start", 500, 0, 1000},
		{"late_completion_keeps_newer_binding", 1000, 2000, 2000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "router.db")
			s := openTestStore(t, path)
			in := hotInput(1) // Frozen request start is 1000ms; finish is 3000ms.
			in.Binding.LastActivityAtMS = tc.initialActivity
			if err := s.StartTurn(ctx, in); err != nil {
				t.Fatal(err)
			}
			wantBinding := in.Binding
			if tc.replacementActivity != 0 {
				next := hotInput(2)
				next.Binding.ProviderID, next.Binding.ModelID = "new-provider", "new-model"
				next.StartedAtMS, next.Binding.LastActivityAtMS = tc.replacementActivity, tc.replacementActivity
				if err := s.StartTurn(ctx, next); err != nil {
					t.Fatal(err)
				}
				wantBinding = next.Binding
			}
			wantBinding.LastActivityAtMS = tc.wantActivity
			c := Completion{RequestID: in.RequestID, FinishedAtMS: int64Ptr(3000), DurationMS: int64Ptr(2000), Status: "completed", CommitState: "yes"}
			if err := s.Complete(ctx, c); err != nil {
				t.Fatal(err)
			}
			// The start-time TTL anchor must survive a real store reopen.
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = openTestStore(t, path)
			r, err := s.LoadTurnRequest(ctx, in.RequestID)
			if err != nil || r.StartedAtMS != 1000 || r.FinishedAtMS == nil || *r.FinishedAtMS != 3000 || r.DurationMS == nil || *r.DurationMS != 2000 || r.Status != "completed" || r.CommitState != "yes" || r.RecoveredAtMS != nil || r.ProviderID != in.Binding.ProviderID || r.ModelID != in.Binding.ModelID {
				t.Fatalf("completion changed frozen/terminal metadata: %+v %v", r, err)
			}
			b, err := s.LoadTurnBinding(ctx, in.Binding.SessionHash, in.Binding.EndpointID)
			if err != nil || b != wantBinding {
				t.Fatalf("completion must MAX binding activity with stored request start: got %+v, want %+v; %v", b, wantBinding, err)
			}
		})
	}
}
