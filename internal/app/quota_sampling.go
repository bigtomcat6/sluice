package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/opendesign"
	"sluice/internal/platform"
	"sluice/internal/quota"
	"sluice/internal/session"
)

// quotaSampleRecordTimeout bounds one background read/write pair. Recording is
// deliberately independent of any GUI or freeze caller: the shared worker has
// already completed when it reaches the sampler.
const quotaSampleRecordTimeout = 5 * time.Second

// quotaSampleQueueMax bounds memory if the store becomes unavailable. A normal
// round produces one completion per supported provider, so this is far above
// any healthy backlog; overflow is reported as one fixed degradation warning.
const quotaSampleQueueMax = 4096

// quotaSampleDrainTimeout bounds the final shutdown drain so a stuck SQLite
// writer can never hold Core shutdown indefinitely.
const quotaSampleDrainTimeout = 10 * time.Second

// quotaSampleStore is the narrow durable surface owned by the store package.
// Keeping it as an interface lets focused tests use a local recorder without
// widening the store contract.
type quotaSampleStore interface {
	QuotaSamplingKey(context.Context) ([32]byte, error)
	ObserveQuotaScope(context.Context, string, [32]byte) (int64, error)
	BreakQuotaScopes(context.Context, ...string) error
	RecordQuotaRead(context.Context, int64, quota.Report) error
}

// quotaAttemptScope is the non-secret account view retained for the attempt
// evidence hook. It contains no credential value, only its source reference and
// content digest.
type quotaAccount struct {
	baseURL, vendor, configuredDigest string
	credential                        credentials.Ref
}

func samplingAccount(spec configured.ProviderSpec) quotaAccount {
	base, vendor := quotaAttemptBase(spec.BaseURL), quota.Vendor(spec.BaseURL)
	if _, ok := opendesign.CanonicalBase(spec.BaseURL); ok {
		vendor = "opendesign"
	}
	if vendor == "" {
		return quotaAccount{}
	}
	return quotaAccount{base, vendor, spec.CredentialDigest, spec.Credential}
}

type quotaAttemptScope struct {
	account     quotaAccount
	digest      [32]byte
	binding     string
	fingerprint [32]byte
	sequence    int64
	unavailable bool
}

type quotaBackoff struct {
	until  time.Time
	digest [32]byte
}

// quotaSampling owns the passive background rounds and the exactly-once
// persistence of actual shared worker completions. It never participates in
// routing or freeze decisions.
//
// Retirement fences compare credential resolution and read admission order,
// so a stale completion cannot resume a retired incarnation.
type quotaSampling struct {
	store    quotaSampleStore
	runtime  *session.Runtime
	legacy   *quota.Service
	manager  *opendesign.Manager
	query    quotaQueryChecks
	interval time.Duration
	now      func() time.Time
	logf     func(string, ...any)
	key      [32]byte
	order    func() uint64

	mu           sync.Mutex
	closed       bool
	started      bool
	cutoffs      map[string]uint64
	retired      map[string]map[[32]byte]uint64
	scopes       map[string]quotaAttemptScope
	broken       map[string]bool
	nextAttempt  map[string]quotaBackoff
	lastFailure  map[string]string
	providers    map[string]*sync.Mutex
	queue        []quota.Completion
	wake         chan struct{}
	recorderStop chan struct{}
	done         chan struct{}
	roundCancel  context.CancelFunc
	roundsDone   chan struct{}
	ops          sync.WaitGroup
	overloaded   bool
}

