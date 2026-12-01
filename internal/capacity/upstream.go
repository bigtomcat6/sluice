package capacity

import "time"

type accountIdentity struct{ provider, digest string }

type upstreamGroup struct {
	total    int
	accounts map[accountIdentity]int
	// Once triggered, draining survives disable/re-enable until total reaches zero.
	draining bool
}

// switchHandoff is the queued request currently entitled to take an exclusive
// origin once it drains, and the account identity it replaces.
type switchHandoff struct {
	owner *waiter
	from  accountIdentity
}

// switchGate caches the oldest eligible switch waiter per origin for one grant
// pass and any direct admission that follows it. Failed trials do not change
// capacity. Keep the first handoff decision for each origin even if its owner
// cancels during the pass; the cancellation path grants again with a fresh gate.
type switchGate struct {
	engine   *Engine
	now      time.Time
	handoffs map[string]switchHandoff
	checked  map[string]bool
}

func (e *Engine) newSwitchGateLocked(now time.Time) *switchGate {
	if !e.upstream.AccountExclusive || len(e.waiters) == 0 {
		return nil
	}
	return &switchGate{engine: e, now: now}
}

func (g *switchGate) pendingSwitchLocked(origin string) (switchHandoff, bool) {
	if g.handoffs != nil {
		if handoff, ok := g.handoffs[origin]; ok {
			return handoff, true
		}
	}
	if g.checked != nil && g.checked[origin] {
		return switchHandoff{}, false
	}
	handoff, ok := g.engine.pendingSwitchLocked(origin, g.now)
	if !ok {
		if g.checked == nil {
			g.checked = make(map[string]bool)
		}
		g.checked[origin] = true
		return switchHandoff{}, false
	}
	if g.handoffs == nil {
		g.handoffs = make(map[string]switchHandoff)
	}
	g.handoffs[origin] = handoff
	return handoff, true
}

func (e *Engine) accountAdmissionAllowedLocked(w Want, now time.Time, granting *waiter, gate *switchGate) bool {
	origin := e.upstream.ProviderUpstreams[w.Provider]
	if w.Origin != "" && w.Origin != origin {
		return false
	}
	if !e.upstream.AccountExclusive || origin == "" {
		return true
	}
	if w.CredentialDigest == "" {
		return false
	}
	// A queued switch must receive the origin as soon as the active account
	// drains. Close admissions to that origin, but keep normal queue order:
	// requests already waiting before the handoff keep their ordinary rights,
	// and only the oldest eligible switch waiter may take the origin.
	var handoff switchHandoff
	var pending bool
	if gate != nil {
		handoff, pending = gate.pendingSwitchLocked(origin)
	} else {
		handoff, pending = e.pendingSwitchLocked(origin, now)
	}
	if pending {
		switch {
		case granting == nil:
			return false
		case granting.order < handoff.owner.order:
			// Queued before the handoff; ordinary admission rules still apply.
		case granting == handoff.owner:
			// The handoff never authorizes the account being replaced.
			if w.Provider == handoff.from.provider && w.CredentialDigest == handoff.from.digest {
				return false
			}
		default:
			return false
		}
	}
	group := e.groups[origin]
	if group == nil || group.total == 0 {
		return true
	}
	return !group.draining && len(group.accounts) == 1 && group.accounts[accountIdentity{w.Provider, w.CredentialDigest}] > 0
}

// activeAccountLocked returns the one account identity holding an exclusive
// origin. A draining or multi-identity group has no single account to replace.
func activeAccountLocked(group *upstreamGroup) (accountIdentity, bool) {
	if group == nil || group.draining || len(group.accounts) != 1 {
		return accountIdentity{}, false
	}
	for id, count := range group.accounts {
		if count > 0 && id.digest != "" {
			return id, true
		}
	}
	return accountIdentity{}, false
}

