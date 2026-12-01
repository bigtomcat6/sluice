package credentials

import (
	"encoding/json"
	"testing"

	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

func allocationRouterPreset() *string {
	preset := "deepseek"
	return &preset
}

// allocationRouterDocument nests every account source the router document can
// represent through allocation, failover and rules groups. All three auth
// unions (managed API key, environment API key, OpenCode API-key entry) are
// API-key sources; a ChatGPT subscription/OAuth account has no document shape.
func allocationRouterDocument() RouterDocument {
	return RouterDocument{
		Version: RouterVersionCurrent,
		Models:  []RouterModel{{ID: "m", ContextLimit: 8192, OutputLimit: 1024}},
		Providers: []RouterProvider{
			{ID: "api-key", Preset: allocationRouterPreset(), Protocol: protocol.OpenAIChat,
				Auth:   RouterAuth{Type: AuthTypeAPI, Key: "FAKE_ALLOCATION_KEY"},
				Models: []RouterProviderModel{{Model: "m"}}},
			{ID: "env-key", Preset: allocationRouterPreset(), Protocol: protocol.OpenAIChat,
				Auth:   RouterAuth{Type: AuthTypeEnv, Env: "ALLOCATION_TEST_KEY"},
				Models: []RouterProviderModel{{Model: "m"}}},
			{ID: "oc-key", Preset: allocationRouterPreset(), Protocol: protocol.OpenAIChat,
				Auth:   RouterAuth{Type: AuthTypeOpenCode, Ref: "synthetic-entry"},
				Models: []RouterProviderModel{{Model: "m"}}},
		},
		Links: []RouterLink{{
			ID: "work", Models: []string{"m"}, Model: "m", Attempts: 2,
			Route: []routepolicy.Card{{Group: "outer"}},
		}},
		Groups: []routepolicy.Group{
			{ID: "fail", Kind: routepolicy.KindFailover,
				Members: []routepolicy.Card{{Provider: "api-key"}, {Provider: "oc-key"}}},
			{ID: "branch", Kind: routepolicy.KindRules, Rules: []routepolicy.Rule{},
				Else: &routepolicy.Card{Provider: "env-key"}},
			{ID: "inner", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Members: []routepolicy.Card{{Provider: "oc-key"}, {Provider: "api-key"}}},
			{ID: "outer", Kind: routepolicy.KindAllocation, Mode: "balanced",
				Members: []routepolicy.Card{
					{Group: "fail"}, {Group: "branch"}, {Group: "inner"},
				}},
		},
		Retired: RouterRetired{Providers: []string{}},
	}
}

func allocationRouterRaw(t *testing.T, doc RouterDocument) []byte {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal allocation router: %v", err)
	}
	return raw
}

// TestAllocationRejectsNestedSubscription pins the account boundary for
// allocation groups with the metadata this baseline actually has: every
// representable provider auth is an API-key source, and a subscription/OAuth
// auth shape is rejected before any group path can make it routable.
func TestAllocationRejectsNestedSubscription(t *testing.T) {
	t.Run("api-key sources nest through allocation groups", func(t *testing.T) {
		raw := allocationRouterRaw(t, allocationRouterDocument())
		if _, err := ParseRouter(raw); err != nil {
			t.Fatalf("save rejected nested API-key providers: %v", err)
		}
		if _, err := ParseRouterForLoad(raw); err != nil {
			t.Fatalf("load rejected nested API-key providers: %v", err)
		}
	})

	t.Run("model compatibility follows every allocation branch", func(t *testing.T) {
		doc := allocationRouterDocument()
		// oc-key is reachable only through allocation/failover members.
		doc.Providers[2].Models = []RouterProviderModel{}
		raw := allocationRouterRaw(t, doc)
		_, err := ParseRouter(raw)
		assertRouterPathReason(t, err, "links[0].route[0]",
			"provider does not support the route model")
		if _, err := ParseRouterForLoad(raw); err != nil {
			t.Fatalf("load must tolerate an incompatible provider model: %v", err)
		}
	})

	t.Run("removed provider inside an allocation is load tolerant", func(t *testing.T) {
		doc := allocationRouterDocument()
		doc.Groups[3].Members = append(doc.Groups[3].Members, routepolicy.Card{Provider: "removed"})
		raw := allocationRouterRaw(t, doc)
		_, err := ParseRouter(raw)
		assertRouterPathReason(t, err, "groups[3].members[3]", "unknown provider")
		if _, err := ParseRouterForLoad(raw); err != nil {
			t.Fatalf("load must tolerate a removed allocation provider: %v", err)
		}
	})

	t.Run("subscription auth cannot enter any group path", func(t *testing.T) {
		for _, auth := range []RouterAuth{
			{Type: "oauth", Ref: "synthetic-chatgpt"},
			{Type: "chatgpt", Ref: "synthetic-chatgpt"},
		} {
			doc := allocationRouterDocument()
			doc.Providers[0].Auth = auth
			raw := allocationRouterRaw(t, doc)
			_, err := ParseRouter(raw)
			assertRouterPathReason(t, err, "router.providers[0].auth",
				"must contain exactly type and its credential field")
		}
	})
}
