package main

import (
	"reflect"
	"testing"
)

func TestRaceIsolatesCapacityWithoutSkippingCoverage(t *testing.T) {
	if !raceSupported() {
		t.Skip("native race toolchain unavailable")
	}
	steps, ok := stepsFor("race", false)
	if !ok {
		t.Fatal("race entry missing")
	}
	// This test pins the capacity process boundary: the isolated capacity test
	// runs in its own instrumented binary, and the aggregate internal step
	// skips it while still running every other internal test. The integration
	// step keeps the default entry on the same command as its unit, so the
	// anchored allowlist lives only in raceIntegrationTests (main.go) rather
	// than being duplicated here.
	want := []step{
		{name: "go-race-snapshot-capacity", required: true, args: []string{"go", "test", "-race", "./internal/app", "-run", "^TestHotSnapshotProducerTruncatesToBounds$", "-count=1"}},
		{name: "go-race-internal", required: true, args: []string{"go", "test", "-race", "-p=3", "-timeout=90m", "./internal/...", "-skip", "^TestHotSnapshotProducerTruncatesToBounds$", "-count=1"}},
		{name: "go-race-integration", required: true, args: raceIntegrationUnit().args},
	}
	if !reflect.DeepEqual(steps, want) {
		t.Fatalf("race coverage/process boundaries: %+v", steps)
	}
}
