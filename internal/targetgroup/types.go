package targetgroup

import "time"

// Group is one reusable target group. Nil slices distinguish an absent JSON
// field before Compile; after parsing they mirror the document exactly.
type Group struct {
	ID            string   `json:"id"`
	Name          string   `json:"name,omitempty"`
	Timezone      string   `json:"timezone"`
	Members       []string `json:"members"`
	Rules         []Rule   `json:"rules"`
	DefaultTarget string   `json:"default_target"`
}

// Rule selects one member when its condition matches. Rules are evaluated in
// order and the first match wins.
type Rule struct {
	ID     string    `json:"id"`
	Name   string    `json:"name,omitempty"`
	When   Condition `json:"when"`
	Target string    `json:"target"`
}

// Condition is a strict union: exactly one member is non-nil/non-empty.
type Condition struct {
	All     []Condition    `json:"all,omitempty"`
	Any     []Condition    `json:"any,omitempty"`
	Weekday []int          `json:"weekday,omitempty"`
	Time    *TimeCondition `json:"time,omitempty"`
	Date    *DateCondition `json:"date,omitempty"`
}

// TimeCondition is a local wall-clock half-open interval. End may be 24:00;
// a start later than the end denotes an interval crossing midnight.
type TimeCondition struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// DateCondition tests the group-local calendar date. Values may be empty.
type DateCondition struct {
	Op     string   `json:"op"`
	Values []string `json:"values"`
}

// Decision is the pure result of evaluating one compiled group at one instant.
// MatchedRule is nil when no rule matched and DefaultTarget was used.
type Decision struct {
	Target      string    `json:"target"`
	MatchedRule *string   `json:"matched_rule"`
	EvaluatedAt time.Time `json:"evaluated_at"`
}

// RuleTrace explains one rule, including rules after the first match and every
// child condition needed to explain a short-circuited boolean result.
type RuleTrace struct {
	RuleID    string         `json:"rule_id"`
	Matched   bool           `json:"matched"`
	Condition ConditionTrace `json:"condition"`
}

// ConditionTrace identifies a node by its schema path and condition kind. It
// never repeats the declared condition value.
type ConditionTrace struct {
	Path     string           `json:"path"`
	Kind     string           `json:"kind"`
	Matched  bool             `json:"matched"`
	Children []ConditionTrace `json:"children,omitempty"`
}

// ValidationError contains only a schema path and a fixed reason, never any
// value from the untrusted declaration.
type ValidationError struct {
	Path   string
	Reason string
}

func (e *ValidationError) Error() string {
	return "condition_invalid: " + e.Path + ": " + e.Reason
}

func validationError(path, reason string) error {
	return &ValidationError{Path: path, Reason: reason}
}
