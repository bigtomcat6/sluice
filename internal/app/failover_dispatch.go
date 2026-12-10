package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/decisions"
	"sluice/internal/gateway"
	"sluice/internal/health"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
	"sluice/internal/ratelimit"
	"sluice/internal/rejection"
	"sluice/internal/requestbudget"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/upstream"
	"sluice/internal/usage"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type coolingCandidate struct{ until *time.Time }

func (*coolingCandidate) Error() string { return "provider_cooling" }

type coolingSkip struct {
	provider string
	until    *time.Time
}

// errHealthCapacity is a local safety exit, not an upstream rejection. Its
// message is fixed and its code remains the existing internal_error.
var errHealthCapacity = &Error{Code: "internal_error", Status: http.StatusServiceUnavailable, Message: healthRecoveryUnavailableMessage}

const healthRecoveryUnavailableMessage = "健康恢复资源暂不可用"

// maxDecisionFailureBytes bounds the raw decision rejection body passed to the
// Rust classifier. It matches the existing failure-observation bound.
const maxDecisionFailureBytes = 64 << 10

// errDecisionFailureBodyTooLarge marks a decision rejection whose body crossed
// maxDecisionFailureBytes. The prefix is not a complete vendor unit, so it is
// treated exactly like a read failure: no classification, no retry, no health
// evidence and no quota evidence.
var errDecisionFailureBodyTooLarge = errors.New("decision failure body exceeds the 64 KiB bound")

// maxProvisionalSwitches bounds moves caused by a failure between the
// provisional 200 header and the first data frame. The first-token timeout has
// its own count and does not consume this budget.
const maxProvisionalSwitches = 2

// This budget starts in the worker, never on the response path. It also
// distinguishes a blocked same-target write from a fast store rejection.
const committedFinalizeWriteTimeout = time.Second

// maxRetainedFailureCredentialBytes bounds the aggregate size of the credential
// values copied into one request's failure guard. A numeric route sees at most
// a few keys, but an unlimited route may observe one key per frozen candidate.
// Once this separate diagnostics budget is exhausted the known set is
// incomplete, so every buffered and later failure message is dropped rather
// than sanitized against a partial set.
const maxRetainedFailureCredentialBytes = 64 << 10

// retainFailureCredential records one credential for failure-text redaction and
// reports whether the guard can still sanitize failure text. The aggregate
// bound is checked after addSecret so its existing validity rules (empty,
// oversized or non-printable values) still decide what is retained. A repeated
// key costs nothing, and an overflow discards buffered messages because they
// can no longer be proven free of the omitted credential.
func retainFailureCredential(guard *failureMessageGuard, key string) bool {
	if guard == nil || guard.unsafeCredential {
		return false
	}
	if _, retained := guard.secrets[key]; retained {
		return true
	}
	guard.addSecret(key)
	if guard.unsafeCredential {
		return false
	}
	if _, retained := guard.secrets[key]; !retained {
		// addSecret declined this value; the known set is unchanged.
		return true
	}
	total := 0
	for secret := range guard.secrets {
		total += len(secret)
	}
	if total <= maxRetainedFailureCredentialBytes {
		return true
	}
	// Do not keep the credential that crossed the bound: the guard is failing
	// closed, so no message may be sanitized against the remaining partial set.
	delete(guard.secrets, key)
	guard.unsafeCredential = true
	clear(guard.pending)
	guard.pending = nil
	guard.pendingBytes = 0
	return false
}

// Buffer only bounded protocol error messages until the final attempt credential
// set is known. No message is readable from history during a later attempt.
func (d *Dispatcher) recordUpstreamFailure(ctx context.Context, out store.AttemptOutcome, key, message string) {
	guard := failureMessageGuardFromContext(ctx)
	if guard == nil {
		return
	}
	if !retainFailureCredential(guard, key) {
		return
	}
	if d.store == nil || message == "" || len(message) > 64<<10 || out.Status != "failed" || out.Number < 1 || out.Number > store.MaxAttempts || len(guard.pending) >= store.MaxAttempts || len(message) > maxPendingUpstreamFailureBytes-guard.pendingBytes {
		return
	}
	for _, pending := range guard.pending {
		if pending.requestID == out.RequestID && pending.attempt == out.Number {
			return
		}
	}
	guard.pending = append(guard.pending, pendingUpstreamFailure{requestID: out.RequestID, attempt: out.Number, message: strings.Clone(message)})
	guard.pendingBytes += len(message)
}

func (d *Dispatcher) flushUpstreamFailures(ctx context.Context) {
	guard := failureMessageGuardFromContext(ctx)
	if guard == nil {
		return
	}
	defer func() {
		clear(guard.pending)
		guard.pending = nil
		guard.pendingBytes = 0
		guard.secrets = nil
		guard.body = nil
	}()
	for _, pending := range guard.pending {
		if failure, ok := guard.sanitize(pending.message); ok {
			d.store.RecordUpstreamFailure(pending.requestID, pending.attempt, failure)
		}
	}
}

func canFallback(failure upstream.Failure, gate *gateway.CommitGate, ctxErr error) bool {
	return failure.CanFallback && switchable(gate, ctxErr)
}

// switchable is the shared precondition for every move to the next candidate:
// the request context is live and no downstream data frame has been committed.
func switchable(gate *gateway.CommitGate, ctxErr error) bool {
	return gate != nil && gate.CanSwitch() && ctxErr == nil
}

// insufficientCreditsSwitch admits the one verified official denial whose
// Failure is deliberately neutral. It is account-scoped evidence, not endpoint
// illness, so it may move one ordinary request to the next frozen candidate
// without a health penalty; a fixed managed target and a committed downstream
// frame keep their existing terminals.
func insufficientCreditsSwitch(result gateway.RelayResult, managedFixed bool, gate *gateway.CommitGate, ctxErr error) bool {
	return result.InsufficientCredits() && !managedFixed && switchable(gate, ctxErr)
}

// withholdFallback keeps one complete rejection terminal and health-neutral
// without discarding its finite class for the client template. It is used for
// the request-local and account signals whose existing policy outranks the
// ordinary candidate fallback: an admitted or unadmitted unknown field, an
// image refusal, and a first unretried sealed-history mismatch.
func withholdFallback(failure *upstream.Failure) {
	if failure == nil {
		return
	}
	failure.CanFallback = false
	failure.Scope, failure.Penalty = upstream.ScopeNone, upstream.PenaltyNone
}

// provisionalClient reports the client protocols whose SSE stream can enter a
// provisional response. Gemini and Ollama keep their existing first-frame path.
func provisionalClient(id protocol.ID) bool {
	switch id {
	case "", protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages:
		return true
	}
	return false
}

// beforeSemanticWatch consumes at most one abort signal while the attempt
// waits for the upstream response header. It cancels the attempt so a signal
// that arrives before any upstream response still reaches the relay boundary
// as a switchable failure.
type beforeSemanticWatch struct {
	stopCh chan struct{}
	exited chan struct{}
}

func watchBeforeSemantic(ch <-chan gateway.AbortReason, attempt *gateway.AttemptCommit, cancel context.CancelCauseFunc) *beforeSemanticWatch {
	watch := &beforeSemanticWatch{stopCh: make(chan struct{}), exited: make(chan struct{})}
	go func() {
		defer close(watch.exited)
		select {
		case reason, ok := <-ch:
			if ok && attempt.TryAbortBeforeData(reason) {
				cancel(nil) // the token, not the transport error, owns the reason
			}
		case <-watch.stopCh:
		}
	}()
	return watch
}

func (w *beforeSemanticWatch) stop() {
	if w == nil {
		return
	}
	close(w.stopCh)
	<-w.exited
}

// upstreamHost returns the lower-case hostname of an already validated base
// URL, ignoring the scheme and port. An unparseable or empty hostname returns
// an empty string, which callers treat as no evidence.
func upstreamHost(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func (d *Dispatcher) isDraining() bool { return d.draining != nil && d.draining() }

// failureClassifier binds the frozen saved provider facts to the exact wire
// spelling this attempt sends. A declared alternative must classify its own
// protocol's error vocabulary, not the provider's preferred one.
func (d *Dispatcher) failureClassifier(sel *session.RequestSelection, route configured.Route) upstream.FailureClassifier {
	if sel == nil {
		return upstream.FailureClassifier{}
	}
	p, ok := sel.FrozenProvider(route.ProviderID)
	if !ok {
		return upstream.FailureClassifier{}
	}
	p.API, p.BaseURL, p.SystemOneUpstreamFormat = route.API, route.BaseURL, route.SystemOneUpstreamFormat
	return upstream.NewFailureClassifier(p)
}
func (d *Dispatcher) candidateGuard(sel *session.RequestSelection, ticket **health.Ticket) func(configured.Route, string, uint64) error {
	return func(route configured.Route, key string, order uint64) error {
		if d.health == nil {
			return nil
		}
		d.syncHealthConfig()
		p, ok := sel.FrozenProvider(route.ProviderID)
		if !ok {
			return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}
		}
		// A replacement provider is never validated under the frozen route's
		// identity. Only after proving the actual target is unchanged may the
		// current generation provide the active health key (unrelated provider
		// edits must not make an in-flight target's identity stale).
		currentView := d.runtime.Load()
		if currentView == nil || currentView.Graph() == nil {
			return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}
		}
		current, exists := currentView.Graph().Provider(route.ProviderID)
		currentRoute, err := currentView.Graph().RouteTarget(sel.Route.EndpointID, route.ProviderID, route.ModelID)
		if !exists || err != nil || !configured.SameTarget(route, currentRoute) {
			// SameTarget compares the frozen wire against the live declaration,
			// so a preference change that still declares it is not a change.
			return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}
		}
		p = current
		id := d.health.Identity(providerHealthConfig(p), p.ID, route.ModelID, key)
		reserved, gate := d.health.Reserve(id, order)
		switch gate.State {
		case health.GateAllowed:
			*ticket = reserved
			return nil
		case health.GateCooling:
			return &coolingCandidate{until: gate.RetryAt}
		case health.GateBusy:
			return &coolingCandidate{}
		case health.GateCapacity:
			return errHealthCapacity
		default:
			return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}
		}
	}
}

// retryHTTPResult maps one real non-2xx HTTP rejection before the same frozen
// route may move to its next candidate. It reuses the gateway mapping so the
// final client status, code and Retry-After stay identical to the default relay.
func retryHTTPResult(status int, retryAfter string, start, finish time.Time, rawUsage []byte) (gateway.RelayResult, string) {
	down, code, keepRetry := gateway.MapUpstreamStatus(status, retryAfter)
	return gateway.RelayResult{UpstreamStatus: status, StartedAt: start, FinishedAt: finish, CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: down, ErrorCode: code, RawUsage: rawUsage}, keepRetry
}

// decisionHTTPFailure classifies one non-2xx decision reply through the frozen
// Rust classifier. Transport failures (panic, bound, invalid argument) become a
// fixed local 502; vendor text and body bytes are never returned.
func decisionHTTPFailure(upstream, client protocol.ID, status int, body []byte) (int, string) {
	classified, err := decisions.TranslateError(upstream, client, status, body)
	if err != nil || classified == nil || classified.Code == "" {
		return 502, "upstream_failed"
	}
	return classified.Status, classified.Code
}

func decisionClientMessage(code string) string {
	switch code {
	case "content_blocked":
		return "the upstream decision response was blocked"
	case "upstream_rejected":
		return "the upstream rejected the decision request"
	default:
		return "the upstream decision request failed"
	}
}

// decisionFailureDetail is the only text a decision rejection may persist in
// the detail-only history cache. Both values are typed: the real upstream status
// and the codec's frozen adapter code. Vendor bodies, messages and any
// configured overlay value they might echo never reach this path.
func decisionFailureDetail(status int, code string) string {
	return "decision upstream rejection (status " + strconv.Itoa(status) + ", code " + code + ")"
}

// imageRefusalReasonText is the fixed, readable client text for one already
// classified image refusal. It never echoes the upstream's bytes: an upstream
// error can carry prompt, thinking or credential material, and no such value
// belongs in a public response.
func imageRefusalReasonText(class gateway.ImageRefusalClass) string {
	return class.Detail()
}
func stalledCause(ctx context.Context, err error) error {
	if !errors.Is(context.Cause(ctx), session.ErrStalledAfterSwitch) {
		return err
	}
	var appErr *Error
	if errors.As(err, &appErr) {
		appErr.cause = session.ErrStalledAfterSwitch
	}
	return err
}

func attemptOutcome(sel *session.RequestSelection, lease *session.AttemptLease, result gateway.RelayResult, finished time.Time) store.AttemptOutcome {
	u := relayUsage(result)
	status := "failed"
	if result.TerminalState == gateway.TerminalCompleted {
		status = "completed"
	}
	if result.TerminalState == gateway.TerminalCancelled {
		status = "cancelled"
	}
	out := store.AttemptOutcome{ResponseModel: result.ResponseModel.Clone(), RequestID: sel.RequestID, Number: lease.Number, FinishedAtMS: finished.UTC().UnixMilli(), Status: status, CommitState: result.CommitState.Persisted(), Usage: store.CompletionUsage{PromptTokens: u.Usage.PromptTokens, CachedTokens: u.Usage.CachedTokens, OutputTokens: u.Usage.OutputTokens, ReasoningTokens: u.Usage.ReasoningTokens, State: ptrString(string(u.State))}, AnswerGenerationMS: cloneInt64Ptr(result.AnswerGenerationMS)}
	if result.FirstTextAt != nil {
		out.FirstTextAtMS = ptrInt64(result.FirstTextAt.UnixMilli())
	}
	if result.UpstreamStatus != 0 {
		out.UpstreamStatus = ptrInt64(int64(result.UpstreamStatus))
	}
	if result.ErrorCode != "" {
		out.ErrorCode = ptrString(result.ErrorCode)
	}
	if result.FirstSemanticAt != nil {
		n := result.FirstSemanticAt.Sub(result.StartedAt).Milliseconds()
		if n >= 0 {
			out.TTFTMS = &n
		}
	}
	return out
}

// relayUsage consumes the native observation when the relay supplied one and
// falls back to the legacy Chat raw object only for a seam that never observed
// native usage. Unknown and invalid states are preserved, never remapped.
func relayUsage(result gateway.RelayResult) usage.Observation {
	if result.Usage != nil {
		return *result.Usage
	}
	u, state, _ := usage.NormalizeChat(result.RawUsage)
	return usage.Observation{Usage: u, State: state}
}

func rateUsage(result gateway.RelayResult, paidFailure bool) (tokens *int64, prompt int64) {
	u := relayUsage(result)
	// Cache telemetry can be absent even though both rate counters are known.
	if u.State != usage.UsageComplete && !(paidFailure && u.State == usage.UsagePartial && u.Usage.PromptTokens != nil && u.Usage.OutputTokens != nil) {
		return nil, 0
	}
	if u.Usage.PromptTokens != nil {
		prompt = *u.Usage.PromptTokens
	}
	total := prompt
	if output := u.Usage.OutputTokens; output != nil {
		// The two valid nonnegative counters can still overflow their sum.
		total += min(*output, math.MaxInt64-total)
	}
	return &total, prompt
}

func abandonHealth(ticket *health.Ticket) {
	if ticket == nil {
		return
	}
	// A local exit reports no upstream result and still releases its owner.
	ticket.Finish(health.Result{Local: true})
	ticket.Release()
}

// logProvisionalSwitch writes one content-free observation for a move made
// after the provisional header and before the first data frame.
func (d *Dispatcher) logProvisionalSwitch(sel *session.RequestSelection, provider, code string) {
	if d.logger == nil || sel == nil {
		return
	}
	d.logger.Info("provisional_switch",
		"endpoint", sel.Route.EndpointID,
		"provider", provider,
		"error_code", code,
		"client_protocol", string(sel.ClientProtocol),
	)
}

// watchStalled registers the attempt watchdog. Tests may substitute it to hold
// the gate-abort / cause-publication instant fixed; release must still settle
// the callback before a terminal classification reads the cause.
func (d *Dispatcher) watchStalled(ctx context.Context, sel *session.RequestSelection, gate session.StalledCommitGate, cancel context.CancelCauseFunc) func() {
	if d.stallWatch != nil {
		return d.stallWatch(ctx, sel, gate, cancel)
	}
	return d.router.WatchStalled(ctx, sel, gate, cancel)
}

