package app

import (
	"context"
	"errors"
	"net/http"

	"sluice/internal/failurediag"
	"sluice/internal/gateway"
	"sluice/internal/privacy"
	"sluice/internal/session"
	"sluice/internal/store"
)

// captureAttemptFailure records one failed attempt at the same observation
// boundary that builds its durable outcome. The record carries only closed
// enums and the real observed statuses; it never receives an upstream message,
// URL, credential, request id beyond the local one, or any body text. A later
// successful attempt does not cancel this evidence, and Enqueue never blocks or
// changes the request's response path.
func (d *Dispatcher) captureAttemptFailure(sel *session.RequestSelection, lease *session.AttemptLease, out *store.AttemptOutcome, result gateway.RelayResult) {
	if d == nil || d.failureDiagnostics == nil || sel == nil || lease == nil || out == nil {
		return
	}
	if result.TerminalState == gateway.TerminalCompleted {
		return
	}
	attempt := int(lease.Number)
	if attempt < 1 || attempt > failurediag.MaxAttemptNo {
		return
	}
	dispatch := failurediag.DispatchUnknown
	if out.DispatchStarted != nil {
		if *out.DispatchStarted {
			dispatch = failurediag.DispatchYes
		} else {
			dispatch = failurediag.DispatchNo
		}
	}
	d.failureDiagnostics.Enqueue(failurediag.Record{
		RequestID:        sel.RequestID,
		AttemptNo:        attempt,
		ObservedAt:       d.now().UTC(),
		Source:           failurediag.SourceDispatch,
		Stage:            failureDiagnosticStage(result, lease.Stream),
		Reason:           failureDiagnosticReason(result),
		Dispatch:         dispatch,
		Commit:           failureDiagnosticCommit(result),
		UpstreamStatus:   result.UpstreamStatus,
		DownstreamStatus: failureDiagnosticDownstream(result),
	})
}

// capturePrivacyAttemptRefusal records a privacy refusal that happened after
// the attempt row existed but before any transport send. The refusal owns that
// attempt number, so it is not a standalone rejection; the send facts stay
// fixed and no mapped client status is stored because nothing was written.
func (d *Dispatcher) capturePrivacyAttemptRefusal(sel *session.RequestSelection, lease *session.AttemptLease, err error) {
	if d == nil || d.failureDiagnostics == nil || sel == nil || lease == nil || err == nil {
		return
	}
	var privacyErr *privacy.Error
	if !errors.As(err, &privacyErr) || privacyErr == nil {
		return
	}
	attempt := int(lease.Number)
	if attempt < 1 || attempt > failurediag.MaxAttemptNo {
		return
	}
	d.failureDiagnostics.Enqueue(failurediag.Record{
		RequestID:  sel.RequestID,
		AttemptNo:  attempt,
		ObservedAt: d.now().UTC(),
		Source:     failurediag.SourceDispatch,
		Stage:      failurediag.StagePrivacyPrepare,
		Reason:     failureDiagnosticPrivacyReason(privacy.DiagnosticReason(err)),
		Dispatch:   failurediag.DispatchNo,
		Commit:     failurediag.CommitNo,
	})
}

// captureZeroAttemptPrivacy records a fail-closed privacy preparation refusal
// that happened before any attempt row or transport send. The actual source
// branch is read only through privacy.DiagnosticReason; an arbitrary error
// value or its text can never become a stored reason. No downstream status is
// observed here; cancellation may prevent the later response write entirely.
func (d *Dispatcher) captureZeroAttemptPrivacy(sel *session.RequestSelection, err error) {
	if d == nil || d.failureDiagnostics == nil || sel == nil || err == nil {
		return
	}
	var privacyErr *privacy.Error
	if !errors.As(err, &privacyErr) || privacyErr == nil {
		return
	}
	if !failureDiagnosticsNoAttempt(sel) {
		// A later candidate is allowed to fail preparation, but it is no
		// longer a zero-attempt rejection. The earlier attempt already owns
		// its own evidence.
		return
	}
	d.failureDiagnostics.Enqueue(failurediag.Record{
		RequestID:  sel.RequestID,
		AttemptNo:  0,
		ObservedAt: d.now().UTC(),
		Source:     failurediag.SourcePrehistory,
		Stage:      failurediag.StagePrivacyPrepare,
		Reason:     failureDiagnosticPrivacyReason(privacy.DiagnosticReason(err)),
		Dispatch:   failurediag.DispatchNo,
		Commit:     failurediag.CommitNo,
		Rejected:   true,
	})
}

