package routepolicy

import (
	"strconv"
	"strings"
	"time"

	"sluice/internal/targetgroup"
)

// Execution node kinds and rule-condition evaluation states. Group kinds reuse
// KindFailover, KindRules and KindAllocation; KindProvider is the only kind of
// leaf and is never a group kind.
const (
	ExecutionKindProvider = "provider"

	ExecutionStateMatched     = "matched"
	ExecutionStateNotMatched  = "not_matched"
	ExecutionStateUnavailable = "unavailable"
)

// ExecutionCondition is one rule condition evaluated while freezing a rules
// node. Trace is nil when the schedule is unavailable. State is matched,
// not_matched or unavailable.
type ExecutionCondition struct {
	RuleID     string
	ScheduleID string
	State      string
	Trace      *targetgroup.ConditionTrace
}

// ExecutionNode is one node of a frozen execution tree. Key is the source
// position key of this occurrence, GroupID is the stable group binding
// identity, and Card is the provider or group reference that reached the node.
// A rules node keeps only the branch that was selected; its Conditions record
// every evaluated rule up to and including the first match. Group children
// keep declaration order, so failover backups remain inside their member.
type ExecutionNode struct {
	Key        string
	Kind       string
	GroupID    string
	Mode       string
	Card       Card
	Source     []Step
	Conditions []ExecutionCondition
	Children   []ExecutionNode
}

// ExecutionTree is one pure expansion of a route list at an instant. It
// preserves allocation, failover and rules boundaries instead of flattening
// them into a provider pool. HasAllocation is static reachability, not the
// actual allocation scope of a request, and an unmatched allocation branch
// gains no sending semantics from it.
type ExecutionTree struct {
	Items         []ExecutionNode
	EvaluatedAt   time.Time
	HasAllocation bool
	Errors        []ScheduleError
}

// RuleIdentity names one allocation group's structural rule set for one
// endpoint. Fingerprint is 64 lowercase hexadecimal characters: the SHA-256 of
// the canonical structure, not of display names, limits, TTLs or evaluation
// times. Bindings are keyed by EndpointID and GroupID; GroupID is the stable
// member identity rather than a route position key.
type RuleIdentity struct {
	EndpointID  string
	GroupID     string
	Fingerprint string
}

// Execution freezes the route structure at the instant. It is a pure
// computation: no credentials, capacity, session, health owner or upstream
// access. A returned tree does not change when the clock advances.
func (c *Compiled) Execution(items []Card, at time.Time) ExecutionTree {
	w := &executionWalker{
		c:          c,
		at:         at,
		seenErrors: make(map[string]struct{}),
		tree: ExecutionTree{
			EvaluatedAt:   at,
			HasAllocation: c.hasAllocation(items),
		},
	}
	for i, card := range items {
		w.tree.Items = append(w.tree.Items, w.node(card, []Step{{Kind: StepRoute, Index: i}}))
	}
	return w.tree
}

type executionWalker struct {
	c          *Compiled
	at         time.Time
	tree       ExecutionTree
	seenErrors map[string]struct{}
}

func (w *executionWalker) node(card Card, source []Step) ExecutionNode {
	node := ExecutionNode{
		Key:    executionKey(source),
		Card:   card,
		Source: cloneSteps(source),
	}
	if card.Provider != "" {
		node.Kind = ExecutionKindProvider
		return node
	}
	idx, ok := w.c.groupIndex[card.Group]
	if !ok {
		// Compile rejects unknown group references in save and load modes, so
		// the invariant holds; keep the reference visible if a future caller
		// breaks it instead of inventing a fifth node kind.
		return node
	}
	group := &w.c.groups[idx]
	source = withStep(source, Step{Kind: StepGroup, ID: group.ID})
	node.Key = executionKey(source)
	node.Source = cloneSteps(source)
	node.GroupID = group.ID
	switch group.Kind {
	case KindFailover:
		node.Kind = KindFailover
		node.Children = w.members(group, source)
	case KindAllocation:
		node.Kind = KindAllocation
		// The declared mode stays on the compiled group and in the config
		// document. The execution tree, which also feeds the existing snapshot
		// projection, carries the effective mode: task 4's extension modes run
		// through the sequential scheduler until their semantics land.
		node.Mode = ExecutionAllocationMode(group.Mode)
		node.Children = w.members(group, source)
	case KindRules:
		node.Kind = KindRules
		w.rules(&node, group, source)
	}
	return node
}

