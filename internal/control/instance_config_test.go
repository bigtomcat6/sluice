package control

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
)

func configPutWithInstanceSpec(t *testing.T, model, link string) string {
	t.Helper()
	body := configPutFixture
	if model != "" {
		body = strings.Replace(body, `{"model":"m"`, `{"model":"m",`+model, 1)
	}
	if link != "" {
		body = strings.Replace(body, `"attempts":2`, `"attempts":2,`+link, 1)
	}
	return strings.Replace(body, `"router_version":6`, `"router_version":7`, 1)
}

// A v7 PUT carries the explicit instance spec and the instance card/mode identity
// through the strict wire decode unchanged; absent values stay nil so the
// private document can keep a saved value by (provider, model) identity.
func TestConfigPUTInstanceIdentityReachesMutation(t *testing.T) {
	spec := `"spec":{"context_limit":128000,"output_limit":8192,"input_limit":100000,"tools":true,"images":false}`
	link := `"spec_mode":"min"`
	body := configPutWithInstanceSpec(t, spec, link)
	body = strings.Replace(body, `"route":[{"provider":"p"}]`, `"route":[{"provider":"p","model":"m"}]`, 1)
	body = strings.Replace(body, `"links":[`, `"groups":[{"id":"family","name":"Family","kind":"failover","spec_mode":"max","members":[{"provider":"p","model":"m"}]}],"links":[`, 1)
	var got ConfigUpdate
	calls := 0
	h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil,
		ConfigurationAPI{Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
			calls++
			got = in
			return ConfigResult{Revision: "next", Warnings: []string{}}, nil
		}})
	w := c2ControlRequest(h, "PUT", "/api/v3/config", body)
	if w.Code != 200 || calls != 1 {
		t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
	}
	if got.RouterVersion != 7 {
		t.Fatalf("router_version=%d", got.RouterVersion)
	}
	model := got.Providers[0].Models[0]
	if model.Spec == nil || model.Spec.ContextLimit != 128000 || model.Spec.OutputLimit != 8192 || model.Spec.InputLimit == nil || *model.Spec.InputLimit != 100000 || !model.Spec.Tools || model.Spec.Images == nil || *model.Spec.Images {
		t.Fatalf("instance spec = %+v", model.Spec)
	}
	if got.Links[0].SpecMode != routepolicy.SpecModeMin || got.Links[0].Route[0].Model != "m" || got.Links[0].Route[0].Provider != "p" {
		t.Fatalf("instance link = %+v", got.Links[0])
	}
	if got.Groups == nil || len(*got.Groups) == 0 || (*got.Groups)[0].SpecMode != routepolicy.SpecModeMax || (*got.Groups)[0].Members[0].Model != "m" {
		t.Fatalf("instance group = %+v", got.Groups)
	}

	absent := configPutWithInstanceSpec(t, "", "")
	absent = strings.Replace(absent, `"route":[{"provider":"p"}]`, `"route":[{"provider":"p","model":"m"}]`, 1)
	absent = strings.Replace(absent, `"links":[`, `"groups":[{"id":"family","name":"Family","kind":"failover","members":[{"provider":"p","model":"m"}]}],"links":[`, 1)
	got = ConfigUpdate{}
	h = NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil,
		ConfigurationAPI{Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
			got = in
			return ConfigResult{Revision: "next", Warnings: []string{}}, nil
		}})
	if w := c2ControlRequest(h, "PUT", "/api/v3/config", absent); w.Code != 200 {
		t.Fatalf("absent spec status=%d body=%s", w.Code, w.Body.String())
	}
	if got.Providers[0].Models[0].Spec != nil || got.Links[0].SpecMode != routepolicy.SpecModeLegacy || got.Groups == nil || (*got.Groups)[0].SpecMode != routepolicy.SpecModeLegacy {
		t.Fatalf("absent instance fields became present: %+v %+v", got.Providers[0].Models[0], got.Links[0])
	}
}

