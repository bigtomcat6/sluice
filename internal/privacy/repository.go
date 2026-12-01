package privacy

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
)

const (
	privacyDocumentVersion = 1
	keyDerivationDomain    = "local-llm-router/privacy/v1/"
)

// RepositoryOptions may inject the clock and deterministic file seams. Model
// state is deliberately not accepted here; the instance service verifies and
// binds model identity after freezing a policy.
type RepositoryOptions struct {
	Now func() time.Time
	// BeforeBarrier observes or fails a directory barrier; returning nil still
	// executes the native barrier. It cannot grant authority or skip durability.
	// ancestor distinguishes link confirmation from transaction publication.
	BeforeBarrier func(root *os.Root, ancestor bool) error
	// BeforeMarkerRemove is a deterministic post-commit cleanup failure seam.
	// A successful observation still executes the real unlink. Production nil.
	BeforeMarkerRemove func() error
	// OnPolicyPublished runs once a new settings document is durable and its
	// snapshot — including the detector-selection epoch — is already visible to
	// Freeze. The callback adopts that epoch on both detectors, detaches older
	// waiting real requests, and only then notifies them. It must not fail,
	// reenter an update or observe an uncommitted candidate.
	OnPolicyPublished func(Settings, uint64)

	// DurableAncestor is the caller-provisioned, durably persistent and pinned
	// directory that contains stateDir. Task 1 takes an independent handle and
	// only confirms directory entries below this explicit anchor.
	DurableAncestor *os.Root

	fs *repositoryFS
}

// Repository owns the private settings document, root HMAC key and the one
// committed policy pointer. All mutable state is guarded by mu.
type Repository struct {
	// updateMu serializes whole updates. mu only protects published state and
	// is never held while preparing candidates, invoking callbacks or waiting
	// on external work.
	updateMu sync.Mutex
	mu       sync.Mutex

	stateDir string
	root     *os.Root
	ancestor *os.Root
	fs       *repositoryFS
	now      func() time.Time

	settings       Settings
	revision       string
	available      bool
	errorCode      string
	warningCode    string
	needsKeyRepair bool
	key            []byte
	policy         *policyData
	// detectorEpoch is monotonic and published with the settings snapshot. It
	// starts at one and advances only when a committed save changes the
	// selected detector, including a switch away and back. Freeze returns it
	// with the matching settings so a request's detector binding cannot straddle
	// two publications.
	detectorEpoch uint64
	onPublished   func(Settings, uint64)
}

// Close releases the instance's pinned handles after its service has joined.
func (r *Repository) Close() error {
	if r == nil {
		return nil
	}
	r.updateMu.Lock()
	defer r.updateMu.Unlock()
	r.mu.Lock()
	r.available = false
	r.policy = nil
	zeroBytes(r.key)
	r.key = nil
	root, ancestor := r.root, r.ancestor
	r.root, r.ancestor = nil, nil
	r.mu.Unlock()
	failed := false
	if root != nil {
		failed = root.Close() != nil
	}
	if ancestor != nil {
		failed = ancestor.Close() != nil || failed
	}
	if failed {
		return unavailableError()
	}
	return nil
}

// ConfirmDurableAncestorLink lets app confirm its private application directory
// below an explicitly provisioned OS container using the same native barriers.
func ConfirmDurableAncestorLink(parent, root *os.Root, opts RepositoryOptions) error {
	if parent == nil || root == nil {
		return unavailableError()
	}
	if confirmDurableAncestor(root, parent, root.Name(), repositoryFilesystem(opts)) != nil {
		return unavailableError()
	}
	return nil
}

type privacyDocument struct {
	Version  int      `json:"version"`
	Revision string   `json:"revision"`
	Settings Settings `json:"settings"`
}

