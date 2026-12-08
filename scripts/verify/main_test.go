package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

var compatibilityCategories = map[string]bool{
	"supported_preserved":    true,
	"supported_transformed":  true,
	"rejected_before_commit": true,
	"failed_after_commit":    true,
}

// compatibilityControlledCategories names the documented non-fixture cases
// that are not the internal/app reasoning-mapping exception. Each needs a
// classification/source/result row in addition to the generic fixtures.
var compatibilityControlledCategories = map[string]string{
	"reasoning-collision-owner":              "rejected_before_commit",
	"duplicate-field":                        "rejected_before_commit",
	"invalid-utf8":                           "rejected_before_commit",
	"orphan-tool-history":                    "rejected_before_commit",
	"unsupported-content-part":               "rejected_before_commit",
	"http-content-type":                      "rejected_before_commit",
	"request-body-too-large":                 "rejected_before_commit",
	"json-200-error-envelope":                "rejected_before_commit",
	"sse-error-before-commit":                "rejected_before_commit",
	"sse-error-after-prefix":                 "failed_after_commit",
	"truncated-before-commit":                "rejected_before_commit",
	"truncated-after-prefix":                 "failed_after_commit",
	"committed-sse-abort-real-core":          "failed_after_commit",
	"usage-missing-all-null":                 "supported_preserved",
	"usage-literal-zero-complete":            "supported_preserved",
	"usage-invalid-all-null":                 "supported_preserved",
	"cancel-after-commit":                    "failed_after_commit",
	"event-too-large-before-commit":          "rejected_before_commit",
	"event-too-large-after-prefix":           "failed_after_commit",
	"nonstream-body-too-large-before-commit": "rejected_before_commit",
	"slow-downstream-writer-owner":           "failed_after_commit",
	"idle-bounds-owner":                      "failed_after_commit",
	"total-bounds-owner":                     "rejected_before_commit",
	"route-frozen-across-switch":             "supported_preserved",
	"hot-switch-integration-suite":           "supported_preserved",
}

