package session

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"

	"sluice/internal/configured"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

const (
	short429RetryIneligible = "short_429_retry_ineligible"
	short429RetryExhausted  = "short_429_retry_exhausted"
	short429RetryConsumed   = "short_429_retry_consumed"
	short429RetryStale      = "short_429_retry_stale"
)

// Short429RetryEvidence is the caller's finite, content-free proof of one
// complete uncommitted HTTP 429 for one exact frozen target. RateLimitSignal is
// the independent structured throttle proof; a bare 429 status is not enough.
// The caller retains the failure only until exhaustion; the session revalidates
// it against the latest durable attempt and never reparses a body.
type Short429RetryEvidence struct {
	Attempt         int64
	Provider        string
	Model           string
	Outcome         store.AttemptOutcome
	Failure         upstream.Failure
	Complete        bool
	Uncommitted     bool
	RateLimitSignal bool
}

// Short429RetryPermit is the one-time permission to resend the same frozen
// target after its durable short 429. The plan ends before a same-target
// resend, so ordinary attempt deduplication never issues this permit; it is
// opaque, bounded to one request and consumed even when the resend is blocked
// before a transport call.
type Short429RetryPermit struct {
	router    *Router
	selection *RequestSelection
	requestID string
	endpoint  string
	attempt   int64
	provider  string
	model     string
	used      atomic.Bool
}

