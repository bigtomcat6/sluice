// D24 offline acceptance contract checks.
//
// Everything here is deterministic and offline: it reads committed Markdown
// contract blocks only. It never contacts an upstream, launches OpenCode, reads
// a real auth/config file, requires a credential, or authenticates a live
// consent or live result. It is the D24 guard-rail for the committed T18
// live-smoke contract (the closed six case IDs, the ten required target/case
// combinations, the forbidden content/secret fields and the explicit
// authorization flag), the future-record template defaults (NOT_RUN/missing,
// unknown cost never zero), the blank user-fill run card (no inherited quota or
// default spend) and the D24 readiness matrix (the ten unique target/case rows
// whose live column is permanently NOT_RUN). Authorized live records belong to
// the authoritative docs/evidence/live-smoke.md and are out of this offline
// scope.
package probe

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
)

// d24CaseIDs is the closed set of six P21/T18 cases. Order is the contract
// order; completeness is checked as a set by the assertion helpers.
var d24CaseIDs = []string{
	"go_new_session",
	"openrouter_new_session",
	"same_session_boundary",
	"tool_result_roundtrip",
	"client_cancel",
	"tui_restart_during_stream",
}

// d24RequiredTargetsByCase freezes the target binding of each case. The four
// later cases require both targets, so the total is exactly ten combinations.
var d24RequiredTargetsByCase = map[string][]string{
	"go_new_session":            {"opencode-go"},
	"openrouter_new_session":    {"openrouter"},
	"same_session_boundary":     {"opencode-go", "openrouter"},
	"tool_result_roundtrip":     {"opencode-go", "openrouter"},
	"client_cancel":             {"opencode-go", "openrouter"},
	"tui_restart_during_stream": {"opencode-go", "openrouter"},
}

// d24ForbiddenFields is the secret/content field set the contract must ban. It
// is compared as a set (contract order is irrelevant).
var d24ForbiddenFields = []string{
	"api_key", "access_token", "refresh_token", "prompt", "completion",
	"messages", "tool_arguments", "tool_results", "headers", "raw_request",
	"raw_response", "credential_path", "credential_value",
}

// d24LiveSmokePath is the committed contract doc. It already exists at BASE;
// no unknown T18 path is referenced.
const d24LiveSmokePath = "docs/evidence/live-smoke.md"

// d24ReadinessPath is the D24 offline-readiness doc authored by this task. The
// run-card check is RED until that artifact exists.
const d24ReadinessPath = "docs/evidence/d24/t18-offline-readiness.md"

// extractFenceContent returns the body of the first fenced block whose info
// string equals info. It is a plain line scanner so no Markdown dependency is
// introduced.
func extractFenceContent(t *testing.T, doc, info string) string {
	t.Helper()
	lines := strings.Split(doc, "\n")
	open := "```" + info
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == open {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatalf("no ```%s fenced block found", info)
	}
	var body []string
	for _, line := range lines[start+1:] {
		if strings.TrimSpace(line) == "```" {
			return strings.Join(body, "\n")
		}
		body = append(body, line)
	}
	t.Fatalf("unterminated ```%s fenced block", info)
	return ""
}

// extractMarkedBlock returns the body of the first fenced block found between
// the start and end HTML markers. It keeps the machine-checkable blank run card
// unambiguous even when the doc carries other fenced examples.
func extractMarkedBlock(t *testing.T, doc, startMarker, endMarker, info string) string {
	t.Helper()
	start := strings.Index(doc, startMarker)
	if start < 0 {
		t.Fatalf("missing start marker %q", startMarker)
	}
	end := strings.Index(doc[start:], endMarker)
	if end < 0 {
		t.Fatalf("missing end marker %q", endMarker)
	}
	return extractFenceContent(t, doc[start:start+end], info)
}

