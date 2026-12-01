// Package probe holds offline validation of the M0/T01 protocol evidence.
//
// Every test here is synthetic and offline: it reads committed fixtures and
// sanitized evidence only. It must never contact an upstream, read user
// OpenCode auth files, or require paid credentials.
//
// Behavioral checks are fixture-bound: they resolve wire files from the parsed
// manifest's case list, so a manifest edit that redirects a case is caught.
// Evidence files are validated by typed, per-file schemas (position + type +
// value enums/hashes/patterns) rather than a permissive global key allowlist.
package probe

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

var requiredCases = []string{"stream", "nonstream", "reasoning", "tool_roundtrip", "cancel"}

var requiredToolVersions = []string{"go", "bun", "opentui", "solid-js", "opencode"}

// expectedEvidenceSchemaVersion is the only schema version the committed
// evidence files may declare; command log and typed validators must agree.
const expectedEvidenceSchemaVersion = 3

// Fixed roots for manifest references. Fixture and evidence references must
// resolve lexically under exactly one of these roots; absolute paths and any
// cleaned reference that escapes its root are rejected before any read.
const (
	fixtureRoot  = "tests/fixtures/wire/"
	evidenceRoot = "evidence/m0/"
)

var allowedStatuses = map[string]bool{"PASS": true, "FAIL": true, "NOT_RUN": true}

var allowedEvidenceLevels = map[string]bool{
	"synthetic":           true,
	"local_real_opencode": true,
	"public_catalog":      true,
	"live":                true,
}

type probeManifest struct {
	SchemaVersion      int               `json:"schema_version"`
	OpenCodeVersion    string            `json:"opencode_version"`
	ObservedOn         string            `json:"observed_on"`
	FixtureOrigin      string            `json:"fixture_origin"`
	UserAuthorizedLive bool              `json:"user_authorized_live"`
	ToolVersions       map[string]string `json:"tool_versions"`
	Profiles           []probeProfile    `json:"profiles"`
	Platforms          []probePlatform   `json:"platforms"`
	OpenCodeProbe      *probeOpenCode    `json:"opencode_probe"`
	LiveEvidence       string            `json:"live_evidence"`
	LiveGates          []probeGate       `json:"live_gates"`
}

type probeProfile struct {
	ID                      string      `json:"id"`
	TargetID                string      `json:"target_id"`
	ModelID                 string      `json:"model_id"`
	Endpoint                string      `json:"endpoint"`
	UpstreamSessionHeader   *string     `json:"upstream_session_header"`
	RequestHeaderAllowlist  []string    `json:"request_header_allowlist"`
	ResponseHeaderAllowlist []string    `json:"response_header_allowlist"`
	ReasoningRule           string      `json:"reasoning_rule"`
	Cases                   []probeCase `json:"cases"`
}

type probeCase struct {
	Name               string   `json:"name"`
	Status             string   `json:"status"`
	EvidenceLevel      string   `json:"evidence_level"`
	LiveUpstreamStatus string   `json:"live_upstream_status"`
	Fixtures           []string `json:"fixtures"`
	Result             string   `json:"result"`
}

type probePlatform struct {
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	Status    string `json:"status"`
	Toolchain string `json:"toolchain"`
	Runner    string `json:"runner"`
	Evidence  string `json:"evidence"`
	Result    string `json:"result"`
}

type probeOpenCode struct {
	Status          string          `json:"status"`
	EvidenceLevel   string          `json:"evidence_level"`
	OpenCodeVersion string          `json:"opencode_version"`
	Evidence        string          `json:"evidence"`
	Providers       []probeProvider `json:"providers"`
}

type probeProvider struct {
	Provider       string   `json:"provider"`
	Transport      string   `json:"transport"`
	SessionHeaders []string `json:"session_headers"`
}

type probeGate struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// expectedProfiles freezes the T01 mapping between the local logical model,
// both targets, and the verified model IDs from P03.1.
var expectedProfiles = map[string]struct {
	target string
	model  string
}{
	"go-deepseek-v1":         {target: "opencode-go", model: "deepseek-v4.1-flash"},
	"openrouter-deepseek-v1": {target: "openrouter", model: "deepseek/deepseek-v4.1-flash"},
}

var requiredLiveGates = []string{
	"go_upstream_wire",
	"openrouter_upstream_wire",
	"reasoning_details_roundtrip",
	"linux_native_start",
	"windows_native_start",
	"authorized_live_calls",
}

func liveAuthorized(m *probeManifest) bool {
	return m.FixtureOrigin == "authorized_live" && m.UserAuthorizedLive
}

// validateRepoReference rejects absolute paths and any cleaned reference that
// escapes the fixed root. It is purely lexical: the referenced target is never
// opened or stat-ed, so an escaping reference cannot be used to read a file.
func validateRepoReference(kind, rel, root string) error {
	if strings.TrimSpace(rel) == "" {
		return fmt.Errorf("%s reference is empty", kind)
	}
	normalized := strings.ReplaceAll(rel, "\\", "/")
	if strings.HasPrefix(normalized, "/") {
		return fmt.Errorf("%s reference %q must be relative to the repository", kind, rel)
	}
	if len(normalized) >= 2 && normalized[1] == ':' {
		return fmt.Errorf("%s reference %q must not be a drive-absolute path", kind, rel)
	}
	cleaned := path.Clean(normalized)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("%s reference %q escapes the repository root", kind, rel)
	}
	if !strings.HasPrefix(cleaned, root) || cleaned == strings.TrimSuffix(root, "/") {
		return fmt.Errorf("%s reference %q must stay under %s", kind, rel, root)
	}
	return nil
}

func validateManifest(raw []byte) error {
	var m probeManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("manifest is not valid JSON: %w", err)
	}
	if m.SchemaVersion != 1 {
		return errors.New("unsupported schema_version")
	}
	if m.OpenCodeVersion == "" || m.ObservedOn == "" {
		return errors.New("missing manifest identity")
	}
	if m.FixtureOrigin != "synthetic" && m.FixtureOrigin != "authorized_live" {
		return fmt.Errorf("invalid fixture origin %q", m.FixtureOrigin)
	}
	if m.FixtureOrigin == "authorized_live" && !m.UserAuthorizedLive {
		return errors.New("authorized_live origin requires user_authorized_live=true")
	}
	for _, tool := range requiredToolVersions {
		if strings.TrimSpace(m.ToolVersions[tool]) == "" {
			return fmt.Errorf("missing tool version %q", tool)
		}
	}
	if len(m.Profiles) != len(expectedProfiles) {
		return fmt.Errorf("expected %d profiles, got %d", len(expectedProfiles), len(m.Profiles))
	}
	seenProfiles := make(map[string]bool)
	for _, profile := range m.Profiles {
		want, ok := expectedProfiles[profile.ID]
		if !ok {
			return fmt.Errorf("unexpected profile id %q", profile.ID)
		}
		if seenProfiles[profile.ID] {
			return fmt.Errorf("duplicate profile id %q", profile.ID)
		}
		seenProfiles[profile.ID] = true
		if profile.TargetID != want.target || profile.ModelID != want.model {
			return fmt.Errorf("profile %s must map to target %s model %s, got %s/%s",
				profile.ID, want.target, want.model, profile.TargetID, profile.ModelID)
		}
		if profile.Endpoint == "" || profile.ReasoningRule == "" {
			return fmt.Errorf("profile %s lacks endpoint or reasoning rule", profile.ID)
		}
		if len(profile.RequestHeaderAllowlist) == 0 || len(profile.ResponseHeaderAllowlist) == 0 {
			return fmt.Errorf("profile %s lacks a header allowlist", profile.ID)
		}
		seenCases := make(map[string]bool)
		for _, c := range profile.Cases {
			if !allowedStatuses[c.Status] {
				return fmt.Errorf("case %s/%s has invalid status %q", profile.ID, c.Name, c.Status)
			}
			if !allowedEvidenceLevels[c.EvidenceLevel] {
				return fmt.Errorf("case %s/%s has invalid evidence level %q", profile.ID, c.Name, c.EvidenceLevel)
			}
			if !allowedStatuses[c.LiveUpstreamStatus] {
				return fmt.Errorf("case %s/%s has invalid live_upstream_status %q", profile.ID, c.Name, c.LiveUpstreamStatus)
			}
			if len(c.Fixtures) == 0 || strings.TrimSpace(c.Result) == "" {
				return fmt.Errorf("case %s/%s lacks evidence", profile.ID, c.Name)
			}
			for _, rel := range c.Fixtures {
				if err := validateRepoReference("fixture", rel, fixtureRoot); err != nil {
					return fmt.Errorf("case %s/%s: %w", profile.ID, c.Name, err)
				}
			}
			if seenCases[c.Name] {
				return fmt.Errorf("profile %s has duplicate case %s", profile.ID, c.Name)
			}
			seenCases[c.Name] = true
			if c.EvidenceLevel == "live" && c.Status != "NOT_RUN" && !liveAuthorized(&m) {
				return fmt.Errorf("case %s/%s claims a live result without authorization", profile.ID, c.Name)
			}
			if c.LiveUpstreamStatus == "PASS" && !liveAuthorized(&m) {
				return fmt.Errorf("case %s/%s claims a live upstream PASS without authorization", profile.ID, c.Name)
			}
			if c.LiveUpstreamStatus == "PASS" && c.EvidenceLevel == "synthetic" {
				return fmt.Errorf("case %s/%s cannot derive a live PASS from a synthetic fixture", profile.ID, c.Name)
			}
		}
		for _, name := range requiredCases {
			if !seenCases[name] {
				return fmt.Errorf("profile %s missing case %s", profile.ID, name)
			}
		}
	}
	if m.OpenCodeProbe == nil {
		return errors.New("missing opencode_probe observation")
	}
	if !allowedStatuses[m.OpenCodeProbe.Status] {
		return errors.New("invalid opencode_probe status")
	}
	if m.OpenCodeProbe.EvidenceLevel != "local_real_opencode" {
		return errors.New("opencode_probe must be local_real_opencode evidence")
	}
	if m.OpenCodeProbe.OpenCodeVersion == "" || m.OpenCodeProbe.Evidence == "" {
		return errors.New("opencode_probe lacks version or evidence reference")
	}
	if err := validateRepoReference("evidence", m.OpenCodeProbe.Evidence, evidenceRoot); err != nil {
		return err
	}
	if len(m.OpenCodeProbe.Providers) == 0 {
		return errors.New("opencode_probe records no providers")
	}
	for _, p := range m.OpenCodeProbe.Providers {
		if p.Provider == "" || len(p.SessionHeaders) == 0 {
			return errors.New("opencode_probe provider lacks identity or session header")
		}
	}
	if liveAuthorized(&m) {
		if m.LiveEvidence == "" {
			return errors.New("authorized_live manifest must reference live evidence")
		}
		if err := validateRepoReference("evidence", m.LiveEvidence, evidenceRoot); err != nil {
			return err
		}
	}
	seenGates := make(map[string]bool)
	for _, gate := range m.LiveGates {
		if !allowedStatuses[gate.Status] {
			return fmt.Errorf("live gate %s has invalid status %q", gate.ID, gate.Status)
		}
		if gate.ID == "" || strings.TrimSpace(gate.Reason) == "" {
			return fmt.Errorf("live gate %q lacks identity or reason", gate.ID)
		}
		seenGates[gate.ID] = true
	}
	for _, id := range requiredLiveGates {
		if !seenGates[id] {
			return fmt.Errorf("missing live gate %s", id)
		}
	}
	requiredPlatforms := map[string]bool{
		"darwin/arm64":  false,
		"linux/amd64":   false,
		"windows/amd64": false,
	}
	for _, platform := range m.Platforms {
		key := platform.OS + "/" + platform.Arch
		if _, ok := requiredPlatforms[key]; !ok {
			continue
		}
		if !allowedStatuses[platform.Status] {
			return fmt.Errorf("platform %s has invalid status %q", key, platform.Status)
		}
		if platform.Evidence == "" || strings.TrimSpace(platform.Result) == "" {
			return fmt.Errorf("platform %s lacks evidence or result", key)
		}
		if err := validateRepoReference("evidence", platform.Evidence, evidenceRoot); err != nil {
			return fmt.Errorf("platform %s: %w", key, err)
		}
		if platform.Status == "PASS" && strings.TrimSpace(platform.Runner) == "" {
			return fmt.Errorf("platform %s claims PASS without a native runner reference", key)
		}
		requiredPlatforms[key] = true
	}
	for platform, present := range requiredPlatforms {
		if !present {
			return fmt.Errorf("missing platform result %s", platform)
		}
	}
	return nil
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../.."))
}

