// Package credentials resolves the selected target's short-lived API key from
// exactly one read-only static source: a named process environment variable, a
// private key file, an explicitly configured OpenCode API-key entry, or the
// router's own private accounts document (managed_local).
//
// It is not general account discovery, OAuth borrowing, a key cache or a
// credential broker. Every source is read on every call and never modified from
// the resolution path, logged or returned through the control API.
package credentials

import "fmt"

// Supported credential source kinds, matching the configuration's
// credential_source values.
const (
	KindEnv      = "env"
	KindFile     = "file"
	KindOpenCode = "opencode"
	// KindManagedLocal reads the locally stored api key for one account ID from
	// the router's private accounts document. It is the credential kind
	// compiled for accounts whose key the router itself owns; opencode and env
	// accounts keep their own source kinds.
	KindManagedLocal = "managed_local"
)

// Ref selects one static credential source. The path and provider ID come only
// from explicit user configuration; nothing here traverses a home directory or
// enumerates accounts.
type Ref struct {
	Kind       string
	Env        string
	Path       string
	ProviderID string
}

// Stable credential error codes. Callers switch on Code, never on Detail.
// Detail never contains secret material or credential file content.
const (
	CodeMissing          = "missing"
	CodeTypeNotSupported = "type_not_supported"
	CodeFileInvalid      = "file_invalid"
	CodePermissionDenied = "permission_denied"
)

// Error is a credential failure carrying a stable category.
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func credErr(code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// SafeReason exposes only direct, non-nil package errors' known categories.
// External errors and wrappers use a fixed fallback without invoking methods.
func SafeReason(err error) string {
	if ce, ok := err.(*Error); ok && ce != nil {
		switch ce.Code {
		case CodeMissing, CodeTypeNotSupported, CodeFileInvalid, CodePermissionDenied:
			return ce.Code
		}
	}
	return "credential unavailable"
}
