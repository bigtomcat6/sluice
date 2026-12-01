package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func providerRecencyRequest(method, uri, token, body string) *http.Request {
	r := httptest.NewRequest(method, uri, strings.NewReader(body))
	r.Host = "127.0.0.1:8788"
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

func TestProviderRecencyHandlerBoundary(t *testing.T) {
	oldest := "2026-10-01T00:00:00Z"
	itemAt := "2026-11-05T00:00:00Z"
	var calls int
	reader := func(context.Context) (ProviderRecency, error) {
		calls++
		return ProviderRecency{OldestRecordAt: &oldest, Items: []ProviderRecencyItem{{Model: "large", Provider: "fake", LastUsedAt: itemAt}}, Truncated: false}, nil
	}
	h := WithProviderRecency(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), reader)

	for _, tc := range []struct {
		name, method, uri, token, body string
		status                         int
		calls                          int
	}{
		{"success", http.MethodGet, ProviderRecencyPath, testToken, "", 200, 1},
		{"unauthorized", http.MethodGet, ProviderRecencyPath, "", "", 401, 0},
		{"post", http.MethodPost, ProviderRecencyPath, testToken, "", 405, 0},
		{"query", http.MethodGet, ProviderRecencyPath + "?x=1", testToken, "", 404, 0},
		{"body", http.MethodGet, ProviderRecencyPath, testToken, `{}`, 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls = 0
			w := httptest.NewRecorder()
			h.ServeHTTP(w, providerRecencyRequest(tc.method, tc.uri, tc.token, tc.body))
			if w.Code != tc.status || calls != tc.calls {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
			}
			if tc.status == 405 && w.Header().Get("Allow") != "GET" {
				t.Fatal("Allow")
			}
			if tc.status == 200 {
				var wire ProviderRecency
				if err := json.Unmarshal(w.Body.Bytes(), &wire); err != nil || wire.OldestRecordAt == nil || *wire.OldestRecordAt != oldest || len(wire.Items) != 1 || wire.Items[0].Provider != "fake" || wire.Truncated {
					t.Fatalf("wire=%+v err=%v body=%s", wire, err, w.Body.String())
				}
			}
		})
	}

	missing := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
	w := httptest.NewRecorder()
	missing.ServeHTTP(w, providerRecencyRequest(http.MethodGet, ProviderRecencyPath, testToken, ""))
	if w.Code != 404 || !strings.Contains(w.Body.String(), "usage_unsupported") {
		t.Fatalf("missing capability status=%d body=%s", w.Code, w.Body.String())
	}

	failing := WithProviderRecency(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func(context.Context) (ProviderRecency, error) {
		return ProviderRecency{}, errors.New("private failure detail")
	})
	w = httptest.NewRecorder()
	failing.ServeHTTP(w, providerRecencyRequest(http.MethodGet, ProviderRecencyPath, testToken, ""))
	if w.Code != 503 || strings.Contains(w.Body.String(), "private failure detail") {
		t.Fatalf("failure status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestProviderRecencyResponseByteBound(t *testing.T) {
	oldest := "2026-10-01T00:00:00Z"
	items := make([]ProviderRecencyItem, MaxProviderRecencyItems)
	for i := range items {
		items[i] = ProviderRecencyItem{
			Model:      "m" + strings.Repeat("x", 63),
			Provider:   "p" + strings.Repeat("y", 63),
			LastUsedAt: time.UnixMilli(int64(i)).UTC().Format(time.RFC3339Nano),
		}
	}
	h := WithProviderRecency(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func(context.Context) (ProviderRecency, error) {
		return ProviderRecency{OldestRecordAt: &oldest, Items: items}, nil
	})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, providerRecencyRequest(http.MethodGet, ProviderRecencyPath, testToken, ""))
	if w.Code != 200 || len(w.Body.Bytes()) > MaxProviderRecencyBytes {
		t.Fatalf("status=%d bytes=%d", w.Code, w.Body.Len())
	}
	var wire ProviderRecency
	if err := json.Unmarshal(w.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	if !wire.Truncated || len(wire.Items) == 0 || len(wire.Items) >= MaxProviderRecencyItems {
		t.Fatalf("bound result items=%d truncated=%v", len(wire.Items), wire.Truncated)
	}
	if wire.Items[0] != items[0] {
		t.Fatal("byte bound did not preserve the most recent rows")
	}
}

func TestProviderRecencyOpenAPI(t *testing.T) {
	doc := readOpenAPI(t)
	var parsed struct {
		Paths map[string]map[string]struct {
			Security  []map[string][]string      `json:"security"`
			Params    []any                      `json:"parameters"`
			Responses map[string]json.RawMessage `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(doc, &parsed); err != nil {
		t.Fatal(err)
	}
	path := parsed.Paths[ProviderRecencyPath]
	get, ok := path["get"]
	if !ok || len(get.Security) != 1 || get.Security[0]["controlToken"] == nil || len(get.Params) != 0 {
		t.Fatalf("provider recency OpenAPI path=%+v", path)
	}
	for _, status := range []string{"200", "400", "401", "403", "404", "405", "503"} {
		if _, ok := get.Responses[status]; !ok {
			t.Fatalf("missing provider recency response %s", status)
		}
	}
}