func loadManifest(t *testing.T) (string, probeManifest) {
	t.Helper()
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "tests/fixtures/profiles/manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateManifest(raw); err != nil {
		t.Fatal(err)
	}
	var m probeManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return root, m
}

func resolveCase(m probeManifest, profileID, caseName string) (probeProfile, probeCase, bool) {
	for _, p := range m.Profiles {
		if p.ID != profileID {
			continue
		}
		for _, c := range p.Cases {
			if c.Name == caseName {
				return p, c, true
			}
		}
	}
	return probeProfile{}, probeCase{}, false
}

// ---------------------------------------------------------------------------
// Fixture parsing helpers
// ---------------------------------------------------------------------------

func parseSSEEvents(data []byte) ([]map[string]any, bool, error) {
	var events []map[string]any
	done := false
	for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			return nil, false, fmt.Errorf("unexpected SSE line %q", line)
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			done = true
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			return nil, false, fmt.Errorf("invalid SSE JSON event: %w", err)
		}
		events = append(events, event)
	}
	return events, done, nil
}

func parseRequest(data []byte) (map[string]any, map[string]any, error) {
	var request map[string]any
	if err := json.Unmarshal(data, &request); err != nil {
		return nil, nil, err
	}
	body, _ := request["body"].(map[string]any)
	if body == nil {
		return nil, nil, errors.New("request fixture has no body object")
	}
	return request, body, nil
}

func choiceDeltas(event map[string]any) []map[string]any {
	var deltas []map[string]any
	choices, _ := event["choices"].([]any)
	for _, raw := range choices {
		choice, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if delta, ok := choice["delta"].(map[string]any); ok {
			deltas = append(deltas, delta)
		}
	}
	return deltas
}

func lastFinishReason(events []map[string]any) string {
	reason := ""
	for _, event := range events {
		choices, _ := event["choices"].([]any)
		for _, raw := range choices {
			choice, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if value, ok := choice["finish_reason"].(string); ok && value != "" {
				reason = value
			}
		}
	}
	return reason
}

func hasUsage(events []map[string]any) bool {
	for _, event := range events {
		if usage, ok := event["usage"]; ok && usage != nil {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Case-specific semantic invariants (byte-based so negative tests can mutate)
// ---------------------------------------------------------------------------

func checkStreamBytes(request, response []byte, wantModel string) error {
	_, body, err := parseRequest(request)
	if err != nil {
		return err
	}
	if body["model"] != wantModel {
		return fmt.Errorf("stream request model = %v, want %s", body["model"], wantModel)
	}
	if body["stream"] != true {
		return fmt.Errorf("stream request stream = %v, want true", body["stream"])
	}
	events, done, err := parseSSEEvents(response)
	if err != nil {
		return err
	}
	if !done {
		return errors.New("stream response never sends [DONE]")
	}
	if len(events) == 0 {
		return errors.New("stream response has no events")
	}
	if !hasUsage(events) {
		return errors.New("stream response has no usage event")
	}
	if got := lastFinishReason(events); got == "" {
		return errors.New("stream response never reports a finish_reason")
	}
	return nil
}

func checkNonstreamBytes(request, response []byte, wantModel string) error {
	_, body, err := parseRequest(request)
	if err != nil {
		return err
	}
	if body["model"] != wantModel {
		return fmt.Errorf("nonstream request model = %v, want %s", body["model"], wantModel)
	}
	if body["stream"] != false {
		return fmt.Errorf("nonstream request stream = %v, want false", body["stream"])
	}
	var completion map[string]any
	if err := json.Unmarshal(response, &completion); err != nil {
		return err
	}
	if _, ok := completion["usage"].(map[string]any); !ok {
		return errors.New("nonstream response has no usage object")
	}
	choices, _ := completion["choices"].([]any)
	if len(choices) == 0 {
		return errors.New("nonstream response has no choices")
	}
	return nil
}

func checkReasoningBytes(request, response []byte) error {
	if _, _, err := parseRequest(request); err != nil {
		return err
	}
	events, _, err := parseSSEEvents(response)
	if err != nil {
		return err
	}
	var reasoning, content strings.Builder
	for _, event := range events {
		for _, delta := range choiceDeltas(event) {
			if value, ok := delta["reasoning_content"].(string); ok {
				reasoning.WriteString(value)
			}
			if value, ok := delta["reasoning"].(string); ok {
				reasoning.WriteString(value)
			}
			if details, ok := delta["reasoning_details"].([]any); ok {
				for _, raw := range details {
					if detail, ok := raw.(map[string]any); ok {
						if text, ok := detail["text"].(string); ok {
							reasoning.WriteString(text)
						}
					}
				}
			}
			if value, ok := delta["content"].(string); ok {
				content.WriteString(value)
			}
		}
	}
	if reasoning.Len() == 0 || content.Len() == 0 {
		return fmt.Errorf("reasoning fixture needs both reasoning and content, got reasoning=%q content=%q",
			reasoning.String(), content.String())
	}
	if strings.Contains(content.String(), reasoning.String()) {
		return fmt.Errorf("reasoning text leaked into content: %q", content.String())
	}
	return nil
}

// checkReasoningContinuationBytes proves the opaque reasoning_details emitted by
// the upstream response are preserved verbatim when the client returns them in
// the next request's history. It requires a non-empty, signed detail set and
// compares the decoded objects exactly, so any dropped, reordered or rewritten
// field (including the opaque signature) is rejected.
func checkReasoningContinuationBytes(response, continueRequest []byte) error {
	events, _, err := parseSSEEvents(response)
	if err != nil {
		return err
	}
	var responseDetails []any
	for _, event := range events {
		for _, delta := range choiceDeltas(event) {
			details, ok := delta["reasoning_details"].([]any)
			if !ok {
				continue
			}
			responseDetails = append(responseDetails, details...)
		}
	}
	if len(responseDetails) == 0 {
		return errors.New("reasoning response carries no reasoning_details to preserve")
	}
	for _, raw := range responseDetails {
		detail, ok := raw.(map[string]any)
		if !ok {
			return errors.New("reasoning detail is not a JSON object")
		}
		if signature, ok := detail["signature"].(string); !ok || signature == "" {
			return errors.New("reasoning detail is missing its opaque signature")
		}
	}

	_, body, err := parseRequest(continueRequest)
	if err != nil {
		return err
	}
	messages, _ := body["messages"].([]any)
	var historyDetails []any
	found := false
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		if message["role"] != "assistant" {
			continue
		}
		if details, ok := message["reasoning_details"].([]any); ok {
			historyDetails = details
			found = true
		}
	}
	if !found {
		return errors.New("reasoning continuation has no assistant reasoning_details")
	}
	if !reflect.DeepEqual(responseDetails, historyDetails) {
		return fmt.Errorf("reasoning_details were not preserved verbatim: response=%v history=%v",
			responseDetails, historyDetails)
	}
	return nil
}

func checkToolRoundtripBytes(request1, response1, request2, response2 []byte) error {
	_, body1, err := parseRequest(request1)
	if err != nil {
		return err
	}
	tools, _ := body1["tools"].([]any)
	hasAdd := false
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		if fn["name"] == "add" {
			hasAdd = true
		}
	}
	if !hasAdd {
		return errors.New("first round does not declare the add tool")
	}

	events1, _, err := parseSSEEvents(response1)
	if err != nil {
		return err
	}
	var callID, name, args string
	for _, event := range events1 {
		for _, delta := range choiceDeltas(event) {
			calls, _ := delta["tool_calls"].([]any)
			for _, raw := range calls {
				call, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if id, ok := call["id"].(string); ok && id != "" {
					callID = id
				}
				fn, _ := call["function"].(map[string]any)
				if n, ok := fn["name"].(string); ok && n != "" {
					name = n
				}
				if a, ok := fn["arguments"].(string); ok {
					args += a
				}
			}
		}
	}
	if callID == "" || name != "add" {
		return fmt.Errorf("tool call not captured: id=%q name=%q", callID, name)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(args), &parsed); err != nil {
		return fmt.Errorf("argument shards did not reassemble: %q", args)
	}
	if parsed["a"] != float64(2) || parsed["b"] != float64(3) {
		return fmt.Errorf("reassembled arguments = %v, want a=2 b=3", parsed)
	}
	if got := lastFinishReason(events1); got != "tool_calls" {
		return fmt.Errorf("first round finish_reason = %q, want tool_calls", got)
	}

	_, body2, err := parseRequest(request2)
	if err != nil {
		return err
	}
	messages, _ := body2["messages"].([]any)
	sawAssistantCall, sawToolResult := false, false
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		if calls, ok := message["tool_calls"].([]any); ok {
			for _, callRaw := range calls {
				call, _ := callRaw.(map[string]any)
				if call["id"] == callID {
					sawAssistantCall = true
				}
			}
		}
		if message["role"] == "tool" && message["tool_call_id"] == callID && message["content"] == "5" {
			sawToolResult = true
		}
	}
	if !sawAssistantCall || !sawToolResult {
		return fmt.Errorf("continuation does not reference call %q (assistant=%v tool=%v)",
			callID, sawAssistantCall, sawToolResult)
	}

	events2, _, err := parseSSEEvents(response2)
	if err != nil {
		return err
	}
	if got := lastFinishReason(events2); got != "stop" {
		return fmt.Errorf("final round finish_reason = %q, want stop", got)
	}
	return nil
}

func checkCancelBytes(request, observation []byte) error {
	_, body, err := parseRequest(request)
	if err != nil {
		return err
	}
	if body["stream"] != true {
		return fmt.Errorf("cancel request stream = %v, want true", body["stream"])
	}
	var obs map[string]any
	if err := json.Unmarshal(observation, &obs); err != nil {
		return err
	}
	if obs["scenario"] != "client_cancel" {
		return fmt.Errorf("cancel observation scenario = %v", obs["scenario"])
	}
	observed, _ := obs["observed"].(map[string]any)
	if observed == nil {
		return errors.New("cancel observation has no observed object")
	}
	if observed["request_context_cancelled"] != true {
		return errors.New("cancel observation does not cancel the request context")
	}
	if observed["upstream_body_closed"] != true {
		return errors.New("cancel observation does not close the upstream body")
	}
	if observed["router_retry_count"] != float64(0) {
		return fmt.Errorf("cancel observation retry count = %v, want 0", observed["router_retry_count"])
	}
	if observed["recorded_status"] != "cancelled" {
		return fmt.Errorf("cancel observation status = %v, want cancelled", observed["recorded_status"])
	}
	return nil
}

// validateFixtureSet resolves every manifest case fixture, parses it, scans for
// secret markers, and runs the case-specific invariant. It returns an error
// instead of failing the test so mutation tests can assert rejection.
func validateFixtureSet(root string, m probeManifest) error {
	for _, profile := range m.Profiles {
		for _, c := range profile.Cases {
			fixtures := make(map[string][]byte, len(c.Fixtures))
			for _, rel := range c.Fixtures {
				data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
				if err != nil {
					return fmt.Errorf("%s/%s: %w", profile.ID, c.Name, err)
				}
				if strings.HasSuffix(rel, ".json") {
					var body any
					if err := json.Unmarshal(data, &body); err != nil {
						return fmt.Errorf("%s is not valid JSON: %w", rel, err)
					}
				}
				if strings.HasSuffix(rel, ".sse") {
					if _, _, err := parseSSEEvents(data); err != nil {
						return fmt.Errorf("%s: %w", rel, err)
					}
				}
				if err := secretMarkerError(rel, data); err != nil {
					return err
				}
				fixtures[rel] = data
			}
			if err := checkCaseInvariants(profile, c, fixtures); err != nil {
				return fmt.Errorf("%s/%s: %w", profile.ID, c.Name, err)
			}
		}
	}
	return nil
}