// OpenRepository opens and pins stateDir, then strictly loads both private
// files. Operational read, key or permission failures return a non-nil
// unavailable repository and nil error so Core can keep the control surface
// repairable without interpreting unreadable state as disabled.
func OpenRepository(stateDir string, opts RepositoryOptions) (*Repository, error) {
	if strings.TrimSpace(stateDir) == "" || strings.ContainsRune(stateDir, 0) ||
		filepath.Clean(stateDir) == "." {
		return nil, &Error{Code: CodeInvalidAssembly}
	}
	absolute, err := filepath.Abs(stateDir)
	if err != nil {
		return unavailableRepository(stateDir, opts), nil
	}
	repo := unavailableRepository(absolute, opts)
	anchor, err := openDurableAncestor(opts.DurableAncestor)
	if err != nil {
		return repo, nil
	}
	repo.ancestor = anchor
	rel, err := relativeToAncestor(anchor, absolute)
	if err != nil {
		repo.closeHandles()
		return repo, nil
	}
	if err := verifyNoSymlinkComponents(anchor, rel); err != nil {
		repo.closeHandles()
		return repo, nil
	}
	// Provision missing components relative to the pinned anchor. The earlier
	// path check is only a fast rejection; the anchored mkdir is what prevents a
	// parent swap from creating directories outside the durable container.
	if err := provisionPrivatePath(anchor, rel, repo.fs.beforeCreateDir); err != nil {
		repo.closeHandles()
		return repo, nil
	}
	root, err := os.OpenRoot(absolute)
	if err != nil {
		return repo, nil
	}
	repo.root = root
	if err := verifyPinnedRoot(root, absolute); err != nil {
		repo.closeHandles()
		return repo, nil
	}
	if _, err := validateDurableAncestor(root, anchor, absolute); err != nil {
		repo.closeHandles()
		return repo, nil
	}
	// Confirm the directory entries created below the explicit anchor once for
	// this open. A failure here keeps an unavailable repository for repair and
	// has not renamed any final data file.
	if err := confirmDurableAncestor(root, anchor, absolute, repo.fs); err != nil {
		return repo, nil
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	repo.loadLocked()
	return repo, nil
}

// closeHandles drops pinned handles whose identity or containment was already
// rejected. They cannot be used for a repair, so retaining them would only leak
// descriptors.
func (r *Repository) closeHandles() {
	if r.root != nil {
		_ = r.root.Close()
		r.root = nil
	}
	if r.ancestor != nil {
		_ = r.ancestor.Close()
		r.ancestor = nil
	}
}

func repositoryFilesystem(opts RepositoryOptions) *repositoryFS {
	fs := mergeRepositoryFS(opts.fs)
	if opts.BeforeMarkerRemove != nil {
		remove := fs.remove
		fs.remove = func(root *os.Root, name string) error {
			if name == privateRepairName {
				if err := opts.BeforeMarkerRemove(); err != nil {
					return err
				}
			}
			return remove(root, name)
		}
	}
	if opts.BeforeBarrier != nil {
		dataBarrier, ancestorBarrier := fs.syncDir, fs.syncAncestor
		fs.syncDir = func(root *os.Root) error {
			if err := opts.BeforeBarrier(root, false); err != nil {
				return err
			}
			return dataBarrier(root)
		}
		fs.syncAncestor = func(root *os.Root) error {
			if err := opts.BeforeBarrier(root, true); err != nil {
				return err
			}
			return ancestorBarrier(root)
		}
	}
	return fs
}

func unavailableRepository(stateDir string, opts RepositoryOptions) *Repository {
	repo := &Repository{
		stateDir:       stateDir,
		fs:             repositoryFilesystem(opts),
		now:            opts.Now,
		revision:       "unavailable",
		available:      false,
		errorCode:      CodeConfigurationUnavailable,
		needsKeyRepair: true,
		settings:       Settings{ModelID: ModelAstrLinkGuard, ModelEngine: DefaultModelEngine, ModelEngineThreads: DefaultModelEngineThreads},
		detectorEpoch:  1,
		onPublished:    opts.OnPolicyPublished,
	}
	if repo.now == nil {
		repo.now = time.Now
	}
	return repo
}

// Inspect returns an immutable, deep-copied snapshot.
func (r *Repository) Inspect() Snapshot {
	if r == nil {
		return Snapshot{Available: false, ErrorCode: CodeConfigurationUnavailable}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotLocked()
}

// admissionOpen reports whether the durable policy and key are both currently
// usable. It is a short published-state read and performs no I/O.
func (r *Repository) admissionOpen() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.available && r.root != nil && r.ancestor != nil && len(r.key) == privacyKeyBytes && r.policy != nil
}

// compileUpdateRequest applies the fixed pre-artifact request checks (encoded
// size bound and settings compilation) and returns the compiled policy. It
// performs no I/O and touches no repository state, so it is shared with the
// service's "would this save even be attempted" decision.
func compileUpdateRequest(in UpdateRequest) (Settings, *policyData, error) {
	if size, err := settingsRequestSize(in); err != nil || size > MaxUpdateRequestBytes {
		return Settings{}, nil, invalidError()
	}
	settings, policy, err := compileSettings(in.Settings)
	if err != nil {
		return Settings{}, nil, invalidError()
	}
	return settings, policy, nil
}

// requiresKeyRepair reports whether the next update from the current state
// must rotate the root key. A retained-key or settings-only recovery reports
// false, so the service can verify a model enable without demanding an
// unneeded repair_key. It is a short published-state read with no I/O.
func (r *Repository) requiresKeyRepair() bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.needsKeyRepair
}

