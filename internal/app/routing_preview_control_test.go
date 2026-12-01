package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/targetgroup"
)

func previewFixture(t *testing.T, options ...func(*seams)) (*Dispatcher, *SnapshotProducer, string, control.ConfigurationAPI) {
	t.Helper()
	d, runtime, _, path, p := c2MutationCompositionFull(t, options...)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	other := doc.Providers[0]
	other.ID = "other"
	other.Models = other.Models[:1]
	doc.Providers = append(doc.Providers, other)
	schedules := []routepolicy.Schedule{{ID: "day", Timezone: "UTC", When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "18:00"}}}}
	groups := []routepolicy.Group{{ID: "auto", Kind: routepolicy.KindRules, Rules: []routepolicy.Rule{{ID: "day", If: "day", Then: routepolicy.Card{Provider: "fake"}}}, Else: &routepolicy.Card{Provider: "other"}}}
	doc.Links[0].Route = []routepolicy.Card{{Group: "auto"}, {Provider: "fake"}, {Provider: "other"}}
	doc.Links[0].Attempts = 4
	_, err = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links, Schedules: &schedules, Groups: &groups})
	if err != nil {
		t.Fatal(err)
	}
	return d, p, path, configurationForControl(d.router, runtime, path, catalog.Builtins(), nil, d.health)
}

func previewAt(t *testing.T, api control.ConfigurationAPI, at string, subject control.PreviewSubject, draft control.RoutingDraft) control.RoutingPreviewResult {
	t.Helper()
	result, err := api.PreviewRouting(context.Background(), control.RoutingPreviewRequest{At: at, Subject: subject, Draft: draft})
	if err != nil {
		t.Fatalf("preview failed: %v", err)
	}
	return result
}

func previewProviders(items []routepolicy.PlanItem) []string {
	return (routepolicy.Plan{Items: items}).Providers()
}

func TestRoutingPreviewRouteSavedOverlay(t *testing.T) {
	_, _, _, api := previewFixture(t)
	subject := control.PreviewSubject{Route: ptrString("build")}
	for _, tc := range []struct {
		at   string
		want []string
		next string
	}{
		{"2026-11-01T10:00:00Z", []string{"fake", "other"}, "2026-11-01T18:00:00Z"},
		{"2026-11-01T20:00:00Z", []string{"other", "fake"}, "2026-11-02T09:00:00Z"},
		{"2026-11-01T09:00:00Z", []string{"fake", "other"}, "2026-11-01T18:00:00Z"},
	} {
		r := previewAt(t, api, tc.at, subject, control.RoutingDraft{}).Route
		if r == nil || !reflect.DeepEqual(previewProviders(r.Order), tc.want) || r.Cut != 4 || len(r.Order[0].Source) == 0 || r.NextChange == nil || r.NextChange.At == nil || *r.NextChange.At != tc.next || len(r.NextOrder) != 2 || r.NextOrder[0].Provider == r.Order[0].Provider {
			t.Fatal("route order, provenance or next change mismatch")
		}
	}
	r := previewAt(t, api, "2026-11-01T20:00:00Z", subject, control.RoutingDraft{}).Route
	if len(r.Reasons) != 1 || r.Reasons[0].Code != "else_branch" || r.Reasons[0].Path != "groups[0].else" {
		t.Fatal("else explanation missing")
	}
}

func TestRoutingPreviewRoute(t *testing.T) {
	d, _, path, api := previewFixture(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"opendesign2", "commandcode", "opencode-go", "opendesign"} {
		provider := doc.Providers[0]
		provider.ID = id
		doc.Providers = append(doc.Providers, provider)
	}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatal(err)
	}
	policy := d.runtime.Load().Graph().RoutePolicy().Policy()
	policy.Schedules = append(policy.Schedules, routepolicy.Schedule{ID: "peak", Timezone: "UTC", When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "10:00", End: "18:00"}}})
	policy.Groups = append(policy.Groups, routepolicy.Group{ID: "group-1", Kind: "rules", Rules: []routepolicy.Rule{{ID: "peak", If: "peak", Then: routepolicy.Card{Provider: "opendesign2"}}}, Else: &routepolicy.Card{Provider: "commandcode"}})
	draft := control.RoutingDraft{Schedules: &policy.Schedules, Groups: &policy.Groups, Links: []credentials.RouterLink{{ID: "implementer", Models: []string{"large"}, Model: "large", Route: []routepolicy.Card{{Group: "group-1"}, {Provider: "commandcode"}, {Provider: "opencode-go"}, {Provider: "opendesign"}}}}}
	for _, tc := range []struct {
		at   string
		want []string
		next string
	}{
		{"2026-11-02T10:00:00Z", []string{"opendesign2", "commandcode", "opencode-go", "opendesign"}, "2026-11-02T18:00:00Z"},
		{"2026-11-02T20:00:00Z", []string{"commandcode", "opencode-go", "opendesign"}, "2026-11-03T10:00:00Z"},
		{"2026-11-02T09:00:00Z", []string{"commandcode", "opencode-go", "opendesign"}, "2026-11-02T10:00:00Z"},
	} {
		r := previewAt(t, api, tc.at, control.PreviewSubject{Route: ptrString("implementer")}, draft).Route
		if !reflect.DeepEqual(previewProviders(r.Order), tc.want) || r.Cut != 2 || r.NextChange == nil || r.NextChange.At == nil || *r.NextChange.At != tc.next {
			t.Fatal("spec example order/default attempts/next change mismatch")
		}
	}
}

