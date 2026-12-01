package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/requestbudget"
	"sluice/internal/routepolicy"
)

func TestInstanceToolsInspectEffectiveBodyAndHistory(t *testing.T) {
	history := `{"model":"router","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"call_x","type":"function","function":{"name":"x","arguments":"not an object"}}]},{"role":"tool","tool_call_id":"call_x","content":"result"},{"role":"user","content":"summarize"}]}`
	for _, tc := range []struct {
		name, body string
		overlay    bool
	}{
		{"history", history, false},
		{"overlay", `{"model":"router","messages":[{"role":"user","content":"x"}]}`, true},
	} {
		for _, only := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/next", true: "/none"}[only], func(t *testing.T) {
				cards := []routepolicy.Card{{Provider: "e", Model: "m1"}}
				if !only {
					cards = append(cards, routepolicy.Card{Provider: "a", Model: "m1"})
				}
				in := instanceInput(cards, 1)
				if tc.overlay {
					in.Endpoints[0].Body = map[string]json.RawMessage{"tools": json.RawMessage(`[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}]`)}
				}
				r := instanceRouter(t, in)
				reads := 0
				r.resolve = func(context.Context, credentials.Ref) (string, error) { reads++; return "synthetic", nil }
				sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRaw(t, tc.body), hotTime)
				if only {
					var ge *gateway.Error
					if !errors.As(err, &ge) || ge.Code != gateway.CodeUnsupportedFeature || reads != 0 {
						t.Fatalf("err=%v reads=%d", err, reads)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				defer r.End(sel, hotTime, nil, false)
				if sel.Route.ProviderID != "a" || reads != 1 {
					t.Fatalf("selected=%s reads=%d", sel.Route.ProviderID, reads)
				}
			})
		}
	}
}

func TestInstanceEmptyToolsDoNotRequireCapability(t *testing.T) {
	r := instanceRouter(t, instanceInput([]routepolicy.Card{{Provider: "e", Model: "m1"}}, 1))
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRaw(t, `{"model":"router","messages":[{"role":"user","content":"tool_calls is ordinary text"}],"tools":[ ],"functions":[]}`), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "e" {
		t.Fatal("empty tool arrays required capability")
	}
}

func TestInstanceToolsSkipBeforeConversion(t *testing.T) {
	for _, definitions := range []bool{false, true} {
		t.Run(map[bool]string{false: "history", true: "definitions"}[definitions], func(t *testing.T) {
			in := instanceInput([]routepolicy.Card{{Provider: "e", Model: "m1"}, {Provider: "a", Model: "m1"}}, 1)
			in.Providers[3].API = "anthropic-messages"
			r := instanceRouter(t, in)
			reads := []string{}
			r.resolve = func(_ context.Context, ref credentials.Ref) (string, error) {
				reads = append(reads, ref.Env)
				return "synthetic", nil
			}
			tools := ""
			if definitions {
				tools = `,"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}]`
			}
			raw := `{"model":"router","max_tokens":500,"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"call_x","type":"function","function":{"name":"x","arguments":"not an object"}}]},{"role":"tool","tool_call_id":"call_x","content":"result"},{"role":"user","content":"summarize"}]` + tools + `}`
			sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRaw(t, raw), hotTime)
			if err != nil {
				t.Fatalf("incapable native candidate blocked raw Chat: %v", err)
			}
			defer r.End(sel, hotTime, nil, false)
			if sel.Route.ProviderID != "a" || len(reads) != 1 || reads[0] != "A_KEY" {
				t.Fatalf("selected=%s credential reads=%v", sel.Route.ProviderID, reads)
			}
			budget, ok := sel.RequestBudget()
			if !ok || budget.Output != 500 || !strings.Contains(string(sel.Body), `"arguments":"not an object"`) {
				t.Fatal("frozen budget or raw arguments changed")
			}
			lease, _, err := r.BeginTargetAttempt(context.Background(), sel, instanceTarget("a", "m1"), nil)
			if err != nil || lease.Number != 1 {
				t.Fatalf("capability skip spent attempt: lease=%+v err=%v", lease, err)
			}
			lease.End()
		})
	}
}

