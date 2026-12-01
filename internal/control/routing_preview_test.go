package control

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

func routingPreviewDraft() RoutingDraft {
	schedules := []routepolicy.Schedule{{
		ID:       "peak",
		Name:     "Peak",
		Timezone: "Asia/Shanghai",
		When:     targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "12:00"}},
	}}
	groups := []routepolicy.Group{{
		ID: "auto", Name: "Auto", Kind: routepolicy.KindRules,
		Rules: []routepolicy.Rule{{ID: "r1", If: "peak", Then: routepolicy.Card{Provider: "a"}}},
		Else:  &routepolicy.Card{Provider: "b"},
	}}
	links := []credentials.RouterLink{{ID: "build", Models: []string{"m"}, Model: "m", Attempts: 2, Route: []routepolicy.Card{{Group: "auto"}, {Provider: "b"}}}}
	return RoutingDraft{Schedules: &schedules, Groups: &groups, Links: links}
}

func routingPreviewBody(t *testing.T, subject PreviewSubject) string {
	t.Helper()
	raw, err := json.Marshal(RoutingPreviewRequest{At: "2026-10-26T10:00:00+08:00", Draft: routingPreviewDraft(), Subject: subject})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestRoutingPreviewHandlerStrictBoundariesAndAuth(t *testing.T) {
	route := "build"
	var calls atomic.Int32
	h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
		PreviewRouting: func(_ context.Context, in RoutingPreviewRequest) (RoutingPreviewResult, error) {
			calls.Add(1)
			if in.At != "2026-10-26T10:00:00+08:00" || in.Subject.Route == nil || *in.Subject.Route != "build" || in.Draft.Schedules == nil || in.Draft.Groups == nil || len(in.Draft.Links) != 1 {
				t.Fatalf("preview request was not strictly decoded: %#v", in)
			}
			next := "2026-10-26T12:00:00+08:00"
			return RoutingPreviewResult{Route: &RoutePreview{
				Order:        []routepolicy.PlanItem{{Provider: "a", Source: []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: 0}}}},
				Cut:          2,
				Incompatible: []string{},
				Reasons:      []PreviewReason{},
				NextChange:   &NextChangeWire{State: "known", At: &next},
				NextOrder:    []routepolicy.PlanItem{{Provider: "b", Source: []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: 0}}}},
				CoolingNow:   []CoolingWire{},
			}}, nil
		},
	})
	request := func(method, body, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, testBaseURL+"/api/v3/routing/preview", strings.NewReader(body))
		r.Host = testHost
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	valid := routingPreviewBody(t, PreviewSubject{Route: &route})
	for _, tc := range []struct {
		name, body, token string
		status            int
		calls             int32
	}{
		{"ok", valid, testToken, 200, 1},
		{"duplicate", strings.Replace(valid, `"at":"2026-10-26T10:00:00+08:00"`, `"at":"2026-10-26T10:00:00+08:00","at":"2026-10-26T10:00:00+08:00"`, 1), testToken, 400, 0},
		{"unknown", strings.Replace(valid, `"draft":`, `"url":"http://bad","draft":`, 1), testToken, 400, 0},
		{"null draft", `{"at":"2026-10-26T10:00:00+08:00","draft":null,"subject":{"route":"build"}}`, testToken, 400, 0},
		{"missing at", `{"draft":{},"subject":{"route":"build"}}`, testToken, 400, 0},
		{"local at", strings.Replace(valid, `"at":"2026-10-26T10:00:00+08:00"`, `"at":"2026-10-26T10:00:00"`, 1), testToken, 400, 0},
		{"single digit hour", strings.Replace(valid, `"at":"2026-10-26T10:00:00+08:00"`, `"at":"2026-10-26T1:00:00Z"`, 1), testToken, 400, 0},
		{"bad offset", strings.Replace(valid, `+08:00"`, `+24:00"`, 1), testToken, 400, 0},
		{"two subjects", strings.Replace(valid, `"subject":{"route":"build"}`, `"subject":{"route":"build","group":"auto"}`, 1), testToken, 400, 0},
		{"pin with group", strings.Replace(valid, `"subject":{"route":"build"}`, `"subject":{"group":"auto","pin":"a"}`, 1), testToken, 400, 0},
		{"empty subject", strings.Replace(valid, `"subject":{"route":"build"}`, `"subject":{}`, 1), testToken, 400, 0},
		{"null subject", strings.Replace(valid, `"subject":{"route":"build"}`, `"subject":null`, 1), testToken, 400, 0},
		{"bad route id", strings.Replace(valid, `"route":"build"`, `"route":"Build"`, 1), testToken, 400, 0},
		{"bad pin id", strings.Replace(valid, `"subject":{"route":"build"}`, `"subject":{"route":"build","pin":"A"}`, 1), testToken, 400, 0},
		{"unknown draft field", strings.Replace(valid, `"links":`, `"target_groups":[],"links":`, 1), testToken, 400, 0},
		{"legacy draft link", strings.Replace(valid, `"links":[`, `"links":[{"failover":{},"id":"x"},`, 1), testToken, 400, 0},
		{"mixed condition", strings.Replace(valid, `"time":{"start":"09:00","end":"12:00"}`, `"all":[],"weekday":[1]`, 1), testToken, 400, 0},
		{"card union", strings.Replace(valid, `{"group":"auto"}`, `{"group":"auto","provider":"a"}`, 1), testToken, 400, 0},
		{"unknown nested card field", strings.Replace(valid, `"then":{"provider":"a"}`, `"then":{"provider":"a","PRIVATE_FIELD_SENTINEL":true}`, 1), testToken, 400, 0},
		{"null schedule", strings.Replace(valid, `"schedules":[{`, `"schedules":[null,{`, 1), testToken, 400, 0},
		{"zero attempts", strings.Replace(valid, `"attempts":2`, `"attempts":0`, 1), testToken, 422, 0},
		{"negative attempts", strings.Replace(valid, `"attempts":2`, `"attempts":-2`, 1), testToken, 422, 0},
		{"unlimited attempts", strings.Replace(valid, `"attempts":2`, `"attempts":-1`, 1), testToken, 200, 1},
		{"empty model", strings.Replace(valid, `"links":[`, `"links":[{"id":"x","model":""},`, 1), testToken, 422, 0},
		{"invalid model", strings.Replace(valid, `"links":[`, `"links":[{"id":"x","model":"Bad Model"},`, 1), testToken, 422, 0},
		{"null model", strings.Replace(valid, `"links":[`, `"links":[{"id":"x","model":null},`, 1), testToken, 400, 0},
		{"oversize", strings.Replace(valid, `"links":`, `"links":[],"x":"`+strings.Repeat("x", MaxConfigRequestBytes)+`","links":`, 1), testToken, 413, 0},
		{"token", valid, "", 401, 0},
		{"bad token", valid, "bad", 401, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls.Load()
			w := request("POST", tc.body, tc.token)
			if strings.Contains(w.Body.String(), "PRIVATE_FIELD_SENTINEL") {
				t.Fatal("unknown JSON field names must not enter public diagnostics")
			}
			if w.Code != tc.status {
				t.Fatalf("status %d want %d: %s", w.Code, tc.status, w.Body.String())
			}
			if calls.Load()-before != tc.calls {
				t.Fatalf("preview callback calls = %d want %d", calls.Load()-before, tc.calls)
			}
			if tc.status == 200 {
				if w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), `"next_change":{"state":"known"`) || !strings.Contains(w.Body.String(), `"cooling_now":[]`) {
					t.Fatalf("preview wire: %s", w.Body.String())
				}
			}
		})
	}
	for _, tc := range []struct {
		name, host, token, origin string
		status                    int
	}{
		{"host", "evil.invalid", testToken, "", 403},
		{"origin", testHost, testToken, "https://evil.invalid", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls.Load()
			r := httptest.NewRequest("POST", testBaseURL+"/api/v3/routing/preview", strings.NewReader(valid))
			r.Host = tc.host
			r.Header.Set("Authorization", "Bearer "+tc.token)
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status || calls.Load() != before {
				t.Fatalf("auth: %d %s", w.Code, w.Body.String())
			}
		})
	}
	beforeMethod := calls.Load()
	w := request("GET", "", testToken)
	if w.Code != 405 || w.Header().Get("Allow") != "POST" || calls.Load() != beforeMethod {
		t.Fatalf("method: %d allow=%q", w.Code, w.Header().Get("Allow"))
	}
	w = request("POST", valid, testToken)
	if w.Code != 200 {
		t.Fatal("valid request did not run")
	}
	r := httptest.NewRequest("POST", testBaseURL+"/api/v3/routing/preview", strings.NewReader(valid))
	r.Host = testHost
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Content-Type", "text/plain")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 415 || calls.Load() != beforeMethod+1 {
		t.Fatal("media boundary invoked preview")
	}
	// The removed target-group endpoint must not resolve to the routing preview.
	r = httptest.NewRequest("POST", testBaseURL+"/api/v3/target-groups/preview", strings.NewReader(valid))
	r.Host = testHost
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 404 {
		t.Fatalf("removed preview route status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestRoutingPreviewBounds(t *testing.T) {
	h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{PreviewRouting: func(context.Context, RoutingPreviewRequest) (RoutingPreviewResult, error) {
		t.Fatal("oversize request reached evaluator")
		return RoutingPreviewResult{}, nil
	}})
	r := httptest.NewRequest("POST", testBaseURL+"/api/v3/routing/preview", strings.NewReader(strings.Repeat(" ", 257<<10)))
	r.Host = testHost
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 413 {
		t.Fatalf("257 KiB request status=%d", w.Code)
	}
}

