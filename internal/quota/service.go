package quota

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	mathrand "math/rand"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/jsonstrict"
	"sluice/internal/outbound"
)

const maxEntries = 256
const maxResponseBytes = 128 << 10
const queryTimeout = 8 * time.Second

var readStarts atomic.Uint64

// ReadFence orders a quota denial against actual vendor read starts, not cache
// admission or report completion timestamps. A read that was admitted, or even
// queued behind another account, before a denial but only reaches the vendor
// afterwards is fresh evidence for it; a read that reached the vendor at or
// before the denial describes the account before that rejection.
type ReadFence uint64

func CaptureReadFence() ReadFence { return ReadFence(readStarts.Load()) }

// NextReadFence allocates the next actual vendor-read start stamp. The shared
// service allocates one immediately before a send. A reader seam that models a
// real send (tests and non-service adapters) allocates from the same counter so
// a denial fence orders both correctly.
func NextReadFence() ReadFence { return ReadFence(readStarts.Add(1)) }

type awaitResultKey struct{}
type backgroundSampleKey struct{}

// WithBackgroundSample lets an already pending GUI or freeze read supply the
// shared observation without making a background round wait for that account.
func WithBackgroundSample(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundSampleKey{}, true)
}

// samplingGenerationKey carries the app's monotonic per-provider scope
// generation into a shared read. It is deliberately separate from the freeze's
// await marker: the background sampler uses ordinary passive reads and must not
// receive the freeze-specific Mistral suppression.
type samplingGenerationKey struct{}

// WithSamplingGeneration stamps the shared read with the caller's current
// per-provider scope generation. A completion whose generation is already
// superseded is not persisted by the quota sampler.
func WithSamplingGeneration(ctx context.Context, generation uint64) context.Context {
	return context.WithValue(ctx, samplingGenerationKey{}, generation)
}

// SamplingGeneration reports the per-provider scope generation captured at
// admission. Zero means the caller did not participate in quota sampling.
func SamplingGeneration(ctx context.Context) uint64 {
	generation, _ := ctx.Value(samplingGenerationKey{}).(uint64)
	return generation
}

// Completion is one actual shared worker completion. It is emitted after any
// post-send identity validation and before the cache's stale fallback, so a
// recorder sees only the raw observation, never a reused snapshot. It is
// emitted for every sent read, including failures, so the sampler can apply the
// same finite passive backoff without changing GUI or freeze results. Report is
// a deep copy and never aliases the service cache.
type Completion struct {
	Provider           string
	ConfigRevision     string
	BaseURL            string
	Vendor             string
	BindingRevision    string
	Credential         credentials.Ref
	CredentialDigest   string
	ResolvedIdentity   [32]byte
	SamplingGeneration uint64
	Report             Report
}

// WithAwaitResult marks a caller that owns no control request and must receive
// the shared read's validated eventual result instead of detaching at
// CallerBudget. It is the account freeze's scheduled read: its result decides a
// recovery, and a vendor answer that arrives after five seconds would otherwise
// be cached unseen and expire before the next scheduled check. Cache cadence,
// coalescing, the serial gate and every control caller's budget are unchanged;
// the caller's context (manager shutdown) and the shared read's queue and send
// lifecycle bound the wait. A cancelled wait still fails closed and never
// reports `queued`.
func WithAwaitResult(ctx context.Context) context.Context {
	return context.WithValue(ctx, awaitResultKey{}, true)
}

// AwaitsResult reports whether a caller was marked by WithAwaitResult.
func AwaitsResult(ctx context.Context) bool {
	awaits, _ := ctx.Value(awaitResultKey{}).(bool)
	return awaits
}

type exhaustionConfirmationKey struct{}

// WithExhaustionConfirmation is the narrow opt-in for a scheduled read that
// confirms an observed 429. It composes with WithAwaitResult: the read still
// awaits the shared completion, but it may reach a reader the legacy freeze path
// deliberately keeps unsupported (Mistral). It changes no cache identity, cadence
// or control caller budget, and it never grants a probe or a freeze by itself.
func WithExhaustionConfirmation(ctx context.Context) context.Context {
	return context.WithValue(ctx, exhaustionConfirmationKey{}, true)
}

// ConfirmsExhaustion reports whether this caller is the 429 confirmation read.
func ConfirmsExhaustion(ctx context.Context) bool {
	confirms, _ := ctx.Value(exhaustionConfirmationKey{}).(bool)
	return confirms
}

type exhaustionConfirmationFenceKey struct{}

// WithExhaustionConfirmationFence binds a 429 confirmation to the actual
// read-start fence of the triggering denial. A completed cache entry stamped at
// or before that fence describes the account before the rejection and cannot
// answer it; the confirmation bypasses it and starts one real vendor read.
// Reads that already started after the fence keep sharing their completion.
func WithExhaustionConfirmationFence(ctx context.Context, fence ReadFence) context.Context {
	return context.WithValue(ctx, exhaustionConfirmationFenceKey{}, fence)
}

// ExhaustionConfirmationFence reports the read-start fence a confirmation must
// beat. The marker is present even when the fence is zero.
func ExhaustionConfirmationFence(ctx context.Context) (ReadFence, bool) {
	fence, ok := ctx.Value(exhaustionConfirmationFenceKey{}).(ReadFence)
	return fence, ok
}

type expectedCredentialDigestKey struct{}

// WithExpectedCredentialDigest binds a scheduled read to the credential digest
// of the rejection it must explain. The service compares it with the reference
// it actually resolved before cache admission and before any vendor send; a
// mismatch fails closed with identity_mismatch.
func WithExpectedCredentialDigest(ctx context.Context, digest string) context.Context {
	if digest == "" {
		return ctx
	}
	return context.WithValue(ctx, expectedCredentialDigestKey{}, digest)
}

