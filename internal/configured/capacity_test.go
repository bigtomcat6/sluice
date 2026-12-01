package configured

import (
	"reflect"
	"testing"

	"sluice/internal/capacity"
)

func TestGraphCapacityConfig(t *testing.T) {
	in := routingFixture()
	provider := in.Providers[0]
	provider.Capacity = capacity.Limits{
		Concurrency: 2,
		Rates:       []capacity.Rate{{Unit: capacity.UnitRequests, Per: capacity.PerMinute, Limit: 60}},
	}
	model := provider.Models["deepseek/a"]
	model.WireModel = "vendor/wire-only"
	model.Capacity = capacity.Limits{
		Concurrency: 1,
		Rates:       []capacity.Rate{{Unit: capacity.UnitTokens, Per: capacity.PerSecond, Limit: 100}},
	}
	provider.Models["deepseek/a"] = model
	in.Providers[0] = provider

	g := mustGraph(t, in)
	want := capacity.Config{
		{Provider: "a"}: {
			Concurrency: 2,
			Rates:       []capacity.Rate{{Unit: capacity.UnitRequests, Per: capacity.PerMinute, Limit: 60}},
		},
		{Provider: "a", Model: "deepseek/a"}: {
			Concurrency: 1,
			Rates:       []capacity.Rate{{Unit: capacity.UnitTokens, Per: capacity.PerSecond, Limit: 100}},
		},
	}
	if got := g.CapacityConfig(); !reflect.DeepEqual(got, want) {
		t.Fatalf("capacity config = %#v, want %#v", got, want)
	}
	if _, ok := g.CapacityConfig()[capacity.ScopeKey{Provider: "a", Model: "vendor/wire-only"}]; ok {
		t.Fatal("model scope keyed by upstream wire name")
	}
	// Provider "b" and every unmarked model declare no limit, so they have no
	// key and never appear with a zero value.
	if _, ok := g.CapacityConfig()[capacity.ScopeKey{Provider: "b"}]; ok {
		t.Fatal("unlimited provider had a config entry")
	}
	if _, ok := g.CapacityConfig()[capacity.ScopeKey{Provider: "b", Model: "deepseek-b"}]; ok {
		t.Fatal("unlimited model had a config entry")
	}
	plain := mustGraph(t, routingFixture())
	if got := plain.CapacityConfig(); len(got) != 0 {
		t.Fatalf("graph without limits = %#v, want no entries", got)
	}

	// Every public copy owns its rate slice. Mutating a returned value, a
	// provider copy, or the caller's input must not change the graph.
	config := g.CapacityConfig()
	for _, key := range []capacity.ScopeKey{{Provider: "a"}, {Provider: "a", Model: "deepseek/a"}} {
		limits := config[key]
		limits.Rates[0].Limit = 9
		config[key] = limits
	}
	p, _ := g.Provider("a")
	p.Capacity.Rates[0].Limit = 9
	model = p.Models["deepseek/a"]
	model.Capacity.Rates[0].Limit = 9
	p.Models["deepseek/a"] = model
	in.Providers[0].Capacity.Rates[0].Limit = 9
	model = in.Providers[0].Models["deepseek/a"]
	model.Capacity.Rates[0].Limit = 9
	in.Providers[0].Models["deepseek/a"] = model
	if again := g.CapacityConfig(); !reflect.DeepEqual(again, want) {
		t.Fatalf("graph capacity aliased an external slice: %#v", again)
	}
}

func TestLimitsChangeKeepsSameTarget(t *testing.T) {
	in := routingFixture()
	before := mustGraph(t, in)
	in.Providers[0].Capacity = capacity.Limits{
		Concurrency: 4,
		Rates:       []capacity.Rate{{Unit: capacity.UnitRequests, Per: capacity.PerSecond, Limit: 1}},
	}
	model := in.Providers[0].Models["deepseek/a"]
	model.Capacity = capacity.Limits{Concurrency: 8}
	in.Providers[0].Models["deepseek/a"] = model
	after := mustGraph(t, in)

	a, err := before.Route("deepseek", "a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := after.Route("deepseek", "a")
	if err != nil {
		t.Fatal(err)
	}
	if !SameTarget(a, b) {
		t.Fatal("limits-only publication revoked the admitted target")
	}
}

// The compiled graph owns the effective global request concurrency; an omitted
// value resolves to the fixed default, and a declared value survives compilation.
func TestGraphMaxConcurrentRequests(t *testing.T) {
	plain := mustGraph(t, routingFixture())
	if got := plain.MaxConcurrentRequests(); got != DefaultMaxConcurrentRequests {
		t.Fatalf("default max = %d", got)
	}
	if DefaultMaxConcurrentRequests != 32 {
		t.Fatalf("default max constant = %d", DefaultMaxConcurrentRequests)
	}
	in := routingFixture()
	in.MaxConcurrentRequests = 24
	graph := mustGraph(t, in)
	if got := graph.MaxConcurrentRequests(); got != 24 {
		t.Fatalf("configured max = %d, want 24", got)
	}
}