func TestD24LiveSmokeContractCoversSixCasesTenCombos(t *testing.T) {
	raw, err := os.ReadFile(repoEvidencePath(t, d24LiveSmokePath))
	if err != nil {
		t.Fatal(err)
	}
	fence := extractFenceContent(t, string(raw), "json")

	var contract struct {
		RequiredCases     []string            `json:"required_cases"`
		CaseIDEnum        []string            `json:"case_id_enum"`
		RequiresOneRecord bool                `json:"requires_one_record_per_required_target_case_combination"`
		RequiredTargets   map[string][]string `json:"required_targets_by_case"`
		AllowedStates     []string            `json:"allowed_states"`
		RequiresAuth      bool                `json:"requires_user_authorization_for_live"`
		ForbiddenFields   []string            `json:"forbidden_fields"`
	}
	if err := json.Unmarshal([]byte(fence), &contract); err != nil {
		t.Fatalf("live-smoke JSON contract is not valid JSON: %v", err)
	}

	if !sameStringSet(contract.RequiredCases, d24CaseIDs) {
		t.Fatalf("required_cases = %v, want the closed six %v", contract.RequiredCases, d24CaseIDs)
	}
	if !sameStringSet(contract.CaseIDEnum, d24CaseIDs) {
		t.Fatalf("case_id_enum = %v, want the closed six %v", contract.CaseIDEnum, d24CaseIDs)
	}
	if !contract.RequiresOneRecord {
		t.Fatal("contract must require one record per required target/case combination")
	}
	if !sameStringSet(contract.AllowedStates, []string{"PASS", "FAIL", "NOT_RUN"}) {
		t.Fatalf("allowed_states = %v, want PASS/FAIL/NOT_RUN only", contract.AllowedStates)
	}
	if !contract.RequiresAuth {
		t.Fatal("contract must require explicit user authorization before any live record")
	}

	// Exactly ten target/case combinations, with each case bound to the frozen
	// target set and no extra case.
	if len(contract.RequiredTargets) != len(d24CaseIDs) {
		t.Fatalf("required_targets_by_case has %d cases, want %d", len(contract.RequiredTargets), len(d24CaseIDs))
	}
	total := 0
	for _, caseID := range d24CaseIDs {
		want, ok := d24RequiredTargetsByCase[caseID]
		if !ok {
			t.Fatalf("no frozen target set for case %s", caseID)
		}
		got, present := contract.RequiredTargets[caseID]
		if !present {
			t.Fatalf("contract is missing required target binding for case %s", caseID)
		}
		if !sameStringSet(got, want) {
			t.Fatalf("case %s targets = %v, want %v", caseID, got, want)
		}
		for _, target := range got {
			if target != "opencode-go" && target != "openrouter" {
				t.Fatalf("case %s has unknown target %q", caseID, target)
			}
		}
		total += len(got)
	}
	if total != 10 {
		t.Fatalf("required target/case combinations = %d, want exactly 10", total)
	}

	// The forbidden secret/content field set must be present in full.
	missing := []string{}
	for _, want := range d24ForbiddenFields {
		if !containsString(contract.ForbiddenFields, want) {
			missing = append(missing, want)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("contract forbidden_fields is missing %v", missing)
	}
}

// TestD24LiveSmokeTemplateDefaults checks the committed future-record template
// defaults only. The original live result table is NOT asserted to be NOT_RUN
// here: an independently authorized future run may legitimately update the
// authoritative live-smoke.md table, and that update is out of this offline
// scope. This test deliberately makes no claim about current live results.
func TestD24LiveSmokeTemplateDefaults(t *testing.T) {
	raw, err := os.ReadFile(repoEvidencePath(t, d24LiveSmokePath))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)

	// The future-record template must default the outcome enums to NOT_RUN and
	// the usage state to missing; an unobserved cost is absent/nullable, never
	// zero.
	template := extractFenceContent(t, doc, "yaml")
	for _, want := range []string{
		`stream_outcome: "NOT_RUN"`,
		`tool_outcome: "NOT_RUN"`,
		`reasoning_outcome: "NOT_RUN"`,
		`cancel_outcome: "NOT_RUN"`,
		`usage_state: "missing"`,
		`billing_involved: false`,
		`session_existed: null`,
	} {
		if !strings.Contains(template, want) {
			t.Fatalf("record template must default %q", want)
		}
	}
	if strings.Contains(template, "0.50") || strings.Contains(template, "cost_usd: 0") {
		t.Fatal("record template must not default an unknown cost to zero")
	}
}

func TestD24RunCardIsBlankWithoutDefaultQuotaOrSpend(t *testing.T) {
	raw, err := os.ReadFile(repoEvidencePath(t, d24ReadinessPath))
	if err != nil {
		t.Fatal(err)
	}
	block := extractMarkedBlock(t, string(raw), "<!-- d24-run-card:start -->", "<!-- d24-run-card:end -->", "json")

	var card struct {
		Provider               []string `json:"provider"`
		Case                   []string `json:"case"`
		MaxAttemptsPerProvider *int     `json:"max_attempts_per_provider"`
		MaxOpenRouterSpendUSD  *float64 `json:"max_openrouter_spend_usd"`
		AuthorizationRef       string   `json:"authorization_ref"`
	}
	if err := json.Unmarshal([]byte(block), &card); err != nil {
		t.Fatalf("blank run card is not valid JSON: %v", err)
	}
	if len(card.Provider) != 0 {
		t.Fatalf("run card provider must be blank for the user to fill, got %v", card.Provider)
	}
	if len(card.Case) != 0 {
		t.Fatalf("run card case must be blank for the user to fill, got %v", card.Case)
	}
	if card.MaxAttemptsPerProvider != nil {
		t.Fatalf("run card must not carry a default attempts cap, got %d", *card.MaxAttemptsPerProvider)
	}
	if card.MaxOpenRouterSpendUSD != nil {
		t.Fatalf("run card must not carry a default USD cap (e.g. 0.50), got %v", *card.MaxOpenRouterSpendUSD)
	}
	if card.AuthorizationRef != "" {
		t.Fatalf("run card authorization_ref must be blank for the user to fill, got %q", card.AuthorizationRef)
	}
	for _, forbidden := range []string{"0.50", "0.5"} {
		if strings.Contains(block, forbidden) {
			t.Fatalf("run card must not hardcode the old default %q", forbidden)
		}
	}
}

