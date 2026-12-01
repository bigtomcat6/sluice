package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/store"
)

const usageLegalSummaryBody = `{"time":{"kind":"today","timezone":"UTC"},"endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"},"bucket":"hour","sort":"tokens"}`

func usageTestQuery() store.UsageQuery {
	return store.UsageQuery{
		Time:     store.UsageTimeSelection{Kind: "today", Timezone: "UTC"},
		Endpoint: store.UsageSelector{Mode: "all"},
		Provider: store.UsageSelector{Mode: "all"},
		Model:    store.UsageSelector{Mode: "all"},
		Bucket:   "hour",
		Sort:     "tokens",
	}
}

func usageTestSummary() UsageSummary {
	return UsageSummary{
		ServerEpoch:   "epoch-a",
		QueryIdentity: strings.Repeat("a", 64),
		ResolvedFrom:  "2026-10-30T00:00:00Z",
		ResolvedTo:    "2026-10-30T12:00:00Z",
		Timezone:      "UTC",
		ReadStarted:   "2026-10-30T12:00:00Z",
		ReadFinished:  "2026-10-30T12:00:00.001Z",
		ResolvedQuery: usageTestQuery(),
		Coverage:      UsageCoverage{DetailRetentionHours: 72, TerminalCap: nil, HistoryRetentionDays: 1000, Live: true, Completeness: "unknown", Evidence: "utc_72h_detail_plus_1000d_facts"},
		Series:        []store.UsageSeries{},
		Providers:     store.UsageRanking{Items: []store.UsageRank{}, Availability: store.UsageAvailability("empty")},
		Models:        store.UsageRanking{Items: []store.UsageRank{}, Availability: store.UsageAvailability("empty")},
		Endpoints:     store.UsageRanking{Items: []store.UsageRank{}, Availability: store.UsageAvailability("empty")},
	}
}

func usageTestPage() UsageRequestPage {
	return UsageRequestPage{
		ServerEpoch:   "epoch-a",
		QueryIdentity: strings.Repeat("a", 64),
		ResolvedFrom:  "2026-10-30T00:00:00Z",
		ResolvedTo:    "2026-10-30T12:00:00Z",
		Timezone:      "UTC",
		ReadStarted:   "2026-10-30T12:00:00Z",
		ReadFinished:  "2026-10-30T12:00:00.001Z",
		ResolvedQuery: usageTestQuery(),
		Coverage:      UsageCoverage{DetailRetentionHours: 72, TerminalCap: nil, HistoryRetentionDays: 1000, Live: true, Completeness: "unknown", Evidence: "utc_72h_detail_plus_1000d_facts"},
		Items:         []UsageRequestRow{},
	}
}