func (w *executionWalker) members(group *Group, source []Step) []ExecutionNode {
	children := make([]ExecutionNode, 0, len(group.Members))
	for i, member := range group.Members {
		children = append(children, w.node(member, withStep(source, Step{Kind: StepMember, Index: i})))
	}
	return children
}

func (w *executionWalker) rules(node *ExecutionNode, group *Group, source []Step) {
	for i := range group.Rules {
		rule := &group.Rules[i]
		condition := ExecutionCondition{RuleID: rule.ID, ScheduleID: rule.If}
		trace, err := w.c.ScheduleTrace(rule.If, w.at)
		if err != nil {
			condition.State = ExecutionStateUnavailable
			w.recordError(rule.If, group.ID)
			node.Conditions = append(node.Conditions, condition)
			continue
		}
		condition.Trace = &trace
		if trace.Matched {
			condition.State = ExecutionStateMatched
			node.Conditions = append(node.Conditions, condition)
			node.Children = []ExecutionNode{w.node(rule.Then,
				withStep(source, Step{Kind: StepRule, ID: rule.ID, Index: i}))}
			return
		}
		condition.State = ExecutionStateNotMatched
		node.Conditions = append(node.Conditions, condition)
	}
	if group.Else != nil {
		node.Children = []ExecutionNode{w.node(*group.Else, withStep(source, Step{Kind: StepElse}))}
	}
}

func (w *executionWalker) recordError(schedule, group string) {
	key := schedule + "\x00" + group
	if _, ok := w.seenErrors[key]; ok {
		return
	}
	w.seenErrors[key] = struct{}{}
	w.tree.Errors = append(w.tree.Errors, ScheduleError{
		Schedule: schedule,
		Group:    group,
		Reason:   ScheduleErrorReason,
	})
}

// hasAllocation reports whether the route can statically reach an allocation
// group. Every rule branch counts, including branches the current instant does
// not select, because the route still supports allocation semantics.
func (c *Compiled) hasAllocation(items []Card) bool {
	seen := make(map[string]struct{})
	var card func(Card) bool
	var group func(string) bool
	card = func(c Card) bool {
		if c.Provider != "" {
			return false
		}
		return group(c.Group)
	}
	group = func(id string) bool {
		if _, ok := seen[id]; ok {
			return false
		}
		seen[id] = struct{}{}
		idx, ok := c.groupIndex[id]
		if !ok {
			return false
		}
		g := &c.groups[idx]
		switch g.Kind {
		case KindAllocation:
			return true
		case KindFailover:
			for _, member := range g.Members {
				if card(member) {
					return true
				}
			}
		case KindRules:
			for _, rule := range g.Rules {
				if card(rule.Then) {
					return true
				}
			}
			if g.Else != nil {
				return card(*g.Else)
			}
		}
		return false
	}
	for _, item := range items {
		if card(item) {
			return true
		}
	}
	return false
}

// executionKey builds the position key from the schema-shaped source path.
func executionKey(source []Step) string {
	var b strings.Builder
	for _, step := range source {
		if b.Len() > 0 {
			b.WriteByte('/')
		}
		switch step.Kind {
		case StepRoute:
			b.WriteString("route[")
			b.WriteString(strconv.Itoa(step.Index))
			b.WriteByte(']')
		case StepGroup:
			b.WriteString("group:")
			b.WriteString(step.ID)
		case StepMember:
			b.WriteString("member[")
			b.WriteString(strconv.Itoa(step.Index))
			b.WriteByte(']')
		case StepRule:
			b.WriteString("rule[")
			b.WriteString(strconv.Itoa(step.Index))
			b.WriteByte(']')
		case StepElse:
			b.WriteString("else")
		}
	}
	return b.String()
}

func cloneSteps(source []Step) []Step {
	return append([]Step(nil), source...)
}
