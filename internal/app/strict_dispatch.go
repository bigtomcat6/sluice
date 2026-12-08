package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/health"
	"sluice/internal/outbound"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
	"sluice/internal/ratelimit"
	"sluice/internal/rejection"
	"sluice/internal/requestbudget"
	"sluice/internal/session"
	"sluice/internal/strictselection"
	"sluice/internal/upstream"
)

// defaultStrictRequestID is only a correlation value for the strict trial. It
// is never persisted and carries no routing or credential state.
func defaultStrictRequestID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// Freeze snapshots the selected account's exact route, including its configured
// credential REFERENCE. It never reads a credential value: the claim has no
// inference body yet, so the value is resolved once after this turn's first
// validated body and before capacity. The graph is the currently published
// immutable view; no TTL, session bypass or attempt fallback runs here.
func (d *Dispatcher) Freeze(_ context.Context, endpoint, provider string) (strictselection.Frozen, error) {
	view := d.runtime.Load()
	if view == nil {
		return strictselection.Frozen{}, errors.New("strictselection: runtime unavailable")
	}
	route, err := view.Graph().Route(endpoint, provider)
	if err != nil {
		return strictselection.Frozen{}, err
	}
	return strictselection.Frozen{
		EndpointID: endpoint, ProviderID: provider, PublicModel: route.ModelID,
		ConfigRevision: view.Revision(), Route: route,
	}, nil
}

// ResolveCredential resolves one frozen strict binding's configured credential
// value exactly once. It is the strictselection.CredentialResolver the
// authority installs against the identical active binding; it changes no route.
func (d *Dispatcher) ResolveCredential(ctx context.Context, frozen strictselection.Frozen) (strictselection.Frozen, error) {
	credential, err := d.resolveCredential(ctx, frozen.Route.Credential)
	if err != nil || credential == "" {
		return strictselection.Frozen{}, errors.New("strictselection: credential unavailable")
	}
	frozen.Credential = credential
	return frozen, nil
}

// strictCapacity acquires configured provider/model capacity for the frozen
// target. A full target waits inside the shared budget and is then granted or
// refused as that same provider; a publication re-checks only the frozen
// provider. It never returns another provider's ticket.
func (d *Dispatcher) strictCapacity(ctx context.Context, sel *session.RequestSelection, frozen strictselection.Frozen) (*capacity.Ticket, int, string, *time.Time, error) {
	// The frozen binding still carries the preferred spelling. Capacity and
	// credential identity belong to the wire this turn actually selected.
	route := sel.Route
	if current, _ := d.router.AuthorizeCapacitySnapshot(sel, route, frozen.Credential, nil, false); !current {
		return nil, http.StatusServiceUnavailable, "strict_target_unavailable", nil, allocationConfigChangedError()
	}
	ticket, err := d.router.AcquireCapacity(sel, route, frozen.Credential)
	if err == nil {
		return ticket, 0, "", nil, nil
	}
	var full *capacity.Full
	if !errors.As(err, &full) {
		return nil, http.StatusServiceUnavailable, "strict_target_unavailable", nil, err
	}
	waitCtx, cancel := withDrain(ctx, d.drainWake)
	target := configured.Upstream{Provider: frozen.ProviderID, Model: route.ModelID}
	resolved := map[configured.Upstream]capacity.Want{target: {CredentialDigest: credentials.CredentialDigest(frozen.Credential), Origin: configured.UpstreamOrigin(route.BaseURL)}}
	picked, granted, waitErr := d.router.WaitTargetCapacity(waitCtx, sel, []configured.Upstream{target}, sel.StartedAt.Add(d.waitBudget()), resolved)
	provider := picked.Provider
	cause := context.Cause(waitCtx)
	cancel()
	if waitErr == nil && provider == frozen.ProviderID {
		return granted, 0, "", nil, nil
	}
	if errors.Is(cause, errCapacityDraining) {
		return nil, http.StatusServiceUnavailable, "router_draining", nil, errCapacityDraining
	}
	if waitErr != nil && ctx.Err() != nil {
		_, code, status := classifyRoundTrip(ctx, waitErr)
		return nil, status, code, nil, waitErr
	}
	if errors.Is(waitErr, capacity.ErrRepublished) {
		if current, _ := d.router.AuthorizeCapacitySnapshot(sel, route, frozen.Credential, nil, false); !current {
			return nil, http.StatusServiceUnavailable, "strict_target_unavailable", nil, allocationConfigChangedError()
		}
		// A publication changed the limit; re-check the same frozen provider
		// once. A still-full scope is a capacity terminal, never a reselect.
		ticket, err = d.router.AcquireCapacity(sel, route, frozen.Credential)
		if err == nil {
			return ticket, 0, "", nil, nil
		}
		if !errors.As(err, &full) {
			return nil, http.StatusServiceUnavailable, "strict_target_unavailable", nil, err
		}
	}
	if waitErr == nil && provider != frozen.ProviderID {
		return nil, http.StatusServiceUnavailable, "strict_target_unavailable", nil, nil
	}
	return nil, http.StatusTooManyRequests, "provider_capacity_full", full.RetryAt, full
}

