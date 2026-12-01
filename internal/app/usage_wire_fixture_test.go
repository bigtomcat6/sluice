package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// The checked-in fixture is an actual Core summary response captured from this
// deterministic store state. Rust and TypeScript consume the same bytes, so a
// Go-only change that makes a decodable response undecodable fails here first.
func TestUsageSummaryGoWireFixtureMatchesCurrentCore(t *testing.T) {
	api, st, now := usageControlFixture(t)
	started := now.Add(-time.Minute).UnixMilli()
	id := usageTestStart(t, st, 1, started)
	usageTestComplete(t, st, id, started, started+800, 200)
	summary, err := api.Summary(context.Background(), usageTodayQuery())
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "tests", "fixtures", "usage", "go-summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	var gotValue, wantValue any
	if err := json.Unmarshal(got, &gotValue); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &wantValue); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("usage summary fixture drifted from the current Core response:\n%s", got)
	}
}
