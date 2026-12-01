// Package config strictly parses the offline schema-3 routing configuration.
package config

import (
	"time"

	"sluice/internal/credentials"
	"sluice/internal/jsonstrict"
	"sluice/internal/requestbudget"
)

// Fixed concurrency bounds. The running limit and the bounded wait queue are
// separate capacities, and a queued request waits at most QueueWaitTimeout.
const (
	MaxConcurrentRequests = credentials.DefaultMaxConcurrentRequests
	MaxQueuedRequests     = 32
	// MaxRequestBodyBytes is the fixed decoded hard cap for one request body.
	// The shared live-request budget (a thirty-second of usable memory, see
	// internal/requestbudget) can refuse a smaller body, but nothing admits one
	// above this. It is intentionally independent of jsonstrict.MaxBytes, whose
	// member/token scan budgets stay sized for the original 8 MiB body.
	MaxRequestBodyBytes       = requestbudget.DefaultHardCap
	MaxRequestHeaderBytes     = 32 << 10
	MaxJSONDepth              = jsonstrict.MaxDepth
	MaxSSEEventBytes          = 1 << 20
	MaxNonStreamResponseBytes = 32 << 20
	QueueWaitTimeout          = 60 * time.Second
)

const (
	CodeInvalidSchema = "config_invalid_schema"
	CodeInvalidSyntax = "config_invalid_syntax"
)

type Error struct{ Code, Detail string }

func (e *Error) Error() string     { return e.Code + ": " + e.Detail }
func safeError(code string) *Error { return &Error{Code: code, Detail: "invalid configuration"} }

type Server struct {
	DataAddr    string `toml:"data_addr"`
	ControlAddr string `toml:"control_addr"`
	// QuotaSampleInterval is the optional background quota sampling cadence.
	// Empty selects DefaultQuotaSampleInterval. It is never part of the private
	// router document.
	QuotaSampleInterval string `toml:"quota_sample_interval,omitempty"`
}

// DefaultQuotaSampleInterval is the reviewed passive quota sampling cadence.
// Each supported provider is read once per round; vendor serialization and
// minimum spacing still apply inside that round.
const DefaultQuotaSampleInterval = 10 * time.Minute

const maxQuotaSampleInterval = 24 * time.Hour
