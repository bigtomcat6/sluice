package routepolicy

// validatePlane walks every branch, not just the branch selected at preview time.
func (c *Compiled) validatePlane(cards []Card, path string) error {
	allocation, strict := false, false
	seen := map[string]bool{}
	var visit func(Card)
	visit = func(card Card) {
		strict = strict || card.Model != ""
		if card.Group == "" || seen[card.Group] {
			return
		}
		seen[card.Group] = true
		i, ok := c.groupIndex[card.Group]
		if !ok {
			return
		}
		g := c.groups[i]
		// Only a legacy allocation group belongs to the allocation scheduler
		// plane. An allocation group with spec_mode is an instance group and
		// shares the min/max plane with failover and rules groups.
		allocation = allocation || g.Kind == KindAllocation && !g.SpecMode.Instance()
		strict = strict || g.SpecMode.Instance()
		for _, m := range g.Members {
			visit(m)
		}
		for _, r := range g.Rules {
			visit(r.Then)
		}
		if g.Else != nil {
			visit(*g.Else)
		}
	}
	for _, card := range cards {
		visit(card)
	}
	if allocation && strict {
		return validationError(path, "allocation and instance modes cannot share a route")
	}
	return nil
}

func (c *Compiled) validateCardMode(card Card, path string, mode SpecMode) error {
	if card.Provider != "" {
		if mode.Instance() && card.Model == "" {
			return validationError(path, "instance card requires a model")
		}
		if !mode.Instance() && card.Model != "" {
			return validationError(path, "instance card requires min or max mode")
		}
		return nil
	}
	if i, ok := c.groupIndex[card.Group]; ok && c.groups[i].SpecMode.Instance() != mode.Instance() {
		return validationError(path, "group and parent spec modes must share the same plane")
	}
	return nil
}

// ReachableInstances is the static leaf declaration; schedule choices do not filter it.
func (c *Compiled) ReachableInstances(cards []Card) []PlanItem {
	seenGroup, seenTarget := map[string]bool{}, map[string]bool{}
	var out []PlanItem
	var visit func(Card, []Step)
	visit = func(card Card, source []Step) {
		if card.Provider != "" {
			item := PlanItem{Provider: card.Provider, Model: card.Model, Source: source}
			if !seenTarget[item.TargetKey()] {
				seenTarget[item.TargetKey()] = true
				out = append(out, item)
			}
			return
		}
		if seenGroup[card.Group] {
			return
		}
		seenGroup[card.Group] = true
		i, ok := c.groupIndex[card.Group]
		if !ok {
			return
		}
		g := c.groups[i]
		source = withStep(source, Step{Kind: StepGroup, ID: g.ID})
		for j, m := range g.Members {
			visit(m, withStep(source, Step{Kind: StepMember, Index: j}))
		}
		for j, r := range g.Rules {
			visit(r.Then, withStep(source, Step{Kind: StepRule, ID: r.ID, Index: j}))
		}
		if g.Else != nil {
			visit(*g.Else, withStep(source, Step{Kind: StepElse}))
		}
	}
	for i, card := range cards {
		visit(card, []Step{{Kind: StepRoute, Index: i}})
	}
	return out
}
