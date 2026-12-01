package control

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"sluice/internal/routepolicy"
)

// A legal empty group name is a present string on the wire, not an omitted
// field. The GUI decoder requires the name key for every group kind, so a real
// GET must keep `"name":""` for legacy, allocation and instance groups.
func TestConfigGETKeepsEmptyGroupName(t *testing.T) {
	doc := ConfigDocument{
		RouterVersion: 7, Revision: "rev-empty-names",
		Groups: []routepolicy.Group{
			{ID: "legacy", Name: "", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Provider: "p"}}},
			{ID: "allocation", Name: "", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "p"}}},
			{ID: "instance", Name: "", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMin, Members: []routepolicy.Card{{Provider: "p", Model: "m"}}},
		},
	}
	h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
		Get: func(context.Context) (ConfigDocument, error) { return doc, nil },
	})
	w := allocationBoundaryRequest(h, http.MethodGet, "/api/v3/config", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var got struct {
		Groups []map[string]json.RawMessage `json:"groups"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Groups) != 3 {
		t.Fatalf("groups=%d body=%s", len(got.Groups), w.Body.String())
	}
	for i, id := range []string{"legacy", "allocation", "instance"} {
		name, ok := got.Groups[i]["name"]
		if !ok || string(name) != `""` {
			t.Fatalf("%s name=%s present=%t body=%s", id, name, ok, w.Body.String())
		}
	}
}
