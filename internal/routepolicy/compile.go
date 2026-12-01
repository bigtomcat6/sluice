package routepolicy

import (
	"errors"
	"fmt"

	"sluice/internal/targetgroup"
)

// ProviderModels maps a provider ID to the set of public model IDs it
// supports.
type ProviderModels map[string]map[string]bool

// Policy is the declarative route-policy part of a router document.
type Policy struct {
	Schedules []Schedule `json:"schedules,omitempty"`
	Groups    []Group    `json:"groups,omitempty"`
}

// Mode selects how Compile treats a schedule that fails to compile. ModeSave
// reports the failure; ModeLoad records the schedule as broken and continues,
// so an upgrade never fails because one time window cannot be evaluated.
type Mode int

const (
	ModeSave Mode = iota
	ModeLoad
)

type groupEdge struct {
	card Card
	path string
}

// Compiled is an immutable, deep-copied route policy. All fields are
// unexported so callers cannot mutate a published compilation.
type Compiled struct {
	schedules []Schedule
	groups    []Group
	providers ProviderModels
	mode      Mode

	compiled      map[string]*targetgroup.Compiled
	broken        map[string]struct{}
	groupIndex    map[string]int
	scheduleIndex map[string]int
}

// Compile validates the policy and returns an immutable compilation. Later
// mutation of the inputs cannot change the result.
func Compile(p Policy, providers ProviderModels, mode Mode) (*Compiled, error) {
	c := &Compiled{
		schedules:     deepCopySchedules(p.Schedules),
		groups:        deepCopyGroups(p.Groups),
		providers:     deepCopyProviderModels(providers),
		mode:          mode,
		compiled:      make(map[string]*targetgroup.Compiled, len(p.Schedules)),
		broken:        make(map[string]struct{}),
		groupIndex:    make(map[string]int, len(p.Groups)),
		scheduleIndex: make(map[string]int, len(p.Schedules)),
	}
	if err := c.compileSchedules(mode); err != nil {
		return nil, err
	}
	if err := c.validateGroups(); err != nil {
		return nil, err
	}
	return c, nil
}

// compileSchedules compiles every schedule as a single-rule target group so
// condition limits and evaluation semantics stay identical to target groups.
func (c *Compiled) compileSchedules(mode Mode) error {
	if len(c.schedules) > MaxSchedules {
		return validationError(fmt.Sprintf("schedules[%d]", MaxSchedules), "too many items")
	}
	for i := range c.schedules {
		s := &c.schedules[i]
		if _, duplicate := c.scheduleIndex[s.ID]; duplicate {
			return validationError(fmt.Sprintf("schedules[%d].id", i), "duplicate id")
		}
		c.scheduleIndex[s.ID] = i
		tgGroup := targetgroup.Group{
			ID:            s.ID,
			Name:          s.Name,
			Timezone:      s.Timezone,
			Members:       []string{"active", "inactive"},
			Rules:         []targetgroup.Rule{{ID: "active", When: s.When, Target: "active"}},
			DefaultTarget: "inactive",
		}
		compiled, err := targetgroup.Compile(tgGroup)
		if err != nil {
			if mode == ModeSave {
				var ve *targetgroup.ValidationError
				if errors.As(err, &ve) {
					return validationError(fmt.Sprintf("schedules[%d].%s", i, ve.Path), ve.Reason)
				}
				return validationError(fmt.Sprintf("schedules[%d]", i), "invalid schedule")
			}
			c.broken[s.ID] = struct{}{}
			continue
		}
		c.compiled[s.ID] = compiled
	}
	return nil
}