func fixtureBySuffix(t *testing.T, c probeCase, suffix string) []byte {
	t.Helper()
	for _, rel := range c.Fixtures {
		if strings.HasSuffix(rel, suffix) {
			data, err := os.ReadFile(filepath.Join(repoRoot(t), filepath.FromSlash(rel)))
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
	}
	t.Fatalf("case %s has no fixture ending %q (fixtures: %v)", c.Name, suffix, c.Fixtures)
	return nil
}

func pickFixture(c probeCase, suffix string) (string, bool) {
	for _, rel := range c.Fixtures {
		if strings.HasSuffix(rel, suffix) {
			return rel, true
		}
	}
	return "", false
}

// checkCaseInvariants maps a case name to its semantic contract using fixtures
// resolved from the manifest case itself.
func checkCaseInvariants(profile probeProfile, c probeCase, fixtures map[string][]byte) error {
	bySuffix := func(suffix string) ([]byte, bool) {
		rel, ok := pickFixture(c, suffix)
		if !ok {
			return nil, false
		}
		return fixtures[rel], true
	}
	switch c.Name {
	case "stream":
		request, okR := bySuffix("stream-request.json")
		response, okS := bySuffix("stream-response.sse")
		if !okR || !okS {
			return errors.New("stream case must bind a request and an SSE response")
		}
		return checkStreamBytes(request, response, profile.ModelID)
	case "nonstream":
		request, okR := bySuffix("nonstream-request.json")
		response, okS := bySuffix("nonstream-response.json")
		if !okR || !okS {
			return errors.New("nonstream case must bind a request and a JSON response")
		}
		return checkNonstreamBytes(request, response, profile.ModelID)
	case "reasoning":
		request, okR := bySuffix("reasoning-request.json")
		response, okS := bySuffix("reasoning-response.sse")
		if !okR || !okS {
			return errors.New("reasoning case must bind a request and an SSE response")
		}
		if err := checkReasoningBytes(request, response); err != nil {
			return err
		}
		if continuation, ok := bySuffix("reasoning-continue-request.json"); ok {
			return checkReasoningContinuationBytes(response, continuation)
		}
		return nil
	case "tool_roundtrip":
		request1, ok1 := bySuffix("tool-roundtrip-request-1.json")
		response1, ok2 := bySuffix("tool-roundtrip-response-1.sse")
		request2, ok3 := bySuffix("tool-roundtrip-request-2.json")
		response2, ok4 := bySuffix("tool-roundtrip-response-2.sse")
		if !ok1 || !ok2 || !ok3 || !ok4 {
			return errors.New("tool_roundtrip case must bind two request/response rounds")
		}
		return checkToolRoundtripBytes(request1, response1, request2, response2)
	case "cancel":
		request, okR := bySuffix("cancel-request.json")
		observation, okO := bySuffix("cancel-observation.json")
		if !okR || !okO {
			return errors.New("cancel case must bind a request and an observation")
		}
		return checkCancelBytes(request, observation)
	default:
		return fmt.Errorf("no invariant defined for case %q", c.Name)
	}
}

// ---------------------------------------------------------------------------
// Fixture secret scan (coarse, for hand-authored fixtures only)
// ---------------------------------------------------------------------------

func secretMarkerError(name string, data []byte) error {
	for _, forbidden := range []string{
		"api_key", "access_token", "refresh_token", "Bearer TEST_", "sk-",
		"ses_", "TEST_LOCAL_PROBE_KEY", "BEGIN PRIVATE KEY",
	} {
		if strings.Contains(string(data), forbidden) {
			return fmt.Errorf("%s contains forbidden secret marker %q", name, forbidden)
		}
	}
	return nil
}

func assertNoSecretMarkers(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := secretMarkerError(name, data); err != nil {
		t.Error(err)
	}
}

func repoEvidencePath(t *testing.T, rel string) string {
	t.Helper()
	return filepath.Join(repoRoot(t), filepath.FromSlash(rel))
}

// ---------------------------------------------------------------------------
// Typed evidence schemas (position + type + value constrained; no free text)
// ---------------------------------------------------------------------------

var (
	sha256Re    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	dateRe      = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	semverRe    = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	goVersionRe = regexp.MustCompile(`^go\d+\.\d+\.\d+$`)
)

// forbiddenEvidenceRaw lists substrings that must never appear in a committed
// evidence file: session ids, tokens, known credential markers and the synthetic
// prompt text used during capture.
var forbiddenEvidenceRaw = []string{
	"ses_", "sk-", "Bearer ", "access_token", "refresh_token", "-----BEGIN",
	"Reply with the single word", "Say hello", "You are a helpful",
}

type openCodeProbeEvidence struct {
	SchemaVersion   int    `json:"schema_version"`
	Probe           string `json:"probe"`
	Status          string `json:"status"`
	EvidenceLevel   string `json:"evidence_level"`
	OpenCodeVersion string `json:"opencode_version"`
	ObservedOn      string `json:"observed_on"`
	Host            struct {
		OS        string `json:"os"`
		Arch      string `json:"arch"`
		OSVersion string `json:"os_version"`
	} `json:"host"`
	Isolation struct {
		XDGDirsIsolated    bool   `json:"xdg_dirs_isolated"`
		CredentialSource   string `json:"credential_source"`
		Upstream           string `json:"upstream"`
		PaidUpstreamCalled bool   `json:"paid_upstream_called"`
		RealAuthFileRead   bool   `json:"real_auth_file_read"`
	} `json:"isolation"`
	Sanitization struct {
		Version int      `json:"version"`
		Rules   []string `json:"rules"`
	} `json:"sanitization"`
	Runs []struct {
		Run      string `json:"run"`
		Provider string `json:"provider"`
		Model    string `json:"model"`
		Command  struct {
			Binary     string `json:"binary"`
			Subcommand string `json:"subcommand"`
			ModelRef   string `json:"model_ref"`
			Format     string `json:"format"`
			Thinking   bool   `json:"thinking"`
		} `json:"command"`
		Exchanges []struct {
			Request struct {
				Method                  string   `json:"method"`
				Path                    string   `json:"path"`
				HeaderNames             []string `json:"header_names"`
				SensitiveHeadersPresent []string `json:"sensitive_headers_present"`
				SessionHeadersPresent   []string `json:"session_headers_present"`
				SessionHeadersEqual     *bool    `json:"session_headers_equal"`
				Body                    struct {
					Model           string   `json:"model"`
					Stream          bool     `json:"stream"`
					MessageCount    int      `json:"message_count"`
					ToolCount       int      `json:"tool_count"`
					ToolChoice      *string  `json:"tool_choice"`
					ReasoningEffort *string  `json:"reasoning_effort"`
					Temperature     *float64 `json:"temperature"`
					MaxTokens       *int     `json:"max_tokens"`
					StreamOptions   *struct {
						IncludeUsage bool `json:"include_usage"`
					} `json:"stream_options"`
				} `json:"body"`
			} `json:"request"`
			Response struct {
				HTTPStatus    int    `json:"http_status"`
				ContentType   string `json:"content_type"`
				Streamed      bool   `json:"streamed"`
				SSEEventCount int    `json:"sse_event_count"`
				DoneSent      bool   `json:"done_sent"`
			} `json:"response"`
		} `json:"exchanges"`
		ClientOutcome struct {
			ExitCode                   int            `json:"exit_code"`
			EventCounts                map[string]int `json:"event_counts"`
			ReasoningPartPresent       bool           `json:"reasoning_part_present"`
			ContentPartPresent         bool           `json:"content_part_present"`
			ReasoningTextEqualsContent bool           `json:"reasoning_text_equals_content"`
			ReasoningMergedIntoContent bool           `json:"reasoning_merged_into_content"`
		} `json:"client_outcome"`
	} `json:"runs"`
	FindingIDs []string `json:"finding_ids"`
}

type openTUIEvidence struct {
	SchemaVersion int    `json:"schema_version"`
	Probe         string `json:"probe"`
	ObservedOn    string `json:"observed_on"`
	Host          struct {
		OS   string `json:"os"`
		Arch string `json:"arch"`
	} `json:"host"`
	InstalledVersions struct {
		Go       string `json:"go"`
		BunHost  string `json:"bun_host"`
		OpenCode string `json:"opencode"`
	} `json:"installed_versions"`
	LockedVersions struct {
		Bun          string `json:"bun"`
		OpenTUICore  string `json:"opentui_core"`
		OpenTUISolid string `json:"opentui_solid"`
		SolidJS      string `json:"solid_js"`
		NativePkg    string `json:"native_package"`
	} `json:"locked_versions"`
	BunDownload struct {
		URL      string `json:"url"`
		SHA256   string `json:"sha256"`
		ReasonID string `json:"reason_id"`
	} `json:"bun_download"`
	Build struct {
		CommandID        string `json:"command_id"`
		Target           string `json:"target"`
		Artifact         string `json:"artifact"`
		ArtifactSHA256   string `json:"artifact_sha256"`
		NativeLibrary    string `json:"native_library"`
		NativeLibrarySHA string `json:"native_library_sha256"`
		Standalone       bool   `json:"standalone"`
	} `json:"build"`
	HostBunBuild struct {
		Bun     string `json:"bun"`
		Status  string `json:"status"`
		ErrorID string `json:"error_id"`
	} `json:"host_bun_build"`
	Platforms []struct {
		OS                string `json:"os"`
		Arch              string `json:"arch"`
		Status            string `json:"status"`
		CommandID         string `json:"command_id"`
		PathHasBunOrNode  bool   `json:"path_has_bun_or_node"`
		NativeLibraryLoad bool   `json:"native_library_loaded"`
		ScreenRendered    bool   `json:"screen_rendered"`
		Phases            []struct {
			Phase             string `json:"phase"`
			Bun               string `json:"bun"`
			NativeLibraryLoad bool   `json:"native_library_loaded"`
		} `json:"phases"`
		ResultID string `json:"result_id"`
	} `json:"platforms"`
}

func strictDecode(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	// Decoder.More() only reports whether another element remains in the
	// current array/object and can accept malformed trailing bytes; require the
	// stream to actually end after the first value instead.
	var trailing json.RawMessage
	switch err := decoder.Decode(&trailing); err {
	case io.EOF:
		return nil
	case nil:
		return errors.New("evidence has trailing JSON values")
	default:
		return fmt.Errorf("evidence has trailing data: %w", err)
	}
}

func scanEvidenceRaw(raw []byte) error {
	for _, marker := range forbiddenEvidenceRaw {
		if bytes.Contains(raw, []byte(marker)) {
			return fmt.Errorf("evidence contains forbidden raw marker %q", marker)
		}
	}
	return nil
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// sameStringSet reports whether two string lists contain the same values,
// ignoring order but not multiplicity. It is used to compare the captured
// session-header names against the frozen contract rather than trusting any
// nonempty subset.
func sameStringSet(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	remaining := make(map[string]int, len(want))
	for _, value := range want {
		remaining[value]++
	}
	for _, value := range got {
		if remaining[value] == 0 {
			return false
		}
		remaining[value]--
	}
	return true
}

func validateAllowedHeaders(names []string, allowed map[string]bool) error {
	for _, name := range names {
		if !allowed[name] {
			return fmt.Errorf("unexpected header name %q", name)
		}
	}
	return nil
}

var openCodeHeaderNames = map[string]bool{
	"accept": true, "accept-encoding": true, "authorization": true, "connection": true,
	"content-length": true, "content-type": true, "host": true, "user-agent": true,
	"x-opencode-client": true, "x-opencode-project": true, "x-opencode-request": true,
	"x-opencode-session": true, "x-session-affinity": true, "x-session-id": true,
}

var openCodeModels = map[string]bool{"deepseek-v4.1-flash": true, "deepseek-auto": true}

var openCodeProviders = map[string]bool{"opencode-go": true, "local-router": true}

var openCodeRunIDs = map[string]bool{
	"built_in_provider":          true,
	"custom_provider":            true,
	"built_in_provider_thinking": true,
}

var requiredOpenCodeRunIDs = []string{
	"built_in_provider",
	"custom_provider",
	"built_in_provider_thinking",
}

// openCodeRunSpec is the frozen identity a run id must prove: the exact
// provider, model, thinking flag and session-header contract captured by the
// local OpenCode probe. It is shared by the evidence validator and the manifest
// transport cross-check so neither can drift from the other.
type openCodeRunSpec struct {
	provider       string
	model          string
	thinking       bool
	transport      string
	sessionHeaders []string
	headersEqual   bool // the custom pair must record session_headers_equal=true
}

// expectedOpenCodeRuns freezes the T01 run mapping. built-in OpenCode providers
// send a single x-opencode-session header; the Router-facing custom provider is
// modelled by local-router and must carry exactly the x-session-affinity +
// x-session-id pair with recorded equality.
var expectedOpenCodeRuns = map[string]openCodeRunSpec{
	"built_in_provider": {
		provider: "opencode-go", model: "deepseek-v4.1-flash", thinking: false,
		transport: "built-in", sessionHeaders: []string{"x-opencode-session"},
	},
	"custom_provider": {
		provider: "local-router", model: "deepseek-auto", thinking: false,
		transport:      "custom OpenAI-compatible",
		sessionHeaders: []string{"x-session-affinity", "x-session-id"},
		headersEqual:   true,
	},
	"built_in_provider_thinking": {
		provider: "opencode-go", model: "deepseek-v4.1-flash", thinking: true,
		transport: "built-in", sessionHeaders: []string{"x-opencode-session"},
	},
}

var evidenceOSNames = map[string]bool{"darwin": true, "linux": true, "windows": true}

var evidenceArchNames = map[string]bool{"arm64": true, "amd64": true, "x64": true}

var allowedEventCountKeys = map[string]bool{
	"step-start": true, "step-finish": true, "text": true, "reasoning": true, "tool": true,
}

var requiredFindingIDs = []string{
	"builtin_single_session_header",
	"custom_session_header_pair",
	"auxiliary_title_request",
	"stream_default_with_tools",
	"reasoning_part_separate_from_content",
	"upstream_wire_not_run",
}

func validateOpenCodeProbeEvidence(raw []byte) error {
	if err := scanEvidenceRaw(raw); err != nil {
		return err
	}
	var ev openCodeProbeEvidence
	if err := strictDecode(raw, &ev); err != nil {
		return err
	}
	if ev.SchemaVersion != expectedEvidenceSchemaVersion || ev.Probe != "opencode_local_synthetic_upstream" ||
		ev.Status != "PASS" || ev.EvidenceLevel != "local_real_opencode" ||
		ev.OpenCodeVersion != "1.18.31" {
		return errors.New("unexpected opencode probe identity")
	}
	if !dateRe.MatchString(ev.ObservedOn) {
		return fmt.Errorf("bad observed_on %q", ev.ObservedOn)
	}
	if ev.Host.OS != "darwin" || ev.Host.Arch != "arm64" || !semverRe.MatchString(ev.Host.OSVersion) {
		return errors.New("unexpected host metadata")
	}
	if !ev.Isolation.XDGDirsIsolated ||
		ev.Isolation.CredentialSource != "synthetic_probe_credential" ||
		ev.Isolation.Upstream != "local_synthetic_http_probe" ||
		ev.Isolation.PaidUpstreamCalled || ev.Isolation.RealAuthFileRead {
		return errors.New("isolation claims are not the expected safe values")
	}
	wantRules := []string{"header_names_only", "structural_body_counts", "no_prompt_text",
		"no_session_values", "no_credentials", "no_tool_arguments"}
	if ev.Sanitization.Version != 1 || len(ev.Sanitization.Rules) != len(wantRules) {
		return errors.New("unexpected sanitization declaration")
	}
	for _, rule := range wantRules {
		if !containsString(ev.Sanitization.Rules, rule) {
			return fmt.Errorf("sanitization rule %q missing", rule)
		}
	}
	if len(ev.Runs) < len(requiredOpenCodeRunIDs) {
		return errors.New("expected at least three probe runs")
	}
	sawCustomPair := false
	sawThinkingReasoning := false
	seenRunIDs := map[string]bool{}
	for _, run := range ev.Runs {
		if !openCodeRunIDs[run.Run] {
			return fmt.Errorf("run %q is not a known run id", run.Run)
		}
		if seenRunIDs[run.Run] {
			return fmt.Errorf("duplicate run id %q", run.Run)
		}
		seenRunIDs[run.Run] = true
		want := expectedOpenCodeRuns[run.Run]
		if !openCodeProviders[run.Provider] || !openCodeModels[run.Model] {
			return fmt.Errorf("run %s has unexpected provider/model", run.Run)
		}
		if run.Provider != want.provider || run.Model != want.model {
			return fmt.Errorf("run %s is bound to provider/model %s/%s, got %s/%s",
				run.Run, want.provider, want.model, run.Provider, run.Model)
		}
		if run.Command.Thinking != want.thinking {
			return fmt.Errorf("run %s thinking = %v, want %v", run.Run, run.Command.Thinking, want.thinking)
		}
		if run.Command.Binary != "opencode" || run.Command.Subcommand != "run" ||
			run.Command.Format != "json" {
			return fmt.Errorf("run %s has unexpected command structure", run.Run)
		}
		if run.Command.ModelRef != run.Provider+"/"+run.Model {
			return fmt.Errorf("run %s command model_ref does not match provider/model", run.Run)
		}
		if len(run.Exchanges) == 0 {
			return fmt.Errorf("run %s recorded no exchanges", run.Run)
		}
		for _, exchange := range run.Exchanges {
			req := exchange.Request
			if req.Method != "POST" || req.Path != "/v1/chat/completions" {
				return fmt.Errorf("run %s has unexpected request line", run.Run)
			}
			if err := validateAllowedHeaders(req.HeaderNames, openCodeHeaderNames); err != nil {
				return fmt.Errorf("run %s: %w", run.Run, err)
			}
			if err := validateAllowedHeaders(req.SensitiveHeadersPresent, map[string]bool{"authorization": true}); err != nil {
				return fmt.Errorf("run %s sensitive headers: %w", run.Run, err)
			}
			if err := validateAllowedHeaders(req.SessionHeadersPresent, map[string]bool{
				"x-opencode-session": true, "x-session-affinity": true, "x-session-id": true,
			}); err != nil {
				return fmt.Errorf("run %s session headers: %w", run.Run, err)
			}
			if req.Body.Model != run.Model || !req.Body.Stream {
				return fmt.Errorf("run %s body does not match model/stream expectations", run.Run)
			}
			if req.Body.MessageCount < 0 || req.Body.ToolCount < 0 {
				return fmt.Errorf("run %s has negative counts", run.Run)
			}
			if req.Body.ToolChoice != nil && *req.Body.ToolChoice != "auto" {
				return fmt.Errorf("run %s has unexpected tool_choice", run.Run)
			}
			if req.Body.ReasoningEffort != nil && *req.Body.ReasoningEffort != "low" {
				return fmt.Errorf("run %s has unexpected reasoning_effort", run.Run)
			}
			if req.Body.Temperature != nil && *req.Body.Temperature != 0.5 {
				return fmt.Errorf("run %s has unexpected temperature", run.Run)
			}
			if req.Body.MaxTokens != nil && *req.Body.MaxTokens <= 0 {
				return fmt.Errorf("run %s has invalid max_tokens", run.Run)
			}
			if exchange.Response.HTTPStatus != 200 ||
				exchange.Response.ContentType != "text/event-stream" ||
				!exchange.Response.Streamed || exchange.Response.SSEEventCount <= 0 ||
				!exchange.Response.DoneSent {
				return fmt.Errorf("run %s has unexpected response outcome", run.Run)
			}
			if !sameStringSet(req.SessionHeadersPresent, want.sessionHeaders) {
				return fmt.Errorf("run %s session headers %v do not match the frozen contract %v",
					run.Run, req.SessionHeadersPresent, want.sessionHeaders)
			}
			if want.headersEqual {
				if req.SessionHeadersEqual == nil || !*req.SessionHeadersEqual {
					return fmt.Errorf("run %s custom session headers equality not captured", run.Run)
				}
				sawCustomPair = true
			} else if req.SessionHeadersEqual != nil {
				return fmt.Errorf("run %s must not record session header equality", run.Run)
			}
		}
		outcome := run.ClientOutcome
		if outcome.ExitCode != 0 {
			return fmt.Errorf("run %s exit code %d", run.Run, outcome.ExitCode)
		}
		for key, count := range outcome.EventCounts {
			if !allowedEventCountKeys[key] || count < 0 {
				return fmt.Errorf("run %s has unexpected event count key %q", run.Run, key)
			}
		}
		if outcome.ReasoningMergedIntoContent {
			return fmt.Errorf("run %s reports reasoning merged into content", run.Run)
		}
		if outcome.ReasoningPartPresent && outcome.ContentPartPresent {
			sawThinkingReasoning = true
		}
	}
	for _, id := range requiredOpenCodeRunIDs {
		if !seenRunIDs[id] {
			return fmt.Errorf("missing required run id %q", id)
		}
	}
	if !sawCustomPair {
		return errors.New("no exchange captured the custom x-session-affinity/x-session-id pair")
	}
	if !sawThinkingReasoning {
		return errors.New("no run captured a separate reasoning and content part")
	}
	for _, id := range requiredFindingIDs {
		if !containsString(ev.FindingIDs, id) {
			return fmt.Errorf("missing finding id %q", id)
		}
	}
	for _, id := range ev.FindingIDs {
		if !containsString(requiredFindingIDs, id) {
			return fmt.Errorf("unexpected finding id %q", id)
		}
	}
	return nil
}

// validateOpenCodeTransportDeclaration cross-checks the manifest's
// opencode_probe provider contract against the same frozen run identity the
// evidence validator enforces. A manifest that declares a different transport
// or session-header set than the validated evidence is rejected, so the two
// sources cannot drift apart.
func validateOpenCodeTransportDeclaration(m *probeManifest) error {
	if m.OpenCodeProbe == nil {
		return errors.New("missing opencode_probe observation")
	}
	declared := make(map[string]probeProvider, len(m.OpenCodeProbe.Providers))
	for _, p := range m.OpenCodeProbe.Providers {
		if p.Provider == "" {
			return errors.New("opencode_probe records a provider with no identity")
		}
		if _, dup := declared[p.Provider]; dup {
			return fmt.Errorf("opencode_probe declares provider %q more than once", p.Provider)
		}
		declared[p.Provider] = p
	}
	wantByProvider := make(map[string]openCodeRunSpec, len(expectedOpenCodeRuns))
	for _, spec := range expectedOpenCodeRuns {
		if existing, ok := wantByProvider[spec.provider]; ok {
			if existing.transport != spec.transport || !sameStringSet(existing.sessionHeaders, spec.sessionHeaders) {
				return fmt.Errorf("conflicting expected declaration for provider %q", spec.provider)
			}
		}
		wantByProvider[spec.provider] = spec
	}
	for provider, spec := range wantByProvider {
		dec, ok := declared[provider]
		if !ok {
			return fmt.Errorf("opencode_probe does not declare provider %q", provider)
		}
		if dec.Transport != spec.transport {
			return fmt.Errorf("opencode_probe provider %q transport = %q, want %q",
				provider, dec.Transport, spec.transport)
		}
		if !sameStringSet(dec.SessionHeaders, spec.sessionHeaders) {
			return fmt.Errorf("opencode_probe provider %q session headers %v do not match %v",
				provider, dec.SessionHeaders, spec.sessionHeaders)
		}
	}
	if len(declared) != len(wantByProvider) {
		return errors.New("opencode_probe declares an unexpected provider")
	}
	return nil
}

// validateOpenCodeProbeEvidenceBound validates the local probe evidence against
// the frozen run identity and cross-checks the manifest transport declaration,
// so neither a mutated evidence file nor a drifted manifest can pass.
func validateOpenCodeProbeEvidenceBound(raw []byte, m *probeManifest) error {
	if err := validateOpenCodeTransportDeclaration(m); err != nil {
		return err
	}
	return validateOpenCodeProbeEvidence(raw)
}

func validateOpenTUIEvidence(raw []byte) error {
	if err := scanEvidenceRaw(raw); err != nil {
		return err
	}
	var ev openTUIEvidence
	if err := strictDecode(raw, &ev); err != nil {
		return err
	}
	if ev.SchemaVersion != expectedEvidenceSchemaVersion || ev.Probe != "opentui_native_packaging" || !dateRe.MatchString(ev.ObservedOn) {
		return errors.New("unexpected packaging evidence identity")
	}
	if ev.Host.OS != "darwin" || ev.Host.Arch != "arm64" {
		return errors.New("unexpected packaging host")
	}
	if !goVersionRe.MatchString(ev.InstalledVersions.Go) ||
		!semverRe.MatchString(ev.InstalledVersions.BunHost) ||
		ev.InstalledVersions.OpenCode != "1.18.31" {
		return errors.New("unexpected installed versions")
	}
	if ev.LockedVersions.Bun != "1.3.14" || ev.LockedVersions.OpenTUICore != "0.5.11" ||
		ev.LockedVersions.OpenTUISolid != "0.5.11" || ev.LockedVersions.SolidJS != "1.9.15" ||
		ev.LockedVersions.NativePkg != "0.5.11" {
		return errors.New("unexpected locked versions")
	}
	if ev.BunDownload.URL != "https://github.com/oven-sh/bun/releases/download/bun-v1.3.14/bun-darwin-aarch64.zip" ||
		!sha256Re.MatchString(ev.BunDownload.SHA256) ||
		ev.BunDownload.ReasonID != "host_bun_incompatible" {
		return errors.New("unexpected bun download record")
	}
	if ev.Build.CommandID != "build_probe_script" || ev.Build.Target != "bun-darwin-arm64" ||
		ev.Build.Artifact != "dist/probe-tui" ||
		!sha256Re.MatchString(ev.Build.ArtifactSHA256) ||
		ev.Build.NativeLibrary != "node_modules/@opentui/core-darwin-arm64/libopentui.dylib" ||
		!sha256Re.MatchString(ev.Build.NativeLibrarySHA) || !ev.Build.Standalone {
		return errors.New("unexpected build record")
	}
	if ev.HostBunBuild.Bun != "1.2.20" || ev.HostBunBuild.Status != "FAIL" ||
		ev.HostBunBuild.ErrorID != "babel_debug_not_a_function" {
		return errors.New("unexpected host build record")
	}
	seen := map[string]string{}
	for _, platform := range ev.Platforms {
		if !evidenceOSNames[platform.OS] || !evidenceArchNames[platform.Arch] {
			return fmt.Errorf("platform has unexpected os/arch %q/%q", platform.OS, platform.Arch)
		}
		key := platform.OS + "/" + platform.Arch
		seen[key] = platform.Status
		switch platform.Status {
		case "PASS":
			if platform.CommandID != "compiled_start_stripped_path" ||
				platform.PathHasBunOrNode || !platform.NativeLibraryLoad ||
				!platform.ScreenRendered || platform.ResultID != "native_start_pass" {
				return fmt.Errorf("platform %s PASS record is inconsistent", key)
			}
			if len(platform.Phases) == 0 {
				return fmt.Errorf("platform %s PASS has no phase records", key)
			}
			for _, phase := range platform.Phases {
				if (phase.Phase != "native_resolved" && phase.Phase != "rendered") ||
					phase.Bun != "1.3.14" || !phase.NativeLibraryLoad {
					return fmt.Errorf("platform %s has an inconsistent phase record", key)
				}
			}
		case "NOT_RUN":
			if platform.ResultID != "not_run_no_native_runner" {
				return fmt.Errorf("platform %s NOT_RUN has unexpected result id", key)
			}
		default:
			return fmt.Errorf("platform %s has unexpected status %q", key, platform.Status)
		}
	}
	if seen["darwin/arm64"] != "PASS" || seen["linux/amd64"] != "NOT_RUN" || seen["windows/amd64"] != "NOT_RUN" {
		return errors.New("unexpected platform status matrix")
	}
	return nil
}

// liveStatuses are the honest gate outcomes; "live" evidence may still be
// PARTIAL/NOT_RUN per provider.
var liveStatuses = map[string]bool{"PASS": true, "FAIL": true, "NOT_RUN": true}

// liveUpstreamEvidence is the strictly typed, sanitized schema for the
// authorized live OpenCode Go / OpenRouter wire probe. Every string field is
// value/enum constrained and every structure is positional, so a prompt,
// session id or credential injected into any field is rejected by the checks
// rather than by a self-attested redaction boolean.
type liveUpstreamEvidence struct {
	SchemaVersion      int    `json:"schema_version"`
	Probe              string `json:"probe"`
	ObservedOn         string `json:"observed_on"`
	EvidenceLevel      string `json:"evidence_level"`
	UserAuthorizedLive bool   `json:"user_authorized_live"`
	OpenCodeVersion    string `json:"opencode_version"`
	Host               struct {
		OS   string `json:"os"`
		Arch string `json:"arch"`
	} `json:"host"`
	Caps struct {
		OpenCodeGoMaxInferenceRequests int     `json:"opencode_go_max_inference_requests"`
		OpenRouterMaxInferenceRequests int     `json:"openrouter_max_inference_requests"`
		OpenRouterMaxSpendUSD          float64 `json:"openrouter_max_spend_usd"`
	} `json:"caps"`
	OpenCodeGo struct {
		Status                   string   `json:"status"`
		RequestsAttempted        int      `json:"requests_attempted"`
		InferenceRequests        int      `json:"inference_requests"`
		RejectedRequests         int      `json:"rejected_requests"`
		EndpointPath             string   `json:"endpoint_path"`
		Method                   string   `json:"method"`
		RequestContentType       string   `json:"request_content_type"`
		StreamContentType        string   `json:"stream_content_type"`
		Stream                   bool     `json:"stream"`
		SessionHeaderNames       []string `json:"session_header_names"`
		UsageLocation            string   `json:"usage_location"`
		FinishReason             string   `json:"finish_reason"`
		ReasoningAlias           string   `json:"reasoning_alias"`
		ProviderCostFieldPresent bool     `json:"provider_cost_field_present"`
		ErrorEnvelopeID          string   `json:"error_envelope_id"`
		ErrorEnvelopeStatus      int      `json:"error_envelope_status"`
		ErrorEnvelopeContentType string   `json:"error_envelope_content_type"`
		ToolRoundtrip            struct {
			Status                    string `json:"status"`
			CallName                  string `json:"call_name"`
			CallIDPresent             bool   `json:"call_id_present"`
			ArgumentFragmentCount     int    `json:"argument_fragment_count"`
			ArgumentsReassembled      bool   `json:"arguments_reassembled"`
			FirstFinishReason         string `json:"first_finish_reason"`
			SecondFinishReason        string `json:"second_finish_reason"`
			HistoryReferencesCallID   bool   `json:"history_references_call_id"`
			FinalAnswerContainsResult bool   `json:"final_answer_contains_result"`
			Requests                  int    `json:"requests"`
		} `json:"tool_roundtrip"`
		Cancellation struct {
			Status                     string `json:"status"`
			DownstreamCancelObserved   bool   `json:"downstream_cancel_observed"`
			RequestContextCancelled    bool   `json:"request_context_cancelled"`
			UpstreamBodyClosed         bool   `json:"upstream_body_closed"`
			RetryCount                 int    `json:"retry_count"`
			DispatchCount              int    `json:"dispatch_count"`
			FirstEventReceived         bool   `json:"first_event_received"`
			SubsequentRequestSucceeded bool   `json:"subsequent_request_succeeded"`
			Requests                   int    `json:"requests"`
		} `json:"cancellation"`
	} `json:"opencode_go"`
	OpenRouter struct {
		Status             string  `json:"status"`
		ReasonID           string  `json:"reason_id"`
		CredentialSourceID string  `json:"credential_source_id"`
		RequestsAttempted  int     `json:"requests_attempted"`
		SpendUSD           float64 `json:"spend_usd"`
	} `json:"openrouter"`
	ReasoningDetails struct {
		Status                string `json:"status"`
		Provider              string `json:"provider"`
		ReasonID              string `json:"reason_id"`
		Probes                int    `json:"probes"`
		PreservationInvariant string `json:"preservation_invariant"`
	} `json:"reasoning_details"`
	Sanitization struct {
		Version int      `json:"version"`
		Rules   []string `json:"rules"`
	} `json:"sanitization"`
}

func validateLiveUpstreamEvidence(raw []byte) error {
	if err := scanEvidenceRaw(raw); err != nil {
		return err
	}
	var ev liveUpstreamEvidence
	if err := strictDecode(raw, &ev); err != nil {
		return err
	}
	if ev.SchemaVersion != expectedEvidenceSchemaVersion || ev.Probe != "live_upstream_wire" ||
		ev.EvidenceLevel != "live" || !ev.UserAuthorizedLive || ev.OpenCodeVersion != "1.18.31" {
		return errors.New("unexpected live evidence identity")
	}
	if !dateRe.MatchString(ev.ObservedOn) {
		return fmt.Errorf("bad live observed_on %q", ev.ObservedOn)
	}
	if ev.Host.OS != "darwin" || ev.Host.Arch != "arm64" {
		return errors.New("unexpected live evidence host")
	}
	if ev.Caps.OpenCodeGoMaxInferenceRequests != 10 ||
		ev.Caps.OpenRouterMaxInferenceRequests != 10 ||
		ev.Caps.OpenRouterMaxSpendUSD != 0.5 {
		return errors.New("unexpected live caps")
	}
	goEv := ev.OpenCodeGo
	if !liveStatuses[goEv.Status] {
		return errors.New("invalid opencode_go status")
	}
	if goEv.RequestsAttempted < 0 || goEv.InferenceRequests < 0 || goEv.RejectedRequests < 0 {
		return errors.New("opencode_go request counts must be non-negative")
	}
	if goEv.RequestsAttempted != goEv.InferenceRequests+goEv.RejectedRequests {
		return errors.New("opencode_go request accounting is inconsistent")
	}
	if goEv.InferenceRequests > ev.Caps.OpenCodeGoMaxInferenceRequests {
		return errors.New("opencode_go exceeds the authorized inference cap")
	}
	if goEv.EndpointPath != "/zen/go/v1/chat/completions" || goEv.Method != "POST" ||
		goEv.RequestContentType != "application/json" ||
		goEv.StreamContentType != "text/event-stream" || !goEv.Stream {
		return errors.New("unexpected opencode_go wire envelope")
	}
	if len(goEv.SessionHeaderNames) != 1 || goEv.SessionHeaderNames[0] != "x-opencode-session" {
		return fmt.Errorf("unexpected opencode_go session header names %v", goEv.SessionHeaderNames)
	}
	if goEv.UsageLocation != "final_content_chunk" || goEv.FinishReason != "stop" ||
		goEv.ReasoningAlias != "reasoning_content" {
		return errors.New("unexpected opencode_go stream observation")
	}
	if goEv.ErrorEnvelopeID != "unknown_model_unauthorized" ||
		goEv.ErrorEnvelopeStatus != 401 ||
		goEv.ErrorEnvelopeContentType != "text/plain;charset=UTF-8" {
		return errors.New("unexpected opencode_go error envelope")
	}
	tr := goEv.ToolRoundtrip
	if tr.Requests < 0 || tr.ArgumentFragmentCount < 0 {
		return errors.New("opencode_go tool_roundtrip counts must be non-negative")
	}
	if !liveStatuses[tr.Status] || tr.CallName != "add" || !tr.CallIDPresent ||
		tr.ArgumentFragmentCount <= 0 || !tr.ArgumentsReassembled ||
		tr.FirstFinishReason != "tool_calls" || tr.SecondFinishReason != "stop" ||
		!tr.HistoryReferencesCallID || !tr.FinalAnswerContainsResult || tr.Requests != 2 {
		return errors.New("unexpected opencode_go tool roundtrip observation")
	}
	cn := goEv.Cancellation
	if cn.Requests < 0 || cn.RetryCount < 0 || cn.DispatchCount < 0 {
		return errors.New("opencode_go cancellation counts must be non-negative")
	}
	if !liveStatuses[cn.Status] || !cn.DownstreamCancelObserved ||
		!cn.RequestContextCancelled || !cn.UpstreamBodyClosed || cn.RetryCount != 0 ||
		cn.DispatchCount != 1 || !cn.FirstEventReceived || !cn.SubsequentRequestSucceeded ||
		cn.Requests != cn.DispatchCount {
		return errors.New("unexpected opencode_go cancellation observation")
	}
	// The declared successful inference count must cover every independently
	// recorded successful live observation: the basic wire exchange, each tool
	// roundtrip request, the cancelled dispatch, and the subsequent request.
	// Counting distinct observations (rather than summing all request fields)
	// avoids double-counting the same upstream call.
	minimumInferences := 0
	if goEv.Status == "PASS" {
		minimumInferences++
	}
	if tr.Status == "PASS" {
		minimumInferences += tr.Requests
	}
	if cn.Status == "PASS" {
		minimumInferences += cn.Requests
		if cn.SubsequentRequestSucceeded {
			minimumInferences++
		}
	}
	if goEv.InferenceRequests < minimumInferences {
		return fmt.Errorf("opencode_go inference_requests %d does not cover %d successful live observations",
			goEv.InferenceRequests, minimumInferences)
	}
	if ev.OpenRouter.Status != "NOT_RUN" || ev.OpenRouter.ReasonID != "no_safe_runtime_credential" ||
		ev.OpenRouter.RequestsAttempted != 0 || ev.OpenRouter.SpendUSD != 0 {
		return errors.New("unexpected openrouter observation")
	}
	if ev.OpenRouter.CredentialSourceID != "none_discovered" {
		return errors.New("unexpected openrouter credential source")
	}
	rd := ev.ReasoningDetails
	if rd.Provider != "openrouter" || rd.PreservationInvariant != "PASS" {
		return errors.New("unexpected reasoning_details observation")
	}
	switch rd.Status {
	case "NOT_RUN":
		// The current blocked state must be exactly the recorded tuple; an
		// arbitrary marker-free reason id or a nonzero probe count is rejected.
		if rd.ReasonID != "openrouter_blocked_no_safe_credential" || rd.Probes != 0 {
			return errors.New("unexpected reasoning_details NOT_RUN tuple")
		}
	case "NOT_OBSERVED":
		// Absence is only honest after exactly two controlled probes.
		if rd.ReasonID != "" || rd.Probes != 2 {
			return errors.New("unexpected reasoning_details NOT_OBSERVED tuple")
		}
	case "OBSERVED":
		// A positive observation records no reason id and one to two probes.
		if rd.ReasonID != "" || rd.Probes < 1 || rd.Probes > 2 {
			return errors.New("unexpected reasoning_details OBSERVED tuple")
		}
	default:
		return errors.New("unexpected reasoning_details status")
	}
	wantRules := []string{"header_names_only", "structural_body_counts", "no_input_text",
		"no_session_values", "no_credentials", "no_tool_arguments"}
	if ev.Sanitization.Version != 1 || len(ev.Sanitization.Rules) != len(wantRules) {
		return errors.New("unexpected live sanitization declaration")
	}
	for _, rule := range wantRules {
		if !containsString(ev.Sanitization.Rules, rule) {
			return fmt.Errorf("live sanitization rule %q missing", rule)
		}
	}
	return nil
}

func validateEvidenceFile(rel string, raw []byte) error {
	switch filepath.Base(rel) {
	case "opencode-local-probe.json":
		return validateOpenCodeProbeEvidence(raw)
	case "opentui-packaging.json":
		return validateOpenTUIEvidence(raw)
	case "live-upstream-probe.json":
		return validateLiveUpstreamEvidence(raw)
	default:
		return fmt.Errorf("no typed schema registered for %s", rel)
	}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// TestRejectIncompleteProbeManifest is the kept negative sample from the RED
// step: an incomplete manifest must never authorize implementation.
func TestRejectIncompleteProbeManifest(t *testing.T) {
	raw := []byte(`{"schema_version":1,"profiles":[]}`)
	if err := validateManifest(raw); err == nil {
		t.Fatal("incomplete evidence must not authorize implementation")
	}
}

// TestRejectLivePassWithoutAuthorization proves the validator refuses to let a
// synthetic manifest claim live upstream results.
func TestRejectLivePassWithoutAuthorization(t *testing.T) {
	raw, err := os.ReadFile(repoEvidencePath(t, "tests/fixtures/profiles/manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["fixture_origin"] = "synthetic"
	m["user_authorized_live"] = false
	profiles := m["profiles"].([]any)
	first := profiles[0].(map[string]any)
	cases := first["cases"].([]any)
	c0 := cases[0].(map[string]any)
	c0["evidence_level"] = "live"
	c0["status"] = "PASS"
	mutated, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateManifest(mutated); err == nil {
		t.Fatal("a live PASS without authorization must be rejected")
	}
}

// TestRejectUnknownProfileMapping proves the fixed T01 target/model mapping is
// enforced rather than trusted from the fixture author.
func TestRejectUnknownProfileMapping(t *testing.T) {
	raw, err := os.ReadFile(repoEvidencePath(t, "tests/fixtures/profiles/manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	profiles := m["profiles"].([]any)
	first := profiles[0].(map[string]any)
	first["model_id"] = "deepseek-v9-imaginary"
	mutated, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateManifest(mutated); err == nil {
		t.Fatal("an unverified model mapping must be rejected")
	}
}

// TestProbeManifestAndFixtures is the GREEN check: the committed manifest is
// complete, every manifest-referenced fixture parses, meets its case-specific
// semantic contract, and every referenced evidence file passes its typed,
// sanitizing schema.
func TestProbeManifestAndFixtures(t *testing.T) {
	root, manifest := loadManifest(t)
	if err := validateFixtureSet(root, manifest); err != nil {
		t.Fatal(err)
	}
	for _, ref := range append([]string{manifest.OpenCodeProbe.Evidence, manifest.LiveEvidence}, platformEvidence(manifest)...) {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(ref)))
		if err != nil {
			t.Errorf("evidence %s: %v", ref, err)
			continue
		}
		if err := validateEvidenceFile(ref, data); err != nil {
			t.Errorf("evidence %s rejected: %v", ref, err)
		}
	}
	ocRaw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(manifest.OpenCodeProbe.Evidence)))
	if err != nil {
		t.Fatalf("opencode evidence %s: %v", manifest.OpenCodeProbe.Evidence, err)
	}
	if err := validateOpenCodeProbeEvidenceBound(ocRaw, &manifest); err != nil {
		t.Errorf("opencode evidence rejected against the manifest transport declaration: %v", err)
	}
}

func platformEvidence(m probeManifest) []string {
	var refs []string
	for _, p := range m.Platforms {
		if p.Evidence != "" {
			refs = append(refs, p.Evidence)
		}
	}
	return refs
}

// TestEvidenceFilesPassTypedSchema validates both committed evidence files.
func TestEvidenceFilesPassTypedSchema(t *testing.T) {
	for _, rel := range []string{
		"evidence/m0/opencode-local-probe.json",
		"evidence/m0/opentui-packaging.json",
	} {
		data, err := os.ReadFile(repoEvidencePath(t, rel))
		if err != nil {
			t.Fatal(err)
		}
		if err := validateEvidenceFile(rel, data); err != nil {
			t.Errorf("%s rejected: %v", rel, err)
		}
	}
}

// TestEvidenceTypedSchemaRejectsInjectedSecrets proves the typed schemas reject
// injected synthetic prompt/session/token values; sanitization is not merely
// self-attested by booleans.
// setPath replaces a value inside a decoded JSON document. Path segments are
// string map keys or int slice indexes; the final segment is overwritten.
func setPath(root any, path []any, value any) error {
	cur := root
	for i, seg := range path {
		last := i == len(path)-1
		switch key := seg.(type) {
		case string:
			object, ok := cur.(map[string]any)
			if !ok {
				return fmt.Errorf("path %v: expected an object", path[:i+1])
			}
			if last {
				object[key] = value
				return nil
			}
			cur = object[key]
		case int:
			array, ok := cur.([]any)
			if !ok {
				return fmt.Errorf("path %v: expected an array", path[:i+1])
			}
			if key < 0 || key >= len(array) {
				return fmt.Errorf("path %v: index out of range", path[:i+1])
			}
			if last {
				array[key] = value
				return nil
			}
			cur = array[key]
		default:
			return fmt.Errorf("path %v: invalid segment type", path[:i+1])
		}
	}
	return errors.New("empty mutation path")
}

// TestEvidenceTypedSchemaRejectsInjectedSecrets injects realistic prompt,
// session and token strings into every string field of both evidence schemas
// (plus an unknown field and a bad hash) and requires each mutant to be
// rejected. The baseline must still validate.
func TestEvidenceTypedSchemaRejectsInjectedSecrets(t *testing.T) {
	const (
		probeRel     = "evidence/m0/opencode-local-probe.json"
		packagingRel = "evidence/m0/opentui-packaging.json"
		prompt       = "Reply with the single word: ping"
		session      = "ses_01JABCDEFGHJKMNPQRSTVWXYZ012"
		token        = "sk-live-abcdefghijklmnopqrstuvwxyz"
	)

	baseProbe, err := os.ReadFile(repoEvidencePath(t, probeRel))
	if err != nil {
		t.Fatal(err)
	}
	basePackaging, err := os.ReadFile(repoEvidencePath(t, packagingRel))
	if err != nil {
		t.Fatal(err)
	}
	for rel, raw := range map[string][]byte{probeRel: baseProbe, packagingRel: basePackaging} {
		if err := validateEvidenceFile(rel, raw); err != nil {
			t.Fatalf("baseline %s rejected: %v", rel, err)
		}
	}

	type mutation struct {
		name  string
		rel   string
		path  []any
		value any
	}
	mutations := []mutation{
		// opencode-local-probe.json: runs[].run was previously free text.
		{"run prompt (builtin)", probeRel, []any{"runs", 0, "run"}, prompt},
		{"run session (builtin)", probeRel, []any{"runs", 0, "run"}, session},
		{"run token (builtin)", probeRel, []any{"runs", 0, "run"}, token},
		{"run prompt (custom)", probeRel, []any{"runs", 1, "run"}, prompt},
		{"run session (thinking)", probeRel, []any{"runs", 2, "run"}, session},
		// marker-free unexpected values: only the enum/regex/exact checks can
		// reject these, proving the field is constrained beyond the raw scan.
		{"run unknown id", probeRel, []any{"runs", 0, "run"}, "unexpected_run_id"},
		{"run uuid-shaped id", probeRel, []any{"runs", 0, "run"}, "11111111-2222-4333-8444-555555555555"},
		{"provider unknown", probeRel, []any{"runs", 0, "provider"}, "unknown-provider"},
		{"model unknown", probeRel, []any{"runs", 0, "model"}, "gpt-imaginary"},
		{"host.os unknown", probeRel, []any{"host", "os"}, "plan9"},
		{"host.os_version malformed", probeRel, []any{"host", "os_version"}, "twenty-six"},
		{"response.content_type unknown", probeRel, []any{"runs", 0, "exchanges", 0, "response", "content_type"}, "application/xml"},
		// other schema strings
		{"probe prompt", probeRel, []any{"probe"}, prompt},
		{"status session", probeRel, []any{"status"}, session},
		{"evidence_level token", probeRel, []any{"evidence_level"}, token},
		{"opencode_version prompt", probeRel, []any{"opencode_version"}, prompt},
		{"observed_on token", probeRel, []any{"observed_on"}, token},
		{"host.os prompt", probeRel, []any{"host", "os"}, prompt},
		{"host.arch session", probeRel, []any{"host", "arch"}, session},
		{"host.os_version token", probeRel, []any{"host", "os_version"}, token},
		{"isolation.credential_source prompt", probeRel, []any{"isolation", "credential_source"}, prompt},
		{"isolation.upstream token", probeRel, []any{"isolation", "upstream"}, token},
		{"sanitization.rules[0] prompt", probeRel, []any{"sanitization", "rules", 0}, prompt},
		{"finding_ids[0] session", probeRel, []any{"finding_ids", 0}, session},
		{"run.provider prompt", probeRel, []any{"runs", 0, "provider"}, prompt},
		{"run.model prompt", probeRel, []any{"runs", 0, "model"}, prompt},
		{"command.binary prompt", probeRel, []any{"runs", 0, "command", "binary"}, prompt},
		{"command.subcommand session", probeRel, []any{"runs", 0, "command", "subcommand"}, session},
		{"command.model_ref token", probeRel, []any{"runs", 0, "command", "model_ref"}, token},
		{"command.format prompt", probeRel, []any{"runs", 0, "command", "format"}, prompt},
		{"request.method session", probeRel, []any{"runs", 0, "exchanges", 0, "request", "method"}, session},
		{"request.path token", probeRel, []any{"runs", 0, "exchanges", 0, "request", "path"}, token},
		{"body.model prompt", probeRel, []any{"runs", 0, "exchanges", 0, "request", "body", "model"}, prompt},
		{"body.tool_choice session", probeRel, []any{"runs", 0, "exchanges", 0, "request", "body", "tool_choice"}, session},
		{"body.reasoning_effort token", probeRel, []any{"runs", 0, "exchanges", 0, "request", "body", "reasoning_effort"}, token},
		{"response.content_type prompt", probeRel, []any{"runs", 0, "exchanges", 0, "response", "content_type"}, prompt},
		{"header_names prompt", probeRel, []any{"runs", 0, "exchanges", 0, "request", "header_names"}, []any{prompt}},
		{"sensitive_headers prompt", probeRel, []any{"runs", 0, "exchanges", 0, "request", "sensitive_headers_present"}, []any{prompt}},
		{"session_headers session", probeRel, []any{"runs", 0, "exchanges", 0, "request", "session_headers_present"}, []any{session}},
		{"unknown prompt field", probeRel, []any{"prompt"}, prompt},
		// opentui-packaging.json
		{"pkg probe prompt", packagingRel, []any{"probe"}, prompt},
		{"pkg observed_on session", packagingRel, []any{"observed_on"}, session},
		{"pkg host.os prompt", packagingRel, []any{"host", "os"}, prompt},
		{"pkg host.arch token", packagingRel, []any{"host", "arch"}, token},
		{"pkg installed.go prompt", packagingRel, []any{"installed_versions", "go"}, prompt},
		{"pkg installed.bun_host session", packagingRel, []any{"installed_versions", "bun_host"}, session},
		{"pkg installed.opencode token", packagingRel, []any{"installed_versions", "opencode"}, token},
		{"pkg locked.bun prompt", packagingRel, []any{"locked_versions", "bun"}, prompt},
		{"pkg locked.solid_js session", packagingRel, []any{"locked_versions", "solid_js"}, session},
		{"pkg download.url prompt", packagingRel, []any{"bun_download", "url"}, prompt},
		{"pkg download.sha256 session", packagingRel, []any{"bun_download", "sha256"}, session},
		{"pkg download.reason_id token", packagingRel, []any{"bun_download", "reason_id"}, token},
		{"pkg build.command_id prompt", packagingRel, []any{"build", "command_id"}, prompt},
		{"pkg build.target session", packagingRel, []any{"build", "target"}, session},
		{"pkg build.artifact token", packagingRel, []any{"build", "artifact"}, token},
		{"pkg build.artifact_sha256 prompt", packagingRel, []any{"build", "artifact_sha256"}, prompt},
		{"pkg build.native_library session", packagingRel, []any{"build", "native_library"}, session},
		{"pkg build.native_library_sha256 token", packagingRel, []any{"build", "native_library_sha256"}, token},
		{"pkg host_bun_build.bun prompt", packagingRel, []any{"host_bun_build", "bun"}, prompt},
		{"pkg host_bun_build.status session", packagingRel, []any{"host_bun_build", "status"}, session},
		{"pkg host_bun_build.error_id token", packagingRel, []any{"host_bun_build", "error_id"}, token},
		{"pkg platforms[0].os prompt", packagingRel, []any{"platforms", 0, "os"}, prompt},
		{"pkg platforms[0].os unknown", packagingRel, []any{"platforms", 0, "os"}, "plan9"},
		{"pkg platforms[0].arch unknown", packagingRel, []any{"platforms", 0, "arch"}, "mips"},
		{"pkg platforms[0].arch session", packagingRel, []any{"platforms", 0, "arch"}, session},
		{"pkg download.url unknown", packagingRel, []any{"bun_download", "url"}, "https://example.invalid/bun.zip"},
		{"pkg build.artifact unknown", packagingRel, []any{"build", "artifact"}, "dist/somewhere-else"},
		{"pkg platforms[0].command_id token", packagingRel, []any{"platforms", 0, "command_id"}, token},
		{"pkg platforms[0].result_id prompt", packagingRel, []any{"platforms", 0, "result_id"}, prompt},
		{"pkg platforms[1].os token", packagingRel, []any{"platforms", 1, "os"}, token},
		{"pkg platforms[1].arch prompt", packagingRel, []any{"platforms", 1, "arch"}, prompt},
		{"pkg platforms[1].result_id session", packagingRel, []any{"platforms", 1, "result_id"}, session},
		{"pkg phases[0].phase prompt", packagingRel, []any{"platforms", 0, "phases", 0, "phase"}, prompt},
		{"pkg phases[0].bun session", packagingRel, []any{"platforms", 0, "phases", 0, "bun"}, session},
	}
	for _, tc := range mutations {
		raw := baseProbe
		if tc.rel == packagingRel {
			raw = basePackaging
		}
		var document map[string]any
		if err := json.Unmarshal(raw, &document); err != nil {
			t.Fatal(err)
		}
		if err := setPath(document, tc.path, tc.value); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		mutated, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateEvidenceFile(tc.rel, mutated); err == nil {
			t.Errorf("%s: injected value was accepted at path %v", tc.name, tc.path)
		}
	}
}

// constrainedStringPaths lists every string-valued field of both typed evidence
// schemas. TestEvidenceStringFieldsAreAudited fails if a new string field is
// added without an explicit constraint decision.
var constrainedStringPaths = map[string]bool{
	// opencode-local-probe.json
	"probe": true, "status": true, "evidence_level": true, "opencode_version": true,
	"observed_on": true,
	"host.os":     true, "host.arch": true, "host.os_version": true,
	"isolation.credential_source": true, "isolation.upstream": true,
	"sanitization.rules[]":                                   true,
	"runs[].run":                                             true,
	"runs[].provider":                                        true,
	"runs[].model":                                           true,
	"runs[].command.binary":                                  true,
	"runs[].command.subcommand":                              true,
	"runs[].command.model_ref":                               true,
	"runs[].command.format":                                  true,
	"runs[].exchanges[].request.method":                      true,
	"runs[].exchanges[].request.path":                        true,
	"runs[].exchanges[].request.header_names[]":              true,
	"runs[].exchanges[].request.sensitive_headers_present[]": true,
	"runs[].exchanges[].request.session_headers_present[]":   true,
	"runs[].exchanges[].request.body.model":                  true,
	"runs[].exchanges[].request.body.tool_choice":            true,
	"runs[].exchanges[].request.body.reasoning_effort":       true,
	"runs[].exchanges[].response.content_type":               true,
	"runs[].client_outcome.event_counts{}":                   true,
	"finding_ids[]":                                          true,
	// opentui-packaging.json (probe/observed_on/host.* are shared with the
	// opencode schema above, so they appear only once in this global set)
	"installed_versions.go": true, "installed_versions.bun_host": true,
	"installed_versions.opencode":    true,
	"locked_versions.bun":            true,
	"locked_versions.opentui_core":   true,
	"locked_versions.opentui_solid":  true,
	"locked_versions.solid_js":       true,
	"locked_versions.native_package": true,
	"bun_download.url":               true, "bun_download.sha256": true, "bun_download.reason_id": true,
	"build.command_id": true, "build.target": true, "build.artifact": true,
	"build.artifact_sha256": true, "build.native_library": true, "build.native_library_sha256": true,
	"host_bun_build.bun": true, "host_bun_build.status": true, "host_bun_build.error_id": true,
	"platforms[].os": true, "platforms[].arch": true, "platforms[].status": true,
	"platforms[].command_id": true, "platforms[].result_id": true,
	"platforms[].phases[].phase": true, "platforms[].phases[].bun": true,
}

func collectStringPaths(t reflect.Type, prefix string, out *[]string) {
	switch t.Kind() {
	case reflect.Ptr:
		collectStringPaths(t.Elem(), prefix, out)
	case reflect.String:
		*out = append(*out, prefix)
	case reflect.Slice:
		collectStringPaths(t.Elem(), prefix+"[]", out)
	case reflect.Map:
		if t.Key().Kind() == reflect.String {
			*out = append(*out, prefix+"{}")
		}
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			name := strings.Split(field.Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				name = strings.ToLower(field.Name)
			}
			child := name
			if prefix != "" {
				child = prefix + "." + name
			}
			collectStringPaths(field.Type, child, out)
		}
	}
}

// TestEvidenceStringFieldsAreAudited forces every string field in the typed
// evidence schemas to be explicitly enumerated in constrainedStringPaths, so a
// future free-text field cannot slip through unconstrained.
func TestEvidenceStringFieldsAreAudited(t *testing.T) {
	var collected []string
	for _, typ := range []reflect.Type{
		reflect.TypeOf(openCodeProbeEvidence{}),
		reflect.TypeOf(openTUIEvidence{}),
	} {
		collectStringPaths(typ, "", &collected)
	}
	seen := map[string]bool{}
	for _, path := range collected {
		seen[path] = true
		if !constrainedStringPaths[path] {
			t.Errorf("string field %q is not declared in constrainedStringPaths", path)
		}
	}
	for path := range constrainedStringPaths {
		if !seen[path] {
			t.Errorf("declared constraint %q no longer matches a schema field", path)
		}
	}
}

// TestOpenCodeLocalProbeCapturesStructuralOutcomes checks the real local
// capture contains the structural outcomes referenced by the summary doc:
// session header equality, response outcomes, and client reasoning/content
// classification. It validates the raw bytes directly instead of trusting
// self-attested redaction booleans.
func TestOpenCodeLocalProbeCapturesStructuralOutcomes(t *testing.T) {
	data, err := os.ReadFile(repoEvidencePath(t, "evidence/m0/opencode-local-probe.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateOpenCodeProbeEvidence(data); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("Reply with the single word")) || bytes.Contains(data, []byte("Say hello")) {
		t.Fatal("committed evidence still contains prompt text")
	}
}

// TestOpenCodeRunIdentityRejectsProviderModelAndHeaderSwaps is the fix-wave
// negative sample: a run's evidence must be bound to the exact
// provider/model/thinking and session-header contract for that run id. Swapping
// provider or model between the custom and built-in runs, or moving the
// x-session-affinity/x-session-id pair onto a built-in run, must be rejected.
func TestOpenCodeRunIdentityRejectsProviderModelAndHeaderSwaps(t *testing.T) {
	base, err := os.ReadFile(repoEvidencePath(t, "evidence/m0/opencode-local-probe.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateOpenCodeProbeEvidence(base); err != nil {
		t.Fatalf("baseline opencode evidence rejected: %v", err)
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
			name: "custom run relabelled as built-in provider",
			edits: []edit{
				{[]any{"runs", 1, "provider"}, "opencode-go"},
				{[]any{"runs", 1, "model"}, "deepseek-v4.1-flash"},
				{[]any{"runs", 1, "command", "model_ref"}, "opencode-go/deepseek-v4.1-flash"},
			},
		},
		{
			name:  "custom run model swapped",
			edits: []edit{{[]any{"runs", 1, "model"}, "deepseek-v4.1-flash"}},
		},
		{
			name:  "custom run provider swapped",
			edits: []edit{{[]any{"runs", 1, "provider"}, "opencode-go"}},
		},
		{
			name: "built-in run relabelled as custom provider",
			edits: []edit{
				{[]any{"runs", 0, "provider"}, "local-router"},
				{[]any{"runs", 0, "model"}, "deepseek-auto"},
				{[]any{"runs", 0, "command", "model_ref"}, "local-router/deepseek-auto"},
			},
		},
		{
			name:  "built-in run model swapped to custom model",
			edits: []edit{{[]any{"runs", 0, "model"}, "deepseek-auto"}},
		},
		{
			name: "custom provider pair moved onto built-in run",
			edits: []edit{
				{[]any{"runs", 0, "exchanges", 0, "request", "session_headers_present"}, []any{"x-session-affinity", "x-session-id"}},
				{[]any{"runs", 0, "exchanges", 0, "request", "session_headers_equal"}, true},
			},
		},
		{
			name: "built-in header assigned to custom run",
			edits: []edit{
				{[]any{"runs", 1, "exchanges", 0, "request", "session_headers_present"}, []any{"x-opencode-session"}},
				{[]any{"runs", 1, "exchanges", 0, "request", "session_headers_equal"}, nil},
			},
		},
		{
			name:  "custom run pair no longer recorded equal",
			edits: []edit{{[]any{"runs", 1, "exchanges", 0, "request", "session_headers_equal"}, false}},
		},
		{
			name:  "custom run missing one header of the pair",
			edits: []edit{{[]any{"runs", 1, "exchanges", 0, "request", "session_headers_present"}, []any{"x-session-affinity"}}},
		},
		{
			name:  "built-in run claims thinking when it did not think",
			edits: []edit{{[]any{"runs", 0, "command", "thinking"}, true}},
		},
		{
			name:  "thinking run no longer records thinking",
			edits: []edit{{[]any{"runs", 2, "command", "thinking"}, false}},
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
			if err := validateOpenCodeProbeEvidence(mutated); err == nil {
				t.Fatalf("%s: swapped run identity was accepted", tc.name)
			}
		})
	}
}

// TestOpenCodeManifestTransportMustMatchEvidence proves the manifest's
// opencode_probe provider declaration is cross-checked against the same frozen
// contract as the evidence: swapping the custom provider's transport or header
// set, or reassigning a provider identity, must be rejected.
func TestOpenCodeManifestTransportMustMatchEvidence(t *testing.T) {
	root, manifest := loadManifest(t)
	evRaw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(manifest.OpenCodeProbe.Evidence)))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateOpenCodeProbeEvidenceBound(evRaw, &manifest); err != nil {
		t.Fatalf("baseline manifest/evidence cross-check rejected: %v", err)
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
			name:  "custom transport relabelled built-in",
			edits: []edit{{[]any{"opencode_probe", "providers", 1, "transport"}, "built-in"}},
		},
		{
			name:  "custom session headers reduced to one",
			edits: []edit{{[]any{"opencode_probe", "providers", 1, "session_headers"}, []any{"x-session-affinity"}}},
		},
		{
			name:  "built-in session headers swapped to the custom pair",
			edits: []edit{{[]any{"opencode_probe", "providers", 0, "session_headers"}, []any{"x-session-affinity", "x-session-id"}}},
		},
		{
			name:  "provider identity swapped",
			edits: []edit{{[]any{"opencode_probe", "providers", 1, "provider"}, "opencode-go"}},
		},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			doc := loadManifestMap(t)
			for _, e := range tc.edits {
				if err := setPath(doc, e.path, e.value); err != nil {
					t.Fatalf("%v: %v", e.path, err)
				}
			}
			mutated, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			var m probeManifest
			if err := json.Unmarshal(mutated, &m); err != nil {
				t.Fatal(err)
			}
			if err := validateOpenCodeProbeEvidenceBound(evRaw, &m); err == nil {
				t.Fatalf("%s: drifted manifest transport was accepted", tc.name)
			}
		})
	}
}

