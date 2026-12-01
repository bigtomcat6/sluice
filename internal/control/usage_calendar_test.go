package control

import (
	"context"
	"encoding/json"
	"fmt"
	"sluice/internal/store"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestUsageCalendarUnsupported(t *testing.T) {
	h := WithUsage(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), UsageAPI{})
	r := httptest.NewRecorder()
	h.ServeHTTP(r, usageHTTPRequest(t, "/api/v3/usage/calendar", http.MethodPost, `{"timezone":"UTC","endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"}}`))
	if r.Code != 404 {
		t.Fatal(r.Code)
	}
}

func TestUsageCalendarHTTPGuards(t *testing.T) {
	h := WithUsage(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), UsageAPI{Calendar: func(_ context.Context, q store.UsageCalendarQuery) (UsageCalendar, error) {
		return UsageCalendar{}, nil
	}})
	body := `{"timezone":"UTC","endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"}}`
	for _, tc := range []struct {
		name, path, body string
		status           int
	}{{"valid", UsageCalendarPath, body, 200}, {"query", UsageCalendarPath + "?x=1", body, 404}, {"suffix", UsageCalendarPath + "/", body, 404}, {"timezone", UsageCalendarPath, strings.TrimSuffix(body, "}") + `,"timezone":1}`, 400}, {"duplicate", UsageCalendarPath, strings.TrimSuffix(body, "}") + `,"endpoint":{"mode":"all"}}`, 400}, {"null", UsageCalendarPath, strings.Replace(body, `"provider":{"mode":"all"}`, `"provider":null`, 1), 400}, {"too-large", UsageCalendarPath, body + strings.Repeat(" ", 8192), 413}} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRecorder()
			h.ServeHTTP(r, usageHTTPRequest(t, tc.path, http.MethodPost, tc.body))
			if r.Code != tc.status {
				t.Fatalf("status=%d want=%d body=%s", r.Code, tc.status, r.Body.String())
			}
		})
	}
}

func TestUsageCalendarMaxLegalProjectionFitsBudget(t *testing.T) {
	max := int64(1<<53 - 1)
	known := max / 2
	unknown := max - known
	metric := store.UsageMetric{Value: nil, KnownSamples: ptr(float64(known)), CandidateSamples: ptr(float64(max)), UnknownSamples: ptr(float64(unknown)), Availability: "numeric_unavailable"}
	start := time.Date(2025, 11, 3, 0, 0, 0, 0, time.UTC)
	q := store.UsageCalendarQuery{Timezone: "UTC", Source: "utc", Endpoint: store.UsageSelector{Mode: "other"}, Provider: store.UsageSelector{Mode: "other"}, Model: store.UsageSelector{Mode: "other"}, Status: "interrupted", ErrorCode: strings.Repeat("e", 64), SessionHash: strings.Repeat("a", 64)}
	for i := 0; i < 20; i++ {
		key := fmt.Sprintf("a%063d", i)
		q.Endpoint.Excluded = append(q.Endpoint.Excluded, key)
		q.Provider.Excluded = append(q.Provider.Excluded, key)
		q.Model.Excluded = append(q.Model.Excluded, key)
	}
	out := UsageCalendar{ServerEpoch: strings.Repeat("e", 256), QueryIdentity: strings.Repeat("a", 64), ReadStarted: "2026-11-08T23:59:59.999999999Z", ReadFinished: "2026-11-08T23:59:59.999999999Z", ResolvedQuery: q, Today: "2026-11-08", CoverageStarted: "2025-10-01", RetentionDays: 400, MaxFilterGroups: ptr(50000), Source: "utc", StatsVersion: 1, DataVersion: strings.Repeat("a", 64)}
	for i := 0; i < 371; i++ {
		at := start.AddDate(0, 0, i)
		out.Days = append(out.Days, store.UsageCalendarDay{Date: at.Format(time.DateOnly), LogicalRequests: ptr(float64(max)), CountsAvailability: "available", KnownTokens: metric, Coverage: "partial", FilterCoverage: "pruned", DetailState: "partial", Drill: &store.UsageCalendarDrill{FromMS: at.UnixMilli(), ToMS: at.AddDate(0, 0, 1).UnixMilli()}})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > MaxUsageResponseBytes {
		t.Fatalf("maximum legal projection %d > %d", len(raw), MaxUsageResponseBytes)
	}
	t.Logf("371-day max projection: %d bytes", len(raw))
}
