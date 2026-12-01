package credentials

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"

	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

func instanceCandidateBase(t *testing.T) RouterDocument {
	t.Helper()
	preset := "deepseek"
	return RouterDocument{
		Version: RouterVersionCurrent,
		Models: []RouterModel{
			{ID: "m1", ContextLimit: 100, OutputLimit: 10},
			{ID: "m2", ContextLimit: 200, OutputLimit: 20},
		},
		Providers: []RouterProvider{
			{ID: "p1", Preset: &preset, Protocol: protocol.OpenAIChat,
				Auth:   RouterAuth{Type: AuthTypeAPI, Key: "FAKE_ONLY"},
				Models: []RouterProviderModel{{Model: "m1"}, {Model: "m2"}}},
			{ID: "p2", Preset: &preset, Protocol: protocol.OpenAIChat,
				Auth:   RouterAuth{Type: AuthTypeAPI, Key: "FAKE_ONLY"},
				Models: []RouterProviderModel{{Model: "m1"}}},
		},
		Groups: []routepolicy.Group{
			{ID: "legacy", Kind: routepolicy.KindFailover,
				Members: []routepolicy.Card{{Provider: "p1"}, {Provider: "p2"}}},
		},
		Links: []RouterLink{{
			ID: "build", Models: []string{"m1", "m2"}, Model: "m1",
			Route: []routepolicy.Card{{Group: "legacy"}}, Attempts: 2,
		}},
		Retired: RouterRetired{Providers: []string{}},
	}
}

func instanceModelSpec(t *testing.T, doc RouterDocument, providerID, modelID string) *RouterInstanceSpec {
	t.Helper()
	for _, p := range doc.Providers {
		if p.ID != providerID {
			continue
		}
		for _, m := range p.Models {
			if m.Model == modelID {
				return m.Spec
			}
		}
	}
	t.Fatalf("model %s/%s missing", providerID, modelID)
	return nil
}