func TestRoutingPreviewRouteWithPinShowsExpiry(t *testing.T) {
	_, _, _, api := previewFixture(t)
	r := previewAt(t, api, "2026-11-01T10:00:00Z", control.PreviewSubject{Route: ptrString("build"), Pin: ptrString("other")}, control.RoutingDraft{}).Route
	if !reflect.DeepEqual(previewProviders(r.Order), []string{"other", "fake"}) || r.PinExpiresAt == nil || *r.PinExpiresAt != "2026-11-01T18:00:00Z" || !reflect.DeepEqual(previewProviders(r.NextOrder), []string{"other", "fake"}) {
		t.Fatal("pin dedup/expiry/next order mismatch")
	}
	// At the next change a pin on fake must be gone, not prepended again.
	r = previewAt(t, api, "2026-11-01T10:00:00Z", control.PreviewSubject{Route: ptrString("build"), Pin: ptrString("fake")}, control.RoutingDraft{}).Route
	if r.NextOrder[0].Provider != "other" {
		t.Fatal("pin leaked into next order")
	}
}

func TestRoutingPreviewGroupAndSchedule(t *testing.T) {
	_, _, _, api := previewFixture(t)
	g := previewAt(t, api, "2026-11-01T10:00:00Z", control.PreviewSubject{Group: ptrString("auto")}, control.RoutingDraft{}).Group
	if g == nil || len(g.Order) != 1 || g.Order[0].Provider != "fake" || g.NextChange == nil {
		t.Fatal("group expansion missing")
	}
	s := previewAt(t, api, "2026-11-01T10:00:00Z", control.PreviewSubject{Schedule: ptrString("day")}, control.RoutingDraft{}).Schedule
	if s == nil || !s.Active || !s.Trace.Matched || s.NextChange == nil || s.NextChange.At == nil || *s.NextChange.At != "2026-11-01T18:00:00Z" {
		t.Fatal("schedule evaluation missing")
	}
}

func TestRoutingPreviewFixedRouteHasNullNextChange(t *testing.T) {
	_, _, _, api := previewFixture(t)
	draft := control.RoutingDraft{Links: []credentials.RouterLink{{ID: "build", Route: []routepolicy.Card{{Provider: "fake"}}}}}
	r := previewAt(t, api, "2026-11-01T10:00:00Z", control.PreviewSubject{Route: ptrString("build"), Pin: ptrString("other")}, draft).Route
	raw, _ := json.Marshal(r)
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	if string(fields["next_change"]) != "null" || string(fields["pin_expires_at"]) != "null" || string(fields["next_order"]) != "[]" || r.Cut != 4 {
		t.Fatal("fixed plan must expose explicit null next change and no invented next order")
	}
}

