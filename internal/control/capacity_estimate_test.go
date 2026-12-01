package control

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The exact fixed native opt-in for the additive capacity estimate. It is the
// wire contract the Rust transport sends on both snapshot endpoints.
const capacityEstimateHeader = "X-ModelRouter-Capacity-Estimate"

func TestCapacityEstimateHeaderContract(t *testing.T) {
	if CapacityEstimateHeader != capacityEstimateHeader || CapacityEstimateValue != "1" {
		t.Fatalf("capacity estimate opt-in = %q: %q", CapacityEstimateHeader, CapacityEstimateValue)
	}
}

func snapshotCapacityRate(t *testing.T, body []byte) map[string]json.RawMessage {
	t.Helper()
	var root struct {
		Capacity struct {
			Scopes []struct {
				Rates []map[string]json.RawMessage `json:"rates"`
			} `json:"scopes"`
		} `json:"capacity"`
	}
	if err := json.Unmarshal(body, &root); err != nil {
		t.Fatalf("snapshot body: %v", err)
	}
	if len(root.Capacity.Scopes) != 1 || len(root.Capacity.Scopes[0].Rates) != 2 {
		t.Fatalf("capacity shape = %+v", root.Capacity)
	}
	return root.Capacity.Scopes[0].Rates[1]
}

func requireLegacyEstimateShape(t *testing.T, rate map[string]json.RawMessage) {
	t.Helper()
	if string(rate["used"]) != "null" {
		t.Fatalf("legacy used = %s, want null", rate["used"])
	}
	if value, present := rate["estimated_used"]; present {
		t.Fatalf("legacy estimate = %s, want absent", value)
	}
}

func requireEstimatedRate(t *testing.T, rate map[string]json.RawMessage) {
	t.Helper()
	if string(rate["used"]) != "null" {
		t.Fatalf("opt-in used = %s, want null", rate["used"])
	}
	if value := string(rate["estimated_used"]); value != "8" {
		t.Fatalf("opt-in estimate = %s, want 8", value)
	}
}

func serveSnapshotHeader(t *testing.T, handler http.Handler, values []string) *httptest.ResponseRecorder {
	t.Helper()
	request := authorized(http.MethodGet, snapshotPath, testToken)
	for _, value := range values {
		request.Header.Add(capacityEstimateHeader, value)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("snapshot status = %d, body %s", recorder.Code, recorder.Body.String())
	}
	return recorder
}

func TestSnapshotCapacityEstimateRequiresFixedHeader(t *testing.T) {
	fixture := capacitySnapshotFixture()
	handler := NewHandler(staticSource{snap: fixture}, testToken, testHost)

	requireLegacyEstimateShape(t, snapshotCapacityRate(t, serveSnapshotHeader(t, handler, nil).Body.Bytes()))
	// A non-opted request must not mutate the cached rate rows that an opt-in
	// request or another subscriber still shares.
	if estimate := fixture.Capacity.Scopes[0].Rates[1].EstimatedUsed; estimate == nil || *estimate != 8 {
		t.Fatalf("legacy projection mutated the shared estimate: %v", estimate)
	}
	for name, values := range map[string][]string{
		"zero":      {"0"},
		"true":      {"true"},
		"empty":     {""},
		"duplicate": {"1", "1"},
	} {
		t.Run(name, func(t *testing.T) {
			requireLegacyEstimateShape(t, snapshotCapacityRate(t, serveSnapshotHeader(t, handler, values).Body.Bytes()))
		})
	}

	optIn := serveSnapshotHeader(t, handler, []string{"1"})
	requireEstimatedRate(t, snapshotCapacityRate(t, optIn.Body.Bytes()))
	if _, err := DecodeSnapshot(optIn.Body.Bytes(), fixture.CoreBuild); err != nil {
		t.Fatalf("opt-in snapshot is not decodable: %v", err)
	}
}

func openEventsHeader(t *testing.T, server *httptest.Server, values []string) *http.Response {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, server.URL+eventsPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+testToken)
	for _, value := range values {
		request.Header.Add(capacityEstimateHeader, value)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		t.Fatalf("events status = %d", response.StatusCode)
	}
	return response
}

func TestSSESnapshotCapacityEstimateRequiresFixedHeader(t *testing.T) {
	fixture := capacitySnapshotFixture()
	fixture.Sequence = "1"
	source := &mutableSource{}
	source.set(fixture)
	server := startSSE(t, source, 20*time.Millisecond, time.Second)

	legacy := openEventsHeader(t, server, nil)
	reader := bufio.NewReader(legacy.Body)
	event, data := readEvent(t, reader)
	if event != "snapshot" {
		t.Fatalf("legacy event = %q, want snapshot", event)
	}
	requireLegacyEstimateShape(t, snapshotCapacityRate(t, []byte(data)))
	// A later complete frame on the same non-opted connection keeps the legacy
	// shape too, without mutating the source rows.
	next := capacitySnapshotFixture()
	next.Sequence = "2"
	source.set(next)
	event, data = readEvent(t, reader)
	legacy.Body.Close()
	if event != "snapshot" {
		t.Fatalf("legacy second event = %q, want snapshot", event)
	}
	requireLegacyEstimateShape(t, snapshotCapacityRate(t, []byte(data)))
	if estimate := fixture.Capacity.Scopes[0].Rates[1].EstimatedUsed; estimate == nil || *estimate != 8 {
		t.Fatalf("legacy SSE frame mutated the shared estimate: %v", estimate)
	}

	optIn := openEventsHeader(t, server, []string{"1"})
	event, data = readEvent(t, bufio.NewReader(optIn.Body))
	optIn.Body.Close()
	if event != "snapshot" {
		t.Fatalf("opt-in event = %q, want snapshot", event)
	}
	requireEstimatedRate(t, snapshotCapacityRate(t, []byte(data)))
}
