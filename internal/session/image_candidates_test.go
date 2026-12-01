package session

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

func imageCapabilityInput(route []routepolicy.Card, images map[configured.Upstream]bool) configured.GraphInput {
	in := instanceInput(route, 4)
	for i := range in.Providers {
		for model, spec := range in.Providers[i].Models {
			value, ok := images[configured.Upstream{Provider: in.Providers[i].ID, Model: model}]
			if !ok {
				continue
			}
			copy := *spec.Spec
			copy.Images = value
			in.Providers[i].Models[model] = configured.ModelSpec{WireModel: spec.WireModel, Limit: spec.Limit, ImageSetting: explicitImageSetting(value), Spec: &copy}
		}
	}
	return in
}

func explicitImageSetting(value bool) credentials.InstanceImageSetting {
	return credentials.ImageSetting(nil, &credentials.RouterInstanceSpec{Images: &value})
}

func imageRequest(t *testing.T) gateway.ValidatedRequest {
	t.Helper()
	return hotRaw(t, `{"model":"router","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}]}`)
}

func TestInstanceImageCandidatesFilterAndKeepModelIdentity(t *testing.T) {
	in := imageCapabilityInput([]routepolicy.Card{
		{Provider: "a", Model: "m1"},
		{Provider: "b", Model: "m1"},
		{Provider: "a", Model: "m2"},
	}, map[configured.Upstream]bool{
		{Provider: "a", Model: "m1"}: false,
		{Provider: "b", Model: "m1"}: true,
		{Provider: "a", Model: "m2"}: true,
	})
	r := instanceRouter(t, in)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), imageRequest(t), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "b" || len(sel.FailoverTargets()) != 2 {
		t.Fatalf("start=%s targets=%v", sel.Route.ProviderID, sel.FailoverTargets())
	}
	skips := sel.ImagePreSkips()
	if len(skips) != 1 || skips[0].Provider != "a" || skips[0].Model != "m1" || skips[0].Reason != store.SkipReasonImageUnsupported {
		t.Fatalf("image pre-skip=%+v", skips)
	}
}

func TestInstanceImageCandidatesAllIncapableIsUnsupportedContent(t *testing.T) {
	in := imageCapabilityInput([]routepolicy.Card{
		{Provider: "a", Model: "m1"},
		{Provider: "b", Model: "m1"},
	}, map[configured.Upstream]bool{
		{Provider: "a", Model: "m1"}: false,
		{Provider: "b", Model: "m1"}: false,
	})
	r := instanceRouter(t, in)
	_, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), imageRequest(t), hotTime)
	var ge *gateway.Error
	if !errors.As(err, &ge) || ge.Code != gateway.CodeUnsupportedContent || !strings.Contains(ge.Detail, "no instance that supports images") {
		t.Fatalf("all-incapable image request: %v", err)
	}
}

func TestInstanceImageRuntimeRefusalFiltersLaterRequestsOnly(t *testing.T) {
	in := imageCapabilityInput([]routepolicy.Card{
		{Provider: "a", Model: "m1"},
		{Provider: "b", Model: "m1"},
	}, map[configured.Upstream]bool{
		{Provider: "a", Model: "m1"}: true,
		{Provider: "b", Model: "m1"}: true,
	})
	r := imageRouterFor(t, in)
	routeA := imageInstanceRoute(t, in, "a", "m1")
	first := r.RecordImageRefusal(instanceTarget("a", "m1"), routeA, "a-one", r.NewEligibilityFence("").For(routeA))
	if !first {
		t.Fatal("first refusal was not recorded")
	}
	second := r.RecordImageRefusal(instanceTarget("a", "m1"), routeA, "a-one", r.NewEligibilityFence("").For(routeA))
	if second {
		t.Fatal("a repeated refusal was reported as first")
	}
	refusals := r.ImageRefusals()
	if len(refusals) != 1 || refusals[0].Provider != "a" || refusals[0].Model != "m1" || refusals[0].UpstreamModel != "a-one" || refusals[0].FirstRefusedAt.IsZero() {
		t.Fatalf("refusals=%+v", refusals)
	}

	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), imageRequest(t), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "b" || sel.Route.ModelID != "m1" || len(sel.FailoverTargets()) != 1 {
		t.Fatalf("runtime-blind target was not filtered: %+v", sel.FailoverTargets())
	}
	skips := sel.ImagePreSkips()
	if len(skips) != 1 || skips[0].Provider != "a" || skips[0].Model != "m1" || skips[0].Reason != store.SkipReasonImageRefused {
		t.Fatalf("runtime skip=%+v", skips)
	}

	// A pure-text request still reaches the runtime-blind instance.
	text, _, err := r.Begin(context.Background(), "route", strings.Repeat("b", 64), hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(text, hotTime, nil, false)
	if text.Route.ProviderID != "a" || text.Route.ModelID != "m1" {
		t.Fatalf("text request skipped the runtime-blind target: %+v", text.Route)
	}
}