// runFailover owns one logical deadline and one commit gate. It never invokes
// DispatchRequest/Begin recursively and never changes the global selection.
// Capacity admission runs after health and before the attempt row; a bounded
// wait is the only place this path blocks, and it never holds a decision lock.
func (d *Dispatcher) runFailover(ctx context.Context, w http.ResponseWriter, sel *session.RequestSelection, initial ...*allocationSendGrant) (returned error) {
	carryRequest, _ := ctx.Value(reasoningCarryKey{}).(*gateway.ReasoningCarryRequest)
	defer d.flushUpstreamFailures(ctx)
	ctx, w, finishPrivacy := d.beginPrivacy(ctx, w, sel)
	defer func() { returned = finishPrivacy(returned) }()
	total, cancelTotal := context.WithTimeout(ctx, gateway.TotalTimeout)
	defer cancelTotal()
	root, cancelDownstream := context.WithCancelCause(total)
	defer cancelDownstream(nil)
	gate := gateway.NewCommitGate()
	// Every attempt of this logical request shares one downstream response, its
	// provisional header/keepalive and its data-commit boundary.
	stream := gateway.NewProvisionalStream(w, gate, d.keepaliveInterval)
	defer stream.Stop()
	if !sel.ManagedFixed() && provisionalClient(sel.ClientProtocol) {
		go func() {
			select {
			case <-stream.TerminalCh():
				cancelDownstream(gateway.ErrProvisionalDownstream)
			case <-root.Done():
			}
		}()
	}
	w = stream
	var abortCh <-chan gateway.AbortReason
	if d.beforeSemanticAbort != nil {
		abortCh = d.beforeSemanticAbort(sel)
	}
	logicalStart := time.Now()
	var privacyPreparation time.Duration
	var firstDispatch *time.Time
	var last *store.AttemptOutcome
	var lastResult gateway.RelayResult
	var lastRealProvider, last503Hint string
	// corroborations retains this request's candidate ordinary 400/422 or 404/5xx
	// rejections with their dispatch ordinal and configuration generation. It is
	// applied only if a later attempt succeeds on a different endpoint.
	var corroborations []*health.Corroboration
	// lastWasImage distinguishes the last real send's image refusal from an
	// ordinary upstream failure. ordinaryResult keeps the most recent ordinary
	// real rejection so a later image refusal cannot mask its 503/429.
	var lastWasImage bool
	// lastWasClientRejection marks the last real send's ordinary 400/422. It
	// outranks a deferred short-429 resend: once the frozen candidates are
	// exhausted, the client keeps the last real request rejection.
	var lastWasClientRejection bool
	// provisionalSwitches counts provisional-period moves (maximum two).
	provisionalSwitches := 0
	var ordinaryResult *gateway.RelayResult
	ordinaryProvider := ""
	var imageRefusalProvider string
	var imageRefusalClass gateway.ImageRefusalClass
	var earliest time.Time
	var busySeen bool
	var lastRoute configured.Route
	// retryAfter is the newest real HTTP 429 suggestion. It is emitted only when
	// the reported terminal is that same real 429, or when later attempts were
	// skipped so the last real failure remains the terminal. A later real
	// failure, local safety exit or local deadline never inherits it.
	retryAfter := ""
	var frozenQuotaErr *Error
	realSuggestion := func(result gateway.RelayResult) string {
		if result.UpstreamStatus == http.StatusTooManyRequests {
			return retryAfter
		}
		if result.UpstreamStatus == http.StatusServiceUnavailable && frozenQuotaErr != nil {
			return last503Hint
		}
		return ""
	}
	var ordinal, sendReservations int64
	unlimited := sel.UnlimitedAttempts()
	// Local skips are buffered until a real send is proven. Cooling and capacity
	// share the ordinary routing budget. Image skips share only the durable
	// row bound, never the ordinary routing budget or an attempt slot.
	pendingSkips := []skipRecord{}
	recordedSkips, flushedOrdinarySkips := 0, 0
	recordedImageSkip := false
	skipped := map[string]bool{}
	skipKey := func(provider, model string) string {
		if model == "" {
			return provider
		}
		return provider + "\x00" + model
	}
	ordinarySkipCount := func() int {
		count := flushedOrdinarySkips
		for _, skip := range pendingSkips {
			if skip.model == "" {
				count++
			}
		}
		return count
	}
	flushSkips := func() error {
		for i, skip := range pendingSkips {
			if recordedSkips >= store.MaxFailoverSkips && (unlimited || recordedImageSkip || skip.model != "") {
				if skip.model == "" {
					flushedOrdinarySkips++
				}
				continue
			}
			var e error
			switch skip.reason {
			case coolingSkipReason:
				e = d.router.RecordCoolingSkip(root, sel, skip.provider, skip.until)
			case capacitySkipReason:
				e = d.router.RecordCapacitySkip(root, sel, skip.provider, skip.until)
			case imageUnsupportedSkipReason, imageRefusedSkipReason:
				e = d.router.RecordImageSkip(root, sel, skip.provider, skip.model, skip.reason, skip.until)
			default:
				e = errors.New("unknown skip reason")
			}
			if e != nil {
				if errors.Is(e, store.ErrSkipLimit) && (unlimited || recordedImageSkip || skip.model != "") {
					recordedSkips = store.MaxFailoverSkips
					if skip.model == "" {
						flushedOrdinarySkips++
					}
					continue
				}
				pendingSkips = append([]skipRecord(nil), pendingSkips[i:]...)
				return e
			}
			recordedSkips++
			if skip.model == "" {
				flushedOrdinarySkips++
			} else {
				recordedImageSkip = true
			}
		}
		pendingSkips = nil
		return nil
	}
	addPendingSkipTarget := func(provider, model, reason string, until *time.Time) {
		key := skipKey(provider, model)
		if skipped[key] {
			// Cooling wins over a capacity reason while the record is still
			// pending. A durable row is an audit fact and is never rewritten.
			if reason == coolingSkipReason && model == "" {
				noteCoolingSkip(&pendingSkips, provider, until)
			}
			return
		}
		if (unlimited || model != "") && recordedSkips+len(pendingSkips) >= store.MaxFailoverSkips {
			return
		}
		pendingSkips = append(pendingSkips, skipRecord{provider: provider, model: model, reason: reason, until: until})
		skipped[key] = true
	}
	addPendingSkip := func(provider, reason string, until *time.Time) {
		addPendingSkipTarget(provider, "", reason, until)
	}
	// A health bypass restarts the pass but never discards target-scoped image
	// diagnostics that were already buffered before the first send.
	resetLegacySkips := func() {
		kept := pendingSkips[:0]
		for _, skip := range pendingSkips {
			if skip.model != "" {
				kept = append(kept, skip)
			}
		}
		pendingSkips = kept
		for key := range skipped {
			if !strings.Contains(key, "\x00") {
				delete(skipped, key)
			}
		}
	}
	// Admission-time image skips already have their exact target identity.
	for _, pre := range sel.ImagePreSkips() {
		addPendingSkipTarget(pre.Provider, pre.Model, pre.Reason, nil)
	}
	// Covers panic/early-return cleanup; the completion claim makes normal End
	// and this safety defer exactly once even when a selection was copied.
	defer func() { d.router.End(sel, d.now().UTC(), nil, true) }()
	finishWith := func(result gateway.RelayResult, route *configured.Route, state string, failed bool, suggestion string, forgetHot bool) error {
		// A result built after an attempt switch must not forget that the
		// downstream 200 header is already fixed. The status stays 200 and no
		// JSON error body may be written.
		if gate.HeadersSent() && !result.CommitState.HeadersSent() {
			result.CommitState = gate.State()
		}
		if firstDispatch != nil || !result.StartedAt.IsZero() {
			result.StartedAt = logicalStart
			result.FinishedAt = time.Now()
		}
		return d.finishFailover(root, w, sel, result, last, lastRoute.ProviderID, route, state, firstDispatch, suggestion, failed, privacyPreparation, forgetHot)
	}
	finishAt := func(result gateway.RelayResult, provider string, route *configured.Route, state string, failed bool, suggestion string, forgetHot bool) error {
		if gate.HeadersSent() && !result.CommitState.HeadersSent() {
			result.CommitState = gate.State()
		}
		if firstDispatch != nil || !result.StartedAt.IsZero() {
			result.StartedAt = logicalStart
			result.FinishedAt = time.Now()
		}
		return d.finishFailover(root, w, sel, result, last, provider, route, state, firstDispatch, suggestion, failed, privacyPreparation, forgetHot)
	}
	finish := func(result gateway.RelayResult, route *configured.Route, state string, failed bool, suggestion string) error {
		return finishWith(result, route, state, failed, suggestion, false)
	}
	localMessageWithRetry := func(status int, code, message, field, suggestion string) error {
		if gate.Terminal() {
			status, code, message, suggestion = http.StatusOK, gateway.CodeDownstreamWriteFailed, "", ""
			field = ""
		}
		result := gateway.RelayResult{CommitState: gate.State(), TerminalState: gateway.TerminalFailed, DownstreamStatus: status, ErrorCode: code, ClientMessage: message, ErrorField: field}
		if code == gateway.CodeCancelled {
			result.TerminalState = gateway.TerminalCancelled
		}
		if last != nil {
			result.RawUsage = lastResult.RawUsage
			result.UpstreamStatus = lastResult.UpstreamStatus
			result.StartedAt = logicalStart
			result.FinishedAt = time.Now()
		}
		return finish(result, nil, "failed", true, suggestion)
	}
	localMessage := func(status int, code, message string) error {
		return localMessageWithRetry(status, code, message, "", "")
	}
	localErrorMessage := func(status int, code string, err error) error {
		return localMessageWithRetry(status, code, beginErrorMessage(err, code), errorFieldOf(err), "")
	}
	local := func(status int, code string) error {
		return localMessage(status, code, "")
	}
	imageMessage := func() string {
		message := "this link has no instance that supports images"
		if reason := imageRefusalReasonText(imageRefusalClass); reason != "" {
			message += ": " + reason
		}
		return gateway.ClientErrorMessage(imageRefusalProvider, message, nil)
	}
	// finishLastReal keeps the ordinary-error precedence after an image
	// refusal: a later image refusal may be the last send, but it must never
	// replace the most recent ordinary 503/429 terminal.
	finishLastReal := func() error {
		if lastWasImage {
			if ordinaryResult != nil {
				provider := ordinaryProvider
				return finishAt(*ordinaryResult, provider, nil, "failed", true, realSuggestion(*ordinaryResult), realTerminalFailure(*ordinaryResult))
			}
			return localMessage(http.StatusBadRequest, gateway.CodeUnsupportedContent, imageMessage())
		}
		return finishAt(lastResult, lastRealProvider, nil, "failed", true, realSuggestion(lastResult), realTerminalFailure(lastResult))
	}
	// Admission-time image pre-skips are written before any send so they
	// remain visible even when the request ends locally without a dispatch.
	if len(pendingSkips) > 0 {
		if e := flushSkips(); e != nil {
			if !errors.Is(e, store.ErrSkipLimit) {
				d.queue.MarkTelemetryDegraded()
				return local(503, "store_unavailable")
			}
			pendingSkips = nil
			clear(skipped)
		}
	}
	providers := sel.FailoverTargets()
	instanceGroups := make(map[configured.Upstream]session.InstanceAllocationGroup)
	for _, group := range sel.InstanceAllocationGroups() {
		for _, target := range group.Targets {
			instanceGroups[target] = group
		}
	}
	if len(instanceGroups) == 0 {
		providers = orderActiveUpstreams(d.runtime.Capacity(), sel, providers)
	}
	_, instance := sel.RequestBudget()
	localBeginError := func(err error) error {
		// Diagnostics collected before this local terminal still belong to the
		// request row: an all-filtered request keeps a queryable skip trace with
		// zero attempts and no send.
		if e := flushSkips(); e != nil && !errors.Is(e, store.ErrSkipLimit) {
			if root.Err() != nil {
				_, code, status := classifyRoundTrip(root, root.Err())
				return local(status, code)
			}
			d.queue.MarkTelemetryDegraded()
			return local(503, "store_unavailable")
		}
		status, code := classifyBeginError(err)
		if instance && code == gateway.CodeInvalidRequest {
			return localErrorMessage(status, code, err)
		}
		if refusal := thinkingRefusalOf(err); refusal != nil {
			// Safe metadata only: the exact target and the control field.
			return localErrorMessage(status, code, err)
		}
		return local(status, code)
	}
	mismatched := map[configured.Upstream]bool{}
	// thinkingSkipped is memory-only: a typed pre-send refusal consumes no
	// attempt, health, capacity or durable skip row and never returns to a
	// later pass. thinkingFirstRefusal keeps the first refusal in frozen order
	// for an all-refused terminal.
	thinkingSkipped := map[configured.Upstream]bool{}
	var thinkingFirstRefusal *upstream.ThinkingUnsupportedError
	noteThinkingRefusal := func(target configured.Upstream, err error) bool {
		refusal := thinkingRefusalOf(err)
		if refusal == nil {
			return false
		}
		thinkingSkipped[target] = true
		if thinkingFirstRefusal == nil {
			thinkingFirstRefusal = refusal
		}
		return true
	}
	allThinkingSkipped := func() bool {
		targets := sel.FailoverTargets()
		if len(targets) == 0 {
			return false
		}
		for _, target := range targets {
			if !thinkingSkipped[target] {
				return false
			}
		}
		return true
	}
	firstUnskipped := func() (configured.Upstream, bool) {
		for _, target := range sel.FailoverTargets() {
			if !thinkingSkipped[target] {
				return target, true
			}
		}
		return configured.Upstream{}, false
	}
	bypassHealth := false
	hasAllocation := false
	if v := d.runtime.Load(); v != nil && v.Graph() != nil {
		// This is static legacy reachability, not the active tree branch: a
		// legacy allocation group on an unselected schedule branch keeps the
		// existing cursor/short-429 boundaries. Instance allocation groups are
		// the ordinary frozen instance plan.
		hasAllocation = v.Graph().EndpointHasLegacyAllocation(sel.Route.EndpointID)
	}
	if sel.ManagedFixed() && hasAllocation && !instance {
		// A managed fixed target never enters a legacy allocation tree. This is
		// a zero-send local terminal, not a reason to fall back to ordinary
		// routing or to trim the tree. An instance allocation group is part of
		// the ordinary frozen instance plan, so its fixed target stays fixed
		// and is never re-selected.
		return local(http.StatusServiceUnavailable, managedAllocationUnsupported)
	}
	var allocationProvision *allocationSendGrant
	if len(initial) > 0 {
		allocationProvision = initial[0]
	}
	cursorDriven := sel.ActualScope() == "allocation" || allocationProvision != nil
	cursorStepKey, cursorStepCause := "", ""
	var prefixSkip *allocationPrefixSkip
	var prefixCapacityRetry *time.Time
	cursorTargets := 0
	currentAllocationKey := ""
	allocationGrants := map[string]*allocationSendGrant{}
	var allocationRetryPermit *session.AllocationRetryPermit
	allocationRetryProvider := ""
	var allocationRetryRoute configured.Route
	var allocationRetryKey string
	var allocationRetryOrder uint64
	var allocation429Budget retry429Budget
	var allocationDeadline time.Time
	// short429Evidence holds at most one durable short 429 per exact target
	// until the frozen plan is exhausted; short429Permit is the one resumed
	// same-target send this request may make.
	short429Evidence := map[configured.Upstream]short429Candidate{}
	var short429Permit *session.Short429RetryPermit
	var short429Target configured.Upstream
	var short429Budget retry429Budget
	short429Tried := false
	var cleanupAttempt func()
	defer func() {
		if cleanupAttempt != nil {
			cleanupAttempt()
		}
	}()
	granted := map[configured.Upstream]*capacity.Ticket{}
	resolvedCapacity := map[configured.Upstream]capacity.Want{}
	// The grant sets are refunded on every early return, including panics. A
	// provision is in allocationGrants until BeginAttempt takes it; after that
	// the same local ticket is owned by the original send path.
	defer func() {
		for provider, ticket := range granted {
			finishCapacity(ticket, capacity.Finish{})
			delete(granted, provider)
		}
		for provider, grant := range allocationGrants {
			grant.releaseUnsent()
			delete(allocationGrants, provider)
		}
	}()
	selectedGroups := map[string]bool{}
	groupBlocked := map[configured.Upstream]error{}
	groupRejected := map[configured.Upstream]bool{}
	var waitWinner configured.Upstream
	fullThisPass := []configured.Upstream{}
	var rateEarliest *time.Time
	var deadline time.Time
	var ordinaryDeadline time.Time
	shrinkApplied := false
	var shrinkWatch capacity.ShrinkWatch
	// The shrink affinity is frozen at admission from the last successful
	// actual target. It is consulted only where the existing scan reaches that
	// exact target and blocks on a real provider-concurrency reduction, so it
	// never promotes a candidate or changes the frozen order.
	cacheProvider, cacheModel, cacheExpiresAt, cacheTarget := sel.ShrinkCacheTarget()
	cacheUpstream := configured.Upstream{Provider: cacheProvider, Model: cacheModel}
	stickyCacheOnly := false
	errStickyEnded := errors.New("cache-affine capacity phase ended")
	finalPass := false
	index := 0
	if allocationProvision != nil {
		providers = []configured.Upstream{sel.TargetForProvider(allocationProvision.provider)}
		allocationGrants[allocationProvision.provider] = allocationProvision
		currentAllocationKey = allocationProvision.nodeKey
		if currentAllocationKey == "" {
			if path := sel.AllocationPath(); path != nil {
				if v := d.runtime.Load(); v != nil && v.Graph() != nil {
					currentAllocationKey, _ = allocationSourceNodeKey(v.Graph(), sel.Route.EndpointID, sel.StartedAt, path.Source)
				}
			}
		}
	}
	startPass := func() {
		clear(groupBlocked)
		clear(groupRejected)
		fullThisPass = fullThisPass[:0]
		rateEarliest = nil
		earliest = time.Time{}
		busySeen = false
		shrinkWatch = capacity.ShrinkWatch{}
	}
	startPass()
	cacheAffine := func(target configured.Upstream) bool {
		return cacheTarget && target == cacheUpstream
	}
	cacheLive := func() bool {
		return cacheTarget && d.now().Before(cacheExpiresAt)
	}
	// stopSticky ends the cache-only phase. If the pass already skipped
	// candidates before the cache target, it rewinds once to the frozen head so
	// a now-eligible candidate is not stranded. An old sticky grant must not
	// privilege the cache target on the new pass.
	stopSticky := func() {
		if !stickyCacheOnly {
			return
		}
		stickyCacheOnly = false
		if ticket, ok := granted[cacheUpstream]; ok {
			finishCapacity(ticket, capacity.Finish{})
			delete(granted, cacheUpstream)
		}
		index = 0
		startPass()
	}
	canWait := func() bool {
		return !finalPass && (deadline.IsZero() || d.now().Before(deadline))
	}
	enterFinalPass := func() bool {
		if finalPass {
			return false
		}
		finalPass = true
		index = 0
		startPass()
		return true
	}
	// A cache-affine candidate skipped for health or eligibility is no longer
	// pure provider overload, so the cache-only phase ends and the frozen order
	// resumes.
	endStickyFor := func(target configured.Upstream) {
		if stickyCacheOnly && cacheAffine(target) {
			stopSticky()
		}
	}
	startWaitBudget := func() {
		if deadline.IsZero() {
			deadline = d.now().Add(d.waitBudget())
		}
	}
	applyShrink := func(excess int) {
		startWaitBudget()
		ordinaryDeadline = deadline
		steps := min(excess, int((capacityShrinkMax-capacityWaitBudget)/capacityShrinkStep))
		total := capacityWaitBudget + time.Duration(steps)*capacityShrinkStep
		deadline = deadline.Add(max(0, total-d.waitBudget()))
		shrinkApplied, stickyCacheOnly = true, true
		for target, ticket := range granted {
			if target != cacheUpstream {
				finishCapacity(ticket, capacity.Finish{})
				delete(granted, target)
			}
		}
		index = 0
		startPass()
	}
	await := func(wants []configured.Upstream) (configured.Upstream, *capacity.Ticket, waitDisposition, error) {
		startWaitBudget()
		until := deadline
		if stickyCacheOnly && cacheExpiresAt.Before(until) {
			until = cacheExpiresAt
		}
		if len(instanceGroups) > 0 && !stickyCacheOnly && !bypassHealth {
			tree := instanceCapacityWaitTree(wants, resolvedCapacity, instanceGroups, selectedGroups)
			return d.awaitCapacityGrant(root, func(ctx context.Context) (configured.Upstream, *capacity.Ticket, error) {
				pick, ticket, err := d.runtime.Capacity().WaitSelect(ctx, capacity.SelectWaitSpec{Holder: sel.CapacityHolder(), Root: tree, Shrink: shrinkWatch}, until)
				return configured.Upstream{Provider: pick.Want.Provider, Model: pick.Want.Model}, ticket, err
			})
		}
		return d.awaitCapacity(root, sel, wants, until, shrinkWatch, resolvedCapacity)
	}
	canSend := func() bool {
		return ordinal < store.MaxAttempts && sendReservations < sel.AttemptLimit() &&
			(!(hasAllocation || cursorDriven || sel.AllocationFacts() != nil) || ordinal < sel.AttemptLimit())
	}
	// nextCandidate reports a remaining frozen send path after the current
	// index. For allocation-scoped requests the answer must come from the real
	// frozen cursor: a single-member allocation with no unsent sibling has no
	// next candidate even though hasAllocation is true. The read-only check
	// never advances the cursor or mutates attempted state.
	nextCandidate := func() bool {
		if index < len(providers) {
			return true
		}
		if cursorDriven || hasAllocation || sel.AllocationFacts() != nil {
			return sel.HasNextAllocation()
		}
		return false
	}
	// advanceAfterProvisionalFailure moves a provisional failure through the
	// same frozen allocation cursor as an HTTP rejection. A flat route keeps its
	// existing index order.
	advanceAfterProvisionalFailure := func(provider string) error {
		if cursorDriven {
			cursorStepKey, cursorStepCause = currentAllocationKey, "http_rejection"
			providers = nil
			index = 0
			return nil
		}
		if !hasAllocation {
			return nil
		}
		v := d.runtime.Load()
		if v == nil || v.Graph() == nil {
			return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}
		}
		frozenKey, ok := allocationPlanNodeKey(v.Graph(), sel.Route.EndpointID, sel.StartedAt, provider)
		if !ok {
			frozenKey = sel.AllocationOutsidePinKey(provider)
			if frozenKey == "" {
				return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}
			}
		}
		cursorDriven, cursorStepKey, cursorStepCause = true, frozenKey, "http_rejection"
		providers = nil
		index = 0
		return nil
	}
	quotaRefusalFence := func() error {
		if root.Err() != nil {
			_, code, status := classifyRoundTrip(root, root.Err())
			return local(status, code)
		}
		if !gate.CanSwitch() {
			return local(503, "config_changed")
		}
		if d.isDraining() {
			return local(503, "router_draining")
		}
		if !d.router.AttemptAllowed(sel) || !d.router.AttemptTargetAllowed(sel, lastRoute.ProviderID, lastRoute.ModelID) {
			return local(503, "config_changed")
		}
		return nil
	}
	waitEnded := func(err error) error {
		if errors.Is(err, errCapacityDraining) {
			return local(503, "router_draining")
		}
		cause := root.Err()
		if cause == nil {
			cause = err
		}
		_, code, status := classifyRoundTrip(root, cause)
		return local(status, code)
	}
	// tryShort429Retry resumes one exact frozen target whose earlier real 429
	// carried a reliable short hint, but only after every frozen candidate has
	// been examined and only inside the route's own send budget. It waits
	// outside every lock, rechecks the ordinary send fences, and leaves the
	// prior real terminal untouched whenever the resend cannot be dispatched.
	tryShort429Retry := func() (bool, error) {
		if unlimited || short429Tried || cursorDriven || hasAllocation || sel.AllocationFacts() != nil ||
			sel.ActualScope() == "allocation" || ordinal >= sel.AttemptLimit() || !canSend() || carryRequest.Replaying() {
			return false, nil
		}
		target, candidate, ok := earliestShort429Candidate(sel.FailoverTargets(), short429Evidence)
		if !ok {
			return false, nil
		}
		short429Tried = true
		// A wait that cannot fit this request's remaining time or its own 429
		// allowance is not scheduled at all: the prior real terminal still
		// stands. Use the fixed ready time, not a delay captured before I/O.
		now := d.now()
		if candidate.readyAt.Sub(now) > short429Budget.remaining() {
			return false, nil
		}
		if deadline, ok := root.Deadline(); ok && (!candidate.readyAt.Before(deadline) || !now.Before(deadline)) {
			return false, nil
		}
		permit, perr := d.router.PrepareShort429Retry(root, sel, session.Short429RetryEvidence{
			Attempt: candidate.attempt, Provider: target.Provider, Model: target.Model, Outcome: candidate.outcome,
			Failure: candidate.failure, Complete: true, Uncommitted: true, RateLimitSignal: true,
		})
		if perr != nil {
			// A cancellation or a drain that landed during the store read is a
			// safety exit, not a retry-shape rejection.
			if root.Err() != nil {
				_, code, status := classifyRoundTrip(root, root.Err())
				return false, local(status, code)
			}
			if d.isDraining() {
				return false, local(503, "router_draining")
			}
			if allocationRetryAuthorityLost(perr) {
				return false, local(http.StatusServiceUnavailable, "config_changed")
			}
			// Not a provably retryable 429, a spent budget, a consumed permit
			// or an unreadable store keep the prior real terminal. A read
			// failure is still visible as degraded telemetry.
			var se *session.Error
			if errors.As(perr, &se) && se.Code == "store_unavailable" {
				d.queue.MarkTelemetryDegraded()
			}
			return false, nil
		}
		// The durable read can use part or all of the planned wait. Compute
		// only the remaining delay and recheck the root deadline at the timer.
		end, hasDeadline := root.Deadline()
		now = d.now()
		delay := max(0, candidate.readyAt.Sub(now))
		if hasDeadline && !now.Add(delay).Before(end) {
			if root.Err() != nil {
				return false, waitEnded(root.Err())
			}
			if d.isDraining() {
				return false, local(503, "router_draining")
			}
			if !gate.CanSwitch() || !d.router.AttemptAllowed(sel) || !d.router.AttemptTargetAllowed(sel, target.Provider, target.Model) {
				return false, local(503, "config_changed")
			}
			return false, nil
		}
		if waitErr := d.waitAllocation429(root, sel, delay, &short429Budget); waitErr != nil {
			if errors.Is(waitErr, errAllocation429Budget) {
				return false, nil
			}
			if root.Err() != nil || errors.Is(waitErr, errCapacityDraining) {
				return false, waitEnded(waitErr)
			}
			status, code := classifyBeginError(waitErr)
			return false, local(status, code)
		}
		if root.Err() != nil {
			_, code, status := classifyRoundTrip(root, root.Err())
			return false, local(status, code)
		}
		if !gate.CanSwitch() {
			return false, local(503, "config_changed")
		}
		if d.isDraining() {
			return false, local(503, "router_draining")
		}
		if !d.router.AttemptAllowed(sel) || !d.router.AttemptTargetAllowed(sel, target.Provider, target.Model) {
			return false, local(503, "config_changed")
		}
		short429Permit, short429Target = permit, target
		providers = []configured.Upstream{target}
		index = 0
		startPass()
		return true, nil
	}
	for {
		if gate.Terminal() {
			return local(http.StatusOK, gateway.CodeDownstreamWriteFailed)
		}
		if stickyCacheOnly && !cacheLive() {
			stopSticky()
		}
		if waitWinner.Provider == "" && index >= len(providers) {
			if instance && len(mismatched) > 0 && last == nil && len(fullThisPass) == 0 {
				return localBeginError(errCandidateMismatch)
			}
			if cursorDriven || prefixSkip != nil {
				if allocationDeadline.IsZero() {
					allocationDeadline = sel.StartedAt.Add(d.waitBudget())
				}
				var step allocationCursorStep
				if prefixSkip != nil {
					skip := *prefixSkip
					prefixSkip = nil
					step = d.advanceAllocationPrefix(root, sel, sel.Route.EndpointID, sel.SessionHMAC, allocationDeadline, ordinal+1, skip)
				} else {
					step = d.advanceAllocationCursor(root, sel, sel.Route.EndpointID, sel.SessionHMAC, allocationDeadline, ordinal+1, cursorStepKey, cursorStepCause)
				}
				switch {
				case step.target != nil:
					providers = []configured.Upstream{sel.TargetForProvider(step.target.provider)}
					index = 0
					currentAllocationKey = step.target.key
					cursorDriven = true
					cursorStepKey, cursorStepCause = "", ""
					cursorTargets++
					if step.target.grant != nil {
						allocationGrants[step.target.provider] = step.target.grant
					} else if step.target.capacityReady {
						granted[sel.TargetForProvider(step.target.provider)] = step.target.capacity
					}
					continue
				case step.capacityFull != nil:
					retryAt := earliestTime(step.capacityFull.RetryAt, prefixCapacityRetry)
					if last != nil {
						if e := flushSkips(); e != nil && !errors.Is(e, store.ErrSkipLimit) {
							d.queue.MarkTelemetryDegraded()
							return local(503, "store_unavailable")
						}
						return finishLastReal()
					}
					retryAfter = capacityRetryAfter(retryAt, d.now())
					return finish(gateway.RelayResult{CommitState: gate.State(), TerminalState: gateway.TerminalFailed, DownstreamStatus: http.StatusTooManyRequests, ErrorCode: "provider_capacity_full"}, nil, "all_cooling", true, retryAfter)
				case step.healthOnly:
					if last != nil {
						if e := flushSkips(); e != nil && !errors.Is(e, store.ErrSkipLimit) {
							d.queue.MarkTelemetryDegraded()
							return local(503, "store_unavailable")
						}
						return finishLastReal()
					}
					if thinkingFirstRefusal != nil && allThinkingSkipped() {
						return localErrorMessage(http.StatusBadRequest, upstream.CodeThinkingUnsupported, thinkingFirstRefusal)
					}
					if allocationProvision != nil && cursorTargets == 0 && ordinal == 0 &&
						sel.AttemptLimit() == 1 && !bypassHealth &&
						allocationProvision.provider == sel.Route.ProviderID && !sel.AttemptStarted(allocationProvision.provider) {
						// The original N=1 first-send exception is not widened:
						// only the untouched frozen start point may send once
						// after every health candidate skipped. Capacity is
						// still required, and this cannot resend a real target.
						bypassHealth = true
						resetLegacySkips()
						providers = []configured.Upstream{sel.TargetForProvider(allocationProvision.provider)}
						index = 0
						startPass()
						continue
					}
					retryAfter = "30"
					return finish(gateway.RelayResult{CommitState: gate.State(), TerminalState: gateway.TerminalFailed, DownstreamStatus: http.StatusServiceUnavailable, ErrorCode: "failover_all_cooling"}, nil, "all_cooling", true, retryAfter)
				case step.err != nil:
					if root.Err() != nil {
						_, code, status := classifyRoundTrip(root, root.Err())
						return local(status, code)
					}
					if errors.Is(step.err, errCapacityDraining) || d.isDraining() {
						return local(503, "router_draining")
					}
					code := allocationCode(step.err)
					status, terminal, _ := allocationFailureTerminal(code, step.err)
					var validation *gateway.Error
					var thinking *upstream.ThinkingUnsupportedError
					if errors.As(step.err, &validation) || errors.As(step.err, &thinking) {
						return localErrorMessage(status, terminal, step.err)
					}
					return local(status, terminal)
				}
				if last != nil {
					if e := flushSkips(); e != nil && !errors.Is(e, store.ErrSkipLimit) {
						if root.Err() != nil {
							_, code, status := classifyRoundTrip(root, root.Err())
							return local(status, code)
						}
						d.queue.MarkTelemetryDegraded()
						return local(503, "store_unavailable")
					}
					if root.Err() != nil {
						_, code, status := classifyRoundTrip(root, root.Err())
						return local(status, code)
					}
					return finishLastReal()
				}
				if root.Err() != nil {
					_, code, status := classifyRoundTrip(root, root.Err())
					return local(status, code)
				}
				if !gate.CanSwitch() {
					return local(503, "config_changed")
				}
				if d.isDraining() {
					return local(503, "router_draining")
				}
				if thinkingFirstRefusal != nil && allThinkingSkipped() {
					// Every frozen candidate refused the request locally and no
					// real send happened. Report the first refusal's safe target
					// and field instead of a cooling terminal.
					return localErrorMessage(http.StatusBadRequest, upstream.CodeThinkingUnsupported, thinkingFirstRefusal)
				}
				retryAfter = "30"
				return finish(gateway.RelayResult{CommitState: gate.State(), TerminalState: gateway.TerminalFailed, DownstreamStatus: http.StatusServiceUnavailable, ErrorCode: "failover_all_cooling"}, nil, "all_cooling", true, retryAfter)
			}
			bypassTarget, hasBypassTarget := firstUnskipped()
			if last == nil && !stickyCacheOnly && sel.AttemptLimit() == 1 && !sel.ManagedFixed() && !bypassHealth && hasBypassTarget && !slices.Contains(fullThisPass, bypassTarget) {
				// N=1 may bypass health on the first frozen target that did not
				// refuse thinking, but never bypass capacity or cache stickiness.
				bypassHealth = true
				resetLegacySkips()
				providers = []configured.Upstream{bypassTarget}
				index = 0
				startPass()
				continue
			}
			if root.Err() != nil {
				_, code, status := classifyRoundTrip(root, root.Err())
				return local(status, code)
			}
			if !gate.CanSwitch() {
				return local(503, "config_changed")
			}
			if d.isDraining() {
				return local(503, "router_draining")
			}
			if !d.router.AttemptAllowed(sel) {
				return local(503, "config_changed")
			}
			// The shared deadline entered its final recheck: restart once from
			// the frozen candidate head and never wait again.
			if !finalPass && !deadline.IsZero() && !d.now().Before(deadline) {
				enterFinalPass()
				continue
			}
			if canSend() && len(fullThisPass) > 0 && canWait() {
				provider, ticket, disposition, waitErr := await(fullThisPass)
				switch disposition {
				case waitGranted:
					granted[provider] = ticket
					index = 0
					startPass()
					if len(instanceGroups) > 0 && !stickyCacheOnly && !bypassHealth {
						waitWinner = provider
					}
					continue
				case waitRestart:
					var shrink *capacity.ShrinkObserved
					if errors.As(waitErr, &shrink) {
						applyShrink(shrink.Excess)
						continue
					}
					index = 0
					startPass()
					continue
				case waitExpired:
					if stickyCacheOnly && !cacheLive() {
						stopSticky()
						continue
					}
					if enterFinalPass() {
						continue
					}
					index = len(providers)
					continue
				default:
					return waitEnded(waitErr)
				}
			}
			if lastRealProvider != "" {
				// The last real terminal wins over later cooling/capacity skips,
				// but the skips that actually happened are still bounded audit
				// facts. A cancellation that makes their write fail keeps its
				// own priority and is not a store outage.
				if e := flushSkips(); e != nil && !errors.Is(e, store.ErrSkipLimit) {
					if root.Err() != nil {
						_, code, status := classifyRoundTrip(root, root.Err())
						return local(status, code)
					}
					d.queue.MarkTelemetryDegraded()
					return local(503, "store_unavailable")
				}
				if root.Err() != nil {
					_, code, status := classifyRoundTrip(root, root.Err())
					return local(status, code)
				}
				if frozenQuotaErr != nil {
					if e := quotaRefusalFence(); e != nil {
						return e
					}
				}
				if lastWasClientRejection {
					// The frozen candidates are exhausted on a real 400/422.
					// That last request rejection wins over any earlier deferred
					// short 429; the existing short-429 lifecycle elsewhere
					// keeps its own behavior.
					return finishLastReal()
				}
				if handled, e := tryShort429Retry(); e != nil {
					return e
				} else if handled {
					continue
				}
				return finishLastReal()
			}
			if thinkingFirstRefusal != nil && allThinkingSkipped() {
				// No candidate sent and every frozen target refused the exact
				// thinking intent. Report the first refusal's safe target and
				// field instead of an unrelated cooling/capacity terminal.
				if e := flushSkips(); e != nil && !errors.Is(e, store.ErrSkipLimit) {
					if root.Err() != nil {
						_, code, status := classifyRoundTrip(root, root.Err())
						return local(status, code)
					}
					d.queue.MarkTelemetryDegraded()
					return local(503, "store_unavailable")
				}
				return localErrorMessage(http.StatusBadRequest, upstream.CodeThinkingUnsupported, thinkingFirstRefusal)
			}
			if e := flushSkips(); e != nil && !errors.Is(e, store.ErrSkipLimit) {
				if root.Err() != nil {
					_, code, status := classifyRoundTrip(root, root.Err())
					return local(status, code)
				}
				d.queue.MarkTelemetryDegraded()
				return local(503, "store_unavailable")
			}
			if root.Err() != nil {
				_, code, status := classifyRoundTrip(root, root.Err())
				return local(status, code)
			}
			if stickyCacheOnly && !cacheLive() {
				stopSticky()
				continue
			}
			if frozenQuotaErr != nil {
				// A candidate was selected before its account freeze was learned
				// at the final pre-send gate, and that provably unsent row was
				// stepped over so a later frozen candidate could be considered.
				// No candidate sent, so the original account-wide quota terminal
				// and its Retry-After stay the honest answer instead of being
				// masked by a later cooling or capacity skip.
				if e := quotaRefusalFence(); e != nil {
					return e
				}
				return localMessageWithRetry(frozenQuotaErr.Status, frozenQuotaErr.Code, frozenQuotaErr.Message, "", localRetryAfter(frozenQuotaErr))
			}
			if len(fullThisPass) > 0 {
				// Only this final pass's full set drives the local 429. A stale
				// pre-wait rate instant or a previously written skip row is not
				// reused.
				retryAfter = capacityRetryAfter(rateEarliest, d.now())
				return finish(gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: http.StatusTooManyRequests, ErrorCode: "provider_capacity_full"}, nil, "all_cooling", true, retryAfter)
			}
			// Every frozen candidate was cooling or had another recovery owner.
			// N=1 has already taken the single-send bypass above; N>=2 is a
			// zero-dispatch all-cooling terminal.
			wait := int64(30)
			if busySeen {
				wait = 1
			} else if !earliest.IsZero() {
				now := d.now()
				wait = int64(earliest.Sub(now).Seconds())
				if now.Add(time.Duration(wait) * time.Second).Before(earliest) {
					wait++
				}
			}
			wait = max(int64(1), min(int64(300), wait))
			retryAfter = strconv.FormatInt(wait, 10)
			return finish(gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: 503, ErrorCode: "failover_all_cooling"}, nil, "all_cooling", true, retryAfter)
		}
		target := waitWinner
		fromWait := target.Provider != ""
		if fromWait {
			waitWinner = configured.Upstream{}
		} else {
			target = providers[index]
			index++
		}
		provider := target.Provider
		// A qualifying shrink keeps the trusted cache-affine target alone while
		// that cache is still live and no real send has happened. Any other
		// candidate is deferred so a free alternate cannot silently drop the
		// cache affinity just to avoid a capacity 429.
		if stickyCacheOnly && !cacheAffine(target) {
			continue
		}
		if mismatched[target] || thinkingSkipped[target] || groupRejected[target] {
			endStickyFor(target)
			continue
		}
		retryingAllocation := allocationRetryPermit != nil && provider == allocationRetryProvider
		retryingShort429 := short429Permit != nil && target == short429Target
		retrying := retryingAllocation || retryingShort429
		if cursorDriven && sel.AttemptStarted(provider) && !retrying {
			cursorStepKey, cursorStepCause = currentAllocationKey, "http_rejection"
			providers = nil
			index = 0
			continue
		}
		if root.Err() != nil {
			_, code, status := classifyRoundTrip(root, root.Err())
			return local(status, code)
		}
		if !gate.CanSwitch() {
			return local(503, "config_changed")
		}
		// Draining is an unconditional pre-send safety gate. A missing cell is
		// a config fence at any point.
		if !d.router.AttemptAllowed(sel) {
			return local(503, "config_changed")
		}
		if d.isDraining() {
			return local(503, "router_draining")
		}
		if sel.TargetStarted(target) && !retrying {
			continue
		}
		// Publish the current generation before BeginAttempt captures the
		// credential observation order; a later candidate guard must not make a
		// normal current-config read stale merely because sync ran after capture.
		d.syncHealthConfig()
		// The bounded health/capacity scan still stops at sixteen ordinary
		// skips. An already skipped or granted candidate adds no new skip.
		if !unlimited && !bypassHealth && !skipped[skipKey(provider, "")] {
			if _, ok := granted[target]; !ok && ordinarySkipCount() >= store.MaxFailoverSkips {
				index = len(providers)
				continue
			}
		}
		group := instanceGroups[target]
		groupGrant := fromWait
		if group.Key != "" && !selectedGroups[group.Key] && !bypassHealth && !stickyCacheOnly && !retrying && !fromWait && groupBlocked[target] == nil && d.runtime.Capacity() != nil {
			var members []configured.Upstream
			for _, member := range providers[index-1:] {
				if instanceGroups[member].Key != group.Key {
					break
				}
				if !mismatched[member] && !thinkingSkipped[member] && !groupRejected[member] && !sel.TargetStarted(member) {
					members = append(members, member)
				}
			}
			chosen, ticket, err := d.tryInstanceAllocationGroup(root, sel, group, members, resolvedCapacity, groupBlocked)
			if root.Err() != nil {
				finishCapacity(ticket, capacity.Finish{})
				_, code, status := classifyRoundTrip(root, root.Err())
				return local(status, code)
			}
			if err != nil {
				return localBeginError(err)
			}
			if chosen.Provider != "" {
				// Resume the original group order after this exact grant. If the
				// send guard rejects it, the group can select a different leaf.
				index--
				target, provider = chosen, chosen.Provider
				granted[target] = ticket
				groupGrant = true
				for _, member := range members {
					delete(groupBlocked, member)
				}
			}
		}
		var ticket *health.Ticket
		var capTicket *capacity.Ticket
		var lease *session.AttemptLease
		var key string
		var e error
		// quotaProbe is this attempt's single recovery probe, resolved on its
		// own terminal. Nil means no probe was claimed.
		var quotaProbe *quotaFreezeProbe
		// prepareErr is the exact *Error returned by an instance preparation
		// callback. Begin* may replace e with its own guard failure, so only an
		// identical pointer proves this candidate's preparation refused.
		var prepareErr error
		var prepared upstream.PreparedRequest
		var restorer *privacy.Restorer
		// nativeValidated proves, for this attempt only, that the built-in
		// instance preparation already validated the exact final body for this
		// protocol, stream mode and root hard cap, and nothing has rewritten it
		// since. Injected preparers, resumed retries and every other path leave
		// it false and keep the full final check.
		var nativeValidated bool
		var nativeValidatedProtocol protocol.ID
		var nativeValidatedStream bool
		var nativeValidatedLimit int64
		if retryingShort429 {
			// The one resumed send. It takes a fresh health reservation and
			// capacity slot exactly like an ordinary candidate; only the
			// exhausted plan's per-target deduplication is bypassed. Instance
			// requests keep their ordinary preparation and durability.
			permit := short429Permit
			short429Permit, short429Target = nil, configured.Upstream{}
			var prepare func(configured.Route, json.RawMessage, bool, string) error
			if instance {
				prepare = func(route configured.Route, body json.RawMessage, stream bool, key string) error {
					var elapsed time.Duration
					prepared, restorer, elapsed, e = d.prepareInstanceCandidate(root, sel, route, body, stream, key)
					privacyPreparation += elapsed
					prepareErr = e
					return e
				}
			}
			guards := []func(configured.Route, string, uint64) error{
				d.candidateGuard(sel, &ticket),
				d.capacityGuard(sel, granted, &capTicket, resolvedCapacity, capacity.ShrinkWatch{}),
				func(route configured.Route, key string, _ uint64) error {
					if cooling := d.quotaFreezeCandidateGate(route, key); cooling != nil {
						return cooling
					}
					return nil
				},
			}
			lease, key, e = d.router.BeginShort429Retry(root, sel, permit, prepare, guards...)
			if e != nil {
				abandonHealth(ticket)
				finishCapacity(capTicket, capacity.Finish{})
				ticket, capTicket = nil, nil
				if prepareErr != nil && e == prepareErr {
					d.captureZeroAttemptPrivacy(sel, e)
				}
				if root.Err() != nil {
					_, code, status := classifyRoundTrip(root, root.Err())
					return local(status, code)
				}
				if !gate.CanSwitch() {
					return local(503, "config_changed")
				}
				if d.isDraining() {
					return local(503, "router_draining")
				}
				if !d.router.AttemptAllowed(sel) {
					return local(503, "config_changed")
				}
				var cooling *coolingCandidate
				var full *capacity.Full
				var se *session.Error
				switch {
				case errors.As(e, &cooling), errors.As(e, &full), session.Short429RetryRefused(e):
					// The retry was legal but could not be dispatched: cooling,
					// an expired capacity wait or a stale/consumed permit keep
					// the prior real upstream terminal.
					if e := flushSkips(); e != nil && !errors.Is(e, store.ErrSkipLimit) {
						d.queue.MarkTelemetryDegraded()
						return local(503, "store_unavailable")
					}
					return finishLastReal()
				case e == errHealthCapacity:
					return local(503, "internal_error")
				case allocationRetryAuthorityLost(e):
					return local(http.StatusServiceUnavailable, "config_changed")
				case errors.As(e, &se) && se.Code == "store_unavailable":
					d.queue.MarkTelemetryDegraded()
					return local(503, "store_unavailable")
				default:
					return localBeginError(e)
				}
			}
		} else if retrying {
			permit := allocationRetryPermit
			retryProvider := allocationRetryProvider
			retryRoute, retryKey, retryOrder := allocationRetryRoute, allocationRetryKey, allocationRetryOrder
			allocationRetryPermit, allocationRetryProvider = nil, ""
			allocationRetryRoute, allocationRetryKey, allocationRetryOrder = configured.Route{}, "", 0
			if !d.allocationPathEpochsCurrent(sel) {
				return local(http.StatusServiceUnavailable, "config_changed")
			}
			// A wake-up's health gate belongs before the retry capacity wait:
			// a busy/cooling owner must use the existing frozen health-skip
			// advance instead of blocking on an unrelated full target. This is
			// read-only; BeginAllocationRetry still reserves a fresh owner
			// after capacity and rechecks the same scope.
			healthGate, gateOK := d.allocationRetryHealthGate(retryRoute, retryKey, retryOrder)
			if !gateOK {
				return local(http.StatusServiceUnavailable, "config_changed")
			}
			switch healthGate.State {
			case health.GateAllowed:
			case health.GateCooling, health.GateBusy:
				addPendingSkip(retryProvider, coolingSkipReason, healthGate.RetryAt)
				cursorStepKey, cursorStepCause = currentAllocationKey, "health_skip"
				providers = nil
				index = 0
				continue
			default:
				return local(http.StatusServiceUnavailable, "config_changed")
			}
			capTicket, e = d.acquireAllocationRetryCapacity(root, sel, retryProvider, ordinal+1)
			if e == nil {
				guards := []func(configured.Route, string, uint64) error{
					d.candidateGuard(sel, &ticket),
					func(route configured.Route, key string, _ uint64) error {
						end := sel.StartedAt.Add(d.waitBudget())
						return d.capacitySnapshot(root, sel, route, key, route.BaseURL, &capTicket, &end, ordinal+1, false)
					},
					func(route configured.Route, key string, _ uint64) error {
						if cooling := d.quotaFreezeCandidateGate(route, key); cooling != nil {
							return cooling
						}
						return nil
					},
				}
				lease, key, e = d.router.BeginAllocationRetry(root, sel, permit, guards...)
			}
			if e != nil {
				abandonHealth(ticket)
				finishCapacity(capTicket, capacity.Finish{})
				ticket, capTicket = nil, nil
				if root.Err() != nil {
					_, code, status := classifyRoundTrip(root, root.Err())
					return local(status, code)
				}
				if !gate.CanSwitch() {
					return local(503, "config_changed")
				}
				if d.isDraining() {
					return local(503, "router_draining")
				}
				if !d.router.AttemptAllowed(sel) {
					return local(503, "config_changed")
				}
				var cooling *coolingCandidate
				if errors.As(e, &cooling) {
					addPendingSkip(retryProvider, coolingSkipReason, cooling.until)
					cursorStepKey, cursorStepCause = currentAllocationKey, "health_skip"
					providers = nil
					index = 0
					continue
				}
				var full *capacity.Full
				if errors.As(e, &full) {
					// The target-only capacity wait expired. A bound target is
					// not migrated, so keep the last real upstream failure.
					if e := flushSkips(); e != nil && !errors.Is(e, store.ErrSkipLimit) {
						d.queue.MarkTelemetryDegraded()
						return local(503, "store_unavailable")
					}
					return finishLastReal()
				}
				if e == errHealthCapacity {
					return local(503, "internal_error")
				}
				if allocationRetryAuthorityLost(e) {
					return local(http.StatusServiceUnavailable, "config_changed")
				}
				if thinkingRefusalOf(e) != nil {
					// A bound allocation retry is a fixed target: it never
					// re-ranks. The typed refusal is this request's terminal with
					// its safe target/field message and no fake attempt row.
					return localBeginError(e)
				}
				var se *session.Error
				if errors.As(e, &se) && se.Code == "store_unavailable" {
					d.queue.MarkTelemetryDegraded()
					return local(503, "store_unavailable")
				}
				return localBeginError(e)
			}
		} else {
			var allocationGrant *allocationSendGrant
			if cursorDriven {
				allocationGrant = allocationGrants[provider]
				delete(allocationGrants, provider)
			}
			guards := make([]func(configured.Route, string, uint64) error, 0, 3)
			if allocationGrant != nil {
				if allocationGrant.bypassesHealth() {
					// The original N=1 exception: one send to the frozen start
					// point with passive health accounting only. Capacity is still
					// checked below, and a later target never exists for N=1.
					bypassHealth = true
				}
				// The tickets are taken from their single owner only after the
				// target is fixed. Any BeginAttempt failure below refunds the local
				// values; after a success they belong to this send.
				capTicket, ticket = allocationGrant.take()
				guards = append(guards, func(route configured.Route, key string, order uint64) error {
					err := allocationGrant.verify(d, route, key, order)
					if errors.Is(err, errCapacitySnapshotChanged) {
						abandonHealth(ticket)
						ticket = nil
						return d.candidateGuard(sel, &ticket)(route, key, order)
					}
					return err
				})
				guards = append(guards, func(route configured.Route, key string, _ uint64) error {
					end := sel.StartedAt.Add(d.waitBudget())
					return d.capacitySnapshot(root, sel, route, key, route.BaseURL, &capTicket, &end, ordinal+1, false)
				})
				if allocationGrant.needsHealthGate() {
					// A bound target's health was not reserved during admission:
					// its real gate belongs to the send path so cooling/busy can
					// advance the frozen cursor with the existing health_skip
					// cause instead of invalidating the bound selector.
					guards = append(guards, d.candidateGuard(sel, &ticket))
				}
				guards = append(guards, func(route configured.Route, key string, _ uint64) error {
					if cooling := d.quotaFreezeCandidateGate(route, key); cooling != nil {
						return cooling
					}
					return nil
				})
			} else {
				if !bypassHealth {
					guards = append(guards, d.candidateGuard(sel, &ticket))
				}
				if stickyCacheOnly {
					guards = append(guards, func(route configured.Route, key string, _ uint64) error {
						_, matches := sel.ShrinkAffinityMatch(route.ProviderID, route.ModelID, credentials.CredentialDigest(key))
						if !matches || !cacheLive() {
							return errStickyEnded
						}
						return nil
					})
				}
				if _, pregranted := granted[target]; cursorDriven && pregranted {
					guards = append(guards, func(route configured.Route, key string, _ uint64) error {
						capTicket = granted[target]
						delete(granted, target)
						end := sel.StartedAt.Add(d.waitBudget())
						return d.capacitySnapshot(root, sel, route, key, route.BaseURL, &capTicket, &end, ordinal+1, false)
					})
				} else {
					watch := shrinkWatch
					if cacheAffine(target) {
						watch = capacity.ShrinkWatch{}
					}
					guards = append(guards, d.capacityGuard(sel, granted, &capTicket, resolvedCapacity, watch))
				}
			}
			guards = append(guards, func(configured.Route, string, uint64) error {
				if stickyCacheOnly && !cacheLive() {
					return errStickyEnded
				}
				// The admitted candidate is not skipped; remove its buffered row
				// before the flush guard can write it. The provider-scoped row
				// (cooling/capacity) and any target-scoped image row for this
				// exact model are different keys, so both are removed.
				dropPendingSkip(&pendingSkips, provider, "")
				dropPendingSkip(&pendingSkips, provider, target.Model)
				delete(skipped, provider)
				delete(skipped, skipKey(provider, target.Model))
				return nil
			})
			// After health and capacity, persist skips collected for earlier
			// cooling/capacity candidates.
			guards = append(guards, func(configured.Route, string, uint64) error {
				if err := flushSkips(); err != nil {
					return err
				}
				if stickyCacheOnly && !cacheLive() {
					return errStickyEnded
				}
				return nil
			})
			// The account-wide quota gate is the last candidate filter: it needs
			// this candidate's resolved credential, and a blocked account uses
			// the existing cooling-skip accounting without a send.
			guards = append(guards, func(route configured.Route, key string, _ uint64) error {
				if cooling := d.quotaFreezeCandidateGate(route, key); cooling != nil {
					return cooling
				}
				return nil
			})
			var prepare func(configured.Route, json.RawMessage, bool, string) error
			if instance {
				prepare = func(route configured.Route, body json.RawMessage, stream bool, key string) error {
					var elapsed time.Duration
					prepared, restorer, elapsed, e = d.prepareInstanceCandidate(root, sel, route, body, stream, key)
					privacyPreparation += elapsed
					prepareErr = e
					// Only the built-in preparer can prove its own validated body
					// here. An injected preparer keeps the final independent check.
					if e == nil && d.prepare == nil {
						if id, ok := configured.ProtocolForAPI(route.API); ok && id == protocol.OpenAIChat {
							nativeValidated = true
							nativeValidatedProtocol = id
							nativeValidatedStream = stream
							nativeValidatedLimit = requestbudget.LimitsFrom(root).HardCapLimit()
						}
					}
					if e == nil && stickyCacheOnly && !cacheLive() {
						return errStickyEnded
					}
					return e
				}
			}
			if e = groupBlocked[target]; e == nil {
				lease, key, e = d.router.BeginTargetAttempt(root, sel, target, prepare, guards...)
			}
			if e != nil {
				if ticket != nil {
					abandonHealth(ticket)
				}
				if grantedTicket, ok := granted[target]; ok {
					finishCapacity(grantedTicket, capacity.Finish{})
					delete(granted, target)
				}
				finishCapacity(capTicket, capacity.Finish{})
				capTicket = nil
				if prepareErr != nil && e == prepareErr {
					d.captureZeroAttemptPrivacy(sel, e)
				}
				if root.Err() != nil {
					_, code, status := classifyRoundTrip(root, root.Err())
					return local(status, code)
				}
				if !d.router.AttemptAllowed(sel) || !d.router.AttemptTargetAllowed(sel, provider, target.Model) {
					return local(503, "config_changed")
				}
				if e == errStickyEnded {
					stopSticky()
					continue
				}
				var observed *capacity.ShrinkObserved
				if errors.As(e, &observed) {
					applyShrink(observed.Excess)
					continue
				}
				if errors.Is(e, errCandidateMismatch) {
					mismatched[target] = true
					endStickyFor(target)
					continue
				}
				if noteThinkingRefusal(target, e) {
					// A typed refusal is a local pre-send skip of this frozen
					// candidate only. It writes no attempt row, consumes no
					// health/capacity fact and never returns in a later pass.
					// A same-target resend (short 429 or bound allocation
					// wake-up) is fixed: report the typed refusal directly
					// instead of switching away from it.
					if retrying {
						return localBeginError(e)
					}
					endStickyFor(target)
					if cursorDriven {
						cursorStepKey, cursorStepCause = currentAllocationKey, "thinking_skip"
						providers = nil
						index = 0
					}
					continue
				}
				if errors.Is(e, store.ErrSkipLimit) {
					if cursorDriven {
						return finish(gateway.RelayResult{CommitState: gate.State(), TerminalState: gateway.TerminalFailed, DownstreamStatus: http.StatusServiceUnavailable, ErrorCode: "failover_all_cooling"}, nil, "all_cooling", true, "30")
					}
					index = len(providers)
					continue
				}
				var cooling *coolingCandidate
				if errors.As(e, &cooling) {
					if groupGrant {
						groupRejected[target] = true
					}
					endStickyFor(target)
					if cooling.until == nil {
						busySeen = true
					} else if earliest.IsZero() || cooling.until.Before(earliest) {
						earliest = *cooling.until
					}
					addPendingSkip(provider, coolingSkipReason, cooling.until)
					if key, ok := allocationPrefixKey(sel, provider, cursorDriven, currentAllocationKey); ok {
						// A real legacy health skip advances the frozen prefix
						// through the no-send Entry bridge, never the flat plan.
						prefixSkip = &allocationPrefixSkip{key: key, provider: provider, cause: "health_skip"}
						providers = nil
						index = 0
						continue
					}
					if cursorDriven {
						cursorStepKey, cursorStepCause = currentAllocationKey, "health_skip"
						providers = nil
						index = 0
					}
					continue
				}
				var full *capacity.Full
				if errors.As(e, &full) {
					if key, ok := allocationPrefixKey(sel, provider, cursorDriven, currentAllocationKey); ok {
						// A real legacy capacity skip advances the same no-send
						// prefix bridge. Allocation/bound capacity still waits or
						// terminates; capacity_skip never enters NextAllocation.
						addPendingSkip(provider, capacitySkipReason, full.RetryAt)
						prefixCapacityRetry = earliestTime(prefixCapacityRetry, full.RetryAt)
						prefixSkip = &allocationPrefixSkip{key: key, provider: provider, cause: "capacity_skip", retryAt: full.RetryAt}
						providers = nil
						index = 0
						continue
					}
					if cursorDriven {
						retryAfter = capacityRetryAfter(full.RetryAt, d.now())
						return finish(gateway.RelayResult{CommitState: gate.State(), TerminalState: gateway.TerminalFailed, DownstreamStatus: http.StatusTooManyRequests, ErrorCode: "provider_capacity_full"}, nil, "all_cooling", true, retryAfter)
					}
					// Looking at an exact cache target does not change ordinary
					// ordering: only an actual shrink adds an early wait. A true
					// hot target retains its existing early wait.
					if canWait() && !shrinkApplied && ordinal == 0 && !sel.ManagedFixed() && sel.TurnKind != "continuation" && cacheAffine(target) && cacheLive() {
						if _, matches := sel.ShrinkAffinityMatch(provider, target.Model, resolvedCapacity[target].CredentialDigest); matches {
							if full.ShrinkExcess > 0 {
								applyShrink(full.ShrinkExcess)
								continue
							}
							shrinkWatch = capacity.ShrinkWatch{Provider: provider, Until: cacheExpiresAt}
						}
					}
					if canWait() && (stickyCacheOnly || len(instanceGroups) == 0 && provider == sel.HotProvider() && !(shrinkApplied && cacheAffine(target))) {
						grantedProvider, grantedTicket, disposition, waitErr := await([]configured.Upstream{target})
						switch disposition {
						case waitGranted:
							granted[grantedProvider] = grantedTicket
							index--
						case waitRestart:
							if errors.As(waitErr, &observed) {
								applyShrink(observed.Excess)
							} else {
								shrinkWatch = capacity.ShrinkWatch{}
								index--
							}
						case waitExpired:
							if !stickyCacheOnly || cacheLive() {
								enterFinalPass()
							}
						default:
							return waitEnded(waitErr)
						}
						continue
					}
					addPendingSkip(provider, capacitySkipReason, full.RetryAt)
					if !slices.Contains(fullThisPass, target) {
						fullThisPass = append(fullThisPass, target)
					}
					if full.RetryAt != nil {
						at := *full.RetryAt
						if rateEarliest == nil || at.Before(*rateEarliest) {
							rateEarliest = &at
						}
					}
					continue
				}
				if e == errHealthCapacity {
					// Capacity is a local safety exit, not the previous upstream
					// rejection; the previous attempt's HTTP facts stay in its row.
					return local(503, "internal_error")
				}
				if root.Err() != nil {
					_, code, status := classifyRoundTrip(root, root.Err())
					return local(status, code)
				}
				var se *session.Error
				if errors.As(e, &se) && se.Code == "store_unavailable" {
					d.queue.MarkTelemetryDegraded()
					return local(503, "store_unavailable")
				}
				return localBeginError(e)
			}
		}
		// Keep a panic/early-return safety net only for the current lease and
		// its reservations. Completed iterations must not retain their bodies.
		cleanupAttempt = func() {
			lease.End()
			finishCapacity(capTicket, capacity.Finish{})
			ticket.Release()
		}
		ordinal = lease.Number
		sendReservations++
		lastRoute = lease.Route
		// Any other grant obtained by an earlier wait is refunded before this
		// candidate sends; only the ticket consumed by capacityGuard is live.
		for other, otherTicket := range granted {
			finishCapacity(otherTicket, capacity.Finish{})
			delete(granted, other)
		}
		// Classify with the wire this attempt actually froze. The provider's
		// saved preferred protocol may differ from a declared alternative.
		classifier := d.failureClassifier(sel, lease.Route)
		if root.Err() != nil || d.isDraining() || !gate.CanSwitch() || !d.router.AttemptAllowed(sel) || !d.router.AttemptTargetAllowed(sel, lease.Route.ProviderID, lease.Route.ModelID) {
			code, status := gateway.CodeCancelled, 499
			if root.Err() == nil {
				code, status = "config_changed", 503
			}
			result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: status, ErrorCode: code}
			if code == gateway.CodeCancelled {
				result.TerminalState = gateway.TerminalCancelled
			}
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(false) // Stopped before any transport call.
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			abandonHealth(ticket)
			return finish(result, nil, "failed", true, "")
		}
		refusePrivacy := func(privacyErr error) error {
			// This durable row belongs to the refusal, but no send occurred.
			d.capturePrivacyAttemptRefusal(sel, lease, privacyErr)
			code := privacy.CodeConfigurationUnavailable
			var pe *privacy.Error
			if errors.As(privacyErr, &pe) {
				code = pe.Code
			}
			result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: privacy.StatusCode(privacyErr), ErrorCode: code}
			if code == privacy.CodeCanceled {
				result.TerminalState = gateway.TerminalCancelled
			}
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(false)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			abandonHealth(ticket)
			return finish(result, nil, "failed", true, "")
		}
		if !instance {
			prepared, e = d.prepareBody(root, lease.Route, lease.Body, lease.Stream, key, sel.SessionHMAC)
			lease.Body = nil
			if e != nil {
				status, code, message, budgetRefused := budgetRefusal(e)
				if !budgetRefused {
					status, code, message = 500, "internal_error", ""
				}
				result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: status, ErrorCode: code, ClientMessage: message}
				out := attemptOutcome(sel, lease, result, d.now())
				out.DispatchStarted = ptrBool(false)
				d.captureAttemptFailure(sel, lease, &out, result)
				last = &out
				finishCapacity(capTicket, capacity.Finish{})
				lease.End()
				abandonHealth(ticket)
				return finish(result, nil, "failed", true, "")
			}
			upstreamProtocol, ok := configured.ProtocolForAPI(lease.Route.API)
			if !ok {
				// The candidate body was prepared for a target this build cannot
				// relay. This is a local safety exit, never a retryable response.
				result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: 500, ErrorCode: "internal_error"}
				out := attemptOutcome(sel, lease, result, d.now())
				out.DispatchStarted = ptrBool(false)
				d.captureAttemptFailure(sel, lease, &out, result)
				last = &out
				finishCapacity(capTicket, capacity.Finish{})
				lease.End()
				abandonHealth(ticket)
				return finish(result, nil, "failed", true, "")
			}
			privacySelection := *sel
			privacySelection.Route = lease.Route
			var privacyStarted time.Time
			if d.privacyService != nil {
				privacyStarted = time.Now()
			}
			masked, privacyRestorer, privacyErr := d.preparePrivacy(root, &privacySelection, prepared.URL, upstreamProtocol, prepared.Body, prepared.VibeAttribution)
			if !privacyStarted.IsZero() {
				privacyPreparation += time.Since(privacyStarted)
			}
			if privacyErr != nil {
				return refusePrivacy(privacyErr)
			}
			prepared.Body = masked
			restorer = privacyRestorer
		}
		lease.Body = nil
		upstreamProtocol, ok := configured.ProtocolForAPI(lease.Route.API)
		if !ok {
			return local(500, "internal_error")
		}
		if root.Err() != nil || d.isDraining() || !gate.CanSwitch() || !d.router.AttemptAllowed(sel) || !d.router.AttemptTargetAllowed(sel, lease.Route.ProviderID, lease.Route.ModelID) {
			code, status := "config_changed", http.StatusServiceUnavailable
			if root.Err() != nil {
				_, code, status = classifyRoundTrip(root, root.Err())
			}
			result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: status, ErrorCode: code}
			if code == gateway.CodeCancelled {
				result.TerminalState = gateway.TerminalCancelled
			}
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(false)
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			abandonHealth(ticket)
			return finish(result, nil, "failed", true, "")
		}
		// The frozen mode is checked once more on the final masked body. A seam
		// or transformation that disagrees with the admitted mode stops here,
		// before dispatch, without re-deriving it from the body or target.
		limits := requestbudget.LimitsFrom(root)
		limit := limits.HardCapLimit()
		// The built-in instance Chat preparation already validated these exact
		// bytes at the same frozen protocol, stream mode and root hard cap, and
		// no rewrite ran between preparation and here. Every other path takes
		// the full check; the expected-stream comparison below stays outside.
		sourceDecision, hasDecisionSource := gateway.DecisionSource(root)
		translatedDecision := hasDecisionSource && protocol.IsDecision(upstreamProtocol) &&
			!(sourceDecision == protocol.SystemOne && upstreamProtocol == protocol.SystemOne)
		nativeChecked := translatedDecision || nativeValidated && nativeValidatedProtocol == upstreamProtocol &&
			nativeValidatedStream == lease.Stream && nativeValidatedLimit == limit
		var validationErr error
		if !nativeChecked {
			validationErr = upstream.ValidateNativeBodyWithin(upstreamProtocol, prepared.Body, lease.Stream, limit)
		}
		sentBody := prepared.Body
		if validationErr == nil && !translatedDecision && lease.Route.SystemOneUpstreamFormat == protocol.SystemOneUpstreamCloudflare {
			// Privacy, capability and carry policy all see the native profile,
			// not the final platform wrapper sent only to this frozen target.
			sentBody, validationErr = upstream.WrapSystemOneCloudflareBody(prepared.Body, limits)
		}
		if validationErr != nil || prepared.ExpectedStream != lease.Stream {
			status, code, message, refused := budgetRefusal(validationErr)
			if !refused {
				status, code, message = 500, "internal_error", ""
			}
			result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: status, ErrorCode: code, ClientMessage: message}
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(false)
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			abandonHealth(ticket)
			return finish(result, nil, "failed", true, "")
		}
		if err := gateway.CheckRouteBodyCapabilitiesWithinCache(protocol.RequestAuditCacheFrom(root), lease.Route, prepared.Body, limit); err != nil {
			status, code := classifyBeginError(err)
			result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: status, ErrorCode: code}
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(false)
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			lease.End()
			abandonHealth(ticket)
			return finish(result, nil, "failed", true, "")
		}
		carryErr := carryRequest.CheckContext(lease.Route, prepared.Body, limit)
		var carry *gateway.ReasoningCarryResponse
		var sensitiveCarry bool
		if carryErr == nil {
			carry, sensitiveCarry, carryErr = carryRequest.ForSend(lease.Route, prepared.Body)
		}
		if carryErr != nil {
			status, code := classifyBeginError(carryErr)
			result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: status, ErrorCode: code, ClientMessage: beginErrorMessage(carryErr, code)}
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(false)
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			abandonHealth(ticket)
			return finish(result, nil, "failed", true, "")
		}
		attemptCtx, cancel := context.WithCancelCause(root)
		attemptCommit := gate.NewAttempt()
		dispatchAt := d.now().UTC()
		// The watcher shares the logical selection cell but observes this
		// attempt's actual provider and start, without changing frozen routing.
		watchSelection := *sel
		watchSelection.Route, watchSelection.StartedAt = lease.Route, dispatchAt
		release := d.watchStalled(attemptCtx, &watchSelection, attemptCommit, cancel)
		req, e := http.NewRequestWithContext(attemptCtx, "POST", prepared.URL, bytes.NewReader(sentBody))
		prepared.Body = nil
		if e != nil {
			release()
			cancel(nil)
			result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: 500, ErrorCode: "internal_error"}
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(false)
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			abandonHealth(ticket)
			return finish(result, nil, "failed", true, "")
		}
		req.Header, req.GetBody = prepared.Header, nil
		started := time.Now()
		if attemptCtx.Err() != nil {
			release()
			cancel(nil)
			terminal, code, status := classifyRoundTrip(attemptCtx, attemptCtx.Err())
			result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalState(terminal), DownstreamStatus: status, ErrorCode: code}
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(false)
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			abandonHealth(ticket)
			return finish(result, nil, "failed", true, "")
		}
		if !d.router.AttemptTargetAllowed(sel, lease.Route.ProviderID, lease.Route.ModelID) {
			release()
			cancel(nil)
			result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: http.StatusServiceUnavailable, ErrorCode: "config_changed"}
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(false)
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			abandonHealth(ticket)
			return finish(result, nil, "failed", true, "")
		}
		if cursorDriven && deadline.IsZero() {
			deadline = sel.StartedAt.Add(d.waitBudget())
		}
		authorizeSend := func() error {
			if !stickyCacheOnly {
				return d.authorizeCapacitySend(attemptCtx, sel, lease.Route, key, prepared.URL, &capTicket, &deadline, lease.Number)
			}
			if !cacheLive() {
				return &capacity.Full{}
			}
			// A revoked ticket may need replacing even after persistence. Do
			// not let that wait (or a pre-existing hold) outlive the sticky
			// phase. A durable but unsent row is finalized as a local refusal.
			until := deadline
			if cacheExpiresAt.Before(until) {
				until = cacheExpiresAt
			}
			if err := d.authorizeCapacitySend(attemptCtx, sel, lease.Route, key, prepared.URL, &capTicket, &until, lease.Number); err != nil {
				return err
			}
			if !cacheLive() {
				return &capacity.Full{}
			}
			return nil
		}
		if e := authorizeSend(); e != nil {
			release()
			terminal := string(gateway.TerminalFailed)
			status, code := classifyBeginError(e)
			var full *capacity.Full
			optionalRefusal := false
			switch {
			case attemptCtx.Err() != nil || errors.Is(e, context.DeadlineExceeded):
				// Join the watch first, then read the actual cause before our
				// cleanup could make an ordinary refusal look like cancellation.
				terminal, code, status = classifyRoundTrip(attemptCtx, e)
			case errors.Is(e, context.Canceled):
				terminal, code, status = string(gateway.TerminalCancelled), gateway.CodeCancelled, 499
			case errors.Is(e, errCapacityDraining):
				status, code = http.StatusServiceUnavailable, "router_draining"
			case errors.As(e, &full):
				optionalRefusal = true
				status, code = http.StatusTooManyRequests, "provider_capacity_full"
			}
			cancel(nil)
			result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalState(terminal), DownstreamStatus: status, ErrorCode: code}
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(false)
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			abandonHealth(ticket)
			if retryingShort429 && optionalRefusal {
				// The one resumed send is not a new candidate: a late full/rate
				// denial only records the honest no-dispatch row. The prior real
				// terminal and its Retry-After still stand; a drain, a config
				// change or a cancellation keeps its own safety exit above.
				return finishLastReal()
			}
			return stalledCause(attemptCtx, finish(result, nil, "failed", true, ""))
		}
		if bypassHealth {
			// Passive accounting only: no recovery reservation, no gate.
			if d.health != nil {
				ticket = d.beginHealthRoute(sel, lease.Route, key, lease.CredentialOrder)
			}
		}
		redact := func(message string) string {
			message = strings.ReplaceAll(message, "Bearer "+key, "[redacted]")
			return strings.ReplaceAll(message, key, "[redacted]")
		}
		// The transient sink never puts upstream text on RelayResult.
		var upstreamMessage string
		provisional := prepared.ExpectedStream && !sel.ManagedFixed() && provisionalClient(sel.ClientProtocol) &&
			(gate.State() == gateway.CommitProvisional || canSend() && nextCandidate())
		options := gateway.RelayOptions{CommitGate: gate, AttemptCommit: attemptCommit, ProviderID: lease.Route.ProviderID, ReasoningField: prepared.ReasoningField, RedactError: redact, RequestID: sel.RequestID, ExpectedStream: prepared.ExpectedStream, StartedAt: started, PrivacyRestorer: restorer, FailureClassifier: classifier, OnFirstSemantic: ticket.Progress, OnUpstreamFailure: func(message string) { upstreamMessage = message }, ClientProtocol: sel.ClientProtocol, UpstreamProtocol: upstreamProtocol, Provisional: provisional, ProvisionalStream: stream, AbortBeforeSemantic: abortCh, SentBody: sentBody, SystemOneUpstreamFormat: lease.Route.SystemOneUpstreamFormat, DecisionModel: lease.Route.UpstreamModel, DecisionCapabilities: gateway.DecisionCapabilities(lease.Route), ClientBody: sel.ClientBody, ToolNames: lease.ToolNames}
		options.Carry, options.SensitiveCarry = carry, sensitiveCarry
		options.ReplayedCarry = carryRequest.Replaying()
		options.ThinkingRequirement = lease.ThinkingRequirement
		options.ThinkingConfirmed = d.router.ThinkingConfirmed(attemptCtx, lease.Route, lease.ThinkingRequirement)
		// A managed binding rechecks its scope, permit, frozen target and exact
		// credential value at the last possible instant. This runs after every
		// ordinary admission guard and before the transport call.
		if preErr := sel.ManagedPreSend(lease.Route, key); preErr != nil {
			release()
			cancel(nil)
			status, code := http.StatusServiceUnavailable, "managed_unavailable"
			var appErr *Error
			if errors.As(preErr, &appErr) && appErr != nil {
				status, code = appErr.Status, appErr.Code
			}
			result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: status, ErrorCode: code}
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(false)
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			abandonHealth(ticket)
			return finish(result, nil, "failed", true, "")
		}
		// The final pre-send authority check has passed (a no-op for an
		// ordinary admission). Only now do this attempt's send facts begin: a
		// consumed permit, prepared input and a durable attempt row are not
		// sends. The account-wide quota gate runs at this same last instant, so
		// a freeze learned after admission still stops this send while every
		// already-scheduled or already-on-wire request is left alone.
		if probe, blockedUntil, quotaErr := d.quotaFreezeReserve(lease.Route, key); quotaErr != nil {
			release()
			cancel(nil)
			result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: quotaErr.Status, ErrorCode: quotaErr.Code, ClientMessage: quotaErr.Message}
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(false)
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			abandonHealth(ticket)
			if e := quotaRefusalFence(); e != nil {
				return e
			}
			settleQuotaRefusal := func() error {
				if e := lease.FinishQuotaRefusal(root, out); e != nil {
					if err := quotaRefusalFence(); err != nil {
						return err
					}
					d.queue.MarkTelemetryDegraded()
					return local(503, "store_unavailable")
				}
				sendReservations--
				addPendingSkip(provider, coolingSkipReason, &blockedUntil)
				return nil
			}
			if retryingAllocation {
				if canSend() {
					// A bound allocation retry that became frozen is never
					// sent. Follow the existing quota-skip accounting: settle
					// this durable unsent attempt, record the cooling skip and
					// advance the frozen cursor exactly like the candidate gate
					// does when it sees the same block before the attempt row.
					if e := settleQuotaRefusal(); e != nil {
						return e
					}
					cursorStepKey, cursorStepCause = currentAllocationKey, "health_skip"
					providers = nil
					index = 0
					continue
				}
				// No send budget remains to reach another allocation member;
				// the prior real upstream failure stays terminal, and the
				// unsent row above is still this request's final attempt.
				return finishLastReal()
			}
			if retryingShort429 {
				// The resumed send was optional. A freeze confirmed after its
				// candidate guard blocks the resend but must not replace the
				// original real 429 or its Retry-After with a local quota
				// terminal. The unsent row above remains the honest
				// no-dispatch outcome.
				return finishLastReal()
			}
			// Only ordinary failover can spend this slot on a later frozen
			// candidate. The unsent row remains the latest durable outcome,
			// independent of which real response we select for the client.
			if !cursorDriven && !hasAllocation && sel.AllocationFacts() == nil && !sel.ManagedFixed() &&
				!carryRequest.Replaying() {
				frozenQuotaErr = quotaErr
				if ordinal < store.MaxAttempts && index < len(providers) {
					if e := settleQuotaRefusal(); e != nil {
						return e
					}
					continue
				}
				if lastRealProvider != "" {
					return finishLastReal()
				}
			}
			return localMessageWithRetry(quotaErr.Status, quotaErr.Code, quotaErr.Message, "", localRetryAfter(quotaErr))
		} else if probe != nil {
			quotaProbe = probe
		}
		if d.privacyService != nil {
			// Masking can finish before a detector switch even though the send
			// has not been admitted. Linearize privacy admission against policy
			// publication before recording any send facts, not across RoundTrip.
			p, _ := root.Value(privacyPolicyKey{}).(privacy.Policy)
			if err := d.privacyService.CheckDetectorEpoch(p); err != nil {
				release()
				cancel(nil)
				d.quotaFreezeSettled(quotaProbe, false)
				return refusePrivacy(err)
			}
		}
		if !bypassHealth && d.health != nil && !ticket.MarkDispatched() {
			release()
			cancel(nil)
			d.quotaFreezeSettled(quotaProbe, false)
			quotaProbe = nil
			result := gateway.RelayResult{CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed, DownstreamStatus: http.StatusServiceUnavailable, ErrorCode: "config_changed"}
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(false)
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			abandonHealth(ticket)
			return finish(result, nil, "failed", true, "")
		}
		var rateLimitStore *ratelimit.Store
		var rateLimitHandle ratelimit.Handle
		if upstreamProtocol == protocol.OpenAIChat || upstreamProtocol == protocol.OpenAIResponses {
			rateLimitStore, rateLimitHandle = d.prepareRateLimitObservation(ratelimit.Target{Revision: sel.ViewRevision, ProviderID: lease.Route.ProviderID, UpstreamModel: lease.Route.UpstreamModel}, req)
		}
		finishDownstream := func(upstreamStatus int, dispatched bool) error {
			release()
			cancel(nil)
			abandonHealth(ticket)
			d.quotaFreezeSettled(quotaProbe, false)
			quotaProbe = nil
			result := gateway.RelayResult{
				StartedAt: started, FinishedAt: time.Now(), CommitState: gate.State(),
				UpstreamStatus: upstreamStatus, DownstreamStatus: http.StatusOK,
				TerminalState: gateway.TerminalFailed, ErrorCode: gateway.CodeDownstreamWriteFailed,
			}
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(dispatched)
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			cleanupAttempt = nil
			return finish(result, nil, "failed", true, "")
		}
		// This is the send boundary: a terminal keepalive that won before it
		// prevents the send; one that wins later cancels the in-flight transport.
		if gate.Terminal() {
			return finishDownstream(0, false)
		}
		if firstDispatch == nil {
			firstDispatch = &dispatchAt
		}
		privacyState, _ := root.Value(privacyDispatchKey{}).(*privacyDispatch)
		if privacyState != nil {
			// The journal may expose a replaced body only for an actual
			// transport attempt. Marking it at the same boundary keeps a
			// prepared-but-unsent request unreadable while preserving earlier
			// sends in a failover sequence.
			privacyState.ticket.Dispatched()
			privacyState.outcome.DispatchAttempted = true
		}
		// The capacity admission becomes a send at the last possible instant,
		// immediately before the transport call.
		if facts, ok := ctx.Value(requestLogKey{}).(*requestFacts); ok {
			facts.recordUpstreamProtocol(string(upstreamProtocol))
		}
		thinkingAttempt := d.router.CaptureThinkingAttempt(lease.Route, lease.ThinkingRequirement)
		options.VerifyThinking = func(observation gateway.ThinkingObservation, normal bool) bool {
			return d.router.VerifyThinking(thinkingAttempt, observation, normal)
		}
		finishCapacityDispatched(capTicket)
		if group.Key != "" {
			selectedGroups[group.Key] = true
		}
		// The credential is only needed for diagnostics; a budget overflow
		// suppresses those diagnostics without changing this send.
		retainFailureCredential(failureMessageGuardFromContext(ctx), key)
		var resp *http.Response
		var tlsFailed bool
		var abortWatch *beforeSemanticWatch
		if abortCh != nil && prepared.ExpectedStream && !sel.ManagedFixed() && provisionalClient(sel.ClientProtocol) {
			abortWatch = watchBeforeSemantic(abortCh, attemptCommit, cancel)
		} else {
			options.AbortBeforeSemantic = nil
		}
		if facts, ok := ctx.Value(requestLogKey{}).(*requestFacts); ok {
			facts.recordAttemptConversionLosses(lease.ConversionLossy)
		}
		var invalidRetry *invalidEncryptedRetry
		roundTrip := http.RoundTripper(d.roundTrip)
		if upstreamProtocol == protocol.OpenAIResponses && !sel.ManagedFixed() {
			// The same target may return one exact invalid_encrypted_content
			// 400 for sealed history from another issuer. Hide that unit from
			// health and retry the same target once without the history.
			invalidRetry = &invalidEncryptedRetry{base: d.roundTrip, body: append([]byte(nil), sentBody...), authorize: func() bool {
				// External sources can revoke or replace a key without a router
				// publication. Resolve outside the decision lock and never switch
				// this already admitted send to a different credential.
				resolved, err := d.resolveCredential(attemptCtx, lease.Route.Credential)
				if err != nil || resolved != key || d.quotaFreezeCandidateGate(lease.Route, key) != nil {
					return false
				}
				if d.privacyService != nil {
					p, _ := root.Value(privacyPolicyKey{}).(privacy.Policy)
					if d.privacyService.CheckDetectorEpoch(p) != nil {
						return false
					}
				}
				return d.router.AttemptSendAllowed(sel, lease.Route.ProviderID, lease.Route.ModelID) &&
					!d.isDraining() && attemptCtx.Err() == nil && attemptCommit.AbortCode() == "" && gate.CanSwitch()
			}, onRetry: func(clean []byte, textDropped bool) {
				sentBody, options.SentBody = clean, clean
				losses := slices.Clone(lease.ConversionLossy)
				if !slices.Contains(losses, protocol.LossThinkingSignature) {
					losses = append(losses, protocol.LossThinkingSignature)
				}
				if textDropped && !slices.Contains(losses, protocol.LossThinking) {
					losses = append(losses, protocol.LossThinking)
				}
				if facts, ok := ctx.Value(requestLogKey{}).(*requestFacts); ok {
					facts.recordUpstreamProtocol(string(upstreamProtocol))
					facts.recordAttemptConversionLosses(losses)
				}
			}}
			roundTrip = invalidRetry
		}
		if d.failureDiagnostics != nil && !sel.ManagedFixed() && req.URL.Scheme == "https" {
			resp, e, tlsFailed = gateway.RoundTripWithTLSObservation(roundTrip, req)
		} else {
			resp, e = roundTrip.RoundTrip(req)
		}
		abortWatch.stop()
		if gate.Terminal() {
			status := 0
			if resp != nil {
				status = resp.StatusCode
				if resp.Body != nil {
					resp.Body.Close()
				}
			}
			return finishDownstream(status, true)
		}
		if code := attemptCommit.AbortCode(); code != "" {
			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
			release()
			result := gateway.RelayResult{StartedAt: started, FinishedAt: time.Now(), CommitState: gate.State(), TerminalState: gateway.TerminalFailed, ErrorCode: code, DownstreamStatus: http.StatusBadGateway}
			result.Diagnostic = gateway.DiagnosticCancel
			abandonHealth(ticket)
			cancel(nil)
			d.quotaFreezeSettled(quotaProbe, false)
			quotaProbe = nil
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(true)
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			cleanupAttempt = nil
			if e := d.routerStoreFinish(root, out); e != nil {
				d.queue.MarkTelemetryDegraded()
				return local(503, "store_unavailable")
			}
			if gate.CanSwitch() && canSend() && nextCandidate() && !d.isDraining() && root.Err() == nil {
				lastResult, lastRealProvider = result, lease.Route.ProviderID
				lastWasImage, lastWasClientRejection = false, false
				d.logProvisionalSwitch(sel, lease.Route.ProviderID, result.ErrorCode)
				if err := advanceAfterProvisionalFailure(lease.Route.ProviderID); err != nil {
					return local(503, "config_changed")
				}
				continue
			}
			return finish(result, nil, "failed", true, "")
		}
		if e == nil && resp != nil && rateLimitStore != nil {
			rateLimitStore.Observe(rateLimitHandle, ratelimit.Parse(resp.Header, d.now().UTC()))
		}
		if privacyState != nil && resp != nil {
			status := resp.StatusCode
			privacyState.outcome.UpstreamStatus = &status
		}
		if resp == nil && e == nil {
			e = errors.New("upstream response unavailable")
		}
		if e != nil {
			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
			// Join an abort winner before classifying: release publishes the
			// pending stall cause, so the wire status and attempt record agree.
			release()
			terminal, code, status := classifyRoundTrip(attemptCtx, e)
			result := gateway.RelayResult{StartedAt: started, FinishedAt: time.Now(), CommitState: gateway.CommitNo, TerminalState: gateway.TerminalState(terminal), ErrorCode: code, DownstreamStatus: status}
			if code == "upstream_connect_failed" {
				// Cancellation and timeout precedence already chose the terminal
				// above; the typed check also preserves a returned cancel sentinel.
				result.Diagnostic = gateway.ClassifyTransportError(e)
				if result.Diagnostic == gateway.DiagnosticConnect && tlsFailed {
					result.Diagnostic = gateway.DiagnosticTLS
				}
			}
			d.finishHealth(ctx, ticket, result, "")
			ticket.Release()
			cancel(nil)
			// A transport/read failure is inconclusive for the account's quota;
			// it releases the probe without claiming recovery.
			d.quotaFreezeSettled(quotaProbe, false)
			quotaProbe = nil
			out := attemptOutcome(sel, lease, result, d.now())
			// RoundTrip returned, including errors and nil responses.
			out.DispatchStarted = ptrBool(true)
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			return stalledCause(attemptCtx, finishWith(result, nil, "failed", true, "", realTerminalFailure(result)))
		}
		ra := ""
		if values := resp.Header.Values("Retry-After"); len(values) == 1 {
			ra = values[0]
		}
		received429 := d.now().UTC()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			decisionPair := protocol.IsDecision(sel.ClientProtocol) && protocol.IsDecision(upstreamProtocol) &&
				!(sel.ClientProtocol == protocol.SystemOne && upstreamProtocol == protocol.SystemOne)
			var decisionBody []byte
			var observation upstream.FailureObservation
			var failureMessage string
			var readErr error
			decisionCode := ""
			if decisionPair {
				// The decision classifier owns vendor error bodies; the bounded
				// raw bytes are needed once, and the ordinary observation reads
				// the same complete copy. An over-bound prefix is incomplete:
				// it is never classified and never counts as a trusted reply.
				decisionBody, readErr = io.ReadAll(io.LimitReader(resp.Body, maxDecisionFailureBytes+1))
				switch {
				case readErr != nil:
				case len(decisionBody) > maxDecisionFailureBytes:
					readErr = errDecisionFailureBodyTooLarge
				default:
					observation, failureMessage, readErr = upstream.ReadHTTPFailureMessage(bytes.NewReader(decisionBody), resp.StatusCode, classifier)
				}
			} else if !lease.Stream && rejection.ConversationUpstream(upstreamProtocol) {
				// The lease carries the admission-frozen non-stream mode, never
				// the candidate body. A stream rejection keeps the Go reader's
				// exact first-frame semantics.
				observation, failureMessage, readErr = rejection.ReadHTTPFailureMessage(
					resp.Body, resp.StatusCode, classifier, upstreamProtocol,
				)
			} else {
				observation, failureMessage, readErr = upstream.ReadHTTPFailureMessage(resp.Body, resp.StatusCode, classifier)
			}
			resp.Body.Close()
			if gate.Terminal() {
				return finishDownstream(resp.StatusCode, true)
			}
			// The image decision belongs to the exact final body that was sent.
			// sentBody still references what the bytes.Reader sent, even after
			// prepared.Body was cleared. An uninspectable body proves nothing. Only an instance
			// link changes behavior here: legacy image routing keeps its own
			// ordinary classification, and an already committed response never
			// feeds this evidence.
			complete := readErr == nil && gate.CanSwitch() && attemptCtx.Err() == nil && root.Err() == nil
			// A first invalid_encrypted_content unit is a request-history
			// mismatch, not endpoint illness. The retry wrapper has already
			// hidden and retried it when a clean body existed. A later repeat
			// is an ordinary 400.
			invalidContent := observation.InvalidEncryptedContent
			invalidHandled := invalidContent && invalidRetry != nil && invalidRetry.Retried()
			// Proven unknown-field rejections outrank image prose, including when
			// a late completion can no longer publish learning for its target.
			learned := complete && d.learnUnknownFieldFromSend(lease.Route, observation.UnknownField, sentBody, sel.LearnedTarget(lease.Route))
			refusalClass := gateway.ImageRefusalNone
			if instance && complete && !learned && !observation.ContextOverflow && !observation.ImageRefusalVeto {
				switch resp.StatusCode {
				case http.StatusBadRequest, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
					if class := gateway.ClassifyImageRefusal(resp.StatusCode, failureMessage); class != gateway.ImageRefusalNone &&
						(observation.UnknownField.IsZero() || !upstream.BodyCarriesFieldAt(sentBody, observation.UnknownField)) {
						media, mediaErr := protocol.InspectRequestMediaWithin(upstreamProtocol, sentBody, limit)
						if mediaErr == nil && media.Images > 0 {
							refusalClass = class
						}
					}
				}
			}
			imageRefusal := refusalClass != gateway.ImageRefusalNone
			// An exact structured request-body-size rejection is terminal and
			// health-neutral. It is deliberately narrower than ImageRefusalVeto:
			// content, context and quota vetoes are not body size.
			bodyTooLarge := observation.RequestBodyTooLarge
			// The client boundary uses the default relay's single-value read so
			// a real 429 keeps exactly the same original header. Passive health
			// keeps its existing at-most-one-value input and its own cooldown.
			result, keepRetry := retryHTTPResult(resp.StatusCode, resp.Header.Get("Retry-After"), started, time.Now(), observation.RawUsage)
			result.Failure = observation.Failure
			result.NoteFailureSignals(observation)
			decisionSafety := false
			if decisionPair && readErr == nil {
				status, code := decisionHTTPFailure(upstreamProtocol, sel.ClientProtocol, resp.StatusCode, decisionBody)
				result.DownstreamStatus = status
				result.ErrorCode = code
				result.ClientMessage = decisionClientMessage(code)
				decisionCode = code
				// A documented request-level safety block is terminal: it is a
				// content veto on this exact input, not evidence that another
				// candidate would accept it. Health, fallback and quota all
				// treat it like an image refusal.
				decisionSafety = code == "content_blocked"
				if decisionSafety {
					result.Failure = upstream.Failure{}
					result.NoteFailureSignals(upstream.FailureObservation{})
				}
			}
			if learned {
				// The accepted unknown-field evidence is authoritative for this
				// exact rejection: no cooldown, no health penalty and no switch,
				// while the client still receives the original upstream status.
				result.Failure = upstream.Failure{}
			}
			if observation.ContextOverflow {
				// Genuine context evidence keeps its sanitized client mapping:
				// 400 for the legacy 400/422 cases and the real 413 for a 413.
				// The audited upstream status remains the actual rejection.
				result.DownstreamStatus = gateway.ContextOverflowDownstreamStatus(resp.StatusCode)
				result.ErrorCode = gateway.CodeContextLengthExceeded
			}
			if readErr != nil {
				// The observation carries only the real status; no error-body
				// classification exists for an unread or over-bound body, so
				// this response can never justify another candidate, a health
				// penalty or account quota evidence.
				result.Failure = upstream.Failure{}
				result.NoteFailureSignals(upstream.FailureObservation{})
			}
			// The existing request-local signals keep their terminal
			// policy. They may still carry a finite class for the client
			// template, but they never switch or feed passive health.
			withheld := imageRefusal || bodyTooLarge || !observation.UnknownField.IsZero() || invalidContent && !invalidHandled
			if withheld {
				withholdFallback(&result.Failure)
			}
			if observation.InsufficientCredits {
				// The verified vendor denial remains a quota observation with
				// no finite class: quota_freeze_dispatch owns the freeze, passive
				// health keeps its neutral exit, and the gated dispatch predicate
				// below may move to the next ordinary candidate before any
				// downstream data frame.
				result.Failure = upstream.Failure{}
			}
			// The ordinary candidate policy moves every complete,
			// fallback-eligible rejection below. Request, context and content are
			// the request-shaped classes whose fixed managed target stays
			// terminal. The request-local vetoes above already cleared
			// CanFallback.
			requestRejection := (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity) &&
				(result.Failure.Class == upstream.FailureRequest ||
					result.Failure.Class == upstream.FailureContext ||
					result.Failure.Class == upstream.FailureContent) &&
				result.Failure.CanFallback
			clientRejection := requestRejection && !sel.ManagedFixed()
			failoverTerminal := sel.AttemptLimit() > 1 || sel.UnlimitedAttempts()
			// The ordinary 400/422 status mapping is independent of the finite
			// class: every fallback-eligible 422 that ends a failover-enabled
			// sequence reports 400, while the class still owns the final code,
			// message and health. The request-local no-fallback mappings above,
			// a single send and a fixed managed target keep their own terminals.
			eligible422 := resp.StatusCode == http.StatusUnprocessableEntity &&
				result.Failure.CanFallback && !bodyTooLarge && !sel.ManagedFixed()
			if eligible422 && failoverTerminal {
				// The audited upstream status stays 422. The decision adapter's
				// code and message are untouched.
				result.DownstreamStatus = http.StatusBadRequest
			}
			// An abort winner may have set the gate before publishing its cause.
			// Join it before accounting for health; a still open gate stays
			// watched through the Header acquisition below.
			if !gate.Uncommitted() {
				release()
			}
			if attemptCtx.Err() != nil {
				terminal, code, status := classifyRoundTrip(attemptCtx, attemptCtx.Err())
				result.TerminalState = gateway.TerminalState(terminal)
				result.ErrorCode = code
				result.DownstreamStatus = status
			}
			if gate.Terminal() {
				return finishDownstream(resp.StatusCode, true)
			}
			// This attempt still owns the actual credential. Produce the final
			// client template here, through the shared redacting boundary, so a
			// later return cannot re-add a provider prefix over a credential
			// value and downstream code only carries the cleaned text.
			if template, ok := upstreamClientTemplate(result); ok && !protocol.IsDecision(sel.ClientProtocol) {
				// Decision replies keep their native protocol/status words; the
				// Chat upstream template is not a System One error message.
				result.ClientMessage = gateway.ClientErrorMessage(lease.Route.ProviderID, template, redact)
			}
			if learned || imageRefusal || bodyTooLarge || decisionSafety || invalidContent && !invalidHandled {
				// Count the real send, but report no upstream outcome to passive
				// health. An image refusal, a documented safety block or a
				// first unretried sealed-history mismatch is not account or
				// provider illness.
				abandonHealth(ticket)
			} else {
				healthResult := result
				if readErr != nil {
					// An incomplete body is a neutral exit for health only.
					healthResult.ErrorCode = gateway.CodeUpstreamReadFailed
				}
				if corroboration := d.finishHealth(ctx, ticket, healthResult, ra); corroboration != nil {
					corroborations = append(corroborations, corroboration)
				}
				ticket.Release()
			}
			// Only a complete, uncommitted non-2xx can be quota evidence. The
			// account gate then skips that account's remaining candidates, while
			// another provider identity keeps its ordinary fallback. An image
			// refusal is never quota evidence, but its probe still settles.
			if readErr == nil && !imageRefusal {
				d.quotaFreezeRejected(lease.Route, key, result, quotaProbe, true, gate.CanSwitch())
			}
			d.quotaFreezeSettled(quotaProbe, false)
			quotaProbe = nil
			out := attemptOutcome(sel, lease, result, d.now())
			out.DispatchStarted = ptrBool(true) // A non-2xx response still returned from RoundTrip.
			if imageRefusal {
				out.ErrorCode = ptrString(gateway.CodeImageRefused)
			}
			if !sensitiveCarry && !imageRefusal {
				// An image refusal's upstream text can echo configuration-injected
				// prompt or thinking content, which the request sanitizer cannot
				// know. A decision rejection has the same problem for provider
				// overlay values, so it persists only the typed adapter outcome:
				// the real status and the frozen code, never vendor text. The
				// finite classification, real HTTP status and attempt row stay.
				detail := failureMessage
				if decisionPair {
					detail = ""
					if readErr == nil {
						detail = decisionFailureDetail(resp.StatusCode, decisionCode)
					}
				}
				d.recordUpstreamFailure(ctx, out, key, detail)
			}
			d.captureAttemptFailure(sel, lease, &out, result)
			last = &out
			lastResult = result
			lastRealProvider = lease.Route.ProviderID
			lastWasImage = imageRefusal
			lastWasClientRejection = clientRejection
			if imageRefusal {
				imageRefusalProvider = target.Provider
				imageRefusalClass = refusalClass
				// The refusal belongs to the exact target generation this request
				// observed at admission. A late completion for a changed or removed
				// target changes nothing.
				if gate.CanSwitch() && attemptCtx.Err() == nil && root.Err() == nil &&
					d.router.RecordImageRefusal(target, lease.Route, lease.Route.UpstreamModel, sel.LearnedTarget(lease.Route)) && d.logger != nil {
					// One WARN per provider+model per Core run; no prompt, image
					// bytes, URL or credential may enter the line.
					d.logger.Warn("instance cannot read images", "provider", target.Provider, "model", target.Model, "upstream_model", lease.Route.UpstreamModel)
				}
			} else {
				ordinary := result
				ordinaryResult = &ordinary
				ordinaryProvider = lease.Route.ProviderID
			}
			if resp.StatusCode == http.StatusTooManyRequests {
				// The client sees only the original valid Retry-After value,
				// exactly like the default relay. Health keeps its own
				// defaulting and clamping from the raw header below.
				retryAfter = keepRetry
			}
			if resp.StatusCode == http.StatusServiceUnavailable {
				last503Hint = ""
				if hint := resp.Header.Get("Retry-After"); gateway.ValidRetryAfter(hint) {
					last503Hint = hint
				}
			}
			finishCapacity(capTicket, capacity.Finish{})
			lease.End()
			cleanupAttempt = nil
			imageRetry := instance && imageRefusal && !learned && !carryRequest.Replaying() && gate.CanSwitch() && attemptCtx.Err() == nil && canSend()
			// A failed task-E cooling probe must not reach this branch: its
			// terminal is never followed by A/C/F. This baseline has no probe
			// state; when E lands, its request-local guard precedes this rule.
			// A replay may now move to a different frozen target: a candidate that is
			// not the sealed issuer sends the request without that history. The
			// image-refusal resend keeps its existing carry guard; ordinary
			// 400/422 uses the shared complete-uncommitted fallback rule, except
			// that a fixed managed target keeps its terminal behavior.
			retryable := imageRetry || !learned && canSend() && readErr == nil &&
				(canFallback(result.Failure, gate, attemptCtx.Err()) ||
					insufficientCreditsSwitch(result, sel.ManagedFixed(), gate, attemptCtx.Err())) &&
				!withheld && !decisionSafety && !(requestRejection && sel.ManagedFixed())
			var localCode string
			if !retryable && attemptCtx.Err() == nil {
				switch {
				case !gate.CanSwitch():
					localCode = "config_changed"
				case d.isDraining():
					localCode = "router_draining"
				case !d.router.AttemptAllowed(sel):
					localCode = "config_changed"
				default:
					// Keep the watch armed through this potentially blocked call.
					_ = w.Header()
				}
			}
			// A stall can win after canFallback or during Header. Join it before
			// persisting the attempt or choosing a terminal response.
			release()
			if causeErr := attemptCtx.Err(); causeErr != nil {
				terminal, code, status := classifyRoundTrip(attemptCtx, causeErr)
				out.Status, out.ErrorCode = terminal, ptrString(code)
				cancel(nil)
				return stalledCause(attemptCtx, local(status, code))
			}
			cancel(nil)
			if localCode != "" {
				return local(503, localCode)
			}
			if !retryable {
				if imageRefusal {
					return finishLastReal()
				}
				return finishWith(result, nil, "failed", true, realSuggestion(result), realTerminalFailure(result))
			}
			if imageRefusal {
				// The refused cache-affine target is no longer the only eligible
				// target. A remaining frozen candidate must be reachable without
				// waiting for that cache to expire; the target itself stays
				// started, so it is never resent by this request.
				endStickyFor(target)
			}
			if shrinkApplied {
				// A real fallback-eligible failure ends grace before the next
				// probe, not just when a later candidate reaches the wire.
				stickyCacheOnly = false
				deadline = ordinaryDeadline
			}
			if e := d.routerStoreFinish(root, out); e != nil {
				d.queue.MarkTelemetryDegraded()
				return local(503, "store_unavailable")
			}
			if root.Err() != nil {
				_, code, status := classifyRoundTrip(root, root.Err())
				return local(status, code)
			}
			if !gate.CanSwitch() {
				return local(503, "config_changed")
			}
			if d.isDraining() {
				return local(503, "router_draining")
			}
			if !d.router.AttemptAllowed(sel) {
				return local(503, "config_changed")
			}
			// T20: only a complete, durable, uncommitted real 429 inside the
			// admitted allocation path may wait and resend the same provider.
			// The permit is prepared before the wait and this loop never falls
			// back to a flat candidate on a stale/legacy scope.
			if !unlimited && sel.ActualScope() == "allocation" && sel.AllocationPath() != nil && resp.StatusCode == http.StatusTooManyRequests && readErr == nil {
				if hint, reliable := retry429Hint(resp.Header, received429); reliable {
					if delay, healthOK := d.allocation429HealthDelay(lease.Route, key, lease.CredentialOrder, hint); healthOK && delay <= allocation429Budget.remaining() {
						evidence := session.AllocationRetryEvidence{
							Attempt: out.Number, Outcome: out, Failure: result.Failure,
							Complete: true, Uncommitted: true,
						}
						permit, perr := d.router.PrepareAllocationRetry(sel, evidence)
						if perr != nil && allocationRetryAuthorityLost(perr) {
							// A publication or frozen-target change before the
							// 429 retry must stop this request rather than
							// falling through to a new member send.
							return local(http.StatusServiceUnavailable, "config_changed")
						}
						if perr == nil {
							waitErr := d.runAllocation429Wait(root, sel, out.Number, delay, &allocation429Budget)
							if waitErr == nil {
								// The 429 wait shares the capacity wait's
								// publication exit: an unavailable allocation
								// authority fails closed; a pending or ready
								// publication is re-guarded by the retry store
								// transaction and every send fence.
								if phase := d.router.AllocationPublication().Phase; phase == session.AllocationPublicationUnavailable {
									return local(http.StatusServiceUnavailable, "config_changed")
								}
								allocationRetryPermit, allocationRetryProvider = permit, lease.Route.ProviderID
								allocationRetryRoute, allocationRetryKey, allocationRetryOrder = lease.Route, key, lease.CredentialOrder
								providers = []configured.Upstream{sel.TargetForProvider(allocationRetryProvider)}
								index = 0
								startPass()
								continue
							}
							if !errors.Is(waitErr, errAllocation429Budget) {
								if root.Err() != nil || errors.Is(waitErr, errCapacityDraining) {
									return waitEnded(waitErr)
								}
								status, code := classifyBeginError(waitErr)
								return local(status, code)
							}
						}
					}
				}
			}
			// A real 429 with a reliable short hint is kept until the frozen
			// candidates are exhausted. It never changes this pass: the next
			// candidate is still examined, and only a later exhaustion may
			// resend this exact target once. The retry needs the independent
			// structured throttle signal and an explicit short Retry-After; a
			// reset token alone, a quota/vendor 429 or an unknown body keeps its
			// ordinary terminal.
			if !unlimited && !cursorDriven && !hasAllocation && sel.AllocationFacts() == nil &&
				!short429Tried && resp.StatusCode == http.StatusTooManyRequests && readErr == nil &&
				observation.RateLimitSignal &&
				result.Failure.Class == upstream.FailureRateLimit && result.Failure.Evidence != upstream.EvidenceNone && result.Failure.CanFallback {
				if hint, reliable := retryAfter429Hint(resp.Header, received429); reliable {
					if delay, healthOK := d.short429HealthDelay(lease.Route, key, lease.CredentialOrder, hint); healthOK && delay <= short429RetryMaxWait {
						short429Evidence[configured.Upstream{Provider: lease.Route.ProviderID, Model: lease.Route.ModelID}] = short429Candidate{
							attempt: out.Number, outcome: out, failure: result.Failure,
							readyAt: d.now().Add(delay),
						}
					}
				}
			}
			if cursorDriven {
				cursorStepKey, cursorStepCause = currentAllocationKey, "http_rejection"
				providers = nil
				index = 0
			} else if hasAllocation {
				v := d.runtime.Load()
				if v == nil || v.Graph() == nil {
					return local(503, "config_changed")
				}
				frozenKey, ok := allocationPlanNodeKey(v.Graph(), sel.Route.EndpointID, sel.StartedAt, lease.Route.ProviderID)
				if !ok {
					frozenKey = sel.AllocationOutsidePinKey(lease.Route.ProviderID)
					if frozenKey == "" {
						return local(503, "config_changed")
					}
				}
				cursorDriven, cursorStepKey, cursorStepCause = true, frozenKey, "http_rejection"
				providers = nil
				index = 0
			}
			continue
		}
		result, relayErr := d.relay(attemptCtx, w, resp, options)
		// Fence an already-running expiry before classifying: its release waits
		// for the callback, so a gate abort that raced this relay's commit has
		// published ErrStalledAfterSwitch by the check below.
		release()
		if gate.Terminal() {
			return finishDownstream(resp.StatusCode, true)
		}
		if errors.Is(context.Cause(attemptCtx), session.ErrStalledAfterSwitch) && result.CommitState == gateway.CommitNo {
			result.TerminalState = gateway.TerminalFailed
			result.ErrorCode = gateway.CodeUpstreamTimeout
			result.DownstreamStatus = 504
			result.ChatShape = nil
			relayErr = session.ErrStalledAfterSwitch
		}
		d.finishHealth(ctx, ticket, result, ra)
		ticket.Release()
		cancel(nil)
		// A complete upstream quota rejection (a 402-classified relay terminal or
		// a validated 200 error envelope captured before the sanitized local
		// commit) uses the same account gate. Transport, truncated, ordinary
		// rate-limit, non-quota and post-commit terminals are not evidence.
		if result.QuotaEvidence() {
			d.quotaFreezeRejected(lease.Route, key, result, quotaProbe, true, true)
		}
		// A real business success is the only recovery evidence for a probe.
		// Every other terminal releases it without claiming recovery. The same
		// success also ends this account's consecutive-failure chain.
		success := result.TerminalState == gateway.TerminalCompleted && relayErr == nil && result.BusinessSuccess
		if success && ticket != nil {
			// A real success on a different endpoint proves an earlier ordinary
			// 400/404/5xx belonged to that rejected endpoint, not the request.
			// Each retained rejection is applied once, at its own dispatch
			// ordinal and configuration generation.
			successEndpoint := ticket.Endpoint()
			for _, corroboration := range corroborations {
				if corroboration.Endpoint() != successEndpoint {
					corroboration.Apply()
				}
			}
		}
		d.quotaFreezeSettled(quotaProbe, success)
		if success {
			d.quotaFreezeSucceeded(lease.Route, key)
		}
		quotaProbe = nil
		out := attemptOutcome(sel, lease, result, d.now())
		out.DispatchStarted = ptrBool(true)
		d.recordUpstreamFailure(ctx, out, key, upstreamMessage)
		key = ""
		redact = nil
		d.captureAttemptFailure(sel, lease, &out, result)
		last = &out
		completed := result.TerminalState == gateway.TerminalCompleted && relayErr == nil
		if completed {
			tokens, prompt := rateUsage(result, false)
			if tokens != nil {
				d.router.RecordTokenRatio(sel, prompt)
			}
			// Decisions share capacity accounting, not conversation cache affinity.
			var hold *capacity.Hold
			if !protocol.IsDecision(sel.ClientProtocol) {
				hold = d.router.CapacityHold(lease.Route.ProviderID, result.FinishReason, d.now())
				d.router.RecordAnsweredTarget(sel, lease.Route, d.now())
			}
			finishCapacity(capTicket, capacity.Finish{Tokens: tokens, Hold: hold})
		} else if result.ErrorCode == gateway.CodeThinkingNotObserved {
			tokens, _ := rateUsage(result, true)
			finishCapacity(capTicket, capacity.Finish{Tokens: tokens})
		} else {
			finishCapacity(capTicket, capacity.Finish{})
		}
		lease.End()
		// A failure after the provisional header and before the first data frame
		// may move without rewriting the downstream status. The abort budget is
		// separate from the two provisional-move budget entries.
		if !completed && gateway.SwitchableFailure(result, gate, root.Err()) &&
			canSend() && nextCandidate() && !d.isDraining() && root.Err() == nil &&
			(result.ProvisionalAbort() || provisionalSwitches < maxProvisionalSwitches) {
			if e := d.routerStoreFinish(root, out); e != nil {
				d.queue.MarkTelemetryDegraded()
				return local(503, "store_unavailable")
			}
			if !gate.CanSwitch() {
				return local(503, "config_changed")
			}
			if !result.ProvisionalAbort() {
				provisionalSwitches++
			}
			lastResult, lastRealProvider = result, lease.Route.ProviderID
			lastWasImage, lastWasClientRejection = false, false
			d.logProvisionalSwitch(sel, lease.Route.ProviderID, result.ErrorCode)
			if err := advanceAfterProvisionalFailure(lease.Route.ProviderID); err != nil {
				return local(503, "config_changed")
			}
			continue
		}
		state := "failed"
		var effective *configured.Route
		if completed {
			effective = &lastRoute
			state = "not_needed"
			// A different real model is a changed target even on the provider's
			// first send: the binding must not be dropped as a same-target reply.
			if lease.Number > 1 || lease.Route.ProviderID != sel.Route.ProviderID || lease.Route.ModelID != sel.Route.ModelID {
				state = "used"
			}
		}
		returned = stalledCause(attemptCtx, finish(result, effective, state, relayErr != nil, ""))
		var appErr *Error
		if relayErr != nil && prepared.ExpectedStream && result.CommitState.HeadersSent() && result.DownstreamStatus >= 200 && result.DownstreamStatus < 300 && errors.As(returned, &appErr) {
			appErr.abortStream = true
		}
		return returned
	}
}

