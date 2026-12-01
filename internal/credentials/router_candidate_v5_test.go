package credentials

import (
	"slices"
	"testing"

	"sluice/internal/routepolicy"
)

func v5CandidateDoc(t *testing.T) RouterDocument {
	t.Helper()
	return parseRouterFixture(t, routerV5Fixture)
}

func TestBuildRouterCandidateV5KeepsRouteAndAttempts(t *testing.T) {
	base := v5CandidateDoc(t)
	next, err := BuildRouterCandidate(base, base.Models, base.Providers, base.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	if next.Version != RouterVersionCurrent || next.TargetGroups != nil {
		t.Fatalf("version=%d targetGroups=%v", next.Version, next.TargetGroups)
	}
	if len(next.Schedules) != 1 || len(next.Groups) != 2 {
		t.Fatalf("policy not kept: schedules=%d groups=%d", len(next.Schedules), len(next.Groups))
	}
	link := next.Links[0]
	if len(link.Route) != 4 || link.Attempts != 2 || link.Failover != nil || link.TargetGroup != nil || link.Providers != nil {
		t.Fatalf("link: %+v", link)
	}
}

func TestBuildRouterCandidateV5KeepsUnlimitedAttempts(t *testing.T) {
	base := v5CandidateDoc(t)
	links := slices.Clone(base.Links)
	links[0].Attempts = routepolicy.UnlimitedAttempts
	next, err := BuildRouterCandidate(base, base.Models, base.Providers, links, nil, nil, nil)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	if next.Links[0].Attempts != routepolicy.UnlimitedAttempts {
		t.Fatalf("attempts = %d, want %d", next.Links[0].Attempts, routepolicy.UnlimitedAttempts)
	}
}

func TestBuildRouterCandidateNewRouteDefaultsToTwoAttempts(t *testing.T) {
	base := v5CandidateDoc(t)
	fresh := RouterLink{ID: "fresh", Models: []string{"deepseek-v4.1-flash"}, Model: "deepseek-v4.1-flash",
		Route: []routepolicy.Card{{Provider: "commandcode"}}}
	links := append(slices.Clone(base.Links), fresh)
	next, err := BuildRouterCandidate(base, base.Models, base.Providers, links, nil, nil, nil)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	var added *RouterLink
	for i := range next.Links {
		if next.Links[i].ID == "fresh" {
			added = &next.Links[i]
		}
	}
	if added == nil || len(added.Route) != 1 || added.Attempts != routepolicy.DefaultAttempts {
		t.Fatalf("new link: %+v", added)
	}
	// A new route without a route list is rejected.
	empty := RouterLink{ID: "empty", Models: []string{"deepseek-v4.1-flash"}, Model: "deepseek-v4.1-flash"}
	_, err = BuildRouterCandidate(base, base.Models, base.Providers, append(slices.Clone(base.Links), empty), nil, nil, nil)
	assertRouterPathReason(t, err, "links[1].route", "required field")
}

func TestBuildRouterCandidateRejectsRemovingReferenced(t *testing.T) {
	base := v5CandidateDoc(t)

	// Removing a provider referenced by group-1's else.
	kept := []RouterProvider{}
	for _, p := range base.Providers {
		if p.ID != "commandcode" {
			kept = append(kept, p)
		}
	}
	_, err := BuildRouterCandidate(base, base.Models, kept, base.Links, nil, nil, nil)
	assertRouterPathReason(t, err, "groups[0].else", "unknown provider")

	// Removing a group referenced by a route list.
	groups := []routepolicy.Group{}
	for _, g := range base.Groups {
		if g.ID != "od-pair" {
			groups = append(groups, g)
		}
	}
	links := slices.Clone(base.Links)
	links[0].Route = append(slices.Clone(links[0].Route), routepolicy.Card{Group: "od-pair"})
	_, err = BuildRouterCandidate(base, base.Models, base.Providers, links, nil, &groups, nil)
	assertRouterPathReason(t, err, "links[0].route[4]", "unknown group")

	// Removing a schedule referenced by group-1's rule.
	schedules := []routepolicy.Schedule{}
	_, err = BuildRouterCandidate(base, base.Models, base.Providers, base.Links, &schedules, nil, nil)
	assertRouterPathReason(t, err, "groups[0].rules[0].if", "unknown schedule")
}