func TestInstanceImageFixedTargetRejectsLocally(t *testing.T) {
	in := imageCapabilityInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, map[configured.Upstream]bool{
		{Provider: "a", Model: "m1"}: false,
		{Provider: "b", Model: "m1"}: true,
	})
	graph, err := configured.CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	request := imageRequest(t)
	_, _, err = freezeInstanceTarget(request, "route", instanceTarget("a", "m1"), graph, gateway.RequestBudget{Output: 1000}, 1, nil)
	var ge *gateway.Error
	if !errors.As(err, &ge) || ge.Code != gateway.CodeUnsupportedContent {
		t.Fatalf("fixed image target was not rejected: %v", err)
	}
}

// An unrelated publication keeps the target generation, so its refusal stays.
// Changing that exact target retires the entry, and a completion admitted on the
// old generation can never teach the new one.
func TestImageRefusalsRetireChangedTargetGeneration(t *testing.T) {
	in := imageCapabilityInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, map[configured.Upstream]bool{
		{Provider: "a", Model: "m1"}: true,
		{Provider: "b", Model: "m1"}: true,
	})
	r := imageRouterFor(t, in)
	routeA := imageInstanceRoute(t, in, "a", "m1")
	snapshotA := r.NewEligibilityFence("").For(routeA)
	if !r.RecordImageRefusal(instanceTarget("a", "m1"), routeA, "a-one", snapshotA) {
		t.Fatal("first refusal was not recorded")
	}
	// An unrelated provider change does not disturb A's generation.
	unrelated := imageCapabilityInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, map[configured.Upstream]bool{
		{Provider: "a", Model: "m1"}: true,
		{Provider: "b", Model: "m1"}: true,
	})
	unrelated.Providers[1].BaseURL = "https://b2.example.invalid/v1"
	r.runtime.publishCandidate(capacityView(t, unrelated, strings.Repeat("e", 64)))
	if !r.ImageRefused(routeA) || len(r.ImageRefusals()) != 1 {
		t.Fatal("unrelated publication retired the refusal")
	}
	// Changing A's wire identity retires the old entry at publication.
	changed := imageCapabilityInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, map[configured.Upstream]bool{
		{Provider: "a", Model: "m1"}: true,
		{Provider: "b", Model: "m1"}: true,
	})
	changed.Providers[0].BaseURL = "https://a2.example.invalid/v1"
	r.runtime.publishCandidate(capacityView(t, changed, strings.Repeat("d", 64)))
	if len(r.ImageRefusals()) != 0 {
		t.Fatalf("changed target kept refusals: %+v", r.ImageRefusals())
	}
	changedRoute := imageInstanceRoute(t, changed, "a", "m1")
	if r.ImageRefused(changedRoute) {
		t.Fatal("retired refusal applied to the changed target")
	}
	if r.RecordImageRefusal(instanceTarget("a", "m1"), routeA, "a-one", snapshotA) {
		t.Fatal("a completion from the old generation taught the changed target")
	}
	current := r.NewEligibilityFence("").For(changedRoute)
	if !r.RecordImageRefusal(instanceTarget("a", "m1"), changedRoute, "a-one", current) || !r.ImageRefused(changedRoute) {
		t.Fatal("current generation could not record its own refusal")
	}
}

