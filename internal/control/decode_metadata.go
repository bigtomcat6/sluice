package control

import (
	"regexp"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
)

var hash64Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var requestIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
var errorCodePattern = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

func nonnegative(v *int64) bool { return v == nil || *v >= 0 }

func validSnapshotMetadata(s Snapshot) bool {
	if s.RouteStatsWindowSeconds != 900 || !ValidRouteStats(s.RouteStats) {
		return false
	}
	if !hash64Pattern.MatchString(s.ConfigRevision) || !boundedText(s.Settings.ConfigPath, 4096) || !validDataListener(s.Settings.DataAddr) || !validDataListener(s.Settings.ControlAddr) || s.Settings.DataAddr == s.Settings.ControlAddr || s.Status.InflightRequests < 0 || len(s.Sessions) > 100 || len(s.RecentRequests) > 50 || !nonnegative(s.Counts.SessionsTotal) || !nonnegative(s.Counts.RequestsRetainedTotal) {
		return false
	}
	if len(s.Selections) != len(s.Endpoints) {
		return false
	}
	providers := map[string]map[string]ModelConfig{}
	for _, p := range s.Providers {
		if !oneOf(p.CredentialState, "not_checked", "locally_available", "unavailable") {
			return false
		}
		canonical, urlErr := configured.CanonicalModelBaseURL(p.BaseURL)
		if _, apiOK := configured.ProtocolForAPI(p.API); !apiOK || !slugPattern.MatchString(p.ID) || providers[p.ID] != nil || !buildText(p.Name) || !oneOf(p.CredentialSource, "env", "file", "opencode", "managed_local") || urlErr != nil || canonical != p.BaseURL || p.CacheTTLSeconds < 0 || p.CacheTTLSeconds > 86400 || p.Preset != nil && !slugPattern.MatchString(*p.Preset) {
			return false
		}
		models := map[string]ModelConfig{}
		for _, m := range p.Models {
			if !buildText(m.ID) || !buildText(m.Upstream) || models[m.ID].ID != "" || m.ContextLimit < 1 || m.OutputLimit < 1 || m.OutputLimit > m.ContextLimit {
				return false
			}
			models[m.ID] = m
		}
		providers[p.ID] = models
	}
	endpoints := map[string]EndpointConfig{}
	for _, ep := range s.Endpoints {
		if !credentials.ValidLinkID(ep.ID) || endpoints[ep.ID].ID != "" || len(ep.Models) == 0 || !oneOf(ep.Model, ep.Models...) || ep.ContextLimit < 1 || ep.OutputLimit < 1 || ep.OutputLimit > ep.ContextLimit {
			return false
		}
		if ep.OpenCodeLimit != nil {
			limit := ep.OpenCodeLimit
			if limit.Context < 1 || limit.Output < 1 || limit.Output > limit.Context ||
				limit.Input != nil && (*limit.Input < 1 || *limit.Input > limit.Context) {
				return false
			}
		}
		seen := map[string]bool{}
		for _, id := range ep.Models {
			if !slugPattern.MatchString(id) || seen[id] {
				return false
			}
			seen[id] = true
		}
		seen = map[string]bool{}
		for _, u := range ep.Upstreams {
			m := providers[u.Provider][u.Model]
			if m.ID == "" || seen[u.Provider] || u.Model != ep.Model {
				return false
			}
			seen[u.Provider] = true
		}
		if len(ep.Upstreams) == 0 && ep.Default != "" || len(ep.Upstreams) > 0 && ep.Default != ep.Upstreams[0].Provider {
			return false
		}
		endpoints[ep.ID] = ep
	}
	selections := map[string]bool{}
	for _, v := range s.Selections {
		ep := endpoints[v.Endpoint]
		found := false
		for _, u := range ep.Upstreams {
			if u.Provider == v.Current {
				found = true
			}
		}
		absent := v.Current == "" && v.Generation == "" && v.SelectedAt == "" && len(v.FinishingSessions) == 0
		if ep.ID == "" || selections[v.Endpoint] || !absent && (!found || !positiveGeneration(v.Generation) || !utcTimestamp(v.SelectedAt)) || v.Default != ep.Default || v.ResetFrom != nil && !slugPattern.MatchString(*v.ResetFrom) {
			return false
		}
		for id, n := range v.FinishingSessions {
			if !slugPattern.MatchString(id) || id == v.Current || n < 0 {
				return false
			}
		}
		selections[v.Endpoint] = true
	}
	for _, v := range s.Sessions {
		if !slugPattern.MatchString(v.Model) {
			return false
		}
		if !hash64Pattern.MatchString(v.SessionHash) || !slugPattern.MatchString(v.Endpoint) || !slugPattern.MatchString(v.Provider) || !utcTimestamp(v.CreatedAt) || !utcTimestamp(v.LastActivityAt) || v.InflightRequests < 0 {
			return false
		}
	}
	for _, r := range s.RecentRequests {
		if !slugPattern.MatchString(r.Model) {
			return false
		}
		if !requestIDPattern.MatchString(r.RequestID) || !hash64Pattern.MatchString(r.SessionHash) || !slugPattern.MatchString(r.Endpoint) || !slugPattern.MatchString(r.Provider) || !buildText(r.UpstreamModel) || !oneOf(r.Turn, "new_turn", "continuation") || !oneOf(r.Decision, "new_session", "same_provider", "follow_selection", "turn_continuation", "forced_switch", "follow_after_failure", "cache_expired") || !positiveGeneration(r.SelectionGeneration) || !utcTimestamp(r.StartedAt) || !nullableUTC(r.DispatchAt) || !nullableUTC(r.FinishedAt) || !nullableUTC(r.FirstByteAt) || !oneOf(r.Status, "inflight", "completed", "failed", "cancelled", "interrupted") || !oneOf(r.CommitState, "no", "yes", "unknown") || r.ErrorCode != nil && !errorCodePattern.MatchString(*r.ErrorCode) || r.Usage.State != nil && !oneOf(*r.Usage.State, "complete", "partial", "missing", "invalid") {
			return false
		}
		for _, n := range []*int64{r.DurationMS, r.TTFTMS, r.UpstreamStatus, r.Usage.PromptTokens, r.Usage.CachedTokens, r.Usage.OutputTokens, r.Usage.ReasoningTokens, r.FirstTextAtMS, r.AnswerGenerationMS} {
			if !nonnegative(n) {
				return false
			}
		}
	}
	if u := s.UsageTodayUTC; u != nil {
		day, err := time.Parse("2006-01-02", u.Day)
		if err != nil || day.Format("2006-01-02") != u.Day || u.Coverage != "retained_records" {
			return false
		}
		seen := map[string]bool{}
		for _, p := range u.Providers {
			if !slugPattern.MatchString(p.Provider) || seen[p.Provider] || p.Requests < 0 || p.Errors < 0 || p.CompleteUsageRequests < 0 || p.UnknownUsageRequests < 0 || !nonnegative(p.PromptTokens) || !nonnegative(p.CachedTokens) || !nonnegative(p.OutputTokens) || p.CacheHitRate != nil && (*p.CacheHitRate < 0 || *p.CacheHitRate > 1) {
				return false
			}
			seen[p.Provider] = true
		}
	}
	return true
}

// Historical tuples need not exist in the current graph. Counters are additive
// integers; never round unsafe SQL aggregates into a misleading JS value.
func ValidRouteStats(rows []RouteStats) bool {
	if rows == nil || len(rows) > 200 {
		return false
	}
	seen := map[string]bool{}
	for _, r := range rows {
		key := r.Endpoint + "\x00" + r.Provider + "\x00" + r.Model
		if seen[key] || !slugPattern.MatchString(r.Endpoint) || !slugPattern.MatchString(r.Provider) || !slugPattern.MatchString(r.Model) {
			return false
		}
		seen[key] = true
		for _, n := range []int64{r.Requests, r.UsageCompleteRequests, r.PromptTokens, r.CachedTokens, r.SpeedRequests, r.SpeedOutputTokens, r.GenerationMS, r.AnswerSpeedRequests, r.AnswerSpeedOutputTokens, r.AnswerGenerationMS} {
			if n < 0 || n > 9007199254740991 {
				return false
			}
		}
	}
	return true
}