// TestCompatibilityVerifyEntry pins the verifier contract and the evidence
// handoff. Integration must run the real offline compatibility corpus; fast
// must keep its existing offline scope. Every fixture and documented controlled
// case must have a classification, a source/reference and a current PASS result,
// and an expected rejection must not be recorded as a product defect.
func TestCompatibilityVerifyEntry(t *testing.T) {
	t.Run("integration executes corpus", func(t *testing.T) {
		steps, ok := stepsFor("integration", false)
		if !ok {
			t.Fatal("integration entry is unknown")
		}
		want := []step{
			{
				name: "go-integration", required: true, args: []string{"go", "test", "./tests/integration", "-count=1"},
				shards: defaultIntegrationShards, shardEnv: integrationShardsEnv,
				shardTimeout: integrationShardTimeout, shardPorts: true,
			},
			{name: "go-compatibility", required: true, args: []string{"go", "test", "./tests/compatibility", "-count=1"}},
		}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("integration steps = %+v, want %+v", steps, want)
		}
		for _, s := range steps {
			if strings.Contains(strings.Join(s.args, " "), "doctor") || strings.Contains(strings.Join(s.args, " "), "--live") {
				t.Fatalf("integration step %q can reach a live provider: %v", s.name, s.args)
			}
		}
	})

	t.Run("fast shards internal/app and internal/supervisor and isolates supervisor", func(t *testing.T) {
		steps, ok := stepsFor("fast", false)
		if !ok {
			t.Fatal("fast entry is unknown")
		}
		// Fast's Go work is one concurrent app/aggregate phase followed by the
		// isolated supervisor phase, plus the existing Bun TUI step. The
		// app/aggregate group starts first as the critical path; the supervisor
		// shards wait for it so they cannot compete with it; Bun stays last.
		if len(steps) != 4 {
			t.Fatalf("fast steps = %+v, want app, other, sharded supervisor and bun-tui", steps)
		}

		appStep := steps[0]
		if appStep.name != "go-internal-app" || !appStep.required {
			t.Fatalf("first fast step = %+v, want a required go-internal-app step", appStep)
		}
		if appStep.shards != defaultInternalAppShards {
			t.Fatalf("go-internal-app shards = %d, want %d (override with %s)", appStep.shards, defaultInternalAppShards, internalAppShardsEnv)
		}
		if !reflect.DeepEqual(appStep.args, []string{"go", "test", "./internal/app", "-count=1"}) {
			t.Fatalf("go-internal-app args = %v, want [go test ./internal/app -count=1]", appStep.args)
		}
		if !appStep.inheritGoFlags {
			t.Fatal("go-internal-app must inherit GOFLAGS run-only test flags (-shuffle etc.) in its shards")
		}

		otherStep := steps[1]
		if otherStep.name != "go-internal-other" || !otherStep.required {
			t.Fatalf("second fast step = %+v, want a required go-internal-other step", otherStep)
		}
		if otherStep.shards != 0 {
			t.Fatalf("go-internal-other must not be sharded (got shards=%d); only internal/app and internal/supervisor are split", otherStep.shards)
		}
		wantOtherArgs := []string{"go", "test", "./internal/...", "-count=1"}
		if !reflect.DeepEqual(otherStep.args, wantOtherArgs) {
			t.Fatalf("go-internal-other args = %v, want %v", otherStep.args, wantOtherArgs)
		}
		if !reflect.DeepEqual(otherStep.excludePackages, []string{"./internal/app", "./internal/supervisor"}) {
			t.Fatalf("go-internal-other excludePackages = %v, want [./internal/app ./internal/supervisor] so neither sharded package is run twice", otherStep.excludePackages)
		}
		if appStep.group != fastGoGroup || otherStep.group != fastGoGroup || fastGoGroup == "" {
			t.Fatalf("the app/aggregate fast Go steps must run concurrently in %q: app group=%q other group=%q", fastGoGroup, appStep.group, otherStep.group)
		}

		supervisorStep := steps[2]
		if supervisorStep.name != "go-internal-supervisor" || !supervisorStep.required {
			t.Fatalf("third fast step = %+v, want a required go-internal-supervisor step", supervisorStep)
		}
		if supervisorStep.shards != defaultInternalSupervisorShards {
			t.Fatalf("go-internal-supervisor shards = %d, want %d (override with %s)", supervisorStep.shards, defaultInternalSupervisorShards, internalSupervisorShardsEnv)
		}
		if !reflect.DeepEqual(supervisorStep.args, []string{"go", "test", "./internal/supervisor", "-count=1"}) {
			t.Fatalf("go-internal-supervisor args = %v, want [go test ./internal/supervisor -count=1]", supervisorStep.args)
		}
		if !supervisorStep.inheritGoFlags {
			t.Fatal("go-internal-supervisor must inherit GOFLAGS run-only test flags (-shuffle etc.) in its shards")
		}
		// The supervisor step must be an ungrouped sequential step declared
		// after the app/aggregate group: grouping it would let its real-Core
		// shards compete with that group again.
		if supervisorStep.group != "" {
			t.Fatalf("go-internal-supervisor group = %q, want none (it runs as its own sequential step after the app/aggregate group)", supervisorStep.group)
		}
		for _, s := range []step{appStep, supervisorStep} {
			if s.shardTimeout != "" {
				t.Fatalf("%s shardTimeout = %q, want the unchanged default/GOFLAGS test-binary timeout", s.name, s.shardTimeout)
			}
		}

		bunStep := steps[3]
		if bunStep.name != "bun-tui" || !bunStep.required {
			t.Fatalf("fourth fast step = %+v, want the existing required Bun entry", bunStep)
		}

		for _, s := range steps {
			joined := strings.Join(s.args, " ")
			if strings.Contains(joined, "tests/compatibility") {
				t.Fatalf("fast step %q unexpectedly runs the compatibility corpus", s.name)
			}
			if strings.Contains(joined, "doctor") || strings.Contains(joined, "--live") {
				t.Fatalf("fast step %q can reach a live provider: %v", s.name, s.args)
			}
		}
	})

	t.Run("fast shard overrides honor single-process fallback", func(t *testing.T) {
		// Either =1 must restore the original single
		// `go test ./internal/... -count=1` fast command (covered in depth by
		// TestFastStepsRestoreOriginalCommand); shardCountFor resolves each knob.
		for _, tc := range []struct {
			name string
			def  int
			env  string
		}{
			{name: "internal/app", def: defaultInternalAppShards, env: internalAppShardsEnv},
			{name: "internal/supervisor", def: defaultInternalSupervisorShards, env: internalSupervisorShardsEnv},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(tc.env, "1")
				steps, ok := stepsFor("fast", false)
				if !ok {
					t.Fatal("fast entry is unknown")
				}
				if len(steps) < 1 || steps[0].name != "go-internal-app" {
					t.Fatalf("fast steps = %+v, want go-internal-app first", steps)
				}
				count, err := shardCountFor(tc.def, tc.env)
				if err != nil {
					t.Fatalf("shardCountFor(%s): %v", tc.env, err)
				}
				if count != 1 {
					t.Fatalf("%s=1 must resolve to 1 shard, got %d", tc.env, count)
				}
			})
		}
	})

}

// TestRaceIntegrationStepPinsAnchoredAllowlist pins the default race entry's
// integration command exactly: the anchored allowlist pattern and the bounded
// timeout must reach the real argv, so neither can drift into an unfiltered
// whole-suite run. It complements, rather than repeats, the unit/default
// equality check in race_units_test.go.
func TestRaceIntegrationStepPinsAnchoredAllowlist(t *testing.T) {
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
	step := steps[2]
	if step.name != "go-race-integration" || !step.required || step.notRun != "" {
		t.Fatalf("integration step = %+v, want a required runnable step", step)
	}
	want := []string{"go", "test", "-race", raceIntegrationPackage, "-run", raceIntegrationPattern(), "-count=1", "-timeout=" + raceIntegrationTimeout}
	if !reflect.DeepEqual(step.args, want) {
		t.Fatalf("integration step args = %q, want %q", step.args, want)
	}
}