func TestRoutingPreviewStructureAndIncompatible(t *testing.T) {
	_, _, _, api := previewFixture(t)
	for _, tc := range []struct {
		name    string
		draft   control.RoutingDraft
		subject control.PreviewSubject
	}{
		{"unknown provider", control.RoutingDraft{Links: []credentials.RouterLink{{ID: "build", Route: []routepolicy.Card{{Provider: "missing"}}}}}, control.PreviewSubject{Route: ptrString("build")}},
		{"duplicate", control.RoutingDraft{Links: []credentials.RouterLink{{ID: "build", Route: []routepolicy.Card{{Provider: "fake"}, {Provider: "fake"}}}}}, control.PreviewSubject{Route: ptrString("build")}},
		{"cycle", control.RoutingDraft{Groups: &[]routepolicy.Group{{ID: "auto", Kind: "failover", Members: []routepolicy.Card{{Group: "auto"}}}}}, control.PreviewSubject{Group: ptrString("auto")}},
		{"unknown subject", control.RoutingDraft{}, control.PreviewSubject{Schedule: ptrString("missing")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := api.PreviewRouting(context.Background(), control.RoutingPreviewRequest{At: "2026-11-01T10:00:00Z", Draft: tc.draft, Subject: tc.subject})
			var field *control.ConfigError
			if !errors.As(err, &field) || field.Status != 422 || field.Path == "" {
				t.Fatal("structural error must return 422 with a schema path")
			}
		})
	}
	// other does not support small, even though its else branch is inactive.
	r := previewAt(t, api, "2026-11-01T10:00:00Z", control.PreviewSubject{Route: ptrString("build")}, control.RoutingDraft{Links: []credentials.RouterLink{{ID: "build", Model: "small"}}}).Route
	if !reflect.DeepEqual(r.Incompatible, []string{"other"}) {
		t.Fatal("incompatible must include all reachable branches")
	}
}

func TestRoutingPreviewNoSideEffects(t *testing.T) {
	armed := false
	d, _, path, api := previewFixture(t, func(s *seams) {
		compile := s.compileCandidate
		s.compileCandidate = func(doc credentials.RouterDocument, revision string) (*configured.View, error) {
			if armed {
				panic("preview published a draft")
			}
			return compile(doc, revision)
		}
		s.acquirePrimaryMutation = func() (func(), error) {
			if armed {
				panic("preview entered mutation")
			}
			return func() {}, nil
		}
		s.resolveCredential = func(context.Context, credentials.Ref) (string, error) {
			if armed {
				panic("preview resolved credentials")
			}
			return "synthetic", nil
		}
		s.saveSelection = func(context.Context, store.EndpointSelection) error {
			if armed {
				panic("preview wrote selection")
			}
			return nil
		}
		s.roundTrip = roundTripFunc(func(*http.Request) (*http.Response, error) { panic("preview contacted upstream") })
	})
	before, _ := os.ReadFile(path)
	view := d.runtime.Load()
	selection, _ := d.router.CurrentSelection("build")
	armed = true
	for _, subject := range []control.PreviewSubject{{Route: ptrString("build"), Pin: ptrString("other")}, {Group: ptrString("auto")}, {Schedule: ptrString("day")}} {
		previewAt(t, api, "2026-11-01T10:00:00Z", subject, control.RoutingDraft{})
	}
	after, _ := os.ReadFile(path)
	current, _ := d.router.CurrentSelection("build")
	if string(before) != string(after) || view != d.runtime.Load() || selection != current {
		t.Fatal("preview changed authority")
	}
}

func TestRoutingPreviewPinIgnoresNoOpBoundary(t *testing.T) {
	_, _, _, api := previewFixture(t)
	early := routepolicy.Schedule{ID: "early", Timezone: "UTC", When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "12:00"}}}
	day := routepolicy.Schedule{ID: "day", Timezone: "UTC", When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "18:00"}}}
	groups := []routepolicy.Group{
		{ID: "auto", Kind: "rules", Rules: []routepolicy.Rule{{ID: "early", If: "early", Then: routepolicy.Card{Group: "fixed"}}, {ID: "day", If: "day", Then: routepolicy.Card{Provider: "fake"}}}, Else: &routepolicy.Card{Provider: "other"}},
		{ID: "fixed", Kind: "failover", Members: []routepolicy.Card{{Provider: "fake"}}},
	}
	r := previewAt(t, api, "2026-11-01T10:00:00Z", control.PreviewSubject{Route: ptrString("build"), Pin: ptrString("other")}, control.RoutingDraft{Schedules: &[]routepolicy.Schedule{early, day}, Groups: &groups}).Route
	if r.PinExpiresAt == nil || *r.PinExpiresAt != "2026-11-01T18:00:00Z" {
		t.Fatal("pin expiry must ignore source-only boundaries")
	}
}

