package credentials

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

func stringPointer(value string) *string { return &value }

func convertTestTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatalf("parse %q: %v", value, err)
	}
	return parsed
}

func convertTestModel() []RouterModel {
	return []RouterModel{{ID: "deepseek-v4.1-flash", ContextLimit: 128000, OutputLimit: 8192}}
}

func convertTestProviders() []RouterProvider {
	model := []RouterProviderModel{{Model: "deepseek-v4.1-flash"}}
	auth := RouterAuth{Type: "api", Key: "FAKE_ONLY"}
	preset := "deepseek"
	return []RouterProvider{
		{ID: "opendesign2", Preset: &preset, Auth: auth, Models: model},
		{ID: "commandcode", Preset: &preset, Auth: auth, Models: model},
		{ID: "opencode-go", Preset: &preset, Auth: auth, Models: model},
		{ID: "opendesign", Preset: &preset, Auth: auth, Models: model},
	}
}

func convertPeakCondition() targetgroup.Condition {
	return targetgroup.Condition{All: []targetgroup.Condition{
		{Weekday: []int{1, 2, 3, 4, 5}},
		{Any: []targetgroup.Condition{
			{Time: &targetgroup.TimeCondition{Start: "09:00", End: "12:00"}},
			{Time: &targetgroup.TimeCondition{Start: "14:00", End: "18:00"}},
		}},
	}}
}

func convertPeakGroup(id string) targetgroup.Group {
	return targetgroup.Group{
		ID: id, Name: "dp高峰", Timezone: "Asia/Shanghai",
		Members:       []string{"opendesign2", "commandcode"},
		Rules:         []targetgroup.Rule{{ID: "r1", Name: "高峰", When: convertPeakCondition(), Target: "opendesign2"}},
		DefaultTarget: "commandcode",
	}
}

func convertImplementerLink(groupID string, failover *RouterFailover) RouterLink {
	link := RouterLink{
		ID:     "implementer",
		Models: []string{"deepseek-v4.1-flash"},
		Model:  "deepseek-v4.1-flash",
	}
	if groupID != "" {
		link.TargetGroup = stringPointer(groupID)
	}
	link.Failover = failover
	return link
}

func TestConvertTargetGroupToSchedulesAndRules(t *testing.T) {
	group := convertPeakGroup("dp-peak")
	doc := RouterDocument{
		Version:      4,
		Models:       convertTestModel(),
		Providers:    convertTestProviders(),
		Links:        []RouterLink{convertImplementerLink("dp-peak", nil)},
		TargetGroups: &[]targetgroup.Group{group},
		Retired:      RouterRetired{Providers: []string{}},
	}
	converted, report, err := ConvertRouterToV5(doc, map[string]string{"implementer": "opendesign2"},
		convertTestTime(t, "2026-11-05T10:00:00+08:00"))
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if converted.Version != 5 || converted.TargetGroups != nil {
		t.Fatalf("document header: version=%d targetGroups=%v", converted.Version, converted.TargetGroups)
	}
	if len(converted.Schedules) != 1 {
		t.Fatalf("schedules: %+v", converted.Schedules)
	}
	schedule := converted.Schedules[0]
	if schedule.ID != "dp-peak-r1" || schedule.Name != "高峰" || schedule.Timezone != "Asia/Shanghai" {
		t.Fatalf("schedule: %+v", schedule)
	}
	if len(converted.Groups) != 1 || converted.Groups[0].Kind != routepolicy.KindRules {
		t.Fatalf("groups: %+v", converted.Groups)
	}
	g := converted.Groups[0]
	if g.ID != "dp-peak" || len(g.Rules) != 1 || g.Rules[0].If != "dp-peak-r1" ||
		g.Rules[0].Then.Provider != "opendesign2" || g.Else == nil || g.Else.Provider != "commandcode" {
		t.Fatalf("rules group: %+v", g)
	}
	if dropped := report.DroppedMembers["dp-peak"]; !slices.Equal(dropped, []string{"opendesign2", "commandcode"}) {
		t.Fatalf("dropped members: %v", dropped)
	}
	if route := report.Routes["implementer"]; len(route.Route) != 1 || route.Route[0].Group != "dp-peak" || route.Attempts != 1 {
		t.Fatalf("report route: %+v", route)
	}
}

