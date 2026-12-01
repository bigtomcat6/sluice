package routepolicy

import "fmt"

// ValidateRoute checks one route list against the compiled policy: attempts
// range, list size, card references, nesting depth, per-list duplicates and
// model compatibility of every provider reachable through each item.
func (c *Compiled) ValidateRoute(path string, items []Card, attempts int, model string) error {
	return c.ValidateRouteMode(path, items, attempts, SpecModeLegacy, model)
}

func (c *Compiled) ValidateRouteMode(path string, items []Card, attempts int, mode SpecMode, model string) error {
	if err := c.ValidateRouteStructureMode(path, items, attempts, mode); err != nil {
		return err
	}
	if mode.Instance() {
		return nil
	}
	for k, card := range items {
		cardPath := fmt.Sprintf("%s[%d]", path, k)
		if card.Provider != "" {
			if _, ok := c.providers[card.Provider]; !ok {
				return validationError(cardPath, "unknown provider")
			}
		}
		if err := c.checkItemModel(card, cardPath, model); err != nil {
			return err
		}
	}
	return nil
}

// ValidateRouteStructure performs the load-time structural checks of one route
// list: attempts range, list size, duplicate cards, referenced groups and
// nesting depth. Provider existence and model compatibility stay runtime local
// checks, so a provider removed outside the Core does not prevent startup.
func (c *Compiled) ValidateRouteStructure(path string, items []Card, attempts int) error {
	return c.ValidateRouteStructureMode(path, items, attempts, SpecModeLegacy)
}

func (c *Compiled) ValidateRouteStructureMode(path string, items []Card, attempts int, mode SpecMode) error {
	if mode != SpecModeLegacy && !mode.Instance() {
		return validationError(path, "spec_mode must be min or max")
	}
	if err := c.validatePlane(items, path); err != nil {
		return err
	}
	if !ValidAttempts(attempts) {
		return validationError(path, "attempts out of range")
	}
	if len(items) > MaxRouteItems {
		return validationError(fmt.Sprintf("%s[%d]", path, MaxRouteItems), "too many items")
	}
	seen := make(map[string]struct{}, len(items))
	for k, card := range items {
		cardPath := fmt.Sprintf("%s[%d]", path, k)
		if card.Weight != nil {
			return validationError(cardPath+".weight", "not allowed here")
		}
		key := cardKey(card)
		if _, duplicate := seen[key]; duplicate {
			return validationError(cardPath, "duplicate card")
		}
		seen[key] = struct{}{}
		if err := c.validateCardMode(card, cardPath, mode); err != nil {
			return err
		}
		if mode.Instance() {
			if err := c.cardRefExists(card, cardPath); err != nil {
				return err
			}
		} else if card.Provider == "" {
			if _, ok := c.groupIndex[card.Group]; !ok {
				return validationError(cardPath, "unknown group")
			}
		}
		if err := c.checkDepthFromCard(card, cardPath); err != nil {
			return err
		}
	}
	return nil
}

// Reachable lists every provider and schedule a route list can reach,
// including all rule branches and the else branch, deduplicated by first
// occurrence. It is a static walk and ignores the current time.
func (c *Compiled) Reachable(items []Card) (providers, schedules []string) {
	w := c.newWalker()
	for _, card := range items {
		w.card(card)
	}
	return w.providers, w.schedules
}

func (c *Compiled) checkItemModel(card Card, cardPath, model string) error {
	w := c.newWalker()
	w.card(card)
	for _, provider := range w.providers {
		models, ok := c.providers[provider]
		if !ok || !models[model] {
			return validationError(cardPath, "provider does not support the route model")
		}
	}
	return nil
}

func (c *Compiled) checkDepthFromCard(card Card, cardPath string) error {
	if card.Provider != "" {
		return nil
	}
	return c.checkGroupDepth(card.Group, cardPath, 1, make(map[string]struct{}))
}

func (c *Compiled) checkGroupDepth(id, refPath string, layer int, visiting map[string]struct{}) error {
	if layer > MaxDepth {
		return validationError(refPath, "too deep")
	}
	if _, ok := visiting[id]; ok {
		return nil
	}
	visiting[id] = struct{}{}
	idx, ok := c.groupIndex[id]
	if !ok {
		return nil
	}
	g := &c.groups[idx]
	switch g.Kind {
	case KindFailover, KindAllocation:
		for j, member := range g.Members {
			if member.Provider != "" {
				continue
			}
			if err := c.checkGroupDepth(member.Group, fmt.Sprintf("groups[%d].members[%d]", idx, j), layer+1, visiting); err != nil {
				return err
			}
		}
	case KindRules:
		for j := range g.Rules {
			if g.Rules[j].Then.Provider != "" {
				continue
			}
			if err := c.checkGroupDepth(g.Rules[j].Then.Group, fmt.Sprintf("groups[%d].rules[%d].then", idx, j), layer+1, visiting); err != nil {
				return err
			}
		}
		if g.Else != nil && g.Else.Group != "" {
			if err := c.checkGroupDepth(g.Else.Group, fmt.Sprintf("groups[%d].else", idx), layer+1, visiting); err != nil {
				return err
			}
		}
	}
	return nil
}

// reachWalker is a static reachability walk with the once-per-group rule of
// the design: an already walked group is skipped.
type reachWalker struct {
	c            *Compiled
	seenGroup    map[string]struct{}
	seenProvider map[string]struct{}
	seenSchedule map[string]struct{}
	providers    []string
	schedules    []string
}

func (c *Compiled) newWalker() *reachWalker {
	return &reachWalker{
		c:            c,
		seenGroup:    make(map[string]struct{}),
		seenProvider: make(map[string]struct{}),
		seenSchedule: make(map[string]struct{}),
	}
}

func (w *reachWalker) card(card Card) {
	if card.Provider != "" {
		w.provider(card.Provider)
		return
	}
	w.group(card.Group)
}

func (w *reachWalker) provider(id string) {
	if _, ok := w.seenProvider[id]; ok {
		return
	}
	w.seenProvider[id] = struct{}{}
	w.providers = append(w.providers, id)
}

func (w *reachWalker) group(id string) {
	if _, ok := w.seenGroup[id]; ok {
		return
	}
	w.seenGroup[id] = struct{}{}
	idx, ok := w.c.groupIndex[id]
	if !ok {
		return
	}
	g := &w.c.groups[idx]
	switch g.Kind {
	case KindFailover, KindAllocation:
		for _, member := range g.Members {
			w.card(member)
		}
	case KindRules:
		for _, rule := range g.Rules {
			w.schedule(rule.If)
			w.card(rule.Then)
		}
		if g.Else != nil {
			w.card(*g.Else)
		}
	}
}

func (w *reachWalker) schedule(id string) {
	if _, ok := w.seenSchedule[id]; ok {
		return
	}
	w.seenSchedule[id] = struct{}{}
	w.schedules = append(w.schedules, id)
}
