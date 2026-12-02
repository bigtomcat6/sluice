package configured

import (
	"encoding/json"
	"slices"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
)

type InstanceOrderItem struct {
	Upstream  Upstream
	WireModel string
	Spec      InstanceSpec
	Route     Route
	Item      routepolicy.PlanItem
}

func instanceRefKey(provider, model string) string { return provider + "\x00" + model }

func staticInstanceRefs(c *routepolicy.Compiled, cards []routepolicy.Card) map[string]bool {
	out := map[string]bool{}
	for _, item := range c.ReachableInstances(cards) {
		if item.Model != "" {
			out[instanceRefKey(item.Provider, item.Model)] = true
		}
	}
	return out
}

func (g *Graph) instanceLeaves(ep EndpointSpec) []InstanceLeaf {
	var out []InstanceLeaf
	seen := map[string]bool{}
	for _, item := range g.policy.ReachableInstances(ep.Route) {
		p, ok := g.providers[item.Provider]
		if !ok {
			continue
		}
		m, ok := p.Models[item.Model]
		if !ok {
			continue
		}
		key := instanceRefKey(item.Provider, m.WireModel)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, InstanceLeaf{Upstream{item.Provider, item.Model}, g.effectiveSpec(item.Provider, m)})
	}
	return out
}

func (g *Graph) InstanceLeaves(id string) ([]InstanceLeaf, error) {
	ep, ok := g.endpoints[id]
	if !ok {
		return nil, failure("route_unavailable")
	}
	if ep.SpecMode.Instance() {
		return g.instanceLeaves(ep), nil
	}
	var out []InstanceLeaf
	seen := map[string]bool{}
	upstreams := ep.Upstreams
	if len(ep.Route) > 0 {
		upstreams = nil
		providers, _ := g.policy.Reachable(ep.Route)
		for _, provider := range providers {
			upstreams = append(upstreams, Upstream{Provider: provider, Model: ep.Model})
		}
	}
	for _, u := range upstreams {
		p, ok := g.providers[u.Provider]
		if !ok {
			continue
		}
		m, ok := p.Models[u.Model]
		if !ok {
			continue
		}
		key := instanceRefKey(u.Provider, m.WireModel)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, InstanceLeaf{u, g.effectiveSpec(u.Provider, m)})
	}
	return out, nil
}

// ServesConversation reports whether an endpoint has at least one statically
// selectable conversation leaf. Decision-only endpoints are omitted from
// client-facing model lists, but an endpoint with no resolvable leaf, an
// unknown ID, or a missing provider reference stays visible: absent information
// is not proof that every reachable target is a System One decision endpoint.
//
// Instance routes select their leaves directly. A legacy route can also bind a
// continuation to any of its declared models on a RouteModel-compatible
// provider, including the schema-4 provider wildcard, so that mapping is
// inspected as well. Dispatch itself is unchanged.
func (g *Graph) ServesConversation(id string) bool {
	ep, ok := g.endpoints[id]
	if !ok {
		return true
	}
	if ep.SpecMode.Instance() {
		leaves := g.instanceLeaves(ep)
		if len(leaves) == 0 {
			return true
		}
		for _, leaf := range leaves {
			if p, ok := g.providers[leaf.Upstream.Provider]; !ok || p.API != "system-one" {
				return true
			}
		}
		return false
	}
	models := append([]string(nil), ep.Models...)
	for _, model := range []string{ep.Model} {
		if model != "" && !slices.Contains(models, model) {
			models = append(models, model)
		}
	}
	for _, upstream := range ep.Upstreams {
		if upstream.Model != "" && !slices.Contains(models, upstream.Model) {
			models = append(models, upstream.Model)
		}
	}
	if len(models) == 0 {
		return true
	}
	providers := map[string]bool{}
	for _, upstream := range ep.Upstreams {
		providers[upstream.Provider] = true
	}
	if len(ep.Route) > 0 {
		reachable, _ := g.policy.Reachable(ep.Route)
		for _, provider := range reachable {
			providers[provider] = true
		}
	}
	for _, provider := range g.routeModelProviders(ep) {
		providers[provider] = true
	}
	if len(providers) == 0 {
		return true
	}
	resolved := false
	for providerID := range providers {
		p, ok := g.providers[providerID]
		if !ok {
			return true
		}
		for _, model := range models {
			if _, ok := p.Models[model]; !ok {
				continue
			}
			resolved = true
			if p.API != "system-one" {
				return true
			}
		}
	}
	// No declared provider/model pair resolves: this is missing information,
	// not evidence that the route is decision-only.
	return !resolved
}