func TestSnapshotRoutingObject(t *testing.T) {
	at := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	d, p, _, _ := previewFixture(t, func(s *seams) { s.now = func() time.Time { return at } })
	if err := d.router.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.router.Pin(context.Background(), "build", "other", d.runtime.Load().Revision()); err != nil {
		t.Fatal(err)
	}
	s := p.routingStaticSnapshot(at)
	r := s.Selections[0].Routing
	if r == nil || r.Attempts != 4 || len(r.Plan) != 2 || r.Pin == nil || r.Pin.Provider != "other" || r.Pin.ExpiresAt == nil || r.Primary.Provider != "other" || r.Primary.By != "pin" || r.NextChange == nil || r.Unavailable == nil || r.ScheduleErrors == nil {
		t.Fatal("snapshot routing projection missing")
	}
	clone := cloneSnapshot(s)
	clone.Selections[0].Routing.Plan[0].Source[0].Kind = "changed"
	*clone.Selections[0].Routing.Pin.ExpiresAt = "changed"
	*clone.Selections[0].Routing.NextChange.At = "changed"
	if r.Plan[0].Source[0].Kind == "changed" || *r.Pin.ExpiresAt == "changed" || *r.NextChange.At == "changed" {
		t.Fatal("snapshot clone aliases routing")
	}
	if validateRoutingSnapshotMetadata(*p.loaded, d.runtime.Load(), p.configPath, s) != nil {
		t.Fatal("valid routing metadata rejected")
	}
	for _, mutate := range []func(*control.SelectionRouting){
		func(r *control.SelectionRouting) { r.Plan[0].Provider = "forged" },
		func(r *control.SelectionRouting) { r.Pin.Provider = "forged"; r.Primary.By = "plan" },
		func(r *control.SelectionRouting) {
			r.ScheduleErrors = []routepolicy.ScheduleError{{Schedule: "day", Group: "auto", Reason: "schedule_unavailable"}}
		},
	} {
		invalid := cloneSnapshot(s)
		mutate(invalid.Selections[0].Routing)
		if validateRoutingSnapshotMetadata(*p.loaded, d.runtime.Load(), p.configPath, invalid) == nil {
			t.Fatal("routing facts inconsistent with captured view were accepted")
		}
	}
}

func TestSnapshotSelectionSummaryIsRoutingOnly(t *testing.T) {
	_, p, _, _ := previewFixture(t)
	s := p.routingStaticSnapshot(time.Now())
	raw, _ := json.Marshal(s.Selections[0])
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	want := map[string]bool{"endpoint": true, "current": true, "generation": true, "selected_at": true, "default": true, "reset_from": true, "finishing_sessions": true, "routing": true}
	if len(fields) != len(want) {
		t.Fatalf("selection summary keys changed: %v", fields)
	}
	for key := range fields {
		if !want[key] {
			t.Fatalf("selection summary published an unexpected key %q", key)
		}
	}
}

func TestRoutingPreviewCoolingUsesSavedMemory(t *testing.T) {
	at := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	d, _, _, api := previewFixture(t, func(s *seams) { s.now = func() time.Time { return at } })
	coolingProvider(t, d, "fake", "large", "synthetic", "60")
	r := previewAt(t, api, "2025-01-01T00:00:00Z", control.PreviewSubject{Route: ptrString("build")}, control.RoutingDraft{}).Route
	if len(r.CoolingNow) != 1 || r.CoolingNow[0].Provider != "fake" || r.CoolingNow[0].RetryAt == nil || *r.CoolingNow[0].RetryAt != at.Add(time.Minute).Format(time.RFC3339Nano) {
		t.Fatal("preview must read current memory, not draft time or credentials")
	}
}

func TestRoutingPreviewElseReasonSurvivesDedup(t *testing.T) {
	_, _, _, api := previewFixture(t)
	draft := control.RoutingDraft{Links: []credentials.RouterLink{{ID: "build", Route: []routepolicy.Card{{Provider: "other"}, {Group: "auto"}}}}}
	r := previewAt(t, api, "2026-11-01T20:00:00Z", control.PreviewSubject{Route: ptrString("build")}, draft).Route
	if len(r.Order) != 1 || len(r.Reasons) != 1 || r.Reasons[0].Code != "else_branch" {
		t.Fatal("dedup must not hide the else explanation")
	}
}

func TestRoutingPreviewDepthAndLimits(t *testing.T) {
	_, _, _, api := previewFixture(t)
	for _, size := range []int{5, 65} {
		groups := []routepolicy.Group{}
		for i := 0; i < size; i++ {
			card := routepolicy.Card{Provider: "fake"}
			if i+1 < size {
				card = routepolicy.Card{Group: fmt.Sprintf("g%d", i+1)}
			}
			groups = append(groups, routepolicy.Group{ID: fmt.Sprintf("g%d", i), Kind: "failover", Members: []routepolicy.Card{card}})
		}
		_, err := api.PreviewRouting(context.Background(), control.RoutingPreviewRequest{At: "2026-11-01T10:00:00Z", Draft: control.RoutingDraft{Groups: &groups, Links: []credentials.RouterLink{{ID: "build", Route: []routepolicy.Card{{Group: "g0"}}}}}, Subject: control.PreviewSubject{Route: ptrString("build")}})
		var field *control.ConfigError
		if !errors.As(err, &field) || field.Status != 422 || field.Path == "" {
			t.Fatal("depth/count violation must return 422")
		}
	}
}

