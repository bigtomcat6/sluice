// Package usage normalizes the bounded raw upstream usage object into nullable
// token counters.
//
// It never selects a route, reads configuration, persists completions, queries
// SQLite, dispatches HTTP or exposes an API. Unknown counters stay nil and are
// never coerced to zero, because a missing cached count must not be mistaken
// for a free one.
package usage

import "fmt"

// UsageState is the persisted state of a normalized usage record.
type UsageState string

const (
	// UsageComplete means all three counters were valid and known.
	UsageComplete UsageState = "complete"
	// UsagePartial means a subset of the counters was valid and known.
	UsagePartial UsageState = "partial"
	// UsageMissing means no recognized counter was present. It is not zero.
	UsageMissing UsageState = "missing"
	// UsageInvalid means the object was malformed or contained an invalid
	// counter. Callers must not persist counts from an invalid record.
	UsageInvalid UsageState = "invalid"
)

// Stable usage error codes. Callers switch on Code, never on Detail, and
// Detail never contains the raw upstream usage JSON.
const (
	CodeMalformedUsage = "malformed_usage"
	CodeInvalidUsage   = "invalid_usage"
)

// Error is a usage failure carrying a stable category.
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func usageErr(code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// Usage is the nullable token accounting for one relayed request. A nil field
// means the upstream did not report that counter; it never means zero.
type Usage struct {
	PromptTokens *int64
	CachedTokens *int64
	OutputTokens *int64
	// ReasoningTokens is the provider-reported reasoning count already included
	// in OutputTokens by the upstream. Nil is unknown, never zero, and it does
	// not participate in the legacy three-counter UsageState.
	ReasoningTokens *int64
}
