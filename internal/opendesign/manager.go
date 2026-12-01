package opendesign

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"sluice/internal/platform"
)

const (
	quotaAccountsFileName = "quota-accounts.json"

	// maxActiveAttempts bounds device authorization work across all providers.
	maxActiveAttempts = 4

	// maxManagerAttempts bounds retained terminal records as well as active
	// work. A committed record is retained so a duplicate Confirm is
	// idempotent; capacity eviction eventually removes the oldest terminal one.
	maxManagerAttempts = 32

	// managerAttemptTTL is the local cap for a device authorization, even when
	// the server names a later expiry.
	managerAttemptTTL = 15 * time.Minute

	// managerTerminalRetention reclaims stopped error/expired records.
	managerTerminalRetention = 15 * time.Minute

	// managerAttemptCommitted is internal state for an attempt whose binding was
	// already written. It is not a public AuthState status.
	managerAttemptCommitted = "committed"

	// Fixed manager-facing conflict codes.
	CodeConfigChanged        = "config_changed"
	CodeAuthorizationExpired = "authorization_expired"
	CodeAuthorizationBusy    = "authorization_busy"
	CodeAuthorizationDenied  = "authorization_denied"
)

// ManagerDeps supplies the protocol client, private state directory, clock, and
// quota-cache invalidation hook. Now and Invalidate may be nil.
type ManagerDeps struct {
	Client     *Client
	StateDir   string
	Now        func() time.Time
	Invalidate func(provider string)
	// Diagnostic receives only accepted terminal validation failures, outside locks.
	Diagnostic func(Diagnostic)
}

// Manager owns device attempts and the private binding document. It never holds
// its lock across network I/O. Callers supply an already-verified Core Identity;
// the manager never accepts GUI-provided account or workspace data.
type Manager struct {
	client     *Client
	statePath  string
	now        func() time.Time
	invalidate func(provider string)
	diagnostic func(Diagnostic)

	mu       sync.Mutex
	closed   bool
	bindings map[string]Binding
	attempts map[string]*managerAttempt
	// retiredRevisions keeps removed/replaced binding revisions from being
	// generated again, so a stale Remove cannot match a newer binding.
	retiredRevisions map[string]struct{}

	// activeOperations counts dispatched Start/Poll requests that have not yet
	// exited. It is independent of attempts because replacement and cancel remove
	// the attempt before its external request necessarily returns. Release can
	// happen after the management lock is dropped, so the count is atomic.
	activeOperations atomic.Int32
}

// managerOperation reserves one external authorization request. Cancel aborts
// the request; release stays deferred until the client call actually returns.
type managerOperation struct {
	cancel   context.CancelFunc
	released atomic.Bool
}

type managerAttempt struct {
	id       string
	identity Identity

	grant      DeviceGrant
	controlKey string
	workspace  Workspace

	status      string
	errorCode   string
	warnings    []string
	expiresAt   time.Time
	pollAfter   time.Duration
	nextPollAt  time.Time
	terminalAt  time.Time
	committedAt time.Time
	created     time.Time

	// generation fences callbacks started before cancel, replacement, expiry, or
	// Close.
	generation uint64

	// pollDone is non-nil while one network poll owns this attempt. Concurrent
	// pollers wait for the same completion instead of exchanging the token
	// again.
	pollDone chan struct{}
	pollOnce *sync.Once

	// operation is the in-flight Start/Poll reservation, if any. Cancel and
	// replacement cancel it but leave its reservation counted until the client
	// call returns.
	operation *managerOperation
}

var (
	// Narrow seams used by package tests to force write outcomes and IDs.
	managerWriteBindings = WriteBindings
	managerRandomID      = randomManagerID
)

