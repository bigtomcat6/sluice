package credentials

import (
	"encoding/json"
	"sluice/internal/routepolicy"
	"reflect"
	"strings"
	"testing"
)

const instanceDocument = `{"version":7,"models":[{"id":"m1","context_limit":32000,"output_limit":1000},{"id":"m2","context_limit":64000,"output_limit":2000}],"providers":[{"id":"p","preset":"deepseek","protocol":"openai-chat","auth":{"type":"api","key":"FAKE_ONLY"},"models":[{"model":"m1","spec":{"context_limit":16000,"output_limit":500,"tools":true}},{"model":"m2","spec":{"context_limit":40000,"output_limit":1500}}]}],"groups":[{"id":"alloc","kind":"allocation","mode":"sequential","members":[{"provider":"p"}]},{"id":"instances","kind":"failover","spec_mode":"max","members":[{"provider":"p","model":"m1"},{"provider":"p","model":"m2"}]}],"links":[{"id":"strict","models":["m1"],"model":"m1","spec_mode":"min","route":[{"group":"instances"}],"attempts":2},{"id":"allocated","models":["m1"],"model":"m1","route":[{"group":"alloc"}],"attempts":2}],"retired":{"providers":[]}}`

func TestInstanceAllocationCoexistenceVersionAndRoundTrip(t *testing.T) {
	doc, err := ParseRouter([]byte(instanceDocument))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Groups[0].Mode != "sequential" || doc.Groups[0].SpecMode != "" || doc.Groups[1].SpecMode != "max" {
		t.Fatalf("groups=%+v", doc.Groups)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	again, err := ParseRouterForLoad(raw)
	if err != nil || !reflect.DeepEqual(doc, again) {
		t.Fatalf("round trip err=%v", err)
	}
	for _, replacement := range []struct{ old, new string }{
		{`"spec_mode":"min"`, `"spec_mode":"legacy"`},
		{`"spec_mode":"min"`, `"spec_mode":""`},
		{`"route":[{"group":"instances"}]`, `"route":[{"group":"instances"},{"group":"alloc"}]`},
		{`"members":[{"provider":"p"}]`, `"members":[{"group":"instances"}]`},
		{`"version":7`, `"version":6`},
		{`"context_limit":16000`, `"context_limit":9007199254740992`},
		{`"output_limit":500`, `"output_limit":17000`},
	} {
		bad := []byte(strings.Replace(instanceDocument, replacement.old, replacement.new, 1))
		if _, err := ParseRouter(bad); err == nil {
			t.Fatalf("save accepted %s", replacement.new)
		}
		if _, err := ParseRouterForLoad(bad); err == nil {
			t.Fatalf("load accepted %s", replacement.new)
		}
	}
}

func TestInstanceSaveOmissionPreservesIdentityAndAllocation(t *testing.T) {
	doc, err := ParseRouter([]byte(instanceDocument))
	if err != nil {
		t.Fatal(err)
	}
	models := append([]RouterProviderModel(nil), doc.Providers[0].Models...)
	models[0], models[1] = models[1], models[0]
	for i := range models {
		models[i].Spec = nil
	}
	providers := append([]RouterProvider(nil), doc.Providers...)
	providers[0].Models = models
	providers[0].Auth = RouterAuth{Type: "keep"}
	links := append([]RouterLink(nil), doc.Links...)
	links[0].SpecMode = ""
	links[0].Route = nil
	groups := append([]routepolicy.Group(nil), doc.Groups...)
	groups[1].SpecMode = ""
	next, err := BuildRouterCandidate(doc, doc.Models, providers, links, nil, &groups, nil)
	if err != nil {
		t.Fatal(err)
	}
	if next.Version != 7 || next.Links[0].SpecMode != "min" || next.Groups[1].SpecMode != "max" || next.Groups[0].Mode != "sequential" {
		t.Fatalf("lost modes: %+v", next)
	}
	spec, ok := next.EffectiveInstanceSpec("p", "m1")
	if !ok || spec.ContextLimit != 16000 {
		t.Fatalf("m1 spec moved: %+v", spec)
	}
	if doc.Providers[0].Models[0].Spec == nil || doc.Groups[1].SpecMode != "max" {
		t.Fatal("candidate mutated base")
	}
	for _, mutual := range []bool{false, true} {
		groups := []routepolicy.Group{{ID: "loop", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Group: "loop"}}}}
		if mutual {
			groups[0].Members[0].Group = "other"
			groups = append(groups, routepolicy.Group{ID: "other", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Group: "loop"}}})
		}
		if _, err := BuildRouterCandidate(doc, doc.Models, doc.Providers, doc.Links, nil, &groups, nil); err == nil {
			t.Fatal("cycle accepted")
		}
	}
}