// realTerminalFailure is the §4.2 real-upstream failure definition used for
// forgetting the hot provider and its cache hold. Local safety exits, a
// cancellation and a committed 200 envelope failure are not real failures.
func realTerminalFailure(result gateway.RelayResult) bool {
	return result.ProvisionalTemporary() || realHTTPRejection(result) || result.ErrorCode == "upstream_connect_failed"
}

// finishCapacityDispatched marks the one instant a capacity ticket becomes a
// real send. It is separate so the just-before-RoundTrip call site is obvious.
func finishCapacityDispatched(ticket *capacity.Ticket) {
	if ticket != nil {
		ticket.Dispatched()
	}
}

// observeFinalize wraps one real outer terminal-finalization call. The store's
// internal SQLite wait is deliberately not measured separately; the elapsed
// value covers the caller's bounded committed write exactly once.
func (d *Dispatcher) observeFinalize(started time.Time) {
	if d == nil || d.store == nil {
		return
	}
	d.store.ObserveOperation(store.OperationFinalizeFailover, time.Since(started))
}

func (d *Dispatcher) retryFinalizeFailover(ctx context.Context, job *session.PendingFinalization) error {
	started := time.Now()
	err := d.router.RetryFinalizeFailover(ctx, job)
	d.observeFinalize(started)
	return err
}