// d24TableCells splits one Markdown table row into its actual cells. It accepts
// a row with or without the outer `|` delimiters (Markdown permits either) by
// removing at most the one empty field each outer pipe contributes, so interior
// cells are preserved and a row that omits the leading pipe is still parsed
// rather than silently ending the table.
func d24TableCells(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	line = strings.TrimSuffix(line, "|")
	cells := strings.Split(line, "|")
	for i := range cells {
		cells[i] = strings.TrimSpace(cells[i])
	}
	return cells
}

// d24IsSeparatorRow reports whether every cell is a Markdown header separator
// (`---`, `:--`, etc.) rather than data.
func d24IsSeparatorRow(cells []string) bool {
	if len(cells) == 0 {
		return false
	}
	for _, cell := range cells {
		if strings.Trim(cell, "-: ") != "" {
			return false
		}
	}
	return true
}

// d24MatrixRows returns the parsed data rows of the §1 D24 readiness matrix. It
// is scoped by the §1 heading and the stable table header (which names the
// `case_id` and `target` columns). The table ends only at a blank or pipe-free
// line, so an appended row that omits the leading pipe is still parsed; every
// numbered row then must validate, so an unknown or malformed row can never be
// silently skipped.
func d24MatrixRows(t *testing.T, doc string) [][]string {
	t.Helper()
	lines := strings.Split(doc, "\n")
	section := -1
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "## 1.") {
			section = i
			break
		}
	}
	if section < 0 {
		t.Fatal("§1 D24 readiness matrix section not found")
	}
	header := -1
	for i := section + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "## ") {
			break
		}
		if strings.Contains(trimmed, "|") &&
			strings.Contains(trimmed, "`case_id`") && strings.Contains(trimmed, "`target`") {
			header = i
			break
		}
	}
	if header < 0 {
		t.Fatal("§1 D24 readiness matrix table header not found")
	}
	var rows [][]string
	for i := header + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" || !strings.Contains(trimmed, "|") {
			break // true end of the table
		}
		cells := d24TableCells(trimmed)
		if d24IsSeparatorRow(cells) {
			continue // header separator row
		}
		rows = append(rows, cells)
	}
	if len(rows) == 0 {
		t.Fatal("§1 D24 readiness matrix table has no data rows")
	}
	return rows
}

// TestD24ReadinessMatrixTenUniqueTargetCaseRowsLiveNotRun guards the D24
// readiness matrix itself: exactly the ten frozen target/case rows, each unique,
// and every live cell permanently NOT_RUN. The D24 matrix is an immutable
// offline snapshot; authorized live records belong to the authoritative
// live-smoke.md and are out of this offline scope. Every numbered row in the §1
// matrix — with or without the outer pipe delimiters — must have the expected
// seven cells, a known case_id and a target allowed for that case; an unknown or
// malformed numbered row is a fatal error, never a silent skip.
func TestD24ReadinessMatrixTenUniqueTargetCaseRowsLiveNotRun(t *testing.T) {
	raw, err := os.ReadFile(repoEvidencePath(t, d24ReadinessPath))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, cells := range d24MatrixRows(t, string(raw)) {
		if len(cells) != 7 {
			t.Fatalf("D24 matrix row has %d cells, want 7: %v", len(cells), cells)
		}
		number := cells[0]
		index, err := strconv.Atoi(number)
		if err != nil {
			t.Fatalf("D24 matrix row number %q is not an integer: %v", number, cells)
		}
		caseID := strings.Trim(cells[1], "`")
		target := strings.Trim(cells[2], "`")
		wantTargets, ok := d24RequiredTargetsByCase[caseID]
		if !ok {
			t.Fatalf("D24 matrix row %d has unknown case_id %q", index, caseID)
		}
		if !containsString(wantTargets, target) {
			t.Fatalf("D24 matrix row %d (%s) has target %q, want one of %v", index, caseID, target, wantTargets)
		}
		key := caseID + "/" + target
		if seen[key] {
			t.Fatalf("duplicate D24 readiness matrix row %s", key)
		}
		seen[key] = true
		live := strings.Trim(cells[6], "`")
		if live != "NOT_RUN" {
			t.Fatalf("D24 matrix row %s claims live %q; this offline snapshot is permanently NOT_RUN", key, live)
		}
	}
	if len(seen) != 10 {
		t.Fatalf("D24 readiness matrix has %d target/case rows, want exactly 10", len(seen))
	}
	for caseID, targets := range d24RequiredTargetsByCase {
		for _, target := range targets {
			if !seen[caseID+"/"+target] {
				t.Fatalf("D24 readiness matrix is missing row %s/%s", caseID, target)
			}
		}
	}
}
