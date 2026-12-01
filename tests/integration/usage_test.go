package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/privacy"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

// usageFixedQuery builds one already-fixed custom range. The page and export
// consumers must reuse the resolved query rather than resolving "today" again.
func usageFixedQuery(from, to time.Time) store.UsageQuery {
	return store.UsageQuery{
		Time:     store.UsageTimeSelection{Kind: "custom", Timezone: "UTC", From: from.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano), To: to.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano)},
		Endpoint: store.UsageSelector{Mode: "all"},
		Provider: store.UsageSelector{Mode: "all"},
		Model:    store.UsageSelector{Mode: "all"},
		Bucket:   "hour",
		Sort:     "tokens",
	}
}

func usageSummaryRequest(t *testing.T, f *configuredCoreFixture, query store.UsageQuery) control.UsageSummary {
	t.Helper()
	raw, err := json.Marshal(query)
	if err != nil {
		t.Fatal(err)
	}
	status, body, err := c2HTTP(f, http.MethodPost, control.UsageSummaryPath, raw)
	if err != nil || status != http.StatusOK {
		t.Fatalf("usage summary: %d %v %s", status, err, body)
	}
	var summary control.UsageSummary
	if err = json.Unmarshal(body, &summary); err != nil {
		t.Fatalf("usage summary JSON: %v %s", err, body)
	}
	return summary
}

func usagePageRequest(t *testing.T, f *configuredCoreFixture, query store.UsageQuery, limit int, cursor string) control.UsageRequestPage {
	t.Helper()
	raw, err := json.Marshal(control.UsagePageQuery{Query: query, Limit: limit, Cursor: cursor})
	if err != nil {
		t.Fatal(err)
	}
	status, body, err := c2HTTP(f, http.MethodPost, control.UsageQueryPath, raw)
	if err != nil || status != http.StatusOK {
		t.Fatalf("usage page: %d %v %s", status, err, body)
	}
	var page control.UsageRequestPage
	if err = json.Unmarshal(body, &page); err != nil {
		t.Fatalf("usage page JSON: %v %s", err, body)
	}
	return page
}

func usageOptionalFloat(value *float64) string {
	if value == nil {
		return "null"
	}
	return fmt.Sprintf("%v", *value)
}

func usageMetricValue(t *testing.T, label string, metric store.UsageMetric, want float64) {
	t.Helper()
	if metric.Value == nil || *metric.Value != want {
		t.Fatalf("%s = %s, want %v (%+v)", label, usageOptionalFloat(metric.Value), want, metric)
	}
}

