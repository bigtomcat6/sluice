package app

import (
	"context"
	"errors"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/health"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
)

func instanceAllocationNode(group session.InstanceAllocationGroup) capacity.SelectNode {
	return capacity.SelectNode{Key: group.Key, Kind: routepolicy.ExecutionAllocationMode(group.Mode)}
}

func appendInstanceCapacityLeaf(node *capacity.SelectNode, want capacity.Want) {
	node.Children = append(node.Children, capacity.SelectNode{Key: want.Provider + "/" + want.Model, Kind: "leaf", Want: &want})
}

// tryInstanceAllocationGroup only sees the segment the ordinary scan has
// reached. On a miss, process the same-instant skips without granting flat
// per-target tickets that could defeat balancing as slots free up.
func (d *Dispatcher) tryInstanceAllocationGroup(ctx context.Context, sel *session.RequestSelection, group session.InstanceAllocationGroup, targets []configured.Upstream, resolved map[configured.Upstream]capacity.Want, blocked map[configured.Upstream]error) (configured.Upstream, *capacity.Ticket, error) {
	node := instanceAllocationNode(group)
	for _, target := range targets {
		prepared, err := d.router.PrepareCapacityTarget(ctx, sel.Route.EndpointID, capacity.Want{Provider: target.Provider, Model: target.Model, Tokens: sel.EstimatedTokens()})
		if ctx.Err() != nil {
			return configured.Upstream{}, nil, ctx.Err()
		}
		if err == nil && d.health != nil {
			id, ok := d.allocationHealthIdentity(prepared.Route, prepared.Key)
			if !ok {
				err = &Error{Code: "config_changed", Status: 503}
			} else {
				gate := d.health.GateReadOnly(id, prepared.Order)
				switch gate.State {
				case health.GateAllowed:
				case health.GateCooling, health.GateBusy:
					err = &coolingCandidate{until: gate.RetryAt}
				case health.GateCapacity:
					err = errHealthCapacity
				default:
					err = &Error{Code: "config_changed", Status: 503}
				}
			}
		}
		if err == nil {
			if cooling := d.quotaFreezeCandidateGate(prepared.Route, prepared.Key); cooling != nil {
				err = cooling
			}
		}
		if err != nil {
			blocked[target] = err
			continue
		}
		resolved[target] = prepared.Want
		appendInstanceCapacityLeaf(&node, prepared.Want)
	}
	if len(node.Children) == 0 {
		return configured.Upstream{}, nil, nil
	}
	pick, ticket, entries, err := d.runtime.Capacity().SelectAcquireWithFullEntries(sel.CapacityHolder(), node)
	if err == nil {
		return configured.Upstream{Provider: pick.Want.Provider, Model: pick.Want.Model}, ticket, nil
	}
	var full *capacity.Full
	if !errors.As(err, &full) {
		return configured.Upstream{}, nil, err
	}
	for _, entry := range entries {
		blocked[configured.Upstream{Provider: entry.Want.Provider, Model: entry.Want.Model}] = entry.Full
	}
	return configured.Upstream{}, nil, nil
}

// instanceCapacityWaitTree preserves the scan's interleaving of direct targets
// and group segments. A group that already sent keeps normal fallback order.
func instanceCapacityWaitTree(targets []configured.Upstream, resolved map[configured.Upstream]capacity.Want, groups map[configured.Upstream]session.InstanceAllocationGroup, selected map[string]bool) capacity.SelectNode {
	root := capacity.SelectNode{Key: "instance-allocation", Kind: "sequential"}
	var groupNode *capacity.SelectNode
	for _, target := range targets {
		group := groups[target]
		want := resolved[target]
		if group.Key == "" || selected[group.Key] {
			appendInstanceCapacityLeaf(&root, want)
			groupNode = nil
			continue
		}
		if groupNode == nil || groupNode.Key != group.Key {
			root.Children = append(root.Children, instanceAllocationNode(group))
			groupNode = &root.Children[len(root.Children)-1]
		}
		appendInstanceCapacityLeaf(groupNode, want)
	}
	return root
}
