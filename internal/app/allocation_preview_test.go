package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/catalog"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/health"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/targetgroup"
)

func allocationPreviewProvider(t *testing.T, doc credentials.RouterDocument, id string, concurrency *int) credentials.RouterProvider {
	t.Helper()
	if len(doc.Providers) == 0 {
		t.Fatal("fixture has no provider to clone")
	}
	provider := doc.Providers[0]
	provider.ID = id
	provider.Name = "Provider " + id
	provider.Models = append([]credentials.RouterProviderModel(nil), doc.Providers[0].Models...)
	for i := range provider.Models {
		provider.Models[i].Limits = nil
	}
	if concurrency != nil {
		provider.Limits = &credentials.RouterLimits{Concurrency: concurrency}
	} else {
		provider.Limits = nil
	}
	return provider
}

func putAllocationPreviewConfig(t *testing.T, d *Dispatcher, runtime *session.Runtime, doc credentials.RouterDocument, providers []credentials.RouterProvider, schedules []routepolicy.Schedule, groups []routepolicy.Group, route []routepolicy.Card) {
	t.Helper()
	doc.Providers = providers
	doc.Links = []credentials.RouterLink{{
		ID:       "build",
		Models:   []string{"large", "small"},
		Model:    "large",
		Attempts: 4,
		Route:    route,
	}}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: runtime.Load().Revision(),
		Models:       doc.Models,
		Providers:    doc.Providers,
		Links:        doc.Links,
		Schedules:    &schedules,
		Groups:       &groups,
	}); err != nil {
		t.Fatal(err)
	}
}

func allocationPreviewFixture(t *testing.T, options ...func(*seams)) (*Dispatcher, *SnapshotProducer, control.ConfigurationAPI, string) {
	t.Helper()
	d, runtime, _, path, producer := c2MutationCompositionFull(t, options...)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	concurrency := 1
	providers := []credentials.RouterProvider{
		allocationPreviewProvider(t, doc, "fake", nil),
		allocationPreviewProvider(t, doc, "other", &concurrency),
		allocationPreviewProvider(t, doc, "third", &concurrency),
	}
	schedules := []routepolicy.Schedule{{
		ID:       "day",
		Timezone: "UTC",
		When:     targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "18:00"}},
	}}
	groups := []routepolicy.Group{
		{ID: "alloc", Kind: routepolicy.KindAllocation, Mode: "balanced", Members: []routepolicy.Card{{Provider: "fake"}, {Provider: "other"}}},
		{ID: "fo", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Provider: "other"}, {Provider: "third"}}},
		{ID: "rule", Kind: routepolicy.KindRules, Rules: []routepolicy.Rule{{ID: "day", If: "day", Then: routepolicy.Card{Provider: "fake"}}}, Else: &routepolicy.Card{Provider: "third"}},
		{ID: "limited", Kind: routepolicy.KindAllocation, Mode: "balanced", Members: []routepolicy.Card{{Provider: "other"}, {Provider: "third"}}},
	}
	route := []routepolicy.Card{{Group: "alloc"}, {Group: "fo"}, {Group: "rule"}, {Provider: "third"}, {Group: "limited"}}
	putAllocationPreviewConfig(t, d, runtime, doc, providers, schedules, groups, route)
	d.syncHealthConfig()
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil, d.health)
	return d, producer, api, path
}

