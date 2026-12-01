package session

import (
	"context"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/targetgroup"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDecisionTraceTTLAtEquality(t *testing.T) {
	doc := c2Document()
	ttl := 2
	doc.Providers[0].CacheTTLSeconds = &ttl
	h := newConfigHarness(t, doc)
	first := h.begin(t, "user")
	h.r.End(first, h.now, nil, false)
	if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(2 * time.Second)
	next := h.begin(t, "assistant")
	d, err := h.st.ReadDecision(context.Background(), next.RequestID)
	if err != nil || d.SelectedProvider != "b" || d.AdmittedProvider != "a" || d.CacheTTLSeconds == nil || *d.CacheTTLSeconds != 2 || d.BindingLastActivityMS == nil || *d.BindingLastActivityMS != first.StartedAt.UnixMilli() {
		t.Fatalf("trace=%+v err=%v", d, err)
	}
}
func TestDecisionSourceMapping(t *testing.T) {
	doc := c2Document()
	doc.Schedules = []routepolicy.Schedule{{ID: "on", Name: "On", Timezone: "UTC", When: targetgroup.Condition{Weekday: []int{1, 2, 3, 4, 5, 6, 7}}}}
	elseCard := routepolicy.Card{Provider: "b"}
	doc.Groups = []routepolicy.Group{{ID: "g", Name: "G", Kind: routepolicy.KindRules,
		Rules: []routepolicy.Rule{{ID: "r", If: "on", Then: routepolicy.Card{Provider: "a"}}}, Else: &elseCard}}
	doc.Links[0].Route = []routepolicy.Card{{Group: "g"}}
	view, err := c2Compile(filepath.Join(t.TempDir(), "router.json"), doc, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	ep, ok := view.Graph().Endpoint("build")
	if !ok {
		t.Fatal("endpoint missing")
	}
	route, err := view.Graph().Route("build", "a")
	if err != nil {
		t.Fatal(err)
	}
	plain := routepolicy.PlanItem{Provider: "b", Source: []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: 0}}}
	rule := routepolicy.PlanItem{Provider: "a", Source: []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: 0}, {Kind: routepolicy.StepGroup, ID: "g"}, {Kind: routepolicy.StepRule, ID: "r"}}}
	otherwise := routepolicy.PlanItem{Provider: "b", Source: []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: 0}, {Kind: routepolicy.StepGroup, ID: "g"}, {Kind: routepolicy.StepElse}}}
	at := time.Date(2026, 10, 27, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		item       routepolicy.PlanItem
		pin        bool
		wantSource string
		wantGroup  string
		wantRule   string
		wantTrace  bool
	}{
		{"plain_plan_item", plain, false, "manual", "", "", false},
		{"pin", plain, true, "manual", "", "", false},
		{"rules_branch", rule, false, "target_group", "g", "r", true},
		{"rules_else", otherwise, false, "target_group", "g", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cell := &selectionCell{}
			if tc.pin {
				cell.pin = &Pin{Provider: tc.item.Provider, PinnedAt: at}
			}
			current := store.EndpointSelection{EndpointID: "build", ProviderID: tc.item.Provider, Generation: 1}
			trace := (&Router{}).captureDecision(admissionSelection{view: view, cell: cell}, ep, route, current, store.TurnBinding{}, true, routepolicy.Plan{Items: []routepolicy.PlanItem{tc.item}}, at)
			group, rule := "", ""
			if trace.GroupID != nil {
				group = *trace.GroupID
			}
			if trace.RuleID != nil {
				rule = *trace.RuleID
			}
			if trace.Source != tc.wantSource || group != tc.wantGroup || rule != tc.wantRule || (len(trace.Conditions) > 0) != tc.wantTrace {
				t.Fatalf("trace=%+v", trace)
			}
		})
	}
}

func TestDecisionTraceLimitPreservesValidJSON(t *testing.T) {
	d := &store.DecisionTrace{State: "complete"}
	c := targetgroup.ConditionTrace{Path: strings.Repeat("a", 128), Kind: "all", Matched: true}
	for i := 0; i < 129; i++ {
		appendDecisionConditions(d, c)
	}
	if d.State != "truncated" || len(d.Conditions) != 128 {
		t.Fatalf("unbounded conditions %d %s", len(d.Conditions), d.State)
	}
}
