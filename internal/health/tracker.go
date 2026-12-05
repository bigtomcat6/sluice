// Package health records bounded observations of actual dispatches. It never
// reads credentials, contacts a provider or changes routing selection.
package health

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"

	"sluice/internal/upstream"
)

type Options struct {
	Now      func() time.Time
	Capacity int
}
type Identity struct{ config, provider, model, digest, credential string }

func (Identity) String() string      { return "health.Identity{private}" }
func (id Identity) GoString() string { return id.String() }

// Result is one terminal observation. Status is factual only: fallback and
// penalty eligibility come from Failure, and recovery from verified business
// success evidence. Cancelled and Local terminals are neutral.
type Result struct {
	Status                int
	ErrorCode, RetryAfter string
	TTFTMS                *int64
	Failure               upstream.Failure
	Recovery              upstream.RecoveryEvidence
	BusinessSuccess       bool
	Cancelled, Local      bool
	// ClientDigest is Tracker.ClientDigest of the inbound User-Agent. It is an
	// opaque, tracker-local value: never the raw header, never projected, logged
	// or persisted. Empty means the caller established no client identity (a
	// direct tracker observation, not production dispatch), so it never
	// suppresses a failure. A blank User-Agent travels as one canonical wire
	// value and is hashed like any other identity.
	ClientDigest string
	// Ordinary400 marks one complete plain request-shaped 400. It is counted by
	// distinct inbound session within the recent window, and only three or more
	// distinct sessions cool the candidate. SessionDigest is the private
	// tracker-local digest of that session.
	Ordinary400   bool
	SessionDigest string
}
type Observation struct {
	Model       string  `json:"model"`
	State       string  `json:"state"`
	ObservedAt  *string `json:"observed_at"`
	RetryAt     *string `json:"retry_at"`
	Status      *int64  `json:"status"`
	ErrorCode   *string `json:"error_code"`
	WindowStart string  `json:"window_start"`
	Requests    int64   `json:"requests"`
	Errors      int64   `json:"errors"`
	TTFTMS      *int64  `json:"ttft_ms"`
}

// GateState is the private outcome of an explicit recovery reservation.
type GateState uint8

const (
	GateAllowed GateState = iota
	GateCooling
	GateBusy
	GateStale
	GateCapacity
)

type GateResult struct {
	State   GateState
	RetryAt *time.Time
}

type bucket struct{ minute, requests, errors, ttft, count int64 }

type terminalEvidence struct {
	at       time.Time
	sequence uint64
}

type classState struct {
	terminals        []terminalEvidence // At most the two most recent accepted terminals.
	until            time.Time
	recovery         bool
	fence            uint64
	recoveredThrough uint64
	// tier is the last applied dispatch-ordered rung, independent of the batch.
	tier int
	// lastPenaltySeq is the highest dispatch ordinal that applied the standard
	// cooldown, either immediately or by corroboration.
	lastPenaltySeq uint64
	// recoveryFence rules out older corroboration without replacing a newer
	// terminal observation (fence).
	recoveryFence uint64
	// Batched ordinary 400s share the Temporary ladder, but are cleared separately.
	ordinary400Until         time.Time
	ordinary400RecoveryFloor uint64 // Highest contributing dispatch ordinal.
	ordinary400Tier          int
}

// clientEvidence keeps the newest verified business success and the newest
// ambiguous 403 observed for one inbound client on one scope. Both carry the
// ticket sequence used as observation order, so a late-finishing older result
// can never override newer evidence. The digest is a private tracker-local
// value; no User-Agent text is retained.
type clientEvidence struct {
	digest       string
	successAt    time.Time
	successSeq   uint64
	rejectionAt  time.Time
	rejectionSeq uint64
	pendingAt    time.Time
	pendingSeq   uint64
}

type ordinary400Evidence struct {
	digest   string
	at       time.Time
	sequence uint64
}

// maxClientEvidence bounds the rolling client evidence on a scope. Two
// distinct successes are enough to prove another client is healthy, and the
// existing C60 threshold reads at most two retained rejection instants.
const maxClientEvidence = 4

// maxOrdinary400Sessions bounds the distinct sessions retained for batched
// ordinary-400 cooling. Three distinct sessions are enough to cool, and one
// extra slot keeps the boundary stable under eviction.
const maxOrdinary400Sessions = 4

type entry struct {
	id             Identity
	credential     bool
	identityOrder  uint64
	used           uint64
	observed       time.Time
	state          string
	status         *int64
	code           *string
	buckets        []bucket
	classes        map[upstream.FailureClass]*classState
	clients        []clientEvidence
	ordinary400    []ordinary400Evidence
	owner          uint64
	latestTerminal uint64
	// retired marks a slot whose credential generation has been superseded. It
	// stays allocated only to preserve an active owner's mutex until that
	// ticket exits; it is never claimable or projected as current health.
	retired bool
}

type providerFence struct {
	config        string
	latestOrder   uint64
	latestDigest  string
	invalidBefore uint64
}

