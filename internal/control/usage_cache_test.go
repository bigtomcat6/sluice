package control

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/store"
)

func TestUsageCacheFixedRouteAndErrors(t *testing.T) {
	var got UsageCacheQuery
	h := WithUsage(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), UsageAPI{
		Cache: func(_ context.Context, q UsageCacheQuery) (UsageCacheStatus, error) {
			got = q
			return UsageCacheStatus{ServerEpoch: "e", CacheKey: strings.Repeat("a", 64), StatsVersion: 1, CurrentTimezone: q.Timezone, State: UsageCacheStateMissing, Days: []UsageCacheDay{}, Storage: UsageCacheStorage{BudgetBytes: 1 << 30, State: "within_budget"}}, nil
		},
	})
	body := `{"filters":{"endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"}},"timezone":"UTC","action":"read"}`
	r := httptest.NewRecorder()
	h.ServeHTTP(r, usageHTTPRequest(t, UsageCachePath, http.MethodPost, body))
	if r.Code != 200 || got.Timezone != "UTC" || got.Action != "read" {
		t.Fatalf("cache status=%d body=%s query=%+v", r.Code, r.Body.String(), got)
	}
	for _, tc := range []struct {
		name, path, body string
		status           int
	}{
		{"unknown", UsageCachePath, strings.TrimSuffix(body, "}") + `,"unknown":1}`, 400},
		{"missing_timezone", UsageCachePath, strings.Replace(body, `"timezone":"UTC",`, "", 1), 400},
		{"query", UsageCachePath + "?x=1", body, 404},
		{"get", UsageCachePath, body, 405},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := http.MethodPost
			if tc.name == "get" {
				method = http.MethodGet
			}
			r := httptest.NewRecorder()
			h.ServeHTTP(r, usageHTTPRequest(t, tc.path, method, tc.body))
			if r.Code != tc.status {
				t.Fatalf("status=%d want=%d body=%s", r.Code, tc.status, r.Body.String())
			}
		})
	}
}

func TestUsageCacheGenerationExpiredIs409(t *testing.T) {
	h := WithUsage(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), UsageAPI{
		Cache: func(context.Context, UsageCacheQuery) (UsageCacheStatus, error) {
			return UsageCacheStatus{}, &ConfigError{Status: 409, Code: "usage_generation_expired", Message: "expired"}
		},
	})
	r := httptest.NewRecorder()
	h.ServeHTTP(r, usageHTTPRequest(t, UsageCachePath, http.MethodPost, `{"filters":{"endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"}},"timezone":"UTC","action":"retry","generation":"g"}`))
	if r.Code != 409 || !bodyHasCode(r.Body.Bytes(), "usage_generation_expired") {
		t.Fatalf("status=%d body=%s", r.Code, r.Body.String())
	}
}

func TestUsageCacheStorageBudgetConstants(t *testing.T) {
	if store.UsageStorageBudgetBytes != 1<<30 {
		t.Fatal("storage budget constant drifted")
	}
}
