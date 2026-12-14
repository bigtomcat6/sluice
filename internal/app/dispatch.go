// Package app composes the configured request pipeline. Default dispatch sends
// once; explicit failover retains its bounded attempt and persistence barriers.
// Completion telemetry carries only content-free metadata.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/failurediag"
	"sluice/internal/gateway"
	"sluice/internal/health"
	"sluice/internal/imagecapability"
	"sluice/internal/mistralkey"
	"sluice/internal/outbound"
	"sluice/internal/privacy"
	"sluice/internal/privacy/journal"
	"sluice/internal/protocol"
	"sluice/internal/reasoningcarry"
	"sluice/internal/requestbudget"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

type Error struct {
	Code               string
	Status             int
	Message, RequestID string
	cause              error // Memory-only; never included in the outward error body/code.
	abortStream        bool  // The HTTP edge must reset a failed, already-started SSE response.
}

// finalizePendingWait is the one absolute HTTP admission budget shared by the
// target-group and legacy production entrances. It is not reused by direct
// session callers, strict/managed entries or any post-selection checkpoint.
const finalizePendingWait = 5 * time.Second

func (e *Error) Error() string { return e.Code + ": " + e.Message }
func (e *Error) Unwrap() error { return e.cause }

type seams struct {
	afterFunc         func(time.Duration, func()) func()
	now               func() time.Time
	validate          func([]byte) (gateway.ValidatedRequest, error)
	resolveCredential func(context.Context, credentials.Ref) (string, error)
	newRequestID      func() (string, error)
	roundTrip         http.RoundTripper
	prepare           func(configured.Route, json.RawMessage, bool, string, string) (upstream.PreparedRequest, error)
	relay             func(context.Context, http.ResponseWriter, *http.Response, gateway.RelayOptions) (gateway.RelayResult, error)
	// keepaliveInterval is the provisional SSE comment interval. Zero keeps the
	// production 15 s default; tests inject a short bound.
	keepaliveInterval time.Duration
	// beforeSemanticAbort supplies one external abort channel for a request.
	// Production leaves it nil until the first-token timeout feature wires its
	// own timer; tests trigger the channel directly.
	beforeSemanticAbort func(*session.RequestSelection) <-chan gateway.AbortReason

	acquirePrimaryMutation func() (func(), error)
	capacityWaitBudget     time.Duration

	// saveSelection, when non-nil, replaces the Router's selection-alignment
	// persist for tests that must exercise the unaligned (accounts present but
	// selection could not be aligned) startup branch. Production leaves it nil.
	saveSelection     func(context.Context, store.EndpointSelection) error
	routerPath        string
	compileCandidate  func(credentials.RouterDocument, string) (*configured.View, error)
	validateCandidate func(*configured.View) error
}

