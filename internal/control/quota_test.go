package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sluice/internal/quota"
)

func TestQuotaRoutesAuthenticateBeforeQuery(t *testing.T) {
	calls := 0
	h := WithQuota(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func(_ context.Context, provider string, refresh bool) (quota.Report, error) {
		calls++
		if provider != "account-2" {
			t.Fatalf("provider %q", provider)
		}
		if (calls == 2) != refresh {
			t.Fatalf("refresh=%v call=%d", refresh, calls)
		}
		return quota.Report{Provider: provider, Vendor: "commandcode", Status: "ready", ConfigRevision: strings.Repeat("a", 64), CheckedAt: time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC), Windows: []quota.Window{}, Balances: []quota.Balance{}}, nil
	})
	for _, tc := range []struct {
		method, path, token, origin, body string
		want                              int
	}{
		{"GET", "/api/v3/providers/account-2/quota", "", "", "", 401},
		{"GET", "/api/v3/providers/account-2/quota", testToken, "https://evil.example", "", 403},
		{"GET", "/api/v3/providers/account-2/quota", testToken, "", "", 200},
		{"POST", "/api/v3/providers/account-2/quota/refresh", testToken, "", "", 200},
		{"POST", "/api/v3/providers/account-2/quota", testToken, "", "", 405},
		{"GET", "/api/v3/providers/account-2/quota/refresh", testToken, "", "", 405},
		{"GET", "/api/v3/providers/account-2/quota?refresh=1", testToken, "", "", 404},
		{"GET", "/api/v3/providers/account-2/quota/", testToken, "", "", 404},
		{"GET", "/api/v3/providers/account-2/../account-2/quota", testToken, "", "", 404},
		{"GET", "/api/v3/providers/%61ccount-2/quota", testToken, "", "", 404},
		{"POST", "/api/v3/providers/account-2/quota/refresh", testToken, "", "{}", 400},
	} {
		t.Run(tc.method+tc.path+tc.token+tc.body, func(t *testing.T) {
			before := calls
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			r.Host = testHost
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("status=%d want=%d body=%s", w.Code, tc.want, w.Body.String())
			}
			if tc.want != 200 && calls != before {
				t.Fatal("invalid request queried provider")
			}
			if tc.want == 200 {
				if w.Header().Get("Cache-Control") != "no-store" {
					t.Fatal("quota must not be browser-cached")
				}
				var got quota.Report
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Provider != "account-2" {
					t.Fatalf("report=%+v err=%v", got, err)
				}
			}
		})
	}
	if calls != 2 {
		t.Fatalf("queries=%d", calls)
	}
}

func TestQuotaQueuedAnswerStaysAWireCompatibleObservation(t *testing.T) {
	h := WithQuota(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func(_ context.Context, provider string, _ bool) (quota.Report, error) {
		return quota.Report{
			Provider:       provider,
			Vendor:         "opencode-go",
			ConfigRevision: strings.Repeat("b", 64),
			Status:         "unavailable",
			ErrorCode:      "queued",
			CheckedAt:      time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC),
			Plan:           nil,
			Windows:        []quota.Window{},
			Balances:       []quota.Balance{},
		}, nil
	})
	r := httptest.NewRequest("GET", "/api/v3/providers/account-2/quota", nil)
	r.Host = testHost
	r.Header.Set("Authorization", "Bearer "+testToken)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var got quota.Report
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != "unavailable" || got.ErrorCode != "queued" || got.Plan != nil ||
		got.Windows == nil || len(got.Windows) != 0 || got.Balances == nil || len(got.Balances) != 0 {
		t.Fatalf("queued report = %+v", got)
	}
}

