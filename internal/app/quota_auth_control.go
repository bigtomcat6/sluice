package app

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"sort"
	"strings"
	"sync"
	"time"

	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/opendesign"
	"sluice/internal/protocol"
	"sluice/internal/quota"
	"sluice/internal/session"
)

// Fixed codes for the Core-side authorization boundary. They are the only
// additions an upstream vendor error can produce.
const (
	codeQuotaAuthUnavailable = "quota_auth_unavailable"
	codeQuotaAuthUnsupported = "quota_auth_unsupported"
	codeQuotaInvalFailed     = "quota_invalidation_failed"
	// quotaBindingInvalidated is the fixed marker on a configuration error that
	// happened after the local quota binding was already removed. Inference
	// configuration is unchanged and the account must authorize again.
	quotaBindingInvalidated = "quota_binding_invalidated"
	// quotaBindingInvalidatedMessage is the fixed prose for that state.
	quotaBindingInvalidatedMessage = "configuration was not saved; the local quota binding was removed and must be authorized again"
)

func quotaAuthError(status int, code string) *control.ConfigError {
	return &control.ConfigError{Status: status, Code: code, Message: "the quota authorization request could not be completed"}
}

// quotaCoordinator owns the Core-only identity for the OpenDesign login and
// quota paths. It is the only place that resolves the inference credential and
// combines it with the published revision, and the only serializer for
// no-network confirm/remove/configuration commits.
//
// Lock order is coordinator gate -> existing router mutation lock or a short
// DecisionRW read -> released -> manager/store. No network request is made while
// the gate, MutationMu, DecisionRW or the manager lock is held.
type quotaCoordinator struct {
	runtime *session.Runtime
	legacy  *quota.Service
	manager *opendesign.Manager
	client  *opendesign.Client

	gate sync.Mutex

	// revalidateResolve reads the inference credential source a second time for
	// the post-response revalidation. Production leaves it nil and uses
	// credentials.Resolve; a test replaces it to hold that local read open and
	// prove the publication guard around it.
	revalidateResolve func(context.Context, credentials.Ref) (string, error)
	sampling          *quotaSampling
}

func newQuotaCoordinator(runtime *session.Runtime, legacy *quota.Service, manager *opendesign.Manager, client *opendesign.Client) *quotaCoordinator {
	return &quotaCoordinator{runtime: runtime, legacy: legacy, manager: manager, client: client}
}

// AuthAPI projects the six control callbacks. A nil coordinator yields six nil
// callbacks, which the control boundary reports as unavailable.
func (q *quotaCoordinator) AuthAPI() control.QuotaAuthAPI {
	if q == nil {
		return control.QuotaAuthAPI{}
	}
	return control.QuotaAuthAPI{
		Status:  q.status,
		Start:   q.start,
		Poll:    q.poll,
		Confirm: q.confirm,
		Cancel:  q.cancel,
		Remove:  q.remove,
	}
}

// quotaProvider is one captured provider: the immutable specification plus the
// revision it was observed at. No credential has been resolved yet.
type quotaProvider struct {
	spec     configured.ProviderSpec
	revision string
}