func TestInstanceToolsPrecheckDoesNotRetrySourceErrors(t *testing.T) {
	for _, tc := range []struct{ name, key, value string }{
		{"invalid tools", "tools", `[{"type":"function","function":{}}]`},
		{"conversion error without tools", "temperature", `{"not":"a number"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := instanceInput([]routepolicy.Card{{Provider: "e", Model: "m1"}, {Provider: "a", Model: "m1"}}, 1)
			in.Providers[3].API = "anthropic-messages"
			in.Providers[3].Body = map[string]json.RawMessage{tc.key: json.RawMessage(tc.value)}
			r := instanceRouter(t, in)
			reads := 0
			r.resolve = func(context.Context, credentials.Ref) (string, error) { reads++; return "synthetic", nil }
			_, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
			if err == nil || reads != 0 {
				t.Fatalf("source error retried: err=%v reads=%d", err, reads)
			}
		})
	}
}

// A tool-incapable native member must be skipped from its bounded source, not
// after the cross-protocol conversion envelope has consumed a shared budget
// that the eligible Chat member does not need.
func TestInstanceToolsSkipPrecedesConversionReservation(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "e", Model: "m1"}, {Provider: "a", Model: "m1"}}, 2)
	in.Providers[3].API = "anthropic-messages"
	for _, i := range []int{0, 3} {
		model := in.Providers[i].Models["m1"]
		model.Limit.Context, model.Spec.Limit.Context = 8<<20, 8<<20
		in.Providers[i].Models["m1"] = model
	}
	r := instanceRouter(t, in)
	reads := 0
	r.resolve = func(context.Context, credentials.Ref) (string, error) { reads++; return "synthetic", nil }
	raw := `{"model":"router","messages":[{"role":"user","content":"` + strings.Repeat("x", 1<<20) + `"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}]}`
	request := hotRaw(t, raw)
	limits := requestbudget.Limits{HardCap: 8 << 20, Budget: requestbudget.NewBudget(4 << 20)}
	limits.Hold = limits.NewHold()
	defer limits.Hold.Release()
	if err := limits.ReserveMeasured(int64(len(request.Body))); err != nil {
		t.Fatal(err)
	}
	request.Limits = limits
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), request, hotTime)
	if err != nil {
		t.Fatalf("incapable native member spent the conversion budget: %v", err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "a" || !reflectDeepEqual(routeOrder(sel.FailoverTargets()), []string{"a/m1"}) {
		t.Fatalf("selected=%s targets=%v", sel.Route.ProviderID, routeOrder(sel.FailoverTargets()))
	}
	if rows, err := r.store.ReadAttempts(context.Background(), sel.RequestID); err != nil || len(rows) != 0 {
		t.Fatalf("capability skip dispatched: rows=%+v err=%v", rows, err)
	}
	if reads != 1 {
		t.Fatalf("credential reads=%d, want only the eligible member", reads)
	}
}

// A tool-incapable Chat member must be skipped before its target policy runs;
// otherwise a reasoning-field collision in that policy rejects the whole
// request before the eligible tools-enabled member is considered.
func TestInstanceToolsSkipPrecedesChatTargetPolicy(t *testing.T) {
	in := instanceInput([]routepolicy.Card{{Provider: "e", Model: "m1"}, {Provider: "a", Model: "m1"}}, 2)
	in.Providers[3].ReasoningField = "reasoning"
	r := instanceRouter(t, in)
	reads := 0
	r.resolve = func(context.Context, credentials.Ref) (string, error) { reads++; return "synthetic", nil }
	raw := `{"model":"router","messages":[{"role":"assistant","content":"x","reasoning_content":"one","reasoning":"two"},{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}]}`
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRaw(t, raw), hotTime)
	if err != nil {
		t.Fatalf("incapable Chat target policy rejected before tools: %v", err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "a" || !reflectDeepEqual(routeOrder(sel.FailoverTargets()), []string{"a/m1"}) {
		t.Fatalf("selected=%s targets=%v", sel.Route.ProviderID, routeOrder(sel.FailoverTargets()))
	}
	if rows, err := r.store.ReadAttempts(context.Background(), sel.RequestID); err != nil || len(rows) != 0 {
		t.Fatalf("capability skip dispatched: rows=%+v err=%v", rows, err)
	}
	if reads != 1 {
		t.Fatalf("credential reads=%d, want only the eligible member", reads)
	}
}