// TestCompatibilityEvidenceValidationRejectsIncompleteRows pins the evidence
// checks independently of the current Markdown, so a missing or misclassified
// case and a product-defect marker cannot make the verifier green.
func TestCompatibilityEvidenceValidationRejectsIncompleteRows(t *testing.T) {
	fixtures := map[string]string{"fixture-a": "supported_preserved"}
	newRows := func() map[string]evidenceRow {
		rows := map[string]evidenceRow{
			"fixture-a":         {category: "supported_preserved", source: "Task-1 fixture", result: "PASS：fixture"},
			"reasoning-mapping": {category: "supported_transformed", source: "Task-2 internal/app/testdata", result: "PASS：mapping"},
		}
		for id, category := range compatibilityControlledCategories {
			rows[id] = evidenceRow{category: category, source: "Task-3 controlled driver", result: "PASS：预期"}
		}
		return rows
	}

	t.Run("missing controlled row", func(t *testing.T) {
		rows := newRows()
		delete(rows, "json-200-error-envelope")
		if err := validateEvidenceRows(fixtures, rows); err == nil {
			t.Fatal("missing controlled case was accepted")
		}
	})

	t.Run("wrong controlled classification", func(t *testing.T) {
		rows := newRows()
		rows["json-200-error-envelope"] = evidenceRow{
			category: "failed_after_commit",
			source:   "Task-3 controlled driver",
			result:   "PASS：预期拒绝",
		}
		if err := validateEvidenceRows(fixtures, rows); err == nil {
			t.Fatal("wrong controlled classification was accepted")
		}
	})

	for _, tc := range []struct {
		name   string
		result string
	}{
		{"FAIL result", "PASS：FAIL"},
		{"product defect marker", "PASS：产品故障"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := newRows()
			rows["json-200-error-envelope"] = evidenceRow{
				category: "rejected_before_commit",
				source:   "Task-3 controlled driver",
				result:   tc.result,
			}
			if err := validateEvidenceRows(fixtures, rows); err == nil {
				t.Fatalf("result %q was accepted", tc.result)
			}
		})
	}
}

// validateEvidenceRows checks every parsed row and requires the known
// fixture/controlled inventory. It does not prove runtime PASS; the corpus and
// gateway owner tests remain the runtime evidence.
func validateEvidenceRows(fixtures map[string]string, rows map[string]evidenceRow) error {
	if len(fixtures) == 0 {
		return fmt.Errorf("no fixture ids loaded")
	}
	for id, category := range fixtures {
		row, ok := rows[id]
		if !ok {
			return fmt.Errorf("fixture %q has no classification/source/result row in the evidence", id)
		}
		if row.category != category {
			return fmt.Errorf("fixture %q evidence category = %q, want %q", id, row.category, category)
		}
	}
	mapping, ok := rows["reasoning-mapping"]
	if !ok {
		return fmt.Errorf("configured reasoning mapping case has no evidence row")
	}
	if mapping.category != "supported_transformed" {
		return fmt.Errorf("reasoning-mapping category = %q, want supported_transformed", mapping.category)
	}
	if !strings.Contains(mapping.source, "internal/app") {
		return fmt.Errorf("reasoning-mapping source = %q, want the internal/app test exception", mapping.source)
	}
	for id, category := range compatibilityControlledCategories {
		row, ok := rows[id]
		if !ok {
			return fmt.Errorf("controlled/owner case %q has no evidence row", id)
		}
		if row.category != category {
			return fmt.Errorf("controlled/owner case %q category = %q, want %q", id, row.category, category)
		}
	}
	for id, row := range rows {
		if err := validateEvidenceRow(id, row); err != nil {
			return err
		}
	}
	return nil
}

func validateEvidenceRow(id string, row evidenceRow) error {
	if !compatibilityCategories[row.category] {
		return fmt.Errorf("case %q has invalid category %q", id, row.category)
	}
	if !strings.Contains(row.source, "Task") {
		return fmt.Errorf("case %q source/reference %q does not name its Task origin", id, row.source)
	}
	if !strings.Contains(row.result, "PASS") {
		return fmt.Errorf("case %q result %q does not record a current PASS", id, row.result)
	}
	if strings.Contains(row.result, "FAIL") {
		return fmt.Errorf("case %q result %q records FAIL", id, row.result)
	}
	if strings.Contains(row.result, "产品故障") {
		return fmt.Errorf("case %q is recorded as a product defect: %q", id, row.result)
	}
	if row.category == "rejected_before_commit" || row.category == "failed_after_commit" {
		if !strings.Contains(row.result, "预期") {
			return fmt.Errorf("rejection case %q result %q does not mark the failure as expected", id, row.result)
		}
	}
	return nil
}

type evidenceRow struct {
	category string
	source   string
	result   string
}

// parseEvidenceRows reads only the per-case table rows, whose first cell is a
// backticked case id and whose next three cells are category, source/reference
// and current result.

