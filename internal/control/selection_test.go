package control

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

type testSelectionPinner struct {
	pin   func(context.Context, string, string, string) (SelectionResult, error)
	unpin func(context.Context, string) (SelectionResult, error)
}

func (p testSelectionPinner) Pin(ctx context.Context, endpoint, provider, revision string) (SelectionResult, error) {
	if p.pin == nil {
		return SelectionResult{}, nil
	}
	return p.pin(ctx, endpoint, provider, revision)
}

func (p testSelectionPinner) Unpin(ctx context.Context, endpoint string) (SelectionResult, error) {
	if p.unpin == nil {
		return SelectionResult{Endpoint: endpoint, Current: "a", SelectedAt: "2026-10-07T08:00:00Z", FinishingSessions: map[string]int64{}}, nil
	}
	return p.unpin(ctx, endpoint)
}

func TestHotSelectionBoundary(t *testing.T) {
	const path = "/api/v3/endpoints/deepseek/selection"
	for _, tc := range []struct {
		name, uri, method, token, host, origin, media, body string
		status                                              int
	}{
		{"ok", path, "POST", "control-token", "", "", "application/json", `{"provider":"b"}`, 200},
		{"charset", path, "POST", "control-token", "", "", "application/json; charset=UTF-8", `{"provider":"b"}`, 200},
		{"unauth", path, "POST", "", "", "", "application/json", strings.Repeat("x", 5000), 401},
		{"data token", path, "POST", "data-token", "", "", "application/json", `{"provider":"b"}`, 401},
		{"host", path, "POST", "control-token", "evil.invalid", "", "application/json", `{"provider":"b"}`, 403},
		{"origin", path, "POST", "control-token", "", "https://evil.invalid", "application/json", `{"provider":"b"}`, 403},
		{"get", path, "GET", "control-token", "", "", "application/json", `{"provider":"b"}`, 405},
		{"put", path, "PUT", "control-token", "", "", "application/json", `{"provider":"b"}`, 405},
		{"options", path, "OPTIONS", "control-token", "", "", "application/json", `{"provider":"b"}`, 405},
		{"query", path + "?x", "POST", "control-token", "", "", "application/json", `{"provider":"b"}`, 404},
		{"percent", "/api/v3/endpoints/%64eepseek/selection", "POST", "control-token", "", "", "application/json", `{"provider":"b"}`, 404},
		{"dots", "/api/v3/endpoints/../selection", "POST", "control-token", "", "", "application/json", `{"provider":"b"}`, 404},
		{"double slash", "/api/v3/endpoints//deepseek/selection", "POST", "control-token", "", "", "application/json", `{"provider":"b"}`, 404},
		{"extra", path + "/extra", "POST", "control-token", "", "", "application/json", `{"provider":"b"}`, 404},
		{"media", path, "POST", "control-token", "", "", "text/plain", `{"provider":"b"}`, 415},
		{"non utf8 charset", path, "POST", "control-token", "", "", "application/json; charset=latin1", `{"provider":"b"}`, 415},
		{"large", path, "POST", "control-token", "", "", "application/json", strings.Repeat("x", 4097), 413},
		{"duplicate", path, "POST", "control-token", "", "", "application/json", `{"provider":"a","provider":"b"}`, 400},
		{"escaped duplicate", path, "POST", "control-token", "", "", "application/json", `{"provider":"a","\u0070rovider":"b"}`, 400},
		{"tail", path, "POST", "control-token", "", "", "application/json", `{"provider":"b"} {}`, 400},
		{"unknown", path, "POST", "control-token", "", "", "application/json", `{"provider":"b","secret":"BODY_SENTINEL"}`, 400},
		{"case field", path, "POST", "control-token", "", "", "application/json", `{"Provider":"b"}`, 400},
		{"missing", path, "POST", "control-token", "", "", "application/json", `{}`, 400},
		{"null", path, "POST", "control-token", "", "", "application/json", `{"provider":null}`, 400},
		{"empty", path, "POST", "control-token", "", "", "application/json", `{"provider":""}`, 400},
		{"array", path, "POST", "control-token", "", "", "application/json", `[]`, 400},
		{"utf8", path, "POST", "control-token", "", "", "application/json", "{\"provider\":\"\xff\"}", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			h := NewSelectionHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", testSelectionPinner{pin: func(_ context.Context, ep, p, revision string) (SelectionResult, error) {
				calls.Add(1)
				if ep != "deepseek" || p != "b" || revision != "" {
					t.Fatalf("wrong route: %s %s %s", ep, p, revision)
				}
				return SelectionResult{Endpoint: ep, Previous: "a", Current: p, Changed: true, Generation: 2, SelectedAt: "2026-10-07T08:00:00Z", FinishingSessions: map[string]int64{}}, nil
			}})
			r := httptest.NewRequest(tc.method, tc.uri, strings.NewReader(tc.body))
			r.Host = "127.0.0.1:8788"
			if tc.host != "" {
				r.Host = tc.host
			}
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			r.Header.Set("Content-Type", tc.media)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status %d want %d: %s", w.Code, tc.status, w.Body.String())
			}
			wantCalls := int32(0)
			if tc.status == 200 {
				wantCalls = 1
			}
			if calls.Load() != wantCalls {
				t.Fatal("rejected request invoked switch")
			}
			if tc.status == 405 && w.Header().Get("Allow") != "POST, DELETE" {
				t.Fatal("Allow")
			}
			if w.Header().Get("Access-Control-Allow-Origin") != "" || w.Header().Get("Location") != "" {
				t.Fatal("CORS or redirect")
			}
			if strings.Contains(w.Body.String(), "BODY_SENTINEL") {
				t.Fatal("echoed body")
			}
			if tc.status != 200 {
				var wire map[string]map[string]any
				if json.Unmarshal(w.Body.Bytes(), &wire) != nil || len(wire["error"]) != 2 || wire["error"]["message"] == nil {
					t.Fatal("selection error missing safe message", w.Body.String())
				}
			}
		})
	}
}

