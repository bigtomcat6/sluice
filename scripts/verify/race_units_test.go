package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestRaceUnitsForStableOrderAndDedupe pins the Python-facing inventory:
// capacity first, sorted internal IDs, integration last, IDs unique.
func TestRaceUnitsForStableOrderAndDedupe(t *testing.T) {
	units := raceUnitsFor([]string{
		"./internal/store",
		"internal/app",
		"internal/app",
		"internal/capacity",
	})
	want := []raceUnit{
		raceCapacityUnit(),
		raceInternalUnit("internal/app"),
		raceInternalUnit("internal/capacity"),
		raceInternalUnit("internal/store"),
		raceIntegrationUnit(),
	}
	if !reflect.DeepEqual(units, want) {
		t.Fatalf("race units = %+v, want %+v", units, want)
	}
	seen := map[string]bool{}
	for _, unit := range units {
		if seen[unit.ID] {
			t.Fatalf("duplicate race unit id %q", unit.ID)
		}
		seen[unit.ID] = true
	}
}

// TestRaceUnitCommandsMatchDefaultCoverage keeps the default three-phase race
// entry and the per-unit commands on the same packages, flags and test filters.
func TestRaceUnitCommandsMatchDefaultCoverage(t *testing.T) {
	if !raceSupported() {
		t.Skip("native race toolchain unavailable")
	}
	steps, ok := stepsFor("race", false)
	if !ok {
		t.Fatal("race entry is unknown")
	}
	if len(steps) != 3 {
		t.Fatalf("race steps = %+v, want the three default phases", steps)
	}

	capacity := raceCapacityUnit()
	if !reflect.DeepEqual(steps[0].args, capacity.args) {
		t.Fatalf("capacity step args = %q, unit args = %q", steps[0].args, capacity.args)
	}
	if !containsAll(capacity.args, "-race", raceCapacityPackage, "-run", "^"+capacityTest+"$", "-count=1") {
		t.Fatalf("capacity unit lost its isolated process/filter: %q", capacity.args)
	}

	if !reflect.DeepEqual(steps[1].args, raceInternalArgs(raceInternalPattern)) {
		t.Fatalf("internal step args = %q", steps[1].args)
	}
	if !containsAll(steps[1].args, "-race", "-p=3", "-timeout="+raceInternalTimeout, raceInternalPattern, "-skip", "^"+capacityTest+"$", "-count=1") {
		t.Fatalf("internal step lost its existing constraints: %q", steps[1].args)
	}

	integration := raceIntegrationUnit()
	if !reflect.DeepEqual(steps[2].args, integration.args) {
		t.Fatalf("integration step args = %q, unit args = %q", steps[2].args, integration.args)
	}

	units := raceUnitsFor([]string{"internal/app", "internal/store"})
	if units[0].ID != raceCapacityUnitID || units[len(units)-1].ID != raceIntegrationUnitID {
		t.Fatalf("inventory boundaries = %+v", units)
	}
	for _, unit := range units[1 : len(units)-1] {
		want := raceInternalArgs("./" + unit.ID)
		if !reflect.DeepEqual(unit.args, want) {
			t.Fatalf("unit %q args = %q, want %q", unit.ID, unit.args, want)
		}
		if !containsAll(unit.args, "-race", "-p=3", "-timeout="+raceInternalTimeout, "-skip", "^"+capacityTest+"$", "-count=1") {
			t.Fatalf("unit %q lost internal race constraints: %q", unit.ID, unit.args)
		}
		if !strings.HasPrefix(unit.Package, "./internal/") {
			t.Fatalf("unit %q package = %q, want an internal package", unit.ID, unit.Package)
		}
	}
}