// TestFixtureSetRejectsMissingFile proves the fixture binding is not
// tautological: redirecting a case to a missing file must fail.
func TestFixtureSetRejectsMissingFile(t *testing.T) {
	root, manifest := loadManifest(t)
	manifest.Profiles[0].Cases[0].Fixtures = []string{"tests/fixtures/wire/go/does-not-exist.json"}
	if err := validateFixtureSet(root, manifest); err == nil {
		t.Fatal("a case bound to a missing fixture must be rejected")
	}
}

// TestToolRoundtripInvariantRejectsBrokenFixture proves the tool invariant can
// actually fail when the continuation loses the call identity.
func TestToolRoundtripInvariantRejectsBrokenFixture(t *testing.T) {
	_, manifest := loadManifest(t)
	_, c, ok := resolveCase(manifest, "go-deepseek-v1", "tool_roundtrip")
	if !ok {
		t.Fatal("tool_roundtrip case not found")
	}
	request1 := fixtureBySuffix(t, c, "tool-roundtrip-request-1.json")
	response1 := fixtureBySuffix(t, c, "tool-roundtrip-response-1.sse")
	request2 := fixtureBySuffix(t, c, "tool-roundtrip-request-2.json")
	response2 := fixtureBySuffix(t, c, "tool-roundtrip-response-2.sse")
	if err := checkToolRoundtripBytes(request1, response1, request2, response2); err != nil {
		t.Fatalf("baseline tool roundtrip should pass: %v", err)
	}
	broken := []byte(strings.Replace(string(request2), `"call_synth_add_1"`, `"call_tampered"`, -1))
	if err := checkToolRoundtripBytes(request1, response1, broken, response2); err == nil {
		t.Fatal("a continuation that loses the tool call id must be rejected")
	}
}