func newQuotaSampling(ctx context.Context, st quotaSampleStore, runtime *session.Runtime, legacy *quota.Service, interval time.Duration, now func() time.Time, logf func(string, ...any)) (*quotaSampling, error) {
	if interval <= 0 {
		interval = config.DefaultQuotaSampleInterval
	}
	if now == nil {
		now = time.Now
	}
	key, err := st.QuotaSamplingKey(ctx)
	if err != nil {
		return nil, err
	}
	var sequence atomic.Uint64
	return &quotaSampling{
		store:        st,
		runtime:      runtime,
		legacy:       legacy,
		interval:     interval,
		now:          now,
		logf:         logf,
		key:          key,
		order:        func() uint64 { return sequence.Add(1) },
		cutoffs:      map[string]uint64{},
		retired:      map[string]map[[32]byte]uint64{},
		scopes:       map[string]quotaAttemptScope{},
		broken:       map[string]bool{},
		nextAttempt:  map[string]quotaBackoff{},
		lastFailure:  map[string]string{},
		providers:    map[string]*sync.Mutex{},
		wake:         make(chan struct{}, 1),
		recorderStop: make(chan struct{}),
		done:         make(chan struct{}),
		roundsDone:   make(chan struct{}),
	}, nil
}

// BindManager makes the private OpenDesign binding available for fresh
// completion validation. Composition calls it before the listeners accept work.
func (s *quotaSampling) BindManager(manager *opendesign.Manager) {
	if s != nil {
		s.manager = manager
	}
}

// BindQuery installs the shared quota query used by the background round. It is
// the same coordinator path used by control and freeze reads.
func (s *quotaSampling) BindQuery(query quotaQueryChecks) {
	if s != nil {
		s.query = query
	}
}

// Seed establishes each currently published quota account's persisted sequence
// without a vendor read. It uses the same verified local scope (base, credential
// reference, resolved digest and OpenDesign binding) that a successful read
// would use, so a restart can stamp attempts before the first sampling round.
func (s *quotaSampling) Seed(ctx context.Context) {
	if s == nil || s.runtime == nil {
		return
	}
	s.runtime.DecisionRW.RLock()
	view := s.runtime.Load()
	var providers []configured.ProviderSpec
	if view != nil && view.Graph() != nil {
		providers = view.Graph().Providers()
	}
	s.runtime.DecisionRW.RUnlock()
	for _, spec := range providers {
		if ctx.Err() != nil {
			return
		}
		providerCtx, cancel := context.WithTimeout(ctx, quota.CallerBudget)
		s.SeedProvider(providerCtx, spec.ID)
		cancel()
	}
}

// SeedProvider verifies one current provider locally and opens or reuses its
// durable sequence. It writes no read and performs no vendor request. A stale
// identity or a generation change discards the seed rather than changing the
// active sequence.
func (s *quotaSampling) SeedProvider(ctx context.Context, provider string) {
	if s == nil || s.runtime == nil || provider == "" {
		return
	}
	unlock := s.lockScope(ctx, provider)
	if unlock == nil {
		return
	}
	defer unlock()
	spec, revision, ok := s.publishedSpec(provider)
	if !ok {
		return
	}
	if scope, ok := s.verifiedScope(ctx, spec, revision); ok {
		s.learnScope(ctx, provider, scope)
	} else if scope.unavailable {
		s.rememberUnavailable(provider, scope)
	}
}

func (s *quotaSampling) publishedSpec(provider string) (configured.ProviderSpec, string, bool) {
	if s == nil || s.runtime == nil {
		return configured.ProviderSpec{}, "", false
	}
	view := s.runtime.Load()
	if view == nil || view.Graph() == nil {
		return configured.ProviderSpec{}, "", false
	}
	spec, ok := view.Graph().Provider(provider)
	return spec, view.Revision(), ok
}