// finalizeCommittedOnce is the bounded committed write shared by the first
// handoff and every metadata-only retry. The frozen job is never rebuilt.
func (d *Dispatcher) finalizeCommittedOnce(queueCtx context.Context, job *session.PendingFinalization) (retained, timedOut bool, err error) {
	ctx, cancel := context.WithTimeout(queueCtx, committedFinalizeWriteTimeout)
	defer cancel()
	started := time.Now()
	retained, err = d.router.FinalizeCommittedOnce(ctx, job)
	d.observeFinalize(started)
	timedOut = err != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded))
	return retained, timedOut, err
}

// finalizeCommitted never waits for the worker. A changed continuation target
// is fenced before enqueue; ordinary same-target successes keep main's
// asynchronous completion behavior without pre-gating healthy tool cycles.
func (d *Dispatcher) finalizeCommitted(sel *session.RequestSelection, f store.FailoverFinalization, finishReason *string) (*session.PendingFinalization, error) {
	job, err := d.router.PrepareFinalizeFailover(sel, f, finishReason)
	if err != nil {
		return nil, err
	}
	write := func(queueCtx context.Context) (retained, timedOut bool, err error) {
		return d.finalizeCommittedOnce(queueCtx, job)
	}
	discard := func() { d.router.DiscardFinalizePending(job) }
	if f.State == "used" {
		// Install before enqueue: no next head may overtake a queued rebind.
		d.router.RetainFinalizePending(job)
		err = d.queue.EnqueueFinalization(job.RequestID(), func(ctx context.Context) error {
			_, _, err := write(ctx)
			return err
		}, discard)
	} else {
		// Counters are created only after a real same-target failure or retry,
		// so a healthy first-write success does not register state.
		var counters *finalizeOutcomeCounts
		countersFor := func() *finalizeOutcomeCounts {
			if counters == nil {
				counters = d.finalizeOutcomeCounters()
			}
			return counters
		}
		writeSameTarget := func(ctx context.Context) error {
			_, timedOut, err := write(ctx)
			if timedOut {
				if value := countersFor(); value != nil {
					value.timeout.Add(1)
				}
			}
			return err
		}
		var abandonedCounted atomic.Bool
		discardRetry := func() {
			d.router.DiscardFinalizePending(job)
			if abandonedCounted.CompareAndSwap(false, true) {
				if value := countersFor(); value != nil {
					value.abandoned.Add(1)
				}
			}
		}
		retry := func(ctx context.Context) error {
			err := writeSameTarget(ctx)
			if err == nil {
				if value := countersFor(); value != nil {
					value.retrySuccess.Add(1)
				}
				return nil
			}
			return err
		}
		// The first attempt is an ordinary terminal write. A failure hands the
		// same frozen metadata to the queue's non-gating retry class, which is
		// bounded and never re-sends the upstream request or closes the gate.
		err = d.queue.EnqueueFinalizationOnce(job.RequestID(), func(ctx context.Context) error {
			writeErr := writeSameTarget(ctx)
			if writeErr == nil {
				return nil
			}
			if store.IsTerminalFinalizationError(writeErr) {
				// The request is already durably terminal without this job's
				// digest, or its record is gone. The exact retry can never
				// succeed: settle the one abandonment here, never open a gate
				// and never let the queue count a failed write as handed off.
				discardRetry()
				return writeErr
			}
			if err := d.queue.EnqueueFinalizationRetry(job.RequestID(), retry, discardRetry); err != nil {
				discardRetry()
				return writeErr
			}
			// A delivered reply whose first terminal write failed is still
			// degraded evidence even when the bounded background retry may
			// recover the row, matching the pre-retry lifetime latch.
			d.queue.MarkTelemetryDegraded()
			return nil
		}, discard)
	}
	if err != nil {
		d.router.DiscardFinalizePending(job)
		return job, err
	}
	return job, nil
}

