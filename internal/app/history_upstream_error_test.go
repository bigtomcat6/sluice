package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"sluice/internal/control"
	"sluice/internal/store"
)

func historyDetailRequestBody(id string) control.RoutingRequest {
	return control.RoutingRequest{RequestID: id, Model: "m", Provider: "a", UpstreamModel: "m", StartedAt: "2026-10-28T00:00:00Z", SelectionGeneration: "1"}
}

// The message is attached only to the matching attempt and is written as a
// normal JSON string, so quotes, backslashes and non-ASCII survive a round trip
// within the existing detail bound.
func TestHistoryDetailAttachesUpstreamErrorToAttempt(t *testing.T) {
	st, api := historyControlFixture(t)
	ctx := context.Background()
	id := fmt.Sprintf("%032x", 1)
	at := int64(1793145599000)
	for n := int64(1); n <= 2; n++ {
		if err := st.StartAttempt(ctx, store.AttemptStart{RequestID: id, Number: n, ProviderID: fmt.Sprintf("p%d", n), ModelID: "m", UpstreamModel: "m", ConfigRevision: strings.Repeat("b", 64), Reason: "initial", StartedAtMS: at}); err != nil {
			t.Fatal(err)
		}
		status := "failed"
		if n == 2 {
			status = "completed"
		}
		if err := st.FinishAttempt(ctx, store.AttemptOutcome{RequestID: id, Number: n, FinishedAtMS: at + 100, Status: status, CommitState: "no"}); err != nil {
			t.Fatal(err)
		}
	}
	message := `quota "exceeded" \ path — ünïcode`
	if !st.RecordUpstreamFailure(id, 1, store.UpstreamFailure{Message: message, Truncated: true}) {
		t.Fatal("record rejected")
	}
	detail, err := api.Detail(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Attempts) != 2 {
		t.Fatalf("attempts = %d", len(detail.Attempts))
	}
	first := detail.Attempts[0].UpstreamError
	if first == nil || first.Message != message || !first.Truncated {
		t.Fatalf("attempt 1 upstream_error = %+v", first)
	}
	if detail.Attempts[1].UpstreamError != nil {
		t.Fatalf("attempt 2 upstream_error = %+v", detail.Attempts[1].UpstreamError)
	}
	raw, err := json.Marshal(detail)
	if err != nil || len(raw) > control.MaxHistoryDetailBytes {
		t.Fatalf("detail bytes = %d err = %v", len(raw), err)
	}
	if !bytes.Contains(raw, []byte(`"upstream_error":{"message":"quota \"exceeded\" \\ path`)) {
		t.Fatalf("escaped message missing: %s", raw)
	}
	var decoded control.HistoryDetail
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.Attempts[0].UpstreamError == nil || decoded.Attempts[0].UpstreamError.Message != message {
		t.Fatalf("round trip = %+v err = %v", decoded.Attempts[0].UpstreamError, err)
	}
}