// verifiedScope derives the same non-secret scope and HMAC fingerprint that a
// completed read would use. It only reads the local credential source, and an
// OpenDesign binding when applicable; it never contacts a vendor.
func (s *quotaSampling) verifiedScope(ctx context.Context, spec configured.ProviderSpec, revision string) (quotaAttemptScope, bool) {
	account := samplingAccount(spec)
	if account.vendor == "" {
		return quotaAttemptScope{}, false
	}
	key, err := s.resolveCredential(ctx, spec.Credential)
	if err != nil || !credentials.ValidKey(key) {
		return quotaAttemptScope{}, false
	}
	digest := sha256.Sum256([]byte(key))
	scope := quotaAttemptScope{account: account, digest: digest}
	if account.configuredDigest != "" && account.configuredDigest != hex.EncodeToString(digest[:]) {
		scope.unavailable = true
		return scope, false
	}
	bindingRevision := ""
	if account.vendor == "opendesign" {
		if s.manager == nil {
			scope.unavailable = true
			return scope, false
		}
		binding, err := s.manager.Binding(ctx, opendesign.Identity{
			Provider: spec.ID, BaseURL: account.baseURL, ConfigRevision: revision, InferenceDigest: digest,
		})
		if err != nil {
			var fixed *opendesign.Error
			scope.unavailable = errors.As(err, &fixed) && (fixed.Code == opendesign.CodeNotFound || fixed.Code == opendesign.CodeConfigChanged)
			return scope, false
		}
		bindingRevision = binding.Revision
	}
	scope.binding = bindingRevision
	completion := quota.Completion{
		Provider: spec.ID, Vendor: account.vendor, BaseURL: account.baseURL,
		Credential: spec.Credential, ResolvedIdentity: digest, BindingRevision: bindingRevision,
	}
	scope.fingerprint = quotaScopeFingerprint(s.key, completion)
	return scope, true
}

// noteResult applies a finite passive backoff to the background round from the
// existing failure classification. It never changes the report, freeze state or
// GUI behavior; the freeze manager keeps its own schedule.
func (s *quotaSampling) noteResultLocked(provider string, digest [32]byte, report quota.Report) {
	backoff := quotaBackoff{until: s.now().Add(quotaFreezePoll), digest: digest}
	switch report.ErrorCode {
	case "rate_limited", "auth_required", "no_subscription", "forbidden", "credential_unavailable":
		s.nextAttempt[provider] = backoff
		return
	}
	switch report.Status {
	case "auth_required", "no_subscription":
		s.nextAttempt[provider] = backoff
	case "ready", "partial":
		delete(s.nextAttempt, provider)
	}
}

// Start launches the passive round scheduler and the independent recorder. The
// first round runs after one interval, so Core startup never adds an unexpected
// live read.
func (s *quotaSampling) Start(ctx context.Context) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.started || s.closed {
		s.mu.Unlock()
		return
	}
	s.started = true
	roundCtx, cancel := context.WithCancel(ctx)
	s.roundCancel = cancel
	s.mu.Unlock()
	go s.runRecorder()
	go s.runRounds(roundCtx)
}

// StopRounds cancels background sampling without closing completion admission.
// Control/worker completions that are already in flight can still be recorded
// while the rest of Core drains.
func (s *quotaSampling) StopRounds() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cancel := s.roundCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Close closes completion admission, stops rounds, joins the scheduler, drains
// already-completed records, and joins the recorder before the store closes.
// Call at the final shutdown boundary, after the control/data handlers and
// outstanding quota readers have been given their chance to settle.
func (s *quotaSampling) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	started := s.started
	cancel := s.roundCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if started {
		<-s.roundsDone
		close(s.recorderStop)
		<-s.done
	}
	s.ops.Wait()
}

// Observe accepts one actual shared worker completion. It preserves arrival
// order; the sole recorder thread decides freshness and writes it later, never
// under the quota cache lock.
func (s *quotaSampling) Observe(completion quota.Completion) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	// Observe raw outcomes even if persistence is backed up; cache projections
	// cannot clear a newer vendor failure.
	if s.acceptsLocked(completion.Provider, completion.ResolvedIdentity, completion.SamplingGeneration) && s.completionAccountCurrent(completion) {
		s.noteResultLocked(completion.Provider, completion.ResolvedIdentity, completion.Report)
	}
	if completion.Report.Status != "ready" && completion.Report.Status != "partial" {
		s.mu.Unlock()
		return
	}
	if len(s.queue) >= quotaSampleQueueMax {
		overloaded := !s.overloaded
		s.overloaded = true
		s.mu.Unlock()
		if overloaded && s.logf != nil {
			s.logf("quota_sampling_overloaded")
		}
		return
	}
	s.queue = append(s.queue, completion)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *quotaSampling) completionAccountCurrent(c quota.Completion) bool {
	spec, _, ok := s.publishedSpec(c.Provider)
	return ok && samplingAccount(spec) == (quotaAccount{c.BaseURL, c.Vendor, c.CredentialDigest, c.Credential})
}