func usageHTTPRequest(t *testing.T, path, method, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, testBaseURL+path, strings.NewReader(body))
	req.RequestURI = path
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestUsageHTTPGuards(t *testing.T) {
	summaryCalls, pageCalls := 0, 0
	var response UsageSummary
	var page UsageRequestPage
	h := WithUsage(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), UsageAPI{
		Summary: func(_ context.Context, q store.UsageQuery) (UsageSummary, error) {
			summaryCalls++
			return response, nil
		},
		Query: func(_ context.Context, q UsagePageQuery) (UsageRequestPage, error) {
			pageCalls++
			return page, nil
		},
	})
	response = usageTestSummary()
	page = usageTestPage()

	validPage := `{"query":` + usageLegalSummaryBody + `}`
	cases := []struct {
		name     string
		path     string
		method   string
		body     string
		media    string
		mutate   func(*http.Request)
		want     int
		wantCode string
	}{
		{name: "summary", path: UsageSummaryPath, method: http.MethodPost, body: usageLegalSummaryBody, media: "application/json", want: 200},
		{name: "page", path: UsageQueryPath, method: http.MethodPost, body: validPage, media: "application/json", want: 200},
		{name: "summary query string", path: UsageSummaryPath + "?x=1", method: http.MethodPost, body: usageLegalSummaryBody, media: "application/json", want: 404},
		{name: "summary trailing slash", path: UsageSummaryPath + "/", method: http.MethodPost, body: usageLegalSummaryBody, media: "application/json", want: 404},
		{name: "encoded path", path: "/api/v3/%75sage/summary", method: http.MethodPost, body: usageLegalSummaryBody, media: "application/json", want: 404},
		{name: "double slash", path: "/api/v3//usage/summary", method: http.MethodPost, body: usageLegalSummaryBody, media: "application/json", want: 404},
		{name: "get", path: UsageSummaryPath, method: http.MethodGet, body: "", media: "application/json", want: 405},
		{name: "wrong content type", path: UsageSummaryPath, method: http.MethodPost, body: usageLegalSummaryBody, media: "text/plain", want: 415},
		{name: "duplicate charset", path: UsageSummaryPath, method: http.MethodPost, body: usageLegalSummaryBody, media: "application/json", mutate: func(r *http.Request) { r.Header.Add("Content-Type", "application/json") }, want: 415},
		{name: "empty body", path: UsageSummaryPath, method: http.MethodPost, body: "", media: "application/json", want: 400},
		{name: "over size", path: UsageSummaryPath, method: http.MethodPost, body: usageLegalSummaryBody + strings.Repeat(" ", 8<<10), media: "application/json", want: 413},
		{name: "duplicate root key", path: UsageSummaryPath, method: http.MethodPost, body: strings.TrimSuffix(usageLegalSummaryBody, "}") + `,"bucket":"hour"}`, media: "application/json", want: 400},
		{name: "duplicate nested key", path: UsageSummaryPath, method: http.MethodPost, body: strings.Replace(usageLegalSummaryBody, `"timezone":"UTC"`, `"timezone":"UTC","timezone":"UTC"`, 1), media: "application/json", want: 400},
		{name: "unknown root key", path: UsageSummaryPath, method: http.MethodPost, body: strings.TrimSuffix(usageLegalSummaryBody, "}") + `,"extra":true}`, media: "application/json", want: 400},
		{name: "unknown nested key", path: UsageSummaryPath, method: http.MethodPost, body: strings.Replace(usageLegalSummaryBody, `{"mode":"all"}`, `{"mode":"all","extra":true}`, 1), media: "application/json", want: 400},
		{name: "null field", path: UsageSummaryPath, method: http.MethodPost, body: strings.Replace(usageLegalSummaryBody, `"bucket":"hour"`, `"bucket":null`, 1), media: "application/json", want: 400},
		{name: "case alias", path: UsageSummaryPath, method: http.MethodPost, body: strings.Replace(usageLegalSummaryBody, `"bucket":"hour"`, `"Bucket":"hour"`, 1), media: "application/json", want: 400},
		{name: "wrong field type", path: UsageSummaryPath, method: http.MethodPost, body: strings.Replace(usageLegalSummaryBody, `"sort":"tokens"`, `"sort":1`, 1), media: "application/json", want: 400},
		{name: "trailing value", path: UsageSummaryPath, method: http.MethodPost, body: usageLegalSummaryBody + `{}`, media: "application/json", want: 400},
		{name: "invalid source utf8", path: UsageSummaryPath, method: http.MethodPost, body: strings.Replace(usageLegalSummaryBody, "UTC", "UT\xff", 1), media: "application/json", want: 400},
		{name: "unauthorized", path: UsageSummaryPath, method: http.MethodPost, body: usageLegalSummaryBody, media: "application/json", mutate: func(r *http.Request) { r.Header.Set("Authorization", "Bearer wrong") }, want: 401, wantCode: "unauthorized"},
		{name: "foreign host", path: UsageSummaryPath, method: http.MethodPost, body: usageLegalSummaryBody, media: "application/json", mutate: func(r *http.Request) { r.Host = "evil.invalid" }, want: 403, wantCode: "forbidden"},
		{name: "foreign origin", path: UsageSummaryPath, method: http.MethodPost, body: usageLegalSummaryBody, media: "application/json", mutate: func(r *http.Request) { r.Header.Set("Origin", "https://evil.invalid") }, want: 403, wantCode: "forbidden"},
		{name: "page duplicate nested key", path: UsageQueryPath, method: http.MethodPost, body: strings.Replace(validPage, `"timezone":"UTC"`, `"timezone":"UTC","timezone":"UTC"`, 1), media: "application/json", want: 400},
		{name: "page unknown key", path: UsageQueryPath, method: http.MethodPost, body: strings.TrimSuffix(validPage, "}") + `,"extra":true}`, media: "application/json", want: 400},
		{name: "page null query", path: UsageQueryPath, method: http.MethodPost, body: `{"query":null}`, media: "application/json", want: 400},
		{name: "page limit low", path: UsageQueryPath, method: http.MethodPost, body: strings.TrimSuffix(validPage, "}") + `,"limit":0}`, media: "application/json", want: 400},
		{name: "page limit high", path: UsageQueryPath, method: http.MethodPost, body: strings.TrimSuffix(validPage, "}") + `,"limit":101}`, media: "application/json", want: 400},
		{name: "page cursor too long", path: UsageQueryPath, method: http.MethodPost, body: strings.TrimSuffix(validPage, "}") + `,"cursor":"` + strings.Repeat("a", 2049) + `"}`, media: "application/json", want: 400},
		{name: "page empty body", path: UsageQueryPath, method: http.MethodPost, body: "", media: "application/json", want: 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := usageHTTPRequest(t, tc.path, tc.method, tc.body)
			req.Header.Set("Content-Type", tc.media)
			if tc.mutate != nil {
				tc.mutate(req)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d body=%s", rec.Code, tc.want, rec.Body.String())
			}
			if tc.wantCode != "" && !bodyHasCode(rec.Body.Bytes(), tc.wantCode) {
				t.Fatalf("body = %s, want code %q", rec.Body.String(), tc.wantCode)
			}
		})
	}
	if summaryCalls != 1 || pageCalls != 1 {
		t.Fatalf("summary calls = %d page calls = %d", summaryCalls, pageCalls)
	}

	unsupported := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
	rec := httptest.NewRecorder()
	unsupported.ServeHTTP(rec, usageHTTPRequest(t, UsageSummaryPath, http.MethodPost, usageLegalSummaryBody))
	if rec.Code != 404 || !bodyHasCode(rec.Body.Bytes(), "usage_unsupported") {
		t.Fatalf("unsupported status=%d body=%s", rec.Code, rec.Body.String())
	}

	unavailable := WithUsage(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), UsageAPI{
		Summary: func(context.Context, store.UsageQuery) (UsageSummary, error) {
			return UsageSummary{}, context.Canceled
		},
	})
	rec = httptest.NewRecorder()
	unavailable.ServeHTTP(rec, usageHTTPRequest(t, UsageSummaryPath, http.MethodPost, usageLegalSummaryBody))
	if rec.Code != 503 || !bodyHasCode(rec.Body.Bytes(), "usage_unavailable") {
		t.Fatalf("unavailable status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestUsageConfigErrorWire pins the exact error body produced when the app's
// usage API returns a *ConfigError (usageFailure). The native usage transport
// must accept this documented shape while projecting only the validated code.
func TestUsageConfigErrorWire(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
		body   string
	}{
		{http.StatusBadRequest, "invalid_cursor", "{\"error\":{\"code\":\"invalid_cursor\",\"message\":\"\"}}\n"},
		{http.StatusConflict, "usage_cursor_expired", "{\"error\":{\"code\":\"usage_cursor_expired\",\"message\":\"\"}}\n"},
		{http.StatusServiceUnavailable, "usage_unavailable", "{\"error\":{\"code\":\"usage_unavailable\",\"message\":\"\"}}\n"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			handler := WithUsage(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), UsageAPI{
				Summary: func(context.Context, store.UsageQuery) (UsageSummary, error) {
					return UsageSummary{}, &ConfigError{Status: tc.status, Code: tc.code}
				},
			})
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, usageHTTPRequest(t, UsageSummaryPath, http.MethodPost, usageLegalSummaryBody))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d body=%s", rec.Code, tc.status, rec.Body.String())
			}
			if got := rec.Body.String(); got != tc.body {
				t.Fatalf("body = %q, want %q", got, tc.body)
			}
			if rec.Body.Len() > 1024 {
				t.Fatalf("error body = %d bytes, want <= 1024", rec.Body.Len())
			}
		})
	}
}