func allocationLimitFixture(t *testing.T, layers int) control.ConfigurationAPI {
	t.Helper()
	d, runtime, _, path, _ := c2MutationCompositionFull(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	providers := make([]credentials.RouterProvider, 16)
	leaves := make([]routepolicy.Card, 16)
	for i := range providers {
		id := fmt.Sprintf("p%02d", i)
		providers[i] = allocationPreviewProvider(t, doc, id, nil)
		leaves[i] = routepolicy.Card{Provider: id}
	}
	groups := []routepolicy.Group{}
	if layers == 3 {
		// One extra expansion layer makes the legal tree far larger than the
		// preview budget while staying inside the policy's depth and group caps.
		groups = append(groups, routepolicy.Group{ID: "g0", Kind: routepolicy.KindAllocation, Mode: "balanced", Members: allocationGroupCards("g", 1, 16)})
		for i := 1; i <= 16; i++ {
			groups = append(groups, routepolicy.Group{ID: fmt.Sprintf("g%d", i), Kind: routepolicy.KindAllocation, Mode: "sequential", Members: allocationGroupCards("h", 1, 16)})
		}
		for i := 1; i <= 16; i++ {
			groups = append(groups, routepolicy.Group{ID: fmt.Sprintf("h%d", i), Kind: routepolicy.KindAllocation, Mode: "balanced", Members: leaves})
		}
	} else {
		groups = append(groups, routepolicy.Group{ID: "g0", Kind: routepolicy.KindAllocation, Mode: "balanced", Members: allocationGroupCards("g", 1, 16)})
		for i := 1; i <= 16; i++ {
			groups = append(groups, routepolicy.Group{ID: fmt.Sprintf("g%d", i), Kind: routepolicy.KindAllocation, Mode: "sequential", Members: leaves[:7]})
		}
	}
	putAllocationPreviewConfig(t, d, runtime, doc, providers, []routepolicy.Schedule{}, groups, []routepolicy.Card{{Group: "g0"}})
	return configurationForControl(d.router, runtime, path, catalog.Builtins(), nil, d.health)
}

func allocationGroupCards(prefix string, from, count int) []routepolicy.Card {
	out := make([]routepolicy.Card, count-from+1)
	for i := range out {
		out[i] = routepolicy.Card{Group: fmt.Sprintf("%s%d", prefix, from+i)}
	}
	return out
}

func allocationPreviewAt(t *testing.T, api control.ConfigurationAPI, at string) control.RoutePreview {
	t.Helper()
	result, err := api.PreviewRouting(context.Background(), control.RoutingPreviewRequest{
		At:      at,
		Subject: control.PreviewSubject{Route: ptrString("build")},
	})
	if err != nil {
		t.Fatalf("allocation preview failed: %v", err)
	}
	if result.Route == nil || result.Route.Allocation == nil {
		t.Fatalf("allocation branch missing: %+v", result)
	}
	return *result.Route
}

func allocationGroupPreviewAt(t *testing.T, api control.ConfigurationAPI, at, group string) control.GroupPreview {
	t.Helper()
	result, err := api.PreviewRouting(context.Background(), control.RoutingPreviewRequest{
		At:      at,
		Subject: control.PreviewSubject{Group: ptrString(group)},
	})
	if err != nil {
		t.Fatalf("allocation group preview failed: %v", err)
	}
	if result.Group == nil || result.Group.Allocation == nil {
		t.Fatalf("allocation group branch missing: %+v", result)
	}
	return *result.Group
}

func cloneAllocationPreview(t *testing.T, preview *control.AllocationPreview) *control.AllocationPreview {
	t.Helper()
	if preview == nil {
		return nil
	}
	raw, err := json.Marshal(preview)
	if err != nil {
		t.Fatal(err)
	}
	var out control.AllocationPreview
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return &out
}

func allocationTreeNodes(nodes []control.AllocationNodeWire, predicate func(control.AllocationNodeWire) bool) []control.AllocationNodeWire {
	out := []control.AllocationNodeWire{}
	var visit func([]control.AllocationNodeWire)
	visit = func(items []control.AllocationNodeWire) {
		for _, item := range items {
			if predicate(item) {
				out = append(out, item)
			}
			visit(item.Children)
		}
	}
	visit(nodes)
	return out
}

func TestAllocationPreviewPureAndBounded(t *testing.T) {
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	upstreams := 0
	armed := false
	d, _, api, _ := allocationPreviewFixture(t, func(s *seams) {
		s.now = func() time.Time { return now }
		s.resolveCredential = func(context.Context, credentials.Ref) (string, error) {
			if armed {
				panic("allocation preview resolved a credential")
			}
			return "synthetic", nil
		}
		s.roundTrip = roundTripFunc(func(*http.Request) (*http.Response, error) {
			upstreams++
			return nil, fmt.Errorf("allocation preview contacted upstream")
		})
	})
	engine := d.runtime.Capacity()
	ticket, err := engine.TryAcquire(capacity.Holder{Session: "preview-seed", Route: "build"}, capacity.Want{Provider: "other", Model: "large"})
	if err != nil || ticket == nil {
		t.Fatalf("seed capacity: %v", err)
	}
	defer ticket.Finish(capacity.Finish{})
	coolingProvider(t, d, "third", "large", "synthetic", "60")
	coolingID := fakeHealthIdentity(t, d, "third", "large", "synthetic")
	healthBefore := d.health.State(coolingID)
	capacityBefore := engine.Snapshot(256)
	selectionBefore, selectedBefore := d.router.CurrentSelection("build")
	armed = true
	route := allocationPreviewAt(t, api, "2026-11-02T10:00:00Z")
	preview := route.Allocation
	if preview == nil || preview.State != "complete" || preview.Tree == nil || !preview.Tree.HasAllocation {
		t.Fatalf("allocation preview tree missing: %+v", preview)
	}
	if len(route.Order) != 0 || len(route.NextOrder) != 0 {
		t.Fatalf("allocation branch invented a planar order: %+v", route)
	}
	if preview.AsOf != now.Format(time.RFC3339Nano) || preview.Tree.EvaluatedAt != "2026-11-02T10:00:00Z" {
		t.Fatalf("as-of mismatch: preview=%s tree=%s", preview.AsOf, preview.Tree.EvaluatedAt)
	}
	allocations := allocationTreeNodes(preview.Tree.Items, func(n control.AllocationNodeWire) bool {
		return n.Kind == routepolicy.KindAllocation && n.Mode == "balanced" && len(n.Children) == 2
	})
	if len(allocations) != 2 {
		t.Fatalf("allocation boundaries = %d, want 2: %+v", len(allocations), preview.Tree.Items)
	}
	if failovers := allocationTreeNodes(preview.Tree.Items, func(n control.AllocationNodeWire) bool { return n.Kind == routepolicy.KindFailover }); len(failovers) != 1 || len(failovers[0].Children) != 2 {
		t.Fatalf("failover boundary/backups missing: %+v", failovers)
	}
	rules := allocationTreeNodes(preview.Tree.Items, func(n control.AllocationNodeWire) bool { return n.Kind == routepolicy.KindRules })
	if len(rules) != 1 || len(rules[0].Conditions) != 1 || rules[0].Conditions[0].State != routepolicy.ExecutionStateMatched || rules[0].Conditions[0].Trace == nil || len(rules[0].Children) != 1 {
		t.Fatalf("rules conditions/branch missing: %+v", rules)
	}
	raw, err := json.Marshal(preview)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"rule_id"`) || !strings.Contains(string(raw), `"schedule_id"`) || strings.Contains(string(raw), `"RuleID"`) || strings.Contains(string(raw), `"ScheduleID"`) {
		t.Fatalf("condition wire is not snake_case: %s", raw)
	}
	if bytes := len(raw); bytes > control.MaxRoutingPreviewBytes {
		t.Fatalf("preview %d bytes exceeds the 64 KiB budget", bytes)
	}
	byNode := map[string]control.AllocationLoad{}
	for _, load := range preview.Loads {
		byNode[load.NodeKey] = load
	}
	other := byNode["route[0]/group:alloc/member[1]"]
	if !other.Known || other.Provider.Concurrency == nil || *other.Provider.Concurrency != "1" || other.Provider.Effective == nil || *other.Provider.Effective != "1" {
		t.Fatalf("observed pending load missing: %+v", other)
	}
	fake := byNode["route[0]/group:alloc/member[0]"]
	if !fake.Known || fake.Provider.Concurrency != nil || fake.Model.Concurrency != nil || fake.Provider.Effective == nil || *fake.Provider.Effective != "0" || fake.Model.Effective == nil || *fake.Model.Effective != "0" {
		t.Fatalf("fresh zero or nil denominator mismatch: %+v", fake)
	}

	selectionAfter, selectedAfter := d.router.CurrentSelection("build")
	if selectedBefore != selectedAfter || !reflect.DeepEqual(selectionBefore, selectionAfter) || upstreams != 0 {
		t.Fatal("allocation preview changed binding or contacted upstream")
	}
	if after := engine.Snapshot(256); !reflect.DeepEqual(capacityBefore, after) {
		t.Fatal("allocation preview changed capacity state")
	}
	if after := d.health.State(coolingID); !reflect.DeepEqual(healthBefore, after) {
		t.Fatal("allocation preview changed health state")
	}
	third, _ := d.runtime.Load().Graph().Provider("third")
	retry := d.health.CoolingReadOnly(providerHealthConfig(third), "third", "large")
	if retry == nil || retry.Format(time.RFC3339Nano) != now.Add(time.Minute).Format(time.RFC3339Nano) {
		t.Fatalf("allocation preview changed cooling metadata: %v", retry)
	}
}

func TestAllocationProjectionKeepsLegacyModeAndDropsWeight(t *testing.T) {
	weight := 3
	node := routepolicy.ExecutionNode{
		Key: "route[0]/group:g", Kind: routepolicy.KindAllocation, GroupID: "g", Mode: routepolicy.ModeWeighted,
		Card: routepolicy.Card{Group: "g"},
		Children: []routepolicy.ExecutionNode{{
			Key: "route[0]/group:g/member[0]", Kind: routepolicy.ExecutionKindProvider,
			Card: routepolicy.Card{Provider: "p", Weight: &weight},
		}},
	}
	projected := allocationNodeWire(node)
	if projected.Mode != routepolicy.ModeSequential {
		t.Fatalf("projected mode = %q, want sequential", projected.Mode)
	}
	if projected.Children[0].Card.Weight != nil {
		t.Fatalf("projected member leaked weight: %+v", projected.Children[0].Card)
	}
	keys := []string{}
	selected, ok := allocationSelectNode(nil, node, "", map[string]bool{"p": true}, &keys, false, nil, map[string]bool{})
	if !ok || selected.Kind != routepolicy.ModeSequential {
		t.Fatalf("selector = %+v ok=%v, want sequential", selected, ok)
	}
}

func TestAllocationPreviewUnknownAndLocalFallback(t *testing.T) {
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	d, _, _, _ := allocationPreviewFixture(t, func(s *seams) {
		s.now = func() time.Time { return now }
		s.roundTrip = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("allocation preview contacted upstream")
		})
	})
	view := d.runtime.Load()
	nilEngineRuntime := session.NewRuntime(view)
	preview, err := routingPreviewForControl(nilEngineRuntime, d.health)(context.Background(), control.RoutingPreviewRequest{
		At:      "2026-11-02T10:00:00Z",
		Subject: control.PreviewSubject{Route: ptrString("build")},
	})
	if err != nil || preview.Route == nil || preview.Route.Allocation == nil {
		t.Fatalf("nil-engine preview: %v %+v", err, preview)
	}
	unknown := preview.Route.Allocation
	if unknown.State != "complete" || unknown.Tree == nil || unknown.AsOf != "2026-11-02T10:00:00Z" || len(unknown.Decisions) != 0 {
		t.Fatalf("nil engine must stay an explicit unknown reference: %+v", unknown)
	}
	if len(unknown.Loads) == 0 {
		t.Fatal("nil engine must still project its candidate nodes as unknown")
	}
	for _, load := range unknown.Loads {
		if load.Known || load.Provider.Concurrency != nil || load.Provider.Effective != nil || load.Model.Concurrency != nil || load.Model.Effective != nil {
			t.Fatalf("unknown load was padded or marked known: %+v", load)
		}
	}

	api := configurationForControl(d.router, d.runtime, "", catalog.Builtins(), nil, d.health)
	route := allocationPreviewAt(t, api, "2026-11-02T10:00:00Z")
	count := 0
	parentOrdered := false
	for _, decision := range route.Allocation.Decisions {
		if decision.NodeKey == "route" && decision.Comparison == "ordered" {
			parentOrdered = true
		}
		if decision.Comparison == "count" {
			count++
		}
	}
	if !parentOrdered || count != 1 {
		t.Fatalf("count explanation leaked to the route parent: %+v", route.Allocation.Decisions)
	}
	alloc := allocationGroupPreviewAt(t, api, "2026-11-02T10:00:00Z", "alloc").Allocation
	if len(alloc.Decisions) != 1 || alloc.Decisions[0].Comparison != "count" {
		t.Fatalf("unlimited member must switch only its node to count: %+v", alloc.Decisions)
	}
	limited := allocationGroupPreviewAt(t, api, "2026-11-02T10:00:00Z", "limited").Allocation
	if len(limited.Decisions) != 1 || limited.Decisions[0].Comparison != "ratio" {
		t.Fatalf("fully limited node must remain ratio: %+v", limited.Decisions)
	}
	if route.Allocation.AsOf != now.Format(time.RFC3339Nano) {
		t.Fatalf("observed as-of = %s", route.Allocation.AsOf)
	}
}

func TestAllocationPreviewPathWire(t *testing.T) {
	path := &store.AllocationPath{
		Source: []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: 0}},
		Nodes: []store.AllocationStep{{
			NodeKey:         "route[0]/group:alloc",
			GroupID:         "alloc",
			Member:          store.AllocationMember{Kind: "provider", ID: "fake"},
			RuleEpoch:       7,
			BindingRevision: 9,
		}},
	}
	wire := allocationPathWire(path)
	raw, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	if wire == nil || wire.Nodes[0].RuleEpoch != "7" || wire.Nodes[0].BindingRevision != "9" ||
		!strings.Contains(string(raw), `"node_key":"route[0]/group:alloc"`) ||
		!strings.Contains(string(raw), `"rule_epoch":"7"`) || !strings.Contains(string(raw), `"binding_revision":"9"`) ||
		!strings.Contains(string(raw), `"member":{"kind":"provider","id":"fake"}`) {
		t.Fatalf("path wire mismatch: %s", raw)
	}
	if allocationPathWire(nil) != nil {
		t.Fatal("legacy nil path must stay nil")
	}
}

func TestAllocationPreviewSnapshotValidationBranch(t *testing.T) {
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	d, producer, api, _ := allocationPreviewFixture(t, func(s *seams) {
		s.now = func() time.Time { return now }
	})
	route := allocationPreviewAt(t, api, now.Format(time.RFC3339Nano))
	snapshot := producer.routingStaticSnapshot(now)
	if len(snapshot.Selections) != 1 {
		t.Fatalf("selection count = %d", len(snapshot.Selections))
	}
	snapshot.Selections[0].Routing = nil
	snapshot.Selections[0].Allocation = route.Allocation
	if err := validateRoutingSnapshotMetadata(*producer.loaded, d.runtime.Load(), producer.configPath, snapshot); err != nil {
		t.Fatalf("allocation selection branch rejected: %v", err)
	}
}

func TestAllocationPreviewLegacyFailoverOutsideScopeKeepsBackup(t *testing.T) {
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	d, _, api, _ := allocationPreviewFixture(t, func(s *seams) {
		s.now = func() time.Time { return now }
	})
	engine := d.runtime.Capacity()
	ticket, err := engine.TryAcquire(capacity.Holder{Session: "preview-seed", Route: "build"}, capacity.Want{Provider: "other", Model: "large"})
	if err != nil || ticket == nil {
		t.Fatalf("seed capacity: %v", err)
	}
	defer ticket.Finish(capacity.Finish{})
	groups := []routepolicy.Group{
		{ID: "alloc", Kind: routepolicy.KindAllocation, Mode: "balanced", Members: []routepolicy.Card{{Provider: "fake"}, {Provider: "other"}}},
		{ID: "fo", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Provider: "other"}, {Provider: "third"}}},
		{ID: "switch", Kind: routepolicy.KindRules, Rules: []routepolicy.Rule{{ID: "day", If: "day", Then: routepolicy.Card{Group: "alloc"}}}, Else: &routepolicy.Card{Group: "fo"}},
	}
	draft := control.RoutingDraft{
		Groups: &groups,
		Links:  []credentials.RouterLink{{ID: "build", Route: []routepolicy.Card{{Group: "switch"}}}},
	}
	r := previewAt(t, api, "2026-11-01T20:00:00Z", control.PreviewSubject{Route: ptrString("build")}, draft).Route
	if r == nil || r.Allocation == nil || r.Allocation.Tree == nil {
		t.Fatalf("allocation tree missing: %+v", r)
	}
	failovers := allocationTreeNodes(r.Allocation.Tree.Items, func(n control.AllocationNodeWire) bool { return n.Kind == routepolicy.KindFailover })
	if len(failovers) != 1 || len(failovers[0].Children) != 2 {
		t.Fatalf("legacy failover must keep its full entry/backup tree: %+v", failovers)
	}
	failover := failovers[0]
	chosen := ""
	for _, decision := range r.Allocation.Decisions {
		if decision.NodeKey == failover.Key {
			chosen = decision.MemberKey
		}
	}
	if chosen != failover.Children[1].Key {
		t.Fatalf("capacity-full primary must expose the sendable legacy backup: decisions=%+v children=%+v",
			r.Allocation.Decisions, failover.Children)
	}
	loads := map[string]control.AllocationLoad{}
	for _, load := range r.Allocation.Loads {
		loads[load.NodeKey] = load
	}
	if load, ok := loads[failover.Children[1].Key]; !ok || !load.Known {
		t.Fatalf("backup load missing: %+v", r.Allocation.Loads)
	}
}

func TestAllocationPreviewFiltersIncompatibleModelLeaves(t *testing.T) {
	d, _, api, path := allocationPreviewFixture(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range doc.Providers {
		if doc.Providers[i].ID != "other" {
			continue
		}
		models := make([]credentials.RouterProviderModel, 0, len(doc.Providers[i].Models))
		for _, model := range doc.Providers[i].Models {
			if model.Model == "large" {
				models = append(models, model)
			}
		}
		doc.Providers[i].Models = models
	}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: d.runtime.Load().Revision(),
		Models:       doc.Models,
		Providers:    doc.Providers,
		Links:        doc.Links,
	}); err != nil {
		t.Fatal(err)
	}
	groups := []routepolicy.Group{
		{ID: "seq", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "other"}, {Provider: "fake"}}},
	}
	draft := control.RoutingDraft{
		Groups: &groups,
		Links:  []credentials.RouterLink{{ID: "build", Model: "small", Route: []routepolicy.Card{{Group: "seq"}}}},
	}
	r := previewAt(t, api, "2026-11-02T10:00:00Z", control.PreviewSubject{Route: ptrString("build")}, draft).Route
	if r == nil || r.Allocation == nil || r.Allocation.Tree == nil {
		t.Fatalf("allocation tree missing: %+v", r)
	}
	if !slices.Contains(r.Incompatible, "other") {
		t.Fatalf("incompatible model leaf missing from report: %+v", r.Incompatible)
	}
	allocations := allocationTreeNodes(r.Allocation.Tree.Items, func(n control.AllocationNodeWire) bool {
		return n.Kind == routepolicy.KindAllocation && n.GroupID == "seq"
	})
	if len(allocations) != 1 || len(allocations[0].Children) != 2 {
		t.Fatalf("display tree must keep the incompatible leaf: %+v", allocations)
	}
	node := allocations[0]
	chosen := ""
	for _, decision := range r.Allocation.Decisions {
		if decision.NodeKey == node.Key {
			chosen = decision.MemberKey
		}
	}
	if chosen != node.Children[1].Key {
		t.Fatalf("selector chose incompatible member instead of the compatible leaf: decisions=%+v children=%+v",
			r.Allocation.Decisions, node.Children)
	}

	// When every leaf is incompatible the preview stays a legal unselectable
	// observation, not an invalid selection root.
	onlyOther := []routepolicy.Group{
		{ID: "seq", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "other"}}},
	}
	r = previewAt(t, api, "2026-11-02T10:00:00Z", control.PreviewSubject{Route: ptrString("build")}, control.RoutingDraft{
		Groups: &onlyOther,
		Links:  []credentials.RouterLink{{ID: "build", Model: "small", Route: []routepolicy.Card{{Group: "seq"}}}},
	}).Route
	if r == nil || r.Allocation == nil || r.Allocation.State != "complete" || r.Allocation.Tree == nil {
		t.Fatalf("all-incompatible preview must stay a complete tree: %+v", r)
	}
	if len(r.Allocation.Decisions) != 0 || len(r.Allocation.Loads) != 0 {
		t.Fatalf("all-incompatible preview invented a reference winner: %+v", r.Allocation)
	}
}

func TestAllocationPreviewRoutePinMetadataAndReference(t *testing.T) {
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	d, _, api, _ := allocationPreviewFixture(t, func(s *seams) {
		s.now = func() time.Time { return now }
	})
	groups := []routepolicy.Group{
		{ID: "seq", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "fake"}, {Provider: "other"}}},
		{ID: "seq-night", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "other"}, {Provider: "fake"}}},
		{ID: "switch", Kind: routepolicy.KindRules, Rules: []routepolicy.Rule{{ID: "day", If: "day", Then: routepolicy.Card{Group: "seq"}}}, Else: &routepolicy.Card{Group: "seq-night"}},
	}
	draft := control.RoutingDraft{
		Groups: &groups,
		Links:  []credentials.RouterLink{{ID: "build", Route: []routepolicy.Card{{Group: "switch"}}}},
	}
	subject := control.PreviewSubject{Route: ptrString("build"), Pin: ptrString("other")}
	r := previewAt(t, api, "2026-11-01T10:00:00Z", subject, draft).Route
	if r == nil || r.Allocation == nil {
		t.Fatalf("allocation preview missing: %+v", r)
	}
	if r.Allocation.Pin == nil || r.Allocation.Pin.Provider != "other" || r.Allocation.Pin.PinnedAt != "2026-11-01T10:00:00Z" {
		t.Fatalf("allocation pin metadata missing: %+v", r.Allocation.Pin)
	}
	if r.PinExpiresAt != nil && (r.Allocation.Pin.ExpiresAt == nil || *r.Allocation.Pin.ExpiresAt != *r.PinExpiresAt) {
		t.Fatalf("allocation pin expiry drifted from the legacy preview: pin=%+v route=%+v", r.Allocation.Pin, r.PinExpiresAt)
	}
	if r.PinExpiresAt == nil && r.Allocation.Pin.ExpiresAt != nil {
		t.Fatalf("allocation pin invented an expiry: %+v", r.Allocation.Pin)
	}
	pinned := false
	for _, decision := range r.Allocation.Decisions {
		if decision.MemberKey == allocationPinNodeKey {
			pinned = true
		}
	}
	if !pinned {
		t.Fatalf("allocation reference ignored the route pin: %+v", r.Allocation.Decisions)
	}

	// A full pinned provider must fall through to the frozen tree; the pin
	// metadata remains visible without granting it.
	engine := d.runtime.Capacity()
	ticket, err := engine.TryAcquire(capacity.Holder{Session: "preview-seed", Route: "build"}, capacity.Want{Provider: "other", Model: "large"})
	if err != nil || ticket == nil {
		t.Fatalf("seed capacity: %v", err)
	}
	defer ticket.Finish(capacity.Finish{})
	r = previewAt(t, api, "2026-11-01T10:00:00Z", subject, draft).Route
	if r == nil || r.Allocation == nil || r.Allocation.Pin == nil {
		t.Fatalf("pin metadata disappeared when full: %+v", r)
	}
	for _, decision := range r.Allocation.Decisions {
		if decision.MemberKey == allocationPinNodeKey {
			t.Fatalf("full pin bypassed capacity: %+v", r.Allocation.Decisions)
		}
	}
}

func TestAllocationPreviewSelectedRulesBranchBudget(t *testing.T) {
	d, runtime, _, path, _ := c2MutationCompositionFull(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	providers := make([]credentials.RouterProvider, 16)
	leaves := make([]routepolicy.Card, 16)
	for i := range providers {
		id := fmt.Sprintf("p%02d", i)
		providers[i] = allocationPreviewProvider(t, doc, id, nil)
		leaves[i] = routepolicy.Card{Provider: id}
	}
	groups := []routepolicy.Group{
		{ID: "switch", Kind: routepolicy.KindRules, Rules: []routepolicy.Rule{{ID: "day", If: "day", Then: routepolicy.Card{Provider: "p00"}}}, Else: &routepolicy.Card{Group: "g0"}},
		{ID: "g0", Kind: routepolicy.KindAllocation, Mode: "balanced", Members: allocationGroupCards("g", 1, 16)},
	}
	for i := 1; i <= 16; i++ {
		groups = append(groups, routepolicy.Group{ID: fmt.Sprintf("g%d", i), Kind: routepolicy.KindAllocation, Mode: "sequential", Members: allocationGroupCards("h", 1, 16)})
	}
	for i := 1; i <= 16; i++ {
		groups = append(groups, routepolicy.Group{ID: fmt.Sprintf("h%d", i), Kind: routepolicy.KindAllocation, Mode: "balanced", Members: leaves})
	}
	schedules := []routepolicy.Schedule{{ID: "day", Timezone: "UTC", When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "18:00"}}}}
	putAllocationPreviewConfig(t, d, runtime, doc, providers, schedules, groups, []routepolicy.Card{{Group: "switch"}})
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil, d.health)

	day := allocationPreviewAt(t, api, "2026-11-02T10:00:00Z")
	if day.Allocation.State != "complete" || day.Allocation.Tree == nil {
		t.Fatalf("small selected branch was rejected by an inactive giant branch: %+v", day.Allocation)
	}
	raw, err := json.Marshal(day.Allocation)
	if err != nil || len(raw) > control.MaxRoutingPreviewBytes {
		t.Fatalf("selected branch size=%d err=%v", len(raw), err)
	}
	rules := allocationTreeNodes(day.Allocation.Tree.Items, func(n control.AllocationNodeWire) bool { return n.Kind == routepolicy.KindRules })
	if len(rules) != 1 || len(rules[0].Children) != 1 || rules[0].Children[0].Card.Provider != "p00" {
		t.Fatalf("selected day branch mismatch: %+v", rules)
	}

	night := allocationPreviewAt(t, api, "2026-11-02T20:00:00Z")
	if night.Allocation.State != "truncated" || night.Allocation.Tree != nil {
		t.Fatalf("giant selected branch must stay truncated: %+v", night.Allocation)
	}
}

func TestAllocationPreviewSnapshotValidatesTreeFacts(t *testing.T) {
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	d, producer, api, _ := allocationPreviewFixture(t, func(s *seams) {
		s.now = func() time.Time { return now }
	})
	route := allocationPreviewAt(t, api, now.Format(time.RFC3339Nano))
	snapshot := producer.routingStaticSnapshot(now)
	snapshot.Selections[0].Routing = nil
	snapshot.Selections[0].Allocation = route.Allocation
	if err := validateRoutingSnapshotMetadata(*producer.loaded, d.runtime.Load(), producer.configPath, snapshot); err != nil {
		t.Fatalf("valid allocation snapshot rejected: %v", err)
	}
	for _, mutate := range []func(*control.AllocationPreview){
		func(p *control.AllocationPreview) { p.Tree.Items[0].Mode = "sequential" },
		func(p *control.AllocationPreview) {
			p.Tree.Items[2].Conditions[0].State = routepolicy.ExecutionStateNotMatched
			p.Tree.Items[2].Conditions[0].Trace.Matched = false
		},
		func(p *control.AllocationPreview) { p.Tree.Items[0].Children = p.Tree.Items[0].Children[:1] },
		func(p *control.AllocationPreview) { p.State = "complete"; p.Tree = nil },
	} {
		invalid := cloneSnapshot(snapshot)
		invalid.Selections[0].Allocation = cloneAllocationPreview(t, snapshot.Selections[0].Allocation)
		mutate(invalid.Selections[0].Allocation)
		if validateRoutingSnapshotMetadata(*producer.loaded, d.runtime.Load(), producer.configPath, invalid) == nil {
			t.Fatalf("forged allocation tree fact was accepted: %+v", invalid.Selections[0].Allocation)
		}
	}
	truncated := cloneSnapshot(snapshot)
	truncated.Selections[0].Allocation = &control.AllocationPreview{
		State:     "truncated",
		AsOf:      allocationInstant(now),
		Loads:     []control.AllocationLoad{},
		Decisions: []control.AllocationDecisionWire{},
	}
	if err := validateRoutingSnapshotMetadata(*producer.loaded, d.runtime.Load(), producer.configPath, truncated); err != nil {
		t.Fatalf("explicit truncated allocation snapshot was not kept unknown: %v", err)
	}
}

func TestAllocationPreviewProjectionLimit(t *testing.T) {
	under := allocationLimitFixture(t, 2)
	route := allocationPreviewAt(t, under, "2026-11-02T10:00:00Z")
	preview := route.Allocation
	if preview.State != "complete" || preview.Tree == nil {
		t.Fatalf("legal tree under the budget was rejected: %+v", preview)
	}
	raw, err := json.Marshal(preview)
	if err != nil || len(raw) > control.MaxRoutingPreviewBytes {
		t.Fatalf("under-budget tree size=%d err=%v", len(raw), err)
	}

	over := allocationLimitFixture(t, 3)
	route = allocationPreviewAt(t, over, "2026-11-02T10:00:00Z")
	preview = route.Allocation
	if preview.State != "truncated" || preview.Tree != nil || len(preview.Decisions) != 0 || len(preview.Loads) != 0 {
		t.Fatalf("oversize tree must be truncated without a reference winner: %+v", preview)
	}
	if len(route.Order) != 0 || len(route.NextOrder) != 0 {
		t.Fatal("truncated allocation preview invented a planar order")
	}
	raw, err = json.Marshal(route)
	if err != nil || len(raw) > control.MaxRoutingPreviewBytes {
		t.Fatalf("truncated response size=%d err=%v", len(raw), err)
	}
	if preview.AsOf != "2026-11-02T10:00:00Z" {
		t.Fatalf("truncated as-of = %s", preview.AsOf)
	}
}

// TestInstanceAllocationPreviewUsesRealModelKeys proves the read-only preview
// traverses an instance allocation group with each card's real model and uses
// InspectSelect without granting capacity.
func TestInstanceAllocationPreviewUsesRealModelKeys(t *testing.T) {
	graph, err := configured.CompileGraph(configured.GraphInput{
		Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Policy: routepolicy.Policy{Groups: []routepolicy.Group{{
			ID: "alloc", Kind: routepolicy.KindAllocation, Mode: routepolicy.ModeBalanced, SpecMode: routepolicy.SpecModeMin,
			Members: []routepolicy.Card{{Provider: "p", Model: "large"}, {Provider: "q", Model: "small"}},
		}}},
		Providers: []configured.ProviderSpec{
			{ID: "p", Name: "p", API: "openai-compatible", BaseURL: "https://p.example.invalid/v1",
				Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "PREVIEW_P"},
				Models:     map[string]configured.ModelSpec{"large": {Limit: configured.Limit{Context: 1000, Output: 100}}}},
			{ID: "q", Name: "q", API: "openai-compatible", BaseURL: "https://q.example.invalid/v1",
				Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "PREVIEW_Q"},
				Models:     map[string]configured.ModelSpec{"small": {Limit: configured.Limit{Context: 1000, Output: 100}}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	engine := capacity.New(capacity.Clock{Now: func() time.Time { return now }})
	engine.Publish(capacity.Config{
		{Provider: "p", Model: "large"}: {Concurrency: 1},
		{Provider: "q", Model: "small"}: {Concurrency: 1},
	})
	occupied, err := engine.TryAcquire(capacity.Holder{Session: "occupied", Route: "other"}, capacity.Want{Provider: "p", Model: "large"})
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Finish(capacity.Finish{})
	tree := graph.RoutePolicy().Execution([]routepolicy.Card{{Group: "alloc"}}, now)
	preview := allocationPreviewFromTree(graph, tree, "large", "", now, engine, nil)
	if preview.State != "complete" || len(preview.Decisions) != 1 {
		t.Fatalf("preview = %+v", preview)
	}
	if preview.Decisions[0].MemberKey != tree.Items[0].Children[1].Key {
		t.Fatalf("balanced preview chose %+v, want the free q/small leaf", preview.Decisions[0])
	}
	if preview.Decisions[0].Comparison != "ratio" {
		t.Fatalf("comparison = %q", preview.Decisions[0].Comparison)
	}
	inspection := engine.Inspect(capacity.Holder{}, []capacity.Want{{Provider: "p", Model: "large"}})
	if len(inspection.Entries) != 1 || inspection.Entries[0].Provider.Effective != 1 {
		t.Fatalf("preview granted capacity: %+v", inspection)
	}
}

func instanceAllocationSnapshotFixture(t *testing.T) (*Dispatcher, *SnapshotProducer, *session.Runtime, string) {
	t.Helper()
	d, runtime, _, path, producer := c2MutationCompositionFull(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	providers := []credentials.RouterProvider{
		allocationPreviewProvider(t, doc, "fake", nil),
		allocationPreviewProvider(t, doc, "other", nil),
	}
	groups := []routepolicy.Group{{
		ID: "instances", Kind: routepolicy.KindAllocation, Mode: routepolicy.ModeBalanced, SpecMode: routepolicy.SpecModeMax,
		Members: []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "other", Model: "small"}},
	}}
	links := []credentials.RouterLink{{
		ID: "build", Models: []string{"large", "small"}, Model: "large", SpecMode: routepolicy.SpecModeMin,
		Route: []routepolicy.Card{{Group: "instances"}}, Attempts: 4,
	}}
	schedules := []routepolicy.Schedule{}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: providers,
		Links: links, Schedules: &schedules, Groups: &groups,
	}); err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
	return d, producer, runtime, path
}

// TestInstanceAllocationSnapshotPublicationGate proves a real instance
// allocation route passes the same static snapshot validator used by
// publication and startup. The legacy allocation journal is intentionally empty
// for this endpoint, so validation must use the producer's own static tree
// reachability rather than the legacy epoch endpoint set.
func TestInstanceAllocationSnapshotPublicationGate(t *testing.T) {
	d, producer, runtime, _ := instanceAllocationSnapshotFixture(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	snapshot := producer.routingStaticSnapshot(now)
	if len(snapshot.Selections) != 1 || snapshot.Selections[0].Allocation == nil || snapshot.Selections[0].Routing != nil {
		t.Fatalf("instance allocation selection = %+v", snapshot.Selections)
	}
	view := runtime.Load()
	if err := validateRoutingSnapshotMetadata(*producer.loaded, view, producer.configPath, snapshot); err != nil {
		t.Fatalf("instance allocation snapshot rejected: %v", err)
	}
	candidate := producer.routingStaticProjection(now, runtime.Load(), true)
	if err := validateRoutingStaticSnapshotBudget(*producer.loaded, runtime.Load(), producer.configPath, candidate); err != nil {
		t.Fatalf("instance allocation publication candidate rejected: %v", err)
	}
	if _, err := newRoutingSnapshotProducer(*producer.loaded, producer.configPath, producer.store, d, producer.queue, runtime); err != nil {
		t.Fatalf("instance allocation startup snapshot rejected: %v", err)
	}
}

// TestInstanceAllocationPreviewDeduplicatesResolvedWireInstances proves the
// read-only selector matches runtime instance order: two local aliases sharing
// one wire model are one real capacity target, not two preview candidates.
func TestInstanceAllocationPreviewDeduplicatesResolvedWireInstances(t *testing.T) {
	graph, err := configured.CompileGraph(configured.GraphInput{
		Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Policy: routepolicy.Policy{Groups: []routepolicy.Group{{
			ID: "alloc", Kind: routepolicy.KindAllocation, Mode: routepolicy.ModeBalanced, SpecMode: routepolicy.SpecModeMin,
			Members: []routepolicy.Card{{Provider: "p", Model: "big"}, {Provider: "p", Model: "alias"}, {Provider: "q", Model: "small"}},
		}}},
		Providers: []configured.ProviderSpec{
			{ID: "p", Name: "p", API: "openai-compatible", BaseURL: "https://p.example.invalid/v1",
				Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "PREVIEW_ALIAS_P"},
				Models: map[string]configured.ModelSpec{
					"big":   {WireModel: "shared", Limit: configured.Limit{Context: 1000, Output: 100}},
					"alias": {WireModel: "shared", Limit: configured.Limit{Context: 1000, Output: 100}},
				}},
			{ID: "q", Name: "q", API: "openai-compatible", BaseURL: "https://q.example.invalid/v1",
				Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "PREVIEW_ALIAS_Q"},
				Models:     map[string]configured.ModelSpec{"small": {WireModel: "small-wire", Limit: configured.Limit{Context: 1000, Output: 100}}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	tree := graph.RoutePolicy().Execution([]routepolicy.Card{{Group: "alloc"}}, now)
	root, keys, ok := allocationSelectTree(graph, tree.Items, "", nil, "", nil, map[string]bool{})
	if !ok || len(keys) != 2 {
		t.Fatalf("select tree = %+v keys=%v ok=%v", root, keys, ok)
	}
	wants, wantKeys := allocationProviderLeaves(graph, tree.Items, "", nil, nil, map[string]bool{})
	if len(wants) != 2 || len(wantKeys) != 2 {
		t.Fatalf("provider leaves = %+v keys=%v", wants, wantKeys)
	}
	p, _ := graph.Provider("p")
	config := providerHealthConfig(p)
	tracker := health.NewTracker(health.Options{Now: func() time.Time { return now }})
	tracker.ReplaceProviders(map[string]string{"p": config})
	tracker.Begin(tracker.Identity(config, "p", "big", "synthetic")).Finish(testRateLimitResult("60"))
	preview := allocationPreviewFromTree(graph, tree, "", "", now, capacity.New(capacity.Clock{Now: func() time.Time { return now }}), tracker)
	if len(preview.Decisions) != 1 || preview.Decisions[0].MemberKey != tree.Items[0].Children[2].Key || len(preview.Loads) != 1 {
		t.Fatalf("preview after first alias cooled = %+v", preview)
	}
}
