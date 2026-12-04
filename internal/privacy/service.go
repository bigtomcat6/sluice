package privacy

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
)

const (
	// maxPrepareDuration bounds one request's whole local privacy phase,
	// including queueing, model load and inference. The caller's own earlier
	// deadline still wins.
	maxPrepareDuration = 120 * time.Second
	// maxPreviewTextBytes, maxPreviewResponseBytes and maxPreviewHits are the
	// approved preview bounds.
	maxPreviewTextBytes     = 16 << 10
	maxPreviewResponseBytes = 1 << 20
	maxPreviewHits          = 512
)

// ServiceDeps binds the two fixed local detectors. A missing detector fails
// closed when selected and enabled.
type ServiceDeps struct {
	Model        ModelManager // Privacy Filter Q8
	Guard        ModelManager
	MemoryLimits MemoryLimits
}

// Service coordinates one Core instance's privacy policy, token stores, model
// operations and previews. opMu serializes every policy mutation; mu protects
// only the published token store and the repair admission gate for a short
// section and is never held across callbacks, I/O or model work.
type Service struct {
	repo   *Repository
	models map[string]ModelManager
	limits MemoryLimits

	opMu    sync.Mutex
	modelMu sync.Mutex // serializes verification through commit with artifact removal; before opMu

	mu            sync.Mutex
	store         *TokenStore
	admissionOpen bool
	closed        bool
	removing      string
	removalEpoch  map[string]uint64

	// newStore builds a token store from a derived key. It is a narrow seam for
	// a deterministic failure at the one fallible rebind step; nil uses
	// NewTokenStore. Production leaves it nil.
	newStore func(key []byte, limits MemoryLimits) (*TokenStore, error)
}

// NewService builds the instance service. A repository that is operationally
// unavailable still yields a usable control object (nil error): its document
// reports the failure and an update can repair it. Only invalid assembly and a
// canceled context are construction errors.
func NewService(ctx context.Context, repo *Repository, deps ServiceDeps) (*Service, error) {
	if ctx == nil || repo == nil {
		return nil, &Error{Code: CodeInvalidAssembly}
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, timeoutError()
		}
		return nil, &Error{Code: CodeCanceled}
	}
	s := &Service{repo: repo, limits: deps.MemoryLimits, models: map[string]ModelManager{
		ModelAstrLinkGuard: deps.Guard,
		ModelPrivacyFilter: deps.Model,
	}}
	// A usable key and a readable policy are both required for a request to be
	// masked. Any operational failure simply leaves admission closed; it is not
	// a construction failure and never turns unreadable state into "disabled".
	if repo.Inspect().Available {
		if store := s.storeFromPublishedKey(); store != nil {
			s.store = store
			s.admissionOpen = true
		}
	}
	return s, nil
}

// storeFromPublishedKey derives one token store from the currently published
// root key. It returns nil when no usable key is published.
func (s *Service) storeFromPublishedKey() *TokenStore {
	key, err := s.repo.DeriveKey("tokens")
	if err != nil {
		return nil
	}
	defer zeroBytes(key)
	store, err := NewTokenStore(key, s.limits)
	if err != nil {
		return nil
	}
	return store
}

func (s *Service) modelStatus(id string) ModelStatus {
	status := ModelStatus{Device: ModelDeviceUnknown}
	if s != nil && s.models[id] != nil {
		status = s.models[id].Status()
	}
	status.ModelID = id
	if status.Device == "" {
		status.Device = ModelDeviceUnknown
	}
	return status
}

func (s *Service) modelIdentity(id string) ModelIdentity {
	if s.models[id] == nil {
		return ModelIdentity{}
	}
	return s.models[id].ArtifactIdentity()
}

func safeDocumentWarning(code string) string {
	switch code {
	case WarningCleanupPending:
		return WarningCleanupPending
	default:
		return ""
	}
}