func (c *Compiled) validateGroups() error {
	if len(c.groups) > MaxGroups {
		return validationError(fmt.Sprintf("groups[%d]", MaxGroups), "too many items")
	}
	for i := range c.groups {
		if _, duplicate := c.groupIndex[c.groups[i].ID]; duplicate {
			return validationError(fmt.Sprintf("groups[%d].id", i), "duplicate id")
		}
		c.groupIndex[c.groups[i].ID] = i
		if m := c.groups[i].SpecMode; m != SpecModeLegacy && !m.Instance() {
			return validationError(fmt.Sprintf("groups[%d].spec_mode", i), "must be min or max")
		}
	}
	edges := make([][]groupEdge, len(c.groups))
	for i := range c.groups {
		switch c.groups[i].Kind {
		case KindFailover:
			memberEdges, err := c.validateMembers(&c.groups[i], i)
			if err != nil {
				return err
			}
			edges[i] = memberEdges
		case KindAllocation:
			if c.groups[i].Mode == "" {
				return validationError(fmt.Sprintf("groups[%d].mode", i), "required field")
			}
			if !ValidAllocationMode(c.groups[i].Mode) {
				return validationError(fmt.Sprintf("groups[%d].mode", i), "unknown mode")
			}
			// task 4: quota_first/pace/fastest/weighted are stored and validated
			// here but still execute through the sequential scheduler.
			memberEdges, err := c.validateMembers(&c.groups[i], i)
			if err != nil {
				return err
			}
			edges[i] = memberEdges
		case KindRules:
			ruleEdges, err := c.validateRuleGroup(&c.groups[i], i)
			if err != nil {
				return err
			}
			edges[i] = ruleEdges
		default:
			return validationError(fmt.Sprintf("groups[%d].kind", i), "unknown kind")
		}
	}
	if err := c.checkCycles(edges); err != nil {
		return err
	}
	for i, g := range c.groups {
		if err := c.validatePlane([]Card{{Group: g.ID}}, fmt.Sprintf("groups[%d]", i)); err != nil {
			return err
		}
	}
	return nil
}

func (c *Compiled) validateMembers(g *Group, i int) ([]groupEdge, error) {
	if len(g.Members) == 0 {
		return nil, validationError(fmt.Sprintf("groups[%d].members", i), "must not be empty")
	}
	if len(g.Members) > MaxMembers {
		return nil, validationError(fmt.Sprintf("groups[%d].members[%d]", i, MaxMembers), "too many items")
	}
	edges := make([]groupEdge, 0, len(g.Members))
	seen := make(map[string]struct{}, len(g.Members))
	weighted := g.Kind == KindAllocation && g.Mode == ModeWeighted
	for j, card := range g.Members {
		cardPath := fmt.Sprintf("groups[%d].members[%d]", i, j)
		if card.Weight != nil {
			if !weighted {
				return nil, validationError(cardPath+".weight", "not allowed unless the group mode is weighted")
			}
			if *card.Weight < 1 || *card.Weight > 100 {
				return nil, validationError(cardPath+".weight", "must be an integer from 1 through 100")
			}
		}
		key := cardKey(card)
		if _, duplicate := seen[key]; duplicate {
			return nil, validationError(cardPath, "duplicate card")
		}
		seen[key] = struct{}{}
		if g.Kind == KindAllocation && g.SpecMode.Instance() {
			// Instance allocation selects concrete (provider, model) leaves
			// directly. Its scheduler never delegates to a grouped member.
			if card.Provider == "" {
				return nil, validationError(cardPath, "not allowed for this kind")
			}
		}
		if err := c.validateCardMode(card, cardPath, g.SpecMode); err != nil {
			return nil, err
		}
		if err := c.cardRefExists(card, cardPath); err != nil {
			return nil, err
		}
		if card.Group != "" {
			edges = append(edges, groupEdge{card: card, path: cardPath})
		}
	}
	return edges, nil
}

func (c *Compiled) validateRuleGroup(g *Group, i int) ([]groupEdge, error) {
	if len(g.Rules) > MaxRules {
		return nil, validationError(fmt.Sprintf("groups[%d].rules[%d]", i, MaxRules), "too many items")
	}
	edges := make([]groupEdge, 0, len(g.Rules)+1)
	seen := make(map[string]struct{}, len(g.Rules)+1)
	for j := range g.Rules {
		base := fmt.Sprintf("groups[%d].rules[%d]", i, j)
		if g.Rules[j].Then.Weight != nil {
			return nil, validationError(base+".then.weight", "not allowed here")
		}
		if _, ok := c.scheduleIndex[g.Rules[j].If]; !ok {
			return nil, validationError(base+".if", "unknown schedule")
		}
		thenPath := base + ".then"
		key := cardKey(g.Rules[j].Then)
		if _, duplicate := seen[key]; duplicate {
			return nil, validationError(thenPath, "duplicate card")
		}
		seen[key] = struct{}{}
		if err := c.validateCardMode(g.Rules[j].Then, thenPath, g.SpecMode); err != nil {
			return nil, err
		}
		if err := c.cardRefExists(g.Rules[j].Then, thenPath); err != nil {
			return nil, err
		}
		if g.Rules[j].Then.Group != "" {
			edges = append(edges, groupEdge{card: g.Rules[j].Then, path: thenPath})
		}
	}
	elsePath := fmt.Sprintf("groups[%d].else", i)
	if g.Else == nil {
		return nil, validationError(elsePath, "required field")
	}
	if g.Else.Weight != nil {
		return nil, validationError(elsePath+".weight", "not allowed here")
	}
	key := cardKey(*g.Else)
	if _, duplicate := seen[key]; duplicate {
		return nil, validationError(elsePath, "duplicate card")
	}
	if err := c.validateCardMode(*g.Else, elsePath, g.SpecMode); err != nil {
		return nil, err
	}
	if err := c.cardRefExists(*g.Else, elsePath); err != nil {
		return nil, err
	}
	if g.Else.Group != "" {
		edges = append(edges, groupEdge{card: *g.Else, path: elsePath})
	}
	return edges, nil
}

