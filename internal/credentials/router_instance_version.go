package credentials

import (
	"fmt"
	"slices"

	"sluice/internal/routepolicy"
)

func (d RouterDocument) UsesInstanceSemantics() bool {
	for _, p := range d.Providers {
		for _, m := range p.Models {
			if m.Spec != nil {
				return true
			}
		}
	}
	for _, g := range d.Groups {
		if g.SpecMode.Instance() || cardsHaveInstance(g.Members) {
			return true
		}
		for _, r := range g.Rules {
			if r.Then.Model != "" {
				return true
			}
		}
		if g.Else != nil && g.Else.Model != "" {
			return true
		}
	}
	for _, l := range d.Links {
		if l.SpecMode.Instance() || cardsHaveInstance(l.Route) {
			return true
		}
	}
	return false
}

func cardsHaveInstance(cards []routepolicy.Card) bool {
	return slices.ContainsFunc(cards, func(c routepolicy.Card) bool { return c.Model != "" })
}

func validatePolicyInstanceVersion(version int, doc RouterDocument) error {
	if version >= RouterVersionInstances {
		return nil
	}
	check := func(cards []routepolicy.Card, path string) error {
		for j, card := range cards {
			if card.Model != "" {
				return routerError(fmt.Sprintf("%s[%d]", path, j), "requires router version 7")
			}
		}
		return nil
	}
	for i, g := range doc.Groups {
		path := fmt.Sprintf("groups[%d]", i)
		if g.SpecMode != "" {
			return routerError(path+".spec_mode", "requires router version 7")
		}
		if err := check(g.Members, path+".members"); err != nil {
			return err
		}
		for j, r := range g.Rules {
			if r.Then.Model != "" {
				return routerError(fmt.Sprintf("%s.rules[%d].then", path, j), "requires router version 7")
			}
		}
		if g.Else != nil && g.Else.Model != "" {
			return routerError(path+".else", "requires router version 7")
		}
	}
	for i, l := range doc.Links {
		path := fmt.Sprintf("links[%d]", i)
		if l.SpecMode != "" {
			return routerError(path+".spec_mode", "requires router version 7")
		}
		if err := check(l.Route, path+".route"); err != nil {
			return err
		}
	}
	return nil
}

func routerGroupIndex(groups []routepolicy.Group) map[string]int {
	index := make(map[string]int, len(groups))
	for i, g := range groups {
		index[g.ID] = i
	}
	return index
}

func cardsUseInstances(cards []routepolicy.Card, groups []routepolicy.Group, index map[string]int) bool {
	return cardsUseInstancesVisiting(cards, groups, index, map[string]bool{})
}

func cardsUseInstancesVisiting(cards []routepolicy.Card, groups []routepolicy.Group, index map[string]int, visiting map[string]bool) bool {
	for _, c := range cards {
		if c.Model != "" {
			return true
		}
		i, ok := index[c.Group]
		if !ok || visiting[c.Group] {
			continue
		}
		g := groups[i]
		if g.SpecMode.Instance() {
			return true
		}
		visiting[c.Group] = true
		children := append([]routepolicy.Card(nil), g.Members...)
		for _, r := range g.Rules {
			children = append(children, r.Then)
		}
		if g.Else != nil {
			children = append(children, *g.Else)
		}
		uses := cardsUseInstancesVisiting(children, groups, index, visiting)
		delete(visiting, c.Group)
		if uses {
			return true
		}
	}
	return false
}

func mergeRouterGroupModes(current, proposed []routepolicy.Group) []routepolicy.Group {
	groups := slices.Clone(proposed)
	index := routerGroupIndex(groups)
	previous := map[string]routepolicy.SpecMode{}
	for _, g := range current {
		previous[g.ID] = g.SpecMode
	}
	for i := range groups {
		if groups[i].SpecMode != "" {
			continue
		}
		if mode, ok := previous[groups[i].ID]; ok {
			groups[i].SpecMode = mode
			continue
		}
		if groups[i].Kind != routepolicy.KindAllocation && cardsUseInstances([]routepolicy.Card{{Group: groups[i].ID}}, groups, index) {
			groups[i].SpecMode = routepolicy.SpecModeMin
		}
	}
	return groups
}

