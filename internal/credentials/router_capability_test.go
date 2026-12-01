package credentials

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"sluice/internal/routepolicy"
)

func capabilityBool(value bool) *bool { return &value }

func TestEffectiveInstanceSpecCapabilityPrecedence(t *testing.T) {
	enabled, disabled := capabilityBool(true), capabilityBool(false)
	doc := RouterDocument{
		Version: RouterVersionInstances,
		Models: []RouterModel{
			{ID: "closed", ContextLimit: 1000, OutputLimit: 100, Capabilities: &CapabilityValues{Tools: disabled, Images: disabled, Reasoning: disabled}},
			{ID: "open", ContextLimit: 1000, OutputLimit: 100, Capabilities: &CapabilityValues{Tools: enabled, Images: enabled, Reasoning: enabled}},
			{ID: "plain", ContextLimit: 1000, OutputLimit: 100},
			{ID: "catalog", ContextLimit: 1000, OutputLimit: 100, Capabilities: &CapabilityValues{Tools: enabled}},
			{ID: "catalog-open", ContextLimit: 1000, OutputLimit: 100},
			{ID: "wired", ContextLimit: 500, OutputLimit: 50},
		},
		Providers: []RouterProvider{{ID: "p", Models: []RouterProviderModel{
			{Model: "closed", Spec: &RouterInstanceSpec{ContextLimit: 900, OutputLimit: 90, Tools: true, Images: enabled, Reasoning: enabled}},
			{Model: "open", Spec: &RouterInstanceSpec{ContextLimit: 900, OutputLimit: 90, Tools: false, Images: disabled, Reasoning: disabled}},
			{Model: "plain", Spec: &RouterInstanceSpec{ContextLimit: 900, OutputLimit: 90}},
			{Model: "catalog", DeclaredCapabilities: &CapabilityValues{Tools: disabled, Images: enabled, Reasoning: enabled}},
			{Model: "catalog-open", DeclaredCapabilities: &CapabilityValues{Tools: enabled, Images: enabled, Reasoning: enabled}},
			{Model: "wired", DeclaredCapabilities: &CapabilityValues{Tools: disabled, Images: enabled}},
			{Model: "spec-only", Spec: &RouterInstanceSpec{ContextLimit: 900, OutputLimit: 90, Reasoning: enabled}},
		}}},
	}
	// The global false closes every instance, even an explicit instance true.
	closed, ok := doc.EffectiveInstanceSpec("p", "closed")
	if !ok || closed.Tools || closed.Images || closed.Reasoning {
		t.Fatalf("global false must win: %+v", closed)
	}
	// The instance answer wins over a global true and a catalog snapshot.
	open, ok := doc.EffectiveInstanceSpec("p", "open")
	if !ok || open.Tools || open.Images || open.Reasoning {
		t.Fatalf("instance answer must win: %+v", open)
	}
	// An older explicit spec that omits tools is an explicit false; a missing
	// images member now follows the (unknown) upstream answer.
	plain, ok := doc.EffectiveInstanceSpec("p", "plain")
	if !ok || plain.Tools || plain.Images || plain.Reasoning {
		t.Fatalf("missing spec members are explicit false: %+v", plain)
	}
	if plain.ContextLimit != 900 || plain.OutputLimit != 90 {
		t.Fatalf("explicit spec limits: %+v", plain)
	}
	// Without a spec, an explicit global true beats the fixed defaults. The
	// imported catalog snapshot is display-only and cannot open images.
	catalog, ok := doc.EffectiveInstanceSpec("p", "catalog")
	if !ok || !catalog.Tools || catalog.Images {
		t.Fatalf("global true must beat the catalog snapshot: %+v", catalog)
	}
	// The imported catalog snapshot never decides an instance image answer.
	wired, ok := doc.EffectiveInstanceSpec("p", "wired")
	if !ok || wired.Tools || wired.Images || wired.Reasoning {
		t.Fatalf("catalog snapshot below the defaults: %+v", wired)
	}
	catalogOpen, ok := doc.EffectiveInstanceSpec("p", "catalog-open")
	if !ok || !catalogOpen.Tools || catalogOpen.Images {
		t.Fatalf("catalog true must not feed the image default: %+v", catalogOpen)
	}
	specOnly, ok := doc.EffectiveInstanceSpec("p", "spec-only")
	if !ok || specOnly.ContextLimit != 900 || !specOnly.Reasoning {
		t.Fatalf("spec without a global model: %+v", specOnly)
	}
	// A legacy instance with no declaration at all keeps the fixed defaults.
	legacy := RouterDocument{Version: RouterVersionInstances, Models: []RouterModel{{ID: "m", ContextLimit: 1000, OutputLimit: 100}},
		Providers: []RouterProvider{{ID: "p", Models: []RouterProviderModel{{Model: "m"}}}}}
	effective, ok := legacy.EffectiveInstanceSpec("p", "m")
	if !ok || !effective.Tools || effective.Images || effective.Reasoning {
		t.Fatalf("legacy defaults: %+v", effective)
	}
	if _, ok := doc.EffectiveInstanceSpec("p", "missing"); ok {
		t.Fatal("unknown model must not resolve")
	}
	if _, ok := doc.EffectiveInstanceSpec("missing", "open"); ok {
		t.Fatal("unknown provider must not resolve")
	}
}