// DispatchStrict sends exactly one HTTP request through the frozen route. It
// does not call the ordinary session router, failover dispatcher, TTL rebind or
// credential re-resolution. Any pre-send, transport, non-2xx or relay failure
// makes the binding terminal in the caller.
func (d *Dispatcher) DispatchStrict(ctx context.Context, w http.ResponseWriter, rc configured.RequestContext, header http.Header, body json.RawMessage, authority *strictselection.Authority, handle string) error {
	// The frozen edge is still an ordinary outbound client: preserve the
	// inbound User-Agent or send blank, never a Router identity.
	ctx = outbound.WithClientUserAgent(ctx, header)
	facts, _ := ctx.Value(requestLogKey{}).(*requestFacts)
	fail := func(status int, code, message string) error {
		if authority != nil {
			authority.Fail(handle, code)
		}
		return d.failClient(w, rc.Protocol, status, code, "", message)
	}
	failPreflight := func(err error) error {
		status, code := classifyBeginError(err)
		if facts != nil {
			facts.beginError(err, code)
		}
		return fail(status, code, beginErrorMessage(err, code))
	}
	if rc.Protocol != protocol.OpenAIChat && rc.Protocol != protocol.OpenAIResponses {
		return fail(http.StatusBadRequest, "strict_unsupported", strictMessage("strict_unsupported"))
	}
	var frozenPrivacy privacy.Policy
	if d.privacyService != nil {
		// Privacy is mandatory in the real Core even while its switch is off.
		// Strict dispatch bypasses the masking pipeline, so it is allowed only
		// when a frozen policy proves masking is disabled and readable.
		frozenPrivacy = d.privacyService.Freeze()
		if !frozenPrivacy.Available() || frozenPrivacy.MaskingEnabled() {
			return fail(http.StatusServiceUnavailable, "strict_privacy_unsupported", "strict selection is unavailable while privacy masking is enabled")
		}
	}
	if authority == nil {
		return d.failClient(w, rc.Protocol, http.StatusServiceUnavailable, "strict_unavailable", "", "strict selection is unavailable")
	}
	frozen, err := authority.ResolveHandle(handle)
	if err != nil {
		return d.failClient(w, rc.Protocol, http.StatusConflict, "strict_binding_invalid", "", "the strict turn binding is no longer usable")
	}
	var request gateway.ValidatedRequest
	limits := requestbudget.LimitsFrom(ctx)
	if rc.Protocol == protocol.OpenAIChat {
		request, err = d.validateAdmitted(body, limits)
	} else {
		request, err = gateway.ValidateNativeRequestWithin(rc, body, limits)
	}
	if err != nil {
		return failPreflight(err)
	}
	if request.Protocol == "" {
		request.Protocol = rc.Protocol
	}
	if request.Model != frozen.EndpointID {
		return fail(http.StatusBadRequest, "strict_target_mismatch", "the strict binding does not match the requested route")
	}
	sessionHMAC, err := session.IdentifyEndpoint(http.Header{"X-Opencode-Session": {frozen.Session}}, frozen.EndpointID, d.secret)
	if err != nil {
		return fail(http.StatusInternalServerError, "strict_session_invalid", "the frozen turn session is invalid")
	}
	ctx, err = d.admitReasoningCarry(ctx, &request, frozen.EndpointID, header, sessionHMAC)
	if err != nil {
		return failPreflight(err)
	}
	// The bodyless claim bound only the account. This first validated, policy-
	// eligible body selects the one wire for the turn; all later preparation,
	// conversion, capacity and classification reuse that frozen spelling.
	route, err := session.SelectRouteWire(frozen.Route, request)
	if err != nil {
		return failPreflight(err)
	}
	selected, err := gateway.ValidateSelectedRequestResult(request, route)
	if err != nil {
		return failPreflight(err)
	}
	eligibility := d.router.NewEligibilityFence(request.Protocol)
	selected, refusal := d.router.SelectEligibleSend(route, selected, eligibility)
	if refusal != nil {
		return failPreflight(refusal)
	}
	upstreamProtocol, ok := configured.ProtocolForAPI(route.API)
	if !ok {
		return fail(http.StatusServiceUnavailable, "strict_target_unavailable", "the frozen upstream protocol is unavailable")
	}
	checkMedia := func(body []byte) error {
		if _, mediaErr := frozenPrivacy.AuthorizeRequestMediaWithinCache(request.AuditCache(), upstreamProtocol, body, limits.HardCapLimit()); mediaErr != nil {
			code := privacy.CodeConfigurationUnavailable
			var privacyErr *privacy.Error
			if errors.As(mediaErr, &privacyErr) && privacyErr != nil {
				code = privacyErr.Code
			}
			return fail(privacy.StatusCode(mediaErr), code, safeMessage(code))
		}
		return nil
	}
	if d.privacyService != nil {
		// Conversion and overlays already ran; wire preparation cannot add opaque media.
		if err := checkMedia(selected.Body); err != nil {
			return err
		}
	}
	// The claim froze only the configured credential reference. Now that this
	// turn's real body is validated and policy-eligible, resolve its value once
	// for this exact still-active binding. The authority shares one lookup for
	// concurrent first requests and installs nothing if the binding changed.
	frozen, err = authority.ResolveCredential(ctx, frozen, d)
	if err != nil {
		return fail(http.StatusServiceUnavailable, strictselection.CodeCredentialUnavailable, strictMessage(strictselection.CodeCredentialUnavailable))
	}
	// The frozen provider/model is also the capacity target. The strict edge
	// waits for that exact target only; a full or republished limit never
	// selects a different provider. The selection carries the real validated
	// body so admission estimates tokens like the ordinary path.
	sel, release, err := d.router.StrictSelection(sessionHMAC, route, request, selected, eligibility)
	if err != nil {
		return fail(http.StatusServiceUnavailable, "strict_target_unavailable", "the strict session is unavailable")
	}
	defer release()
	ticket, status, code, retryAt, capErr := d.strictCapacity(ctx, sel, frozen)
	if capErr != nil {
		if code == "provider_capacity_full" {
			w.Header().Set("Retry-After", capacityRetryAfter(retryAt, d.now()))
		}
		return fail(status, code, strictMessage(code))
	}
	settlement := capacity.Finish{}
	defer func() { finishCapacity(ticket, settlement) }()
	requestID, err := d.newRequestID()
	if err != nil {
		return fail(http.StatusInternalServerError, "internal_error", safeMessage("internal_error"))
	}
	prepared, err := d.prepareBody(ctx, route, selected.Body, request.Stream, frozen.Credential, sessionHMAC)
	if err != nil {
		if status, code, message, ok := budgetRefusal(err); ok {
			return fail(status, code, message)
		}
		return fail(http.StatusServiceUnavailable, "strict_target_unavailable", "the frozen upstream target is unavailable")
	}
	if d.privacyService != nil && d.prepare != nil {
		// An injected preparer need not preserve the selected body's media.
		if err := checkMedia(prepared.Body); err != nil {
			return err
		}
	}
	if err := gateway.CheckRouteBodyCapabilitiesWithinCache(request.AuditCache(), route, prepared.Body, limits.HardCapLimit()); err != nil {
		return failPreflight(err)
	}
	if err := request.Carry.CheckContext(route, prepared.Body, limits.HardCapLimit()); err != nil {
		return failPreflight(err)
	}
	carry, sensitiveCarry, err := request.Carry.ForSend(route, prepared.Body)
	if err != nil {
		return failPreflight(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, prepared.URL, bytes.NewReader(prepared.Body))
	if err != nil {
		return fail(http.StatusInternalServerError, "internal_error", safeMessage("internal_error"))
	}
	req.Header = prepared.Header
	var rateLimitStore *ratelimit.Store
	var rateLimitHandle ratelimit.Handle
	if upstreamProtocol == protocol.OpenAIChat || upstreamProtocol == protocol.OpenAIResponses {
		rateLimitStore, rateLimitHandle = d.prepareRateLimitObservation(ratelimit.Target{Revision: frozen.ConfigRevision, ProviderID: frozen.ProviderID, UpstreamModel: route.UpstreamModel}, req)
	}
	started := time.Now()
	deadline := sel.StartedAt.Add(d.waitBudget())
	if err := d.authorizeCapacitySend(ctx, sel, route, frozen.Credential, prepared.URL, &ticket, &deadline, 1); err != nil {
		var full *capacity.Full
		if errors.As(err, &full) {
			w.Header().Set("Retry-After", capacityRetryAfter(full.RetryAt, d.now()))
			return fail(http.StatusTooManyRequests, "provider_capacity_full", strictMessage("provider_capacity_full"))
		}
		if ctx.Err() != nil {
			_, code, status := classifyRoundTrip(ctx, err)
			return fail(status, code, safeMessage(code))
		}
		return fail(http.StatusServiceUnavailable, "strict_target_unavailable", strictMessage("strict_target_unavailable"))
	}
	confirmed := d.router.ThinkingConfirmed(ctx, route, selected.Thinking)
	thinkingAttempt := d.router.CaptureThinkingAttempt(route, selected.Thinking)
	// The account-wide quota gate is the last pre-send fact, exactly like the
	// ordinary attempt path. A strict target never moves to another provider;
	// a frozen account simply terminates this turn before the send.
	probe, _, quotaErr := d.quotaFreezeReserve(route, frozen.Credential)
	if quotaErr != nil {
		if after := localRetryAfter(quotaErr); after != "" {
			w.Header().Set("Retry-After", after)
		}
		return fail(quotaErr.Status, quotaErr.Code, quotaErr.Message)
	}
	finishCapacityDispatched(ticket)
	evidence := d.beginStrictClientEvidence(ctx, route, frozen.Credential)
	noteEvidence := func(r health.Result) {
		if evidence != nil {
			d.syncHealthConfig()
			evidence.Finish(r)
		}
	}
	if facts != nil {
		facts.recordAttemptConversionLosses(selected.Lossy)
		facts.recordUpstreamProtocol(string(upstreamProtocol))
	}
	resp, err := d.roundTrip.RoundTrip(req)
	if err == nil && resp != nil && rateLimitStore != nil {
		// Observe the received headers before any body read, exactly like the
		// ordinary attempt path. An unprovable identity was already a zero
		// handle, so a non-official target never records anything.
		rateLimitStore.Observe(rateLimitHandle, ratelimit.Parse(resp.Header, d.now().UTC()))
	}
	if err != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		d.quotaFreezeSettled(probe, false)
		_, code, status := classifyRoundTrip(ctx, err)
		return fail(status, code, safeMessage(code))
	}
	if resp == nil {
		d.quotaFreezeSettled(probe, false)
		return fail(http.StatusBadGateway, gateway.CodeUpstreamUnavailable, "the upstream returned no response")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The frozen route's protocol classifier serves both facts: a 403 is
		// client-scoped evidence for this caller, and a complete quota
		// classification freezes the account. A strict target never moves.
		classifier := d.failureClassifierForRoute(route)
		var observation upstream.FailureObservation
		var readErr error
		if !request.Stream && rejection.ConversationUpstream(upstreamProtocol) {
			// The strict binding froze this turn's non-stream mode. A decision
			// protocol keeps its Go vendor reader; a stream keeps the Go
			// reader's exact first-frame semantics.
			observation, _, readErr = rejection.ReadHTTPFailureMessage(
				resp.Body, resp.StatusCode, classifier, upstreamProtocol,
			)
		} else {
			observation, readErr = upstream.ReadHTTPFailure(resp.Body, resp.StatusCode, classifier)
		}
		// The strict edge is a fixed target, so a complete exact unknown-field
		// rejection of a field it actually carried may inform later in-memory
		// decisions for that same target. This response itself stays terminal,
		// and accepted evidence never becomes a health side effect.
		learned := false
		if readErr == nil && ctx.Err() == nil {
			learned = d.learnUnknownFieldFromSend(route, observation.UnknownField, prepared.Body, sel.LearnedTarget(route))
		}
		if readErr == nil && resp.StatusCode == http.StatusForbidden && ctx.Err() == nil && !learned {
			noteEvidence(health.Result{Status: resp.StatusCode, Failure: observation.Failure})
		}
		// A real, completely read and uncommitted quota rejection still freezes
		// the account so later turns do not keep probing it. An incomplete body
		// is not evidence.
		if readErr == nil {
			result := gateway.RelayResult{UpstreamStatus: resp.StatusCode, Failure: observation.Failure}
			result.NoteFailureSignals(observation)
			d.quotaFreezeRejected(route, frozen.Credential, result, probe, true, true)
		}
		d.quotaFreezeSettled(probe, false)
		code, status := strictUpstreamFailure(resp.StatusCode)
		return fail(status, code, strictMessage(code))
	}
	redact := func(message string) string {
		message = strings.ReplaceAll(message, "Bearer "+frozen.Credential, "[redacted]")
		return strings.ReplaceAll(message, frozen.Credential, "[redacted]")
	}
	options := gateway.RelayOptions{
		Carry: carry, SensitiveCarry: sensitiveCarry, ReplayedCarry: request.Carry.Replaying(),
		CommitGate: gateway.NewCommitGate(), ProviderID: frozen.ProviderID,
		ReasoningField: prepared.ReasoningField, RedactError: redact,
		RequestID: requestID, ExpectedStream: prepared.ExpectedStream, StartedAt: started,
		ClientProtocol: rc.Protocol, UpstreamProtocol: upstreamProtocol,
		ThinkingRequirement: selected.Thinking,
		ThinkingConfirmed:   confirmed,
		ToolNames:           selected.ToolNames,
		// The same frozen-protocol classifier as the ordinary path, so a 200
		// error envelope carries its finite class here too. A strict turn never
		// moves; only the account quota gate reads this evidence.
		FailureClassifier: d.failureClassifierForRoute(route),
		VerifyThinking: func(observation gateway.ThinkingObservation, normal bool) bool {
			return d.router.VerifyThinking(thinkingAttempt, observation, normal)
		},
	}
	result, relayErr := d.relay(ctx, w, resp, options)
	// A complete upstream quota rejection captured before the relay's own
	// sanitized local commit is real evidence on a strict target too. A strict
	// turn never moves, so this only gates later turns.
	if result.QuotaEvidence() {
		d.quotaFreezeRejected(route, frozen.Credential, result, probe, true, true)
	}
	success := relayErr == nil && result.TerminalState == gateway.TerminalCompleted && result.BusinessSuccess
	d.quotaFreezeSettled(probe, success)
	if success {
		d.quotaFreezeSucceeded(route, frozen.Credential)
	}
	if facts, ok := ctx.Value(requestLogKey{}).(*requestFacts); ok && result.ThinkingChecked {
		facts.thinkingVerification = result.Thinking.String()
	}
	if facts, ok := ctx.Value(requestLogKey{}).(*requestFacts); ok && result.ChatToolFrameOrder != nil {
		facts.requestID = requestID
		facts.chatToolFrameOrder = result.ChatToolFrameOrder
		// This ID is for correlation only; strict dispatch has no completion timing.
		facts.elapsedDurationFallback = true
	}
	if relayErr != nil || result.TerminalState != gateway.TerminalCompleted || !result.BusinessSuccess {
		code := result.ErrorCode
		if code == gateway.CodeThinkingNotObserved {
			settlement.Tokens, _ = rateUsage(result, true)
		}
		if code == "" {
			code = "strict_relay_failed"
		}
		if authority != nil {
			authority.Fail(handle, code)
		}
		if result.CommitState != gateway.CommitNo {
			// A committed stream can only be terminated by resetting the
			// downstream response; a committed non-stream body already stands.
			if prepared.ExpectedStream && result.DownstreamStatus >= 200 && result.DownstreamStatus < 300 {
				return &Error{Code: code, Status: http.StatusBadGateway, Message: strictMessage(code), abortStream: true}
			}
			return nil
		}
		status := result.DownstreamStatus
		if status < 400 {
			status = http.StatusBadGateway
		}
		return d.failClient(w, rc.Protocol, status, code, requestID, strictMessage(code))
	}
	// Reuse the ordinary complete-usage settlement: a complete observation
	// replaces the estimate with the actual prompt + output count and records
	// the session's prompt/body ratio; missing/partial observations keep the
	// estimate. A hold keeps the same frozen provider's cache scope only; this
	// path never records a hot provider for later ordinary routing.
	if tokens, prompt := rateUsage(result, false); tokens != nil {
		d.router.RecordTokenRatio(sel, prompt)
		settlement = capacity.Finish{Tokens: tokens, Hold: d.router.CapacityHold(frozen.ProviderID, result.FinishReason, d.now())}
	}
	noteEvidence(health.Result{BusinessSuccess: true})
	return nil
}

