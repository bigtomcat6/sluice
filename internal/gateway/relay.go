package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"sluice/internal/decisions"
	"sluice/internal/jsonstrict"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
	"sluice/internal/responsemodel"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

// Stable relay error codes. Callers switch on Code, never on Detail, and Detail
// never contains response content, tool arguments, credentials or session data.
const (
	CodeInvalidRequestID      = "invalid_request_id"
	CodeSSEEventTooLarge      = "sse_event_too_large"
	CodeResponseTooLarge      = "nonstream_response_too_large"
	CodeStreamTruncated       = "stream_truncated"
	CodeStreamFailed          = "stream_failed"
	CodeUpstreamAuthFailed    = "upstream_auth_failed"
	CodeUpstreamRateLimited   = "upstream_rate_limited"
	CodeUpstreamRejected      = "upstream_rejected"
	CodeContextLengthExceeded = "context_length_exceeded"
	CodeUpstreamUnavailable   = "upstream_unavailable"
	CodeUpstreamReadFailed    = "upstream_read_failed"
	CodeUpstreamTimeout       = "upstream_timeout"
	CodeDownstreamWriteFailed = "downstream_write_failed"
	CodeCancelled             = "cancelled"
	CodeTransformFailed       = "transform_failed"
	CodeThinkingNotObserved   = "thinking_not_observed"
	CodeThinkingBufferLimit   = "thinking_verification_buffer_limit"
	// CodeUpstreamProtocolMismatch marks a successful upstream response whose
	// representation does not match the mode the request asked for.
	CodeUpstreamProtocolMismatch = "upstream_protocol_mismatch"
)

// RelayOptions is the frozen relay interface. ProviderID and ReasoningField come
// from the prepared configuration; RedactError removes the dispatch credential
// from client-only upstream error messages. RequestID is the local correlation ID, ExpectedStream
// is the requested mode the successful response representation must match, and
// StartedAt is the pre-RoundTrip instant that opens the timing window.
type RelayOptions struct {
	Carry               *ReasoningCarryResponse
	SensitiveCarry      bool
	ReplayedCarry       bool
	ThinkingRequirement upstream.ThinkingSendRequirement
	ThinkingConfirmed   bool
	// VerifyThinking records proof or decides a pending terminal before commit.
	VerifyThinking func(observation ThinkingObservation, normal bool) (reject bool)
	CommitGate     *CommitGate
	ProviderID     string
	ReasoningField string
	RedactError    func(string) string
	RequestID      string
	ExpectedStream bool
	StartedAt      time.Time
	// PrivacyRestorer is this request's local restoration handle, or nil when
	// privacy masking is off. A non-nil handle enables replacement restoration
	// after shape validation and reasoning mapping; the nil path is unchanged.
	PrivacyRestorer *privacy.Restorer
	// FailureClassifier binds the finite classification rules to this frozen
	// provider configuration. The zero value applies only protocol/status rules.
	FailureClassifier upstream.FailureClassifier
	// OnFirstSemantic, when non-nil, is called synchronously at most once after
	// the first semantic output has been written (and flushed for a stream). It
	// is a progress signal only, never final success.
	OnFirstSemantic func()
	// OnUpstreamFailure, when non-nil, receives the decoded protocol-owned error
	// message of this attempt's bounded failure unit, if one was recognized. It
	// is called synchronously at most once, before Relay returns, and the value
	// is transient memory-only evidence: it must be sanitized and bounded before
	// any detail use, and never persisted, logged, snapshotted or returned to a
	// client. It is not stored on RelayResult.
	OnUpstreamFailure func(string)
	// ClientProtocol and UpstreamProtocol select the native conversion path.
	// Their zero values keep the legacy Chat behavior: both effective protocols
	// default to openai-chat, and a Chat-to-Chat relay still uses the original
	// raw path. A native relay never passes bytes through by protocol identity.
	ClientProtocol   protocol.ID
	UpstreamProtocol protocol.ID
	// SystemOneUpstreamFormat is the saved System One envelope. Empty is the
	// ordinary System One wire; the only other supported value is the
	// Cloudflare Workers AI platform envelope.
	SystemOneUpstreamFormat string
	// DecisionModel and DecisionCapabilities are the frozen target facts a
	// cross-wire decision response needs for answer correlation and model
	// mapping. ClientBody is the original admitted body, never the translated
	// upstream body. They are unused by conversation relays and by the native
	// System One-to-System One path.
	DecisionModel        string
	DecisionCapabilities decisions.Capabilities
	ClientBody           []byte
	// Provisional allows this stream to write its 200 header and buffer every
	// non-semantic frame until the first semantic frame or completion. The
	// dispatcher sets it only while another candidate and an attempt remain.
	// ProvisionalStream is the shared downstream response for this logical
	// request; nil keeps the ordinary first-frame commit.
	Provisional       bool
	ProvisionalStream *ProvisionalStream
	// AbortBeforeSemantic cancels this attempt after the response header and
	// before the first data frame. The reason's error code is reported on the
	// result and never cools the target. A signal after the first data frame is
	// ignored.
	AbortBeforeSemantic <-chan AbortReason
	// AttemptCommit shares the external abort decision with the pre-header
	// dispatcher and watchdog. Direct relays create a token if none is supplied.
	AttemptCommit *AttemptCommit
	// SentBody is the complete effective request body actually sent upstream.
	// It is consulted only for the exact allowlisted sent-field SSE
	// unsupported_parameter veto; the relay never retains, logs or returns it.
	SentBody []byte
}

// RelayError is a relay failure carrying a stable category. It never carries
// response content.
type RelayError struct {
	Code   string
	Detail string
}

func (e *RelayError) Error() string { return "relay " + e.Code + ": " + e.Detail }

