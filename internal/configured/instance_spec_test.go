package configured

import (
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
)

func instanceSpecLeaves() []InstanceLeaf {
	return []InstanceLeaf{
		{
			Upstream: Upstream{Provider: "a", Model: "m"},
			Spec:     InstanceSpec{Limit: Limit{Context: 128 * 1024, Output: 8 * 1024}},
		},
		{
			Upstream: Upstream{Provider: "b", Model: "m"},
			Spec:     InstanceSpec{Limit: Limit{Context: 64 * 1024, Output: 32 * 1024}, Tools: true},
		},
	}
}

func TestAdvertisedCapabilitiesReachabilityAndImageCeiling(t *testing.T) {
	for _, api := range []string{"openai-compatible", "openai-responses", "anthropic-messages", "gemini", "ollama", "system-one"} {
		t.Run(api, func(t *testing.T) {
			in := GraphInput{Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
				Providers: []ProviderSpec{
					{ID: "a", Name: "a", API: api, BaseURL: "https://a.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "CAP_A"},
						Models: map[string]ModelSpec{"m": {WireModel: "m", Limit: Limit{100, 10}, ImageSetting: credentials.ImageSetting(nil, &credentials.RouterInstanceSpec{Images: specBool(true)}), Spec: &InstanceSpec{Limit: Limit{100, 10}, Tools: true, Images: true, Reasoning: true}}}},
					{ID: "unused", Name: "unused", API: "openai-compatible", BaseURL: "https://unused.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "CAP_B"},
						Models: map[string]ModelSpec{"m": {WireModel: "m", Limit: Limit{100, 10}, Spec: &InstanceSpec{Limit: Limit{100, 10}}}}},
				},
				Endpoints: []EndpointSpec{{ID: "route", Model: "m", Models: []string{"m"}, Limit: Limit{100, 10}, Attempts: 1, Route: []routepolicy.Card{{Provider: "a"}}}},
			}
			g, err := CompileGraph(in)
			if err != nil {
				t.Fatal(err)
			}
			spec, ok := g.AdvertisedSpec("route")
			if !ok || !spec.Tools || !spec.Reasoning || spec.Images != (api != "ollama" && api != "system-one") {
				t.Fatalf("advertisement includes an unrelated provider or wrong ceiling: %+v", spec)
			}
			// The second reachable candidate participates even with attempts=1.
			in.Endpoints[0].Route = append(in.Endpoints[0].Route, routepolicy.Card{Provider: "unused"})
			g, err = CompileGraph(in)
			if err != nil {
				t.Fatal(err)
			}
			spec, _ = g.AdvertisedSpec("route")
			if spec.Tools || spec.Images || spec.Reasoning {
				t.Fatalf("later candidate ignored: %+v", spec)
			}
		})
	}
}

// The max aggregate is a range: it may show 128k context and 32k output, but
// the leaves still decide whether one request fits on one instance.
func TestAggregateSpecsMinMaxAreSeparateRanges(t *testing.T) {
	leaves := instanceSpecLeaves()
	maxSpec, ok := AggregateSpecs(routepolicy.SpecModeMax, leaves)
	if !ok {
		t.Fatal("max aggregate must be available")
	}
	if maxSpec.Limit != (Limit{Context: 128 * 1024, Output: 32 * 1024}) || !maxSpec.Tools || maxSpec.Images {
		t.Fatalf("max: %+v", maxSpec)
	}
	minSpec, ok := AggregateSpecs(routepolicy.SpecModeMin, leaves)
	if !ok {
		t.Fatal("min aggregate must be available")
	}
	if minSpec.Limit != (Limit{Context: 64 * 1024, Output: 8 * 1024}) || minSpec.Tools || minSpec.Images {
		t.Fatalf("min: %+v", minSpec)
	}
	// Aggregation copies only: each leaf keeps its own real capacity.
	if leaves[0].Spec.Limit.Context != 128*1024 || leaves[1].Spec.Tools != true {
		t.Fatalf("leaves changed: %+v", leaves)
	}
	if leaves[0].Spec.Tools {
		t.Fatal("the smaller instance must not gain tools by aggregation")
	}
}

func TestAggregateSpecsEmptyAndLegacyUnavailable(t *testing.T) {
	if _, ok := AggregateSpecs(routepolicy.SpecModeMin, nil); ok {
		t.Fatal("empty min set must be unavailable")
	}
	if _, ok := AggregateSpecs(routepolicy.SpecModeMax, []InstanceLeaf{}); ok {
		t.Fatal("empty max set must be unavailable")
	}
	if _, ok := AggregateSpecs(routepolicy.SpecModeLegacy, instanceSpecLeaves()); ok {
		t.Fatal("legacy aggregation is owned by the link and must not use this path")
	}
	if _, ok := AggregateSpecs(routepolicy.SpecMode("weighted"), instanceSpecLeaves()); ok {
		t.Fatal("unknown mode must be unavailable")
	}
}

