package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

const (
	CodeConfigConflict            = "config_revision_conflict"
	CodeConfigMutationUnavailable = "config_mutation_unavailable"
	CodeConfigInvalid             = "config_invalid"
	CodeConfigUpgradeRequired     = "config_upgrade_required"
	CodeRouteDecisionChanged      = "route_decision_changed"
	CodeRouteUnstable             = "route_unstable"
	CodeModelNotInLink            = "model_not_in_link"
	selectionFinalizeTimeout      = 5 * time.Second
)

// ConfigUpdate is a private command, not a response DTO. It may contain new keys
// and must never be logged or returned. Retired IDs are exclusively Core-owned.
// Manual selection is a pin (Router.Pin), never part of a configuration PUT.
type ConfigUpdate struct {
	RouterVersion int
	BaseRevision  string
	Models        []credentials.RouterModel
	// ClearModelPrices is the explicit control-only price-clear action. A
	// missing entry preserves the saved custom price.
	ClearModelPrices []string
	Providers        []credentials.RouterProvider
	Links            []credentials.RouterLink
	// Schedules and Groups preserve field presence. A nil pointer keeps the
	// current policy part; a non-nil pointer replaces it, including an explicit
	// empty array.
	Schedules *[]routepolicy.Schedule
	Groups    *[]routepolicy.Group
	// MaxConcurrentRequests preserves presence: nil keeps the saved global
	// concurrency, non-nil replaces it.
	MaxConcurrentRequests    *int
	UpstreamAccountExclusive *bool
	FirstTokenTimeout        *credentials.RouterFirstTokenTimeout
	FailoverPatienceSeconds  *int
	ImageFallback            *credentials.RouterImageFallback
	Pricing                  *credentials.RouterPricing
}

type ConfigMutationResult struct {
	Revision   string
	Warnings   []string
	Selections map[string]ConfigSelectionResult
}

type ConfigSelectionResult struct {
	Provider   string
	Generation int64
	Changed    bool
}

type ModelSwitchResult struct {
	Endpoint, PreviousModel, Model, Provider, Revision string
	Changed                                            bool
	Generation                                         int64 // Zero, with empty Provider, means no selection.
	Warnings                                           []string
}

func (r *Router) PutConfig(ctx context.Context, in ConfigUpdate) (ConfigMutationResult, error) {
	previous := map[string]string{}
	view, warnings, err := r.mutateConfiguration(ctx, nil, func(doc credentials.RouterDocument, current *configured.View, _ time.Time) (credentials.RouterDocument, bool, error) {
		if in.RouterVersion != 0 && in.RouterVersion < doc.Version {
			return doc, false, sessionErr(CodeConfigUpgradeRequired, "the writer does not support the saved router version")
		}
		if in.BaseRevision != current.Revision() {
			return doc, false, sessionErr(CodeConfigConflict, "configuration revision has changed")
		}
		for _, ep := range current.Graph().Endpoints() {
			if cell := r.selections[ep.ID]; cell != nil {
				if row := cell.current.Load(); row != nil {
					previous[ep.ID] = row.ProviderID
				}
			}
		}
		next, err := credentials.BuildRouterCandidateExt(doc, in.Models, in.Providers, slices.Clone(in.Links), in.Schedules, in.Groups, in.MaxConcurrentRequests,
			credentials.RouterCandidateExtras{FirstTokenTimeout: in.FirstTokenTimeout, FailoverPatienceSeconds: in.FailoverPatienceSeconds, ImageFallback: in.ImageFallback, Pricing: in.Pricing, ClearModelPrices: in.ClearModelPrices},
			in.UpstreamAccountExclusive)
		if err != nil {
			return next, false, err
		}
		if in.RouterVersion != 0 && in.RouterVersion < next.Version {
			return doc, false, sessionErr(CodeConfigUpgradeRequired, "instance fields require a version 7 writer")
		}
		return next, true, nil
	})
	if err != nil {
		return ConfigMutationResult{}, err
	}
	// The receipt reports each route's primary after publication; changed marks
	// a provider the publication realigned, since PUTs no longer carry explicit
	// selections.
	selections := map[string]ConfigSelectionResult{}
	for _, ep := range view.Graph().Endpoints() {
		result := ConfigSelectionResult{}
		if cell := r.selections[ep.ID]; cell != nil {
			if row := cell.current.Load(); row != nil {
				result.Provider, result.Generation, result.Changed = row.ProviderID, row.Generation, previous[ep.ID] != row.ProviderID
			}
		}
		selections[ep.ID] = result
	}
	return ConfigMutationResult{Revision: view.Revision(), Warnings: warnings, Selections: selections}, nil
}

