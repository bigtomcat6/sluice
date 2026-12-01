package session

import (
	"encoding/json"
	"time"

	"sluice/internal/configured"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/targetgroup"
)

// Capture only authority already selected for this admission. The supplied
// binding is the previous durable binding, not the replacement written below.
// The decision source follows the plan item that selected the primary: a pin,
// a plain plan item or a failover-group item stays manual; a rules-group branch
// or its else records target_group, the nearest rule and its schedule trace.
func (r *Router) captureDecision(admission admissionSelection, ep configured.EndpointSpec, route configured.Route, current store.EndpointSelection, binding store.TurnBinding, missing bool, plan routepolicy.Plan, at time.Time) *store.DecisionTrace {
	if ep.SpecMode.Instance() {
		current.ProviderID = route.ProviderID
	}
	d := &store.DecisionTrace{Version: 1, State: "complete", Source: "manual", AdmittedProvider: route.ProviderID, SelectedProvider: current.ProviderID, ConfigRevision: admission.view.Revision(), SelectedGeneration: current.Generation, Conditions: []store.DecisionCondition{}}
	if pin, pinned := loadCellPin(admission.cell); ep.SpecMode.Instance() || !pinned || pin.Provider != current.ProviderID {
		for _, item := range plan.Items {
			if item.Provider != current.ProviderID {
				continue
			}
			if ep.SpecMode.Instance() && item.Model != route.ModelID {
				continue
			}
			group, rule, ok := item.DecidingRule()
			if !ok {
				break
			}
			d.Source = "target_group"
			d.GroupID = &group
			d.RuleID = rule
			d.DesiredProvider = &item.Provider
			state := "ready"
			d.GroupState = &state
			stamp := at.UnixMilli()
			if stamp >= 0 {
				d.EvaluatedAtMS = &stamp
			}
			if rule != nil {
				if compiled := admission.view.Graph().RoutePolicy(); compiled != nil {
					if policyGroup := findPolicyGroup(compiled, group); policyGroup != nil {
						for _, candidate := range policyGroup.Rules {
							if candidate.ID != *rule {
								continue
							}
							if trace, err := compiled.ScheduleTrace(candidate.If, at); err == nil {
								appendDecisionConditions(d, trace)
							}
							break
						}
					}
				}
			}
			break
		}
	}
	if !missing {
		d.BindingProvider = &binding.ProviderID
		d.BindingModel = &binding.ModelID
		d.BindingLastActivityMS = &binding.LastActivityAtMS
		if provider, ok := admission.view.Graph().Provider(binding.ProviderID); ok {
			ttl := int64(provider.CacheTTLSeconds)
			d.CacheTTLSeconds = &ttl
		}
	}

	for encoded, _ := json.Marshal(d.Conditions); len(encoded) > store.MaxDecisionTraceBytes; encoded, _ = json.Marshal(d.Conditions) {
		d.Conditions = d.Conditions[:len(d.Conditions)-1]
		d.State = "truncated"
	}
	return d
}

func findPolicyGroup(compiled *routepolicy.Compiled, id string) *routepolicy.Group {
	policy := compiled.Policy()
	for i := range policy.Groups {
		if policy.Groups[i].ID == id {
			return &policy.Groups[i]
		}
	}
	return nil
}

func appendDecisionConditions(d *store.DecisionTrace, c targetgroup.ConditionTrace) {
	if len(d.Conditions) >= 128 {
		d.State = "truncated"
		return
	}
	d.Conditions = append(d.Conditions, store.DecisionCondition{Path: c.Path, Kind: c.Kind, Matched: c.Matched})
	for _, child := range c.Children {
		appendDecisionConditions(d, child)
	}
}