func TestQuotaResponseExposesExplicitNullableExhaustion(t *testing.T) {
	reset := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		exhaustion *quota.Exhaustion
		want       string
	}{
		{"absent", nil, "null"},
		{"windows", &quota.Exhaustion{Windows: []string{"weekly", "monthly"}, ResetsAt: &reset}, `{"windows":["weekly","monthly"],"resets_at":"2026-11-30T00:00:00Z"}`},
		{"missing reset", &quota.Exhaustion{Windows: []string{"weekly"}}, `{"windows":["weekly"],"resets_at":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := WithQuota(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func(context.Context, string, bool) (quota.Report, error) {
				return quota.Report{Provider: "account-2", Status: "ready", Exhaustion: tc.exhaustion}, nil
			})
			r := httptest.NewRequest("GET", "/api/v3/providers/account-2/quota", nil)
			r.Host = testHost
			r.Header.Set("Authorization", "Bearer "+testToken)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if string(body["exhaustion"]) != tc.want {
				t.Fatalf("exhaustion = %s, want %s", body["exhaustion"], tc.want)
			}
		})
	}
}

// TestQuotaResponseProjectsInformationalWindow keeps the older GUI decoder
// working. apps/gui/src/control/quota-client.ts caps Mistral at one window and
// ignores unknown top-level fields, so the response carries the primary window
// in `windows` and the display-only secondary once in `informational_window`.
func TestQuotaResponseProjectsInformationalWindow(t *testing.T) {
	reset := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	primary := quota.Window{
		ID: "monthly-vibe", Unit: "currency", Used: ptr(10.0), Limit: ptr(100.0), Remaining: ptr(90.0),
		UsedPercent: ptr(10.0), ResetsAt: &reset, Currency: "EUR", PaygEnabled: ptr(false),
	}
	secondary := quota.Window{
		ID: "monthly-studio", Unit: "currency", Used: ptr(5.0), Limit: ptr(50.0), Remaining: ptr(45.0),
		UsedPercent: ptr(10.0), ResetsAt: &reset, Currency: "USD", PaygEnabled: ptr(true), Informational: true,
	}
	report := quota.Report{
		Provider:       "account-2",
		Vendor:         "mistral",
		ConfigRevision: strings.Repeat("a", 64),
		Status:         "ready",
		CheckedAt:      time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC),
		UpdatedAt:      &reset,
		Plan:           &quota.Plan{ID: "Student"},
		Windows:        []quota.Window{primary, secondary},
		Balances:       []quota.Balance{},
		Exhaustion:     &quota.Exhaustion{Windows: []string{"monthly-vibe"}, ResetsAt: &reset},
	}
	for _, tc := range []struct{ name, method, path string }{
		{name: "GET", method: "GET", path: "/api/v3/providers/account-2/quota"},
		{name: "POST refresh", method: "POST", path: "/api/v3/providers/account-2/quota/refresh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := WithQuota(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func(context.Context, string, bool) (quota.Report, error) {
				return report, nil
			})
			r := httptest.NewRequest(tc.method, tc.path, nil)
			r.Host = testHost
			r.Header.Set("Authorization", "Bearer "+testToken)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			// Projection must never mutate the cached report or its window slice.
			if len(report.Windows) != 2 || report.Windows[0].ID != "monthly-vibe" || !report.Windows[1].Informational || report.InformationalWindow != nil {
				t.Fatalf("cached report mutated = %+v", report)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			var windows []quota.Window
			if err := json.Unmarshal(body["windows"], &windows); err != nil {
				t.Fatal(err)
			}
			if len(windows) != 1 || windows[0].ID != "monthly-vibe" || windows[0].Informational {
				t.Fatalf("primary windows = %+v", windows)
			}
			rawInfo, ok := body["informational_window"]
			if !ok {
				t.Fatal("informational_window is missing")
			}
			var info quota.Window
			if err := json.Unmarshal(rawInfo, &info); err != nil {
				t.Fatal(err)
			}
			if info.ID != "monthly-studio" || !info.Informational || info.Currency != "USD" {
				t.Fatalf("informational_window = %+v", info)
			}
			if strings.Contains(string(body["windows"]), "monthly-studio") || strings.Count(string(w.Body.Bytes()), "monthly-studio") != 1 {
				t.Fatalf("secondary was not exposed exactly once: %s", w.Body.String())
			}
			if string(body["exhaustion"]) != `{"windows":["monthly-vibe"],"resets_at":"2026-12-01T00:00:00Z"}` {
				t.Fatalf("exhaustion = %s", body["exhaustion"])
			}
			if string(body["plan"]) != `{"id":"Student","resets_at":null}` {
				t.Fatalf("plan = %s", body["plan"])
			}
		})
	}
}

func TestQuotaResponseOmitsAbsentInformationalWindow(t *testing.T) {
	h := WithQuota(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func(context.Context, string, bool) (quota.Report, error) {
		return quota.Report{
			Provider: "account-2", Status: "ready", ConfigRevision: strings.Repeat("b", 64),
			Windows: []quota.Window{{ID: "monthly-vibe", Unit: "currency"}},
		}, nil
	})
	r := httptest.NewRequest("GET", "/api/v3/providers/account-2/quota", nil)
	r.Host = testHost
	r.Header.Set("Authorization", "Bearer "+testToken)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["informational_window"]; ok {
		t.Fatalf("absent informational window was emitted: %s", w.Body.String())
	}
}

func TestQuotaExhaustionSchemaRequiresAtLeastOneWindow(t *testing.T) {
	// The GUI decoder rejects an exhaustion projection with no window IDs, so
	// the authored contract must not advertise an empty one as valid.
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	schema, ok := schemas["QuotaExhaustion"]
	if !ok {
		t.Fatal("QuotaExhaustion schema is missing")
	}
	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatal("QuotaExhaustion has no properties")
	}
	windows, ok := properties["windows"].(map[string]any)
	if !ok || windows["minItems"] != float64(1) {
		t.Fatalf("QuotaExhaustion.windows minItems = %v, want 1", windows["minItems"])
	}
	if windows["maxItems"] != float64(32) {
		t.Fatalf("QuotaExhaustion.windows maxItems = %v, want 32", windows["maxItems"])
	}
}

func TestQuotaControlErrorsAreContentFree(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
		code string
	}{
		{&ConfigError{Status: 404, Code: "provider_not_found"}, 404, "provider_not_found"},
		{&ConfigError{Status: 409, Code: "config_changed"}, 409, "config_changed"},
		{errors.New("Bearer secret-from-vendor"), 500, "quota_unavailable"},
	} {
		h := WithQuota(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), func(context.Context, string, bool) (quota.Report, error) { return quota.Report{}, tc.err })
		r := httptest.NewRequest("GET", "/api/v3/providers/p/quota", nil)
		r.Host = testHost
		r.Header.Set("Authorization", "Bearer "+testToken)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want || !strings.Contains(w.Body.String(), tc.code) || strings.Contains(w.Body.String(), "secret") {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
}