// The control boundary rejects malformed instance declarations before any
// mutation callback, with the private document's fixed schema paths/reasons.
func TestConfigPUTInstanceSpecValidation(t *testing.T) {
	cases := []struct {
		name, spec, path, reason string
	}{
		{"unknown field", `"spec":{"context_limit":100,"output_limit":10,"family":"glm"}`, "request.providers[0].models[0].spec", "unknown field"},
		{"null", `"spec":null`, "request.providers[0].models[0].spec", "null is not permitted"},
		{"missing context", `"spec":{"output_limit":10}`, "request.providers[0].models[0].spec.context_limit", "required field"},
		{"missing output", `"spec":{"context_limit":100}`, "request.providers[0].models[0].spec.output_limit", "required field"},
		{"zero context", `"spec":{"context_limit":0,"output_limit":10}`, "providers[0].models[0].spec.context_limit", "must be an integer from 1 through 9007199254740991"},
		{"negative output", `"spec":{"context_limit":100,"output_limit":-1}`, "providers[0].models[0].spec.output_limit", "must be an integer from 1 through 9007199254740991"},
		{"above safe integer", `"spec":{"context_limit":9007199254740992,"output_limit":1}`, "providers[0].models[0].spec.context_limit", "must be an integer from 1 through 9007199254740991"},
		{"output above context", `"spec":{"context_limit":100,"output_limit":101}`, "providers[0].models[0].spec.output_limit", "must not exceed context_limit"},
		{"zero input", `"spec":{"context_limit":100,"output_limit":10,"input_limit":0}`, "providers[0].models[0].spec.input_limit", "must be an integer from 1 through 9007199254740991"},
		{"input above context", `"spec":{"context_limit":100,"output_limit":10,"input_limit":101}`, "providers[0].models[0].spec.input_limit", "must not exceed context_limit"},
		{"null input", `"spec":{"context_limit":100,"output_limit":10,"input_limit":null}`, "request.providers[0].models[0].spec.input_limit", "null is not permitted"},
		{"fraction", `"spec":{"context_limit":100.5,"output_limit":10}`, "request.providers[0].models[0].spec.context_limit", "invalid field type"},
		{"quoted", `"spec":{"context_limit":"100","output_limit":10}`, "request.providers[0].models[0].spec.context_limit", "invalid field type"},
		{"tools type", `"spec":{"context_limit":100,"output_limit":10,"tools":"yes"}`, "request.providers[0].models[0].spec.tools", "invalid field type"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil,
				ConfigurationAPI{Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
					calls++
					return ConfigResult{}, nil
				}})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", configPutWithInstanceSpec(t, tc.spec, ""))
			if w.Code != 400 || calls != 0 {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
			}
			var e struct {
				Error struct{ Path, Reason string }
			}
			if json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Error.Path != tc.path || e.Error.Reason != tc.reason {
				t.Fatalf("want %s %q, got %s", tc.path, tc.reason, w.Body.String())
			}
		})
	}
}