// PrepareShort429Retry issues at most one permit per request after the frozen
// candidates are exhausted. It does not wait, write an attempt, consume the
// remaining send budget or reserve health/capacity.
func (r *Router) PrepareShort429Retry(ctx context.Context, sel *RequestSelection, evidence Short429RetryEvidence) (*Short429RetryPermit, error) {
	if r == nil || sel == nil || !sel.FailoverEnabled() {
		return nil, sessionErr(CodeInternal, "no frozen attempt plan")
	}
	if sel.allocationFacts != nil || sel.frozenView == nil || sel.state == nil || sel.completed == nil {
		return nil, sessionErr(short429RetryIneligible, "the request has no retryable attempt plan")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	p := sel.failover
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.unlimited {
		return nil, sessionErr(short429RetryIneligible, "unlimited attempts only send to distinct targets")
	}
	if sel.completed.Load() {
		return nil, sessionErr(short429RetryIneligible, "the request is already complete")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !r.AttemptAllowed(sel) || !r.AttemptTargetAllowed(sel, evidence.Provider, evidence.Model) {
		return nil, sessionErr(CodeConfigConflict, "the frozen target changed")
	}
	if !validShort429RetryEvidence(evidence) {
		return nil, sessionErr(short429RetryIneligible, "the 429 evidence is not retryable")
	}
	if evidence.Attempt < 1 || evidence.Attempt > store.MaxAttempts ||
		evidence.Outcome.Number != evidence.Attempt || evidence.Outcome.RequestID != sel.RequestID ||
		!short429TargetInPlan(p, sel, evidence.Provider, evidence.Model) {
		return nil, sessionErr(short429RetryIneligible, "the 429 evidence does not match this plan")
	}
	if p.next < evidence.Attempt {
		return nil, sessionErr(short429RetryStale, "the 429 evidence is not a real send of this plan")
	}
	if p.next >= p.limit || p.next+1 > store.MaxAttempts {
		return nil, sessionErr(short429RetryExhausted, "the frozen attempt budget is exhausted")
	}
	if p.shortRetry != nil {
		return nil, sessionErr(short429RetryConsumed, "the short 429 retry was already issued")
	}
	rows, err := r.store.ReadAttempts(ctx, sel.RequestID)
	if err != nil {
		return nil, sessionErr("store_unavailable", "attempt metadata is unavailable")
	}
	durable := false
	for _, row := range rows {
		if row.Number != evidence.Attempt {
			continue
		}
		durable = row.Provider == evidence.Provider && row.Model == evidence.Model &&
			row.Status == "failed" && row.CommitState == "no" &&
			row.UpstreamStatus != nil && *row.UpstreamStatus == 429 &&
			row.DispatchStarted != nil && *row.DispatchStarted &&
			row.FinishedAtMS != nil && *row.FinishedAtMS >= 0
		break
	}
	if !durable {
		return nil, sessionErr(short429RetryStale, "the durable attempt does not match the 429 evidence")
	}
	sel.state.mu.Lock()
	pending := len(sel.state.pending) > 0
	sel.state.mu.Unlock()
	if pending {
		return nil, sessionErr(CodeFinalizePending, "session terminal metadata is pending")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	permit := &Short429RetryPermit{
		router: r, selection: sel, requestID: sel.RequestID, endpoint: sel.Route.EndpointID,
		attempt: evidence.Attempt, provider: evidence.Provider, model: evidence.Model,
	}
	p.shortRetry = permit
	return permit, nil
}

// BeginShort429Retry writes the one same-target resend and returns its real
// send lease. It runs every ordinary target-send fence through the shared
// attempt path (authority, target, body, credential, caller guards, terminal
// barrier, durability) and bypasses only the per-target deduplication that the
// exhausted plan already set.
func (r *Router) BeginShort429Retry(ctx context.Context, sel *RequestSelection, permit *Short429RetryPermit, prepare func(configured.Route, json.RawMessage, bool, string) error, guards ...func(configured.Route, string, uint64) error) (*AttemptLease, string, error) {
	if r == nil || sel == nil || !sel.FailoverEnabled() {
		return nil, "", sessionErr(CodeInternal, "no frozen attempt plan")
	}
	if permit == nil || permit.router != r || permit.selection != sel || permit.requestID != sel.RequestID || permit.endpoint != sel.Route.EndpointID {
		return nil, "", sessionErr(short429RetryIneligible, "the retry permit does not belong to this request")
	}
	if !permit.used.CompareAndSwap(false, true) {
		return nil, "", sessionErr(short429RetryConsumed, "the retry permit was already used")
	}
	if sel.allocationFacts != nil {
		return nil, "", sessionErr(short429RetryIneligible, "the request has no eligible resend plan")
	}
	return r.beginTargetAttempt(ctx, sel, configured.Upstream{Provider: permit.provider, Model: permit.model}, permit, prepare, guards...)
}

// Short429RetryRefused reports a session rejection that leaves the exhausted
// plan terminal: the 429 was not provably retryable, the send budget is spent,
// or the one-shot permit was already consumed. It never covers a lost frozen
// authority, which keeps its config_changed stop.
func Short429RetryRefused(err error) bool {
	var se *Error
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code {
	case short429RetryIneligible, short429RetryExhausted, short429RetryConsumed, short429RetryStale:
		return true
	default:
		return false
	}
}

func validShort429RetryEvidence(evidence Short429RetryEvidence) bool {
	if !evidence.Complete || !evidence.Uncommitted || evidence.Provider == "" || evidence.Model == "" || !evidence.RateLimitSignal {
		return false
	}
	out := evidence.Outcome
	if out.Status != "failed" || out.CommitState != "no" || out.FinishedAtMS < 0 {
		return false
	}
	if out.UpstreamStatus == nil || *out.UpstreamStatus != 429 {
		return false
	}
	// A real non-2xx relay response always records that RoundTrip returned.
	if out.DispatchStarted == nil || !*out.DispatchStarted {
		return false
	}
	failure := evidence.Failure
	// The independent structured signal above is necessary; the ordinary
	// classification must still be a fallback-eligible rate limit. Quota,
	// unknown 402/403, temporary and veto classes keep the ordinary behavior
	// even when they carry a short hint.
	if failure.Class != upstream.FailureRateLimit || failure.Evidence == upstream.EvidenceNone || !failure.CanFallback {
		return false
	}
	return true
}

// short429TargetInPlan reports whether one exact target belongs to this frozen
// plan. A flat plan carries providers only, so its single frozen public model
// identifies the model; an instance plan carries exact (provider, model)
// targets and is not collapsed to a provider.
func short429TargetInPlan(p *failoverRequest, sel *RequestSelection, provider, model string) bool {
	if p == nil || sel == nil {
		return false
	}
	if p.instance {
		return slices.Contains(p.targets, configured.Upstream{Provider: provider, Model: model})
	}
	return model == sel.Route.ModelID && slices.Contains(p.candidates, provider)
}
