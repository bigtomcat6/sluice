package opendesign

import "errors"

// Numeric, private enums cannot retain response text. Formatting still whitelists
// every value so even synthetic/out-of-range values have a fixed projection.
type validationReason uint8

const (
	reasonUnknown         validationReason = iota
	reasonResponseFraming                  // Single owning transport boundary: framing, UTF-8, duplicate JSON.
	reasonExactShapeOrAlias
	reasonTypedDecode
	reasonTokenStatusInvalid // Includes explicit null; missing status with a key remains accepted.
	reasonTokenStatusUnsupported
	reasonTokenStatusAndKeyMissing
	reasonControlKeyMissing
	reasonControlKeyConflict
	reasonControlKeyInvalid
	reasonWorkspaceMissing
	reasonWorkspaceInvalid
	reasonMemberMissing
	reasonMemberInvalid
	reasonUserIdentityInvalid
)

func (r validationReason) String() string {
	switch r {
	case reasonResponseFraming:
		return "response_framing"
	case reasonExactShapeOrAlias:
		return "exact_shape_or_alias"
	case reasonTypedDecode:
		return "typed_decode"
	case reasonTokenStatusInvalid:
		return "token_status_null_or_invalid"
	case reasonTokenStatusUnsupported:
		return "token_status_unsupported"
	case reasonTokenStatusAndKeyMissing:
		return "token_status_and_key_missing"
	case reasonControlKeyMissing:
		return "control_key_missing"
	case reasonControlKeyConflict:
		return "control_key_conflicting"
	case reasonControlKeyInvalid:
		return "control_key_invalid"
	case reasonWorkspaceMissing:
		return "workspace_missing"
	case reasonWorkspaceInvalid:
		return "workspace_conflicting_or_invalid"
	case reasonMemberMissing:
		return "member_missing"
	case reasonMemberInvalid:
		return "member_conflicting_or_invalid"
	case reasonUserIdentityInvalid:
		return "user_identity_invalid"
	default:
		return "unknown"
	}
}

type diagnosticStage uint8

const (
	stageTokenExchange diagnosticStage = iota + 1
	stageCurrentWorkspace
)

func (s diagnosticStage) String() string {
	switch s {
	case stageTokenExchange:
		return "token_exchange"
	case stageCurrentWorkspace:
		return "current_workspace"
	default:
		return "unknown"
	}
}

// Diagnostic is a private-log-only value, never part of public authorization
// state. Its fields are closed package-owned enums, not upstream strings.
type Diagnostic struct {
	stage  diagnosticStage
	reason validationReason
}

func (d Diagnostic) String() string {
	return "opendesign_auth_validation " + d.stage.String() + " " + d.reason.String()
}

func invalidResponse(reason validationReason) *Error {
	return &Error{Code: CodeInvalidResponse, reason: reason}
}

func diagnosticFor(stage diagnosticStage, err error) Diagnostic {
	d := Diagnostic{stage: stage}
	var typed *Error
	if errors.As(err, &typed) && typed != nil && typed.Code == CodeInvalidResponse {
		d.reason = typed.reason
	}
	return d
}

func (m *Manager) emitDiagnostic(d Diagnostic) {
	if m.diagnostic != nil {
		m.diagnostic(d)
	}
}