type Tracker struct {
	mu               sync.Mutex
	secret           [32]byte
	now              func() time.Time
	lastObserved     time.Time
	capacity         int
	entries          map[string]*entry
	active           map[string]string
	providers        map[string]*providerFence
	sequence, used   uint64
	ownerSequence    uint64
	identitySequence uint64
	orderWatermark   uint64
}

type IdentityClaim struct {
	id         Identity
	entry      *entry
	credential *entry
	order      uint64
}

func (IdentityClaim) String() string     { return "health.IdentityClaim{private}" }
func (c IdentityClaim) GoString() string { return c.String() }

type Ticket struct {
	tracker    *Tracker
	entry      *entry
	credential *entry
	id         Identity
	claimOrder uint64
	sequence   uint64
	minute     int64
	owner      uint64
	ownCandidate,
	ownCredential,
	dispatched,
	done,
	released bool
}

// Corroboration is one candidate rejection retained at its own dispatch
// ordinal and configuration generation. Dispatch applies it only after a later
// success on a different endpoint proves the rejection was endpoint-specific.
// It is private, memory-only evidence; it never carries a raw credential.
type Corroboration struct {
	tracker       *Tracker
	id            Identity
	entry         *entry
	fence         *providerFence
	invalidBefore uint64
	sequence      uint64
	failure       upstream.Failure
	applied       bool
}

func (*Corroboration) String() string     { return "health.Corroboration{private}" }
func (c *Corroboration) GoString() string { return c.String() }

// Endpoint returns the opaque tracker-local identity digest of the rejected
// endpoint so callers can prove a later success belongs to a different one.
func (c *Corroboration) Endpoint() string {
	if c == nil {
		return ""
	}
	return c.id.digest
}

// Apply settles one retained candidate rejection once. It is a no-op when the
// immediate dispatch settlement already penalized this exact failure, a newer
// applied penalty or covering success superseded it, or the endpoint's
// configuration, credential generation or original entry lifetime changed. It
// never advances or extends a cooldown that the immediate logic already
// started.
func (c *Corroboration) Apply() bool {
	if c == nil || c.tracker == nil || c.sequence == 0 {
		return false
	}
	t := c.tracker
	t.mu.Lock()
	defer t.mu.Unlock()
	if c.applied {
		return false
	}
	c.applied = true
	pf := t.providers[c.id.provider]
	if pf == nil || pf != c.fence || pf.invalidBefore != c.invalidBefore ||
		pf.config != c.id.config || t.active[c.id.provider] != c.id.config {
		return false
	}
	// Bind to the exact entry lifetime: an evicted and recreated identity with
	// the same digest must not inherit this evidence.
	e := c.entry
	if e == nil || e.retired || t.entries[c.id.digest] != e || e.id.credential != c.id.credential {
		return false
	}
	class := e.classes[c.failure.Class]
	if class == nil {
		class = &classState{}
		e.classes[c.failure.Class] = class
	}
	// Order only against relevant applied penalties and covering recoveries.
	// A newer terminal observation that never penalized anything (for example a
	// out-of-window 404) does not disprove this older evidence.
	if c.sequence <= max(class.lastPenaltySeq, class.ordinary400RecoveryFloor) || c.sequence < class.recoveryFence {
		return false
	}
	steps := ladderSteps(c.failure.Class, c.failure.Penalty)
	if steps == nil {
		return false
	}
	now := t.clockLocked()
	class.tier = class.nextLadderTier(len(steps))
	class.recovery = true
	class.lastPenaltySeq = c.sequence
	// Keep the dispatch-ordered failure fence without replacing newer observations.
	class.fence = max(class.fence, c.sequence)
	if until := now.Add(steps[class.tier]); until.After(class.until) {
		class.until = until
	}
	return true
}

func NewTracker(o Options) *Tracker {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Capacity <= 0 || o.Capacity > 4096 {
		o.Capacity = 4096
	}
	t := &Tracker{now: o.Now, capacity: o.Capacity, entries: map[string]*entry{}, active: map[string]string{}, providers: map[string]*providerFence{}}
	if _, e := rand.Read(t.secret[:]); e != nil {
		panic("health random source unavailable")
	}
	return t
}

// clockLocked clamps an injected clock that steps backwards. Accepted terminal
// instants and projections therefore never move into the past.
func (t *Tracker) clockLocked() time.Time {
	now := t.now()
	if now.Before(t.lastObserved) {
		return t.lastObserved
	}
	t.lastObserved = now
	return now
}

func (t *Tracker) Identity(config, provider, model, key string) Identity {
	h := hmac.New(sha256.New, t.secret[:])
	h.Write([]byte("modelrouter/health-identity/v1\x00"))
	for _, s := range []string{config, provider, model, key} {
		h.Write([]byte(strconv.Itoa(len(s)) + ":" + s))
	}
	credential := hmac.New(sha256.New, t.secret[:])
	credential.Write([]byte("modelrouter/health-credential/v1\x00"))
	for _, s := range []string{config, provider, key} {
		credential.Write([]byte(strconv.Itoa(len(s)) + ":" + s))
	}
	return Identity{config, provider, model, hex.EncodeToString(h.Sum(nil)), hex.EncodeToString(credential.Sum(nil))}
}