// updateWouldProceed reports whether updateWithKeyPreparation would get past
// its pre-artifact validation for this request: settings shape and size,
// compare-and-swap revision, pinned handles, and repair-key agreement. It
// exists so the instance service does not run artifact verification for a save
// the repository is going to refuse anyway. It performs no I/O, changes no
// state, and is not a reservation: the update repeats every check.
func (r *Repository) updateWouldProceed(in UpdateRequest) bool {
	if r == nil {
		return false
	}
	if _, _, err := compileUpdateRequest(in); err != nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if in.BaseRevision != r.revision || r.root == nil || r.ancestor == nil {
		return false
	}
	if r.available {
		return !in.RepairKey
	}
	return in.RepairKey == r.needsKeyRepair
}

// Freeze returns an immutable policy handle. A repository that has closed
// admission returns an unavailable handle with no policy data; it never turns
// unreadable or failed state into the disabled defaults.
func (r *Repository) Freeze() Policy {
	if r == nil {
		return Policy{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return Policy{revision: r.revision, data: r.policy, detectorEpoch: r.detectorEpoch}
}

// DetectorEpoch reports the currently published detector-selection epoch. It is
// a short published-state read with no I/O, so a detector can use it to fence a
// frozen request without waiting for the publication callback to run.
func (r *Repository) DetectorEpoch() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.detectorEpoch
}

// detectorSelectionChanged reports whether two published settings select a
// different detector. A disabled model selects none, so its stored preference
// does not matter.
func detectorSelectionChanged(before, after Settings) bool {
	if before.ModelEnabled != after.ModelEnabled {
		return true
	}
	if !after.ModelEnabled {
		return false
	}
	return before.ModelID != after.ModelID
}

// Update validates and compiles the complete settings and delegates to the
// package-private preparation path with no candidate callbacks.
func (r *Repository) Update(ctx context.Context, in UpdateRequest) (Snapshot, error) {
	return r.updateWithKeyPreparation(ctx, in, nil)
}

// updateWithKeyPreparation is the Task 1/Task 10 boundary. It serializes whole
// updates with updateMu, keeps mu for short published-state access only, runs
// prepare and the returned callbacks outside mu, and reaches exactly one of
// publish (at the durable commit point C) or abort (on a pre-C failure).
func (r *Repository) updateWithKeyPreparation(ctx context.Context, in UpdateRequest, prepare func(ctx context.Context, tokenKey []byte, keyChanged bool) (publish func(), abort func(), err error)) (Snapshot, error) {
	if ctx == nil {
		return r.Inspect(), &Error{Code: CodeCanceled}
	}
	if ctx.Err() != nil {
		return r.Inspect(), &Error{Code: CodeCanceled}
	}
	settings, policy, err := compileUpdateRequest(in)
	if err != nil {
		return r.Inspect(), err
	}

	r.updateMu.Lock()
	defer r.updateMu.Unlock()

	r.mu.Lock()
	before := r.snapshotLocked()
	if ctx.Err() != nil {
		r.mu.Unlock()
		return before, &Error{Code: CodeCanceled}
	}
	if in.BaseRevision != before.Revision {
		r.mu.Unlock()
		return before, conflictError()
	}
	if in.Settings.modelEngineOmitted || in.Settings.modelEngineThreadsOmitted || in.Settings.modelCoresOmitted {
		// Recompile only after the base revision matched: a legacy partial write
		// keeps the persisted preference, and a stale request still gets its
		// conflict without inspecting or rewriting it.
		in.Settings = in.Settings.InheritModelEngine(before.Settings).InheritModelCores(before.Settings)
		settings, policy, err = compileUpdateRequest(in)
		if err != nil {
			r.mu.Unlock()
			return before, err
		}
	}
	if settings.ModelID == "" {
		settings.ModelID = before.Settings.ModelID
		policy.settings.ModelID = settings.ModelID
	}
	if r.root == nil || r.ancestor == nil {
		snap := r.markUnavailable(before.Revision, r.needsKeyRepair)
		r.mu.Unlock()
		return snap, unavailableReasonError(ReasonRepositoryNotAdmitting)
	}
	available := r.available
	needsKeyRepair := r.needsKeyRepair
	warningPending := r.warningCode == WarningCleanupPending
	retainedKey := append([]byte(nil), r.key...)
	root, ancestor, stateDir := r.root, r.ancestor, r.stateDir
	r.mu.Unlock()
	defer zeroBytes(retainedKey)

	fail := func(needsKey bool, err error) (Snapshot, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.markUnavailable(before.Revision, needsKey), err
	}

	if err := verifyPinnedRoot(root, stateDir); err != nil {
		return fail(needsKeyRepair, err)
	}
	if _, err := validateDurableAncestor(root, ancestor, stateDir); err != nil {
		return fail(needsKeyRepair, err)
	}
	marker, markerExists, err := readRepairMarker(root)
	if err != nil {
		return fail(needsKeyRepair, err)
	}

	repairKey := needsKeyRepair
	if available {
		if in.RepairKey {
			return before, &Error{Code: CodeRepairKeyNotAllowed}
		}
		// The live process knows a marker left by its own committed save with a
		// pending cleanup warning. A new process never gets this fact; it sees a
		// marker on load and stays unavailable.
		if markerExists && !warningPending {
			needsKey := marker.Kind == repairKindKey || len(retainedKey) != privacyKeyBytes
			return fail(needsKey, unavailableError())
		}
	} else {
		if markerExists && marker.Kind == repairKindKey {
			repairKey = true
		}
		if repairKey && !in.RepairKey {
			return before, repairKeyRequiredError()
		}
		if !repairKey && in.RepairKey {
			return before, &Error{Code: CodeRepairKeyNotAllowed}
		}
	}
	// CAS and cancellation before candidate preparation invoke zero callbacks.
	if ctx.Err() != nil {
		return before, &Error{Code: CodeCanceled}
	}

	revision, err := randomRevision()
	if err != nil {
		return fail(repairKey, unavailableError())
	}
	var newKey []byte
	if repairKey {
		newKey, err = randomKey()
		if err != nil {
			return fail(repairKey, unavailableError())
		}
	}
	defer zeroBytes(newKey)
	raw, err := marshalPrivacyDocument(settings, revision)
	if err != nil {
		return fail(repairKey, unavailableError())
	}

	var publish, abort func()
	if prepare != nil {
		candidateRoot := retainedKey
		if repairKey {
			candidateRoot = newKey
		}
		tokenKey, err := deriveKeyFromRoot(candidateRoot, "tokens")
		if err != nil {
			return fail(repairKey, unavailableError())
		}
		publish, abort, err = prepare(ctx, tokenKey, repairKey)
		// The candidate key was borrowed for this call only.
		zeroBytes(tokenKey)
		if err != nil {
			// A failed prepare destroys its own partial resources and returns no
			// callbacks by contract.
			return fail(repairKey, normalizePrepareError(err))
		}
		if publish == nil || abort == nil {
			return fail(repairKey, unavailableError())
		}
	}
	callAbort := func() {
		if abort != nil {
			abort()
		}
	}
	if ctx.Err() != nil {
		callAbort()
		return fail(repairKey, &Error{Code: CodeCanceled})
	}
	if err := confirmDurableAncestor(root, ancestor, stateDir, r.fs); err != nil {
		callAbort()
		return fail(repairKey, err)
	}

	if repairKey {
		err = installPair(ctx, root, r.fs, stateDir, raw, newKey, r.now())
	} else {
		err = installSingleSettings(ctx, root, r.fs, stateDir, raw, retainedKey, r.now())
	}
	if err != nil {
		callAbort()
		if isCanceled(err) {
			return fail(repairKey, err)
		}
		return fail(repairKey, unavailableError())
	}

	// Final pre-commit checkpoint: once this check passes, the transaction is at
	// C. A later external cancellation is post-commit and returns the committed
	// cleanup warning rather than pretending the durable pair can be rolled back.
	if ctx.Err() != nil {
		callAbort()
		return fail(repairKey, &Error{Code: CodeCanceled})
	}

	// C: every necessary data and directory barrier succeeded. Publish the
	// snapshot and its detector-selection epoch atomically before any callback,
	// so a request that freezes during notification sees the new settings and
	// the epoch that belongs to them. Only then adopt and notify, so no retry
	// can refreeze the old detector identity. Cleanup failures can no longer
	// become save failures.
	r.mu.Lock()
	if detectorSelectionChanged(r.settings, settings) {
		r.detectorEpoch++
	}
	detectorEpoch := r.detectorEpoch
	r.settings = settings
	r.revision = revision
	r.available = true
	r.errorCode = ""
	r.warningCode = WarningCleanupPending
	r.needsKeyRepair = false
	if repairKey {
		r.key = append([]byte(nil), newKey...)
	}
	r.policy = policy
	r.mu.Unlock()
	// The snapshot and its token store become effective before any waiting
	// request is notified, so a retry from a released caller cannot observe the
	// new policy with the old store.
	if publish != nil {
		publish()
	}
	if r.onPublished != nil {
		r.onPublished(settings, detectorEpoch)
	}
	if ctx.Err() != nil {
		return r.snapshotWithWarning(WarningCleanupPending), nil
	}
	if err := finishRepairMarker(root, r.fs); err != nil {
		return r.snapshotWithWarning(WarningCleanupPending), nil
	}
	return r.snapshotWithWarning(""), nil
}

func (r *Repository) snapshotWithWarning(code string) Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warningCode = code
	return r.snapshotLocked()
}

