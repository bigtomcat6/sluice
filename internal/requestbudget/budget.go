// Package requestbudget bounds one request's decoded body representations and
// the bytes all live requests may hold at once.
//
// The bounds follow the gateway model this project adopted from Magpie: a
// single request may be at most 512 MiB decoded, and the bytes held by live
// requests together may be at most a thirty-second of the memory the process
// may use (512 MiB at most). A body that does not fit the shared budget is
// refused instead of waiting, so a request can never monopolize the budget and
// no queue or deadlock is added. The budget covers decoded bytes, never a
// promise about process RSS: encoders, parsers and indexes allocate more than
// the bytes they are given.
//
// Only the request chain uses this package. Response, journal and stored-PII
// budgets keep their own fixed values.
package requestbudget

import (
	"context"
	"errors"
	"math"
	"sync"
	"unicode/utf8"
)

const (
	// DefaultHardCap is the decoded size no single request body may exceed.
	DefaultHardCap = 512 << 20
	// FallbackBudget is used only when the startup memory probe is unreliable.
	// A known low-memory machine is never raised to it.
	FallbackBudget = 64 << 20
	// ReserveUnit is the increment an unknown-length body is admitted in.
	ReserveUnit = 1 << 20
)

// ErrNoSpace is the fixed refusal for a body that does not fit the shared
// budget. It is non-blocking: no reservation waits for room.
var ErrNoSpace = errors.New("requestbudget: the request body does not fit the shared budget")

// ErrOverHardCap is the refusal for a measured representation above the
// per-request hard cap. Callers map it to 413; ErrNoSpace is a 503.
var ErrOverHardCap = errors.New("requestbudget: the representation exceeds the request hard cap")

// JSONRewriteBound is a covering upper bound on re-encoding a JSON document
// whose values stay raw and whose keys and string values pass through
// encoding/json with HTML escaping disabled. One source byte can become six
// (a control byte or a JSON-sensitive ASCII byte escapes to a \uXXXX token),
// and structural punctuation only disappears. The fixed slack covers the
// small key/value skeleton a converter adds. It is deliberately conservative:
// a caller that cannot admit this bound is refused instead of allocating.
func JSONRewriteBound(n int64) int64 {
	const slack = int64(256 << 10)
	if n < 0 || n > (math.MaxInt64-slack)/6 {
		return math.MaxInt64
	}
	return 6*n + slack
}

// Budget is a non-blocking shared byte reservoir. TryReserve takes bytes when
// the remaining room can hold them; otherwise it reports false at once.
type Budget struct {
	mu     sync.Mutex
	limit  int64
	held   int64
	broken bool
}

// NewBudget returns a budget with a fixed positive limit.
func NewBudget(limit int64) *Budget {
	if limit < 1 {
		limit = 1
	}
	return &Budget{limit: limit}
}

// Limit is the most bytes all holds may reserve together.
func (b *Budget) Limit() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.limit
}

// Held is the bytes reserved by live holds, for diagnostics and tests.
func (b *Budget) Held() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held
}

// Broken reports that a previous release over-refunded the budget. A broken
// budget refuses every later reservation instead of silently over-admitting.
func (b *Budget) Broken() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.broken
}

func (b *Budget) tryReserve(n int64) bool {
	if n <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.broken || b.held+n > b.limit {
		return false
	}
	b.held += n
	return true
}

func (b *Budget) release(n int64) {
	if n <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > b.held {
		// A double release or an unpaired reservation would otherwise admit
		// more bytes than the machine may hold. Keep the deficit at zero and
		// refuse from here on.
		b.held = 0
		b.broken = true
		return
	}
	b.held -= n
}

// Limits are the bounds one request path must obey. A zero Limits normalizes
// to the production hard cap; direct internal callers that did not pass the
// HTTP edge get no shared reservation but still obey the hard cap.
type Limits struct {
	HardCap int64
	Budget  *Budget
	Hold    *Hold
}

// Normalized returns limits with a positive hard cap, applying the production
// hard cap when none was supplied. It never allocates a shared budget; callers
// must supply the edge's budget explicitly.
func (l Limits) Normalized() Limits {
	if l.HardCap <= 0 {
		l.HardCap = DefaultHardCap
	}
	return l
}

// HardCapLimit returns the effective decoded per-request bound.
func (l Limits) HardCapLimit() int64 {
	if l.HardCap <= 0 {
		return DefaultHardCap
	}
	return l.HardCap
}

