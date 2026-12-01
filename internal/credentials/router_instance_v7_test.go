package credentials

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const routerV7Spec = `{"context_limit":32000,"output_limit":4096,"tools":true}`

const routerV7Minimal = `{
  "version": 7,
  "models": [{"id":"m","context_limit":128000,"output_limit":8192}],
  "providers": [
    {"id":"p","preset":"deepseek","protocol":"openai-chat","auth":{"type":"api","key":"FAKE_ONLY"},
     "models":[{"model":"m","spec":` + routerV7Spec + `}]}
  ],
  "links": [
    {"id":"build","models":["m"],"model":"m","spec_mode":"min","attempts":2,
     "route":[{"provider":"p","model":"m"}]}
  ],
  "retired": {"providers": []}
}`

const routerV7Mixed = `{
  "version": 7,
  "models": [
    {"id":"m1","context_limit":128000,"output_limit":8192},
    {"id":"m2","context_limit":64000,"output_limit":32000}
  ],
  "providers": [
    {"id":"p1","preset":"deepseek","protocol":"openai-chat","auth":{"type":"api","key":"FAKE_ONLY"},
     "models":[{"model":"m1","spec":{"context_limit":32000,"output_limit":4096}},
               {"model":"m2","spec":{"context_limit":64000,"output_limit":32000,"images":true}}]},
    {"id":"p2","preset":"deepseek","protocol":"openai-chat","auth":{"type":"env","env":"SYNTH_ENV"},
     "models":[{"model":"m1"}]}
  ],
  "groups": [
    {"id":"mix","kind":"failover","spec_mode":"min",
     "members":[{"provider":"p1","model":"m1"},{"provider":"p2","model":"m1"}]}
  ],
  "links": [
    {"id":"build","models":["m1","m2"],"model":"m1","spec_mode":"max","attempts":2,
     "route":[{"group":"mix"},{"provider":"p1","model":"m2"}]}
  ],
  "retired": {"providers": []}
}`

func TestParseRouterV7InstanceRoundTrip(t *testing.T) {
	doc := parseRouterFixture(t, routerV7Mixed)
	if doc.Version != RouterVersionInstances {
		t.Fatalf("version: %d", doc.Version)
	}
	if doc.Groups[0].SpecMode != "min" || doc.Links[0].SpecMode != "max" {
		t.Fatalf("modes: group=%q link=%q", doc.Groups[0].SpecMode, doc.Links[0].SpecMode)
	}
	if doc.Links[0].Route[1].Model != "m2" || doc.Providers[0].Models[0].Spec == nil {
		t.Fatalf("instance fields missing: %+v", doc)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	again := parseRouterFixture(t, string(raw))
	if !reflect.DeepEqual(doc, again) {
		t.Fatal("round trip changed the document")
	}
	reborn, err := json.Marshal(again)
	if err != nil {
		t.Fatalf("remarshal: %v", err)
	}
	if string(raw) != string(reborn) {
		t.Fatal("round trip not byte stable")
	}
}

func TestEffectiveInstanceSpecExplicitAndLegacy(t *testing.T) {
	doc := parseRouterFixture(t, routerV7Mixed)
	spec, ok := doc.EffectiveInstanceSpec("p1", "m1")
	if !ok || spec.ContextLimit != 32000 || spec.OutputLimit != 4096 || spec.Tools {
		t.Fatalf("explicit spec: %+v %v", spec, ok)
	}
	// The same local model key on another provider keeps its legacy projection.
	spec, ok = doc.EffectiveInstanceSpec("p2", "m1")
	if !ok || spec.ContextLimit != 128000 || spec.OutputLimit != 8192 || !spec.Tools || spec.Images {
		t.Fatalf("legacy projection: %+v %v", spec, ok)
	}
	if _, ok := doc.EffectiveInstanceSpec("p1", "missing"); ok {
		t.Fatal("unknown model must not resolve")
	}
	if _, ok := doc.EffectiveInstanceSpec("missing", "m1"); ok {
		t.Fatal("unknown provider must not resolve")
	}
}

func TestParseRouterV7SpecBounds(t *testing.T) {
	cases := []struct {
		name, spec, path, reason string
	}{
		{"zero context", `{"context_limit":0,"output_limit":1}`, "providers[0].models[0].spec.context_limit", "must be an integer from 1 through 9007199254740991"},
		{"zero output", `{"context_limit":10,"output_limit":0}`, "providers[0].models[0].spec.output_limit", "must be an integer from 1 through 9007199254740991"},
		{"negative", `{"context_limit":-1,"output_limit":1}`, "providers[0].models[0].spec.context_limit", "must be an integer from 1 through 9007199254740991"},
		{"output above context", `{"context_limit":10,"output_limit":11}`, "providers[0].models[0].spec.output_limit", "must not exceed context_limit"},
		{"unsafe context", `{"context_limit":9007199254740992,"output_limit":1}`, "providers[0].models[0].spec.context_limit", "must be an integer from 1 through 9007199254740991"},
		{"missing context", `{"output_limit":1}`, "router.providers[0].models[0].spec.context_limit", "required field"},
		{"unknown field", `{"context_limit":10,"output_limit":1,"family":"x"}`, "router.providers[0].models[0].spec", "unknown field"},
		{"null spec", `null`, "router.providers[0].models[0].spec", "null is not permitted"},
		{"capability type", `{"context_limit":10,"output_limit":1,"tools":"yes"}`, "router.providers[0].models[0].spec.tools", "invalid field type"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(routerV7Minimal, `"spec":`+routerV7Spec, `"spec":`+tc.spec, 1)
			_, err := ParseRouter([]byte(raw))
			assertRouterPathReason(t, err, tc.path, tc.reason)
		})
	}
}

