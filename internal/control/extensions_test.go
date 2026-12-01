package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
)

func TestRoutingExtensionsEndpoint(t *testing.T) {
	h := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
	r := httptest.NewRequest(http.MethodGet, testBaseURL+RoutingExtensionsPath, nil)
	r.RequestURI = r.URL.RequestURI()
	r.Header.Set("Authorization", "Bearer "+testToken)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.Len() > 4096 {
		t.Fatalf("status=%d bytes=%d", w.Code, w.Body.Len())
	}
	var got RoutingExtensions
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Version != 1 || got.AllocationModes == nil || len(got.AllocationModes) != 0 {
		t.Fatalf("extensions = %+v", got)
	}
	if !got.InstanceAllocationGroups {
		t.Fatal("instance_allocation_groups must be enabled")
	}
	for name, value := range map[string]bool{
		"first_token_timeout": got.FirstTokenTimeout, "patience": got.Patience, "image_describer": got.ImageDescriber,
		"whole_upstream": got.WholeUpstream, "context_breakdown": got.ContextBreakdown, "cost": got.Cost,
		"session_titles": got.SessionTitles,
	} {
		if value {
			t.Fatalf("%s must be false before its feature lands", name)
		}
	}
	if !got.QuotaExpiring {
		t.Fatalf("quota_expiring must be true after the expiring-reminder feature lands")
	}
}

func TestRoutingExtensionsBoundary(t *testing.T) {
	h := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
	for _, tc := range []struct {
		method, uri, token string
		status             int
	}{
		{http.MethodGet, RoutingExtensionsPath, "", 401},
		{http.MethodPost, RoutingExtensionsPath, testToken, 405},
		{http.MethodGet, RoutingExtensionsPath + "?x=1", testToken, 404},
		{http.MethodGet, RoutingExtensionsPath + "/", testToken, 404},
	} {
		r := httptest.NewRequest(tc.method, testBaseURL+tc.uri, nil)
		r.RequestURI = strings.TrimPrefix(tc.uri, testBaseURL)
		if tc.token != "" {
			r.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s %s = %d, want %d", tc.method, tc.uri, w.Code, tc.status)
		}
	}
}

func TestConfigPutRoutingExtensionsReachUpdate(t *testing.T) {
	var captured ConfigUpdate
	h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
		captured = in
		return ConfigResult{Revision: "next", Warnings: []string{}}, nil
	}})
	body := strings.Replace(configPutFixture, `"links":[`, `"first_token_timeout":{"enabled":true,"seconds":15,"large_request_tokens":300000},"failover_patience_seconds":0,"image_fallback":{"mode":"note"},"pricing":{"cny_per_usd":6.9},"links":[`, 1)
	w := c2ControlRequest(h, "PUT", "/api/v3/config", body)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if captured.FirstTokenTimeout == nil || !captured.FirstTokenTimeout.Enabled || captured.FirstTokenTimeout.Seconds != 15 ||
		captured.FailoverPatienceSeconds == nil || *captured.FailoverPatienceSeconds != 0 ||
		captured.ImageFallback == nil || captured.ImageFallback.Mode != "note" ||
		captured.Pricing == nil || captured.Pricing.CNYPerUSD != 6.9 {
		t.Fatalf("captured = %+v", captured)
	}
}

func TestConfigPutRoutingExtensionsValidation(t *testing.T) {
	cases := []struct{ name, body, path string }{
		{"timeout seconds", strings.Replace(configPutFixture, `"links":[`, `"first_token_timeout":{"enabled":true,"seconds":4,"large_request_tokens":200000},"links":[`, 1), "first_token_timeout.seconds"},
		{"patience", strings.Replace(configPutFixture, `"links":[`, `"failover_patience_seconds":-1,"links":[`, 1), "failover_patience_seconds"},
		{"pricing", strings.Replace(configPutFixture, `"links":[`, `"pricing":{"cny_per_usd":101},"links":[`, 1), "pricing.cny_per_usd"},
		{"weight placement", strings.Replace(configPutFixture, `"links":[`, `"groups":[{"id":"g","name":"g","kind":"allocation","mode":"sequential","members":[{"provider":"p","weight":2}]}],"links":[`, 1), "request.groups[0].members[0].weight"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
				calls++
				return ConfigResult{}, nil
			}})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", tc.body)
			if w.Code != 400 || calls != 0 {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
			}
			var e struct{ Error struct{ Path, Reason string } }
			if json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Error.Path != tc.path {
				t.Fatalf("error = %+v, want path %s", e, tc.path)
			}
		})
	}
}

