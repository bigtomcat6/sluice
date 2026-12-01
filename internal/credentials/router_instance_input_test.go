package credentials

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const routerV7InputSpec = `{"context_limit":32000,"output_limit":4096,"input_limit":24000,"tools":true}`

func inputLimitFixture(t *testing.T, spec string) RouterDocument {
	t.Helper()
	raw := strings.Replace(routerV7Minimal, `"spec":`+routerV7Spec, `"spec":`+spec, 1)
	doc, err := ParseRouter([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return doc
}

func TestParseRouterV7InputLimitRoundTrip(t *testing.T) {
	doc := inputLimitFixture(t, routerV7InputSpec)
	spec := doc.Providers[0].Models[0].Spec
	if spec == nil || spec.InputLimit == nil || *spec.InputLimit != 24000 {
		t.Fatalf("input limit missing: %+v", spec)
	}
	effective, ok := doc.EffectiveInstanceSpec("p", "m")
	if !ok || effective.InputLimit == nil || *effective.InputLimit != 24000 {
		t.Fatalf("effective input limit missing: %+v %v", effective, ok)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	again, err := ParseRouter(raw)
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	if !reflect.DeepEqual(doc, again) {
		t.Fatal("round trip changed the input limit")
	}
}

func TestParseRouterV7InputLimitBounds(t *testing.T) {
	cases := []struct {
		name, spec, path, reason string
	}{
		{"zero input", `{"context_limit":10,"output_limit":1,"input_limit":0}`, "providers[0].models[0].spec.input_limit", "must be an integer from 1 through 9007199254740991"},
		{"negative input", `{"context_limit":10,"output_limit":1,"input_limit":-1}`, "providers[0].models[0].spec.input_limit", "must be an integer from 1 through 9007199254740991"},
		{"unsafe input", `{"context_limit":9007199254740991,"output_limit":1,"input_limit":9007199254740992}`, "providers[0].models[0].spec.input_limit", "must be an integer from 1 through 9007199254740991"},
		{"input above context", `{"context_limit":10,"output_limit":1,"input_limit":11}`, "providers[0].models[0].spec.input_limit", "must not exceed context_limit"},
		{"input type", `{"context_limit":10,"output_limit":1,"input_limit":"10"}`, "router.providers[0].models[0].spec.input_limit", "invalid field type"},
		{"null input", `{"context_limit":10,"output_limit":1,"input_limit":null}`, "router.providers[0].models[0].spec.input_limit", "null is not permitted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(routerV7Minimal, `"spec":`+routerV7Spec, `"spec":`+tc.spec, 1)
			_, err := ParseRouter([]byte(raw))
			assertRouterPathReason(t, err, tc.path, tc.reason)
		})
	}
}

func TestBuildRouterCandidatePreservesInputLimitByInstanceIdentity(t *testing.T) {
	current := instanceCandidateBase(t)
	current.Version = RouterVersionInstances
	input := int64(80)
	current.Providers[0].Models[0].Spec = &RouterInstanceSpec{ContextLimit: 100, OutputLimit: 10, InputLimit: &input, Tools: true}
	providers := []RouterProvider{
		{ID: "p1", Preset: current.Providers[0].Preset, Protocol: current.Providers[0].Protocol,
			Auth: RouterAuth{Type: "keep"},
			// The control wire omits the saved spec on an unrelated save.
			Models: []RouterProviderModel{{Model: "m1"}, {Model: "m2"}}},
		{ID: "p2", Preset: current.Providers[1].Preset, Protocol: current.Providers[1].Protocol,
			Auth: RouterAuth{Type: "keep"}, Models: []RouterProviderModel{{Model: "m1"}}},
	}
	next, err := BuildRouterCandidate(current, current.Models, providers, current.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	spec := instanceModelSpec(t, next, "p1", "m1")
	if spec == nil || spec.InputLimit == nil || *spec.InputLimit != input {
		t.Fatalf("saved input limit was lost: %+v", spec)
	}
	if got := next.Providers[0].Models[1].Spec; got != nil {
		t.Fatalf("an unrelated instance gained a saved spec: %+v", got)
	}
}
