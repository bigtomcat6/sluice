package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const configPutFixture = `{"router_version":6,"base_revision":"rev","models":[{"id":"m","context_limit":100,"output_limit":10}],"providers":[{"id":"p","protocol":"openai-chat","preset":null,"base_url":"http://127.0.0.1:1234","auth":{"type":"keep"},"models":[{"model":"m"}]}],"links":[{"id":"build","models":["m"],"model":"m","route":[{"provider":"p"}],"attempts":2}]}`

func TestC2ConfigStrictBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"ok", configPutFixture, 200},
		{"empty", `{"router_version":6,"base_revision":"rev","models":[],"providers":[],"links":[]}`, 200},
		{"duplicate", strings.Replace(configPutFixture, `"id":"p"`, `"id":"p","\u0069d":"p"`, 1), 400},
		{"unknown", strings.Replace(configPutFixture, `"id":"p"`, `"id":"p","PRIVATE_UNKNOWN":"PRIVATE_KEY"`, 1), 400},
		{"retired", strings.Replace(configPutFixture, `"base_revision"`, `"retired":{},"base_revision"`, 1), 400},
		{"case", strings.Replace(configPutFixture, `"models"`, `"Models"`, 1), 400},
		{"null", strings.Replace(configPutFixture, `"links":[`, `"links":null,"PRIVATE_UNKNOWN":[`, 1), 400},
		{"null_optional", strings.Replace(configPutFixture, `"id":"p"`, `"id":"p","cache_ttl_seconds":null`, 1), 400},
		{"keep_empty_key", strings.Replace(configPutFixture, `"type":"keep"`, `"type":"keep","key":""`, 1), 400},
		{"api_extra", strings.Replace(configPutFixture, `"type":"keep"`, `"type":"api","key":"PRIVATE_KEY","env":""`, 1), 400},
		{"api_missing", strings.Replace(configPutFixture, `"type":"keep"`, `"type":"api"`, 1), 400},
		{"fraction", strings.Replace(configPutFixture, `100`, `1.5`, 1), 400},
		{"number_string", strings.Replace(configPutFixture, `100`, `"100"`, 1), 400},
		{"utf8", strings.Replace(configPutFixture, `"rev"`, "\"\xff\"", 1), 400},
		{"surrogate", strings.Replace(configPutFixture, `"rev"`, `"\ud800"`, 1), 400},
		{"body_surrogate", strings.Replace(configPutFixture, `"id":"build"`, `"id":"build","body":{"reasoning_effort":"\ud800"}`, 1), 400},
		{"tail", configPutFixture + ` {}`, 400},
		{"large", strings.Repeat(" ", 256*1024+1), 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
				calls++
				if len(in.Providers) > 0 && !strings.Contains(tc.body, `"body"`) && (in.Providers[0].OpenRouterQuantizations != nil || in.Links[0].Body != nil) {
					t.Fatal("omission lost")
				}
				return ConfigResult{Revision: "next", Warnings: []string{}}, nil
			}})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", tc.body)
			if w.Code != tc.status {
				t.Fatalf("status=%d want=%d body=%s", w.Code, tc.status, w.Body.String())
			}
			if calls != map[bool]int{true: 1, false: 0}[tc.status == 200] {
				t.Fatal("invalid request reached mutation")
			}
			if strings.Contains(w.Body.String(), "PRIVATE_") {
				t.Fatal("input leaked")
			}
			if tc.status == 400 {
				var e struct{ Error struct{ Path, Reason string } }
				if json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Error.Path == "" || e.Error.Reason == "" {
					t.Fatal("missing safe field error", w.Body.String())
				}
			}
		})
	}
}

func c2ControlRequest(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:8788"
	r.Header.Set("Authorization", "Bearer control-token")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestC2ConfigurationSecurityAndModel(t *testing.T) {
	for _, path := range []string{"/api/v3/config", "/api/v3/endpoints/build/model"} {
		method, body := "PUT", configPutFixture
		if strings.HasSuffix(path, "model") {
			method, body = "POST", `{"model":"m"}`
		}
		for _, attack := range []string{"token", "host", "origin", "query", "percent", "double", "method"} {
			t.Run(path+attack, func(t *testing.T) {
				calls := 0
				h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{
					Put:         func(context.Context, ConfigUpdate) (ConfigResult, error) { calls++; return ConfigResult{}, nil },
					SwitchModel: func(context.Context, string, string) (ModelResult, error) { calls++; return ModelResult{}, nil },
				})
				uri := path
				want := 403
				switch attack {
				case "query":
					uri += "?x"
					want = 404
				case "percent":
					uri = strings.Replace(path, "api", "%61pi", 1)
					want = 404
				case "double":
					uri = strings.Replace(path, "/api/", "//api/", 1)
					want = 404
				case "method":
					method = "DELETE"
					want = 405
				case "token":
					want = 401
				}
				r := httptest.NewRequest(method, uri, strings.NewReader(body))
				r.Host = "127.0.0.1:8788"
				r.Header.Set("Authorization", "Bearer control-token")
				r.Header.Set("Content-Type", "application/json")
				switch attack {
				case "token":
					r.Header.Del("Authorization")
				case "host":
					r.Host = "evil.invalid"
				case "origin":
					r.Header.Set("Origin", "https://evil.invalid")
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != want || calls != 0 || w.Header().Get("Location") != "" || w.Header().Get("Access-Control-Allow-Origin") != "" {
					t.Fatalf("security: %d %d", w.Code, calls)
				}
			})
		}
	}
	calls := 0
	h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{SwitchModel: func(_ context.Context, ep, m string) (ModelResult, error) {
		calls++
		rev := "rev"
		return ModelResult{Endpoint: ep, PreviousModel: "old", Model: m, Changed: true, Revision: &rev}, nil
	}})
	w := c2ControlRequest(h, "POST", "/api/v3/endpoints/build/model", `{"model":"m"}`)
	if w.Code != 200 || calls != 1 {
		t.Fatal("model not invoked once", w.Code)
	}
	var result map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &result)
	if len(result) != 7 || result["provider"] != nil || result["generation"] != nil || result["previous_model"] != "old" {
		t.Fatal("model shape", result)
	}
	for _, body := range []string{`{"model":null}`, `{"model":"m","model":"m"}`, `{"model":"m","PRIVATE_UNKNOWN":"PRIVATE_KEY"}`, `{"Model":"m"}`, `{"model":"\ud800"}`} {
		if c2ControlRequest(h, "POST", "/api/v3/endpoints/build/model", body).Code != 400 {
			t.Fatal("invalid model accepted")
		}
	}
}