// capturePrehistoryRejection records an authenticated ordinary request that
// was refused before any selection, attempt row or transport send existed.
// The generated local ID is a correlation value only; the response body and
// its existing (possibly empty) request id are unchanged. Missing data-token
// authentication and origin checks never reach this package edge, so they are
// never observed here.
func (d *Dispatcher) capturePrehistoryRejection(requestID string, status int) {
	if d == nil || d.failureDiagnostics == nil {
		return
	}
	if !validFailureDiagnosticID(requestID) {
		generated, err := d.newRequestID()
		if err != nil || !validFailureDiagnosticID(generated) {
			return
		}
		requestID = generated
	}
	d.failureDiagnostics.Enqueue(failurediag.Record{
		RequestID:        requestID,
		AttemptNo:        0,
		ObservedAt:       d.now().UTC(),
		Source:           failurediag.SourcePrehistory,
		Stage:            failurediag.StagePrehistory,
		Reason:           failurediag.ReasonHTTP,
		Dispatch:         failurediag.DispatchNo,
		Commit:           failurediag.CommitNo,
		DownstreamStatus: status,
		Rejected:         true,
	})
}

// failureDiagnosticsForRequest is the read-by-id helper. A nil sidecar is a
// fixed unavailable category, never an empty success.
func (d *Dispatcher) failureDiagnosticsForRequest(ctx context.Context, requestID string) ([]failurediag.Record, error) {
	if d == nil || d.failureDiagnostics == nil {
		return nil, &failurediag.Error{Code: failurediag.CodeUnavailable, Detail: "failure diagnostics sidecar unavailable"}
	}
	return d.failureDiagnostics.Lookup(ctx, requestID)
}

// failureDiagnosticRejections is the bounded standalone-rejection list helper.
func (d *Dispatcher) failureDiagnosticRejections(ctx context.Context, limit int) ([]failurediag.Record, error) {
	if d == nil || d.failureDiagnostics == nil {
		return nil, &failurediag.Error{Code: failurediag.CodeUnavailable, Detail: "failure diagnostics sidecar unavailable"}
	}
	return d.failureDiagnostics.ListRejections(ctx, limit)
}

func failureDiagnosticsNoAttempt(sel *session.RequestSelection) bool {
	if sel == nil {
		return true
	}
	for _, target := range sel.FailoverTargets() {
		if sel.TargetStarted(target) {
			return false
		}
	}
	return true
}

func failureDiagnosticCommit(result gateway.RelayResult) failurediag.Commit {
	switch result.CommitState {
	case gateway.CommitYes:
		return failurediag.CommitYes
	case gateway.CommitNo:
		return failurediag.CommitNo
	default:
		return failurediag.CommitUnknown
	}
}

// failureDiagnosticDownstream keeps a client status only when the attempt
// actually wrote a downstream response. A failed attempt can carry a mapped
// status that the terminal path never wrote (for example a fallback HTTP
// rejection whose replacement write happens later), so the mapping alone is not
// evidence of a write.
func failureDiagnosticDownstream(result gateway.RelayResult) int {
	if result.CommitState != gateway.CommitYes {
		return 0
	}
	return result.DownstreamStatus
}