// AdvertisedSpec returns the declaration an endpoint publishes to clients. The
// numeric bound is the existing endpoint limit. Capabilities follow the route
// mode over real leaves: instance min intersects, instance max unions, and a
// legacy endpoint conservatively intersects every statically reachable candidate. An endpoint
// with no resolvable leaf advertises every capability off. The second result
// only reports that the endpoint exists. Strict instance routing still rejects
// audio, documents and video; the image aggregate reflects each leaf's resolved
// declaration (explicit user, verified startup evidence, catalog/default), never
// runtime refusal evidence.
func (g *Graph) AdvertisedSpec(endpointID string) (InstanceSpec, bool) {
	ep, ok := g.endpoints[endpointID]
	if !ok {
		return InstanceSpec{}, false
	}
	out := InstanceSpec{Limit: ep.Limit}
	leaves, err := g.InstanceLeaves(endpointID)
	if err != nil {
		return InstanceSpec{}, false
	}
	if ep.SpecMode.Instance() {
		if aggregate, ok := AggregateSpecs(ep.SpecMode, leaves); ok {
			out.Tools, out.Images, out.Reasoning = aggregate.Tools, aggregate.Images, aggregate.Reasoning
		}
	} else if len(leaves) > 0 {
		out.Tools, out.Images, out.Reasoning = true, true, true
		for _, leaf := range leaves {
			out.Tools = out.Tools && leaf.Spec.Tools
			api := g.providers[leaf.Upstream.Provider].API
			out.Images = out.Images && leaf.Spec.Images && api != "ollama" && api != "system-one"
			out.Reasoning = out.Reasoning && leaf.Spec.Reasoning
		}
	}
	return out, true
}

// OpenCodeLimit is the conservative client budget one endpoint publishes to an
// OpenCode writer. Input is nil when any statically selectable instance leaves
// the prompt budget undeclared.
type OpenCodeLimit struct {
	Context int64
	Input   *int64
	Output  int64
}

// openCodeLeaves returns every statically selectable instance of an endpoint,
// keyed by provider and local model. Unlike instanceLeaves it does not collapse
// aliases that share a wire model: two local keys are distinct declarations, so
// the conservative budget must cover both.
func (g *Graph) openCodeLeaves(ep EndpointSpec) []InstanceSpec {
	var out []InstanceSpec
	seen := map[string]bool{}
	collect := func(provider, model string) {
		p, ok := g.providers[provider]
		if !ok {
			return
		}
		m, ok := p.Models[model]
		if !ok {
			return
		}
		key := instanceRefKey(provider, model)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, g.effectiveSpec(provider, m))
	}
	if ep.SpecMode.Instance() {
		for _, item := range g.policy.ReachableInstances(ep.Route) {
			if item.Model != "" {
				collect(item.Provider, item.Model)
			}
		}
		return out
	}
	// A legacy endpoint selects its current pair through the upstream list and
	// can also bind any model in its model list on a compatible provider through
	// a continuation or managed target. Both sets are statically selectable.
	for _, u := range ep.Upstreams {
		collect(u.Provider, u.Model)
	}
	for _, provider := range g.routeModelProviders(ep) {
		for _, model := range ep.Models {
			collect(provider, model)
		}
	}
	return out
}

// routeModelProviders mirrors the provider gate in RouteModel for a legacy
// endpoint: a schema-4 graph accepts every declared provider, a saved provider
// projection its members, and a structural fixture only its upstreams.
func (g *Graph) routeModelProviders(ep EndpointSpec) []string {
	if g.modelCompatible {
		return sortedKeys(g.providers)
	}
	if ep.Providers != nil {
		return ep.Providers
	}
	out := make([]string, 0, len(ep.Upstreams))
	for _, u := range ep.Upstreams {
		if !slices.Contains(out, u.Provider) {
			out = append(out, u.Provider)
		}
	}
	return out
}