// A candidate frozen before a publication keeps its admission-time generation:
// evidence recorded for the new generation must not filter the old target.
func TestImageRefusedFenceKeepsAdmissionGeneration(t *testing.T) {
	in := imageCapabilityInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, map[configured.Upstream]bool{
		{Provider: "a", Model: "m1"}: true,
		{Provider: "b", Model: "m1"}: true,
	})
	r := imageRouterFor(t, in)
	routeA := imageInstanceRoute(t, in, "a", "m1")
	admissionFence := r.NewEligibilityFence("")
	admissionFence.For(routeA)
	changed := imageCapabilityInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, map[configured.Upstream]bool{
		{Provider: "a", Model: "m1"}: true,
		{Provider: "b", Model: "m1"}: true,
	})
	changed.Providers[0].BaseURL = "https://a2.example.invalid/v1"
	r.runtime.publishCandidate(capacityView(t, changed, strings.Repeat("e", 64)))
	changedRoute := imageInstanceRoute(t, changed, "a", "m1")
	if !r.RecordImageRefusal(instanceTarget("a", "m1"), changedRoute, "a-one", r.NewEligibilityFence("").For(changedRoute)) {
		t.Fatal("new generation refusal was not recorded")
	}
	if r.ImageRefused(routeA, admissionFence) {
		t.Fatal("a new generation's refusal filtered an old admission")
	}
	if !r.ImageRefused(changedRoute) {
		t.Fatal("current generation refusal was not applied")
	}
}

// A removed target and an A→B→A re-creation both use a new generation, so a
// held refusal or a late completion can neither survive nor revive.
func TestImageRefusalsRemovedAndABAChanges(t *testing.T) {
	in := imageCapabilityInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, map[configured.Upstream]bool{
		{Provider: "a", Model: "m1"}: true,
		{Provider: "b", Model: "m1"}: true,
	})
	r := imageRouterFor(t, in)
	routeA := imageInstanceRoute(t, in, "a", "m1")
	held := r.NewEligibilityFence("").For(routeA)
	if !r.RecordImageRefusal(instanceTarget("a", "m1"), routeA, "a-one", held) {
		t.Fatal("first refusal was not recorded")
	}
	removed := imageCapabilityInput([]routepolicy.Card{{Provider: "b", Model: "m1"}}, map[configured.Upstream]bool{
		{Provider: "b", Model: "m1"}: true,
	})
	// Drop provider a itself, not just its route card: a configured target
	// keeps its generation even when the current plan does not name it.
	removed.Providers = removed.Providers[1:]
	r.runtime.publishCandidate(capacityView(t, removed, strings.Repeat("e", 64)))
	if len(r.ImageRefusals()) != 0 || r.ImageRefused(routeA) {
		t.Fatal("removed target kept its refusal")
	}
	if r.RecordImageRefusal(instanceTarget("a", "m1"), routeA, "a-one", held) {
		t.Fatal("a removed target was taught by a late completion")
	}
	// A→B→A: the original identity returns with a new generation.
	r.runtime.publishCandidate(capacityView(t, in, strings.Repeat("d", 64)))
	routeA2 := imageInstanceRoute(t, in, "a", "m1")
	if len(r.ImageRefusals()) != 0 || r.ImageRefused(routeA2) {
		t.Fatal("re-created target inherited the previous generation's refusal")
	}
	if r.RecordImageRefusal(instanceTarget("a", "m1"), routeA, "a-one", held) {
		t.Fatal("held refusal from the previous incarnation taught the re-created target")
	}
	if !r.RecordImageRefusal(instanceTarget("a", "m1"), routeA2, "a-one", r.NewEligibilityFence("").For(routeA2)) || !r.ImageRefused(routeA2) {
		t.Fatal("re-created target could not record a current refusal")
	}
}