func (s *Service) document(snap Snapshot) PrivacyDocument {
	settings := cloneSettings(snap.Settings)
	if settings.ModelID == "" {
		settings.ModelID = ModelAstrLinkGuard
	}
	if settings.ModelEngine == "" {
		settings.ModelEngine = DefaultModelEngine
	}
	if settings.ModelEngineThreads == 0 {
		settings.ModelEngineThreads = DefaultModelEngineThreads
	}
	if settings.ModelCores == ModelCoresAll {
		// "all" is implicit and must never appear in a document.
		settings.ModelCores = ""
	}
	models := map[string]ModelStatus{
		ModelAstrLinkGuard: s.modelStatus(ModelAstrLinkGuard),
		ModelPrivacyFilter: s.modelStatus(ModelPrivacyFilter),
	}
	return PrivacyDocument{
		PrivacyVersion: PrivacyVersion,
		Revision:       snap.Revision,
		Available:      snap.Available,
		ErrorCode:      snap.ErrorCode,
		WarningCode:    safeDocumentWarning(snap.WarningCode),
		Settings:       settings,
		Categories:     Categories(),
		Model:          models[settings.ModelID],
		Models:         models,
	}
}

// Inspect returns the observed document. It never waits for a mutation.
func (s *Service) Inspect() PrivacyDocument {
	if s == nil || s.repo == nil {
		return s.document(Snapshot{ErrorCode: CodeConfigurationUnavailable})
	}
	return s.document(s.repo.Inspect())
}

