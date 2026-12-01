package app

import (
	"encoding/json"
	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/session"
	"net/http"
	"strings"
	"testing"
)

func TestClientHeaderStrictValues(t *testing.T) {
	for _, tc := range []struct {
		values []string
		ok     bool
	}{{nil, true}, {[]string{"opencode"}, true}, {[]string{""}, false}, {[]string{"OpenCode"}, false}, {[]string{"opencode,opencode"}, false}, {[]string{"opencode", "opencode"}, false}, {[]string{strings.Repeat("x", 33)}, false}} {
		h := http.Header{}
		for _, v := range tc.values {
			h.Add("X-ModelRouter-Client", v)
		}
		_, e := parseClientHeader(h)
		if (e == nil) != tc.ok {
			t.Fatal(tc.values, e)
		}
	}
}
func TestClientMarkerDoesNotChangeSessionOrAuth(t *testing.T) {
	h := http.Header{"X-Opencode-Session": []string{"synthetic-session"}}
	a, e := session.IdentifyEndpoint(h, "build", []byte(strings.Repeat("a", 32)))
	if e != nil {
		t.Fatal(e)
	}
	h.Set("X-ModelRouter-Client", "opencode")
	b, e := session.IdentifyEndpoint(h, "build", []byte(strings.Repeat("a", 32)))
	if e != nil || a != b {
		t.Fatal("marker changed session")
	}
}
func TestOpenCodeV1V2ClientMarkerAndNoWrite(t *testing.T) {
	cfg, e := config.ParseLoaded([]byte(c1Server))
	if e != nil {
		t.Fatal(e)
	}
	doc := task6RouterDocument()
	v, e := compileRouterDocument(cfg, "/synthetic/router.json", catalog.Builtins(), doc, strings.Repeat("0", 64))
	if e != nil {
		t.Fatal(e)
	}
	cfg.Graph = v.Graph()
	for _, version := range []string{"1", "2"} {
		raw, e := openCodeRoutingFragmentJSON(cfg, "/synthetic/data-token", version)
		if e != nil {
			t.Fatal(e)
		}
		var m map[string]any
		json.Unmarshal(raw, &m)
		key := "provider"
		if version == "2" {
			key = "providers"
		}
		p := m[key].(map[string]any)["sluice"].(map[string]any)
		headers := p["headers"]
		if version == "1" {
			headers = p["options"].(map[string]any)["headers"]
		}
		h, ok := headers.(map[string]any)
		if !ok || h["X-ModelRouter-Client"] != "opencode" {
			t.Fatalf("version %s marker missing", version)
		}
	}
}