func randomManagerID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// NewManager reads the private binding document. An unsafe or corrupt document
// disables the feature instead of being repaired or ignored. A missing document
// is an empty binding set.
func NewManager(deps ManagerDeps) (*Manager, error) {
	if deps.Client == nil || deps.StateDir == "" {
		return nil, managerFixedError(CodeInvalidRequest)
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	invalidate := deps.Invalidate
	if invalidate == nil {
		invalidate = func(string) {}
	}
	if err := platform.EnsurePrivateDir(deps.StateDir); err != nil {
		return nil, managerFixedError(CodeInvalidRequest)
	}
	path := filepath.Join(deps.StateDir, quotaAccountsFileName)
	bindings, err := ReadBindings(path)
	if err != nil {
		return nil, managerStoreError(err)
	}
	byProvider := make(map[string]Binding, len(bindings))
	for _, binding := range bindings {
		byProvider[binding.Identity.Provider] = binding
	}
	return &Manager{
		client:           deps.Client,
		statePath:        path,
		now:              now,
		invalidate:       invalidate,
		diagnostic:       deps.Diagnostic,
		bindings:         byProvider,
		attempts:         make(map[string]*managerAttempt),
		retiredRevisions: make(map[string]struct{}),
	}, nil
}

// Status projects only public binding/attempt state. It never performs network
// I/O or writes the binding document.
func (m *Manager) Status(ctx context.Context, id Identity) (AuthState, error) {
	if !managerIdentityValid(id) {
		return AuthState{}, managerFixedError(CodeInvalidRequest)
	}
	_ = ctx
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return AuthState{}, managerFixedError(CodeCanceled)
	}
	m.purgeLocked(m.now())
	return m.stateLocked(id), nil
}

// Binding returns the persistent binding for id. Identity ConfigRevision is
// deliberately not part of binding validity, but the canonical base URL and
// inference content digest are.
func (m *Manager) Binding(ctx context.Context, id Identity) (Binding, error) {
	if !managerIdentityValid(id) {
		return Binding{}, managerFixedError(CodeInvalidRequest)
	}
	if !platform.WaitLock(ctx, m.mu.TryLock) {
		return Binding{}, ctx.Err()
	}
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Binding{}, err
	}
	if m.closed {
		return Binding{}, managerFixedError(CodeCanceled)
	}
	binding, ok := m.bindings[id.Provider]
	if !ok {
		return Binding{}, managerFixedError(CodeNotFound)
	}
	if !managerBindingUsable(binding, id) {
		return Binding{}, managerFixedError(CodeConfigChanged)
	}
	return binding, nil
}

// Remove deletes exactly the binding revision named by the caller. A newer
// binding, or a pending attempt for the provider, is never deleted by a stale
// revision. Cache invalidation happens only after the rename commit.
//
// The provider ID plus the exact binding revision are the whole guard. Local
// teardown must stay possible when the inference reference is missing or has
// rotated, because the binding can no longer be used with the current
// credential anyway; requiring a matching digest would strand the record.
func (m *Manager) Remove(ctx context.Context, id Identity, bindingRevision string) (AuthState, error) {
	if !managerIdentityValid(id) || !quotaRevisionRE.MatchString(bindingRevision) {
		return AuthState{}, managerFixedError(CodeInvalidRequest)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeCanceled)
	}
	m.purgeLocked(m.now())
	binding, ok := m.bindings[id.Provider]
	if !ok {
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeNotFound)
	}
	if binding.Revision != bindingRevision {
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeConfigChanged)
	}
	bindings := m.bindingsSliceLocked()
	next := bindings[:0]
	for _, candidate := range bindings {
		if candidate.Identity.Provider != id.Provider {
			next = append(next, candidate)
		}
	}
	result, err := managerWriteBindings(ctx, m.statePath, next)
	if err != nil {
		m.mu.Unlock()
		return AuthState{}, managerStoreError(err)
	}
	if !result.Committed {
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeInvalidRequest)
	}
	delete(m.bindings, id.Provider)
	m.retireRevisionLocked(binding.Revision)
	m.cancelAttemptLocked(id.Provider)
	state := m.stateLocked(id)
	// The public projection always carries an array: a successful commit with no
	// warnings must serialize as [] rather than null.
	state.Warnings = append([]string{}, result.Warnings...)
	m.mu.Unlock()
	m.invalidate(id.Provider)
	return state, nil
}