// pendingSwitchLocked finds the oldest queued request that must take origin
// once it drains. While the origin is active, the current account is the
// identity to replace. After it empties, the queued request keeps the identity
// in waiter.switchFrom so a new arrival of the old account cannot take the gap.
func (e *Engine) pendingSwitchLocked(origin string, now time.Time) (switchHandoff, bool) {
	if !e.upstream.AccountExclusive || origin == "" {
		return switchHandoff{}, false
	}
	handoff := switchHandoff{}
	active := false
	if group := e.groups[origin]; group != nil && group.total > 0 {
		if group.draining {
			return switchHandoff{}, false
		}
		var ok bool
		handoff.from, ok = activeAccountLocked(group)
		if !ok {
			return switchHandoff{}, false
		}
		active = true
	}
	for _, w := range e.waiters {
		if w.state != waitQueued || w.canceled() {
			continue
		}
		from := handoff.from
		if !active {
			var ok bool
			from, ok = w.switchFrom[origin]
			if !ok {
				continue
			}
		}
		if e.switchWaitLocked(w, origin, from, now) {
			handoff.owner = w
			handoff.from = from
			return handoff, true
		}
	}
	return switchHandoff{}, false
}

// switchWaitLocked reports that w is queued only behind from: it has an
// otherwise admissible alternate want for origin and no want that can use the
// account being replaced. Identity is checked before the hold observation so a
// request that cannot be a switch never pays for a global hold sort.
func (e *Engine) switchWaitLocked(w *waiter, origin string, from accountIdentity, now time.Time) bool {
	if w.state != waitQueued || w.canceled() || !now.Before(w.deadline) {
		return false
	}
	alternate := false
	for _, want := range w.wants {
		wantOrigin := e.upstream.ProviderUpstreams[want.Provider]
		if wantOrigin != origin || (want.Origin != "" && want.Origin != wantOrigin) {
			continue
		}
		if want.Provider == from.provider && want.CredentialDigest == from.digest {
			return false
		}
		if want.CredentialDigest != "" {
			alternate = true
		}
	}
	if !alternate {
		return false
	}
	live := e.inspectHoldsLocked(w.holder, now)
	for _, want := range w.wants {
		wantOrigin := e.upstream.ProviderUpstreams[want.Provider]
		if wantOrigin != origin || (want.Origin != "" && want.Origin != wantOrigin) {
			continue
		}
		if (want.Provider == from.provider && want.CredentialDigest == from.digest) || want.CredentialDigest == "" {
			continue
		}
		trial := e.inspectTrialLocked(e.targetScopesLocked(want), want, now, &live)
		if trial.concurrencyOK && trial.rateOK {
			return true
		}
	}
	return false
}

// noteSwitchWaitersLocked refreshes the pending-handoff markers of queued
// requests. A marker is needed only once an exclusive origin empties: the
// group and its active identity are gone, but the queue must still know which
// account the handoff belongs to.
func (e *Engine) noteSwitchWaitersLocked() {
	for _, w := range e.waiters {
		if w.state != waitQueued || !e.upstream.AccountExclusive || w.canceled() {
			w.switchFrom = nil
			continue
		}
		origins := make(map[string]struct{}, len(w.switchFrom))
		for origin := range w.switchFrom {
			origins[origin] = struct{}{}
		}
		for _, want := range w.wants {
			origin := e.upstream.ProviderUpstreams[want.Provider]
			if origin != "" && (want.Origin == "" || want.Origin == origin) {
				origins[origin] = struct{}{}
			}
		}
		next := make(map[string]accountIdentity, len(origins))
		for origin := range origins {
			from, ok := e.switchFromLocked(w, origin)
			if !ok {
				continue
			}
			alternate, active := w.switchCandidates(origin, from, e.upstream.ProviderUpstreams)
			if alternate && !active {
				next[origin] = from
			}
		}
		if len(next) == 0 {
			w.switchFrom = nil
		} else {
			w.switchFrom = next
		}
	}
}