func TestDealShardsCoversEveryNameOnce(t *testing.T) {
	names := []string{"TestC", "TestA", "FuzzB", "TestB", "ExampleA", "TestD", "TestE"}
	groups := dealShards(names, 3)
	if len(groups) != 3 {
		t.Fatalf("groups = %v, want 3", groups)
	}
	seen := map[string]int{}
	for _, group := range groups {
		if len(group) == 0 {
			t.Fatalf("empty shard in %v", groups)
		}
		for _, name := range group {
			seen[name]++
		}
	}
	for _, name := range names {
		if seen[name] != 1 {
			t.Fatalf("%s dealt %d times in %v", name, seen[name], groups)
		}
	}
	if got := dealShards([]string{"TestOnly"}, 3); len(got) != 1 {
		t.Fatalf("one name must give one shard, got %v", got)
	}
}

func TestShardCountOverride(t *testing.T) {
	for _, environment := range []struct {
		name string
		def  int
		env  string
	}{
		{name: "integration", def: defaultIntegrationShards, env: integrationShardsEnv},
		{name: "internal app", def: defaultInternalAppShards, env: internalAppShardsEnv},
		{name: "internal supervisor", def: defaultInternalSupervisorShards, env: internalSupervisorShardsEnv},
	} {
		t.Run(environment.name, func(t *testing.T) {
			for _, tc := range []struct {
				value   string
				want    int
				wantErr bool
			}{
				{value: "", want: environment.def},
				{value: "1", want: 1},
				{value: "4", want: 4},
				{value: "0", wantErr: true},
				{value: "17", wantErr: true},
				{value: "two", wantErr: true},
			} {
				t.Setenv(environment.env, tc.value)
				got, err := shardCountFor(environment.def, environment.env)
				if (err != nil) != tc.wantErr || (!tc.wantErr && got != tc.want) {
					t.Fatalf("%s=%q: got %d, %v; want %d, error %v", environment.env, tc.value, got, err, tc.want, tc.wantErr)
				}
			}
		})
	}
}

// TestExecuteConcurrentGroupBuffersAndReportsWallTime runs two real commands at
// once and pins the attributable buffered output and the single aggregate wall
// line that carries the PR timing evidence.
func TestExecuteConcurrentGroupBuffersAndReportsWallTime(t *testing.T) {
	steps := []step{
		{name: "first", args: []string{"go", "version"}, group: "fixture"},
		{name: "second", args: []string{"go", "env", "GOMOD"}, group: "fixture"},
	}
	var out bytes.Buffer
	if err := executeConcurrentGroup(&out, steps); err != nil {
		t.Fatalf("executeConcurrentGroup: %v", err)
	}
	got := out.String()
	for _, name := range []string{"RUN fixture (concurrent: first, second)", "--- first output", "--- second output", "--- fixture wall time:"} {
		if !strings.Contains(got, name) {
			t.Fatalf("group output missing %q:\n%s", name, got)
		}
	}
	if first := strings.Index(got, "--- first output"); first < 0 || first > strings.Index(got, "--- second output") {
		t.Fatalf("group output is not printed in declaration order:\n%s", got)
	}
}

// TestShardArgsOnlyFastInheritsGoFlags pins the AS-IS integration/race argv and
// the fast-only GOFLAGS passthrough: -shuffle=on must reach app shards but never
// the integration shards, whose behavior predates this change.
func TestShardArgsOnlyFastInheritsGoFlags(t *testing.T) {
	t.Setenv("GOFLAGS", "-shuffle=on -timeout=30m")
	group := []string{"TestA", "TestB"}

	integration := shardArgs(step{}, group, integrationShardTimeout, nil)
	wantIntegration := []string{"-test.run", "^(TestA|TestB)$", "-test.paniconexit0", "-test.timeout=20m"}
	if !reflect.DeepEqual(integration, wantIntegration) {
		t.Fatalf("integration shard args = %v, want %v", integration, wantIntegration)
	}

	app := shardArgs(step{inheritGoFlags: true}, group, "30m", nil)
	wantTail := []string{"-test.shuffle=on"}
	if len(app) < len(wantTail) || !reflect.DeepEqual(app[len(app)-len(wantTail):], wantTail) {
		t.Fatalf("app shard args = %v, want a -test.shuffle=on tail", app)
	}
	if !strings.Contains(strings.Join(app, " "), "-test.timeout=30m") {
		t.Fatalf("app shard args = %v, want the last GOFLAGS timeout 30m", app)
	}

	// Go accepts the same flags with two dashes or an explicit test-binary
	// prefix; the shard argv must canonicalize both, including the timeout.
	t.Setenv("GOFLAGS", "--test.shuffle=on --v --timeout=30m")
	aliasApp := shardArgs(step{inheritGoFlags: true}, group, shardTimeout(step{}), nil)
	wantAliasTail := []string{"-test.shuffle=on", "-test.v"}
	if len(aliasApp) < len(wantAliasTail) || !reflect.DeepEqual(aliasApp[len(aliasApp)-len(wantAliasTail):], wantAliasTail) {
		t.Fatalf("alias app shard args = %v, want %v tail", aliasApp, wantAliasTail)
	}
	if !strings.Contains(strings.Join(aliasApp, " "), "-test.timeout=30m") {
		t.Fatalf("alias app shard args = %v, want the alias GOFLAGS timeout 30m", aliasApp)
	}
}