func TestConvertEmptyTargetGroupRulesProducesValidV5(t *testing.T) {
	doc := RouterDocument{
		Version:   4,
		Models:    convertTestModel(),
		Providers: convertTestProviders(),
		Links:     []RouterLink{convertImplementerLink("empty", nil)},
		TargetGroups: &[]targetgroup.Group{{
			ID: "empty", Name: "Empty", Timezone: "UTC",
			Members: []string{"commandcode"}, Rules: []targetgroup.Rule{},
			DefaultTarget: "commandcode",
		}},
		Retired: RouterRetired{Providers: []string{}},
	}
	converted, _, err := ConvertRouterToV5(doc, map[string]string{"implementer": "opendesign2"}, convertTestTime(t, "2026-11-05T10:00:00+08:00"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(converted)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseRouter(raw); err != nil {
		t.Fatalf("empty rules group did not round trip: %v", err)
	}
	if len(converted.Groups) != 1 || converted.Groups[0].Rules == nil || converted.Groups[0].Else == nil {
		t.Fatalf("empty rules group shape: %+v", converted.Groups)
	}
}

func TestConvertMergesIdenticalSchedules(t *testing.T) {
	a := convertPeakGroup("tg-a")
	b := convertPeakGroup("tg-b")
	b.Rules[0].Name = "晚点"
	doc := RouterDocument{
		Version:      4,
		Models:       convertTestModel(),
		Providers:    convertTestProviders(),
		Links:        []RouterLink{convertImplementerLink("tg-a", nil)},
		TargetGroups: &[]targetgroup.Group{a, b},
		Retired:      RouterRetired{Providers: []string{}},
	}
	converted, report, err := ConvertRouterToV5(doc, nil, convertTestTime(t, "2026-11-05T10:00:00+08:00"))
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if len(converted.Schedules) != 1 {
		t.Fatalf("schedules must merge into one: %+v", converted.Schedules)
	}
	id := converted.Schedules[0].ID
	if len(converted.Groups) != 2 {
		t.Fatalf("groups: %d", len(converted.Groups))
	}
	for _, g := range converted.Groups {
		if len(g.Rules) != 1 || g.Rules[0].If != id {
			t.Fatalf("group %s references %v, want %s", g.ID, g.Rules[0].If, id)
		}
	}
	origins := report.MergedSchedules[id]
	if len(origins) != 2 {
		t.Fatalf("merged origins: %+v", origins)
	}
}

func TestConvertRouteListAndAttempts(t *testing.T) {
	group := convertPeakGroup("dp-peak")
	doc := RouterDocument{
		Version:   4,
		Models:    convertTestModel(),
		Providers: convertTestProviders(),
		Links: []RouterLink{
			convertImplementerLink("dp-peak", &RouterFailover{Enabled: true,
				Providers: []string{"commandcode", "opencode-go", "opendesign"}}),
			{ID: "plain", Models: []string{"deepseek-v4.1-flash"}, Model: "deepseek-v4.1-flash",
				Failover: &RouterFailover{Enabled: false, Providers: []string{"commandcode"}}},
		},
		TargetGroups: &[]targetgroup.Group{group},
		Retired:      RouterRetired{Providers: []string{}},
	}
	current := map[string]string{"plain": "opendesign2", "implementer": "opendesign2"}
	converted, report, err := ConvertRouterToV5(doc, current, convertTestTime(t, "2026-11-05T10:00:00+08:00"))
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	want := []routepolicy.Card{{Group: "dp-peak"}, {Provider: "commandcode"},
		{Provider: "opencode-go"}, {Provider: "opendesign"}}
	if !slices.Equal(converted.Links[0].Route, want) || converted.Links[0].Attempts != 2 {
		t.Fatalf("implementer route: %+v attempts %d", converted.Links[0].Route, converted.Links[0].Attempts)
	}
	if len(converted.Links[1].Route) != 1 || converted.Links[1].Route[0].Provider != "opendesign2" ||
		converted.Links[1].Attempts != 1 {
		t.Fatalf("plain route: %+v attempts %d", converted.Links[1].Route, converted.Links[1].Attempts)
	}
	if unused := report.UnusedFailover["plain"]; !slices.Equal(unused, []string{"commandcode"}) {
		t.Fatalf("unused failover: %v", unused)
	}
}

func TestConvertInvalidCurrentIsIgnored(t *testing.T) {
	glmOnly := RouterProvider{ID: "glm-only", Preset: stringPointer("deepseek"),
		Auth:   RouterAuth{Type: "api", Key: "FAKE_ONLY"},
		Models: []RouterProviderModel{{Model: "glm-5"}}}
	doc := RouterDocument{
		Version:   4,
		Models:    convertTestModel(),
		Providers: append(convertTestProviders(), glmOnly),
		Links: []RouterLink{
			{ID: "gone", Models: []string{"deepseek-v4.1-flash"}, Model: "deepseek-v4.1-flash",
				Failover: &RouterFailover{Enabled: true, Providers: []string{"commandcode", "opencode-go"}}},
			{ID: "incompatible", Models: []string{"deepseek-v4.1-flash"}, Model: "deepseek-v4.1-flash",
				Failover: &RouterFailover{Enabled: false, Providers: []string{"commandcode"}}},
		},
		Retired: RouterRetired{Providers: []string{}},
	}
	current := map[string]string{"gone": "ghost", "incompatible": "glm-only"}
	converted, _, err := ConvertRouterToV5(doc, current, convertTestTime(t, "2026-11-05T10:00:00+08:00"))
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	// Review Focus 5: an invalid current selection is treated as none; enabled
	// failover keeps only the candidates, disabled failover leaves an empty list.
	wantGone := []routepolicy.Card{{Provider: "commandcode"}, {Provider: "opencode-go"}}
	if !slices.Equal(converted.Links[0].Route, wantGone) {
		t.Fatalf("gone route: %+v", converted.Links[0].Route)
	}
	if len(converted.Links[1].Route) != 0 {
		t.Fatalf("incompatible route: %+v", converted.Links[1].Route)
	}
}

func TestConvertKeepsUnreferencedGroup(t *testing.T) {
	group := convertPeakGroup("spare")
	doc := RouterDocument{
		Version:      4,
		Models:       convertTestModel(),
		Providers:    convertTestProviders(),
		Links:        []RouterLink{{ID: "plain", Models: []string{"deepseek-v4.1-flash"}, Model: "deepseek-v4.1-flash"}},
		TargetGroups: &[]targetgroup.Group{group},
		Retired:      RouterRetired{Providers: []string{}},
	}
	converted, report, err := ConvertRouterToV5(doc, map[string]string{"plain": "opendesign2"},
		convertTestTime(t, "2026-11-05T10:00:00+08:00"))
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if len(converted.Groups) != 1 || converted.Groups[0].ID != "spare" {
		t.Fatalf("groups: %+v", converted.Groups)
	}
	if len(converted.Schedules) != 1 {
		t.Fatalf("schedules: %+v", converted.Schedules)
	}
	if dropped := report.DroppedMembers["spare"]; len(dropped) != 2 {
		t.Fatalf("dropped members: %v", dropped)
	}
}

func TestConvertResultParsesAsV5(t *testing.T) {
	peak := convertPeakGroup("dp-peak")
	fixtures := []struct {
		name string
		doc  RouterDocument
	}{
		{"v1", RouterDocument{
			Version:   1,
			Models:    convertTestModel(),
			Providers: convertTestProviders(),
			Links:     []RouterLink{{ID: "plain", Models: []string{"deepseek-v4.1-flash"}, Model: "deepseek-v4.1-flash"}},
			Retired:   RouterRetired{Providers: []string{}},
		}},
		{"v2", RouterDocument{
			Version:      2,
			Models:       convertTestModel(),
			Providers:    convertTestProviders(),
			Links:        []RouterLink{convertImplementerLink("dp-peak", nil)},
			TargetGroups: &[]targetgroup.Group{peak},
			Retired:      RouterRetired{Providers: []string{}},
		}},
		{"v3", RouterDocument{
			Version:      3,
			Models:       convertTestModel(),
			Providers:    convertTestProviders(),
			Links:        []RouterLink{convertImplementerLink("dp-peak", &RouterFailover{Enabled: true, Providers: []string{"commandcode", "opencode-go"}})},
			TargetGroups: &[]targetgroup.Group{peak},
			Retired:      RouterRetired{Providers: []string{}},
		}},
		{"v4", RouterDocument{
			Version:      4,
			Models:       convertTestModel(),
			Providers:    convertTestProviders(),
			Links:        []RouterLink{convertImplementerLink("dp-peak", &RouterFailover{Enabled: true, Providers: []string{"commandcode", "opencode-go", "opendesign"}})},
			TargetGroups: &[]targetgroup.Group{peak},
			Retired:      RouterRetired{Providers: []string{}},
		}},
	}
	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			converted, _, err := ConvertRouterToV5(fx.doc, map[string]string{"implementer": "opendesign2", "plain": "opendesign2"},
				convertTestTime(t, "2026-11-05T10:00:00+08:00"))
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			raw, err := json.Marshal(converted)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if _, err := ParseRouter(raw); err != nil {
				t.Fatalf("converted %s does not parse as v5: %v\nraw: %s", fx.name, err, raw)
			}
		})
	}
}