func (d *Dispatcher) routerStoreFinish(ctx context.Context, out store.AttemptOutcome) error {
	return d.router.FinishAttempt(ctx, out)
}
func (d *Dispatcher) finishFailover(ctx context.Context, w http.ResponseWriter, sel *session.RequestSelection, result gateway.RelayResult, last *store.AttemptOutcome, finalProvider string, effective *configured.Route, state string, dispatchAt *time.Time, retryAfter string, failed bool, privacyPreparation time.Duration, forgetHot bool) error {
	observePrivacyResult(ctx, result)
	finished := d.now().UTC()
	c := completionForRequest(sel, result, dispatchAt, finished)
	// The parent row is not aggregate evidence when attempts exist. With no
	// attempt lease a transport call was impossible, which is a proven false.
	if last == nil {
		c.DispatchStarted = ptrBool(false)
	}
	// Keep every observed wall instant and the logical deadline unchanged.
	// Only the elapsed network/retry metrics exclude local privacy work, including
	// an unsuccessful later preparation after a prior dispatch. Attempt metrics
	// were already recorded against their actual pre-RoundTrip start above.
	if c.DurationMS != nil {
		c.DurationMS = ptrInt64(max(time.Duration(0), result.FinishedAt.Sub(result.StartedAt)-privacyPreparation).Milliseconds())
	}
	if c.TTFTMS != nil && result.FirstSemanticAt != nil {
		c.TTFTMS = ptrInt64(max(time.Duration(0), result.FirstSemanticAt.Sub(result.StartedAt)-privacyPreparation).Milliseconds())
	}
	f := store.FailoverFinalization{Completion: c, FinalAttempt: last, State: state}
	if effective != nil {
		f.EffectiveProvider = ptrString(effective.ProviderID)
		f.EffectiveUpstream = ptrString(effective.UpstreamModel)
	}
	// Terminal metadata has its own bounded persistence barrier, independent of
	// a client closing immediately after receiving the complete reply. A
	// successful committed response uses the non-blocking worker handoff; a
	// changed binding retains a barrier even across temporary write deadlines.
	committedSuccess := result.TerminalState == gateway.TerminalCompleted && result.CommitState == gateway.CommitYes
	var pending *session.PendingFinalization
	var barrierErr error
	if committedSuccess {
		pending, barrierErr = d.finalizeCommitted(sel, f, result.FinishReason)
	} else {
		started := time.Now()
		pending, barrierErr = d.router.FinalizeFailover(context.WithoutCancel(ctx), sel, f, result.FinishReason)
		d.observeFinalize(started)
	}
	if barrierErr != nil {
		// An uncommitted terminal write can time out under a burst of concurrent
		// completions. That is a retryable barrier, not lost telemetry: the
		// session barrier is retained and the completion queue owns the retry.
		// Latch degraded only when no worker accepted the retry (or a committed
		// handoff failed), so a successful recovery does not force a degraded
		// shutdown. A retry that actually fails latches degradation on the queue.
		if committedSuccess || pending == nil {
			d.queue.MarkTelemetryDegraded()
		} else {
			job := pending
			if err := d.queue.EnqueueFinalization(job.RequestID(), func(ctx context.Context) error { return d.retryFinalizeFailover(ctx, job) }, func() { d.router.DiscardFinalizePending(job) }); err != nil {
				d.router.DiscardFinalizePending(job)
				d.queue.MarkTelemetryDegraded()
			}
		}
	}
	// Only the caller knows whether this terminal is a real upstream failure:
	// local() copies the previous attempt's upstream status onto a later local
	// ending, so the result alone cannot decide. The cleanup waits for a
	// successful metadata barrier; a barrier failure turns the delivered
	// terminal into telemetry_unavailable, which is local and must preserve the
	// session's hot provider and cache hold.
	if forgetHot && barrierErr == nil {
		d.router.ForgetAnswered(sel)
	}
	// End's failure flag decides continuation affinity, not whether a client
	// response is written. Use the existing single-path evidence rules for
	// every terminal so ordinary 400/401/409 and read failures stay neutral
	// while 408/429/5xx, connect errors and timeouts follow the failure. A
	// committed success has already delivered its response, so a metadata
	// barrier failure must not turn it into a failed turn.
	endFailed := continuationFailed(result)
	if !committedSuccess {
		endFailed = endFailed || barrierErr != nil
	}
	d.router.End(sel, finished, result.FinishReason, endFailed)
	d.observePrivacy("end")
	d.observePrivacy("telemetry")
	clientTicket(ctx).Finish(c.Status)
	if facts, ok := ctx.Value(requestLogKey{}).(*requestFacts); ok {
		facts.complete(c)
		if result.ErrorField != "" {
			facts.errorField = result.ErrorField
		}
		// Structural attribution is memory-only: it is logged here and never enters
		// the durable completion.
		facts.chatShape = result.ChatShape
		facts.chatToolFrameOrder = result.ChatToolFrameOrder
		facts.inputTransformations = result.InputTransformations
		if result.ThinkingChecked {
			facts.thinkingVerification = result.Thinking.String()
		}
	}
	if barrierErr != nil {
		if !result.CommitState.HeadersSent() && result.ErrorCode != gateway.CodeCancelled && result.ErrorCode != privacy.CodeCanceled && !(d.privacyService != nil && ctx.Err() != nil) {
			_ = d.failClient(w, sel.ClientProtocol, 503, "telemetry_unavailable", sel.RequestID, safeMessage("telemetry_unavailable"))
		}
		return telemetryUnavailable(sel.RequestID)
	}
	if failed {
		status := result.DownstreamStatus
		if status == 0 || !result.CommitState.HeadersSent() && status < 400 {
			status = statusForRelayCode(result.ErrorCode)
		}
		message := relayErrorMessage(result, finalProvider)
		if protocol.IsDecision(sel.ClientProtocol) {
			// Decision replies keep the native status/code vocabulary; the Chat
			// upstream templates are not reused for their client message.
			message = safeMessage(result.ErrorCode)
			if result.ClientMessage != "" {
				message = result.ClientMessage
			}
		}
		if !result.CommitState.HeadersSent() && result.ErrorCode != gateway.CodeCancelled && result.ErrorCode != privacy.CodeCanceled && !(d.privacyService != nil && ctx.Err() != nil) {
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			_ = d.failClient(w, sel.ClientProtocol, status, result.ErrorCode, sel.RequestID, message)
		}
		return &Error{Code: result.ErrorCode, Status: status, Message: message, RequestID: sel.RequestID}
	}
	return nil
}

