package app

// capacity_dispatch.go owns the dispatch-side capacity vocabulary: the shared
// wait budget, the buffered local skip, the capacity guard placed between the
// health gate and the attempt row, and the bounded wait wrapper. Waiting never
// holds the decision lock and is the only place this path blocks.

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/session"
)

// capacityWaitBudget bounds the total time one logical request waits for a
// provider slot. Both wait shapes share it and it is assigned only once.
const capacityWaitBudget = 60 * time.Second

// capacityShrinkStep extends a qualifying cache-affine wait for each captured
// unit of real provider-concurrency excess. The extension is anchored at the
// request's first capacity wait, so elapsed time always counts and a later
// publication can never renew it.
const capacityShrinkStep = 60 * time.Second

// capacityShrinkMax caps the extended cache-affine wait.
const capacityShrinkMax = 5 * time.Minute

// capacityConcurrencyRetryAfter is the fixed Retry-After when the final pass
// saw only concurrency-full candidates and therefore has no refill instant.
const capacityConcurrencyRetryAfter = 5

// capacityRetryAfterMax keeps a local rate suggestion inside the same 1-300 s
// protocol bound as a real upstream Retry-After.
const capacityRetryAfterMax = 300

// skipRecord is one buffered local skip. reason selects the durable store
// reason; until is nil for a concurrency-only or recovery-busy skip. model is
// non-empty only for image-capability skips of an exact instance target.
type skipRecord struct {
	provider string
	model    string
	reason   string
	until    *time.Time
}

const (
	coolingSkipReason          = "cooling_skip"
	capacitySkipReason         = "capacity_skip"
	imageUnsupportedSkipReason = "image_unsupported"
	imageRefusedSkipReason     = "image_refused"
)

// errCapacityDraining cancels a wait when Core starts draining. It is never an
// upstream result: the caller keeps the existing router_draining terminal.
var errCapacityDraining = errors.New("capacity wait cancelled by drain")

func (d *Dispatcher) waitBudget() time.Duration {
	if d.capacityWaitBudget > 0 {
		return d.capacityWaitBudget
	}
	return capacityWaitBudget
}

// capacityGuard acquires this candidate's slot after the health gate and
// before the attempt row. Wait grants are reused only for the same resolved
// key and frozen origin; a stale reservation is refunded before reacquiring.
func (d *Dispatcher) capacityGuard(sel *session.RequestSelection, granted map[configured.Upstream]*capacity.Ticket, out **capacity.Ticket, resolved map[configured.Upstream]capacity.Want, watch capacity.ShrinkWatch) func(configured.Route, string, uint64) error {
	return func(route configured.Route, key string, _ uint64) error {
		target := configured.Upstream{Provider: route.ProviderID, Model: route.ModelID}
		want := capacity.Want{Provider: route.ProviderID, Model: route.ModelID, Tokens: sel.EstimatedTokens(), CredentialDigest: credentials.CredentialDigest(key), Origin: configured.UpstreamOrigin(route.BaseURL)}
		if resolved != nil {
			resolved[target] = want
		}
		engine := d.runtime.Capacity()
		if ticket, ok := granted[target]; ok {
			if shrink := engine.ObserveShrink(watch); shrink != nil {
				return shrink
			}
			delete(granted, target)
			if ticket == nil && engine == nil || ticket.Authorizes(want.Provider, want.Model, want.Origin, want.CredentialDigest) {
				*out = ticket
				return nil
			}
			finishCapacity(ticket, capacity.Finish{})
		}
		ticket, err := engine.TryAcquire(sel.CapacityHolder(), want, watch)
		if err != nil {
			return err
		}
		*out = ticket
		return nil
	}
}

// dropPendingSkip removes a not-yet-written skip for one provider+model
// target. Rows already written are durable audit facts and are never retracted.
func dropPendingSkip(pending *[]skipRecord, provider, model string) {
	list := *pending
	for i := range list {
		if list[i].provider == provider && list[i].model == model {
			*pending = append(list[:i], list[i+1:]...)
			return
		}
	}
}

// noteCoolingSkip keeps cooling as the single recorded reason for a provider.
// A still-pending capacity record is replaced; an already-written row is left
// untouched. Image-target rows are a different key and stay untouched.
func noteCoolingSkip(pending *[]skipRecord, provider string, until *time.Time) {
	for i := range *pending {
		if (*pending)[i].provider != provider || (*pending)[i].model != "" {
			continue
		}
		if (*pending)[i].reason == capacitySkipReason {
			(*pending)[i] = skipRecord{provider: provider, reason: coolingSkipReason, until: until}
		}
		return
	}
}