func TestRoutingPreviewStructuralErrorsUse422(t *testing.T) {
	route := "build"
	h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
		PreviewRouting: func(context.Context, RoutingPreviewRequest) (RoutingPreviewResult, error) {
			return RoutingPreviewResult{}, &ConfigError{Status: 422, Code: "config_invalid", Message: "routing preview is invalid", Path: "groups[0]", Reason: "cycle"}
		},
	})
	r := httptest.NewRequest("POST", testBaseURL+"/api/v3/routing/preview", strings.NewReader(routingPreviewBody(t, PreviewSubject{Route: &route})))
	r.Host = testHost
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 422 || !strings.Contains(w.Body.String(), `"reason":"cycle"`) || !strings.Contains(w.Body.String(), `"path":"groups[0]"`) {
		t.Fatalf("structural preview error: %d %s", w.Code, w.Body.String())
	}
}

func TestRoutingPreviewResponseBound(t *testing.T) {
	route := "build"
	h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, testToken, testHost, nil, ConfigurationAPI{
		PreviewRouting: func(context.Context, RoutingPreviewRequest) (RoutingPreviewResult, error) {
			items := make([]routepolicy.PlanItem, 0, 2048)
			for i := 0; i < 2048; i++ {
				items = append(items, routepolicy.PlanItem{Provider: "p" + strconv.Itoa(i), Source: []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: i}}})
			}
			result := RoutingPreviewResult{Route: &RoutePreview{Order: items, Cut: 2, Incompatible: []string{}, Reasons: []PreviewReason{}, NextOrder: []routepolicy.PlanItem{}, CoolingNow: []CoolingWire{}}}
			raw, err := json.Marshal(result)
			if err != nil || len(raw) <= 64<<10 {
				t.Fatal("response-bound fixture must exceed 64 KiB")
			}
			return result, nil
		},
	})
	r := httptest.NewRequest("POST", testBaseURL+"/api/v3/routing/preview", strings.NewReader(routingPreviewBody(t, PreviewSubject{Route: &route})))
	r.Host = testHost
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 500 || strings.Contains(w.Body.String(), "p0") {
		t.Fatalf("oversized response status=%d bytes=%d", w.Code, w.Body.Len())
	}
}