// MergeRouterGroupModes shares the PUT-only omission/default rule with draft preview.
func MergeRouterGroupModes(current, proposed []routepolicy.Group) []routepolicy.Group {
	return mergeRouterGroupModes(current, proposed)
}

// instanceLeavesByScope keeps each instance scope's identity, so a new route
// referencing an existing group is still an explicit selection.
func instanceLeavesByScope(doc RouterDocument, compiled *routepolicy.Compiled) map[string]map[string]routepolicy.PlanItem {
	out := map[string]map[string]routepolicy.PlanItem{}
	collect := func(scope string, cards []routepolicy.Card) {
		leaves := map[string]routepolicy.PlanItem{}
		for _, item := range compiled.ReachableInstances(cards) {
			if item.Model != "" {
				leaves[item.TargetKey()] = item
			}
		}
		out[scope] = leaves
	}
	for _, g := range doc.Groups {
		if g.SpecMode.Instance() {
			collect("group:"+g.ID, []routepolicy.Card{{Group: g.ID}})
		}
	}
	for _, l := range doc.Links {
		if l.SpecMode.Instance() {
			collect("link:"+l.ID, l.Route)
		}
	}
	return out
}

// selectedInstanceRefs returns the leaves a save explicitly selected: those
// newly reachable from an instance scope or carried by a newly added instance
// card. An ordinary save of an already-converted scope therefore materializes
// nothing, while a first conversion, a new scope or an added instance card does.
func selectedInstanceRefs(current, next RouterDocument, compiled *routepolicy.Compiled) []routepolicy.PlanItem {
	previous := map[string]map[string]routepolicy.PlanItem{}
	if currentCompiled, err := CompileRouterPolicy(current, routepolicy.ModeLoad); err == nil {
		previous = instanceLeavesByScope(current, currentCompiled)
	}
	selected := map[string]routepolicy.PlanItem{}
	for scope, leaves := range instanceLeavesByScope(next, compiled) {
		for key, item := range leaves {
			if _, existed := previous[scope][key]; !existed {
				selected[key] = item
			}
		}
	}
	refs := make([]routepolicy.PlanItem, 0, len(selected))
	for _, item := range selected {
		refs = append(refs, item)
	}
	return refs
}

// materializeInstanceSpecs freezes an explicit spec for the caller-selected
// leaves of a save. Existing explicit specs win, so a later global model edit
// cannot change an instance that was already converted. The current resolved
// numeric limits and tools are frozen; images and reasoning stay undeclared so
// they keep inheriting (images from the refreshed upstream list). Nothing is
// guessed from a name, a live catalog or a fixed default.
func materializeInstanceSpecs(doc *RouterDocument, refs []routepolicy.PlanItem) {
	if len(refs) == 0 {
		return
	}
	type leafKey struct{ provider, model string }
	selected := make(map[leafKey]bool, len(refs))
	for _, item := range refs {
		if item.Model != "" {
			selected[leafKey{item.Provider, item.Model}] = true
		}
	}
	if len(selected) == 0 {
		return
	}
	for i := range doc.Providers {
		provider := &doc.Providers[i]
		needs := slices.ContainsFunc(provider.Models, func(m RouterProviderModel) bool {
			return m.Spec == nil && selected[leafKey{provider.ID, m.Model}]
		})
		if !needs {
			continue
		}
		provider.Models = slices.Clone(provider.Models)
		for j := range provider.Models {
			m := &provider.Models[j]
			if m.Spec != nil || !selected[leafKey{provider.ID, m.Model}] {
				continue
			}
			effective, ok := doc.EffectiveInstanceSpec(provider.ID, m.Model)
			if !ok {
				continue
			}
			// Keep images and reasoning undeclared. A missing images member means
			// follow-upstream; carrying the old static answer over would turn the
			// imported catalog or a fixed default into a manual value.
			spec := RouterInstanceSpec{
				ContextLimit: effective.ContextLimit,
				OutputLimit:  effective.OutputLimit,
				InputLimit:   effective.InputLimit,
				Tools:        effective.Tools,
			}
			m.Spec = &spec
		}
	}
}
