package protocol

import "fmt"

// Stable conversion error codes. Callers switch on Code, never on Detail.
// Detail is always fixed text chosen by this package: it never echoes a
// request or response body, tool argument, credential or client-chosen key.
const (
	CodeUnknownProtocol   = "unknown_protocol"
	CodeIncompatible      = "incompatible_protocols"
	CodeTooLarge          = "body_too_large"
	CodeInvalidJSON       = "invalid_json"
	CodeInvalidBody       = "invalid_body"
	CodeUnsupported       = "unsupported_feature"
	CodeMissingModel      = "missing_model"
	CodeMissingMaxTokens  = "missing_max_tokens"
	CodeUpstreamFailed    = "upstream_failed"
	CodeUnmappedFinish    = "unmapped_finish"
	CodeStreamTruncated   = "stream_truncated"
	CodeFrameTooLarge     = "frame_too_large"
	CodeStreamProtocol    = "stream_protocol_error"
	CodeStreamClosed      = "stream_closed"
	CodeOutputTooLarge    = "output_too_large"
	CodeUnsupportedRoute  = "unsupported_route"
	CodeInvalidToolCallID = "invalid_tool_call_id"
)

// Error is a conversion failure carrying a stable category. Field is a safe
// name from the package's known request-field table; UnsupportedField marks a
// field-shaped refusal so a caller may show the fixed detail to the client.
// UnsupportedField with an empty Field means an unknown field, whose client
// key is never echoed.
type Error struct {
	Code             string
	Detail           string
	Field            string
	UnsupportedField bool
}

func (e *Error) Error() string { return "protocol " + e.Code + ": " + e.Detail }

// errorf builds an Error. Every caller passes only package-owned constant text
// or values from a fixed vocabulary, never wire content.
func errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

func invalidf(format string, args ...any) *Error {
	return errorf(CodeInvalidBody, format, args...)
}

func unsupportedf(format string, args ...any) *Error {
	return errorf(CodeUnsupported, format, args...)
}

// unsupportedFieldf builds a field-shaped refusal. field must come from
// knownRequestFields; the detail carries that fixed name only.
func unsupportedFieldf(field, format string, args ...any) *Error {
	e := unsupportedf(format, args...)
	e.Field = field
	e.UnsupportedField = true
	return e
}