// TestReasoningInvariantRejectsMergedContent proves the reasoning invariant can
// actually fail when thinking text is copied into content.
func TestReasoningInvariantRejectsMergedContent(t *testing.T) {
	_, manifest := loadManifest(t)
	_, c, ok := resolveCase(manifest, "go-deepseek-v1", "reasoning")
	if !ok {
		t.Fatal("reasoning case not found")
	}
	request := fixtureBySuffix(t, c, "reasoning-request.json")
	response := fixtureBySuffix(t, c, "reasoning-response.sse")
	if err := checkReasoningBytes(request, response); err != nil {
		t.Fatalf("baseline reasoning fixture should pass: %v", err)
	}
	merged := []byte(`data: {"choices":[{"delta":{"reasoning_content":"same","content":"same"}}]}` + "\n\n" + "data: [DONE]\n\n")
	if err := checkReasoningBytes(request, merged); err == nil {
		t.Fatal("reasoning merged into content must be rejected")
	}
}

// TestCancelInvariantRejectsRetry proves the cancel invariant can actually fail
// when the observation hides a replay.
func TestCancelInvariantRejectsRetry(t *testing.T) {
	_, manifest := loadManifest(t)
	_, c, ok := resolveCase(manifest, "go-deepseek-v1", "cancel")
	if !ok {
		t.Fatal("cancel case not found")
	}
	request := fixtureBySuffix(t, c, "cancel-request.json")
	observation := fixtureBySuffix(t, c, "cancel-observation.json")
	if err := checkCancelBytes(request, observation); err != nil {
		t.Fatalf("baseline cancel fixture should pass: %v", err)
	}
	replayed := []byte(strings.Replace(string(observation), `"router_retry_count": 0`, `"router_retry_count": 1`, 1))
	if err := checkCancelBytes(request, replayed); err == nil {
		t.Fatal("a cancel observation that records a retry must be rejected")
	}
}

