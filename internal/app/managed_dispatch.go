package app

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/managedselection"
	"sluice/internal/outbound"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
	"sluice/internal/session"
)

const managedAllocationUnsupported = "managed_allocation_unsupported"

// managedFreezer adapts the dispatcher to the managedselection.Freezer
// interface without overloading the existing strict Freeze method.
type managedFreezer struct{ dispatcher *Dispatcher }

func (f managedFreezer) Freeze(ctx context.Context, target managedselection.Target) (managedselection.Frozen, error) {
	return f.dispatcher.FreezeManaged(ctx, target)
}

// Managed data edges. A managed API binding defaults to the ordinary OpenAI
// Responses entry: the request is parsed, audited and converted by the same
// Responses codec and fixed admission as an ordinary request, never through an
// artificial Responses-to-Chat-to-Responses round trip. The Chat entry is kept
// only as an explicit A1 compatibility edge; a failed Responses request is
// never retried or translated into Chat.
const (
	managedDataPath     = "/v1/responses"
	managedChatDataPath = "/v1/chat/completions"
)

// managedDataEdge maps one identified data entry to the managed path it serves.
// Only these known resource/protocol pairs may consume a managed receipt; every
// other /v1 path keeps the ordinary data-token behavior.
func managedDataEdge(rc configured.RequestContext) (string, bool) {
	switch {
	case rc.Protocol == protocol.OpenAIResponses && rc.Resource == string(protocol.OpenAIResponses):
		return managedDataPath, true
	case rc.Protocol == protocol.OpenAIChat && rc.Resource == "chat":
		return managedChatDataPath, true
	default:
		return "", false
	}
}

// FreezeManaged resolves one API target and snapshots its exact route and
// credential value. The target's config_revision must equal the current Core
// digest by equality; an allocation tree is refused before any freeze.
func (d *Dispatcher) FreezeManaged(ctx context.Context, target managedselection.Target) (managedselection.Frozen, error) {
	if target.Kind != managedselection.TargetAPI || target.Validate() != nil {
		return managedselection.Frozen{}, &managedselection.Error{Code: managedselection.CodeTargetUnsupported}
	}
	view := d.runtime.Load()
	if view == nil || view.Graph() == nil {
		return managedselection.Frozen{}, &managedselection.Error{Code: managedselection.CodeTargetUnavailable}
	}
	if view.Revision() != target.ConfigRevision {
		return managedselection.Frozen{}, &managedselection.Error{Code: managedselection.CodeTargetUnavailable}
	}
	route, err := view.Graph().RouteTarget(target.Endpoint, target.Provider, target.Model)
	if err != nil || route.EndpointID != target.Endpoint || route.ProviderID != target.Provider || route.ModelID != target.Model {
		return managedselection.Frozen{}, &managedselection.Error{Code: managedselection.CodeTargetUnsupported}
	}
	if view.Graph().EndpointHasLegacyAllocation(target.Endpoint) {
		return managedselection.Frozen{}, &managedselection.Error{Code: managedselection.CodeManagedAllocationUnsupported}
	}
	credential, err := d.resolveCredential(ctx, route.Credential)
	if err != nil || credential == "" {
		return managedselection.Frozen{}, &managedselection.Error{Code: managedselection.CodeCredentialUnavailable}
	}
	return managedselection.Frozen{
		Target: target, EndpointID: target.Endpoint, ProviderID: target.Provider, PublicModel: target.Model,
		ConfigRevision: view.Revision(), DataPath: managedDataPath, Route: route, Credential: credential,
	}, nil
}