func TestInstanceNewDefaultsAndSpecMaterialization(t *testing.T) {
	doc, err := ParseRouter([]byte(instanceDocument))
	if err != nil {
		t.Fatal(err)
	}
	doc.Providers[0].Models[0].Spec = nil
	groups := append([]routepolicy.Group(nil), doc.Groups...)
	groups = append(groups, routepolicy.Group{ID: "new", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Provider: "p", Model: "m1"}}})
	links := append([]RouterLink(nil), doc.Links...)
	links = append(links, RouterLink{ID: "new", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Group: "new"}}, Attempts: 2})
	next, err := BuildRouterCandidate(doc, doc.Models, doc.Providers, links, nil, &groups, nil)
	if err != nil {
		t.Fatal(err)
	}
	if next.Groups[2].SpecMode != "min" || next.Links[2].SpecMode != "min" || next.Providers[0].Models[0].Spec == nil || doc.Providers[0].Models[0].Spec != nil {
		t.Fatal("default/materialization/ownership failed")
	}
}

// TestInstanceAllocationGroupRoundTrip pins the additive allocation variant:
// an explicit spec_mode turns an allocation group into a min/max instance
// group with direct provider/model leaves, while the old allocation group stays
// byte-for-byte on the legacy plane and both may coexist in one v7 document.
func TestInstanceAllocationGroupRoundTrip(t *testing.T) {
	raw := []byte(`{"version":7,"models":[{"id":"m1","context_limit":32000,"output_limit":1000},{"id":"m2","context_limit":64000,"output_limit":2000}],"providers":[{"id":"p","preset":"deepseek","protocol":"openai-chat","auth":{"type":"api","key":"FAKE_ONLY"},"models":[{"model":"m1"},{"model":"m2"}]}],"groups":[{"id":"legacy","kind":"allocation","mode":"sequential","members":[{"provider":"p"}]},{"id":"instances","kind":"allocation","mode":"balanced","spec_mode":"max","members":[{"provider":"p","model":"m1"},{"provider":"p","model":"m2"}]},{"id":"outer","kind":"failover","spec_mode":"min","members":[{"group":"instances"}]}],"links":[{"id":"strict","models":["m1","m2"],"model":"m1","spec_mode":"min","route":[{"group":"outer"}],"attempts":2},{"id":"legacy","models":["m1"],"model":"m1","route":[{"group":"legacy"}],"attempts":2}],"retired":{"providers":[]}}`)
	doc, err := ParseRouter(raw)
	if err != nil {
		t.Fatalf("parse instance allocation: %v", err)
	}
	if doc.Groups[0].SpecMode != "" || doc.Groups[1].SpecMode != "max" || doc.Groups[1].Kind != routepolicy.KindAllocation {
		t.Fatalf("groups = %+v", doc.Groups)
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	again, err := ParseRouterForLoad(encoded)
	if err != nil || !reflect.DeepEqual(doc, again) {
		t.Fatalf("round trip err=%v", err)
	}
	for _, replacement := range []struct{ old, new string }{
		{`"members":[{"provider":"p","model":"m1"},{"provider":"p","model":"m2"}]`, `"members":[{"group":"outer"}]`},
		{`"members":[{"provider":"p","model":"m1"},{"provider":"p","model":"m2"}]`, `"members":[{"provider":"p"}]`},
		{`"spec_mode":"max"`, `"spec_mode":"legacy"`},
	} {
		if _, err := ParseRouter([]byte(strings.Replace(string(raw), replacement.old, replacement.new, 1))); err == nil {
			t.Fatalf("save accepted %s", replacement.new)
		}
	}
	v6 := []byte(strings.Replace(string(raw), `"version":7`, `"version":6`, 1))
	if _, err := ParseRouter(v6); err == nil {
		t.Fatal("v6 accepted an instance allocation group")
	}
	groups := append([]routepolicy.Group(nil), doc.Groups...)
	groups[1].SpecMode = ""
	next, err := BuildRouterCandidate(doc, doc.Models, doc.Providers, doc.Links, nil, &groups, nil)
	if err != nil || next.Groups[1].SpecMode != "max" {
		t.Fatalf("omitted spec_mode lost the saved instance allocation mode: %+v err=%v", next.Groups, err)
	}
}
