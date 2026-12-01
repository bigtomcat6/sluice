package credentials

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRouterUpstreamAccountExclusivePresence(t *testing.T) {
	base := parseRouterFixture(t, routerV6Fixture)
	if base.UpstreamAccountExclusive != nil || base.EffectiveUpstreamAccountExclusive() {
		t.Fatal("default is not absent/off")
	}
	for _, value := range []bool{true, false} {
		next, err := BuildRouterCandidate(base, base.Models, base.Providers, base.Links, nil, nil, nil, &value)
		if err != nil {
			t.Fatal(err)
		}
		kept, err := BuildRouterCandidate(next, next.Models, next.Providers, next.Links, nil, nil, nil)
		if err != nil || kept.UpstreamAccountExclusive == nil || kept.EffectiveUpstreamAccountExclusive() != value {
			t.Fatalf("presence lost: %v", err)
		}
		raw, _ := json.Marshal(kept)
		if !strings.Contains(string(raw), `"upstream_account_exclusive":`) {
			t.Fatal("explicit false/true omitted")
		}
		parsed, err := ParseRouter(raw)
		if err != nil || parsed.EffectiveUpstreamAccountExclusive() != value {
			t.Fatalf("roundtrip: %v", err)
		}
		base = next
	}
	for _, value := range []string{"null", `"true"`, "1"} {
		raw := strings.Replace(routerV6Fixture, `"version": 6,`, `"version": 6, "upstream_account_exclusive": `+value+`,`, 1)
		if _, err := ParseRouter([]byte(raw)); err == nil {
			t.Fatalf("accepted %s", value)
		}
	}
}
