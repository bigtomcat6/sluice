package app

import (
	"context"
	"errors"
	"fmt"
	"sluice/internal/configured"
	"slices"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/health"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/targetgroup"
)

func routingPreviewError(path, reason string) error {
	return &control.ConfigError{Status: 422, Code: "config_invalid", Message: "routing preview is invalid", Path: path, Reason: reason}
}
func routingPolicyError(err error) error {
	var field *routepolicy.ValidationError
	if errors.As(err, &field) {
		return routingPreviewError(field.Path, field.Reason)
	}
	return routingPreviewError("draft", "invalid route policy")
}

// A captured immutable view supplies all saved declarations. The optional
// tracker is only observed: no identity resolution, synchronization or lease.
func routingPreviewForControl(runtime *session.Runtime, trackers ...*health.Tracker) func(context.Context, control.RoutingPreviewRequest) (control.RoutingPreviewResult, error) {
	return func(ctx context.Context, in control.RoutingPreviewRequest) (control.RoutingPreviewResult, error) {
		var out control.RoutingPreviewResult
		if err := ctx.Err(); err != nil {
			return out, err
		}
		at, err := targetgroup.ParseInstant(in.At)
		if err != nil {
			return out, routingPreviewError("at", "must be an RFC3339 instant with an offset")
		}
		runtime.DecisionRW.RLock()
		view := runtime.Load()
		runtime.DecisionRW.RUnlock()
		if view == nil {
			return out, &control.ConfigError{Status: 503, Code: "config_mutation_unavailable", Message: "configuration is unavailable"}
		}
		graph := view.Graph()
		policy := graph.RoutePolicy().Policy()
		if in.Draft.Schedules != nil {
			policy.Schedules = *in.Draft.Schedules
		}
		if in.Draft.Groups != nil {
			policy.Groups = credentials.MergeRouterGroupModes(policy.Groups, *in.Draft.Groups)
		}
		for i, g := range policy.Groups {
			if !credentials.ValidAccountID(g.ID) {
				return out, routingPreviewError(fmt.Sprintf("groups[%d].id", i), "invalid identifier")
			}
			seen := map[string]bool{}
			for j, rule := range g.Rules {
				if !credentials.ValidAccountID(rule.ID) || seen[rule.ID] {
					return out, routingPreviewError(fmt.Sprintf("groups[%d].rules[%d].id", i, j), "invalid or duplicate identifier")
				}
				seen[rule.ID] = true
			}
		}
		models := routepolicy.ProviderModels{}
		for _, p := range graph.Providers() {
			models[p.ID] = map[string]bool{}
			for id := range p.Models {
				models[p.ID][id] = true
			}
		}
		compiled, err := routepolicy.Compile(policy, models, routepolicy.ModeSave)
		if err != nil {
			return out, routingPolicyError(err)
		}
		links := []credentials.RouterLink{}
		index := map[string]int{}
		for _, ep := range graph.Endpoints() {
			index[ep.ID] = len(links)
			links = append(links, credentials.RouterLink{ID: ep.ID, Model: ep.Model, Models: ep.Models, Route: ep.Route, Attempts: ep.Attempts, SpecMode: ep.SpecMode, Body: ep.Body})
		}
		seen := map[string]bool{}
		for i, draft := range in.Draft.Links {
			path := fmt.Sprintf("links[%d]", i)
			if !credentials.ValidLinkID(draft.ID) || seen[draft.ID] {
				return out, routingPreviewError(path+".id", "invalid or duplicate identifier")
			}
			seen[draft.ID] = true
			idx, exists := index[draft.ID]
			if !exists {
				if draft.Route == nil {
					return out, routingPreviewError(path+".route", "required for a new route")
				}
				idx = len(links)
				index[draft.ID] = idx
				links = append(links, credentials.RouterLink{ID: draft.ID, Attempts: routepolicy.DefaultAttempts})
			}
			link := &links[idx]
			if draft.Model != "" {
				link.Model = draft.Model
			}
			if draft.Models != nil {
				link.Models = draft.Models
			}
			if draft.Route != nil {
				link.Route = draft.Route
			}
			if draft.Attempts != 0 {
				link.Attempts = draft.Attempts
			}
			if draft.Body != nil {
				link.Body = draft.Body
			}
			if draft.SpecMode != "" {
				link.SpecMode = draft.SpecMode
			} else if !exists {
				for _, item := range compiled.ReachableInstances(link.Route) {
					if item.Model != "" {
						link.SpecMode = routepolicy.SpecModeMin
						break
					}
				}
			}
		}
		for i, link := range links {
			path := fmt.Sprintf("links[%d].route", i)
			if !credentials.ValidAccountID(link.Model) {
				return out, routingPreviewError(fmt.Sprintf("links[%d].model", i), "invalid model")
			}
			if err := compiled.ValidateRouteStructureMode(path, link.Route, link.Attempts, link.SpecMode); err != nil {
				return out, routingPolicyError(err)
			}
			if link.SpecMode.Instance() {
				if err := graph.ValidateInstanceScope(compiled, link.Route, link.Body); err != nil {
					return out, routingPreviewError(path, "strict instance routing supports text conversation and tools only")
				}
			}
			providers, _ := compiled.Reachable(link.Route)
			for _, id := range providers {
				if _, exists := models[id]; !exists {
					return out, routingPreviewError(path, "unknown provider")
				}
			}
		}
		// Validate group depth even for groups that no saved route references.
		for _, g := range policy.Groups {
			if err := compiled.ValidateRouteStructureMode("groups", []routepolicy.Card{{Group: g.ID}}, 1, g.SpecMode); err != nil {
				return out, routingPolicyError(err)
			}
			if g.SpecMode.Instance() {
				if err := graph.ValidateInstanceScope(compiled, []routepolicy.Card{{Group: g.ID}}, nil); err != nil {
					return out, routingPreviewError("groups", "strict instance routing supports text conversation and tools only")
				}
			}
		}
		if in.Subject.Schedule != nil {
			id := *in.Subject.Schedule
			if !slices.ContainsFunc(policy.Schedules, func(s routepolicy.Schedule) bool { return s.ID == id }) {
				return out, routingPreviewError("subject.schedule", "unknown schedule")
			}
			active, err := compiled.ScheduleActive(id, at)
			if err != nil {
				return out, routingPreviewError("subject.schedule", "schedule unavailable")
			}
			trace, err := compiled.ScheduleTrace(id, at)
			if err != nil {
				return out, routingPreviewError("subject.schedule", "schedule unavailable")
			}
			out.Schedule = &control.SchedulePreview{Active: active, Trace: trace, NextChange: control.RoutingNextChange(compiled.ScheduleNextChange(id, at))}
			return out, nil
		}
		if in.Subject.Group != nil {
			id := *in.Subject.Group
			cards := []routepolicy.Card{{Group: id}}
			var tracker *health.Tracker
			if len(trackers) != 0 {
				tracker = trackers[0]
			}
			if shape := allocationCardsShapeFor(policy, compiled, cards, at); shape.hasAllocation {
				preview := allocationPreviewForCards(graph, compiled, shape, cards, "", "", at, runtime.Capacity(), tracker)
				var next *routepolicy.PlanChange
				if preview.Tree != nil {
					next = compiled.NextPlanChange(cards, at)
				}
				mode := routepolicy.SpecModeLegacy
				for _, g := range policy.Groups {
					if g.ID == id {
						mode = g.SpecMode
						break
					}
				}
				out.Group = &control.GroupPreview{SpecMode: mode, Order: []routepolicy.PlanItem{}, NextChange: previewPlanChange(next), Allocation: &preview}
				return out, nil
			}
			plan, err := compiled.ExpandGroup(id, at)
			if err != nil {
				return out, routingPreviewError("subject.group", "unknown group")
			}
			mode := routepolicy.SpecModeLegacy
			for _, g := range policy.Groups {
				if g.ID == id {
					mode = g.SpecMode
					break
				}
			}
			if mode.Instance() {
				plan = previewInstancePlan(graph, plan)
			}
			out.Group = &control.GroupPreview{SpecMode: mode, Order: previewPlanItems(plan), NextChange: previewPlanChange(compiled.NextPlanChange([]routepolicy.Card{{Group: id}}, at))}
			return out, nil
		}
		if in.Subject.Route == nil {
			return out, routingPreviewError("subject", "route is required")
		}
		idx, exists := index[*in.Subject.Route]
		if !exists {
			return out, routingPreviewError("subject.route", "unknown route")
		}
		link := links[idx]
		if link.SpecMode.Instance() && in.Subject.Pin != nil {
			return out, routingPreviewError("subject.pin", "instance routes do not support pins; adjust member order")
		}
		var tracker *health.Tracker
		if len(trackers) != 0 {
			tracker = trackers[0]
		}
		shape := allocationCardsShapeFor(policy, compiled, link.Route, at)
		var r *control.RoutePreview
		pinProvider := ""
		if in.Subject.Pin != nil {
			pinProvider = *in.Subject.Pin
		}
		if shape.hasAllocation {
			// The tree owns this branch. Do not expand the planar order or the
			// next planar order: a flat list would imply a guaranteed send
			// sequence that allocation does not promise.
			preview := allocationPreviewForCards(graph, compiled, shape, link.Route, link.Model, pinProvider, at, runtime.Capacity(), tracker)
			var next *routepolicy.PlanChange
			if preview.Tree != nil {
				next = compiled.NextPlanChange(link.Route, at)
			}
			r = &control.RoutePreview{Order: []routepolicy.PlanItem{}, Cut: link.Attempts, Incompatible: []string{}, Reasons: previewReasons(compiled, policy, link.Route, at), NextChange: previewPlanChange(next), NextOrder: []routepolicy.PlanItem{}, CoolingNow: []control.CoolingWire{}, Allocation: &preview}
		} else {
			plan := compiled.Expand(link.Route, at)
			next := compiled.NextPlanChange(link.Route, at)
			if link.SpecMode.Instance() {
				plan = previewInstancePlan(graph, plan)
				if next != nil {
					next.Next = previewInstancePlan(graph, next.Next)
				}
			}
			r = &control.RoutePreview{Order: previewPlanItems(plan), Cut: link.Attempts, Incompatible: []string{}, Reasons: previewReasons(compiled, policy, link.Route, at), NextChange: previewPlanChange(next), NextOrder: []routepolicy.PlanItem{}, CoolingNow: []control.CoolingWire{}}
			if next != nil && next.Change.State == targetgroup.NextChangeKnown {
				r.NextOrder = previewPlanItems(next.Next)
			}
		}
		r.SpecMode = link.SpecMode
		providers, _ := compiled.Reachable(link.Route)
		for _, id := range providers {
			if !link.SpecMode.Instance() && !models[id][link.Model] {
				r.Incompatible = append(r.Incompatible, id)
			}
		}
		if in.Subject.Pin != nil {
			id := *in.Subject.Pin
			if _, exists := models[id]; !exists {
				return out, routingPreviewError("subject.pin", "unknown provider")
			}
			if !models[id][link.Model] && !slices.Contains(r.Incompatible, id) {
				r.Incompatible = append(r.Incompatible, id)
			}
			if !shape.hasAllocation {
				items := []routepolicy.PlanItem{{Provider: id, Source: []routepolicy.Step{}}}
				for _, item := range r.Order {
					if item.Provider != id {
						items = append(items, item)
					}
				}
				r.Order = items
			}
			if r.NextChange != nil && r.NextChange.State == targetgroup.NextChangeKnown {
				r.PinExpiresAt = r.NextChange.At
			}
			if shape.hasAllocation && r.Allocation != nil {
				// The preview pin is transient route metadata, not a frozen tree
				// node or a durable node binding. The selector above already
				// evaluated it as a direct candidate; keep the same expiry the
				// legacy planar branch reports.
				pin := &control.RoutingPin{Provider: id, PinnedAt: allocationInstant(at)}
				if r.PinExpiresAt != nil {
					expires := *r.PinExpiresAt
					pin.ExpiresAt = &expires
				}
				r.Allocation.Pin = pin
			}
		}
		if len(trackers) != 0 && trackers[0] != nil {
			for _, item := range r.Order {
				p, exists := graph.Provider(item.Provider)
				if !exists {
					continue
				}
				model := link.Model
				if item.Model != "" {
					model = item.Model
				}
				if retry := trackers[0].CoolingReadOnly(providerHealthConfig(p), p.ID, model); retry != nil {
					s := retry.UTC().Format(time.RFC3339Nano)
					r.CoolingNow = append(r.CoolingNow, control.CoolingWire{Provider: p.ID, RetryAt: &s})
				}
			}
		}
		out.Route = r
		return out, nil
	}
}