// OpenCodeLimit projects the client budget for one endpoint. Context and output
// are the minimum across every statically selectable instance, and input is
// published only when every such instance declares it, so an unknown prompt
// budget never becomes a guessed one. The endpoint declaration bounds both
// values, including input. The result never changes routing or advertised
// capabilities; max-mode routes keep their published range while this budget
// stays conservative.
func (g *Graph) OpenCodeLimit(endpointID string) (OpenCodeLimit, bool) {
	ep, ok := g.endpoints[endpointID]
	if !ok {
		return OpenCodeLimit{}, false
	}
	out := OpenCodeLimit{Context: ep.Limit.Context, Output: ep.Limit.Output}
	leaves := g.openCodeLeaves(ep)
	if len(leaves) > 0 {
		out.Context, out.Output = leaves[0].Limit.Context, leaves[0].Limit.Output
		var input *int64
		if leaves[0].Input != nil {
			value := *leaves[0].Input
			input = &value
		}
		for _, leaf := range leaves[1:] {
			out.Context = min(out.Context, leaf.Limit.Context)
			out.Output = min(out.Output, leaf.Limit.Output)
			if input == nil || leaf.Input == nil {
				input = nil
				continue
			}
			*input = min(*input, *leaf.Input)
		}
		if ep.Limit.Context > 0 {
			out.Context = min(out.Context, ep.Limit.Context)
		}
		if ep.Limit.Output > 0 {
			out.Output = min(out.Output, ep.Limit.Output)
		}
		if input != nil {
			value := min(*input, out.Context)
			out.Input = &value
		}
	}
	if out.Context < 1 || out.Output < 1 {
		return OpenCodeLimit{}, false
	}
	return out, true
}

func (g *Graph) InstanceModelSpec(provider, model string) (InstanceSpec, bool) {
	p, ok := g.providers[provider]
	if !ok {
		return InstanceSpec{}, false
	}
	m, ok := p.Models[model]
	if !ok {
		return InstanceSpec{}, false
	}
	return g.effectiveSpec(provider, m), true
}

func (g *Graph) InstanceSpecFor(id, provider, model string) (InstanceSpec, bool) {
	ep, ok := g.endpoints[id]
	if !ok || !ep.SpecMode.Instance() || !g.instanceRefs[id][instanceRefKey(provider, model)] {
		return InstanceSpec{}, false
	}
	return g.InstanceModelSpec(provider, model)
}

func (g *Graph) RouteInstance(id, provider, model string) (Route, error) {
	ep, ok := g.endpoints[id]
	if !ok || !ep.SpecMode.Instance() || !g.instanceRefs[id][instanceRefKey(provider, model)] {
		return Route{}, failure("route_unavailable")
	}
	return g.routeForModel(ep, provider, model)
}

// RouteTarget resolves one explicit saved target. An instance endpoint accepts
// only an instance reference reachable from its route, never a model that
// merely appears in the wider public model list. A non-instance endpoint keeps
// the ordinary durable provider/model pair.
func (g *Graph) RouteTarget(id, provider, model string) (Route, error) {
	if ep, ok := g.endpoints[id]; ok && ep.SpecMode.Instance() {
		return g.RouteInstance(id, provider, model)
	}
	return g.RouteModel(id, provider, model)
}

func (g *Graph) ResolveInstanceOrder(id string, items []routepolicy.PlanItem) ([]InstanceOrderItem, error) {
	ep, ok := g.endpoints[id]
	if !ok || !ep.SpecMode.Instance() {
		return nil, failure("route_unavailable")
	}
	var out []InstanceOrderItem
	seen := map[string]bool{}
	for _, item := range items {
		route, err := g.RouteInstance(id, item.Provider, item.Model)
		if err != nil {
			continue
		}
		m := g.providers[item.Provider].Models[item.Model]
		key := instanceRefKey(item.Provider, m.WireModel)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, InstanceOrderItem{Upstream{item.Provider, item.Model}, m.WireModel, g.effectiveSpec(item.Provider, m), route, item})
	}
	return out, nil
}

// ValidateInstanceScope can use a draft compilation while saved provider policy
// stays authoritative. Every static branch is inspected, even when unmatched.
func (g *Graph) ValidateInstanceScope(c *routepolicy.Compiled, cards []routepolicy.Card, body map[string]json.RawMessage) error {
	if err := credentials.ValidateInstanceOverlay("body", body); err != nil {
		return graphFieldError("body", "strict instance routing supports text and tools only")
	}
	for _, item := range c.ReachableInstances(cards) {
		p, ok := g.providers[item.Provider]
		if !ok {
			continue
		}
		if p.API == "system-one" {
			return graphFieldError("route", "System One does not support strict instance routing")
		}
		for _, overlay := range []map[string]json.RawMessage{p.Body, p.Models[item.Model].Body} {
			if credentials.ValidateInstanceOverlay("body", overlay) != nil {
				return graphFieldError("body", "strict instance routing supports text and tools only")
			}
		}
	}
	return nil
}
