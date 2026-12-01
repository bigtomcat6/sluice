package credentials

import (
	"encoding/json"
	"reflect"
	"testing"

	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

// candidateLimitsBase is a valid v6 document with provider and model limits on
// p1 and none on p2. Both providers serve public model "m"; p1 also serves "n".
func candidateLimitsBase(t *testing.T) RouterDocument {
	t.Helper()
	preset := "deepseek"
	return RouterDocument{
		Version: RouterVersionCurrent,
		Models: []RouterModel{
			{ID: "m", ContextLimit: 100, OutputLimit: 10},
			{ID: "n", ContextLimit: 100, OutputLimit: 10},
		},
		Providers: []RouterProvider{
			{
				ID: "p1", Name: "One", Preset: &preset, Protocol: protocol.OpenAIChat,
				Auth:   RouterAuth{Type: AuthTypeAPI, Key: "FAKE_ONLY"},
				Limits: &RouterLimits{Concurrency: routerLimitInt(2), Rates: []RouterRate{{Unit: "requests", Per: "minute", Limit: 60}}},
				Models: []RouterProviderModel{{Model: "m", Limits: &RouterLimits{Concurrency: routerLimitInt(1)}}, {Model: "n"}},
			},
			{
				ID: "p2", Name: "Two", Preset: &preset, Protocol: protocol.OpenAIChat,
				Auth:   RouterAuth{Type: AuthTypeAPI, Key: "FAKE_ONLY"},
				Models: []RouterProviderModel{{Model: "m"}},
			},
		},
		Links: []RouterLink{{
			ID: "build", Models: []string{"m", "n"}, Model: "m",
			Route:    []routepolicy.Card{{Provider: "p1"}, {Provider: "p2"}},
			Attempts: 2,
		}},
		Retired: RouterRetired{Providers: []string{}},
	}
}

func candidateLimitsSnapshot(t *testing.T, doc RouterDocument) []byte {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func candidateLimitsByProvider(t *testing.T, doc RouterDocument, id string) RouterProvider {
	t.Helper()
	for _, p := range doc.Providers {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("provider %q missing", id)
	return RouterProvider{}
}

func candidateModelLimits(t *testing.T, p RouterProvider, model string) *RouterLimits {
	t.Helper()
	for _, m := range p.Models {
		if m.Model == model {
			return m.Limits
		}
	}
	t.Fatalf("model %q missing on %q", model, p.ID)
	return nil
}

// A control save that only renames and reorders must not lose limits that the
// current control wire cannot express. Matching is by provider ID and public
// model ID, never by array position or upstream spelling.
func TestBuildRouterCandidatePreservesLimitsAcrossUnrelatedEdits(t *testing.T) {
	current := candidateLimitsBase(t)
	before := candidateLimitsSnapshot(t, current)
	preset := "deepseek"
	providers := []RouterProvider{
		{
			ID: "p1", Name: "Renamed", Preset: &preset, Protocol: protocol.OpenAIChat,
			Auth:   RouterAuth{Type: "keep"},
			Models: []RouterProviderModel{{Model: "n"}, {Model: "m", Upstream: "different/wire"}},
		},
		{
			ID: "p2", Name: "Also renamed", Preset: &preset, Protocol: protocol.OpenAIChat,
			Auth:   RouterAuth{Type: "keep"},
			Models: []RouterProviderModel{{Model: "m", Upstream: "another/wire"}},
		},
	}
	next, err := BuildRouterCandidate(current, current.Models, providers, current.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	p1 := candidateLimitsByProvider(t, next, "p1")
	p2 := candidateLimitsByProvider(t, next, "p2")
	if !reflect.DeepEqual(p1.Limits, current.Providers[0].Limits) {
		t.Fatalf("provider limits = %+v, want preserved %+v", p1.Limits, current.Providers[0].Limits)
	}
	if want := candidateModelLimits(t, current.Providers[0], "m"); !reflect.DeepEqual(candidateModelLimits(t, p1, "m"), want) {
		t.Fatal("model m limits were not preserved by public model ID")
	}
	if candidateModelLimits(t, p1, "n") != nil || p2.Limits != nil || candidateModelLimits(t, p2, "m") != nil {
		t.Fatal("limits appeared on an unlimited scope")
	}
	if after := candidateLimitsSnapshot(t, current); !reflect.DeepEqual(before, after) {
		t.Fatal("candidate construction mutated the current document")
	}
}

// Deleting the provider or the model scope removes the limits; a new scope
// with the same public model ID under another provider never inherits them.
func TestBuildRouterCandidateDoesNotInheritDeletedOrNewScopeLimits(t *testing.T) {
	current := candidateLimitsBase(t)
	before := candidateLimitsSnapshot(t, current)
	preset := "deepseek"
	// p1 is deleted, p2 keeps its model but gains no limits, p3 is new and
	// serves the same public model ID as limited p1.m.
	providers := []RouterProvider{
		{ID: "p2", Name: "Two", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: "keep"}, Models: []RouterProviderModel{{Model: "m"}}},
		{ID: "p3", Name: "Three", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: AuthTypeAPI, Key: "FRESH_SYNTHETIC"}, Models: []RouterProviderModel{{Model: "m"}}},
	}
	links := []RouterLink{{
		ID: "build", Models: []string{"m"}, Model: "m",
		Route: []routepolicy.Card{{Provider: "p2"}, {Provider: "p3"}}, Attempts: 2,
	}}
	next, err := BuildRouterCandidate(current, current.Models, providers, links, nil, nil, nil)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	for _, p := range next.Providers {
		if p.Limits != nil {
			t.Fatalf("new or unlimited provider %q inherited %+v", p.ID, p.Limits)
		}
		for _, m := range p.Models {
			if m.Limits != nil {
				t.Fatalf("new or unlimited model %q/%q inherited %+v", p.ID, m.Model, m.Limits)
			}
		}
	}
	if !reflect.DeepEqual(next.Retired.Providers, []string{"p1"}) {
		t.Fatalf("retired = %v, want p1", next.Retired.Providers)
	}
	if after := candidateLimitsSnapshot(t, current); !reflect.DeepEqual(before, after) {
		t.Fatal("candidate construction mutated the current document")
	}
}

// Deleting the limited model scope drops its limits; a retained sibling keeps
// its own, and the provider scope survives. A same-named public model under
// another provider never inherits the deleted limit.
func TestBuildRouterCandidateKeepsOnlySurvivingModelScope(t *testing.T) {
	current := candidateLimitsBase(t)
	current.Providers[0].Models[1].Limits = &RouterLimits{Rates: []RouterRate{{Unit: "tokens", Per: "minute", Limit: 1000}}}
	before := candidateLimitsSnapshot(t, current)
	preset := "deepseek"
	// p1 keeps only "n" (unlimited); the limited "m" scope is deleted. p2 still
	// serves public model "m" and must not inherit the deleted limit.
	providers := []RouterProvider{{
		ID: "p1", Name: "One", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: "keep"},
		Models: []RouterProviderModel{{Model: "n"}},
	}, {
		ID: "p2", Name: "Two", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: "keep"}, Models: []RouterProviderModel{{Model: "m"}, {Model: "n"}},
	}}
	links := []RouterLink{{
		ID: "build", Models: []string{"m", "n"}, Model: "n",
		Route: []routepolicy.Card{{Provider: "p1"}, {Provider: "p2"}}, Attempts: 2,
	}}
	next, err := BuildRouterCandidate(current, current.Models, providers, links, nil, nil, nil)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	p1 := candidateLimitsByProvider(t, next, "p1")
	if !reflect.DeepEqual(p1.Limits, current.Providers[0].Limits) {
		t.Fatal("provider scope limits were lost when one model scope was deleted")
	}
	if candidateModelLimits(t, p1, "n") == nil {
		t.Fatal("surviving model scope limits were lost")
	}
	p2 := candidateLimitsByProvider(t, next, "p2")
	if p2.Limits != nil || candidateModelLimits(t, p2, "m") != nil {
		t.Fatal("deleted model scope limits were inherited by another provider")
	}
	if after := candidateLimitsSnapshot(t, current); !reflect.DeepEqual(before, after) {
		t.Fatal("candidate construction mutated the current document")
	}
}

