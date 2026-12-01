package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/store"
)

func usageControlFixture(t *testing.T) (control.UsageAPI, *store.Store, time.Time) {
	t.Helper()
	st, err := openFixtureStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	api, err := usageForControl(st, "epoch-a", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return api, st, now
}

func usageTestStart(t *testing.T, st *store.Store, id int, started int64) string {
	t.Helper()
	requestID := fmt.Sprintf("%032x", id)
	in := store.TurnStartInput{
		RequestID: requestID,
		Binding: store.TurnBinding{
			SessionHash:      fmt.Sprintf("%064x", id),
			EndpointID:       "build",
			ProviderID:       "a",
			ModelID:          "m",
			CreatedAtMS:      started,
			LastActivityAtMS: started,
		},
		UpstreamModel:       "m-upstream",
		ConfigRevision:      strings.Repeat("b", 64),
		TurnKind:            "new_turn",
		Decision:            "new_session",
		SelectionGeneration: 1,
		StartedAtMS:         started,
	}
	if err := st.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	return requestID
}

func usageTestComplete(t *testing.T, st *store.Store, requestID string, started, finished, duration int64) {
	t.Helper()
	prompt, cached, output := int64(20), int64(5), int64(8)
	usageState := "complete"
	dispatch := true
	if err := st.Complete(context.Background(), store.Completion{
		RequestID: requestID, FinishedAtMS: &finished, DurationMS: &duration,
		Status: "completed", CommitState: "yes", DispatchStarted: &dispatch,
		Usage: store.CompletionUsage{PromptTokens: &prompt, CachedTokens: &cached, OutputTokens: &output, State: &usageState},
	}); err != nil {
		t.Fatal(err)
	}
}

func usageTodayQuery() store.UsageQuery {
	return store.UsageQuery{
		Time:     store.UsageTimeSelection{Kind: "today", Timezone: "UTC"},
		Endpoint: store.UsageSelector{Mode: "all"},
		Provider: store.UsageSelector{Mode: "all"},
		Model:    store.UsageSelector{Mode: "all"},
		Bucket:   "hour",
		Sort:     "tokens",
	}
}

func TestUsageCursorLiveAndEpoch(t *testing.T) {
	api, st, now := usageControlFixture(t)
	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		started := now.Add(-time.Duration(i) * time.Minute).UnixMilli()
		id := usageTestStart(t, st, i, started)
		usageTestComplete(t, st, id, started, started+800, 200)
	}
	query := usageTodayQuery()

	summary, err := api.Summary(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Timezone != "UTC" || summary.Coverage.DetailRetentionHours != 72 || summary.Coverage.TerminalCap != nil || summary.Coverage.HistoryRetentionDays != 1000 || !summary.Coverage.Live || summary.Coverage.Completeness != "unknown" {
		t.Fatalf("summary coverage = %+v timezone=%q", summary.Coverage, summary.Timezone)
	}
	if summary.ResolvedQuery.Time.Kind != "custom" || summary.ResolvedQuery.Time.From == "" || summary.ResolvedQuery.Time.To == "" || summary.ResolvedFrom == "" || summary.ResolvedTo == "" {
		t.Fatalf("resolved query not frozen: %+v from=%q", summary.ResolvedQuery.Time, summary.ResolvedFrom)
	}
	if len(summary.QueryIdentity) != 64 || summary.ServerEpoch != "epoch-a" {
		t.Fatalf("identity/epoch = %q/%q", summary.QueryIdentity, summary.ServerEpoch)
	}

	first, err := api.Query(ctx, control.UsagePageQuery{Query: summary.ResolvedQuery, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Items) != 1 || first.NextCursor == nil || first.QueryIdentity != summary.QueryIdentity || !first.Coverage.Live || first.Coverage.Completeness != "unknown" {
		t.Fatalf("first page = %+v", first)
	}
	if first.Items[0].LogicalElapsedMS == nil || *first.Items[0].LogicalElapsedMS != 800 {
		t.Fatalf("logical elapsed = %v", first.Items[0].LogicalElapsedMS)
	}
	if first.Items[0].Request.DurationMS == nil || *first.Items[0].Request.DurationMS != 200 {
		t.Fatalf("legacy duration was rewritten: %v", first.Items[0].Request.DurationMS)
	}
	if !reflect.DeepEqual(first.ResolvedQuery, summary.ResolvedQuery) {
		t.Fatalf("page resolved query changed: %+v", first.ResolvedQuery)
	}

	second, err := api.Query(ctx, control.UsagePageQuery{Query: first.ResolvedQuery, Limit: 1, Cursor: *first.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Items) != 1 || second.Items[0].Request.RequestID == first.Items[0].Request.RequestID || second.QueryIdentity != first.QueryIdentity {
		t.Fatalf("second page = %+v", second)
	}

	different := first.ResolvedQuery
	different.Provider = store.UsageSelector{Mode: "key", Key: "b"}
	if _, err := api.Query(ctx, control.UsagePageQuery{Query: different, Limit: 1, Cursor: *first.NextCursor}); err == nil {
		t.Fatal("cursor accepted a different query")
	} else {
		assertUsageError(t, err, 400, "invalid_cursor")
	}
	tampered := *first.NextCursor
	tampered = tampered[:len(tampered)-2] + "__"
	if _, err := api.Query(ctx, control.UsagePageQuery{Query: first.ResolvedQuery, Limit: 1, Cursor: tampered}); err == nil {
		t.Fatal("tampered cursor accepted")
	} else {
		assertUsageError(t, err, 400, "invalid_cursor")
	}
	if _, err := api.Query(ctx, control.UsagePageQuery{Query: first.ResolvedQuery, Limit: 1, Cursor: strings.Repeat("a", 2049)}); err == nil {
		t.Fatal("oversized cursor accepted")
	} else {
		assertUsageError(t, err, 400, "invalid_cursor")
	}

	otherEpoch, err := usageForControl(st, "epoch-b", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := otherEpoch.Query(ctx, control.UsagePageQuery{Query: first.ResolvedQuery, Limit: 1, Cursor: *first.NextCursor}); err == nil {
		t.Fatal("previous epoch cursor accepted")
	} else {
		assertUsageError(t, err, 409, "usage_cursor_expired")
	}

	otherA, otherB := usageTodayQuery(), usageTodayQuery()
	otherA.Provider = store.UsageSelector{Mode: "other", Excluded: []string{"b", "a"}}
	otherB.Provider = store.UsageSelector{Mode: "other", Excluded: []string{"a", "b"}}
	canonicalA, err := api.Summary(ctx, otherA)
	if err != nil {
		t.Fatal(err)
	}
	canonicalB, err := api.Summary(ctx, otherB)
	if err != nil {
		t.Fatal(err)
	}
	if canonicalA.QueryIdentity != canonicalB.QueryIdentity {
		t.Fatalf("excluded-key order changed identity: %q %q", canonicalA.QueryIdentity, canonicalB.QueryIdentity)
	}

	st2, err := openFixtureStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	now2 := time.UnixMilli(3000)
	api2, err := usageForControl(st2, "epoch-a", func() time.Time { return now2 })
	if err != nil {
		t.Fatal(err)
	}
	exactID := usageTestStart(t, st2, 9, 1000)
	usageTestComplete(t, st2, exactID, 1000, 1800, 200)
	custom := usageTodayQuery()
	custom.Time = store.UsageTimeSelection{Kind: "custom", Timezone: "UTC", From: time.UnixMilli(1000).UTC().Format(time.RFC3339Nano), To: time.UnixMilli(2000).UTC().Format(time.RFC3339Nano)}
	exactPage, err := api2.Query(ctx, control.UsagePageQuery{Query: custom, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(exactPage.Items) != 1 || exactPage.Items[0].LogicalElapsedMS == nil || *exactPage.Items[0].LogicalElapsedMS != 800 || exactPage.Items[0].Request.DurationMS == nil || *exactPage.Items[0].Request.DurationMS != 200 {
		t.Fatalf("legacy duration reused: %+v", exactPage.Items)
	}
}

func TestUsagePageByteShrinkAndCursor(t *testing.T) {
	api, st, now := usageControlFixture(t)
	ctx := context.Background()
	for i := 0; i < 100; i++ {
		started := now.Add(-2 * time.Hour).Add(time.Duration(i) * time.Second).UnixMilli()
		id := usageTestStart(t, st, 1000+i, started)
		usageTestComplete(t, st, id, started, started+800, 200)
	}
	summary, err := api.Summary(ctx, usageTodayQuery())
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool, 100)
	cursor := ""
	pages := 0
	for {
		page, err := api.Query(ctx, control.UsagePageQuery{Query: summary.ResolvedQuery, Limit: 100, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		pages++
		raw, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > control.MaxUsageResponseBytes {
			t.Fatalf("page %d = %d bytes", pages, len(raw))
		}
		if len(page.Items) > 100 {
			t.Fatalf("page %d has %d items", pages, len(page.Items))
		}
		for _, row := range page.Items {
			if seen[row.Request.RequestID] {
				t.Fatalf("duplicate pagination for %s", row.Request.RequestID)
			}
			seen[row.Request.RequestID] = true
		}
		if page.NextCursor == nil {
			break
		}
		cursor = *page.NextCursor
	}
	if len(seen) != 100 {
		t.Fatalf("pagination returned %d rows, want 100", len(seen))
	}
	t.Logf("reduced pagination used %d pages for 100 rows", pages)
	if pages < 2 {
		t.Fatalf("expected a reduced page to continue, got %d page(s)", pages)
	}

	source := usageTestSource{}
	handler := control.WithUsage(control.NewHandler(source, "usage-test-token", "127.0.0.1:8788"), api)
	body, err := json.Marshal(control.UsagePageQuery{Query: summary.ResolvedQuery, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8788"+control.UsageQueryPath, strings.NewReader(string(body)))
	req.RequestURI = control.UsageQueryPath
	req.Header.Set("Authorization", "Bearer usage-test-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.Len() > control.MaxUsageResponseBytes {
		t.Fatalf("HTTP page status=%d bytes=%d body=%s", rec.Code, rec.Body.Len(), rec.Body.String())
	}
	var transported control.UsageRequestPage
	if err := json.Unmarshal(rec.Body.Bytes(), &transported); err != nil {
		t.Fatal(err)
	}
	if len(transported.Items) >= 100 || transported.NextCursor == nil {
		t.Fatalf("HTTP page was not reduced with a continuation: items=%d cursor=%v", len(transported.Items), transported.NextCursor)
	}
}

func usageTestAttemptChain(t *testing.T, st *store.Store, requestID string, attempts int, started int64) {
	t.Helper()
	ctx := context.Background()
	dispatch := true
	var last store.AttemptOutcome
	var finalUsage store.CompletionUsage
	for i := 1; i <= attempts; i++ {
		provider := fmt.Sprintf("chain-%d", i)
		if err := st.StartAttempt(ctx, store.AttemptStart{
			RequestID: requestID, Number: int64(i), ProviderID: provider, ModelID: "m",
			UpstreamModel: "m-upstream", ConfigRevision: strings.Repeat("b", 64),
			Reason: "initial", StartedAtMS: started + int64(i*100),
		}); err != nil {
			t.Fatal(err)
		}
		status, commit, upstream := "failed", "no", int64(503)
		usage := store.CompletionUsage{}
		if i == attempts {
			status, commit, upstream = "completed", "yes", 200
			prompt, cached, output := int64(10), int64(2), int64(5)
			state := "complete"
			usage = store.CompletionUsage{PromptTokens: &prompt, CachedTokens: &cached, OutputTokens: &output, State: &state}
			finalUsage = usage
		}
		last = store.AttemptOutcome{
			RequestID: requestID, Number: int64(i), FinishedAtMS: started + int64(i*100+50),
			Status: status, CommitState: commit, UpstreamStatus: &upstream,
			Usage: usage, DispatchStarted: &dispatch,
		}
		if err := st.FinishAttempt(ctx, last); err != nil {
			t.Fatal(err)
		}
	}
	finished := started + int64(attempts*100+100)
	provider, upstream := fmt.Sprintf("chain-%d", attempts), "m-upstream"
	statusOK := int64(200)
	if _, err := st.FinalizeFailover(ctx, store.FailoverFinalization{
		Completion: store.Completion{
			RequestID: requestID, FinishedAtMS: &finished, Status: "completed",
			CommitState: "yes", DispatchStarted: &dispatch, UpstreamStatus: &statusOK, Usage: finalUsage,
		},
		FinalAttempt: &last, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestUsageFiveAttemptPagePreviewBounded(t *testing.T) {
	api, st, now := usageControlFixture(t)
	ctx := context.Background()
	started := now.Add(-time.Hour).UnixMilli()
	id := usageTestStart(t, st, 501, started)
	usageTestAttemptChain(t, st, id, 5, started)

	page, err := api.Query(ctx, control.UsagePageQuery{Query: usageTodayQuery(), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("page items = %d, want 1", len(page.Items))
	}
	row := page.Items[0]
	if row.Request.AttemptCount != 5 {
		t.Fatalf("attempt_count = %d, want 5", row.Request.AttemptCount)
	}
	if len(row.MatchingUnits) != usageMatchingUnitsPreview {
		t.Fatalf("matching units = %d, want %d", len(row.MatchingUnits), usageMatchingUnitsPreview)
	}
	for i, unit := range row.MatchingUnits {
		if unit.Number == nil || *unit.Number != int64(i+1) {
			t.Fatalf("unit %d number = %v, want %d", i, unit.Number, i+1)
		}
	}
	metricValue := func(name string, metric store.UsageMetric, want float64) {
		t.Helper()
		if metric.Value == nil || *metric.Value != want {
			t.Fatalf("%s = %v, want %v", name, metric.Value, want)
		}
	}
	metricValue("logical requests", row.Metrics.LogicalRequests, 1)
	metricValue("completed", row.Metrics.Completed, 1)
	metricValue("dispatch confirmed", row.Metrics.DispatchConfirmed, 5)
	metricValue("attempt failed", row.Metrics.AttemptFailed, 4)
	metricValue("retry succeeded", row.Metrics.RetrySucceeded, 1)
	metricValue("known tokens", row.Metrics.KnownTokens, 15)
}

func TestUsageMatchingUnitsPreviewBounded(t *testing.T) {
	const total = 1041
	provider := strings.Repeat("p", 64)
	model := strings.Repeat("m", 64)
	upstream := strings.Repeat("u", 256)
	dispatch := true
	units := make([]store.UsageUnitView, total)
	for i := range units {
		number := int64(i + 1)
		units[i] = store.UsageUnitView{
			Number: &number, Provider: &provider, Model: &model, UpstreamModel: &upstream,
			DispatchStarted: &dispatch, EvidenceSource: "observed",
		}
	}
	confirmed := float64(total)
	data := store.UsagePage{Items: []store.UsageRow{{
		Request: store.TurnRequestRecord{
			RequestID: strings.Repeat("a", 32), AttemptCount: total,
			FailoverState: "used", Status: "completed",
		},
		MatchingUnits: units,
		Metrics:       store.UsageMetrics{DispatchConfirmed: store.UsageMetric{Value: &confirmed, Availability: "available"}},
	}}}
	full, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(full) <= control.MaxUsageResponseBytes {
		t.Fatalf("fixture row = %d bytes, want above the page budget", len(full))
	}

	page := usagePageFromMeta(control.UsageMeta{}, data)
	if len(page.Items) != 1 {
		t.Fatalf("page items = %d, want 1", len(page.Items))
	}
	row := page.Items[0]
	if len(row.MatchingUnits) != usageMatchingUnitsPreview {
		t.Fatalf("matching units = %d, want %d", len(row.MatchingUnits), usageMatchingUnitsPreview)
	}
	for i, unit := range row.MatchingUnits {
		if unit.Number == nil || *unit.Number != int64(i+1) {
			t.Fatalf("unit %d number = %v, want %d", i, unit.Number, i+1)
		}
	}
	if row.Metrics.DispatchConfirmed.Value == nil || *row.Metrics.DispatchConfirmed.Value != confirmed {
		t.Fatalf("row metrics changed: %+v", row.Metrics.DispatchConfirmed)
	}
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > control.MaxUsageResponseBytes {
		t.Fatalf("bounded page = %d bytes, want at most %d", len(raw), control.MaxUsageResponseBytes)
	}
}

type usageTestSource struct{}

func (usageTestSource) Latest(context.Context) (control.Snapshot, error) {
	return control.Snapshot{}, nil
}

func TestUsageRecoveredPagePreservesUnknownEvidence(t *testing.T) {
	api, st, now := usageControlFixture(t)
	ctx := context.Background()
	started := now.Add(-time.Hour).UnixMilli()
	id := usageTestStart(t, st, 77, started)
	if err := st.StartAttempt(ctx, store.AttemptStart{RequestID: id, Number: 1, ProviderID: "a", ModelID: "m", UpstreamModel: "m-upstream", ConfigRevision: strings.Repeat("b", 64), Reason: "initial", StartedAtMS: started}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	page, err := api.Query(ctx, control.UsagePageQuery{Query: usageTodayQuery(), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("recovered page = %+v", page)
	}
	row := page.Items[0]
	if row.Request.Status != "interrupted" || row.Request.FinishedAt != nil {
		t.Fatalf("recovered request projection changed: %+v", row.Request)
	}
	if row.LogicalElapsedMS != nil || row.LogicalElapsedAvailability != store.UsageAvailability("unknown") {
		t.Fatalf("recovery became a finish: %+v", row)
	}
	if len(row.MatchingUnits) != 1 || row.MatchingUnits[0].DispatchStarted != nil || row.MatchingUnits[0].EvidenceSource != "unknown" {
		t.Fatalf("recovered unit evidence changed: %+v", row.MatchingUnits)
	}
}

func TestUsageOldHistoryUnchanged(t *testing.T) {
	st, api := historyControlFixture(t)
	ctx := context.Background()
	started := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC).UnixMilli() - 1000
	finished, duration := started+800, int64(200)
	dispatch := true
	if err := st.StartAttempt(ctx, store.AttemptStart{RequestID: fmt.Sprintf("%032x", 1), Number: 1, ProviderID: "b", ModelID: "m", UpstreamModel: "m", ConfigRevision: strings.Repeat("b", 64), Reason: "initial", StartedAtMS: started}); err != nil {
		t.Fatal(err)
	}
	usageState := "complete"
	prompt, cached, output := int64(20), int64(5), int64(8)
	upstreamStatus, ttft := int64(200), int64(100)
	out := store.AttemptOutcome{RequestID: fmt.Sprintf("%032x", 1), Number: 1, FinishedAtMS: finished, Status: "completed", CommitState: "yes", UpstreamStatus: &upstreamStatus, TTFTMS: &ttft, Usage: store.CompletionUsage{PromptTokens: &prompt, CachedTokens: &cached, OutputTokens: &output, State: &usageState}, DispatchStarted: &dispatch}
	provider, upstream := "b", "m"
	if _, err := st.FinalizeFailover(ctx, store.FailoverFinalization{
		Completion:        store.Completion{RequestID: fmt.Sprintf("%032x", 1), FinishedAtMS: &finished, DurationMS: &duration, Status: "completed", CommitState: "yes", DispatchStarted: &dispatch, Usage: out.Usage},
		FinalAttempt:      &out,
		EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used",
	}); err != nil {
		t.Fatal(err)
	}

	page, err := api.Query(ctx, control.HistoryQuery{Limit: 10, Provider: "a"})
	if err != nil {
		t.Fatal(err)
	}
	var listed *control.RoutingRequest
	for i := range page.Items {
		if page.Items[i].RequestID == fmt.Sprintf("%032x", 1) {
			listed = &page.Items[i]
		}
	}
	if listed == nil {
		t.Fatalf("old provider filter lost the admitted request: %+v", page.Items)
	}
	if listed.Provider != "a" || listed.EffectiveProvider == nil || *listed.EffectiveProvider != "b" || listed.DurationMS == nil || *listed.DurationMS != 200 {
		t.Fatalf("old history provider/duration changed: %+v", listed)
	}
	rawList, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	var listFields map[string]json.RawMessage
	if err := json.Unmarshal(rawList, &listFields); err != nil {
		t.Fatal(err)
	}
	if _, exists := listFields["dispatch_started"]; exists {
		t.Fatal("RoutingRequest snapshot was widened with dispatch_started")
	}

	detail, err := api.Detail(ctx, fmt.Sprintf("%032x", 1))
	if err != nil {
		t.Fatal(err)
	}
	if detail.Request.DurationMS == nil || *detail.Request.DurationMS != 200 || detail.Request.Provider != "a" || detail.DispatchStarted == nil || !*detail.DispatchStarted {
		t.Fatalf("detail duration/provider/dispatch changed: %+v", detail)
	}
	if len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "b" || detail.Attempts[0].DispatchStarted == nil || !*detail.Attempts[0].DispatchStarted {
		t.Fatalf("attempt projection changed: %+v", detail.Attempts)
	}
	rawDetail, err := json.Marshal(detail)
	if err != nil {
		t.Fatal(err)
	}
	var detailFields map[string]json.RawMessage
	if err := json.Unmarshal(rawDetail, &detailFields); err != nil {
		t.Fatal(err)
	}
	if string(detailFields["dispatch_started"]) != "true" {
		t.Fatalf("parent dispatch_started = %s", detailFields["dispatch_started"])
	}

	if err := st.StartAttempt(ctx, store.AttemptStart{RequestID: fmt.Sprintf("%032x", 2), Number: 1, ProviderID: "a", ModelID: "m", UpstreamModel: "m", ConfigRevision: strings.Repeat("b", 64), Reason: "initial", StartedAtMS: started}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	recovered, err := api.Detail(ctx, fmt.Sprintf("%032x", 2))
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Request.Status != "interrupted" || recovered.Request.FinishedAt != nil || recovered.DispatchStarted != nil {
		t.Fatalf("recovered parent evidence changed: %+v", recovered)
	}
	if len(recovered.Attempts) != 1 || recovered.Attempts[0].DispatchStarted != nil || recovered.Attempts[0].FinishedAtMS != nil {
		t.Fatalf("recovered attempt evidence changed: %+v", recovered.Attempts)
	}
	rawRecovered, err := json.Marshal(recovered)
	if err != nil {
		t.Fatal(err)
	}
	var recoveredFields map[string]json.RawMessage
	if err := json.Unmarshal(rawRecovered, &recoveredFields); err != nil {
		t.Fatal(err)
	}
	if string(recoveredFields["dispatch_started"]) != "null" {
		t.Fatalf("recovered parent dispatch_started = %s", recoveredFields["dispatch_started"])
	}
	var recoveredAttempts []map[string]json.RawMessage
	if err := json.Unmarshal(recoveredFields["attempts"], &recoveredAttempts); err != nil || len(recoveredAttempts) != 1 {
		t.Fatal(err)
	}
	if string(recoveredAttempts[0]["dispatch_started"]) != "null" {
		t.Fatalf("recovered attempt dispatch_started = %s", recoveredAttempts[0]["dispatch_started"])
	}
}

func assertUsageError(t *testing.T, err error, status int, code string) {
	t.Helper()
	var configError *control.ConfigError
	if !errors.As(err, &configError) || configError.Status != status || configError.Code != code {
		t.Fatalf("error = %#v, want status %d code %q", err, status, code)
	}
}