// ExpectedCredentialDigest reports the digest this read must resolve to, or the
// empty string when the caller did not bind one.
func ExpectedCredentialDigest(ctx context.Context) string {
	digest, _ := ctx.Value(expectedCredentialDigestKey{}).(string)
	return digest
}

// CallerContext applies the control caller budget unless this caller awaits the
// shared result. An awaiting caller uses its original cancellation context;
// the shared worker always keeps its own lifecycle either way.
func CallerContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if AwaitsResult(ctx) {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, CallerBudget)
}

// CallerBudget bounds one control quota request from admission through the
// closing identity and binding checks. The shared read keeps running after a
// caller leaves, and the caller is detached from it.
const CallerBudget = 5 * time.Second

// Start the queued-outcome check just before the deadline so it has time to
// finish. A successful check does not shorten the shared result wait.
const queuedCheckLead = 100 * time.Millisecond

// Each account query completion schedules the vendor's next send after one
// independently sampled gap in this range, so accounts under one vendor are
// serialized without ever holding the global slot while spacing.
const (
	vendorGapMin = 300 * time.Millisecond
	vendorGapMax = time.Second
)

type cacheKey struct {
	provider, revision, base string
	vendor, binding          string
	identity                 [32]byte
	amdCredentialRef         credentials.Ref
}
type entry struct {
	done     chan struct{}
	at       time.Time
	started  ReadFence
	report   Report
	good     *Report
	amdScope *amdCacheScope
	// credential and resolvedIdentity are the non-secret account evidence a
	// read-only cache lookup must match. They are set when this entry's most
	// recent shared read completes; neither is serialized or logged.
	credential       credentials.Ref
	resolvedIdentity [32]byte
}

// Fixed-origin readers share a scope so invalidation also fences callers still
// attached to a completion from before the source changed. Access is guarded by
// Service.mu.
type amdCacheScope struct{ invalidated bool }

// ReadRequest carries an already-resolved cache identity and a bounded reader.
// Identity is a digest of the credential and authoritative account scope; the
// closure keeps secret material inside the producing package.
type ReadRequest struct {
	Provider        string
	ConfigRevision  string
	BaseURL         string
	Vendor          string
	BindingRevision string
	Identity        [32]byte
	// ResolvedIdentity is the SHA-256 digest of the resolved credential. For
	// OpenDesign it is the inference digest while Identity is the composite
	// cache identity. It never contains the credential itself.
	ResolvedIdentity [32]byte
	// Credential and CredentialDigest describe the resolved source without
	// exposing its value, so a completion observer can reject a stale view.
	Credential       credentials.Ref
	CredentialDigest string
	// SamplingGeneration is the app's per-provider scope generation captured at
	// admission. Zero means this read is not part of sampling.
	SamplingGeneration uint64
	Read               func(context.Context) Report
	// AMD shares across revisions only for the same captured reference.
	amdCredentialRef credentials.Ref
	// The local source check runs before caching and returning a fixed-origin
	// report.
	verifyAMDCredential func(context.Context) string
	// Revalidate checks identity before the send and before returning a result
	// or saying queued. It must honor the supplied context.
	Revalidate func(context.Context) string
}

// vendorGate serializes one vendor's account queries. The turn carries the
// previous completion's saved not-before, so a successor cannot acquire the
// turn without the instant that gates it; a skipped item republishes "no
// pending spacing" only after it already waited the previous gap. The channel
// is its own synchronization; no other lock guards it.
type vendorGate struct{ turn chan time.Time }

// Service owns a bounded, process-local cache. Credentials are resolved anew
// before cache lookup; only their digest participates in the cache identity.
type Service struct {
	mu      sync.Mutex
	entries map[cacheKey]*entry
	client  *http.Client
	// directClient never uses an environment-configured proxy. It is reserved
	// for fixed Mistral billing endpoints reached with the saved inference key.
	directClient *http.Client
	now          func() time.Time
	rand         func() float64
	// pause waits one vendor gap. Tests with a simulated clock replace it so
	// spacing advances that clock instead of sleeping in real time.
	pause func(time.Duration)
	// gapMin and gapMax bound the spacing between two sends of one vendor.
	gapMin, gapMax time.Duration
	// gates serializes account queries per vendor; entries is guarded by mu.
	gates map[string]*vendorGate
	// Four provider reads permit at most eight CommandCode HTTP requests.
	slots           chan struct{}
	credentialSlots chan struct{}
	// onCompletion observes every actual shared worker completion outside the
	// cache lock. It receives only the raw report, before stale fallback.
	onCompletion func(Completion)

	// activeReaders tracks shared worker goroutines for a bounded shutdown join.
	// The idle channel is replaced whenever the first reader starts and closed
	// when the last one exits.
	activeMu      sync.Mutex
	activeReaders int
	idle          chan struct{}
}

func New() *Service { return newService(nil) }

// SetCompletionObserver installs the single shared-worker completion observer.
// It is called once during Core composition, before any quota read starts.
func (s *Service) SetCompletionObserver(observer func(Completion)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onCompletion = observer
	s.mu.Unlock()
}

func (s *Service) beginRead() {
	s.activeMu.Lock()
	if s.activeReaders == 0 {
		s.idle = make(chan struct{})
	}
	s.activeReaders++
	s.activeMu.Unlock()
}

func (s *Service) endRead() {
	s.activeMu.Lock()
	s.activeReaders--
	if s.activeReaders == 0 && s.idle != nil {
		close(s.idle)
	}
	s.activeMu.Unlock()
}