func TestParseRouterRejectsInstanceFieldsBeforeV7(t *testing.T) {
	// The explicit spec belongs to version 7 only.
	v6Spec := `{"version":6,
		"models":[{"id":"m","context_limit":128000,"output_limit":8192}],
		"providers":[{"id":"p","preset":"deepseek","protocol":"openai-chat","auth":{"type":"api","key":"FAKE_ONLY"},
			"models":[{"model":"m","spec":` + routerV7Spec + `}]}],
		"links":[{"id":"build","models":["m"],"model":"m","attempts":2,"route":[{"provider":"p"}]}],
		"retired":{"providers":[]}}`
	_, err := ParseRouter([]byte(v6Spec))
	assertRouterPathReason(t, err, "providers[0].models[0].spec", "requires router version 7")

	// The mode field belongs to version 7 only.
	v6Mode := `{"version":6,
		"models":[{"id":"m","context_limit":128000,"output_limit":8192}],
		"providers":[{"id":"p","preset":"deepseek","protocol":"openai-chat","auth":{"type":"api","key":"FAKE_ONLY"},
			"models":[{"model":"m"}]}],
		"links":[{"id":"build","models":["m"],"model":"m","spec_mode":"min","attempts":2,
			"route":[{"provider":"p","model":"m"}]}],
		"retired":{"providers":[]}}`
	_, err = ParseRouter([]byte(v6Mode))
	assertRouterPathReason(t, err, "links[0].spec_mode", "requires router version 7")

	// A model reference in a card belongs to version 7 only.
	v6Card := strings.Replace(v6Mode, `"spec_mode":"min",`, ``, 1)
	_, err = ParseRouter([]byte(v6Card))
	assertRouterPathReason(t, err, "links[0].route[0]", "requires router version 7")
}

func TestParseRouterV7RejectsLegacyCardInInstanceRoute(t *testing.T) {
	raw := strings.Replace(routerV7Minimal, `{"provider":"p","model":"m"}`, `{"provider":"p"}`, 1)
	_, err := ParseRouter([]byte(raw))
	assertRouterPathReason(t, err, "links[0].route[0]", "instance card requires a model")
}

func TestParseRouterV7GroupModeMismatch(t *testing.T) {
	raw := strings.Replace(routerV7Minimal, `"links": [`, `"groups": [
		{"id":"mix","kind":"failover","spec_mode":"min","members":[{"provider":"p"}]}
	],
	"links": [`, 1)
	_, err := ParseRouter([]byte(raw))
	assertRouterPathReason(t, err, "groups[0].members[0]", "instance card requires a model")
}