// The caller's provider structs must not be mutated while filling omitted
// limits: candidate construction may share backing arrays with the request
// overlay or the current document, and a write there would leak into a later
// save or reuse.
func TestBuildRouterCandidateDoesNotMutateCallerSlices(t *testing.T) {
	current := candidateLimitsBase(t)
	preset := "deepseek"
	providers := []RouterProvider{{
		ID: "p1", Name: "One", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: "keep"},
		Models: []RouterProviderModel{{Model: "m", Upstream: "wire/m"}, {Model: "n"}},
	}, {
		ID: "p2", Name: "Two", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: "keep"},
		Models: []RouterProviderModel{{Model: "m"}},
	}}
	callerModels := append([]RouterProviderModel(nil), providers[0].Models...)
	before := candidateLimitsSnapshot(t, current)
	next, err := BuildRouterCandidate(current, current.Models, providers, current.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	if !reflect.DeepEqual(providers[0].Models, callerModels) || providers[0].Limits != nil || providers[1].Limits != nil {
		t.Fatalf("caller providers mutated: %+v", providers)
	}
	p1 := candidateLimitsByProvider(t, next, "p1")
	if !reflect.DeepEqual(p1.Limits, current.Providers[0].Limits) {
		t.Fatal("candidate lost the preserved provider limits")
	}
	if after := candidateLimitsSnapshot(t, current); !reflect.DeepEqual(before, after) {
		t.Fatal("candidate construction mutated the current document")
	}
}

