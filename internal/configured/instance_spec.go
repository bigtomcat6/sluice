package configured

import "sluice/internal/routepolicy"

// InstanceSpec is the declared capacity of one real leaf instance: a provider
// endpoint plus one local model key. Numeric limits and capabilities stay
// separate so a group aggregation never merges them into a guarantee. Input is
// the optional prompt budget; nil means the instance does not declare one.
type InstanceSpec struct {
	Limit     Limit
	Input     *int64
	Tools     bool
	Images    bool
	Reasoning bool
}

// InstanceLeaf pairs one real upstream instance with its effective spec. A
// group summary is deliberately not such a leaf.
type InstanceLeaf struct {
	Upstream Upstream
	Spec     InstanceSpec
}

func (m ModelSpec) EffectiveSpec() InstanceSpec {
	if m.Spec != nil {
		return *m.Spec
	}
	return InstanceSpec{Limit: m.Limit, Tools: true}
}

// effectiveSpec applies verified startup-refreshed upstream image evidence to
// the one resolved instance declaration used by routing and advertisement. The
// explicit user tri-state wins; evidence applies only while following, then the
// fixed unsupported default. The imported catalog snapshot is display-only and
// never fills an instance image answer. Runtime refusal evidence never changes
// this declaration. Revision hashing deliberately keeps the static
// EffectiveSpec so a background refresh cannot change config revision.
func (g *Graph) effectiveSpec(providerID string, m ModelSpec) InstanceSpec {
	out := m.EffectiveSpec()
	var upstream *bool
	if g.imageEvidence != nil {
		upstream = g.imageEvidence(providerID, m.WireModel)
	}
	out.Images = m.ImageSetting.ResolveWithFallback(upstream, false)
	return out
}

// AggregateSpecs aggregates real leaf specs for a min or max route. Min takes
// the numeric per-field minimum and the capability intersection; max takes the
// numeric per-field maximum and the capability union, which is only an optional
// range and never a promise that one member supports the combination. It
// returns ok=false for the legacy mode, an invalid mode, or an empty leaf set.
func AggregateSpecs(mode routepolicy.SpecMode, leaves []InstanceLeaf) (InstanceSpec, bool) {
	if len(leaves) == 0 || !mode.Instance() {
		return InstanceSpec{}, false
	}
	out := leaves[0].Spec
	out.Input = aggregateInput(mode, leaves)
	if mode == routepolicy.SpecModeMax {
		for _, leaf := range leaves[1:] {
			out.Limit.Context = max(out.Limit.Context, leaf.Spec.Limit.Context)
			out.Limit.Output = max(out.Limit.Output, leaf.Spec.Limit.Output)
			out.Tools = out.Tools || leaf.Spec.Tools
			out.Images = out.Images || leaf.Spec.Images
			out.Reasoning = out.Reasoning || leaf.Spec.Reasoning
		}
		return out, true
	}
	for _, leaf := range leaves[1:] {
		out.Limit.Context = min(out.Limit.Context, leaf.Spec.Limit.Context)
		out.Limit.Output = min(out.Limit.Output, leaf.Spec.Limit.Output)
		out.Tools = out.Tools && leaf.Spec.Tools
		out.Images = out.Images && leaf.Spec.Images
		out.Reasoning = out.Reasoning && leaf.Spec.Reasoning
	}
	return out, true
}

// aggregateInput keeps an input declaration only when every leaf declares one.
// A mixed min or max range cannot state a safe client budget, so it stays
// unknown rather than guessing from the numeric limits.
func aggregateInput(mode routepolicy.SpecMode, leaves []InstanceLeaf) *int64 {
	if len(leaves) == 0 || leaves[0].Spec.Input == nil {
		return nil
	}
	out := *leaves[0].Spec.Input
	for _, leaf := range leaves[1:] {
		if leaf.Spec.Input == nil {
			return nil
		}
		if mode == routepolicy.SpecModeMax {
			out = max(out, *leaf.Spec.Input)
		} else {
			out = min(out, *leaf.Spec.Input)
		}
	}
	return &out
}
