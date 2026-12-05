package session

import (
	"sync"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// maxLearnedTargets bounds the memory-only learned rejection set. When full the
// oldest target is forgotten; a forgotten target simply fails once more before
// it is learned again, which the settled policy already accepts.
const maxLearnedTargets = 1024

// maxLearnedIncarnations bounds the per-target incarnation ledger. Evicting an
// old entry only prevents a late completion from teaching that target; it never
// makes stale evidence current.
const maxLearnedIncarnations = 4096

// learnedTargetKey scopes one learned rejection to the exact upstream identity
// it was observed on: provider, canonical full address, wire model and the
// writing form (protocol plus configured thinking style). A public alias, model
// mapping or different endpoint never shares the evidence.
type learnedTargetKey struct {
	provider string
	baseURL  string
	wire     string
	protocol protocol.ID
	style    string
}

// learnedTargetEvidence holds the finite allowlisted fields one exact target
// rejected, separated by the finite wire location class that proved each one.
// It carries no values, messages, paths or request bytes.
type learnedTargetEvidence struct {
	top       upstream.UnknownFieldSet
	assistant upstream.UnknownFieldSet
	// removePromptCacheKey records that the exact target rejected this one
	// removable field at the request top level, so future requests omit it.
	removePromptCacheKey bool
}

func (e learnedTargetEvidence) empty() bool {
	return e.top.IsZero() && e.assistant.IsZero() && !e.removePromptCacheKey
}

// learnedEvidence is the process-local, bounded, thread-safe learned set. It is
// deliberately never written to the store or a snapshot. incarnation assigns one
// monotonic generation per currently configured target identity; evidence never
// crosses a generation, so a completion that finishes after the target changed
// or disappeared cannot teach the new one.
type learnedEvidence struct {
	mu              sync.Mutex
	byKey           map[learnedTargetKey]learnedTargetEvidence
	order           []learnedTargetKey
	incarnation     map[learnedTargetKey]uint64
	incarnationAt   []learnedTargetKey
	nextIncarnation uint64
	seeded          bool
}

// learnedKeyFor resolves the exact identity of one frozen target. An
// uncanonicalizable address, an unknown protocol spelling, or a missing
// provider/wire model has no key: such a target never learns and never applies
// evidence.
func learnedKeyFor(route configured.Route) (learnedTargetKey, bool) {
	return learnedKeyForParts(route.ProviderID, route.BaseURL, route.UpstreamModel, route.API, route.ThinkingStyle)
}

func learnedKeyForParts(provider, baseURL, wire, api, style string) (learnedTargetKey, bool) {
	if provider == "" || wire == "" {
		return learnedTargetKey{}, false
	}
	id, ok := selectedRouteProtocol(configured.Route{API: api})
	if !ok {
		return learnedTargetKey{}, false
	}
	base, err := configured.CanonicalBaseURL(baseURL)
	if err != nil {
		base, err = configured.CanonicalModelBaseURL(baseURL)
	}
	if err != nil {
		return learnedTargetKey{}, false
	}
	return learnedTargetKey{provider: provider, baseURL: base, wire: wire, protocol: id, style: style}, true
}

// selectedRouteProtocol matches the assembly-time protocol resolution: an
// empty API is the legacy Chat spelling.
func selectedRouteProtocol(route configured.Route) (protocol.ID, bool) {
	if route.API == "" {
		return protocol.OpenAIChat, true
	}
	return configured.ProtocolForAPI(route.API)
}

// seedLocked assigns one incarnation to every currently configured target and
// retires evidence for anything that changed or disappeared. An unchanged
// target keeps its incarnation across an unrelated publication, so a completion
// that started before that publication still teaches it. A removed identity
// gets a new incarnation only if configured again.
func (e *learnedEvidence) seedLocked(view *configured.View) {
	present := configuredTargetKeys(view)
	e.seeded = true
	active := e.incarnationAt[:0]
	for _, key := range e.incarnationAt {
		if _, exists := present[key]; exists {
			active = append(active, key)
			continue
		}
		delete(e.byKey, key)
		e.retireOrderLocked(key)
		delete(e.incarnation, key)
	}
	clear(e.incarnationAt[len(active):])
	e.incarnationAt = active
	for key := range present {
		if _, exists := e.incarnation[key]; !exists {
			e.assignIncarnationLocked(key)
		}
	}
}

func (e *learnedEvidence) assignIncarnationLocked(key learnedTargetKey) {
	if e.incarnation == nil {
		e.incarnation = make(map[learnedTargetKey]uint64)
	}
	e.nextIncarnation++
	if e.incarnation[key] == 0 {
		e.incarnationAt = append(e.incarnationAt, key)
	}
	e.incarnation[key] = e.nextIncarnation
	if len(e.incarnationAt) > maxLearnedIncarnations {
		oldest := e.incarnationAt[0]
		e.incarnationAt = e.incarnationAt[1:]
		delete(e.incarnation, oldest)
	}
}

func (e *learnedEvidence) retireOrderLocked(key learnedTargetKey) {
	if len(e.order) == 0 {
		return
	}
	out := e.order[:0]
	for _, existing := range e.order {
		if existing != key {
			out = append(out, existing)
		}
	}
	e.order = out
	if len(e.byKey) == 0 {
		e.byKey = nil
	}
}

// configuredTargetKeys enumerates the exact target identities one publication
// currently configures.
func configuredTargetKeys(view *configured.View) map[learnedTargetKey]struct{} {
	out := make(map[learnedTargetKey]struct{})
	if view == nil || view.Graph() == nil {
		return out
	}
	for _, provider := range view.Graph().Providers() {
		for _, model := range provider.Models {
			for _, api := range declaredProtocolAPIs(provider) {
				if key, ok := learnedKeyForParts(provider.ID, provider.BaseURL, model.WireModel, api, provider.ThinkingStyle); ok {
					out[key] = struct{}{}
				}
			}
		}
	}
	return out
}

// declaredProtocolAPIs lists the provider's preferred and additional compiled
// API spellings. Learned evidence is keyed by wire, so each declared protocol
// seeds its own target identity.
func declaredProtocolAPIs(provider configured.ProviderSpec) []string {
	out := make([]string, 0, 1+len(provider.AdditionalProtocols))
	seen := map[string]bool{}
	if provider.API != "" {
		out = append(out, provider.API)
		seen[provider.API] = true
	}
	for _, id := range provider.AdditionalProtocols {
		api, ok := configured.APIForProtocol(id)
		if !ok || seen[api] {
			continue
		}
		seen[api] = true
		out = append(out, api)
	}
	return out
}

// LearnedTargetEvidence is the immutable per-request eligibility snapshot for
// one exact target. It freezes the incarnation and evidence observed when the
// request's candidate order was built, so a later capacity wait, commit, retry
// or dispatch never rereads live evidence after a grant. Later requests capture
// a fresh snapshot.
type LearnedTargetEvidence struct {
	key         learnedTargetKey
	incarnation uint64
	evidence    learnedTargetEvidence
	source      protocol.ID
	imageKey    imageTargetKey
	imageGen    uint64
}

// EligibilityFence memoizes one request's per-target snapshots. Every frozen
// candidate is evaluated while the candidate order is built, so later phases
// reuse the same bits instead of observing evidence learned meanwhile.
type EligibilityFence struct {
	router  *Router
	source  protocol.ID
	mu      sync.Mutex
	byKey   map[learnedTargetKey]*LearnedTargetEvidence
	byImage map[imageTargetKey]*LearnedTargetEvidence
}

// NewEligibilityFence starts one request-local eligibility snapshot set.
func (r *Router) NewEligibilityFence(source protocol.ID) *EligibilityFence {
	return &EligibilityFence{router: r, source: source, byKey: make(map[learnedTargetKey]*LearnedTargetEvidence)}
}

// For returns the snapshot captured for this route, capturing it once on the
// first evaluation. A route without a stable target identity has no snapshot
// and never learns.
func (f *EligibilityFence) For(route configured.Route) *LearnedTargetEvidence {
	if f == nil || f.router == nil {
		return nil
	}
	key, ok := learnedKeyFor(route)
	if !ok {
		return nil
	}
	imageKey := imageTargetKey{learnedTargetKey: key, model: route.ModelID}
	f.mu.Lock()
	defer f.mu.Unlock()
	if snapshot, exists := f.byImage[imageKey]; exists {
		return snapshot
	}
	r := f.router.runtime
	r.learned.mu.Lock()
	defer r.learned.mu.Unlock()
	r.ensureEligibilitySeededLocked()
	learned, exists := f.byKey[key]
	if !exists {
		learned = r.learned.captureLocked(key, f.source)
		f.byKey[key] = learned
	}
	snapshot := r.image.captureLocked(imageKey, learned)
	if f.byImage == nil {
		f.byImage = make(map[imageTargetKey]*LearnedTargetEvidence)
	}
	f.byImage[imageKey] = snapshot
	return snapshot
}

func (r *Runtime) ensureEligibilitySeededLocked() {
	if !r.learned.seeded {
		view := r.Load()
		r.learned.seedLocked(view)
		r.image.seedLocked(view)
	}
}

func (e *learnedEvidence) captureLocked(key learnedTargetKey, source protocol.ID) *LearnedTargetEvidence {
	incarnation, exists := e.incarnation[key]
	evidence := e.byKey[key]
	if !exists {
		return nil
	}
	return &LearnedTargetEvidence{key: key, incarnation: incarnation, evidence: evidence, source: source}
}

// refusal reports the first learned non-removable field this snapshot proves
// and the body carries at that same location class, unless the configuration
// owns the field on this route.
func (s *LearnedTargetEvidence) refusal(route configured.Route, top, assistant upstream.UnknownFieldSet) upstream.UnknownField {
	for _, field := range s.evidence.top.Fields() {
		if top.Has(field) && !upstream.RouteOverlayCarriesField(route, s.source, field) {
			return field
		}
	}
	for _, field := range s.evidence.assistant.Fields() {
		if assistant.Has(field) && !upstream.RouteOverlayCarriesField(route, s.source, field) {
			return field
		}
	}
	return upstream.UnknownFieldNone
}

// LearnUnknownField records one complete uncommitted 400/422 exact unknown-field
// rejection for this target. It reports whether the evidence was accepted. The
// caller has already established the finite classification; this method only
// enforces the settled admission rules: only an allowlisted field actually
// carried by that exact sent request at the proved location, never a configured
// overlay value, never safety_identifier, and never a generation the request did
// not observe at admission. It changes no outcome for the request that observed
// it and writes no cooldown, attempt or health fact.
func (r *Router) LearnUnknownField(route configured.Route, signal upstream.UnknownFieldSignal, body []byte, snapshot *LearnedTargetEvidence) bool {
	field := signal.Field
	if r == nil || r.runtime == nil || snapshot == nil || !field.Learnable() || !upstream.BodyCarriesFieldAt(body, signal) {
		return false
	}
	if upstream.RouteOverlayCarriesField(route, snapshot.source, field) {
		return false
	}
	key, ok := learnedKeyFor(route)
	if !ok {
		return false
	}
	top, assistant := upstream.SentFieldLocations(body)
	class := learnedEvidenceTop
	if assistant.Has(field) && !top.Has(field) {
		class = learnedEvidenceAssistant
	} else if signal.Location == upstream.UnknownFieldLocationAssistantMessage && assistant.Has(field) {
		class = learnedEvidenceAssistant
	}
	e := &r.runtime.learned
	e.mu.Lock()
	defer e.mu.Unlock()
	r.runtime.ensureEligibilitySeededLocked()
	incarnation, exists := e.incarnation[key]
	if !exists {
		// The target is not configured in the current generation: never create
		// one from a late completion.
		return false
	}
	if snapshot.key != key || snapshot.incarnation != incarnation {
		return false
	}
	evidence := e.byKey[key]
	if field.Removable() {
		if class != learnedEvidenceTop {
			return false
		}
		evidence.removePromptCacheKey = true
	} else if class == learnedEvidenceAssistant {
		evidence.assistant = evidence.assistant.With(field)
	} else {
		evidence.top = evidence.top.With(field)
	}
	e.storeLocked(key, evidence)
	return true
}

type learnedEvidenceClass uint8

const (
	learnedEvidenceTop learnedEvidenceClass = iota
	learnedEvidenceAssistant
)

func (e *learnedEvidence) storeLocked(key learnedTargetKey, evidence learnedTargetEvidence) {
	if evidence.empty() {
		return
	}
	if e.byKey == nil {
		e.byKey = make(map[learnedTargetKey]learnedTargetEvidence)
	}
	if _, exists := e.byKey[key]; !exists {
		if len(e.order) >= maxLearnedTargets {
			oldest := e.order[0]
			e.order = e.order[1:]
			delete(e.byKey, oldest)
		}
		e.order = append(e.order, key)
	}
	e.byKey[key] = evidence
}

// PrepareSelectedSend applies this target's memory-only learned decisions to one
// effective selected body before privacy processing. A learned non-removable
// field yields the typed pre-send refusal; a learned prompt_cache_key is removed
// from the owned body only. Every other field, value and byte is preserved. A
// configured overlay value is never removed or skipped.
func (r *Router) PrepareSelectedSend(route configured.Route, selected gateway.SelectedRequest, fences ...*EligibilityFence) (gateway.SelectedRequest, *upstream.ThinkingUnsupportedError) {
	if r == nil || r.runtime == nil || len(selected.Body) == 0 {
		return selected, nil
	}
	snapshot := r.eligibilitySnapshot(route, fences...)
	if snapshot == nil || snapshot.evidence.empty() {
		return selected, nil
	}
	top, assistant := upstream.SentFieldLocations(selected.Body)
	if field := snapshot.refusal(route, top, assistant); field != upstream.UnknownFieldNone {
		return selected, upstream.UnknownFieldRefusal(route, field)
	}
	if !snapshot.evidence.removePromptCacheKey || !top.Has(upstream.UnknownFieldPromptCacheKey) || upstream.RouteOverlayCarriesField(route, snapshot.source, upstream.UnknownFieldPromptCacheKey) {
		return selected, nil
	}
	body, changed := upstream.StripTopLevelField(selected.Body, upstream.UnknownFieldPromptCacheKey)
	if !changed {
		return selected, nil
	}
	selected.Body = append([]byte(nil), body...)
	return selected, nil
}

func (r *Router) eligibilitySnapshot(route configured.Route, fences ...*EligibilityFence) *LearnedTargetEvidence {
	if len(fences) != 0 && fences[0] != nil {
		return fences[0].For(route)
	}
	key, ok := learnedKeyFor(route)
	if !ok {
		return nil
	}
	e := &r.runtime.learned
	e.mu.Lock()
	defer e.mu.Unlock()
	r.runtime.ensureEligibilitySeededLocked()
	return r.runtime.image.captureLocked(imageTargetKey{learnedTargetKey: key, model: route.ModelID}, e.captureLocked(key, ""))
}

// SelectEligibleSend is the single pre-send eligibility decision for one frozen
// target: the established thinking refusal first, then this target's learned
// unknown-field evidence. A returned refusal is the existing typed Task I-C skip
// and must be honoured before any credential, capacity, attempt row or send. The
// returned selection may have the learned removable field removed. A request
// passes its own fence so every phase uses the same admission-time snapshot.
func (r *Router) SelectEligibleSend(route configured.Route, selected gateway.SelectedRequest, fences ...*EligibilityFence) (gateway.SelectedRequest, *upstream.ThinkingUnsupportedError) {
	if refusal := r.ThinkingRefusal(route, selected.Thinking); refusal != nil {
		return selected, refusal
	}
	return r.PrepareSelectedSend(route, selected, fences...)
}