// An internal caller that deliberately supplies a limit keeps it; preservation
// only fills omitted values and never rewrites an explicit scope.
func TestBuildRouterCandidateExplicitInternalLimitsWin(t *testing.T) {
	current := candidateLimitsBase(t)
	preset := "deepseek"
	providers := []RouterProvider{{
		ID: "p1", Name: "One", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: "keep"},
		Limits: &RouterLimits{Concurrency: routerLimitInt(7)},
		Models: []RouterProviderModel{
			{Model: "m", Limits: &RouterLimits{Rates: []RouterRate{{Unit: "tokens", Per: "second", Limit: 5}}}},
			{Model: "n"},
		},
	}, {
		ID: "p2", Name: "Two", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: "keep"}, Models: []RouterProviderModel{{Model: "m"}},
	}}
	next, err := BuildRouterCandidate(current, current.Models, providers, current.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	p1 := candidateLimitsByProvider(t, next, "p1")
	if p1.Limits == nil || *p1.Limits.Concurrency != 7 || len(p1.Limits.Rates) != 0 {
		t.Fatalf("explicit provider limits replaced: %+v", p1.Limits)
	}
	m := candidateModelLimits(t, p1, "m")
	if m == nil || len(m.Rates) != 1 || m.Rates[0].Unit != "tokens" || m.Rates[0].Limit != 5 {
		t.Fatalf("explicit model limits replaced: %+v", m)
	}
	if candidateModelLimits(t, p1, "n") != nil {
		t.Fatal("omitted model without a matching scope gained limits")
	}
}

// An explicit empty object is the control wire's clear spelling: it must not be
// mistaken for omission, which is the only keep spelling.
func TestBuildRouterCandidateExplicitEmptyLimitsClears(t *testing.T) {
	current := candidateLimitsBase(t)
	preset := "deepseek"
	providers := []RouterProvider{{
		ID: "p1", Name: "One", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: "keep"},
		Limits: &RouterLimits{},
		Models: []RouterProviderModel{{Model: "m", Limits: &RouterLimits{}}, {Model: "n"}},
	}, {ID: "p2", Name: "Two", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: "keep"}, Models: []RouterProviderModel{{Model: "m"}}}}
	next, err := BuildRouterCandidate(current, current.Models, providers, current.Links, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	p1 := candidateLimitsByProvider(t, next, "p1")
	if p1.Limits != nil || candidateModelLimits(t, p1, "m") != nil {
		t.Fatalf("explicit empty limits preserved: provider=%+v model=%+v", p1.Limits, candidateModelLimits(t, p1, "m"))
	}
	if candidateModelLimits(t, p1, "n") != nil {
		t.Fatal("omitted model gained limits")
	}
}