func (r *Router) SwitchModel(ctx context.Context, endpointID, modelID string) (ModelSwitchResult, error) {
	result := ModelSwitchResult{Endpoint: endpointID}
	view, warnings, err := r.mutateConfiguration(ctx, nil, func(doc credentials.RouterDocument, _ *configured.View, _ time.Time) (credentials.RouterDocument, bool, error) {
		if !credentials.ValidLinkID(endpointID) {
			return doc, false, sessionErr("endpoint_not_found", "endpoint is not configured")
		}
		// Build the candidate from an independent link slice. The document read
		// above is also the base snapshot for the allocation publication; an
		// in-place model change would mutate that snapshot and make the base
		// compile disagree with the running view.
		next := doc
		next.Links = slices.Clone(doc.Links)
		for i := range next.Links {
			l := &next.Links[i]
			if l.ID != endpointID {
				continue
			}
			if !credentials.ValidAccountID(modelID) || !slices.Contains(l.Models, modelID) {
				return doc, false, sessionErr(CodeModelNotInLink, "model is not in the link model list")
			}
			result.PreviousModel, result.Model, result.Changed = l.Model, modelID, l.Model != modelID
			l.Model = modelID
			return next, result.Changed, nil
		}
		return doc, false, sessionErr("endpoint_not_found", "endpoint is not configured")
	}, func() {
		// Capture the aligned row before releasing the transaction locks.
		if cell := r.selections[endpointID]; cell != nil {
			if row := cell.current.Load(); row != nil {
				result.Provider, result.Generation = row.ProviderID, row.Generation
			}
		}
	})
	if err != nil {
		return ModelSwitchResult{}, err
	}
	result.Revision, result.Warnings = view.Revision(), warnings
	return result, nil
}

// mutateConfiguration is the original mutateAccounts transaction, generalized to
// the one router document. Legacy documents keep the original single
// MutationMu → DecisionRW WRITE section. Documents that contain allocation
// groups use the durable publication path: a short pending mark, then the
// snapshot/compile/stage/save/same-source resolve outside DecisionRW, and a
// short publish. No caller context or independent transaction/worker owns
// post-rename finalization.
func (r *Router) mutateConfiguration(ctx context.Context, selections map[string]string, build func(credentials.RouterDocument, *configured.View, time.Time) (credentials.RouterDocument, bool, error), capture ...func()) (*configured.View, []string, error) {
	if r.compileCandidate == nil || r.routerPath == "" {
		return nil, nil, sessionErr(CodeConfigMutationUnavailable, "configuration mutations are unavailable")
	}
	// Publication wakes the coordinator only after the deferred lock releases
	// below have run. No EnsurePrimary or other authority reacquisition
	// happens while MutationMu or DecisionRW is still held.
	published := false
	defer func() {
		if published {
			r.WakePrimaries()
		}
	}()
	r.runtime.MutationMu.Lock()
	defer r.runtime.MutationMu.Unlock()
	defer func() {
		if published && r.runtime.configPublished != nil {
			r.runtime.configPublished(r.runtime.Load())
		}
	}()
	doc, baseDigest, err := r.readRouterSnapshot(r.routerPath)
	if err != nil {
		return nil, nil, sessionErr(CodeConfigMutationUnavailable, "the router document could not be read")
	}
	r.runtime.DecisionRW.RLock()
	current := r.runtime.Load()
	at := r.now().UTC()
	next, changed, err := build(doc, current, at)
	if err != nil {
		r.runtime.DecisionRW.RUnlock()
		return nil, nil, err
	}
	if !changed {
		for _, fn := range capture {
			fn()
		}
		r.runtime.DecisionRW.RUnlock()
		return current, []string{}, nil
	}
	r.runtime.DecisionRW.RUnlock()
	if len(current.Graph().AllocationRules()) != 0 || documentHasAllocationGroups(next) {
		return r.publishAllocationConfiguration(ctx, current, doc, baseDigest, next, at, selections, func() { published = true }, capture...)
	}

	// Legacy/no-allocation publications keep the original lock ownership.
	r.runtime.DecisionRW.Lock()
	defer r.runtime.DecisionRW.Unlock()
	next, candidate, err := r.prepareConfigurationCandidate(ctx, doc, current, next)
	if err != nil {
		return nil, nil, err
	}
	// An absent link may still have orphaned rows after an earlier committed
	// deletion's failed finalization (including before restart). Reclaim those
	// rows before allowing its name back onto disk; otherwise restart could
	// mistake them for this new link's valid selection/binding. This never
	// changes routing state for a currently configured link.
	for _, ep := range candidate.Graph().Endpoints() {
		if _, exists := current.Graph().Endpoint(ep.ID); exists {
			continue
		}
		if err := r.store.DeleteEndpointRoutingState(ctx, ep.ID); err != nil {
			return nil, nil, sessionErr(CodeConfigMutationUnavailable, "previous link routing state could not be cleared")
		}
		delete(r.pendingCleanup, ep.ID)
	}
	result, err := r.writeRouter(ctx, r.routerPath, next)
	if err != nil || !result.Committed {
		return nil, nil, sessionErr(CodeConfigMutationUnavailable, "the router document could not be committed")
	}
	finalizeCtx, cancel := context.WithDeadline(context.Background(), result.CommittedAt.Add(selectionFinalizeTimeout))
	defer cancel()
	warnings := orderWarnings(result.Warnings)
	previous := make(map[string]store.EndpointSelection, len(r.selections))
	for id, cell := range r.selections {
		if row := cell.current.Load(); row != nil {
			previous[id] = *row
		}
	}
	r.runtime.publishCandidateLocked(candidate)
	published = true
	r.reconcilePinsAfterPublishLocked(ctx, candidate, at)
	warnings = append(warnings, r.alignLockedAt(finalizeCtx, candidate, at, selections)...)
	for _, ep := range candidate.Graph().Endpoints() {
		if old, ok := previous[ep.ID]; ok {
			row := r.selections[ep.ID].current.Load()
			if row != nil && old.ProviderID != row.ProviderID {
				warnings = append(warnings, "selection_changed:"+ep.ID)
			}
		}
		if old, ok := current.Graph().Endpoint(ep.ID); ok && old.Limit != ep.Limit {
			warnings = append(warnings, "declaration_limits_changed:"+ep.ID)
		}
	}
	for _, fn := range capture {
		fn()
	}
	return candidate, orderWarnings(warnings), nil
}

