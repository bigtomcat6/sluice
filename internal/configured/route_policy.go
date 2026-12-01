package configured

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

// compileRoutePolicy compiles the version 5 route policy against the declared
// providers. Load semantics apply: a schedule that cannot compile is recorded
// as broken instead of failing the graph.
func compileRoutePolicy(policy routepolicy.Policy, providers []ProviderSpec) (*routepolicy.Compiled, error) {
	models := routepolicy.ProviderModels{}
	for _, p := range providers {
		set := make(map[string]bool, len(p.Models))
		for id := range p.Models {
			set[id] = true
		}
		models[p.ID] = set
	}
	compiled, err := routepolicy.Compile(policy, models, routepolicy.ModeLoad)
	if err != nil {
		var field *routepolicy.ValidationError
		if errors.As(err, &field) {
			return nil, graphFieldError(field.Path, field.Reason)
		}
		return nil, graphFieldError("schedules", "invalid route policy")
	}
	return compiled, nil
}

// RoutePolicy returns the compiled route policy of the graph.
func (g *Graph) RoutePolicy() *routepolicy.Compiled {
	return g.policy
}

// Plan expands one endpoint's route list at the given instant.
func (g *Graph) Plan(endpointID string, at time.Time) (routepolicy.Plan, error) {
	ep, ok := g.endpoints[endpointID]
	if !ok {
		return routepolicy.Plan{}, graphFieldError("endpoints."+graphFieldPath("", endpointID), "must reference a declared endpoint")
	}
	return g.policy.Expand(ep.Route, at), nil
}

// NextPlanChange predicts the next schedule-driven change of one endpoint's
// plan. A fixed order returns nil.
func (g *Graph) NextPlanChange(endpointID string, after time.Time) (*routepolicy.PlanChange, error) {
	ep, ok := g.endpoints[endpointID]
	if !ok {
		return nil, graphFieldError("endpoints."+graphFieldPath("", endpointID), "must reference a declared endpoint")
	}
	return g.policy.NextPlanChange(ep.Route, after), nil
}

// ExecutionTree freezes one endpoint's route structure at the instant. It is
// additive observation: Plan and NextPlanChange keep their legacy results.
func (g *Graph) ExecutionTree(endpointID string, at time.Time) (routepolicy.ExecutionTree, error) {
	ep, ok := g.endpoints[endpointID]
	if !ok {
		return routepolicy.ExecutionTree{}, graphFieldError("endpoints."+graphFieldPath("", endpointID), "must reference a declared endpoint")
	}
	return g.policy.Execution(ep.Route, at), nil
}

// AllocationRules lists every allocation group statically reachable from an
// endpoint route together with its structural fingerprint. Endpoints are
// ordered by ID and groups by first occurrence in the route, so a publication
// stage sees a deterministic set. A group reachable from two endpoints yields
// two identities: bindings and epochs are per endpoint and group.
func (g *Graph) AllocationRules() []routepolicy.RuleIdentity {
	if g.policy == nil {
		return nil
	}
	policy := g.policy.Policy()
	groups := make(map[string]*routepolicy.Group, len(policy.Groups))
	for i := range policy.Groups {
		groups[policy.Groups[i].ID] = &policy.Groups[i]
	}
	schedules := make(map[string]*routepolicy.Schedule, len(policy.Schedules))
	for i := range policy.Schedules {
		schedules[policy.Schedules[i].ID] = &policy.Schedules[i]
	}
	endpoints := make([]string, 0, len(g.endpoints))
	for id := range g.endpoints {
		endpoints = append(endpoints, id)
	}
	sort.Strings(endpoints)

	identities := make([]routepolicy.RuleIdentity, 0)
	for _, endpointID := range endpoints {
		ep := g.endpoints[endpointID]
		for _, groupID := range reachableAllocationGroups(ep.Route, groups) {
			identities = append(identities, routepolicy.RuleIdentity{
				EndpointID:  endpointID,
				GroupID:     groupID,
				Fingerprint: allocationFingerprint(groups[groupID], groups, schedules, g.providers, ep.Model),
			})
		}
	}
	return identities
}

func reachableAllocationGroups(items []routepolicy.Card, groups map[string]*routepolicy.Group) []string {
	w := &allocationRuleWalker{groups: groups, seen: make(map[string]struct{})}
	for _, card := range items {
		w.card(card)
	}
	return w.ids
}

// EndpointHasLegacyAllocation reports whether the endpoint's static route
// reaches an allocation group on the durable legacy scheduler plane. It scans
// every rule branch, including branches not selected now, and ignores instance
// allocation groups (explicit spec_mode), matching AllocationRules.
func (g *Graph) EndpointHasLegacyAllocation(endpointID string) bool {
	if g == nil || g.policy == nil {
		return false
	}
	ep, ok := g.endpoints[endpointID]
	if !ok {
		return false
	}
	policy := g.policy.Policy()
	groups := make(map[string]*routepolicy.Group, len(policy.Groups))
	for i := range policy.Groups {
		groups[policy.Groups[i].ID] = &policy.Groups[i]
	}
	return len(reachableAllocationGroups(ep.Route, groups)) != 0
}

type allocationRuleWalker struct {
	groups map[string]*routepolicy.Group
	seen   map[string]struct{}
	ids    []string
}

func (w *allocationRuleWalker) card(card routepolicy.Card) {
	if card.Provider != "" {
		return
	}
	w.group(card.Group)
}

