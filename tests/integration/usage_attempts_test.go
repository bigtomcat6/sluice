package integration

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
)

// TestUsageReadsThreeAttemptFailover drives a real admitted request through the
// three owned fake upstreams: a retryable rejection from the first two, then a
// success. The usage page and summary must return the factual attempt_count and
// all three matching units. No real provider, user state or GUI is touched.
func TestUsageReadsThreeAttemptFailover(t *testing.T) {
	f := newConfiguredCoreFixture(t, rpCoreTOML)
	base, stop := startConfiguredCore(t, f)
	defer stop()

	doc, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range doc.Links {
		if doc.Links[i].ID != "deepseek" {
			continue
		}
		doc.Links[i].Failover = nil
		doc.Links[i].Providers = nil
		doc.Links[i].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}, {Provider: "c"}}
		doc.Links[i].Attempts = 3
	}
	failoverPut(t, f, doc)

	success := configuredWire(t, "final-response.json")
	f.spy.mu.Lock()
	f.spy.responses["Bearer synthetic-chat-key"] = reply{status: 429, contentType: "application/json", reader: strings.NewReader(`{"error":"synthetic retryable first"}`)}
	f.spy.responses["Bearer synthetic-code-key"] = reply{status: 503, contentType: "application/json", reader: strings.NewReader(`{"error":"synthetic retryable second"}`)}
	f.spy.responses["Bearer synthetic-review-key"] = reply{status: 200, contentType: "application/json", reader: strings.NewReader(success)}
	f.spy.mu.Unlock()

	from := time.Now().Add(-time.Hour)
	code, body := rpPost(t, base, "usage-three-attempts", "deepseek", map[string]string{"role": "user", "content": "synthetic three attempt retry"})
	if code != http.StatusOK {
		t.Fatalf("request status=%d body=%s", code, body)
	}
	if records := f.spy.records(); len(records) != 3 || records[0].host != "chat.example.invalid" || records[1].host != "code.example.invalid" || records[2].host != "review.example.invalid" {
		t.Fatalf("attempt sequence = %+v", records)
	}

	query := usageFixedQuery(from, time.Now())
	summary := usageWaitSummaryTerminal(t, f, query, 1)
	usageMetricValue(t, "logical requests", summary.Metrics.LogicalRequests, 1)
	usageMetricValue(t, "completed", summary.Metrics.Completed, 1)
	usageMetricValue(t, "dispatch confirmed", summary.Metrics.DispatchConfirmed, 3)
	usageMetricValue(t, "attempt failed", summary.Metrics.AttemptFailed, 2)
	usageMetricValue(t, "retry succeeded", summary.Metrics.RetrySucceeded, 1)

	requestID := usageRequestIDFor(t, f)
	page := usagePageRequest(t, f, summary.ResolvedQuery, 10, "")
	if len(page.Items) != 1 || page.Items[0].Request.RequestID != requestID {
		t.Fatalf("page = %+v", page)
	}
	if page.Items[0].Request.AttemptCount != 3 || page.Items[0].Request.FailoverState != "used" {
		t.Fatalf("attempt metadata = %+v", page.Items[0].Request)
	}
	if len(page.Items[0].MatchingUnits) != 3 {
		t.Fatalf("matching units = %+v", page.Items[0].MatchingUnits)
	}
	var providers []string
	for i, unit := range page.Items[0].MatchingUnits {
		if unit.Number == nil || *unit.Number != int64(i+1) || unit.Provider == nil {
			t.Fatalf("unit %d = %+v", i, unit)
		}
		providers = append(providers, *unit.Provider)
	}
	if strings.Join(providers, ",") != "a,b,c" {
		t.Fatalf("unit providers = %v", providers)
	}
}

func usageRequestIDFor(t *testing.T, f *configuredCoreFixture) string {
	t.Helper()
	status, raw, err := c2HTTP(f, "POST", "/api/v3/history/requests/query", []byte(`{"limit":1}`))
	if err != nil || status != http.StatusOK {
		t.Fatalf("history status=%d err=%v", status, err)
	}
	var page struct {
		Items []struct {
			RequestID string `json:"request_id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &page); err != nil || len(page.Items) != 1 {
		t.Fatalf("history page: %v %s", err, raw)
	}
	return page.Items[0].RequestID
}
