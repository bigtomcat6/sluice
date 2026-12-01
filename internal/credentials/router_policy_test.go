package credentials

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/routepolicy"
)

const routerV5Fixture = `{
  "version": 5,
  "models": [{"id": "deepseek-v4.1-flash", "context_limit": 128000, "output_limit": 8192}],
  "providers": [
    {"id": "opendesign2", "preset": "deepseek", "auth": {"type": "api", "key": "FAKE_ONLY"},
     "models": [{"model": "deepseek-v4.1-flash"}]},
    {"id": "commandcode", "preset": "deepseek", "auth": {"type": "api", "key": "FAKE_ONLY"},
     "models": [{"model": "deepseek-v4.1-flash"}]},
    {"id": "opencode-go", "preset": "deepseek", "auth": {"type": "api", "key": "FAKE_ONLY"},
     "models": [{"model": "deepseek-v4.1-flash"}]},
    {"id": "opendesign", "preset": "deepseek", "auth": {"type": "api", "key": "FAKE_ONLY"},
     "models": [{"model": "deepseek-v4.1-flash"}]}
  ],
  "schedules": [
    {"id": "dp-peak", "name": "DeepSeek 高峰", "timezone": "Asia/Shanghai",
     "when": {"all": [{"weekday": [1, 2, 3, 4, 5]},
                      {"any": [{"time": {"start": "09:00", "end": "12:00"}},
                               {"time": {"start": "14:00", "end": "18:00"}}]}]}}
  ],
  "groups": [
    {"id": "group-1", "name": "dp高峰 - Cmd", "kind": "rules",
     "rules": [{"id": "r1", "if": "dp-peak", "then": {"provider": "opendesign2"}}],
     "else": {"provider": "commandcode"}},
    {"id": "od-pair", "name": "两个 Open Design", "kind": "failover",
     "members": [{"provider": "opendesign"}, {"provider": "opendesign2"}]}
  ],
  "links": [
    {"id": "implementer", "models": ["deepseek-v4.1-flash"], "model": "deepseek-v4.1-flash",
     "attempts": 2,
     "route": [{"group": "group-1"}, {"provider": "commandcode"},
               {"provider": "opencode-go"}, {"provider": "opendesign"}]}
  ],
  "retired": {"providers": []}
}`

