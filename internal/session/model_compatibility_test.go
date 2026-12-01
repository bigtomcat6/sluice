package session

import (
	"context"
	"reflect"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
)

func TestModelCompatibleContinuationFiltersPlanByBoundModel(t *testing.T) {
	d := c2Document()
	d.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	d.Links[0].Attempts = 2
	h := newConfigHarness(t, d)
	first := h.begin(t, "user")
	h.r.End(first, h.now, nil, false)
	d.Links[0].Model = "m2"
	d.Providers[1].Models = d.Providers[1].Models[1:]
	h.update(t, d)
	next, _, err := h.r.Begin(context.Background(), "build", first.SessionHMAC, hotRequest(t, "assistant"), h.now)
	if err != nil {
		t.Fatal(err)
	}
	defer h.r.End(next, h.now, nil, false)
	if next.Route.ModelID != "m1" || !reflect.DeepEqual(next.FailoverCandidates(), []string{"a"}) {
		t.Fatalf("continuation changed model or retained incompatible plan item: %s %v", next.Route.ModelID, next.FailoverCandidates())
	}
}

func TestModelSwitchWritesVersionFiveWithoutLegacyAuthority(t *testing.T) {
	h := newConfigHarness(t, c2Document())
	if _, err := h.r.SwitchModel(context.Background(), "build", "m2"); err != nil {
		t.Fatal(err)
	}
	saved, err := credentials.ReadRouter(h.path)
	if err != nil || saved.Version != credentials.RouterVersionCurrent {
		t.Fatalf("model switch version: %+v %v", saved, err)
	}
	link := saved.Links[0]
	if len(link.Providers) != 0 || link.Failover != nil || link.TargetGroup != nil || link.Route == nil || link.Attempts < routepolicy.MinAttempts {
		t.Fatalf("model switch kept legacy authority or lost the v5 route: %+v", link)
	}
}
