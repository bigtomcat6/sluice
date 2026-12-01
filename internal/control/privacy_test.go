package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPrivacyControlOpenAPIContract(t *testing.T) {
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if json.Unmarshal(readOpenAPI(t), &doc) != nil {
		t.Fatal("OpenAPI parse")
	}
	for path, methods := range map[string][]string{
		"/api/v3/privacy": {"get", "put"}, "/api/v3/privacy/preview": {"post"}, "/api/v3/privacy/model/download": {"post"}, "/api/v3/privacy/model/cancel": {"post"}, "/api/v3/privacy/model/remove": {"post"}, "/api/v3/privacy/masking/summary": {"get"}, "/api/v3/privacy/masking/records": {"get"}, "/api/v3/privacy/masking/records/{id}": {"get"}, "/api/v3/privacy/masking/records/{id}/payload": {"get"}, "/api/v3/privacy/masking/records/{id}/reveal": {"post"}, "/api/v3/privacy/masking/clear": {"post"},
	} {
		for _, method := range methods {
			var operation struct {
				Security []map[string][]string `json:"security"`
			}
			if json.Unmarshal(doc.Paths[path][method], &operation) != nil || len(operation.Security) != 1 {
				t.Fatal("privacy operation missing security")
			}
			if _, ok := operation.Security[0]["controlToken"]; !ok {
				t.Fatal("privacy operation wrong security")
			}
		}
	}
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal("schemas parse")
	}
	warning := schemas["PrivacyDocument"]["properties"].(map[string]any)["warning_code"].(map[string]any)
	if warning["type"] != "string" {
		t.Fatal("warning nullable")
	}
	values := warning["enum"].([]any)
	if len(values) != 2 || values[0] != "" || values[1] != "privacy_cleanup_pending" {
		t.Fatal("warning enum")
	}
	for _, global := range []string{"Snapshot", "PrivacyPreviewResult", "PrivacyRecord"} {
		props := schemas[global]["properties"].(map[string]any)
		if _, ok := props["warning_code"]; ok {
			t.Fatal("warning escaped dedicated document")
		}
	}
}

type privacyProbe struct{ calls int }

func (p *privacyProbe) ServePrivacy(w http.ResponseWriter, r *http.Request) {
	p.calls++
	w.WriteHeader(204)
}

func TestPrivacyControlAuthAndRawPaths(t *testing.T) {
	routes := []struct{ method, path string }{
		{"GET", "/api/v3/privacy"}, {"PUT", "/api/v3/privacy"}, {"POST", "/api/v3/privacy/preview"},
		{"POST", "/api/v3/privacy/model/download"}, {"POST", "/api/v3/privacy/model/cancel"}, {"POST", "/api/v3/privacy/model/remove"},
		{"GET", "/api/v3/privacy/masking/summary"}, {"GET", "/api/v3/privacy/masking/records"}, {"GET", "/api/v3/privacy/masking/records/record-1"},
		{"GET", "/api/v3/privacy/masking/records/record-1/payload"}, {"POST", "/api/v3/privacy/masking/records/record-1/reveal"}, {"POST", "/api/v3/privacy/masking/clear"},
	}
	for _, route := range routes {
		t.Run(route.method+route.path, func(t *testing.T) {
			p := &privacyProbe{}
			h := WithPrivacy(NewHandler(&staticSource{}, "control-secret", "127.0.0.1:8081"), p)
			cases := []struct {
				path, method, token, host, origin string
				status                            int
			}{
				{route.path, route.method, "control-secret", "127.0.0.1:8081", "", 204},
				{route.path, route.method, "data-secret", "127.0.0.1:8081", "", 401},
				{route.path, route.method, "control-secret", "evil.invalid", "", 403},
				{route.path, route.method, "control-secret", "127.0.0.1:8081", "https://evil.invalid", 403},
			}
			for _, method := range []string{"GET", "PUT", "POST", "DELETE", "PATCH", "OPTIONS", "HEAD"} {
				if method != route.method && !(route.path == "/api/v3/privacy" && (method == "GET" || method == "PUT")) {
					cases = append(cases, struct {
						path, method, token, host, origin string
						status                            int
					}{route.path, method, "control-secret", "127.0.0.1:8081", "", 405})
				}
			}
			for _, path := range []string{route.path + "/", route.path + "/extra/extra", strings.Replace(route.path, "/privacy", "//privacy", 1), strings.Replace(route.path, "/api/", "//api//", 1), strings.Replace(route.path, "/privacy", "%2fprivacy", 1), strings.Replace(route.path, "privacy", "%70rivacy", 1), route.path + "?unknown=x", route.path + "?%64ays=1", route.path + "?days=1&days=2", route.path + "?days=%31", route.path + "?days=1&"} {
				cases = append(cases, struct {
					path, method, token, host, origin string
					status                            int
				}{path, route.method, "control-secret", "127.0.0.1:8081", "", 404})
			}
			for i, c := range cases {
				r := httptest.NewRequest(c.method, c.path, nil)
				r.Host = c.host
				r.Header.Set("Authorization", "Bearer "+c.token)
				if c.origin != "" {
					r.Header.Set("Origin", c.origin)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != c.status {
					t.Errorf("case=%d got=%d want=%d", i, w.Code, c.status)
				}
				if w.Header().Get("Cache-Control") != "no-store" {
					t.Errorf("case=%d missing no-store", i)
				}
				if w.Header().Get("Location") != "" {
					t.Errorf("case=%d redirect", i)
				}
			}
		})
	}
}