// Publish runs inside the committed publication fence. Reconcile the compiled
// identities, not the draft or the cache invalidation policy.
func (s *quotaSampling) Publish(previous, next *configured.View) {
	var retired []string
	for _, old := range previous.Graph().Providers() {
		current, _ := next.Graph().Provider(old.ID)
		if account := samplingAccount(old); account.vendor != "" && account != samplingAccount(current) {
			retired = append(retired, old.ID)
		}
	}
	s.breakScopes(retired...)
}

// breakScopes requires DecisionRW write authority, or the affected provider's
// scope lock. No new sequence can open until this retirement has finished.
func (s *quotaSampling) breakScopes(providers ...string) {
	if len(providers) == 0 {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	for _, provider := range providers {
		s.cutoffs[provider] = s.order()
		delete(s.retired, provider)
		delete(s.scopes, provider)
		delete(s.nextAttempt, provider)
		s.broken[provider] = true
	}
	s.ops.Add(1)
	s.mu.Unlock()
	defer s.ops.Done()

	ctx, cancel := context.WithTimeout(context.Background(), quotaSampleRecordTimeout)
	defer cancel()
	if err := s.store.BreakQuotaScopes(ctx, providers...); err != nil {
		for _, provider := range providers {
			s.fail(provider)
		}
		return
	}
	s.mu.Lock()
	for _, provider := range providers {
		delete(s.broken, provider)
	}
	s.mu.Unlock()
}

func (s *quotaSampling) learnScope(ctx context.Context, provider string, scope quotaAttemptScope) int64 {
	s.mu.Lock()
	previous, broken := s.scopes[provider], s.broken[provider]
	if previous.sequence != 0 && previous.fingerprint == scope.fingerprint {
		s.mu.Unlock()
		return previous.sequence
	}
	if previous.sequence != 0 {
		// Reject resolutions of the retired value, not concurrent resolutions
		// of a genuinely new one. Bound the history; beyond eight distinct
		// rotations, older unresolved work is conservatively unclassified.
		cutoff := s.order()
		retired := s.retired[provider]
		if len(retired) == 8 {
			s.cutoffs[provider] = cutoff
			retired = nil
		}
		if retired == nil {
			retired = make(map[[32]byte]uint64)
			s.retired[provider] = retired
		}
		retired[previous.digest] = cutoff
		delete(s.scopes, provider)
		if s.nextAttempt[provider].digest == previous.digest {
			delete(s.nextAttempt, provider)
		}
	}
	s.mu.Unlock()
	if broken {
		if err := s.store.BreakQuotaScopes(ctx, provider); err != nil {
			s.fail(provider)
			return 0
		}
	}
	sequence, err := s.store.ObserveQuotaScope(ctx, provider, scope.fingerprint)
	if err != nil {
		if previous.sequence != 0 {
			// The old durable fingerprint may still be current. Do not let an
			// A→B→A rotation re-use it after an ambiguous writer failure.
			s.mu.Lock()
			s.broken[provider] = true
			s.mu.Unlock()
		}
		s.fail(provider)
		return 0
	}
	s.mu.Lock()
	scope.sequence = sequence
	s.scopes[provider] = scope
	delete(s.broken, provider)
	s.mu.Unlock()
	return sequence
}

func (s *quotaSampling) acceptsLocked(provider string, digest [32]byte, order uint64) bool {
	return order >= s.cutoffs[provider] && order >= s.retired[provider][digest]
}

// SequenceForAttempt uses the actual dispatch digest. A matching known account
// needs no I/O; a new digest must still match the current local source before
// it can open an incarnation. Pre-retirement resolutions are unclassified.
func (s *quotaSampling) SequenceForAttempt(ctx context.Context, route configured.Route, digest [32]byte, order uint64) int64 {
	account := samplingAccount(configured.ProviderSpec{BaseURL: route.BaseURL, Credential: route.Credential, CredentialDigest: route.CredentialDigest})
	if account.vendor == "" {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, quotaSampleRecordTimeout)
	defer cancel()
	unlock := s.lockScope(ctx, route.ProviderID)
	if unlock == nil {
		return 0
	}
	defer unlock()
	provider := route.ProviderID
	s.mu.Lock()
	scope := s.scopes[provider]
	accepted := !s.closed && s.acceptsLocked(provider, digest, order)
	s.mu.Unlock()
	if !accepted {
		return 0
	}
	if scope.account == account && scope.digest == digest {
		return scope.sequence
	}
	spec, rev, ok := s.publishedSpec(provider)
	if !ok || samplingAccount(spec) != account {
		return 0
	}
	verified, ok := s.verifiedScope(ctx, spec, rev)
	if verified.account != account || verified.digest != digest {
		return 0
	}
	if !ok {
		if verified.unavailable {
			s.rememberUnavailable(provider, verified)
		} else if scope.sequence != 0 && scope.digest != digest {
			// The source change was proved even though the binding lookup
			// failed transiently. Do not let the old account resume later.
			s.breakScopes(provider)
		}
		return 0
	}
	return s.learnScope(ctx, provider, verified)
}

// quotaTrustedIdentity describes the sampler sequence for a pinned publication.
type quotaTrustedIdentity struct {
	digest   [32]byte
	binding  string
	sequence int64
}

// trustedIdentities snapshots the publication and all live sequences at one
// fence. A last successful sample of a mutable reference is not proof: even
// a failed read with a different credential can leave that sequence intact.
func (s *quotaSampling) trustedIdentities(ctx context.Context, view *configured.View) map[string]quotaTrustedIdentity {
	if s == nil || s.runtime == nil || view == nil || view.Graph() == nil {
		return nil
	}
	providers := view.Graph().Providers()
	if !platform.WaitLock(ctx, s.runtime.DecisionRW.TryRLock) {
		return nil
	}
	defer s.runtime.DecisionRW.RUnlock()
	if s.runtime.Load() != view || ctx.Err() != nil {
		return nil
	}
	identities := make(map[string]quotaTrustedIdentity, len(providers))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	for _, spec := range providers {
		scope := s.scopes[spec.ID]
		if spec.Credential.Kind != credentials.KindManagedLocal || spec.CredentialDigest == "" ||
			scope.account.vendor == "opendesign" || scope.binding != "" || scope.unavailable ||
			s.broken[spec.ID] || scope.sequence == 0 || scope.account != samplingAccount(spec) ||
			hex.EncodeToString(scope.digest[:]) != spec.CredentialDigest {
			continue
		}
		identities[spec.ID] = quotaTrustedIdentity{digest: scope.digest, sequence: scope.sequence}
	}
	return identities
}

// A resolved but unbound account has no usage sequence; it still ends the old
// incarnation. Its definitive negative match needs no steady-state source I/O.
func (s *quotaSampling) rememberUnavailable(provider string, scope quotaAttemptScope) {
	s.breakScopes(provider)
	s.mu.Lock()
	if !s.closed {
		s.scopes[provider] = scope
	}
	s.mu.Unlock()
}

func quotaAttemptBase(baseURL string) string {
	if base, canonical := opendesign.CanonicalBase(baseURL); canonical {
		return base
	}
	return baseURL
}

func (s *quotaSampling) providerLock(provider string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock := s.providers[provider]
	if lock == nil {
		lock = &sync.Mutex{}
		s.providers[provider] = lock
	}
	return lock
}

// Scope work always locks DecisionRW before the provider. The publication
// observer never re-enters DecisionRW or waits on a provider lock.
func (s *quotaSampling) lockScope(ctx context.Context, providers ...string) func() {
	if !platform.WaitLock(ctx, s.runtime.DecisionRW.TryRLock) {
		return nil
	}
	locks := make([]*sync.Mutex, 0, len(providers))
	unlock := func() {
		for i := len(locks) - 1; i >= 0; i-- {
			locks[i].Unlock()
		}
		s.runtime.DecisionRW.RUnlock()
	}
	for _, id := range providers {
		lock := s.providerLock(id)
		if !platform.WaitLock(ctx, lock.TryLock) {
			unlock()
			return nil
		}
		locks = append(locks, lock)
	}
	return unlock
}

func (s *quotaSampling) runRounds(ctx context.Context) {
	defer close(s.roundsDone)
	timer := time.NewTimer(s.interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			s.sampleRound(ctx)
			timer.Reset(s.interval)
		}
	}
}