type Dispatcher struct {
	reasoningCarry *reasoningcarry.Store
	// privacyObserve observes completed ownership operations, never replaces them.
	// Nil in production; fixed, content-free events support lifecycle assertions.
	privacyObserve     func(string)
	privacyMetaObserve func(privacy.RequestMeta)
	privacyService     *privacy.Service
	privacyJournal     *journal.Journal
	logger             *slog.Logger
	queue              *store.CompletionQueue
	enqueue            func(store.Completion) error
	secret             []byte
	router             *session.Router
	store              *store.Store // memory-only recent failure cache; detail reads only
	runtime            *session.Runtime
	roundTrip          http.RoundTripper
	relay              func(context.Context, http.ResponseWriter, *http.Response, gateway.RelayOptions) (gateway.RelayResult, error)
	// customValidate marks a construction-time validation seam. No code replaces
	// d.validate later, so the flag stays accurate for the dispatcher's life.
	customValidate bool
	// prepare is an injected preparation seam only. Production leaves it nil and
	// prepareBody uses the budget-aware upstream preparation.
	prepare func(configured.Route, json.RawMessage, bool, string, string) (upstream.PreparedRequest, error)
	// stallWatch, when non-nil, replaces the Router's watch so tests can fix the
	// abort-winner / cause-pending instant. Production leaves it nil.
	stallWatch        func(context.Context, *session.RequestSelection, session.StalledCommitGate, context.CancelCauseFunc) func()
	validate          func([]byte) (gateway.ValidatedRequest, error)
	resolveCredential func(context.Context, credentials.Ref) (string, error)
	newRequestID      func() (string, error)
	now               func() time.Time
	draining          func() bool
	// drainWake is the handler-owned queue drain signal, never a new channel.
	// A capacity wait ends as router_draining when it closes.
	drainWake <-chan struct{}
	// capacityWaitBudget is zero in production so the 60 s default applies.
	capacityWaitBudget time.Duration
	health             *health.Tracker
	// quotaFreeze is the account-wide quota gate. It stays nil only when the
	// Core composition has no runtime or quota reader (tests); dispatch then
	// skips every freeze check.
	quotaFreeze *quotaFreezeManager
	// failureDiagnostics is the separate private failure-evidence sidecar.
	// It is optional and never changes routing, relay or response behavior.
	failureDiagnostics *failurediag.Store
	// imageEvidence is the runtime-only startup-refreshed provider image
	// declaration. Nil in focused tests and older compositions.
	imageEvidence *imagecapability.Store
	// finalizeGate is the current per-minute production entrance wait window.
	// Request paths only add; the store logger drains it once per flush.
	finalizeGate finalizeGateCounters
	// keepaliveInterval is the provisional SSE comment interval; zero selects
	// the gateway production default. beforeSemanticAbort is the external
	// pre-semantic abort source for this dispatcher (nil in production until the
	// first-token timeout task installs its timer).
	keepaliveInterval   time.Duration
	beforeSemanticAbort func(*session.RequestSelection) <-chan gateway.AbortReason
}

func NewRoutingDispatcher(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, secret []byte, runtime *session.Runtime) (*Dispatcher, error) {
	return newRoutingDispatcher(cfg, st, q, secret, runtime, seams{})
}

func newRoutingDispatcher(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, secret []byte, runtime *session.Runtime, hooks seams) (*Dispatcher, error) {
	if cfg.SchemaVersion != 4 || cfg.Graph == nil || st == nil || q == nil || len(secret) != 32 || runtime == nil {
		return nil, errors.New("app: invalid routing dispatcher dependencies")
	}
	now := hooks.now
	if now == nil {
		now = time.Now
	}
	tracker := health.NewTracker(health.Options{Now: now})
	router, err := session.NewRouter(session.RouterDeps{NextCredentialObservation: tracker.NextIdentityObservation, CredentialUnavailable: tracker.ForgetProviderAt, Runtime: runtime, Store: st, Now: now, AcquirePrimaryMutation: hooks.acquirePrimaryMutation, AfterFunc: hooks.afterFunc, ResolveCredential: hooks.resolveCredential, NewRequestID: hooks.newRequestID, SaveSelection: hooks.saveSelection, RouterPath: hooks.routerPath, CompileCandidate: hooks.compileCandidate, ValidateCandidate: hooks.validateCandidate})
	if err != nil {
		return nil, err
	}
	roundTrip := hooks.roundTrip
	if roundTrip == nil {
		roundTrip = http.DefaultTransport
	}
	relay := hooks.relay
	if relay == nil {
		relay = gateway.Relay
	}
	prepare := hooks.prepare
	validate := hooks.validate
	if validate == nil {
		validate = gateway.ValidateRequest
	}
	resolveCredential := hooks.resolveCredential
	if resolveCredential == nil {
		resolveCredential = credentials.Resolve
	}
	newRequestID := hooks.newRequestID
	if newRequestID == nil {
		newRequestID = defaultStrictRequestID
	}
	dispatcher := &Dispatcher{health: tracker, router: router, runtime: runtime, queue: q, store: st, enqueue: q.Enqueue, secret: append([]byte(nil), secret...), now: now, capacityWaitBudget: hooks.capacityWaitBudget, roundTrip: outbound.Transport(configuredRoundTripper(roundTrip)), prepare: prepare, relay: relay, validate: validate, customValidate: hooks.validate != nil, resolveCredential: resolveCredential, newRequestID: newRequestID, keepaliveInterval: hooks.keepaliveInterval, beforeSemanticAbort: hooks.beforeSemanticAbort}
	dispatcher.syncHealthConfig()
	return dispatcher, nil
}

