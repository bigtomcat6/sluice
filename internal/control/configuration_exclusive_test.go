package control

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestConfigExclusivePresenceAndValidation(t *testing.T) {
	for _, value := range []string{"omitted", "true", "false", "null", `"true"`, "1"} {
		t.Run(value, func(t *testing.T) {
			body := configPutFixture
			if value != "omitted" {
				body = strings.Replace(body, `"base_revision":"rev"`, `"base_revision":"rev","upstream_account_exclusive":`+value, 1)
			}
			var got ConfigUpdate
			calls := 0
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
				calls++
				got = in
				return ConfigResult{Revision: "next", Warnings: []string{}}, nil
			}})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", body)
			if value != "omitted" && value != "true" && value != "false" {
				if w.Code != 400 || calls != 0 {
					t.Fatalf("invalid type reached mutation: %d/%d", w.Code, calls)
				}
				return
			}
			if w.Code != 200 || calls != 1 {
				t.Fatalf("PUT: %d %s", w.Code, w.Body.String())
			}
			if value == "omitted" {
				if got.UpstreamAccountExclusive != nil {
					t.Fatal("omission became present")
				}
				return
			}
			if got.UpstreamAccountExclusive == nil || *got.UpstreamAccountExclusive != (value == "true") {
				t.Fatal("boolean value lost")
			}
		})
	}
	raw, _ := json.Marshal(ConfigDocument{})
	if !strings.Contains(string(raw), `"upstream_account_exclusive":false`) {
		t.Fatal("GET false omitted")
	}
}