func (s *quotaSampling) runRecorder() {
	defer close(s.done)
	for {
		select {
		case <-s.wake:
			s.processQueueBounded(context.Background())
		case <-s.recorderStop:
			drainCtx, cancel := context.WithTimeout(context.Background(), quotaSampleDrainTimeout)
			s.processQueue(drainCtx)
			cancel()
			return
		}
	}
}

// processQueueBounded writes available completions in bounded windows. It keeps
// going while the queue remains, but a canceled loop returns promptly and
// leaves the final drain to run's cancellation branch.
func (s *quotaSampling) processQueueBounded(ctx context.Context) {
	for ctx.Err() == nil && !s.recorderStopped() {
		batchCtx, cancel := context.WithTimeout(ctx, quotaSampleDrainTimeout)
		s.processQueue(batchCtx)
		cancel()
		if s.queueEmpty() {
			return
		}
	}
}

func (s *quotaSampling) recorderStopped() bool {
	select {
	case <-s.recorderStop:
		return true
	default:
		return false
	}
}

func (s *quotaSampling) queueEmpty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue) == 0
}

func (s *quotaSampling) processQueue(bound context.Context) {
	for {
		completion, ok := s.next()
		if !ok {
			return
		}
		s.record(bound, completion)
		if bound.Err() != nil {
			return
		}
	}
}