// Freeze returns an immutable policy handle. A closed repair gate yields the
// unavailable handle. When the frozen settings enable the model, the fixed
// artifact identity is bound now, so a later install, removal or status change
// cannot rewrite what this handle expects.
func (s *Service) Freeze() Policy {
	if s == nil || s.repo == nil {
		return Policy{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.admissionOpen || s.store == nil {
		return Policy{}
	}
	if !s.repo.admissionOpen() {
		// A failed save closed the repository's admission even though the old
		// key and policy are still in memory. Nothing new may freeze them.
		return Policy{}
	}
	p := s.repo.Freeze()
	if p.data != nil && p.data.settings.ModelEnabled {
		// ArtifactIdentity is a documented in-memory projection: no disk, key or
		// detector work, so binding it cannot extend this short lock.
		p.model = s.modelIdentity(p.data.settings.ModelID)
	}
	return p
}

// CheckDetectorEpoch compares a frozen request policy with the published
// detector selection. Success can admit a send; it holds no lock after return
// and does not revoke a send admitted before a subsequent publication.
func (s *Service) CheckDetectorEpoch(p Policy) error {
	if p.detectorEpoch != 0 && p.detectorEpoch != s.repo.DetectorEpoch() {
		return timeoutError()
	}
	return nil
}

func (s *Service) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// isRemoving reports an artifact removal in progress. A new enable is refused
// for that window instead of waiting for a large delete to finish.
func (s *Service) isRemoving(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.removing == id
}

// Update commits one complete settings write. Enabling the local model is
// verified before the mutation lock and the revision observed for that
// verification is rechecked under it. The save itself goes through the
// approved key-preparation seam so a key repair publishes a matching token
// store at the commit point rather than failing afterwards.
func (s *Service) Update(ctx context.Context, in UpdateRequest) (PrivacyDocument, error) {
	if s == nil || s.repo == nil {
		return s.document(Snapshot{ErrorCode: CodeInvalidAssembly}), &Error{Code: CodeInvalidAssembly}
	}
	if ctx == nil {
		return s.Inspect(), &Error{Code: CodeCanceled}
	}
	if s.isClosed() {
		return s.Inspect(), unavailableReasonError(ReasonServiceNotReady)
	}
	// Check the normalized candidate's complete control document BEFORE any
	// verification, key preparation or transaction. Raw settings fitting PUT
	// does not prove the canonical settings + categories + model + warning fit
	// GET. Canonical numeric kinds, for example, gain a CUSTOM_ prefix.
	// Raw HTTP JSON can contain literal HTML-sensitive characters while the
	// canonical encoding expands them. Size refusals remain 413 at this layer,
	// rather than collapsing the encoded-budget failure into schema error 400.
	size, err := settingsRequestSize(in)
	if err != nil {
		return s.Inspect(), err
	}
	if size > MaxUpdateRequestBytes {
		return s.Inspect(), payloadTooLargeError()
	}
	current := s.repo.Inspect()
	// A legacy Save omits the engine preference and model_cores. Keep the
	// persisted values under the same revision CAS instead of resetting them.
	draft := in.Settings.InheritModelEngine(current.Settings).InheritModelCores(current.Settings)
	in.Settings = draft
	if draft.ModelID == "" {
		draft.ModelID = current.Settings.ModelID
	}
	settings, _, err := compileSettings(draft)
	if err != nil {
		return s.Inspect(), err
	}
	if err := s.checkDocumentBudget(settings); err != nil {
		return s.Inspect(), err
	}

	enabling := in.Settings.ModelEnabled
	verifyRevision := ""
	verifyRepairKey := false
	verified := false
	// Model artifacts are revalidated whenever this save could make detection
	// reachable. Verification happens only for a save the repository would
	// actually accept, so a stale base, an invalid or oversized document, a
	// repository without pinned handles, a healthy repair_key, or a repair flag
	// that disagrees with the durable requirement cannot trigger artifact I/O.
	// From an unavailable state that includes the supported retained-key or
	// settings-only recovery, which needs no repair_key but does publish
	// model_enabled and therefore must still verify.
	verifyNeeded := enabling && ctx.Err() == nil &&
		(!current.Available || !current.Settings.ModelEnabled || current.Settings.ModelID != settings.ModelID) &&
		s.repo.updateWouldProceed(in)
	if verifyNeeded {
		if s.isRemoving(settings.ModelID) {
			return s.document(current), unavailableReasonError(ReasonServiceNotReady)
		}
		s.modelMu.Lock()
		defer s.modelMu.Unlock()
		// Hold the artifact gate until commit, not the policy mutation lock.
		if s.isClosed() || s.isRemoving(settings.ModelID) {
			return s.Inspect(), unavailableReasonError(ReasonServiceNotReady)
		}
		if s.repo.Inspect().Revision != current.Revision {
			return s.Inspect(), conflictError()
		}
		if err := s.verifyModelEnable(ctx, settings.ModelID); err != nil {
			return s.document(current), err
		}
		verifyRevision = current.Revision
		verifyRepairKey = s.repo.requiresKeyRepair()
		verified = true
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.isClosed() {
		return s.Inspect(), unavailableReasonError(ReasonServiceNotReady)
	}
	if enabling && s.isRemoving(settings.ModelID) {
		return s.Inspect(), unavailableReasonError(ReasonServiceNotReady)
	}
	if verified {
		latest := s.repo.Inspect()
		if latest.Revision != verifyRevision {
			// A removal or any other save landed between verification and the
			// mutation lock. The caller's base is stale; refuse rather than
			// enabling against artifacts that may have just been deleted.
			return s.document(latest), conflictError()
		}
		if !latest.Available && s.repo.requiresKeyRepair() != verifyRepairKey {
			// The recovery state changed while the artifacts were verified, so
			// the verified key decision no longer applies to this save.
			return s.document(latest), conflictError()
		}
	}
	snap, err := s.repo.updateWithKeyPreparation(ctx, in, s.prepareKeyChange)
	return s.document(snap), err
}

func (s *Service) verifyModelEnable(ctx context.Context, id string) error {
	model := s.models[id]
	if model == nil {
		return unavailableReasonError(ReasonDetectorNotReady)
	}
	if err := model.Verify(ctx); err != nil {
		return modelOperationError(err)
	}
	return nil
}

func (s *Service) checkDocumentBudget(settings Settings) error {
	projected := s.Inspect()
	projected.Settings = settings
	projected.Revision = strings.Repeat("r", 32)
	projected.Available = false
	projected.ErrorCode = CodeConfigurationUnavailable
	projected.WarningCode = WarningCleanupPending
	// Backend progress can change concurrently: reserve its fixed safe token
	// bounds and widest nonnegative integer states, not today's smaller values.
	for id := range projected.Models {
		projected.Models[id] = ModelStatus{
			ModelID: id, Device: ModelDeviceUnknown,
			OperationID: strings.Repeat("r", 128), ErrorCode: strings.Repeat("e", 128),
			Done: math.MaxInt64, Total: math.MaxInt64, Size: math.MaxInt64,
			Waiting: math.MaxInt, LoadMS: math.MaxInt,
			FailureCount: math.MaxInt, BackoffUntilMS: math.MaxInt64,
		}
	}
	projected.Model = projected.Models[settings.ModelID]
	encoded, err := json.Marshal(projected)
	if err != nil || len(encoded) > MaxDocumentResponseBytes {
		return payloadTooLargeError()
	}
	return nil
}

// discardCandidate zeroes a store that never reached the commit point.
func discardCandidate(store *TokenStore) {
	if store != nil {
		store.destroy()
	}
}

// prepareKeyChange is the Task 1/Task 10 preparation consumer. It runs while
// the repository's update lock is held, with a borrowed candidate tokens key
// that the repository zeroes on return. It never uses the repository mutation
// lock or the service mutation lock for slow work.
func (s *Service) prepareKeyChange(ctx context.Context, tokenKey []byte, keyChanged bool) (func(), func(), error) {
	if s == nil || s.repo == nil {
		return nil, nil, &Error{Code: CodeInvalidAssembly}
	}
	if ctx == nil {
		return nil, nil, &Error{Code: CodeCanceled}
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, timeoutError()
		}
		return nil, nil, &Error{Code: CodeCanceled}
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, nil, unavailableReasonError(ReasonServiceNotReady)
	}
	need := keyChanged || s.store == nil || !s.admissionOpen
	if !need {
		s.mu.Unlock()
		// A healthy settings-only save changes no key material; the published
		// store stays exactly as it is.
		return func() {}, func() {}, nil
	}
	// Close repair admission before any fallible work. Freeze and Prepare see
	// the closed gate until the publish callback opens it at the commit point.
	s.admissionOpen = false
	s.mu.Unlock()

	// Cache fencing needs no key. It runs before the candidate store exists, so
	// a queued old-generation write can never be adopted by the new store.
	for _, id := range []string{ModelAstrLinkGuard, ModelPrivacyFilter} {
		if model := s.models[id]; model != nil {
			if err := model.ResetCache(ctx); err != nil {
				return nil, nil, modelOperationError(err)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, timeoutError()
		}
		return nil, nil, &Error{Code: CodeCanceled}
	}

	key := append([]byte(nil), tokenKey...)
	build := s.newStore
	if build == nil {
		build = NewTokenStore
	}
	candidate, err := build(key, s.limits)
	zeroBytes(key)
	if err != nil || candidate == nil || candidate.tokenStoreState == nil {
		// A build that returned a partial store still must not retain key
		// material past the failed preparation.
		discardCandidate(candidate)
		return nil, nil, normalizePrepareError(err)
	}

	var pending = candidate
	publish := func() {
		s.mu.Lock()
		next := pending
		if next == nil {
			s.mu.Unlock()
			return
		}
		pending = nil
		if s.closed {
			s.mu.Unlock()
			discardCandidate(next)
			return
		}
		s.store = next
		s.admissionOpen = true
		s.mu.Unlock()
	}
	abortFn := func() {
		s.mu.Lock()
		next := pending
		pending = nil
		s.mu.Unlock()
		discardCandidate(next)
	}
	return publish, abortFn, nil
}

// cachedReuse returns the other built-in detector as a cache-only result source
// for a request whose frozen selection is currentID. It never loads that
// detector, starts its helper or enters its queue; Available is the handoff
// fence for a concurrent removal, artifact deletion or identity change.
func (s *Service) cachedReuse(currentID string) (ReuseSource, bool) {
	if s == nil {
		return ReuseSource{}, false
	}
	other := ModelAstrLinkGuard
	if currentID == ModelAstrLinkGuard {
		other = ModelPrivacyFilter
	}
	model := s.models[other]
	if model == nil {
		return ReuseSource{}, false
	}
	finder, ok := model.(CachedFinder)
	if !ok {
		return ReuseSource{}, false
	}
	identity := model.ArtifactIdentity()
	if identity == (ModelIdentity{}) {
		return ReuseSource{}, false
	}
	return ReuseSource{
		Identity: identity,
		Finder:   finder,
		Available: func(proof CachedProof) bool {
			epoch, eligible := s.reuseRemovalState(other)
			if !eligible || model.ArtifactIdentity() != identity {
				return false
			}
			var current bool
			if verifier, ok := model.(CachedReuseVerifier); ok {
				current = verifier.CachedReuseCurrent(proof)
			} else {
				current = model.Status().Installed
			}
			// A service removal claims its slot before it can fence the backend.
			// Bracket the backend decision so the slot stayed unclaimed without
			// holding the service lock through artifact I/O.
			after, eligible := s.reuseRemovalState(other)
			return current && eligible && after == epoch
		},
	}, true
}

func (s *Service) reuseRemovalState(id string) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.removalEpoch[id], !s.closed && s.removing != id
}

// Prepare masks one final Chat request body with the frozen policy and the
// current published token store. It returns a non-nil Prepared on every path; a
// failed or blocked request can never dispatch.
func (s *Service) Prepare(ctx context.Context, p Policy, meta RequestMeta, body json.RawMessage) (*Prepared, error) {
	return s.PrepareProtocol(ctx, p, meta, protocol.OpenAIChat, body)
}

// PrepareProtocol is Prepare for a native request's semantic slots. It uses the
// same frozen policy, provider exception, token store and Prepared lifecycle.
func (s *Service) PrepareProtocol(ctx context.Context, p Policy, meta RequestMeta, id protocol.ID, body json.RawMessage) (*Prepared, error) {
	start := time.Now()
	prep := &Prepared{stats: ProcessingStats{ModelArtifact: p.ModelArtifact()}}
	fail := func(err error) (*Prepared, error) {
		prep.stats.Masking = time.Since(start)
		return prep, err
	}
	if s == nil || s.repo == nil {
		return fail(&Error{Code: CodeInvalidAssembly})
	}
	if ctx == nil {
		return fail(&Error{Code: CodeCanceled})
	}
	s.mu.Lock()
	store, openAdmission, closed := s.store, s.admissionOpen, s.closed
	s.mu.Unlock()
	if closed {
		return fail(unavailableReasonError(ReasonServiceNotReady))
	}
	if !openAdmission || store == nil {
		// A service that never published a store fails for repository state;
		// a temporarily closed admission over an admitting repository is the
		// service's own pre-commit window.
		if !s.repo.admissionOpen() {
			return fail(unavailableReasonError(ReasonRepositoryNotAdmitting))
		}
		return fail(unavailableReasonError(ReasonServiceNotReady))
	}
	// A save that failed before its commit point leaves the repository
	// unavailable even though the old key and policy are still in memory. New
	// requests fail closed; a request prepared before that failure keeps its own
	// Prepared, store and lease.
	if !s.repo.admissionOpen() {
		return fail(unavailableReasonError(ReasonRepositoryNotAdmitting))
	}
	// Freeze returns a zero handle for an unavailable service or repository, so
	// those concrete states above win. A zero handle over a fully admitting
	// service is the caller's absent policy.
	if p.data == nil {
		return fail(unavailableReasonError(ReasonPolicyAbsent))
	}

	limits := requestbudget.LimitsFrom(ctx)
	if err := limits.ReserveMeasured(int64(len(body))); err != nil {
		return fail(budgetRefusal(err))
	}
	if !utf8.Valid(body) {
		return fail(invalidError())
	}
	// The shared JSON boundary precedes media inspection. An ambiguous body
	// must not become a way around either the size bound or the media rule.
	if err := jsonstrict.CheckNoDuplicateKeys(body); err != nil {
		if errors.Is(err, jsonstrict.ErrTooLarge) {
			return fail(payloadTooLargeError())
		}
		return fail(invalidError())
	}
	// The final effective body is audited before the provider exemption and
	// before Engine's Enabled early return. Neither can grant media permission.
	opaqueMedia, sealedReasoning, err := inspectRequestPrivacyCached(protocol.RequestAuditCacheFrom(ctx), p, id, body, limits.HardCapLimit())
	if err != nil {
		return fail(err)
	}

	if p.data.settings.Enabled && providerExempt(p.data.settings, meta) {
		// An actual, listed provider at a literal local/private address is not
		// scanned. The body is copied unchanged and there is intentionally no
		// restoration handle because nothing was replaced.
		prep.opaqueMedia, prep.sealedReasoning = opaqueMedia, sealedReasoning
		prep.body = append(json.RawMessage(nil), body...)
		prep.stats.Masking = time.Since(start)
		return prep, nil
	}

	phase, cancel := context.WithTimeout(ctx, maxPrepareDuration)
	defer cancel()
	engine := NewEngine(store, s.models[p.data.settings.ModelID])
	engine.checkDetectorEpoch = s.CheckDetectorEpoch
	if p.data.settings.ModelEnabled {
		if source, ok := s.cachedReuse(p.data.settings.ModelID); ok {
			engine = engine.WithCachedReuse(source)
		}
	}
	out, err := engine.MaskProtocolJSON(
		phase, p, Scope{SessionHMAC: meta.SessionHMAC, LinkID: meta.LinkID, VibeAttribution: meta.VibeAttribution}, id, body, RequestPriority)
	if out == nil {
		return fail(unavailableError())
	}
	// Masking is the whole local phase measured from admission to return,
	// including rules, verification, queueing, load and inference. ModelWait is
	// the measured queue wait Engine already recorded.
	out.stats.Masking = time.Since(start)
	return out, err
}

// Preview masks one draft text without touching published request state. It
// uses a temporary independent token store, never publishes known values, never
// writes a record and never starts a download.
func (s *Service) Preview(ctx context.Context, in PreviewRequest) (PreviewResult, error) {
	if s == nil || s.repo == nil {
		return PreviewResult{}, &Error{Code: CodeInvalidAssembly}
	}
	if ctx == nil {
		return PreviewResult{}, &Error{Code: CodeCanceled}
	}
	if s.isClosed() {
		return PreviewResult{}, unavailableReasonError(ReasonServiceNotReady)
	}
	if in.BaseRevision == "" {
		return PreviewResult{}, invalidError()
	}
	if len(in.Text) > maxPreviewTextBytes {
		return PreviewResult{}, payloadTooLargeError()
	}
	if !utf8.ValidString(in.Text) {
		return PreviewResult{}, invalidError()
	}
	snap := s.repo.Inspect()
	if in.BaseRevision != snap.Revision {
		return PreviewResult{}, conflictError()
	}
	if !snap.Available {
		return PreviewResult{}, unavailableReasonError(ReasonRepositoryNotAdmitting)
	}

	settings := snap.Settings
	if in.Settings != nil {
		settings = in.Settings.InheritModelEngine(snap.Settings).InheritModelCores(snap.Settings)
		if settings.ModelID == "" {
			settings.ModelID = snap.Settings.ModelID
		}
	}
	compiled, data, err := compileSettings(settings)
	if err != nil {
		return PreviewResult{}, invalidError()
	}
	policy := Policy{revision: snap.Revision, data: data}
	if compiled.ModelEnabled {
		policy.model = s.modelIdentity(compiled.ModelID)
	}

	key, err := s.repo.DeriveKey("tokens")
	if err != nil {
		return PreviewResult{}, unavailableReasonError(ReasonRepositoryNotAdmitting)
	}
	store, err := NewTokenStore(key, s.limits)
	zeroBytes(key)
	if err != nil {
		return PreviewResult{}, unavailableReasonError(ReasonServiceNotReady)
	}
	defer discardCandidate(store)

	body, err := json.Marshal(struct {
		Content string `json:"content"`
	}{Content: in.Text})
	if err != nil {
		return PreviewResult{}, invalidError()
	}
	phase, cancel := context.WithTimeout(ctx, maxPrepareDuration)
	defer cancel()
	engine := NewEngine(store, s.models[compiled.ModelID])
	prep, err := engine.MaskJSON(phase, policy, Scope{SessionHMAC: "preview"}, body, PreviewPriority)
	if prep == nil {
		return PreviewResult{}, unavailableReasonError(ReasonServiceNotReady)
	}
	defer prep.Close()
	if err != nil {
		return PreviewResult{}, err
	}

	var masked struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(prep.Body(), &masked); err != nil {
		return PreviewResult{}, unavailableError()
	}
	hits := prep.Hits()
	truncated := false
	if len(hits) > maxPreviewHits {
		hits = hits[:maxPreviewHits]
		truncated = true
	}
	result := PreviewResult{
		Text:       masked.Content,
		Hits:       hits,
		Simulation: !snap.Settings.Enabled,
		Truncated:  truncated,
	}
	encoded, err := json.Marshal(result)
	if err != nil || len(encoded) > maxPreviewResponseBytes {
		return PreviewResult{}, payloadTooLargeError()
	}
	return result, nil
}

// StartDownload creates or reports the target model's installation operation.
// It never enables a model.
func (s *Service) StartDownload(cmd ModelCommand) (DownloadReceipt, error) {
	if s == nil || s.repo == nil {
		return DownloadReceipt{}, &Error{Code: CodeInvalidAssembly}
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	id, err := cmd.target(s.repo.Inspect().Revision)
	if err != nil {
		return DownloadReceipt{}, err
	}
	if s.isClosed() {
		return DownloadReceipt{}, unavailableReasonError(ReasonServiceNotReady)
	}
	model := s.models[id]
	if model == nil {
		return DownloadReceipt{}, unavailableReasonError(ReasonDetectorNotReady)
	}
	receipt, err := model.StartDownload()
	if err != nil {
		return DownloadReceipt{}, modelOperationError(err)
	}
	return receipt, nil
}

// CancelDownload stops the current download and keeps its safe resume part.
func (s *Service) CancelDownload(cmd ModelCommand) (ModelStatus, error) {
	if s == nil || s.repo == nil {
		return ModelStatus{}, &Error{Code: CodeInvalidAssembly}
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	id, err := cmd.target(s.repo.Inspect().Revision)
	if err != nil {
		return ModelStatus{}, err
	}
	if s.isClosed() {
		return ModelStatus{}, unavailableError()
	}
	if model := s.models[id]; model != nil {
		model.CancelDownload()
	}
	return s.modelStatus(id), nil
}

func (cmd ModelCommand) target(revision string) (string, error) {
	id := cmd.ModelID
	if id == "" {
		id = ModelPrivacyFilter
	}
	if !ValidModelID(id) {
		return "", invalidError()
	}
	if cmd.BaseRevision != "" && cmd.BaseRevision != revision {
		return "", conflictError()
	}
	return id, nil
}

// RemoveModel durably closes the model option before deleting its artifacts
// if the target is selected and enabled. An inactive removal does not save.
func (s *Service) RemoveModel(ctx context.Context, cmd ModelCommand) (ModelStatus, error) {
	if s == nil || s.repo == nil {
		return ModelStatus{}, &Error{Code: CodeInvalidAssembly}
	}
	if ctx == nil {
		return ModelStatus{}, &Error{Code: CodeCanceled}
	}
	id, err := cmd.target(s.repo.Inspect().Revision)
	if err != nil {
		return ModelStatus{}, err
	}
	if err := ctx.Err(); err != nil {
		return ModelStatus{}, modelOperationError(err)
	}

	s.mu.Lock()
	if s.closed || s.removing != "" {
		s.mu.Unlock()
		return ModelStatus{}, unavailableReasonError(ReasonServiceNotReady)
	}
	// Claim the single removal slot before waiting for the mutation lock so a
	// concurrent remove or enable is refused immediately rather than blocking
	// behind a large delete.
	s.removing = id
	if s.removalEpoch == nil {
		s.removalEpoch = make(map[string]uint64, len(s.models))
	}
	s.removalEpoch[id]++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.removing = ""
		s.mu.Unlock()
	}()

	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.isClosed() {
		return ModelStatus{}, unavailableReasonError(ReasonServiceNotReady)
	}

	snap := s.repo.Inspect()
	if _, err := cmd.target(snap.Revision); err != nil {
		return ModelStatus{}, err
	}
	if err := ctx.Err(); err != nil {
		return ModelStatus{}, modelOperationError(err)
	}
	if !snap.Available {
		// The durable policy cannot be confirmed. Deleting artifacts now could
		// leave a committed model_enabled=true pointing at nothing, so removal
		// fails closed and the control surface stays repairable.
		return ModelStatus{}, unavailableReasonError(ReasonRepositoryNotAdmitting)
	}
	if snap.Settings.ModelEnabled && snap.Settings.ModelID == id {
		settings := cloneSettings(snap.Settings)
		settings.ModelEnabled = false
		if err := s.checkDocumentBudget(settings); err != nil {
			return ModelStatus{}, err
		}
		// The service already holds opMu, so this is the repository seam
		// directly rather than a recursive Service.Update.
		if _, err := s.repo.updateWithKeyPreparation(ctx, UpdateRequest{
			BaseRevision: snap.Revision,
			Settings:     settings,
		}, s.prepareKeyChange); err != nil {
			return ModelStatus{}, err
		}
	}
	if model := s.models[id]; model != nil {
		if err := model.Remove(ctx); err != nil {
			return ModelStatus{}, modelOperationError(err)
		}
	}
	return s.modelStatus(id), nil
}

// Close refuses new privacy work, then stops and joins the detector. Frozen
// requests keep their own engine, store and leases.
func (s *Service) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.admissionOpen = false
	s.mu.Unlock()
	var errs []error
	for _, id := range []string{ModelAstrLinkGuard, ModelPrivacyFilter} {
		if model := s.models[id]; model != nil {
			errs = append(errs, modelOperationError(model.Close(ctx)))
		}
	}
	return errors.Join(errs...)
}

// modelOperationError projects a model-layer failure onto the approved fixed
// error categories. It never keeps an arbitrary error text.
func modelOperationError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return timeoutError()
	}
	if errors.Is(err, context.Canceled) {
		return &Error{Code: CodeCanceled}
	}
	var privacyErr *Error
	if errors.As(err, &privacyErr) && privacyErr != nil {
		switch privacyErr.Code {
		case CodeCanceled, CodeTimeout, CodeInvalid, CodeConfigurationUnavailable:
			return &Error{Code: privacyErr.Code, reason: privacyErr.reason}
		}
	}
	// An arbitrary model-layer failure is a detector failure, never a
	// configuration-read claim.
	return unavailableReasonError(ReasonDetectorFailure)
}

// providerExempt reports whether the frozen settings exempt this request's
// actual provider. Membership is exact and the address must be a literal
// local/private one; no DNS lookup is performed and anything undecidable fails
// toward scanning.
func providerExempt(settings Settings, meta RequestMeta) bool {
	if meta.ProviderID == "" || meta.BaseURL == "" {
		return false
	}
	listed := false
	for _, provider := range settings.UnmaskedProviders {
		if provider == meta.ProviderID {
			listed = true
			break
		}
	}
	if !listed {
		return false
	}
	return literalPrivateBaseURL(meta.BaseURL)
}

func literalPrivateBaseURL(raw string) bool {
	if raw == "" || strings.ContainsRune(raw, 0) {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed == nil || parsed.Opaque != "" || parsed.Host == "" || parsed.User != nil {
		return false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
	default:
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if host == "" || strings.ContainsRune(host, '%') {
		// An IPv6 zone makes the literal undecidable here; keep masking.
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".local") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate()
}
