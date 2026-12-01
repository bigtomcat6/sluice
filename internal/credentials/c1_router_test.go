package credentials

import (
	"encoding/json"
	"strings"
	"testing"
)

const routerFixture = `{"version":1,"models":[],"providers":[{"id":"fake","preset":"deepseek","auth":{"type":"api","key":"FAKE_ONLY"},"models":[]}],"links":[],"retired":{"providers":[]}}`

func TestC1RouterExactUnionPresence(t *testing.T) {
	for _, tc := range []struct{ name, old, replacement string }{
		{"preset empty base", `"preset":"deepseek"`, `"preset":"deepseek","base_url":""`},
		{"api empty ref", `"key":"FAKE_ONLY"`, `"key":"FAKE_ONLY","ref":""`},
		{"api empty env", `"key":"FAKE_ONLY"`, `"key":"FAKE_ONLY","env":""`},
		{"env empty key", `"type":"api","key":"FAKE_ONLY"`, `"type":"env","env":"C1_FAKE","key":""`},
		{"opencode empty key", `"type":"api","key":"FAKE_ONLY"`, `"type":"opencode","ref":"fake","key":""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRouter([]byte(strings.Replace(routerFixture, tc.old, tc.replacement, 1)))
			if err == nil {
				t.Fatal("accepted forbidden field presence")
			}
			if strings.Contains(err.Error(), "FAKE_ONLY") {
				t.Fatal("secret echoed")
			}
		})
	}
}

func TestC1RouterStrictEnvelope(t *testing.T) {
	for name, raw := range map[string]string{
		"duplicate":    strings.Replace(routerFixture, `"version":1`, `"version":1,"version":1`, 1),
		"case alias":   strings.Replace(routerFixture, `"version":1`, `"Version":1`, 1),
		"null list":    strings.Replace(routerFixture, `"models":[]`, `"models":null`, 1),
		"missing list": strings.Replace(routerFixture, `"models":[],`, ``, 1),
		"wrong scalar": strings.Replace(routerFixture, `"version":1`, `"version":"1"`, 1),
		"unknown":      strings.Replace(routerFixture, `"version":1`, `"version":1,"FAKE_ONLY":true`, 1),
		"deep":         strings.Replace(routerFixture, `"links":[]`, `"links":`+strings.Repeat("[", 100)+`0`+strings.Repeat("]", 100), 1),
		"oversize":     strings.Repeat(" ", maxAccountsFileBytes+1),
		"malformed":    routerFixture + `{`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseRouter([]byte(raw)); err == nil {
				t.Fatal("accepted invalid document")
			}
		})
	}
	for _, kind := range []string{`{"type":"api","key":"FAKE_ONLY"}`, `{"type":"env","env":"C1_FAKE"}`, `{"type":"opencode","ref":"fake"}`} {
		var doc map[string]any
		_ = json.Unmarshal([]byte(routerFixture), &doc)
		var auth any
		_ = json.Unmarshal([]byte(kind), &auth)
		doc["providers"].([]any)[0].(map[string]any)["auth"] = auth
		raw, _ := json.Marshal(doc)
		if _, err := ParseRouter(raw); err != nil {
			t.Fatal(err)
		}
	}
}
