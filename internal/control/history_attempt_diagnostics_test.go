package control

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/store"
)

// A route with the explicit unlimited policy may record six real sends. Failure
// diagnostics remain a separate optional projection capped at five records
// (attempt 0 plus attempts 1-4). The two additive shapes must coexist: the
// six-attempt history is authoritative and is never truncated to the smaller
// diagnostics bound, and the diagnostics keep their own published ceiling.
func TestHistoryDetailSixAttemptsWithFiveDiagnosticRecords(t *testing.T) {
	attempts := make([]HistoryAttempt, 6)
	for i := range attempts {
		attempts[i] = HistoryAttempt{
			Number:         int64(i + 1),
			Provider:       fmt.Sprintf("p%d", i+1),
			Model:          "m",
			UpstreamModel:  "m",
			ConfigRevision: strings.Repeat("b", 64),
			Reason:         "initial",
			StartedAtMS:    1,
			Status:         "failed",
			CommitState:    "no",
		}
	}
	// Five is the published ceiling (attempt 0 plus attempts 1-4). The producer
	// only emits applicable records, so a real six-attempt request normally has
	// fewer; this fixture keeps both additive bounds at their maximum to prove
	// neither one truncates the other.
	records := make([]HistoryDiagnostic, 5)
	for i := range records {
		records[i] = HistoryDiagnostic{
			AttemptNo:    i,
			Stage:        "dispatch",
			Reason:       "connect",
			Source:       "router",
			ObservedAtMS: 1,
		}
	}
	records[0].Stage = "prehistory"
	records[0].Reason = "http"
	detail := HistoryDetail{
		Request:     RoutingRequest{AttemptCount: 6, FailoverState: "used"},
		Decision:    store.DecisionTrace{},
		Attempts:    attempts,
		Skips:       []store.FailoverSkip{},
		Diagnostics: &HistoryDiagnostics{State: "partial", Records: records},
	}

	handler := WithHistory(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), HistoryAPI{
		Detail: func(context.Context, string) (HistoryDetail, error) { return detail, nil },
	})
	request := httptest.NewRequest(http.MethodGet, testBaseURL+"/api/v3/history/requests/"+strings.Repeat("a", 32), nil)
	request.RequestURI = request.URL.RequestURI()
	request.Header.Set("Authorization", "Bearer "+testToken)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", response.Code, response.Body.String())
	}

	var wire HistoryDetail
	if err := json.Unmarshal(response.Body.Bytes(), &wire); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(wire.Attempts) != 6 {
		t.Fatalf("wire attempts=%d, want 6", len(wire.Attempts))
	}
	for i, attempt := range wire.Attempts {
		if attempt.Number != int64(i+1) {
			t.Fatalf("wire attempt %d number=%d", i, attempt.Number)
		}
	}
	if wire.Request.AttemptCount != 6 {
		t.Fatalf("wire attempt_count=%d, want 6", wire.Request.AttemptCount)
	}
	if wire.Diagnostics == nil || wire.Diagnostics.State != "partial" || len(wire.Diagnostics.Records) != 5 {
		t.Fatalf("wire diagnostics=%+v, want partial/5", wire.Diagnostics)
	}
}
