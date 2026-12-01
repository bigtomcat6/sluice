package usage

import (
	"encoding/json"

	"sluice/internal/protocol"
)

// Observation is one native usage projection and its persisted state. A nil
// counter is unknown; an invalid observation carries no counts at all.
type Observation struct {
	Usage Usage
	State UsageState
}

// NormalizeNative reads one protocol's native usage object and projects it
// onto the existing prompt/cached/output columns. Unknown stays unknown and
// invalid never becomes a pseudo-count.
func NormalizeNative(id protocol.ID, raw json.RawMessage) Observation {
	observation := protocol.ReadUsage(id, raw)
	if observation.Invalid {
		return Observation{State: UsageInvalid}
	}
	u := Usage{
		PromptTokens: observation.Usage.InputTokens,
		CachedTokens: observation.Usage.CachedTokens,
		OutputTokens: observation.Usage.OutputTokens,
		// Reasoning is carried for the answer-text metric only. It never
		// participates in the legacy three-counter UsageState, and a missing or
		// null reasoning count stays unknown instead of becoming zero.
		ReasoningTokens: observation.Usage.ReasoningTokens,
	}
	if u.PromptTokens == nil && u.CachedTokens == nil && u.OutputTokens == nil {
		// The legacy usage state still depends only on the original three
		// counters. A lone reasoning count carries no output pair and cannot
		// certify the answer window, so the record keeps its old missing state,
		// but the known reasoning count itself is not discarded.
		return Observation{Usage: u, State: UsageMissing}
	}
	if invalidCounts(u) {
		return Observation{State: UsageInvalid}
	}
	return Observation{Usage: u, State: stateOf(u)}
}

// MergeNative overlays every count known in next, keeping earlier observations
// of counts next leaves unknown. Invalid is sticky and clears all counts.
func MergeNative(previous, next Observation) Observation {
	if previous.State == UsageInvalid || next.State == UsageInvalid {
		return Observation{State: UsageInvalid}
	}
	pick := func(old, new *int64) *int64 {
		if new != nil {
			return new
		}
		return old
	}
	u := Usage{
		PromptTokens: pick(previous.Usage.PromptTokens, next.Usage.PromptTokens),
		CachedTokens: pick(previous.Usage.CachedTokens, next.Usage.CachedTokens),
		OutputTokens: pick(previous.Usage.OutputTokens, next.Usage.OutputTokens),
		// Reasoning follows the same cumulative merge rule; the answer-text
		// eligibility is not inferred from this merged fact.
		ReasoningTokens: pick(previous.Usage.ReasoningTokens, next.Usage.ReasoningTokens),
	}
	if u.PromptTokens == nil && u.CachedTokens == nil && u.OutputTokens == nil {
		// The legacy state is missing, but a retained cumulative reasoning count
		// must survive the merge so callers can see it without treating it as
		// part of the old three-counter state.
		return Observation{Usage: u, State: UsageMissing}
	}
	if invalidCounts(u) {
		return Observation{State: UsageInvalid}
	}
	return Observation{Usage: u, State: stateOf(u)}
}

func invalidCounts(u Usage) bool {
	return u.PromptTokens != nil && u.CachedTokens != nil && *u.CachedTokens > *u.PromptTokens
}

func stateOf(u Usage) UsageState {
	if u.PromptTokens != nil && u.CachedTokens != nil && u.OutputTokens != nil {
		return UsageComplete
	}
	return UsagePartial
}