func instancePreviewRequest(t *testing.T) string {
	t.Helper()
	groups := []routepolicy.Group{{
		ID: "family", Name: "Family", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMin,
		Members: []routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m2"}},
	}}
	links := []credentials.RouterLink{{
		ID: "build", Models: []string{"m1", "m2"}, Model: "m1", SpecMode: routepolicy.SpecModeMax, Attempts: 2,
		Route: []routepolicy.Card{{Provider: "a", Model: "m1"}, {Group: "family"}},
	}}
	route := "build"
	raw, err := json.Marshal(RoutingPreviewRequest{
		At:      "2026-11-15T10:00:00+08:00",
		Draft:   RoutingDraft{Groups: &groups, Links: links},
		Subject: PreviewSubject{Route: &route},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The preview decodes instance cards, instance groups and modes strictly and
// returns the static expansion order with real instance identity. It does not
// pretend to know a per-request capacity filter result.
func TestRoutingPreviewInstanceDraftIsStaticAndStrict(t *testing.T) {
	valid := instancePreviewRequest(t)
	calls := 0
	h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
		PreviewRouting: func(_ context.Context, in RoutingPreviewRequest) (RoutingPreviewResult, error) {
			calls++
			if in.Draft.Groups == nil || (*in.Draft.Groups)[0].SpecMode != routepolicy.SpecModeMin || (*in.Draft.Groups)[0].Members[1].Model != "m2" {
				t.Fatalf("instance group not decoded: %#v", in.Draft.Groups)
			}
			if len(in.Draft.Links) != 1 || in.Draft.Links[0].SpecMode != routepolicy.SpecModeMax ||
				in.Draft.Links[0].Route[0].Model != "m1" {
				t.Fatalf("instance link not decoded: %#v", in.Draft.Links)
			}
			return RoutingPreviewResult{Route: &RoutePreview{
				SpecMode:     routepolicy.SpecModeMax,
				Order:        []routepolicy.PlanItem{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m2"}},
				Incompatible: []string{}, Reasons: []PreviewReason{}, NextOrder: []routepolicy.PlanItem{}, CoolingNow: []CoolingWire{},
			}}, nil
		},
	})
	request := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", testBaseURL+"/api/v3/routing/preview", strings.NewReader(body))
		r.Host = testHost
		r.Header.Set("Authorization", "Bearer "+testToken)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := request(valid)
	if w.Code != 200 || calls != 1 {
		t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
	}
	for _, want := range []string{`"spec_mode":"max"`, `"provider":"a","model":"m1"`, `"provider":"b","model":"m2"`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("preview response lost %s: %s", want, w.Body.String())
		}
	}

	for _, tc := range []struct {
		name, body, path, reason string
		status                   int
	}{
		{"invalid link mode", strings.Replace(valid, `"spec_mode":"max"`, `"spec_mode":"legacy"`, 1), "links[0].spec_mode", "must be min or max", 400},
		{"invalid group mode", strings.Replace(valid, `"spec_mode":"min"`, `"spec_mode":"strict"`, 1), "groups[0].spec_mode", "must be min or max", 400},
		{"model without provider", strings.Replace(valid, `"route":[{"provider":"a","model":"m1"}`, `"route":[{"model":"m1"}`, 1), "links[0].route[0]", "must contain exactly one of provider or group", 400},
		{"group with model", strings.Replace(valid, `"route":[{"provider":"a","model":"m1"}`, `"route":[{"provider":"a","model":"m1","group":"family"}`, 1), "links[0].route[0]", "must contain exactly one of provider or group", 400},
		{"empty model", strings.Replace(valid, `"route":[{"provider":"a","model":"m1"}`, `"route":[{"provider":"a","model":""}`, 1), "links[0].route[0].model", "must not be empty", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls
			w := request(tc.body)
			if w.Code != tc.status || calls != before {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
			}
			var e struct {
				Error struct{ Path, Reason string }
			}
			if json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Error.Path != tc.path || e.Error.Reason != tc.reason {
				t.Fatalf("want %s %q, got %s", tc.path, tc.reason, w.Body.String())
			}
		})
	}
}

