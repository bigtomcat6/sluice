package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/gateway"
	"sluice/internal/health"
	"sluice/internal/outbound"
	"sluice/internal/protocol"
	"sluice/internal/session"
	"sluice/internal/upstream"
)

// This private digest never enters a DTO, log or persistent row. The credential
// content is independently HMACed by health.Tracker after resolution. The
// compiled protocol is part of the identity even though the API spelling also
// changes with it.
func providerHealthConfig(p configured.ProviderSpec) string {
	id, _ := configured.ProtocolForAPI(p.API)
	// Capacity is local admission metadata, not target or credential identity.
	// Project it out of a copy so a limits-only publication keeps the health
	// ticket reserved before the send. The input graph and its shared maps are
	// never mutated.
	p.Capacity = capacity.Limits{}
	if p.Models != nil {
		models := make(map[string]configured.ModelSpec, len(p.Models))
		for id, m := range p.Models {
			m.Capacity = capacity.Limits{}
			models[id] = m
		}
		p.Models = models
	}
	raw, _ := json.Marshal(struct {
		Protocol protocol.ID             `json:"protocol"`
		Provider configured.ProviderSpec `json:"provider"`
	}{id, p})
	h := sha256.Sum256(append([]byte("modelrouter/provider-health-config/v1\x00"), raw...))
	return hex.EncodeToString(h[:])
}
func (d *Dispatcher) syncHealthConfig() {
	if d.health == nil || d.runtime == nil {
		return
	}
	d.runtime.DecisionRW.RLock()
	defer d.runtime.DecisionRW.RUnlock()
	v := d.runtime.Load()
	active := map[string]string{}
	if v != nil {
		for _, p := range v.Graph().Providers() {
			active[p.ID] = providerHealthConfig(p)
		}
	}
	d.health.ReplaceProviders(active)
}
func (d *Dispatcher) beginHealth(sel *session.RequestSelection, key string) *health.Ticket {
	return d.beginHealthRoute(sel, sel.Route, key, sel.CredentialOrder)
}
func (d *Dispatcher) beginHealthRoute(sel *session.RequestSelection, route configured.Route, key string, order uint64) *health.Ticket {
	if d.health == nil {
		return nil
	}
	d.syncHealthConfig()
	p, ok := sel.FrozenProvider(route.ProviderID)
	if !ok {
		return nil
	}
	currentView := d.runtime.Load()
	if currentView == nil || currentView.Graph() == nil {
		return nil
	}
	current, exists := currentView.Graph().Provider(route.ProviderID)
	currentRoute, routeErr := currentView.Graph().RouteTarget(sel.Route.EndpointID, route.ProviderID, route.ModelID)
	if !exists || routeErr != nil || !configured.SameTarget(route, currentRoute) {
		return nil
	}
	// The current generation supplies the active health key only after the
	// actual target is proven unchanged; a replacement target is never scored.
	p = current
	id := d.health.Identity(providerHealthConfig(p), p.ID, route.ModelID, key)
	return d.health.BeginObserved(d.health.ObserveIdentityAt(id, order))
}

// localHealthExit reports local resource or safety terminates which must not
// apply or clear health even when an earlier HTTP rejection had populated a
// Failure. HTTP status/code facts still flow through Status and ErrorCode.
func localHealthExit(result gateway.RelayResult) bool {
	if result.TerminalState == gateway.TerminalCancelled || result.ErrorCode == gateway.CodeCancelled {
		return true
	}
	// An external pre-semantic abort is a local switch, never upstream illness.
	if result.ProvisionalAbort() {
		return true
	}
	// A provisional stream failure with upstream evidence is real candidate
	// evidence even though its error code is normally a local read/stream code.
	if result.ProvisionalTemporary() {
		return false
	}
	// A validated finite native failure keeps its upstream meaning even when the
	// terminal code also marks a local representation stop (an HTTP 200 error
	// envelope). Malformed, truncated, unknown or over-bound bodies leave
	// Failure zero and stay local; timeout, read, write and pre-dispatch exits
	// keep their own neutral rule above.
	if result.ErrorCode == gateway.CodeUpstreamProtocolMismatch &&
		result.UpstreamStatus == http.StatusOK &&
		result.Failure.Class != upstream.FailureNone &&
		result.Failure.Evidence == upstream.EvidenceNativeProtocol {
		return false
	}
	if result.UpstreamStatus == 0 && result.CommitState == gateway.CommitNo {
		return true
	}
	switch result.ErrorCode {
	case gateway.CodeUpstreamTimeout, gateway.CodeUpstreamReadFailed, gateway.CodeDownstreamWriteFailed,
		gateway.CodeInvalidRequestID, gateway.CodeSSEEventTooLarge, gateway.CodeResponseTooLarge,
		gateway.CodeStreamTruncated, gateway.CodeTransformFailed, gateway.CodeUpstreamProtocolMismatch,
		gateway.CodeThinkingNotObserved, gateway.CodeThinkingBufferLimit,
		"upstream_connect_failed", "config_changed", "router_draining", "internal_error",
		"store_unavailable", "telemetry_unavailable":
		return true
	}
	return false
}