func strictUpstreamFailure(status int) (string, int) {
	switch {
	case status == http.StatusTooManyRequests:
		return gateway.CodeUpstreamRateLimited, http.StatusTooManyRequests
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return gateway.CodeUpstreamAuthFailed, http.StatusBadGateway
	case status == http.StatusRequestTimeout:
		return gateway.CodeUpstreamTimeout, http.StatusGatewayTimeout
	case status >= 500:
		return gateway.CodeUpstreamUnavailable, http.StatusBadGateway
	default:
		return gateway.CodeUpstreamRejected, http.StatusBadGateway
	}
}

func strictMessage(code string) string {
	switch code {
	case gateway.CodeUpstreamRateLimited:
		return "the frozen upstream is rate limited; the strict turn is terminated"
	case gateway.CodeUpstreamAuthFailed:
		return "the frozen upstream credential was rejected; the strict turn is terminated"
	case gateway.CodeUpstreamTimeout:
		return "the frozen upstream timed out; the strict turn is terminated"
	case gateway.CodeUpstreamUnavailable:
		return "the frozen upstream is unavailable; the strict turn is terminated"
	case gateway.CodeUpstreamRejected:
		return "the frozen upstream rejected the request; the strict turn is terminated"
	case "strict_privacy_unsupported":
		return "strict selection is unavailable while privacy masking is enabled"
	case "strict_target_mismatch":
		return "the strict binding does not match the requested route"
	case "strict_target_unavailable":
		return "the frozen upstream target is unavailable"
	case "strict_session_invalid":
		return "the frozen turn session is invalid"
	case "strict_unsupported":
		return "strict selection currently supports only HTTP primary Chat Completions or Responses"
	default:
		return safeMessage(code)
	}
}

// strictExecutionHandle accepts exactly one bounded handle header. Its presence
// opts the request into strict dispatch; a malformed value never falls back to
// ordinary routing.
func strictExecutionHandle(header http.Header) (handle string, present, valid bool) {
	var values []string
	keys := 0
	for key, entries := range header {
		if strings.EqualFold(key, "X-ModelRouter-Strict-Handle") {
			keys++
			values = append(values, entries...)
		}
	}
	if keys == 0 || len(values) == 0 {
		return "", false, false
	}
	if keys != 1 || len(values) != 1 {
		return "", true, false
	}
	value := values[0]
	if len(value) < 32 || len(value) > 64 {
		return "", true, false
	}
	for _, b := range []byte(value) {
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_') {
			return "", true, false
		}
	}
	return value, true, true
}
