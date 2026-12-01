package app

import (
	"encoding/json"
	"fmt"
	"strings"

	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/routepolicy"
)

// validateRoutingStaticSnapshotBudget proves the M1 internal schema-3/View
// static facts and the real serialized 512 KiB budget. It deliberately does NOT
// apply the legacy API2 decode gate: the API2 wire shape cannot represent the
// new empty-account / managed_local / fixed-declaration state, and that wire
// limitation is tracked separately (M2 Tasks 18-19). Invalid internal facts,
// oversized account/static state and failed actual serialization still reject
// startup before listen.
func validateRoutingStaticSnapshotBudget(cfg config.Loaded, view *configured.View, path string, s control.Snapshot) error {
	fail := func() error { return control.ErrSnapshotStaticBudget }
	if validateRoutingSnapshotMetadata(cfg, view, path, s) != nil || !validRoutingHistory(s) {
		return fail()
	}
	actual, err := json.Marshal(s)
	if err != nil || len(actual) > control.MaxSnapshotBytes {
		return fail()
	}
	// Measure actual worst-width rows with Go's real HTML/Unicode JSON escaping.
	s = cloneSnapshot(s)
	s.Capacity = capacityBudgetSnapshot(view.Graph())
	const stamp = "9999-12-31T23:59:59.99999999999999Z"
	const localStamp = "9999-12-31T23:59:59.999999999-05:00"
	const safe = int64(9007199254740991)
	s.Sequence = "9223372036854775807"
	s.GeneratedAt = stamp
	s.Status = control.Status{Ready: false, TelemetryDegraded: false, InflightRequests: safe}
	s.Counts = control.Counts{SessionsTotal: jsSafeInt(safe), RequestsRetainedTotal: jsSafeInt(safe)}
	for i := range s.Providers {
		s.Providers[i].CredentialState = "locally_available"
		s.Providers[i].QuotaFrozenUntil = stamp
	}
	for i := range s.Selections {
		v := &s.Selections[i]
		v.Current = strings.Repeat("w", 64)
		v.Generation = s.Sequence
		v.SelectedAt = stamp
		reset := strings.Repeat("w", 64)
		v.ResetFrom = &reset
		v.FinishingSessions = map[string]int64{}
		for _, ep := range s.Endpoints {
			if ep.ID == v.Endpoint {
				for _, u := range ep.Upstreams {
					v.FinishingSessions[u.Provider] = safe
				}
			}
		}
		if ep, ok := view.Graph().Endpoint(v.Endpoint); ok && ep.Attempts != 0 {
			v.Routing = routingBudgetSummary(view.Graph().RoutePolicy(), ep, localStamp)
		}
	}
	// The additive pre-admission wait collection is bounded, so reserve its
	// widest legal shape in the same 512 KiB proof: 50 items with maximum-width
	// identity/model/receipt strings, a null path, no attempt and eight
	// accumulated wait buckets.
	s.AllocationWaiting = waitingBudgetSnapshot(stamp)
	text := strings.Repeat("<", 256)
	s.Sessions = make([]control.RoutingSession, 100)
	for i := range s.Sessions {
		s.Sessions[i] = control.RoutingSession{Model: strings.Repeat("m", 64), SessionHash: strings.Repeat("f", 64), Endpoint: strings.Repeat("e", 64), Provider: strings.Repeat("p", 64), CreatedAt: stamp, LastActivityAt: stamp, InflightRequests: safe}
	}
	s.RecentRequests = make([]control.RoutingRequest, 50)
	for i := range s.RecentRequests {
		s.RecentRequests[i] = control.RoutingRequest{RequestID: strings.Repeat("f", 32), SessionHash: strings.Repeat("f", 64), Endpoint: strings.Repeat("e", 64), Provider: strings.Repeat("p", 64), UpstreamModel: text, Turn: "continuation", Decision: "turn_continuation", SelectionGeneration: s.Sequence, StartedAt: stamp, DispatchAt: &s.GeneratedAt, FinishedAt: &s.GeneratedAt, FirstByteAt: &s.GeneratedAt, DurationMS: jsSafeInt(safe), TTFTMS: jsSafeInt(safe), UpstreamStatus: jsSafeInt(safe), FirstTextAtMS: jsSafeInt(safe), AnswerGenerationMS: jsSafeInt(safe), Status: "interrupted", CommitState: "unknown", ErrorCode: ptrString(strings.Repeat("a", 64)), Usage: control.Usage{PromptTokens: jsSafeInt(safe), CachedTokens: jsSafeInt(safe), OutputTokens: jsSafeInt(safe), ReasoningTokens: jsSafeInt(safe), State: ptrString("complete")}}
	}
	s.UsageTodayUTC = nil
	for i := range s.RecentRequests {
		s.RecentRequests[i].Model = strings.Repeat("m", 64)
	}
	s.RouteStats = make([]control.RouteStats, 200)
	for i := range s.RouteStats {
		s.RouteStats[i] = control.RouteStats{Endpoint: strings.Repeat("e", 64), Provider: strings.Repeat("p", 64), Model: strings.Repeat("m", 64), Requests: safe, UsageCompleteRequests: safe, PromptTokens: safe, CachedTokens: safe, SpeedRequests: safe, SpeedOutputTokens: safe, GenerationMS: safe, AnswerSpeedRequests: safe, AnswerSpeedOutputTokens: safe, AnswerGenerationMS: safe}
	}
	raw, err := json.Marshal(s)
	if err != nil || len(raw) > control.MaxSnapshotBytes {
		return fail()
	}
	return nil
}