func TestAggregateSpecsCapabilities(t *testing.T) {
	leaves := []InstanceLeaf{
		{Spec: InstanceSpec{Limit: Limit{Context: 100, Output: 10}, Tools: true}},
		{Spec: InstanceSpec{Limit: Limit{Context: 200, Output: 20}, Images: true}},
	}
	minSpec, ok := AggregateSpecs(routepolicy.SpecModeMin, leaves)
	if !ok || minSpec.Tools || minSpec.Images {
		t.Fatalf("min capabilities must intersect: %+v", minSpec)
	}
	maxSpec, ok := AggregateSpecs(routepolicy.SpecModeMax, leaves)
	if !ok || !maxSpec.Tools || !maxSpec.Images {
		t.Fatalf("max capabilities must union: %+v", maxSpec)
	}
	if maxSpec.Limit.Output > maxSpec.Limit.Context {
		t.Fatalf("aggregate limits: %+v", maxSpec.Limit)
	}
	reasoning := []InstanceLeaf{
		{Spec: InstanceSpec{Limit: Limit{Context: 100, Output: 10}, Reasoning: true}},
		{Spec: InstanceSpec{Limit: Limit{Context: 200, Output: 20}}},
	}
	if minSpec, ok := AggregateSpecs(routepolicy.SpecModeMin, reasoning); !ok || minSpec.Reasoning {
		t.Fatalf("min reasoning must intersect: %+v", minSpec)
	}
	if maxSpec, ok := AggregateSpecs(routepolicy.SpecModeMax, reasoning); !ok || !maxSpec.Reasoning {
		t.Fatalf("max reasoning must union: %+v", maxSpec)
	}
}

func TestAdvertisedSpecAggregatesCapabilities(t *testing.T) {
	in := GraphInput{Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Providers: []ProviderSpec{
			{ID: "a", Name: "a", API: "openai-compatible", BaseURL: "https://a.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "ADVERT_A"},
				Models: map[string]ModelSpec{
					"m1": {WireModel: "m1", Limit: Limit{100, 10}, ImageSetting: credentials.ImageSetting(nil, &credentials.RouterInstanceSpec{Images: specBool(true)}), Spec: &InstanceSpec{Limit: Limit{100, 10}, Tools: true, Images: true, Reasoning: true}},
				}},
			{ID: "b", Name: "b", API: "openai-compatible", BaseURL: "https://b.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "ADVERT_B"},
				Models: map[string]ModelSpec{
					"m1": {WireModel: "m1", Limit: Limit{200, 20}, Spec: &InstanceSpec{Limit: Limit{200, 20}, Reasoning: true}},
				}},
		},
		Endpoints: []EndpointSpec{
			{ID: "min-route", Model: "m1", Models: []string{"m1"}, Attempts: 1, SpecMode: routepolicy.SpecModeMin, Limit: Limit{100, 10},
				Route: []routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}},
			{ID: "max-route", Model: "m1", Models: []string{"m1"}, Attempts: 1, SpecMode: routepolicy.SpecModeMax, Limit: Limit{200, 20},
				Route: []routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}},
			{ID: "legacy", Default: "a", Model: "m1", Models: []string{"m1"}, Attempts: 1, Limit: Limit{150, 15},
				Upstreams: []Upstream{{Provider: "a", Model: "m1"}}},
			{ID: "empty", Limit: Limit{5, 1}},
		}}
	g, err := CompileGraph(in)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	minSpec, ok := g.AdvertisedSpec("min-route")
	if !ok || minSpec.Tools || !minSpec.Reasoning || minSpec.Images || minSpec.Limit != (Limit{100, 10}) {
		t.Fatalf("min advertised: %+v", minSpec)
	}
	maxSpec, ok := g.AdvertisedSpec("max-route")
	if !ok || !maxSpec.Tools || !maxSpec.Reasoning || !maxSpec.Images || maxSpec.Limit != (Limit{200, 20}) {
		t.Fatalf("max advertised: %+v", maxSpec)
	}
	// The legacy endpoint intersects its complete candidate set and keeps its
	// published numeric bound, independently of attempts and health.
	legacy, ok := g.AdvertisedSpec("legacy")
	if !ok || legacy.Tools || !legacy.Reasoning || legacy.Images || legacy.Limit != (Limit{150, 15}) {
		t.Fatalf("legacy advertised: %+v", legacy)
	}
	empty, ok := g.AdvertisedSpec("empty")
	if !ok || empty.Tools || empty.Images || empty.Reasoning || empty.Limit != (Limit{5, 1}) {
		t.Fatalf("empty advertised: %+v", empty)
	}
	if _, ok := g.AdvertisedSpec("missing"); ok {
		t.Fatal("unknown endpoint must not advertise")
	}
}

func specBool(v bool) *bool { return &v }

