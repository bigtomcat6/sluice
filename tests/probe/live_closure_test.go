package probe

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLiveEvidenceUsesTypedSanitizedSchema(t *testing.T) {
	raw, err := os.ReadFile(repoEvidencePath(t, "evidence/m0/live-upstream-probe.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateLiveUpstreamEvidence(raw); err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"Bearer ", "sk-", "session_id", "authorization", "messages", "prompt"} {
		if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(marker)) {
			t.Fatalf("live evidence contains forbidden marker %q", marker)
		}
	}
}

func TestBunPinIsMachineReadableAndConsistent(t *testing.T) {
	raw, err := os.ReadFile(repoEvidencePath(t, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		PackageManager string `json:"packageManager"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		t.Fatal(err)
	}
	if pkg.PackageManager != "bun@1.3.14" {
		t.Fatalf("packageManager = %q, want bun@1.3.14", pkg.PackageManager)
	}
}

func TestSSEFixturesKeepDelimiterWithScopedWhitespaceRule(t *testing.T) {
	attrs, err := os.ReadFile(repoEvidencePath(t, ".gitattributes"))
	if err != nil {
		t.Fatal(err)
	}
	hasScopedRule := false
	for _, line := range strings.Split(string(attrs), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "tests/fixtures/wire/**/*.sse" {
			continue
		}
		for _, attr := range fields[1:] {
			if attr == "whitespace=-blank-at-eof" {
				hasScopedRule = true
			}
		}
	}
	if !hasScopedRule {
		t.Fatal("missing scoped blank-at-eof rule for SSE fixtures")
	}
	files, err := filepath.Glob(repoEvidencePath(t, "tests/fixtures/wire/*/*.sse"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no SSE fixtures found")
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(string(raw), "\n\n") {
			t.Errorf("%s does not end with an SSE event delimiter", file)
		}
	}
}

// TestLiveEvidenceRejectsInjectedValues proves the live schema constrains every
// field: prompt/session/token shapes injected at any position are rejected, as
// are marker-free values that only the enum/exact/accounting checks catch
// (unknown field, wrong path, wrong error status, over-cap request counts).
func TestLiveEvidenceRejectsInjectedValues(t *testing.T) {
	base, err := os.ReadFile(repoEvidencePath(t, "evidence/m0/live-upstream-probe.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateLiveUpstreamEvidence(base); err != nil {
		t.Fatalf("baseline live evidence rejected: %v", err)
	}
	const (
		prompt  = "Reply with the single word: ping"
		session = "ses_01JABCDEFGHJKMNPQRSTVWXYZ012"
		token   = "sk-live-abcdefghijklmnopqrstuvwxyz"
	)
	mutations := []struct {
		name  string
		path  []any
		value any
	}{
		{"probe prompt", []any{"probe"}, prompt},
		{"observed_on session", []any{"observed_on"}, session},
		{"opencode_go.endpoint_path token", []any{"opencode_go", "endpoint_path"}, token},
		{"opencode_go.method prompt", []any{"opencode_go", "method"}, prompt},
		{"opencode_go.session_header_names prompt", []any{"opencode_go", "session_header_names"}, []any{prompt}},
		{"opencode_go.usage_location token", []any{"opencode_go", "usage_location"}, token},
		{"opencode_go.finish_reason session", []any{"opencode_go", "finish_reason"}, session},
		{"opencode_go.reasoning_alias prompt", []any{"opencode_go", "reasoning_alias"}, prompt},
		{"opencode_go.error_envelope_id session", []any{"opencode_go", "error_envelope_id"}, session},
		{"opencode_go.error_envelope_status bad", []any{"opencode_go", "error_envelope_status"}, 200},
		{"opencode_go.inference_requests over cap", []any{"opencode_go", "inference_requests"}, 99},
		{"opencode_go.request accounting", []any{"opencode_go", "requests_attempted"}, 4},
		{"tool_roundtrip.status prompt", []any{"opencode_go", "tool_roundtrip", "status"}, prompt},
		{"tool_roundtrip.call_name token", []any{"opencode_go", "tool_roundtrip", "call_name"}, token},
		{"tool_roundtrip.first_finish_reason session", []any{"opencode_go", "tool_roundtrip", "first_finish_reason"}, session},
		{"cancellation.status token", []any{"opencode_go", "cancellation", "status"}, token},
		{"cancellation.retry_count nonzero", []any{"opencode_go", "cancellation", "retry_count"}, 1},
		{"cancellation.requests altered", []any{"opencode_go", "cancellation", "requests"}, 2},
		{"openrouter.status session", []any{"openrouter", "status"}, session},
		{"openrouter.reason_id prompt", []any{"openrouter", "reason_id"}, prompt},
		{"openrouter.spend_usd nonzero", []any{"openrouter", "spend_usd"}, 1.5},
		{"reasoning_details.provider prompt", []any{"reasoning_details", "provider"}, prompt},
		{"reasoning_details.status session", []any{"reasoning_details", "status"}, session},
		{"reasoning_details.status marker-free", []any{"reasoning_details", "status"}, "PAUSED"},
		{"reasoning_details.reason_id marker-free", []any{"reasoning_details", "reason_id"}, "marker_free_unknown_reason"},
		{"reasoning_details.probes nonzero on not_run", []any{"reasoning_details", "probes"}, 1},
		{"sanitization.rules[0] token", []any{"sanitization", "rules", 0}, token},
		{"unknown prompt field", []any{"prompt"}, prompt},
	}
	for _, tc := range mutations {
		var doc map[string]any
		if err := json.Unmarshal(base, &doc); err != nil {
			t.Fatal(err)
		}
		if err := setPath(doc, tc.path, tc.value); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		mutated, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateLiveUpstreamEvidence(mutated); err == nil {
			t.Errorf("%s: injected value was accepted at %v", tc.name, tc.path)
		}
	}
}

// TestLiveEvidenceRejectsTrailingJSON hardens strictDecode. It appends a
// marker-free second top-level JSON value (a prohibited-looking "session_id"
// field the raw marker scan does not catch) and malformed trailing closers.
// strictDecode must require the byte stream to end (io.EOF) after the first
// value instead of trusting Decoder.More(); the malformed-closer cases are the
// reproducible gap that More() silently accepted.
func TestLiveEvidenceRejectsTrailingJSON(t *testing.T) {
	base, err := os.ReadFile(repoEvidencePath(t, "evidence/m0/live-upstream-probe.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateLiveUpstreamEvidence(base); err != nil {
		t.Fatalf("baseline live evidence rejected: %v", err)
	}
	mutations := []struct {
		name   string
		suffix string
	}{
		{"marker-free second JSON object", "\n{\"session_id\":\"opaque-runtime-value\"}\n"},
		{"trailing malformed object closer", "}\n"},
		{"trailing malformed array closer", "]\n"},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			raw := append(append([]byte{}, base...), []byte(tc.suffix)...)
			if err := validateLiveUpstreamEvidence(raw); err == nil {
				t.Fatalf("trailing JSON %q must be rejected", tc.suffix)
			}
		})
	}
}

// TestLiveEvidenceRejectsImpossibleRequestAccounting is the fix-wave negative
// sample for live request accounting: negative counts, internally inconsistent
// counts, and a successful inference count that cannot cover the independently
// recorded successful basic/tool/cancellation/subsequent observations must all
// be rejected. Each mutant is marker-free, so only the accounting rules can
// reject it.
func TestLiveEvidenceRejectsImpossibleRequestAccounting(t *testing.T) {
	base, err := os.ReadFile(repoEvidencePath(t, "evidence/m0/live-upstream-probe.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateLiveUpstreamEvidence(base); err != nil {
		t.Fatalf("baseline live evidence rejected: %v", err)
	}
	type edit struct {
		path  []any
		value any
	}
	mutations := []struct {
		name  string
		edits []edit
	}{
		{
			name: "negative rejected_requests kept balanced by attempted",
			edits: []edit{
				{[]any{"opencode_go", "requests_attempted"}, 5},
				{[]any{"opencode_go", "inference_requests"}, 6},
				{[]any{"opencode_go", "rejected_requests"}, -1},
			},
		},
		{
			name: "negative attempted and rejected kept balanced",
			edits: []edit{
				{[]any{"opencode_go", "requests_attempted"}, -1},
				{[]any{"opencode_go", "inference_requests"}, 2},
				{[]any{"opencode_go", "rejected_requests"}, -3},
			},
		},
		{
			name: "negative inference count",
			edits: []edit{
				{[]any{"opencode_go", "requests_attempted"}, 5},
				{[]any{"opencode_go", "inference_requests"}, -1},
				{[]any{"opencode_go", "rejected_requests"}, 6},
			},
		},
		{
			name: "internally inconsistent accounting",
			edits: []edit{
				{[]any{"opencode_go", "requests_attempted"}, 9},
			},
		},
		{
			name: "successful inference count below recorded observations",
			edits: []edit{
				{[]any{"opencode_go", "requests_attempted"}, 4},
				{[]any{"opencode_go", "inference_requests"}, 4},
				{[]any{"opencode_go", "rejected_requests"}, 0},
			},
		},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			var doc map[string]any
			if err := json.Unmarshal(base, &doc); err != nil {
				t.Fatal(err)
			}
			for _, e := range tc.edits {
				if err := setPath(doc, e.path, e.value); err != nil {
					t.Fatalf("%v: %v", e.path, err)
				}
			}
			mutated, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if err := validateLiveUpstreamEvidence(mutated); err == nil {
				t.Fatal("impossible request accounting must be rejected")
			}
		})
	}
	// A balanced, non-negative accounting that still covers every recorded
	// successful observation must remain valid, so the rule is not over-tight.
	var okDoc map[string]any
	if err := json.Unmarshal(base, &okDoc); err != nil {
		t.Fatal(err)
	}
	for _, e := range []edit{
		{[]any{"opencode_go", "requests_attempted"}, 9},
		{[]any{"opencode_go", "inference_requests"}, 5},
		{[]any{"opencode_go", "rejected_requests"}, 4},
	} {
		if err := setPath(okDoc, e.path, e.value); err != nil {
			t.Fatalf("%v: %v", e.path, err)
		}
	}
	okRaw, err := json.Marshal(okDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateLiveUpstreamEvidence(okRaw); err != nil {
		t.Fatalf("balanced accounting covering all observations should validate: %v", err)
	}
}

// TestManifestRecordsAuthorizedLiveBackedByEvidence binds the manifest's
// authorized-live state to the typed live evidence and refuses any OpenRouter
// live-PASS overclaim while no credential exists.
func TestManifestRecordsAuthorizedLiveBackedByEvidence(t *testing.T) {
	root, manifest := loadManifest(t)
	if manifest.FixtureOrigin != "authorized_live" || !manifest.UserAuthorizedLive {
		t.Fatal("manifest must record the authorized live state")
	}
	if manifest.LiveEvidence == "" {
		t.Fatal("manifest must reference the live evidence file")
	}
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(manifest.LiveEvidence)))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateLiveUpstreamEvidence(data); err != nil {
		t.Fatal(err)
	}
	gates := map[string]string{}
	for _, gate := range manifest.LiveGates {
		gates[gate.ID] = gate.Status
	}
	for _, id := range []string{"go_upstream_wire", "authorized_live_calls"} {
		if gates[id] != "PASS" {
			t.Fatalf("gate %s = %q, want PASS", id, gates[id])
		}
	}
	if gates["openrouter_upstream_wire"] != "NOT_RUN" {
		t.Fatalf("openrouter gate overclaims without a credential: %q", gates["openrouter_upstream_wire"])
	}
	for _, profile := range manifest.Profiles {
		for _, c := range profile.Cases {
			if c.LiveUpstreamStatus == "PASS" && profile.TargetID == "openrouter" {
				t.Fatalf("openrouter case %s claims a live PASS without a credential", c.Name)
			}
		}
	}
}

// TestLiveEvidenceRejectsNotObservedWithSingleProbe is the fix-round-2 negative
// sample: the approved brief permits NOT_OBSERVED only after absence in exactly
// two controlled probes. The multi-field mutant clears the blocked reason id and
// changes the status away from NOT_RUN, so it cannot be rejected by the
// committed NOT_RUN tuple alone; only the NOT_OBSERVED => probes == 2 rule can
// reject it. A two-probe absence observation must still validate.
func TestLiveEvidenceRejectsNotObservedWithSingleProbe(t *testing.T) {
	base, err := os.ReadFile(repoEvidencePath(t, "evidence/m0/live-upstream-probe.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateLiveUpstreamEvidence(base); err != nil {
		t.Fatalf("baseline live evidence rejected: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(base, &doc); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		path  []any
		value any
	}{
		{[]any{"reasoning_details", "status"}, "NOT_OBSERVED"},
		{[]any{"reasoning_details", "reason_id"}, ""},
		{[]any{"reasoning_details", "probes"}, 1},
	} {
		if err := setPath(doc, m.path, m.value); err != nil {
			t.Fatalf("%v: %v", m.path, err)
		}
	}
	singleProbe, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateLiveUpstreamEvidence(singleProbe); err == nil {
		t.Fatal("NOT_OBSERVED with a single probe must be rejected")
	}
	if err := setPath(doc, []any{"reasoning_details", "probes"}, 2); err != nil {
		t.Fatal(err)
	}
	twoProbe, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateLiveUpstreamEvidence(twoProbe); err != nil {
		t.Fatalf("NOT_OBSERVED with two probes should validate: %v", err)
	}
}