func TestConvertPreservesProviderAuthV1ToV4(t *testing.T) {
	const (
		modelJSON     = `{"id":"deepseek-v4.1-flash","context_limit":128000,"output_limit":8192}`
		linkJSON      = `[{"id":"build","models":["deepseek-v4.1-flash"],"model":"deepseek-v4.1-flash"}]`
		providersJSON = `[{"id":"api-auth","preset":"deepseek","auth":{"type":"api","key":"SYNTHETIC_ROUTER_API_KEY"},"models":[{"model":"deepseek-v4.1-flash"}]},` +
			`{"id":"opencode-auth","preset":"deepseek","auth":{"type":"opencode","ref":"synthetic-opencode-entry"},"models":[{"model":"deepseek-v4.1-flash"}]},` +
			`{"id":"env-auth","preset":"deepseek","auth":{"type":"env","env":"SYNTH_ROUTER_AUTH_ENV"},"models":[{"model":"deepseek-v4.1-flash"}]}]`
	)
	want := map[string]RouterAuth{
		"api-auth":      {Type: "api", Key: "SYNTHETIC_ROUTER_API_KEY"},
		"opencode-auth": {Type: "opencode", Ref: "synthetic-opencode-entry"},
		"env-auth":      {Type: "env", Env: "SYNTH_ROUTER_AUTH_ENV"},
	}
	fixtures := []struct {
		name string
		raw  string
	}{
		{"v1", `{"version":1,"models":[` + modelJSON + `],"providers":` + providersJSON + `,"links":` + linkJSON + `,"retired":{"providers":[]}}`},
		{"v2", `{"version":2,"models":[` + modelJSON + `],"providers":` + providersJSON + `,"links":` + linkJSON + `,"target_groups":[],"retired":{"providers":[]}}`},
		{"v3", `{"version":3,"models":[` + modelJSON + `],"providers":` + providersJSON + `,"links":` + linkJSON + `,"target_groups":[],"retired":{"providers":[]}}`},
		{"v4", `{"version":4,"models":[` + modelJSON + `],"providers":` + providersJSON + `,"links":` + linkJSON + `,"target_groups":[],"retired":{"providers":[]}}`},
	}
	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			doc, err := ParseRouter([]byte(fx.raw))
			if err != nil {
				t.Fatalf("parse fixture: %v", err)
			}
			before := make(map[string]RouterAuth, len(doc.Providers))
			for _, provider := range doc.Providers {
				wantAuth, ok := want[provider.ID]
				if !ok {
					t.Fatalf("fixture provider %q has no expected auth", provider.ID)
				}
				if provider.Auth != wantAuth {
					t.Fatalf("fixture provider %s auth = %+v, want %+v", provider.ID, provider.Auth, wantAuth)
				}
				before[provider.ID] = provider.Auth
			}
			if len(before) != len(want) {
				t.Fatalf("fixture providers = %d, want %d", len(before), len(want))
			}

			converted, _, err := ConvertRouterToV5(doc, map[string]string{"build": "api-auth"},
				convertTestTime(t, "2026-11-05T10:00:00+08:00"))
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			checkAuth := func(stage string, providers []RouterProvider) {
				t.Helper()
				if len(providers) != len(want) {
					t.Fatalf("%s providers = %d, want %d", stage, len(providers), len(want))
				}
				for _, provider := range providers {
					wantAuth, ok := want[provider.ID]
					if !ok {
						t.Fatalf("%s unexpected provider %q", stage, provider.ID)
					}
					beforeAuth, ok := before[provider.ID]
					if !ok {
						t.Fatalf("%s provider %q missing from preconversion snapshot", stage, provider.ID)
					}
					if provider.Auth != beforeAuth {
						t.Fatalf("%s provider %s auth = %+v, changed from preconversion %+v", stage, provider.ID, provider.Auth, beforeAuth)
					}
					if provider.Auth != wantAuth {
						t.Fatalf("%s provider %s auth = %+v, want %+v", stage, provider.ID, provider.Auth, wantAuth)
					}
				}
			}
			checkAuth("converted", converted.Providers)

			raw, err := json.Marshal(converted)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			roundTrip, err := ParseRouter(raw)
			if err != nil {
				t.Fatalf("converted %s does not parse as v5: %v\nraw: %s", fx.name, err, raw)
			}
			checkAuth("parsed v5", roundTrip.Providers)
		})
	}
}