// RunPrimaries forwards the one blocking Core coordinator loop. The serve
// lifecycle owns it as its own goroutine; a shutdown always joins it back.
func (d *Dispatcher) RunPrimaries(ctx context.Context) {
	d.router.RunPrimaries(ctx)
}

// WakePrimaries publishes the merged configuration notification without
// blocking or waiting for a coordination pass.
func (d *Dispatcher) WakePrimaries() {
	d.router.WakePrimaries()
}

// validateAdmitted validates the inbound Chat body with the request's shared
// reservation. An injected seam is called unchanged because it never allocates
// a request representation of its own.
func (d *Dispatcher) validateAdmitted(body []byte, limits requestbudget.Limits) (gateway.ValidatedRequest, error) {
	if d.customValidate {
		return d.validate(body)
	}
	return gateway.ValidateRequestWithin(body, limits)
}

// prepareBody freezes one target's final body under the request's shared
// reservation. An injected preparation seam keeps its own contract.
func (d *Dispatcher) prepareBody(ctx context.Context, route configured.Route, body json.RawMessage, stream bool, key, sessionHMAC string) (upstream.PreparedRequest, error) {
	var prepared upstream.PreparedRequest
	var err error
	// A Mistral Chat target needs its saved key kind before preparation can
	// decide whether to add Vibe attribution. Ensure is bounded and always
	// falls back to the exact unmodified body when the kind stays unknown.
	if upstream.IsMistralChat(route) {
		mistralkey.Ensure(ctx, key)
	}
	if d.prepare != nil {
		prepared, err = d.prepare(route, body, stream, key, sessionHMAC)
	} else {
		limits := requestbudget.LimitsFrom(ctx)
		// A Mistral Chat target may rewrite history into thinking blocks; that
		// bounded expansion is charged by the preparation itself, only if it
		// actually happens.
		if err := limits.ReserveConservative(requestbudget.AssemblyBound(int64(len(body)), gateway.RouteOverlayBytes(route))); err != nil {
			return upstream.PreparedRequest{}, err
		}
		source, decision := gateway.DecisionSource(ctx)
		target, _ := configured.ProtocolForAPI(route.API)
		if decision && protocol.IsDecision(target) && !(source == protocol.SystemOne && target == protocol.SystemOne) {
			// The selected body is the Rust codec's already-validated output;
			// the second Go schema pass must not reinterpret it.
			prepared, err = upstream.PrepareDecisionRequestWithLimits(route, body, stream, key, sessionHMAC, limits)
		} else {
			prepared, err = upstream.PrepareNativeRequestWithLimits(route, body, stream, key, sessionHMAC, limits)
		}
	}
	if err != nil {
		return prepared, err
	}
	// Rebuild the target header map at the common dispatch boundary. A seam, a
	// converted body or a later retry cannot add a header that the trusted
	// inference allowlist would not resolve itself.
	header, err := upstream.TrustedInferenceHeaders(route, key, stream, sessionHMAC)
	if err != nil {
		return prepared, err
	}
	prepared.Header = header
	if gateway.DecisionDangerZone(route, prepared.Body) {
		prepared.Header.Set("TypeSafe-Danger-Zone-Images", "true")
	}
	return prepared, nil
}

// RuntimeImageRefusals exposes the memory-only provider+model image refusals
// for the later GUI capability refresh. It is read-only and returns copies;
// C1 owns the three-state display and effective-refresh projection.
func (d *Dispatcher) RuntimeImageRefusals() []session.ImageRefusal {
	if d == nil || d.router == nil {
		return nil
	}
	return d.router.ImageRefusals()
}