// The C1 read-only view exposes only current generations; a retired entry is
// neither listed nor allowed to filter a later request.
func TestImageRefusalsReadOnlyOnlyCurrentGenerations(t *testing.T) {
	in := imageCapabilityInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, map[configured.Upstream]bool{
		{Provider: "a", Model: "m1"}: true,
		{Provider: "b", Model: "m1"}: true,
	})
	r := imageRouterFor(t, in)
	routeA := imageInstanceRoute(t, in, "a", "m1")
	if !r.RecordImageRefusal(instanceTarget("a", "m1"), routeA, "a-one", r.NewEligibilityFence("").For(routeA)) {
		t.Fatal("first refusal was not recorded")
	}
	changed := imageCapabilityInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, map[configured.Upstream]bool{
		{Provider: "a", Model: "m1"}: true,
		{Provider: "b", Model: "m1"}: true,
	})
	changed.Providers[0].BaseURL = "https://a2.example.invalid/v1"
	r.runtime.publishCandidate(capacityView(t, changed, strings.Repeat("e", 64)))
	if got := r.ImageRefusals(); len(got) != 0 {
		t.Fatalf("read-only view listed a retired generation: %+v", got)
	}
}

// A managed fixed instance freezes the same admission generation as the
// multi-candidate path, so its runtime refusal is still recorded safely.
func TestInstanceImageFixedTargetRecordsAdmissionGeneration(t *testing.T) {
	in := imageCapabilityInput([]routepolicy.Card{{Provider: "a", Model: "m1"}}, map[configured.Upstream]bool{
		{Provider: "a", Model: "m1"}: true,
	})
	graph, err := configured.CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	r := imageRouterFor(t, in)
	sel, route, err := freezeInstanceTarget(imageRequest(t), "route", instanceTarget("a", "m1"), graph, gateway.RequestBudget{Output: 1000}, 1, r)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := sel.eligibility.For(route)
	if snapshot == nil {
		t.Fatal("fixed target admission had no generation snapshot")
	}
	if !r.RecordImageRefusal(instanceTarget("a", "m1"), route, "a-one", snapshot) {
		t.Fatal("fixed target refusal was not recorded")
	}
	if !r.ImageRefused(route) {
		t.Fatal("fixed target refusal was not applied")
	}
}

func imageRouterFor(t *testing.T, in configured.GraphInput) *Router {
	return instanceRouter(t, in)
}

func TestImageRefusalLateWriteCannotReplaceNewGeneration(t *testing.T) {
	makeInput := func() configured.GraphInput {
		return imageCapabilityInput([]routepolicy.Card{{Provider: "a", Model: "m1"}}, map[configured.Upstream]bool{instanceTarget("a", "m1"): true})
	}
	in := makeInput()
	r := imageRouterFor(t, in)
	route := imageInstanceRoute(t, in, "a", "m1")
	old := r.NewEligibilityFence("").For(route)
	entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan bool, 1)
	var once sync.Once
	r.now = func() time.Time {
		blocked := false
		once.Do(func() { blocked = true; close(entered) })
		if blocked {
			<-resume
		}
		return hotTime
	}
	target := instanceTarget("a", "m1")
	go func() { done <- r.RecordImageRefusal(target, route, "a-one", old) }()
	<-entered
	changed := makeInput()
	changed.Providers[0].BaseURL = "https://a2.example.invalid/v1"
	r.runtime.publishCandidate(capacityView(t, changed, strings.Repeat("d", 64)))
	current := imageInstanceRoute(t, changed, "a", "m1")
	wroteNew := r.RecordImageRefusal(target, current, "a-one", r.NewEligibilityFence("").For(current))
	close(resume)
	if wroteOld := <-done; !wroteNew || wroteOld || !r.ImageRefused(current) {
		t.Fatalf("new refusal lost: wrote new=%v old=%v current=%+v", wroteNew, wroteOld, r.ImageRefusals())
	}
}

