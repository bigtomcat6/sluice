package app

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/capacity"
	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

const routerViewLimitsDocument = `{"version":5,"models":[{"id":"glm-5-3-flash-0d8724178b","context_limit":1000,"output_limit":200},{"id":"plain-model","context_limit":500,"output_limit":100}],"providers":[{"id":"limited","name":"Limited","preset":null,"base_url":"http://127.0.0.1:19001/v1","auth":{"type":"api","key":"SYNTH_LIMITS_KEY"},"limits":{"concurrency":2,"rates":[{"unit":"requests","per":"minute","limit":60},{"unit":"tokens","per":"second","limit":1000000000}]},"models":[{"model":"glm-5-3-flash-0d8724178b","upstream":"GLM-5.3-Flash","limits":{"concurrency":8,"rates":[{"unit":"tokens","per":"minute","limit":4000000}]}},{"model":"plain-model"}]},{"id":"plain","name":"Plain","preset":null,"base_url":"http://127.0.0.1:19002/v1","auth":{"type":"env","env":"SYNTH_LIMITS_ENV"},"models":[{"model":"plain-model"}]}],"links":[{"id":"build","models":["glm-5-3-flash-0d8724178b","plain-model"],"model":"glm-5-3-flash-0d8724178b","route":[{"provider":"limited"}],"attempts":2}],"retired":{"providers":[]}}`

// TestRouterViewCarriesLimits catches a compiler that drops stored limits before
// the graph, or attaches a model scope by upstream wire name instead of the
// public model ID. Expectations are hand-written literals, not derived through
// the same conversion.
func TestRouterViewCarriesLimits(t *testing.T) {
	root := t.TempDir()
	isolateTestHome(t, root)
	state := filepath.Join(root, "state")
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	doc, err := credentials.ParseRouter([]byte(routerViewLimitsDocument))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := credentials.WriteRouter(filepath.Join(state, "router.json"), doc); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	view, err := routerView(cfg, state, catalog.Builtins())
	if err != nil {
		t.Fatal(err)
	}

	limited, ok := view.Graph().Provider("limited")
	if !ok {
		t.Fatal("limited provider missing")
	}
	wantProvider := capacity.Limits{
		Concurrency: 2,
		Rates: []capacity.Rate{
			{Unit: capacity.UnitRequests, Per: capacity.PerMinute, Limit: 60},
			{Unit: capacity.UnitTokens, Per: capacity.PerSecond, Limit: 1000000000},
		},
	}
	if !reflect.DeepEqual(limited.Capacity, wantProvider) {
		t.Fatalf("provider capacity = %#v, want %#v", limited.Capacity, wantProvider)
	}
	wantModel := capacity.Limits{
		Concurrency: 8,
		Rates:       []capacity.Rate{{Unit: capacity.UnitTokens, Per: capacity.PerMinute, Limit: 4000000}},
	}
	if model := limited.Models["glm-5-3-flash-0d8724178b"]; !reflect.DeepEqual(model.Capacity, wantModel) || model.WireModel != "GLM-5.3-Flash" {
		t.Fatalf("model capacity = %#v wire = %q, want %#v", model.Capacity, model.WireModel, wantModel)
	}
	if model := limited.Models["plain-model"]; !model.Capacity.IsZero() {
		t.Fatalf("unlimited model carried %#v", model.Capacity)
	}
	plain, ok := view.Graph().Provider("plain")
	if !ok || !plain.Capacity.IsZero() {
		t.Fatalf("unlimited provider carried %#v", plain.Capacity)
	}

	// A returned provider copy owns its rate slice: mutation cannot reach the
	// published graph, and a fresh copy keeps the declaration.
	limited.Capacity.Rates[0].Limit = 9
	again, ok := view.Graph().Provider("limited")
	if !ok || !reflect.DeepEqual(again.Capacity, wantProvider) {
		t.Fatalf("view capacity aliased a returned copy: %#v", again.Capacity)
	}
}