func (d *Dispatcher) DispatchRequest(ctx context.Context, w http.ResponseWriter, rc configured.RequestContext, header http.Header, body json.RawMessage) error {
	// First statement: every context derived below (failover attempts included)
	// carries the client's User-Agent for the outbound transport to send.
	ctx = outbound.WithClientUserAgent(ctx, header)
	if protocol.IsDecision(rc.Protocol) {
		ctx = gateway.WithDecisionSource(ctx, rc.Protocol)
	}
	// The detail-only failure guard receives the admitted protocol body and the
	// authenticated inbound data credential. It never changes routing, relay
	// behavior or a response.
	ctx = withFailureMessageGuard(ctx, rc.Protocol, body)
	if token, ok := dataCredential(header, rc); ok {
		failureMessageGuardFromContext(ctx).addSecret(token)
	}
	if d.privacyService != nil {
		ctx = context.WithValue(ctx, privacyPolicyKey{}, d.privacyService.Freeze())
	}
	ctx, facts, finishLog := beginRequestLog(ctx, d.logger, "")
	defer finishLog()
	receipt := d.now().UTC()
	var request gateway.ValidatedRequest
	var err error
	limits := requestbudget.LimitsFrom(ctx)
	if rc.Protocol == "" || rc.Protocol == protocol.OpenAIChat {
		// The old seam remains the Chat compatibility path, including its raw
		// function-argument contract.
		request, err = d.validateAdmitted(body, limits)
	} else {
		// Native admission is selected by the already-parsed entry, never by a
		// second body-based protocol guess. The frozen stream mode comes from
		// this validated request.
		request, err = gateway.ValidateNativeRequestWithin(rc, body, limits)
	}
	if err != nil {
		status, code := classifyBeginError(err)
		facts.beginError(err, code)
		return d.failClient(w, rc.Protocol, status, code, "", beginErrorMessage(err, code))
	}
	if request.Protocol == "" {
		// The old Chat seam returns the zero protocol; this entry already
		// identified it. Keep later session/relay consumers explicit without
		// treating a missing v6 config field as Chat.
		request.Protocol = rc.Protocol
	}
	ctx = protocol.WithRequestAuditCache(ctx, request.AuditCache())
	facts.turn = request.TurnKind
	rc.EndpointID = request.Model
	if _, exists := d.runtime.Load().Graph().Endpoint(rc.EndpointID); !exists {
		facts.errorCode = "link_not_found"
		// The ordinary authenticated edge refused before any selection or
		// attempt; strict and managed entries never reach DispatchRequest.
		d.capturePrehistoryRejection("", http.StatusNotFound)
		return d.failClient(w, rc.Protocol, http.StatusNotFound, "link_not_found", "", linkNotFoundMessage(rc.EndpointID))
	}
	facts.endpoint = rc.EndpointID
	clientTicket(ctx).Endpoint(rc.EndpointID)
	// Decision protocols allow an absent session header and use an independent
	// identity domain. Conversation protocols keep the original required header
	// and HMAC contract unchanged.
	var hash string
	if descriptor, ok := protocol.Lookup(request.Protocol); ok && descriptor.Family == protocol.FamilyDecision {
		hash, err = session.IdentifyDecisionEndpoint(header, rc.EndpointID, d.secret)
	} else {
		hash, err = session.IdentifyEndpoint(header, rc.EndpointID, d.secret)
	}
	if err != nil {
		status, code := classifyBeginError(err)
		facts.beginError(err, code)
		// The caller was already authenticated at the data edge; an invalid
		// session header is an ordinary admission refusal with no attempt.
		d.capturePrehistoryRejection("", status)
		return d.failClient(w, rc.Protocol, status, code, "", safeMessage(code))
	}
	facts.session = shortSession(hash)
	ctx, err = d.admitReasoningCarry(ctx, &request, rc.EndpointID, header, "")
	if err != nil {
		status, code := classifyBeginError(err)
		facts.beginError(err, code)
		return d.failClient(w, rc.Protocol, status, code, "", beginErrorMessage(err, code))
	}
	// Observation-only: an unknown/duplicate/invalid header leaves the request
	// byte-for-byte on the same path with no recorded client session.
	clientSession, _ := session.ClientSessionFromHeader(header)
	// Initialize the current provider generation before the decision and
	// credential read capture their observation order. Syncing after capture
	// would reject a legitimate first read as a stale generation.
	d.syncHealthConfig()
	// One absolute admission budget, established before the routing loop and
	// shared by every production entrance read on this request. The request's
	// own deadline can only shorten it; no later read starts a second window.
	ctx = d.withFinalizeWaitBudget(ctx)
	var cancelAdmission context.CancelFunc
	for range 3 {
		view := d.runtime.Load()
		allocationEntry := false
		if view != nil && view.Graph() != nil {
			allocationEntry, err = d.allocationEntry(ctx, view.Graph(), rc.EndpointID, hash, request, receipt)
			if err != nil {
				status, code := classifyBeginError(err)
				facts.beginError(err, code)
				return d.failClient(w, rc.Protocol, status, code, "", beginErrorMessage(err, code))
			}
		}
		if allocationEntry {
			// The one logical deadline starts before Prepare and the first capacity
			// wait. runFailover's own timeout is later, so it inherits this instant
			// instead of starting a new budget on the send path.
			if cancelAdmission == nil {
				ctx, cancelAdmission = context.WithTimeout(ctx, gateway.TotalTimeout)
				defer cancelAdmission()
			}
			sel, _, grant, beginErr := d.beginAllocation(ctx, rc.EndpointID, hash, request, receipt)
			if beginErr != nil {
				var entryErr *session.Error
				if errors.As(beginErr, &entryErr) && entryErr.Code == session.CodeAllocationEntryChanged {
					continue
				}
				var appErr *Error
				if errors.As(beginErr, &appErr) {
					facts.errorCode = appErr.Code
					if after := localRetryAfter(appErr); after != "" {
						w.Header().Set("Retry-After", after)
					}
					return d.failClient(w, rc.Protocol, appErr.Status, appErr.Code, appErr.RequestID, appErr.Message)
				}
				status, code := classifyBeginError(beginErr)
				facts.beginError(beginErr, code)
				return d.failClient(w, rc.Protocol, status, code, "", beginErrorMessage(beginErr, code))
			}
			facts.selectRequest(sel)
			clientTicket(ctx).Accept(sel.RequestID, sel.Route.EndpointID)
			if grant != nil {
				defer grant.releaseUnsent()
			}
			return d.runFailover(ctx, w, sel, grant)
		}
		if err := d.waitFinalizePending(ctx, rc.EndpointID, hash); err != nil {
			status, code := classifyBeginError(err)
			facts.beginError(err, code)
			return d.failClient(w, rc.Protocol, status, code, "", beginErrorMessage(err, code))
		}
		sel, _, err := d.router.BeginClientSession(ctx, rc.EndpointID, hash, request, receipt, clientSession)
		if err != nil {
			var entryErr *session.Error
			if errors.As(err, &entryErr) && entryErr.Code == session.CodeAllocationEntryChanged {
				continue
			}
			status, code := classifyBeginError(err)
			facts.beginError(err, code)
			if code == "link_not_found" {
				return d.failClient(w, rc.Protocol, status, code, "", linkNotFoundMessage(rc.EndpointID))
			}
			var imageRefusal *session.ImageAdmissionRefusal
			if errors.As(err, &imageRefusal) && imageRefusal.RequestID != "" {
				// Native envelopes do not have a request_id member.
				w.Header().Set("X-Request-ID", imageRefusal.RequestID)
				facts.requestID = imageRefusal.RequestID
				return d.failClient(w, rc.Protocol, status, code, imageRefusal.RequestID, beginErrorMessage(err, code))
			}
			return d.failClient(w, rc.Protocol, status, code, "", beginErrorMessage(err, code))
		}
		facts.selectRequest(sel)
		clientTicket(ctx).Accept(sel.RequestID, sel.Route.EndpointID)
		// Version 5: every accepted request dispatches through the durable attempt
		// path, including a route whose attempts value is 1.
		return d.runFailover(ctx, w, sel)
	}
	facts.errorCode = "config_changed"
	return d.failClient(w, rc.Protocol, http.StatusServiceUnavailable, "config_changed", "", safeMessage("config_changed"))
}