// ClientDigest maps the outbound transport's canonical inbound User-Agent to a
// private 128-bit digest. Comparisons stay inside this tracker: the raw value
// is never stored, projected, logged or persisted. A missing or invalid inbound
// value travels as the transport's canonical blank, so the blank is one
// ordinary identity rather than a disabled exception.
func (t *Tracker) ClientDigest(userAgent string) string {
	h := hmac.New(sha256.New, t.secret[:])
	h.Write([]byte("modelrouter/health-client/v1\x00"))
	h.Write([]byte(userAgent))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// SessionDigest maps one admitted session identity to a private tracker-local
// digest used only for batched ordinary-400 evidence. The raw session value
// never leaves this tracker.
func (t *Tracker) SessionDigest(session string) string {
	h := hmac.New(sha256.New, t.secret[:])
	h.Write([]byte("modelrouter/health-session/v1\x00"))
	h.Write([]byte(session))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// ClientObservation is an ungated strict send's evidence token, bound to the
// credential generation and observation order at dispatch (not completion).
type ClientObservation struct {
	tracker                 *Tracker
	id                      Identity
	fence                   *providerFence
	invalidBefore, sequence uint64
	digest                  string
}

func (*ClientObservation) String() string     { return "health.ClientObservation{private}" }
func (o *ClientObservation) GoString() string { return o.String() }

func (t *Tracker) BeginClientObservation(id Identity, digest string) *ClientObservation {
	t.mu.Lock()
	defer t.mu.Unlock()
	pf := t.providers[id.provider]
	if id.provider == "" || digest == "" || !clientObservationCurrent(pf, id) {
		return nil
	}
	t.sequence++
	return &ClientObservation{tracker: t, id: id, fence: pf, invalidBefore: pf.invalidBefore, sequence: t.sequence, digest: digest}
}

func clientObservationCurrent(pf *providerFence, id Identity) bool {
	return pf != nil && pf.config == id.config && (pf.latestDigest == "" || pf.latestDigest == id.credential)
}

// Finish records only verified success or client-level rejection evidence. It
// never claims, gates, counts an attempt, evicts health or changes a penalty.
func (o *ClientObservation) Finish(r Result) {
	if o == nil || r.Cancelled || r.Local || (!r.BusinessSuccess && !ambiguousClient403(r, r.Failure)) {
		return
	}
	t, id := o.tracker, o.id
	t.mu.Lock()
	defer t.mu.Unlock()
	pf := t.providers[id.provider]
	if pf != o.fence || pf.invalidBefore != o.invalidBefore || !clientObservationCurrent(pf, id) {
		return
	}
	missing := 0
	for _, slot := range []string{id.digest, id.credential} {
		if t.entries[slot] == nil && !t.retiredOwnedLocked(slot) {
			missing++
		}
	}
	if len(t.entries)+missing > t.capacity {
		return
	}
	now := t.clockLocked()
	for _, slot := range []string{id.digest, id.credential} {
		e := t.entries[slot]
		if e == nil {
			if t.retiredOwnedLocked(slot) {
				continue
			}
			e = &entry{id: id, state: "unknown", classes: map[upstream.FailureClass]*classState{}}
			if slot == id.credential {
				e.credential = true
			}
			t.entries[slot] = e
		}
		if e.retired {
			continue
		}
		t.used++
		e.used = t.used
		if r.BusinessSuccess {
			recordClientSuccess(e, now, o.sequence, o.digest)
		} else {
			noteClientRejection(e, now, o.sequence, o.digest, false)
		}
	}
}

func (t *Tracker) ReplaceProviders(active map[string]string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	next := make(map[string]string, len(active))
	for p, c := range active {
		next[p] = c
	}
	// Fences cover exactly the current configured providers. A removed provider
	// has no historical tombstone: a later re-add gets a fresh cutoff from the
	// identity sequence, so pre-delete reads can never become current again.
	watermark := max(t.identitySequence, t.orderWatermark)
	for p := range t.active {
		if _, ok := next[p]; !ok {
			delete(t.providers, p)
		}
	}
	for p, config := range next {
		pf := t.providers[p]
		if pf != nil && pf.config == config {
			continue
		}
		t.providers[p] = &providerFence{config: config, invalidBefore: watermark}
	}
	t.active = next
	for key, e := range t.entries {
		if t.active[e.id.provider] != e.id.config {
			delete(t.entries, key)
		}
	}
}

func (t *Tracker) providerFenceLocked(provider string) *providerFence {
	pf := t.providers[provider]
	if pf == nil {
		pf = &providerFence{}
		t.providers[provider] = pf
	}
	return pf
}

// NextIdentityObservation is captured before credential I/O, so an older read
// finishing late cannot replace the identity observed by a newer read.
func (t *Tracker) NextIdentityObservation() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.identitySequence++
	return t.identitySequence
}

func (t *Tracker) ObserveIdentity(id Identity) {
	t.ObserveIdentityAt(id, t.NextIdentityObservation())
}

// ObserveIdentityAt creates or confirms the bounded candidate and credential
// slots for one captured credential observation. Capacity failure is undefined
// for passive observation and returns nil, leaving the caller single-send.
func (t *Tracker) ObserveIdentityAt(id Identity, order uint64) *IdentityClaim {
	t.mu.Lock()
	defer t.mu.Unlock()
	claim, state := t.claimLocked(id, order)
	if state != GateAllowed {
		return nil
	}
	return claim
}

// retireEntry clears every projected fact of a superseded credential
// generation while its slot mutex stays allocated for the live owner.
func retireEntry(e *entry) {
	e.retired = true
	e.observed = time.Time{}
	e.state = "unknown"
	e.status, e.code = nil, nil
	e.buckets = nil
	e.classes = map[upstream.FailureClass]*classState{}
	e.clients = nil
	e.ordinary400 = nil
}

// dropRetiredEntry reclaims a retired slot once no ticket owns its mutex. The
// digest and credential slots of one claim are distinct entries, so only the
// matching key is removed.
func (t *Tracker) dropRetiredEntry(e *entry) {
	if e == nil || !e.retired || e.owner != 0 {
		return
	}
	key := e.id.digest
	if e.credential {
		key = e.id.credential
	}
	if t.entries[key] == e {
		delete(t.entries, key)
	}
}

func (t *Tracker) retiredOwnedLocked(key string) bool {
	e := t.entries[key]
	return e != nil && e.retired && e.owner != 0
}

func (t *Tracker) claimLocked(id Identity, order uint64) (*IdentityClaim, GateState) {
	if order == 0 || id.provider == "" || t.active[id.provider] != id.config {
		return nil, GateStale
	}
	t.orderWatermark = max(t.orderWatermark, order)
	pf := t.providerFenceLocked(id.provider)
	if order <= pf.invalidBefore {
		return nil, GateStale
	}
	if pf.config == id.config && pf.latestDigest != "" && order < pf.latestOrder && pf.latestDigest != id.credential {
		return nil, GateStale
	}
	if pf.config != id.config {
		pf.config, pf.latestOrder, pf.latestDigest = id.config, 0, ""
	}
	// A newer actual credential retires older health for the same provider
	// configuration. The captured order fence prevents a late read from
	// recreating the retired identity, including A→B→A. Same-key concurrency
	// stays valid because only an actual digest change advances the cutoff.
	if pf.latestDigest != id.credential && order > pf.latestOrder {
		for key, e := range t.entries {
			if e.id.provider != id.provider || e.id.config != id.config || e.id.credential == id.credential {
				continue
			}
			// An active recovery owner keeps its slot mutex until its ticket
			// exits, but the slot is retired: it cannot be claimed again,
			// projected as current health, or accept a late terminal.
			if e.owner == 0 {
				delete(t.entries, key)
				continue
			}
			retireEntry(e)
		}
		// The first ordinary observation may discard strictly observed slots
		// for other values, but does not supersede matching in-flight evidence.
		if cutoff := order - 1; pf.latestDigest != "" && cutoff > pf.invalidBefore {
			pf.invalidBefore = cutoff
		}
	}
	// Record the observed identity before slot allocation. A capacity or gate
	// failure is still a real observation: an older read must not regain
	// approval merely because this newer one could not be materialized.
	if order > pf.latestOrder {
		pf.latestOrder, pf.latestDigest = order, id.credential
	}
	// The newest generation is real, but a retired slot that another ticket
	// still owns must not be reused. Fail closed rather than resurrect its
	// classes, recovery markers or observations.
	if t.retiredOwnedLocked(id.digest) || t.retiredOwnedLocked(id.credential) {
		return nil, GateBusy
	}
	if !t.ensureClaimEntriesLocked(id) {
		return nil, GateCapacity
	}
	candidate, credential := t.entries[id.digest], t.entries[id.credential]
	t.used++
	candidate.used = t.used
	credential.used = t.used
	candidate.identityOrder = max(candidate.identityOrder, order)
	return &IdentityClaim{id: id, entry: candidate, credential: credential, order: order}, GateAllowed
}

// ensureClaimEntriesLocked reserves both slots atomically. Eviction is
// recomputed after each removal because an unowned entry needed by this claim
// may itself be the oldest eviction candidate.
func (t *Tracker) ensureClaimEntriesLocked(id Identity) bool {
	// A retired slot is only a mutex holder for its live ticket. Without an
	// owner it is reclaimed here rather than reused for the new generation.
	t.dropRetiredEntry(t.entries[id.digest])
	t.dropRetiredEntry(t.entries[id.credential])
	for {
		missing := 0
		if t.entries[id.digest] == nil {
			missing++
		}
		if t.entries[id.credential] == nil {
			missing++
		}
		if len(t.entries)+missing <= t.capacity {
			break
		}
		if !t.evictLocked() {
			return false
		}
	}
	if t.entries[id.digest] == nil {
		t.entries[id.digest] = &entry{id: id, state: "unknown", classes: map[upstream.FailureClass]*classState{}}
	}
	if t.entries[id.credential] == nil {
		t.entries[id.credential] = &entry{id: id, credential: true, state: "unknown", classes: map[upstream.FailureClass]*classState{}}
	}
	return true
}

func (t *Tracker) evictLocked() bool {
	var oldest *entry
	var key string
	for k, e := range t.entries {
		if e.owner != 0 {
			continue
		}
		// Retired slots carry no health; reclaim them before live state.
		if e.retired {
			delete(t.entries, k)
			return true
		}
		if oldest == nil || e.used < oldest.used {
			oldest, key = e, k
		}
	}
	if oldest == nil {
		return false
	}
	delete(t.entries, key)
	return true
}

func (t *Tracker) claimValidLocked(claim *IdentityClaim) bool {
	if claim == nil || claim.entry == nil || claim.credential == nil || claim.id.provider == "" {
		return false
	}
	if claim.entry.retired || claim.credential.retired {
		return false
	}
	if claim.order == 0 || t.active[claim.id.provider] != claim.id.config {
		return false
	}
	if t.entries[claim.id.digest] != claim.entry || t.entries[claim.id.credential] != claim.credential {
		return false
	}
	pf := t.providers[claim.id.provider]
	if pf == nil || pf.config != claim.id.config || claim.order <= pf.invalidBefore {
		return false
	}
	if pf.latestDigest != "" && claim.order < pf.latestOrder && pf.latestDigest != claim.id.credential {
		return false
	}
	return true
}

func (t *Tracker) Begin(id Identity) *Ticket {
	return t.BeginObserved(t.ObserveIdentityAt(id, t.NextIdentityObservation()))
}

// BeginObserved records one passive dispatched observation. It never applies a
// recovery gate; capacity exhaustion returns nil and the caller still sends.
func (t *Tracker) BeginObserved(claim *IdentityClaim) *Ticket {
	if claim == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.claimValidLocked(claim) {
		return nil
	}
	ticket := t.newTicketLocked(claim)
	ticket.dispatched = true
	t.used++
	claim.entry.used = t.used
	t.prune(claim.entry, ticket.minute)
	minuteBucket(claim.entry, ticket.minute).requests++
	return ticket
}

func (t *Tracker) newTicketLocked(claim *IdentityClaim) *Ticket {
	t.sequence++
	return &Ticket{
		tracker:    t,
		entry:      claim.entry,
		credential: claim.credential,
		id:         claim.id,
		claimOrder: claim.order,
		sequence:   t.sequence,
		minute:     t.clockLocked().Unix() / 60,
	}
}

// Reserve atomically validates the captured identity, checks both scope gates
// and takes only the recovery owners this attempt needs. It counts no request
// until MarkDispatched confirms an actual send.
func (t *Tracker) Reserve(id Identity, order uint64) (*Ticket, GateResult) {
	t.mu.Lock()
	defer t.mu.Unlock()
	claim, state := t.claimLocked(id, order)
	if state != GateAllowed {
		return nil, GateResult{State: state}
	}
	if claim.entry.owner != 0 || claim.credential.owner != 0 {
		return nil, GateResult{State: GateBusy}
	}
	now := t.clockLocked()
	if until, cooling := activeUntil(now, claim.entry, claim.credential); cooling {
		return nil, GateResult{State: GateCooling, RetryAt: &until}
	}
	ticket := t.newTicketLocked(claim)
	if hasRecovery(claim.entry) || hasRecovery(claim.credential) {
		t.ownerSequence++
		ticket.owner = t.ownerSequence
	}
	if hasRecovery(claim.entry) {
		claim.entry.owner = ticket.owner
		ticket.ownCandidate = true
	}
	if hasRecovery(claim.credential) {
		claim.credential.owner = ticket.owner
		ticket.ownCredential = true
	}
	return ticket, GateResult{State: GateAllowed}
}

// GateReadOnly is a pre-selection health filter for a captured identity. It
// applies the same identity/order/fence eligibility as Reserve and checks the
// owners and cooling of whichever candidate and credential scopes already
// exist. Missing scopes are not stale: Reserve may legally create them, so the
// final capacity, eviction and owner competition stay with Reserve. It never
// creates or evicts a scope, advances the LRU or clock, prunes windows or
// claims an owner. GateAllowed is not a send grant.
func (t *Tracker) GateReadOnly(id Identity, order uint64) GateResult {
	t.mu.Lock()
	defer t.mu.Unlock()
	if order == 0 || id.provider == "" || t.active[id.provider] != id.config {
		return GateResult{State: GateStale}
	}
	if fence := t.providers[id.provider]; fence != nil {
		if order <= fence.invalidBefore {
			return GateResult{State: GateStale}
		}
		// Same captured-order rule as claimLocked: only an order that precedes
		// a different credential generation is stale. Another model of the
		// same credential may still arrive, and a newer credential legitimately
		// replaces the generation Reserve will retire.
		if fence.config == id.config && fence.latestDigest != "" && order < fence.latestOrder && fence.latestDigest != id.credential {
			return GateResult{State: GateStale}
		}
	}
	candidate := t.entries[id.digest]
	credential := t.entries[id.credential]
	if candidate != nil && candidate.retired {
		if candidate.owner != 0 {
			return GateResult{State: GateBusy}
		}
		candidate = nil
	}
	if credential != nil && credential.retired {
		if credential.owner != 0 {
			return GateResult{State: GateBusy}
		}
		credential = nil
	}
	if candidate != nil && candidate.owner != 0 || credential != nil && credential.owner != 0 {
		return GateResult{State: GateBusy}
	}
	now := t.now()
	if now.Before(t.lastObserved) {
		now = t.lastObserved
	}
	if until, cooling := activeUntil(now, candidate, credential); cooling {
		return GateResult{State: GateCooling, RetryAt: &until}
	}
	return GateResult{State: GateAllowed}
}

// MarkDispatched reports whether this ticket still names the current generation
// and this is its first actual send. Only then does it count candidate requests.
func (ticket *Ticket) MarkDispatched() bool {
	if ticket == nil || ticket.tracker == nil {
		return false
	}
	t := ticket.tracker
	t.mu.Lock()
	defer t.mu.Unlock()
	if ticket.done || ticket.released || ticket.dispatched {
		return false
	}
	if !t.claimValidLocked(&IdentityClaim{id: ticket.id, entry: ticket.entry, credential: ticket.credential, order: ticket.claimOrder}) {
		return false
	}
	ticket.dispatched = true
	ticket.minute = t.clockLocked().Unix() / 60
	t.used++
	ticket.entry.used = t.used
	t.prune(ticket.entry, ticket.minute)
	minuteBucket(ticket.entry, ticket.minute).requests++
	return true
}

// Progress releases this ticket's own recovery owners after the first semantic
// output. It never advances a terminal sequence.
func (ticket *Ticket) Progress() {
	if ticket == nil || ticket.tracker == nil {
		return
	}
	t := ticket.tracker
	t.mu.Lock()
	defer t.mu.Unlock()
	if ticket.done {
		return
	}
	ticket.releaseOwnersLocked()
}

// Release is the idempotent resource-only exit. It never applies a terminal,
// counts a request or releases another ticket's owner.
func (ticket *Ticket) Release() {
	if ticket == nil || ticket.tracker == nil {
		return
	}
	t := ticket.tracker
	t.mu.Lock()
	defer t.mu.Unlock()
	ticket.releaseOwnersLocked()
	ticket.released = true
}

func (ticket *Ticket) releaseOwnersLocked() {
	if ticket.ownCandidate && ticket.entry != nil && ticket.entry.owner == ticket.owner {
		ticket.entry.owner = 0
	}
	if ticket.ownCredential && ticket.credential != nil && ticket.credential.owner == ticket.owner {
		ticket.credential.owner = 0
	}
	ticket.ownCandidate, ticket.ownCredential = false, false
	// The slot mutex existed only for this ticket. Once it exits, a retired
	// generation is reclaimed instead of remaining claimable or visible.
	if ticket.entry != nil && ticket.entry.owner == 0 {
		ticket.tracker.dropRetiredEntry(ticket.entry)
	}
	if ticket.credential != nil && ticket.credential.owner == 0 {
		ticket.tracker.dropRetiredEntry(ticket.credential)
	}
}

// Endpoint returns the opaque tracker-local identity digest this dispatch
// targeted, for comparing a later success against retained evidence.
func (ticket *Ticket) Endpoint() string {
	if ticket == nil {
		return ""
	}
	return ticket.id.digest
}

// Finish applies this dispatch's terminal once. It returns retained candidate
// rejection evidence only for a real ordinary 400/404/5xx that a later success
// on a different endpoint could corroborate.
func (ticket *Ticket) Finish(r Result) *Corroboration {
	if ticket == nil || ticket.tracker == nil {
		return nil
	}
	t := ticket.tracker
	t.mu.Lock()
	defer t.mu.Unlock()
	if ticket.done {
		return nil
	}
	ticket.done = true
	ticket.releaseOwnersLocked()
	claim := &IdentityClaim{id: ticket.id, entry: ticket.entry, credential: ticket.credential, order: ticket.claimOrder}
	if !t.claimValidLocked(claim) {
		return nil
	}
	now := t.clockLocked()
	if ticket.dispatched {
		t.prune(ticket.entry, now.Unix()/60)
		if ticket.minute >= now.Unix()/60-14 && ticket.minute <= now.Unix()/60 {
			b := minuteBucket(ticket.entry, ticket.minute)
			if statsError(r) {
				b.errors++
			}
			if r.TTFTMS != nil && *r.TTFTMS >= 0 {
				b.ttft += *r.TTFTMS
				b.count++
			}
		}
	}
	if r.Cancelled || r.Local {
		return nil
	}
	if r.BusinessSuccess {
		// Success evidence belongs to the exact service and credential, so a
		// 403 on another model of the same credential still sees it. This
		// client's own older ambiguous rejection is recovered and cleared;
		// another client's genuine rejection is untouched, because this
		// success says nothing about whether that caller is still refused.
		recordClientSuccess(ticket.entry, now, ticket.sequence, r.ClientDigest)
		recordClientSuccess(ticket.credential, now, ticket.sequence, r.ClientDigest)
	}
	if r.BusinessSuccess && (r.Recovery.Candidate != 0 || r.Recovery.Credential != 0) {
		applyRecovery(ticket.entry, r.Recovery.Candidate, ticket.sequence)
		applyRecovery(ticket.credential, r.Recovery.Credential, ticket.sequence)
		t.updateFactsLocked(ticket.entry, ticket.sequence, now, r, "healthy")
		return nil
	}
	penalized := false
	if r.Ordinary400 && r.Failure.Class != upstream.FailureNone && r.Failure.Penalty != upstream.PenaltyNone && r.Failure.Scope != upstream.ScopeNone {
		// A plain 400 is candidate-scoped batch evidence, never a per-client
		// suppression: only three distinct sessions inside the window cool it.
		if noteOrdinary400(ticket.entry, now, r.SessionDigest, ticket.sequence) {
			penalized = applyOrdinary400Penalty(ticket.entry, now)
		}
	} else if r.Failure.Class != upstream.FailureNone && r.Failure.Penalty != upstream.PenaltyNone && r.Failure.Scope != upstream.ScopeNone {
		var target *entry
		switch r.Failure.Scope {
		case upstream.ScopeCredential:
			target = ticket.credential
		default:
			target = ticket.entry
		}
		// A generic 403 from one client while another client keeps verified
		// success on the same service and credential is not shared-service
		// evidence. It still updates the requester's status/state below and
		// still falls over, but it must not start the cooldown that would fail
		// unaffected clients.
		//
		// Recording the rejection also invalidates this same client's older
		// success, so two clients that each fail once cannot keep hiding behind
		// one another's stale success. Genuine suppressed rejections stay as
		// bounded pending evidence; as soon as no healthy peer remains they join
		// the current rejection under the existing two-terminal threshold. A
		// newer verified success clears that pending evidence, so a recovered or
		// disproven episode is never backfilled.
		if r.ClientDigest != "" && ambiguousClient403(r, r.Failure) {
			scoped := otherClientSuccess(ticket.entry, now, r.ClientDigest) ||
				otherClientSuccess(ticket.credential, now, r.ClientDigest)
			recorded := noteClientRejection(target, now, ticket.sequence, r.ClientDigest, scoped)
			// Only the candidate counts ambiguous 403s; the credential slot
			// tracks client order but never needs to retain pending penalties.
			noteClientRejection(ticket.credential, now, ticket.sequence, r.ClientDigest, false)
			if recorded && !scoped {
				penalized = applyFailure(target, ticket.sequence, now, r, true)
			}
		} else {
			penalized = applyFailure(target, ticket.sequence, now, r, false)
		}
	}
	state := "unknown"
	if r.Status == http.StatusUnauthorized || r.Status == http.StatusForbidden {
		state = "auth_error"
	}
	t.updateFactsLocked(ticket.entry, ticket.sequence, now, r, state)
	if penalized || !ticket.dispatched || !corroboratable(r) {
		return nil
	}
	pf := t.providers[ticket.id.provider]
	invalidBefore := uint64(0)
	if pf != nil {
		invalidBefore = pf.invalidBefore
	}
	return &Corroboration{
		tracker:       t,
		id:            ticket.id,
		entry:         ticket.entry,
		fence:         pf,
		invalidBefore: invalidBefore,
		sequence:      ticket.sequence,
		failure:       r.Failure,
	}
}

// corroboratable reports the candidate rejection statuses that a later success
// on a different endpoint may corroborate. Only a real ordinary 400, 404 or 5xx
// qualifies; provisional stream faults, HTTP 200 envelopes and local exits do
// not. A 404 keeps its finite classified class (for example a model-not-found
// model failure) instead of being reclassified as an unknown 404.
func corroboratable(r Result) bool {
	if r.Cancelled || r.Local || r.BusinessSuccess || r.Failure.Scope != upstream.ScopeCandidate {
		return false
	}
	switch r.Failure.Class {
	case upstream.FailureTemporary:
		return r.Status == http.StatusBadRequest || r.Status == http.StatusRequestTimeout ||
			r.Status >= 500 && r.Status <= 599
	case upstream.FailureUnknown404, upstream.FailureModel, upstream.FailureCapability:
		return r.Status == http.StatusNotFound
	}
	return false
}

func (t *Tracker) updateFactsLocked(e *entry, sequence uint64, now time.Time, r Result, state string) {
	if e == nil || sequence < e.latestTerminal {
		return
	}
	e.latestTerminal = sequence
	e.observed = now
	e.state = state
	e.status, e.code = nil, nil
	if r.Status >= 100 && r.Status <= 599 {
		n := int64(r.Status)
		e.status = &n
	}
	if safeCode.MatchString(r.ErrorCode) {
		s := r.ErrorCode
		e.code = &s
	}
}

func statsError(r Result) bool {
	if r.Cancelled || r.Local || r.BusinessSuccess {
		return false
	}
	return r.Failure.Class != upstream.FailureNone || r.Status >= 400 && r.Status <= 599 || r.ErrorCode != ""
}

func minuteBucket(e *entry, minute int64) *bucket {
	for i := range e.buckets {
		if e.buckets[i].minute == minute {
			return &e.buckets[i]
		}
	}
	e.buckets = append(e.buckets, bucket{minute: minute})
	return &e.buckets[len(e.buckets)-1]
}

func (t *Tracker) prune(e *entry, now int64) {
	out := e.buckets[:0]
	for _, b := range e.buckets {
		if b.minute >= now-14 && b.minute <= now {
			out = append(out, b)
		}
	}
	e.buckets = out
}

var safeCode = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

func (t *Tracker) State(id Identity) Observation {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clockLocked()
	out := Observation{Model: id.model, State: "unknown", WindowStart: now.UTC().Truncate(time.Minute).Add(-14 * time.Minute).Format(time.RFC3339Nano)}
	if t.active[id.provider] != id.config {
		return out
	}
	e := t.entries[id.digest]
	if e != nil && e.retired {
		return out
	}
	return t.observationLocked(e, t.entries[id.credential], id.model, now)
}

// CoolingReadOnly observes the last locally known identity without resolving a
// credential, changing the LRU, advancing the clock or pruning any state.
func (t *Tracker) CoolingReadOnly(config, provider, model string) *time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active[provider] != config {
		return nil
	}
	now := t.now()
	if now.Before(t.lastObserved) {
		now = t.lastObserved
	}
	fence := t.providers[provider]
	if fence == nil || fence.config != config {
		return nil
	}
	credential := t.entries[fence.latestDigest]
	if credential != nil && credential.retired {
		credential = nil
	}
	var candidate *entry
	for _, e := range t.entries {
		if e.credential || e.retired || e.id.config != config || e.id.provider != provider || e.id.model != model || e.id.credential != fence.latestDigest {
			continue
		}
		candidate = e
		break
	}
	if until, cooling := activeUntil(now, candidate, credential); cooling {
		return &until
	}
	return nil
}