func mustHistoryDetailJSON(t *testing.T, detail control.HistoryDetail) []byte {
	t.Helper()
	raw, err := json.Marshal(detail)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// padDetailTo grows one unrelated string field until the encoded detail is
// exactly size bytes. The large detail budget makes incremental appends
// quadratic, so budget fixtures pad in one step instead.
func padDetailTo(t *testing.T, detail control.HistoryDetail, size int) control.HistoryDetail {
	t.Helper()
	base := len(mustHistoryDetailJSON(t, detail))
	if base > size {
		t.Fatalf("detail already %d bytes, want <= %d", base, size)
	}
	detail.Request.UpstreamModel += strings.Repeat("x", size-base)
	return detail
}

func withoutUpstreamErrors(detail control.HistoryDetail) control.HistoryDetail {
	for i := range detail.Attempts {
		detail.Attempts[i].UpstreamError = nil
	}
	return detail
}

// The budget applies to the final JSON, including string escapes. The newest
// attempts keep their message first and only the additive field is dropped.
func TestHistoryDetailUpstreamErrorBudgetKeepsNewest(t *testing.T) {
	detail := control.HistoryDetail{
		Request:      historyDetailRequestBody(fmt.Sprintf("%032x", 1)),
		Attempts:     []control.HistoryAttempt{{Number: 1}, {Number: 2}, {Number: 3}, {Number: 4}},
		AttemptUsage: &control.AttemptUsageTotal{},
	}
	const messageBytes = store.MaxUpstreamFailureMessageBytes
	message := &control.HistoryUpstreamError{Message: strings.Repeat("x", messageBytes), Truncated: true}
	withOne := detail
	withOne.Attempts = append([]control.HistoryAttempt(nil), detail.Attempts...)
	withOne.Attempts[0].UpstreamError = message
	messageJSONBytes := len(mustHistoryDetailJSON(t, withOne)) - len(mustHistoryDetailJSON(t, detail))
	// Fill unrelated facts so exactly three messages fit. The exact byte
	// budget, not the skip bound, decides which oldest messages are dropped.
	target := control.MaxHistoryDetailBytes - 3*messageJSONBytes - 1
	baseline := mustHistoryDetailJSON(t, detail)
	if target <= len(baseline) {
		t.Fatalf("baseline %d exceeds target %d", len(baseline), target)
	}
	detail.Request.UpstreamModel += strings.Repeat("x", target-len(baseline))
	for i := range detail.Attempts {
		detail.Attempts[i].UpstreamError = message
	}
	fitted, ok := fitDetailUpstreamErrors(detail)
	if !ok {
		t.Fatal("over-budget additive fields were not trimmed")
	}
	if raw := mustHistoryDetailJSON(t, fitted); len(raw) > control.MaxHistoryDetailBytes {
		t.Fatalf("fitted detail = %d bytes", len(raw))
	}
	kept := 0
	for _, attempt := range fitted.Attempts {
		if attempt.UpstreamError != nil {
			kept++
		}
	}
	if kept == 0 || kept == len(fitted.Attempts) {
		t.Fatalf("kept = %d, want a strict suffix of the attempts", kept)
	}
	for i := 0; i < len(fitted.Attempts)-kept; i++ {
		if fitted.Attempts[i].UpstreamError != nil {
			t.Fatalf("attempt %d kept its message while a newer one was dropped", i+1)
		}
	}
	for i := len(fitted.Attempts) - kept; i < len(fitted.Attempts); i++ {
		if fitted.Attempts[i].UpstreamError == nil {
			t.Fatalf("attempt %d lost its message before older ones", i+1)
		}
	}
	// Every non-additive fact is byte-identical to the untrimmed detail.
	if before, after := mustHistoryDetailJSON(t, withoutUpstreamErrors(detail)), mustHistoryDetailJSON(t, withoutUpstreamErrors(fitted)); !bytes.Equal(before, after) {
		t.Fatal("trimming changed existing detail facts")
	}
}

func TestHistoryDetailOmitsAllocationThatCannotFit(t *testing.T) {
	message := &control.HistoryUpstreamError{Message: "small failure message"}
	detail := control.HistoryDetail{
		Request:  historyDetailRequestBody(fmt.Sprintf("%032x", 1)),
		Attempts: []control.HistoryAttempt{{Number: 1, UpstreamError: message}},
	}
	detail.Request.UpstreamModel = strings.Repeat("x", control.MaxHistoryDetailBytes-len(mustHistoryDetailJSON(t, detail))-16)
	detail.Request.Allocation = &control.AllocationObservation{Scope: "legacy", State: "unassigned", Reason: "initial"}
	fitted, ok := fitDetailUpstreamErrors(detail)
	if !ok || fitted.Request.Allocation != nil || len(fitted.Attempts) != 1 || fitted.Attempts[0].UpstreamError != message {
		t.Fatal("large allocation obscured unrelated history")
	}
}

func TestBufferedUpstreamFailureMessagesHaveIndependentByteBudget(t *testing.T) {
	ctx := withFailureMessageGuard(context.Background(), "", nil)
	d := &Dispatcher{store: &store.Store{}}
	text := strings.Repeat("x", 64<<10)
	for number := int64(1); number <= 8; number++ {
		d.recordUpstreamFailure(ctx, store.AttemptOutcome{Number: number, Status: "failed"}, "", text)
	}
	guard := failureMessageGuardFromContext(ctx)
	if len(guard.pending) != 4 || guard.pendingBytes != 256<<10 {
		t.Fatalf("buffered %d messages, %d bytes", len(guard.pending), guard.pendingBytes)
	}
}

func TestHistoryDetailUpstreamErrorBudgetFailsClosed(t *testing.T) {
	detail := control.HistoryDetail{Request: historyDetailRequestBody(fmt.Sprintf("%032x", 1)), Attempts: []control.HistoryAttempt{{Number: 1}}}
	detail = padDetailTo(t, detail, control.MaxHistoryDetailBytes+1)
	detail.Attempts[0].UpstreamError = &control.HistoryUpstreamError{Message: "boom"}
	if _, ok := fitDetailUpstreamErrors(detail); ok {
		t.Fatal("detail over budget without the additive field was accepted")
	}
}

func TestHistoryDetailUpstreamErrorBudgetCountsJSONEscapes(t *testing.T) {
	detail := control.HistoryDetail{
		Request:  historyDetailRequestBody(fmt.Sprintf("%032x", 1)),
		Attempts: []control.HistoryAttempt{{Number: 1}, {Number: 2}},
	}
	// Each '<' becomes six JSON bytes even though the cache holds 2048.
	message := &control.HistoryUpstreamError{Message: strings.Repeat("<", store.MaxUpstreamFailureMessageBytes)}
	withOne := detail
	withOne.Attempts = append([]control.HistoryAttempt(nil), detail.Attempts...)
	withOne.Attempts[0].UpstreamError = message
	messageJSONBytes := len(mustHistoryDetailJSON(t, withOne)) - len(mustHistoryDetailJSON(t, detail))
	detail = padDetailTo(t, detail, control.MaxHistoryDetailBytes-messageJSONBytes-1)
	for i := range detail.Attempts {
		detail.Attempts[i].UpstreamError = message
	}
	if len(mustHistoryDetailJSON(t, detail)) <= control.MaxHistoryDetailBytes {
		t.Fatal("fixture did not exceed the serialized detail budget")
	}
	fitted, ok := fitDetailUpstreamErrors(detail)
	if !ok || len(mustHistoryDetailJSON(t, fitted)) > control.MaxHistoryDetailBytes {
		t.Fatal("escaped detail did not fit")
	}
	if fitted.Attempts[0].UpstreamError != nil || fitted.Attempts[1].UpstreamError == nil {
		t.Fatal("escaped budget did not preserve only the newest message")
	}
}