func TestSelectionRevisionAndDeleteForwarding(t *testing.T) {
	var pinRevision string
	var unpins int
	pinner := testSelectionPinner{
		pin: func(_ context.Context, endpoint, provider, revision string) (SelectionResult, error) {
			pinRevision = revision
			return SelectionResult{Endpoint: endpoint, Previous: "a", Current: provider, Changed: true, Generation: 2, SelectedAt: "2026-10-07T08:00:00Z", FinishingSessions: map[string]int64{}, Pin: &SelectionPin{Provider: provider, PinnedAt: "2026-10-07T08:00:00Z"}}, nil
		},
		unpin: func(_ context.Context, endpoint string) (SelectionResult, error) {
			unpins++
			return SelectionResult{Endpoint: endpoint, Previous: "b", Current: "a", Changed: true, Generation: 3, SelectedAt: "2026-10-07T08:00:01Z", FinishingSessions: map[string]int64{}}, nil
		},
	}
	h := NewSelectionHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", pinner)

	post := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/v3/endpoints/deepseek/selection", strings.NewReader(body))
		r.Host = "127.0.0.1:8788"
		r.Header.Set("Authorization", "Bearer control-token")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := post(`{"provider":"b","config_revision":"stale"}`); w.Code != 200 || pinRevision != "stale" {
		t.Fatalf("revision forward status=%d revision=%q body=%s", w.Code, pinRevision, w.Body.String())
	}
	if w := post(`{"provider":"b","config_revision":null}`); w.Code != 400 {
		t.Fatalf("null revision status=%d body=%s", w.Code, w.Body.String())
	}
	if w := post(`{"provider":"b","secret":"x"}`); w.Code != 400 {
		t.Fatalf("unknown second field status=%d body=%s", w.Code, w.Body.String())
	}

	deleteRequest := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("DELETE", "/api/v3/endpoints/deepseek/selection", strings.NewReader(body))
		r.Host = "127.0.0.1:8788"
		r.Header.Set("Authorization", "Bearer control-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := deleteRequest(""); w.Code != 200 || unpins != 1 {
		t.Fatalf("unpin status=%d unpins=%d body=%s", w.Code, unpins, w.Body.String())
	}
	if w := deleteRequest(`{}`); w.Code != 400 || unpins != 1 {
		t.Fatalf("unpin body status=%d unpins=%d body=%s", w.Code, unpins, w.Body.String())
	}
	if w := deleteRequest(strings.Repeat("x", 4097)); w.Code != 413 || unpins != 1 {
		t.Fatalf("unpin large body status=%d unpins=%d", w.Code, unpins)
	}
}

