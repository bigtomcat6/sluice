package app

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/opendesign"
	"sluice/internal/quota"
	"sluice/internal/session"
	"sluice/internal/upstream"
)

// quotaFreezeWiring is the sole constructor of the Core's account freeze. It is
// always composed with the reviewed quota report rule; no partial gate is
// presented as ready.
func quotaFreezeWiring(runtime *session.Runtime, query quotaQueryChecks, now func() time.Time, bg context.Context, onFreeze func(provider, window string, until time.Time)) *quotaFreezeManager {
	if runtime == nil || query == nil {
		return nil
	}
	return newQuotaFreezeManager(quotaFreezeDeps{
		Now:    now,
		Lookup: quotaFreezeLookup(runtime),
		Digest: quotaFreezeDigest,
		Query: func(ctx context.Context, p configured.ProviderSpec, revision string, refresh bool) quota.Report {
			return query(ctx, p, revision, refresh, quotaReadCheck(runtime, p, revision))
		},
		Evaluate:       quotaFreezeExhaustionOf,
		EvaluateMargin: quotaFreezeMarginExhaustionOf,
		EvaluateLow:    quotaFreezeLowExhaustionOf,
		HasReader:      quotaFreezeReaderForBase,
		Context:        bg,
		OnFreeze:       onFreeze,
	})
}

// quotaFreezeReaderForBase reports whether the Core can read this account's
// quota. OpenDesign's reader is bound to its canonical base and separate login;
// the built-in vendors answer through the shared reader.
func quotaFreezeReaderForBase(base string) bool {
	if _, canonical := opendesign.CanonicalBase(base); canonical {
		return true
	}
	return quota.Supported(base)
}

// quotaFreezeCandidateGate is the read-only candidate filter. A blocked account
// is skipped exactly like a cooling candidate, so the frozen plan and its
// attempt accounting stay unchanged. quota marks the account-wide reason: unlike
// ordinary cooling it can never be bypassed by the N=1 first-send exception.
func (d *Dispatcher) quotaFreezeCandidateGate(route configured.Route, key string) *coolingCandidate {
	if d == nil || d.quotaFreeze == nil {
		return nil
	}
	gate := d.quotaFreeze.check(route, key, d.now())
	if !gate.Blocked {
		return nil
	}
	until := gate.Until
	return &coolingCandidate{until: &until}
}

// failureClassifierForRoute classifies one real non-2xx body with the frozen
// route's protocol. A strict target has no failover selection, but its
// quota/billing denial uses exactly the ordinary protocol parsing so a Responses
// `insufficient_quota` 429 is the same finite quota class there.
func (d *Dispatcher) failureClassifierForRoute(route configured.Route) upstream.FailureClassifier {
	return upstream.NewFailureClassifier(configured.ProviderSpec{API: route.API, BaseURL: route.BaseURL})
}

// quotaFreezeReserve is the last pre-send gate for one ordinary or strict
// attempt. It runs after every preparation and durability step, immediately
// before the transport call: an already scheduled send is never disturbed, and
// no new send starts on a frozen account except the single recovery probe.
func (d *Dispatcher) quotaFreezeReserve(route configured.Route, key string) (probe *quotaFreezeProbe, blockedUntil time.Time, err *Error) {
	if d == nil || d.quotaFreeze == nil {
		return nil, time.Time{}, nil
	}
	probe, blocked, until := d.quotaFreeze.claim(route, key, d.now())
	if !blocked {
		return probe, time.Time{}, nil
	}
	return nil, until, &Error{
		Code: "quota_account_frozen", Status: http.StatusServiceUnavailable,
		Message: safeMessage("quota_account_frozen"), cause: &retryAfterCause{value: quotaFreezeRetryAfter(until, d.now())},
	}
}

// quotaFreezeRejected records an upstream rejection before any fallback
// decision. A true result means this account is now account-wide frozen: the
// plan must not dispatch another candidate (possibly another model of the same
// account) after this hard rejection. An exact machine-readable quota marker
// (QuotaSignal) or a finite quota class freezes at once. A bare ordinary 429
// never freezes on its own; it only starts the coalesced confirmation read,
// and that work never gates the current request or the next send.
func (d *Dispatcher) quotaFreezeRejected(route configured.Route, key string, result gateway.RelayResult, probe *quotaFreezeProbe, complete, uncommitted bool) bool {
	if d == nil || d.quotaFreeze == nil {
		return false
	}
	status := result.UpstreamStatus
	if status == 0 {
		status = result.DownstreamStatus
	}
	at := d.now()
	// An exact machine-readable quota marker on a real 429 is immediate
	// evidence that this account is out of allowance, independent of any
	// report percentage. It is memory-only: the ordinary Failure class still
	// owns fallback, health and the client message. A 402 or finite quota
	// classification keeps the established hard path unchanged.
	explicitCode := complete && uncommitted && result.QuotaSignal() && !quotaFreezeRejection(status, result.Failure)
	_, frozen := d.quotaFreeze.reject(route, key, status, result.Failure, complete, uncommitted, at, quotaFreezeRejectionEvidence{explicitCode: explicitCode})
	if frozen {
		return true
	}
	if quotaFreezeAmbiguousEligible(result, complete, uncommitted) {
		d.quotaFreeze.observeAmbiguous(route, key, probe, at, result.InsufficientCredits())
	}
	return false
}

// quotaFreezeAmbiguousEligible reports one complete, uncommitted rejection that
// only the repeated low-quota path may explain: an ordinary 429, or the verified
// Command Code 400 denial on the official upstream. A finite quota class or a
// 402 never reaches this path.
func quotaFreezeAmbiguousEligible(result gateway.RelayResult, complete, uncommitted bool) bool {
	if !complete || !uncommitted || quotaFreezeRejection(result.UpstreamStatus, result.Failure) {
		return false
	}
	if result.UpstreamStatus == http.StatusTooManyRequests {
		return quotaFreezeSoft429(result.UpstreamStatus, result.Failure)
	}
	return result.UpstreamStatus == http.StatusBadRequest && result.InsufficientCredits() && result.Failure.Class == upstream.FailureNone
}

// quotaFreezeSucceeded records verified business output for one account. It
// only resets the consecutive-failure chain used by the widened low-quota rule;
// it never creates, extends or clears a freeze.
func (d *Dispatcher) quotaFreezeSucceeded(route configured.Route, key string) {
	if d == nil || d.quotaFreeze == nil || key == "" {
		return
	}
	d.quotaFreeze.success(route, key)
}

// quotaFreezeSettled resolves a probe claimed by an earlier attempt on the same
// request. Success is the only recovery; every other terminal keeps the freeze.
func (d *Dispatcher) quotaFreezeSettled(probe *quotaFreezeProbe, success bool) {
	if d == nil || d.quotaFreeze == nil || probe == nil {
		return
	}
	if success {
		d.quotaFreeze.succeed(probe)
		return
	}
	d.quotaFreeze.inconclusive(probe, d.now())
}

func quotaFreezeRetryAfter(until, now time.Time) string {
	wait := int64(until.Sub(now).Seconds())
	if now.Add(time.Duration(wait) * time.Second).Before(until) {
		wait++
	}
	wait = max(int64(1), min(int64(capacityRetryAfterMax), wait))
	return strconv.FormatInt(wait, 10)
}
