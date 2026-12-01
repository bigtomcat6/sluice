package opendesign

import (
	"context"
	"sync"
	"time"
)

// Start reserves one active attempt before contacting the directory, so
// concurrent Starts can never exceed the global cap. A new attempt for the same
// provider replaces the old one without touching an existing binding.
func (m *Manager) Start(ctx context.Context, id Identity) (AuthState, error) {
	if !managerIdentityValid(id) {
		return AuthState{}, managerFixedError(CodeInvalidRequest)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeCanceled)
	}
	now := m.now()
	m.purgeLocked(now)
	m.makeRoomLocked()

	existing, replacing := m.attempts[id.Provider]
	replacingActive := replacing &&
		(existing.status == AuthStatusPending || existing.status == AuthStatusAwaitingBinding)
	if !replacingActive && m.activeCountLocked() >= maxActiveAttempts {
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeAuthorizationBusy)
	}
	operationCtx, operationCancel := context.WithTimeout(ctx, requestTimeout)
	operation := m.reserveOperationLocked(operationCancel)
	if operation == nil {
		operationCancel()
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeAuthorizationBusy)
	}
	attemptID, err := m.newAttemptIDLocked()
	if err != nil {
		m.releaseOperation(operation)
		operationCancel()
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeInvalidRequest)
	}
	m.cancelAttemptLocked(id.Provider)
	attempt := &managerAttempt{
		id:       attemptID,
		identity: id,
		status:   AuthStatusPending,
		created:  now,
		// The reservation is active before the directory replies, so it needs a
		// non-zero bound; the real grant replaces it on success.
		expiresAt:  now.Add(requestTimeout),
		pollAfter:  2 * time.Second,
		generation: 1,
		operation:  operation,
	}
	m.attempts[id.Provider] = attempt
	generation := attempt.generation
	m.mu.Unlock()

	grant, startErr := m.client.Start(operationCtx)
	operationCancel()
	m.releaseOperation(operation)

	m.mu.Lock()
	if attempt.operation == operation {
		attempt.operation = nil
	}
	if !m.attemptCurrentLocked(attempt, generation) {
		closed := m.closed
		m.mu.Unlock()
		if closed {
			return AuthState{}, managerFixedError(CodeCanceled)
		}
		return AuthState{}, managerFixedError(CodeAuthorizationExpired)
	}
	if startErr != nil {
		m.finishPollLocked(attempt)
		delete(m.attempts, id.Provider)
		m.mu.Unlock()
		return AuthState{}, managerFixedError(managerErrorCode(startErr))
	}
	now = m.now()
	attempt.grant = grant
	attempt.pollAfter = managerPollInterval(grant.PollAfterSeconds)
	attempt.nextPollAt = now.Add(attempt.pollAfter)
	attempt.expiresAt = grant.ExpiresAt
	if localLimit := now.Add(managerAttemptTTL); localLimit.Before(attempt.expiresAt) {
		attempt.expiresAt = localLimit
	}
	if !now.Before(attempt.expiresAt) {
		m.terminalAttemptLocked(attempt, AuthStatusExpired, CodeAuthorizationExpired, now)
	}
	state := m.stateLocked(id)
	m.mu.Unlock()
	return state, nil
}