// captureSpec reads one provider and the published revision in a short decision
// read lock, then releases it before any canonical-domain check, credential
// resolution or network call.
func (q *quotaCoordinator) captureSpec(id string) (configured.ProviderSpec, string, bool, error) {
	if q == nil || q.runtime == nil {
		return configured.ProviderSpec{}, "", false, quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	q.runtime.DecisionRW.RLock()
	view := q.runtime.Load()
	var (
		spec     configured.ProviderSpec
		revision string
		ok       bool
	)
	if view != nil && view.Graph() != nil {
		spec, ok = view.Graph().Provider(id)
		revision = view.Revision()
	}
	q.runtime.DecisionRW.RUnlock()
	if view == nil || view.Graph() == nil {
		return configured.ProviderSpec{}, "", false, quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	return spec, revision, ok, nil
}

// captureProvider reads the current provider and revision under one short
// decision read lock, then releases it before any canonical-domain check,
// credential resolution or network call.
func (q *quotaCoordinator) captureProvider(id string) (quotaProvider, error) {
	spec, revision, ok, err := q.captureSpec(id)
	if err != nil {
		return quotaProvider{}, err
	}
	if !ok {
		return quotaProvider{}, quotaAuthError(404, "provider_not_found")
	}
	if _, canonical := opendesign.CanonicalBase(spec.BaseURL); !canonical {
		return quotaProvider{}, quotaAuthError(404, codeQuotaAuthUnsupported)
	}
	return quotaProvider{spec: spec, revision: revision}, nil
}

// resolveIdentity turns one captured provider into the Core-only identity the
// manager requires. The inference credential is resolved here, outside every
// routing and coordinator lock, and only its digest escapes this method.
func (q *quotaCoordinator) resolveIdentity(ctx context.Context, captured quotaProvider) (opendesign.Identity, error) {
	if err := ctx.Err(); err != nil {
		return opendesign.Identity{}, quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	return resolveIdentityForSpec(ctx, captured.spec, captured.revision)
}

// resolveIdentityForSpec resolves the inference credential for one provider
// specification at one captured revision. It performs no routing or manager I/O
// and never returns the key itself.
func resolveIdentityForSpec(ctx context.Context, spec configured.ProviderSpec, revision string) (opendesign.Identity, error) {
	base, canonical := opendesign.CanonicalBase(spec.BaseURL)
	if !canonical {
		return opendesign.Identity{}, quotaAuthError(404, codeQuotaAuthUnsupported)
	}
	key, err := credentials.Resolve(ctx, spec.Credential)
	if err != nil || !credentials.ValidKey(key) {
		if ctx.Err() != nil {
			return opendesign.Identity{}, quotaAuthError(503, codeQuotaAuthUnavailable)
		}
		return opendesign.Identity{}, quotaAuthError(409, "credential_unavailable")
	}
	return opendesign.Identity{
		Provider:        spec.ID,
		BaseURL:         base,
		ConfigRevision:  revision,
		InferenceDigest: sha256.Sum256([]byte(key)),
	}, nil
}

// localIdentity is the credential-independent identity used by local teardown.
// The provider ID plus the exact attempt/binding selector is the whole guard, so
// a missing or rotated inference reference can never strand a local record. The
// digest is deliberately zero: callers of Cancel/Remove must not depend on it.
func localIdentity(spec configured.ProviderSpec, revision string) opendesign.Identity {
	base, _ := opendesign.CanonicalBase(spec.BaseURL)
	return opendesign.Identity{Provider: spec.ID, BaseURL: base, ConfigRevision: revision}
}

// revalidate confirms, after the work has completed, that the provider is still
// configured at the captured revision. A removed provider is reported as a
// configuration change so a stale response is never trusted.
func (q *quotaCoordinator) revalidate(id, revision string) error {
	_, current, ok, err := q.captureSpec(id)
	if err != nil {
		return err
	}
	if !ok || current != revision {
		return quotaAuthError(409, "config_changed")
	}
	return nil
}

// codeCredentialChanged is the internal marker for the same source reference
// yielding different content. It is never a public code: callers either report
// a safe reauthorization state or normalize it to config_changed.
const codeCredentialChanged = "credential_changed"

// resolveCurrent reads the credential source again for the post-response check.
// It performs only local source I/O and is never called while a routing,
// coordinator or manager lock is held.
func (q *quotaCoordinator) resolveCurrent(ctx context.Context, spec configured.ProviderSpec) (string, error) {
	if q.revalidateResolve != nil {
		return q.revalidateResolve(ctx, spec.Credential)
	}
	return credentials.Resolve(ctx, spec.Credential)
}

// revalidateCredential re-reads the provider and revision and resolves the
// inference credential again, outside every routing and coordinator lock. A
// response is only accepted when the provider is still published at the same
// revision and the credential content is byte-identical to the identity the
// operation started with; otherwise the older account result must not be
// surfaced. The returned identity is the freshly validated one.
func (q *quotaCoordinator) revalidateCredential(ctx context.Context, captured quotaProvider, original opendesign.Identity) (opendesign.Identity, error) {
	spec, revision, ok, err := q.captureSpec(captured.spec.ID)
	if err != nil {
		return opendesign.Identity{}, err
	}
	if !ok || revision != captured.revision {
		return opendesign.Identity{}, quotaAuthError(409, "config_changed")
	}
	base, canonical := opendesign.CanonicalBase(spec.BaseURL)
	if !canonical {
		return opendesign.Identity{}, quotaAuthError(409, "config_changed")
	}
	key, resolveErr := q.resolveCurrent(ctx, spec)
	// The local read above can take time. A publication or deletion that lands
	// during it replaces the provider this response describes, so check the
	// latest publication again before any return path — including a resolution
	// error or a digest change — accepts the captured identity.
	if err := q.revalidate(captured.spec.ID, captured.revision); err != nil {
		return opendesign.Identity{}, err
	}
	if resolveErr != nil || !credentials.ValidKey(key) {
		if ctx.Err() != nil {
			return opendesign.Identity{}, quotaAuthError(503, codeQuotaAuthUnavailable)
		}
		return opendesign.Identity{}, quotaAuthError(409, codeCredentialChanged)
	}
	fresh := opendesign.Identity{
		Provider:        spec.ID,
		BaseURL:         base,
		ConfigRevision:  revision,
		InferenceDigest: sha256.Sum256([]byte(key)),
	}
	if fresh.InferenceDigest != original.InferenceDigest {
		// The same source reference now yields different content, so the
		// captured account identity no longer describes the current provider.
		return opendesign.Identity{}, quotaAuthError(409, codeCredentialChanged)
	}
	return fresh, nil
}

// normalizeCredentialChange maps the internal rotation marker onto the public
// configuration-changed conflict for operations that must not return data.
func normalizeCredentialChange(err error) error {
	var cfg *control.ConfigError
	if errors.As(err, &cfg) && cfg != nil && cfg.Code == codeCredentialChanged {
		return quotaAuthError(409, "config_changed")
	}
	return err
}

func (q *quotaCoordinator) status(ctx context.Context, provider string) (opendesign.AuthState, error) {
	if q == nil || q.manager == nil {
		return opendesign.AuthState{}, quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	captured, err := q.captureProvider(provider)
	if err != nil {
		return opendesign.AuthState{}, err
	}
	identity, err := q.resolveIdentity(ctx, captured)
	if err != nil {
		var cfg *control.ConfigError
		if errors.As(err, &cfg) && cfg.Code == "credential_unavailable" {
			// The binding cannot be verified without the inference credential,
			// so report a reauthorization state instead of a fabricated one.
			return authRequiredState(provider, captured.revision), nil
		}
		return opendesign.AuthState{}, err
	}
	state, err := q.manager.Status(ctx, identity)
	if err != nil {
		return opendesign.AuthState{}, err
	}
	if _, err := q.revalidateCredential(ctx, captured, identity); err != nil {
		var cfg *control.ConfigError
		if errors.As(err, &cfg) && cfg.Code == codeCredentialChanged {
			// The reference rotated between the two reads: the captured
			// binding no longer describes the current provider credential, so a
			// read reports a reauthorization state instead of a stale one.
			return authRequiredState(provider, captured.revision), nil
		}
		return opendesign.AuthState{}, err
	}
	if state.Status == opendesign.AuthStatusNone && state.BindingRevision == "" && state.ErrorCode == opendesign.CodeConfigChanged {
		// The manager found a stored binding that the current inference
		// credential cannot open. Report reauthorization instead of an
		// internal code.
		return authRequiredState(provider, captured.revision), nil
	}
	return state, nil
}

// authRequiredState is the safe projection used when the binding cannot be
// verified with the current inference credential. It never carries account
// labels, a binding revision or an attempt.
func authRequiredState(provider, revision string) opendesign.AuthState {
	return opendesign.AuthState{
		Provider:       provider,
		ConfigRevision: revision,
		Status:         opendesign.AuthStatusError,
		ErrorCode:      "auth_required",
		Warnings:       []string{},
	}
}

func (q *quotaCoordinator) start(ctx context.Context, provider, configRevision string) (opendesign.AuthState, error) {
	if q == nil || q.manager == nil {
		return opendesign.AuthState{}, quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	captured, err := q.captureProvider(provider)
	if err != nil {
		return opendesign.AuthState{}, err
	}
	if configRevision != captured.revision {
		return opendesign.AuthState{}, quotaAuthError(409, "config_changed")
	}
	identity, err := q.resolveIdentity(ctx, captured)
	if err != nil {
		return opendesign.AuthState{}, err
	}
	state, err := q.manager.Start(ctx, identity)
	if err != nil {
		return opendesign.AuthState{}, err
	}
	if _, err := q.revalidateCredential(ctx, captured, identity); err != nil {
		return opendesign.AuthState{}, normalizeCredentialChange(err)
	}
	return state, nil
}

func (q *quotaCoordinator) poll(ctx context.Context, provider, attemptID string) (opendesign.AuthState, error) {
	if q == nil || q.manager == nil {
		return opendesign.AuthState{}, quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	captured, err := q.captureProvider(provider)
	if err != nil {
		return opendesign.AuthState{}, err
	}
	identity, err := q.resolveIdentity(ctx, captured)
	if err != nil {
		return opendesign.AuthState{}, err
	}
	state, err := q.manager.Poll(ctx, identity, attemptID)
	if err != nil {
		return opendesign.AuthState{}, err
	}
	if _, err := q.revalidateCredential(ctx, captured, identity); err != nil {
		return opendesign.AuthState{}, normalizeCredentialChange(err)
	}
	return state, nil
}

// confirm serializes with removal and configuration commits. The manager write
// happens after the decision read lock has been released.
func (q *quotaCoordinator) confirm(ctx context.Context, provider, attemptID, configRevision string) (opendesign.AuthState, error) {
	if q == nil || q.manager == nil {
		return opendesign.AuthState{}, quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	q.gate.Lock()
	defer q.gate.Unlock()
	captured, err := q.captureProvider(provider)
	if err != nil {
		return opendesign.AuthState{}, err
	}
	if configRevision != captured.revision {
		return opendesign.AuthState{}, quotaAuthError(409, "config_changed")
	}
	identity, err := q.resolveIdentity(ctx, captured)
	if err != nil {
		return opendesign.AuthState{}, err
	}
	unlock := q.lockSamplingScopes(ctx, provider)
	if unlock == nil {
		return opendesign.AuthState{}, quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	previousRevision := ""
	if previous, bindErr := q.manager.Binding(ctx, identity); bindErr == nil {
		previousRevision = previous.Revision
	}
	state, err := q.manager.Confirm(ctx, identity, attemptID)
	if err == nil && state.Status == opendesign.AuthStatusBound && state.BindingRevision != "" && state.BindingRevision != previousRevision && q.sampling != nil {
		q.sampling.breakScopes(provider)
	}
	unlock()
	if err != nil {
		return opendesign.AuthState{}, err
	}
	fresh, err := q.revalidateCredential(ctx, captured, identity)
	if err != nil {
		return opendesign.AuthState{}, normalizeCredentialChange(err)
	}
	if state.Status != opendesign.AuthStatusBound || state.BindingRevision == "" {
		// A duplicate or non-awaiting confirmation reports its safe current
		// state; it never claims a binding the document does not hold.
		return state, nil
	}
	binding, bindErr := q.manager.Binding(ctx, fresh)
	if bindErr != nil || binding.Revision != state.BindingRevision {
		return opendesign.AuthState{}, quotaAuthError(409, "config_changed")
	}
	return state, nil
}

// cancel is local teardown of exactly one attempt. The provider and the exact
// attempt ID select the record, so a rotated inference reference, an unrelated
// configuration publication or an unavailable credential cannot strand it. A
// newer attempt has a different ID and is never canceled by a stale selector.
func (q *quotaCoordinator) cancel(ctx context.Context, provider, attemptID string) (opendesign.AuthState, error) {
	if q == nil || q.manager == nil {
		return opendesign.AuthState{}, quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	spec, revision, ok, err := q.captureSpec(provider)
	if err != nil {
		return opendesign.AuthState{}, err
	}
	if !ok {
		return opendesign.AuthState{}, quotaAuthError(404, "provider_not_found")
	}
	if _, canonical := opendesign.CanonicalBase(spec.BaseURL); !canonical {
		return opendesign.AuthState{}, quotaAuthError(404, codeQuotaAuthUnsupported)
	}
	state, err := q.manager.Cancel(ctx, q.teardownIdentity(ctx, spec, revision), attemptID)
	if err != nil {
		return opendesign.AuthState{}, err
	}
	return safeUnusableState(state), nil
}

// safeUnusableState replaces an internal binding-mismatch code on a projection
// with the public reauthorization state. It never rewrites a usable binding.
func safeUnusableState(state opendesign.AuthState) opendesign.AuthState {
	if state.BindingRevision != "" || state.ErrorCode != opendesign.CodeConfigChanged {
		return state
	}
	return authRequiredState(state.Provider, state.ConfigRevision)
}

// teardownIdentity prefers the resolved inference identity so the returned
// projection is accurate (a still-valid binding keeps reporting bound), and
// falls back to the credential-independent identity when the reference is
// missing or rotated. Teardown itself never depends on which one is used.
func (q *quotaCoordinator) teardownIdentity(ctx context.Context, spec configured.ProviderSpec, revision string) opendesign.Identity {
	if identity, err := resolveIdentityForSpec(ctx, spec, revision); err == nil {
		return identity
	}
	return localIdentity(spec, revision)
}

// remove serializes with confirmation and configuration commits so a late result
// can never repopulate a removed binding. It is local teardown of exactly the
// named binding revision: the provider ID plus that exact revision select the
// record, so a missing or rotated inference reference cannot strand it. A newer
// binding has a different revision and is therefore never removed by a stale
// selector.
func (q *quotaCoordinator) remove(ctx context.Context, provider, bindingRevision string) (opendesign.AuthState, error) {
	if q == nil || q.manager == nil {
		return opendesign.AuthState{}, quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	q.gate.Lock()
	defer q.gate.Unlock()
	captured, err := q.captureProvider(provider)
	if err != nil {
		return opendesign.AuthState{}, err
	}
	unlock := q.lockSamplingScopes(ctx, provider)
	if unlock == nil {
		return opendesign.AuthState{}, quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	state, err := q.manager.Remove(ctx, localIdentity(captured.spec, captured.revision), bindingRevision)
	if err == nil && q.sampling != nil {
		q.sampling.breakScopes(provider)
	}
	unlock()
	if err != nil {
		return opendesign.AuthState{}, err
	}
	// Configuration writes are serialized with this removal, so the provider is
	// still published at the captured revision. Re-reading it keeps a future
	// ungated writer from returning a stale success.
	if err := q.revalidate(provider, captured.revision); err != nil {
		return opendesign.AuthState{}, err
	}
	return state, nil
}

// Query is the quota adapter for one provider. The legacy vendors keep their
// existing reader; OpenDesign requires a usable persistent binding, and its
// cache identity is fenced by the binding revision and inference digest.
func (q *quotaCoordinator) Query(ctx context.Context, p configured.ProviderSpec, revision string, refresh bool, checks ...func(context.Context) string) quota.Report {
	if q == nil || q.legacy == nil {
		return openDesignQuotaReport(p.ID, revision, "unavailable", codeQuotaAuthUnavailable)
	}
	if q.sampling != nil {
		ctx = quota.WithSamplingGeneration(ctx, q.sampling.order())
	}
	// Admission and closing validation share the caller's budget, not the
	// detached worker's pre-send or upstream budget. The freeze's scheduled read
	// is the one caller that must instead await its shared completion within the
	// manager's own lifetime.
	ctx, cancel := quota.CallerContext(ctx)
	defer cancel()
	base, canonical := opendesign.CanonicalBase(p.BaseURL)
	if !canonical {
		return q.legacy.Get(ctx, p, revision, refresh, checks...)
	}
	if q.manager == nil || q.client == nil {
		return openDesignQuotaReport(p.ID, revision, "unavailable", codeQuotaAuthUnavailable)
	}
	key, err := q.legacy.ResolveCredential(ctx, p.Credential)
	if ctx.Err() != nil {
		return openDesignQuotaReport(p.ID, revision, "unavailable", "timeout")
	}
	if err != nil || !credentials.ValidKey(key) {
		return openDesignQuotaReport(p.ID, revision, "auth_required", "auth_required")
	}
	if expected := quota.ExpectedCredentialDigest(ctx); expected != "" && credentials.CredentialDigest(key) != expected {
		// The source rotated between the freeze's digest check and this
		// resolution. This report must never be attributed to the rejected
		// account or reach the vendor under another credential.
		return openDesignQuotaReport(p.ID, revision, "unavailable", "identity_mismatch")
	}
	identity := opendesign.Identity{Provider: p.ID, BaseURL: base, ConfigRevision: revision, InferenceDigest: sha256.Sum256([]byte(key))}
	binding, err := q.manager.Binding(ctx, identity)
	if ctx.Err() != nil {
		return openDesignQuotaReport(p.ID, revision, "unavailable", "timeout")
	}
	if err != nil {
		return openDesignQuotaReport(p.ID, revision, "auth_required", "auth_required")
	}
	request := quota.ReadRequest{
		Provider:           p.ID,
		ConfigRevision:     revision,
		BaseURL:            base,
		Vendor:             "opendesign",
		BindingRevision:    binding.Revision,
		Identity:           openDesignCacheIdentity(binding, identity.InferenceDigest),
		ResolvedIdentity:   identity.InferenceDigest,
		Credential:         p.Credential,
		CredentialDigest:   p.CredentialDigest,
		SamplingGeneration: quota.SamplingGeneration(ctx),
		Read: func(ctx context.Context) quota.Report {
			return opendesign.ReadQuota(ctx, q.client, binding)
		},
		// A read that waited behind another account must not send under a
		// binding, credential or workspace that moved while it queued. The check
		// stops as soon as the caller budget runs out; the service treats that as
		// an unverified budget, never as a queued or credential answer.
		Revalidate: func(ctx context.Context) string {
			currentKey, keyErr := q.legacy.ResolveCredential(ctx, p.Credential)
			if keyErr != nil || !credentials.ValidKey(currentKey) ||
				sha256.Sum256([]byte(currentKey)) != identity.InferenceDigest {
				return "auth_required"
			}
			current, bindErr := q.manager.Binding(ctx, identity)
			if bindErr != nil || current.Revision != binding.Revision ||
				current.Workspace.WorkspaceID != binding.Workspace.WorkspaceID ||
				current.Workspace.MemberID != binding.Workspace.MemberID {
				return "auth_required"
			}
			for _, check := range checks {
				if check == nil {
					continue
				}
				if code := check(ctx); code != "" {
					return code
				}
				if ctx.Err() != nil {
					return ""
				}
			}
			return ""
		},
	}
	// GetPrepared runs the binding check before returning, using the same
	// context. Keep the established OpenDesign auth-required projection.
	report := q.legacy.GetPrepared(ctx, request, refresh)
	if report.ErrorCode == "auth_required" && report.Status == "unavailable" {
		failure := openDesignQuotaReport(p.ID, revision, "auth_required", "auth_required")
		failure.ReadStart = report.ReadStart
		failure.ReadDiscarded = report.ReadDiscarded
		return failure
	}
	return report
}

// openDesignCacheIdentity combines the control credential digest, the fixed
// workspace/member scope, the inference digest and the binding revision. Every
// component is length-prefixed so no two scopes can encode the same bytes.
func openDesignCacheIdentity(binding opendesign.Binding, inference [32]byte) [32]byte {
	h := sha256.New()
	writeIdentityField(h, []byte(binding.ControlKey))
	writeIdentityField(h, []byte(binding.Workspace.WorkspaceID))
	writeIdentityField(h, []byte(binding.Workspace.MemberID))
	writeIdentityField(h, inference[:])
	writeIdentityField(h, []byte(binding.Revision))
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func writeIdentityField(h hash.Hash, value []byte) {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(value)))
	_, _ = h.Write(size[:])
	_, _ = h.Write(value)
}

func openDesignQuotaReport(provider, revision, status, code string) quota.Report {
	report := quota.Report{
		Provider:       provider,
		Vendor:         "opendesign",
		ConfigRevision: revision,
		Status:         status,
		CheckedAt:      time.Now().UTC(),
		Windows:        []quota.Window{},
		Balances:       []quota.Balance{},
	}
	if code != "" {
		report.ErrorCode = code
	}
	return report
}

// WrapSelection serializes a manual pin or unpin with confirmation, removal and
// configuration commits. A pin changes routing state and an unpin reconciles the
// primary, so both are configuration-like writes covered by the same coordinator
// gate; otherwise a stale configuration `PUT` could invalidate a binding and
// then fail its own revision guard. They perform only local credential
// resolution and store work, never an upstream request.
func (q *quotaCoordinator) WrapSelection(pinner control.SelectionPinner) control.SelectionPinner {
	if q == nil || pinner == nil {
		return pinner
	}
	return selectionPinnerFuncs{
		pin: func(ctx context.Context, endpoint, provider, revision string) (control.SelectionResult, error) {
			q.gate.Lock()
			defer q.gate.Unlock()
			return pinner.Pin(ctx, endpoint, provider, revision)
		},
		unpin: func(ctx context.Context, endpoint string) (control.SelectionResult, error) {
			q.gate.Lock()
			defer q.gate.Unlock()
			return pinner.Unpin(ctx, endpoint)
		},
	}
}

// WrapConfiguration serializes every control configuration write with
// confirmation and removal. An identity-changing or deleting write first persists
// the binding invalidation; the inference document is only then handed to the
// existing router transaction.
//
// The wrapper stays active when the persistent manager is unavailable (an unsafe
// or corrupt private binding document). Configuration and selection coordination
// must still cover that case: a write that deletes a provider or moves its
// inference identity would need to invalidate a binding that may still exist on
// disk. Without the manager that invalidation cannot be persisted, so the write
// is refused rather than allowed to revive a stale binding after a repair or
// restart. Unrelated edits keep working and never touch the binding document.
func (q *quotaCoordinator) WrapConfiguration(api control.ConfigurationAPI) control.ConfigurationAPI {
	if q == nil {
		return api
	}
	put := api.Put
	api.Put = func(ctx context.Context, in control.ConfigUpdate) (control.ConfigResult, error) {
		return q.putConfiguration(ctx, in, put)
	}
	if api.SwitchModel != nil {
		switched := api.SwitchModel
		api.SwitchModel = func(ctx context.Context, endpoint, model string) (control.ModelResult, error) {
			q.gate.Lock()
			defer q.gate.Unlock()
			return switched(ctx, endpoint, model)
		}
	}
	return api
}

func (q *quotaCoordinator) putConfiguration(ctx context.Context, in control.ConfigUpdate, put func(context.Context, control.ConfigUpdate) (control.ConfigResult, error)) (control.ConfigResult, error) {
	q.gate.Lock()
	defer q.gate.Unlock()
	// A stale request is refused by the router transaction anyway. Checking the
	// base revision first keeps it from destroying a usable binding that the
	// rejected write would never have changed.
	if err := q.checkBaseRevision(in.BaseRevision); err != nil {
		return control.ConfigResult{}, err
	}
	before, additions, orphanCleanup, snapshot, err := q.identityChanges(ctx, in)
	if err != nil {
		return control.ConfigResult{}, err
	}
	invalidate := make([]string, 0, len(before)+len(additions)+len(orphanCleanup))
	invalidate = append(append(append(invalidate, before...), additions...), orphanCleanup...)
	// Only a deletion or an identity change of an existing provider can have
	// removed a real binding; a defensive addition cleanup never warns.
	invalidated := len(before) > 0
	if len(invalidate) > 0 {
		if q.manager == nil {
			// The private binding document could not be read, so any binding this
			// change must retire cannot be identified or removed. Allowing the
			// write would let a later repair or restart re-attribute the stale
			// record to the new identity, so the identity change is refused and
			// the inference document stays untouched.
			return control.ConfigResult{}, quotaAuthError(503, codeQuotaInvalFailed)
		}
		sort.Strings(invalidate)
		unlock := q.lockSamplingScopes(ctx, invalidate...)
		if unlock == nil {
			return control.ConfigResult{}, quotaAuthError(503, codeQuotaInvalFailed)
		}
		result, invalidateErr := q.manager.InvalidateBindings(ctx, invalidate)
		if invalidateErr == nil && result.Committed && q.sampling != nil {
			// A sampled OpenDesign binding was already removed, even if the
			// later router document write fails. Do not retire legacy accounts.
			var bound []string
			q.sampling.mu.Lock()
			for _, id := range before {
				if q.sampling.scopes[id].account.vendor == "opendesign" {
					bound = append(bound, id)
				}
			}
			q.sampling.mu.Unlock()
			q.sampling.breakScopes(bound...)
		}
		unlock()
		if invalidateErr != nil || !result.Committed {
			// A binding that could not be persisted as invalid must block the
			// identity change rather than silently keep a stale account.
			return control.ConfigResult{}, quotaAuthError(503, codeQuotaInvalFailed)
		}
	}
	out, putErr := put(ctx, in)
	if putErr != nil {
		if invalidated {
			return out, withQuotaInvalidationWarning(putErr)
		}
		return out, putErr
	}
	// Reconcile the published configuration after the commit and drop cached
	// projections for every provider whose presence or identity moved.
	if q.legacy == nil {
		return out, nil
	}
	if after, afterErr := q.providerFingerprints(ctx); afterErr == nil {
		for id, fingerprint := range after {
			if previous, existed := snapshot[id]; !existed || previous != fingerprint {
				q.legacy.Invalidate(id)
			}
		}
		for id := range snapshot {
			if _, ok := after[id]; !ok {
				q.legacy.Invalidate(id)
			}
		}
	} else {
		// Without the post-commit identity view, retire only providers known to
		// have existed before this write. A failed write never reaches here.
		for _, id := range invalidate {
			q.legacy.Invalidate(id)
		}
	}
	return out, nil
}

func (q *quotaCoordinator) lockSamplingScopes(ctx context.Context, providers ...string) func() {
	if q.sampling == nil {
		return func() {}
	}
	return q.sampling.lockScope(ctx, providers...)
}

func withQuotaInvalidationWarning(err error) error {
	var cfg *control.ConfigError
	if errors.As(err, &cfg) && cfg != nil {
		copied := *cfg
		copied.Reason = quotaBindingInvalidated
		return &copied
	}
	return &control.ConfigError{Status: 503, Code: "config_mutation_unavailable", Message: quotaBindingInvalidatedMessage, Reason: quotaBindingInvalidated}
}

// identityChanges names the providers whose persistent quota binding must be
// removed before this configuration write: deleted providers and providers whose
// inference base, preset or credential source/content changes. A name, model,
// target-group or any other unrelated edit is not a change.
func (q *quotaCoordinator) identityChanges(ctx context.Context, in control.ConfigUpdate) ([]string, []string, []string, map[string]string, error) {
	current, err := q.captureSpecs()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	snapshot := make(map[string]string, len(current))
	requested := make(map[string]credentials.RouterProvider, len(in.Providers))
	for _, provider := range in.Providers {
		requested[provider.ID] = provider
	}
	changes := make([]string, 0, len(current))
	// orphanCleanup only drops defensive leftovers for providers that never
	// held a binding; unlike a deletion it must not produce a re-login warning.
	orphanCleanup := make([]string, 0, 2)
	seen := make(map[string]struct{}, len(current))
	for id, spec := range current {
		seen[id] = struct{}{}
		next, present := requested[id]
		_, canonical := opendesign.CanonicalBase(spec.BaseURL)
		if quota.Supported(spec.BaseURL) || canonical {
			fingerprint, err := q.providerFingerprint(ctx, spec)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			snapshot[id] = fingerprint
		}
		if !present {
			if canonical {
				// A deletion of a provider that can own a binding always clears
				// it, so a re-add can never recover a stale disk record.
				changes = append(changes, id)
			} else {
				orphanCleanup = append(orphanCleanup, id)
			}
			continue
		}
		if !canonical {
			// A binding can only exist for an official OpenDesign base, so no
			// other provider's key is read here. Moving a provider onto such a
			// base still clears any stale record from an out-of-band edit.
			if declaredBase(spec.TemplateID, spec.BaseURL) != declaredBase(requestedPreset(next), next.BaseURL) {
				orphanCleanup = append(orphanCleanup, id)
			}
			continue
		}
		changed, compareErr := inferenceIdentityChanged(ctx, spec, next)
		if compareErr != nil {
			return nil, nil, nil, nil, compareErr
		}
		if changed {
			changes = append(changes, id)
		}
	}
	additions := make([]string, 0, len(requested))
	for id, next := range requested {
		if _, exists := seen[id]; exists {
			continue
		}
		// A newly configured official OpenDesign provider must not inherit a
		// stale private binding left by an out-of-band removal or by a provider
		// that was pointed at the official base before this write.
		if !selectionID(next.ID) || next.Preset != nil {
			continue
		}
		if _, canonical := opendesign.CanonicalBase(next.BaseURL); canonical {
			additions = append(additions, next.ID)
		}
	}
	sort.Strings(changes)
	sort.Strings(additions)
	sort.Strings(orphanCleanup)
	return changes, additions, orphanCleanup, snapshot, nil
}

// checkBaseRevision rejects a stale request before any binding is invalidated.
func (q *quotaCoordinator) checkBaseRevision(base string) error {
	if q.runtime == nil {
		return quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	q.runtime.DecisionRW.RLock()
	view := q.runtime.Load()
	current := ""
	if view != nil {
		current = view.Revision()
	}
	q.runtime.DecisionRW.RUnlock()
	if view == nil || current != base {
		return &control.ConfigError{Status: 409, Code: "config_revision_conflict", Message: "configuration revision has changed"}
	}
	return nil
}

func (q *quotaCoordinator) captureSpecs() (map[string]configured.ProviderSpec, error) {
	if q.runtime == nil {
		return nil, quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	q.runtime.DecisionRW.RLock()
	view := q.runtime.Load()
	out := map[string]configured.ProviderSpec{}
	if view != nil && view.Graph() != nil {
		for _, spec := range view.Graph().Providers() {
			out[spec.ID] = spec
		}
	}
	q.runtime.DecisionRW.RUnlock()
	if view == nil || view.Graph() == nil {
		return nil, quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	return out, nil
}

// Cache invalidation stays separate from durable sampling identity and fences.
func (q *quotaCoordinator) providerFingerprints(ctx context.Context) (map[string]string, error) {
	current, err := q.captureSpecs()
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(current))
	for id, spec := range current {
		if samplingAccount(spec).vendor == "" {
			continue
		}
		fingerprint, err := q.providerFingerprint(ctx, spec)
		if err != nil {
			return nil, err
		}
		out[id] = fingerprint
	}
	return out, nil
}

func (q *quotaCoordinator) providerFingerprint(ctx context.Context, spec configured.ProviderSpec) (string, error) {
	id, _ := configured.ProtocolForAPI(spec.API)
	base := string(id) + "\x00" + declaredBase(spec.TemplateID, spec.BaseURL) + "\x00" + credentialFingerprint(spec.Credential)
	key, err := credentials.Resolve(ctx, spec.Credential)
	if err == nil && credentials.ValidKey(key) {
		sum := sha256.Sum256([]byte(key))
		return base + "\x00key:" + hex.EncodeToString(sum[:]), nil
	}
	if ctx.Err() != nil {
		return "", quotaAuthError(503, codeQuotaAuthUnavailable)
	}
	return base, nil
}

func declaredBase(templateID, baseURL string) string {
	if templateID != "" {
		return "preset:" + templateID
	}
	return "base:" + baseURL
}

func requestedPreset(provider credentials.RouterProvider) string {
	if provider.Preset != nil {
		return *provider.Preset
	}
	return ""
}

// inferenceIdentityChanged reports whether the requested provider would change
// the inference identity a binding depends on. The comparison never sends a
// secret anywhere and is intentionally conservative: an unprovable match counts
// as a change.
func inferenceIdentityChanged(ctx context.Context, spec configured.ProviderSpec, next credentials.RouterProvider) (bool, error) {
	currentProtocol, ok := configured.ProtocolForAPI(spec.API)
	if !ok {
		return true, nil
	}
	switch next.Protocol {
	case "":
		// A write without the required protocol cannot commit; do not destroy a
		// usable binding for an input the version gate rejects.
	case currentProtocol:
		// The protocol itself is unchanged.
	default:
		if _, err := protocol.Parse(string(next.Protocol)); err != nil {
			return false, nil
		}
		return true, nil
	}
	preset := ""
	if next.Preset != nil {
		preset = *next.Preset
	}
	if declaredBase(spec.TemplateID, spec.BaseURL) != declaredBase(preset, next.BaseURL) {
		return true, nil
	}
	switch next.Auth.Type {
	case "keep":
		return false, nil
	case credentials.AuthTypeAPI:
		key := strings.TrimSpace(next.Auth.Key)
		if !credentials.ValidAccountKey(key) {
			// The write will be rejected; do not destroy a usable binding for an
			// input that can never be committed.
			return false, nil
		}
		current, err := credentials.Resolve(ctx, spec.Credential)
		if err != nil || !credentials.ValidKey(current) {
			if ctx.Err() != nil {
				return false, quotaAuthError(503, codeQuotaAuthUnavailable)
			}
			return true, nil
		}
		return current != key, nil
	case credentials.AuthTypeEnv:
		if !validCredentialName(next.Auth.Env) {
			return false, nil
		}
		return spec.Credential.Kind != credentials.KindEnv || spec.Credential.Env != next.Auth.Env, nil
	case credentials.AuthTypeOpenCode:
		if next.Auth.Ref == "" {
			return false, nil
		}
		return spec.Credential.Kind != credentials.KindOpenCode || spec.Credential.ProviderID != next.Auth.Ref, nil
	default:
		return false, nil
	}
}

func validCredentialName(value string) bool {
	return credentials.ValidReferenceText(value, 256)
}
