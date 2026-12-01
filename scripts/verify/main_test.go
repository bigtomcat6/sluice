package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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
			{name: "go-integration", required: true, args: []string{"go", "test", "./tests/integration", "-count=1"}, shards: defaultIntegrationShards},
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

	t.Run("fast keeps existing offline scope", func(t *testing.T) {
		steps, ok := stepsFor("fast", false)
		if !ok {
			t.Fatal("fast entry is unknown")
		}
		if len(steps) != 2 {
			t.Fatalf("fast steps = %+v, want the existing Go and Bun entries", steps)
		}
		if steps[0].name != "go-internal" || !steps[0].required ||
			!reflect.DeepEqual(steps[0].args, []string{"go", "test", "./internal/...", "-count=1"}) {
			t.Fatalf("fast Go step = %+v, want the existing ./internal/... step", steps[0])
		}
		if steps[1].name != "bun-tui" || !steps[1].required {
			t.Fatalf("fast Bun step = %+v, want the existing required Bun entry", steps[1])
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

	t.Run("fixtures and documented cases are traceable", func(t *testing.T) {
		root := filepath.Join("..", "..")
		fixtures := loadFixtureCategories(t, filepath.Join(root, "tests", "compatibility", "chat_cases"))
		evidencePath := filepath.Join(root, "docs", "evidence", "2026-10-27-chat-compatibility.md")
		raw, err := os.ReadFile(evidencePath)
		if err != nil {
			t.Fatal(err)
		}
		doc := string(raw)
		if !strings.Contains(doc, "FINAL A") {
			t.Fatal("evidence does not declare the final A status")
		}
		if strings.Contains(doc, "兼容 corpus 尚未创建") {
			t.Fatal("evidence still contains the stale Task 0 corpus-absent claim")
		}
		rows := parseEvidenceRows(t, doc)
		if err := validateEvidenceRows(fixtures, rows); err != nil {
			t.Fatal(err)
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

func loadFixtureCategories(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fixtures := make(map[string]string)
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var envelope struct {
			ID       string `json:"id"`
			Category string `json:"category"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			t.Fatalf("%s: %v", entry.Name(), err)
		}
		if envelope.ID == "" {
			t.Fatalf("%s: empty id", entry.Name())
		}
		if _, duplicate := fixtures[envelope.ID]; duplicate {
			t.Fatalf("%s: duplicate fixture id %q", entry.Name(), envelope.ID)
		}
		fixtures[envelope.ID] = envelope.Category
	}
	if len(fixtures) == 0 {
		t.Fatal("no compatibility fixtures found")
	}
	return fixtures
}

type evidenceRow struct {
	category string
	source   string
	result   string
}

// parseEvidenceRows reads only the per-case table rows, whose first cell is a
// backticked case id and whose next three cells are category, source/reference
// and current result.
func parseEvidenceRows(t *testing.T, doc string) map[string]evidenceRow {
	t.Helper()
	rows := make(map[string]evidenceRow)
	for _, line := range strings.Split(doc, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "| `") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) != 4 {
			// Classification/limits tables also start with a backticked first
			// cell but do not have a backticked category second cell.
			if len(cells) > 1 && strings.HasPrefix(strings.TrimSpace(cells[1]), "`") {
				t.Fatalf("evidence row %q has %d cells, want 4", line, len(cells))
			}
			continue
		}
		if !strings.HasPrefix(strings.TrimSpace(cells[1]), "`") {
			continue
		}
		id := strings.Trim(strings.TrimSpace(cells[0]), "`")
		row := evidenceRow{
			category: strings.Trim(strings.TrimSpace(cells[1]), "`"),
			source:   strings.TrimSpace(cells[2]),
			result:   strings.TrimSpace(cells[3]),
		}
		if id == "" {
			t.Fatalf("evidence row %q has an empty case id", line)
		}
		if !compatibilityCategories[row.category] {
			t.Fatalf("evidence case %q has invalid category %q", id, row.category)
		}
		if _, duplicate := rows[id]; duplicate {
			t.Fatalf("evidence case %q is listed more than once", id)
		}
		rows[id] = row
	}
	if len(rows) == 0 {
		t.Fatal("no per-case evidence rows found")
	}
	return rows
}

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
	for _, tc := range []struct {
		env     string
		want    int
		wantErr bool
	}{
		{env: "", want: defaultIntegrationShards},
		{env: "1", want: 1},
		{env: "4", want: 4},
		{env: "0", wantErr: true},
		{env: "17", wantErr: true},
		{env: "two", wantErr: true},
	} {
		t.Setenv(integrationShardsEnv, tc.env)
		got, err := shardCount(defaultIntegrationShards)
		if (err != nil) != tc.wantErr || (!tc.wantErr && got != tc.want) {
			t.Fatalf("%s=%q: got %d, %v; want %d, error %v", integrationShardsEnv, tc.env, got, err, tc.want, tc.wantErr)
		}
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