// allocationEntry decides the actual first entry before admission. The static
// tree and pin rules apply unchanged to new turns. A live continuation is the
// authority: a recorded allocation path keeps allocation, while a provider-only
// continuation stays on the legacy plan even when its provider also appears
// inside an allocation node. An expired or failed continuation falls back to
// the normal tree entry.
func (d *Dispatcher) allocationEntry(ctx context.Context, graph *configured.Graph, endpoint, hash string, request gateway.ValidatedRequest, at time.Time) (bool, error) {
	// Target-group production entrance: wait before any continuation read or
	// admission lock. The original checks below remain the final authority.
	if err := d.waitFinalizePending(ctx, endpoint, hash); err != nil {
		return false, err
	}
	starts := d.allocationStartsAtExecution(graph, endpoint, request, at)
	if request.TurnKind != "continuation" {
		return starts, nil
	}
	path, live, err := d.router.AllocationContinuationEntry(ctx, endpoint, hash, request, at)
	if err != nil {
		return false, err
	}
	if !live {
		return starts, nil
	}
	return path != nil, nil
}

// withFinalizeWaitBudget installs the single request-scoped admission window.
// The request's existing deadline can shorten the fixed budget but never extend
// it. Direct session callers never receive this marker.
func (d *Dispatcher) withFinalizeWaitBudget(ctx context.Context) context.Context {
	deadline := d.now().Add(finalizePendingWait)
	if requestDeadline, ok := ctx.Deadline(); ok && requestDeadline.Before(deadline) {
		deadline = requestDeadline
	}
	return session.WithFinalizeWaitDeadline(ctx, deadline)
}

