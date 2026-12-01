package app

import (
	"encoding/json"
	"sort"
	"strconv"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/health"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

// allocationProjectionMaxNodes bounds the expanded node count before the
// frozen execution tree is built. A legal policy can reference shared groups
// many times; this guard rejects the giant cases without first materializing
// them. The 64 KiB wire budget below still owns the exact projection limit.
const allocationProjectionMaxNodes = 512

// Observations are optional on the wire; the full record remains durable.
const maxAllocationObservationBytes = 64 << 10

// allocationWaitingMaxItems bounds the pre-admission wait collection. The
// 512 KiB snapshot budget is enforced separately; this cap keeps the list a
// flat, sortable observation rather than a paginated feed.
const allocationWaitingMaxItems = 50

// allocationPinNodeKey is the reference-only candidate for a route subject pin.
// A pin is not a frozen tree node or a durable node binding; this synthetic
// key only names its direct candidate in the preview decision stream.
const allocationPinNodeKey = "route/pin"

// allocationCardsShape is the static size/allocation reachability of a card
// list. Node counts mirror execution expansion at one instant: failover and
// allocation keep every member, while a rules node keeps only the branch its
// same-instant condition evaluation selects. hasAllocation remains static
// reachability over every branch, matching ExecutionTree.HasAllocation.
type allocationCardsShape struct {
	nodes         int
	hasAllocation bool
}

func addAllocationShape(a, b allocationCardsShape) allocationCardsShape {
	return allocationCardsShape{
		nodes:         addAllocationNodes(a.nodes, b.nodes),
		hasAllocation: a.hasAllocation || b.hasAllocation,
	}
}

func addAllocationNodes(a, b int) int {
	if a > allocationProjectionMaxNodes || b > allocationProjectionMaxNodes || a > allocationProjectionMaxNodes-b {
		return allocationProjectionMaxNodes + 1
	}
	return a + b
}

func allocationCardsShapeFor(policy routepolicy.Policy, compiled *routepolicy.Compiled, cards []routepolicy.Card, at time.Time) allocationCardsShape {
	groups := make(map[string]*routepolicy.Group, len(policy.Groups))
	for i := range policy.Groups {
		groups[policy.Groups[i].ID] = &policy.Groups[i]
	}
	memo := make(map[string]allocationCardsShape, len(groups))
	visiting := make(map[string]bool, len(groups))
	var cardShape func(routepolicy.Card) allocationCardsShape
	var groupShape func(string) allocationCardsShape
	groupShape = func(id string) allocationCardsShape {
		if shape, ok := memo[id]; ok {
			return shape
		}
		group, ok := groups[id]
		if !ok || visiting[id] {
			return allocationCardsShape{nodes: 1}
		}
		visiting[id] = true
		defer delete(visiting, id)
		shape := allocationCardsShape{nodes: 1, hasAllocation: group.Kind == routepolicy.KindAllocation}
		switch group.Kind {
		case routepolicy.KindFailover, routepolicy.KindAllocation:
			for _, member := range group.Members {
				shape = addAllocationShape(shape, cardShape(member))
			}
		case routepolicy.KindRules:
			allocated := shape.hasAllocation
			selected := allocationCardsShape{}
			matched := false
			for i := range group.Rules {
				child := cardShape(group.Rules[i].Then)
				allocated = allocated || child.hasAllocation
				if matched {
					continue
				}
				// Reuse the compiled schedule evaluation that Execution uses.
				// Unavailable conditions fall through exactly as they do when
				// the execution tree is frozen.
				trace, err := compiled.ScheduleTrace(group.Rules[i].If, at)
				if err == nil && trace.Matched {
					selected = child
					matched = true
				}
			}
			if group.Else != nil {
				child := cardShape(*group.Else)
				allocated = allocated || child.hasAllocation
				if !matched {
					selected = child
				}
			}
			shape.nodes = addAllocationNodes(1, selected.nodes)
			shape.hasAllocation = allocated
		}
		memo[id] = shape
		return shape
	}
	cardShape = func(card routepolicy.Card) allocationCardsShape {
		if card.Provider != "" {
			return allocationCardsShape{nodes: 1}
		}
		return groupShape(card.Group)
	}
	var out allocationCardsShape
	for _, card := range cards {
		out = addAllocationShape(out, cardShape(card))
	}
	return out
}

// allocationPreviewForCards builds the C5 read-only projection. The caller has
// already checked the static shape and confirmed this list reaches allocation.
// It reads only the frozen draft policy, the optional health metadata and one
// pure capacity selector observation: no credential, session or upstream I/O.
func allocationPreviewForCards(graph *configured.Graph, compiled *routepolicy.Compiled, shape allocationCardsShape, cards []routepolicy.Card, model, pinProvider string, at time.Time, engine *capacity.Engine, tracker *health.Tracker) control.AllocationPreview {
	if shape.nodes > allocationProjectionMaxNodes {
		return allocationTruncatedPreview(at)
	}
	// Graph.ExecutionTree is this same Compiled.Execution over the saved
	// endpoint route. A draft preview must execute the effective overlay, so it
	// uses the compiled draft policy directly rather than re-expanding a
	// different saved plan.
	tree := compiled.Execution(cards, at)
	return allocationPreviewFromTree(graph, tree, model, pinProvider, at, engine, tracker)
}

func allocationTruncatedPreview(at time.Time) control.AllocationPreview {
	return control.AllocationPreview{
		State:     "truncated",
		AsOf:      allocationInstant(at),
		Tree:      nil,
		Loads:     []control.AllocationLoad{},
		Decisions: []control.AllocationDecisionWire{},
	}
}

func allocationPreviewFromTree(graph *configured.Graph, tree routepolicy.ExecutionTree, model, pinProvider string, at time.Time, engine *capacity.Engine, tracker *health.Tracker) control.AllocationPreview {
	wire := allocationTreeWire(tree)
	// Marshal the bounded tree once. Prechecking the node expansion keeps this
	// from ever materializing an unbounded DAG; the wire budget then decides
	// whether the exact tree fits the existing preview contract.
	if blob, err := json.Marshal(wire); err != nil || len(blob) > control.MaxRoutingPreviewBytes {
		return allocationTruncatedPreview(at)
	}
	preview := control.AllocationPreview{
		State:     "complete",
		AsOf:      allocationInstant(tree.EvaluatedAt),
		Tree:      &wire,
		Loads:     []control.AllocationLoad{},
		Decisions: []control.AllocationDecisionWire{},
	}
	holder := capacity.Holder{}
	compatible := allocationModelCompatibleProviders(graph, model)
	seen := map[string]bool{}
	root, selectKeys, ok := allocationSelectTree(graph, tree.Items, model, compatible, pinProvider, tracker, seen)
	if !ok {
		wants, wantKeys := allocationProviderLeaves(graph, tree.Items, model, compatible, tracker, map[string]bool{})
		inspection := engine.Inspect(holder, wants)
		preview.Loads = allocationObservedLoads(inspection, wantKeys)
		if !inspection.AsOf.IsZero() {
			preview.AsOf = allocationInstant(inspection.AsOf)
		}
		return preview
	}
	selection, inspection, err := engine.InspectSelect(holder, root)
	switch {
	case err == nil:
		preview.AsOf = allocationInstant(inspection.AsOf)
		preview.Loads = allocationObservedLoads(inspection, selectKeys)
		preview.Decisions = allocationDecisionWires(selection.Decisions)
	case inspection.AsOf.IsZero():
		// No live engine: keep the unknown observation explicit and never
		// substitute the zero Selection for a successful empty choice.
		wants, wantKeys := allocationProviderLeaves(graph, tree.Items, model, compatible, tracker, map[string]bool{})
		inspection = engine.Inspect(holder, wants)
		preview.Loads = allocationObservedLoads(inspection, wantKeys)
		if !inspection.AsOf.IsZero() {
			preview.AsOf = allocationInstant(inspection.AsOf)
		}
	default:
		// A full reference keeps the same inspection and the existing full
		// reason, but has no chosen member to publish.
		preview.AsOf = allocationInstant(inspection.AsOf)
		preview.Loads = allocationObservedLoads(inspection, selectKeys)
	}
	if blob, err := json.Marshal(preview); err != nil || len(blob) > control.MaxRoutingPreviewBytes {
		return allocationTruncatedPreview(at)
	}
	return preview
}

// allocationTreeWire maps the frozen execution tree onto the closed control
// projection.
func allocationTreeWire(tree routepolicy.ExecutionTree) control.AllocationTreeWire {
	items := make([]control.AllocationNodeWire, 0, len(tree.Items))
	for i := range tree.Items {
		items = append(items, allocationNodeWire(tree.Items[i]))
	}
	return control.AllocationTreeWire{
		Items:         items,
		EvaluatedAt:   allocationInstant(tree.EvaluatedAt),
		HasAllocation: tree.HasAllocation,
		Errors:        append([]routepolicy.ScheduleError{}, tree.Errors...),
	}
}

func allocationNodeWire(node routepolicy.ExecutionNode) control.AllocationNodeWire {
	// The existing snapshot/tree projection predates weighted allocation. Its
	// closed card shape is {provider} or {group}; never leak the new weight
	// member into a projection that older GUI/CLI/supervisor decoders reject.
	card := node.Card
	card.Weight = nil
	mode := node.Mode
	if node.Kind == routepolicy.KindAllocation {
		mode = routepolicy.ExecutionAllocationMode(mode)
	}
	out := control.AllocationNodeWire{
		Key:        node.Key,
		Kind:       node.Kind,
		GroupID:    node.GroupID,
		Mode:       mode,
		Card:       card,
		Source:     append([]routepolicy.Step{}, node.Source...),
		Conditions: make([]control.AllocationConditionWire, 0, len(node.Conditions)),
		Children:   make([]control.AllocationNodeWire, 0, len(node.Children)),
	}
	for _, condition := range node.Conditions {
		// ExecutionCondition is a pure internal value without wire tags; this
		// explicit conversion keeps the C5 snake_case condition schema.
		out.Conditions = append(out.Conditions, control.AllocationConditionWire{
			RuleID:     condition.RuleID,
			ScheduleID: condition.ScheduleID,
			State:      condition.State,
			Trace:      condition.Trace,
		})
	}
	for i := range node.Children {
		out.Children = append(out.Children, allocationNodeWire(node.Children[i]))
	}
	return out
}

// allocationLeafCooling checks the exact provider/model cooling metadata
// available to preview. GateReadOnly needs a credential-derived identity and
// observation order, which preview must not allocate; the final Reserve still
// owns the real gate. A missing scope stays unknown.
func allocationLeafCooling(graph *configured.Graph, provider, model string, tracker *health.Tracker) bool {
	if graph == nil || tracker == nil || provider == "" || model == "" {
		return false
	}
	p, ok := graph.Provider(provider)
	if !ok {
		return false
	}
	return tracker.CoolingReadOnly(providerHealthConfig(p), provider, model) != nil
}

// allocationLeafIdentity matches the runtime instance order's dedup key: the
// provider and resolved wire model. Local aliases that resolve to the same wire
// instance are one real target and appear once.
func allocationLeafIdentity(graph *configured.Graph, provider, model string) string {
	if graph != nil && model != "" {
		if p, ok := graph.Provider(provider); ok {
			if m, ok := p.Models[model]; ok {
				return provider + "\x00" + m.WireModel
			}
		}
	}
	return provider + "\x00" + model
}

func allocationLeafVisible(graph *configured.Graph, card routepolicy.Card, model string, tracker *health.Tracker, seen map[string]bool) bool {
	identity := allocationLeafIdentity(graph, card.Provider, model)
	if seen[identity] {
		return false
	}
	// Runtime keeps the first resolved instance before health filtering.
	// A legacy leaf still claims its slot only when it is traversable.
	if card.Model != "" {
		seen[identity] = true
	}
	if allocationLeafCooling(graph, card.Provider, model, tracker) {
		return false
	}
	seen[identity] = true
	return true
}

// allocationSelectTree maps the frozen execution boundaries onto the one pure
// capacity selector. Allocation nodes keep their declared mode. A failover
// inside the actual allocation scope exposes only its current entry, while an
// external legacy failover keeps the old sequential skip to a sendable backup.
// A rules node keeps only its frozen selected branch. No ranking, balancing or
// backup promotion is recomputed here. Leaves use their exact provider/model
// and are deduplicated by resolved wire identity, matching runtime freezing.
func allocationSelectTree(graph *configured.Graph, items []routepolicy.ExecutionNode, model string, compatible map[string]bool, pinProvider string, tracker *health.Tracker, seen map[string]bool) (capacity.SelectNode, []string, bool) {
	nodes := make([]capacity.SelectNode, 0, len(items))
	keys := []string{}
	for i := range items {
		node, ok := allocationSelectNode(graph, items[i], model, compatible, &keys, false, tracker, seen)
		if ok {
			nodes = append(nodes, node)
		}
	}
	var root capacity.SelectNode
	ok := len(nodes) != 0
	switch {
	case len(nodes) == 1:
		root = nodes[0]
	case len(nodes) > 1:
		root = capacity.SelectNode{Key: "route", Kind: "sequential", Children: nodes}
	}
	if pinProvider != "" && !allocationLeafCooling(graph, pinProvider, model, tracker) && (model == "" || compatible[pinProvider]) {
		pin := capacity.SelectNode{Key: allocationPinNodeKey, Kind: "leaf", Want: &capacity.Want{Provider: pinProvider, Model: model}}
		keys = append([]string{allocationPinNodeKey}, keys...)
		if ok {
			root = capacity.SelectNode{Key: "route", Kind: "sequential", Children: []capacity.SelectNode{pin, root}}
		} else {
			root = capacity.SelectNode{Key: "route", Kind: "sequential", Children: []capacity.SelectNode{pin}}
		}
		ok = true
	}
	if !ok {
		return capacity.SelectNode{}, nil, false
	}
	return root, keys, true
}

func allocationSelectNode(graph *configured.Graph, node routepolicy.ExecutionNode, model string, compatible map[string]bool, keys *[]string, inAllocation bool, tracker *health.Tracker, seen map[string]bool) (capacity.SelectNode, bool) {
	switch node.Kind {
	case routepolicy.ExecutionKindProvider:
		if node.Card.Provider == "" {
			return capacity.SelectNode{}, false
		}
		leafModel := node.Card.Model
		if leafModel == "" {
			leafModel = model
			if leafModel != "" && !compatible[node.Card.Provider] {
				return capacity.SelectNode{}, false
			}
		} else if !allocationLeafCompatible(graph, node.Card.Provider, leafModel) {
			return capacity.SelectNode{}, false
		}
		if !allocationLeafVisible(graph, node.Card, leafModel, tracker, seen) {
			return capacity.SelectNode{}, false
		}
		*keys = append(*keys, node.Key)
		want := capacity.Want{Provider: node.Card.Provider, Model: leafModel}
		return capacity.SelectNode{Key: node.Key, Kind: "leaf", Want: &want}, true
	case routepolicy.KindAllocation:
		// Execution trees carry the effective mode, but keep the boundary
		// explicit: an extension mode accepted by config must never make the
		// old projection disappear before task 4 implements it.
		mode := routepolicy.ExecutionAllocationMode(node.Mode)
		if mode != routepolicy.ModeSequential && mode != routepolicy.ModeBalanced {
			return capacity.SelectNode{}, false
		}
		children := make([]capacity.SelectNode, 0, len(node.Children))
		for i := range node.Children {
			if child, ok := allocationSelectNode(graph, node.Children[i], model, compatible, keys, true, tracker, seen); ok {
				children = append(children, child)
			}
		}
		if len(children) == 0 {
			return capacity.SelectNode{}, false
		}
		return capacity.SelectNode{Key: node.Key, Kind: mode, Children: children}, true
	case routepolicy.KindFailover:
		children := make([]capacity.SelectNode, 0, len(node.Children))
		for i := range node.Children {
			child, ok := allocationSelectNode(graph, node.Children[i], model, compatible, keys, inAllocation, tracker, seen)
			if !ok {
				continue
			}
			if inAllocation {
				return capacity.SelectNode{Key: node.Key, Kind: "first", Children: []capacity.SelectNode{child}}, true
			}
			children = append(children, child)
		}
		if len(children) == 0 {
			return capacity.SelectNode{}, false
		}
		return capacity.SelectNode{Key: node.Key, Kind: "sequential", Children: children}, true
	case routepolicy.KindRules:
		for i := range node.Children {
			if child, ok := allocationSelectNode(graph, node.Children[i], model, compatible, keys, inAllocation, tracker, seen); ok {
				return capacity.SelectNode{Key: node.Key, Kind: "bound", Children: []capacity.SelectNode{child}}, true
			}
		}
		return capacity.SelectNode{}, false
	}
	return capacity.SelectNode{}, false
}

// allocationLeafCompatible checks one exact instance card. A legacy allocation
// leaf has no card model, so its provider compatibility stays the route's
// frozen public model. An instance allocation leaf names the real local model.
func allocationLeafCompatible(graph *configured.Graph, provider, model string) bool {
	if graph == nil || model == "" {
		return true
	}
	p, ok := graph.Provider(provider)
	if !ok {
		return false
	}
	_, ok = p.Models[model]
	return ok
}

func allocationProviderLeaves(graph *configured.Graph, items []routepolicy.ExecutionNode, model string, compatible map[string]bool, tracker *health.Tracker, seen map[string]bool) ([]capacity.Want, []string) {
	wants := []capacity.Want{}
	keys := []string{}
	var visit func(routepolicy.ExecutionNode)
	visit = func(node routepolicy.ExecutionNode) {
		if node.Kind == routepolicy.ExecutionKindProvider {
			leafModel := node.Card.Model
			if leafModel == "" {
				leafModel = model
				if node.Card.Provider != "" && leafModel != "" && !compatible[node.Card.Provider] {
					return
				}
			} else if !allocationLeafCompatible(graph, node.Card.Provider, leafModel) {
				return
			}
			if node.Card.Provider == "" {
				return
			}
			if !allocationLeafVisible(graph, node.Card, leafModel, tracker, seen) {
				return
			}
			wants = append(wants, capacity.Want{Provider: node.Card.Provider, Model: leafModel})
			keys = append(keys, node.Key)
			return
		}
		for i := range node.Children {
			visit(node.Children[i])
		}
	}
	for i := range items {
		visit(items[i])
	}
	return wants, keys
}

// allocationModelCompatibleProviders returns the providers that declare the
// public model. A nil/empty model means the subject is a group preview with no
// public model, so no leaf is filtered.
func allocationModelCompatibleProviders(graph *configured.Graph, model string) map[string]bool {
	if graph == nil || model == "" {
		return nil
	}
	out := map[string]bool{}
	for _, provider := range graph.Providers() {
		if _, ok := provider.Models[model]; ok {
			out[provider.ID] = true
		}
	}
	return out
}

func allocationObservedLoads(inspection capacity.Inspection, keys []string) []control.AllocationLoad {
	if len(inspection.Entries) != len(keys) {
		return []control.AllocationLoad{}
	}
	out := make([]control.AllocationLoad, 0, len(inspection.Entries))
	for i := range inspection.Entries {
		entry := inspection.Entries[i]
		load := control.AllocationLoad{NodeKey: keys[i], Known: entry.Known}
		if entry.Known {
			provider, providerOK := allocationScopeLoad(entry.Provider)
			model, modelOK := allocationScopeLoad(entry.Model)
			if !providerOK || !modelOK {
				load = control.AllocationLoad{NodeKey: keys[i]}
			} else {
				load.Provider, load.Model = provider, model
			}
		}
		out = append(out, load)
	}
	return out
}

func allocationScopeLoad(load capacity.ScopeLoad) (control.AllocationScopeLoad, bool) {
	if load.Effective < 0 || load.Effective > jsMaxSafeInteger {
		return control.AllocationScopeLoad{}, false
	}
	out := control.AllocationScopeLoad{}
	if load.Concurrency != nil {
		if *load.Concurrency < 0 || *load.Concurrency > jsMaxSafeInteger {
			return control.AllocationScopeLoad{}, false
		}
		value := strconv.FormatInt(*load.Concurrency, 10)
		out.Concurrency = &value
	}
	value := strconv.FormatInt(load.Effective, 10)
	out.Effective = &value
	return out, true
}

func allocationDecisionWires(decisions []capacity.SelectDecision) []control.AllocationDecisionWire {
	out := make([]control.AllocationDecisionWire, 0, len(decisions))
	for _, decision := range decisions {
		out = append(out, control.AllocationDecisionWire{
			NodeKey:    decision.NodeKey,
			MemberKey:  decision.MemberKey,
			Comparison: decision.Comparison,
		})
	}
	return out
}

// allocationPathWire converts one already-confirmed durable path. It carries
// only the stored facts and formats the positive versions as decimal strings;
// a nil or structurally invalid path stays nil (legacy attempts have no
// allocation path) instead of becoming an invalid wire value.
func allocationPathWire(path *store.AllocationPath) *control.AllocationPathWire {
	if !validAllocationWirePath(path) {
		return nil
	}
	out := &control.AllocationPathWire{
		Source: append([]routepolicy.Step{}, path.Source...),
		Nodes:  make([]control.AllocationStepWire, 0, len(path.Nodes)),
	}
	for _, node := range path.Nodes {
		out.Nodes = append(out.Nodes, control.AllocationStepWire{
			NodeKey:         node.NodeKey,
			GroupID:         node.GroupID,
			Member:          control.AllocationMemberWire{Kind: node.Member.Kind, ID: node.Member.ID},
			RuleEpoch:       strconv.FormatInt(node.RuleEpoch, 10),
			BindingRevision: strconv.FormatInt(node.BindingRevision, 10),
		})
	}
	return out
}

func validAllocationWirePath(path *store.AllocationPath) bool {
	if path == nil || len(path.Source) < 1 || len(path.Source) > 1+2*routepolicy.MaxDepth ||
		len(path.Nodes) < 1 || len(path.Nodes) > routepolicy.MaxDepth {
		return false
	}
	for _, step := range path.Source {
		switch step.Kind {
		case routepolicy.StepRoute, routepolicy.StepGroup, routepolicy.StepMember, routepolicy.StepRule, routepolicy.StepElse:
		default:
			return false
		}
		if step.Index < 0 || step.Index > 31 || len(step.ID) > 64 {
			return false
		}
	}
	seen := make(map[string]bool, len(path.Nodes))
	for _, node := range path.Nodes {
		if len(node.NodeKey) < 1 || len(node.NodeKey) > 512 || !allocationPrintable(node.NodeKey) ||
			len(node.GroupID) < 1 || len(node.GroupID) > 64 || seen[node.GroupID] ||
			(node.Member.Kind != "provider" && node.Member.Kind != "group") ||
			len(node.Member.ID) < 1 || len(node.Member.ID) > 64 ||
			node.RuleEpoch < 1 || node.BindingRevision < 1 {
			return false
		}
		seen[node.GroupID] = true
	}
	return true
}

func allocationPrintable(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

// allocationObservationFromRecord is the pure C5 mapping. It never mutates or
// widens the source record: the top-level confirmed path and each attempt's
// actual path keep their separate meanings, and an absent wait bucket is not
// replaced with a zero. Revision is the record's request-local sequence;
// generation is the owning selection/request generation that ordered it.
func allocationObservationFromRecord(record *store.AllocationRecord, generation int64) *control.AllocationObservation {
	return projectAllocationObservation(record, generation, maxAllocationObservationBytes)
}

func projectAllocationObservation(record *store.AllocationRecord, generation int64, limit int) *control.AllocationObservation {
	if !validAllocationObservationRecord(record) || generation < 1 {
		return nil
	}
	out := &control.AllocationObservation{
		State:      record.State,
		Scope:      record.Scope,
		Reason:     record.Reason,
		Path:       allocationPathWire(record.Path),
		Attempts:   make([]control.AllocationAttemptWire, 0, len(record.Attempts)),
		Waits:      make([]control.AllocationWaitWire, 0, len(record.Waits)),
		Revision:   strconv.FormatInt(record.Sequence, 10),
		Generation: strconv.FormatInt(generation, 10),
	}
	for _, attempt := range record.Attempts {
		out.Attempts = append(out.Attempts, control.AllocationAttemptWire{
			Number: attempt.Number,
			Scope:  attempt.Scope,
			Path:   allocationPathWire(attempt.Path),
		})
	}
	for _, wait := range record.Waits {
		elapsed := strconv.FormatInt(wait.ElapsedMS, 10)
		out.Waits = append(out.Waits, control.AllocationWaitWire{Attempt: wait.Attempt, Kind: wait.Kind, ElapsedMS: &elapsed})
	}
	if raw, err := json.Marshal(out); err != nil || len(raw) > limit {
		return nil
	}
	return out
}

func validAllocationObservationRecord(record *store.AllocationRecord) bool {
	if record == nil || record.Version != 1 || record.Sequence < 1 {
		return false
	}
	switch record.Scope {
	case "legacy", "allocation":
	default:
		return false
	}
	switch record.State {
	case "unassigned", "bound", "waiting_capacity", "waiting_429", "finalize_pending", "invalidated":
	default:
		return false
	}
	switch record.Reason {
	case "initial", "http_failover", "target_removed", "model_incompatible", "member_removed", "rules_changed", "record_reclaimed":
	default:
		return false
	}
	if record.Path != nil && !validAllocationWirePath(record.Path) {
		return false
	}
	if record.Scope == "legacy" && record.Path != nil || len(record.Attempts) > routepolicy.MaxRecordedAttempts {
		return false
	}
	numbers := make(map[int64]bool, len(record.Attempts))
	for _, attempt := range record.Attempts {
		if attempt.Number < 1 || attempt.Number > routepolicy.MaxRecordedAttempts || numbers[attempt.Number] {
			return false
		}
		numbers[attempt.Number] = true
		switch attempt.Scope {
		case "legacy":
			if attempt.Path != nil {
				return false
			}
		case "allocation":
			if !validAllocationWirePath(attempt.Path) {
				return false
			}
		default:
			return false
		}
	}
	if len(record.Waits) > 2*routepolicy.MaxRecordedAttempts {
		return false
	}
	seenWaits := make(map[string]bool, len(record.Waits))
	for _, wait := range record.Waits {
		if wait.Attempt < 1 || wait.Attempt > routepolicy.MaxRecordedAttempts || (wait.Kind != "capacity" && wait.Kind != "upstream_429") || wait.ElapsedMS < 0 {
			return false
		}
		key := wait.Kind + "\x00" + strconv.FormatInt(wait.Attempt, 10)
		if seenWaits[key] {
			return false
		}
		seenWaits[key] = true
	}
	return true
}

// newestAllocationRecord overlays one request's live facts on its durable
// record. Equal sequences prefer live so a metadata-only finalize_pending
// barrier remains visible; a lower live sequence can never roll back a newer
// committed record.
func newestAllocationRecord(durable, live *store.AllocationRecord) *store.AllocationRecord {
	switch {
	case live == nil:
		return durable
	case durable == nil:
		return live
	case live.Sequence >= durable.Sequence:
		return live
	default:
		return durable
	}
}

// routingRequestWithAllocation keeps the existing request projection byte
// shape when no durable/live allocation evidence exists for this request.
func routingRequestWithAllocation(r store.TurnRequestRecord, allocation *store.AllocationRecord) control.RoutingRequest {
	out := routingRequest(r)
	out.Allocation = allocationObservationFromRecord(allocation, r.SelectionGeneration)
	return out
}

func cloneAllocationPathWire(path *control.AllocationPathWire) *control.AllocationPathWire {
	if path == nil {
		return nil
	}
	out := *path
	out.Source = append([]routepolicy.Step{}, path.Source...)
	out.Nodes = append([]control.AllocationStepWire{}, path.Nodes...)
	return &out
}

func allocationInstant(at time.Time) string {
	return at.UTC().Format(time.RFC3339Nano)
}

// allocationWaitingProjection collects the read-only pre-admission capacity
// waits from the one bounded live observation owner. It never expands a tree,
// reads a credential or writes facts: an item exists only while the request is
// still the frozen pre-owner, is waiting on capacity with no confirmed path and
// no attempt, and has no durable allocation row yet. A durable row means the
// request was handed off, so it is omitted here and projected through the
// normal session/request path instead. Invalid metadata omits the whole
// collection rather than publishing a partial or fabricated list.
func allocationWaitingProjection(observations []session.RuntimeObservation, durable map[string]*store.AllocationRecord, graph *configured.Graph) *control.AllocationWaiting {
	if graph == nil {
		return nil
	}
	// The collection is part of the allocation feature: a configuration that
	// cannot reach an allocation node has no waits to observe.
	if len(graph.AllocationRules()) == 0 {
		return nil
	}
	items := []control.WaitingAllocation{}
	for _, observation := range observations {
		if !observation.AllocationPreAdmission || observation.Allocation == nil || observation.AllocationRequestID == "" {
			continue
		}
		if durable != nil && durable[observation.AllocationRequestID] != nil {
			// The same request already has a durable record; the real row owns
			// its projection and must not also appear as a waiting item.
			continue
		}
		record := observation.Allocation
		if !validAllocationObservationRecord(record) || record.Scope != "allocation" {
			return nil
		}
		ep, ok := graph.Endpoint(observation.EndpointID)
		if !ok || observation.AllocationModel == "" || ep.Model != observation.AllocationModel ||
			observation.AllocationGeneration < 1 || observation.AllocationReceivedAt.IsZero() {
			return nil
		}
		if record.State != "waiting_capacity" {
			// EndWait restores a valid non-waiting state before the owner commits.
			continue
		}
		if record.Path != nil || len(record.Attempts) != 0 {
			return nil
		}
		allocation := allocationObservationFromRecord(record, observation.AllocationGeneration)
		if allocation == nil {
			return nil
		}
		items = append(items, control.WaitingAllocation{
			RequestID: observation.AllocationRequestID, SessionHash: observation.SessionHMAC,
			Endpoint: observation.EndpointID, Model: observation.AllocationModel,
			ReceivedAt: allocationInstant(observation.AllocationReceivedAt), Allocation: *allocation,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		at, _ := time.Parse(time.RFC3339Nano, items[i].ReceivedAt)
		bt, _ := time.Parse(time.RFC3339Nano, items[j].ReceivedAt)
		if !at.Equal(bt) {
			return at.After(bt)
		}
		return items[i].RequestID < items[j].RequestID
	})
	if len(items) > allocationWaitingMaxItems {
		items = items[:allocationWaitingMaxItems]
		return &control.AllocationWaiting{Items: items, Truncated: true}
	}
	return &control.AllocationWaiting{Items: items, Truncated: false}
}