func TestConversionReportWriteRead(t *testing.T) {
	dir := t.TempDir()
	report := ConversionReport{
		FromVersion:    4,
		ConvertedAt:    convertTestTime(t, "2026-11-05T10:00:00+08:00"),
		DroppedMembers: map[string][]string{"dp-peak": {"opendesign2"}},
		Routes:         map[string]ConvertedRoute{"implementer": {Route: []routepolicy.Card{{Group: "dp-peak"}}, Attempts: 2}},
	}
	if err := WriteConversionReport(dir, report); err != nil {
		t.Fatalf("write: %v", err)
	}
	read, raw, ok, err := ReadConversionReport(dir)
	if err != nil || !ok {
		t.Fatalf("read: ok=%v err=%v", ok, err)
	}
	if read.FromVersion != 4 || read.DroppedMembers["dp-peak"][0] != "opendesign2" {
		t.Fatalf("report: %+v", read)
	}
	if len(raw) == 0 {
		t.Fatal("raw bytes missing")
	}
	updated := report
	updated.DroppedMembers = map[string][]string{"dp-peak": {"commandcode"}}
	if err := WriteConversionReport(dir, updated); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	reread, _, _, err := ReadConversionReport(dir)
	if err != nil || reread.DroppedMembers["dp-peak"][0] != "commandcode" {
		t.Fatalf("rewritten report: %+v err=%v", reread, err)
	}
}