// waitFinalizePending is the one production entrance helper. It reuses the
// handler-owned drain wake and maps a drain interruption to the existing
// router_draining exit. Client cancellation returns unchanged; no send follows.
func (d *Dispatcher) waitFinalizePending(ctx context.Context, endpoint, hash string) error {
	if d == nil || d.router == nil {
		return nil
	}
	waitCtx, cancel := withDrain(ctx, d.drainWake)
	defer cancel()
	outcome, err := d.router.WaitFinalizePending(waitCtx, endpoint, hash)
	if outcome == session.FinalizeWaitReady {
		// The drain watcher may not have propagated a closed drain signal yet.
		err = context.Cause(ctx)
		select {
		case <-d.drainWake:
			err = errCapacityDraining
		default:
		}
		if err != nil {
			outcome = session.FinalizeWaitCancelled
		}
	}
	d.finalizeGate.record(outcome)
	if err == nil {
		return nil
	}
	if errors.Is(err, errCapacityDraining) {
		return &Error{Status: http.StatusServiceUnavailable, Code: "router_draining", Message: safeMessage("router_draining"), cause: err}
	}
	return err
}

func classifyBeginError(err error) (int, string) {
	var ae *Error
	if errors.As(err, &ae) {
		return ae.Status, ae.Code
	}
	var ge *gateway.Error
	if errors.As(err, &ge) {
		switch ge.Code {
		case gateway.CodeBodyTooLarge:
			return http.StatusRequestEntityTooLarge, ge.Code
		case gateway.CodeBudgetUnavailable, gateway.CodeCarryUnavailable:
			return http.StatusServiceUnavailable, ge.Code
		}
		return http.StatusBadRequest, ge.Code
	}
	var thinking *upstream.ThinkingUnsupportedError
	if errors.As(err, &thinking) {
		// A local pre-send refusal: only this typed error may skip a frozen
		// candidate, and a terminal one is always a client request problem.
		return http.StatusBadRequest, upstream.CodeThinkingUnsupported
	}
	var se *session.Error
	if errors.As(err, &se) {
		switch se.Code {
		case "endpoint_not_found":
			return http.StatusNotFound, "link_not_found"
		case session.CodeSessionRequired, session.CodeSessionHeaderConflict, "session_invalid", "installation_secret_invalid", "target_unsupported":
			return http.StatusBadRequest, se.Code
		case session.CodeConfigConflict:
			// A frozen target that changed between admission and its credential
			// read is the same local safety exit as the pre-send checks.
			return http.StatusServiceUnavailable, "config_changed"
		case session.CodeCredentialUnavailable, session.CodeSessionCapacity, session.CodeFinalizePending:
			return http.StatusServiceUnavailable, se.Code
		case session.CodeNoAccount:
			return http.StatusServiceUnavailable, se.Code
		}
	}
	return http.StatusServiceUnavailable, "store_unavailable"
}

