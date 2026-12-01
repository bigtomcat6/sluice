package app

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/quota"
	"sluice/internal/session"
	"sluice/internal/upstream"
)

// Account quota freeze is the deliberate exception to "quotas are only
// observations". A real, complete, uncommitted upstream quota rejection (HTTP
// 402, a finite quota classification or one exact structured quota/billing
// marker on a 429) arms it at once. A bare ordinary 429 only starts one
// confirming read: a fresh report at the one-point allowance confirms at once,
// while a strictly-below two-point report needs two consecutive eligible 429s
// for the same account. The gate is account/credential scoped, so every model
// and route of the same account is blocked while another provider identity is
// untouched.
const (
	quotaFreezePoll      = 15 * time.Minute
	quotaFreezeGrace     = 30 * time.Second
	quotaFreezeMax       = 35 * 24 * time.Hour
	quotaFreezeRetryHint = 10 * time.Second
	// quotaFreezeReadSpacing is the per-account minimum between the reads
	// started by observed 429s. A coalesced burst shares one read through
	// completion and for five minutes after; it never gates an inference send.
	quotaFreezeReadSpacing = 5 * time.Minute
	// quotaFreezeSoftMarginPct is the percentage-point allowance used only for
	// a report that must explain one observed 429. The badge keeps zero.
	quotaFreezeSoftMarginPct = 1.0
	// quotaFreezeLowQuotaPct is the wider allowance used only after the
	// consecutive-failure threshold. Strictly below this percentage (not at it)
	// can confirm exhaustion; the badge and one-failure tier keep their
	// established thresholds.
	quotaFreezeLowQuotaPct = 2.0
	// quotaFreezeLowQuotaFailures is the number of consecutive eligible
	// failures (ordinary 429s or the verified Command Code 400 denial) required
	// before the wider low-quota allowance may confirm. It follows the existing
	// two-terminal threshold used for C60/A300 cooling.
	quotaFreezeLowQuotaFailures = 2
)

// quotaFreezeLadder is the no-reset schedule. A rung is consumed once per
// confirmation cycle, never once per concurrent rejection.
var quotaFreezeLadder = [...]time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute, 60 * time.Minute}

// quotaFreezeExhaustion is one authoritative exhausted projection and its
// reset. The window/rule decision is owned by quota.ExhaustionOf; this type only
// carries its routing projection.
type quotaFreezeExhaustion struct {
	Window  string
	ResetAt *time.Time
}

// quotaExhaustionOf projects one authoritative report. false means the report
// is authoritative that no window is exhausted. The production value calls the
// reviewed quota.ExhaustionOf rule directly; tests may substitute it.
type quotaExhaustionOf func(quota.Report, time.Time) (quotaFreezeExhaustion, bool)

// quotaExhaustionOfMargin is the same projection with a percentage-point
// allowance. Only the 429-confirmation paths supply a nonzero margin; the
// badge and the 402 path keep the reviewed zero-margin rule.
type quotaExhaustionOfMargin func(quota.Report, time.Time, float64) (quotaFreezeExhaustion, bool)

// quotaFreezeReasonUnreported is stored when a report proves exhaustion without
// naming a window. Otherwise the reason is the first exhausted window ID.
const quotaFreezeReasonUnreported = "unreported"

// quotaFreezeActive is one active runtime quota freeze projected onto a
// published provider row. It is display-only evidence for the provider badge and
// group count; it never changes routing, the quota report, percentages or the
// freeze itself.
type quotaFreezeActive struct {
	Until time.Time
}

// activeFor reports the current runtime freeze horizon for a provider row that
// is still the exact provider/origin/credential that armed it. A hard entry is a
// real rejection-derived freeze for its whole lifetime; an observed-429 entry
// counts only after a report confirmed it. The entry is deleted by a successful
// recovery probe, so that success is what clears the badge on the next refresh.
// A published managed digest can reject a mismatch but cannot prove that the
// key is still resolvable. Resolve outside the lock; neither value nor digest
// goes on the wire.
func (m *quotaFreezeManager) activeFor(provider configured.ProviderSpec) (quotaFreezeActive, bool) {
	if m == nil || m.digest == nil {
		return quotaFreezeActive{}, false
	}
	origin := configured.UpstreamOrigin(provider.BaseURL)
	if provider.ID == "" || origin == "" {
		return quotaFreezeActive{}, false
	}
	account := quotaFreezeAccount{provider: provider.ID, origin: origin, credential: provider.CredentialDigest}
	// Do not perform a new credential lookup for providers with no freeze.
	m.mu.Lock()
	pending := false
	if account.credential != "" {
		pending = m.entries[quotaFreezeMapKey(account)].badgeActive()
	} else {
		for _, entry := range m.entries {
			if entry.badgeActive() && entry.account.provider == provider.ID && entry.account.origin == origin {
				pending = true
				break
			}
		}
	}
	m.mu.Unlock()
	if !pending {
		return quotaFreezeActive{}, false
	}
	digest, ok := m.digest(m.ctx, provider)
	if !ok || digest == "" || (account.credential != "" && account.credential != digest) {
		return quotaFreezeActive{}, false
	}
	account.credential = digest
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.entries[quotaFreezeMapKey(account)]
	if !entry.badgeActive() {
		return quotaFreezeActive{}, false
	}
	return quotaFreezeActive{Until: entry.until}, true
}

func (e *quotaFreezeEntry) badgeActive() bool {
	return e != nil && !e.until.IsZero() && (e.origin != quotaFreezeOriginObserved429 || (e.confirmed && e.reason != ""))
}

// quotaFreezeExhaustionOf is the production adapter. It delegates entirely to
// the reviewed report rule: no freeze-specific exhaustion interpretation is
// duplicated here.
func quotaFreezeExhaustionOf(report quota.Report, at time.Time) (quotaFreezeExhaustion, bool) {
	return quotaFreezeMarginExhaustionOf(report, at, 0)
}

// quotaFreezeMarginExhaustionOf applies the reviewed report rule with one
// percentage-point allowance for a 429 confirmation read. It never rounds a
// window's raw state here: the margin is owned by quota.ExhaustionOfWithMargin.
func quotaFreezeMarginExhaustionOf(report quota.Report, at time.Time, marginPct float64) (quotaFreezeExhaustion, bool) {
	return quotaFreezeProjectionOf(quota.ExhaustionOfWithMargin(report, at, marginPct))
}

// quotaFreezeLowExhaustionOf applies the wider, strictly-below two-point rule
// used only after two consecutive eligible failures. It shares every exemption
// with the badge rule; only the numeric allowance is widened.
func quotaFreezeLowExhaustionOf(report quota.Report, at time.Time, thresholdPct float64) (quotaFreezeExhaustion, bool) {
	return quotaFreezeProjectionOf(quota.NearlyExhaustedOf(report, at, thresholdPct))
}

// quotaFreezeProjectionOf converts one shared report projection into the
// account-gate form. The window/rule decision stays in the quota package.
func quotaFreezeProjectionOf(exhaustion *quota.Exhaustion) (quotaFreezeExhaustion, bool) {
	if exhaustion == nil || len(exhaustion.Windows) == 0 {
		return quotaFreezeExhaustion{}, false
	}
	named := make([]string, 0, len(exhaustion.Windows))
	for _, window := range exhaustion.Windows {
		if window != "" {
			named = append(named, window)
		}
	}
	reason := strings.Join(named, ",")
	if reason == "" {
		reason = quotaFreezeReasonUnreported
	}
	return quotaFreezeExhaustion{Window: reason, ResetAt: exhaustion.ResetsAt}, true
}

type quotaFreezeAccount struct {
	provider, origin, credential string
}

func quotaFreezeAccountOf(route configured.Route, key string) (quotaFreezeAccount, string, bool) {
	digest := credentials.CredentialDigest(key)
	if route.ProviderID == "" || digest == "" {
		return quotaFreezeAccount{}, "", false
	}
	account := quotaFreezeAccount{provider: route.ProviderID, origin: configured.UpstreamOrigin(route.BaseURL), credential: digest}
	return account, quotaFreezeMapKey(account), true
}

func quotaFreezeMapKey(account quotaFreezeAccount) string {
	return account.provider + "\x00" + account.origin + "\x00" + account.credential
}