// DispatchManaged sends one receipt-authorized logical request through the
// ordinary data pipeline with a fixed target. It does not implement a second
// dispatcher: client validation, privacy, media, health, capacity, rate-limit
// observation, durable attempts, usage and terminal finalization all run in
// the shared path.
func (d *Dispatcher) DispatchManaged(ctx context.Context, w http.ResponseWriter, rc configured.RequestContext, header http.Header, body json.RawMessage, frozen managedselection.Frozen, authority *managedselection.Authority) error {
	ctx = outbound.WithClientUserAgent(ctx, header)
	if d.privacyService != nil {
		ctx = context.WithValue(ctx, privacyPolicyKey{}, d.privacyService.Freeze())
	}
	// The single-use permit deadline caps every wait and the final send. It is
	// never reset by a capacity wait, a drain wake or a retry decision.
	if !frozen.PermitExpiresAt.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, frozen.PermitExpiresAt)
		defer cancel()
	}
	ctx, facts, finishLog := beginRequestLog(ctx, d.logger, "")
	defer finishLog()
	if frozen.Target.Kind != managedselection.TargetAPI || frozen.Credential == "" || authority == nil ||
		(frozen.DataPath != managedDataPath && frozen.DataPath != managedChatDataPath) {
		return d.failClient(w, rc.Protocol, http.StatusServiceUnavailable, managedAllocationUnsupported, "", safeMessage(managedAllocationUnsupported))
	}
	// An empty protocol is the legacy Chat seam used by direct callers; the
	// data edge always identifies the protocol from its exact path.
	edgeRC := rc
	if edgeRC.Protocol == "" {
		edgeRC.Protocol = protocol.OpenAIChat
	}
	if _, ok := managedDataEdge(edgeRC); !ok {
		return d.failClient(w, rc.Protocol, http.StatusBadRequest, "invalid_request", "", "the managed data edge does not serve this protocol")
	}
	var request gateway.ValidatedRequest
	var err error
	limits := requestbudget.LimitsFrom(ctx)
	if edgeRC.Protocol == protocol.OpenAIChat {
		request, err = d.validateAdmitted(body, limits)
	} else {
		request, err = gateway.ValidateNativeRequestWithin(edgeRC, body, limits)
	}
	if err != nil {
		status, code := classifyBeginError(err)
		facts.beginError(err, code)
		return d.failClient(w, rc.Protocol, status, code, "", beginErrorMessage(err, code))
	}
	if request.Protocol == "" {
		request.Protocol = edgeRC.Protocol
	}
	ctx = protocol.WithRequestAuditCache(ctx, request.AuditCache())
	facts.turn = request.TurnKind
	// The client may name either the link selector (target.endpoint) or the
	// public model id (target.model). The frozen endpoint/model still decides
	// the actual route; this check only rejects an unrelated model.
	if request.Model != frozen.Target.Endpoint && request.Model != frozen.Target.Model {
		facts.errorCode = "target_unsupported"
		return d.failClient(w, rc.Protocol, http.StatusBadRequest, managedselection.CodeTargetUnsupported, "", "the managed binding does not match the requested route")
	}
	rc.EndpointID = frozen.Target.Endpoint
	facts.endpoint = rc.EndpointID
	clientTicket(ctx).Endpoint(rc.EndpointID)
	hash, err := session.IdentifyEndpoint(http.Header{"X-Opencode-Session": {frozen.Session}}, rc.EndpointID, d.secret)
	if err != nil {
		status, code := classifyBeginError(err)
		facts.errorCode = code
		return d.failClient(w, rc.Protocol, status, code, "", safeMessage(code))
	}
	facts.session = shortSession(hash)
	ctx, err = d.admitReasoningCarry(ctx, &request, rc.EndpointID, header, hash)
	if err != nil {
		status, code := classifyBeginError(err)
		facts.beginError(err, code)
		return d.failClient(w, rc.Protocol, status, code, "", beginErrorMessage(err, code))
	}
	d.syncHealthConfig()
	receipt := d.now().UTC()
	sel, _, err := d.router.BeginFixedEntry(ctx, rc.EndpointID, hash, request, receipt, frozen.Target.Provider, frozen.Target.Model, frozen.ConfigRevision)
	if err != nil {
		var appErr *Error
		if errors.As(err, &appErr) {
			facts.errorCode = appErr.Code
			return d.failClient(w, rc.Protocol, appErr.Status, appErr.Code, appErr.RequestID, appErr.Message)
		}
		status, code := classifyBeginError(err)
		facts.beginError(err, code)
		return d.failClient(w, rc.Protocol, status, code, "", beginErrorMessage(err, code))
	}
	facts.selectRequest(sel)
	clientTicket(ctx).Accept(sel.RequestID, sel.Route.EndpointID)
	sel.SetManagedPreSend(func(actual configured.Route, credential string) error {
		return d.verifyManagedSend(frozen, actual, credential, authority)
	})
	return d.runFailover(ctx, w, sel)
}