func TestImageRefusalAliasDeleteAndRecreateWhileWireStays(t *testing.T) {
	makeInput := func(model string) configured.GraphInput {
		return imageCapabilityInput([]routepolicy.Card{{Provider: "a", Model: model}}, map[configured.Upstream]bool{instanceTarget("a", "m1"): true, instanceTarget("a", "m4"): true})
	}
	in := makeInput("m1")
	r := imageRouterFor(t, in)
	a := imageInstanceRoute(t, in, "a", "m1")
	old := r.NewEligibilityFence("").For(a)
	removed := makeInput("m4")
	delete(removed.Providers[0].Models, "m1")
	r.runtime.publishCandidate(capacityView(t, removed, strings.Repeat("d", 64)))
	alias := imageInstanceRoute(t, removed, "a", "m4")
	if !r.RecordImageRefusal(instanceTarget("a", "m4"), alias, "a-one", r.NewEligibilityFence("").For(alias)) {
		t.Fatal("live alias did not learn")
	}
	r.runtime.publishCandidate(capacityView(t, in, strings.Repeat("e", 64)))
	if r.RecordImageRefusal(instanceTarget("a", "m1"), a, "a-one", old) || r.ImageRefused(a) || !r.ImageRefused(alias) {
		t.Fatalf("recreated alias inherited old generation: %+v", r.ImageRefusals())
	}
}

// imageInstanceRoute resolves the exact compiled route a test uses to record a
// runtime image refusal, so the refusal is bound to a real target generation.
func imageInstanceRoute(t *testing.T, in configured.GraphInput, provider, model string) configured.Route {
	t.Helper()
	view := capacityView(t, in, strings.Repeat("f", 64))
	route, err := view.Graph().RouteInstance("route", provider, model)
	if err != nil {
		t.Fatal(err)
	}
	return route
}

// The verified startup overlay is the same single source used by admission:
// following instances gain image eligibility, while an explicit user answer
// still wins and unknown remains unsupported.
func TestInstanceImageCandidatesUseVerifiedStartupEvidence(t *testing.T) {
	yes, no := true, false
	in := instanceInput([]routepolicy.Card{
		{Provider: "a", Model: "m1"},
		{Provider: "b", Model: "m1"},
	}, 4)
	in.ImageEvidence = func(providerID, wire string) *bool {
		switch {
		case providerID == "a" && wire == "a-one":
			return &yes
		case providerID == "b" && wire == "b-one":
			return &no
		default:
			return nil
		}
	}
	r := instanceRouter(t, in)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("c", 64), imageRequest(t), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "a" || sel.Route.ModelID != "m1" {
		t.Fatalf("verified image instance was not selected: %+v", sel.Route)
	}
	skips := sel.ImagePreSkips()
	if len(skips) != 1 || skips[0].Provider != "b" || skips[0].Model != "m1" || skips[0].Reason != store.SkipReasonImageUnsupported {
		t.Fatalf("verified negative evidence was not filtered: %+v", skips)
	}

	// An explicit user off wins over positive upstream evidence.
	in.Providers[0].Models["m1"] = func() configured.ModelSpec {
		m := in.Providers[0].Models["m1"]
		m.ImageSetting = credentials.ImageSetting(nil, &credentials.RouterInstanceSpec{Images: &no})
		return m
	}()
	r = instanceRouter(t, in)
	_, _, err = r.Begin(context.Background(), "route", strings.Repeat("d", 64), imageRequest(t), hotTime)
	var ge *gateway.Error
	if !errors.As(err, &ge) || ge.Code != gateway.CodeUnsupportedContent {
		t.Fatalf("explicit off was not honored: %v", err)
	}
}

