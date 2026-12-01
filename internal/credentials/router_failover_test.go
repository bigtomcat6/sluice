package credentials

import (
	"encoding/json"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
	"strings"
	"testing"
)

func failoverDoc() RouterDocument {
	d := EmptyRouter()
	d.Version = 3
	empty := []targetgroup.Group{}
	d.TargetGroups = &empty
	d.Models = []RouterModel{{ID: "m", ContextLimit: 1000, OutputLimit: 100}}
	for _, id := range []string{"a", "b", "c"} {
		d.Providers = append(d.Providers, RouterProvider{ID: id, BaseURL: "https://p.invalid/v1", Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: "env", Env: "SYNTHETIC_KEY"}, Models: []RouterProviderModel{{Model: "m"}}})
	}
	d.Links = []RouterLink{{ID: "build", Models: []string{"m"}, Model: "m", Providers: []string{"a", "b", "c"}, Failover: &RouterFailover{Enabled: true, Providers: []string{"a", "b"}}}}
	return d
}
func TestFailoverConfigDefaultOffAndOldDocumentVersion(t *testing.T) {
	d := failoverDoc()
	raw, _ := json.Marshal(d)
	if _, e := ParseRouter(raw); e != nil {
		t.Fatal(e)
	}
	d.Version = 2
	raw, _ = json.Marshal(d)
	if _, e := ParseRouter(raw); e == nil {
		t.Fatal("old version accepted strategy")
	}
	d.Links[0].Failover = nil
	raw, _ = json.Marshal(d)
	if _, e := ParseRouter(raw); e != nil {
		t.Fatal("old document rejected", e)
	}
}
func TestFailoverConfigStrictShape(t *testing.T) {
	d := failoverDoc()
	raw, _ := json.Marshal(d)
	for _, obj := range []string{`{"enabled":true}`, `{"providers":[]}`, `{"enabled":null,"providers":[]}`, `{"enabled":true,"providers":["a","b"],"retry":3}`} {
		bad := strings.Replace(string(raw), `{"enabled":true,"providers":["a","b"]}`, obj, 1)
		if _, e := ParseRouter([]byte(bad)); e == nil {
			t.Fatal("malformed policy accepted", obj)
		}
	}
}
func TestFailoverCurrentModelAndCandidateShape(t *testing.T) {
	for _, ids := range [][]string{{}, {"a"}, {"a", "a"}, {"a", "b", "c", "d"}, {"outside", "b"}} {
		d := failoverDoc()
		d.Links[0].Failover.Providers = ids
		raw, _ := json.Marshal(d)
		if _, e := ParseRouter(raw); e == nil {
			t.Fatal("invalid candidates", ids)
		}
	}
	d := failoverDoc()
	d.Models = append(d.Models, RouterModel{ID: "other", ContextLimit: 100, OutputLimit: 10})
	d.Links[0].Models = append(d.Links[0].Models, "other")
	d.Providers[2].Models = append(d.Providers[2].Models, RouterProviderModel{Model: "other"})
	raw, _ := json.Marshal(d)
	if _, e := ParseRouter(raw); e != nil {
		t.Fatal("current model backups rejected", e)
	}
}
func TestBuildRouterCandidateUpgradesLegacyFailoverToV6(t *testing.T) {
	d := failoverDoc()
	links := append([]RouterLink{}, d.Links...)
	links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	links[0].Attempts = 1
	next, e := BuildRouterCandidate(d, d.Models, d.Providers, links, nil, nil, nil)
	if e != nil || next.Version != RouterVersionCurrent || len(next.Links) != 1 || next.Links[0].Failover != nil || next.Links[0].Providers != nil {
		t.Fatalf("legacy failover authority survived current build: %+v %v", next.Links, e)
	}
	if len(next.Links[0].Route) != 2 || next.Links[0].Attempts != 1 {
		t.Fatalf("v5 route/attempts lost: %+v", next.Links[0])
	}
}