func (s *quotaSampling) next() (quota.Completion, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return quota.Completion{}, false
	}
	completion := s.queue[0]
	s.queue = s.queue[1:]
	if len(s.queue) < quotaSampleQueueMax/2 {
		s.overloaded = false
	}
	return completion, true
}

func (s *quotaSampling) record(bound context.Context, completion quota.Completion) {
	if completion.Provider == "" {
		return
	}
	ctx, cancel := context.WithTimeout(bound, quotaSampleRecordTimeout)
	defer cancel()
	unlock := s.lockScope(ctx, completion.Provider)
	if unlock == nil {
		return
	}
	defer unlock()
	s.mu.Lock()
	stale := !s.acceptsLocked(completion.Provider, completion.ResolvedIdentity, completion.SamplingGeneration)
	s.mu.Unlock()
	if stale {
		return
	}
	if completion.Report.Status != "ready" && completion.Report.Status != "partial" {
		return
	}
	spec, rev, ok := s.publishedSpec(completion.Provider)
	if !ok || samplingAccount(spec) != (quotaAccount{completion.BaseURL, completion.Vendor, completion.CredentialDigest, completion.Credential}) {
		return
	}
	scope, ok := s.verifiedScope(ctx, spec, rev)
	if !ok || scope.fingerprint != quotaScopeFingerprint(s.key, completion) {
		return
	}
	sequence := s.learnScope(ctx, completion.Provider, scope)
	if sequence == 0 {
		return
	}
	if err := s.store.RecordQuotaRead(ctx, sequence, completion.Report); err != nil {
		s.fail(completion.Provider)
		return
	}
	s.mu.Lock()
	delete(s.lastFailure, completion.Provider)
	s.mu.Unlock()
}