func parseRouterFixture(t *testing.T, raw string) RouterDocument {
	t.Helper()
	doc, err := ParseRouter([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return doc
}

func TestParseRouterV5RoundTrip(t *testing.T) {
	doc := parseRouterFixture(t, routerV5Fixture)
	if doc.Version != 5 || len(doc.Schedules) != 1 || len(doc.Groups) != 2 {
		t.Fatalf("v5 fields missing: %+v", doc)
	}
	if len(doc.Links) != 1 || len(doc.Links[0].Route) != 4 || doc.Links[0].Attempts != 2 {
		t.Fatalf("route fields missing: %+v", doc.Links[0])
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	again := parseRouterFixture(t, string(raw))
	if !reflect.DeepEqual(doc, again) {
		t.Fatal("round trip changed the document")
	}
	reborn, err := json.Marshal(again)
	if err != nil {
		t.Fatalf("remarshal: %v", err)
	}
	if !bytes.Equal(raw, reborn) {
		t.Fatal("round trip not byte stable")
	}
}

func TestParseRouterV5RejectsLegacyFields(t *testing.T) {
	cases := []struct{ name, insert, path string }{
		{"target_groups", `"target_groups": [],`, "target_groups"},
		{"failover", `"failover": {"enabled": true, "providers": ["opendesign"]},`, "links[0].failover"},
		{"target_group", `"target_group": "od-pair",`, "links[0].target_group"},
		{"providers", `"providers": ["opendesign"],`, "links[0].providers"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var raw string
			if tc.path == "target_groups" {
				raw = strings.Replace(routerV5Fixture, `"schedules": [`, tc.insert+`"schedules": [`, 1)
			} else {
				raw = strings.Replace(routerV5Fixture, `"id": "implementer"`, tc.insert+`"id": "implementer"`, 1)
			}
			_, err := ParseRouter([]byte(raw))
			assertRouterPathReason(t, err, tc.path, "not allowed in version 5")
		})
	}
}

func TestParseRouterLegacyRejectsV5Fields(t *testing.T) {
	legacy := `{"version":4,"models":[{"id":"deepseek-v4.1-flash","context_limit":128000,"output_limit":8192}],
		"providers":[{"id":"fake","preset":"deepseek","auth":{"type":"api","key":"FAKE_ONLY"},
			"models":[{"model":"deepseek-v4.1-flash"}]}],
		"target_groups":[],
		"links":[{"id":"implementer","models":["deepseek-v4.1-flash"],"model":"deepseek-v4.1-flash"}],
		"retired":{"providers":[]}}`
	cases := []struct{ name, insert, path string }{
		{"schedules", `"schedules": [],`, "schedules"},
		{"groups", `"groups": [],`, "groups"},
		{"route", `"route": [],`, "links[0].route"},
		{"attempts", `"attempts": 2,`, "links[0].attempts"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var raw string
			if tc.path == "schedules" || tc.path == "groups" {
				raw = strings.Replace(legacy, `"target_groups":[],`, `"target_groups":[],`+tc.insert, 1)
			} else {
				raw = strings.Replace(legacy, `"id":"implementer"`, tc.insert+`"id":"implementer"`, 1)
			}
			_, err := ParseRouter([]byte(raw))
			assertRouterPathReason(t, err, tc.path, "requires version 5")
		})
	}
}

func TestParseRouterRejectsUnsupportedVersion(t *testing.T) {
	raw := strings.Replace(routerV5Fixture, `"version": 5`, `"version": 8`, 1)
	_, err := ParseRouter([]byte(raw))
	assertRouterPathReason(t, err, "version", "unsupported version")
}

func TestParseRouterV5RouteErrorsUseLinkPath(t *testing.T) {
	raw := strings.Replace(routerV5Fixture,
		`{"group": "group-1"}, {"provider": "commandcode"}`,
		`{"group": "group-1"}, {"provider": "ghost"}`, 1)
	_, err := ParseRouter([]byte(raw))
	assertRouterPathReason(t, err, "links[0].route[1]", "unknown provider")
}

func TestParseRouterV5ToleratesBrokenScheduleOnLoad(t *testing.T) {
	raw := strings.Replace(routerV5Fixture, `"timezone": "Asia/Shanghai"`, `"timezone": "Mars/Phobos"`, 1)
	doc, err := ParseRouterForLoad([]byte(raw))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if doc.Schedules[0].Timezone != "Mars/Phobos" {
		t.Fatalf("schedule: %+v", doc.Schedules[0])
	}
}

func TestParseRouterForLoadToleratesMissingProvider(t *testing.T) {
	raw := strings.Replace(routerV5Fixture,
		`{"group": "group-1"}, {"provider": "commandcode"}`,
		`{"provider": "removed"}, {"provider": "commandcode"}`, 1)
	doc, err := ParseRouterForLoad([]byte(raw))
	if err != nil {
		t.Fatalf("load must tolerate a removed provider: %v", err)
	}
	if doc.Links[0].Route[0].Provider != "removed" {
		t.Fatalf("route: %+v", doc.Links[0].Route)
	}
	// The save path remains strict.
	_, err = ParseRouter([]byte(raw))
	assertRouterPathReason(t, err, "links[0].route[0]", "unknown provider")
}

func TestParseRouterForLoadToleratesMissingProviderInGroupAndModel(t *testing.T) {
	raw := strings.Replace(routerV5Fixture, `"provider": "commandcode"`, `"provider": "removed"`, 2)
	if _, err := ParseRouterForLoad([]byte(raw)); err != nil {
		t.Fatalf("load must tolerate removed group providers: %v", err)
	}
	_, err := ParseRouter([]byte(raw))
	if err == nil {
		t.Fatal("save accepted removed group providers")
	}

	incompatible := strings.Replace(routerV5Fixture,
		`{"id": "deepseek-v4.1-flash", "context_limit": 128000, "output_limit": 8192}`,
		`{"id": "deepseek-v4.1-flash", "context_limit": 128000, "output_limit": 8192},
		 {"id": "other", "context_limit": 128000, "output_limit": 8192}`, 1)
	incompatible = strings.Replace(incompatible,
		`{"id": "commandcode", "preset": "deepseek", "auth": {"type": "api", "key": "FAKE_ONLY"},
     "models": [{"model": "deepseek-v4.1-flash"}]}`,
		`{"id": "commandcode", "preset": "deepseek", "auth": {"type": "api", "key": "FAKE_ONLY"},
     "models": [{"model": "other"}]}`, 1)
	if _, err := ParseRouterForLoad([]byte(incompatible)); err != nil {
		t.Fatalf("load must tolerate an incompatible provider model: %v", err)
	}
	_, err = ParseRouter([]byte(incompatible))
	assertRouterPathReason(t, err, "links[0].route[0]", "provider does not support the route model")
}

func TestParseRouterV5RequiresAttempts(t *testing.T) {
	raw := strings.Replace(routerV5Fixture, `"attempts": 2,`, ``, 1)
	_, err := ParseRouter([]byte(raw))
	assertRouterPathReason(t, err, "links[0].attempts", "required field")
}

func TestParseRouterV5UnlimitedAttemptsRoundTrip(t *testing.T) {
	raw := strings.Replace(routerV5Fixture, `"attempts": 2,`, `"attempts": -1,`, 1)
	doc := parseRouterFixture(t, raw)
	if doc.Links[0].Attempts != routepolicy.UnlimitedAttempts {
		t.Fatalf("attempts = %d, want %d", doc.Links[0].Attempts, routepolicy.UnlimitedAttempts)
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(encoded), `"attempts":-1`) {
		t.Fatalf("explicit unlimited attempts were not written: %s", encoded)
	}
	again := parseRouterFixture(t, string(encoded))
	if again.Links[0].Attempts != routepolicy.UnlimitedAttempts || !reflect.DeepEqual(doc, again) {
		t.Fatal("unlimited attempts did not survive the round trip")
	}
}

func TestParseRouterV5RejectsInvalidAttempts(t *testing.T) {
	for _, attempts := range []string{"0", "-2", "-100", "5"} {
		t.Run(attempts, func(t *testing.T) {
			raw := strings.Replace(routerV5Fixture, `"attempts": 2,`, `"attempts": `+attempts+`,`, 1)
			_, err := ParseRouter([]byte(raw))
			assertRouterPathReason(t, err, "links[0].route", "attempts out of range")
			if _, err := ParseRouterForLoad([]byte(raw)); err == nil {
				t.Fatal("load accepted invalid attempts")
			}
		})
	}
}

func assertRouterPathReason(t *testing.T, err error, path, reason string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error at %s: %s", path, reason)
	}
	var ve *RouterValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected *RouterValidationError, got %T: %v", err, err)
	}
	if ve.Path != path || ve.Reason != reason {
		t.Fatalf("got %s: %s, want %s: %s", ve.Path, ve.Reason, path, reason)
	}
}
