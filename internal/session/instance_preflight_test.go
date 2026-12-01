package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/routepolicy"
)

func TestInstancePreflightBeforeAttemptAndRechecksAuthority(t *testing.T) {
	for _, mode := range []string{"mismatch", "cancel", "revoke", "revoke_mismatch"} {
		t.Run(mode, func(t *testing.T) {
			in := instanceInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, 1)
			r := instanceRouter(t, in)
			sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
			if err != nil {
				t.Fatal(err)
			}
			defer r.End(sel, hotTime, nil, true)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, _, err = r.BeginTargetAttempt(ctx, sel, instanceTarget("a", "m1"), func(configured.Route, json.RawMessage, bool, string) error {
				if !r.runtime.DecisionRW.TryLock() {
					t.Fatal("preparation held decision lock")
				}
				r.runtime.DecisionRW.Unlock()
				switch mode {
				case "mismatch":
					return errors.New("synthetic mismatch")
				case "cancel":
					cancel()
				case "revoke", "revoke_mismatch":
					in.Providers[0].BaseURL = "https://changed.example.invalid/v1"
					r.runtime.publishCandidate(capacityView(t, in, strings.Repeat("e", 64)))
					if mode == "revoke_mismatch" {
						return errors.New("synthetic mismatch")
					}
				}
				return nil
			})
			if err == nil {
				t.Fatal("failed preflight admitted an attempt")
			}
			if strings.HasPrefix(mode, "revoke") {
				var se *Error
				if !errors.As(err, &se) || se.Code != CodeConfigConflict {
					t.Fatalf("target revocation lost priority: %v", err)
				}
			}
			rows, err := r.store.ReadAttempts(context.Background(), sel.RequestID)
			if err != nil || len(rows) != 0 || sel.TargetStarted(instanceTarget("a", "m1")) {
				t.Fatalf("rows=%+v err=%v", rows, err)
			}
			lease, _, err := r.BeginTargetAttempt(context.Background(), sel, instanceTarget("b", "m1"), nil)
			if err != nil || lease.Number != 1 {
				t.Fatalf("unused send budget lost: lease=%+v err=%v", lease, err)
			}
			lease.End()
		})
	}
}