func previewPlanItems(plan routepolicy.Plan) []routepolicy.PlanItem {
	return append([]routepolicy.PlanItem{}, plan.Items...)
}

func previewInstancePlan(graph *configured.Graph, plan routepolicy.Plan) routepolicy.Plan {
	out := routepolicy.Plan{Errors: plan.Errors}
	seen := map[configured.Upstream]bool{}
	for _, item := range plan.Items {
		p, ok := graph.Provider(item.Provider)
		if !ok {
			continue
		}
		m, ok := p.Models[item.Model]
		if !ok {
			continue
		}
		key := configured.Upstream{Provider: item.Provider, Model: m.WireModel}
		if seen[key] {
			continue
		}
		seen[key] = true
		out.Items = append(out.Items, item)
	}
	return out
}
func previewPlanChange(next *routepolicy.PlanChange) *control.NextChangeWire {
	if next == nil {
		return nil
	}
	return control.RoutingNextChange(next.Change)
}
func previewReasons(compiled *routepolicy.Compiled, policy routepolicy.Policy, items []routepolicy.Card, at time.Time) []control.PreviewReason {
	out := []control.PreviewReason{}
	seen := map[string]bool{}
	indices := map[string]int{}
	for i, g := range policy.Groups {
		indices[g.ID] = i
	}
	// Explanations follow evaluated groups, not surviving PlanItem sources:
	// provider deduplication can otherwise erase an evaluated else branch.
	var visit func(routepolicy.Card)
	visit = func(card routepolicy.Card) {
		if card.Provider != "" || seen[card.Group] {
			return
		}
		seen[card.Group] = true
		i, exists := indices[card.Group]
		if !exists {
			return
		}
		g := policy.Groups[i]
		if g.Kind == routepolicy.KindFailover || g.Kind == routepolicy.KindAllocation {
			for _, member := range g.Members {
				visit(member)
			}
			return
		}
		for j, rule := range g.Rules {
			active, err := compiled.ScheduleActive(rule.If, at)
			if err != nil {
				out = append(out, control.PreviewReason{Code: "schedule_unavailable", Path: fmt.Sprintf("groups[%d].rules[%d].if", i, j)})
				continue
			}
			if active {
				visit(rule.Then)
				return
			}
		}
		out = append(out, control.PreviewReason{Code: "else_branch", Path: fmt.Sprintf("groups[%d].else", i)})
		if g.Else != nil {
			visit(*g.Else)
		}
	}
	for _, card := range items {
		visit(card)
	}
	return out
}
