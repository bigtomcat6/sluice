package credentials

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

func TestRouterCandidateKeepAndRetirement(t *testing.T) {
	current := EmptyRouter()
	current.Models = []RouterModel{{ID: "m", ContextLimit: 100, OutputLimit: 10}}
	preset := "openrouter"
	current.Providers = []RouterProvider{{ID: "old", Preset: &preset, Auth: RouterAuth{Type: "env", Env: "FAKE_ROUTER_KEY"}, Models: []RouterProviderModel{{Model: "m"}}, OpenRouterQuantizations: []string{"fp16"}}, {ID: "deleted", Preset: &preset, Auth: RouterAuth{Type: "api", Key: "fake-deleted-key"}, Models: []RouterProviderModel{}}}
	current.Retired.Providers = []string{"retired"}
	current.Links = []RouterLink{{ID: "build", Models: []string{"m"}, Model: "m", Providers: []string{"old"}, Body: map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"low"`), "seed": json.RawMessage(`9223372036854775807`), "temperature": json.RawMessage(`0.123456789123456789`), "extension": json.RawMessage(`{"__proto__":{"polluted":true},"array":[null,[9223372036854775807,0.123456789123456789]]}`)}}}
	providers := []RouterProvider{{ID: "old", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: "keep"}, Models: []RouterProviderModel{{Model: "m"}}}}
	links := []RouterLink{{ID: "build", Models: []string{"m"}, Model: "m", Providers: []string{"old"}}}
	next, err := BuildRouterCandidate(current, current.Models, providers, links, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if next.Providers[0].Auth != current.Providers[0].Auth || !reflect.DeepEqual(next.Providers[0].OpenRouterQuantizations, []string{"fp16"}) || string(next.Links[0].Body["reasoning_effort"]) != `"low"` || !reflect.DeepEqual(next.Retired.Providers, []string{"retired", "deleted"}) {
		t.Fatal("lost private or omitted fields")
	}
	for key, raw := range current.Links[0].Body {
		if string(next.Links[0].Body[key]) != string(raw) {
			t.Fatalf("omitted body field %s lost exact JSON", key)
		}
	}
	next.Links[0].Body["reasoning_effort"][1] = 'X'
	if string(current.Links[0].Body["reasoning_effort"]) != `"low"` {
		t.Fatal("candidate aliases current document")
	}
	providers[0].ID = "new"
	_, err = BuildRouterCandidate(current, current.Models, providers, []RouterLink{}, nil, nil, nil)
	var field *RouterValidationError
	if !errors.As(err, &field) || field.Path != "providers[0].auth" {
		t.Fatalf("keep on new provider: %v", err)
	}
	providers[0].ID = "retired"
	providers[0].Auth = RouterAuth{Type: "api", Key: "fake-key"}
	_, err = BuildRouterCandidate(current, current.Models, providers, []RouterLink{}, nil, nil, nil)
	if !errors.As(err, &field) || field.Path != "providers[0].id" {
		t.Fatalf("retired id reused: %v", err)
	}
}

func TestRouterCandidateTypedValidationNeverEchoesKeys(t *testing.T) {
	for _, raw := range []string{
		`{"version":1,"models":[{"id":"PRIVATE_KEY","context_limit":1,"output_limit":1}],"providers":[],"links":[],"retired":{"providers":[]}}`,
		`{"version":1,"models":[],"providers":[],"links":[],"retired":{"providers":[]},"PRIVATE_KEY":true}`,
		`{"version":1,"models":[{"id":"m","name":"PRIVATE_KEY\n","context_limit":1,"output_limit":1}],"providers":[],"links":[],"retired":{"providers":[]}}`,
	} {
		_, err := ParseRouter([]byte(raw))
		var field *RouterValidationError
		if !errors.As(err, &field) || field.Path == "" || strings.Contains(err.Error(), "PRIVATE_KEY") {
			t.Fatalf("unsafe/untyped validation: %v", err)
		}
	}
}