// TestFastInternalAppShardsCoverEveryListedTest and
// TestFastInternalSupervisorShardsCoverEveryListedTest are the real coverage
// oracles: every test name go test -list reports for the package must be
// matched by exactly one default fast shard's actual -test.run selector. The
// inventory is parsed independently of shardableTestNames (benchmarks and the
// package summary line excluded explicitly) so a shared parser bug cannot hide
// a missing or duplicated test.
func TestFastInternalAppShardsCoverEveryListedTest(t *testing.T) {
	checkFastShardCoverage(t, "./internal/app", defaultInternalAppShards, 3, "defaultInternalAppShards", internalAppShardsEnv)
}

func TestFastInternalSupervisorShardsCoverEveryListedTest(t *testing.T) {
	checkFastShardCoverage(t, "./internal/supervisor", defaultInternalSupervisorShards, 5, "defaultInternalSupervisorShards", internalSupervisorShardsEnv)
}

func checkFastShardCoverage(t *testing.T, pkg string, shards, wantDefault int, defaultName, envName string) {
	t.Helper()
	if shards != wantDefault {
		t.Fatalf("%s = %d, want the reviewed default %d (override with %s); update this test and the PR timing evidence deliberately", defaultName, shards, wantDefault, envName)
	}
	root := filepath.Join("..", "..")
	cmd := exec.Command("go", "test", pkg, "-list", ".*")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test %s -list .*: %v\n%s", pkg, err, out)
	}
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Benchmark") || strings.HasPrefix(line, "ok ") || strings.HasPrefix(line, "? ") {
			continue
		}
		if strings.HasPrefix(line, "Test") || strings.HasPrefix(line, "Fuzz") || strings.HasPrefix(line, "Example") {
			names = append(names, line)
		}
	}
	if len(names) == 0 {
		t.Fatalf("go test %s -list .* listed no shardable tests\n%s", pkg, out)
	}
	if got := shardableTestNames(string(out)); !reflect.DeepEqual(got, names) {
		t.Fatalf("shardableTestNames drifted from the independent inventory:\n got %d names\nwant %d", len(got), len(names))
	}
	groups := dealShards(names, shards)
	if len(groups) == 0 || len(groups) > shards {
		t.Fatalf("groups = %d for %d tests, want 1..%d", len(groups), len(names), shards)
	}
	covered := make(map[string]int, len(names))
	for i, group := range groups {
		if len(group) == 0 {
			t.Fatalf("shard %d/%d is empty", i+1, len(groups))
		}
		selector := regexp.MustCompile(shardRunPattern(group))
		for _, name := range names {
			if selector.MatchString(name) {
				covered[name]++
			}
		}
	}
	for _, name := range names {
		if covered[name] != 1 {
			t.Fatalf("%s matched %d shard selectors, want exactly one", name, covered[name])
		}
	}
}

func TestInheritedShardFlagsForwardValidationFlags(t *testing.T) {
	for _, tc := range []struct {
		name    string
		goflags string
		want    []string
	}{
		{name: "default", goflags: "", want: nil},
		{name: "shuffle", goflags: "-shuffle=on", want: []string{"-test.shuffle=on"}},
		{name: "shuffle seed", goflags: "-shuffle=16777619", want: []string{"-test.shuffle=16777619"}},
		{name: "verbose and short", goflags: "-v -short", want: []string{"-test.v", "-test.short"}},
		{name: "release flags with verbose", goflags: "-mod=readonly -v", want: []string{"-test.v"}},
		{name: "test-prefixed verbose", goflags: "-test.v", want: []string{"-test.v"}},
		{name: "double-dash verbose", goflags: "--v", want: []string{"-test.v"}},
		{name: "test-prefixed shuffle", goflags: "-test.shuffle=on", want: []string{"-test.shuffle=on"}},
		{name: "double-dash shuffle", goflags: "--shuffle=on", want: []string{"-test.shuffle=on"}},
		{name: "double-dash parallel", goflags: "--parallel=2", want: []string{"-test.parallel=2"}},
		{name: "mixed aliases keep GOFLAGS order", goflags: "--short -test.parallel=2 --v", want: []string{"-test.short", "-test.parallel=2", "-test.v"}},
		{name: "unrelated build flags", goflags: "-race -mod=readonly -timeout=30m", want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOFLAGS", tc.goflags)
			if got := inheritedShardFlags(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("GOFLAGS=%q inheritedShardFlags = %v, want %v", tc.goflags, got, tc.want)
			}
		})
	}
}

func TestShardableTestNamesIgnoresBenchmarksAndStatus(t *testing.T) {
	listing := strings.Join([]string{
		"TestA",
		"TestB",
		"FuzzC",
		"ExampleD",
		"BenchmarkE",
		"ok   \tsluice/internal/app\t0.023s",
		"",
	}, "\n")
	got := shardableTestNames(listing)
	want := []string{"TestA", "TestB", "FuzzC", "ExampleD"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("shardableTestNames = %v, want %v", got, want)
	}
}