func (t *Tracker) observationLocked(e, credential *entry, model string, now time.Time) Observation {
	out := Observation{Model: model, State: "unknown", WindowStart: now.UTC().Truncate(time.Minute).Add(-14 * time.Minute).Format(time.RFC3339Nano)}
	if e == nil {
		return out
	}
	t.used++
	e.used = t.used
	t.prune(e, now.Unix()/60)
	out.Status, out.ErrorCode = e.status, e.code
	if !e.observed.IsZero() {
		s := e.observed.UTC().Format(time.RFC3339Nano)
		out.ObservedAt = &s
	}
	if until, cooling := activeUntil(now, e, credential); cooling {
		out.State = "cooling"
		s := until.UTC().Format(time.RFC3339Nano)
		out.RetryAt = &s
	} else if hasRecovery(e) || hasRecovery(credential) {
		out.State = "unknown"
	} else if !e.observed.IsZero() && !now.Before(e.observed) && now.Sub(e.observed) < 15*time.Minute {
		out.State = e.state
	}
	var total, count int64
	for _, b := range e.buckets {
		out.Requests += b.requests
		out.Errors += b.errors
		total += b.ttft
		count += b.count
	}
	if count > 0 {
		n := total / count
		out.TTFTMS = &n
	}
	return out
}

func (t *Tracker) ByProvider(config, provider string) []Observation {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := []Observation{}
	if t.active[provider] != config {
		return out
	}
	now := t.clockLocked()
	for _, e := range t.entries {
		if e.credential || e.id.provider != provider || e.id.config != config {
			continue
		}
		if len(e.buckets) > 0 || !e.observed.IsZero() {
			out = append(out, t.observationLocked(e, t.entries[e.id.credential], e.id.model, now))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}

func (t *Tracker) ForgetProvider(provider string) {
	t.ForgetProviderAt(provider, t.NextIdentityObservation())
}

// ForgetProviderAt uses the order captured before credential I/O, just like a
// successful identity observation. A late failure cannot revoke newer health.
func (t *Tracker) ForgetProviderAt(provider string, order uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.active[provider]; !ok || order == 0 {
		return
	}
	pf := t.providerFenceLocked(provider)
	if order <= pf.invalidBefore || order < pf.latestOrder {
		return
	}
	pf.invalidBefore = order
	for key, e := range t.entries {
		if e.id.provider == provider {
			delete(t.entries, key)
		}
	}
}