func TestConfigPutModelPriceClearReachesUpdate(t *testing.T) {
	var captured ConfigUpdate
	h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
		captured = in
		return ConfigResult{Revision: "next", Warnings: []string{}}, nil
	}})
	body := strings.Replace(configPutFixture, `{"id":"m","context_limit":100,"output_limit":10}`, `{"id":"m","context_limit":100,"output_limit":10,"clear_price":true}`, 1)
	if w := c2ControlRequest(h, "PUT", "/api/v3/config", body); w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if len(captured.ClearModelPrices) != 1 || captured.ClearModelPrices[0] != "m" {
		t.Fatalf("clear model prices = %+v", captured.ClearModelPrices)
	}
	if captured.Models[0].Price != nil {
		t.Fatalf("cleared price reached the model: %+v", captured.Models[0].Price)
	}
}

func TestConfigPutModelPriceClearRejectsCombinedPrice(t *testing.T) {
	body := strings.Replace(configPutFixture, `{"id":"m","context_limit":100,"output_limit":10}`, `{"id":"m","context_limit":100,"output_limit":10,"price":{"input":1,"output":2},"clear_price":true}`, 1)
	calls := 0
	h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
		calls++
		return ConfigResult{}, nil
	}})
	w := c2ControlRequest(h, "PUT", "/api/v3/config", body)
	if w.Code != 400 || calls != 0 {
		t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
	}
	var e struct{ Error struct{ Path, Reason string } }
	if json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Error.Path != "request.models[0].clear_price" {
		t.Fatalf("error = %+v", e)
	}
}

func TestOpenAPIRouterModelPriceClear(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	schema := schemas["RouterModel"]
	condition, _ := schema["if"].(map[string]any)
	if !requiredValue(condition, "clear_price") {
		t.Error("the clear condition must require clear_price to be present")
	}
	zero := map[string]any{"input": 0.0, "output": 0.0}
	for _, tc := range []struct {
		name   string
		fields map[string]any
		valid  bool
	}{
		{"omitted", nil, true},
		{"zero price", map[string]any{"price": zero}, true},
		{"clear only", map[string]any{"clear_price": true}, true},
		{"false only", map[string]any{"clear_price": false}, true},
		{"false with price", map[string]any{"clear_price": false, "price": zero}, true},
		{"true with price", map[string]any{"clear_price": true, "price": zero}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := capabilityBranchAccepts(schema, tc.fields); got != tc.valid {
				t.Errorf("OpenAPI conditional accepts %v = %v, want %v", tc.fields, got, tc.valid)
			}
		})
	}
}

func TestConfigDocumentNeverEmitsPriceClearIntent(t *testing.T) {
	raw, _ := json.Marshal(ConfigDocument{Models: []ConfigModel{{ID: "m", ContextLimit: 1, OutputLimit: 1, Price: &credentials.RouterPrice{Input: 1, Output: 2}}}, Providers: []ConfigProvider{}, Links: []credentials.RouterLink{}, Schedules: []routepolicy.Schedule{}, Groups: []routepolicy.Group{}, Presets: []ConfigPreset{}})
	if strings.Contains(string(raw), "clear_price") {
		t.Fatalf("GET document leaked clear_price: %s", raw)
	}
}

func TestConfigDocumentOmitsUnsetRoutingExtensions(t *testing.T) {
	raw, _ := json.Marshal(ConfigDocument{Models: []ConfigModel{}, Providers: []ConfigProvider{}, Links: []credentials.RouterLink{}, Schedules: []routepolicy.Schedule{}, Groups: []routepolicy.Group{}, Presets: []ConfigPreset{}})
	for _, key := range []string{"first_token_timeout", "failover_patience_seconds", "image_fallback", "pricing"} {
		if strings.Contains(string(raw), `"`+key+`"`) {
			t.Fatalf("unset %s must be omitted: %s", key, raw)
		}
	}
}

func TestOpenAPIRoutingExtensionsDeclaresInstanceAllocationGroups(t *testing.T) {
	raw := readOpenAPI(t)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	paths := doc["paths"].(map[string]any)
	schema := paths["/api/v3/routing/extensions"].(map[string]any)["get"].(map[string]any)["responses"].(map[string]any)["200"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	properties := schema["properties"].(map[string]any)
	field, ok := properties["instance_allocation_groups"].(map[string]any)
	if !ok || field["type"] != "boolean" {
		t.Fatalf("instance_allocation_groups schema = %+v", properties["instance_allocation_groups"])
	}
	required := schema["required"].([]any)
	found := false
	for _, item := range required {
		if item == "instance_allocation_groups" {
			found = true
		}
	}
	if !found {
		t.Fatal("instance_allocation_groups is not required")
	}
}