// TestRouterViewResolvesZroPreset proves the built-in Zro preset compiles
// through the same template path as the other presets: the account inherits the
// template base URL, wire model, reasoning field and thinking style, while the
// route limit still comes from the saved global model, never from the
// advertisement-only preset limit.
func TestRouterViewResolvesZroPreset(t *testing.T) {
	root := t.TempDir()
	isolateTestHome(t, root)
	state := filepath.Join(root, "state")
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	preset := "zro"
	doc := credentials.RouterDocument{
		Version: credentials.RouterVersionCurrent,
		Models:  []credentials.RouterModel{{ID: catalog.PublicModel, ContextLimit: 1_000_000, OutputLimit: 384_000}},
		Providers: []credentials.RouterProvider{{
			ID: "zro-account", Name: "Zro", Preset: &preset, Protocol: protocol.OpenAIChat,
			Auth:   credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "ZRO_SYNTHETIC_KEY"},
			Models: []credentials.RouterProviderModel{{Model: catalog.PublicModel}},
		}},
		Links:   []credentials.RouterLink{{ID: "build", Models: []string{catalog.PublicModel}, Model: catalog.PublicModel, Route: []routepolicy.Card{{Provider: "zro-account"}}, Attempts: 2}},
		Retired: credentials.RouterRetired{Providers: []string{}},
	}
	if _, err := credentials.WriteRouter(filepath.Join(state, "router.json"), doc); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	view, err := routerView(cfg, state, catalog.Builtins())
	if err != nil {
		t.Fatal(err)
	}
	p, ok := view.Graph().Provider("zro-account")
	if !ok || p.TemplateID != "zro" || p.BaseURL != "https://zro.moonmath.ai/v1" || p.ReasoningField != "reasoning_content" || p.ThinkingStyle != "" || len(p.Headers) != 0 || len(p.Body) != 0 {
		t.Fatalf("zro provider = %+v, want the frozen template identity", p)
	}
	route, err := view.Graph().Route("build", "zro-account")
	if err != nil || route.TemplateID != "zro" || route.UpstreamModel != "deepseek-v4.1-flash" || route.Limit != (configured.Limit{Context: 1_000_000, Output: 384_000}) {
		t.Fatalf("zro route = %+v err = %v, want the template wire model and the saved global limit", route, err)
	}
}

// TestRouterViewResolvesDocsOnlyPresets proves the customer presets compile
// through the same template path as Zro: the account inherits the template base
// URL, wire model, headers and reasoning field, while the route limit still
// comes from the saved global model, never from the advertisement-only preset
// limit. Rate Cloud docs publish no per-model context/output ceiling, so its
// preset keeps the catalog minimum; OpenScale's and OpenKodo's documented
// limits are exact.
func TestRouterViewResolvesDocsOnlyPresets(t *testing.T) {
	for _, tc := range []struct {
		preset     string
		providerID string
		name       string
		base       string
		wire       string
		headers    map[string]string
	}{
		{"ratecloud", "ratecloud-account", "Rate Cloud", "https://llm.rate-cloud.com/v1", "deepseek-v4.1-flash", nil},
		{"openscale", "openscale-account", "OpenScale", "https://api.openscale.so/v1", "deepseek/deepseek-v4.1-flash", map[string]string{"X-Wait-For-Slot": "false"}},
		{"openkodo", "openkodo-account", "OpenKodo", "https://api.openkodo.dev/v1", "deepseek-v4.1-flash-1017", nil},
	} {
		t.Run(tc.preset, func(t *testing.T) {
			root := t.TempDir()
			isolateTestHome(t, root)
			state := filepath.Join(root, "state")
			if err := os.Mkdir(state, 0700); err != nil {
				t.Fatal(err)
			}
			preset := tc.preset
			doc := credentials.RouterDocument{
				Version: credentials.RouterVersionCurrent,
				Models:  []credentials.RouterModel{{ID: catalog.PublicModel, ContextLimit: 1_000_000, OutputLimit: 384_000}},
				Providers: []credentials.RouterProvider{{
					ID: tc.providerID, Name: tc.name, Preset: &preset, Protocol: protocol.OpenAIChat,
					Auth:   credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "SYNTHETIC_" + strings.ToUpper(tc.preset) + "_KEY"},
					Models: []credentials.RouterProviderModel{{Model: catalog.PublicModel, Upstream: tc.wire}},
				}},
				Links:   []credentials.RouterLink{{ID: "build", Models: []string{catalog.PublicModel}, Model: catalog.PublicModel, Route: []routepolicy.Card{{Provider: tc.providerID}}, Attempts: 2}},
				Retired: credentials.RouterRetired{Providers: []string{}},
			}
			if _, err := credentials.WriteRouter(filepath.Join(state, "router.json"), doc); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.ParseLoaded([]byte(c1Server))
			if err != nil {
				t.Fatal(err)
			}
			view, err := routerView(cfg, state, catalog.Builtins())
			if err != nil {
				t.Fatal(err)
			}
			p, ok := view.Graph().Provider(tc.providerID)
			if !ok || p.TemplateID != tc.preset || p.BaseURL != tc.base || p.ReasoningField != "reasoning_content" || p.ThinkingStyle != "" || len(p.Body) != 0 {
				t.Fatalf("%s provider = %+v, want the frozen template identity", tc.preset, p)
			}
			if len(p.Headers) != len(tc.headers) {
				t.Fatalf("%s headers = %v, want %v", tc.preset, p.Headers, tc.headers)
			}
			for key, value := range tc.headers {
				if p.Headers[key] != value {
					t.Fatalf("%s headers = %v, want %s=%s", tc.preset, p.Headers, key, value)
				}
			}
			route, err := view.Graph().Route("build", tc.providerID)
			if err != nil || route.TemplateID != tc.preset || route.UpstreamModel != tc.wire || route.Limit != (configured.Limit{Context: 1_000_000, Output: 384_000}) {
				t.Fatalf("%s route = %+v err = %v, want the template wire model and the saved global limit", tc.preset, route, err)
			}
		})
	}
}