// quotaFreezeOrigin distinguishes the finite quota rejection that legitimately
// freezes at once from an observed 429 that may only freeze after a fresh read
// confirms exhaustion. Legacy ladder recovery belongs to the hard origin; a
// 429-confirmed entry keeps the report-driven horizon and its own probe cadence.
type quotaFreezeOrigin uint8

const (
	quotaFreezeOriginHard quotaFreezeOrigin = iota
	quotaFreezeOriginObserved429
)

type quotaFreezeEntry struct {
	account quotaFreezeAccount
	origin  quotaFreezeOrigin
	// margin is the percentage-point allowance of the report rule for this
	// entry. Only an ordinary 429 can arm it; its report must beat that fence.
	margin           float64
	ordinary429Fence quota.ReadFence
	reason           string
	resetAt          *time.Time
	// cutoff is the 35-day maximum computed once, when resetAt was first seen.
	// An identical later report keeps it instead of sliding the bound forward
	// on every scheduled read; once it lapses the account is rechecked.
	cutoff    time.Time
	until     time.Time
	step      int
	confirmed bool
	nextRead  time.Time
	// dueChecked is the single read already spent at this honest freeze
	// horizon. It prevents a one-minute poll loop after an unusable report.
	dueChecked bool
	// pendingQuota records a real quota denial observed while this account's
	// probe was on the wire. It is never allowed to release that probe; the
	// probe's own matching terminal decides the slot, and a probe success then
	// re-enters judgment instead of clearing a concurrently denied account.
	pendingQuota  bool
	probeReady    bool
	probeInFlight bool
	probeToken    uint64
	// readFence is the actual vendor-read start counter at the newest denial.
	// readEvidence is the generation captured when a scheduled read was
	// enqueued, kept for query seams that do not report a start.
	evidence     uint64
	readFence    quota.ReadFence
	readEvidence uint64
	readToken    uint64
	readInFlight bool
	readPending  bool
	// readRetry marks the one fresh confirmation successor already requested
	// for the newest denial after a read that started at or before its fence.
	// A second stale result keeps the existing tombstone/cadence instead of
	// looping once per coalesced 429.
	readRetry bool
	// softDone marks an unconfirmed suspicion whose one read has finished
	// without a freeze; the entry then only preserves the five-minute spacing
	// until the next 429 or garbage collection.
	softDone bool
	// lowFailures counts consecutive eligible failures (ordinary 429s or the
	// verified Command Code 400 denial) inside the read-spacing window since
	// the last verified business success. It never gates a send by itself.
	lowFailures int
	// lowFailedAt is the newest counted eligible failure.
	lowFailedAt time.Time
	// lowFence marks the first rejection of the current streak. Reads that
	// started before the streak may explain an older 429 but cannot widen it.
	lowFence quota.ReadFence
	// lowExhaustion remembers the newest fresh report that only the wider
	// low-quota allowance judged exhausted, including its reset. The second
	// consecutive failure may confirm it without another vendor read.
	lowExhaustion *quotaFreezeExhaustion
	// lowConfirmed keeps scheduled rechecks on the wider evaluator: once the
	// repeated-failure rule confirmed this entry, a still-nearly-empty report
	// must not look like healthy recovery and admit an early probe. It never
	// applies to the one-failure margin or the legacy strict paths.
	lowConfirmed bool
	// explicitCode marks a hard entry created by an exact machine-readable
	// quota marker on a 429 rather than by a 402 or a finite FailureQuota
	// classification. Only that entry may explain its next report with the
	// wider low-quota allowance, so a 402 keeps its established strict rule.
	explicitCode bool
	// pendingProbe429 records the owned probe's own rate-limit terminal. It
	// never releases that probe token; the matching settle decides the slot.
	pendingProbe429   bool
	pendingProbe429At time.Time
	// probeRetryAt is the scheduled reread after an owned probe 429. A stale
	// result from a read that was already on the wire must not push it out to
	// the ordinary fifteen-minute cadence.
	probeRetryAt time.Time
	// probeCadence is the earliest next probe after any claimed probe. It keeps
	// a healthy reread or an older on-wire poll from admitting a probe before
	// the ordinary fifteen-minute cadence, for both freeze origins.
	probeCadence time.Time
	// hardReadRetry marks the first hard confirmation read after a 429-origin
	// entry changed authority. If it still joins a pre-denial physical read, a
	// short retry is spent before the legacy fifteen-minute cadence.
	hardReadRetry bool
	// hardStrictRead requires actual post-denial start evidence for vendor data
	// after a 429-origin takeover. Local unsupported reads have no vendor start.
	hardStrictRead bool
}

// quotaFreezeDeps holds the production seams. Lookup, Digest and Query perform
// all credential/binding work themselves; the manager never sees a dispatch key
// or a quota control secret.
type quotaFreezeDeps struct {
	Now      func() time.Time
	Lookup   func(string) (configured.ProviderSpec, string, bool)
	Digest   func(context.Context, configured.ProviderSpec) (string, bool)
	Query    func(context.Context, configured.ProviderSpec, string, bool) quota.Report
	Evaluate quotaExhaustionOf
	// EvaluateMargin is the same rule with a percentage-point allowance. The
	// default and the production composition use the reviewed margin rule.
	EvaluateMargin quotaExhaustionOfMargin
	// EvaluateLow is the wider strictly-below rule used only after consecutive
	// eligible failures. The default uses the shared quota.NearlyExhaustedOf.
	EvaluateLow quotaExhaustionOfMargin
	// HasReader reports whether one upstream base has a quota reader. Nothing
	// is read for an account whose vendor cannot answer.
	HasReader func(string) bool
	// Invalidate drops cached quota reads for one provider when a hard denial
	// must obtain a fresh confirmation read instead of a shared soft result.
	Invalidate func(string)
	Context    context.Context
	Async      func(func())
	OnFreeze   func(provider, window string, until time.Time)
}

// A soft read owns its reservation from enqueue to completion, even if a
// successful probe deletes the gate. Only settled reservations can expire.
type quotaFreezeReadReservation struct {
	token uint64
	until time.Time
}

func (r quotaFreezeReadReservation) blocks(at time.Time) bool {
	return r.token != 0 || at.Before(r.until)
}

type quotaFreezeManager struct {
	mu               sync.Mutex
	entries          map[string]*quotaFreezeEntry
	readReservations map[string]quotaFreezeReadReservation
	now              func() time.Time
	lookup           func(string) (configured.ProviderSpec, string, bool)
	digest           func(context.Context, configured.ProviderSpec) (string, bool)
	query            func(context.Context, configured.ProviderSpec, string, bool) quota.Report
	evaluate         quotaExhaustionOf
	evaluateMargin   quotaExhaustionOfMargin
	evaluateLow      quotaExhaustionOfMargin
	hasReader        func(string) bool
	invalidate       func(string)
	async            func(func())
	onFreeze         func(provider, window string, until time.Time)
	sequence         uint64

	ctx    context.Context
	stop   context.CancelFunc
	wg     sync.WaitGroup
	closed bool
}

func newQuotaFreezeManager(deps quotaFreezeDeps) *quotaFreezeManager {
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	parent := deps.Context
	if parent == nil {
		parent = context.Background()
	}
	ctx, stop := context.WithCancel(parent)
	evaluateMargin := deps.EvaluateMargin
	if evaluateMargin == nil {
		evaluateMargin = quotaFreezeMarginExhaustionOf
	}
	evaluateLow := deps.EvaluateLow
	if evaluateLow == nil {
		evaluateLow = quotaFreezeLowExhaustionOf
	}
	hasReader := deps.HasReader
	if hasReader == nil {
		hasReader = quotaFreezeReaderForBase
	}
	m := &quotaFreezeManager{
		entries:          map[string]*quotaFreezeEntry{},
		readReservations: map[string]quotaFreezeReadReservation{},
		now:              now,
		lookup:           deps.Lookup,
		digest:           deps.Digest,
		query:            deps.Query,
		evaluate:         deps.Evaluate,
		evaluateMargin:   evaluateMargin,
		evaluateLow:      evaluateLow,
		hasReader:        hasReader,
		invalidate:       deps.Invalidate,
		onFreeze:         deps.OnFreeze,
		ctx:              ctx,
		stop:             stop,
	}
	async := deps.Async
	if async == nil {
		// Register the read under the manager lock so Close cannot race its
		// WaitGroup.Add with Wait.
		async = func(fn func()) {
			m.mu.Lock()
			if m.closed {
				m.mu.Unlock()
				return
			}
			m.wg.Add(1)
			m.mu.Unlock()
			go func() {
				defer m.wg.Done()
				fn()
			}()
		}
	}
	m.async = async
	return m
}