func TestBuildRouterCandidateLegacyStaysV6(t *testing.T) {
	current := instanceCandidateBase(t)
	next, err := BuildRouterCandidate(current, current.Models, current.Providers, current.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	if next.Version != RouterVersionCurrent {
		t.Fatalf("unrelated legacy save changed version to %d", next.Version)
	}
	for _, g := range next.Groups {
		if g.SpecMode != routepolicy.SpecModeLegacy {
			t.Fatalf("legacy group became %q", g.SpecMode)
		}
	}
	for _, l := range next.Links {
		if l.SpecMode != routepolicy.SpecModeLegacy {
			t.Fatalf("legacy link became %q", l.SpecMode)
		}
	}
	for _, p := range next.Providers {
		for _, m := range p.Models {
			if m.Spec != nil {
				t.Fatalf("legacy instance %s/%s gained a spec", p.ID, m.Model)
			}
		}
	}
}

func TestBuildRouterCandidateConvertsAndMaterializes(t *testing.T) {
	current := instanceCandidateBase(t)
	groups := []routepolicy.Group{
		{ID: "legacy", Kind: routepolicy.KindFailover,
			Members: []routepolicy.Card{{Provider: "p1"}, {Provider: "p2"}}},
		{ID: "instances", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMin,
			Members: []routepolicy.Card{{Provider: "p1", Model: "m1"}, {Provider: "p2", Model: "m1"}}},
	}
	links := []RouterLink{{
		ID: "build", Models: []string{"m1", "m2"}, Model: "m1", SpecMode: routepolicy.SpecModeMin,
		Route: []routepolicy.Card{{Group: "instances"}}, Attempts: 2,
	}}
	next, err := BuildRouterCandidate(current, current.Models, current.Providers, links, nil, &groups, nil)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	if next.Version != RouterVersionInstances {
		t.Fatalf("version: %d", next.Version)
	}
	if next.Links[0].SpecMode != routepolicy.SpecModeMin || next.Groups[1].SpecMode != routepolicy.SpecModeMin {
		t.Fatalf("modes: %+v %+v", next.Links[0], next.Groups[1])
	}
	for _, pair := range [][2]string{{"p1", "m1"}, {"p2", "m1"}} {
		spec := instanceModelSpec(t, next, pair[0], pair[1])
		if spec == nil || spec.ContextLimit != 100 || spec.OutputLimit != 10 || !spec.Tools || spec.Images != nil {
			t.Fatalf("materialized %s/%s: %+v", pair[0], pair[1], spec)
		}
	}
	if spec := instanceModelSpec(t, next, "p1", "m2"); spec != nil {
		t.Fatalf("unreachable instance gained a spec: %+v", spec)
	}
	if next.Groups[0].SpecMode != routepolicy.SpecModeLegacy {
		t.Fatal("unrelated legacy group was converted")
	}
	raw, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	again, err := ParseRouter(raw)
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	if !reflect.DeepEqual(next, again) {
		t.Fatal("candidate round trip changed the document")
	}

	// The materialized spec is independent of the global model from now on.
	next.Models[0].ContextLimit = 999999
	next.Models[0].OutputLimit = 999
	spec, ok := next.EffectiveInstanceSpec("p1", "m1")
	if !ok || spec.ContextLimit != 100 || spec.OutputLimit != 10 {
		t.Fatalf("materialized spec followed the global model: %+v", spec)
	}
}

func TestMaterializingRouteKeepsImagesUnsetAfterReparse(t *testing.T) {
	for _, tc := range []struct {
		name             string
		global, declared *bool
		want             bool
	}{
		{name: "global on", global: capabilityBool(true), want: true},
		// The imported catalog snapshot is display-only for images and never
		// becomes a manual instance declaration.
		{name: "catalog on", declared: capabilityBool(true)},
		{name: "catalog off", declared: capabilityBool(false)},
		{name: "global veto", global: capabilityBool(false), declared: capabilityBool(true)},
		{name: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roundTrip := func(doc RouterDocument) RouterDocument {
				t.Helper()
				raw, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				return parseRouterFixture(t, string(raw))
			}
			current := instanceCandidateBase(t)
			current.Models[0].Capabilities = &CapabilityValues{Images: tc.global}
			current.Providers[0].Models[0].DeclaredCapabilities = &CapabilityValues{Images: tc.declared}
			current = roundTrip(current)
			before, _ := current.EffectiveInstanceSpec("p1", "m1")
			links := []RouterLink{{ID: "build", Models: []string{"m1"}, Model: "m1", SpecMode: routepolicy.SpecModeMin,
				Route: []routepolicy.Card{{Provider: "p1", Model: "m1"}}, Attempts: 2}}
			next, err := BuildRouterCandidate(current, current.Models, current.Providers, links, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			next = roundTrip(next)
			after, _ := next.EffectiveInstanceSpec("p1", "m1")
			spec := instanceModelSpec(t, next, "p1", "m1")
			if before.Images != tc.want || after.Images != tc.want || spec == nil || spec.Images != nil {
				t.Fatalf("images before=%v after=%v, materialized spec=%+v", before.Images, after.Images, spec)
			}
		})
	}
}

func TestCatalogImportInputCapKeepsImagesUnsetAfterParse(t *testing.T) {
	raw, err := os.ReadFile("../../tests/fixtures/image-capability-import-specs.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Global, Declared, Spec json.RawMessage }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for i, tc := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			config := `{"version":%d,"models":[{"id":"saved","context_limit":1000,"output_limit":100,"capabilities":{"images":%s}}],
				"providers":[{"id":"p","preset":null,"base_url":"http://127.0.0.1:19001/v1","protocol":"openai-chat","auth":{"type":"api","key":"FAKE_ONLY"},
				"models":[{"model":"saved","upstream":"vendor/new","declared_capabilities":{"images":%s}%s}]}],"links":[],"retired":{"providers":[]}}`
			before := parseRouterFixture(t, fmt.Sprintf(config, RouterVersionCurrent, tc.Global, tc.Declared, ""))
			after := parseRouterFixture(t, fmt.Sprintf(config, RouterVersionInstances, tc.Global, tc.Declared, `,"spec":`+string(tc.Spec)))
			old, oldOK := before.EffectiveInstanceSpec("p", "saved")
			got, gotOK := after.EffectiveInstanceSpec("p", "saved")
			if !oldOK || !gotOK || old.Images != got.Images || got.InputLimit == nil || *got.InputLimit != 500 {
				t.Fatalf("effective spec before=%+v after=%+v", old, got)
			}
		})
	}
}

func TestBuildRouterCandidateNewInstanceScopesDefaultMin(t *testing.T) {
	current := instanceCandidateBase(t)
	groups := append(current.Groups,
		routepolicy.Group{ID: "fresh", Kind: routepolicy.KindFailover,
			Members: []routepolicy.Card{{Provider: "p1", Model: "m1"}, {Provider: "p1", Model: "m2"}}})
	links := append(current.Links,
		RouterLink{ID: "fresh", Models: []string{"m1"}, Model: "m1",
			Route: []routepolicy.Card{{Group: "fresh"}}, Attempts: 2})
	next, err := BuildRouterCandidate(current, current.Models, current.Providers, links, nil, &groups, nil)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	if next.Version != RouterVersionInstances {
		t.Fatalf("version: %d", next.Version)
	}
	if next.Groups[1].SpecMode != routepolicy.SpecModeMin || next.Links[1].SpecMode != routepolicy.SpecModeMin {
		t.Fatalf("defaults: group=%q link=%q", next.Groups[1].SpecMode, next.Links[1].SpecMode)
	}
	for _, model := range []string{"m1", "m2"} {
		if spec := instanceModelSpec(t, next, "p1", model); spec == nil {
			t.Fatalf("new instance %s was not materialized", model)
		}
	}
	if next.Groups[0].SpecMode != routepolicy.SpecModeLegacy || next.Links[0].SpecMode != routepolicy.SpecModeLegacy {
		t.Fatal("existing legacy scopes were converted")
	}
}

func TestBuildRouterCandidateKeepsSpecsByInstanceIdentity(t *testing.T) {
	current := instanceCandidateBase(t)
	current.Version = RouterVersionInstances
	current.Providers[0].Models[0].Spec = &RouterInstanceSpec{ContextLimit: 1000, OutputLimit: 100, Tools: true}
	current.Providers[0].Models[1].Spec = &RouterInstanceSpec{ContextLimit: 2000, OutputLimit: 200}
	preset := "deepseek"
	providers := []RouterProvider{
		{ID: "p1", Name: "Renamed", Preset: &preset, Protocol: protocol.OpenAIChat,
			Auth: RouterAuth{Type: "keep"},
			// Reordered and the specs are omitted by an older wire caller.
			Models: []RouterProviderModel{{Model: "m2"}, {Model: "m1"}}},
		{ID: "p2", Preset: &preset, Protocol: protocol.OpenAIChat,
			Auth: RouterAuth{Type: "keep"}, Models: []RouterProviderModel{{Model: "m1"}}},
	}
	next, err := BuildRouterCandidate(current, current.Models, providers, current.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	if next.Version != RouterVersionInstances {
		t.Fatalf("a saved v7 document must stay v7: %d", next.Version)
	}
	if got := instanceModelSpec(t, next, "p1", "m1"); got == nil || got.ContextLimit != 1000 || got.OutputLimit != 100 {
		t.Fatalf("m1 spec: %+v", got)
	}
	if got := instanceModelSpec(t, next, "p1", "m2"); got == nil || got.ContextLimit != 2000 || got.OutputLimit != 200 {
		t.Fatalf("m2 spec moved or lost: %+v", got)
	}
	if got := instanceModelSpec(t, next, "p2", "m1"); got != nil {
		t.Fatalf("an unrelated provider inherited a spec: %+v", got)
	}

	// An explicit replacement wins over the saved value.
	providers[0].Models[1].Spec = &RouterInstanceSpec{ContextLimit: 5000, OutputLimit: 500}
	next, err = BuildRouterCandidate(current, current.Models, providers, current.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	if got := instanceModelSpec(t, next, "p1", "m1"); got == nil || got.ContextLimit != 5000 || got.OutputLimit != 500 {
		t.Fatalf("explicit spec: %+v", got)
	}
}

func TestBuildRouterCandidateRejectsLegacyCardInInstanceRoute(t *testing.T) {
	current := instanceCandidateBase(t)
	links := []RouterLink{{
		ID: "build", Models: []string{"m1", "m2"}, Model: "m1", SpecMode: routepolicy.SpecModeMin,
		Route: []routepolicy.Card{{Provider: "p1"}}, Attempts: 2,
	}}
	_, err := BuildRouterCandidate(current, current.Models, current.Providers, links, nil, nil, nil)
	assertRouterPathReason(t, err, "links[0].route[0]", "instance card requires a model")
}

func TestWriteRouterV7RoundTrip(t *testing.T) {
	doc := parseRouterFixture(t, routerV7Mixed)
	path := t.TempDir() + "/router.json"
	if _, err := WriteRouter(path, doc); err != nil {
		t.Fatalf("write: %v", err)
	}
	loaded, err := ReadRouter(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !reflect.DeepEqual(doc, loaded) {
		t.Fatal("v7 document changed across the private write boundary")
	}
}

func TestConvertRouterToV6RejectsV7(t *testing.T) {
	_, err := ConvertRouterToV6(parseRouterFixture(t, routerV7Minimal))
	assertRouterPathReason(t, err, "version", "requires version 5")
}
