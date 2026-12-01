package control

import (
	"encoding/json"

	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

// AllocationCapabilities declares the feature-5 allocation contract: the two
// explicit group modes, the actual-path binding scope, and the shared attempt
// budget for eligible same-provider 429 retries. It is a declaration, not a
// runtime observation or a claim that a request has an allocation path.
type AllocationCapabilities struct {
	Modes    []string `json:"modes"`
	Scope    string   `json:"scope"`
	Retry429 string   `json:"retry_429"`
}

// AllocationTreeWire is the bounded, pure execution tree of a route preview.
// HasAllocation is static reachability, not a request's actual scope. Errors
// reuses the existing closed schedule-error contract.
type AllocationTreeWire struct {
	Items         []AllocationNodeWire        `json:"items"`
	EvaluatedAt   string                      `json:"evaluated_at"`
	HasAllocation bool                        `json:"has_allocation"`
	Errors        []routepolicy.ScheduleError `json:"errors"`
}

// AllocationNodeWire is one node of the frozen execution tree. GroupID appears
// on every non-provider node; Mode appears only on an allocation node. Card,
// Source, Conditions and Children are always explicit arrays/objects, never
// null.
type AllocationNodeWire struct {
	Key        string                    `json:"key"`
	Kind       string                    `json:"kind"`
	GroupID    string                    `json:"group_id,omitempty"`
	Mode       string                    `json:"mode,omitempty"`
	Card       routepolicy.Card          `json:"card"`
	Source     []routepolicy.Step        `json:"source"`
	Conditions []AllocationConditionWire `json:"conditions"`
	Children   []AllocationNodeWire      `json:"children"`
}

// AllocationConditionWire is the wire form of one evaluated rule condition.
// The execution type is converted here so the tree keeps snake_case fields.
type AllocationConditionWire struct {
	RuleID     string                      `json:"rule_id"`
	ScheduleID string                      `json:"schedule_id"`
	State      string                      `json:"state"`
	Trace      *targetgroup.ConditionTrace `json:"trace"`
}

// AllocationDecisionWire names one reference decision in a preview: the node,
// the member key and the comparison label (ratio, count, ordered or bound). It
// does not promise a send order.
type AllocationDecisionWire struct {
	NodeKey    string `json:"node_key"`
	MemberKey  string `json:"member_key"`
	Comparison string `json:"comparison"`
}

// AllocationPreview is the read-only preview projection. State is complete,
// truncated or unavailable; unavailable carries a null tree and no reference
// winner.
type AllocationPreview struct {
	State     string                   `json:"state"`
	AsOf      string                   `json:"as_of"`
	Tree      *AllocationTreeWire      `json:"tree"`
	Loads     []AllocationLoad         `json:"loads"`
	Decisions []AllocationDecisionWire `json:"decisions"`
	Pin       *RoutingPin              `json:"pin"`
}

// AllocationLoad is the observed load for one node. Known=false means the
// observation is unavailable; its numeric fields stay null and are never
// replaced with zero. A present limits snapshot does not itself make these
// numbers observable.
type AllocationLoad struct {
	NodeKey  string              `json:"node_key"`
	Known    bool                `json:"known"`
	Provider AllocationScopeLoad `json:"provider"`
	Model    AllocationScopeLoad `json:"model"`
}

// AllocationScopeLoad carries safe decimal strings. An unsafe integer or a
// missing observation is null rather than a fabricated zero.
type AllocationScopeLoad struct {
	Concurrency *string `json:"concurrency"`
	Effective   *string `json:"effective"`
}

// AllocationMemberWire is one selected direct member identity.
type AllocationMemberWire struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// AllocationStepWire is one confirmed allocation-node binding on an actual
// path. RuleEpoch and BindingRevision are strictly positive decimal strings so
// the wire never loses int64 precision.
type AllocationStepWire struct {
	NodeKey         string               `json:"node_key"`
	GroupID         string               `json:"group_id"`
	Member          AllocationMemberWire `json:"member"`
	RuleEpoch       string               `json:"rule_epoch"`
	BindingRevision string               `json:"binding_revision"`
}

// AllocationPathWire is the actual source route plus the confirmed allocation
// node bindings on it.
type AllocationPathWire struct {
	Source []routepolicy.Step   `json:"source"`
	Nodes  []AllocationStepWire `json:"nodes"`
}

// AllocationAttemptWire is one durably persisted attempt and the scope/path it
// actually used. Scope is per attempt; a legacy attempt keeps a null path.
type AllocationAttemptWire struct {
	Number int64               `json:"number"`
	Scope  string              `json:"scope"`
	Path   *AllocationPathWire `json:"path"`
}

// AllocationWaitWire is one accumulated wait bucket for an attempt. ElapsedMS
// is a non-negative decimal string or null when unknown; a genuine zero stays
// "0".
type AllocationWaitWire struct {
	Attempt   int64   `json:"attempt"`
	Kind      string  `json:"kind"`
	ElapsedMS *string `json:"elapsed_ms"`
}

// AllocationObservation is the durable, read-only allocation projection. The
// top-level Scope describes the request; each Attempt keeps its own scope and
// path, so a legacy attempt is not widened to the request-level allocation
// scope.
type AllocationObservation struct {
	State      string                  `json:"state"`
	Scope      string                  `json:"scope"`
	Reason     string                  `json:"reason"`
	Path       *AllocationPathWire     `json:"path"`
	Attempts   []AllocationAttemptWire `json:"attempts"`
	Waits      []AllocationWaitWire    `json:"waits"`
	Revision   string                  `json:"revision"`
	Generation string                  `json:"generation"`
}

// WaitingAllocation is one read-only pre-admission capacity wait. Its identity
// and public model/receipt come from the frozen admission, not from the current
// selection, and it carries no provider, upstream model, activity, TTL or usage:
// the request has no durable session/request/attempt row yet. Allocation is
// restricted to scope=allocation, state=waiting_capacity, a null confirmed path
// and no attempt; waits hold only real closed intervals.
type WaitingAllocation struct {
	RequestID   string                `json:"request_id"`
	SessionHash string                `json:"session_hash"`
	Endpoint    string                `json:"endpoint"`
	Model       string                `json:"model"`
	ReceivedAt  string                `json:"received_at"`
	Allocation  AllocationObservation `json:"allocation"`
}

// AllocationWaiting is the bounded snapshot collection of pre-admission
// capacity waits. Present means observable; an empty items list is the known
// "no wait right now", while an unavailable snapshot omits the object instead
// of pretending it is empty.
type AllocationWaiting struct {
	Items     []WaitingAllocation `json:"items"`
	Truncated bool                `json:"truncated"`
}

// The tree/path/preview/observation arrays are legally empty. Keep them as []
// instead of encoding a nil slice as null.
func (n AllocationNodeWire) MarshalJSON() ([]byte, error) {
	type wire AllocationNodeWire
	out := wire(n)
	if out.Source == nil {
		out.Source = []routepolicy.Step{}
	}
	if out.Conditions == nil {
		out.Conditions = []AllocationConditionWire{}
	}
	if out.Children == nil {
		out.Children = []AllocationNodeWire{}
	}
	return json.Marshal(out)
}

func (t AllocationTreeWire) MarshalJSON() ([]byte, error) {
	type wire AllocationTreeWire
	out := wire(t)
	if out.Items == nil {
		out.Items = []AllocationNodeWire{}
	}
	if out.Errors == nil {
		out.Errors = []routepolicy.ScheduleError{}
	}
	return json.Marshal(out)
}

func (p AllocationPathWire) MarshalJSON() ([]byte, error) {
	type wire AllocationPathWire
	out := wire(p)
	if out.Source == nil {
		out.Source = []routepolicy.Step{}
	}
	if out.Nodes == nil {
		out.Nodes = []AllocationStepWire{}
	}
	return json.Marshal(out)
}

func (p AllocationPreview) MarshalJSON() ([]byte, error) {
	type wire AllocationPreview
	out := wire(p)
	if out.Loads == nil {
		out.Loads = []AllocationLoad{}
	}
	if out.Decisions == nil {
		out.Decisions = []AllocationDecisionWire{}
	}
	return json.Marshal(out)
}

func (w AllocationWaiting) MarshalJSON() ([]byte, error) {
	type wire AllocationWaiting
	out := wire(w)
	if out.Items == nil {
		out.Items = []WaitingAllocation{}
	}
	return json.Marshal(out)
}

func (o AllocationObservation) MarshalJSON() ([]byte, error) {
	type wire AllocationObservation
	out := wire(o)
	if out.Attempts == nil {
		out.Attempts = []AllocationAttemptWire{}
	}
	if out.Waits == nil {
		out.Waits = []AllocationWaitWire{}
	}
	return json.Marshal(out)
}
