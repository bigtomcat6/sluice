package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/store"
)

func recencyHash(label string) string {
	sum := sha256.Sum256([]byte(label))
	return hex.EncodeToString(sum[:])
}

func recencyID(label string) string { return recencyHash(label)[:32] }

func recencyStart(t *testing.T, st *store.Store, label, provider, model string, at int64) {
	t.Helper()
	if err := st.StartTurn(context.Background(), store.TurnStartInput{
		RequestID: recencyID(label),
		Binding: store.TurnBinding{
			SessionHash: recencyHash(label), EndpointID: "build", ProviderID: provider, ModelID: model,
			CreatedAtMS: at, LastActivityAtMS: at,
		},
		UpstreamModel: "vendor/model", ConfigRevision: strings.Repeat("b", 64), TurnKind: "new_turn", Decision: "new_session",
		SelectionGeneration: 1, StartedAtMS: at,
	}); err != nil {
		t.Fatal(err)
	}
}

func recencyComplete(t *testing.T, st *store.Store, label, status string, at int64) {
	t.Helper()
	finished := at + 1
	if err := st.Complete(context.Background(), store.Completion{RequestID: recencyID(label), FinishedAtMS: &finished, Status: status, CommitState: "no"}); err != nil {
		t.Fatal(err)
	}
}

func recencyAttempt(t *testing.T, st *store.Store, label, parentProvider, parentModel, provider, model string, parentAt, attemptAt int64, status string) {
	t.Helper()
	recencyStart(t, st, label, parentProvider, parentModel, parentAt)
	if err := st.StartAttempt(context.Background(), store.AttemptStart{
		RequestID: recencyID(label), Number: 1, ProviderID: provider, ModelID: model,
		UpstreamModel: "vendor/model", ConfigRevision: strings.Repeat("b", 64), StartedAtMS: attemptAt, Reason: "initial",
	}); err != nil {
		t.Fatal(err)
	}
	finished := attemptAt + 1
	if err := st.FinishAttempt(context.Background(), store.AttemptOutcome{RequestID: recencyID(label), Number: 1, FinishedAtMS: finished, Status: status, CommitState: "no"}); err != nil {
		t.Fatal(err)
	}
	recencyComplete(t, st, label, status, parentAt+2)
}

func TestProviderRecencyFiltersRemovedAndTruncates(t *testing.T) {
	f := newSelectionPinFixture(t, nil)
	ctx := context.Background()

	// Two completed attempt rows for live model/provider pairs, one completed
	// legacy row, one live pair unused by any endpoint, and completed rows whose
	// provider or model no longer exists. The failed attempt must not replace
	// the older completed attempt for the same pair.
	recencyStart(t, f.store, "legacy", "fake", "large", 1000)
	recencyComplete(t, f.store, "legacy", "completed", 1000)
	recencyAttempt(t, f.store, "attempt-live", "fake", "large", "other", "large", 1500, 2000, "completed")
	recencyAttempt(t, f.store, "attempt-unrouted", "fake", "small", "small-only", "small", 2500, 3000, "completed")
	recencyAttempt(t, f.store, "attempt-removed-provider", "fake", "large", "gone", "large", 3500, 4000, "completed")
	recencyAttempt(t, f.store, "attempt-removed-model", "fake", "removed", "fake", "removed", 4500, 5000, "completed")
	recencyAttempt(t, f.store, "attempt-failed", "fake", "large", "other", "large", 5500, 6000, "failed")

	reader := providerRecencyForControl(f.store, f.runtime, 10)
	result, err := reader(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.OldestRecordAt == nil || *result.OldestRecordAt != time.UnixMilli(1000).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("oldest=%v", result.OldestRecordAt)
	}
	want := []control.ProviderRecencyItem{
		{Model: "small", Provider: "small-only", LastUsedAt: time.UnixMilli(3000).UTC().Format(time.RFC3339Nano)},
		{Model: "large", Provider: "other", LastUsedAt: time.UnixMilli(2000).UTC().Format(time.RFC3339Nano)},
		{Model: "large", Provider: "fake", LastUsedAt: time.UnixMilli(1000).UTC().Format(time.RFC3339Nano)},
	}
	if len(result.Items) != len(want) || result.Truncated {
		t.Fatalf("items=%+v truncated=%v", result.Items, result.Truncated)
	}
	for i := range want {
		if result.Items[i] != want[i] {
			t.Fatalf("item %d=%+v want=%+v", i, result.Items[i], want[i])
		}
	}

	limited, err := providerRecencyForControl(f.store, f.runtime, 2)(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !limited.Truncated || len(limited.Items) != 2 || limited.Items[0] != want[0] || limited.Items[1] != want[1] {
		t.Fatalf("limited items=%+v truncated=%v", limited.Items, limited.Truncated)
	}

	handler := control.WithProviderRecency(f.handler.(*control.Handler), providerRecencyForControl(f.store, f.runtime, 2))
	r := httptest.NewRequest(http.MethodGet, control.ProviderRecencyPath, nil)
	r.Host = "127.0.0.1:8788"
	r.Header.Set("Authorization", "Bearer "+selectionTestToken)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var wire struct {
		OldestRecordAt *string                       `json:"oldest_record_at"`
		Items          []control.ProviderRecencyItem `json:"items"`
		Truncated      bool                          `json:"truncated"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	if wire.OldestRecordAt == nil || len(wire.Items) != 2 || !wire.Truncated || wire.Items[0].Provider != "small-only" {
		t.Fatalf("wire=%+v", wire)
	}
	for _, private := range []string{"prompt", "token", "key", "credential"} {
		if strings.Contains(strings.ToLower(w.Body.String()), private) {
			t.Fatalf("private field %q leaked: %s", private, w.Body.String())
		}
	}
}

func TestProviderRecencyEmptyHasNullOldest(t *testing.T) {
	f := newSelectionPinFixture(t, nil)
	result, err := providerRecencyForControl(f.store, f.runtime, control.MaxProviderRecencyItems)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.OldestRecordAt != nil || result.Truncated || result.Items == nil || len(result.Items) != 0 {
		t.Fatalf("empty recency=%+v", result)
	}
	handler := control.WithProviderRecency(f.handler.(*control.Handler), providerRecencyForControl(f.store, f.runtime, control.MaxProviderRecencyItems))
	r := httptest.NewRequest(http.MethodGet, control.ProviderRecencyPath, nil)
	r.Host = "127.0.0.1:8788"
	r.Header.Set("Authorization", "Bearer "+selectionTestToken)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 200 || w.Body.String() != `{"oldest_record_at":null,"items":[],"truncated":false}` {
		t.Fatalf("empty wire status=%d body=%s", w.Code, w.Body.String())
	}
}