func TestUsageContractBounds(t *testing.T) {
	const safe = int64(9007199254740991)
	metric := func(value int64) store.UsageMetric {
		v := float64(value)
		known, candidate := float64(safe), float64(safe)
		return store.UsageMetric{Value: &v, KnownSamples: &known, CandidateSamples: &candidate, UnknownSamples: ptrInt64(0), Availability: store.UsageAvailability("available")}
	}
	response := usageTestSummary()
	response.Series = make([]store.UsageSeries, 337)
	for i := range response.Series {
		response.Series[i] = store.UsageSeries{
			Bucket: store.UsageBucket{FromMS: int64(i) * 3_600_000, ToMS: int64(i+1) * 3_600_000, Label: "2026-10-30T12:00:00+00:00"},
			Metrics: store.UsageTrendMetrics{
				LogicalRequests: ptrInt64(safe), DispatchConfirmed: ptrInt64(safe), DispatchUnknown: ptrInt64(0),
				CountsAvailability: store.UsageAvailability("available"),
				Input:              metric(safe), Output: metric(safe), KnownTokens: metric(safe),
			},
		}
	}
	ranking := func() store.UsageRanking {
		items := make([]store.UsageRank, 22)
		for i := range items {
			key := strings.Repeat("a", 63) + string(rune('a'+i%26))
			items[i] = store.UsageRank{
				Selector: store.UsageSelector{Mode: "key", Key: key},
				Metrics: store.UsageRankMetrics{
					LogicalRequests: ptrInt64(safe), DispatchConfirmed: ptrInt64(safe), DispatchFalse: ptrInt64(0), DispatchUnknown: ptrInt64(0),
					CountsAvailability: store.UsageAvailability("available"),
					Input:              metric(safe), Output: metric(safe), Cached: metric(safe), KnownTokens: metric(safe),
				},
			}
		}
		return store.UsageRanking{Items: items, Availability: store.UsageAvailability("available")}
	}
	response.Providers = ranking()
	response.Models = ranking()
	response.Endpoints = ranking()

	// The fully populated legal worst case (all safe-bound counters plus three
	// 22-item rankings with maximum-length identities) exceeds the compact
	// 256 KiB projection but fits the dedicated summary budget. The contract
	// requires the whole summary to fail explicitly when even that budget is
	// exceeded, never truncate a ranking or series.
	maxRaw, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("maximum safe summary wire bytes = %d", len(maxRaw))
	h := WithUsage(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), UsageAPI{
		Summary: func(context.Context, store.UsageQuery) (UsageSummary, error) { return response, nil },
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, usageHTTPRequest(t, UsageSummaryPath, http.MethodPost, usageLegalSummaryBody))
	if len(maxRaw) <= MaxUsageSummaryResponseBytes {
		if rec.Code != 200 || rec.Body.Len() > MaxUsageSummaryResponseBytes {
			t.Fatalf("status = %d bytes=%d body=%s", rec.Code, rec.Body.Len(), rec.Body.String())
		}
		var decoded UsageSummary
		if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		if len(decoded.Series) != 337 || len(decoded.Providers.Items) != 22 || len(decoded.Models.Items) != 22 || len(decoded.Endpoints.Items) != 22 {
			t.Fatalf("projection lost bounded data: series=%d ranks=%d/%d/%d", len(decoded.Series), len(decoded.Providers.Items), len(decoded.Models.Items), len(decoded.Endpoints.Items))
		}
	} else if rec.Code != 503 || !bodyHasCode(rec.Body.Bytes(), "usage_unavailable") || rec.Body.Len() > 1024 {
		t.Fatalf("over-budget maximum must be explicitly unavailable, status=%d body=%s", rec.Code, rec.Body.String())
	}

	compact := usageCompactBoundResponse()
	compactRaw, err := json.Marshal(compact)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("compact bounded summary wire bytes = %d", len(compactRaw))
	if len(compactRaw) > MaxUsageResponseBytes {
		t.Fatalf("compact bounded summary = %d bytes, want <= %d", len(compactRaw), MaxUsageResponseBytes)
	}
	compactHandler := WithUsage(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), UsageAPI{
		Summary: func(context.Context, store.UsageQuery) (UsageSummary, error) { return compact, nil },
	})
	rec = httptest.NewRecorder()
	compactHandler.ServeHTTP(rec, usageHTTPRequest(t, UsageSummaryPath, http.MethodPost, usageLegalSummaryBody))
	if rec.Code != 200 || rec.Body.Len() > MaxUsageResponseBytes {
		t.Fatalf("compact summary status=%d bytes=%d body=%s", rec.Code, rec.Body.Len(), rec.Body.String())
	}
	var decoded UsageSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Series) != 337 || len(decoded.Providers.Items) != 22 || len(decoded.Models.Items) != 22 || len(decoded.Endpoints.Items) != 22 {
		t.Fatalf("projection lost bounded data: series=%d ranks=%d/%d/%d", len(decoded.Series), len(decoded.Providers.Items), len(decoded.Models.Items), len(decoded.Endpoints.Items))
	}

	oversized := WithUsage(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), UsageAPI{
		Summary: func(context.Context, store.UsageQuery) (UsageSummary, error) {
			out := usageTestSummary()
			out.ServerEpoch = strings.Repeat("x", MaxUsageSummaryResponseBytes+1)
			return out, nil
		},
	})
	rec = httptest.NewRecorder()
	oversized.ServeHTTP(rec, usageHTTPRequest(t, UsageSummaryPath, http.MethodPost, usageLegalSummaryBody))
	if rec.Code != 503 || !bodyHasCode(rec.Body.Bytes(), "usage_unavailable") {
		t.Fatalf("oversized summary status=%d body=%s", rec.Code, rec.Body.String())
	}

	bigPage := withOversizedUsagePage(t)
	rec = httptest.NewRecorder()
	bigPage.ServeHTTP(rec, usageHTTPRequest(t, UsageQueryPath, http.MethodPost, `{"query":`+usageLegalSummaryBody+`}`))
	if rec.Code != 503 || !bodyHasCode(rec.Body.Bytes(), "usage_unavailable") {
		t.Fatalf("oversized page status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestUsageSummaryResponseLimitIsDedicated pins the exact encoded-byte
// boundary: the summary may use its 2 MiB budget while page, calendar and cache
// envelopes stay at the original 256 KiB. A summary over the limit is an
// explicit 503, never a truncated success.
func TestUsageSummaryResponseLimitIsDedicated(t *testing.T) {
	if MaxUsageSummaryResponseBytes != 2<<20 {
		t.Fatalf("summary budget = %d, want 2 MiB", MaxUsageSummaryResponseBytes)
	}
	if MaxUsageResponseBytes != 256<<10 {
		t.Fatalf("shared response budget = %d, want 256 KiB", MaxUsageResponseBytes)
	}
	base, err := json.Marshal(usageTestSummary())
	if err != nil {
		t.Fatal(err)
	}
	// An unescapable filler makes the encoded size exact.
	filler := func(limit int) string {
		// ServerEpoch is encoded between two quotes and adds exactly its length.
		n := limit - (len(base) - len("epoch-a"))
		if n < 0 {
			t.Fatalf("fixture is larger than the budget")
		}
		return strings.Repeat("x", n)
	}
	for _, tc := range []struct {
		name   string
		limit  int
		status int
	}{
		{name: "exact summary budget", limit: MaxUsageSummaryResponseBytes, status: 200},
		{name: "one byte over summary budget", limit: MaxUsageSummaryResponseBytes + 1, status: 503},
		// Between the old shared bound and the new summary bound: the summary
		// succeeds, so a bigger summary never silently reuses 256 KiB.
		{name: "over shared bound under summary bound", limit: MaxUsageResponseBytes + 1, status: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := usageTestSummary()
			out.ServerEpoch = filler(tc.limit)
			h := WithUsage(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), UsageAPI{
				Summary: func(context.Context, store.UsageQuery) (UsageSummary, error) { return out, nil },
			})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, usageHTTPRequest(t, UsageSummaryPath, http.MethodPost, usageLegalSummaryBody))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d bytes=%d", rec.Code, tc.status, rec.Body.Len())
			}
			if tc.status == 200 && rec.Body.Len() != tc.limit {
				t.Fatalf("encoded summary = %d bytes, want the exact boundary %d", rec.Body.Len(), tc.limit)
			}
			if tc.status == 503 && (!bodyHasCode(rec.Body.Bytes(), "usage_unavailable") || rec.Body.Len() > 1024) {
				t.Fatalf("over-limit summary body=%s", rec.Body.String())
			}
		})
	}

	// The cache envelope keeps its 256 KiB budget: a status just over the shared
	// bound still fails even though the summary budget is larger.
	cacheStatus := func(size int) UsageCacheStatus {
		status := UsageCacheStatus{ServerEpoch: strings.Repeat("x", size-len("e")), CacheKey: strings.Repeat("a", 64), StatsVersion: 1, CurrentTimezone: "UTC", State: UsageCacheStateMissing, Days: []UsageCacheDay{}, Storage: UsageCacheStorage{BudgetBytes: 1 << 30, State: "within_budget"}}
		return status
	}
	cacheBase, err := json.Marshal(cacheStatus(1))
	if err != nil {
		t.Fatal(err)
	}
	cacheFill := MaxUsageResponseBytes + 1 - (len(cacheBase) - 1)
	h := WithUsage(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), UsageAPI{
		Cache: func(context.Context, UsageCacheQuery) (UsageCacheStatus, error) {
			return cacheStatus(cacheFill), nil
		},
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, usageHTTPRequest(t, UsageCachePath, http.MethodPost, `{"filters":{"endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"}},"timezone":"UTC","action":"read"}`))
	if rec.Code != 503 || !bodyHasCode(rec.Body.Bytes(), "usage_unavailable") {
		t.Fatalf("over-budget cache status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func usageCompactBoundResponse() UsageSummary {
	const count = int64(7)
	metric := func() store.UsageMetric {
		value := float64(count)
		known, candidate := float64(count), float64(count)
		return store.UsageMetric{Value: &value, KnownSamples: &known, CandidateSamples: &candidate, UnknownSamples: ptrInt64(0), Availability: store.UsageAvailability("available")}
	}
	response := usageTestSummary()
	response.Series = make([]store.UsageSeries, 337)
	for i := range response.Series {
		response.Series[i] = store.UsageSeries{
			Bucket: store.UsageBucket{FromMS: int64(i) * 3_600_000, ToMS: int64(i+1) * 3_600_000, Label: "2026-10-30T12:00:00+00:00"},
			Metrics: store.UsageTrendMetrics{
				LogicalRequests: ptrInt64(count), DispatchConfirmed: ptrInt64(count), DispatchUnknown: ptrInt64(0),
				CountsAvailability: store.UsageAvailability("available"),
				Input:              metric(), Output: metric(), KnownTokens: metric(),
			},
		}
	}
	ranking := func() store.UsageRanking {
		items := make([]store.UsageRank, 22)
		for i := range items {
			key := strings.Repeat("a", 63) + string(rune('a'+i%26))
			items[i] = store.UsageRank{
				Selector: store.UsageSelector{Mode: "key", Key: key},
				Metrics: store.UsageRankMetrics{
					LogicalRequests: ptrInt64(count), DispatchConfirmed: ptrInt64(count), DispatchFalse: ptrInt64(0), DispatchUnknown: ptrInt64(0),
					CountsAvailability: store.UsageAvailability("available"),
					Input:              metric(), Output: metric(), Cached: metric(), KnownTokens: metric(),
				},
			}
		}
		return store.UsageRanking{Items: items, Availability: store.UsageAvailability("available")}
	}
	response.Providers = ranking()
	response.Models = ranking()
	response.Endpoints = ranking()
	return response
}

func withOversizedUsagePage(t *testing.T) http.Handler {
	t.Helper()
	return WithUsage(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), UsageAPI{
		Query: func(context.Context, UsagePageQuery) (UsageRequestPage, error) {
			out := usageTestPage()
			out.Items = []UsageRequestRow{{Request: RoutingRequest{RequestID: strings.Repeat("a", 32), UpstreamModel: strings.Repeat("x", MaxUsageResponseBytes)}}}
			return out, nil
		},
	})
}

func bodyHasCode(body []byte, code string) bool {
	var response struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &response) == nil && response.Error.Code == code
}

func ptrInt64(value int64) *float64 { v := float64(value); return &v }
