package app

import (
	"sluice/internal/configured"
	"sluice/internal/session"
	"sluice/internal/upstream"
)

// learnUnknownFieldFromSend feeds one complete, uncommitted, exact 400/422
// unknown-field rejection into the memory-only per-target evidence. Only a field
// this exact sent body actually carried at the proved location is admitted, and
// only the finite field/location signal crosses this boundary: never a value,
// message, location string, echo or raw error text. The request's own
// eligibility snapshot pins the target incarnation it observed, so a late
// completion can never teach a changed or recreated target.
// It reports whether the evidence was admitted, which makes this complete
// 400/422 rejection an explicit unknown-field refusal rather than a
// fallback-eligible failure for the request that observed it.
func (d *Dispatcher) learnUnknownFieldFromSend(route configured.Route, signal upstream.UnknownFieldSignal, sent []byte, snapshot *session.LearnedTargetEvidence) bool {
	if d == nil || d.router == nil || signal.IsZero() || len(sent) == 0 {
		return false
	}
	return d.router.LearnUnknownField(route, signal, sent, snapshot)
}
