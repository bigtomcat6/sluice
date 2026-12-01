package capacity

import (
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"time"
)

const (
	selectKindLeaf       = "leaf"
	selectKindFirst      = "first"
	selectKindSequential = "sequential"
	selectKindBalanced   = "balanced"
	selectKindBound      = "bound"

	selectComparisonRatio   = "ratio"
	selectComparisonCount   = "count"
	selectComparisonOrdered = "ordered"
	selectComparisonBound   = "bound"
)

var errSelectUnavailable = errors.New("capacity selection unavailable")

// SelectNode is one frozen capacity-selection node. The tree carries no
// callbacks: structure, authorization and health have already been frozen by
// the caller, and this package only decides among the exposed candidates.
type SelectNode struct {
	Key      string
	Kind     string
	Want     *Want
	Children []SelectNode
}

// SelectDecision records the direct member chosen at one non-leaf node.
// Comparison names the rule that node used: ratio, count, ordered or bound.
type SelectDecision struct {
	NodeKey    string
	MemberKey  string
	Comparison string
}

// Selection is one capacity choice at a single observation instant.
type Selection struct {
	Want      Want
	Path      []string
	Decisions []SelectDecision
	AsOf      time.Time
}

// SelectAcquire chooses one leaf from the frozen tree and grants exactly one
// ticket for it. Every candidate is observed with the same pure trial Inspect
// uses; only the final leaf calls the admission trial, in the same lock
// section, so candidates are never admitted and refunded to rank them.
func (e *Engine) SelectAcquire(h Holder, root SelectNode) (Selection, *Ticket, error) {
	pick, ticket, _, err := e.SelectAcquireWithFullEntries(h, root)
	return pick, ticket, err
}