func TestCapabilitySavesDoNotMaterializeMissingSpecs(t *testing.T) {
	doc := parseRouterFixture(t, instanceDocument)
	doc.Providers[0].Models[0].Spec = nil
	doc.Models[0].Capabilities = &CapabilityValues{Images: capabilityBool(true), Reasoning: capabilityBool(true)}
	for _, tools := range []*bool{nil, capabilityBool(false), capabilityBool(true)} {
		models := slices.Clone(doc.Models)
		models[0].Capabilities = &CapabilityValues{Tools: tools, Images: capabilityBool(true), Reasoning: capabilityBool(true)}
		next, err := BuildRouterCandidate(doc, models, doc.Providers, doc.Links, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if next.Providers[0].Models[0].Spec != nil || !reflect.DeepEqual(next.Providers[0].Models[1].Spec, doc.Providers[0].Models[1].Spec) {
			t.Fatal("ordinary/global-capability save changed raw specs")
		}
	}
	// A new route selecting an already reachable group is an explicit new scope.
	links := append(slices.Clone(doc.Links), RouterLink{ID: "new", Model: "m1", Models: []string{"m1"}, SpecMode: routepolicy.SpecModeMin, Route: []routepolicy.Card{{Group: "instances"}}, Attempts: 2})
	next, err := BuildRouterCandidate(doc, doc.Models, doc.Providers, links, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	spec := next.Providers[0].Models[0].Spec
	if spec == nil || spec.ContextLimit != doc.Models[0].ContextLimit || !spec.Tools || spec.Images != nil || spec.Reasoning != nil {
		t.Fatalf("explicit selection snapshot = %+v", spec)
	}
	if doc.Providers[0].Models[0].Spec != nil {
		t.Fatal("materialization changed the input document")
	}
}

func TestParseRouterCapabilityWire(t *testing.T) {
	doc := parseRouterFixture(t, `{
	  "version": 7,
	  "models": [
	    {"id":"m","context_limit":1000,"output_limit":100,"capabilities":{"tools":null,"images":false,"reasoning":true}},
	    {"id":"plain","context_limit":1000,"output_limit":100}
	  ],
	  "providers": [
	    {"id":"p","preset":"deepseek","protocol":"openai-chat","auth":{"type":"api","key":"FAKE_ONLY"},
	     "models":[{"model":"m","spec":{"context_limit":900,"output_limit":90,"reasoning":null},"declared_capabilities":{"tools":true,"images":null,"reasoning":false}},
	               {"model":"plain"}]}
	  ],
	  "links": [], "retired": {"providers": []}
	}`)
	model := doc.Models[0]
	if model.Capabilities == nil || model.Capabilities.Tools != nil || model.Capabilities.Images == nil || *model.Capabilities.Images || model.Capabilities.Reasoning == nil || !*model.Capabilities.Reasoning {
		t.Fatalf("global capability wire: %+v", model.Capabilities)
	}
	instance := doc.Providers[0].Models[0]
	if instance.Spec == nil || instance.Spec.Reasoning != nil {
		t.Fatalf("spec reasoning null must inherit: %+v", instance.Spec)
	}
	if instance.DeclaredCapabilities == nil || instance.DeclaredCapabilities.Tools == nil || !*instance.DeclaredCapabilities.Tools || instance.DeclaredCapabilities.Images != nil || instance.DeclaredCapabilities.Reasoning == nil || *instance.DeclaredCapabilities.Reasoning {
		t.Fatalf("declared capability wire: %+v", instance.DeclaredCapabilities)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	again := parseRouterFixture(t, string(raw))
	if !reflect.DeepEqual(doc, again) {
		t.Fatal("capability round trip changed the document")
	}
	effective, ok := doc.EffectiveInstanceSpec("p", "m")
	if !ok || effective.Tools || effective.Images || !effective.Reasoning {
		t.Fatalf("effective merge: %+v", effective)
	}

	rejected := []struct{ name, document, path string }{
		{"unknown capability field", `{"version":6,"models":[{"id":"m","context_limit":1,"output_limit":1,"capabilities":{"vision":true}}],"providers":[],"links":[],"retired":{"providers":[]}}`, "router.models[0].capabilities"},
		{"null capability object", `{"version":6,"models":[{"id":"m","context_limit":1,"output_limit":1,"capabilities":null}],"providers":[],"links":[],"retired":{"providers":[]}}`, "router.models[0].capabilities"},
		{"null tools outside capability", `{"version":6,"models":[],"providers":[],"links":[],"upstream_account_exclusive":null,"retired":{"providers":[]}}`, "router.upstream_account_exclusive"},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRouter([]byte(tc.document))
			var field *RouterValidationError
			if !errors.As(err, &field) || !strings.HasPrefix(field.Path, tc.path) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

// A PUT omits the whole capability object to keep the saved declaration, while
// a provided object replaces every member at once. The plain bool spec members
// keep their existing presence rule.
func TestBuildRouterCandidateKeepsCapabilitiesByObjectPresence(t *testing.T) {
	current := instanceCandidateBase(t)
	tools, images := capabilityBool(false), capabilityBool(true)
	reasoning := capabilityBool(true)
	current.Models[0].Capabilities = &CapabilityValues{Tools: tools, Images: images, Reasoning: reasoning}
	current.Providers[0].Models[0].DeclaredCapabilities = &CapabilityValues{Images: images}
	current.Providers[0].Models[0].Spec = &RouterInstanceSpec{ContextLimit: 100, OutputLimit: 10, Tools: true, Images: images, Reasoning: reasoning}

	omittedModels := []RouterModel{{ID: "m1", ContextLimit: 100, OutputLimit: 10}, {ID: "m2", ContextLimit: 200, OutputLimit: 20}}
	omittedProviders := []RouterProvider{{
		ID: "p1", Preset: current.Providers[0].Preset, Protocol: current.Providers[0].Protocol, Auth: current.Providers[0].Auth,
		Models: []RouterProviderModel{{Model: "m1"}, {Model: "m2"}},
	}, current.Providers[1]}
	next, err := BuildRouterCandidate(current, omittedModels, omittedProviders, current.Links, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(next.Models[0].Capabilities, current.Models[0].Capabilities) || !reflect.DeepEqual(next.Providers[0].Models[0].DeclaredCapabilities, current.Providers[0].Models[0].DeclaredCapabilities) || !reflect.DeepEqual(next.Providers[0].Models[0].Spec, current.Providers[0].Models[0].Spec) {
		t.Fatalf("omitted capability objects did not keep the saved declaration: model=%+v declared=%+v spec=%+v",
			next.Models[0].Capabilities, next.Providers[0].Models[0].DeclaredCapabilities, next.Providers[0].Models[0].Spec)
	}

	replacedModels := []RouterModel{{ID: "m1", ContextLimit: 100, OutputLimit: 10, Capabilities: &CapabilityValues{Images: images}}, {ID: "m2", ContextLimit: 200, OutputLimit: 20}}
	replacedProviders := []RouterProvider{{
		ID: "p1", Preset: current.Providers[0].Preset, Protocol: current.Providers[0].Protocol, Auth: current.Providers[0].Auth,
		Models: []RouterProviderModel{{Model: "m1", DeclaredCapabilities: &CapabilityValues{Reasoning: reasoning}}, {Model: "m2"}},
	}, current.Providers[1]}
	next, err = BuildRouterCandidate(current, replacedModels, replacedProviders, current.Links, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := next.Models[0].Capabilities; got == nil || got.Images == nil || !*got.Images || got.Tools != nil || got.Reasoning != nil {
		t.Fatalf("provided global object must replace every member: %+v", got)
	}
	if got := next.Providers[0].Models[0].DeclaredCapabilities; got == nil || got.Reasoning == nil || !*got.Reasoning || got.Tools != nil || got.Images != nil {
		t.Fatalf("provided catalog object must replace every member: %+v", got)
	}
}

func TestImageCapabilityPrecedenceIncludesRefreshedUpstream(t *testing.T) {
	on, off := capabilityBool(true), capabilityBool(false)
	cases := []struct {
		name     string
		global   *bool
		spec     *RouterInstanceSpec
		upstream *bool
		want     bool
	}{
		{"global false closes upstream", off, &RouterInstanceSpec{Images: on}, on, false},
		{"explicit instance wins over upstream", nil, &RouterInstanceSpec{Images: on}, off, true},
		{"explicit instance false wins over upstream true", on, &RouterInstanceSpec{Images: off}, on, false},
		{"global true wins over upstream false", on, nil, off, true},
		{"absent instance member follows upstream", nil, &RouterInstanceSpec{}, on, true},
		{"everything unknown follows the default", nil, nil, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setting := ImageSetting(&CapabilityValues{Images: tc.global}, tc.spec)
			if got := setting.Resolve(tc.upstream); got != tc.want {
				t.Fatalf("images = %v, want %v", got, tc.want)
			}
			// The static fallback is the fixed unsupported default. It never
			// substitutes the imported catalog snapshot for an absent answer.
			fallbackWant := tc.want
			if setting == imageFollowsUpstream && tc.upstream == nil {
				fallbackWant = false
			}
			if got := setting.ResolveWithFallback(tc.upstream, false); got != fallbackWant {
				t.Fatalf("images with fixed fallback = %v, want %v", got, fallbackWant)
			}
		})
	}
	if got := ImageSetting(nil, nil).ResolveWithFallback(nil, true); !got {
		t.Fatal("the caller's explicit fixed fallback must apply when upstream is unknown")
	}
}