// TestShardTimeoutPreservesGoFlags keeps the sharded internal/app and
// internal/supervisor processes on the same per-test timeout the previous
// whole-package `go test` inherited from GOFLAGS. The integration step keeps its
// explicit 20m shard bound.
func TestShardTimeoutPreservesGoFlags(t *testing.T) {
	for _, tc := range []struct {
		name    string
		goflags string
		step    step
		want    string
	}{
		{name: "go default", goflags: "", step: step{}, want: defaultGoTestTimeout},
		{name: "ci GOFLAGS", goflags: "-timeout=30m", step: step{}, want: "30m"},
		{name: "GOFLAGS with other flags", goflags: "-race -timeout=5m", step: step{}, want: "5m"},
		{name: "double-dash timeout", goflags: "--timeout=30m", step: step{}, want: "30m"},
		{name: "test-binary timeout", goflags: "-test.timeout=30m", step: step{}, want: "30m"},
		{name: "double-dash test-binary timeout", goflags: "--test.timeout=30m", step: step{}, want: "30m"},
		{name: "last timeout wins like go's flag parsing", goflags: "-timeout=1s -timeout=30m", step: step{}, want: "30m"},
		{name: "aliases keep the last occurrence", goflags: "-timeout=1s --test.timeout=30m", step: step{}, want: "30m"},
		{name: "only last bare value", goflags: "-timeout=30m -timeout=1s", step: step{}, want: "1s"},
		{name: "explicit shard bound", goflags: "-timeout=30m", step: step{shardTimeout: integrationShardTimeout}, want: integrationShardTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOFLAGS", tc.goflags)
			if got := shardTimeout(tc.step); got != tc.want {
				t.Fatalf("GOFLAGS=%q shardTimeout = %q, want %q", tc.goflags, got, tc.want)
			}
		})
	}
}

// TestFastStepsRestoreOriginalCommand pins the single-process fallback that
// keeps the pre-sharding semantics of -p=1 and aggregate -coverprofile: one go
// test driver over ./internal/... instead of concurrent sharded drivers.
func TestFastStepsRestoreOriginalCommand(t *testing.T) {
	for _, goflags := range []string{"", "-timeout=30m", "--timeout=30m", "-test.timeout=30m", "-shuffle=on", "-v", "-mod=readonly -v", "--v", "-test.v"} {
		t.Run("keep sharding with GOFLAGS="+goflags, func(t *testing.T) {
			t.Setenv(internalAppShardsEnv, "")
			t.Setenv(internalSupervisorShardsEnv, "")
			t.Setenv("GOFLAGS", goflags)
			steps, ok := stepsFor("fast", false)
			if !ok {
				t.Fatal("fast entry is unknown")
			}
			if got := fastSteps(steps); !reflect.DeepEqual(got, steps) {
				t.Fatalf("fastSteps with GOFLAGS=%q changed the sharded steps: %+v", goflags, got)
			}
		})
	}

	for _, tc := range []struct {
		name             string
		appShards        string
		supervisorShards string
		goflags          string
	}{
		{name: "one app shard", appShards: "1"},
		{name: "one supervisor shard", supervisorShards: "1"},
		{name: "aggregate cover profile", goflags: "-timeout=30m -coverprofile=cover.out"},
		{name: "test-binary cover profile", goflags: "-test.coverprofile=cover.out"},
		{name: "double-dash cover profile", goflags: "--coverprofile=cover.out"},
		{name: "double-dash test-binary cover profile", goflags: "--test.coverprofile=cover.out"},
		{name: "test-binary cpu profile", goflags: "-test.cpuprofile=cpu.out"},
		{name: "test-binary run filter", goflags: "-test.run=^TestThing$"},
		{name: "double-dash run filter", goflags: "--run=^TestThing$"},
		{name: "double-dash test-binary run filter", goflags: "--test.run=^TestThing$"},
		{name: "json stream", goflags: "-json"},
		{name: "double-dash json stream", goflags: "--json"},
		{name: "run filter", goflags: "-run=^TestThing$"},
		{name: "package serial", goflags: "-p=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(internalAppShardsEnv, tc.appShards)
			t.Setenv(internalSupervisorShardsEnv, tc.supervisorShards)
			t.Setenv("GOFLAGS", tc.goflags)
			steps, ok := stepsFor("fast", false)
			if !ok {
				t.Fatal("fast entry is unknown")
			}
			got := fastSteps(steps)
			if len(got) == 0 || got[0].name != "go-internal" {
				t.Fatalf("fastSteps = %+v, want a single go-internal step first", got)
			}
			want := []string{"go", "test", "./internal/...", "-count=1"}
			if !reflect.DeepEqual(got[0].args, want) {
				t.Fatalf("single step args = %v, want the original %v", got[0].args, want)
			}
			if got[0].shards != 0 || got[0].group != "" || got[0].excludePackages != nil {
				t.Fatalf("single step = %+v, want the plain pre-sharding command", got[0])
			}
			if len(got) != 2 || got[1].name != "bun-tui" {
				t.Fatalf("fastSteps = %+v, want the Bun step after the single Go step", got)
			}
		})
	}
}