// Admission freezes the resolved image capability: a later startup refresh can
// change only later requests, never the accepted request's targets.
func TestAcceptedRouteImageCapabilityStaysFrozenAcrossEvidenceChange(t *testing.T) {
	yes, no := true, false
	aImages := &no
	in := instanceInput([]routepolicy.Card{
		{Provider: "a", Model: "m1"},
		{Provider: "b", Model: "m1"},
	}, 2)
	in.ImageEvidence = func(providerID, wire string) *bool {
		switch {
		case providerID == "a" && wire == "a-one":
			return aImages
		case providerID == "b" && wire == "b-one":
			return &yes
		default:
			return nil
		}
	}
	r := instanceRouter(t, in)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("e", 64), imageRequest(t), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "b" || !slices.Equal(sel.FailoverTargets(), []configured.Upstream{{Provider: "b", Model: "m1"}}) {
		t.Fatalf("frozen image targets: %+v", sel.FailoverTargets())
	}
	aImages = &yes
	if sel.Route.ProviderID != "b" || !slices.Equal(sel.FailoverTargets(), []configured.Upstream{{Provider: "b", Model: "m1"}}) {
		t.Fatalf("later evidence changed an accepted route: %+v", sel.FailoverTargets())
	}
	next, _, err := r.Begin(context.Background(), "route", strings.Repeat("f", 64), imageRequest(t), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(next, hotTime, nil, false)
	if next.Route.ProviderID != "a" || !slices.Equal(next.FailoverTargets(), []configured.Upstream{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}) {
		t.Fatalf("later request did not observe refreshed evidence: %+v", next.FailoverTargets())
	}
}

// A legacy link also freezes each candidate's admission-time image answer. A
// later startup refresh may update only later requests; this request keeps its
// queued first send, retry and switch semantics for images and nothing else.
func TestAcceptedLegacyRouteImageCapabilityStaysFrozenAcrossEvidenceChange(t *testing.T) {
	yes, no := true, false
	aImages, bImages := &yes, &yes
	in := instanceInput(nil, 2)
	in.Endpoints = []configured.EndpointSpec{{ID: "route", Default: "a", Model: "m1", Models: []string{"m1"}, Attempts: 2,
		Route:     []routepolicy.Card{{Provider: "a"}, {Provider: "b"}},
		Upstreams: []configured.Upstream{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}}}
	in.ImageEvidence = func(providerID, wire string) *bool {
		switch {
		case providerID == "a" && wire == "a-one":
			return aImages
		case providerID == "b" && wire == "b-one":
			return bImages
		default:
			return nil
		}
	}
	r := instanceRouter(t, in)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("d", 64), imageRequest(t), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "a" || !slices.Equal(sel.FailoverCandidates(), []string{"a", "b"}) {
		t.Fatalf("legacy candidates: %+v", sel.FailoverCandidates())
	}
	first, _, err := r.BeginAttempt(context.Background(), sel, "a")
	if err != nil {
		t.Fatal(err)
	}
	first.End()
	// The refresh now says b cannot read images. The accepted request must keep
	// its admission-time answer and still reach the frozen legacy target.
	bImages = &no
	second, _, err := r.BeginAttempt(context.Background(), sel, "b")
	if err != nil {
		t.Fatalf("legacy target lost its admission image answer: %v", err)
	}
	second.End()
}

func TestLegacyImageAdmissionKeepsValidatedStartAcrossEvidenceReads(t *testing.T) {
	ctx := context.Background()
	in := admissionGraphInput(nil)
	in.Endpoints = []configured.EndpointSpec{{ID: "route", Model: "m1", Models: []string{"m1"}, Attempts: 2,
		Limit: in.DefaultLimit, Route: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}}}
	var armed, refreshed atomic.Bool
	in.ImageEvidence = func(provider, _ string) *bool {
		if provider == "b" && armed.Load() {
			// The start route has already resolved a positive image answer.
			// The backup's first read still returns the preceding answer.
			yes := !refreshed.Swap(true)
			return &yes
		}
		yes := !refreshed.Load()
		return &yes
	}
	r := instanceRouter(t, in)
	armed.Store(true)
	sel, _, err := r.Begin(ctx, "route", strings.Repeat("a", 64), imageRequest(t), hotTime)
	if err != nil {
		t.Fatalf("image admission changed after resolving the start: %v", err)
	}
	defer r.End(sel, hotTime, nil, false)
	if !refreshed.Load() || sel.Route.ProviderID != "a" {
		t.Fatalf("expected refresh during a's admission, got %s (refreshed=%v)", sel.Route.ProviderID, refreshed.Load())
	}
	lease, _, err := r.BeginAttempt(ctx, sel, "a")
	if err != nil {
		t.Fatalf("first send lost the validated image answer: %v", err)
	}
	lease.End()
	backup, _, err := r.BeginAttempt(ctx, sel, "b")
	if err != nil {
		t.Fatalf("switch lost the backup's admission image answer: %v", err)
	}
	backup.End()
	_, _, err = r.Begin(ctx, "route", strings.Repeat("b", 64), imageRequest(t), hotTime)
	var ge *gateway.Error
	if !errors.As(err, &ge) || ge.Code != gateway.CodeUnsupportedContent {
		t.Fatalf("new admission did not see refreshed evidence: %v", err)
	}
}

