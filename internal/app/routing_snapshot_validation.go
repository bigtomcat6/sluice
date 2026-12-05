package app

import (
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

var routingEpoch = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
var routingErrorCode = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// These are internal projection facts, not a second wire decoder. API2 cannot
// express absence or fixed declarations; it remains unchanged for its clients.
func validateRoutingSnapshotMetadata(cfg config.Loaded, view *configured.View, path string, s control.Snapshot) error {
	fail := func() error { return control.ErrSnapshotStaticBudget }
	if cfg.SchemaVersion != 4 || cfg.Graph == nil || view == nil || view.Graph() == nil || s.APIVersion != control.APIVersion || !routingEpoch.MatchString(s.ServerEpoch) || !routingDecimal(s.Sequence, false) || !routingUTC(s.GeneratedAt) || !slices.Contains([]string{control.DataStateReady, control.DataStateUnavailable}, s.DataState) || s.Status.InflightRequests < 0 || s.Status.InflightRequests > jsMaxSafeInteger {
		return fail()
	}
	if !routingText(path, maxConfigPathLength, true) || s.ConfigRevision != view.Revision() || !hash64(s.ConfigRevision) || s.Settings.ConfigPath != path || s.Settings.DataAddr != cfg.Server.DataAddr || s.Settings.ControlAddr != cfg.Server.ControlAddr || !canonicalDataAddr(s.Settings.DataAddr) || !canonicalDataAddr(s.Settings.ControlAddr) || s.Settings.DataAddr == s.Settings.ControlAddr {
		return fail()
	}
	if _, err := control.CheckCoreBuild(s.CoreBuild, control.CoreBuild{Version: Version, Commit: Commit}); err != nil {
		return fail()
	}
	if !control.ValidSnapshotCapacity(s) {
		return fail()
	}
	graph := view.Graph()
	if !capacityScopesMatchGraph(s.Capacity, graph) {
		return fail()
	}
	providers, endpoints, accounts := graph.Providers(), graph.Endpoints(), view.Accounts()
	if len(s.Providers) != len(providers) || len(s.Endpoints) != len(endpoints) || len(s.Selections) != len(endpoints) || len(accounts) != len(providers) {
		return fail()
	}
	compiled := graph.RoutePolicy()
	generatedAt, generatedErr := time.Parse(time.RFC3339Nano, s.GeneratedAt)
	if generatedErr != nil {
		return fail()
	}
	for i, p := range providers {
		v := s.Providers[i]
		if !routingOneOf(v.CredentialState, "not_checked", "locally_available", "unavailable") {
			return fail()
		}
		if v.ID != p.ID || !credentials.ValidAccountID(v.ID) || v.Name != sanitizeDisplay(p.Name) || !routingText(v.Name, 256, true) || v.API != p.API || v.CredentialSource != p.Credential.Kind || len(v.Models) != len(p.Models) {
			return fail()
		}
		if len(v.AdditionalProtocols) != len(p.AdditionalProtocols) {
			return fail()
		}
		for j, id := range p.AdditionalProtocols {
			if v.AdditionalProtocols[j] != string(id) {
				return fail()
			}
		}
		if v.BaseURL != p.BaseURL || v.CacheTTLSeconds != p.CacheTTLSeconds || v.Preset == nil && p.TemplateID != "" || v.Preset != nil && *v.Preset != p.TemplateID {
			return fail()
		}
		for j, id := range p.ModelIDs() {
			m, want := v.Models[j], p.Models[id]
			if m.ID != id || m.Upstream != want.WireModel || !routingText(m.Upstream, 256, true) || !routingText(m.ID, 256, true) || m.ContextLimit != want.Limit.Context || m.OutputLimit != want.Limit.Output || m.ResponsesOnly != want.ResponsesOnly || m.ContextLimit < 1 || m.OutputLimit < 1 || m.OutputLimit > m.ContextLimit || m.ContextLimit > jsMaxSafeInteger || m.OutputLimit > jsMaxSafeInteger {
				return fail()
			}
			if m.Capabilities != nil {
				effective := want.EffectiveSpec()
				if m.Capabilities.Tools != effective.Tools || m.Capabilities.Images != want.ImageSetting.ResolveWithFallback(m.Capabilities.ImageUpstream, false) || m.Capabilities.Reasoning != effective.Reasoning ||
					!validModalities(m.Capabilities.InputModalities) || !validModalities(m.Capabilities.OutputModalities) ||
					!routingNullableUTC(m.Capabilities.RefreshedAt) || !routingNullableUTC(m.Capabilities.FailedAt) ||
					!routingText(m.Capabilities.RefreshError, 256, false) {
					return fail()
				}
			}
		}
	}
	for i, ep := range endpoints {
		v, selection := s.Endpoints[i], s.Selections[i]
		allocationShape := allocationCardsShape{}
		if compiled != nil {
			allocationShape = allocationCardsShapeFor(compiled.Policy(), compiled, ep.Route, generatedAt)
		}
		if v.ID != ep.ID || v.Default != ep.Default || v.Model != ep.Model || !slices.Equal(v.Models, ep.Models) || v.ContextLimit != ep.Limit.Context || v.OutputLimit != ep.Limit.Output || v.ContextLimit < 1 || v.OutputLimit < 1 || v.OutputLimit > v.ContextLimit || v.ContextLimit > jsMaxSafeInteger || v.OutputLimit > jsMaxSafeInteger || len(v.Upstreams) != len(ep.Upstreams) || selection.Endpoint != ep.ID || selection.Default != ep.Default || selection.FinishingSessions == nil {
			return fail()
		}
		if limit, ok := graph.OpenCodeLimit(ep.ID); ok {
			want := control.OpenCodeLimit{Context: limit.Context, Input: limit.Input, Output: limit.Output}
			if v.OpenCodeLimit == nil || v.OpenCodeLimit.Context != want.Context || v.OpenCodeLimit.Output != want.Output ||
				(v.OpenCodeLimit.Input == nil) != (want.Input == nil) ||
				want.Input != nil && *v.OpenCodeLimit.Input != *want.Input {
				return fail()
			}
			if v.OpenCodeLimit.Context < 1 || v.OpenCodeLimit.Context > jsMaxSafeInteger ||
				v.OpenCodeLimit.Output < 1 || v.OpenCodeLimit.Output > v.OpenCodeLimit.Context ||
				v.OpenCodeLimit.Input != nil && (*v.OpenCodeLimit.Input < 1 || *v.OpenCodeLimit.Input > v.OpenCodeLimit.Context) {
				return fail()
			}
		} else if v.OpenCodeLimit != nil {
			return fail()
		}
		member := false
		for j, u := range ep.Upstreams {
			if v.Upstreams[j].Provider != u.Provider || v.Upstreams[j].Model != u.Model || u.Model != ep.Model {
				return fail()
			}
			member = member || selection.Current == u.Provider
		}
		if len(ep.Upstreams) == 0 && ep.Default != "" || len(ep.Upstreams) > 0 && ep.Default != ep.Upstreams[0].Provider {
			return fail()
		}
		if selection.Current == "" {
			if selection.Generation != "" || selection.SelectedAt != "" || len(selection.FinishingSessions) != 0 {
				return fail()
			}
		} else if !member || !routingDecimal(selection.Generation, true) || !routingUTC(selection.SelectedAt) {
			return fail()
		}
		if selection.ResetFrom != nil && !credentials.ValidAccountID(*selection.ResetFrom) {
			return fail()
		}
		for id, n := range selection.FinishingSessions {
			if !credentials.ValidAccountID(id) || id == selection.Current || n < 0 || n > jsMaxSafeInteger {
				return fail()
			}
		}
		if selection.Allocation != nil {
			// The allocation tree replaces the legacy planar routing branch.
			// Requiring its member order to equal Graph.Plan would force a flat
			// send sequence the tree deliberately does not promise. Static
			// reachability is the producer's own check: a legacy allocation
			// group and an explicit-spec_mode instance allocation group both
			// emit the tree, while an unrelated endpoint does not.
			if selection.Routing != nil || compiled == nil || !allocationShape.hasAllocation || !validAllocationSnapshotTree(graph, ep, selection.Allocation) {
				return fail()
			}
		} else if allocationShape.hasAllocation {
			return fail()
		} else if ep.Attempts == 0 && selection.Routing != nil || ep.Attempts != 0 && (selection.Routing == nil || selection.Routing.Attempts != ep.Attempts || selection.Routing.Primary.Provider != selection.Current || !control.ValidSelectionRouting(selection.Routing)) {
			return fail()
		}
		if routing := selection.Routing; routing != nil {
			at, _ := time.Parse(time.RFC3339Nano, s.GeneratedAt)
			plan, err := graph.Plan(ep.ID, at)
			if err != nil || !reflect.DeepEqual(routing.Plan, previewPlanItems(plan)) || !reflect.DeepEqual(routing.ScheduleErrors, append([]routepolicy.ScheduleError{}, plan.Errors...)) {
				return fail()
			}
			if routing.Pin != nil {
				if _, err := graph.Route(ep.ID, routing.Pin.Provider); err != nil {
					return fail()
				}
			}
		}
	}
	return nil
}

func routingDecimal(s string, positive bool) bool {
	n, err := strconv.ParseInt(s, 10, 64)
	return err == nil && n >= 0 && (!positive || n > 0) && strconv.FormatInt(n, 10) == s
}
func routingUTC(s string) bool {
	_, err := time.Parse(time.RFC3339Nano, s)
	return err == nil && strings.HasSuffix(s, "Z")
}
func routingNullableUTC(s *string) bool { return s == nil || routingUTC(*s) }
func routingText(s string, limit int, nonempty bool) bool {
	if nonempty && s == "" || len(s) > limit || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
func routingNonnegative(n *int64) bool             { return n == nil || *n >= 0 && *n <= jsMaxSafeInteger }
func routingOneOf(s string, values ...string) bool { return slices.Contains(values, s) }
func routingRequestID(s string) bool               { return len(s) == 32 && hash64(s+s) }

// validAllocationSnapshotTree verifies the deterministic facts of an allocation
// preview against the captured graph. It evaluates conditions at the tree's own
// EvaluatedAt, never the current wall clock, and follows only the branches the
// wire claims, so a forged compact tree cannot force expansion of an unbounded
// policy branch. Loads, decisions and live ranking are observations, not graph
// facts, and remain untouched. A truncated/unavailable preview stays explicitly
// unknown instead of being accepted as a complete tree.
func validAllocationSnapshotTree(graph *configured.Graph, ep configured.EndpointSpec, preview *control.AllocationPreview) bool {
	if preview == nil {
		return true
	}
	if !routingUTC(preview.AsOf) {
		return false
	}
	switch preview.State {
	case "unavailable":
		if preview.Tree != nil || len(preview.Decisions) != 0 {
			return false
		}
	case "complete":
		if preview.Tree == nil {
			return false
		}
	case "truncated":
		// Partial trees are explicitly unknown; only a complete claim is
		// checked below.
	default:
		return false
	}
	if preview.Pin != nil {
		if _, ok := graph.Provider(preview.Pin.Provider); !ok || !routingUTC(preview.Pin.PinnedAt) || !routingNullableUTC(preview.Pin.ExpiresAt) {
			return false
		}
	}
	tree := preview.Tree
	if tree == nil || preview.State != "complete" {
		return true
	}
	at, err := time.Parse(time.RFC3339Nano, tree.EvaluatedAt)
	if err != nil || at.IsZero() {
		return false
	}
	compiled := graph.RoutePolicy()
	if compiled == nil {
		return false
	}
	shape := allocationCardsShapeFor(compiled.Policy(), compiled, ep.Route, at)
	if shape.nodes > allocationProjectionMaxNodes || tree.HasAllocation != shape.hasAllocation {
		return false
	}
	// The shape check above proved the selected branch is small, so this
	// bounded re-execution can only materialize the same small tree. It reuses
	// the exact compiler/execution condition semantics instead of a second
	// walker, and compares only deterministic tree facts, never loads or
	// ranking.
	expected := allocationTreeWire(compiled.Execution(ep.Route, at))
	return reflect.DeepEqual(*tree, expected)
}

// validAllocationWaitingSnapshot checks the additive pre-admission collection
// shape against the same snapshot. A present request id that also appears in
// recent_requests was already handed off, so listing it as waiting would be a
// double projection. A cold wait may share a session hash with an older durable
// binding; identity is the request id, not the session.
func validAllocationWaitingSnapshot(s control.Snapshot) bool {
	if s.AllocationWaiting == nil {
		return true
	}
	if s.DataState != control.DataStateReady || len(s.AllocationWaiting.Items) > allocationWaitingMaxItems {
		return false
	}
	durable := make(map[string]bool, len(s.RecentRequests))
	for _, request := range s.RecentRequests {
		durable[request.RequestID] = true
	}
	seen := make(map[string]bool, len(s.AllocationWaiting.Items))
	var previousAt time.Time
	var previousID string
	for i := range s.AllocationWaiting.Items {
		item := s.AllocationWaiting.Items[i]
		if !routingRequestID(item.RequestID) || seen[item.RequestID] || durable[item.RequestID] ||
			!hash64(item.SessionHash) || !credentials.ValidAccountID(item.Endpoint) ||
			!credentials.ValidAccountID(item.Model) || !routingUTC(item.ReceivedAt) {
			return false
		}
		at, err := time.Parse(time.RFC3339Nano, item.ReceivedAt)
		if err != nil {
			return false
		}
		if i > 0 && (at.After(previousAt) || at.Equal(previousAt) && item.RequestID <= previousID) {
			return false
		}
		previousAt, previousID = at, item.RequestID
		seen[item.RequestID] = true
		allocation := item.Allocation
		if allocation.State != "waiting_capacity" || allocation.Scope != "allocation" ||
			allocation.Path != nil || len(allocation.Attempts) != 0 ||
			!routingDecimal(allocation.Revision, true) || !routingDecimal(allocation.Generation, true) ||
			len(allocation.Waits) > 2*routepolicy.MaxAttempts {
			return false
		}
		for _, wait := range allocation.Waits {
			if wait.Attempt < 1 || wait.Attempt > routepolicy.MaxAttempts ||
				!routingOneOf(wait.Kind, "capacity", "upstream_429") || wait.ElapsedMS == nil || !routingDecimal(*wait.ElapsedMS, false) {
				return false
			}
		}
	}
	return true
}

// Historical account/endpoint IDs need not remain in the live View. Validate
// their real row facts without erasing retained usage or inventing live accounts.
func validRoutingHistory(s control.Snapshot) bool {
	if s.RouteStatsWindowSeconds != 900 || !control.ValidRouteStats(s.RouteStats) {
		return false
	}
	if s.Sessions == nil || s.RecentRequests == nil || len(s.Sessions) > maxSnapshotSessions || len(s.RecentRequests) > 50 || !routingNonnegative(s.Counts.SessionsTotal) || !routingNonnegative(s.Counts.RequestsRetainedTotal) {
		return false
	}
	if s.DataState == control.DataStateUnavailable {
		if len(s.RouteStats) != 0 || s.Truncated.RouteStats {
			return false
		}
		return len(s.Sessions) == 0 && len(s.RecentRequests) == 0 && s.Counts.SessionsTotal == nil && s.Counts.RequestsRetainedTotal == nil && s.UsageTodayUTC == nil && !s.Truncated.Sessions && !s.Truncated.Requests
	}
	if s.Counts.SessionsTotal != nil && (*s.Counts.SessionsTotal < int64(len(s.Sessions)) || s.Truncated.Sessions != (*s.Counts.SessionsTotal > int64(len(s.Sessions)))) || s.Counts.RequestsRetainedTotal != nil && (*s.Counts.RequestsRetainedTotal < int64(len(s.RecentRequests)) || s.Truncated.Requests != (*s.Counts.RequestsRetainedTotal > int64(len(s.RecentRequests)))) {
		return false
	}
	if !validAllocationWaitingSnapshot(s) {
		return false
	}
	seenSessions, seenRequests := map[string]bool{}, map[string]bool{}
	for _, v := range s.Sessions {
		if !credentials.ValidAccountID(v.Model) {
			return false
		}
		id := v.SessionHash + "\x00" + v.Endpoint
		if seenSessions[id] || !hash64(v.SessionHash) || !credentials.ValidAccountID(v.Endpoint) || !credentials.ValidAccountID(v.Provider) || !routingUTC(v.CreatedAt) || !routingUTC(v.LastActivityAt) || v.InflightRequests < 0 || v.InflightRequests > jsMaxSafeInteger {
			return false
		}
		seenSessions[id] = true
	}
	for _, r := range s.RecentRequests {
		if !credentials.ValidAccountID(r.Model) {
			return false
		}
		if seenRequests[r.RequestID] || !routingRequestID(r.RequestID) || !hash64(r.SessionHash) || !credentials.ValidAccountID(r.Endpoint) || !credentials.ValidAccountID(r.Provider) || !routingText(r.UpstreamModel, 256, true) || !routingOneOf(r.Turn, "new_turn", "continuation") || !routingOneOf(r.Decision, "new_session", "same_provider", "follow_selection", "turn_continuation", "forced_switch", "follow_after_failure", "cache_expired") || !routingDecimal(r.SelectionGeneration, true) || !routingUTC(r.StartedAt) || !routingNullableUTC(r.DispatchAt) || !routingNullableUTC(r.FinishedAt) || !routingNullableUTC(r.FirstByteAt) || !routingOneOf(r.Status, "inflight", "completed", "failed", "cancelled", "interrupted") || !routingOneOf(r.CommitState, "no", "yes", "unknown") || r.ErrorCode != nil && !routingErrorCode.MatchString(*r.ErrorCode) || r.Usage.State != nil && !routingOneOf(*r.Usage.State, "complete", "partial", "missing", "invalid") {
			return false
		}
		seenRequests[r.RequestID] = true
		for _, n := range []*int64{r.DurationMS, r.TTFTMS, r.UpstreamStatus, r.Usage.PromptTokens, r.Usage.CachedTokens, r.Usage.OutputTokens, r.Usage.ReasoningTokens, r.FirstTextAtMS, r.AnswerGenerationMS} {
			if !routingNonnegative(n) {
				return false
			}
		}
		if r.ClientSession != nil && (r.ClientSession.Client != "opencode" || !store.ValidClientSessionID(r.ClientSession.ID)) {
			return false
		}
	}
	if u := s.UsageTodayUTC; u != nil {
		day, err := time.Parse("2006-01-02", u.Day)
		if err != nil || day.Format("2006-01-02") != u.Day || u.Coverage != coverageRetained || u.Providers == nil {
			return false
		}
		seen := map[string]bool{}
		for _, p := range u.Providers {
			if seen[p.Provider] || !credentials.ValidAccountID(p.Provider) || p.Requests < 0 || p.Errors < 0 || p.CompleteUsageRequests < 0 || p.UnknownUsageRequests < 0 || !routingNonnegative(p.PromptTokens) || !routingNonnegative(p.CachedTokens) || !routingNonnegative(p.OutputTokens) || p.CacheHitRate != nil && (math.IsNaN(*p.CacheHitRate) || math.IsInf(*p.CacheHitRate, 0) || *p.CacheHitRate < 0 || *p.CacheHitRate > 1) {
				return false
			}
			seen[p.Provider] = true
		}
	}
	return true
}

func validModalities(values *[]string) bool {
	if values == nil {
		return true
	}
	if len(*values) > 16 {
		return false
	}
	for _, value := range *values {
		if value == "" || len(value) > 32 || !utf8.ValidString(value) {
			return false
		}
		for _, r := range value {
			if unicode.IsControl(r) {
				return false
			}
		}
	}
	return true
}