// checkCycles runs a depth-first search with a visiting stack and reports the
// edge that closes the first cycle found.
func (c *Compiled) checkCycles(edges [][]groupEdge) error {
	const (
		white = iota
		gray
		black
	)
	color := make([]int8, len(c.groups))
	var visit func(idx int) error
	visit = func(idx int) error {
		color[idx] = gray
		for _, edge := range edges[idx] {
			next, ok := c.groupIndex[edge.card.Group]
			if !ok || color[next] == black {
				continue
			}
			if color[next] == gray {
				return validationError(edge.path, "cycle")
			}
			if err := visit(next); err != nil {
				return err
			}
		}
		color[idx] = black
		return nil
	}
	for i := range c.groups {
		if color[i] == white {
			if err := visit(i); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Compiled) cardRefExists(card Card, path string) error {
	if card.Provider != "" {
		// Load mode tolerates a provider that was removed outside the running
		// Core. Runtime local checks and candidate freezing skip it; save mode
		// remains strict.
		if _, ok := c.providers[card.Provider]; !ok && c.mode == ModeSave {
			return validationError(path, "unknown provider")
		}
		if models, ok := c.providers[card.Provider]; ok && card.Model != "" && !models[card.Model] && c.mode == ModeSave {
			return validationError(path, "unknown model")
		}
		return nil
	}
	if _, ok := c.groupIndex[card.Group]; !ok {
		return validationError(path, "unknown group")
	}
	return nil
}

func cardKey(card Card) string {
	if card.Provider != "" {
		return "provider:" + card.Provider + "\x00" + card.Model
	}
	return "group:" + card.Group
}

// BrokenSchedules lists the schedules that failed to compile under ModeLoad,
// in declaration order.
func (c *Compiled) BrokenSchedules() []string {
	out := make([]string, 0, len(c.broken))
	for _, s := range c.schedules {
		if _, ok := c.broken[s.ID]; ok {
			out = append(out, s.ID)
		}
	}
	return out
}

// Policy returns a deep copy of the compiled policy declarations.
func (c *Compiled) Policy() Policy {
	return Policy{
		Schedules: deepCopySchedules(c.schedules),
		Groups:    deepCopyGroups(c.groups),
	}
}

func deepCopySchedules(src []Schedule) []Schedule {
	out := make([]Schedule, len(src))
	for i, s := range src {
		out[i] = s
		out[i].When = deepCopyCondition(s.When)
	}
	return out
}

func deepCopyCondition(c targetgroup.Condition) targetgroup.Condition {
	out := c
	if c.All != nil {
		out.All = make([]targetgroup.Condition, len(c.All))
		for i, child := range c.All {
			out.All[i] = deepCopyCondition(child)
		}
	}
	if c.Any != nil {
		out.Any = make([]targetgroup.Condition, len(c.Any))
		for i, child := range c.Any {
			out.Any[i] = deepCopyCondition(child)
		}
	}
	if c.Weekday != nil {
		out.Weekday = append([]int(nil), c.Weekday...)
	}
	if c.Time != nil {
		time := *c.Time
		out.Time = &time
	}
	if c.Date != nil {
		date := *c.Date
		date.Values = append([]string(nil), date.Values...)
		out.Date = &date
	}
	return out
}

func deepCopyGroups(src []Group) []Group {
	out := make([]Group, len(src))
	for i, g := range src {
		out[i] = g
		if g.Members != nil {
			out[i].Members = append([]Card(nil), g.Members...)
		}
		if g.Rules != nil {
			out[i].Rules = make([]Rule, len(g.Rules))
			copy(out[i].Rules, g.Rules)
		}
		if g.Else != nil {
			els := *g.Else
			out[i].Else = &els
		}
	}
	return out
}

func deepCopyProviderModels(src ProviderModels) ProviderModels {
	out := make(ProviderModels, len(src))
	for provider, models := range src {
		copied := make(map[string]bool, len(models))
		for model, ok := range models {
			copied[model] = ok
		}
		out[provider] = copied
	}
	return out
}
