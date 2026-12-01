package app

import (
	"context"
	"time"

	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/platform"
	"sluice/internal/quota"
	"sluice/internal/session"
)

type quotaQuery func(context.Context, configured.ProviderSpec, string, bool) quota.Report

// quotaQueryChecks lets the control adapter pass its own pre-send local checks
// (a provider deleted or superseded while the read queued) without widening the
// existing quotaQuery signature.
type quotaQueryChecks func(context.Context, configured.ProviderSpec, string, bool, ...func(context.Context) string) quota.Report

func quotaForControl(runtime *session.Runtime, query quotaQueryChecks) control.QuotaReader {
	return func(ctx context.Context, id string, refresh bool) (quota.Report, error) {
		unavailable := &control.ConfigError{Status: 503, Code: "quota_unavailable"}
		if runtime == nil || query == nil || ctx.Err() != nil {
			return quota.Report{}, unavailable
		}
		// One budget covers admission, the shared wait and the closing identity
		// check, so a slow account queue cannot stretch one control request past
		// it. The caller's own context still decides cancellation.
		caller := ctx
		ctx, cancel := context.WithTimeout(ctx, quota.CallerBudget)
		defer cancel()
		view, checked := quotaView(ctx, runtime)
		if !checked {
			return quota.Report{}, unavailable
		}
		if view == nil || view.Graph() == nil {
			return quota.Report{}, unavailable
		}
		provider, ok := view.Graph().Provider(id)
		revision := view.Revision()
		if !ok {
			return quota.Report{}, &control.ConfigError{Status: 404, Code: "provider_not_found"}
		}
		// A completed replacement invalidates the captured specification. Check
		// again immediately before credential resolution so a request built from
		// the old target is not sent at all; the post-read check below still
		// covers a publication that lands during the vendor read.
		if !quotaRevisionCurrent(runtime, revision) {
			return quota.Report{}, &control.ConfigError{Status: 409, Code: "config_changed"}
		}
		// Credential resolution and billing I/O must never hold the routing lock.
		// A queued read rechecks the live provider after both gates and before
		// the send. Only AMD shares work across revisions, and only while the
		// same quota account is still published.
		result := query(ctx, provider, revision, refresh, quotaReadCheck(runtime, provider, revision))
		if !quotaRevisionCurrent(runtime, revision) {
			return quota.Report{}, &control.ConfigError{Status: 409, Code: "config_changed"}
		}
		if caller.Err() != nil {
			return quota.Report{}, unavailable
		}
		// A verified queued response may reach the cap precisely. It can make one
		// final nonblocking publication check but must never extend the budget.
		var current *configured.View
		if ctx.Err() != nil && runtime.DecisionRW.TryRLock() {
			current = runtime.Load()
			runtime.DecisionRW.RUnlock()
			checked = true
		} else {
			current, checked = quotaView(ctx, runtime)
		}
		if !checked {
			return quota.Report{}, unavailable
		}
		if current == nil || current.Revision() != revision {
			return quota.Report{}, &control.ConfigError{Status: 409, Code: "config_changed"}
		}
		if ctx.Err() != nil && (result.Status != "unavailable" || (result.ErrorCode != "queued" && result.ErrorCode != "timeout" && result.ErrorCode != "busy")) {
			return quota.Report{}, unavailable
		}
		// Exhaustion is a display projection of this observation. It is derived
		// after the revision guard so a report from a superseded configuration is
		// never published with a badge.
		result.Exhaustion = quota.ExhaustionOf(result, time.Now())
		return result, nil
	}
}

// quotaReadCheck guards both control and freeze reads against a provider that
// was removed or retargeted while the account waited for its vendor turn.
func quotaReadCheck(runtime *session.Runtime, provider configured.ProviderSpec, revision string) func(context.Context) string {
	sharesRevision := quota.SharesConfigRevisions(provider.BaseURL)
	return func(ctx context.Context) string {
		current, checked := quotaView(ctx, runtime)
		if checked && (current == nil || (!sharesRevision && current.Revision() != revision) || !quotaProviderCurrent(current, provider)) {
			return "config_changed"
		}
		return ""
	}
}

// quotaRevisionCurrent reports whether the publication captured for a quota
// read is still the current immutable publication, even if the caller cannot
// wait for the decision lock. It only detects conflicts, never approves data.
func quotaRevisionCurrent(runtime *session.Runtime, revision string) bool {
	view := runtime.Load()
	return view != nil && view.Revision() == revision
}

func quotaView(ctx context.Context, runtime *session.Runtime) (*configured.View, bool) {
	if !platform.WaitLock(ctx, runtime.DecisionRW.TryRLock) {
		return nil, false
	}
	defer runtime.DecisionRW.RUnlock()
	return runtime.Load(), ctx.Err() == nil
}

// quotaProviderCurrent reports whether the live graph still publishes the same
// quota account the read captured. The base URL, credential source and managed
// digest describe the account; an unrelated edit that keeps them is not a
// reason to drop a queued read.
func quotaProviderCurrent(view *configured.View, captured configured.ProviderSpec) bool {
	if view.Graph() == nil {
		return false
	}
	current, ok := view.Graph().Provider(captured.ID)
	return ok && current.BaseURL == captured.BaseURL &&
		current.Credential == captured.Credential &&
		current.CredentialDigest == captured.CredentialDigest
}