// waitingBudgetSnapshot is the widest legal pre-admission collection. It uses
// only values the producer can emit: configured-ID widths, RFC3339Nano receipt,
// a waiting_capacity allocation with the widest positive decimals, and eight
// real non-negative wait buckets. A real zero wait stays "0".
func waitingBudgetSnapshot(stamp string) *control.AllocationWaiting {
	out := &control.AllocationWaiting{Items: make([]control.WaitingAllocation, allocationWaitingMaxItems)}
	elapsed := "9223372036854775807"
	for i := range out.Items {
		waits := make([]control.AllocationWaitWire, 2*routepolicy.MaxAttempts)
		for j := range waits {
			waits[j] = control.AllocationWaitWire{Attempt: int64(j/2 + 1), Kind: "capacity", ElapsedMS: &elapsed}
			if j%2 == 1 {
				waits[j].Kind = "upstream_429"
			}
		}
		out.Items[i] = control.WaitingAllocation{
			RequestID: fmt.Sprintf("%032x", i), SessionHash: strings.Repeat("f", 64),
			Endpoint: strings.Repeat("e", 64), Model: strings.Repeat("m", 64),
			ReceivedAt: stamp,
			Allocation: control.AllocationObservation{
				State: "waiting_capacity", Scope: "allocation", Reason: "initial",
				Path: nil, Attempts: []control.AllocationAttemptWire{},
				Waits: waits, Revision: elapsed, Generation: elapsed,
			},
		}
	}
	return out
}

// A later schedule branch or failed local check must not grow static metadata
// beyond the startup proof. Reserve all reachable providers and schedule errors,
// the longest permitted source, and a possible out-of-plan pin.
func routingBudgetSummary(compiled *routepolicy.Compiled, ep configured.EndpointSpec, stamp string) *control.SelectionRouting {
	policy := compiled.Policy()
	groups := map[string]routepolicy.Group{}
	for _, group := range policy.Groups {
		groups[group.ID] = group
	}
	depths := map[string]int{}
	errors := []routepolicy.ScheduleError{}
	errorSeen := map[string]bool{}
	depth := 0
	var visit func(routepolicy.Card, int)
	visit = func(card routepolicy.Card, level int) {
		if card.Provider != "" || depths[card.Group] >= level {
			return
		}
		depths[card.Group] = level
		depth = max(depth, level)
		group := groups[card.Group]
		for _, member := range group.Members {
			visit(member, level+1)
		}
		for _, rule := range group.Rules {
			key := group.ID + "\x00" + rule.If
			if !errorSeen[key] {
				errors = append(errors, routepolicy.ScheduleError{Schedule: rule.If, Group: group.ID, Reason: "schedule_unavailable"})
				errorSeen[key] = true
			}
			visit(rule.Then, level+1)
		}
		if group.Else != nil {
			visit(*group.Else, level+1)
		}
	}
	for _, card := range ep.Route {
		visit(card, 1)
	}
	wideID := strings.Repeat("w", 64)
	source := []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: 15}}
	for i := 0; i < depth*2; i++ {
		source = append(source, routepolicy.Step{Kind: routepolicy.StepMember, ID: wideID, Index: 31})
	}
	out := &control.SelectionRouting{Plan: []routepolicy.PlanItem{}, Attempts: 4, Pin: &control.RoutingPin{Provider: wideID, PinnedAt: stamp, ExpiresAt: &stamp}, Primary: control.RoutingPrimary{Provider: wideID, By: "plan"}, Unavailable: []control.RoutingUnavailable{}, NextChange: &control.NextChangeWire{State: "unavailable", At: &stamp, CheckedUntil: &stamp, Reason: "time_calculation_unavailable"}, ScheduleErrors: errors}
	providers, _ := compiled.Reachable(ep.Route)
	for _, id := range providers {
		out.Plan = append(out.Plan, routepolicy.PlanItem{Provider: id, Source: source})
		out.Unavailable = append(out.Unavailable, control.RoutingUnavailable{Provider: id, Reason: strings.Repeat("w", 64)})
	}
	out.Unavailable = append(out.Unavailable, control.RoutingUnavailable{Provider: wideID, Reason: strings.Repeat("w", 64)})
	return out
}