// quotaFreezeLookup reads one current provider and revision under the short
// decision read lock. Credential resolution and vendor I/O stay outside it.
func quotaFreezeLookup(runtime *session.Runtime) func(string) (configured.ProviderSpec, string, bool) {
	return func(id string) (configured.ProviderSpec, string, bool) {
		if runtime == nil {
			return configured.ProviderSpec{}, "", false
		}
		runtime.DecisionRW.RLock()
		defer runtime.DecisionRW.RUnlock()
		view := runtime.Load()
		if view == nil || view.Graph() == nil {
			return configured.ProviderSpec{}, "", false
		}
		spec, ok := view.Graph().Provider(id)
		return spec, view.Revision(), ok
	}
}

// quotaFreezeDigest reads the current credential source and keeps only its
// non-reversible digest, so a rotated key starts a separate account identity.
func quotaFreezeDigest(ctx context.Context, spec configured.ProviderSpec) (string, bool) {
	key, err := credentials.Resolve(ctx, spec.Credential)
	if err != nil {
		return "", false
	}
	digest := credentials.CredentialDigest(key)
	return digest, digest != ""
}

// Start launches the single poll loop. Close joins it and every in-flight read.
func (m *quotaFreezeManager) Start() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		m.run()
	}()
}

func (m *quotaFreezeManager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.mu.Unlock()
	m.stop()
	m.wg.Wait()
}

// run polls only scheduled accounts; it never dispatches a model request.
func (m *quotaFreezeManager) run() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.pollDue(m.now())
		}
	}
}

// quotaFreezeGate is the read-only pre-send result.
type quotaFreezeGate struct {
	Blocked bool
	Until   time.Time
}

