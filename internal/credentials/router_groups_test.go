package credentials

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

func routerGroupPreset() *string {
	preset := "deepseek"
	return &preset
}

func routerGroupBase() RouterDocument {
	return RouterDocument{
		Version: 1,
		Models:  []RouterModel{{ID: "m", ContextLimit: 100, OutputLimit: 10}},
		Providers: []RouterProvider{
			{ID: "p1", Name: "P1", Preset: routerGroupPreset(), Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: AuthTypeEnv, Env: "GROUP_A"}, Models: []RouterProviderModel{{Model: "m"}}},
			{ID: "p2", Name: "P2", Preset: routerGroupPreset(), Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: AuthTypeEnv, Env: "GROUP_B"}, Models: []RouterProviderModel{{Model: "m"}}},
		},
		Links:   []RouterLink{{ID: "build", Models: []string{"m"}, Model: "m", Providers: []string{"p1"}}},
		Retired: RouterRetired{Providers: []string{}},
	}
}

func TestRouterGroupLimits(t *testing.T) {
	build := func(count int) []byte {
		groups := make([]targetgroup.Group, count)
		for i := range groups {
			groups[i] = targetgroup.Group{
				ID:            fmt.Sprintf("g%02d", i),
				Timezone:      "UTC",
				Members:       []string{"p1"},
				Rules:         []targetgroup.Rule{},
				DefaultTarget: "p1",
			}
		}
		doc := routerGroupBase()
		doc.Version = 2
		doc.TargetGroups = &groups
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if _, err := ParseRouter(build(64)); err != nil {
		t.Fatalf("64 groups rejected: %v", err)
	}
	var field *RouterValidationError
	if _, err := ParseRouter(build(65)); !errors.As(err, &field) || field.Path != "target_groups" {
		t.Fatalf("65 groups: %v", err)
	}
}

func TestBuildRouterCandidatePreservesPrivateFieldsV5(t *testing.T) {
	preset := "openrouter"
	current := routerGroupBase()
	current.Version = RouterVersionCurrent
	current.Providers[0].Preset = &preset
	current.Providers[0].OpenRouterQuantizations = []string{"fp16"}
	current.Retired.Providers = []string{"old"}
	current.Links[0].Route = []routepolicy.Card{{Provider: "p1"}}
	current.Links[0].Attempts = 2
	current.Links[0].Providers = nil
	current.Links[0].Body = map[string]json.RawMessage{"seed": json.RawMessage(`9223372036854775807`)}
	raw, err := json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	current, err = ParseRouter(raw)
	if err != nil {
		t.Fatal(err)
	}

	providers := []RouterProvider{{ID: "p1", Name: "P1", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: "keep"}, Models: []RouterProviderModel{{Model: "m"}}}}
	links := []RouterLink{{ID: "build", Models: []string{"m"}, Model: "m", Route: []routepolicy.Card{{Provider: "p1"}}, Attempts: 2}}
	next, err := BuildRouterCandidate(current, current.Models, providers, links, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if next.Providers[0].Auth != current.Providers[0].Auth || !reflect.DeepEqual(next.Providers[0].OpenRouterQuantizations, []string{"fp16"}) {
		t.Fatal("lost keep credential or quantizations")
	}
	if !reflect.DeepEqual(next.Retired.Providers, []string{"old", "p2"}) {
		t.Fatalf("retirement: %#v", next.Retired.Providers)
	}
	if string(next.Links[0].Body["seed"]) != `9223372036854775807` {
		t.Fatal("lost body")
	}
	if next.Version != RouterVersionCurrent || len(next.Links[0].Route) != 1 || next.Links[0].Attempts != 2 {
		t.Fatalf("v5 route lost: %+v", next.Links[0])
	}
}