func completionForRequest(sel *session.RequestSelection, result gateway.RelayResult, dispatchAt *time.Time, finishedAt time.Time) store.Completion {
	u := relayUsage(result)
	status := "failed"
	if result.TerminalState == gateway.TerminalCompleted {
		status = "completed"
	}
	if result.TerminalState == gateway.TerminalCancelled {
		status = "cancelled"
	}
	c := store.Completion{ResponseModel: result.ResponseModel.Clone(), RequestID: sel.RequestID, FinishedAtMS: ptrInt64(finishedAt.UTC().UnixMilli()), CommitState: result.CommitState.Persisted(), Status: status, Usage: store.CompletionUsage{PromptTokens: u.Usage.PromptTokens, CachedTokens: u.Usage.CachedTokens, OutputTokens: u.Usage.OutputTokens, ReasoningTokens: u.Usage.ReasoningTokens, State: ptrString(string(u.State))}, AnswerGenerationMS: cloneInt64Ptr(result.AnswerGenerationMS)}
	if result.FirstTextAt != nil {
		c.FirstTextAtMS = ptrInt64(result.FirstTextAt.UnixMilli())
	}
	if dispatchAt != nil {
		c.DispatchAtMS = ptrInt64(dispatchAt.UTC().UnixMilli())
		c.DurationMS = ptrInt64(result.FinishedAt.Sub(result.StartedAt).Milliseconds())
	}
	if result.UpstreamStatus != 0 {
		c.UpstreamStatus = ptrInt64(int64(result.UpstreamStatus))
	}
	if result.FirstByteAt != nil {
		c.FirstByteAtMS = ptrInt64(result.FirstByteAt.UTC().UnixMilli())
	}
	if result.FirstSemanticAt != nil {
		c.TTFTMS = ptrInt64(result.FirstSemanticAt.Sub(result.StartedAt).Milliseconds())
	}
	if result.ErrorCode != "" {
		c.ErrorCode = ptrString(result.ErrorCode)
	}
	return c
}

func telemetryUnavailable(requestID string) *Error {
	return &Error{Code: "telemetry_unavailable", Status: http.StatusServiceUnavailable, Message: safeMessage("telemetry_unavailable"), RequestID: requestID}
}

// failClient keeps the existing Chat error body for Chat/zero and uses the
// frozen client protocol envelope for native admission and admitted terminal
// errors.
func (d *Dispatcher) failClient(w http.ResponseWriter, id protocol.ID, status int, code, requestID, message string) error {
	if id == "" || id == protocol.OpenAIChat {
		return d.fail(w, status, code, requestID, message)
	}
	appErr := &Error{Code: code, Status: status, Message: message, RequestID: requestID}
	writeProtocolDataError(w, id, status, code, message)
	return appErr
}

