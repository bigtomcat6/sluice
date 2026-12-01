package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"sluice/internal/control"
	"sluice/internal/store"
)

func TestHistoryDetailFourAttemptsSixteenSkips(t *testing.T) {
	st, api := historyControlFixture(t)
	ctx := context.Background()
	id := fmt.Sprintf("%032x", 1)
	at := int64(1793145599000)
	for i := 0; i < 16; i++ {
		if err := st.RecordFailoverSkip(ctx, id, fmt.Sprintf("skip%d", i), store.SkipReasonCooling, ptrInt64(at+30000)); err != nil {
			t.Fatal(err)
		}
	}
	for i := int64(1); i <= 4; i++ {
		if err := st.StartAttempt(ctx, store.AttemptStart{RequestID: id, Number: i, ProviderID: fmt.Sprintf("p%d", i), ModelID: "m", UpstreamModel: "m", ConfigRevision: strings.Repeat("b", 64), Reason: "initial", StartedAtMS: at}); err != nil {
			t.Fatal(err)
		}
		out := store.AttemptOutcome{RequestID: id, Number: i, FinishedAtMS: at + 100, Status: "failed", CommitState: "no"}
		if err := st.FinishAttempt(ctx, out); err != nil {
			t.Fatal(err)
		}
	}
	h := control.WithHistory(control.NewHandler(task6ControlSource{}, "control-token", "127.0.0.1:8788"), api)
	w := task6ControlRequest(h, "GET", "/api/v3/history/requests/"+id, "")
	var detail control.HistoryDetail
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &detail) != nil || len(detail.Attempts) != 4 || len(detail.Skips) != 16 || w.Body.Len() > control.MaxHistoryDetailBytes {
		t.Fatal("history detail must retain four attempts and sixteen skips within 64 KiB")
	}
}