// TestRaceIntegrationAllowlistIsAnchoredAndReal keeps the narrowed integration
// phase honest: every selected name must be an exact top-level test in
// tests/integration, the pattern must anchor both ends, and the known excluded
// cases must never be admitted.
func TestRaceIntegrationAllowlistIsAnchoredAndReal(t *testing.T) {
	// Pin the reviewed four-test set. Adding or removing a name is a timing
	// and scope decision, so it must update this expectation deliberately.
	want := []string{
		"TestC2HTTPConcurrentPutAndModelConflict",
		"TestHistoryConcurrentReadersAndWriters",
		"TestHotConcurrentNewTurnsAndEndpointIsolation",
		"TestJoinWaitsForCoreBeforeRestoreAndUnlock",
	}
	if !reflect.DeepEqual(raceIntegrationTests, want) {
		t.Fatalf("integration allowlist = %q, want %q", raceIntegrationTests, want)
	}
	pattern := raceIntegrationPattern()
	if !strings.HasPrefix(pattern, "^(") || !strings.HasSuffix(pattern, ")$") {
		t.Fatalf("integration pattern %q is not anchored to exact top-level names", pattern)
	}
	selected := map[string]bool{}
	for _, name := range raceIntegrationTests {
		if name == "" || selected[name] || strings.ContainsAny(name, "^$()|.*+?[]") {
			t.Fatalf("allowlist entry %q is empty, duplicated or not a literal test name", name)
		}
		selected[name] = true
	}
	excluded := map[string]string{
		"TestAllocationOfflineWaitExitRace":               "real one-minute sliding-window Used wait in allocation_lifecycle_test.go",
		"TestConcurrencyLimitRejectsNinthWithoutUpstream": "fixed 500ms non-return check in router_test.go",
		"TestConfiguredThreeAgentsCancelAndRebind":        "excluded unconditionally: broad multi-restart cancel/rebind fixture, not a focused race case",
	}
	for name, reason := range excluded {
		if selected[name] {
			t.Fatalf("allowlist admits %q despite its %s", name, reason)
		}
	}

	source, err := os.ReadFile(filepath.Join("..", "..", "tests", "integration", "wait_budget_race_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(source), "waitBudgetScale = 5") {
		t.Fatal("race wait budget scale changed; re-review the allowlist timing assumptions")
	}

	files, err := filepath.Glob(filepath.Join("..", "..", "tests", "integration", "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("cannot enumerate integration sources: %v", err)
	}
	declared := map[string]string{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		// A build constraint can exclude a file from the race binary; an
		// allowlisted name declared only there would make -run match nothing.
		// Skip any constrained file rather than parse tags: moving an entry
		// into one must be a deliberate, reviewed change.
		text := string(raw)
		constrained := strings.HasPrefix(text, "//go:build ") || strings.Contains(text, "\n//go:build ")
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, "func Test") && strings.Contains(line, "(t *testing.T) {") {
				if constrained {
					continue
				}
				name := strings.TrimSpace(strings.SplitN(strings.TrimPrefix(line, "func "), "(", 2)[0])
				declared[name] = file
			}
		}
	}
	for _, name := range raceIntegrationTests {
		if declared[name] == "" {
			t.Fatalf("allowlisted test %q has no unconditional declaration in tests/integration", name)
		}
	}
}

func containsAll(values []string, want ...string) bool {
	set := make(map[string]bool, len(values))
	for _, value := range values {
		set[value] = true
	}
	for _, value := range want {
		if !set[value] {
			return false
		}
	}
	return true
}

// TestWriteRaceUnitsJSONContract fixes the stdout format consumed by Python:
// one JSON array whose objects expose only id and package.
func TestWriteRaceUnitsJSONContract(t *testing.T) {
	units := raceUnitsFor([]string{"internal/gateway"})
	var buf bytes.Buffer
	if err := writeRaceUnits(&buf, units); err != nil {
		t.Fatal(err)
	}
	raw := strings.TrimSpace(buf.String())
	if !strings.HasPrefix(raw, "[") || !strings.HasSuffix(raw, "]") {
		t.Fatalf("stdout is not a JSON array: %q", raw)
	}
	var decoded []map[string]string
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("stdout is not valid JSON: %v\n%s", err, raw)
	}
	if len(decoded) != len(units) {
		t.Fatalf("decoded %d units, wrote %d", len(decoded), len(units))
	}
	for i, object := range decoded {
		if len(object) != 2 {
			t.Fatalf("unit %d exposes extra fields: %v", i, object)
		}
		if object["id"] != units[i].ID || object["package"] != units[i].Package {
			t.Fatalf("unit %d = %v, want id=%q package=%q", i, object, units[i].ID, units[i].Package)
		}
	}
	if decoded[0]["id"] != raceCapacityUnitID || decoded[0]["package"] != raceCapacityPackage {
		t.Fatalf("first element = %v", decoded[0])
	}
	if last := decoded[len(decoded)-1]; last["id"] != raceIntegrationUnitID || last["package"] != raceIntegrationPackage {
		t.Fatalf("last element = %v", last)
	}
}