// Wait joins the shared worker goroutines within the caller's bound. A worker
// still queued behind a vendor or slot gate can outlive the bound; callers must
// treat a timeout as "not settled" and stop admitting further completion
// evidence rather than waiting indefinitely.
func (s *Service) Wait(ctx context.Context) error {
	if s == nil {
		return nil
	}
	for {
		s.activeMu.Lock()
		if s.activeReaders == 0 {
			s.activeMu.Unlock()
			return nil
		}
		idle := s.idle
		s.activeMu.Unlock()
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// newService routes every request through the outbound transport; base nil
// means the default transport. Tests inject their fake upstream here so it
// sees exactly the sanitized headers that go on the wire.
func newService(base http.RoundTripper) *Service {
	return &Service{entries: make(map[cacheKey]*entry), gates: make(map[string]*vendorGate), now: time.Now, rand: mathrand.Float64, pause: time.Sleep, gapMin: vendorGapMin, gapMax: vendorGapMax, slots: make(chan struct{}, 4), credentialSlots: make(chan struct{}, 4), client: quotaClient(base), directClient: quotaClient(directBase(base))}
}

// quotaClient builds one bounded, non-redirecting client through the outbound
// identity boundary.
func quotaClient(base http.RoundTripper) *http.Client {
	return &http.Client{
		Timeout:       queryTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     outbound.Transport(base),
	}
}

// directBase returns a transport that ignores environment proxy settings. A
// supplied base (tests and embedded fixtures) is used unchanged; the default
// transport is cloned so only these fixed-vendor requests bypass the proxy.
func directBase(base http.RoundTripper) http.RoundTripper {
	if base != nil {
		return base
	}
	if transport, ok := http.DefaultTransport.(*http.Transport); ok {
		clone := transport.Clone()
		clone.Proxy = nil
		return clone
	}
	return nil
}

// vendorDelay samples the wait before a vendor's next send. Each completion
// draws its own value, so spacing never drifts into a fixed cadence.
func (s *Service) vendorDelay() time.Duration {
	turn := time.Duration(float64(s.gapMax-s.gapMin) * s.rand())
	return s.gapMin + turn
}

// awaitVendor takes the vendor's single turn and then waits until the saved
// not-before it received with that turn. Ownership and the instant move
// together through the channel, so a successor can never observe a turn
// without the completion that scheduled it. Neither wait holds a global slot.
func (s *Service) awaitVendor(vendor string) *vendorGate {
	s.mu.Lock()
	gate := s.gates[vendor]
	if gate == nil {
		gate = &vendorGate{turn: make(chan time.Time, 1)}
		gate.turn <- time.Time{}
		s.gates[vendor] = gate
	}
	s.mu.Unlock()
	notBefore := <-gate.turn
	if wait := notBefore.Sub(s.now()); wait > 0 {
		// The saved instant and this wait share one clock, so a simulated clock
		// or a test fake advances the spacing without a real sleep.
		s.pause(wait)
	}
	return gate
}

// releaseVendor samples one gap and publishes it with the freed turn, so only a
// query that actually reached the vendor schedules its next send and the
// successor that takes the turn always sees that completion's not-before.
func (s *Service) releaseVendor(gate *vendorGate, sent bool) {
	var next time.Time
	if sent {
		next = s.now().Add(s.vendorDelay())
	}
	gate.turn <- next
}

// verify runs the local checks again after both gates and before the send. A
// credential, binding or account scope that changed while this read waited must
// never reach the vendor. Revalidate already includes the AMD source check, so
// a request that provides both is checked once.
func (s *Service) verify(ctx context.Context, request ReadRequest) string {
	if request.Revalidate != nil {
		return request.Revalidate(ctx)
	}
	if request.verifyAMDCredential != nil {
		return request.verifyAMDCredential(ctx)
	}
	return ""
}

func (s *Service) baseReport(request ReadRequest) Report {
	return Report{
		Provider:        request.Provider,
		Vendor:          request.Vendor,
		ConfigRevision:  request.ConfigRevision,
		BindingRevision: request.BindingRevision,
		Status:          "unsupported",
		CheckedAt:       s.now().UTC(),
		Windows:         []Window{},
		Balances:        []Balance{},
	}
}

// Get coalesces reads without tying the shared request to any one caller's
// lifetime. A canceled caller can leave while another caller receives and caches
// the bounded request's result. Neither keys nor upstream errors enter reports.
// Optional checks run after both gates and before the send; a nonempty code
// drops the queued work without an upstream request or a spacing delay.
func (s *Service) Get(ctx context.Context, p configured.ProviderSpec, revision string, refresh bool, checks ...func(context.Context) string) Report {
	// The caller's one budget starts before the credential is resolved, so the
	// closing identity check below still fits inside it. An adapter that already
	// spent part of it has capped ctx, so the earlier instant wins. The freeze's
	// scheduled read awaits the shared result or manager cancellation.
	ctx, cancel := CallerContext(ctx)
	defer cancel()
	request := ReadRequest{
		Provider: p.ID, ConfigRevision: revision, BaseURL: p.BaseURL, Vendor: vendor(p.BaseURL),
		Credential: p.Credential, CredentialDigest: p.CredentialDigest,
		SamplingGeneration: SamplingGeneration(ctx),
	}
	// The account freeze's scheduled read predates Mistral quota support and
	// must stay on that exact unsupported observation. Its WithAwaitResult
	// caller marker distinguishes it from every control read, so no new
	// credentials, cache entry or vendor request can influence recovery. A
	// read confirming an observed 429 is the narrow exception: it carries the
	// explicit exhaustion-confirmation marker and may reach the real reader.
	if request.Vendor == "mistral" && AwaitsResult(ctx) && !ConfirmsExhaustion(ctx) {
		request.Vendor = ""
	}
	r := s.baseReport(request)
	if request.Vendor == "" {
		return r
	}
	if quotaContextErr(ctx) != nil {
		return failed(r, budgetOutcome(ctx))
	}
	key, err := s.ResolveCredential(ctx, p.Credential)
	if quotaContextErr(ctx) != nil {
		return failed(r, budgetOutcome(ctx))
	}
	if err != nil {
		// AMD Radeon documents a missing key as a rejected key, which must not
		// resurrect an older account's rows after the key is restored. Only the
		// captured reference's scopes are dropped: a different saved account's
		// live entry is not a stale view of this one.
		switch request.Vendor {
		case "amd-radeon-cloud":
			s.invalidateReference(p.Credential)
		case "mistral":
			// Restoring the same key must not revive rows from before it went missing.
			s.invalidateMistralScope(p.ID, revision)
		}
		r.Status = "auth_required"
		r.ErrorCode = "credential_unavailable"
		return r
	}
	// A scheduled freeze read is bound to the account its rejection described.
	// The source can rotate between the manager's digest check and this
	// resolution, so the value actually used here decides before cache admission
	// or any vendor request. No credential or digest enters the report.
	if expected := ExpectedCredentialDigest(ctx); expected != "" && credentials.CredentialDigest(key) != expected {
		return failed(r, "identity_mismatch")
	}
	if request.Vendor == "amd-radeon-cloud" {
		keyDigest := credentials.CredentialDigest(key)
		// A published managed key carries the non-reversible digest captured by
		// the graph. The source is re-read here, so a replacement written without
		// this capture could otherwise send a different endpoint's key to AMD's
		// fixed origin. A missing digest cannot prove the binding; fail closed.
		if p.Credential.Kind == credentials.KindManagedLocal && p.CredentialDigest == "" {
			s.invalidateReference(p.Credential)
			return amdCredentialFailure(r, "credential_unavailable")
		}
		if p.CredentialDigest != "" && p.CredentialDigest != keyDigest {
			s.invalidateReference(p.Credential)
			return amdCredentialFailure(r, "identity_mismatch")
		}
		request.amdCredentialRef = p.Credential
		// An env, file or OpenCode reference can rotate or disappear behind the
		// captured spec without publishing a revision.
		request.verifyAMDCredential = func(ctx context.Context) string {
			current, err := s.ResolveCredential(ctx, p.Credential)
			if err != nil {
				return "credential_unavailable"
			}
			if credentials.CredentialDigest(current) != keyDigest {
				return "identity_mismatch"
			}
			return ""
		}
	}
	// Mistral's fixed billing origins must only see the key the published
	// graph actually captured. A managed reference without its published
	// digest cannot prove that binding, and a different resolved value is a
	// replacement. Drop this revision's cached observations so a restored
	// reference cannot revive them; the generic pre-send revalidation still
	// covers a rotation during a queued read.
	if request.Vendor == "mistral" {
		keyDigest := credentials.CredentialDigest(key)
		if p.Credential.Kind == credentials.KindManagedLocal && p.CredentialDigest == "" {
			s.invalidateMistralScope(p.ID, revision)
			return amdCredentialFailure(r, "credential_unavailable")
		}
		if p.CredentialDigest != "" && p.CredentialDigest != keyDigest {
			s.invalidateMistralScope(p.ID, revision)
			return failed(r, "identity_mismatch")
		}
		// A source can rotate or disappear during a queued or actual send. The
		// post-send check in publish uses the same closure, so rows fetched
		// under the old value are never stored as current.
		request.verifyAMDCredential = func(ctx context.Context) string {
			current, err := s.ResolveCredential(ctx, p.Credential)
			if err != nil {
				return "credential_unavailable"
			}
			if credentials.CredentialDigest(current) != keyDigest {
				return "identity_mismatch"
			}
			return ""
		}
	}
	request.Identity = sha256.Sum256([]byte(key))
	request.ResolvedIdentity = request.Identity
	// A queued read re-runs every local check after both gates and before the
	// send, so a superseded or invalidated request never reaches the vendor.
	lazy := request.verifyAMDCredential
	request.Revalidate = func(ctx context.Context) string {
		if lazy != nil {
			if code := lazy(ctx); code != "" {
				return code
			}
		} else {
			current, err := s.ResolveCredential(ctx, p.Credential)
			if err != nil {
				return "credential_unavailable"
			}
			if sha256.Sum256([]byte(current)) != request.Identity {
				return "identity_mismatch"
			}
		}
		for _, check := range checks {
			if check == nil {
				continue
			}
			if code := check(ctx); code != "" {
				return code
			}
		}
		return ""
	}
	request.Read = func(ctx context.Context) Report {
		switch request.Vendor {
		case "opencode-go":
			return s.openCode(ctx, r, key)
		case "clinepass":
			return s.clinePass(ctx, r, key)
		case "zro":
			return s.zro(ctx, r, key)
		case "amd-radeon-cloud":
			return s.amdRadeon(ctx, r, key)
		case "mistral":
			return s.mistral(ctx, r, key)
		default:
			return s.commandCode(ctx, r, key)
		}
	}
	// A 429 confirmation must judge the vendor's raw observation. The manual AMD
	// display cap is not an upstream enforcement boundary and can mask a truly
	// exhausted vendor window, so only ordinary display reads receive it.
	if ConfirmsExhaustion(ctx) {
		return s.GetPrepared(ctx, request, refresh)
	}
	return projectAMDLocalLimit(s.GetPrepared(ctx, request, refresh), p.AmdDailyPtsLimit)
}

func amdCredentialFailure(r Report, code string) Report {
	if code == "credential_unavailable" {
		r.Status = "auth_required"
		r.ErrorCode = code
		return r
	}
	// A resolved replacement can be observed by the next poll at the same revision.
	return failed(r, code)
}

// GetPrepared shares the legacy cache and concurrency budget without exposing a
// raw credential. The reader deliberately receives a background-derived context:
// one caller's cancellation never aborts a read shared by other callers. A
// control caller spends one budget from admission through the closing identity
// check; the freeze's scheduled caller instead awaits the shared completion
// within its own context. Leaving detaches the caller but never the worker.
func (s *Service) GetPrepared(ctx context.Context, request ReadRequest, refresh bool) Report {
	ctx, cancel := CallerContext(ctx)
	defer cancel()
	r := s.baseReport(request)
	if request.Provider == "" || request.Read == nil {
		return failed(r, "invalid_request")
	}
	// Keep the freeze's scheduled read on the pre-Mistral unsupported path even
	// when a caller supplies the cache-identity request directly. Only the
	// explicit 429 exhaustion-confirmation marker may reach the real reader.
	if request.Vendor == "mistral" && AwaitsResult(ctx) && !ConfirmsExhaustion(ctx) {
		request.Vendor = ""
		return s.baseReport(request)
	}
	if quotaContextErr(ctx) != nil {
		return failed(r, budgetOutcome(ctx))
	}
	k := cacheKey{
		provider: request.Provider,
		revision: request.ConfigRevision,
		base:     request.BaseURL,
		vendor:   request.Vendor,
		binding:  request.BindingRevision,
		identity: request.Identity,
	}
	if request.Vendor == "amd-radeon-cloud" {
		// A manual cap change publishes a new configuration revision but does
		// not change the raw vendor snapshot. Partition by both the key digest
		// and the source reference: a replacement source resolving to the same
		// key must not inherit an old source's in-flight or cached auth failure.
		k.revision = ""
		k.amdCredentialRef = request.amdCredentialRef
	}
	ttl := 60 * time.Second
	if refresh {
		ttl = 5 * time.Second
	}
	s.mu.Lock()
	e := s.entries[k]
	if e != nil && e.done != nil && ctx.Value(backgroundSampleKey{}) == true {
		s.mu.Unlock()
		return failed(r, "queued")
	}
	// A 429 confirmation needs a vendor read that started after the triggering
	// denial. A completed entry from before it describes the account before the
	// rejection, so it is refreshed even inside the ordinary cache TTL. An
	// in-flight read is shared when it has not started yet (its real start will
	// be after this denial) or when it already started after the fence. A read
	// already on the wire before the denial cannot answer it: replacing that
	// entry starts exactly one fresh successor, and later confirmation callers
	// coalesce into that successor instead of launching another.
	confirmationFence, confirmationFenced := ExhaustionConfirmationFence(ctx)
	preFence := false
	if confirmationFenced && ConfirmsExhaustion(ctx) && e != nil && e.started <= confirmationFence {
		// A completed entry has no in-flight worker left to publish a usable
		// observation, so any start at or before the fence is refreshed. An
		// in-flight read with no modelled start is still waiting for its vendor
		// turn and will start after this denial, so it stays shareable. Only an
		// in-flight read that already reached the vendor before the denial is
		// replaced.
		preFence = e.done == nil || e.started != 0
	}
	if e == nil || preFence || (e.done == nil && s.now().Sub(e.at) >= ttl) {
		if e == nil && len(s.entries) >= maxEntries && !s.evict() {
			s.mu.Unlock()
			return failed(r, "busy")
		}
		next := &entry{done: make(chan struct{}), at: s.now()}
		if e != nil {
			next.good = e.good
			next.amdScope = e.amdScope
		} else if request.Vendor == "amd-radeon-cloud" || request.Vendor == "mistral" {
			// Fixed-origin readers share the invalidation/fenced-completion
			// machinery: an entry dropped by a changed credential must not serve
			// its late completion to an already attached caller.
			next.amdScope = &amdCacheScope{}
		}
		e = next
		s.entries[k] = e
		s.beginRead()
		go func() {
			defer s.endRead()
			s.read(k, e, request)
		}()
	}
	done := e.done
	s.mu.Unlock()
	if done != nil {
		if code := s.wait(ctx, request, k, e, done); code != "" {
			s.mu.Lock()
			r.ReadStart = e.started
			r.ReadDiscarded = e.started != 0
			s.mu.Unlock()
			return amdCredentialFailure(r, code)
		}
	}
	// A cached report or a completed shared read can outlive the resolution
	// at admission. Recheck at the common return, without holding mu.
	code := s.verify(ctx, request)
	s.mu.Lock()
	defer s.mu.Unlock()
	// Closing validation can discard quota data, not the process-local fact
	// that a read reached its vendor turn. A pre-send exit still stamps zero.
	r.ReadStart = e.started
	r.ReadDiscarded = e.started != 0
	if quotaContextErr(ctx) != nil {
		return failed(r, budgetOutcome(ctx))
	}
	if code != "" {
		s.dropStaleAMDIdentity(e, code)
		// Only reach a stale stored error once: a second caller for the same
		// identity keeps the fail-closed result instead of re-reading the source.
		if code != e.report.ErrorCode {
			if active := s.entries[k]; active != nil && active.amdScope == e.amdScope {
				s.detach(k, active)
			}
		}
		return amdCredentialFailure(r, code)
	}
	if e.amdScope != nil && e.amdScope.invalidated {
		// The source is usable again, but the detached observation is not.
		// Leave retrying to the next poll rather than spinning or stopping it.
		return failed(r, "busy")
	}
	out := clone(e.report)
	// The actual vendor-read start is process-local ordering evidence: the
	// account freeze compares it with the latest denial instead of a generation
	// captured before the read could reach its vendor turn. It never crosses the
	// wire.
	out.ReadStart = r.ReadStart
	// A sharing AMD entry may have been produced for an earlier revision.
	// Every caller receives a report stamped with its own frozen revision; the
	// stored snapshot keeps the revision of the read that produced it.
	out.ConfigRevision = request.ConfigRevision
	return out
}

// wait only revalidates near the control cap to decide if it can return a
// no-data queued answer. Rows always need a closing check after completion.
func (s *Service) wait(ctx context.Context, request ReadRequest, k cacheKey, e *entry, done <-chan struct{}) string {
	if AwaitsResult(ctx) {
		select {
		case <-done:
			return ""
		case <-ctx.Done():
			return budgetOutcome(ctx)
		}
	}
	verified := request.verifyAMDCredential == nil && request.Revalidate == nil
	var check <-chan time.Time
	if !verified {
		deadline, _ := ctx.Deadline()
		timer := time.NewTimer(time.Until(deadline) - queuedCheckLead)
		defer timer.Stop()
		check = timer.C
	}
	for {
		select {
		case <-done:
			return ""
		case <-check:
			check = nil
			if ctx.Err() == nil {
				code := s.verify(ctx, request)
				verified = quotaContextErr(ctx) == nil
				if verified && code != "" {
					s.settleRejection(k, e, code)
					return code
				}
			}
		case <-ctx.Done():
			if !verified || ctx.Err() != context.DeadlineExceeded {
				return budgetOutcome(ctx)
			}
			s.mu.Lock()
			attached := s.entries[k] == e
			s.mu.Unlock()
			if !attached {
				return "busy"
			}
			return "queued"
		}
	}
}

// settleRejection records a fail-closed answer detected while its read was
// still queued. The old rows and the entry must not outlive the identity they
// were fetched under, and no waiter may receive them.
func (s *Service) settleRejection(k cacheKey, e *entry, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropStaleAMDIdentity(e, code)
	if code != e.report.ErrorCode {
		if active := s.entries[k]; active != nil && active.amdScope == e.amdScope {
			s.detach(k, active)
		}
	}
}

// dropStaleAMDIdentity runs under mu. A source that no longer matches the
// observed account must not leave rows behind: a restored original key plus a
// later transient failure could otherwise revive them as stale data, including
// for waiters already attached to this completion.
func (s *Service) dropStaleAMDIdentity(e *entry, code string) {
	if e.amdScope == nil || (code != "identity_mismatch" && code != "credential_unavailable") {
		return
	}
	e.good = nil
	e.report.Windows = []Window{}
	e.report.Balances = []Balance{}
	e.report.Plan = nil
	e.report.UpdatedAt = nil
}

// Invalidate drops every cached scope for a provider. Detached reads still
// finish but cannot repopulate the cache or publish invalidated AMD usage.
func (s *Service) Invalidate(provider string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, e := range s.entries {
		if k.provider == provider {
			s.detach(k, e)
		}
	}
}

// A lookup failure can arrive after the provider has been reconfigured. Drop
// every key digest for the captured source, not the replacement's work.
func (s *Service) invalidateMistralScope(provider, revision string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, e := range s.entries {
		if k.provider == provider && k.vendor == "mistral" && k.revision == revision {
			s.detach(k, e)
		}
	}
}

// invalidateReference drops only the AMD scopes captured for one credential
// reference, so a changed source cannot leave its own rows behind while another
// saved account of the same provider keeps its observation.
func (s *Service) invalidateReference(ref credentials.Ref) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, e := range s.entries {
		if k.amdCredentialRef == ref {
			s.detach(k, e)
		}
	}
}

// detach runs under mu.
func (s *Service) detach(k cacheKey, e *entry) {
	if e.amdScope != nil {
		e.amdScope.invalidated = true
	}
	delete(s.entries, k)
}

// evict runs under mu and never evicts a shared request that is still running.
func (s *Service) evict() bool {
	var oldest cacheKey
	var found *entry
	for k, e := range s.entries {
		if e.done == nil && (found == nil || e.at.Before(found.at)) {
			oldest = k
			found = e
		}
	}
	if found == nil {
		return false
	}
	s.detach(oldest, found)
	return true
}

func (s *Service) read(k cacheKey, e *entry, request ReadRequest) {
	// Queueing and the vendor's saved gap are outside the send's own deadline:
	// neither holds a global slot, so a blocked or spacing vendor never delays
	// another vendor and no other caller waits behind this one's cooldown.
	gate := s.awaitVendor(request.Vendor)
	// An unsent background read owns no caller and no deadline, so it waits for
	// the shared slot for as long as other providers occupy it. Only a send that
	// actually starts takes the independent eight-second upstream deadline, and
	// that deadline begins after both gates and the pre-send check.
	s.slots <- struct{}{}
	r, sent := func() (Report, bool) {
		defer func() { <-s.slots }()
		return s.send(k, e, request)
	}()
	// Release the vendor turn before the cache lock, so publishing never clocks
	// out the next account of this or any other vendor.
	s.releaseVendor(gate, sent)
	s.publish(e, request, r, sent)
}

// send runs the pre-send checks and, when the entry is still published, the
// vendor read. The local checks are bounded separately so they cannot consume
// the send's own deadline.
func (s *Service) send(k cacheKey, e *entry, request ReadRequest) (Report, bool) {
	r := s.baseReport(request)
	// Invalidate/delete or an identity move removes the entry; a read whose
	// cache entry is no longer published is obsolete and must not reach the
	// vendor under a credential it no longer describes.
	s.mu.Lock()
	attached := s.entries[k] == e
	s.mu.Unlock()
	if !attached {
		return failed(r, "busy"), false
	}
	verifyCtx, cancelVerify := context.WithTimeout(context.Background(), queryTimeout)
	defer cancelVerify()
	code := s.verify(verifyCtx, request)
	if quotaContextErr(verifyCtx) != nil {
		return failed(r, "timeout"), false
	}
	if code != "" {
		return amdCredentialFailure(r, code), false
	}
	// Verification can race invalidation. Mark the start of the send under mu
	// so detaching during verification cannot dispatch the old request.
	s.mu.Lock()
	if s.entries[k] != e {
		s.mu.Unlock()
		return failed(r, "busy"), false
	}
	if quotaContextErr(verifyCtx) != nil {
		s.mu.Unlock()
		return failed(r, "timeout"), false
	}
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	cancelVerify()
	// Stamp only when the read is about to run, not while it waits for a turn.
	e.started = NextReadFence()
	s.mu.Unlock()
	defer cancel()
	return request.Read(ctx), true
}

// publish stores one completed background read. A credential that rotated or
// disappeared during the send discards the fetched rows, so no account's data
// is ever attributed to another.
func (s *Service) publish(e *entry, request ReadRequest, r Report, sent bool) {
	verified := true
	if sent && request.verifyAMDCredential != nil {
		verifyCtx, cancelVerify := context.WithTimeout(context.Background(), queryTimeout)
		code := request.verifyAMDCredential(verifyCtx)
		verified = quotaContextErr(verifyCtx) == nil
		cancelVerify()
		if !verified {
			r = failed(Report{}, "timeout")
		} else if code != "" {
			r = amdCredentialFailure(Report{}, code)
		}
	}
	r.Provider = request.Provider
	r.ConfigRevision = request.ConfigRevision
	r.Vendor = request.Vendor
	r.BindingRevision = request.BindingRevision
	if r.Windows == nil {
		r.Windows = []Window{}
	}
	if r.Balances == nil {
		r.Balances = []Balance{}
	}
	r.CheckedAt = s.now().UTC()
	// Freeze the raw, identity-validated observation before the cache applies
	// its stale fallback. A recorder must never persist a reused snapshot or a
	// display-only projection applied after this point.
	completed := clone(r)
	s.mu.Lock()
	observer := s.onCompletion
	if r.Status == "ready" || r.Status == "partial" {
		if r.UpdatedAt == nil {
			r.UpdatedAt = ptr(r.CheckedAt)
		}
		good := clone(r)
		e.good = &good
	} else if clearsOldData(r) {
		r.Windows = []Window{}
		r.Balances = []Balance{}
		r.Plan = nil
		r.UpdatedAt = nil
		e.good = nil
	} else if sent && verified && e.good != nil {
		statusCode, checked := r.ErrorCode, r.CheckedAt
		r = clone(*e.good)
		r.Status = "stale"
		r.ErrorCode = statusCode
		r.CheckedAt = checked
	}
	// The stale branch above copies a snapshot produced at an earlier revision.
	// Restore the revision this read was admitted for; GetPrepared restamps a
	// caller that shares an entry created by another revision.
	r.ConfigRevision = request.ConfigRevision
	e.report = clone(r)
	e.credential = request.Credential
	e.resolvedIdentity = request.ResolvedIdentity
	e.at = s.now()
	done := e.done
	e.done = nil
	close(done)
	s.mu.Unlock()
	// This is the one actual shared worker completion. Waiters may already have
	// left (including a GUI caller that timed out), and a cached/coalesced
	// return never repeats it. Every sent observation is reported so the
	// sampler can both persist ready/partial data and apply failure backoff;
	// non-ready reports never create quota history.
	if observer != nil && sent {
		observer(Completion{
			Provider:           request.Provider,
			ConfigRevision:     request.ConfigRevision,
			BaseURL:            request.BaseURL,
			Vendor:             request.Vendor,
			BindingRevision:    request.BindingRevision,
			Credential:         request.Credential,
			CredentialDigest:   request.CredentialDigest,
			ResolvedIdentity:   request.ResolvedIdentity,
			SamplingGeneration: request.SamplingGeneration,
			Report:             completed,
		})
	}
}

func clearsOldData(r Report) bool {
	if r.Status == "auth_required" || r.Status == "no_subscription" {
		return true
	}
	if r.Status == "ready" || r.Status == "partial" {
		return false
	}
	switch r.ErrorCode {
	// unsupported_currency is a Zro-owned authoritative answer: the account has
	// a real paid amount the report cannot label, so earlier USD data is no
	// longer the current billing state and must not be revived as stale.
	case "auth_required", "no_subscription", "forbidden", "identity_mismatch", "unsupported_currency":
		return true
	default:
		return false
	}
}

// SharesConfigRevisions reports whether quota entries are scoped to the account
// rather than the configuration revision so a manual AMD cap edit can reuse them.
func SharesConfigRevisions(base string) bool { return vendor(base) == "amd-radeon-cloud" }

// Supported reports whether baseURL selects one of the fixed vendor quota
// readers. It performs no I/O and never resolves a credential. The OpenDesign
// canonical base is added by the Core coordinator because its reader is bound
// to a separate login document.
func Supported(base string) bool { return vendor(base) != "" }

// Vendor reports the fixed quota reader name for baseURL, or the empty string
// when no reader is available. It is the same classification used by Get.
func Vendor(base string) string { return vendor(base) }

func vendor(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || (u.Port() != "" && u.Port() != "443") {
		return ""
	}
	path := strings.TrimSuffix(u.Path, "/")
	switch strings.ToLower(u.Hostname()) {
	case "opencode.ai":
		if path == "/zen/go/v1" {
			return "opencode-go"
		}
	case "api.commandcode.ai":
		if path == "/provider/v1" {
			return "commandcode"
		}
	case "api.cline.bot":
		if path == "/api/v1" {
			return "clinepass"
		}
	case "zro.moonmath.ai":
		if path == "/v1" {
			return "zro"
		}
	case "developer.amd.com.cn":
		// The inference base is /radeon/api/v1; /radeon/v1 is the documented
		// equivalent used by some clients. Anything else on this host is not a
		// verified quota origin.
		if path == "/radeon/api/v1" || path == "/radeon/v1" {
			return "amd-radeon-cloud"
		}
	case "api.mistral.ai":
		// Only the official Mistral inference base selects this reader. The
		// billing endpoints are fixed elsewhere, never built from this URL.
		if path == "/v1" {
			return "mistral"
		}
	}
	return ""
}

func failed(r Report, code string) Report { r.Status = "unavailable"; r.ErrorCode = code; return r }

// budgetOutcome distinguishes the caller's own cancellation from an expired
// five-second quota budget. Both fail closed, but only the former means the
// client went away.
func budgetOutcome(ctx context.Context) string {
	if errors.Is(quotaContextErr(ctx), context.DeadlineExceeded) {
		return "timeout"
	}
	return "canceled"
}

func quotaContextErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// A timer may not have delivered its cancellation yet.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func (s *Service) fetch(ctx context.Context, endpoint, key string) ([]byte, string) {
	b, code, _ := s.fetchStatus(ctx, endpoint, key)
	return b, code
}