func (w *allocationRuleWalker) group(id string) {
	if _, ok := w.seen[id]; ok {
		return
	}
	w.seen[id] = struct{}{}
	group, ok := w.groups[id]
	if !ok {
		return
	}
	switch group.Kind {
	case routepolicy.KindAllocation:
		if group.SpecMode.Instance() {
			// The min/max instance allocation is selected by the ordinary
			// instance admission path, not by the durable legacy allocation
			// journal/binding machinery.
			return
		}
		w.ids = append(w.ids, id)
		for _, member := range group.Members {
			w.card(member)
		}
	case routepolicy.KindFailover:
		for _, member := range group.Members {
			w.card(member)
		}
	case routepolicy.KindRules:
		for _, rule := range group.Rules {
			w.card(rule.Then)
		}
		if group.Else != nil {
			w.card(*group.Else)
		}
	}
}

// allocationFingerprint hashes the canonical structure below one allocation
// group: mode, member identity and order, nested groups, rule conditions and
// the model reachability of every provider leaf for the endpoint's public
// model. Display names, limits, cache TTLs, unrelated groups and evaluation
// times never enter the hash.
func allocationFingerprint(root *routepolicy.Group, groups map[string]*routepolicy.Group,
	schedules map[string]*routepolicy.Schedule, providers map[string]ProviderSpec, model string) string {
	var b fingerprintBuilder
	writeGroupFingerprint(&b, root, groups, schedules, providers, model)
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

type fingerprintBuilder struct {
	strings.Builder
}

// token writes one length-prefixed value, so concatenated IDs, modes and
// conditions cannot collide by moving a separator.
func (b *fingerprintBuilder) token(value string) {
	_, _ = fmt.Fprintf(&b.Builder, "%d:%s;", len(value), value)
}

func writeGroupFingerprint(b *fingerprintBuilder, group *routepolicy.Group,
	groups map[string]*routepolicy.Group, schedules map[string]*routepolicy.Schedule,
	providers map[string]ProviderSpec, model string) {
	b.token("group")
	b.token(group.Kind)
	b.token(group.ID)
	switch group.Kind {
	case routepolicy.KindFailover:
		for _, member := range group.Members {
			writeCardFingerprint(b, member, groups, schedules, providers, model)
		}
	case routepolicy.KindAllocation:
		b.token("mode")
		b.token(group.Mode)
		for _, member := range group.Members {
			writeCardFingerprint(b, member, groups, schedules, providers, model)
		}
	case routepolicy.KindRules:
		for _, rule := range group.Rules {
			b.token("rule")
			b.token(rule.ID)
			b.token(rule.If)
			if schedule, ok := schedules[rule.If]; ok {
				b.token(schedule.Timezone)
				writeConditionFingerprint(b, schedule.When)
			} else {
				b.token("missing-schedule")
			}
			writeCardFingerprint(b, rule.Then, groups, schedules, providers, model)
		}
		b.token("else")
		if group.Else != nil {
			writeCardFingerprint(b, *group.Else, groups, schedules, providers, model)
		} else {
			b.token("none")
		}
	}
}

func writeCardFingerprint(b *fingerprintBuilder, card routepolicy.Card,
	groups map[string]*routepolicy.Group, schedules map[string]*routepolicy.Schedule,
	providers map[string]ProviderSpec, model string) {
	if card.Provider != "" {
		b.token("provider")
		b.token(card.Provider)
		writeModelReachability(b, card.Provider, model, providers)
		return
	}
	b.token("group-ref")
	b.token(card.Group)
	if group, ok := groups[card.Group]; ok {
		writeGroupFingerprint(b, group, groups, schedules, providers, model)
		return
	}
	b.token("missing-group")
}

func writeModelReachability(b *fingerprintBuilder, provider, model string, providers map[string]ProviderSpec) {
	spec, declared := providers[provider]
	if model == "" {
		if !declared {
			b.token("undeclared")
			return
		}
		b.token("models")
		for _, name := range sortedKeys(spec.Models) {
			b.token(name)
		}
		return
	}
	if declared {
		if _, ok := spec.Models[model]; ok {
			b.token("supports")
			return
		}
	}
	b.token("does-not-support")
}

func writeConditionFingerprint(b *fingerprintBuilder, condition targetgroup.Condition) {
	switch {
	case condition.All != nil:
		b.token("all")
		for _, child := range condition.All {
			writeConditionFingerprint(b, child)
		}
	case condition.Any != nil:
		b.token("any")
		for _, child := range condition.Any {
			writeConditionFingerprint(b, child)
		}
	case condition.Weekday != nil:
		b.token("weekday")
		for _, day := range condition.Weekday {
			b.token(strconv.Itoa(day))
		}
	case condition.Time != nil:
		b.token("time")
		b.token(condition.Time.Start)
		b.token(condition.Time.End)
	case condition.Date != nil:
		b.token("date")
		b.token(condition.Date.Op)
		for _, value := range condition.Date.Values {
			b.token(value)
		}
	default:
		b.token("empty")
	}
}

// validateEndpointRoute checks the endpoint's route list structure. Provider
// existence and model compatibility are load-tolerant local checks: the save
// path has already rejected them strictly before a graph is compiled.
func (g *Graph) validateEndpointRoute(ep EndpointSpec, path string) error {
	if len(ep.Route) == 0 {
		return nil
	}
	if err := g.policy.ValidateRouteStructureMode(path+".route", ep.Route, ep.Attempts, ep.SpecMode); err != nil {
		var field *routepolicy.ValidationError
		if errors.As(err, &field) {
			return graphFieldError(field.Path, field.Reason)
		}
		return graphFieldError(path+".route", "invalid route list")
	}
	return nil
}