// Capability objects preserve a tri-state wire: null or absent members are
// inherited, false stays an explicit answer, and the whole object is either
// absent (keep saved) or replaced. Only these exact members accept null.
func TestConfigPUTCapabilityTriState(t *testing.T) {
	body := strings.Replace(configPutFixture,
		`{"id":"m","context_limit":100,"output_limit":10}`,
		`{"id":"m","context_limit":100,"output_limit":10,"capabilities":{"tools":false,"images":null,"reasoning":true}}`, 1)
	body = strings.Replace(body, `{"model":"m"}`,
		`{"model":"m","declared_capabilities":{"tools":null,"images":true},"spec":{"context_limit":100,"output_limit":10,"reasoning":null}}`, 1)
	body = strings.Replace(body, `"router_version":6`, `"router_version":7`, 1)
	var got ConfigUpdate
	h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil,
		ConfigurationAPI{Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
			got = in
			return ConfigResult{Revision: "next", Warnings: []string{}}, nil
		}})
	if w := c2ControlRequest(h, "PUT", "/api/v3/config", body); w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	caps := got.Models[0].Capabilities
	if caps == nil || caps.Tools == nil || *caps.Tools || caps.Images != nil || caps.Reasoning == nil || !*caps.Reasoning {
		t.Fatalf("model capabilities = %+v", caps)
	}
	declared := got.Providers[0].Models[0].DeclaredCapabilities
	if declared == nil || declared.Tools != nil || declared.Images == nil || !*declared.Images || declared.Reasoning != nil {
		t.Fatalf("declared capabilities = %+v", declared)
	}
	if spec := got.Providers[0].Models[0].Spec; spec == nil || spec.Reasoning != nil {
		t.Fatalf("spec reasoning must stay inherited: %+v", spec)
	}

	rejected := map[string]string{
		"null capability object":     strings.Replace(configPutFixture, `{"id":"m","context_limit":100,"output_limit":10}`, `{"id":"m","context_limit":100,"output_limit":10,"capabilities":null}`, 1),
		"unknown capability member":  strings.Replace(configPutFixture, `{"id":"m","context_limit":100,"output_limit":10}`, `{"id":"m","context_limit":100,"output_limit":10,"capabilities":{"vision":true}}`, 1),
		"capability wrong type":      strings.Replace(configPutFixture, `{"id":"m","context_limit":100,"output_limit":10}`, `{"id":"m","context_limit":100,"output_limit":10,"capabilities":{"tools":"yes"}}`, 1),
		"null non-capability switch": strings.Replace(configPutFixture, `"base_revision"`, `"upstream_account_exclusive":null,"base_revision"`, 1),
	}
	for name, document := range rejected {
		t.Run(name, func(t *testing.T) {
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil,
				ConfigurationAPI{Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
					t.Fatal("invalid capability wire reached the mutation")
					return ConfigResult{}, nil
				}})
			if w := c2ControlRequest(h, "PUT", "/api/v3/config", document); w.Code != 400 {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}

// TestConfigPUTInstanceAllocationGroup pins the additive allocation variant on
// the control wire. The v7 group keeps its scheduler mode and explicit spec_mode;
// grouped members and missing models fail before the mutation callback.
func TestConfigPUTInstanceAllocationGroup(t *testing.T) {
	body := `{"router_version":7,"base_revision":"rev","models":[{"id":"m","context_limit":100,"output_limit":10}],"providers":[{"id":"p","protocol":"openai-chat","preset":null,"base_url":"http://127.0.0.1:1234","auth":{"type":"keep"},"models":[{"model":"m"}]},{"id":"q","protocol":"openai-chat","preset":null,"base_url":"http://127.0.0.1:1234","auth":{"type":"keep"},"models":[{"model":"m"}]}],"groups":[{"id":"inst","name":"Instances","kind":"allocation","mode":"balanced","spec_mode":"max","members":[{"provider":"p","model":"m"},{"provider":"q","model":"m"}]},{"id":"legacy","name":"Legacy","kind":"allocation","mode":"sequential","members":[{"provider":"p"}]}],"links":[{"id":"build","models":["m"],"model":"m","spec_mode":"min","route":[{"group":"inst"}],"attempts":2}]}`
	var got ConfigUpdate
	calls := 0
	h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil,
		ConfigurationAPI{Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
			calls++
			got = in
			return ConfigResult{Revision: "next", Warnings: []string{}}, nil
		}})
	if w := c2ControlRequest(h, "PUT", "/api/v3/config", body); w.Code != 200 || calls != 1 {
		t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
	}
	if got.Groups == nil || len(*got.Groups) != 2 || (*got.Groups)[0].SpecMode != routepolicy.SpecModeMax || (*got.Groups)[0].Mode != "balanced" || len((*got.Groups)[0].Members) != 2 {
		t.Fatalf("instance allocation group = %+v", got.Groups)
	}
	if (*got.Groups)[1].SpecMode != routepolicy.SpecModeLegacy || (*got.Groups)[1].Mode != "sequential" || len((*got.Groups)[1].Members) != 1 {
		t.Fatalf("legacy allocation group changed: %+v", (*got.Groups)[1])
	}

	for _, tc := range []struct{ name, member string }{
		{"group member", `{"group":"inst"}`},
		{"provider without model", `{"provider":"p"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := strings.Replace(body, `{"provider":"p","model":"m"}`, tc.member, 1)
			calls := 0
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil,
				ConfigurationAPI{Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
					calls++
					return ConfigResult{}, nil
				}})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", bad)
			if w.Code != 400 || calls != 0 {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
			}
			var e struct{ Error struct{ Path, Reason string } }
			if json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Error.Path != "request.groups[0].members[0]" {
				t.Fatalf("error = %+v body=%s", e, w.Body.String())
			}
		})
	}
}