// fetchStatus also reports the HTTP status so a reader can distinguish an
// entitlement answer from a rejected key or a transport failure.
func (s *Service) fetchStatus(ctx context.Context, endpoint, key string) ([]byte, string, int) {
	return fetchStatusWith(ctx, s.client, endpoint, key)
}

// fetchDirectStatus is fetchStatus on the no-environment-proxy client used by
// fixed vendor endpoints that receive the saved inference key.
func (s *Service) fetchDirectStatus(ctx context.Context, endpoint, key string) ([]byte, string, int) {
	return fetchStatusWith(ctx, s.directClient, endpoint, key)
}

func fetchStatusWith(ctx context.Context, client *http.Client, endpoint, key string) ([]byte, string, int) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, "network_error", 0
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, "timeout", 0
		}
		return nil, "network_error", 0
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == 401:
		return nil, "auth_required", resp.StatusCode
	case resp.StatusCode == 403:
		return nil, "no_subscription", resp.StatusCode
	case resp.StatusCode == 429:
		return nil, "rate_limited", resp.StatusCode
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return nil, "redirect_rejected", resp.StatusCode
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return nil, "upstream_error", resp.StatusCode
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, "timeout", resp.StatusCode
		}
		return nil, "network_error", resp.StatusCode
	}
	if len(b) > maxResponseBytes {
		return nil, "response_too_large", resp.StatusCode
	}
	if !utf8.Valid(b) || jsonstrict.CheckNoDuplicateKeys(b) != nil {
		return nil, "invalid_response", resp.StatusCode
	}
	return b, "", resp.StatusCode
}