func (d *Dispatcher) fail(w http.ResponseWriter, status int, code, requestID, message string) error {
	appErr := &Error{Code: code, Status: status, Message: message, RequestID: requestID}
	body, err := json.Marshal(map[string]any{"error": map[string]string{"code": code, "message": appErr.Message, "request_id": requestID}})
	if err != nil {
		return appErr
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
	return appErr
}

func classifyRoundTrip(ctx context.Context, err error) (status, code string, httpStatus int) {
	switch {
	case errors.Is(context.Cause(ctx), gateway.ErrProvisionalDownstream):
		return "failed", gateway.CodeDownstreamWriteFailed, http.StatusOK
	case errors.Is(context.Cause(ctx), session.ErrStalledAfterSwitch):
		return "failed", "upstream_timeout", http.StatusGatewayTimeout
	case errors.Is(ctx.Err(), context.Canceled):
		return "cancelled", "cancelled", 499
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return "failed", "upstream_timeout", http.StatusGatewayTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "failed", "upstream_timeout", http.StatusGatewayTimeout
	}
	return "failed", "upstream_connect_failed", http.StatusBadGateway
}

// Rescue eligibility is not the relay's generic failure flag. Client request
// errors, protocol/transform errors and downstream cancellation do not qualify.
func continuationFailed(result gateway.RelayResult) bool {
	if result.TerminalState == gateway.TerminalCancelled || result.ErrorCode == gateway.CodeCancelled {
		return false
	}
	return result.UpstreamStatus == 408 || result.UpstreamStatus == 429 || result.UpstreamStatus >= 500 && result.UpstreamStatus <= 599 || result.ErrorCode == "upstream_connect_failed" || result.ProvisionalTemporary() || result.UpstreamFailure()
}

func statusForRelayCode(code string) int {
	switch code {
	case gateway.CodeUpstreamTimeout:
		return http.StatusGatewayTimeout
	case gateway.CodeInvalidRequestID:
		return http.StatusInternalServerError
	default:
		return http.StatusBadGateway
	}
}

func safeMessage(code string) string {
	if message, ok := errorMessages[code]; ok {
		return message
	}
	return "the request could not be completed"
}

// thinkingRefusalOf returns the typed pre-send refusal carried by err, if any.
// Only this exact error may make routing skip a frozen candidate.
func thinkingRefusalOf(err error) *upstream.ThinkingUnsupportedError {
	var refusal *upstream.ThinkingUnsupportedError
	if errors.As(err, &refusal) {
		return refusal
	}
	return nil
}

func beginErrorMessage(err error, code string) string {
	var thinking *upstream.ThinkingUnsupportedError
	if errors.As(err, &thinking) && thinking != nil {
		// Safe metadata only: exact target identity and the control field.
		// The unsupported value and the rest of the request are never echoed.
		message := "the selected target cannot express the requested thinking setting"
		if target := thinking.Target.String(); target != "" {
			message += " (" + target
			if thinking.Field != "" {
				message += ", field " + thinking.Field
			}
			message += ")"
		} else if thinking.Field != "" {
			message += " (field " + thinking.Field + ")"
		}
		if hint := thinking.RecoveryHint(); hint != "" {
			message += "; " + hint
		}
		return message
	}
	var ge *gateway.Error
	if errors.As(err, &ge) && ge != nil {
		if reason := ge.SafeReason(); reason != "" {
			return reason
		}
	}
	var se *session.Error
	if code == "link_not_found" && errors.As(err, &se) {
		return "Sluice 中的链接不存在，可能已被删除；新建同名链接即可恢复"
	}
	return safeMessage(code)
}

func linkNotFoundMessage(endpointID string) string {
	if credentials.ValidLinkID(endpointID) {
		return "Sluice 里没有路由 " + endpointID + "，可能已被删除；新建同名路由即可恢复"
	}
	return "Sluice 里没有这个路由"
}

var errorMessages = map[string]string{
	"failover_all_cooling":        "all allowed targets are cooling; retry after the indicated delay",
	"quota_account_frozen":        "the account is frozen after an upstream quota rejection; retry after the indicated delay",
	"provider_capacity_full":      "the selected providers are at their configured concurrency or rate limit; retry after the indicated delay",
	"request_too_large":           "the request body is too large",
	"request_budget_unavailable":  "the request body does not fit the shared live-request budget",
	"session_finalize_pending":    "session terminal metadata is pending; no request was sent",
	"config_changed":              "the admitted configuration changed",
	"router_draining":             "the router is shutting down",
	"store_unavailable":           "request metadata persistence is unavailable",
	"telemetry_unavailable":       "completion telemetry is unavailable",
	"credential_unavailable":      "the selected target credential is unavailable",
	"session_capacity":            "the session registry is at capacity",
	"upstream_connect_failed":     "the upstream could not be reached",
	"upstream_timeout":            "the upstream timed out",
	"thinking_unsupported":        "the selected target cannot express the requested thinking setting",
	"unsupported_content":         "the request contains content the selected link cannot carry",
	"cancelled":                   "the request was cancelled",
	"internal_error":              "an internal error occurred",
	"session_required":            "a session header is required",
	"session_header_conflict":     "the session headers conflict",
	"session_invalid":             "the session header is invalid",
	"model_required":              "a model is required",
	"installation_secret_invalid": "the installation secret is invalid",
	"unknown_model":               "the requested model is not available",
	"no_account":                  "未连接任何服务商账号",
}

func ptrInt64(v int64) *int64    { return &v }
func ptrString(v string) *string { return &v }
func ptrBool(v bool) *bool       { return &v }