// InvalidateBindings removes local bindings for providers whose inference
// identity is about to change, and cancels their pending attempts. A provider
// without a binding is already invalidated, so the call is a successful no-op
// (except for the cache callback).
func (m *Manager) InvalidateBindings(ctx context.Context, providers []string) (CommitResult, error) {
	seen := make(map[string]struct{}, len(providers))
	ordered := make([]string, 0, len(providers))
	for _, provider := range providers {
		if !quotaProviderIDRE.MatchString(provider) {
			return CommitResult{}, managerFixedError(CodeInvalidRequest)
		}
		if _, duplicate := seen[provider]; duplicate {
			continue
		}
		seen[provider] = struct{}{}
		ordered = append(ordered, provider)
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return CommitResult{}, managerFixedError(CodeCanceled)
	}
	m.purgeLocked(m.now())

	remove := false
	for provider := range seen {
		if _, ok := m.bindings[provider]; ok {
			remove = true
			break
		}
	}
	result := CommitResult{Committed: true, Warnings: []string{}}
	if remove {
		bindings := m.bindingsSliceLocked()
		next := bindings[:0]
		for _, candidate := range bindings {
			if _, drop := seen[candidate.Identity.Provider]; !drop {
				next = append(next, candidate)
			}
		}
		var err error
		result, err = managerWriteBindings(ctx, m.statePath, next)
		if err != nil {
			m.mu.Unlock()
			return CommitResult{}, managerStoreError(err)
		}
		if !result.Committed {
			m.mu.Unlock()
			return CommitResult{}, managerFixedError(CodeInvalidRequest)
		}
		for provider := range seen {
			if binding, ok := m.bindings[provider]; ok {
				m.retireRevisionLocked(binding.Revision)
				delete(m.bindings, provider)
			}
		}
	}
	for provider := range seen {
		m.cancelAttemptLocked(provider)
	}
	m.mu.Unlock()

	for _, provider := range ordered {
		m.invalidate(provider)
	}
	return result, nil
}

// Close clears in-memory secrets and stops further writes. It never performs a
// remote revocation and never writes the binding document.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.closed = true
	for _, attempt := range m.attempts {
		attempt.generation++
		attempt.clearSecrets()
		m.cancelOperationLocked(attempt)
		m.finishPollLocked(attempt)
	}
	m.attempts = make(map[string]*managerAttempt)
	m.bindings = make(map[string]Binding)
	m.retiredRevisions = make(map[string]struct{})
}

func (m *Manager) stateLocked(id Identity) AuthState {
	state := AuthState{
		Provider:       id.Provider,
		ConfigRevision: id.ConfigRevision,
		Status:         AuthStatusNone,
		Warnings:       []string{},
	}
	binding, hasBinding := m.bindings[id.Provider]
	bindingUsable := hasBinding && managerBindingUsable(binding, id)
	if bindingUsable {
		state.Status = AuthStatusBound
		state.BindingRevision = binding.Revision
		state.AccountLabel = binding.Workspace.AccountLabel
		state.WorkspaceLabel = binding.Workspace.WorkspaceLabel
	} else if hasBinding {
		state.ErrorCode = CodeConfigChanged
	}

	attempt := m.attempts[id.Provider]
	if attempt != nil && attempt.identityMatches(id) {
		switch attempt.status {
		case AuthStatusPending, AuthStatusAwaitingBinding:
			state.Status = attempt.status
			state.ErrorCode = attempt.errorCode
			state.Attempt = attempt.projection()
		case AuthStatusExpired:
			state.Status = AuthStatusExpired
			state.ErrorCode = attempt.errorCode
		case AuthStatusError:
			state.Status = AuthStatusError
			state.ErrorCode = attempt.errorCode
		}
		if len(attempt.warnings) > 0 {
			state.Warnings = append([]string(nil), attempt.warnings...)
		}
	}
	if state.ErrorCode == "" && hasBinding && !bindingUsable {
		state.ErrorCode = CodeConfigChanged
	}
	return state
}

