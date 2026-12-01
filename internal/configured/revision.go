package configured

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"sluice/internal/routepolicy"
)

func revision(v any) string {
	b, _ := json.Marshal(v)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
func (g *Graph) setRoutingRevisions() {
	// Deliberately explicit: references, URLs, headers, bodies and reasoning
	// configuration must never enter the displayable projection.
	type publicModel struct {
		ID    string
		Limit Limit
		Spec  InstanceSpec
	}
	type publicProvider struct {
		ID, Name, API string
		Models        []publicModel
	}
	ps := make([]publicProvider, 0, len(g.providers))
	for _, p := range sortedValues(g.providers) {
		models := make([]publicModel, 0, len(p.Models))
		for _, id := range sortedKeys(p.Models) {
			models = append(models, publicModel{id, p.Models[id].Limit, p.Models[id].EffectiveSpec()})
		}
		ps = append(ps, publicProvider{p.ID, p.Name, p.API, models})
	}
	policy := g.policy.Policy()
	g.publicRevision = revision(struct {
		SchemaVersion            int
		DataAddr, ControlAddr    string
		MaxConcurrentRequests    int
		UpstreamAccountExclusive bool
		Providers                []publicProvider
		Endpoints                []EndpointSpec
		Policy                   routepolicy.Policy `json:",omitempty"`
	}{3, g.dataAddr, g.controlAddr, g.MaxConcurrentRequests(), g.UpstreamAccountExclusive(), ps, g.Endpoints(), policy})
	// Keep the historical GraphInput wire shape for documents without groups,
	// while including declaration order, rule order, timezone and endpoint
	// references once groups exist.
	type privateInput struct {
		DataAddr, ControlAddr    string
		Schema4                  bool
		MaxConcurrentRequests    int
		UpstreamAccountExclusive bool
		DefaultLimit             Limit
		Providers                []ProviderSpec
		Endpoints                []EndpointSpec
		Policy                   routepolicy.Policy `json:",omitempty"`
	}
	g.privateRevision = revision(struct {
		SchemaVersion int
		Input         privateInput
	}{3, privateInput{DataAddr: g.dataAddr, ControlAddr: g.controlAddr, MaxConcurrentRequests: g.MaxConcurrentRequests(), UpstreamAccountExclusive: g.UpstreamAccountExclusive(), Providers: g.Providers(), Endpoints: g.Endpoints(), Policy: policy}})
}
func (g *Graph) PublicRevision() string  { return g.publicRevision }
func (g *Graph) PrivateRevision() string { return g.privateRevision }