// upstreamClientTemplate returns the local template for one real HTTP
// rejection, without the provider prefix or redaction. The attempt that owns
// the credential completes both through ClientErrorMessage while its key is
// still in scope; later stages only carry the cleaned string.
func upstreamClientTemplate(result gateway.RelayResult) (string, bool) {
	if result.ErrorCode == gateway.CodeContextLengthExceeded {
		// The template follows the same sanitized status the client receives, so
		// a real 413 keeps its context explanation instead of a generic 413 one.
		return gateway.UpstreamErrorMessage(result.DownstreamStatus, upstream.Failure{Class: upstream.FailureContext}), true
	}
	switch result.ErrorCode {
	case gateway.CodeUpstreamAuthFailed, gateway.CodeUpstreamRejected, gateway.CodeUpstreamRateLimited, gateway.CodeUpstreamUnavailable:
		if realHTTPRejection(result) {
			return gateway.UpstreamErrorMessage(result.UpstreamStatus, result.Failure), true
		}
	}
	return "", false
}

// realHTTPRejection reports a real received non-2xx HTTP status. Local safety
// exits and a 200 protocol/envelope failure have no such status, so they must
// keep their own fixed messages instead of the shared status template.
func realHTTPRejection(result gateway.RelayResult) bool {
	return result.UpstreamStatus != 0 && (result.UpstreamStatus < 200 || result.UpstreamStatus >= 300)
}

func relayErrorMessage(result gateway.RelayResult, provider string) string {
	if result.ClientMessage != "" {
		// The attempt-time boundary already prefixed and redacted this text.
		return result.ClientMessage
	}
	if result.ErrorCode == "internal_error" && result.DownstreamStatus == http.StatusServiceUnavailable {
		// This code/status pair is reserved for the local capacity exit. The
		// previous attempt's real upstream status stays in its audit row but
		// must not replace the fixed resource message.
		return healthRecoveryUnavailableMessage
	}
	if result.ErrorCode == gateway.CodeContextLengthExceeded {
		return gateway.ClientErrorMessage(provider, gateway.UpstreamErrorMessage(result.DownstreamStatus, upstream.Failure{Class: upstream.FailureContext}), nil)
	}
	switch result.ErrorCode {
	case gateway.CodeUpstreamAuthFailed, gateway.CodeUpstreamRejected, gateway.CodeUpstreamRateLimited, gateway.CodeUpstreamUnavailable:
		if realHTTPRejection(result) {
			return gateway.ClientErrorMessage(provider, gateway.UpstreamErrorMessage(result.UpstreamStatus, result.Failure), nil)
		}
	}
	return safeMessage(result.ErrorCode)
}
