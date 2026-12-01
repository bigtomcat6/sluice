package session

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/gateway"
)

func continuationEnd(r *Router, sel *RequestSelection, at time.Time, reason *string, failed bool) {
	r.End(sel, at, reason, failed)
}

func continuationBegin(t *testing.T, r *Router, hash, role string) *RequestSelection {
	t.Helper()
	var request gateway.ValidatedRequest
	if role == "tool" {
		request = hotRaw(t, `{"model":"router","messages":[{"role":"assistant","tool_calls":[{"id":"call_a","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_a","content":"ok"}]}`)
	} else {
		request = hotRequest(t, role)
	}
	sel, _, err := r.Begin(context.Background(), "deepseek", hash, request, hotTime)
	if err != nil {
		t.Fatal(err)
	}
	return sel
}

func TestContinuationDecisionMatrix(t *testing.T) {
	for _, tc := range []struct {
		name, role, binding, current, want, decision string
		failed, unavailable                          bool
	}{
		{"same_failed", "assistant", "a", "a", "a", "turn_continuation", true, false},
		{"sticky_assistant", "assistant", "a", "b", "a", "turn_continuation", false, false},
		{"sticky_tool", "tool", "a", "b", "a", "turn_continuation", false, false},
		{"failed_assistant", "assistant", "a", "b", "b", "follow_after_failure", true, false},
		{"failed_tool", "tool", "a", "b", "b", "follow_after_failure", true, false},
		// C2 distinguishes an unavailable local credential from an upstream failure.
		{"credential", "tool", "a", "b", "b", "forced_switch", false, true},
		{"new_user", "user", "a", "b", "b", "follow_selection", false, false},
		{"new_system", "system", "a", "b", "b", "follow_selection", true, false},
		{"missing", "assistant", "", "b", "b", "forced_switch", false, false},
		{"removed", "assistant", "removed", "b", "b", "forced_switch", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, st := hotRouter(t)
			hash := strings.Repeat("a", 64)
			if tc.binding == "a" {
				first := continuationBegin(t, r, hash, "user")
				continuationEnd(r, first, hotTime, nil, tc.failed)
			} else if tc.binding != "" {
				hotSeed(t, r, hash, "deepseek", tc.binding, hotTime)
			}
			if tc.current != "a" {
				if _, err := r.Pin(context.Background(), "deepseek", tc.current, ""); err != nil {
					t.Fatal(err)
				}
			}
			if tc.unavailable {
				r.resolve = func(_ context.Context, ref credentials.Ref) (string, error) {
					if ref.Env == "HOT_A" {
						return "", &credentials.Error{Code: credentials.CodeMissing}
					}
					return "synthetic-key", nil
				}
			}
			sel := continuationBegin(t, r, hash, tc.role)
			if sel.Route.ProviderID != tc.want || sel.Decision != tc.decision {
				t.Fatalf("decision=%s/%s want=%s/%s", sel.Route.ProviderID, sel.Decision, tc.want, tc.decision)
			}
			row, err := st.LoadTurnRequest(context.Background(), sel.RequestID)
			binding, bindErr := st.LoadTurnBinding(context.Background(), hash, "deepseek")
			if err != nil || bindErr != nil || row.Decision != tc.decision || row.ProviderID != tc.want || binding.ProviderID != tc.want {
				t.Fatal("real SQLite decision/binding differs", row, err, bindErr)
			}
			current, _ := r.CurrentSelection("deepseek")
			if current.ProviderID != tc.current {
				t.Fatal("failure changed selection")
			}
			continuationEnd(r, sel, hotTime, nil, false)
		})
	}
}