func TestHotSelectionOpenAPI(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	for name, typ := range map[string]reflect.Type{"SelectionResult": reflect.TypeOf(SelectionResult{}), "SelectionError": reflect.TypeOf(SelectionError{})} {
		if _, ok := dtoSchemas[name]; !ok {
			t.Fatalf("missing DTO registration %s", name)
		}
		if _, union := schemas[name]["oneOf"]; union {
			checkOneOfFieldCoverage(t, name, typ, schemas[name])
			continue
		}
		checkStructure(t, name, typ, schemas[name], map[reflect.Type]string{reflect.TypeOf(SelectionPin{}): "SelectionPin"})
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Responses map[string]json.RawMessage `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(readOpenAPI(t), &doc); err != nil {
		t.Fatal(err)
	}
	responses := doc.Paths["/api/v3/endpoints/{id}/selection"]["post"].Responses
	for _, status := range []string{"200", "400", "401", "403", "404", "405", "409", "413", "415", "422", "500", "503"} {
		if _, ok := responses[status]; !ok {
			t.Fatalf("missing selection response %s", status)
		}
	}
	if _, ok := doc.Paths["/api/v3/endpoints/{id}/selection"]["delete"]; !ok {
		t.Fatal("missing selection DELETE operation")
	}
	deleteResponses := doc.Paths["/api/v3/endpoints/{id}/selection"]["delete"].Responses
	for _, status := range []string{"200", "400", "401", "403", "404", "405", "413", "500", "503"} {
		if _, ok := deleteResponses[status]; !ok {
			t.Fatalf("missing selection DELETE response %s", status)
		}
	}
}

type unreadSelectionBody struct{ t *testing.T }

func (b unreadSelectionBody) Read([]byte) (int, error) {
	b.t.Fatal("read before auth")
	return 0, io.EOF
}
func (unreadSelectionBody) Close() error { return nil }
func TestHotSelectionAuthBeforeBodyAndGETPreserved(t *testing.T) {
	h := NewSelectionHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil)
	r := httptest.NewRequest("POST", "/api/v3/endpoints/deepseek/selection", nil)
	r.Host = "127.0.0.1:8788"
	r.Body = unreadSelectionBody{t}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
	r = httptest.NewRequest("GET", snapshotPath, nil)
	r.Host = "127.0.0.1:8788"
	r.Header.Set("Authorization", "Bearer control-token")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
}

func TestHotSelectionErrorsAndRealHTTP(t *testing.T) {
	for _, status := range []int{400, 404, 422, 503} {
		h := NewSelectionHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", testSelectionPinner{pin: func(context.Context, string, string, string) (SelectionResult, error) {
			return SelectionResult{}, &SelectionError{Status: status, Code: "safe_code", Message: "safe message"}
		}})
		srv := httptest.NewServer(h)
		r, _ := http.NewRequest("POST", srv.URL+"/api/v3/endpoints/deepseek/selection", strings.NewReader(`{"provider":"b"}`))
		r.Host = "127.0.0.1:8788"
		r.Header.Set("Authorization", "Bearer control-token")
		r.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]map[string]any
		err = json.NewDecoder(resp.Body).Decode(&wire)
		resp.Body.Close()
		srv.Close()
		if err != nil || resp.StatusCode != status || len(wire["error"]) != 2 || wire["error"]["message"] != "safe message" {
			t.Fatal("error wire", wire, err)
		}
		blob, _ := json.Marshal(SelectionError{Status: status, Code: "x", Message: "y"})
		if strings.Contains(string(blob), "Status") || strings.Contains(string(blob), "status") {
			t.Fatal("private status on wire")
		}
	}
}

func TestSelectionErrorCarriesOnlySafeFields(t *testing.T) {
	h := NewSelectionHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", testSelectionPinner{pin: func(context.Context, string, string, string) (SelectionResult, error) {
		return SelectionResult{}, &SelectionError{Status: 503, Code: "store_unavailable", Message: "selection persistence is unavailable"}
	}})
	r := httptest.NewRequest("POST", "/api/v3/endpoints/deepseek/selection", strings.NewReader(`{"provider":"b"}`))
	r.Host = "127.0.0.1:8788"
	r.Header.Set("Authorization", "Bearer control-token")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 503 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status: %d %s", w.Code, w.Body.String())
	}
	var wire map[string]map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &wire); err != nil || len(wire["error"]) != 2 || wire["error"]["code"] != "store_unavailable" || wire["error"]["message"] != "selection persistence is unavailable" {
		t.Fatalf("error wire: %v %s", err, w.Body.String())
	}
}
