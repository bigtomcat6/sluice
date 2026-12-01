package routepolicy_test

import (
	"encoding/json"
	"testing"
	"time"

	"sluice/internal/routepolicy"
)

func compileExtGroups(t *testing.T, raw string) (*routepolicy.Compiled, error) {
	t.Helper()
	groups, err := routepolicy.DecodeGroups(json.RawMessage(raw), "groups")
	if err != nil {
		return nil, err
	}
	providers := routepolicy.ProviderModels{"p": {"m": true}}
	return routepolicy.Compile(routepolicy.Policy{Groups: groups}, providers, routepolicy.ModeSave)
}

func TestWeightedAllocationModeCompiles(t *testing.T) {
	compiled, err := compileExtGroups(t, `[{"id":"g","kind":"allocation","mode":"weighted","members":[{"provider":"p","weight":2}]}]`)
	if err != nil {
		t.Fatal(err)
	}
	policy := compiled.Policy()
	if policy.Groups[0].Mode != "weighted" {
		t.Fatalf("mode = %q", policy.Groups[0].Mode)
	}
	if policy.Groups[0].Members[0].Weight == nil || *policy.Groups[0].Members[0].Weight != 2 {
		t.Fatalf("weight not retained: %+v", policy.Groups[0].Members[0])
	}
}

func TestRoutingExtensionModesCompileAsSequential(t *testing.T) {
	for _, mode := range []string{"quota_first", "pace", "fastest"} {
		t.Run(mode, func(t *testing.T) {
			if _, err := compileExtGroups(t, `[{"id":"g","kind":"allocation","mode":"`+mode+`","members":[{"provider":"p"}]}]`); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestExecutionKeepsExtensionModeOnlyInConfigDeclaration(t *testing.T) {
	for _, mode := range []string{"quota_first", "pace", "fastest", "weighted"} {
		t.Run(mode, func(t *testing.T) {
			members := `{"provider":"p"}`
			if mode == "weighted" {
				members = `{"provider":"p","weight":2}`
			}
			compiled, err := compileExtGroups(t, `[{"id":"g","kind":"allocation","mode":"`+mode+`","members":[`+members+`]}]`)
			if err != nil {
				t.Fatal(err)
			}
			if got := compiled.Policy().Groups[0].Mode; got != mode {
				t.Fatalf("declared mode = %q, want %q", got, mode)
			}
			tree := compiled.Execution([]routepolicy.Card{{Group: "g"}}, time.Unix(0, 0))
			if len(tree.Items) != 1 || tree.Items[0].Kind != routepolicy.KindAllocation {
				t.Fatalf("tree = %+v", tree.Items)
			}
			if got := tree.Items[0].Mode; got != routepolicy.ModeSequential {
				t.Fatalf("execution mode = %q, want sequential", got)
			}
		})
	}
}

func TestWeightPlacementRejected(t *testing.T) {
	cases := []struct{ name, raw, path string }{
		{"failover", `[{"id":"g","kind":"failover","members":[{"provider":"p","weight":1}]}]`, "groups[0].members[0].weight"},
		{"rules then", `[{"id":"g","kind":"rules","rules":[{"id":"r","if":"s","then":{"provider":"p","weight":1}}],"else":{"provider":"p"}}]`, "groups[0].rules[0].then.weight"},
		{"rules else", `[{"id":"g","kind":"rules","rules":[],"else":{"provider":"p","weight":1}}]`, "groups[0].else.weight"},
		{"sequential", `[{"id":"g","kind":"allocation","mode":"sequential","members":[{"provider":"p","weight":1}]}]`, "groups[0].members[0].weight"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compileExtGroups(t, tc.raw)
			ve, ok := err.(*routepolicy.ValidationError)
			if !ok || ve.Path != tc.path {
				t.Fatalf("error = %v, want path %s", err, tc.path)
			}
		})
	}
}

func TestWeightBoundsAtDecode(t *testing.T) {
	for _, raw := range []string{`[{"id":"g","kind":"allocation","mode":"weighted","members":[{"provider":"p","model":"m","weight":0}]}]`, `[{"id":"g","kind":"allocation","mode":"weighted","members":[{"provider":"p","model":"m","weight":101}]}]`} {
		if _, err := routepolicy.DecodeGroups(json.RawMessage(raw), "groups"); err == nil {
			t.Fatalf("expected rejection for %s", raw)
		}
	}
}

func TestWeightOnRouteListRejected(t *testing.T) {
	compiled, err := compileExtGroups(t, `[]`)
	if err != nil {
		t.Fatal(err)
	}
	weight := 2
	err = compiled.ValidateRouteStructure("links[0].route", []routepolicy.Card{{Provider: "p", Model: "m", Weight: &weight}}, 1)
	ve, ok := err.(*routepolicy.ValidationError)
	if !ok || ve.Path != "links[0].route[0].weight" {
		t.Fatalf("error = %v", err)
	}
}