// Poll coalesces concurrent callers onto one token exchange. Once approved, the
// in-memory control key is kept if the workspace directory read fails, so a
// retry reads the directory without exchanging the token again. Both requests
// share the same eight-second operation deadline.
func (m *Manager) Poll(ctx context.Context, id Identity, attemptID string) (AuthState, error) {
	if !managerIdentityValid(id) {
		return AuthState{}, managerFixedError(CodeInvalidRequest)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeCanceled)
	}
	now := m.now()
	m.purgeLocked(now)
	attempt := m.attempts[id.Provider]
	if attempt == nil || attempt.id != attemptID {
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeAuthorizationExpired)
	}
	if !attempt.identityMatches(id) {
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeConfigChanged)
	}
	switch attempt.status {
	case managerAttemptCommitted, AuthStatusExpired, AuthStatusError:
		state := m.stateLocked(id)
		m.mu.Unlock()
		return state, nil
	case AuthStatusAwaitingBinding:
		if attempt.controlKey != "" && attempt.workspace.WorkspaceID != "" {
			state := m.stateLocked(id)
			m.mu.Unlock()
			return state, nil
		}
	}
	// An in-flight Start owns the reservation but has not published a grant
	// yet. A concurrent Poll must not exchange a zero device secret.
	if attempt.grant.DeviceID == "" && attempt.controlKey == "" {
		state := m.stateLocked(id)
		m.mu.Unlock()
		return state, nil
	}
	if now.Before(attempt.nextPollAt) {
		state := m.stateLocked(id)
		m.mu.Unlock()
		return state, nil
	}
	if attempt.pollDone != nil {
		done := attempt.pollDone
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return AuthState{}, managerFixedError(managerErrorCode(ctx.Err()))
		case <-done:
		}
		m.mu.Lock()
		state := m.stateLocked(id)
		m.mu.Unlock()
		return state, nil
	}

	operationCtx, operationCancel := context.WithTimeout(ctx, requestTimeout)
	operation := m.reserveOperationLocked(operationCancel)
	if operation == nil {
		operationCancel()
		state := m.stateLocked(id)
		m.mu.Unlock()
		return state, nil
	}
	attempt.operation = operation
	attempt.pollDone = make(chan struct{})
	attempt.pollOnce = &sync.Once{}
	generation := attempt.generation
	device := attempt.grant
	controlKey := attempt.controlKey
	m.mu.Unlock()

	// The reservation spans token exchange and directory retry, and is only
	// released after the external requests actually return.
	defer operationCancel()
	defer m.releaseOperation(operation)

	code := ""
	tokenStatus := ""
	approvedKey := ""
	var tokenErr error
	if controlKey == "" {
		result, err := m.client.Poll(operationCtx, device)
		if err != nil {
			tokenErr = err
			code = managerErrorCode(err)
		} else {
			tokenStatus = result.Status
			approvedKey = result.ControlKey
		}
	}

	m.mu.Lock()
	if !m.attemptCurrentLocked(attempt, generation) {
		state := m.stateLocked(id)
		m.mu.Unlock()
		return state, nil
	}
	now = m.now()
	if !now.Before(attempt.expiresAt) {
		m.terminalAttemptLocked(attempt, AuthStatusExpired, CodeAuthorizationExpired, now)
		state := m.stateLocked(id)
		m.mu.Unlock()
		return state, nil
	}
	if code != "" {
		if code == CodeCanceled && ctx.Err() != nil {
			// The request was dispatched, so a caller cancellation still consumes
			// the current poll interval. Otherwise an immediate retry would bypass
			// the server minimum and immediately hit the network again.
			attempt.nextPollAt = now.Add(attempt.pollAfter)
			m.finishPollLocked(attempt)
			m.mu.Unlock()
			return AuthState{}, managerFixedError(CodeCanceled)
		}
		if managerRetryable(code) {
			attempt.status = AuthStatusPending
			attempt.errorCode = code
			attempt.nextPollAt = now.Add(attempt.pollAfter)
			m.finishPollLocked(attempt)
			state := m.stateLocked(id)
			m.mu.Unlock()
			return state, nil
		}
		diagnose := code == CodeInvalidResponse && ctx.Err() == nil && operationCtx.Err() == nil
		m.terminalAttemptLocked(attempt, AuthStatusError, code, now)
		state := m.stateLocked(id)
		m.mu.Unlock()
		if diagnose {
			m.emitDiagnostic(diagnosticFor(stageTokenExchange, tokenErr))
		}
		return state, nil
	}

	if controlKey == "" {
		switch tokenStatus {
		case TokenStatusApproved:
			if approvedKey == "" {
				diagnose := ctx.Err() == nil && operationCtx.Err() == nil
				m.terminalAttemptLocked(attempt, AuthStatusError, CodeInvalidResponse, now)
				state := m.stateLocked(id)
				m.mu.Unlock()
				if diagnose {
					m.emitDiagnostic(diagnosticFor(stageTokenExchange, invalidResponse(reasonControlKeyMissing)))
				}
				return state, nil
			}
			controlKey = approvedKey
			attempt.controlKey = controlKey
			// The device secret has no further use once the token is approved;
			// only the control key and public device presentation remain.
			attempt.grant.DeviceID = ""
			attempt.grant.DeviceSecret = ""
		case TokenStatusPending:
			attempt.status = AuthStatusPending
			attempt.errorCode = ""
			attempt.nextPollAt = now.Add(attempt.pollAfter)
			m.finishPollLocked(attempt)
			state := m.stateLocked(id)
			m.mu.Unlock()
			return state, nil
		case TokenStatusDenied, TokenStatusRejected, TokenStatusCanceled:
			m.terminalAttemptLocked(attempt, AuthStatusError, CodeAuthorizationDenied, now)
			state := m.stateLocked(id)
			m.mu.Unlock()
			return state, nil
		case TokenStatusExpired:
			m.terminalAttemptLocked(attempt, AuthStatusExpired, CodeAuthorizationExpired, now)
			state := m.stateLocked(id)
			m.mu.Unlock()
			return state, nil
		default:
			diagnose := ctx.Err() == nil && operationCtx.Err() == nil
			m.terminalAttemptLocked(attempt, AuthStatusError, CodeInvalidResponse, now)
			state := m.stateLocked(id)
			m.mu.Unlock()
			if diagnose {
				m.emitDiagnostic(diagnosticFor(stageTokenExchange, invalidResponse(reasonTokenStatusUnsupported)))
			}
			return state, nil
		}
	}
	attempt.status = AuthStatusPending
	attempt.errorCode = ""
	m.mu.Unlock()

	workspace, directoryErr := m.client.CurrentWorkspace(operationCtx, controlKey)
	code = managerErrorCode(directoryErr)

	m.mu.Lock()
	if !m.attemptCurrentLocked(attempt, generation) {
		state := m.stateLocked(id)
		m.mu.Unlock()
		return state, nil
	}
	now = m.now()
	if !now.Before(attempt.expiresAt) {
		m.terminalAttemptLocked(attempt, AuthStatusExpired, CodeAuthorizationExpired, now)
		state := m.stateLocked(id)
		m.mu.Unlock()
		return state, nil
	}
	if code != "" {
		if code == CodeCanceled && ctx.Err() != nil {
			// The request was dispatched, so a caller cancellation still consumes
			// the current poll interval. Otherwise an immediate retry would bypass
			// the server minimum and immediately hit the network again.
			attempt.nextPollAt = now.Add(attempt.pollAfter)
			m.finishPollLocked(attempt)
			m.mu.Unlock()
			return AuthState{}, managerFixedError(CodeCanceled)
		}
		if managerRetryable(code) {
			attempt.status = AuthStatusPending
			attempt.errorCode = code
			attempt.nextPollAt = now.Add(attempt.pollAfter)
			m.finishPollLocked(attempt)
			state := m.stateLocked(id)
			m.mu.Unlock()
			return state, nil
		}
		diagnose := code == CodeInvalidResponse && ctx.Err() == nil && operationCtx.Err() == nil
		m.terminalAttemptLocked(attempt, AuthStatusError, code, now)
		state := m.stateLocked(id)
		m.mu.Unlock()
		if diagnose {
			m.emitDiagnostic(diagnosticFor(stageCurrentWorkspace, directoryErr))
		}
		return state, nil
	}
	attempt.workspace = workspace
	attempt.status = AuthStatusAwaitingBinding
	attempt.errorCode = ""
	attempt.nextPollAt = now.Add(attempt.pollAfter)
	m.finishPollLocked(attempt)
	state := m.stateLocked(id)
	m.mu.Unlock()
	return state, nil
}