func TestParseInternalRaceIDs(t *testing.T) {
	ids, err := parseInternalRaceIDs("sluice\tsluice/internal/app\nsluice\tsluice/internal/store\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"internal/app", "internal/store"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}

	for _, out := range []string{
		"",
		"malformed-line",
		"sluice\tother-module/internal/app",
		"sluice\tsluice/tests/integration",
	} {
		if _, err := parseInternalRaceIDs(out); err == nil {
			t.Fatalf("parseInternalRaceIDs(%q) accepted an invalid listing", out)
		}
	}
}

func TestParseArgsRaceUnitSelection(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		want      cliConfig
		wantError bool
	}{
		{name: "default race", args: []string{"race"}, want: cliConfig{entry: "race"}},
		{name: "list after entry", args: []string{"race", "--list-units"}, want: cliConfig{entry: "race", listUnits: true}},
		{name: "list before entry", args: []string{"--list-units", "race"}, want: cliConfig{entry: "race", listUnits: true}},
		{name: "list implies race", args: []string{"--list-units"}, want: cliConfig{entry: "race", listUnits: true}},
		{name: "unit after entry", args: []string{"race", "--unit", "snapshot-capacity"}, want: cliConfig{entry: "race", unit: "snapshot-capacity", unitSet: true}},
		{name: "unit equals", args: []string{"race", "--unit=internal/app"}, want: cliConfig{entry: "race", unit: "internal/app", unitSet: true}},
		{name: "unit before entry", args: []string{"--unit", "tests/integration"}, want: cliConfig{entry: "race", unit: "tests/integration", unitSet: true}},
		{name: "allow live before entry", args: []string{"--allow-live", "live"}, want: cliConfig{entry: "live", allowLive: true}},
		{name: "allow live explicit false", args: []string{"--allow-live=false", "race"}, want: cliConfig{entry: "race"}},
		{name: "help", args: []string{"--help"}, want: cliConfig{help: true}},
		{name: "list and unit", args: []string{"race", "--list-units", "--unit", "internal/app"}, wantError: true},
		{name: "list on fast", args: []string{"fast", "--list-units"}, wantError: true},
		{name: "unit on integration", args: []string{"integration", "--unit", "internal/app"}, wantError: true},
		{name: "unit missing value", args: []string{"race", "--unit"}, wantError: true},
		{name: "unit empty", args: []string{"race", "--unit", ""}, wantError: true},
		{name: "unknown flag", args: []string{"race", "--bogus"}, wantError: true},
		{name: "two entries", args: []string{"race", "fast"}, wantError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseArgs(tc.args)
			if tc.wantError {
				if err == nil {
					t.Fatalf("parseArgs(%q) = %+v, want an error", tc.args, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseArgs(%q): %v", tc.args, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parseArgs(%q) = %+v, want %+v", tc.args, got, tc.want)
			}
		})
	}
}

func TestFindRaceUnit(t *testing.T) {
	units := raceUnitsFor([]string{"internal/app"})
	if _, ok := findRaceUnit(units, raceCapacityUnitID); !ok {
		t.Fatal("capacity unit is not addressable")
	}
	if _, ok := findRaceUnit(units, "internal/app"); !ok {
		t.Fatal("internal unit is not addressable")
	}
	if _, ok := findRaceUnit(units, raceIntegrationUnitID); !ok {
		t.Fatal("integration unit is not addressable")
	}
	if _, ok := findRaceUnit(units, "internal/does-not-exist"); ok {
		t.Fatal("unknown unit was accepted")
	}
}