func (r *Repository) markUnavailable(revision string, needsKey bool) Snapshot {
	r.available = false
	r.errorCode = CodeConfigurationUnavailable
	r.policy = nil
	r.needsKeyRepair = needsKey
	if revision != "" {
		r.revision = revision
	}
	return r.snapshotLocked()
}

func (r *Repository) snapshotLocked() Snapshot {
	return Snapshot{
		Revision:    r.revision,
		Available:   r.available,
		Settings:    cloneSettings(r.settings),
		ErrorCode:   r.errorCode,
		WarningCode: r.warningCode,
	}
}

// DeriveKey returns a fresh domain-separated copy of a key derived from the
// independent root key. The root itself is never returned or retained outside
// this repository.
func (r *Repository) DeriveKey(purpose string) ([]byte, error) {
	if purpose != "tokens" && purpose != "cache" {
		return nil, &Error{Code: CodeInvalidKeyPurpose}
	}
	if r == nil {
		return nil, unavailableReasonError(ReasonRepositoryNotAdmitting)
	}
	r.mu.Lock()
	if !r.available || len(r.key) != privacyKeyBytes {
		r.mu.Unlock()
		return nil, unavailableReasonError(ReasonRepositoryNotAdmitting)
	}
	root := append([]byte(nil), r.key...)
	r.mu.Unlock()

	sum, err := deriveKeyFromRoot(root, purpose)
	zeroBytes(root)
	if err != nil {
		return nil, err
	}
	return sum, nil
}

