package session

import (
	"sluice/internal/configured"
	"sluice/internal/routepolicy"
)

// InstanceAllocationGroup is one frozen instance allocation group with the
// exact eligible targets it still exposes in this request's declaration order.
// The dispatcher selects one leaf through the shared capacity engine; the
// remaining leaves keep their ordinary fallback order.
type InstanceAllocationGroup struct {
	Key     string
	Mode    string
	Targets []configured.Upstream
}

func instanceOrderItemsByUpstream(order []configured.InstanceOrderItem) map[configured.Upstream]configured.InstanceOrderItem {
	out := make(map[configured.Upstream]configured.InstanceOrderItem, len(order))
	for _, item := range order {
		if _, exists := out[item.Upstream]; !exists {
			out[item.Upstream] = item
		}
	}
	return out
}

func instanceAllocationGroupID(item configured.InstanceOrderItem, groups map[string]routepolicy.Group) string {
	for _, step := range item.Item.Source {
		if step.Kind != routepolicy.StepGroup {
			continue
		}
		group, ok := groups[step.ID]
		if ok && group.Kind == routepolicy.KindAllocation && group.SpecMode.Instance() {
			return group.ID
		}
	}
	return ""
}

// instanceAllocationGroups keeps only the frozen instance allocation groups
// that still own an eligible target after admission filtering. The result is
// ordered by first target occurrence and never reorders the targets themselves.
func instanceAllocationGroups(graph *configured.Graph, order []configured.InstanceOrderItem, targets []configured.Upstream) []InstanceAllocationGroup {
	if graph == nil || graph.RoutePolicy() == nil || len(targets) == 0 {
		return nil
	}
	policy := graph.RoutePolicy().Policy()
	groups := make(map[string]routepolicy.Group, len(policy.Groups))
	for _, group := range policy.Groups {
		groups[group.ID] = group
	}
	items := instanceOrderItemsByUpstream(order)
	index := map[string]int{}
	var out []InstanceAllocationGroup
	for _, target := range targets {
		item, ok := items[target]
		if !ok {
			continue
		}
		id := instanceAllocationGroupID(item, groups)
		if id == "" {
			continue
		}
		i, exists := index[id]
		if !exists {
			i = len(out)
			index[id] = i
			out = append(out, InstanceAllocationGroup{Key: groups[id].ID, Mode: groups[id].Mode})
		}
		out[i].Targets = append(out[i].Targets, target)
	}
	return out
}

// InstanceAllocationGroups returns the frozen instance allocation groups for
// this request. A fixed target or an ordinary route has no such group and
// therefore no capacity pre-selection.
func (sel *RequestSelection) InstanceAllocationGroups() []InstanceAllocationGroup {
	if sel == nil || sel.failover == nil || len(sel.failover.instanceAllocation) == 0 {
		return nil
	}
	out := make([]InstanceAllocationGroup, len(sel.failover.instanceAllocation))
	for i, group := range sel.failover.instanceAllocation {
		out[i] = InstanceAllocationGroup{Key: group.Key, Mode: group.Mode, Targets: append([]configured.Upstream(nil), group.Targets...)}
	}
	return out
}
