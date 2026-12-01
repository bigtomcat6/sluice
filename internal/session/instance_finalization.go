package session

import "sluice/internal/configured"

func pendingLegacyTargetAllowed(v *configured.View, p *PendingFinalization) bool {
	if p.target != nil {
		current, err := v.Graph().RouteInstance(p.endpoint, *p.final.EffectiveProvider, p.model)
		return p.target.valid && err == nil && configured.SameTarget(p.target.route, current)
	}
	_, err := v.Graph().RouteModel(p.endpoint, *p.final.EffectiveProvider, p.model)
	return err == nil
}