func deriveKeyFromRoot(root []byte, purpose string) ([]byte, error) {
	if purpose != "tokens" && purpose != "cache" || len(root) != privacyKeyBytes {
		return nil, unavailableError()
	}
	mac := hmac.New(sha256.New, root)
	_, _ = mac.Write([]byte(keyDerivationDomain))
	_, _ = mac.Write([]byte(purpose))
	return mac.Sum(nil), nil
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// normalizePrepareError exposes only fixed privacy codes. A prepare seam that
// returns an arbitrary OS error must not leak it to the caller.
func normalizePrepareError(err error) error {
	var privacyErr *Error
	if errors.As(err, &privacyErr) && privacyErr != nil {
		return privacyErr
	}
	return unavailableError()
}

func isCanceled(err error) bool {
	var privacyErr *Error
	return errors.As(err, &privacyErr) && privacyErr != nil && privacyErr.Code == CodeCanceled
}

func (r *Repository) loadLocked() {
	r.warningCode = ""
	marker, markerExists, markerErr := readRepairMarker(r.root)
	if markerErr != nil {
		r.setUnavailable("unavailable", true)
		return
	}
	if markerExists {
		revision := "unavailable"
		if doc, err := r.readDocument(); err == nil {
			revision = doc.Revision
			r.settings.ModelID = doc.Settings.ModelID
			r.settings.ModelEngine = doc.Settings.ModelEngine
			r.settings.ModelEngineThreads = doc.Settings.ModelEngineThreads
			r.settings.ModelCores = doc.Settings.ModelCores
		}
		needsKey := marker.Kind == repairKindKey
		if !needsKey {
			if key, ok := r.readUsableKey(); ok {
				r.key = key
			} else {
				needsKey = true
			}
		}
		r.setUnavailable(revision, needsKey)
		return
	}

	settingsExists, err := pathExistsAtRoot(r.root, privateSettingsName)
	if err != nil {
		r.setUnavailable("unavailable", true)
		return
	}
	keyExists, err := pathExistsAtRoot(r.root, privateKeyName)
	if err != nil {
		r.setUnavailable("unavailable", true)
		return
	}
	if !settingsExists && !keyExists {
		stateExists, stateErr := privacyStateExists(r.root)
		if stateErr != nil {
			r.setUnavailable("unavailable", true)
			return
		}
		if stateExists {
			r.setUnavailable("unavailable", true)
			return
		}
		r.initializeLocked()
		return
	}

	revision := "unavailable"
	if settingsExists {
		doc, docErr := r.readDocument()
		if docErr == nil {
			revision = doc.Revision
			r.settings.ModelID = doc.Settings.ModelID
			r.settings.ModelEngine = doc.Settings.ModelEngine
			r.settings.ModelEngineThreads = doc.Settings.ModelEngineThreads
			r.settings.ModelCores = doc.Settings.ModelCores
		}
	}
	if !keyExists {
		r.setUnavailable(revision, true)
		return
	}
	key, ok := r.readUsableKey()
	if !ok {
		r.setUnavailable(revision, true)
		return
	}
	r.key = key
	if !settingsExists {
		r.setUnavailable(revision, false)
		return
	}
	doc, err := r.readDocument()
	if err != nil {
		r.setUnavailable(revision, false)
		return
	}
	compiled, policy, err := compileSettings(doc.Settings)
	if err != nil {
		r.setUnavailable(doc.Revision, false)
		return
	}
	if err := cleanupStagingFiles(r.root, r.fs); err != nil {
		r.setUnavailable(doc.Revision, false)
		return
	}
	r.settings = compiled
	r.revision = doc.Revision
	r.available = true
	r.errorCode = ""
	r.needsKeyRepair = false
	r.key = key
	r.policy = policy
}

func (r *Repository) initializeLocked() {
	settings, policy, err := compileSettings(defaultSettings())
	if err != nil {
		r.setUnavailable("unavailable", true)
		return
	}
	revision, err := randomRevision()
	if err != nil {
		r.setUnavailable("unavailable", true)
		return
	}
	key, err := randomKey()
	if err != nil {
		r.setUnavailable("unavailable", true)
		return
	}
	raw, err := marshalPrivacyDocument(settings, revision)
	if err != nil {
		r.setUnavailable("unavailable", true)
		return
	}
	if err := installPair(context.Background(), r.root, r.fs, r.stateDir, raw, key, r.now()); err != nil {
		r.setUnavailable("unavailable", true)
		return
	}
	// First creation reached C. Any cleanup failure is a committed warning, not
	// an initialization failure.
	r.settings = settings
	r.revision = revision
	r.available = true
	r.errorCode = ""
	r.warningCode = WarningCleanupPending
	r.needsKeyRepair = false
	r.key = key
	r.policy = policy
	if err := finishRepairMarker(r.root, r.fs); err != nil {
		return
	}
	r.warningCode = ""
}

func (r *Repository) setUnavailable(revision string, needsKey bool) {
	r.revision = revision
	r.available = false
	r.errorCode = CodeConfigurationUnavailable
	r.warningCode = ""
	r.needsKeyRepair = needsKey
	r.policy = nil
	if revision == "" {
		r.revision = "unavailable"
	}
}

func (r *Repository) readUsableKey() ([]byte, bool) {
	key, err := readPrivateRelative(r.root, privateKeyName, maxKeyFileBytes)
	if err != nil || len(key) != privacyKeyBytes {
		return nil, false
	}
	return append([]byte(nil), key...), true
}

func (r *Repository) readDocument() (privacyDocument, error) {
	raw, err := readPrivateRelative(r.root, privateSettingsName, maxSettingsFileBytes)
	if err != nil {
		return privacyDocument{}, err
	}
	return parsePrivacyDocument(raw)
}

func parsePrivacyDocument(raw []byte) (privacyDocument, error) {
	if !utf8.Valid(raw) || len(raw) > maxSettingsFileBytes {
		return privacyDocument{}, unavailableError()
	}
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		return privacyDocument{}, unavailableError()
	}
	obj, err := jsonObject(raw)
	if err != nil || len(obj) != 3 {
		return privacyDocument{}, unavailableError()
	}
	for _, name := range []string{"version", "revision", "settings"} {
		if _, ok := obj[name]; !ok {
			return privacyDocument{}, unavailableError()
		}
	}
	for name := range obj {
		if name != "version" && name != "revision" && name != "settings" {
			return privacyDocument{}, unavailableError()
		}
	}
	var version int
	versionRaw := obj["version"]
	if len(versionRaw) == 0 || versionRaw[0] == 'n' {
		return privacyDocument{}, unavailableError()
	}
	if err := json.Unmarshal(versionRaw, &version); err != nil || version != privacyDocumentVersion {
		return privacyDocument{}, unavailableError()
	}
	revision, err := jsonString(obj["revision"])
	if err != nil || !validRevision(revision) {
		return privacyDocument{}, unavailableError()
	}
	settings, err := decodeSettingsJSON(obj["settings"])
	if err != nil {
		return privacyDocument{}, unavailableError()
	}
	if settings.ModelID == "" {
		settings.ModelID = ModelPrivacyFilter
	}
	return privacyDocument{Version: version, Revision: revision, Settings: settings}, nil
}