// switchFromLocked returns the identity an origin's pending handoff replaces.
// An empty origin keeps the marker recorded while it was still active.
func (e *Engine) switchFromLocked(w *waiter, origin string) (accountIdentity, bool) {
	if group := e.groups[origin]; group != nil && group.total > 0 {
		if group.draining {
			return accountIdentity{}, false
		}
		return activeAccountLocked(group)
	}
	from, ok := w.switchFrom[origin]
	return from, ok
}

// switchCandidates classifies w's wants for origin relative to from. active
// means w can still use the account being replaced, so it is not a switch.
func (w *waiter) switchCandidates(origin string, from accountIdentity, upstreams map[string]string) (alternate, active bool) {
	for _, want := range w.wants {
		wantOrigin := upstreams[want.Provider]
		if wantOrigin != origin || (want.Origin != "" && want.Origin != wantOrigin) {
			continue
		}
		if want.Provider == from.provider && want.CredentialDigest == from.digest {
			active = true
			continue
		}
		if want.CredentialDigest != "" {
			alternate = true
		}
	}
	return alternate, active
}

func (e *Engine) registerAccountLocked(origin string, id accountIdentity) *upstreamGroup {
	if origin == "" {
		return nil
	}
	group := e.groups[origin]
	if group == nil {
		group = &upstreamGroup{accounts: map[accountIdentity]int{}}
		e.groups[origin] = group
	}
	group.total++
	group.accounts[id]++
	return group
}

func (e *Engine) releaseAccountLocked(t *Ticket) {
	group := t.group
	if group == nil {
		return
	}
	id := accountIdentity{t.provider, t.digest}
	group.total--
	if group.accounts[id] > 1 {
		group.accounts[id]--
	} else {
		delete(group.accounts, id)
	}
	if group.total == 0 && e.groups[t.origin] == group {
		delete(e.groups, t.origin)
	}
	t.group = nil
}

func (t *Ticket) authorizesLocked(provider, model, origin, digest string) bool {
	e := t.engine
	if t.finished || t.provider != provider || t.model != model || t.origin != origin || e.upstream.ProviderUpstreams[provider] != origin || t.digest != digest {
		return false
	}
	if e.upstream.AccountExclusive && origin != "" {
		return digest != "" && t.group != nil && !t.group.draining
	}
	return true
}

// Authorizes checks an already resolved snapshot, without changing the ticket.
func (t *Ticket) Authorizes(provider, model, origin, digest string) bool {
	if t == nil || t.engine == nil {
		return false
	}
	t.engine.mu.Lock()
	defer t.engine.mu.Unlock()
	return t.authorizesLocked(provider, model, origin, digest)
}

// AuthorizeSend linearizes the send permit with Publish's switch/drain transition.
// Dispatch accounting stays at Dispatched: a later local/health fence can still
// reject this permit without spending a rate reservation on an unsent attempt.
func (t *Ticket) AuthorizeSend(provider, model, origin, digest string) bool {
	if t == nil || t.engine == nil {
		return false
	}
	e := t.engine
	e.mu.Lock()
	defer e.mu.Unlock()
	if !t.authorizesLocked(provider, model, origin, digest) {
		return false
	}
	return true
}

// ActiveProvider is only an ordering hint among already frozen same-origin slots.
func (e *Engine) ActiveProvider(provider string) string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activeProviderLocked(provider)
}

func (e *Engine) activeProviderLocked(provider string) string {
	if !e.upstream.AccountExclusive {
		return ""
	}
	origin := e.upstream.ProviderUpstreams[provider]
	group := e.groups[origin]
	if origin == "" || group == nil || group.draining || len(group.accounts) != 1 {
		return ""
	}
	for id := range group.accounts {
		if id.digest != "" && e.upstream.ProviderUpstreams[id.provider] == origin {
			return id.provider
		}
	}
	return ""
}