func TestConvertEquivalence(t *testing.T) {
	for _, at := range []string{
		"2026-11-05T08:59:59+08:00", "2026-11-05T09:00:00+08:00",
		"2026-11-05T11:59:59+08:00", "2026-11-05T12:00:00+08:00", "2026-11-07T10:00:00+08:00",
		"2026-03-08T01:59:59-05:00", "2026-03-08T03:00:00-04:00",
	} {
		instant := convertTestTime(t, at)
		for _, fx := range equivalenceFixtures() {
			old, next := legacyCandidates(t, fx, instant), convertedCandidates(t, fx, instant)
			if !slices.Equal(old, next) {
				t.Fatalf("%s %s: old=%v new=%v", fx.name, at, old, next)
			}
		}
	}
}

type equivalenceFixture struct {
	name    string
	doc     RouterDocument
	group   *targetgroup.Group
	link    RouterLink
	current map[string]string
}

func equivalenceFixtures() []equivalenceFixture {
	peak := convertPeakGroup("dp-peak")
	ny := targetgroup.Group{
		ID: "ny-hours", Name: "NY", Timezone: "America/New_York",
		Members: []string{"opendesign2", "commandcode"},
		Rules: []targetgroup.Rule{{ID: "r1", Name: "白天",
			When:   targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "17:00"}},
			Target: "opendesign2"}},
		DefaultTarget: "commandcode",
	}
	return []equivalenceFixture{
		{
			name: "sh-peak",
			doc: RouterDocument{
				Version:      4,
				Models:       convertTestModel(),
				Providers:    convertTestProviders(),
				Links:        []RouterLink{convertImplementerLink("dp-peak", &RouterFailover{Enabled: true, Providers: []string{"commandcode", "opencode-go", "opendesign"}})},
				TargetGroups: &[]targetgroup.Group{peak},
				Retired:      RouterRetired{Providers: []string{}},
			},
			group:   &peak,
			link:    convertImplementerLink("dp-peak", &RouterFailover{Enabled: true, Providers: []string{"commandcode", "opencode-go", "opendesign"}}),
			current: map[string]string{"implementer": "opendesign2"},
		},
		{
			name: "ny",
			doc: RouterDocument{
				Version:      4,
				Models:       convertTestModel(),
				Providers:    convertTestProviders(),
				Links:        []RouterLink{convertImplementerLink("ny-hours", &RouterFailover{Enabled: true, Providers: []string{"commandcode", "opendesign"}})},
				TargetGroups: &[]targetgroup.Group{ny},
				Retired:      RouterRetired{Providers: []string{}},
			},
			group:   &ny,
			link:    convertImplementerLink("ny-hours", &RouterFailover{Enabled: true, Providers: []string{"commandcode", "opendesign"}}),
			current: map[string]string{"implementer": "commandcode"},
		},
	}
}