// SelectAcquireWithFullEntries also returns the same-instant leaf observations
// on a full selection so the caller can account for skips without retrying a
// single leaf outside its group.
func (e *Engine) SelectAcquireWithFullEntries(h Holder, root SelectNode) (Selection, *Ticket, []EntryLoad, error) {
	if err := validateSelectTree(root); err != nil {
		return Selection{}, nil, nil, err
	}
	if e == nil {
		return Selection{}, nil, nil, errSelectUnavailable
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.clock.Now()
	// A queued request must not lose a slot to a new arrival.
	gate := e.grantLocked(now)
	outcome := e.selectLocked(h, root, now, nil, gate)
	if outcome.full != nil {
		// Only an admission that followed a chosen leaf can have purged state;
		// offer any capacity that freed before reporting the failure.
		if outcome.chosen {
			e.grantLocked(now)
		}
		e.collectUnusedScopesLocked()
		return Selection{AsOf: now}, nil, outcome.fullEntries, outcome.full
	}
	// Admission may have dropped this holder's hold on another target.
	e.grantLocked(now)
	e.collectUnusedScopesLocked()
	return outcome.selection, outcome.ticket, nil, nil
}

// selectOutcome is one locked evaluation of the pure tree. chosen reports that
// a leaf passed the read-only trial; full is then only non-nil if the matching
// atomic admission failed, which cannot happen between the two calls under the
// same mutex but keeps this helper total.
type selectOutcome struct {
	selection   Selection
	ticket      *Ticket
	full        *Full
	fullEntries []EntryLoad
	chosen      bool
}

// selectLocked evaluates the frozen tree and admits at most one final leaf.
// The caller holds e.mu and owns the surrounding grant/collect passes; this
// helper never re-enters grantLocked, so a locked grant pass can use it.
func (e *Engine) selectLocked(h Holder, root SelectNode, now time.Time, granting *waiter, gate *switchGate) selectOutcome {
	walk := &selectWalk{
		engine:   e,
		holder:   h,
		now:      now,
		live:     e.inspectHoldsLocked(h, now),
		granting: granting,
		gate:     gate,
	}
	chosen := walk.eval(root)
	if !chosen.ok {
		return selectOutcome{selection: Selection{AsOf: now}, full: chosen.full, fullEntries: walk.entries}
	}

	ticket, full := e.admitLocked(h, chosen.want, now, granting, gate)
	if full != nil {
		return selectOutcome{selection: Selection{AsOf: now}, full: full, chosen: true}
	}
	return selectOutcome{
		selection: Selection{
			Want:      chosen.want,
			Path:      chosen.path,
			Decisions: chosen.decisions,
			AsOf:      now,
		},
		ticket: ticket,
		chosen: true,
	}
}

// InspectSelect computes the same choice without granting, reclaiming, or
// advancing any hold, rate, queue or clock state. It is the read-only reference
// for preview consumers; a later request must select again.
func (e *Engine) InspectSelect(h Holder, root SelectNode) (Selection, Inspection, error) {
	if err := validateSelectTree(root); err != nil {
		return Selection{}, Inspection{}, err
	}
	if e == nil {
		return Selection{}, Inspection{}, errSelectUnavailable
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.clock.Now()
	walk := &selectWalk{
		engine: e,
		holder: h,
		now:    now,
		live:   e.inspectHoldsLocked(h, now),
		gate:   e.newSwitchGateLocked(now),
	}
	chosen := walk.eval(root)
	inspection := Inspection{AsOf: now, Entries: walk.entries}
	if !chosen.ok {
		// A reference must not turn "nothing can send" into a successful empty
		// choice; keep the same reason and retry instant a grant would return.
		return Selection{AsOf: now}, inspection, chosen.full
	}
	return Selection{
		Want:      chosen.want,
		Path:      chosen.path,
		Decisions: chosen.decisions,
		AsOf:      now,
	}, inspection, nil
}

// validateSelectTree rejects malformed local input. It deliberately imposes no
// depth or fan-out bound beyond the approved configuration contracts: wrappers
// around a legal four-level group tree must remain selectable.
func validateSelectTree(root SelectNode) error {
	return validateSelectNode(root, "root")
}

func validateSelectNode(node SelectNode, at string) error {
	switch node.Kind {
	case selectKindLeaf:
		if node.Want == nil {
			return fmt.Errorf("capacity: select node %s: leaf has no want", at)
		}
		if node.Want.Provider == "" {
			return fmt.Errorf("capacity: select node %s: leaf has no provider", at)
		}
		if len(node.Children) != 0 {
			return fmt.Errorf("capacity: select node %s: leaf has %d children", at, len(node.Children))
		}
	case selectKindFirst, selectKindSequential, selectKindBalanced:
		if node.Want != nil {
			return fmt.Errorf("capacity: select node %s: %s carries a want", at, node.Kind)
		}
		if len(node.Children) == 0 {
			return fmt.Errorf("capacity: select node %s: %s has no members", at, node.Kind)
		}
	case selectKindBound:
		if node.Want != nil {
			return fmt.Errorf("capacity: select node %s: bound carries a want", at)
		}
		if len(node.Children) != 1 {
			return fmt.Errorf("capacity: select node %s: bound has %d children", at, len(node.Children))
		}
	default:
		return fmt.Errorf("capacity: select node %s: unknown kind %q", at, node.Kind)
	}
	for i := range node.Children {
		if err := validateSelectNode(node.Children[i], fmt.Sprintf("%s/%d", at, i)); err != nil {
			return err
		}
	}
	return nil
}

// selectCandidate is one node's current entry. A node that cannot send keeps
// the existing Full reason instead of a chosen want.
type selectCandidate struct {
	entry     EntryLoad
	want      Want
	path      []string
	decisions []SelectDecision
	full      *Full
	ok        bool
}

// selectWalk is the one pure selector shared by grant and reference. The caller
// holds the engine lock and one observation instant supplies now and live.
type selectWalk struct {
	engine   *Engine
	holder   Holder
	now      time.Time
	live     inspectionHolds
	granting *waiter
	gate     *switchGate
	entries  []EntryLoad
}

func (w *selectWalk) eval(node SelectNode) selectCandidate {
	if node.Kind == selectKindLeaf {
		entry := w.engine.inspectEntryLocked(w.holder, *node.Want, w.now, &w.live, w.granting, w.gate)
		w.entries = append(w.entries, entry)
		candidate := selectCandidate{entry: entry, want: *node.Want}
		if entry.Full != nil {
			candidate.full = entry.Full
			return candidate
		}
		candidate.ok = true
		candidate.path = []string{node.Key}
		return candidate
	}

	children := make([]selectCandidate, len(node.Children))
	for i := range node.Children {
		children[i] = w.eval(node.Children[i])
	}
	if node.Kind == selectKindSequential || node.Kind == selectKindBalanced {
		// Move an exposed active account only into another slot of its own
		// origin. Bound/first children never expose additional fallback leaves.
		node.Children = slices.Clone(node.Children)
		for i := range children {
			origin := w.engine.upstream.ProviderUpstreams[children[i].want.Provider]
			if children[i].want.Origin != "" && children[i].want.Origin != origin {
				continue
			}
			active := w.engine.activeProviderLocked(children[i].want.Provider)
			if active == "" || active == children[i].want.Provider {
				continue
			}
			for j := i + 1; j < len(children); j++ {
				if children[j].want.Provider == active && (children[j].want.Origin == "" || children[j].want.Origin == origin) {
					children[i], children[j] = children[j], children[i]
					node.Children[i], node.Children[j] = node.Children[j], node.Children[i]
					break
				}
			}
		}
	}
	switch node.Kind {
	case selectKindFirst:
		return selectOnly(node, node.Children[0], children[0], selectComparisonOrdered)
	case selectKindBound:
		return selectOnly(node, node.Children[0], children[0], selectComparisonBound)
	case selectKindSequential:
		for i := range children {
			if children[i].ok {
				return selectOnly(node, node.Children[i], children[i], selectComparisonOrdered)
			}
		}
		return children[0]
	case selectKindBalanced:
		return selectBalanced(node, children)
	}
	// validateSelectTree makes this unreachable.
	return selectCandidate{}
}

// selectOnly follows a node's one exposed current entry. It never promotes a
// sibling or internal backup when that entry is full.
func selectOnly(node SelectNode, child SelectNode, result selectCandidate, comparison string) selectCandidate {
	if !result.ok {
		return result
	}
	result.path = append([]string{node.Key}, result.path...)
	result.decisions = append([]SelectDecision{{
		NodeKey:    node.Key,
		MemberKey:  child.Key,
		Comparison: comparison,
	}}, result.decisions...)
	return result
}

// selectBalanced compares only sendable direct entries. A no-concurrency entry
// switches this node alone to count; the parent sees only this node's chosen
// current entry and decides its own comparison mode.
func selectBalanced(node SelectNode, children []selectCandidate) selectCandidate {
	sendable := make([]int, 0, len(children))
	for i := range children {
		if children[i].ok {
			sendable = append(sendable, i)
		}
	}
	if len(sendable) == 0 {
		return children[0]
	}

	count := false
	for _, index := range sendable {
		entry := children[index].entry
		if entry.Provider.Concurrency == nil && entry.Model.Concurrency == nil {
			count = true
			break
		}
	}

	best := sendable[0]
	for _, index := range sendable[1:] {
		if count {
			if selectCountScore(children[index].entry) < selectCountScore(children[best].entry) {
				best = index
			}
			continue
		}
		if compareSelectFractions(selectEntryFraction(children[index].entry), selectEntryFraction(children[best].entry)) < 0 {
			best = index
		}
	}
	comparison := selectComparisonRatio
	if count {
		comparison = selectComparisonCount
	}
	return selectOnly(node, node.Children[best], children[best], comparison)
}

func selectCountScore(entry EntryLoad) int64 {
	if entry.Model.Effective > entry.Provider.Effective {
		return entry.Model.Effective
	}
	return entry.Provider.Effective
}

type selectFraction struct {
	number      int64
	denominator int64
}

// selectEntryFraction returns the larger configured concurrency ratio of the
// provider and model scopes. A scope without a concurrency limit contributes no
// denominator rather than a zero one.
func selectEntryFraction(entry EntryLoad) selectFraction {
	var best selectFraction
	have := false
	consider := func(load ScopeLoad) {
		if load.Concurrency == nil {
			return
		}
		next := selectFraction{number: load.Effective, denominator: *load.Concurrency}
		if !have || compareSelectFractions(next, best) > 0 {
			best = next
			have = true
		}
	}
	consider(entry.Provider)
	consider(entry.Model)
	if !have {
		// Unreachable while balanced calls this only in ratio mode.
		return selectFraction{denominator: 1}
	}
	return best
}

// compareSelectFractions compares two non-negative fractions exactly. bits.Mul64
// keeps both cross products 128-bit, so a large occupancy cannot overflow the
// comparison the way naive int64 multiplication could.
func compareSelectFractions(a, b selectFraction) int {
	aHigh, aLow := bits.Mul64(uint64(a.number), uint64(b.denominator))
	bHigh, bLow := bits.Mul64(uint64(b.number), uint64(a.denominator))
	switch {
	case aHigh < bHigh:
		return -1
	case aHigh > bHigh:
		return 1
	case aLow < bLow:
		return -1
	case aLow > bLow:
		return 1
	}
	return 0
}
