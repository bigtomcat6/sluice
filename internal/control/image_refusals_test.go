package control

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRuntimeImageRefusalsAuthBoundsAndShape(t *testing.T) {
	at := "2026-11-24T12:00:00.123Z"
	read := func() []RuntimeImageRefusal {
		return []RuntimeImageRefusal{{Provider: "a", Model: "m1", UpstreamModel: "wire-one", FirstRefusedAt: at}}
	}
	h := WithRuntimeImageRefusals(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), read)
	for _, tc := range []struct {
		name, method, path, token, body string
		status                          int
	}{
		{"success", http.MethodGet, RuntimeImageRefusalsPath, testToken, "", http.StatusOK},
		{"unauthorized", http.MethodGet, RuntimeImageRefusalsPath, "", "", http.StatusUnauthorized},
		{"method", http.MethodPost, RuntimeImageRefusalsPath, testToken, "", http.StatusMethodNotAllowed},
		{"query", http.MethodGet, RuntimeImageRefusalsPath + "?x=1", testToken, "", http.StatusNotFound},
		{"body", http.MethodGet, RuntimeImageRefusalsPath, testToken, `{}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			r.Host = testHost
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			h.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status=%d want %d body=%s", w.Code, tc.status, w.Body.String())
			}
		})
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, RuntimeImageRefusalsPath, nil)
	r.Host = testHost
	r.Header.Set("Authorization", "Bearer "+testToken)
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"provider":"a"`) || !strings.Contains(w.Body.String(), `"model":"m1"`) || !strings.Contains(w.Body.String(), `"first_refused_at":"`+at+`"`) {
		t.Fatalf("body=%s", w.Body.String())
	}
}

func TestRuntimeImageRefusalsUnboundAndUnavailable(t *testing.T) {
	get := func(h http.Handler) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, RuntimeImageRefusalsPath, nil)
		r.Host = testHost
		r.Header.Set("Authorization", "Bearer "+testToken)
		h.ServeHTTP(w, r)
		return w
	}
	if w := get(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)); w.Code != http.StatusNotFound {
		t.Fatalf("unbound status=%d body=%s", w.Code, w.Body.String())
	}
	tooMany := make([]RuntimeImageRefusal, MaxRuntimeImageRefusals+1)
	for i := range tooMany {
		tooMany[i] = RuntimeImageRefusal{Provider: "a", Model: "m1", UpstreamModel: "wire", FirstRefusedAt: "2026-11-24T12:00:00Z"}
	}
	h := WithRuntimeImageRefusals(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func() []RuntimeImageRefusal { return tooMany })
	if w := get(h); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("oversize status=%d body=%s", w.Code, w.Body.String())
	}
	badTime := WithRuntimeImageRefusals(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func() []RuntimeImageRefusal {
		return []RuntimeImageRefusal{{Provider: "a", Model: "m1", UpstreamModel: "wire", FirstRefusedAt: "not-a-time"}}
	})
	if w := get(badTime); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("bad time status=%d body=%s", w.Code, w.Body.String())
	}
}