// check is the read-only candidate gate. A due or provisionally recovered
// account is allowed through here; claim below is the single atomic owner of
// that probe.
func (m *quotaFreezeManager) check(route configured.Route, key string, at time.Time) quotaFreezeGate {
	if m == nil {
		return quotaFreezeGate{}
	}
	_, mapKey, ok := quotaFreezeAccountOf(route, key)
	if !ok {
		return quotaFreezeGate{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry := m.entries[mapKey]; entry != nil {
		return entry.gate(at)
	}
	return quotaFreezeGate{}
}

// success clears one account's consecutive-failure chain after verified
// business output. It never creates, extends or clears a freeze: a proven
// success is ordinary recovery evidence, and the next eligible failure starts
// a new chain instead of inheriting a stale low-quota observation.
func (m *quotaFreezeManager) success(route configured.Route, key string) {
	if m == nil {
		return
	}
	_, mapKey, ok := quotaFreezeAccountOf(route, key)
	if !ok {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.entries[mapKey]
	if entry == nil {
		return
	}
	entry.lowFailures = 0
	entry.lowFailedAt = time.Time{}
	entry.lowExhaustion = nil
}

// gate is shared by the read-only check and the last pre-send claim. A hard
// freeze with a lapsed horizon schedules a read, not a probe: unusable results
// keep the account blocked until the next scheduled read reaches a decision. A
// 429-confirmed freeze instead admits one report-horizon probe, and an
// unconfirmed 429 suspicion is invisible here: it owns no freeze and never
// delays a send.
func (e *quotaFreezeEntry) gate(at time.Time) quotaFreezeGate {
	if e.origin == quotaFreezeOriginObserved429 && !e.confirmed && !e.probeReady && e.reason == "" {
		return quotaFreezeGate{}
	}
	if e.probeInFlight || (!e.probeReady && at.Before(e.until)) {
		return quotaFreezeGate{Blocked: true, Until: quotaFreezeRecheck(e.until, at)}
	}
	// A claimed probe owns the next ordinary cadence for both origins. A
	// healthy reread or an older on-wire poll cannot admit another probe first.
	if at.Before(e.probeCadence) {
		return quotaFreezeGate{Blocked: true, Until: e.probeCadence}
	}
	if e.probeReady {
		return quotaFreezeGate{}
	}
	// A 429-confirmed freeze admits one probe at its report horizon without
	// spending another read first. probeCadence keeps a failed probe from
	// turning into an immediate re-probe loop.
	if e.origin == quotaFreezeOriginObserved429 && e.confirmed {
		return quotaFreezeGate{}
	}
	if e.confirmed && e.dueChecked && !e.readInFlight && at.Before(e.nextRead) {
		return quotaFreezeGate{Blocked: true, Until: e.nextRead}
	}
	if e.readInFlight || e.confirmed {
		return quotaFreezeGate{Blocked: true, Until: at.Add(quotaFreezeRetryHint)}
	}
	return quotaFreezeGate{}
}

func quotaFreezeRecheck(until, at time.Time) time.Time {
	if until.Before(at.Add(quotaFreezePoll)) {
		return at.Add(quotaFreezePoll)
	}
	return until
}

// quotaFreezeProbe is the one in-flight recovery probe for an account.
type quotaFreezeProbe struct {
	key   string
	token uint64
}

// claim atomically admits at most one probe for a frozen account. It runs at
// the last pre-send instant, after every preparation step and before any
// transport call. blocked means no send.
func (m *quotaFreezeManager) claim(route configured.Route, key string, at time.Time) (probe *quotaFreezeProbe, blocked bool, until time.Time) {
	if m == nil {
		return nil, false, time.Time{}
	}
	_, mapKey, ok := quotaFreezeAccountOf(route, key)
	if !ok {
		return nil, false, time.Time{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.entries[mapKey]
	if entry == nil {
		return nil, false, time.Time{}
	}
	if entry.origin == quotaFreezeOriginObserved429 && !entry.confirmed && !entry.probeReady && entry.reason == "" {
		// A suspicion awaiting its report owns no probe token and must never
		// serialize ordinary sends behind it.
		return nil, false, time.Time{}
	}
	if gate := entry.gate(at); gate.Blocked {
		return nil, true, gate.Until
	}
	m.sequence++
	entry.probeInFlight = true
	entry.probeReady = false
	entry.probeCadence = at.Add(quotaFreezePoll)
	if entry.origin == quotaFreezeOriginObserved429 {
		// A poll that started before this claim must not decide a later probe or
		// replace the confirmed horizon; only a read that started after the
		// claim is fresh for the next step.
		entry.readFence = quota.CaptureReadFence()
	}
	// Prior concurrent-denial evidence was already folded into the horizon and
	// the next rung when it arrived; this probe's own terminal is the next fact.
	entry.pendingQuota = false
	entry.probeToken = m.sequence
	return &quotaFreezeProbe{key: mapKey, token: entry.probeToken}, false, entry.until
}

// succeed resolves a matching probe. Success is the only transition that can
// clear an account, but a real quota denial that arrived from another in-flight
// request while this probe was on the wire is newer evidence: it is never
// discarded by the probe's success, so the account stays frozen and re-enters
// the ordinary scheduled judgment instead of being reopened. A 429 observed
// during the probe is not a terminal of this probe; it schedules a fresh read
// and keeps the freeze, while the owned probe's success still clears.
func (m *quotaFreezeManager) succeed(probe *quotaFreezeProbe) {
	if m == nil || probe == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.entries[probe.key]
	if entry == nil || !entry.probeInFlight || entry.probeToken != probe.token {
		return
	}
	entry.probeInFlight = false
	if entry.pendingProbe429 {
		entry.pendingProbe429 = false
		if entry.origin == quotaFreezeOriginObserved429 {
			// A 429 proved the account is still rate limited, so a success is
			// not a clean recovery signal. Keep the freeze and attempt one
			// reread without exceeding the per-account read spacing.
			entry.probeReady = false
			entry.confirmed = true
			m.scheduleProbeRereadLocked(probe.key, entry)
			return
		}
		// Legacy hard probes never record an ordinary 429 reread marker.
		entry.pendingProbe429At = time.Time{}
	}
	if entry.pendingQuota {
		entry.pendingQuota = false
		entry.probeReady = false
		if entry.origin == quotaFreezeOriginObserved429 {
			entry.confirmed = true
			if entry.until.Before(m.now()) {
				entry.until = m.now().Add(quotaFreezePoll)
			}
			return
		}
		entry.confirmed = false
		return
	}
	delete(m.entries, probe.key)
}

func (m *quotaFreezeManager) scheduleProbeRereadLocked(mapKey string, entry *quotaFreezeEntry) {
	at := m.now()
	if !entry.pendingProbe429At.IsZero() {
		at = entry.pendingProbe429At
	}
	next := at.Add(quotaFreezeReadSpacing)
	if deadline := m.readReservations[mapKey].until; deadline.After(next) {
		next = deadline
	}
	if entry.nextRead.Before(next) {
		entry.nextRead = next
	}
	entry.probeRetryAt = next
	entry.pendingProbe429At = time.Time{}
}

// inconclusive releases the matching probe without claiming recovery. The
// freeze keeps its existing horizon and the next check is the ordinary
// fifteen-minute one; pending quota evidence was already folded into that
// horizon by reject. An observed-429 entry never extends its confirmed horizon
// from a failed probe, and a probe rate-limit schedules one reread subject to
// the five-minute spacing before resuming the ordinary cadence.
func (m *quotaFreezeManager) inconclusive(probe *quotaFreezeProbe, at time.Time) {
	if m == nil || probe == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.entries[probe.key]
	if entry == nil || !entry.probeInFlight || entry.probeToken != probe.token {
		return
	}
	entry.probeInFlight = false
	entry.probeReady = false
	// Any concurrent denial already advanced the horizon when it arrived, so
	// this release must not keep that marker as if it were still unhandled.
	entry.pendingQuota = false
	if entry.pendingProbe429 {
		entry.pendingProbe429 = false
		if entry.origin == quotaFreezeOriginObserved429 {
			next := entry.pendingProbe429At.Add(quotaFreezeReadSpacing)
			if deadline := m.readReservations[probe.key].until; deadline.After(next) {
				next = deadline
			}
			if next.Before(at) {
				next = at
			}
			entry.nextRead = next
			entry.probeRetryAt = next
			entry.pendingProbe429At = time.Time{}
			// Keep the report-confirmed freeze. The next horizon probe is gated
			// by probeCadence, so a recovery probe that was rate limited cannot
			// immediately retry.
			entry.confirmed = true
			return
		}
		// A legacy hard probe's ordinary 429 is an inconclusive terminal: the
		// established fifteen-minute rescheduling below stays authoritative.
		entry.pendingProbe429At = time.Time{}
	}
	if entry.origin == quotaFreezeOriginObserved429 {
		if entry.nextRead.Before(at.Add(quotaFreezePoll)) {
			entry.nextRead = at.Add(quotaFreezePoll)
		}
		if !entry.confirmed && entry.until.Before(at) {
			// A provisional probe failed after recovery evidence: keep the
			// account blocked for the ordinary cadence instead of immediately
			// offering another probe.
			entry.until = at.Add(quotaFreezePoll)
		}
		return
	}
	if entry.nextRead.Before(at.Add(quotaFreezePoll)) {
		entry.nextRead = at.Add(quotaFreezePoll)
	}
	if entry.until.Before(at) && entry.reason != "" {
		// A released probe does not extend the freeze, but the account remains
		// frozen; the next send waits for the next scheduled check.
		entry.until = at.Add(quotaFreezePoll)
	}
}

// quotaFreezeRejectionEvidence marks a complete rejection whose body carried an
// exact machine-readable quota marker without a finite quota Failure class. It
// never changes the classification used for fallback, health or the client.
type quotaFreezeRejectionEvidence struct {
	explicitCode bool
}

// reject records one real quota rejection. complete and uncommitted are the
// caller's proof that the upstream answered with a non-2xx terminal before any
// downstream commit. It returns the current gate horizon. Optional evidence
// marks the exact machine-quota form used only to widen that entry's next
// report allowance.
func (m *quotaFreezeManager) reject(route configured.Route, key string, status int, failure upstream.Failure, complete, uncommitted bool, at time.Time, evidence ...quotaFreezeRejectionEvidence) (time.Time, bool) {
	if m == nil || !complete || !uncommitted {
		return time.Time{}, false
	}
	explicitCode := len(evidence) > 0 && evidence[0].explicitCode
	if !quotaFreezeRejection(status, failure) && !explicitCode {
		return time.Time{}, false
	}
	account, mapKey, ok := quotaFreezeAccountOf(route, key)
	if !ok {
		return time.Time{}, false
	}
	if at.IsZero() {
		at = m.now()
	}
	m.mu.Lock()
	entry := m.entries[mapKey]
	created := entry == nil
	if created {
		entry = &quotaFreezeEntry{account: account, origin: quotaFreezeOriginHard, reason: "unreported", explicitCode: explicitCode}
		entry.nextCycleLocked(0, at)
		m.entries[mapKey] = entry
	} else if explicitCode && (entry.origin == quotaFreezeOriginObserved429 || entry.explicitCode) {
		// A hard entry created by a 402 or a finite quota class keeps its
		// established strict report rule. Only a 429-origin takeover and an
		// entry that already came from an explicit marker take the widened
		// explanation.
		entry.explicitCode = true
	}
	softTakeover := entry.origin == quotaFreezeOriginObserved429
	softUnconfirmed := softTakeover && !entry.confirmed && entry.reason == ""
	replaceSoftPoll := softTakeover && !softUnconfirmed && entry.readInFlight
	if softTakeover {
		// A real quota rejection takes authority from the 429 path. Its own
		// legacy transition runs exactly as for a hard entry, and any soft read
		// or probe cadence already in memory is superseded.
		entry.origin = quotaFreezeOriginHard
		entry.margin = 0
		entry.softDone = false
		entry.lowConfirmed = false
		entry.lowFailures = 0
		entry.lowFailedAt = time.Time{}
		entry.lowExhaustion = nil
		if softUnconfirmed {
			entry.reason = "unreported"
			entry.confirmed = false
			entry.probeReady = false
			entry.pendingQuota = false
			entry.resetAt = nil
			entry.cutoff = time.Time{}
			entry.step = 0
			entry.until = time.Time{}
			entry.dueChecked = false
		}
	}
	// Every accepted denial is new evidence, including a concurrent
	// confirmation of the same freeze: a report already on the wire describes
	// the account before this rejection and must not be applied. A hard denial
	// also ends any soft probe cadence; legacy hard handling owns the next step.
	entry.evidence++
	entry.readFence = quota.CaptureReadFence()
	entry.readRetry = false
	entry.pendingProbe429 = false
	entry.pendingProbe429At = time.Time{}
	entry.probeRetryAt = time.Time{}
	entry.probeCadence = time.Time{}
	var launch func()
	if softUnconfirmed {
		// Detach the soft logical read from its physical vendor read. A fresh
		// hard confirmation read is launched now; if the quota service still
		// hands back the pre-denial physical result, the fence above rejects it
		// and hardReadRetry spends a short retry instead of waiting 15 minutes.
		entry.readInFlight = false
		entry.readToken = 0
		entry.readPending = false
		entry.nextCycleLocked(0, at)
		entry.nextRead = at.Add(quotaFreezePoll)
		entry.hardReadRetry = true
		entry.hardStrictRead = true
		launch = m.startReadLocked(mapKey, entry, at, true)
		m.notifyLocked(entry)
		until := entry.until
		m.mu.Unlock()
		if launch != nil {
			m.async(launch)
		}
		return until, true
	}
	switch {
	case created:
		launch = m.startReadLocked(mapKey, entry, at, true)
		m.notifyLocked(entry)
	case entry.probeInFlight:
		// A different in-flight request's rejection is not this probe's
		// terminal. Record it as pending quota work, keep the single probe slot
		// owned by its matching token, and let the probe's own terminal settle.
		// Several denials inside one probe window consume one rung, not one each.
		if !entry.pendingQuota {
			entry.pendingQuota = true
			entry.confirmed = false
			entry.resetAt = nil
			entry.nextCycleLocked(entry.step, at)
			m.notifyLocked(entry)
		}
	case entry.probeReady:
		// Evidence had admitted one probe that has not claimed the slot yet.
		// A real denial is stronger than any report and arrives later: revoke
		// the provisional recovery and apply the next rung. The read already
		// on schedule is enough; no second read is started here.
		entry.probeReady = false
		entry.confirmed = false
		entry.resetAt = nil
		entry.nextCycleLocked(entry.step, at)
		m.notifyLocked(entry)
	case !at.Before(entry.until):
		// A new recovery cycle after a lapsed horizon; concurrent
		// confirmations of the same freeze do not race down the ladder.
		entry.pendingQuota = false
		entry.confirmed = false
		entry.resetAt = nil
		entry.nextCycleLocked(entry.step, at)
		if softTakeover && !replaceSoftPoll {
			entry.hardReadRetry = true
			entry.hardStrictRead = true
		}
		if !replaceSoftPoll {
			launch = m.startReadLocked(mapKey, entry, at, true)
		}
		m.notifyLocked(entry)
	default:
		// Concurrent confirmations inside one freeze keep its horizon and the
		// single read already scheduled for it.
	}
	until := entry.until
	m.mu.Unlock()
	if launch != nil {
		m.async(launch)
	}
	return until, true
}

func (m *quotaFreezeManager) notifyLocked(entry *quotaFreezeEntry) {
	if m.onFreeze != nil {
		m.onFreeze(entry.account.provider, entry.reason, entry.until)
	}
}

// quotaFreezeSoft429 reports whether one complete rejection is a real upstream
// 429 whose classification is an ordinary rate limit or unrecognized. A finite
// quota classification stays on the immediate hard path.
func quotaFreezeSoft429(status int, failure upstream.Failure) bool {
	if status != http.StatusTooManyRequests {
		return false
	}
	return failure.Class == upstream.FailureRateLimit || failure.Class == upstream.FailureNone
}

// observe429 records one real upstream 429 as a suspected exhaustion and asks
// for at most one quota read per account per quotaFreezeReadSpacing. It never
// gates a send: only a fresh report that the one-point margin judges exhausted
// creates a confirmed freeze. probe is the recovery probe owned by this same
// attempt, if any; a foreign 429 while another probe is on the wire preserves
// that probe's ownership token untouched.
func (m *quotaFreezeManager) observe429(route configured.Route, key string, probe *quotaFreezeProbe, at time.Time) {
	m.observeRejection(route, key, probe, at, false)
}

// observeAmbiguous records one eligible ambiguous rejection for the repeated
// low-quota path: an ordinary 429, or the exact Command Code 400 denial on the
// official upstream. Both share the observed-429 state machine and read spacing,
// so the vendor-shaped 400 can add only consecutive-failure evidence, never a
// freeze by itself. commandCodeDenial is true only for the verified structured
// denial; it is treated as a real quota denial on the probe path rather than a
// rate-limit terminal, because it is not a 429.
func (m *quotaFreezeManager) observeAmbiguous(route configured.Route, key string, probe *quotaFreezeProbe, at time.Time, commandCodeDenial bool) {
	m.observeRejection(route, key, probe, at, commandCodeDenial)
}

// observeRejection is the shared observed-429 state machine. Only its probe
// terminal handling differs for the verified Command Code 400, which is a
// quota denial rather than a rate limit.
func (m *quotaFreezeManager) observeRejection(route configured.Route, key string, probe *quotaFreezeProbe, at time.Time, commandCodeDenial bool) {
	if m == nil || (m.query == nil) || (m.lookup == nil) {
		return
	}
	if m.hasReader == nil || !m.hasReader(route.BaseURL) {
		return
	}
	account, mapKey, ok := quotaFreezeAccountOf(route, key)
	if !ok {
		return
	}
	if at.IsZero() {
		at = m.now()
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	entry := m.entries[mapKey]
	reservation := m.readReservations[mapKey]
	if entry == nil && reservation.blocks(at) {
		// Recovery cleared the gate, not the queued read or its spacing.
		m.mu.Unlock()
		return
	}
	if entry == nil {
		entry = &quotaFreezeEntry{account: account, origin: quotaFreezeOriginObserved429}
		m.entries[mapKey] = entry
	} else if entry.origin == quotaFreezeOriginHard && (!commandCodeDenial || !entry.probeInFlight) {
		// Legacy hard freeze mechanics never turn an ordinary 429 into a read,
		// a ladder rung or a probe-reread marker, including the probe's own rate
		// limit. Its existing inconclusive schedule stays authoritative.
		m.mu.Unlock()
		return
	}
	if entry.probeInFlight {
		if probe == nil || entry.probeToken != probe.token {
			// Preserve the owned probe token on a foreign rejection. Its own
			// terminal remains the only settlement.
			m.mu.Unlock()
			return
		}
		entry.evidence++
		entry.readFence = quota.CaptureReadFence()
		entry.readRetry = false
		if !commandCodeDenial {
			entry.pendingProbe429 = true
			entry.pendingProbe429At = at
		} else if entry.origin == quotaFreezeOriginHard && entry.resetAt != nil {
			// A healthy hard-origin recheck lowers until to admit an early
			// probe but retains the reset and its clamp. The owned 400 disproves
			// that provisional recovery, not the previously confirmed reset.
			horizon := entry.resetAt.Add(quotaFreezeGrace)
			if !entry.cutoff.IsZero() && horizon.After(entry.cutoff) {
				horizon = entry.cutoff
			}
			if at.Before(horizon) && entry.until.Before(horizon) {
				entry.confirmed = true
				entry.until = horizon
				m.notifyLocked(entry)
			}
		}
		// The owned 400 is inconclusive for recovery. The dispatcher's matching
		// settlement keeps the confirmed reset and follows the normal cadence.
		m.mu.Unlock()
		return
	}
	// Count this eligible failure. The second consecutive one may confirm a
	// report the first failure already obtained, so a coalesced burst never
	// needs another vendor read. A verified business success or a gap longer
	// than the read spacing starts a new chain.
	if !entry.confirmed {
		if !commandCodeDenial && entry.margin == 0 {
			entry.margin = quotaFreezeSoftMarginPct
			entry.ordinary429Fence = quota.CaptureReadFence()
		}
		if !entry.lowFailedAt.IsZero() && at.Sub(entry.lowFailedAt) > quotaFreezeReadSpacing {
			entry.lowFailures = 0
			entry.lowExhaustion = nil
		}
		if entry.lowFailures == 0 {
			entry.lowFence = quota.CaptureReadFence()
		}
		entry.lowFailures++
		entry.lowFailedAt = at
		if m.confirmLowQuotaLocked(entry, at) {
			m.mu.Unlock()
			return
		}
	}
	if entry.readInFlight {
		// The sole read already covers this burst; a later 429 must not
		// invalidate it by advancing the fence.
		m.mu.Unlock()
		return
	}
	if reservation.blocks(at) {
		// One read per account per five minutes, even across a recovery that
		// deleted the gate entry.
		m.mu.Unlock()
		return
	}
	if !at.Before(entry.nextRead) {
		launch := m.startObserved429ReadLocked(mapKey, entry, at)
		m.mu.Unlock()
		if launch != nil {
			m.async(launch)
		}
		return
	}
	m.mu.Unlock()
}

// confirmLowQuotaLocked promotes a report the first eligible failure already
// obtained into a confirmed freeze once the second consecutive eligible
// failure has arrived. It never reads the vendor again and never claims
// exhaustion from a low percentage alone: only a fresh report that just the
// wider strictly-below allowance judged exhausted, with a known future reset,
// is used. The entry then follows exactly the existing 429-confirmed state, so
// polling, recovery probes and reset extension are unchanged. Returns true when
// this call confirmed the account.
func (m *quotaFreezeManager) confirmLowQuotaLocked(entry *quotaFreezeEntry, at time.Time) bool {
	if entry == nil || entry.confirmed || entry.lowFailures < quotaFreezeLowQuotaFailures {
		return false
	}
	exhaustion := entry.lowExhaustion
	if exhaustion == nil || exhaustion.ResetAt == nil || !exhaustion.ResetAt.After(at) {
		return false
	}
	reset := exhaustion.ResetAt.UTC()
	entry.confirmed = true
	entry.lowConfirmed = true
	entry.softDone = false
	entry.reason = exhaustion.Window
	entry.resetAt = &reset
	entry.cutoff = at.Add(quotaFreezeMax)
	entry.until = reset.Add(quotaFreezeGrace)
	if entry.until.After(entry.cutoff) {
		entry.until = entry.cutoff
	}
	entry.nextRead = at.Add(quotaFreezePoll)
	entry.dueChecked = false
	entry.step = 0
	entry.probeReady = false
	entry.pendingQuota = false
	entry.pendingProbe429 = false
	entry.pendingProbe429At = time.Time{}
	entry.probeRetryAt = time.Time{}
	entry.probeCadence = time.Time{}
	m.notifyLocked(entry)
	return true
}

// startObserved429ReadLocked starts one confirmation read. Its fence is
// captured before the asynchronous launch, so the vendor read must start
// strictly after the triggering 429, and later coalesced 429s leave it intact.
func (m *quotaFreezeManager) startObserved429ReadLocked(mapKey string, entry *quotaFreezeEntry, at time.Time) func() {
	if m == nil || entry == nil || m.query == nil || m.lookup == nil || m.closed {
		return nil
	}
	if entry.readInFlight || m.readReservations[mapKey].blocks(at) {
		return nil
	}
	entry.evidence++
	entry.readFence = quota.CaptureReadFence()
	entry.readRetry = false
	launch := m.startReadLocked(mapKey, entry, at, true)
	entry.softDone = false
	entry.nextRead = at.Add(quotaFreezeReadSpacing)
	return launch
}

func (e *quotaFreezeEntry) nextCycleLocked(step int, at time.Time) {
	rung := min(max(step, 0), len(quotaFreezeLadder)-1)
	e.until = at.Add(quotaFreezeLadder[rung])
	e.step = min(rung+1, len(quotaFreezeLadder)-1)
	e.dueChecked = false
	// The ladder has no known reset, so any bound computed for a previous
	// reset no longer applies.
	e.cutoff = time.Time{}
}

// quotaFreezeRejection is the immediate trigger: a real 402 or a finite quota
// classification. A 200 protocol/envelope rejection already classified as quota
// is real upstream evidence too, so it is not excluded by its HTTP status. An
// ordinary 429 is not an immediate trigger (it only starts the confirming read),
// and a local capacity exit or a report alone never freeze.
func quotaFreezeRejection(status int, failure upstream.Failure) bool {
	return status == http.StatusPaymentRequired || failure.Class == upstream.FailureQuota
}

// startReadLocked prepares at most one asynchronous account read and returns
// the work to launch after the manager lock is released. A trigger that arrives
// during the read is coalesced into one follow-up slot, never a second
// concurrent vendor query.
func (m *quotaFreezeManager) startReadLocked(mapKey string, entry *quotaFreezeEntry, at time.Time, force bool) func() {
	if m == nil || entry == nil || m.query == nil || m.lookup == nil || m.closed {
		return nil
	}
	if entry.readInFlight {
		entry.readPending = true
		return nil
	}
	if !force && at.Before(entry.nextRead) {
		return nil
	}
	soft := entry.origin == quotaFreezeOriginObserved429
	if soft && m.readReservations[mapKey].blocks(at) {
		return nil
	}
	m.sequence++
	entry.readToken = m.sequence
	entry.readEvidence = entry.evidence
	entry.readInFlight = true
	entry.nextRead = at.Add(quotaFreezePoll)
	if !entry.probeRetryAt.IsZero() && !at.Before(entry.probeRetryAt) {
		entry.probeRetryAt = time.Time{}
	}
	token := entry.readToken
	if soft {
		m.readReservations[mapKey] = quotaFreezeReadReservation{token: token}
	}
	return func() { m.read(mapKey, token, soft) }
}

// pollDue spends at most one read per frozen account: the ordinary fifteen
// minute check, or the single read at an honest freeze horizon. It never reads
// while a probe is on the wire: that probe's terminal is the next fact. Every
// launch runs after the manager lock is released.
func (m *quotaFreezeManager) pollDue(at time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	var launches []func()
	for mapKey, reservation := range m.readReservations {
		if !reservation.blocks(at) {
			delete(m.readReservations, mapKey)
		}
	}
	for mapKey, entry := range m.entries {
		if entry.readInFlight || entry.probeInFlight {
			continue
		}
		if entry.origin == quotaFreezeOriginObserved429 && !entry.confirmed {
			// A finished, unconfirmed suspicion only preserves the five-minute
			// spacing. It never schedules an autonomous retry.
			if entry.softDone && !at.Before(entry.nextRead) {
				delete(m.entries, mapKey)
			}
			continue
		}
		due := entry.origin == quotaFreezeOriginHard && entry.confirmed && !entry.dueChecked && !at.Before(entry.until)
		if !due && (entry.nextRead.IsZero() || at.Before(entry.nextRead)) {
			continue
		}
		if due {
			// The freeze horizon lapsed between scheduled polls. Spend one read
			// here instead of letting the one-minute loop reread forever.
			entry.dueChecked = true
		}
		if launch := m.startReadLocked(mapKey, entry, at, due); launch != nil {
			launches = append(launches, launch)
		}
	}
	m.mu.Unlock()
	for _, launch := range launches {
		m.async(launch)
	}
}

func (m *quotaFreezeManager) read(mapKey string, token uint64, soft bool) {
	m.mu.Lock()
	entry := m.entries[mapKey]
	if entry == nil || entry.readToken != token || !entry.readInFlight {
		m.settleReadReservationLocked(mapKey, token, time.Time{})
		m.mu.Unlock()
		return
	}
	account := entry.account
	retiredSoft := soft && entry.origin == quotaFreezeOriginHard
	invalidate := !soft && entry.hardStrictRead && entry.hardReadRetry
	// Capture the fence this read must beat now: a completed cache entry from
	// before the triggering denial cannot answer it, while a read that already
	// started afterwards remains shareable.
	fence := entry.readFence
	m.mu.Unlock()

	var (
		report     quota.Report
		usable     bool
		current    = true
		known      = true
		retryStale bool
	)
	if !retiredSoft && m.lookup != nil {
		spec, revision, ok := m.lookup(account.provider)
		switch {
		case !ok || configured.UpstreamOrigin(spec.BaseURL) != account.origin:
			current = false
		case m.digest != nil:
			digest, digestOK := m.digest(m.ctx, spec)
			if digestOK {
				current = digest == account.credential
			} else {
				// A transient resolver failure cannot prove rotation. Keep the
				// freeze and retry; only a resolved different digest is another
				// account.
				known = false
			}
		}
		if current && known {
			usable = true
			if invalidate && m.invalidate != nil {
				m.invalidate(account.provider)
			}
			if m.query != nil {
				// Queueing and the bounded send can together take longer than
				// either budget. Keep the reservation until the shared result or
				// manager shutdown, without starting a second deadline here.
				ctx := quota.WithAwaitResult(m.ctx)
				// The read must still resolve the account the rejection named,
				// even if the source rotates between the manager's digest check
				// and the service's own resolution.
				ctx = quota.WithExpectedCredentialDigest(ctx, account.credential)
				if soft {
					// The legacy freeze path keeps Mistral unsupported; only a
					// read that must explain a real 429 may reach that reader.
					ctx = quota.WithExhaustionConfirmation(ctx)
					ctx = quota.WithExhaustionConfirmationFence(ctx, fence)
				}
				report = m.query(ctx, spec, revision, true)
				if soft && !report.ReadDiscarded && report.ReadStart > 0 && report.ReadStart <= fence {
					// A proven pre-fence read may be replaced only while the
					// same publication and account can still be validated.
					switch report.ErrorCode {
					case "config_changed", "canceled", "identity_mismatch", "credential_unavailable", "auth_required":
					default:
						live, rev, exists := m.lookup(account.provider)
						retryStale = exists && rev == revision && live.BaseURL == spec.BaseURL &&
							live.Credential == spec.Credential && live.CredentialDigest == spec.CredentialDigest
						if retryStale && m.digest != nil {
							digest, ok := m.digest(m.ctx, live)
							retryStale = ok && digest == account.credential
						}
					}
				}
			}
		}
	}

	at := m.now()
	m.mu.Lock()
	var launch func()
	defer func() {
		m.mu.Unlock()
		if launch != nil {
			m.async(launch)
		}
	}()
	var deadline time.Time
	// A vendor read after the original 429 fence spends the spacing even if
	// a hard denial took over. A pre-fence cached result spends no vendor read.
	if soft && current && report.ReadStart > fence {
		deadline = at.Add(quotaFreezeReadSpacing)
	}
	m.settleReadReservationLocked(mapKey, token, deadline)
	entry = m.entries[mapKey]
	if entry == nil || entry.readToken != token || !entry.readInFlight {
		return
	}
	entry.readInFlight = false
	if soft && entry.origin == quotaFreezeOriginHard {
		// A start after the hard fence can still belong to a soft-only reader.
		// Retire it without evidence and replace it in the legacy read mode.
		entry.readPending = false
		entry.hardReadRetry = true
		entry.hardStrictRead = true
		// Keep the ordinary hard schedule when a probe still owns the account.
		if !entry.probeInFlight {
			launch = m.startReadLocked(mapKey, entry, at, true)
		}
		return
	}
	if !current {
		// A rotated credential or removed/changed provider is another account
		// or no account. Drop this freeze without touching the new identity.
		delete(m.entries, mapKey)
		return
	}
	if !usable {
		m.markReadUnusableLocked(entry, at)
	} else if entry.origin == quotaFreezeOriginObserved429 {
		// A 429 confirmation needs a vendor read strictly after the triggering
		// denial. A shared or cached report that started at or before this
		// denial cannot explain it. The service normally hands this caller a
		// fresh post-denial successor instead; when a seam still returns the
		// older observation, one successor is requested per entry so a burst of
		// coalesced denials never starts one read each. A second stale result,
		// an owned probe or an already confirmed horizon keeps the existing
		// tombstone/horizon instead of looping.
		if !quotaFreezeObservedReportFresh(entry, report) {
			retryUnconfirmed := retryStale && m.ctx.Err() == nil && entry.readFence == fence &&
				!entry.readRetry && !entry.probeInFlight && !entry.confirmed && entry.reason == ""
			if retryUnconfirmed {
				entry.readRetry = true
				launch = m.startReadLocked(mapKey, entry, at, true)
			}
			if launch == nil {
				// No successor was admitted (the shared read limiter refused it
				// or this stale result is not the first). Preserve the existing
				// failure/expiry behavior.
				entry.readRetry = false
				m.markReadUnusableLocked(entry, at)
			}
		} else {
			entry.readRetry = false
			m.applyReportLocked(entry, report, at)
		}
	} else if (entry.hardStrictRead && (report.ReadStart == 0 || report.ReadDiscarded) && report.Status != "unsupported") || !quotaFreezeReportFresh(entry, report) {
		// The report describes the account before a newer denial. It must not
		// release the freeze, shorten the new deadline, or admit a probe; the
		// only valid zero-start fallback after takeover is local unsupported.
		m.markReadUnusableLocked(entry, at)
	} else {
		entry.hardReadRetry = false
		entry.hardStrictRead = false
		m.applyReportLocked(entry, report, at)
	}
	if entry.readPending {
		entry.readPending = false
		if entry.nextRead.Before(at.Add(quotaFreezePoll)) {
			entry.nextRead = at.Add(quotaFreezePoll)
		}
	}
}

func (m *quotaFreezeManager) settleReadReservationLocked(mapKey string, token uint64, until time.Time) {
	if m.readReservations[mapKey].token != token {
		return
	}
	if until.IsZero() {
		delete(m.readReservations, mapKey)
	} else {
		m.readReservations[mapKey] = quotaFreezeReadReservation{until: until}
	}
}

// quotaFreezeObservedReportFresh requires the actual vendor read to start after
// the fence captured at the 429. An unmodeled seam cannot prove that ordering.
func quotaFreezeObservedReportFresh(entry *quotaFreezeEntry, report quota.Report) bool {
	return !report.ReadDiscarded && report.ReadStart > entry.readFence
}

// markReadUnusableLocked records a report that cannot describe the newest
// denial. An unconfirmed 429 suspicion becomes a spacing-only tombstone; an
// armed freeze retains its horizon and returns to the ordinary fifteen-minute
// cadence without a ladder rung.
func (m *quotaFreezeManager) markReadUnusableLocked(entry *quotaFreezeEntry, at time.Time) {
	if entry.origin == quotaFreezeOriginObserved429 {
		if !entry.confirmed && entry.reason == "" {
			m.endObservedSuspicionLocked(entry, at)
			return
		}
		next := quotaFreezeNextReadAfterStale(entry, at)
		entry.nextRead = next
		return
	}
	if entry.hardReadRetry {
		entry.hardReadRetry = false
		entry.nextRead = at.Add(quotaFreezeRetryHint)
		return
	}
	entry.nextRead = quotaFreezeNextReadAfterStale(entry, at)
}

// quotaFreezeNextReadAfterStale keeps a reread scheduled after an owned probe
// 429 from being pushed out by a stale result from a read that was already on
// the wire.
func quotaFreezeNextReadAfterStale(entry *quotaFreezeEntry, at time.Time) time.Time {
	if !entry.probeRetryAt.IsZero() {
		if entry.probeRetryAt.After(at) {
			return entry.probeRetryAt
		}
		return at
	}
	return at.Add(quotaFreezePoll)
}

// quotaFreezeReportFresh orders a scheduled report against the newest denial by
// the actual vendor-read start, not by the generation captured when the read was
// only enqueued. A denial that lands while this read still waits for its vendor
// turn does not describe that read; one that lands after the send started does.
// A query seam that does not model a send reports no start and keeps the older
// generation fallback.
func quotaFreezeReportFresh(entry *quotaFreezeEntry, report quota.Report) bool {
	if report.ReadStart != 0 && !report.ReadDiscarded {
		return report.ReadStart > entry.readFence
	}
	return entry.evidence == entry.readEvidence
}

// quotaFreezePartialCarriesEvidence reports whether a partial report carries
// the plan or window evidence that the confirmed freeze is about. A partial
// read can legitimately omit an endpoint, and absence is never proof that an
// exhausted window recovered. Only ready (complete) reports are authoritative
// without this check.
func quotaFreezePartialCarriesEvidence(entry *quotaFreezeEntry, report quota.Report, hasExhaustion bool) bool {
	if entry == nil {
		return false
	}
	if entry.reason == "" {
		return hasExhaustion || len(report.Windows) > 0 || len(report.Balances) > 0 || report.Plan != nil
	}
	for _, id := range strings.Split(entry.reason, ",") {
		switch {
		case id == "monthly" && report.Vendor == "commandcode":
			// A shorter exhausted window cannot replace the confirmed monthly
			// horizon when the same read could not re-judge monthly entitlement.
			if !quota.CommandCodeMonthlyHasRecoveryEvidence(report) {
				return false
			}
		case hasExhaustion:
			// For other windows, this check only guards early recovery.
		case id == "" || id == quotaFreezeReasonUnreported:
			if len(report.Windows) == 0 && len(report.Balances) == 0 && report.Plan == nil {
				return false
			}
		default:
			if !quotaWindowKnown(report, id) {
				return false
			}
		}
	}
	return true
}

func quotaWindowKnown(report quota.Report, id string) bool {
	for _, window := range report.Windows {
		if window.ID != id || window.Informational {
			continue
		}
		// A window with no numeric state is not affirmative recovery evidence.
		if window.Limited != nil || window.Remaining != nil || window.RemainingExact != "" || window.UsedPercent != nil {
			return true
		}
	}
	return false
}

// applyReportLocked advances only from authoritative report states. ready and
// partial can prove recovery or extend a reset; unsupported can only permit a
// probe; everything else retains the freeze and retries in fifteen minutes.
// An observed-429 entry evaluates with its one-point margin, or the wider
// repeated-failure allowance once two consecutive eligible 429s confirm it, and
// never enters the no-reset ladder: an unknown reset cannot extend or replace
// its horizon.
func (m *quotaFreezeManager) applyReportLocked(entry *quotaFreezeEntry, report quota.Report, at time.Time) {
	observed := entry.origin == quotaFreezeOriginObserved429
	entry.nextRead = at.Add(quotaFreezePoll)
	if report.ErrorCode == "queued" {
		// The caller detached; the vendor may not even have started the read.
		if entry.origin == quotaFreezeOriginObserved429 && !entry.confirmed && entry.reason == "" {
			m.endObservedSuspicionLocked(entry, at)
		}
		return
	}
	switch report.Status {
	case "ready", "partial":
		var (
			exhaustion quotaFreezeExhaustion
			exhausted  bool
		)
		if observed {
			if m.evaluateMargin == nil {
				// No margin rule is linked: fail closed rather than turning a
				// suspicion into a strict freeze by accident.
				if !entry.confirmed && entry.reason == "" {
					m.endObservedSuspicionLocked(entry, at)
				}
				return
			}
			if entry.lowConfirmed && m.evaluateLow != nil {
				exhaustion, exhausted = m.evaluateLow(report, at, quotaFreezeLowQuotaPct)
			} else if entry.margin > 0 && report.ReadStart > entry.ordinary429Fence {
				exhaustion, exhausted = m.evaluateMargin(report, at, entry.margin)
			}
			if !exhausted && !entry.confirmed {
				// The wider repeated-failure allowance is remembered, never a
				// freeze by itself. It becomes eligible only once the second
				// consecutive eligible failure has arrived, and only a read
				// started after this streak began can support it.
				if m.evaluateLow != nil && entry.lowFailures > 0 && report.ReadStart > entry.lowFence {
					if low, ok := m.evaluateLow(report, at, quotaFreezeLowQuotaPct); ok {
						entry.lowExhaustion = &low
					} else {
						entry.lowExhaustion = nil
					}
				} else {
					entry.lowExhaustion = nil
				}
			} else {
				entry.lowExhaustion = nil
				entry.lowFailures = 0
			}
		} else {
			if m.evaluate == nil {
				// No report rule is linked: keep the existing horizon rather than
				// reinterpreting display fields here.
				return
			}
			exhaustion, exhausted = m.evaluate(report, at)
			if !exhausted && entry.explicitCode && m.evaluateLow != nil {
				// An exact machine quota marker already proved this account
				// exhausted. The wider allowance may explain that denial with a
				// known reset, so the freeze reaches the vendor's reset instead
				// of probing the ladder; a 402 entry never takes this branch.
				if low, ok := m.evaluateLow(report, at, quotaFreezeLowQuotaPct); ok {
					exhaustion, exhausted = low, true
				}
			}
		}
		if entry.confirmed && report.Status == "partial" && !quotaFreezePartialCarriesEvidence(entry, report, exhausted) {
			// Keep the confirmed horizon when evidence needed to re-judge it
			// is missing. The ordinary probe at a lapsed horizon is unchanged.
			entry.probeReady = false
			return
		}
		if !exhausted {
			if observed && !entry.confirmed {
				// A second consecutive eligible failure confirms a report this
				// entry already obtained, even when that read completed first.
				if entry.reason == "" && m.confirmLowQuotaLocked(entry, at) {
					return
				}
				if entry.reason == "" {
					// A real 429 plus a report that does not exhaust the account
					// is the ordinary rate-limit path; it never freezes.
					m.endObservedSuspicionLocked(entry, at)
					return
				}
			}
			if observed {
				// The confirmed horizon and its polling schedule are separate
				// from probe readiness: a healthy early report admits one probe
				// but does not clear the freeze or shorten its reset.
				entry.confirmed = true
				entry.probeReady = true
				return
			}
			// Authoritative no-exhaustion evidence permits one probe; it does
			// not clear the freeze before that probe succeeds.
			entry.confirmed = false
			entry.probeReady = true
			if entry.until.After(at) {
				entry.until = at
			}
			return
		}
		entry.confirmed = true
		// Exhaustion evidence revokes any provisional recovery admitted by an
		// earlier report before a probe claimed the slot.
		entry.probeReady = false
		if exhaustion.Window != "" && exhaustion.Window != entry.reason {
			entry.reason = exhaustion.Window
			if !observed || !entry.until.IsZero() {
				m.notifyLocked(entry)
			}
		}
		if exhaustion.ResetAt == nil {
			if observed {
				if entry.until.IsZero() {
					// A suspicion that never had a usable horizon cannot freeze
					// on an exhausted report whose reset is unknown.
					m.endObservedSuspicionLocked(entry, at)
					return
				}
				// Without a reset the report cannot extend an observed-429
				// horizon or slide its fixed clamp. Keep the confirmed freeze.
				return
			}
			entry.resetAt = nil
			entry.cutoff = time.Time{}
			if at.Before(entry.until) {
				// The read that follows a real rejection belongs to the same
				// cycle: it confirms the current rung without consuming another.
				return
			}
			// A due recheck that still sees exhaustion starts the next rung.
			entry.nextCycleLocked(entry.step, at)
			return
		}
		reset := exhaustion.ResetAt.UTC()
		changed := entry.resetAt == nil || !entry.resetAt.Equal(reset)
		until := reset.Add(quotaFreezeGrace)
		if changed || entry.cutoff.IsZero() {
			// The 35-day bound belongs to the reset it was computed for. An
			// identical later report must not slide it forward on every read.
			entry.resetAt = &reset
			entry.cutoff = at.Add(quotaFreezeMax)
		}
		if until.After(entry.cutoff) {
			until = entry.cutoff
		}
		// Compare the effective horizon (reset + grace, clamped) rather than the
		// bare reset when deciding whether this report still describes a future
		// freeze.
		if at.Before(until) && (changed || until.After(entry.until)) {
			entry.until = until
			// A future horizon earns its own single due read. Keeping the flag
			// false here would instead spend one read for every minute after an
			// unusable report at the old horizon.
			entry.dueChecked = false
			m.notifyLocked(entry)
		} else if !at.Before(until) {
			if observed {
				// The fixed 35-day clamp outlived an identical far-future reset.
				// Keep the cutoff fixed and the account confirmed; a lapsed
				// clamp admits the single horizon probe rather than starting the
				// legacy ladder or sliding the bound forward.
				entry.dueChecked = false
			} else {
				// The same far-future reset outlived the fixed cutoff. Keep the
				// account confirmed and recheck it; the cutoff never slides
				// forward and a lapsed clamp never becomes an automatic send.
				entry.until = at.Add(quotaFreezePoll)
				// The new recheck horizon earns its own single due read, exactly
				// like any other future horizon.
				entry.dueChecked = false
			}
		}
		// A known reset re-arms the conservative schedule for whatever comes
		// after it; an identical poll only rechecks in fifteen minutes.
		entry.step = 0
		entry.probeReady = false
	case "unsupported":
		if observed && !entry.confirmed && entry.reason == "" {
			m.endObservedSuspicionLocked(entry, at)
			return
		}
		// An unsupported report cannot prove recovery, so it must not shorten an
		// active freeze. Once the scheduled horizon has lapsed it permits the
		// single probe instead of retaining the account forever.
		if !at.Before(entry.until) {
			if observed {
				// Keep the report-confirmed freeze. The gate admits one probe at
				// the lapsed horizon, but a reread already scheduled inside the
				// current probe cadence must not trigger an earlier re-probe.
				entry.confirmed = true
				if entry.probeCadence.IsZero() || !at.Before(entry.probeCadence) {
					entry.probeReady = true
				} else {
					entry.probeReady = false
				}
			} else {
				entry.confirmed = false
				entry.probeReady = true
			}
		}
	default:
		// unavailable, auth_required, no_subscription, stale: retain the freeze
		// and retry in fifteen minutes. Only a backoff horizon may admit a probe
		// without an authoritative or unsupported result.
		if observed && !entry.confirmed && entry.reason == "" {
			m.endObservedSuspicionLocked(entry, at)
		}
	}
}

// endObservedSuspicionLocked drops every gate-visible state of a 429 suspicion
// that did not confirm. The entry survives only while the five-minute read
// spacing is still running, so a new 429 can act without reading sooner.
func (m *quotaFreezeManager) endObservedSuspicionLocked(entry *quotaFreezeEntry, at time.Time) {
	entry.confirmed = false
	entry.margin = 0
	entry.probeReady = false
	entry.until = time.Time{}
	entry.reason = ""
	entry.resetAt = nil
	entry.cutoff = time.Time{}
	entry.dueChecked = false
	entry.step = 0
	entry.probeCadence = time.Time{}
	entry.probeRetryAt = time.Time{}
	entry.readRetry = false
	entry.softDone = true
	entry.nextRead = at.Add(quotaFreezeReadSpacing)
}