func failureDiagnosticStage(result gateway.RelayResult, stream bool) failurediag.Stage {
	switch result.Diagnostic {
	case gateway.DiagnosticToolIdentityIDConflict:
		return failurediag.StageStream
	case gateway.DiagnosticUpstreamStream:
		return failurediag.StageStream
	case gateway.DiagnosticStream:
		if stream {
			return failurediag.StageStream
		}
		return failurediag.StageResponse
	case gateway.DiagnosticHTTP:
		return failurediag.StageResponse
	case gateway.DiagnosticTimeout:
		if result.CommitState == gateway.CommitNo && result.UpstreamStatus == 0 {
			// A timeout with no upstream status and no committed response is a
			// pre-send dispatch/transport wait, not a response-plane read.
			return failurediag.StageDispatch
		}
		if stream {
			return failurediag.StageStream
		}
		return failurediag.StageResponse
	case gateway.DiagnosticDNS, gateway.DiagnosticConnect, gateway.DiagnosticTLS:
		return failurediag.StageDispatch
	case gateway.DiagnosticCancel:
		return failurediag.StageDispatch
	}
	// Empty or unknown token: keep the actual observation plane instead of
	// claiming a response that was never read.
	if result.CommitState == gateway.CommitYes || result.UpstreamStatus != 0 {
		if stream {
			return failurediag.StageStream
		}
		return failurediag.StageResponse
	}
	return failurediag.StageDispatch
}

func failureDiagnosticReason(result gateway.RelayResult) failurediag.Reason {
	switch result.Diagnostic {
	case gateway.DiagnosticHTTP:
		return failurediag.ReasonHTTP
	case gateway.DiagnosticUpstreamStream:
		return failurediag.ReasonUpstreamStream
	case gateway.DiagnosticToolIdentityIDConflict:
		return failurediag.ReasonToolIdentityIDConflict
	case gateway.DiagnosticStream:
		return failurediag.ReasonStream
	case gateway.DiagnosticTimeout:
		return failurediag.ReasonTimeout
	case gateway.DiagnosticCancel:
		return failurediag.ReasonCancel
	case gateway.DiagnosticDNS:
		return failurediag.ReasonDNS
	case gateway.DiagnosticConnect:
		return failurediag.ReasonConnect
	case gateway.DiagnosticTLS:
		return failurediag.ReasonTLS
	}
	// The relay always gives a failed result a token. Local safety exits have
	// none, so only fixed existing codes may supply the bounded fallback; the
	// code itself is never stored.
	switch result.ErrorCode {
	case gateway.CodeCancelled, privacy.CodeCanceled:
		return failurediag.ReasonCancel
	case gateway.CodeUpstreamTimeout:
		return failurediag.ReasonTimeout
	case gateway.CodeUpstreamReadFailed, gateway.CodeStreamFailed, gateway.CodeStreamTruncated, gateway.CodeUpstreamProtocolMismatch:
		return failurediag.ReasonStream
	}
	if result.UpstreamStatus >= http.StatusMultipleChoices {
		return failurediag.ReasonHTTP
	}
	return failurediag.ReasonUnknown
}

func failureDiagnosticPrivacyReason(reason privacy.Reason) failurediag.Reason {
	switch reason {
	case privacy.ReasonPolicyAbsent:
		return failurediag.ReasonPrivacyPolicyUnavailable
	case privacy.ReasonServiceNotReady:
		return failurediag.ReasonPrivacyServiceNotReady
	case privacy.ReasonRepositoryNotAdmitting:
		return failurediag.ReasonPrivacyRepositoryUnavailable
	case privacy.ReasonDetectorNotReady, privacy.ReasonDetectorFailure:
		return failurediag.ReasonPrivacyDetectorUnavailable
	default:
		// A privacy error with no unambiguous source cause is still a
		// preparation refusal; the enum stays fixed and never copies text.
		return failurediag.ReasonPrivacyPrepare
	}
}

func validFailureDiagnosticID(value string) bool {
	if len(value) != 32 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if !(value[i] >= '0' && value[i] <= '9' || value[i] >= 'a' && value[i] <= 'f') {
			return false
		}
	}
	return true
}
