package control

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestConfigPutLegacyKeysReturnUpgradeRequired(t *testing.T) {
	base := `{"base_revision":"rev","models":[{"id":"m","context_limit":100,"output_limit":10}],
		"providers":[{"id":"p","preset":null,"base_url":"http://127.0.0.1:1234","auth":{"type":"keep"},"models":[{"model":"m"}]}],
		"links":[{"id":"build","models":["m"],"model":"m","route":[{"provider":"p"}],"attempts":2}]}`
	cases := []struct{ name, insert, path string }{
		{"target_groups", `"target_groups": [],`, "target_groups"},
		{"selections", `"selections": {"build": "p"},`, "selections"},
		{"failover", `"failover": {"enabled": true, "providers": ["p"]},`, "links[0].failover"},
		{"target_group", `"target_group": "tg",`, "links[0].target_group"},
		{"providers", `"providers": ["p"],`, "links[0].providers"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var raw string
			if tc.path == "target_groups" || tc.path == "selections" {
				raw = "{" + tc.insert + base[1:]
			} else {
				raw = strings.Replace(base, `"id":"build"`, tc.insert+`"id":"build"`, 1)
			}
			calls := 0
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil,
				ConfigurationAPI{Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
					calls++
					return ConfigResult{Revision: "next", Warnings: []string{}}, nil
				}})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", raw)
			if w.Code != 409 {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			var e struct {
				Error struct{ Code string }
			}
			if json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Error.Code != "config_upgrade_required" {
				t.Fatalf("error=%s", w.Body.String())
			}
			if calls != 0 {
				t.Fatal("legacy request reached mutation")
			}
		})
	}
}