func (a *managerAttempt) projection() *AuthAttempt {
	projection := &AuthAttempt{
		ID:               a.id,
		UserCode:         a.grant.UserCode,
		ActivationURL:    a.grant.ActivationURL,
		ExpiresAt:        a.expiresAt,
		PollAfterSeconds: int(a.pollAfter / time.Second),
	}
	if a.grant.UserCode != "" {
		projection.AccountLabel = a.workspace.AccountLabel
		projection.WorkspaceLabel = a.workspace.WorkspaceLabel
	}
	return projection
}

func (a *managerAttempt) identityMatches(id Identity) bool {
	return a.identity.Provider == id.Provider &&
		a.identity.BaseURL == id.BaseURL &&
		a.identity.InferenceDigest == id.InferenceDigest &&
		a.identity.ConfigRevision == id.ConfigRevision
}

func (a *managerAttempt) clearSecrets() {
	a.grant = DeviceGrant{}
	a.controlKey = ""
	a.workspace = Workspace{}
}

func (m *Manager) purgeLocked(now time.Time) {
	for provider, attempt := range m.attempts {
		switch attempt.status {
		case AuthStatusPending, AuthStatusAwaitingBinding:
			if !now.Before(attempt.expiresAt) {
				m.terminalAttemptLocked(attempt, AuthStatusExpired, CodeAuthorizationExpired, now)
			}
		case AuthStatusError, AuthStatusExpired:
			if !attempt.terminalAt.IsZero() && now.Sub(attempt.terminalAt) >= managerTerminalRetention {
				delete(m.attempts, provider)
			}
		}
	}
}

func (m *Manager) terminalAttemptLocked(attempt *managerAttempt, status, code string, now time.Time) {
	attempt.generation++
	attempt.status = status
	attempt.errorCode = code
	attempt.terminalAt = now
	attempt.clearSecrets()
	m.cancelOperationLocked(attempt)
	m.finishPollLocked(attempt)
}

func (m *Manager) cancelAttemptLocked(provider string) {
	attempt := m.attempts[provider]
	if attempt == nil {
		return
	}
	attempt.generation++
	attempt.clearSecrets()
	m.cancelOperationLocked(attempt)
	m.finishPollLocked(attempt)
	delete(m.attempts, provider)
}

func (m *Manager) cancelOperationLocked(attempt *managerAttempt) {
	if attempt.operation != nil && attempt.operation.cancel != nil {
		attempt.operation.cancel()
	}
}

// reserveOperationLocked claims one external Start/Poll slot. Callers hold the
// management lock, so the count cannot be over-reserved.
func (m *Manager) reserveOperationLocked(cancel context.CancelFunc) *managerOperation {
	if m.activeOperations.Load() >= maxActiveAttempts {
		return nil
	}
	m.activeOperations.Add(1)
	return &managerOperation{cancel: cancel}
}

// releaseOperation is safe to call after dropping the management lock. The
// one-shot flag prevents double release when a request returns after cancel.
func (m *Manager) releaseOperation(operation *managerOperation) {
	if operation == nil || !operation.released.CompareAndSwap(false, true) {
		return
	}
	m.activeOperations.Add(-1)
}

func (m *Manager) finishPollLocked(attempt *managerAttempt) {
	done := attempt.pollDone
	once := attempt.pollOnce
	if done != nil && once != nil {
		once.Do(func() { close(done) })
	}
	attempt.pollDone = nil
	attempt.pollOnce = nil
}

func (m *Manager) activeCountLocked() int {
	count := 0
	for _, attempt := range m.attempts {
		if attempt.status == AuthStatusPending || attempt.status == AuthStatusAwaitingBinding {
			count++
		}
	}
	return count
}