func TestLegacyImageAdmissionFreezesDeferredAllocationMembers(t *testing.T) {
	ctx := context.Background()
	in := admissionGraphInput(nil)
	var refreshed atomic.Bool
	in.ImageEvidence = func(provider, _ string) *bool {
		yes := provider != "b" || !refreshed.Load()
		return &yes
	}
	h := allocationHarnessFromInput(t, in)
	sel, _, err := h.r.BeginLegacyEntry(ctx, "legacya", strings.Repeat("a", 64), imageRequest(t), h.now)
	if err != nil {
		t.Fatal(err)
	}
	defer h.r.End(sel, h.now, nil, false)
	t19Begin(t, h, sel, "a")
	t19Finish429(t, h, sel, 1)
	refreshed.Store(true)
	entry, err := h.r.PrepareAllocationEntry(ctx, sel)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.r.CommitAllocation(ctx, entry, allocationEntryPick(t, entry, []string{"slot", "inner"}, "b")); err != nil {
		t.Fatalf("deferred entry lost the legacy admission image answer: %v", err)
	}
	lease := t19Begin(t, h, sel, "b")
	if lease.Number != 2 || !lease.Route.Capabilities.Images {
		t.Fatalf("deferred send lost the legacy admission image answer: %+v", lease.Route)
	}
}

// A later attempt reuses the image answer frozen at admission even if the
// startup refresh has since flipped that target's upstream declaration.
func TestAcceptedTargetImageCapabilityStaysFrozenOnLaterAttempt(t *testing.T) {
	yes, no := true, false
	aImages, bImages := &yes, &yes
	in := instanceInput([]routepolicy.Card{
		{Provider: "a", Model: "m1"},
		{Provider: "b", Model: "m1"},
	}, 2)
	in.ImageEvidence = func(providerID, wire string) *bool {
		switch {
		case providerID == "a" && wire == "a-one":
			return aImages
		case providerID == "b" && wire == "b-one":
			return bImages
		default:
			return nil
		}
	}
	r := instanceRouter(t, in)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), imageRequest(t), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "a" {
		t.Fatalf("initial route=%+v", sel.Route)
	}
	first, _, err := r.BeginAttempt(context.Background(), sel, "a")
	if err != nil {
		t.Fatal(err)
	}
	first.End()
	// The refresh now says b cannot read images. The accepted request must keep
	// the admission-time answer and still be allowed to reach its frozen target.
	bImages = &no
	second, _, err := r.BeginAttempt(context.Background(), sel, "b")
	if err != nil {
		t.Fatalf("later frozen target lost its admission image answer: %v", err)
	}
	second.End()
}