// Confirm commits the awaiting attempt as the provider binding. The write is
// serialized with cancellation/removal under the management lock. The rename is
// the commit point: a pre-rename failure is never bound, while a committed
// document with a directory-sync warning is bound and carries that warning.
func (m *Manager) Confirm(ctx context.Context, id Identity, attemptID string) (AuthState, error) {
	if !managerIdentityValid(id) {
		return AuthState{}, managerFixedError(CodeInvalidRequest)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeCanceled)
	}
	now := m.now()
	m.purgeLocked(now)
	attempt := m.attempts[id.Provider]
	if attempt == nil || attempt.id != attemptID {
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeAuthorizationExpired)
	}
	if !attempt.identityMatches(id) {
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeConfigChanged)
	}
	if attempt.status == managerAttemptCommitted {
		state := m.stateLocked(id)
		m.mu.Unlock()
		return state, nil
	}
	if attempt.status != AuthStatusAwaitingBinding ||
		attempt.controlKey == "" || attempt.workspace.WorkspaceID == "" {
		state := m.stateLocked(id)
		m.mu.Unlock()
		return state, nil
	}

	revision, err := m.newBindingRevisionLocked()
	if err != nil {
		m.mu.Unlock()
		return AuthState{}, managerFixedError(CodeInvalidRequest)
	}
	binding := Binding{
		Identity: Identity{
			Provider:        id.Provider,
			BaseURL:         id.BaseURL,
			InferenceDigest: id.InferenceDigest,
		},
		ControlKey: attempt.controlKey,
		Workspace:  attempt.workspace,
		Revision:   revision,
	}
	oldBinding, hadOldBinding := m.bindings[id.Provider]
	current := m.bindingsSliceLocked()
	next := make([]Binding, 0, len(current))
	replaced := false
	for _, candidate := range current {
		if candidate.Identity.Provider == id.Provider {
			next = append(next, binding)
			replaced = true
			continue
		}
		next = append(next, candidate)
	}
	if !replaced {
		next = append(next, binding)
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
	m.bindings[id.Provider] = binding
	if hadOldBinding {
		m.retireRevisionLocked(oldBinding.Revision)
	}
	attempt.generation++
	attempt.status = managerAttemptCommitted
	attempt.committedAt = now
	attempt.warnings = append([]string(nil), result.Warnings...)
	attempt.clearSecrets()
	m.finishPollLocked(attempt)
	state := m.stateLocked(id)
	m.mu.Unlock()

	// A rebind changes the binding revision; clear any cached quota projection
	// that may still be tied to the previous account.
	m.invalidate(id.Provider)
	return state, nil
}

