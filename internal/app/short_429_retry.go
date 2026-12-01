package app

import (
	"time"

	"sluice/internal/configured"
	"sluice/internal/health"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

// short429RetryMaxWait bounds the whole pre-resend wait of the one legacy short
// 429 retry. A longer hint or health cooldown is not shortened: the retry is
// simply not attempted and the prior real terminal stands.
const short429RetryMaxWait = 8 * time.Second

// short429Candidate is one durable short 429 kept until the frozen plan is
// exhausted. It holds no credential, body or network handle: only the attempt
// evidence the session revalidates plus the instant the resend may start.
type short429Candidate struct {
	attempt int64
	outcome store.AttemptOutcome
	failure upstream.Failure
	readyAt time.Time
}

// short429HealthDelay returns the wait that reaches both the reliable upstream
// hint and the current health gate. A stale identity, a recovery owner or an
// unexpected gate state makes the candidate ineligible rather than waited for:
// the retry never mutates health or capacity ahead of its ordinary send.
func (d *Dispatcher) short429HealthDelay(route configured.Route, key string, order uint64, hint time.Duration) (time.Duration, bool) {
	if d.health == nil {
		return hint, true
	}
	id, ok := d.allocationHealthIdentity(route, key)
	if !ok {
		return 0, false
	}
	switch gate := d.health.GateReadOnly(id, order); gate.State {
	case health.GateAllowed:
		return hint, true
	case health.GateCooling:
		if gate.RetryAt == nil {
			return 0, false
		}
		until := gate.RetryAt.Sub(d.now())
		if until < 0 {
			until = 0
		}
		if until > hint {
			return until, true
		}
		return hint, true
	default:
		return 0, false
	}
}

// earliestShort429Candidate picks the earliest eligible exact target in the
// frozen plan order. Evidence is keyed by the exact (provider, model) target,
// so the order itself is the preference and no wall-clock instant can reorder
// the frozen plan. A same-provider instance switch keeps both targets distinct.
func earliestShort429Candidate(order []configured.Upstream, evidence map[configured.Upstream]short429Candidate) (configured.Upstream, short429Candidate, bool) {
	for _, target := range order {
		if candidate, ok := evidence[target]; ok {
			return target, candidate, true
		}
	}
	return configured.Upstream{}, short429Candidate{}, false
}
