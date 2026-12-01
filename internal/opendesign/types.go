// Package opendesign implements the bounded OpenDesign control-plane protocol
// used for device authorization, workspace identity, and quota reads.
//
// The package deliberately owns only the control-plane protocol and its public
// projection. Routing, credential persistence, and quota normalization belong
// to callers. Secret-bearing values are Core-only plain fields: they intentionally
// implement neither json.Marshaler nor fmt.Stringer, so callers must project them
// explicitly through the public state types rather than relying on this package to
// redact them.
package opendesign

import (
	"net/url"
	"strings"
	"time"
)

const (
	// CodeInvalidRequest reports a locally malformed call.
	CodeInvalidRequest = "invalid_request"
	// CodeInvalidResponse reports a malformed, wrongly typed, duplicate-key, or
	// otherwise unknown upstream response. Upstream prose is never included.
	CodeInvalidResponse = "invalid_response"
	// CodeResponseTooLarge reports an upstream body over the 128 KiB bound.
	CodeResponseTooLarge = "response_too_large"
	// CodeRedirectRejected reports an upstream redirect. Redirects are never followed.
	CodeRedirectRejected = "redirect_rejected"
	// CodeNetworkError reports transport failure without turning it into success.
	CodeNetworkError = "network_error"
	// CodeTimeout reports the shared eight-second control-plane deadline.
	CodeTimeout = "timeout"
	// CodeCanceled reports caller cancellation.
	CodeCanceled = "canceled"
	// CodeAuthRequired reports a rejected or missing control credential.
	CodeAuthRequired = "auth_required"
	// CodeForbidden reports a control credential without the required permission.
	CodeForbidden = "forbidden"
	// CodeNotFound reports an unknown control-plane resource.
	CodeNotFound = "not_found"
	// CodeRateLimited reports upstream throttling.
	CodeRateLimited = "rate_limited"
	// CodeUpstreamError reports any other non-success status.
	CodeUpstreamError = "upstream_error"
	// CodeIdentityMismatch reports a workspace or member that does not match the
	// binding. The whole affected section is discarded.
	CodeIdentityMismatch = "identity_mismatch"
	// CodeInvalidActivationURL reports a URL outside the exact official device
	// activation origin, path, and verified query.
	CodeInvalidActivationURL = "invalid_activation_url"
)

const (
	AuthStatusNone            = "none"
	AuthStatusPending         = "pending"
	AuthStatusAwaitingBinding = "awaiting_binding"
	AuthStatusBound           = "bound"
	AuthStatusExpired         = "expired"
	AuthStatusError           = "error"
)

const (
	TokenStatusPending  = "pending"
	TokenStatusApproved = "approved"
	TokenStatusDenied   = "denied"
	TokenStatusRejected = "rejected"
	TokenStatusCanceled = "canceled"
	TokenStatusExpired  = "expired"
)

// Error is a fixed protocol error. Only Code may be projected into a public
// response; its private validation reason is a closed enum. Error deliberately
// carries no upstream text, request fragment, or secret material.
type Error struct {
	Code   string
	reason validationReason
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Code
}

// ValidAuthStatus reports whether status is one of the public AuthState values.
func ValidAuthStatus(status string) bool {
	switch status {
	case AuthStatusNone, AuthStatusPending, AuthStatusAwaitingBinding, AuthStatusBound, AuthStatusExpired, AuthStatusError:
		return true
	default:
		return false
	}
}

// Identity is the Core-only scope of one provider credential. InferenceDigest
// is a content digest, never the inference key itself.
type Identity struct {
	Provider        string
	BaseURL         string
	ConfigRevision  string
	InferenceDigest [32]byte
}

// DeviceGrant is the Core-only device authorization result. DeviceSecret is a
// secret and must never reach the WebView, persistence, logs, or errors.
type DeviceGrant struct {
	DeviceID         string
	DeviceSecret     string
	UserCode         string
	ActivationURL    string
	ExpiresAt        time.Time
	PollAfterSeconds int
}

// TokenResult is the Core-only result of one token poll. ControlKey is a secret.
type TokenResult struct {
	Status     string
	ControlKey string
}

// Workspace is the Core-only authoritative workspace/member identity plus
// bounded display labels. WorkspaceID and MemberID must not enter public state.
// UserID is legacy private metadata retained for storage compatibility; new
// resolutions leave it empty rather than infer an account ID from optional fields.
type Workspace struct {
	UserID         string
	WorkspaceID    string
	MemberID       string
	AccountLabel   string
	WorkspaceLabel string
}

// Binding is the Core-only persistent association between a provider identity,
// a control credential, and a workspace. It is not serialized directly.
type Binding struct {
	Identity   Identity
	ControlKey string
	Workspace  Workspace
	Revision   string
}

// AuthState is the public-only projection. It contains no control key, device
// secret, runtime key, raw email, or authoritative identifier. The top-level
// labels describe the existing binding; attempt labels describe the account
// awaiting confirmation. The two sources are never mixed.
type AuthState struct {
	Provider        string       `json:"provider"`
	ConfigRevision  string       `json:"config_revision"`
	Status          string       `json:"status"`
	BindingRevision string       `json:"binding_revision"`
	AccountLabel    string       `json:"account_label"`
	WorkspaceLabel  string       `json:"workspace_label"`
	Attempt         *AuthAttempt `json:"attempt"`
	ErrorCode       string       `json:"error_code"`
	Warnings        []string     `json:"warnings"`
}

// AuthAttempt is the public-only pending authorization projection.
type AuthAttempt struct {
	ID               string    `json:"id"`
	UserCode         string    `json:"user_code"`
	ActivationURL    string    `json:"activation_url"`
	ExpiresAt        time.Time `json:"expires_at"`
	PollAfterSeconds int       `json:"poll_after_seconds"`
	AccountLabel     string    `json:"account_label"`
	WorkspaceLabel   string    `json:"workspace_label"`
}

// CanonicalBase validates and canonicalizes the only accepted OpenDesign
// inference base URL. A trailing slash and explicit :443 are accepted; every
// other origin, scheme, query, fragment, userinfo, port, path, or encoded path
// is rejected.
func CanonicalBase(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || strings.Contains(raw, "#") || u.Scheme != "https" || u.Opaque != "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" ||
		u.RawPath != "" {
		return "", false
	}
	if !strings.EqualFold(u.Hostname(), "amr-link.open-design.ai") {
		return "", false
	}
	if port := u.Port(); port != "" && port != "443" {
		return "", false
	}
	if u.Path != "/v1" && u.Path != "/v1/" {
		return "", false
	}
	if u.EscapedPath() != u.Path {
		return "", false
	}
	return "https://amr-link.open-design.ai/v1", true
}