// Cancel discards only the pending attempt. An already committed binding is
// never removed, and the attempt generation fence prevents a late grant from
// being stored or written. This is local teardown: the provider key plus the
// exact attempt ID select the one record, so a rotated inference reference or an
// unrelated configuration publication cannot strand a pending attempt. A newer
// attempt has its own ID and is therefore never canceled by a stale selector.
func (m *Manager) Cancel(ctx context.Context, id Identity, attemptID string) (AuthState, error) {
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
	attempt := m.attempts[id.Provider]
	if attempt == nil || attempt.id != attemptID {
		return AuthState{}, managerFixedError(CodeAuthorizationExpired)
	}
	// The projection uses the caller's current identity: a rotated reference
	// must not surface the previous account's labels, and a still-valid binding
	// keeps reporting bound because binding validity ignores the revision.
	m.cancelAttemptLocked(id.Provider)
	return m.stateLocked(id), nil
}

func managerPollInterval(seconds int) time.Duration {
	const maxDuration = time.Duration(1<<63 - 1)
	interval := 2 * time.Second
	if seconds <= 0 {
		return interval
	}
	if int64(seconds) > int64(maxDuration/time.Second) {
		return maxDuration
	}
	if server := time.Duration(seconds) * time.Second; server > interval {
		interval = server
	}
	return interval
}