// capacityRetryAfter rounds the earliest rate refill up to whole seconds and
// clamps it to the protocol's 1-300 range. No refill instant means the only
// blocking scope was concurrency, whose fixed answer is five seconds.
func capacityRetryAfter(earliest *time.Time, now time.Time) string {
	if earliest == nil {
		return strconv.Itoa(capacityConcurrencyRetryAfter)
	}
	wait := int64(earliest.Sub(now).Seconds())
	if now.Add(time.Duration(wait) * time.Second).Before(*earliest) {
		wait++
	}
	wait = max(int64(1), min(int64(capacityRetryAfterMax), wait))
	return strconv.FormatInt(wait, 10)
}

// withDrain derives the wait context from the request root so client
// cancellation still propagates. Closing the handler-owned drain wake cancels
// it with errCapacityDraining; the single watcher exits with the context.
func withDrain(ctx context.Context, drain <-chan struct{}) (context.Context, context.CancelFunc) {
	waitCtx, cancel := context.WithCancelCause(ctx)
	if drain == nil {
		return waitCtx, func() { cancel(nil) }
	}
	go func() {
		select {
		case <-drain:
			cancel(errCapacityDraining)
		case <-waitCtx.Done():
		}
	}()
	return waitCtx, func() { cancel(nil) }
}

type waitDisposition uint8

const (
	waitGranted waitDisposition = iota
	waitRestart
	waitExpired
	waitEnded
)

// awaitCapacity runs one WaitCapacity call outside every decision/session lock
// and accumulates the observed wait into the request log facts. The caller owns
// the shared deadline; this helper never assigns or resets it.
func (d *Dispatcher) awaitCapacity(ctx context.Context, sel *session.RequestSelection, providers []configured.Upstream, deadline time.Time, watch capacity.ShrinkWatch, resolved ...map[configured.Upstream]capacity.Want) (configured.Upstream, *capacity.Ticket, waitDisposition, error) {
	return d.awaitCapacityGrant(ctx, func(waitCtx context.Context) (configured.Upstream, *capacity.Ticket, error) {
		return d.router.WaitTargetCapacityWatching(waitCtx, sel, providers, deadline, watch, resolved...)
	})
}

func (d *Dispatcher) awaitCapacityGrant(ctx context.Context, wait func(context.Context) (configured.Upstream, *capacity.Ticket, error)) (configured.Upstream, *capacity.Ticket, waitDisposition, error) {
	waitCtx, cancel := withDrain(ctx, d.drainWake)
	defer cancel()
	waitStarted := time.Now()
	provider, ticket, err := wait(waitCtx)
	if facts, ok := ctx.Value(requestLogKey{}).(*requestFacts); ok {
		// Any real wait is positive even when it completes within a
		// millisecond; an exact zero only means this request never waited.
		elapsed := time.Since(waitStarted)
		waited := elapsed.Milliseconds()
		if waited == 0 && elapsed > 0 {
			waited = 1
		}
		facts.capacityWait += waited
	}
	var shrink *capacity.ShrinkObserved
	switch {
	case err == nil && provider.Provider != "":
		return provider, ticket, waitGranted, nil
	case err == nil:
		// No engine is installed or no want can ever be granted.
		return configured.Upstream{}, nil, waitExpired, nil
	case errors.Is(err, capacity.ErrRepublished):
		return configured.Upstream{}, nil, waitRestart, nil
	case errors.As(err, &shrink):
		return configured.Upstream{}, nil, waitRestart, err
	case errors.Is(err, capacity.ErrWaitExpired):
		return configured.Upstream{}, nil, waitExpired, nil
	case errors.Is(context.Cause(waitCtx), errCapacityDraining):
		return configured.Upstream{}, nil, waitEnded, errCapacityDraining
	default:
		// Context cancellation ends without a wait result.
		return configured.Upstream{}, nil, waitEnded, err
	}
}

// finishCapacity ends one ticket exactly once; a nil ticket (no engine or an
// unlimited scope) is a no-op.
func finishCapacity(ticket *capacity.Ticket, f capacity.Finish) {
	if ticket != nil {
		ticket.Finish(f)
	}
}

func orderActiveUpstreams(engine *capacity.Engine, sel *session.RequestSelection, candidates []configured.Upstream) []configured.Upstream {
	ordered := slices.Clone(candidates)
	for i := range ordered {
		active := engine.ActiveProvider(ordered[i].Provider)
		if active == "" || active == ordered[i].Provider {
			continue
		}
		from, fromOK := sel.FrozenProvider(ordered[i].Provider)
		to, toOK := sel.FrozenProvider(active)
		if !fromOK || !toOK || configured.UpstreamOrigin(from.BaseURL) != configured.UpstreamOrigin(to.BaseURL) {
			continue
		}
		j := slices.IndexFunc(ordered[i+1:], func(target configured.Upstream) bool { return target.Provider == active })
		if j >= 0 {
			j += i + 1
			ordered[i], ordered[j] = ordered[j], ordered[i]
		}
	}
	return ordered
}