// ProductionLimits are the bounds every HTTP data request uses: the fixed
// hard cap and the process-wide shared budget.
func ProductionLimits() Limits {
	return Limits{HardCap: DefaultHardCap, Budget: Default()}
}

// ReserveMeasured admits an exactly measured representation (a body that has
// already been read, or whose size is computed without allocating it). A
// measured size above the hard cap is ErrOverHardCap; a size the shared budget
// cannot hold is ErrNoSpace. Without a request hold only the hard cap applies,
// which is the behavior of direct internal callers.
func (l Limits) ReserveMeasured(n int64) error {
	if n <= 0 {
		return nil
	}
	if n > l.HardCapLimit() {
		return ErrOverHardCap
	}
	if l.Hold != nil {
		if err := l.Hold.ReserveRepresentation(n); err != nil {
			return ErrNoSpace
		}
	}
	return nil
}

// ReserveConservative admits a provably covering upper bound for a
// representation before it is built. Neither an over-cap bound nor missing
// room can be told apart from a real refusal at this point, so both are
// ErrNoSpace (503). The built representation's measured size is checked again
// afterwards, where a real over-cap result is ErrOverHardCap (413).
func (l Limits) ReserveConservative(n int64) error {
	if n <= 0 {
		return nil
	}
	if n > l.HardCapLimit() {
		return ErrNoSpace
	}
	if l.Hold != nil {
		if err := l.Hold.ReserveRepresentation(n); err != nil {
			return ErrNoSpace
		}
	}
	return nil
}

// CheckMeasured is ReserveMeasured without charging again: it reports whether
// an already built representation still fits the hard cap.
func (l Limits) CheckMeasured(n int64) error {
	if n <= 0 {
		return nil
	}
	if n > l.HardCapLimit() {
		return ErrOverHardCap
	}
	if l.Hold != nil {
		if err := l.Hold.ReserveRepresentation(n); err != nil {
			return ErrNoSpace
		}
	}
	return nil
}

// RewriteBound is the conservative bound for one JSON rewrite: an output that
// re-encodes input-derived strings and field names. Six covers encoding/json's
// widest escape of a decoded byte that cost at least one input byte; the fixed
// slack covers a converter's own short protocol labels and skeleton.
func (l Limits) RewriteBound(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return JSONRewriteBound(n)
}

// JSONQuotedLen is encoding/json's exact length for a valid UTF-8 string with
// HTML escaping disabled, without allocating. A negative result means the
// string is not encodable as valid UTF-8.
func JSONQuotedLen(s string) int {
	n := 2
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '"' || c == '\\':
			n += 2
			i++
		case c == '\b' || c == '\f' || c == '\n' || c == '\r' || c == '\t':
			n += 2
			i++
		case c < 0x20:
			n += 6
			i++
		case c < utf8.RuneSelf:
			n++
			i++
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				return -1
			}
			if r == '\u2028' || r == '\u2029' {
				n += 6
			} else {
				n += size
			}
			i += size
		}
	}
	return n
}

// BudgetRef is the shared budget these limits charge, or the process default
// when none was supplied.
func (l Limits) BudgetRef() *Budget {
	if l.Budget != nil {
		return l.Budget
	}
	return Default()
}

// Hold is one request's reservation. ReserveRepresentation grows the
// reservation to the largest body representation the request will build; the
// delta is charged non-blockingly to the shared budget. Release returns the
// whole reservation exactly once, however often it is called.
type Hold struct {
	mu             sync.Mutex
	budget         *Budget
	hardCap        int64
	representation int64
	reserved       int64
	released       bool
}

// NewHold starts one request's reservation against these limits.
func (l Limits) NewHold() *Hold {
	return &Hold{budget: l.Budget, hardCap: l.HardCapLimit()}
}

// ReserveRepresentation records that this request holds or is about to build a
// representation of n decoded bytes. Smaller or repeated values are no-ops. It
// never waits: a representation above the hard cap or the shared room returns
// ErrNoSpace before any caller allocates for it.
func (h *Hold) ReserveRepresentation(n int64) error {
	if h == nil {
		return nil
	}
	if n <= 0 {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return ErrNoSpace
	}
	if n > h.hardCap {
		return ErrNoSpace
	}
	if n <= h.representation {
		return nil
	}
	delta := n - h.representation
	if h.budget != nil && !h.budget.tryReserve(delta) {
		return ErrNoSpace
	}
	h.representation = n
	h.reserved += delta
	return nil
}