func applyError(r Report, code string) Report {
	r = failed(r, code)
	if code == "auth_required" || code == "no_subscription" {
		r.Status = code
	}
	return r
}

func ptr[T any](v T) *T { return &v }
func copyPtr[T any](v *T) *T {
	if v == nil {
		return nil
	}
	return ptr(*v)
}
func cloneWindow(w Window) Window {
	w.Used = copyPtr(w.Used)
	w.Limit = copyPtr(w.Limit)
	w.Remaining = copyPtr(w.Remaining)
	w.UsedPercent = copyPtr(w.UsedPercent)
	w.Limited = copyPtr(w.Limited)
	w.ResetsAt = copyPtr(w.ResetsAt)
	w.DurationSeconds = copyPtr(w.DurationSeconds)
	w.UpdatedAt = copyPtr(w.UpdatedAt)
	w.PaygEnabled = copyPtr(w.PaygEnabled)
	if w.ByModel != nil {
		models := make([]ModelUsage, len(*w.ByModel))
		copy(models, *w.ByModel)
		w.ByModel = &models
	}
	return w
}

func clone(r Report) Report {
	r.UpdatedAt = copyPtr(r.UpdatedAt)
	if r.Plan != nil {
		p := *r.Plan
		p.ResetsAt = copyPtr(p.ResetsAt)
		p.AutoRenew = copyPtr(p.AutoRenew)
		r.Plan = &p
	}
	windows := make([]Window, len(r.Windows))
	for i := range r.Windows {
		windows[i] = cloneWindow(r.Windows[i])
	}
	r.Windows = windows
	if r.InformationalWindow != nil {
		window := cloneWindow(*r.InformationalWindow)
		r.InformationalWindow = &window
	}
	balances := make([]Balance, len(r.Balances))
	copy(balances, r.Balances)
	r.Balances = balances
	for i := range r.Balances {
		b := &r.Balances[i]
		b.Remaining = copyPtr(b.Remaining)
		b.UpdatedAt = copyPtr(b.UpdatedAt)
	}
	return r
}