func marshalPrivacyDocument(settings Settings, revision string) ([]byte, error) {
	// Keep Q8 policies readable by older builds that do not know model_id.
	if settings.ModelID == ModelPrivacyFilter {
		settings.ModelID = ""
	}
	// Keep the default engine pair implicit for the same reason: an older build
	// rejects unknown settings fields, so an untouched policy stays readable
	// after rollback (a build without the ORT engine runs Go, and one whose
	// default was go reads it as go). An explicit go or non-default thread count
	// is written explicitly; rollback then requires matching state, as
	// documented.
	if settings.EffectiveModelEngine() == DefaultModelEngine &&
		settings.EffectiveModelEngineThreads() == DefaultModelEngineThreads {
		settings.ModelEngine = ""
		settings.ModelEngineThreads = 0
	}
	raw, err := json.Marshal(privacyDocument{
		Version:  privacyDocumentVersion,
		Revision: revision,
		Settings: settings,
	})
	if err != nil || len(raw) > maxSettingsFileBytes {
		return nil, unavailableError()
	}
	return raw, nil
}

func validRevision(revision string) bool {
	if len(revision) != 32 {
		return false
	}
	_, err := hex.DecodeString(revision)
	return err == nil
}

func randomRevision() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func randomKey() ([]byte, error) {
	raw := make([]byte, privacyKeyBytes)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func (r *Repository) String() string {
	if r == nil {
		return "privacy.Repository<nil>"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return fmt.Sprintf("privacy.Repository{revision:%q available:%t error_code:%q warning_code:%q}",
		r.revision, r.available, r.errorCode, safeWarningForDisplay(r.warningCode))
}

func (r *Repository) GoString() string { return r.String() }