// TestOpenTUIEvidenceHonesty checks the typed packaging schema keeps unrun
// platforms at NOT_RUN and the macOS result as a native start PASS.
func TestOpenTUIEvidenceHonesty(t *testing.T) {
	data, err := os.ReadFile(repoEvidencePath(t, "evidence/m0/opentui-packaging.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateOpenTUIEvidence(data); err != nil {
		t.Fatal(err)
	}
}

func loadManifestMap(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(repoEvidencePath(t, "tests/fixtures/profiles/manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestRejectUnsafeManifestReferences proves manifest fixture and evidence
// references cannot be absolute or traverse outside their fixed roots. The
// reference validator is purely lexical, so no escaped target is ever read.
func TestRejectUnsafeManifestReferences(t *testing.T) {
	setFixture := func(m map[string]any, value string) {
		cases := m["profiles"].([]any)[0].(map[string]any)["cases"].([]any)
		cases[0].(map[string]any)["fixtures"].([]any)[0] = value
	}
	setEvidence := func(m map[string]any, value string) {
		m["opencode_probe"].(map[string]any)["evidence"] = value
	}
	setPlatformEvidence := func(m map[string]any, value string) {
		m["platforms"].([]any)[0].(map[string]any)["evidence"] = value
	}
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"fixture absolute posix", func(m map[string]any) { setFixture(m, "/etc/passwd") }},
		{"fixture absolute windows", func(m map[string]any) { setFixture(m, `C:\Windows\win.ini`) }},
		{"fixture traversal escapes repo", func(m map[string]any) { setFixture(m, "tests/fixtures/wire/../../../../etc/passwd") }},
		{"fixture escapes fixed root", func(m map[string]any) { setFixture(m, "tests/fixtures/profiles/manifest.json") }},
		{"fixture root prefix lookalike", func(m map[string]any) { setFixture(m, "tests/fixtures/wire-evil/x.json") }},
		{"evidence absolute posix", func(m map[string]any) { setEvidence(m, "/etc/passwd") }},
		{"evidence traversal escapes repo", func(m map[string]any) { setEvidence(m, "evidence/m0/../../etc/passwd") }},
		{"evidence escapes fixed root", func(m map[string]any) { setEvidence(m, "evidence/document-checks.json") }},
		{"platform evidence escapes fixed root", func(m map[string]any) { setPlatformEvidence(m, "evidence/m0/../commands.txt") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := loadManifestMap(t)
			tc.mutate(m)
			mutated, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if err := validateManifest(mutated); err == nil {
				t.Fatal("an unsafe manifest reference must be rejected")
			}
		})
	}
}

// TestOpenRouterReasoningContinuationPreservesOpaqueDetails binds the OpenRouter
// reasoning case's continuation fixture and proves the opaque reasoning_details
// (including the signature) survive response -> history unchanged.
func TestOpenRouterReasoningContinuationPreservesOpaqueDetails(t *testing.T) {
	_, manifest := loadManifest(t)
	_, c, ok := resolveCase(manifest, "openrouter-deepseek-v1", "reasoning")
	if !ok {
		t.Fatal("openrouter reasoning case not found")
	}
	if _, ok := pickFixture(c, "reasoning-continue-request.json"); !ok {
		t.Fatal("openrouter reasoning case must bind reasoning-continue-request.json")
	}
	response := fixtureBySuffix(t, c, "reasoning-response.sse")
	continuation := fixtureBySuffix(t, c, "reasoning-continue-request.json")
	if err := checkReasoningContinuationBytes(response, continuation); err != nil {
		t.Fatalf("baseline reasoning_details continuation should pass: %v", err)
	}
	mutations := []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{"rewritten opaque type", func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"reasoning.text"`), []byte(`"reasoning.other"`), 1)
		}},
		{"dropped opaque signature", func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"signature": "synth-signature"`), []byte(`"signature": ""`), 1)
		}},
		{"details no longer returned in history", func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"reasoning_details"`), []byte(`"dropped_reasoning_details"`), 1)
		}},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkReasoningContinuationBytes(response, tc.mutate(continuation)); err == nil {
				t.Fatal("a continuation that does not preserve reasoning_details must be rejected")
			}
		})
	}
}

// TestReferencedEvidenceSchemaVersionsConsistent ties every manifest-referenced
// evidence file and the human command log to one expected schema version, so a
// stale "schema_version=N" mention cannot drift from the committed evidence.
func TestReferencedEvidenceSchemaVersionsConsistent(t *testing.T) {
	root, manifest := loadManifest(t)
	refs := append([]string{manifest.OpenCodeProbe.Evidence, manifest.LiveEvidence}, platformEvidence(manifest)...)
	seen := map[string]bool{}
	for _, rel := range refs {
		if seen[rel] {
			continue
		}
		seen[rel] = true
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("evidence %s: %v", rel, err)
		}
		var header struct {
			SchemaVersion int `json:"schema_version"`
		}
		if err := json.Unmarshal(data, &header); err != nil {
			t.Fatalf("evidence %s: %v", rel, err)
		}
		if header.SchemaVersion != expectedEvidenceSchemaVersion {
			t.Errorf("evidence %s declares schema_version=%d, want %d", rel, header.SchemaVersion, expectedEvidenceSchemaVersion)
		}
	}
	logData, err := os.ReadFile(repoEvidencePath(t, "evidence/m0/commands.txt"))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%d", expectedEvidenceSchemaVersion)
	matches := regexp.MustCompile(`schema_version=(\d+)`).FindAllStringSubmatch(string(logData), -1)
	if len(matches) == 0 {
		t.Fatal("commands.txt does not reference the evidence schema_version")
	}
	for _, match := range matches {
		if match[1] != want {
			t.Errorf("commands.txt references schema_version=%s, want %s", match[1], want)
		}
	}
}