func finishHealth(ticket *health.Ticket, result gateway.RelayResult, retryAfter, clientDigest, sessionDigest string, ordinary400 bool) *health.Corroboration {
	if ticket == nil {
		return nil
	}
	var ttft *int64
	if result.FirstSemanticAt != nil {
		n := result.FirstSemanticAt.Sub(result.StartedAt).Milliseconds()
		if n >= 0 {
			ttft = &n
		}
	}
	local := localHealthExit(result)
	failure, recovery, business := result.Failure, result.Recovery, result.BusinessSuccess
	if local {
		failure, recovery, business = upstream.Failure{}, upstream.RecoveryEvidence{}, false
	}
	// A complete plain 400 is a candidate-scoped T30 only after three distinct
	// sessions report it inside 60 seconds. Keep the real client failure and
	// diagnostic facts: the converted value exists only for the health batch.
	if ordinary400 && !local {
		failure = upstream.Failure{
			Class:    upstream.FailureTemporary,
			Evidence: upstream.EvidenceHTTPStatus,
			Scope:    upstream.ScopeCandidate,
			Penalty:  upstream.PenaltyT30,
		}
	}
	// A provisional stream failure is one temporary upstream fault with the
	// fixed T30 tier even though its relay error code is a local read/stream
	// code. A vetoed envelope keeps its own finite class and no health change.
	if result.ProvisionalTemporary() && !local {
		failure = upstream.Failure{
			Class:    upstream.FailureTemporary,
			Evidence: upstream.EvidenceHTTPStatus,
			Scope:    upstream.ScopeCandidate,
			Penalty:  upstream.PenaltyT30,
		}
	}
	return ticket.Finish(health.Result{
		Status:          result.UpstreamStatus,
		ErrorCode:       result.ErrorCode,
		RetryAfter:      retryAfter,
		TTFTMS:          ttft,
		Failure:         failure,
		Recovery:        recovery,
		BusinessSuccess: business,
		Cancelled:       result.TerminalState == gateway.TerminalCancelled,
		Local:           local,
		ClientDigest:    clientDigest,
		Ordinary400:     ordinary400 && !local,
		SessionDigest:   sessionDigest,
	})
}

func (d *Dispatcher) finishHealth(ctx context.Context, ticket *health.Ticket, result gateway.RelayResult, retryAfter, sessionValue string, ordinary400 bool) *health.Corroboration {
	d.syncHealthConfig()
	clientDigest := ""
	sessionDigest := ""
	if d.health != nil {
		// The tracker HMACs the already-validated inbound User-Agent. The raw
		// value never leaves this call and is never projected or persisted.
		clientDigest = d.health.ClientDigest(outbound.ClientUserAgent(ctx))
		if ordinary400 && sessionValue != "" {
			sessionDigest = d.health.SessionDigest(sessionValue)
		}
	}
	return finishHealth(ticket, result, retryAfter, clientDigest, sessionDigest, ordinary400)
}

// beginStrictClientEvidence captures the exact active generation without
// claiming health slots or gating the frozen strict send.
func (d *Dispatcher) beginStrictClientEvidence(ctx context.Context, route configured.Route, key string) *health.ClientObservation {
	if d.health == nil || d.runtime == nil || key == "" {
		return nil
	}
	d.syncHealthConfig()
	currentView := d.runtime.Load()
	if currentView == nil || currentView.Graph() == nil {
		return nil
	}
	current, exists := currentView.Graph().Provider(route.ProviderID)
	currentRoute, routeErr := currentView.Graph().RouteTarget(route.EndpointID, route.ProviderID, route.ModelID)
	if !exists || routeErr != nil || !configured.SameTarget(route, currentRoute) {
		return nil
	}
	digest := d.health.ClientDigest(outbound.ClientUserAgent(ctx))
	id := d.health.Identity(providerHealthConfig(current), current.ID, route.ModelID, key)
	return d.health.BeginClientObservation(id, digest)
}

func (d *Dispatcher) healthForControl(epoch string) func(context.Context, string) (control.ProviderHealth, error) {
	return func(ctx context.Context, id string) (control.ProviderHealth, error) {
		d.syncHealthConfig()
		d.runtime.DecisionRW.RLock()
		defer d.runtime.DecisionRW.RUnlock()
		v := d.runtime.Load()
		if v == nil {
			return control.ProviderHealth{}, historyFailure(503, "health_unavailable")
		}
		var found *configured.ProviderSpec
		for _, p := range v.Graph().Providers() {
			if p.ID == id {
				cp := p
				found = &cp
				break
			}
		}
		if found == nil {
			return control.ProviderHealth{}, historyFailure(404, "provider_not_found")
		}
		report := control.ProviderHealth{Provider: id, ConfigRevision: v.Revision(), ServerEpoch: epoch, AsOf: d.now().UTC().Format(time.RFC3339Nano), Observations: d.health.ByProvider(providerHealthConfig(*found), id)}
		for raw, _ := json.Marshal(report); len(raw) > 30<<10; raw, _ = json.Marshal(report) {
			report.Truncated = true
			report.Observations = report.Observations[:len(report.Observations)-1]
		}
		return report, nil
	}
}