// prepareConfigurationCandidate performs the candidate work shared by both
// publication paths: version adjustment, canonical compile, local auth
// preflight and optional snapshot-budget validation. It never reads or writes
// router.json and never acquires an authority lock; callers decide where the
// credential and validation boundary I/O belongs.
func (r *Router) prepareConfigurationCandidate(ctx context.Context, doc credentials.RouterDocument, current *configured.View, next credentials.RouterDocument) (credentials.RouterDocument, *configured.View, error) {
	var err error
	if next.Version < 4 {
		next, err = credentials.BuildRouterCandidate(doc, next.Models, next.Providers, next.Links, nil, nil, nil)
		if err != nil {
			return next, nil, err
		}
	}
	// Both publication paths seal changed plaintext keys here, before the
	// candidate is compiled, digested or written. The compile, allocation
	// digest and committed bytes therefore describe the same protected
	// document; retained marker and ciphertexts stay byte-for-byte unchanged.
	next, err = credentials.SealRouterCandidateKeys(next, filepath.Dir(r.routerPath))
	if err != nil {
		return next, nil, err
	}
	revision, err := randomViewRevision()
	if err != nil {
		return next, nil, sessionErr(CodeInternal, "a view revision could not be generated")
	}
	candidate, err := r.compileCandidate(next, revision)
	if err != nil {
		var field *credentials.RouterValidationError
		if errors.As(err, &field) {
			return next, nil, field
		}
		return next, nil, sessionErr(CodeConfigInvalid, "the candidate view could not be compiled")
	}
	if candidate == nil || candidate.Revision() != revision {
		return next, nil, sessionErr(CodeConfigInvalid, "the candidate view is invalid")
	}
	// API keys belong to the private candidate and were structurally validated by
	// BuildRouterCandidate/ReadRouter, never the old managed document reader.
	// Only new/changed auth needs local preflight; model switches change no auth.
	for i, p := range next.Providers {
		if p.Auth.Type == credentials.AuthTypeAPI || slices.ContainsFunc(doc.Providers, func(old credentials.RouterProvider) bool {
			return old.ID == p.ID && old.Auth == p.Auth
		}) {
			continue
		}
		spec, ok := candidate.Graph().Provider(p.ID)
		if !ok {
			return next, nil, sessionErr(CodeConfigInvalid, "candidate provider is missing")
		}
		key, err := r.resolve(ctx, spec.Credential)
		if err != nil || !credentials.ValidAccountKey(key) {
			return next, nil, &credentials.RouterValidationError{Path: fmt.Sprintf("providers[%d].auth", i), Reason: "credential is locally unavailable"}
		}
	}
	if r.validateCandidate != nil {
		if err := r.validateCandidate(candidate); err != nil {
			return next, nil, sessionErr(CodeConfigInvalid, "candidate snapshot budget is unavailable")
		}
	}
	return next, candidate, nil
}

func orderWarnings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, warning := range in {
		if warning != "" && !slices.Contains(out, warning) {
			out = append(out, warning)
		}
	}
	return out
}

func randomViewRevision() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}