// verifyManagedSend is the final authority fence. It rechecks the scope/binding
// lifecycle, the actual attempt route, the exact credential value and the
// still-current route before the transport call. A rotated key, revoked scope,
// released binding, different actual target or changed target is a zero-send
// terminal.
func (d *Dispatcher) verifyManagedSend(frozen managedselection.Frozen, actual configured.Route, credential string, authority *managedselection.Authority) error {
	if authority == nil {
		return &Error{Code: managedAllocationUnsupported, Status: http.StatusServiceUnavailable, Message: safeMessage(managedAllocationUnsupported)}
	}
	if err := authority.VerifySend(frozen); err != nil {
		status, code := managedStatusForError(err)
		return &Error{Code: code, Status: status, Message: safeMessage(code)}
	}
	// The actual attempt route must be the frozen target, not merely a target
	// that resolves the same key value. SameTarget proves destination, protocol,
	// wire model, credential source and static headers; the explicit endpoint,
	// provider and model checks prove the instance identity.
	if actual.EndpointID != frozen.Route.EndpointID || actual.ProviderID != frozen.Route.ProviderID ||
		actual.ModelID != frozen.Route.ModelID || !configured.SameTarget(actual, frozen.Route) {
		return &Error{Code: managedselection.CodeTargetUnavailable, Status: http.StatusServiceUnavailable, Message: safeMessage(managedselection.CodeTargetUnavailable)}
	}
	if subtle.ConstantTimeCompare([]byte(credential), []byte(frozen.Credential)) != 1 {
		return &Error{Code: managedselection.CodeCredentialUnavailable, Status: http.StatusServiceUnavailable, Message: safeMessage(managedselection.CodeCredentialUnavailable)}
	}
	view := d.runtime.Load()
	if view == nil || view.Graph() == nil || view.Revision() != frozen.ConfigRevision {
		return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable, Message: safeMessage("config_changed")}
	}
	route, err := view.Graph().RouteTarget(frozen.Target.Endpoint, frozen.Target.Provider, frozen.Target.Model)
	if err != nil || route.EndpointID != frozen.Route.EndpointID || route.ProviderID != frozen.Route.ProviderID ||
		route.ModelID != frozen.Route.ModelID || !configured.SameTarget(route, frozen.Route) {
		return &Error{Code: managedselection.CodeTargetUnavailable, Status: http.StatusServiceUnavailable, Message: safeMessage(managedselection.CodeTargetUnavailable)}
	}
	return nil
}

func managedStatusForError(err error) (int, string) {
	var managed *managedselection.Error
	if !errors.As(err, &managed) || managed.Code == "" {
		return http.StatusServiceUnavailable, managedAllocationUnsupported
	}
	switch managed.Code {
	case managedselection.CodeScopeRevoked, managedselection.CodeScopeExpired,
		managedselection.CodeBindingTerminal, managedselection.CodeBindingExpired, managedselection.CodePermitExpired:
		return http.StatusGone, managed.Code
	case managedselection.CodeCredentialUnavailable, managedselection.CodeTargetUnavailable:
		return http.StatusServiceUnavailable, managed.Code
	case managedselection.CodeManagedAllocationUnsupported:
		return http.StatusServiceUnavailable, managed.Code
	default:
		return http.StatusServiceUnavailable, managed.Code
	}
}
