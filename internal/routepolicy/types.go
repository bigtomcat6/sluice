// Package routepolicy holds the pure route-policy model: reusable schedules,
// failover/rules/allocation groups, per-route lists, plus their strict decoding,
// compilation, validation and expansion. Condition evaluation is reused from
// internal/targetgroup.
package routepolicy

import "sluice/internal/targetgroup"

const (
	KindFailover   = "failover"
	KindRules      = "rules"
	KindAllocation = "allocation"
)

// Structural limits from the routing-policy design. The per-request skip cap
// is owned by internal/store (MaxFailoverSkips) and deliberately not repeated
// here.
const (
	MaxRouteItems = 16
	MaxMembers    = 16
	MaxRules      = 32
	MaxGroups     = 64
	MaxSchedules  = 64
	MaxDepth      = 4
	MinAttempts   = 1
	MaxAttempts   = 4
)

// DefaultAttempts is the attempts value for newly created routes.
const DefaultAttempts = 2

// UnlimitedAttempts is the explicit opt-in sentinel that lets one request use
// every distinct frozen candidate. It is a policy value, never a numeric cap.
const UnlimitedAttempts = -1

// MaxRecordedAttempts is the observation bound for one request's durable
// attempt metadata: an outside-plan start plus 16 root candidates plus 64
// groups of 16 child attempts. It is not a policy send budget; numeric routes
// still stop at MaxAttempts and only UnlimitedAttempts may reach this bound.
const MaxRecordedAttempts = 1041

// ValidAttempts reports whether attempts is one of the numeric send budgets or
// the explicit unlimited sentinel.
func ValidAttempts(attempts int) bool {
	return attempts == UnlimitedAttempts || attempts >= MinAttempts && attempts <= MaxAttempts
}

// SpecMode is independent of the allocation scheduler's Mode. Absence is legacy.
type SpecMode string

const (
	SpecModeLegacy SpecMode = ""
	SpecModeMin    SpecMode = "min"
	SpecModeMax    SpecMode = "max"
)

func (m SpecMode) Instance() bool { return m == SpecModeMin || m == SpecModeMax }

func ParseSpecMode(raw string) (SpecMode, bool) {
	m := SpecMode(raw)
	return m, m.Instance()
}

// Card is one entry of a route list, a group member or a rule branch: exactly
// one of a provider reference or a group reference. Weight exists only on a
// weighted allocation group's direct member.
type Card struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Group    string `json:"group,omitempty"`
	Weight   *int   `json:"weight,omitempty"`
}

// Allocation mode vocabulary. The four routing-extension modes are accepted
// and stored now; this build still executes them as sequential (task 4 owns
// their scheduler semantics).
const (
	ModeSequential = "sequential"
	ModeBalanced   = "balanced"
	ModeQuotaFirst = "quota_first"
	ModePace       = "pace"
	ModeFastest    = "fastest"
	ModeWeighted   = "weighted"
)

func ValidAllocationMode(mode string) bool {
	switch mode {
	case ModeSequential, ModeBalanced, ModeQuotaFirst, ModePace, ModeFastest, ModeWeighted:
		return true
	}
	return false
}

// ExecutionAllocationMode maps an accepted declaration mode to the mode this
// build actually executes. The four routing-extension modes are stored and
// validated now but run through the sequential scheduler until task 4. Keeping
// the declared mode in the compiled group and the effective mode in the
// execution tree separates the configuration boundary from the runtime and
// old-snapshot boundary.
func ExecutionAllocationMode(mode string) string {
	switch mode {
	case ModeSequential, ModeBalanced:
		return mode
	case ModeQuotaFirst, ModePace, ModeFastest, ModeWeighted:
		return ModeSequential
	}
	return mode
}

// Schedule is one reusable time window: a name, an IANA timezone and a
// condition tree evaluated with the target group semantics.
type Schedule struct {
	ID       string                `json:"id"`
	Name     string                `json:"name"`
	Timezone string                `json:"timezone"`
	When     targetgroup.Condition `json:"when"`
}

// Rule is one "if <schedule> then <card>" branch of a rules group.
type Rule struct {
	ID   string `json:"id"`
	If   string `json:"if"`
	Then Card   `json:"then"`
}

// Group is one reusable failover, rules or allocation group. A failover group
// carries an ordered Members list; a rules group carries ordered Rules plus a
// mandatory Else branch; an allocation group carries ordered Members plus a
// required sequential or balanced Mode. An allocation group with explicit
// SpecMode is an instance group whose members are direct provider/model leaves.
type Group struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Mode     string   `json:"mode,omitempty"`
	SpecMode SpecMode `json:"spec_mode,omitempty"`
	Members  []Card   `json:"members,omitempty"`
	Rules    []Rule   `json:"rules,omitempty"`
	Else     *Card    `json:"else,omitempty"`
}

// ValidationError contains only a schema path and a fixed reason, never any
// value from the untrusted document.
type ValidationError struct {
	Path   string
	Reason string
}

func (e *ValidationError) Error() string {
	return "route_policy_invalid: " + e.Path + ": " + e.Reason
}

func validationError(path, reason string) error {
	return &ValidationError{Path: path, Reason: reason}
}