// legacyCandidates reproduces the pre-conversion behavior: the target group
// decision (or the current selection) followed by the enabled failover
// candidates, deduplicated, cut at the legacy attempt count.
func legacyCandidates(t *testing.T, fx equivalenceFixture, instant time.Time) []string {
	t.Helper()
	var first string
	if fx.link.TargetGroup != nil {
		compiled, err := targetgroup.Compile(*fx.group)
		if err != nil {
			t.Fatalf("compile legacy group: %v", err)
		}
		first = compiled.Decide(instant).Target
	} else {
		first = fx.current[fx.link.ID]
	}
	out := []string{first}
	if fx.link.Failover != nil && fx.link.Failover.Enabled {
		for _, provider := range fx.link.Failover.Providers {
			if !slices.Contains(out, provider) {
				out = append(out, provider)
			}
		}
	}
	limit := 1
	if fx.link.Failover != nil && fx.link.Failover.Enabled {
		limit = 2
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func convertedCandidates(t *testing.T, fx equivalenceFixture, instant time.Time) []string {
	t.Helper()
	converted, _, err := ConvertRouterToV5(fx.doc, fx.current, instant)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	compiled, err := CompileRouterPolicy(converted, routepolicy.ModeSave)
	if err != nil {
		t.Fatalf("compile converted: %v", err)
	}
	link := converted.Links[0]
	providers := compiled.Expand(link.Route, instant).Providers()
	if len(providers) > link.Attempts {
		providers = providers[:link.Attempts]
	}
	return providers
}