// The verified upstream answer is the single source for following instances:
// it reaches route capabilities, per-instance specs and min/max advertisement,
// while an explicit user answer always wins and unknown stays off.
func TestGraphImageEvidenceResolvesFollowingInstances(t *testing.T) {
	yes, no := true, false
	onSetting := credentials.ImageSetting(nil, &credentials.RouterInstanceSpec{Images: &yes})
	offSetting := credentials.ImageSetting(nil, &credentials.RouterInstanceSpec{Images: &no})
	evidence := func(providerID, wire string) *bool {
		switch {
		case providerID == "a" && wire == "vendor/shared":
			return &yes
		case providerID == "b" && wire == "vendor/shared":
			return &no
		default:
			return nil
		}
	}
	in := GraphInput{Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", ImageEvidence: evidence,
		Providers: []ProviderSpec{
			{ID: "a", Name: "a", API: "openai-compatible", BaseURL: "https://a.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "EVID_A"},
				Models: map[string]ModelSpec{
					"m":       {WireModel: "vendor/shared", Limit: Limit{100, 10}, Spec: &InstanceSpec{Limit: Limit{100, 10}, Tools: true}},
					"on":      {WireModel: "vendor/other", Limit: Limit{100, 10}, ImageSetting: onSetting, Spec: &InstanceSpec{Limit: Limit{100, 10}, Tools: true, Images: true}},
					"off":     {WireModel: "vendor/shared", Limit: Limit{100, 10}, ImageSetting: offSetting, Spec: &InstanceSpec{Limit: Limit{100, 10}, Tools: true, Images: false}},
					"unknown": {WireModel: "vendor/unknown", Limit: Limit{100, 10}, Spec: &InstanceSpec{Limit: Limit{100, 10}, Tools: true}},
					// A static catalog-looking member is not a verified upstream answer.
					"catalog": {WireModel: "vendor/catalog", Limit: Limit{100, 10}, Spec: &InstanceSpec{Limit: Limit{100, 10}, Tools: true, Images: true}},
				}},
			{ID: "b", Name: "b", API: "openai-compatible", BaseURL: "https://b.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "EVID_B"},
				Models: map[string]ModelSpec{
					"m": {WireModel: "vendor/shared", Limit: Limit{200, 20}, Spec: &InstanceSpec{Limit: Limit{200, 20}, Tools: true}},
				}},
		},
		Endpoints: []EndpointSpec{
			{ID: "max", Model: "m", Models: []string{"m"}, Attempts: 1, SpecMode: routepolicy.SpecModeMax, Limit: Limit{200, 20},
				Route: []routepolicy.Card{{Provider: "a", Model: "m"}, {Provider: "b", Model: "m"}}},
			{ID: "min", Model: "m", Models: []string{"m"}, Attempts: 1, SpecMode: routepolicy.SpecModeMin, Limit: Limit{100, 10},
				Route: []routepolicy.Card{{Provider: "a", Model: "m"}, {Provider: "b", Model: "m"}}},
			{ID: "list", Model: "m", Models: []string{"m", "on", "off", "unknown", "catalog"}, Attempts: 1, SpecMode: routepolicy.SpecModeMax, Limit: Limit{100, 10},
				Route: []routepolicy.Card{{Provider: "a", Model: "m"}, {Provider: "a", Model: "on"}, {Provider: "a", Model: "off"}, {Provider: "a", Model: "unknown"}, {Provider: "a", Model: "catalog"}}},
		}}
	g, err := CompileGraph(in)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	for _, tc := range []struct {
		provider, model string
		want            bool
	}{
		{"a", "m", true},        // follows verified upstream true
		{"b", "m", false},       // follows verified upstream false
		{"a", "on", true},       // explicit on wins even with unknown upstream
		{"a", "off", false},     // explicit off wins over verified upstream true
		{"a", "unknown", false}, // no explicit answer and no evidence
		{"a", "catalog", false}, // a static catalog member is not verified evidence
	} {
		route, err := g.RouteModel("list", tc.provider, tc.model)
		if err != nil || route.Capabilities == nil || route.Capabilities.Images != tc.want {
			t.Fatalf("%s/%s route images=%+v err=%v", tc.provider, tc.model, route.Capabilities, err)
		}
		spec, ok := g.InstanceModelSpec(tc.provider, tc.model)
		if !ok || spec.Images != tc.want {
			t.Fatalf("%s/%s instance images=%+v", tc.provider, tc.model, spec)
		}
	}
	maxSpec, ok := g.AdvertisedSpec("max")
	if !ok || !maxSpec.Images {
		t.Fatalf("max advertisement must union verified support: %+v", maxSpec)
	}
	minSpec, ok := g.AdvertisedSpec("min")
	if !ok || minSpec.Images {
		t.Fatalf("min advertisement must intersect verified support: %+v", minSpec)
	}
}