func TestRoutingPreviewHTTPDraftModelPresence(t *testing.T) {
	d, p, path, _ := previewFixture(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	// Load-tolerant saved state can hold a route whose model a reachable
	// branch does not support; omission must preserve that saved model.
	doc.Links[0].Model = "small"
	view, err := compileRouterDocument(*p.loaded, path, catalog.Builtins(), doc, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	runtime := session.NewRuntime(view)
	p.runtime = runtime
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil, d.health)
	h := control.NewConfigurationHandler(p, "fake-control", "127.0.0.1:8788", nil, api)
	request := func(link string) *httptest.ResponseRecorder {
		t.Helper()
		body := `{"at":"2026-11-01T10:00:00Z","draft":{"links":[` + link + `]},"subject":{"route":"build"}}`
		return c2APIRequest(h, "POST", "/api/v3/routing/preview", body)
	}
	w := request(`{"id":"build"}`)
	if w.Code != 200 {
		t.Fatalf("omitted model status=%d body=%s", w.Code, w.Body.String())
	}
	var result control.RoutingPreviewResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Route == nil {
		t.Fatalf("omitted model preview: %v %s", err, w.Body.String())
	}
	if !reflect.DeepEqual(previewProviders(result.Route.Order), []string{"fake", "other"}) || result.Route.Cut != 4 || !reflect.DeepEqual(result.Route.Incompatible, []string{"other"}) {
		t.Fatalf("omitted model must keep the saved model: %s", w.Body.String())
	}
	for _, tc := range []struct{ name, link, input string }{
		{"explicit empty", `{"id":"build","model":""}`, ""},
		{"invalid", `{"id":"build","model":"Bad Model"}`, "Bad Model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := request(tc.link)
			if w.Code != 422 || !strings.Contains(w.Body.String(), `"path":"links[0].model"`) || !strings.Contains(w.Body.String(), `"reason":"invalid model"`) {
				t.Fatalf("explicit model status=%d body=%s", w.Code, w.Body.String())
			}
			if tc.input != "" && strings.Contains(w.Body.String(), tc.input) {
				t.Fatalf("error reflected the input: %s", w.Body.String())
			}
		})
	}
}

func TestRoutingStaticBudgetReservesInactiveBranches(t *testing.T) {
	_, p, path, _ := previewFixture(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	members := []routepolicy.Card{}
	for i := 0; i < 16; i++ {
		provider := doc.Providers[0]
		provider.ID = fmt.Sprintf("p%062d", i)
		doc.Providers = append(doc.Providers, provider)
		members = append(members, routepolicy.Card{Provider: provider.ID})
	}
	doc.Groups = []routepolicy.Group{
		{ID: "auto", Kind: "rules", Rules: []routepolicy.Rule{{ID: "day", If: "day", Then: routepolicy.Card{Provider: "fake"}}}, Else: &routepolicy.Card{Group: "g2"}},
		{ID: "g2", Kind: "failover", Members: []routepolicy.Card{{Group: "g3"}}},
		{ID: "g3", Kind: "failover", Members: []routepolicy.Card{{Group: "g4"}}},
		{ID: "g4", Kind: "failover", Members: members},
	}
	doc.Links = nil
	for i := 0; i < 30; i++ {
		doc.Links = append(doc.Links, credentials.RouterLink{ID: fmt.Sprintf("r%d", i), Models: []string{"large"}, Model: "large", Attempts: 4, Route: []routepolicy.Card{{Group: "auto"}}})
	}
	view, err := compileRouterDocument(*p.loaded, path, catalog.Builtins(), doc, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	p.runtime = session.NewRuntime(view)
	at := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	s := p.routingStaticSnapshot(at)
	if validateRoutingSnapshotMetadata(*p.loaded, view, p.configPath, s) != nil {
		t.Fatal("fixture metadata invalid")
	}
	if err := validateRoutingStaticSnapshotBudget(*p.loaded, view, p.configPath, s); !errors.Is(err, control.ErrSnapshotStaticBudget) {
		t.Fatal("static budget must reserve inactive branches, pin and local-check observations")
	}
}
