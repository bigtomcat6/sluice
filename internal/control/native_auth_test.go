package control

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type countedReadCloser struct {
	reader io.Reader
	reads  int
}

func (c *countedReadCloser) Read(p []byte) (int, error) {
	c.reads++
	return c.reader.Read(p)
}

func (c *countedReadCloser) Close() error { return nil }

type nativeCredentialProbe struct{ calls int }

func (p *nativeCredentialProbe) ServePrivacy(w http.ResponseWriter, r *http.Request) {
	p.calls++
	w.WriteHeader(http.StatusNoContent)
}

func TestControlNativeCredentialRejection(t *testing.T) {
	type route struct {
		name, method, path, body string
	}
	routes := []route{
		{"snapshot", http.MethodGet, "/api/v3/snapshot", ""},
		{"config put", http.MethodPut, "/api/v3/config", configPutFixture},
		{"privacy get", http.MethodGet, "/api/v3/privacy", ""},
		{"privacy put", http.MethodPut, "/api/v3/privacy", `{}`},
		{"privacy post", http.MethodPost, "/api/v3/privacy/preview", `{}`},
	}
	nativeHeaders := []struct {
		name    string
		headers map[string][]string
	}{
		{"x-api-key", map[string][]string{"X-Api-Key": {"synthetic-native"}}},
		{"x-api-key lower", map[string][]string{"x-api-key": {"synthetic-native"}}},
		{"x-goog-api-key", map[string][]string{"X-Goog-Api-Key": {"synthetic-native"}}},
		{"x-goog-api-key lower", map[string][]string{"x-goog-api-key": {"synthetic-native"}}},
		{"both", map[string][]string{"X-Api-Key": {"synthetic-native"}, "X-Goog-Api-Key": {"synthetic-native"}}},
		{"empty value", map[string][]string{"X-Api-Key": {""}}},
		{"empty slice", map[string][]string{"X-Api-Key": {}}},
		{"repeated", map[string][]string{"X-Api-Key": {"one", "two"}}},
		{"duplicate case", map[string][]string{"X-Api-Key": {"synthetic-native"}, "x-api-key": {"synthetic-native"}}},
	}
	for _, rt := range routes {
		for _, nh := range nativeHeaders {
			t.Run(rt.name+"/"+nh.name, func(t *testing.T) {
				puts, mutations := 0, 0
				probe := &nativeCredentialProbe{}
				h := WithPrivacy(NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
					Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
						puts++
						return ConfigResult{Revision: "next"}, nil
					},
				}), probe)
				h = WithMutationAdmission(h, func() (func(), error) {
					mutations++
					return func() {}, nil
				})
				body := &countedReadCloser{reader: strings.NewReader(rt.body)}
				r := httptest.NewRequest(rt.method, rt.path, nil)
				r.Body = body
				r.Host = testHost
				r.Header.Set("Content-Type", "application/json")
				r.Header["Authorization"] = []string{"Bearer " + testToken}
				for key, values := range nh.headers {
					r.Header[key] = append([]string(nil), values...)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != http.StatusUnauthorized {
					t.Fatalf("status=%d want=401 body=%s", w.Code, w.Body.String())
				}
				if strings.Contains(w.Body.String(), "synthetic-native") {
					t.Fatal("authentication error echoed a native credential value")
				}
				if body.reads != 0 {
					t.Fatalf("body reads=%d want=0", body.reads)
				}
				if puts != 0 || probe.calls != 0 || mutations != 0 {
					t.Fatalf("mutation reached: puts=%d privacy=%d admission=%d", puts, probe.calls, mutations)
				}
			})
		}
	}

	t.Run("correct bearer snapshot", func(t *testing.T) {
		h := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
		r := httptest.NewRequest(http.MethodGet, "/api/v3/snapshot", nil)
		r.Host = testHost
		r.Header["Authorization"] = []string{"Bearer " + testToken}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	})
	t.Run("correct bearer lowercase", func(t *testing.T) {
		h := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
		r := httptest.NewRequest(http.MethodGet, "/api/v3/snapshot", nil)
		r.Host = testHost
		r.Header["authorization"] = []string{"Bearer " + testToken}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	})
	t.Run("duplicate bearer case", func(t *testing.T) {
		h := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
		r := httptest.NewRequest(http.MethodGet, "/api/v3/snapshot", nil)
		r.Host = testHost
		r.Header["Authorization"] = []string{"Bearer " + testToken}
		r.Header["authorization"] = []string{"Bearer " + testToken}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	})
	t.Run("correct bearer privacy", func(t *testing.T) {
		probe := &nativeCredentialProbe{}
		mutations := 0
		h := WithPrivacy(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), probe)
		h = WithMutationAdmission(h, func() (func(), error) {
			mutations++
			return func() {}, nil
		})
		for _, rt := range []route{
			{"privacy get", http.MethodGet, "/api/v3/privacy", ""},
			{"privacy put", http.MethodPut, "/api/v3/privacy", `{}`},
			{"privacy post", http.MethodPost, "/api/v3/privacy/preview", `{}`},
		} {
			r := httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
			r.Host = testHost
			r.Header["Authorization"] = []string{"Bearer " + testToken}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusNoContent {
				t.Fatalf("%s status=%d body=%s", rt.name, w.Code, w.Body.String())
			}
		}
		if probe.calls != 3 || mutations != 2 {
			t.Fatalf("privacy calls=%d mutations=%d", probe.calls, mutations)
		}
	})
	t.Run("correct bearer config put", func(t *testing.T) {
		puts := 0
		h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
			Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
				puts++
				return ConfigResult{Revision: "next"}, nil
			},
		})
		r := httptest.NewRequest(http.MethodPut, "/api/v3/config", strings.NewReader(configPutFixture))
		r.Host = testHost
		r.Header.Set("Content-Type", "application/json")
		r.Header["Authorization"] = []string{"Bearer " + testToken}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code == http.StatusUnauthorized {
			t.Fatalf("correct control bearer rejected: %s", w.Body.String())
		}
		if puts != 1 {
			t.Logf("configuration PUT did not reach the app boundary (status=%d, puts=%d)", w.Code, puts)
		}
	})
}