// The response is deliberately not gated on the asynchronous completion
// writer. Poll the real summary until the parent is terminal, then return that
// same read; never retry the request or add a production persistence barrier.
func usageWaitSummaryTerminal(t *testing.T, f *configuredCoreFixture, query store.UsageQuery, wantLogical float64) control.UsageSummary {
	t.Helper()
	deadline := time.Now().Add(waitBudget(8 * time.Second))
	for {
		summary := usageSummaryRequest(t, f, query)
		logical := summary.Metrics.LogicalRequests.Value
		inflight := summary.Metrics.Inflight.Value
		if logical != nil && *logical == wantLogical && inflight != nil && *inflight == 0 {
			return summary
		}
		if time.Now().After(deadline) {
			t.Fatalf("usage request never reached terminal state: logical=%s inflight=%s",
				usageOptionalFloat(logical), usageOptionalFloat(inflight))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func usageMetricUnknown(t *testing.T, label string, metric store.UsageMetric) {
	t.Helper()
	if metric.Value != nil || metric.Availability != store.UsageAvailability("unknown") {
		t.Fatalf("%s = %+v, want unknown/null", label, metric)
	}
}

func usageMetricSamples(t *testing.T, label string, metric store.UsageMetric, known, candidate, unknown int64) {
	t.Helper()
	if metric.KnownSamples == nil || *metric.KnownSamples != float64(known) {
		t.Fatalf("%s known samples = %v, want %d", label, metric.KnownSamples, known)
	}
	if metric.CandidateSamples == nil || *metric.CandidateSamples != float64(candidate) {
		t.Fatalf("%s candidate samples = %v, want %d", label, metric.CandidateSamples, candidate)
	}
	if metric.UnknownSamples == nil || *metric.UnknownSamples != float64(unknown) {
		t.Fatalf("%s unknown samples = %v, want %d", label, metric.UnknownSamples, unknown)
	}
}

func usageSnapshot(t *testing.T, f *configuredCoreFixture) control.Snapshot {
	t.Helper()
	status, raw, err := c2HTTP(f, http.MethodGet, "/api/v3/snapshot", nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("snapshot: %d %v %s", status, err, raw)
	}
	var snapshot control.Snapshot
	if err = json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatalf("snapshot JSON: %v %s", err, raw)
	}
	return snapshot
}

func usageUnauthorized(t *testing.T, f *configuredCoreFixture, path string, body []byte) (int, []byte) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, "http://"+f.ControlAddr+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := f.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, raw
}

func usageWaitReady(t *testing.T, f *configuredCoreFixture) {
	t.Helper()
	response, err := f.client.Get("http://" + f.DataAddr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"ready":true`) {
		t.Fatalf("admission readiness: %d %v %s", response.StatusCode, err, raw)
	}
}

func TestUsageEndToEndRetryAndExportRows(t *testing.T) {
	t.Run("retry accounting static pages and missing cache", func(t *testing.T) {
		f := newConfiguredCoreFixture(t, hotConfigTemplate)
		base, stop := startConfiguredCore(t, f)
		defer stop()
		doc, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
		if err != nil {
			t.Fatal(err)
		}
		doc.Links[0].Failover = nil
		doc.Links[0].Providers = nil
		doc.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
		doc.Links[0].Attempts = 2
		failoverPut(t, f, doc)

		success := configuredWire(t, "final-response.json")
		var response map[string]json.RawMessage
		if err = json.Unmarshal([]byte(success), &response); err != nil {
			t.Fatal(err)
		}
		// The successful first response reports only P/O and no cache details.
		response["usage"] = json.RawMessage(`{"prompt_tokens":200,"completion_tokens":20}`)
		successRaw, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		f.spy.mu.Lock()
		f.spy.responses["Bearer synthetic-chat-key"] = reply{status: 429, contentType: "application/json", reader: strings.NewReader(`{"error":"synthetic retryable","usage":{"prompt_tokens":100,"completion_tokens":0}}`)}
		f.spy.responses["Bearer synthetic-code-key"] = reply{status: 200, contentType: "application/json", reader: bytes.NewReader(successRaw)}
		f.spy.mu.Unlock()

		from := time.Now().Add(-time.Hour)
		status, body, err := tgPostRaw(base, "usage-a100-b200", `{"model":"deepseek","messages":[{"role":"user","content":"synthetic usage retry"}]}`)
		if err != nil || status != http.StatusOK {
			t.Fatalf("retry request: %d %v %s", status, err, body)
		}
		to := time.Now()
		f.spy.mu.Lock()
		calls := append([]configuredAttempt(nil), f.spy.attempts...)
		f.spy.mu.Unlock()
		if len(calls) != 2 || calls[0].host != "chat.example.invalid" || calls[1].host != "code.example.invalid" {
			t.Fatalf("attempt sequence = %+v", calls)
		}

		history := queryHistory(t, f, `{"limit":1}`)
		if len(history.Items) != 1 {
			t.Fatalf("history rows = %+v", history.Items)
		}
		requestID := history.Items[0].RequestID

		query := usageFixedQuery(from, to)
		summary := usageWaitSummaryTerminal(t, f, query, 1)
		if summary.ServerEpoch == "" || len(summary.QueryIdentity) != 64 || summary.ResolvedFrom == "" || summary.ResolvedTo == "" ||
			summary.ReadStarted == "" || summary.ReadFinished == "" || summary.Coverage.DetailRetentionHours != 72 ||
			summary.Coverage.TerminalCap != nil || summary.Coverage.HistoryRetentionDays != 1000 || !summary.Coverage.Live || summary.Coverage.Completeness != "unknown" {
			t.Fatalf("summary metadata = %+v", summary)
		}
		usageMetricValue(t, "logical requests", summary.Metrics.LogicalRequests, 1)
		usageMetricValue(t, "retry inflight", summary.Metrics.Inflight, 0)
		usageMetricValue(t, "completed", summary.Metrics.Completed, 1)
		usageMetricValue(t, "failed", summary.Metrics.Failed, 0)
		usageMetricValue(t, "dispatch confirmed", summary.Metrics.DispatchConfirmed, 2)
		usageMetricValue(t, "attempt failed", summary.Metrics.AttemptFailed, 1)
		usageMetricValue(t, "retry succeeded", summary.Metrics.RetrySucceeded, 1)
		usageMetricValue(t, "input", summary.Metrics.Input, 300)
		usageMetricValue(t, "output", summary.Metrics.Output, 20)
		usageMetricSamples(t, "input", summary.Metrics.Input, 2, 2, 0)
		usageMetricSamples(t, "output", summary.Metrics.Output, 2, 2, 0)
		// Missing cache on both realistic P/O reports stays explicitly unknown and
		// never invalidates the known P/O sums or the dispatch count.
		usageMetricUnknown(t, "cached", summary.Metrics.Cached)
		usageMetricSamples(t, "cached", summary.Metrics.Cached, 0, 2, 2)
		usageMetricUnknown(t, "cache rate", summary.Metrics.CacheRate)
		usageMetricValue(t, "input/output coverage", summary.Metrics.InputOutputCoverage, 1)

		aQuery := summary.ResolvedQuery
		aQuery.Provider = store.UsageSelector{Mode: "key", Key: "a"}
		aSummary := usageSummaryRequest(t, f, aQuery)
		usageMetricValue(t, "A logical requests", aSummary.Metrics.LogicalRequests, 1)
		usageMetricValue(t, "A dispatch confirmed", aSummary.Metrics.DispatchConfirmed, 1)
		usageMetricValue(t, "A attempt failed", aSummary.Metrics.AttemptFailed, 1)
		usageMetricValue(t, "A input", aSummary.Metrics.Input, 100)
		usageMetricSamples(t, "A input", aSummary.Metrics.Input, 1, 1, 0)

		// This is the same fixed-range page source native export consumes: rows
		// come from the resolved query and cursor, never from a recomputed range.
		page := usagePageRequest(t, f, summary.ResolvedQuery, 1, "")
		if !reflect.DeepEqual(page.ResolvedQuery, summary.ResolvedQuery) || page.QueryIdentity != summary.QueryIdentity ||
			page.ResolvedFrom != summary.ResolvedFrom || page.ResolvedTo != summary.ResolvedTo || page.ServerEpoch != summary.ServerEpoch {
			t.Fatalf("page metadata moved: %+v", page)
		}
		if len(page.Items) != 1 || page.Items[0].Request.RequestID != requestID || page.NextCursor != nil {
			t.Fatalf("fixed-range page = %+v", page)
		}
		usageMetricValue(t, "page input", page.Items[0].Metrics.Input, 300)
		if len(page.Items[0].MatchingUnits) != 2 {
			t.Fatalf("page matching units = %+v", page.Items[0].MatchingUnits)
		}
		var attemptProviders []string
		for _, unit := range page.Items[0].MatchingUnits {
			if unit.Provider == nil || unit.DispatchStarted == nil || !*unit.DispatchStarted {
				t.Fatalf("page unit evidence = %+v", unit)
			}
			attemptProviders = append(attemptProviders, *unit.Provider)
		}
		if !reflect.DeepEqual(attemptProviders, []string{"a", "b"}) {
			t.Fatalf("page unit providers = %v", attemptProviders)
		}
		if page.Items[0].Request.Usage.PromptTokens == nil || *page.Items[0].Request.Usage.PromptTokens != 200 {
			t.Fatalf("final response usage = %+v", page.Items[0].Request.Usage)
		}

		aPage := usagePageRequest(t, f, aSummary.ResolvedQuery, 1, "")
		if len(aPage.Items) != 1 || aPage.Items[0].Request.RequestID != requestID || len(aPage.Items[0].MatchingUnits) != 1 ||
			aPage.Items[0].MatchingUnits[0].Provider == nil || *aPage.Items[0].MatchingUnits[0].Provider != "a" {
			t.Fatalf("A page = %+v", aPage)
		}
		usageMetricValue(t, "A page input", aPage.Items[0].Metrics.Input, 100)
		if aPage.Items[0].Request.Usage.PromptTokens == nil || *aPage.Items[0].Request.Usage.PromptTokens != 200 {
			t.Fatalf("A page rewrote final response = %+v", aPage.Items[0].Request.Usage)
		}

		detail := historyDetail(t, f, requestID)
		if detail.Request.Usage.PromptTokens == nil || *detail.Request.Usage.PromptTokens != 200 || len(detail.Attempts) != 2 {
			t.Fatalf("detail final usage = %+v attempts=%+v", detail.Request.Usage, detail.Attempts)
		}
		if detail.Attempts[0].PromptTokens == nil || *detail.Attempts[0].PromptTokens != 100 ||
			detail.Attempts[1].PromptTokens == nil || *detail.Attempts[1].PromptTokens != 200 ||
			detail.Attempts[0].DispatchStarted == nil || !*detail.Attempts[0].DispatchStarted ||
			detail.Attempts[1].DispatchStarted == nil || !*detail.Attempts[1].DispatchStarted {
			t.Fatalf("detail attempts = %+v", detail.Attempts)
		}
	})

	t.Run("privacy pre-call stays false with no network", func(t *testing.T) {
		f := newConfiguredCoreFixture(t, hotConfigTemplate)
		base, stop := startConfiguredCore(t, f)
		defer stop()

		status, raw, err := c2HTTP(f, http.MethodGet, "/api/v3/privacy", nil)
		var document privacy.PrivacyDocument
		if err != nil || status != http.StatusOK || json.Unmarshal(raw, &document) != nil || !document.Available {
			t.Fatalf("privacy document: %d %v %s", status, err, raw)
		}
		settings := document.Settings
		settings.Enabled = true
		settings.Words = []string{"PRIVACY_BLOCK_SENTINEL"}
		settings.Actions = map[string]string{"TERM": "block"}
		update, err := json.Marshal(privacy.UpdateRequest{BaseRevision: document.Revision, Settings: settings})
		if err != nil {
			t.Fatal(err)
		}
		status, raw, err = c2HTTP(f, http.MethodPut, "/api/v3/privacy", update)
		if err != nil || status != http.StatusOK {
			t.Fatalf("privacy update: %d %v %s", status, err, raw)
		}

		from := time.Now().Add(-time.Minute)
		status, body, err := tgPostRaw(base, "usage-privacy-blocked", `{"model":"deepseek","messages":[{"role":"user","content":"PRIVACY_BLOCK_SENTINEL"}]}`)
		if err != nil || status != http.StatusBadRequest || !strings.Contains(body, "privacy_blocked") {
			t.Fatalf("privacy block response: %d %v %s", status, err, body)
		}
		to := time.Now()
		f.spy.mu.Lock()
		calls := len(f.spy.attempts)
		f.spy.mu.Unlock()
		if calls != 0 {
			t.Fatalf("privacy block reached upstream %d time(s)", calls)
		}

		summary := usageWaitSummaryTerminal(t, f, usageFixedQuery(from, to), 1)
		usageMetricValue(t, "blocked logical requests", summary.Metrics.LogicalRequests, 1)
		usageMetricValue(t, "blocked inflight", summary.Metrics.Inflight, 0)
		usageMetricValue(t, "blocked failures", summary.Metrics.Failed, 1)
		usageMetricValue(t, "blocked confirmed", summary.Metrics.DispatchConfirmed, 0)
		usageMetricValue(t, "blocked false", summary.Metrics.DispatchFalse, 1)
		usageMetricSamples(t, "blocked input", summary.Metrics.Input, 0, 0, 0)
		if summary.Metrics.Input.Availability != store.UsageAvailability("empty") {
			t.Fatalf("blocked input availability = %+v", summary.Metrics.Input)
		}

		page := usagePageRequest(t, f, summary.ResolvedQuery, 10, "")
		if len(page.Items) != 1 || page.Items[0].Request.Status != "failed" || len(page.Items[0].MatchingUnits) != 1 {
			t.Fatalf("blocked page = %+v", page)
		}
		unit := page.Items[0].MatchingUnits[0]
		if unit.DispatchStarted == nil || *unit.DispatchStarted || unit.EvidenceSource != "observed" {
			t.Fatalf("blocked unit evidence = %+v", unit)
		}
		usageMetricValue(t, "blocked row false", page.Items[0].Metrics.DispatchFalse, 1)
		if page.Items[0].Request.DispatchAt != nil || page.Items[0].Request.Usage.State == nil || *page.Items[0].Request.Usage.State != "missing" {
			t.Fatalf("blocked request claimed a send = %+v", page.Items[0].Request)
		}
		f.spy.mu.Lock()
		calls = len(f.spy.attempts)
		f.spy.mu.Unlock()
		if calls != 0 {
			t.Fatalf("usage read replayed blocked request %d time(s)", calls)
		}
	})

	t.Run("transport error is true evidence and unknown usage", func(t *testing.T) {
		f := newConfiguredCoreFixture(t, hotConfigTemplate)
		base, stop := startConfiguredCore(t, f)
		defer stop()
		deadAddr := reserveLoopbackAddrs(t, 1)[0]
		f.spy.mu.Lock()
		f.spy.backendURL["chat.example.invalid"] = "http://" + deadAddr
		f.spy.mu.Unlock()

		from := time.Now().Add(-time.Minute)
		status, body, err := tgPostRaw(base, "usage-transport-error", `{"model":"deepseek","messages":[{"role":"user","content":"synthetic transport failure"}]}`)
		if err != nil || status != http.StatusBadGateway {
			t.Fatalf("transport failure response: %d %v %s", status, err, body)
		}
		to := time.Now()
		f.spy.mu.Lock()
		calls := len(f.spy.attempts)
		f.spy.mu.Unlock()
		if calls != 1 {
			t.Fatalf("transport attempts = %d, want 1", calls)
		}

		summary := usageWaitSummaryTerminal(t, f, usageFixedQuery(from, to), 1)
		usageMetricValue(t, "transport logical requests", summary.Metrics.LogicalRequests, 1)
		usageMetricValue(t, "transport inflight", summary.Metrics.Inflight, 0)
		usageMetricValue(t, "transport failures", summary.Metrics.Failed, 1)
		usageMetricValue(t, "transport confirmed", summary.Metrics.DispatchConfirmed, 1)
		usageMetricValue(t, "transport attempt failed", summary.Metrics.AttemptFailed, 1)
		usageMetricUnknown(t, "transport input", summary.Metrics.Input)
		usageMetricSamples(t, "transport input", summary.Metrics.Input, 0, 1, 1)

		page := usagePageRequest(t, f, summary.ResolvedQuery, 10, "")
		if len(page.Items) != 1 || len(page.Items[0].MatchingUnits) != 1 {
			t.Fatalf("transport page = %+v", page)
		}
		unit := page.Items[0].MatchingUnits[0]
		if unit.DispatchStarted == nil || !*unit.DispatchStarted || unit.EvidenceSource != "observed" {
			t.Fatalf("transport unit evidence = %+v", unit)
		}
		usageMetricValue(t, "transport row confirmed", page.Items[0].Metrics.DispatchConfirmed, 1)
		f.spy.mu.Lock()
		calls = len(f.spy.attempts)
		f.spy.mu.Unlock()
		if calls != 1 {
			t.Fatalf("usage read replayed transport failure %d time(s)", calls)
		}
	})
}

func TestUsageAuthAndOldContracts(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	defer stop()
	from := time.Now().Add(-time.Minute)
	status, body, err := tgPostRaw(base, "usage-old-contract", `{"model":"deepseek","messages":[{"role":"user","content":"synthetic old contract"}]}`)
	if err != nil || status != http.StatusOK {
		t.Fatalf("old request: %d %v %s", status, err, body)
	}
	usageWaitSummaryTerminal(t, f, usageFixedQuery(from, time.Now()), 1)
	before := usageSnapshot(t, f)
	if !before.Status.Ready || before.DataState != control.DataStateReady {
		t.Fatalf("snapshot before = %+v", before)
	}
	history := queryHistory(t, f, `{"limit":1}`)
	if len(history.Items) != 1 {
		t.Fatalf("old history = %+v", history.Items)
	}
	requestID := history.Items[0].RequestID

	fixed := usageFixedQuery(time.Now().Add(-time.Hour), time.Now())
	valid, err := json.Marshal(fixed)
	if err != nil {
		t.Fatal(err)
	}
	if status, raw := usageUnauthorized(t, f, control.UsageSummaryPath, valid); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated usage summary = %d %s", status, raw)
	}

	invalid := fixed
	invalid.Time.From = fixed.Time.To
	invalidRaw, err := json.Marshal(invalid)
	if err != nil {
		t.Fatal(err)
	}
	status, raw, err := c2HTTP(f, http.MethodPost, control.UsageSummaryPath, invalidRaw)
	if err != nil || status != http.StatusBadRequest || !strings.Contains(string(raw), "invalid_request") {
		t.Fatalf("invalid usage query: %d %v %s", status, err, raw)
	}

	after := usageSnapshot(t, f)
	if !after.Status.Ready || after.DataState != control.DataStateReady || after.ServerEpoch != before.ServerEpoch ||
		after.ConfigRevision != before.ConfigRevision || len(after.Providers) != len(before.Providers) || len(after.Endpoints) != len(before.Endpoints) {
		t.Fatalf("usage failure changed the old snapshot: before=%+v after=%+v", before, after)
	}
	usageWaitReady(t, f)
	oldPage := queryHistory(t, f, `{"limit":1}`)
	if len(oldPage.Items) != 1 || oldPage.Items[0].RequestID != requestID {
		t.Fatalf("old history after usage failure = %+v", oldPage.Items)
	}
	detail := historyDetail(t, f, requestID)
	if detail.Request.RequestID != requestID || detail.Request.Status != "completed" {
		t.Fatalf("old detail after usage failure = %+v", detail.Request)
	}

	// The failed usage query remains an isolated client/read result and a later
	// valid query still reads the same retained record.
	recovered := usageSummaryRequest(t, f, fixed)
	usageMetricValue(t, "recovered logical requests", recovered.Metrics.LogicalRequests, 1)
}

func TestUsageRecoveryNoReplay(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	_, stop := startConfiguredCore(t, f)
	revision := c2Get(t, f).Revision
	doc, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	stop()

	database := filepath.Join(f.StateDir, platform.DatabaseName)
	st, err := store.Open(database)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now().Add(-2 * time.Minute)
	startedMS := started.UnixMilli()
	requestID := strings.Repeat("e", 32)
	model := doc.Links[0].Model
	in := store.TurnStartInput{
		RequestID: requestID,
		Binding: store.TurnBinding{
			SessionHash:      strings.Repeat("d", 64),
			EndpointID:       "deepseek",
			ProviderID:       "a",
			ModelID:          model,
			CreatedAtMS:      startedMS,
			LastActivityAtMS: startedMS,
		},
		UpstreamModel:       "synthetic-upstream",
		ConfigRevision:      revision,
		TurnKind:            "new_turn",
		Decision:            "new_session",
		SelectionGeneration: 1,
		StartedAtMS:         startedMS,
	}
	if err = st.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if err = st.StartAttempt(context.Background(), store.AttemptStart{
		RequestID: requestID, Number: 1, ProviderID: "a", ModelID: model, UpstreamModel: "synthetic-upstream",
		ConfigRevision: revision, Reason: "initial", StartedAtMS: startedMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}

	base, stopAfter := startConfiguredCore(t, f)
	_ = base
	defer stopAfter()
	to := time.Now()
	summary := usageSummaryRequest(t, f, usageFixedQuery(started.Add(-time.Minute), to))
	usageMetricValue(t, "recovered logical requests", summary.Metrics.LogicalRequests, 1)
	usageMetricValue(t, "recovered interrupted", summary.Metrics.Interrupted, 1)
	usageMetricValue(t, "recovered completed", summary.Metrics.Completed, 0)
	usageMetricValue(t, "recovered confirmed", summary.Metrics.DispatchConfirmed, 0)
	usageMetricValue(t, "recovered unknown dispatch", summary.Metrics.DispatchUnknown, 1)
	// A recovered, never-confirmed dispatch is not a confirmed terminal attempt.
	usageMetricValue(t, "recovered attempt interrupted", summary.Metrics.AttemptInterrupted, 0)
	usageMetricSamples(t, "recovered attempt interrupted", summary.Metrics.AttemptInterrupted, 0, 0, 0)
	usageMetricUnknown(t, "recovered input", summary.Metrics.Input)

	page := usagePageRequest(t, f, summary.ResolvedQuery, 10, "")
	if len(page.Items) != 1 {
		t.Fatalf("recovered page = %+v", page)
	}
	row := page.Items[0]
	if row.Request.RequestID != requestID || row.Request.Status != "interrupted" || row.Request.FinishedAt != nil {
		t.Fatalf("recovered request = %+v", row.Request)
	}
	if row.LogicalElapsedMS != nil || row.LogicalElapsedAvailability != store.UsageAvailability("unknown") ||
		len(row.MatchingUnits) != 1 || row.MatchingUnits[0].DispatchStarted != nil || row.MatchingUnits[0].EvidenceSource != "unknown" {
		t.Fatalf("recovered evidence = %+v units=%+v", row, row.MatchingUnits)
	}
	usageMetricValue(t, "recovered row unknown dispatch", row.Metrics.DispatchUnknown, 1)
	usageMetricValue(t, "recovered row interrupted", row.Metrics.Interrupted, 1)

	detail := historyDetail(t, f, requestID)
	if detail.Request.Status != "interrupted" || detail.Request.FinishedAt != nil || detail.DispatchStarted != nil ||
		len(detail.Attempts) != 1 || detail.Attempts[0].FinishedAtMS != nil || detail.Attempts[0].DispatchStarted != nil {
		t.Fatalf("recovered detail invented an outcome: %+v", detail)
	}
	f.spy.mu.Lock()
	calls := len(f.spy.attempts)
	f.spy.mu.Unlock()
	if calls != 0 {
		t.Fatalf("recovery replayed %d network request(s)", calls)
	}
}