func (m *Manager) makeRoomLocked() {
	for len(m.attempts) >= maxManagerAttempts {
		var victim string
		var oldest time.Time
		for provider, attempt := range m.attempts {
			if attempt.status == AuthStatusPending || attempt.status == AuthStatusAwaitingBinding {
				continue
			}
			stamp := attempt.terminalAt
			if attempt.status == managerAttemptCommitted && !attempt.committedAt.IsZero() {
				stamp = attempt.committedAt
			}
			if stamp.IsZero() {
				stamp = attempt.created
			}
			if victim == "" || stamp.Before(oldest) {
				victim = provider
				oldest = stamp
			}
		}
		if victim == "" {
			return
		}
		delete(m.attempts, victim)
	}
}

func (m *Manager) bindingsSliceLocked() []Binding {
	bindings := make([]Binding, 0, len(m.bindings))
	for _, binding := range m.bindings {
		bindings = append(bindings, binding)
	}
	sort.Slice(bindings, func(i, j int) bool {
		return bindings[i].Identity.Provider < bindings[j].Identity.Provider
	})
	return bindings
}

func (m *Manager) newIDLocked(exists func(string) bool) (string, error) {
	for i := 0; i < 8; i++ {
		id, err := managerRandomID()
		if err != nil {
			return "", err
		}
		if !quotaRevisionRE.MatchString(id) {
			return "", errors.New("invalid synthetic id")
		}
		if exists != nil && exists(id) {
			continue
		}
		return id, nil
	}
	return "", errors.New("manager id space exhausted")
}

func (m *Manager) newAttemptIDLocked() (string, error) {
	return m.newIDLocked(func(id string) bool {
		for _, attempt := range m.attempts {
			if attempt.id == id {
				return true
			}
		}
		return false
	})
}

func (m *Manager) newBindingRevisionLocked() (string, error) {
	return m.newIDLocked(func(id string) bool {
		if _, retired := m.retiredRevisions[id]; retired {
			return true
		}
		for _, binding := range m.bindings {
			if binding.Revision == id {
				return true
			}
		}
		return false
	})
}

// retireRevisionLocked bounds the tombstone set. Reusing an ancient revision
// after the bound is reached would still require a 128-bit random collision,
// but the recent revision that matters for a stale Remove stays unavailable.
func (m *Manager) retireRevisionLocked(revision string) {
	if revision == "" {
		return
	}
	if m.retiredRevisions == nil {
		m.retiredRevisions = make(map[string]struct{})
	}
	if len(m.retiredRevisions) >= 1024 {
		m.retiredRevisions = make(map[string]struct{})
	}
	m.retiredRevisions[revision] = struct{}{}
}

func (m *Manager) attemptCurrentLocked(attempt *managerAttempt, generation uint64) bool {
	return !m.closed && m.attempts[attempt.identity.Provider] == attempt && attempt.generation == generation
}

func managerIdentityValid(id Identity) bool {
	if !quotaProviderIDRE.MatchString(id.Provider) {
		return false
	}
	canonical, ok := CanonicalBase(id.BaseURL)
	if !ok || canonical != id.BaseURL {
		return false
	}
	return validTextAllowEmpty(id.ConfigRevision, 512)
}

func managerBindingUsable(binding Binding, id Identity) bool {
	return binding.Identity.BaseURL == id.BaseURL &&
		binding.Identity.InferenceDigest == id.InferenceDigest
}

func managerFixedError(code string) error { return &Error{Code: code} }

func managerStoreError(err error) error {
	if err == nil {
		return managerFixedError(CodeInvalidRequest)
	}
	if errors.Is(err, context.Canceled) {
		return managerFixedError(CodeCanceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return managerFixedError(CodeTimeout)
	}
	var typed *Error
	if errors.As(err, &typed) {
		return managerFixedError(typed.Code)
	}
	return managerFixedError(CodeInvalidRequest)
}

func managerErrorCode(err error) string {
	if err == nil {
		return ""
	}
	var typed *Error
	if errors.As(err, &typed) {
		return typed.Code
	}
	switch {
	case errors.Is(err, context.Canceled):
		return CodeCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return CodeTimeout
	default:
		return CodeNetworkError
	}
}

func managerRetryable(code string) bool {
	switch code {
	case CodeNetworkError, CodeTimeout, CodeRateLimited:
		return true
	default:
		return false
	}
}
