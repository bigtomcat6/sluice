package privacy

import (
	"errors"
	"net/http"
)

// Stable privacy error codes. Error and Snapshot expose only these fixed
// values; no input text, regular expression, helper output or OS error is kept.
const (
	CodeInvalid                  = "privacy_invalid_request"
	CodeRevisionConflict         = "privacy_revision_conflict"
	CodeConfigurationUnavailable = "privacy_configuration_unavailable"
	CodeRepairKeyNotAllowed      = "privacy_repair_key_not_allowed"
	CodeRepairKeyRequired        = "privacy_repair_key_required"
	CodeCanceled                 = "privacy_canceled"
	CodeInvalidKeyPurpose        = "privacy_invalid_key_purpose"
	CodeInvalidAssembly          = "privacy_invalid_assembly"
	CodeBlocked                  = "privacy_blocked"
	CodePayloadTooLarge          = "privacy_payload_too_large"
	// CodeBudgetUnavailable is the fixed refusal when a request's bounded
	// construction cannot be admitted into the shared live-request byte budget.
	// It is a 503: the request itself is not too large, the machine is busy.
	CodeBudgetUnavailable = "privacy_budget_unavailable"
	CodeTimeout           = "privacy_timeout"
)

// Reason is the closed, internal cause recorded by the privacy branch that
// refused an operation. It is coarser than Code and intentionally carries no
// input text, path, key or OS detail. Callers may only map it into their own
// fixed diagnostic enum.
type Reason uint8

const (
	// ReasonUnknown is the zero value: no unambiguous source cause was recorded.
	ReasonUnknown Reason = iota
	// ReasonPolicyAbsent is a request admitted with no frozen policy handle.
	ReasonPolicyAbsent
	// ReasonServiceNotReady is a closed service or closed request admission.
	ReasonServiceNotReady
	// ReasonRepositoryNotAdmitting is closed durable policy or key admission.
	ReasonRepositoryNotAdmitting
	// ReasonDetectorNotReady is an enabled policy with no local detector.
	ReasonDetectorNotReady
	// ReasonDetectorFailure is a detector operation or result that failed.
	ReasonDetectorFailure
)

// Error is a privacy failure with a fixed code and no underlying error or
// input-derived detail. It is safe to show to clients and to log.
type Error struct {
	Code   string
	reason Reason
}

// DiagnosticReason returns the fixed cause recorded at the failing source
// branch. Foreign errors and privacy errors with no recorded cause are
// ReasonUnknown; error text is never inspected.
func DiagnosticReason(err error) Reason {
	var privacyErr *Error
	if err == nil || !errors.As(err, &privacyErr) || privacyErr == nil {
		return ReasonUnknown
	}
	switch privacyErr.reason {
	case ReasonPolicyAbsent, ReasonServiceNotReady, ReasonRepositoryNotAdmitting,
		ReasonDetectorNotReady, ReasonDetectorFailure:
		return privacyErr.reason
	default:
		return ReasonUnknown
	}
}

func (e *Error) Error() string {
	if e == nil || e.Code == "" {
		return "privacy error"
	}
	return e.Code
}

func (e *Error) String() string { return e.Error() }

func (e *Error) GoString() string {
	if e == nil {
		return "privacy.Error<nil>"
	}
	return "privacy.Error{Code:" + e.Code + "}"
}

// StatusCode maps a privacy error to the approved HTTP category. Errors that
// are not privacy errors are server failures; callers must not derive a status
// from arbitrary error text.
func StatusCode(err error) int {
	if err == nil {
		return http.StatusOK
	}
	var privacyErr *Error
	if !errors.As(err, &privacyErr) || privacyErr == nil {
		return http.StatusInternalServerError
	}
	switch privacyErr.Code {
	case CodeInvalid, CodeRepairKeyNotAllowed, CodeInvalidKeyPurpose, CodeInvalidAssembly, CodeBlocked:
		return http.StatusBadRequest
	case CodePayloadTooLarge:
		return http.StatusRequestEntityTooLarge
	case CodeRevisionConflict:
		return http.StatusConflict
	case CodeConfigurationUnavailable, CodeRepairKeyRequired, CodeBudgetUnavailable:
		return http.StatusServiceUnavailable
	case CodeCanceled:
		return 499
	case CodeTimeout:
		return http.StatusGatewayTimeout
	default:
		return http.StatusInternalServerError
	}
}

func invalidError() *Error     { return &Error{Code: CodeInvalid} }
func unavailableError() *Error { return &Error{Code: CodeConfigurationUnavailable} }
func unavailableReasonError(reason Reason) *Error {
	return &Error{Code: CodeConfigurationUnavailable, reason: reason}
}
func conflictError() *Error { return &Error{Code: CodeRevisionConflict} }
func blockedError() *Error  { return &Error{Code: CodeBlocked} }
func payloadTooLargeError() *Error {
	return &Error{Code: CodePayloadTooLarge}
}
func budgetUnavailableError() *Error {
	return &Error{Code: CodeBudgetUnavailable}
}
func timeoutError() *Error { return &Error{Code: CodeTimeout} }
func repairKeyRequiredError() *Error {
	return &Error{Code: CodeRepairKeyRequired}
}