// Representation is the largest representation this hold has reserved.
func (h *Hold) Representation() int64 {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.representation
}

// HardCap is this hold's decoded per-request bound.
func (h *Hold) HardCap() int64 {
	if h == nil {
		return DefaultHardCap
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hardCap <= 0 {
		return DefaultHardCap
	}
	return h.hardCap
}

// Release returns every reserved byte exactly once.
func (h *Hold) Release() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.released {
		h.mu.Unlock()
		return
	}
	h.released = true
	reserved := h.reserved
	h.reserved = 0
	budget := h.budget
	h.mu.Unlock()
	if budget != nil {
		budget.release(reserved)
	}
}

// LimitsFrom returns the request limits carried by a context, or the production
// hard cap without a shared reservation for a caller that did not come through
// the HTTP edge.
func LimitsFrom(ctx context.Context) Limits {
	if ctx == nil {
		return Limits{HardCap: DefaultHardCap}
	}
	if l, ok := ctx.Value(limitsKey{}).(Limits); ok && l.HardCap > 0 {
		if l.Hold == nil {
			l.Hold = FromContext(ctx)
		}
		return l
	}
	if h := FromContext(ctx); h != nil {
		return Limits{HardCap: h.HardCap(), Hold: h}
	}
	return Limits{HardCap: DefaultHardCap}
}

type limitsKey struct{}

// WithLimits attaches the request's hard cap, shared budget and hold to one
// context. The hold is also stored under the hold key so package helpers that
// only look for a reservation still find it.
func WithLimits(ctx context.Context, limits Limits) context.Context {
	if limits.HardCap <= 0 {
		limits.HardCap = DefaultHardCap
	}
	ctx = context.WithValue(ctx, limitsKey{}, limits)
	if limits.Hold != nil {
		ctx = WithHold(ctx, limits.Hold)
	}
	return ctx
}

type holdKey struct{}

// WithHold attaches one request's reservation to its context. Every child
// context and dispatch path reads it from there.
func WithHold(ctx context.Context, hold *Hold) context.Context {
	if hold == nil {
		return ctx
	}
	return context.WithValue(ctx, holdKey{}, hold)
}

// FromContext returns the request's hold, or nil for a caller that did not
// pass through the HTTP edge.
func FromContext(ctx context.Context) *Hold {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(holdKey{}).(*Hold)
	return h
}

var defaultOnce sync.Once

// Default returns the process-wide shared budget, sized once from the startup
// memory probe. The probe is local and tiny: one sysctl, two procfs files, or
// one Windows API call; there are no dependencies, configuration or timers.
func Default() *Budget {
	defaultOnce.Do(func() {
		global = NewBudget(LimitFor(Probe()))
	})
	return global
}

var global *Budget

// LimitFor derives the shared budget from the machine memory a process may use.
// known is false when the probe could not be trusted, in which case the fallback
// applies. A known value below the fallback is kept: never inflate a small
// machine, because the bound is what one body may actually hold.
func LimitFor(memory int64, known bool) int64 {
	if !known || memory <= 0 {
		return FallbackBudget
	}
	limit := memory / 32
	if limit < 1 {
		limit = 1
	}
	if limit > DefaultHardCap {
		limit = DefaultHardCap
	}
	return limit
}

// AssemblyBound is a covering upper bound for one overlay assembly: the
// admitted body, every configured overlay value and key, the protocol skeleton
// a converter adds, and one MiB of slack for account-precision values rendered
// from the route. The assembled body is measured again afterwards; this bound
// only decides whether the builder may allocate at all.
func AssemblyBound(n, overlay int64) int64 {
	const slack = int64(1 << 20)
	if n < 0 || overlay < 0 || n > math.MaxInt64-slack-overlay {
		return math.MaxInt64
	}
	return n + overlay + slack
}

// ConversionBound is a conservative peak envelope for one protocol conversion
// of an admitted body of n bytes: the input, a decoded copy whose strings never
// exceed their wire length, and an encoded output that re-encodes those strings
// (never longer than the wire form) and adds bounded per-part wrappers. Four
// copies of the input plus one MiB covers that envelope with margin. A body
// whose envelope cannot be admitted is refused (503) instead of allocating the
// conversion's output first.
func ConversionBound(n int64) int64 {
	const slack = int64(1 << 20)
	if n < 0 || n > (math.MaxInt64-slack)/4 {
		return math.MaxInt64
	}
	return 4*n + slack
}