func TestFastStepsFallBackForComplexGoFlags(t *testing.T) {
	// Check the flag that reaches a real go test binary, without relying on
	// sleeps or on the verifier's own GOFLAGS parser.
	fixture := filepath.Join(t.TempDir(), "timeout_test.go")
	if err := os.WriteFile(fixture, []byte(`package fixture

import (
	"flag"
	"testing"
)

func TestTimeout(t *testing.T) {
	if got := flag.Lookup("test.timeout").Value.String(); got != "30m0s" {
		t.Fatalf("test.timeout = %s, want 30m0s", got)
	}
}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOENV", "off")
	t.Setenv(internalAppShardsEnv, "")
	t.Setenv(internalSupervisorShardsEnv, "")
	steps, _ := stepsFor("fast", false)
	for _, tc := range []struct{ name, goflags string }{
		{"single-quoted override", `-timeout=1ns '-timeout=30m'`},
		{"double-quoted override", `-timeout=1ns "-timeout=30m"`},
		{"nonbreaking space in value", "-timeout=30m -ldflags=-X=main.sample=keep\u00a0-timeout=1ns"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOFLAGS", tc.goflags)
			if out, err := exec.Command("go", "test", fixture, "-count=1").CombinedOutput(); err != nil {
				t.Fatalf("go test fixture with GOFLAGS=%q: %v\n%s", tc.goflags, err, out)
			}
			got := fastSteps(steps)
			want := []string{"go", "test", "./internal/...", "-count=1"}
			if len(got) != 2 || !reflect.DeepEqual(got[0].args, want) || got[1].name != "bun-tui" {
				t.Fatalf("fastSteps with GOFLAGS=%q = %+v, want original command %v followed by Bun", tc.goflags, got, want)
			}
		})
	}
}

// TestExecuteShardedRunsEveryTestAndPropagatesFailure exercises the real
// compile/list/deal/run path on a throwaway module: every selected test must
// run in exactly one shard, a failing shard must fail the step, and the output
// must name both the shard and the failed test. The vet subtest proves the
// compile step still applies the whole-suite go test vet pass.
func TestExecuteShardedRunsEveryTestAndPropagatesFailure(t *testing.T) {
	writeFixture := func(t *testing.T, files map[string]string) string {
		t.Helper()
		root := t.TempDir()
		for name, body := range files {
			path := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}

	t.Run("every test runs once", func(t *testing.T) {
		root := writeFixture(t, map[string]string{
			"go.mod": "module fixture\n\ngo 1.22\n",
			"fixturepkg/pass_test.go": `package fixturepkg

import (
	"os"
	"path/filepath"
	"testing"
)

func mark(t *testing.T, name string) {
	t.Helper()
	// O_EXCL: a test dealt into two shards fails here instead of silently
	// overwriting the first marker.
	f, err := os.OpenFile(filepath.Join(os.Getenv("FIXTURE_MARKER_DIR"), name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(name); err != nil {
		t.Fatal(err)
	}
}

// TestA and TestAB share a prefix so an unanchored -test.run selector would
// match both in one shard; O_EXCL then fails the duplicate instead of hiding it.
func TestA(t *testing.T) { mark(t, "a") }
func TestAB(t *testing.T) { mark(t, "ab") }
func TestB(t *testing.T) { mark(t, "b") }
`,
		})
		markerDir := t.TempDir()
		var out bytes.Buffer
		err := executeSharded(&out, &out, step{
			name: "fixture",
			dir:  root,
			args: []string{"go", "test", "./fixturepkg", "-count=1"},
			env:  []string{"FIXTURE_MARKER_DIR=" + markerDir},
		}, 2)
		if err != nil {
			t.Fatalf("executeSharded(all pass): %v\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "3 tests in 2 shards") {
			t.Fatalf("executeSharded summary missing test/shard counts:\n%s", out.String())
		}
		for _, name := range []string{"a", "ab", "b"} {
			if _, err := os.Stat(filepath.Join(markerDir, name)); err != nil {
				t.Fatalf("%s was not run by exactly one shard: %v", name, err)
			}
		}
	})

	t.Run("failure names shard and test", func(t *testing.T) {
		root := writeFixture(t, map[string]string{
			"go.mod": "module fixture\n\ngo 1.22\n",
			"fixturepkg/fail_test.go": `package fixturepkg

import (
	"os"
	"path/filepath"
	"testing"
)

func mark(t *testing.T, name string) {
	t.Helper()
	// O_EXCL: a test dealt into two shards fails here instead of silently
	// overwriting the first marker.
	f, err := os.OpenFile(filepath.Join(os.Getenv("FIXTURE_MARKER_DIR"), name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(name); err != nil {
		t.Fatal(err)
	}
}

func TestA(t *testing.T) { mark(t, "a") }
func TestB(t *testing.T) {
	mark(t, "b")
	t.Fatal("intentional shard failure")
}
`,
		})
		var out bytes.Buffer
		err := executeSharded(&out, &out, step{
			name: "fixture",
			dir:  root,
			args: []string{"go", "test", "./fixturepkg", "-count=1"},
			env:  []string{"FIXTURE_MARKER_DIR=" + t.TempDir()},
		}, 2)
		if err == nil {
			t.Fatalf("executeSharded(failing shard) returned nil\n%s", out.String())
		}
		if !strings.Contains(err.Error(), "shard(s) 2") || !strings.Contains(err.Error(), "TestB") {
			t.Fatalf("failure %q does not name shard 2 and TestB", err)
		}
		if !strings.Contains(out.String(), "--- shard 2/2") || !strings.Contains(out.String(), "--- FAIL: TestB") {
			t.Fatalf("output does not identify shard 2 and TestB:\n%s", out.String())
		}
	})

	t.Run("compile still vets", func(t *testing.T) {
		root := writeFixture(t, map[string]string{
			"go.mod": "module fixture\n\ngo 1.22\n",
			"vetpkg/vet_test.go": `package vetpkg

import (
	"fmt"
	"testing"
)

func TestVet(t *testing.T) { fmt.Printf("%d", "not an integer") }
`,
		})
		var out bytes.Buffer
		err := executeSharded(&out, &out, step{
			name: "vet-fixture",
			dir:  root,
			args: []string{"go", "test", "./vetpkg", "-count=1"},
		}, 1)
		if err == nil {
			t.Fatalf("executeSharded accepted a vet-invalid package\n%s", out.String())
		}
		if !strings.Contains(out.String(), "vet") {
			t.Fatalf("compile failure does not show the go test vet pass:\n%s", out.String())
		}
	})
}

func TestExcludePackagesFromPattern(t *testing.T) {
	ids := []string{"internal/app", "internal/control", "internal/store", "internal/tokenestimate"}
	kept, err := excludePackages(ids, []string{"./internal/app", "internal/store"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"internal/control", "internal/tokenestimate"}
	if !reflect.DeepEqual(kept, want) {
		t.Fatalf("excludePackages = %v, want %v", kept, want)
	}
	for _, tc := range []struct {
		name    string
		ids     []string
		exclude []string
	}{
		{name: "empty input", ids: nil},
		{name: "exclude everything", ids: []string{"internal/app"}, exclude: []string{"./internal/app"}},
		{name: "unknown exclusion", ids: []string{"internal/app"}, exclude: []string{"internal/absent"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := excludePackages(tc.ids, tc.exclude); err == nil {
				t.Fatalf("excludePackages(%v, %v) accepted an invalid selection", tc.ids, tc.exclude)
			}
		})
	}
}

func TestBunTUITimeoutArg(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     string
		want    []string
		wantErr bool
	}{
		{
			name: "default keeps bun's 5s",
			env:  "",
			want: []string{"bun", "test", "--preload", "@opentui/solid/preload", "apps/tui"},
		},
		{
			name: "ci raises per-test timeout",
			env:  "20000",
			want: []string{"bun", "test", "--timeout=20000", "--preload", "@opentui/solid/preload", "apps/tui"},
		},
		{name: "zero", env: "0", wantErr: true},
		{name: "negative", env: "-1", wantErr: true},
		{name: "unit suffix", env: "20s", wantErr: true},
		{name: "leading space", env: " 20000", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(bunTestTimeoutEnv, tc.env)
			got, err := bunTUIStepArgs("bun")
			if (err != nil) != tc.wantErr {
				t.Fatalf("%s=%q: got error %v, wantErr %v", bunTestTimeoutEnv, tc.env, err, tc.wantErr)
			}
			if !tc.wantErr && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("%s=%q: args = %v, want %v", bunTestTimeoutEnv, tc.env, got, tc.want)
			}
		})
	}
}

// TestCIFastEntryConfiguresBunTUITimeout pins the wiring: the verifier only
// widens the Bun timeout when the CI fast entry actually sets the variable it
// forwards. The measured Linux controller-render test is about 7.5s.
func TestCIFastEntryConfiguresBunTUITimeout(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "verify.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), bunTestTimeoutEnv+`: "20000"`) {
		t.Fatalf(".github/workflows/verify.yml must set %s: \"20000\" for the fast entry", bunTestTimeoutEnv)
	}
}

func TestShardPortWindowsAreDisjointAndBelowEphemeral(t *testing.T) {
	for n := 1; n <= 16; n++ {
		prevHi := shardPortBase - 1
		for i := 0; i < n; i++ {
			lo, hi := shardPortWindow(i, n)
			if lo <= prevHi || hi < lo || hi-lo+1 < 100 || hi >= 32768 {
				t.Fatalf("n=%d shard %d window %d-%d overlaps, is too small or reaches the ephemeral range", n, i, lo, hi)
			}
			prevHi = hi
		}
	}
	// The integration package reads the same variable; keep the names in sync.
	source, err := os.ReadFile(filepath.Join("..", "..", "tests", "integration", "loopback_ports_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(source), `"`+shardPortsEnv+`"`) {
		t.Fatalf("tests/integration/loopback_ports_test.go must read %s", shardPortsEnv)
	}
}