func TestCompletedSeqWinsAndCarriesAccount(t *testing.T) {
	r, st := hotRouter(t)
	hash := strings.Repeat("a", 64)
	a1 := continuationBegin(t, r, hash, "user")
	a2 := continuationBegin(t, r, hash, "assistant")
	if a1.Seq != 1 || a2.Seq != 2 {
		t.Error("request sequences are not monotonically assigned")
	}
	continuationEnd(r, a2, hotTime, nil, false)
	continuationEnd(r, a1, hotTime.Add(time.Second), nil, true)
	if obs := r.Observations()[0]; obs.CompletedSeq != 2 || obs.ResultAccount != "a" || obs.Failed {
		t.Error("max completed sequence not retained")
	}
	if _, err := r.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	a3 := continuationBegin(t, r, hash, "assistant")
	if a3.Route.ProviderID != "a" {
		t.Fatal("late failure overwrote newer success")
	}
	b4 := continuationBegin(t, r, hash, "user")
	continuationEnd(r, a3, hotTime, nil, true)
	// Result is A's failure, but binding is already B (B has not completed yet).
	if _, err := r.Pin(context.Background(), "deepseek", "a", ""); err != nil {
		t.Fatal(err)
	}
	b5 := continuationBegin(t, r, hash, "assistant")
	if b5.Route.ProviderID != "b" {
		t.Fatal("A failure acted on a B binding")
	}
	stop := "stop"
	continuationEnd(r, b5, hotTime, &stop, false)
	tools := "tool_calls"
	continuationEnd(r, b4, hotTime.Add(time.Second), &tools, true)
	copy := *b4
	continuationEnd(r, &copy, hotTime.Add(time.Hour), &tools, true)
	obs := r.Observations()[0]
	if obs.CompletedSeq != 5 || obs.ResultAccount != "b" || obs.Failed || obs.Inflight != 0 || obs.FinishReason == nil || *obs.FinishReason != "stop" || len(r.FinishingSessions("deepseek", "a")) != 0 {
		t.Fatal("late/duplicate completion overwrote B result", obs)
	}
	if r.runtime.accountCounter("a").Load() != 0 || r.runtime.accountCounter("b").Load() != 0 {
		t.Fatal("frozen account inflight not independently released")
	}
	restarted := hotNew(t, r.runtime, st)
	if len(restarted.Observations()) != 0 {
		t.Fatal("restart restored observations")
	}
	binding, err := st.LoadTurnBinding(context.Background(), hash, "deepseek")
	if err != nil || binding.ProviderID != "b" {
		t.Fatal("restart lost SQL binding")
	}
	sel := continuationBegin(t, restarted, hash, "assistant")
	if sel.Route.ProviderID != "b" {
		t.Fatal("restart ignored SQL binding")
	}
	continuationEnd(restarted, sel, hotTime, nil, false)
}

func TestFinishingObservationNotOverwrittenOrEvicted(t *testing.T) {
	now := hotTime
	h := newMutHarness(t, credentials.AccountFile{Version: 1, Accounts: []credentials.Account{{ID: "a", Provider: "commandcode", Auth: mutAPI("fake-a")}, {ID: "b", Provider: "commandcode", Auth: mutAPI("fake-b")}}, Retired: []string{}}, mutOptions{now: func() time.Time { return now }})
	r := h.router
	hash := strings.Repeat("a", 64)
	request, err := gateway.ValidateRequest([]byte(`{"model":"router","messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	sel, _, err := r.Begin(context.Background(), "e1", hash, request, hotTime)
	if err != nil {
		t.Fatal(err)
	}
	tools := "tool_calls"
	continuationEnd(r, sel, hotTime, &tools, false)
	if _, err := r.Pin(context.Background(), "e1", "b", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Pin(context.Background(), "e2", "b", ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxSessionStates; i++ {
		state, err := r.acquire(turnKey{fmt.Sprintf("%064x", i), "e1"}, hotTime)
		if err != nil {
			t.Fatal(err)
		}
		r.release(state)
	}
	if r.FinishingSessions("e1", "b")["a"] != 1 {
		t.Error("capacity reclaimed a still-finishing observation")
	}
	if r.runtime.accountCounter("a").Load() != 0 {
		t.Fatal("completed request leaked its account registration")
	}
	now = hotTime.Add(30 * time.Second)
	if len(r.FinishingSessions("e1", "b")) != 0 {
		t.Fatal("normal 30-second finishing expiry not applied")
	}
	if r.runtime.accountCounter("a").Load() != 0 {
		t.Fatal("finishing expiry changed in-flight ownership")
	}
}

func TestCompletedSeqOverflowDoesNotWrap(t *testing.T) {
	r, st := hotRouter(t)
	hash := strings.Repeat("a", 64)
	state, err := r.acquire(turnKey{hash, "deepseek"}, hotTime)
	if err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	state.nextSeq = math.MaxUint64 - 1
	state.mu.Unlock()
	r.release(state)
	last := continuationBegin(t, r, hash, "user")
	if last.Seq != math.MaxUint64 {
		t.Fatal("last sequence was not usable")
	}
	sel, key, err := r.Begin(context.Background(), "deepseek", hash, hotRequest(t, "assistant"), hotTime)
	if err == nil || sel != nil || key != "" {
		t.Fatal("exhausted sequence wrapped/admitted an unorderable request")
	}
	if r.Observations()[0].Inflight != 1 || r.runtime.accountCounter("a").Load() != 0 {
		t.Fatal("rejected sequence changed logical admission or actual-send ownership")
	}
	if row, err := st.LoadTurnRequest(context.Background(), last.RequestID); err != nil || row.ProviderID != "a" {
		t.Fatal("last legal request lost")
	}
	continuationEnd(r, last, hotTime, nil, true)
	if obs := r.Observations()[0]; obs.CompletedSeq != math.MaxUint64 || !obs.Failed || obs.Inflight != 0 {
		t.Fatal("maximum completion failed")
	}
}