func (s *quotaSampling) resolveCredential(ctx context.Context, ref credentials.Ref) (string, error) {
	if s.legacy != nil {
		return s.legacy.ResolveCredential(ctx, ref)
	}
	return credentials.Resolve(ctx, ref)
}

// sampleRound reads every configured provider with a native quota reader using
// the ordinary passive query path. Mistral participates normally because this
// path never uses the freeze's WithAwaitResult marker. Each provider is queried
// once; 429/401/403 and missing subscriptions reuse the existing single-read
// semantics and are never retried inside the round.
func (s *quotaSampling) sampleRound(ctx context.Context) {
	query := s.query
	if query == nil || s.runtime == nil {
		return
	}
	s.runtime.DecisionRW.RLock()
	view := s.runtime.Load()
	var (
		revision  string
		providers []configured.ProviderSpec
	)
	if view != nil && view.Graph() != nil {
		revision = view.Revision()
		providers = view.Graph().Providers()
	}
	s.runtime.DecisionRW.RUnlock()
	if view == nil || view.Graph() == nil {
		return
	}
	for _, spec := range providers {
		if ctx.Err() != nil {
			return
		}
		if !quota.Supported(spec.BaseURL) {
			if _, canonical := opendesign.CanonicalBase(spec.BaseURL); !canonical {
				continue
			}
		}
		s.mu.Lock()
		until := s.nextAttempt[spec.ID].until
		order := s.order()
		s.mu.Unlock()
		if s.now().Before(until) {
			continue
		}
		report := query(quota.WithBackgroundSample(ctx), spec, revision, false, quotaReadCheck(s.runtime, spec, revision))
		// Sent results are handled by the observer, not the cache projection.
		if report.ReadStart == 0 {
			s.mu.Lock()
			if current, _, ok := s.publishedSpec(spec.ID); ok && samplingAccount(current) == samplingAccount(spec) && order >= s.cutoffs[spec.ID] {
				s.noteResultLocked(spec.ID, [32]byte{}, report)
			}
			s.mu.Unlock()
		}
	}
}

func (s *quotaSampling) fail(provider string) {
	s.mu.Lock()
	if s.lastFailure[provider] != "" {
		s.mu.Unlock()
		return
	}
	s.lastFailure[provider] = "failed"
	s.mu.Unlock()
	if s.logf != nil {
		s.logf("quota_sampling_degraded", "provider", provider)
	}
}

// quotaScopeFingerprint is the domain-separated private HMAC of the fields that
// define one quota account. Configuration revision, display name, models and
// other unrelated edits are excluded, so they preserve the scope across
// restarts and ordinary configuration changes. No field or key is persisted in
// clear.
func quotaScopeFingerprint(key [32]byte, completion quota.Completion) [32]byte {
	h := hmac.New(sha256.New, key[:])
	writeIdentityField(h, []byte("model-router/quota-sampling-scope/v1"))
	writeIdentityField(h, []byte(completion.Provider))
	writeIdentityField(h, []byte(completion.Vendor))
	writeIdentityField(h, []byte(completion.BaseURL))
	writeIdentityField(h, []byte(credentialFingerprint(completion.Credential)))
	writeIdentityField(h, completion.ResolvedIdentity[:])
	writeIdentityField(h, []byte(completion.BindingRevision))
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func credentialFingerprint(ref credentials.Ref) string {
	return ref.Kind + "\x00" + ref.Env + "\x00" + ref.Path + "\x00" + ref.ProviderID
}