func relayErrf(code, format string, args ...any) *RelayError {
	return &RelayError{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// NoteFailureSignals attaches the account-gate-only markers of one complete
// bounded error unit to a result the caller built outside this package's relay
// path. They are memory-only evidence and never change Failure, fallback,
// health or the client message.
func (r *RelayResult) NoteFailureSignals(observation upstream.FailureObservation) {
	if r == nil {
		return
	}
	r.quotaSignal = observation.QuotaSignal
	r.insufficientCredits = observation.InsufficientCredits
}

// RelayResult is the non-content outcome of one relayed response. It never
// retains response content, tool names or tool arguments. T09/T10/T11 consume
// BytesForwarded, FirstByteAt, CommitState, RawUsage, TerminalState,
// UpstreamStatus, DownstreamStatus and the timing bounds; the raw usage bytes
// are normalized by T10, never here.
type RelayResult struct {
	Thinking        ThinkingObservation `json:"-"`
	ThinkingChecked bool                `json:"-"`
	ResponseModel   *responsemodel.Observation
	BytesForwarded  int64
	// FirstByteAt is nil until the first upstream body bytes are observed.
	FirstByteAt *time.Time
	// FirstSemanticAt is nil until non-empty content, mapped reasoning, or a
	// generated tool name/argument is delivered in a choice delta/message. It
	// never counts comments, role/usage frames, IDs, empty strings or nulls.
	FirstSemanticAt *time.Time
	// FirstTextAt is nil until the first non-empty answer text (not reasoning,
	// role, tool or usage) was successfully written and flushed for this
	// streaming attempt. It is independent of AnswerGenerationMS: a later shape
	// or count failure leaves this instant but makes the window nil.
	FirstTextAt *time.Time
	// AnswerGenerationMS is the frozen answer-text window for a certified
	// streaming single-text answer: the monotonic difference between the
	// original FinishedAt and FirstTextAt. Nil is unknown, never zero. It is
	// frozen before any caller rewrites parent/attempt timing coordinates.
	AnswerGenerationMS *int64
	CommitState        CommitState
	RawUsage           json.RawMessage
	// Usage is the native usage projection for this response. Native relays set
	// it even when usage is missing or invalid; RawUsage remains the legacy
	// Chat-compatible raw object.
	Usage *usage.Observation
	// FinishReason is the latest non-null index-zero reason, for memory-only
	// turn observation. It must not be persisted with completion telemetry.
	FinishReason *string
	// TerminalState is the relay-level outcome.
	TerminalState TerminalState
	// UpstreamStatus is the original status returned by the upstream.
	UpstreamStatus int
	// DownstreamStatus is the status written downstream. It equals
	// UpstreamStatus on success and the mapped A13 status for a sanitized
	// upstream failure.
	DownstreamStatus int
	StartedAt        time.Time
	FinishedAt       time.Time
	ErrorCode        string
	// ErrorField is the safe request field of a field-shaped local refusal.
	// It is memory-only: it is logged and never persisted with completion
	// telemetry.
	ErrorField string `json:"-"`
	// Diagnostic is the fixed local cause of the terminal failure. It is a
	// closed token chosen by the failing branch, never an upstream error code,
	// type, message or observed error value. Empty means this relay assigned no
	// cause; only the token may leave the gateway, and the error value and text
	// that led to it are never retained here.
	Diagnostic DiagnosticReason
	// PrivacyRestored counts the canonical replacement strings completed in
	// successfully written output, keyed by replacement (never by an original).
	// It is memory-only request state: it must not be persisted with completion
	// telemetry or published in a global snapshot.
	PrivacyRestored map[string]uint64
	// ChatShape is the finite structural attribution of a rejected chat
	// representation. It carries only stable reason/field/index/state values,
	// never response content, tool IDs, names or arguments. It is memory-only
	// and must not be persisted with completion telemetry.
	ChatShape *ChatShapeDiagnostic `json:"-"`
	// ChatToolFrameOrder is the finite structural attribution of a late
	// meaningful OpenAI Chat tool delta after an earlier non-empty finish on the
	// same choice, separately for upstream ingress and actually emitted egress.
	// It carries only fixed field/finish classes and frame ordinals, never
	// payload, tool identities or arguments. It is memory-only and must not be
	// persisted with completion telemetry.
	ChatToolFrameOrder *ChatToolFrameOrderDiagnostic `json:"-"`
	// InputTransformations lists only the finite reasons a Responses upstream
	// reported for dropping replayed reasoning. It carries no upstream payload
	// or identifiers and is memory-only: it is logged as a diagnostic and must
	// not be persisted with completion telemetry.
	InputTransformations []string `json:"-"`
	// Failure is the finite classification of a rejected response or a
	// recognized error envelope. It never carries text or the observed bytes.
	Failure upstream.Failure
	// ClientMessage is the already-sanitized final client template for this
	// terminal result. The failover dispatcher fills it while the actual
	// attempt still owns its credential, so later persistence/return paths
	// never need the key. Empty means the shared fallback template applies.
	ClientMessage string
	// Recovery is the coverage proven by a verified business success. It is
	// memory-only and never carries the observed bytes.
	Recovery upstream.RecoveryEvidence
	// BusinessSuccess is true only after a normal protocol completion that
	// actually delivered valid business output.
	BusinessSuccess bool
	// Memory-only classification of a bounded error envelope, not its payload
	// or declared status. UpstreamStatus remains the actual HTTP status.
	declaredUpstreamFailure bool
	// quotaEvidence is memory-only proof that a complete upstream quota
	// rejection was classified while no downstream byte had been committed.
	// The sanitized local error then flips CommitState, so this pre-commit fact
	// is what an account-wide gate may act on; it never grants fallback.
	quotaEvidence bool
	// quotaSignal is memory-only proof that a complete 402/429 unit carried one
	// exact structured quota or billing exhaustion marker. It never changes
	// Failure, fallback eligibility, health or the client message; only the
	// account-wide gate reads it, independent of any report percentage.
	quotaSignal bool
	// insufficientCredits is the verified Command Code 400 denial from the
	// official upstream. It is not a machine quota code: only the ambiguous
	// repeated low-quota path may consume it, never fallback or health.
	insufficientCredits bool
	// provisionalFailure is memory-only upstream evidence observed after a
	// provisional 200 header and before any client data frame. It authorizes a
	// switch with T30 cooling when the finite classifier does not veto.
	provisionalFailure bool
	// provisionalAbort is memory-only proof that an external pre-semantic abort
	// canceled this attempt before any data frame. It authorizes a switch
	// without cooling.
	provisionalAbort bool
}

// QuotaEvidence reports a complete upstream quota rejection that was captured
// before the relay wrote any sanitized local error. It is false for a
// post-commit stream error, a truncated or unreadable body, an ordinary rate
// limit and a local error without upstream classification.
func (r RelayResult) QuotaEvidence() bool { return r.quotaEvidence }

// QuotaSignal reports one exact machine-readable quota or billing exhaustion
// marker observed in a complete 402/429 error unit, independently of the
// finite Failure classification. It is memory-only, never a fallback decision,
// and is false for prose, generic exhaustion, unknown codes and every other
// status.
func (r RelayResult) QuotaSignal() bool { return r.quotaSignal }

// InsufficientCredits reports the verified Command Code 400 denial on the
// official upstream. It is memory-only and never a machine quota code.
func (r RelayResult) InsufficientCredits() bool { return r.insufficientCredits }

// ProvisionalSwitchable reports evidence observed during a provisional stream
// that may move to the next candidate. An abort is switchable without cooling;
// upstream stream evidence is switchable with T30 cooling unless the finite
// classifier vetoes it.
func (r RelayResult) ProvisionalSwitchable() bool {
	return r.provisionalFailure || r.provisionalAbort
}

// ProvisionalAbort reports an external pre-semantic abort. The attempt's error
// code is the reason's code and its target must not be cooled.
func (r RelayResult) ProvisionalAbort() bool { return r.provisionalAbort }

// ProvisionalTemporary reports provisional upstream evidence that may move and
// cool T30: the marker is set and the finite classifier did not veto it.
func (r RelayResult) ProvisionalTemporary() bool {
	return r.provisionalFailure && !provisionalVeto(r.Failure)
}

// UpstreamFailure reports a safe relay cause for continuation decisions. It is
// not the generic failed terminal state and is never serialized into telemetry.
func (r RelayResult) UpstreamFailure() bool {
	return r.TerminalState != TerminalCancelled && r.ErrorCode != CodeCancelled && (r.declaredUpstreamFailure || r.ErrorCode == CodeUpstreamTimeout)
}

// Relay forwards one already-dispatched upstream response to one downstream
// response writer. It never chooses a target, resolves credentials, retries or
// falls back: exactly one upstream dispatch is assumed to have happened, and
// the caller owns that single RoundTrip.
//
// options.RequestID is the already-created local request ID (A13) for this
// inbound request. T06 never generates or derives it from context state: T09
// must pass the ID it created, and every pre-commit sanitized error body echoes
// it so the client can correlate the failed request. An empty or invalid ID
// fails before any commit instead of emitting an uncorrelatable response.
//
// options.ExpectedStream is the mode frozen by request preparation. A successful
// response whose media type does not match is rejected before any body byte is
// read or committed. options.StartedAt is the pre-RoundTrip instant; a zero
// value falls back to time.Now() for direct construction.
func Relay(ctx context.Context, w http.ResponseWriter, resp *http.Response, options RelayOptions) (RelayResult, error) {
	return relayWith(ctx, w, resp, options, defaultRelayTimeouts())
}

// relayWith is the production entry point with the timeout bounds injected so
// in-package tests can exercise the timeout paths without waiting minutes. No
// mutable global state exists, mirroring upstream.prepareAt.
func relayWith(ctx context.Context, w http.ResponseWriter, resp *http.Response, options RelayOptions, t relayTimeouts) (RelayResult, error) {
	startedAt := options.StartedAt
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	res := RelayResult{
		UpstreamStatus:   resp.StatusCode,
		DownstreamStatus: resp.StatusCode,
		CommitState:      CommitNo,
		TerminalState:    TerminalFailed,
		StartedAt:        startedAt,
	}
	if options.CommitGate != nil {
		res.CommitState = options.CommitGate.State()
	}
	if !validRequestID(options.RequestID) {
		res.ErrorCode = CodeInvalidRequestID
		res.Diagnostic = DiagnosticUnknown
		res.FinishedAt = time.Now()
		return res, relayErrf(CodeInvalidRequestID, "local request id is empty or invalid")
	}
	mapping := upstream.ReasoningMapping{UpstreamField: options.ReasoningField, LocalField: upstream.LocalReasoningField}
	if mapping.UpstreamField == "" {
		mapping.UpstreamField = upstream.LocalReasoningField
	}
	if resp.Body == nil {
		res.ErrorCode = CodeUpstreamReadFailed
		res.Diagnostic = DiagnosticUnknown
		res.FinishedAt = time.Now()
		return res, relayErrf(CodeUpstreamReadFailed, "upstream response has no body")
	}
	run := &relayRun{
		ctx:                     ctx,
		w:                       w,
		resp:                    resp,
		requestID:               options.RequestID,
		expectedStream:          options.ExpectedStream,
		providerID:              options.ProviderID,
		redactError:             options.RedactError,
		mapping:                 mapping,
		transform:               mapping.UpstreamField != mapping.LocalField,
		t:                       t,
		committer:               newCommitter(w),
		res:                     res,
		classifier:              options.FailureClassifier,
		onFirstSemantic:         options.OnFirstSemantic,
		onUpstreamFailure:       options.OnUpstreamFailure,
		answer:                  newAnswerTiming(),
		thinking:                thinkingVerification{requirement: options.ThinkingRequirement, pending: options.ThinkingRequirement == upstream.ThinkingSendRequired && !options.ThinkingConfirmed, verify: options.VerifyThinking},
		provisional:             options.ProvisionalStream,
		provisionalOn:           options.Provisional && options.ProvisionalStream != nil,
		abortCh:                 options.AbortBeforeSemantic,
		sentBody:                options.SentBody,
		systemOneUpstreamFormat: options.SystemOneUpstreamFormat,
		decisionModel:           options.DecisionModel,
		decisionCapabilities:    options.DecisionCapabilities,
		clientBody:              append([]byte(nil), options.ClientBody...),
	}
	if err := run.bindProtocols(options); err != nil {
		run.res.ErrorCode = CodeTransformFailed
		run.res.Diagnostic = DiagnosticUnknown
		run.res.FinishedAt = time.Now()
		return run.res, err
	}
	run.committer.gate = options.CommitGate
	run.committer.ctx = ctx
	run.committer.token = options.AttemptCommit
	if run.committer.token == nil && options.CommitGate != nil && options.AbortBeforeSemantic != nil {
		run.committer.token = options.CommitGate.NewAttempt()
	}
	if options.PrivacyRestorer != nil {
		run.restorer = options.PrivacyRestorer
		// A restoration stream may retain candidate tails and therefore change
		// when user-visible text is actually written. The restoration adapters
		// reject the window only if one withholds the first answer text; a
		// restoration that emits the first content fragment in its source event
		// keeps the delivery timing provable.
		if options.ExpectedStream {
			run.privacy = newPrivacyStream(options.PrivacyRestorer)
		}
	}
	if !options.ExpectedStream {
		// A non-stream response is delivered whole: there is no first delivered
		// text instant and no delivery window.
		run.answer.rejectShape()
	}
	return run.execute()
}

// validRequestID accepts the local request ID T09 created: a bounded, nonempty
// printable-ASCII token. Anything else fails before commit so no uncorrelatable
// response is written, and the error detail never echoes the raw value.
func validRequestID(id string) bool {
	if id == "" || len(id) > MaxRequestIDBytes {
		return false
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

// relayRun holds one in-flight relay. It buffers at most one SSE frame.
type relayRun struct {
	ctx             context.Context
	w               http.ResponseWriter
	resp            *http.Response
	requestID       string
	expectedStream  bool
	providerID      string
	redactError     func(string) string
	mapping         upstream.ReasoningMapping
	transform       bool
	t               relayTimeouts
	privacy         *privacyStream
	restorer        *privacy.Restorer
	classifier      upstream.FailureClassifier
	onFirstSemantic func()
	// onUpstreamFailure is the caller's transient sink for one decoded protocol
	// error message. The message never enters RelayResult.
	onUpstreamFailure func(string)
	// Native conversion state. native is false for the legacy Chat-to-Chat raw
	// path, including an explicit pair of openai-chat options.
	clientID        protocol.ID
	upstreamID      protocol.ID
	native          bool
	nativeMediaType string
	// systemOneUpstreamFormat is the saved decision envelope. Empty is the
	// ordinary System One wire; Cloudflare unwraps the platform result before
	// ordinary answer validation.
	systemOneUpstreamFormat string
	decisionModel           string
	decisionCapabilities    decisions.Capabilities
	clientBody              []byte

	res             RelayResult
	pendingRecovery upstream.RecoveryEvidence
	businessOutput  bool
	committer       *committer
	idle            *time.Timer
	idleFired       *atomic.Bool
	totalFired      *atomic.Bool
	// answer is this attempt's memory-only answer-text authentication. Shape,
	// first-text timing and the same-observation reasoning audit are reset for
	// every relay run.
	answer answerTiming
	// frameOrder is passive structural evidence for the legacy Chat relay. It
	// never affects validation, transformation, forwarding or timing.
	frameOrder     chatToolFrameOrderState
	thinking       thinkingVerification
	carry          *ReasoningCarryResponse
	sensitiveCarry bool
	replayedCarry  bool
	// Provisional state for this attempt. held frames are never semantic; the
	// first semantic frame or completion flushes them after the gate flips.
	provisional   *ProvisionalStream
	provisionalOn bool
	abortCh       <-chan AbortReason
	sentBody      []byte
	heldFrames    []heldProvisionalFrame
	heldBytes     int
}

type heldProvisionalFrame struct {
	frame    privacyFrame
	restored bool
}

// bindProtocols freezes the effective client and upstream protocols for this
// relay. The zero option pair remains the legacy Chat path.
func (r *relayRun) bindProtocols(options RelayOptions) error {
	r.carry, r.replayedCarry = options.Carry, options.ReplayedCarry
	r.sensitiveCarry = options.SensitiveCarry || options.ReplayedCarry || options.Carry != nil
	client, upstreamID := options.ClientProtocol, options.UpstreamProtocol
	if client == "" {
		client = protocol.OpenAIChat
	}
	if upstreamID == "" {
		upstreamID = protocol.OpenAIChat
	}
	clientDescriptor, clientOK := protocol.Lookup(client)
	upstreamDescriptor, upstreamOK := protocol.Lookup(upstreamID)
	if !clientOK || !upstreamOK {
		return relayErrf(CodeTransformFailed, "relay protocol is not registered")
	}
	// Decision protocols never enter the conversation conversion path and have
	// no stream representation. Any four-wire pairing is a complete non-stream
	// JSON exchange; the same-wire System One pair keeps its native Go path.
	decision := clientDescriptor.Family == protocol.FamilyDecision || upstreamDescriptor.Family == protocol.FamilyDecision
	if decision {
		if clientDescriptor.Family != protocol.FamilyDecision || upstreamDescriptor.Family != protocol.FamilyDecision {
			return relayErrf(CodeTransformFailed, "conversation and decision protocols cannot be relayed")
		}
		if r.expectedStream {
			return relayErrf(CodeTransformFailed, "decision protocols do not support streaming")
		}
	}
	r.clientID, r.upstreamID = client, upstreamID
	r.native = client != protocol.OpenAIChat || upstreamID != protocol.OpenAIChat
	if !r.native {
		return nil
	}
	r.nativeMediaType = "application/json"
	if r.expectedStream {
		r.nativeMediaType = clientDescriptor.StreamContentType
	}
	return nil
}

// provisionalHolding reports the state where non-semantic upstream output is
// withheld and our own keepalive replaces upstream comments.
func (r *relayRun) provisionalHolding() bool {
	return r.committer.gate != nil && r.committer.gate.State() == CommitProvisional
}

// sseCommentEvent reports one comment-only SSE event (no data field), including
// an upstream ping written as a comment. A data event never matches.
func sseCommentEvent(ev Event) bool {
	return len(bytes.TrimSpace(ev.Data)) == 0 && bytes.HasPrefix(bytes.TrimSpace(ev.Raw), []byte(":"))
}

// headersSent reports a fixed downstream status: a provisional header written
// by this or an earlier attempt. The shared gate is authoritative when present;
// its mutex makes the abort watcher read safe.
func (r *relayRun) headersSent() bool {
	if r.committer.gate != nil {
		return r.committer.gate.HeadersSent()
	}
	return r.committer.state.HeadersSent()
}

// clientSawData reports the first data frame of this downstream response.
func (r *relayRun) clientSawData() bool {
	if r.committer.gate != nil {
		return r.committer.gate.ClientSawData()
	}
	return r.committer.state == CommitYes
}

// abortBeforeData records one external pre-semantic abort and reports whether
// it won against the first data frame. The gate transition is the only
// authority: once a data frame committed, the abort loses and the caller must
// not close the body.
func (r *relayRun) abortBeforeData(code string) bool {
	return r.committer.token != nil && r.committer.token.TryAbortBeforeData(AbortReason{ErrorCode: code})
}

func (r *relayRun) pendingAbortCode() string {
	return r.committer.token.AbortCode()
}

// startProvisional writes the validated 200 header and arms the shared
// keepalive before the first body byte is read. It is a no-op for an attempt
// that already inherits a provisional header.
func (r *relayRun) startProvisional() bool {
	if r.provisional == nil || !r.expectedStream || !provisionalClient(r.clientID) || r.native && protocol.IsDecision(r.clientID) {
		return false
	}
	// Thinking verification may still reject the response locally. The header
	// is written only once its buffered proof is released, so a rejected zero
	// reasoning terminal can still keep its local 502.
	if r.thinking.pending {
		return false
	}
	if r.headersSent() {
		return true
	}
	if r.ctx.Err() != nil {
		return false
	}
	header := make(http.Header)
	copyResponseHeaders(header, r.resp)
	if r.native && r.nativeMediaType != "" {
		header.Set("Content-Type", r.nativeMediaType)
	}
	if !r.provisional.startProvisional(header, r.committer.token) {
		return false
	}
	r.res.DownstreamStatus = http.StatusOK
	r.committer.markProvisional()
	return true
}

// failAbort reports one external pre-semantic abort without writing any
// downstream data or error frame. The dispatcher may still switch.
func (r *relayRun) failAbort(code string) (RelayResult, error) {
	r.res.TerminalState = TerminalFailed
	r.res.ErrorCode = code
	r.res.Diagnostic = DiagnosticCancel
	r.res.provisionalAbort = true
	r.res.provisionalFailure = false
	r.res.Failure = upstream.Failure{}
	return r.finish(relayErrf(code, "attempt aborted before the first semantic frame"))
}

// heldProvisionalCharged checks one non-semantic frame against the same 32 MiB
// bound as a complete non-stream body. The charge includes a fixed per-frame
// cost: the held slice entry, the copied frame header and the allocator minimum
// for Raw. Without it millions of tiny frames could hide under the byte bound.
func (r *relayRun) heldProvisionalCharged(frame privacyFrame) bool {
	return r.heldBytes+heldProvisionalFrameCost(frame) <= MaxNonStreamResponseBytes
}

// heldProvisionalFrameCost is the retained-memory charge of one buffered
// non-semantic frame, including its fixed per-frame and allocator overhead.
func heldProvisionalFrameCost(frame privacyFrame) int {
	cost := max(len(frame.Raw), cap(frame.Raw)) + heldProvisionalFrameOverhead
	if len(frame.Restored) != 0 {
		cost += 64
		for key := range frame.Restored {
			cost += len(key) + 16
		}
	}
	return cost
}

// heldProvisionalFrameOverhead bounds the slice entry, the copied frame header
// and the smallest allocator size class of one tiny Raw buffer. Two objects are
// retained per frame: the heldProvisionalFrame entry (48 bytes) and its share of
// the append-grown backing array plus the Raw allocation.
const heldProvisionalFrameOverhead = 256

// holdProvisional buffers one non-semantic frame until the first semantic frame
// or completion. The bounded buffer flushes everything, including this frame,
// by committing the response first. It reports whether the frame is still held.
func (r *relayRun) holdProvisional(frame privacyFrame, restored bool) (bool, error) {
	if r.committer.gate == nil || r.committer.gate.State() != CommitProvisional {
		return false, nil
	}
	if !frame.Semantic && r.heldProvisionalCharged(frame) {
		cost := heldProvisionalFrameCost(frame)
		copied := frame
		copied.Raw = append([]byte(nil), frame.Raw...)
		if len(frame.Restored) != 0 {
			copied.Restored = make(map[string]uint64, len(frame.Restored))
			for key, count := range frame.Restored {
				copied.Restored[key] = count
			}
		}
		r.heldFrames = append(r.heldFrames, heldProvisionalFrame{frame: copied, restored: restored})
		r.heldBytes += cost
		return true, nil
	}
	return false, r.flushProvisional()
}

// flushProvisional commits the shared response before the first buffered data
// frame and writes the buffered frames in their original order.
func (r *relayRun) flushProvisional() error {
	if len(r.heldFrames) == 0 {
		return nil
	}
	if err := r.commit(); err != nil {
		return err
	}
	frames := r.heldFrames
	r.heldFrames, r.heldBytes = nil, 0
	for _, held := range frames {
		if err := r.emitHeldFrame(held); err != nil {
			return err
		}
	}
	return nil
}

// emitHeldFrame is the already-committed write of one non-semantic buffered
// frame. It keeps the answer-text, restored-count and frame-order accounting of
// a directly written frame.
func (r *relayRun) emitHeldFrame(held heldProvisionalFrame) error {
	if held.restored {
		return r.emitPrivacyFrame(held.frame)
	}
	n, err := r.writeStreamFrameCount(held.frame.Raw)
	if r.native || err == nil {
		r.res.BytesForwarded += int64(n)
	}
	if err != nil {
		return err
	}
	r.markAnswerText(held.frame.AnswerText)
	if !r.native {
		r.frameOrder.observeEgress(held.frame.Raw)
	}
	r.addPrivacyRestored(held.frame.Restored)
	return nil
}

// markProvisionalFailure records upstream evidence only while the response is
// still provisional. A client data frame, a cancellation or a local deadline
// never becomes switchable evidence.
func (r *relayRun) markProvisionalFailure() {
	if r.committer.gate != nil && r.committer.gate.State() == CommitProvisional {
		r.res.provisionalFailure = true
	}
}

// vetoSentFieldSSE uses only this error unit and the actual sent body, not
// prose, to preserve the request-shaped veto in either Chat relay path.
func (r *relayRun) vetoSentFieldSSE(data []byte) {
	signal := upstream.SSEUnknownField(data)
	if !signal.IsZero() && upstream.BodyCarriesFieldAt(r.sentBody, signal) {
		r.res.Failure = upstream.Failure{Class: upstream.FailureRequest, Evidence: upstream.EvidenceChatProtocol}
	}
}

func (r *relayRun) execute() (result RelayResult, err error) {
	body := r.resp.Body
	var closeOnce sync.Once
	closeBody := func() { closeOnce.Do(func() { _ = body.Close() }) }

	watchDone := make(chan struct{})
	watchExited := make(chan struct{})
	var terminalCh <-chan struct{}
	if r.provisional != nil {
		terminalCh = r.provisional.TerminalCh()
	}
	go func() {
		defer close(watchExited)
		select {
		case <-r.ctx.Done():
			closeBody()
		case <-terminalCh:
			// A keepalive write or flush failure already broke this downstream
			// response. Close the upstream body so the pending read wakes and
			// the attempt ends without switching or cooling.
			closeBody()
		case <-watchDone:
		}
	}()
	defer func() { close(watchDone); <-watchExited }()
	defer closeBody()
	defer r.stopTimers()

	r.idleFired = &atomic.Bool{}
	r.totalFired = &atomic.Bool{}
	if r.t.idle > 0 {
		r.idle = time.AfterFunc(r.t.idle, func() {
			r.idleFired.Store(true)
			closeBody()
		})
	}
	if r.t.total > 0 {
		total := time.AfterFunc(r.t.total, func() {
			r.totalFired.Store(true)
			closeBody()
		})
		defer total.Stop()
	}

	// One external pre-semantic abort may arrive while this attempt reads the
	// upstream. It closes the body before the first data frame; after that the
	// signal is ignored and the normal stream continues.
	abortStop := make(chan struct{})
	if r.abortCh != nil && r.committer.token != nil {
		exited := make(chan struct{})
		go func() {
			defer close(exited)
			select {
			case reason, ok := <-r.abortCh:
				if ok && r.abortBeforeData(reason.ErrorCode) {
					closeBody()
				}
			case <-abortStop:
			}
		}()
		defer func() {
			close(abortStop)
			<-exited
			if !result.ProvisionalAbort() && !r.downstreamTerminal() {
				if code := r.pendingAbortCode(); code != "" {
					result, err = r.failAbort(code)
				}
			}
		}()
	}

	// A System One decision relay has no compatible privacy profile. A non-nil
	// restorer is an incompatible preparation and must fail closed before any
	// upstream body byte is read, including the non-2xx classification body:
	// status text or a provider error envelope never becomes decision failure
	// evidence. Conversation relays keep their existing restoration and error
	// order.
	if protocol.IsDecision(r.clientID) && protocol.IsDecision(r.upstreamID) && (r.restorer != nil || r.privacy != nil) {
		return r.failPrivacy()
	}

	// A non-2xx upstream response is classified before any commit so the raw
	// provider error body and headers can never reach the client. T09 cannot
	// remap a response that T06 has already committed.
	if r.resp.StatusCode < 200 || r.resp.StatusCode >= 300 {
		return r.failUpstreamStatus()
	}

	// A successful response must represent the mode the request asked for. The
	// check runs before any body byte is read or committed, so a mismatched
	// provider payload can never reach the client or the error value. A native
	// upstream must match its own framing content type; the protocol is frozen
	// in the options and is never inferred from this header.
	if !r.contentTypeMatches(r.resp.Header.Get("Content-Type")) {
		return r.failProtocolMismatch()
	}

	// An abort queued while the upstream response was awaited wins before any
	// downstream header or body byte.
	if code := r.pendingAbortCode(); code != "" {
		return r.failAbort(code)
	}
	if r.provisionalOn {
		if !r.startProvisional() {
			if r.provisional.Terminal() {
				// The provisional header flush failed: the downstream
				// connection is broken, so this is not a switchable failure.
				return r.fail(CodeDownstreamWriteFailed, "downstream provisional header write failed")
			}
			if r.committer.gate != nil && !r.committer.gate.CanSwitch() {
				// The stalled watchdog won the header race; keep the existing
				// cancel/commit-denied classification.
				return r.commitDenied()
			}
		}
	}
	if r.headersSent() && !r.clientSawData() {
		r.res.DownstreamStatus = http.StatusOK
	}

	if r.native {
		if r.clientID == protocol.SystemOne && r.upstreamID == protocol.SystemOne {
			return r.systemOneNonStream()
		}
		if protocol.IsDecision(r.clientID) && protocol.IsDecision(r.upstreamID) {
			return r.decisionNonStream()
		}
		if r.expectedStream {
			return r.nativeStream()
		}
		return r.nativeNonStream()
	}
	if r.expectedStream {
		return r.stream()
	}
	return r.nonStream()
}

// contentTypeMatches reports whether a successful response media type matches
// the requested mode and, for native protocols, the frozen upstream framing.
func (r *relayRun) contentTypeMatches(header string) bool {
	expected := "application/json"
	if r.expectedStream {
		expected = "text/event-stream"
		if r.native {
			if descriptor, ok := protocol.Lookup(r.upstreamID); ok {
				expected = descriptor.StreamContentType
			}
		}
	}
	return mediaTypeMatches(expected, header)
}

// mediaTypeMatches reports whether a successful response media type matches the
// expected representation. Media type parameters such as charset are ignored.
func mediaTypeMatches(expected, header string) bool {
	mediaType, _, err := mime.ParseMediaType(header)
	if err != nil {
		return false
	}
	return mediaType == expected
}

func (r *relayRun) stopTimers() {
	if r.idle != nil {
		r.idle.Stop()
	}
}

// onUpstreamBytes records the first received upstream byte and keeps the idle
// bound alive on any byte, including partial frames and keep-alive bytes. The
// total and per-event bounds are unaffected.
func (r *relayRun) onUpstreamBytes(int) {
	if r.res.FirstByteAt == nil {
		now := time.Now()
		r.res.FirstByteAt = &now
	}
	if r.idle != nil {
		r.idle.Reset(r.t.idle)
	}
}

// finish copies the live commit state and closes the timing window.
func (r *relayRun) finish(err error) (RelayResult, error) {
	r.res.CommitState = r.committer.state
	if r.committer.gate != nil {
		r.res.CommitState = r.committer.gate.State()
	}
	r.res.FinishedAt = time.Now()
	r.res.ThinkingChecked = r.thinking.requirement == upstream.ThinkingSendRequired && (r.res.TerminalState == TerminalCompleted || r.res.ErrorCode == CodeThinkingNotObserved)
	r.res.ChatToolFrameOrder = r.frameOrder.diagnostic()
	r.freezeAnswerWindow()
	return r.res, err
}

// freezeAnswerWindow publishes the attempt-local answer timing once, at the
// original relay FinishedAt and before any caller rewrites parent or attempt
// coordinates. FirstTextAt is the actually delivered first answer text and can
// survive a later failure; AnswerGenerationMS is retained only for a normally
// completed, shape-certified stream whose final counts match the last
// same-observation reasoning pair.
func (r *relayRun) freezeAnswerWindow() {
	if !r.answer.firstTextAt.IsZero() {
		at := r.answer.firstTextAt
		r.res.FirstTextAt = &at
	}
	if r.res.TerminalState != TerminalCompleted || r.res.Usage == nil {
		return
	}
	r.res.AnswerGenerationMS = r.answer.window(r.res.FinishedAt, *r.res.Usage)
}

// markAnswerText records the first non-empty answer text only after the
// corresponding stream frame was written and flushed successfully.
func (r *relayRun) markAnswerText(delivered bool) {
	if !delivered {
		return
	}
	r.answer.markText(time.Now())
}

func (r *relayRun) complete() (RelayResult, error) {
	r.res.TerminalState = TerminalCompleted
	r.res.ErrorCode = ""
	if r.businessOutput {
		r.res.BusinessSuccess = true
		r.res.Recovery = r.pendingRecovery
	}
	return r.finish(nil)
}

func (r *relayRun) fail(code, detail string) (RelayResult, error) {
	r.res.TerminalState = TerminalFailed
	r.res.ErrorCode = code
	if r.res.Diagnostic == "" {
		// A failed result always carries a token from the closed vocabulary;
		// unknown is the honest fallback when the branch has no specific cause.
		r.res.Diagnostic = DiagnosticUnknown
	}
	return r.finish(relayErrf(code, "%s", detail))
}

func (r *relayRun) cancel(detail string) (RelayResult, error) {
	r.res.TerminalState = TerminalCancelled
	r.res.ErrorCode = CodeCancelled
	r.res.Diagnostic = DiagnosticCancel
	return r.finish(relayErrf(CodeCancelled, "%s", detail))
}

func (r *relayRun) commitDenied() (RelayResult, error) {
	if r.ctx.Err() != nil {
		if errors.Is(r.ctx.Err(), context.DeadlineExceeded) {
			r.res.DownstreamStatus = http.StatusGatewayTimeout
		}
		return r.readFailure(r.ctx.Err())
	}
	return r.cancel("first header commit denied")
}

func (r *relayRun) downstreamTerminal() bool {
	return r.provisional != nil && r.provisional.Terminal()
}

func (r *relayRun) streamInterrupted() bool {
	return r.ctx.Err() != nil || r.idleFired.Load() || r.totalFired.Load() || r.downstreamTerminal() || r.pendingAbortCode() != ""
}

// readFailure classifies the cause that closed the body before inspecting the
// read error (which may be just EOF). Never retain the raw transport error.
func (r *relayRun) readFailure(err error) (RelayResult, error) {
	if r.downstreamTerminal() {
		// The keepalive write/flush already failed. The downstream connection
		// is broken: never switch, never cool, and end the response quietly.
		return r.fail(CodeDownstreamWriteFailed, "downstream keepalive write failed")
	}
	if code := r.pendingAbortCode(); code != "" {
		return r.failAbort(code)
	}
	if r.ctx.Err() != nil {
		if errors.Is(r.ctx.Err(), context.DeadlineExceeded) {
			r.res.Diagnostic = DiagnosticTimeout
			return r.fail(CodeUpstreamTimeout, "stream lifetime exceeded")
		}
		return r.cancel("downstream context cancelled")
	}
	if r.idleFired.Load() || r.totalFired.Load() {
		r.res.Diagnostic = DiagnosticTimeout
		// Only the idle bound proves upstream silence. The request-wide total
		// deadline leaves no safe continuation.
		if r.idleFired.Load() && !r.totalFired.Load() {
			r.markProvisionalFailure()
		}
		return r.fail(CodeUpstreamTimeout, "upstream exceeded the idle or total bound")
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout() {
		r.res.Diagnostic = DiagnosticTimeout
		r.markProvisionalFailure()
		return r.fail(CodeUpstreamTimeout, "upstream body read timed out")
	}
	r.markProvisionalFailure()
	return r.fail(CodeUpstreamReadFailed, "upstream body read failed")
}

// writeFailure classifies a downstream write failure after the commit point.
func (r *relayRun) writeFailure() (RelayResult, error) {
	if r.downstreamTerminal() {
		return r.fail(CodeDownstreamWriteFailed, "downstream keepalive write failed")
	}
	if code := r.pendingAbortCode(); code != "" {
		return r.failAbort(code)
	}
	if r.ctx.Err() != nil {
		if errors.Is(r.ctx.Err(), context.DeadlineExceeded) {
			r.res.Diagnostic = DiagnosticTimeout
			return r.fail(CodeUpstreamTimeout, "stream lifetime exceeded during write")
		}
		return r.cancel("downstream context cancelled during write")
	}
	if r.idleFired.Load() || r.totalFired.Load() {
		r.res.Diagnostic = DiagnosticTimeout
		return r.fail(CodeUpstreamTimeout, "downstream write exceeded the bound")
	}
	return r.fail(CodeDownstreamWriteFailed, "downstream write failed")
}

// stream relays an SSE body event by event. It commits only when the first
// event is ready to be written, and it never synthesizes [DONE].
func (r *relayRun) stream() (RelayResult, error) {
	scanner := newEventScanner(r.thinkingBodyReader(), MaxSSEEventBytes, r.onUpstreamBytes)
	toolIdentity := newChatToolIdentityState()
	for {
		ev, err := scanner.next()
		if r.streamInterrupted() {
			return r.readFailure(err)
		}
		switch {
		case errors.Is(err, errThinkingBufferLimit):
			return r.failThinkingBuffer()
		case err == io.EOF:
			r.res.Diagnostic = DiagnosticStream
			r.markProvisionalFailure()
			return r.fail(CodeStreamTruncated, "stream ended without a normal terminal marker")
		case errors.Is(err, ErrTruncatedEvent):
			r.res.Diagnostic = DiagnosticStream
			r.markProvisionalFailure()
			return r.fail(CodeStreamTruncated, "stream ended inside an unterminated event")
		case errors.Is(err, ErrEventTooLarge):
			r.res.Diagnostic = DiagnosticStream
			return r.fail(CodeSSEEventTooLarge, "sse event exceeds the fixed limit")
		case err != nil:
			return r.readFailure(err)
		}
		// Diagnostic only: observe the upstream data event before validation.
		// A rejected frame is still ingress evidence; it is never forwarded.
		done := ev.IsDone()
		if !done {
			r.frameOrder.ingress.observe(ev.Data, false)
		}

		// Validate the complete frame, including comments/IDs/extensions and DONE,
		// before classification or forwarding.
		if !utf8.Valid(ev.Raw) {
			r.recordChatShape(chatShapeRejected(chatShapeReasonFrameInvalidUTF8), chatShapeStageStream)
			return r.failChatShape()
		}
		// An upstream error frame is classified before it can be written. If
		// nothing was committed yet, replace it with a sanitized local error;
		// after valid frames, keep only those and terminate without forwarding
		// the error payload or synthesizing DONE.
		if isErrorEvent(ev) {
			r.res.Diagnostic = DiagnosticUpstreamStream
			r.res.declaredUpstreamFailure = declaredStreamFailure(ev.Data)
			r.res.Failure = r.classifier.ClassifyErrorEnvelope(upstream.EnvelopeSSE, r.resp.StatusCode, ev.Data)
			if message, ok := upstream.ExtractUpstreamErrorMessage(ev.Data); ok {
				r.reportUpstreamFailure(message)
			}
			if !r.headersSent() {
				return r.failStreamLocally()
			}
			if !r.clientSawData() {
				r.vetoSentFieldSSE(ev.Data)
				// A provisional response may still move. The classifier veto is
				// checked by the shared dispatcher predicate; the error payload
				// is never written downstream.
				r.markProvisionalFailure()
				return r.fail(CodeStreamFailed, "upstream reported a stream error before the first data frame")
			}
			return r.fail(CodeStreamFailed, "upstream reported a stream error after the response was committed")
		}
		partsNormalized := false
		if done {
			r.frameOrder.ingress.observe(ev.Data, true)
		} else if len(bytes.Trim(ev.Data, " \t\r\n")) > 0 {
			// Content arrays carrying only text/thinking parts are rewritten to
			// canonical strings before shape validation, restoration, timing or
			// forwarding. An unchanged frame keeps its original bytes.
			normalized, changed, nerr := protocol.NormalizeChatContentParts(ev.Data, true, r.mapping.UpstreamField)
			if nerr != nil {
				r.recordChatShape(chatShapeRejectedField(chatShapeReasonContentInvalid, "content", nil, true), chatShapeStageStream)
				return r.failChatShape()
			}
			if changed {
				partsNormalized = true
				ev.Data = normalized
				ev.Raw = replaceDataLines(ev.Raw, normalized)
				if len(ev.Raw) > MaxSSEEventBytes {
					return r.fail(CodeSSEEventTooLarge, "normalized sse event exceeds the fixed limit")
				}
			}
			if err := validateChatResponseState(ev.Data, true, toolIdentity); err != nil {
				r.recordChatShape(err, chatShapeStageStream)
				return r.failChatShape()
			}
			r.observeResponseModel(ev.Data)
		}

		content, reasoning := containerEligibility(ev.Data, r.mapping, "delta")
		toolOutput := toolSemanticOutput(ev.Data, "delta")
		// A refusal is answer evidence for a normal finish, but it is not
		// semantic output: it must not change provisional/TTFT behavior.
		answerOrTool := content || toolOutput || chatRefusal(ev.Data, "delta")
		r.thinking.answerOrTool = r.thinking.answerOrTool || answerOrTool
		semantic := !done && (content || toolOutput || reasoning)
		if semantic {
			r.recordRecovery(ev.Data)
		}
		// The answer-text classification is read from the normalized upstream delta,
		// before the reasoning mapping, restoration and encoding. A tool call or
		// an unsupported shape disqualifies the delivery window even when it is
		// never visible in the converted bytes.
		answer := inspectChatAnswer(ev.Data, r.mapping)
		r.answer.observe(answer)

		out := ev.Raw
		data := ev.Data
		if r.transform {
			transformed, changed, terr := transformEvent(ev.Data, r.mapping)
			if terr != nil {
				return r.failTransform()
			}
			if changed {
				out = replaceDataLines(ev.Raw, transformed)
				if partsNormalized && len(out) > MaxSSEEventBytes {
					return r.fail(CodeSSEEventTooLarge, "normalized sse event exceeds the fixed limit")
				}
				data = transformed
			}
		}
		r.observeFinish(ev.Data)
		if !done && len(bytes.TrimSpace(ev.Data)) != 0 {
			r.observeUsage(ev.Data)
		}
		// Upstream comments and pings are not forwarded while provisional; the
		// shared 15-second keepalive replaces them. After the first data frame
		// their existing forwarding behavior resumes.
		if r.provisionalHolding() && sseCommentEvent(ev) {
			continue
		}

		if r.privacy != nil {
			// Restoration runs after the shape check and the reasoning mapping
			// and before any commit/write: it reframes one upstream event into
			// bounded output frames and reports each frame's own eligibility and
			// completed replacement counts.
			restored := ev
			restored.Raw, restored.Data = out, data
			r.privacy.setSemanticEligibility(ev.Data, r.mapping)
			if err := r.privacy.push(restored, func(frame privacyFrame) error {
				return r.sendThinkingFrame(frame, true)
			}); err != nil {
				switch {
				case errors.Is(err, errThinkingBufferLimit):
					return r.failThinkingBuffer()
				case errors.Is(err, errPrivacyWrite):
					return r.writeFailure()
				case errors.Is(err, errChatShape):
					r.recordChatShape(chatShapeRejected(chatShapeReasonPrivacyRestore), chatShapeStageStream)
					return r.failChatShape()
				default:
					// Restoration failure: after commit this records only the
					// failed, already-committed state (no second body, no DONE).
					return r.failPrivacy()
				}
			}
			if r.privacy.firstTextDeferred {
				// The first content fragment was withheld as a candidate tail,
				// so the delivered first-text instant is later than its source
				// event and the window cannot be certified.
				r.answer.rejectShape()
			}
		} else if err := r.sendThinkingFrame(privacyFrame{Raw: out, Semantic: semantic, AnswerText: answer.text}, false); err != nil {
			if errors.Is(err, errThinkingBufferLimit) {
				return r.failThinkingBuffer()
			}
			return r.writeFailure()
		}

		if !done && len(bytes.TrimSpace(ev.Data)) != 0 {
			r.observeThinking(reasoning)
		}
		if done && r.rejectThinkingTerminal() {
			return r.failThinkingNotObserved()
		}
		if r.thinking.pending && (done || r.res.Thinking == ThinkingObserved) {
			if err := r.releaseThinkingFrames(); err != nil {
				return r.writeFailure()
			}
		}
		if done {
			if err := r.flushProvisional(); err != nil {
				return r.writeFailure()
			}
			return r.complete()
		}
	}
}

// reportUpstreamFailure hands one decoded protocol error message to the
// caller's transient sink. It never retains the value on the relay result or in
// any persisted, logged or client-visible structure.
func (r *relayRun) reportUpstreamFailure(message string) {
	if message == "" || r.onUpstreamFailure == nil || r.sensitiveCarry {
		return
	}
	r.onUpstreamFailure(message)
}

// failStreamLocally writes a sanitized local error for an upstream SSE error
// that arrived before any frame was committed. The upstream payload is never
// reflected and no [DONE] is synthesized.
func (r *relayRun) failStreamLocally() (RelayResult, error) {
	r.res.Diagnostic = DiagnosticUpstreamStream
	status := http.StatusBadGateway
	r.res.DownstreamStatus = status
	body := r.errorBody(http.StatusBadGateway, CodeStreamFailed, "upstream stream failed before any data was relayed")
	if !r.committer.commitLocal(status, "") {
		return r.commitDenied()
	}
	if err := r.writeRaw(body); err != nil {
		return r.writeFailure()
	}
	r.res.BytesForwarded += int64(len(body))
	return r.fail(CodeStreamFailed, "upstream reported a stream error before commit")
}

// quotaEvidenceBeforeCommit is the pre-commit part of the quota evidence rule:
// a complete quota classification already on this relay and no downstream byte
// committed yet. The caller must set the result flag before writing its
// sanitized local error, because that commit makes the causal order invisible.
func (r *relayRun) quotaEvidenceBeforeCommit() bool {
	return !r.headersSent() && r.res.Failure.Class == upstream.FailureQuota
}

// failUpstreamStatus keeps provider text strictly client-only. The bounded body
// is observed once through the Task-2 owner; only the finite classification and
// raw usage survive in the result, and the protocol message is handed to the
// caller's transient detail sink. The client receives a fixed local message.
func (r *relayRun) failUpstreamStatus() (RelayResult, error) {
	status, code, retryAfter := MapUpstreamStatus(r.resp.StatusCode, r.resp.Header.Get("Retry-After"))
	observation, upstreamMessage, _ := upstream.ReadHTTPFailureMessage(&reportingReader{r: r.resp.Body, onRead: r.onUpstreamBytes}, r.resp.StatusCode, r.classifier)
	if r.ctx.Err() != nil || r.idleFired.Load() || r.totalFired.Load() {
		return r.readFailure(nil)
	}
	r.res.Diagnostic = DiagnosticHTTP
	r.res.Failure = observation.Failure
	r.res.quotaSignal = observation.QuotaSignal
	r.res.insufficientCredits = observation.InsufficientCredits
	r.reportUpstreamFailure(upstreamMessage)
	if observation.RawUsage != nil {
		if r.native {
			r.observeNativeUsage(observation.RawUsage)
		} else {
			r.res.RawUsage = observation.RawUsage
			r.observeNativeUsage(observation.RawUsage)
		}
	}
	messageFailure := observation.Failure
	if observation.ContextOverflow {
		// Genuine context evidence keeps its sanitized client status: 400 for
		// the Chat/Native 400/422 mapping, while a real 413 keeps HTTP 413
		// because the structured code is what clients match. The audited
		// upstream status stays the actual rejection status.
		status, code, retryAfter = ContextOverflowDownstreamStatus(r.resp.StatusCode), CodeContextLengthExceeded, ""
		if messageFailure.Class == upstream.FailureNone {
			// Phrase matching keeps its existing client mapping without
			// becoming classification evidence in RelayResult.Failure.
			messageFailure.Class = upstream.FailureContext
		}
	}
	message := r.clientErrorMessage(UpstreamErrorMessage(r.resp.StatusCode, messageFailure))
	r.res.DownstreamStatus = status
	body := r.errorBody(status, code, message)
	if r.headersSent() {
		// The downstream status is already fixed by a provisional header. The
		// real upstream rejection stays audit evidence only.
		r.res.DownstreamStatus = http.StatusOK
		return r.fail(code, fmt.Sprintf("upstream returned status %d after the response header", r.resp.StatusCode))
	}
	if !r.committer.commitLocal(status, retryAfter) {
		return r.commitDenied()
	}
	if err := r.writeRaw(body); err != nil {
		return r.writeFailure()
	}
	r.res.BytesForwarded += int64(len(body))
	return r.fail(code, fmt.Sprintf("upstream returned status %d", r.resp.StatusCode))
}

// UpstreamErrorMessage is the only client-facing explanation of one upstream
// rejection. It uses a fixed local template and the real HTTP status; it never
// reflects an upstream message, URL, prompt, credential or rule match.
func UpstreamErrorMessage(status int, failure upstream.Failure) string {
	switch failure.Class {
	case upstream.FailureUnknown401, upstream.FailureUnknown402, upstream.FailureUnknown403:
		return fmt.Sprintf("上游返回 HTTP %d，具体原因未确认", status)
	case upstream.FailureUnknown404:
		return "上游所请求资源不可用，请检查模型或端点配置"
	case upstream.FailureTemporary:
		return "上游暂时不可用，请稍后重试"
	case upstream.FailureRateLimit:
		return "上游触发速率限制，请稍后重试"
	case upstream.FailureContext:
		if legacyContextStatus(status) {
			return "上游上下文长度超过限制，请缩短输入后重试"
		}
	case upstream.FailureRequest:
		return "上游拒绝了该请求，请检查请求内容"
	case upstream.FailureContent:
		return "上游拒绝了该请求内容，请调整后重试"
	case upstream.FailureModel:
		return "上游模型不可用，请检查模型或端点配置"
	case upstream.FailureCapability:
		return "上游不支持该请求能力，请检查模型能力配置"
	case upstream.FailureCredential:
		return "上游凭据不可用，请检查凭据配置"
	case upstream.FailureAccount:
		return "上游账户不可用，请检查账户配置"
	case upstream.FailureQuota:
		return "上游额度不足，请检查账户额度"
	}
	return statusErrorMessage(status)
}

// statusErrorMessage covers a status without a trusted class (including a
// bounded body that could not be read or was oversized).
func statusErrorMessage(status int) string {
	switch status {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden:
		return fmt.Sprintf("上游返回 HTTP %d，具体原因未确认", status)
	case http.StatusNotFound:
		return "上游所请求资源不可用，请检查模型或端点配置"
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		if status == http.StatusTooManyRequests {
			return "上游触发速率限制，请稍后重试"
		}
		return "上游暂时不可用，请稍后重试"
	}
	if status >= 500 && status <= 599 {
		return "上游暂时不可用，请稍后重试"
	}
	if status >= 400 && status <= 499 {
		return "上游拒绝了该请求，请检查请求内容"
	}
	return fmt.Sprintf("上游返回 HTTP %d，具体原因未确认", status)
}

func legacyContextStatus(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusRequestEntityTooLarge || status == http.StatusUnprocessableEntity
}

// SafeErrorMessage is the final, shared client-message boundary. It removes
// controls before redaction (removing them can reconstruct a key), applies the
// redactor before the display bound, and never splits a multi-byte rune.
func SafeErrorMessage(message string, redact func(string) string) string {
	message = strings.ToValidUTF8(message, "\uFFFD")
	message = strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return -1
		}
		return c
	}, message)
	if redact != nil {
		message = redact(message)
	}
	return truncateUTF8(message, 2*1024)
}

// ClientErrorMessage applies the shared final client-message boundary to a
// local template. The provider prefix is retained only for the existing
// valid-ID grammar and is included in the final 2,048-byte UTF-8 bound.
func ClientErrorMessage(providerID, message string, redact func(string) string) string {
	if validProviderID(providerID) {
		message = "[" + providerID + "] " + message
	}
	return SafeErrorMessage(message, redact)
}

// clientErrorMessage accepts only a local template, never raw body bytes.
func (r *relayRun) clientErrorMessage(message string) string {
	return ClientErrorMessage(r.providerID, message, r.redactError)
}

func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	end := max
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// Match the configured provider ID grammar, not arbitrary response metadata.
func validProviderID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := range id {
		c := id[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			continue
		}
		if i == 0 || c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// failProtocolMismatch replaces a successful response whose representation does
// not match the requested mode with a bounded local 502 before any provider body
// byte is read or committed. The raw upstream body and headers are never
// reflected, and the local request ID is always echoed.
func (r *relayRun) failProtocolMismatch() (RelayResult, error) {
	r.res.Diagnostic = DiagnosticStream
	status := http.StatusBadGateway
	r.res.DownstreamStatus = status
	body := r.errorBody(status, CodeUpstreamProtocolMismatch, "upstream response does not match the requested stream mode")
	if !r.committer.commitLocal(status, "") {
		return r.commitDenied()
	}
	if err := r.writeRaw(body); err != nil {
		return r.writeFailure()
	}
	r.res.BytesForwarded += int64(len(body))
	return r.fail(CodeUpstreamProtocolMismatch, "successful upstream response content type does not match the requested mode")
}

// Invalid standard payloads never escape, including after a prior valid frame.
// The fixed tool-identity conflict keeps its dedicated local cause; every other
// rejected representation is the generic local stream cause.
func (r *relayRun) failChatShape() (RelayResult, error) {
	if r.res.ChatShape != nil && r.res.ChatShape.Reason == chatShapeReasonToolIdentityIDConflict {
		r.res.Diagnostic = DiagnosticToolIdentityIDConflict
	}
	return r.failResponseLocally(CodeUpstreamProtocolMismatch, "upstream response is not a supported chat representation")
}

// recordChatShape keeps the bounded structural attribution of the actual
// rejection point. Committed is captured before the sanitized local error is
// written, so it describes the upstream frame that failed, not the error body.
func (r *relayRun) recordChatShape(err error, stage string) {
	if err == nil {
		return
	}
	r.res.ChatShape = chatShapeDiagnosticOf(err, stage, r.clientSawData())
}

func (r *relayRun) failTransform() (RelayResult, error) {
	const detail = "reasoning field could not be mapped"
	return r.failResponseLocally(CodeTransformFailed, detail)
}

// failResponseLocally replaces a rejected response representation with a
// sanitized local error when nothing was committed yet. A complete quota
// classification captured before that local commit is retained on the result:
// the local commit flips CommitState, so a dispatcher cannot tell afterwards
// whether the evidence was pre- or post-commit. It never changes the body,
// status or fallback eligibility.
func (r *relayRun) failResponseLocally(code, detail string) (RelayResult, error) {
	quota := r.quotaEvidenceBeforeCommit()
	if r.res.Diagnostic == "" {
		// Every locally rejected response representation is the generic local
		// stream cause unless the rejecting branch named a more specific one.
		r.res.Diagnostic = DiagnosticStream
	}
	if !r.headersSent() {
		r.res.DownstreamStatus = http.StatusBadGateway
		body := r.errorBody(http.StatusBadGateway, code, detail)
		if !r.committer.commitLocal(http.StatusBadGateway, "") {
			return r.commitDenied()
		}
		r.res.quotaEvidence = quota
		if err := r.writeRaw(body); err != nil {
			return r.writeFailure()
		}
		r.res.BytesForwarded += int64(len(body))
	}
	return r.fail(code, detail)
}

// MapUpstreamStatus implements the shared A13 local mapping. Retry-After is
// retained only on the rate-limit path and only when it is a valid HTTP value.
func MapUpstreamStatus(upstreamStatus int, retryAfter string) (status int, code, keepRetry string) {
	switch {
	case upstreamStatus == http.StatusUnauthorized || upstreamStatus == http.StatusForbidden:
		return upstreamStatus, CodeUpstreamAuthFailed, ""
	case upstreamStatus == http.StatusTooManyRequests:
		if ValidRetryAfter(retryAfter) {
			keepRetry = retryAfter
		}
		return http.StatusTooManyRequests, CodeUpstreamRateLimited, keepRetry
	case upstreamStatus >= 400 && upstreamStatus <= 499:
		return upstreamStatus, CodeUpstreamRejected, ""
	case upstreamStatus >= 500 && upstreamStatus <= 599:
		return http.StatusBadGateway, CodeUpstreamUnavailable, ""
	default:
		return http.StatusBadGateway, CodeUpstreamUnavailable, ""
	}
}

// ContextOverflowDownstreamStatus keeps the sanitized status for one genuine
// context rejection. A real 413 stays 413: clients such as OpenCode match the
// structured context code before treating 413 as a payload limit. The legacy
// 400/422 cases keep their existing downstream 400.
func ContextOverflowDownstreamStatus(upstreamStatus int) int {
	if upstreamStatus == http.StatusRequestEntityTooLarge {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

// ValidRetryAfter accepts a non-negative integer number of seconds or a valid
// HTTP-date, matching RFC 9110.
func ValidRetryAfter(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			_, err := http.ParseTime(value)
			return err == nil
		}
	}
	return true
}

// errorBody is the only pre-commit error payload selection point. A native
// client receives its own protocol's fixed error envelope; Chat keeps the
// legacy local body with the correlation request ID.
func (r *relayRun) errorBody(status int, code, message string) []byte {
	if r.native {
		return protocol.EncodeError(r.clientID, status, protocol.ErrorInfo{Type: code, Message: message})
	}
	return localErrorBody(r.requestID, code, message)
}

// localErrorBody is the only error payload T06 writes downstream. It carries
// the stable code, a safe client-only message and the local request_id.
// Every pre-commit sanitized error
// path uses it, so the correlation ID is always present.
func localErrorBody(requestID, code, message string) []byte {
	blob, _ := json.Marshal(map[string]any{
		"error":      map[string]string{"code": code, "message": message},
		"request_id": requestID,
	})
	return blob
}

// addPrivacyRestored merges counts completed inside one already-delivered
// output. Callers invoke it only after the write (and, for a stream, its flush)
// succeeded, so a partial or failed write never claims a restored replacement.
func (r *relayRun) addPrivacyRestored(counts map[string]uint64) {
	if len(counts) == 0 {
		return
	}
	if r.res.PrivacyRestored == nil {
		r.res.PrivacyRestored = make(map[string]uint64, len(counts))
	}
	for replacement, count := range counts {
		r.res.PrivacyRestored[replacement] += count
	}
}

// nonStream buffers a bounded non-stream body, extracts raw usage, applies the
// configured reasoning mapping and fails before commit when oversized.
func (r *relayRun) nonStream() (RelayResult, error) {
	body := io.Reader(&reportingReader{r: r.resp.Body, onRead: r.onUpstreamBytes})
	data, err := io.ReadAll(io.LimitReader(body, MaxNonStreamResponseBytes+1))
	if err != nil || r.ctx.Err() != nil || r.idleFired.Load() || r.totalFired.Load() {
		return r.readFailure(err)
	}
	if int64(len(data)) > MaxNonStreamResponseBytes {
		return r.fail(CodeResponseTooLarge, "non-stream response exceeds the fixed limit")
	}
	// The explicit F2b trial tag installs a typed legacy Chat projection/render
	// backend. The ordinary build leaves the factory nil and keeps the Go
	// oracle below unchanged.
	if !r.native && legacyChatResponseRustFactory != nil {
		if codec := legacyChatResponseRustFactory(r); codec != nil {
			return r.nonStreamLegacyChat(codec, data)
		}
	}
	// Content arrays carrying only text/thinking parts are rewritten before
	// shape validation, reasoning mapping and restoration. A body without such
	// an array keeps its original bytes.
	normalized, partsNormalized, nerr := protocol.NormalizeChatContentParts(data, false, r.mapping.UpstreamField)
	if nerr != nil {
		r.recordChatShape(chatShapeRejectedField(chatShapeReasonContentInvalid, "content", nil, true), chatShapeStageNonStream)
		return r.failChatShape()
	}
	if partsNormalized {
		data = normalized
		if int64(len(data)) > MaxNonStreamResponseBytes {
			return r.fail(CodeResponseTooLarge, "normalized non-stream response exceeds the fixed limit")
		}
	}
	if err := validateChatResponse(data, false); err != nil {
		// A top-level error envelope is still the original protocol failure,
		// but a recognized EnvelopeChat semantic is independent health evidence.
		r.res.Failure = r.classifier.ClassifyErrorEnvelope(upstream.EnvelopeChat, r.resp.StatusCode, data)
		if message, ok := upstream.ExtractUpstreamErrorMessage(data); ok {
			r.reportUpstreamFailure(message)
		}
		r.recordChatShape(err, chatShapeStageNonStream)
		return r.failChatShape()
	}
	r.observeResponseModel(data)

	// The eligibility of this object is read from the normalized upstream message
	// before remapping; the timestamp is recorded only after the mapping and
	// the downstream write succeed, so a failed write never records a TTFT for
	// output that was never delivered.
	semantic := hasSemanticOutput(data, r.mapping, "message")
	if semantic {
		r.recordRecovery(data)
	}

	out := data
	if r.transform {
		transformed, changed, terr := transformNonStream(data, r.mapping)
		if terr != nil {
			return r.failTransform()
		}
		if changed {
			if partsNormalized && int64(len(transformed)) > MaxNonStreamResponseBytes {
				return r.fail(CodeResponseTooLarge, "normalized non-stream response exceeds the fixed limit")
			}
			out = transformed
		}
	}
	var restoredCounts map[string]uint64
	if r.restorer != nil {
		// Restoration runs after shape validation and the reasoning mapping and
		// before the commit/write. The nil path keeps the baseline exactly.
		restored, counts, rerr := restoreChatBody(out, r.restorer)
		if rerr != nil {
			if errors.Is(rerr, errChatShape) {
				r.recordChatShape(chatShapeRejected(chatShapeReasonPrivacyRestore), chatShapeStageNonStream)
				return r.failChatShape()
			}
			return r.failPrivacy()
		}
		out, restoredCounts = restored, counts
	}
	r.observeUsage(data)
	r.observeFinish(data)
	content, reasoning := containerEligibility(data, r.mapping, "message")
	r.thinking.answerOrTool = content || chatRefusal(data, "message") || toolSemanticOutput(data, "message")
	r.observeThinking(reasoning)
	if r.rejectThinkingTerminal() {
		return r.failThinkingNotObserved()
	}

	if r.restorer != nil {
		// A restored body is counted by the bytes the writer accepted, including
		// a partial write that then failed. The nil path keeps its baseline
		// accounting, which adds the body only after a complete write.
		if err := r.commit(); err != nil {
			return r.writeFailure()
		}
		n, werr := r.writeRawCount(out)
		r.res.BytesForwarded += int64(n)
		if werr != nil {
			return r.writeFailure()
		}
		// Counts and the semantic instant are recorded only after the complete
		// restored body was written, never for a partial or failed write.
		if semantic {
			r.markSemantic()
		}
		r.addPrivacyRestored(restoredCounts)
		return r.complete()
	}

	if err := r.write(out); err != nil {
		return r.writeFailure()
	}
	if semantic {
		r.markSemantic()
	}
	r.res.BytesForwarded += int64(len(out))
	return r.complete()
}

// write commits the upstream status/header once and then performs one bounded
// write. The commit state flips before the first write attempt, not after it.
func (r *relayRun) write(p []byte) error {
	if err := r.commit(); err != nil {
		return err
	}
	return r.writeRaw(p)
}

// writeStreamFrame writes one complete parsed SSE frame and flushes it so the
// client observes each event as it is produced instead of only at handler
// completion. It is never called with a partial upstream chunk, so the
// one-event memory bound is unchanged. The per-write deadline set by writeRaw
// still governs the flush. Every flush error, including http.ErrNotSupported, is
// a downstream write failure: a writer that cannot flush cannot guarantee
// incremental delivery, so the frame fails closed. It never triggers a retry or
// replay.
// writeStreamFrameCount writes and flushes one complete parsed SSE frame and
// reports how many bytes the writer actually accepted, including a partial write
// that then failed. The count is never the frame length after a failure, so a
// privacy stream cannot double-count or claim bytes that never left.
func (r *relayRun) writeStreamFrameCount(frame []byte) (int, error) {
	if err := r.commit(); err != nil {
		return 0, err
	}
	n, err := r.writeRawCount(frame)
	if err != nil {
		return n, err
	}
	if err := http.NewResponseController(r.w).Flush(); err != nil {
		return n, err
	}
	return n, nil
}

// commit performs the single upstream status/header commit. A native response
// is written in the frozen client protocol's representation, so its
// Content-Type is decided by the client encoder rather than copied from the
// upstream framing.
func (r *relayRun) commit() error {
	if r.native && r.nativeMediaType != "" {
		header, ok := r.committer.header()
		if !ok {
			return context.Canceled
		}
		header.Set("Content-Type", r.nativeMediaType)
		response := *r.resp
		response.Header = r.resp.Header.Clone()
		response.Header.Del("Content-Type")
		if !r.committer.commit(&response) {
			return context.Canceled
		}
		return nil
	}
	if !r.committer.commit(r.resp) {
		return context.Canceled
	}
	return nil
}

// writeRaw performs one bounded downstream write without committing; callers
// either committed the upstream response or a sanitized local error first.
func (r *relayRun) writeRaw(p []byte) error {
	_, err := r.writeRawCount(p)
	return err
}

// writeRawCount writes p in full and reports the accepted byte count even when a
// later chunk fails.
func (r *relayRun) writeRawCount(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	_ = http.NewResponseController(r.w).SetWriteDeadline(time.Now().Add(r.t.write))
	total := 0
	for len(p) > 0 {
		n, err := r.w.Write(p)
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
		p = p[n:]
	}
	return total, nil
}

func (r *relayRun) observeUsage(data []byte) {
	if raw := extractUsage(data); raw != nil {
		r.res.RawUsage = raw
	}
	r.observeNativeUsage(data)
}

// observeNativeUsage merges one shape-validated native frame or complete body.
// Missing counters never erase earlier known counts and invalid stays sticky;
// the result is telemetry only and never fails an otherwise valid body. The
// answer-text audit reads the same raw report before the merge, so the last
// output count is only certified with its own same-report reasoning count.
func (r *relayRun) observeNativeUsage(data []byte) {
	next := usage.NormalizeNative(r.upstreamID, data)
	r.answer.observeUsage(next)
	r.observeThinkingUsage(next)
	if r.res.Usage == nil {
		r.res.Usage = &next
		return
	}
	merged := usage.MergeNative(*r.res.Usage, next)
	r.res.Usage = &merged
}

func (r *relayRun) observeResponseModel(data []byte) {
	if r.res.ResponseModel == nil {
		r.res.ResponseModel = &responsemodel.Observation{}
	}
	r.res.ResponseModel.ObserveNative(r.upstreamID, data)
}

// Validated index-zero reasons are observations only. Usage frames, missing/null
// reasons and DONE never reset a previous non-null reason.
func (r *relayRun) observeFinish(data []byte) {
	top, ok := chatObject(data)
	if !ok {
		return
	}
	var choices []map[string]json.RawMessage
	if json.Unmarshal(top["choices"], &choices) != nil {
		return
	}
	for _, choice := range choices {
		if chatIndex(choice["index"], true) && chatString(choice["finish_reason"]) {
			var v string
			_ = json.Unmarshal(choice["finish_reason"], &v)
			if r.res.FinishReason != nil && *r.res.FinishReason != v {
				r.thinking.conflictingFinish = true
			}
			r.res.FinishReason = &v
		}
	}
}

// errReasoningCollision marks an event that carries both the local and the
// configured upstream reasoning fields. It is rejected instead of guessing which
// value is authoritative.
var errReasoningCollision = errors.New("gateway: reasoning field collision")

func transformEvent(data []byte, mapping upstream.ReasoningMapping) ([]byte, bool, error) {
	return transformChoices(data, mapping, "delta")
}

func transformNonStream(data []byte, mapping upstream.ReasoningMapping) ([]byte, bool, error) {
	return transformChoices(data, mapping, "message")
}

// transformChoices rewrites the configured upstream reasoning field to the local
// field inside the named choice containers, preserving reasoning_details, tool
// ids and argument fragments exactly. An event with no such field is returned
// unchanged so the byte-preserving path still applies.
func transformChoices(data []byte, mapping upstream.ReasoningMapping, containers ...string) ([]byte, bool, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return data, false, nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return nil, false, err
	}
	choicesRaw, ok := top["choices"]
	if !ok {
		return data, false, nil
	}
	var choices []map[string]json.RawMessage
	if err := json.Unmarshal(choicesRaw, &choices); err != nil {
		return nil, false, err
	}
	changed := false
	for _, choice := range choices {
		for _, name := range containers {
			raw, ok := choice[name]
			if !ok {
				continue
			}
			var container map[string]json.RawMessage
			if err := json.Unmarshal(raw, &container); err != nil {
				return nil, false, err
			}
			if _, has := container[mapping.UpstreamField]; !has {
				continue
			}
			if _, collision := container[mapping.LocalField]; collision {
				return nil, false, errReasoningCollision
			}
			container[mapping.LocalField] = container[mapping.UpstreamField]
			delete(container, mapping.UpstreamField)
			encoded, err := json.Marshal(container)
			if err != nil {
				return nil, false, err
			}
			choice[name] = encoded
			changed = true
		}
	}
	if !changed {
		return data, false, nil
	}
	encodedChoices, err := json.Marshal(choices)
	if err != nil {
		return nil, false, err
	}
	top["choices"] = encodedChoices
	out, err := json.Marshal(top)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// replaceDataLines rebuilds a frame from its raw bytes while replacing only the
// data field lines with newData. Every other line (comments, retry, event, id,
// unknown extension fields) is copied byte-for-byte, and each emitted line
// keeps the original line-ending convention. Multiple data lines collapse into
// the single rewritten value because newData is one complete JSON object.
func replaceDataLines(raw []byte, newData []byte) []byte {
	var buf bytes.Buffer
	rest := raw
	replaced := false
	for len(rest) > 0 {
		line, remainder := splitLine(rest)
		text := trimLineEnding(line)
		if isDataLine(text) {
			if !replaced {
				ending := line[len(text):]
				if len(ending) == 0 {
					ending = []byte("\n")
				}
				buf.Write(dataPrefix(text))
				buf.Write(newData)
				buf.Write(ending)
				replaced = true
			}
		} else {
			buf.Write(line)
		}
		rest = remainder
	}
	return buf.Bytes()
}

// splitLine splits off one line including its terminator. The final line has no
// terminator when the frame does not end with a delimiter.
func splitLine(raw []byte) (line, remainder []byte) {
	if i := bytes.IndexByte(raw, '\n'); i >= 0 {
		return raw[:i+1], raw[i+1:]
	}
	return raw, nil
}

// isDataLine reports whether a line sets the SSE data field.
func isDataLine(text []byte) bool {
	if !bytes.HasPrefix(text, []byte("data")) {
		return false
	}
	rest := text[len("data"):]
	return len(rest) == 0 || rest[0] == ':'
}

// dataPrefix returns the exact "data" field prefix, including the optional
// single space after the colon, so the rewritten line keeps the original form.
func dataPrefix(text []byte) []byte {
	i := bytes.IndexByte(text, ':')
	if i < 0 {
		return []byte("data: ")
	}
	prefix := text[:i+1]
	if i+1 < len(text) && text[i+1] == ' ' {
		prefix = text[:i+2]
	}
	return prefix
}

// extractUsage returns the raw upstream usage object, or nil when the event has
// no usable usage. It never interprets the fields; T10 normalizes them.
func extractUsage(data []byte) json.RawMessage {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return nil
	}
	usage, ok := top["usage"]
	if !ok || isJSONNull(usage) {
		return nil
	}
	return bytes.Clone(usage)
}

// isErrorEvent reports an upstream-declared stream error. A null error field is
// not an error.
func isErrorEvent(ev Event) bool {
	if ev.Name == "error" {
		return true
	}
	trimmed := bytes.TrimSpace(ev.Data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return false
	}
	value, ok := top["error"]
	return ok && !isJSONNull(value)
}

// Recognize only exact numeric/string HTTP codes in the existing error object.
// The bounded event is inspected transiently; opaque messages never classify.
func declaredStreamFailure(data []byte) bool {
	if jsonstrict.CheckNoDuplicateKeys(data) != nil {
		return false
	}
	top, ok := chatObject(data)
	if !ok {
		return false
	}
	envelope, ok := chatObject(top["error"])
	if !ok {
		return false
	}
	code := bytes.TrimSpace(envelope["code"])
	if len(code) == 5 && code[0] == '"' && code[4] == '"' {
		code = code[1:4]
	}
	if len(code) != 3 {
		return false
	}
	for _, c := range code {
		if c < '0' || c > '9' {
			return false
		}
	}
	status := int(code[0]-'0')*100 + int(code[1]-'0')*10 + int(code[2]-'0')
	return status == 408 || status == 429 || status >= 500 && status <= 599
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// hasSemanticOutput reports whether one bounded event or non-stream response
// object carries the first user-visible model output. It inspects only the named
// choice container (delta for streaming, message for non-stream) and returns
// true for non-empty content, configured reasoning, or generated tool function
// names/arguments. Comments, role/usage frames and tool IDs/types never count.
// Output is inspected transiently and never retained or copied into telemetry.
func hasSemanticOutput(data []byte, mapping upstream.ReasoningMapping, container string) bool {
	content, reasoning := containerEligibility(data, mapping, container)
	return content || reasoning || toolSemanticOutput(data, container)
}

// containerEligibility reports, per output kind, whether one bounded event or
// non-stream response object carries non-empty content or non-empty configured
// reasoning in the named choice container. Comments, role-only frames,
// usage-only frames, empty strings and tool-call arguments never count. The text
// is inspected transiently and never retained or copied into telemetry.
func containerEligibility(data []byte, mapping upstream.ReasoningMapping, container string) (content, reasoning bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false, false
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return false, false
	}
	choicesRaw, ok := top["choices"]
	if !ok {
		return false, false
	}
	var choices []map[string]json.RawMessage
	if err := json.Unmarshal(choicesRaw, &choices); err != nil {
		return false, false
	}
	for _, choice := range choices {
		raw, ok := choice[container]
		if !ok {
			continue
		}
		var box map[string]json.RawMessage
		if err := json.Unmarshal(raw, &box); err != nil {
			continue
		}
		if nonEmptyString(box["content"]) {
			content = true
		}
		if mapping.UpstreamField != "" && nonEmptyString(box[mapping.UpstreamField]) {
			reasoning = true
		}

	}
	return content, reasoning
}

// chatRefusal reports whether the named choice container carries a non-empty
// refusal string. A refusal is answer text: it proves a normal finish delivered
// an answer even when the reply has no content or reasoning. It is read
// transiently and never retained.
func chatRefusal(data []byte, container string) bool {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return false
	}
	var choices []map[string]json.RawMessage
	if err := json.Unmarshal(top["choices"], &choices); err != nil {
		return false
	}
	for _, choice := range choices {
		var box map[string]json.RawMessage
		if err := json.Unmarshal(choice[container], &box); err != nil {
			continue
		}
		if nonEmptyString(box["refusal"]) {
			return true
		}
	}
	return false
}

// toolSemanticOutput preserves the relay's tool-name/argument TTFT eligibility.
// It is also applied to completed privacy output frames, so buffered arguments
// count only when their restored bytes have actually been delivered.
func toolSemanticOutput(data []byte, container string) bool {
	var top struct {
		Choices []map[string]json.RawMessage `json:"choices"`
	}
	if json.Unmarshal(data, &top) != nil {
		return false
	}
	for _, choice := range top.Choices {
		var box struct {
			Calls []struct {
				Function *struct {
					Name      json.RawMessage `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		}
		if json.Unmarshal(choice[container], &box) != nil {
			continue
		}
		for _, call := range box.Calls {
			if call.Function != nil && (nonEmptyString(call.Function.Name) || nonEmptyString(call.Function.Arguments)) {
				return true
			}
		}
	}
	return false
}

// nonEmptyString reports whether a raw JSON value is a non-empty string. A
// missing field, null, an empty string or any non-string value is not semantic
// output.
func nonEmptyString(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return false
	}
	return value != ""
}

// recordRecovery accumulates the coverage proven by one verified semantic
// business output. The classifier inspects the current body/event transiently;
// no bytes are retained.
func (r *relayRun) recordRecovery(data []byte) {
	evidence := r.classifier.SuccessEvidence(data)
	r.pendingRecovery.Candidate |= evidence.Candidate
	r.pendingRecovery.Credential |= evidence.Credential
}

// markSemantic records the first forwarded semantic-output instant, at most
// once. It is called only after the event/object has been successfully mapped
// and the downstream write (and, for a stream, its flush) has succeeded, so a
// failed transform or write never records a TTFT for output that was never
// delivered. The callback is a progress signal only; final success is published
// by complete.
func (r *relayRun) markSemantic() {
	if r.res.FirstSemanticAt != nil {
		return
	}
	now := time.Now()
	r.res.FirstSemanticAt = &now
	r.businessOutput = true
	if r.onFirstSemantic != nil {
		r.onFirstSemantic()
	}
}
