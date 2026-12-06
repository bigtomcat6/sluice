package integration

// Language-neutral protocol-conformance fixtures replayed through the real
// Core loopback entry. The fixture envelope, format version and comparison
// rules are documented in docs/protocol-conformance.md. Expectations describe
// the observable wire contract only: exact upstream path/important headers/body,
// client-native response semantics and usage counters, and sanitized error
// status/code/type. Volatile identifiers and localized message text are not
// fixture values.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"sluice/internal/protocol"
)

const (
	conformanceFormat       = 1
	conformanceRoot         = "../../testdata/conformance"
	conformanceGoSkipPath   = conformanceRoot + "/unimplemented-go.json"
	conformanceRustSkipPath = conformanceRoot + "/unimplemented-rust.json"
	providerKeyPlaceholder  = "{{provider_key}}"
)

// errConformanceMalformedJSON is the loader-owned diagnostic for every JSON
// syntax or truncation error. The standard library's wording changed between
// Go releases ("unexpected EOF" vs "unexpected end of JSON input"), and the
// fixture filename is added by the caller, so neither a test nor a release
// gate may depend on the decoder's own message.
var errConformanceMalformedJSON = errors.New("malformed JSON")

var (
	conformanceIDRE        = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,79}$`)
	conformanceHeaderRE    = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	conformanceRequestIDRE = regexp.MustCompile(`^[0-9a-f]{32}$`)
	conformanceKinds       = map[string]bool{"request": true, "response": true, "error": true}
)

type conformanceCase struct {
	kind        string
	id          string
	format      int
	description string
	path        string
	raw         []byte
	skipReason  string
	request     *conformanceRequestCase
	response    *conformanceResponseCase
	error       *conformanceErrorCase
}

type conformanceRequestCase struct {
	Format        int                      `json:"format"`
	Kind          string                   `json:"kind"`
	ID            string                   `json:"id"`
	Description   string                   `json:"description"`
	Inbound       protocol.ID              `json:"inbound"`
	Target        protocol.ID              `json:"target"`
	UpstreamModel string                   `json:"upstream_model"`
	Stream        bool                     `json:"stream"`
	ClientBody    json.RawMessage          `json:"client_body"`
	Expect        conformanceRequestExpect `json:"expect"`
}

type conformanceRequestExpect struct {
	Path          string            `json:"path"`
	Headers       map[string]string `json:"headers"`
	AbsentHeaders []string          `json:"absent_headers,omitempty"`
	Body          json.RawMessage   `json:"body"`
}

type conformanceResponseCase struct {
	Format        int                       `json:"format"`
	Kind          string                    `json:"kind"`
	ID            string                    `json:"id"`
	Description   string                    `json:"description"`
	Upstream      protocol.ID               `json:"upstream"`
	Client        protocol.ID               `json:"client"`
	UpstreamModel string                    `json:"upstream_model"`
	Stream        bool                      `json:"stream"`
	ClientBody    json.RawMessage           `json:"client_body"`
	UpstreamBody  string                    `json:"upstream_body"`
	Expect        conformanceResponseExpect `json:"expect"`
}

type conformanceResponseExpect struct {
	Status      int                            `json:"status"`
	ContentType string                         `json:"content_type"`
	Response    *conformanceResponseViewExpect `json:"response"`
	// Body is the exact format-2 decision client object.
	Body json.RawMessage `json:"body,omitempty"`
}

type conformanceResponseViewExpect struct {
	Model        string                  `json:"model,omitempty"`
	Text         string                  `json:"text,omitempty"`
	FinishReason string                  `json:"finish_reason,omitempty"`
	ToolCalls    []conformanceToolCall   `json:"tool_calls,omitempty"`
	Usage        *conformanceUsageExpect `json:"usage,omitempty"`
	Terminal     *bool                   `json:"terminal,omitempty"`
}

type conformanceToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type conformanceUsageExpect struct {
	Input      *int64 `json:"input,omitempty"`
	Cached     *int64 `json:"cached,omitempty"`
	CacheWrite *int64 `json:"cache_write,omitempty"`
	Output     *int64 `json:"output,omitempty"`
	Reasoning  *int64 `json:"reasoning,omitempty"`
	Total      *int64 `json:"total,omitempty"`
}

type conformanceErrorCase struct {
	Format         int                    `json:"format"`
	Kind           string                 `json:"kind"`
	ID             string                 `json:"id"`
	Description    string                 `json:"description"`
	Upstream       protocol.ID            `json:"upstream"`
	Client         protocol.ID            `json:"client"`
	UpstreamModel  string                 `json:"upstream_model"`
	Stream         bool                   `json:"stream"`
	UpstreamStatus int                    `json:"upstream_status"`
	ClientBody     json.RawMessage        `json:"client_body"`
	UpstreamBody   string                 `json:"upstream_body"`
	Expect         conformanceErrorExpect `json:"expect"`
}

type conformanceErrorExpect struct {
	Status              int      `json:"status"`
	Text                string   `json:"text,omitempty"`
	ErrorCode           string   `json:"error_code,omitempty"`
	ErrorType           string   `json:"error_type,omitempty"`
	WireStatus          string   `json:"wire_status,omitempty"`
	MessageNonEmpty     bool     `json:"message_nonempty,omitempty"`
	RetryAfter          string   `json:"retry_after,omitempty"`
	ForbiddenSubstrings []string `json:"forbidden_substrings"`
	StreamErrorCode     string   `json:"stream_error_code,omitempty"`
	AllowReadError      bool     `json:"allow_read_error,omitempty"`
	TerminalAbsent      bool     `json:"terminal_absent,omitempty"`
	// UpstreamSends is present only on format-2 decision preflight cases.
	UpstreamSends *int `json:"upstream_sends,omitempty"`
	// ErrorMessage is the exact public diagnostic in a format-2 decision
	// preflight refusal.
	ErrorMessage *string `json:"error_message,omitempty"`
}

// TestProtocolConformanceFixtures replays every versioned fixture through the
// documented real-Core loopback harness. It never calls an internal codec to
// build an expectation.
func TestProtocolConformanceFixtures(t *testing.T) {
	cases := loadConformanceReplayCases(t)
	for _, c := range cases {
		c := c
		t.Run(c.kind+"/"+c.id, func(t *testing.T) {
			if c.skipReason != "" {
				t.Skipf("unimplemented in Go: %s", c.skipReason)
			}
			switch c.kind {
			case "request":
				if protocol.IsDecision(c.request.Inbound) {
					runDecisionRequest(t, c.request)
					return
				}
				runConformanceRequest(t, c.request)
			case "response":
				if protocol.IsDecision(c.response.Upstream) {
					runDecisionResponse(t, c.response)
					return
				}
				runConformanceResponse(t, c.response)
			case "error":
				if protocol.IsDecision(c.error.Upstream) {
					runDecisionError(t, c.error)
					return
				}
				runConformanceError(t, c.error)
			default:
				t.Fatalf("unknown conformance kind %q", c.kind)
			}
		})
	}
}

// conformanceTestFatal is the part of testing.TB used by strict fixture
// validation. Narrowing it lets tests prove an unlisted deferred fixture fails
// without failing the parent test.
type conformanceTestFatal interface {
	Helper()
	Fatalf(format string, args ...any)
}

// loadConformanceInventory validates every source fixture's stable header and
// file layout before any skip is applied. Format versions and protocol IDs are
// not resolved here: a deferred fixture may name a later version or a protocol
// this runner does not know yet, as long as its manifest entry is exact.
func loadConformanceInventory(t testing.TB) []conformanceCase {
	t.Helper()
	var sources []conformanceFixtureSource
	for _, kind := range []string{"request", "response", "error"} {
		dir := filepath.Join(conformanceRoot, kind)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read conformance %s fixtures: %v", kind, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read conformance fixture %s: %v", path, err)
			}
			sources = append(sources, conformanceFixtureSource{path: path, kind: kind, raw: raw})
		}
	}
	all, err := inventoryConformanceFixtures(sources)
	if err != nil {
		t.Fatalf("conformance inventory: %v", err)
	}
	return all
}

type conformanceFixtureSource struct {
	path string
	kind string
	raw  []byte
}

// inventoryConformanceFixtures parses only the stable header of each source.
// Malformed JSON, missing header fields, a positive format, directory layout,
// canonical IDs, descriptions and duplicate IDs are all checked here, including
// for fixtures that are later skipped.
func inventoryConformanceFixtures(sources []conformanceFixtureSource) ([]conformanceCase, error) {
	var all []conformanceCase
	seen := map[string]string{}
	for _, source := range sources {
		if !conformanceKinds[source.kind] {
			return nil, fmt.Errorf("conformance fixture %s: unknown directory kind %q", source.path, source.kind)
		}
		header, err := conformanceHeaderOf(source.raw)
		if err != nil {
			return nil, fmt.Errorf("conformance fixture %s: %v", source.path, err)
		}
		if header.format < 1 {
			return nil, fmt.Errorf("conformance fixture %s: format=%d must be positive", source.path, header.format)
		}
		if header.kind != source.kind {
			return nil, fmt.Errorf("conformance fixture %s: kind=%q in %s directory", source.path, header.kind, source.kind)
		}
		if !conformanceIDRE.MatchString(header.id) {
			return nil, fmt.Errorf("conformance fixture %s: invalid id %q", source.path, header.id)
		}
		if strings.TrimSpace(header.description) == "" {
			return nil, fmt.Errorf("conformance fixture %s: description is required", source.path)
		}
		if previous, duplicate := seen[header.id]; duplicate {
			return nil, fmt.Errorf("conformance fixture %s: duplicate id %q (already in %s)", source.path, header.id, previous)
		}
		seen[header.id] = source.path
		all = append(all, conformanceCase{
			kind:        source.kind,
			id:          header.id,
			format:      header.format,
			description: header.description,
			path:        source.path,
			raw:         source.raw,
		})
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("no conformance fixtures")
	}
	return all, nil
}

// loadConformanceReplayCases inventories the complete corpus first, validates
// both skip manifests against that inventory, then strictly decodes only the
// cases the Go manifest does not defer. Skipped rows retain their exact reason
// so the replay can report them.
func loadConformanceReplayCases(t testing.TB) []conformanceCase {
	t.Helper()
	inventory := loadConformanceInventory(t)
	goManifest, err := os.ReadFile(conformanceGoSkipPath)
	if err != nil {
		t.Fatalf("read Go conformance skip manifest: %v", err)
	}
	rustManifest, err := os.ReadFile(conformanceRustSkipPath)
	if err != nil {
		t.Fatalf("read Rust conformance skip manifest: %v", err)
	}
	cases, err := prepareConformanceReplay(t, inventory, goManifest, rustManifest)
	if err != nil {
		t.Fatalf("conformance replay setup: %v", err)
	}
	return cases
}

// prepareConformanceReplay validates the manifests and strict-decodes every
// executable case. A listed deferred case is never strict-decoded; an unlisted
// case with a future version, unknown protocol or unknown field fails normally.
func prepareConformanceReplay(t conformanceTestFatal, inventory []conformanceCase, goManifest, rustManifest []byte) ([]conformanceCase, error) {
	cases, err := conformanceSkipPlan(inventory, goManifest, rustManifest)
	if err != nil {
		return nil, err
	}
	for i := range cases {
		if cases[i].skipReason != "" {
			continue
		}
		validateConformanceExecutable(t, &cases[i])
	}
	return cases, nil
}

// conformanceSkipPlan validates exact skip IDs against the complete inventory
// and applies only the Go skip list. Rust entries are checked for fixture
// integrity but never remove a case from this Go replay.
func conformanceSkipPlan(all []conformanceCase, goManifest, rustManifest []byte) ([]conformanceCase, error) {
	known := make(map[string]bool, len(all))
	for _, c := range all {
		known[c.id] = true
	}
	goReasons, err := parseConformanceSkips("Go", goManifest, known)
	if err != nil {
		return nil, err
	}
	if _, err := parseConformanceSkips("Rust", rustManifest, known); err != nil {
		return nil, err
	}
	for i := range all {
		all[i].skipReason = goReasons[all[i].id]
	}
	return all, nil
}

func validateConformanceExecutable(t conformanceTestFatal, c *conformanceCase) {
	t.Helper()
	if c.format == 2 && (c.kind == "response" || c.kind == "error") {
		validateExactFormatTwoFixture(t, c)
	}
	switch c.kind {
	case "request":
		var request conformanceRequestCase
		decodeConformance(t, c.path, c.raw, &request)
		validateConformanceRequest(t, c.path, request)
		c.request = &request
	case "response":
		var response conformanceResponseCase
		decodeConformance(t, c.path, c.raw, &response)
		validateConformanceResponse(t, c.path, response)
		c.response = &response
	case "error":
		var errorCase conformanceErrorCase
		decodeConformance(t, c.path, c.raw, &errorCase)
		validateConformanceError(t, c.path, errorCase)
		c.error = &errorCase
	default:
		t.Fatalf("conformance fixture %s: unknown kind %q", c.path, c.kind)
	}
}

// validateExactFormatTwoFixture checks exact field names, presence and JSON
// types before decoding into the structs shared with format 1.
func validateExactFormatTwoFixture(t conformanceTestFatal, c *conformanceCase) {
	t.Helper()
	root, err := parseExactConformanceJSON(c.raw)
	if err != nil {
		t.Fatalf("conformance fixture %s: %v", c.path, err)
	}
	if root.kind != exactJSONObject {
		t.Fatalf("conformance fixture %s: must be a JSON object", c.path)
	}
	expect, ok := root.object["expect"]
	if !ok || expect.kind != exactJSONObject {
		t.Fatalf("conformance fixture %s: expect must be a JSON object", c.path)
	}
	fields := map[string][]exactJSONKind{
		"format": {exactJSONNumber}, "id": {exactJSONString}, "kind": {exactJSONString},
		"description": {exactJSONString}, "upstream": {exactJSONString}, "client": {exactJSONString},
		"upstream_model": {exactJSONString}, "stream": {exactJSONBool}, "expect": {exactJSONObject},
	}
	expectFields := map[string][]exactJSONKind{"status": {exactJSONNumber}}
	optionalExpect := map[string]bool{}
	if c.kind == "response" {
		fields["client_body"] = []exactJSONKind{exactJSONObject, exactJSONArray}
		fields["upstream_body"] = []exactJSONKind{exactJSONString}
		expectFields["content_type"] = []exactJSONKind{exactJSONString}
		expectFields["body"] = []exactJSONKind{exactJSONObject}
	} else {
		fields["client_body"] = []exactJSONKind{exactJSONObject, exactJSONString}
		expectFields["error_code"] = []exactJSONKind{exactJSONString}
		expectFields["upstream_sends"] = []exactJSONKind{exactJSONNumber}
		expectFields["error_message"] = []exactJSONKind{exactJSONString}
		optionalExpect["error_message"] = true
	}
	validateFormatTwoFields(t, c.path, "", root.object, fields, nil)
	validateFormatTwoFields(t, c.path, "expect.", expect.object, expectFields, optionalExpect)
}

func validateFormatTwoFields(t conformanceTestFatal, path, prefix string, object map[string]exactJSONValue, fields map[string][]exactJSONKind, optional map[string]bool) {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(object)) {
		if _, ok := fields[name]; !ok {
			t.Fatalf("conformance fixture %s: format 2 field %s%s is not allowed", path, prefix, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		kinds := fields[name]
		value, ok := object[name]
		if !ok {
			if optional[name] {
				continue
			}
			t.Fatalf("conformance fixture %s: format 2 requires %s%s", path, prefix, name)
		}
		if !slices.Contains(kinds, value.kind) {
			want := kinds[0].String()
			if len(kinds) > 1 {
				want += " or " + kinds[1].String()
			}
			t.Fatalf("conformance fixture %s: format 2 %s%s must be a JSON %s", path, prefix, name, want)
		}
	}
}

type conformanceSkipEntry struct {
	ID     string
	Reason string
}

// decodeConformanceSkipString decodes an id or reason value without letting
// encoding/json's wording ("cannot unmarshal number ...") escape the loader.
func decodeConformanceSkipString(language string, entry int, field string, raw json.RawMessage) (string, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return "", fmt.Errorf("%s skip manifest entry %d: %s: malformed JSON", language, entry, field)
	}
	if value == nil {
		return "", nil
	}
	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("%s skip manifest entry %d: %s must be a JSON string", language, entry, field)
	}
	return text, nil
}

// parseConformanceSkips strictly decodes one language's skip manifest. JSON
// null would otherwise decode to an empty slice and look like an empty skip
// list, so it is rejected explicitly. IDs must be one existing fixture ID;
// wildcards, globs, paths, duplicates and empty IDs are setup errors.
func parseConformanceSkips(language string, raw []byte, known map[string]bool) (map[string]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%s skip manifest is empty", language)
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("%s skip manifest must be a JSON array, not null", language)
	}
	entries, err := decodeConformanceArray(raw)
	if err != nil {
		return nil, fmt.Errorf("%s skip manifest: %v", language, err)
	}
	reasons := make(map[string]string, len(entries))
	for i, rawEntry := range entries {
		values, err := decodeConformanceObject(rawEntry)
		if err != nil {
			return nil, fmt.Errorf("%s skip manifest entry %d: %v", language, i, err)
		}
		for _, key := range slices.Sorted(maps.Keys(values)) {
			if key != "id" && key != "reason" {
				return nil, fmt.Errorf("%s skip manifest entry %d: unknown field %q", language, i, key)
			}
		}
		var entry conformanceSkipEntry
		if raw, ok := values["id"]; ok {
			entry.ID, err = decodeConformanceSkipString(language, i, "id", raw)
			if err != nil {
				return nil, err
			}
		}
		if raw, ok := values["reason"]; ok {
			entry.Reason, err = decodeConformanceSkipString(language, i, "reason", raw)
			if err != nil {
				return nil, err
			}
		}
		if entry.ID == "" {
			return nil, fmt.Errorf("%s skip manifest entry %d: id is required", language, i)
		}
		if !conformanceIDRE.MatchString(entry.ID) {
			return nil, fmt.Errorf("%s skip manifest entry %d: id %q must be one exact fixture id, not a wildcard", language, i, entry.ID)
		}
		if !known[entry.ID] {
			return nil, fmt.Errorf("%s skip manifest entry %d: id %q is not a conformance fixture", language, i, entry.ID)
		}
		if strings.TrimSpace(entry.Reason) == "" {
			return nil, fmt.Errorf("%s skip manifest entry %d (%s): reason is required", language, i, entry.ID)
		}
		if _, duplicate := reasons[entry.ID]; duplicate {
			return nil, fmt.Errorf("%s skip manifest entry %d: duplicate id %q", language, i, entry.ID)
		}
		reasons[entry.ID] = entry.Reason
	}
	return reasons, nil
}

func readConformanceSkipManifest(path, language string, known map[string]bool) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s conformance skip manifest %s: %w", language, path, err)
	}
	reasons, err := parseConformanceSkips(language, raw, known)
	if err != nil {
		return nil, fmt.Errorf("%s conformance skip manifest %s: %w", language, path, err)
	}
	return reasons, nil
}

type conformanceHeader struct {
	format      int
	kind        string
	id          string
	description string
}

// decodeConformanceObject reads one JSON object into its top-level raw values.
// Invalid UTF-8, duplicate keys, a non-object root and trailing data are
// rejected so ambiguous JSON cannot choose a header or manifest field by key
// order or case.
func decodeConformanceObject(raw []byte) (map[string]json.RawMessage, error) {
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("invalid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return nil, errConformanceMalformedJSON
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return nil, fmt.Errorf("must be a JSON object")
	}
	values := map[string]json.RawMessage{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, errConformanceMalformedJSON
		}
		key, ok := token.(string)
		if !ok {
			return nil, fmt.Errorf("object key is not a string")
		}
		if _, duplicate := values[key]; duplicate {
			return nil, fmt.Errorf("duplicate key %q", key)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, errConformanceMalformedJSON
		}
		values[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, errConformanceMalformedJSON
	}
	if err := conformanceTrailing(decoder); err != nil {
		return nil, err
	}
	return values, nil
}

// conformanceTrailing distinguishes a complete additional JSON value from a
// malformed suffix. Both are rejected, but the loader owns which diagnostic is
// reported: a truncated `{` after a complete value is malformed JSON, not
// trailing data.
func conformanceTrailing(decoder *json.Decoder) error {
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return fmt.Errorf("trailing data")
		}
		return errConformanceMalformedJSON
	}
	return nil
}

// decodeConformanceArray reads one JSON array of raw elements. The caller then
// applies the same exact-key rule to each object element.
func decodeConformanceArray(raw []byte) ([]json.RawMessage, error) {
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("invalid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return nil, errConformanceMalformedJSON
	}
	if delim, ok := token.(json.Delim); !ok || delim != '[' {
		return nil, fmt.Errorf("must be a JSON array")
	}
	var entries []json.RawMessage
	for decoder.More() {
		var entry json.RawMessage
		if err := decoder.Decode(&entry); err != nil {
			return nil, errConformanceMalformedJSON
		}
		entries = append(entries, entry)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, errConformanceMalformedJSON
	}
	if err := conformanceTrailing(decoder); err != nil {
		return nil, err
	}
	return entries, nil
}

func conformanceHeaderString(values map[string]json.RawMessage, key string) (*string, error) {
	raw, ok := values[key]
	if !ok {
		return nil, nil
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("%s: malformed JSON", key)
	}
	if value == nil {
		return nil, nil
	}
	text, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("%s must be a JSON string", key)
	}
	return &text, nil
}

func conformanceHeaderFormat(values map[string]json.RawMessage) (*int, error) {
	raw, ok := values["format"]
	if !ok {
		return nil, nil
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("format: malformed JSON")
	}
	if value == nil {
		return nil, nil
	}
	number, ok := value.(json.Number)
	if !ok {
		return nil, fmt.Errorf("format must be a JSON integer")
	}
	parsed, err := strconv.Atoi(number.String())
	if err != nil {
		return nil, fmt.Errorf("format must be a JSON integer")
	}
	return &parsed, nil
}

func conformanceHeaderOf(raw []byte) (conformanceHeader, error) {
	values, err := decodeConformanceObject(raw)
	if err != nil {
		return conformanceHeader{}, err
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		for _, canonical := range []string{"format", "kind", "id", "description"} {
			if key != canonical && strings.EqualFold(key, canonical) {
				return conformanceHeader{}, fmt.Errorf("header key %q must be written exactly as %q", key, canonical)
			}
		}
	}
	format, err := conformanceHeaderFormat(values)
	if err != nil {
		return conformanceHeader{}, err
	}
	kind, err := conformanceHeaderString(values, "kind")
	if err != nil {
		return conformanceHeader{}, err
	}
	id, err := conformanceHeaderString(values, "id")
	if err != nil {
		return conformanceHeader{}, err
	}
	description, err := conformanceHeaderString(values, "description")
	if err != nil {
		return conformanceHeader{}, err
	}
	var missing []string
	if format == nil {
		missing = append(missing, "format")
	}
	if kind == nil {
		missing = append(missing, "kind")
	}
	if id == nil {
		missing = append(missing, "id")
	}
	if description == nil {
		missing = append(missing, "description")
	}
	if len(missing) != 0 {
		return conformanceHeader{}, fmt.Errorf("missing required header field(s): %s", strings.Join(missing, ", "))
	}
	return conformanceHeader{
		format:      *format,
		kind:        *kind,
		id:          *id,
		description: *description,
	}, nil
}

func decodeConformance(t conformanceTestFatal, path string, raw []byte, target any) {
	t.Helper()
	if err := decodeConformanceStrict(raw, target); err != nil {
		t.Fatalf("conformance fixture %s: %v", path, err)
	}
}

// decodeConformanceStrict walks the known fixture schema instead of relying on
// encoding/json's wording for unknown fields and type mismatches. Malformed and
// trailing JSON keep the loader's own diagnostics. Object fields are validated
// in sorted key order so the first error is stable when several are invalid.
func decodeConformanceStrict(raw []byte, target any) error {
	value := reflect.ValueOf(target)
	if value.Kind() != reflect.Pointer || value.IsNil() {
		return errors.New("internal: conformance target must be a non-nil pointer")
	}
	return decodeConformanceValue(raw, value.Elem(), "")
}

var conformanceRawMessageType = reflect.TypeOf(json.RawMessage{})

func conformanceSchemaError(path, format string, args ...any) error {
	message := fmt.Sprintf(format, args...)
	if path == "" {
		return errors.New(message)
	}
	return fmt.Errorf("%s: %s", strings.TrimSuffix(path, "."), message)
}

func conformanceStructFields(target reflect.Type) map[string]int {
	fields := make(map[string]int, target.NumField())
	for i := 0; i < target.NumField(); i++ {
		field := target.Field(i)
		if field.PkgPath != "" {
			continue
		}
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		if name == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		fields[name] = i
	}
	return fields
}

func decodeConformanceValue(raw []byte, target reflect.Value, path string) error {
	if target.Type() == conformanceRawMessageType {
		target.SetBytes(append([]byte(nil), raw...))
		return nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		target.SetZero()
		return nil
	}
	switch target.Kind() {
	case reflect.Pointer:
		target.Set(reflect.New(target.Type().Elem()))
		return decodeConformanceValue(raw, target.Elem(), path)
	case reflect.Interface:
		var decoded any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&decoded); err != nil {
			return errConformanceMalformedJSON
		}
		target.Set(reflect.ValueOf(decoded))
		return nil
	case reflect.Struct:
		values, err := decodeConformanceObject(raw)
		if err != nil {
			return err
		}
		fields := conformanceStructFields(target.Type())
		for _, key := range slices.Sorted(maps.Keys(values)) {
			index, ok := fields[key]
			if !ok {
				return conformanceSchemaError(path, "unknown field %q", key)
			}
			if err := decodeConformanceValue(values[key], target.Field(index), path+key+"."); err != nil {
				return err
			}
		}
		return nil
	case reflect.Map:
		if target.Type().Key().Kind() != reflect.String {
			return fmt.Errorf("internal: unsupported conformance map key %s", target.Type().Key())
		}
		values, err := decodeConformanceObject(raw)
		if err != nil {
			return err
		}
		result := reflect.MakeMapWithSize(target.Type(), len(values))
		for _, key := range slices.Sorted(maps.Keys(values)) {
			item := reflect.New(target.Type().Elem()).Elem()
			if err := decodeConformanceValue(values[key], item, path+key+"."); err != nil {
				return err
			}
			mapKey := reflect.ValueOf(key)
			if mapKey.Type() != target.Type().Key() {
				mapKey = mapKey.Convert(target.Type().Key())
			}
			result.SetMapIndex(mapKey, item)
		}
		target.Set(result)
		return nil
	case reflect.Slice:
		entries, err := decodeConformanceArray(raw)
		if err != nil {
			return err
		}
		result := reflect.MakeSlice(target.Type(), len(entries), len(entries))
		for i, entry := range entries {
			if err := decodeConformanceValue(entry, result.Index(i), fmt.Sprintf("%s%d.", path, i)); err != nil {
				return err
			}
		}
		target.Set(result)
		return nil
	default:
		return decodeConformancePrimitive(raw, target, path)
	}
}

func decodeConformancePrimitive(raw []byte, target reflect.Value, path string) error {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return errConformanceMalformedJSON
	}
	if value == nil {
		target.SetZero()
		return nil
	}
	switch target.Kind() {
	case reflect.String:
		text, ok := value.(string)
		if !ok {
			return conformanceSchemaError(path, "must be a JSON string")
		}
		target.SetString(text)
	case reflect.Bool:
		boolean, ok := value.(bool)
		if !ok {
			return conformanceSchemaError(path, "must be a JSON boolean")
		}
		target.SetBool(boolean)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		number, ok := value.(json.Number)
		if !ok {
			return conformanceSchemaError(path, "must be a JSON integer")
		}
		parsed, err := strconv.ParseInt(number.String(), 10, target.Type().Bits())
		if err != nil {
			return conformanceSchemaError(path, "must be a JSON integer")
		}
		target.SetInt(parsed)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		number, ok := value.(json.Number)
		if !ok {
			return conformanceSchemaError(path, "must be a JSON unsigned integer")
		}
		parsed, err := strconv.ParseUint(number.String(), 10, target.Type().Bits())
		if err != nil {
			return conformanceSchemaError(path, "must be a JSON unsigned integer")
		}
		target.SetUint(parsed)
	case reflect.Float32, reflect.Float64:
		number, ok := value.(json.Number)
		if !ok {
			return conformanceSchemaError(path, "must be a JSON number")
		}
		parsed, err := strconv.ParseFloat(number.String(), target.Type().Bits())
		if err != nil {
			return conformanceSchemaError(path, "must be a JSON number")
		}
		target.SetFloat(parsed)
	default:
		return fmt.Errorf("internal: unsupported conformance field type %s", target.Type())
	}
	return nil
}

func validateConformanceProtocol(t conformanceTestFatal, path, field string, id protocol.ID, family protocol.Family) {
	t.Helper()
	parsed, err := protocol.Parse(string(id))
	if err != nil {
		t.Fatalf("conformance fixture %s: %s=%q: %v", path, field, id, err)
	}
	if descriptor, ok := protocol.Lookup(parsed); !ok || descriptor.Family != family {
		t.Fatalf("conformance fixture %s: %s=%q is not a %s protocol", path, field, id, family)
	}
}

func validateConformanceCommon(t conformanceTestFatal, path string, format int, kind, id, description string) {
	t.Helper()
	if format != 1 && format != 2 {
		t.Fatalf("conformance fixture %s: format=%d is not 1 or 2", path, format)
	}
	if !conformanceKinds[kind] {
		t.Fatalf("conformance fixture %s: kind=%q", path, kind)
	}
	if !conformanceIDRE.MatchString(id) {
		t.Fatalf("conformance fixture %s: invalid id %q", path, id)
	}
	if strings.TrimSpace(description) == "" {
		t.Fatalf("conformance fixture %s: description is required", path)
	}
}

// validateDecisionClientBody accepts the format-2 rule: an object, or a JSON
// string whose decoded bytes are the raw request body.
func validateDecisionClientBody(t conformanceTestFatal, path string, raw json.RawMessage) {
	t.Helper()
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		t.Fatalf("conformance fixture %s: client_body must be valid JSON", path)
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil || text == "" {
			t.Fatalf("conformance fixture %s: client_body string must decode to non-empty bytes", path)
		}
		return
	}
	if trimmed[0] != '{' {
		t.Fatalf("conformance fixture %s: client_body must be a JSON object or string", path)
	}
}

func conformanceProtocolFamily(t conformanceTestFatal, path, field string, id protocol.ID) protocol.Family {
	t.Helper()
	parsed, err := protocol.Parse(string(id))
	if err != nil {
		t.Fatalf("conformance fixture %s: %s=%q: %v", path, field, id, err)
	}
	descriptor, ok := protocol.Lookup(parsed)
	if !ok {
		t.Fatalf("conformance fixture %s: %s=%q is not registered", path, field, id)
	}
	return descriptor.Family
}

func validateConformanceBody(t conformanceTestFatal, path, field string, body json.RawMessage) {
	t.Helper()
	if len(bytes.TrimSpace(body)) == 0 || !json.Valid(body) {
		t.Fatalf("conformance fixture %s: %s must be valid JSON", path, field)
	}
	if first := bytes.TrimSpace(body)[0]; first != '{' && first != '[' {
		t.Fatalf("conformance fixture %s: %s must be a JSON object or array", path, field)
	}
}

func validateExactConformanceObject(t conformanceTestFatal, path, field string, body json.RawMessage) {
	t.Helper()
	value, err := parseExactConformanceJSON(body)
	if err != nil {
		t.Fatalf("conformance fixture %s: %s is not exact JSON: %v", path, field, err)
	}
	if value.kind != exactJSONObject {
		t.Fatalf("conformance fixture %s: %s must be a JSON object", path, field)
	}
}

func validateConformanceRequest(t conformanceTestFatal, path string, c conformanceRequestCase) {
	t.Helper()
	validateConformanceCommon(t, path, c.Format, c.Kind, c.ID, c.Description)
	if c.Format != 1 {
		t.Fatalf("conformance fixture %s: request format=%d want 1", path, c.Format)
	}
	inFamily := conformanceProtocolFamily(t, path, "inbound", c.Inbound)
	targetFamily := conformanceProtocolFamily(t, path, "target", c.Target)
	if inFamily != targetFamily {
		t.Fatalf("conformance fixture %s: inbound/target cross families", path)
	}
	if c.UpstreamModel == "" {
		t.Fatalf("conformance fixture %s: upstream_model is required", path)
	}
	validateConformanceBody(t, path, "client_body", c.ClientBody)
	if !strings.HasPrefix(c.Expect.Path, "/") || strings.HasPrefix(c.Expect.Path, "//") ||
		strings.Contains(c.Expect.Path, "://") || strings.ContainsAny(c.Expect.Path, "\r\n\x00") {
		t.Fatalf("conformance fixture %s: expect.path=%q is not a safe relative path", path, c.Expect.Path)
	}
	if len(c.Expect.Headers) == 0 {
		t.Fatalf("conformance fixture %s: expect.headers must name the important request headers", path)
	}
	for _, name := range slices.Sorted(maps.Keys(c.Expect.Headers)) {
		value := c.Expect.Headers[name]
		if !conformanceHeaderRE.MatchString(name) || strings.ContainsAny(value, "\r\n\x00") {
			t.Fatalf("conformance fixture %s: invalid expected header %q", path, name)
		}
		if strings.Contains(value, "://") || strings.HasPrefix(value, "//") {
			t.Fatalf("conformance fixture %s: expected header %q may not contain a URL", path, name)
		}
	}
	validateConformanceAbsentHeaders(t, path, c.Expect.Headers, c.Expect.AbsentHeaders)
	validateConformanceBody(t, path, "expect.body", c.Expect.Body)
}

func validateConformanceAbsentHeaders(t conformanceTestFatal, path string, present map[string]string, absent []string) {
	t.Helper()
	if err := conformanceAbsentHeadersError(present, absent); err != nil {
		t.Fatalf("conformance fixture %s: %v", path, err)
	}
}

func conformanceAbsentHeadersError(present map[string]string, absent []string) error {
	seen := map[string]bool{}
	for _, name := range absent {
		lower := strings.ToLower(name)
		if !conformanceHeaderRE.MatchString(name) {
			return fmt.Errorf("invalid absent header %q", name)
		}
		if seen[lower] {
			return fmt.Errorf("duplicate absent header %q", name)
		}
		seen[lower] = true
		for presentName := range present {
			if strings.EqualFold(presentName, name) {
				return fmt.Errorf("header %q is both expected and absent", name)
			}
		}
	}
	return nil
}

func conformanceUnexpectedHeader(header http.Header, name string) bool {
	return len(header.Values(name)) != 0
}

func validateConformanceResponse(t conformanceTestFatal, path string, c conformanceResponseCase) {
	t.Helper()
	validateConformanceCommon(t, path, c.Format, c.Kind, c.ID, c.Description)
	upFamily := conformanceProtocolFamily(t, path, "upstream", c.Upstream)
	clientFamily := conformanceProtocolFamily(t, path, "client", c.Client)
	if upFamily != clientFamily {
		t.Fatalf("conformance fixture %s: upstream/client cross families", path)
	}
	if c.Format == 2 {
		if upFamily != protocol.FamilyDecision || c.Stream {
			t.Fatalf("conformance fixture %s: format 2 response requires one non-stream decision body", path)
		}
	} else if upFamily == protocol.FamilyDecision {
		t.Fatalf("conformance fixture %s: decision response uses format 2", path)
	}
	if c.UpstreamModel == "" {
		t.Fatalf("conformance fixture %s: upstream_model is required", path)
	}
	validateConformanceBody(t, path, "client_body", c.ClientBody)
	if c.UpstreamBody == "" {
		t.Fatalf("conformance fixture %s: upstream_body is required", path)
	}
	if c.Stream {
		if err := validateConformanceSSE([]byte(c.UpstreamBody), c.Upstream); err != nil {
			t.Fatalf("conformance fixture %s: upstream_body is not strict SSE: %v", path, err)
		}
	}
	if c.Expect.Status < 100 || c.Expect.Status > 599 {
		t.Fatalf("conformance fixture %s: expect.status=%d", path, c.Expect.Status)
	}
	if c.Expect.ContentType == "" {
		t.Fatalf("conformance fixture %s: expect.content_type is required", path)
	}
	if c.Format == 2 {
		return
	}
	if c.Expect.Response == nil {
		t.Fatalf("conformance fixture %s: expect.response is required", path)
	}
	validateConformanceToolCalls(t, path, c.Expect.Response.ToolCalls)
	validateConformanceUsage(t, path, c.Expect.Response.Usage)
	if c.Stream && c.Expect.Response.Terminal == nil {
		t.Fatalf("conformance fixture %s: streaming responses require expect.response.terminal", path)
	}
	if !c.Stream && c.Expect.Response.Terminal != nil {
		t.Fatalf("conformance fixture %s: non-stream responses must not set expect.response.terminal", path)
	}
}

func validateConformanceToolCalls(t conformanceTestFatal, path string, calls []conformanceToolCall) {
	t.Helper()
	for i, call := range calls {
		if call.Name == "" {
			t.Fatalf("conformance fixture %s: tool_calls[%d].name is required", path, i)
		}
		if !json.Valid([]byte(call.Arguments)) && call.Arguments != "" {
			t.Fatalf("conformance fixture %s: tool_calls[%d].arguments must be JSON text", path, i)
		}
	}
}

func validateConformanceUsage(t conformanceTestFatal, path string, usage *conformanceUsageExpect) {
	t.Helper()
	if usage == nil {
		return
	}
	values := map[string]*int64{
		"input": usage.Input, "cached": usage.Cached, "cache_write": usage.CacheWrite,
		"output": usage.Output, "reasoning": usage.Reasoning, "total": usage.Total,
	}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		value := values[name]
		if value != nil && *value < 0 {
			t.Fatalf("conformance fixture %s: usage.%s must be non-negative", path, name)
		}
	}
}

func validateConformanceError(t conformanceTestFatal, path string, c conformanceErrorCase) {
	t.Helper()
	validateConformanceCommon(t, path, c.Format, c.Kind, c.ID, c.Description)
	upFamily := conformanceProtocolFamily(t, path, "upstream", c.Upstream)
	clientFamily := conformanceProtocolFamily(t, path, "client", c.Client)
	if upFamily != clientFamily {
		t.Fatalf("conformance fixture %s: upstream/client cross families", path)
	}
	if c.UpstreamModel == "" {
		t.Fatalf("conformance fixture %s: upstream_model is required", path)
	}
	if c.Format == 2 {
		validateDecisionClientBody(t, path, c.ClientBody)
	} else {
		validateConformanceBody(t, path, "client_body", c.ClientBody)
	}
	if c.Format == 2 {
		if upFamily != protocol.FamilyDecision || c.Stream || c.Expect.UpstreamSends == nil || *c.Expect.UpstreamSends != 0 ||
			strings.TrimSpace(c.Expect.ErrorCode) == "" {
			t.Fatalf("conformance fixture %s: format 2 preflight requires one non-stream decision refusal and upstream_sends: 0", path)
		}
		if c.Expect.ErrorMessage != nil && strings.TrimSpace(*c.Expect.ErrorMessage) == "" {
			t.Fatalf("conformance fixture %s: expect.error_message must not be blank", path)
		}
	} else {
		if c.UpstreamBody == "" {
			t.Fatalf("conformance fixture %s: upstream_body is required", path)
		}
		if c.Stream {
			if err := validateConformanceSSE([]byte(c.UpstreamBody), c.Upstream); err != nil {
				t.Fatalf("conformance fixture %s: upstream_body is not strict SSE: %v", path, err)
			}
		}
		if c.UpstreamStatus < 100 || c.UpstreamStatus > 599 {
			t.Fatalf("conformance fixture %s: upstream_status=%d", path, c.UpstreamStatus)
		}
	}
	if c.Expect.Status < 100 || c.Expect.Status > 599 {
		t.Fatalf("conformance fixture %s: expect.status=%d", path, c.Expect.Status)
	}
	if c.Expect.Status >= 200 && c.Expect.Status < 300 && (!c.Stream || (c.Expect.StreamErrorCode == "" &&
		c.Expect.ErrorType == "" && c.Expect.WireStatus == "" && !(c.Client == protocol.Ollama && c.Expect.MessageNonEmpty))) {
		t.Fatalf("conformance fixture %s: a 2xx error expectation requires a native stream error assertion", path)
	}
	if c.Expect.Text != "" && (!c.Stream || c.Expect.Status != 200) {
		t.Fatalf("conformance fixture %s: expect.text requires a committed 200 stream", path)
	}
	for _, value := range c.Expect.ForbiddenSubstrings {
		if value == "" {
			t.Fatalf("conformance fixture %s: forbidden_substrings must not be empty", path)
		}
	}
	if c.Expect.AllowReadError && !c.Stream {
		t.Fatalf("conformance fixture %s: allow_read_error is only valid for a committed stream", path)
	}
}

func runConformanceRequest(t *testing.T, c *conformanceRequestCase) {
	t.Helper()
	f := newProtocolCoreWithModel(t, c.Inbound, c.Target, c.UpstreamModel)
	// A media fixture states a complete synthetic request, so the replay grants
	// the trial permission only when the body actually carries media. Masking
	// stays at its default (disabled); the permission is the sole change.
	conformanceAllowMediaForBody(t, f, c.Inbound, c.ClientBody)
	// The request fixture asserts the upstream wire; the Core still needs a
	// valid response in the target protocol so the real relay completes.
	tools := bytes.Contains(c.ClientBody, []byte(`"tools"`))
	if c.Stream {
		setStreamReply(t, f, protocolUpstreamResponse(c.Target, tools, true), c.Target)
	} else {
		setJSONReply(t, f, protocolUpstreamResponse(c.Target, tools, false))
	}
	status, _, raw := f.SendClient(t, c.Inbound, c.Stream, protocolSessionID, c.ClientBody)
	if status != http.StatusOK {
		t.Fatalf("client status=%d body=%s", status, raw)
	}
	sends := f.Upstream.Sends()
	if len(sends) != 1 {
		t.Fatalf("upstream sends=%d want 1", len(sends))
	}
	send := sends[0]
	if send.URL != c.Expect.Path {
		t.Fatalf("upstream path=%q want %q", send.URL, c.Expect.Path)
	}
	for name, want := range c.Expect.Headers {
		want = strings.ReplaceAll(want, providerKeyPlaceholder, protocolProviderKey)
		if got := send.Header.Get(name); got != want {
			t.Fatalf("upstream header %s=%q want %q", name, got, want)
		}
	}
	for _, name := range c.Expect.AbsentHeaders {
		if conformanceUnexpectedHeader(send.Header, name) {
			t.Fatalf("upstream header %s=%q must be absent", name, send.Header.Values(name))
		}
	}
	requireConformanceJSON(t, "upstream body", send.Body, c.Expect.Body)
	if bytes.Contains(send.Body, []byte(protocolDataToken)) || bytes.Contains(send.Body, []byte(protocolControlToken)) {
		t.Fatalf("upstream body leaked a local token")
	}
}

// conformanceAllowMediaForBody grants the explicit opaque-media trial
// permission for a fixture whose synthetic client body carries media. The
// default privacy policy denies media, so a positive media fixture cannot be
// replayed through the real Core without this published setting. A body with no
// media leaves the policy untouched.
func conformanceAllowMediaForBody(t *testing.T, f *protocolCoreFixture, inbound protocol.ID, body json.RawMessage) {
	t.Helper()
	probe := body
	if inbound == protocol.OpenAIChat {
		// The real Chat admission moves tool-result images into a user message
		// before the media check. Apply the same transformation to the detection
		// copy so a tool-only image also grants the trial permission.
		if normalized, _, err := protocol.NormalizeChatToolImagesWithin(body, 0); err == nil {
			probe = normalized
		}
	}
	summary, err := protocol.InspectRequestMedia(inbound, probe)
	if err != nil {
		return
	}
	if summary.Images+summary.Documents+summary.Audio+summary.Video == 0 {
		return
	}
	protocolMediaPrivacy(t, f, false, true, nil)
}

func runConformanceResponse(t *testing.T, c *conformanceResponseCase) {
	t.Helper()
	f := newProtocolCoreWithModel(t, c.Client, c.Upstream, c.UpstreamModel)
	upstreamBody := []byte(c.UpstreamBody)
	if c.Stream {
		if err := validateConformanceSSE(upstreamBody, c.Upstream); err != nil {
			t.Fatalf("upstream_body is not strict SSE: %v", err)
		}
		setStreamReply(t, f, upstreamBody, c.Upstream)
	} else {
		setJSONReply(t, f, upstreamBody)
	}
	status, header, raw := f.SendClient(t, c.Client, c.Stream, protocolSessionID, c.ClientBody)
	if sends := f.Upstream.Sends(); len(sends) != 1 {
		t.Fatalf("upstream sends=%d want 1", len(sends))
	}
	if status != c.Expect.Status {
		t.Fatalf("client status=%d want %d body=%s", status, c.Expect.Status, raw)
	}
	if got := header.Get("Content-Type"); got != c.Expect.ContentType {
		t.Fatalf("client Content-Type=%q want %q", got, c.Expect.ContentType)
	}
	var view wireResponseView
	if c.Stream {
		if err := validateConformanceSSE(raw, c.Client); err != nil {
			t.Fatalf("client stream is not strict SSE: %v\n%s", err, raw)
		}
		view = protocolStreamView(t, c.Client, raw)
	} else {
		view = protocolResponseView(t, c.Client, raw)
	}
	requireConformanceResponseView(t, view, *c.Expect.Response)
	if c.Expect.Response.Usage != nil {
		usage := conformanceUsageOf(t, c.Client, raw, c.Stream)
		requireConformanceUsage(t, usage, *c.Expect.Response.Usage)
	}
}

func requireConformanceResponseView(t *testing.T, got wireResponseView, want conformanceResponseViewExpect) {
	t.Helper()
	if got.Text != want.Text {
		t.Fatalf("client text=%q want %q", got.Text, want.Text)
	}
	if want.Model != "" && got.Model != want.Model {
		t.Fatalf("client model=%q want %q", got.Model, want.Model)
	}
	if want.FinishReason != "" && got.Finish != want.FinishReason {
		t.Fatalf("client finish=%q want %q", got.Finish, want.FinishReason)
	}
	if want.Terminal != nil && got.Terminal != *want.Terminal {
		t.Fatalf("client terminal=%v want %v", got.Terminal, *want.Terminal)
	}
	if len(got.Calls) != len(want.ToolCalls) {
		t.Fatalf("client tool calls=%+v want %+v", got.Calls, want.ToolCalls)
	}
	for i, call := range want.ToolCalls {
		actual := got.Calls[i]
		if actual.Name != call.Name {
			t.Fatalf("client tool call[%d] name=%q want %q", i, actual.Name, call.Name)
		}
		if !sameArgs(actual.Args, call.Arguments) {
			t.Fatalf("client tool call[%d] arguments=%q want %q", i, actual.Args, call.Arguments)
		}
		if call.ID == "" {
			if actual.ID == "" {
				t.Fatalf("client tool call[%d] lost its ID", i)
			}
		} else if actual.ID != call.ID {
			t.Fatalf("client tool call[%d] id=%q want %q", i, actual.ID, call.ID)
		}
	}
}

func requireConformanceUsage(t *testing.T, got, want conformanceUsageExpect) {
	t.Helper()
	check := func(name string, got, want *int64) {
		if want == nil {
			return
		}
		if got == nil || *got != *want {
			gotText := "absent"
			if got != nil {
				gotText = strconv.FormatInt(*got, 10)
			}
			t.Fatalf("client usage.%s=%s want %d", name, gotText, *want)
		}
	}
	check("input", got.Input, want.Input)
	check("cached", got.Cached, want.Cached)
	check("cache_write", got.CacheWrite, want.CacheWrite)
	check("output", got.Output, want.Output)
	check("reasoning", got.Reasoning, want.Reasoning)
	check("total", got.Total, want.Total)
}

type conformanceErrorOutcome struct {
	status      int
	header      http.Header
	raw         []byte
	readErr     error
	contentType string
}

// runConformanceError replays a streaming error fixture with one whole upstream
// read and with one frame per read, then requires the client result to match.
// Batching must not decide whether a valid prefix is delivered or committed.
func runConformanceError(t *testing.T, c *conformanceErrorCase) {
	t.Helper()
	if !c.Stream {
		outcome := replayConformanceError(t, c, protocolReadDefault)
		assertConformanceError(t, c, outcome)
		return
	}
	var whole, framed conformanceErrorOutcome
	if !t.Run("single_read", func(t *testing.T) {
		whole = replayConformanceError(t, c, protocolReadWhole)
		assertConformanceError(t, c, whole)
	}) {
		return
	}
	if !t.Run("per_frame", func(t *testing.T) {
		framed = replayConformanceError(t, c, protocolReadPerFrame)
		assertConformanceError(t, c, framed)
	}) {
		return
	}
	if err := compareConformanceErrorPair(t, c.Client, whole, framed); err != nil {
		t.Fatal(err)
	}
}

func replayConformanceError(t *testing.T, c *conformanceErrorCase, mode protocolReadMode) conformanceErrorOutcome {
	t.Helper()
	f := newProtocolCoreWithModelRead(t, c.Client, c.Upstream, c.UpstreamModel, mode)
	if c.Stream {
		if err := validateConformanceSSE([]byte(c.UpstreamBody), c.Upstream); err != nil {
			t.Fatalf("upstream_body is not strict SSE: %v", err)
		}
	}
	contentType := "application/json"
	if c.Stream {
		d, _ := protocol.Lookup(c.Upstream)
		contentType = d.StreamContentType
	}
	f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		status := c.UpstreamStatus
		if status == http.StatusTooManyRequests && c.Expect.RetryAfter != "" {
			w.Header().Set("Retry-After", c.Expect.RetryAfter)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, c.UpstreamBody)
	})
	status, header, raw, readErr := f.DoRaw(t, f.DataAddr, http.MethodPost,
		protocolRoutes(c.Client, c.Stream), protocolHeaders(c.Client, protocolSessionID), c.ClientBody)
	if sends := f.Upstream.Sends(); len(sends) != 1 {
		t.Fatalf("upstream sends=%d want 1", len(sends))
	}
	return conformanceErrorOutcome{status: status, header: header, raw: raw, readErr: readErr, contentType: contentType}
}

func assertConformanceError(t *testing.T, c *conformanceErrorCase, outcome conformanceErrorOutcome) {
	t.Helper()
	status, header, raw, readErr := outcome.status, outcome.header, outcome.raw, outcome.readErr
	if readErr != nil && !c.Expect.AllowReadError {
		t.Fatalf("client read failed: %v body=%s", readErr, raw)
	}
	if status != c.Expect.Status {
		t.Fatalf("client status=%d want %d body=%s", status, c.Expect.Status, raw)
	}
	if c.Expect.RetryAfter != "" {
		if got := header.Get("Retry-After"); got != c.Expect.RetryAfter {
			t.Fatalf("client Retry-After=%q want %q", got, c.Expect.RetryAfter)
		}
	}
	if c.Stream && c.Expect.Status == http.StatusOK {
		if err := validateConformanceSSE(raw, c.Client); err != nil {
			t.Fatalf("client stream is not strict SSE: %v\n%s", err, raw)
		}
		view := protocolStreamView(t, c.Client, raw)
		if c.Expect.Text != "" && view.Text != c.Expect.Text {
			t.Fatalf("client text=%q want %q body=%s", view.Text, c.Expect.Text, raw)
		}
	}
	if c.Expect.StreamErrorCode != "" || c.Expect.ErrorCode != "" || c.Expect.ErrorType != "" || c.Expect.WireStatus != "" || c.Expect.MessageNonEmpty {
		var envelope conformanceErrorView
		if c.Stream && status == http.StatusOK {
			envelope = conformanceStreamErrorOf(t, c.Client, raw)
		} else {
			envelope = conformanceErrorEnvelopeOf(t, c.Client, raw)
		}
		if c.Expect.StreamErrorCode != "" && envelope.code != c.Expect.StreamErrorCode {
			t.Fatalf("stream error code=%q want %q body=%s", envelope.code, c.Expect.StreamErrorCode, raw)
		}
		if c.Expect.ErrorCode != "" && envelope.code != c.Expect.ErrorCode {
			t.Fatalf("client error code=%q want %q body=%s", envelope.code, c.Expect.ErrorCode, raw)
		}
		if c.Expect.ErrorType != "" && envelope.errorType != c.Expect.ErrorType {
			t.Fatalf("client error type=%q want %q body=%s", envelope.errorType, c.Expect.ErrorType, raw)
		}
		if c.Expect.WireStatus != "" && envelope.wireStatus != c.Expect.WireStatus {
			t.Fatalf("client wire status=%q want %q body=%s", envelope.wireStatus, c.Expect.WireStatus, raw)
		}
		if c.Expect.MessageNonEmpty && envelope.message == "" {
			t.Fatalf("client error has no message: %s", raw)
		}
	}
	for _, forbidden := range c.Expect.ForbiddenSubstrings {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Fatalf("client body leaked %q: %s", forbidden, raw)
		}
	}
	if c.Expect.TerminalAbsent && conformanceClientTerminal(c.Client, raw) {
		t.Fatalf("stream manufactured a success terminal: %s", raw)
	}
}

func compareConformanceErrorPair(t *testing.T, client protocol.ID, whole, framed conformanceErrorOutcome) error {
	t.Helper()
	if whole.status != framed.status {
		return fmt.Errorf("read boundary changed status: whole=%d per_frame=%d", whole.status, framed.status)
	}
	if got, want := framed.header.Get("Content-Type"), whole.header.Get("Content-Type"); got != want {
		return fmt.Errorf("read boundary changed Content-Type: whole=%q per_frame=%q", want, got)
	}
	if (whole.readErr != nil) != (framed.readErr != nil) {
		return fmt.Errorf("read boundary changed client read failure: whole=%v per_frame=%v", whole.readErr, framed.readErr)
	}
	if whole.status != http.StatusOK {
		normalizedWhole, err := conformanceHTTPErrorJSON(client, whole.raw)
		if err != nil {
			return fmt.Errorf("whole client error body: %w", err)
		}
		normalizedFramed, err := conformanceHTTPErrorJSON(client, framed.raw)
		if err != nil {
			return fmt.Errorf("per_frame client error body: %w", err)
		}
		if !reflect.DeepEqual(normalizedWhole, normalizedFramed) {
			return fmt.Errorf("read boundary changed the client JSON error:\nwhole=%s\nper_frame=%s",
				canonicalConformanceJSON(t, normalizedWhole), canonicalConformanceJSON(t, normalizedFramed))
		}
		return nil
	}
	normalizedWhole := conformanceNormalizeStream(t, client, whole.raw)
	normalizedFramed := conformanceNormalizeStream(t, client, framed.raw)
	if !bytes.Equal(normalizedWhole, normalizedFramed) {
		return fmt.Errorf("read boundary changed the client stream:\nwhole=%s\nper_frame=%s", normalizedWhole, normalizedFramed)
	}
	return nil
}

func conformanceHTTPErrorJSON(client protocol.ID, raw []byte) (map[string]any, error) {
	value, err := decodeConformanceJSON(raw)
	if err != nil {
		return nil, err
	}
	envelope, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected a JSON error object")
	}
	// Chat can carry the local correlation ID at the top level (relay)
	// or inside error (dispatch). Preserve every other field and value.
	if client == protocol.OpenAIChat {
		inner, _ := envelope["error"].(map[string]any)
		for _, fields := range []map[string]any{envelope, inner} {
			if id, ok := fields["request_id"].(string); ok && conformanceRequestIDRE.MatchString(id) {
				fields["request_id"] = "<volatile>"
			}
		}
	}
	return envelope, nil
}

// conformanceClientTerminal reports the protocol's successful terminal marker.
// A failed stream must not synthesize any of them.
func conformanceClientTerminal(id protocol.ID, raw []byte) bool {
	switch id {
	case protocol.OpenAIChat:
		return bytes.Contains(raw, []byte("[DONE]")) || bytes.Contains(raw, []byte(`"finish_reason":"stop"`))
	case protocol.OpenAIResponses:
		return bytes.Contains(raw, []byte("response.completed"))
	case protocol.AnthropicMessages:
		return bytes.Contains(raw, []byte("message_stop"))
	case protocol.Gemini:
		return bytes.Contains(raw, []byte(`"finishReason"`))
	case protocol.Ollama:
		return bytes.Contains(raw, []byte(`"done":true`))
	}
	return false
}

// conformanceNormalizeStream rewrites only server-generated volatile values
// (opaque IDs and creation times) and re-encodes each frame canonically. Text,
// frame order, frame boundaries, events and error surfaces remain compared.
func conformanceNormalizeStream(t *testing.T, id protocol.ID, raw []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	if id == protocol.Ollama {
		for _, line := range bytes.Split(raw, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if len(line) == 0 {
				continue
			}
			out.Write(conformanceNormalizeStreamJSON(t, id, line))
			out.WriteByte('\n')
		}
		return out.Bytes()
	}
	for _, frame := range parseSSE(t, raw) {
		data := conformanceNormalizeStreamJSON(t, id, []byte(frame.data))
		if frame.event != "" {
			out.WriteString("event: " + frame.event + "\n")
		}
		out.WriteString("data: " + string(data) + "\n\n")
	}
	return out.Bytes()
}

func conformanceNormalizeStreamJSON(t *testing.T, id protocol.ID, raw []byte) []byte {
	t.Helper()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return raw
	}
	if id == protocol.Gemini {
		if chunk, ok := value.(map[string]any); ok {
			if responseID, ok := chunk["responseId"].(string); ok && responseID != "" {
				chunk["responseId"] = "<volatile>"
			}
		}
	}
	normalized, err := json.Marshal(conformanceNormalizeValue(value))
	if err != nil {
		t.Fatalf("normalize conformance frame: %v", err)
	}
	return normalized
}

func conformanceNormalizeValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, member := range v {
			switch key {
			case "id", "item_id", "created", "created_at":
				v[key] = "<volatile>"
			default:
				v[key] = conformanceNormalizeValue(member)
			}
		}
		return v
	case []any:
		for i, member := range v {
			v[i] = conformanceNormalizeValue(member)
		}
		return v
	default:
		return value
	}
}

type conformanceErrorView struct {
	code, errorType, wireStatus, message string
}

func conformanceErrorEnvelopeOf(t *testing.T, id protocol.ID, raw []byte) conformanceErrorView {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("%s client error is not JSON: %v\n%s", id, err, raw)
	}
	errorRaw, ok := top["error"]
	if !ok {
		t.Fatalf("%s client error has no error member: %s", id, raw)
	}
	if protocol.IsDecision(id) {
		var object struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(errorRaw, &object) != nil {
			t.Fatalf("%s decision error shape: %s", id, raw)
		}
		return conformanceErrorView{code: object.Code, message: object.Message}
	}
	switch id {
	case protocol.Ollama:
		var message string
		if json.Unmarshal(errorRaw, &message) != nil {
			t.Fatalf("%s client error is not a string: %s", id, raw)
		}
		return conformanceErrorView{message: message}
	case protocol.Gemini:
		var wire struct {
			Code    int    `json:"code"`
			Status  string `json:"status"`
			Message string `json:"message"`
		}
		if json.Unmarshal(errorRaw, &wire) != nil {
			t.Fatalf("%s client error shape: %s", id, raw)
		}
		return conformanceErrorView{wireStatus: wire.Status, message: wire.Message}
	default:
		var object struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(errorRaw, &object) != nil {
			t.Fatalf("%s client error shape: %s", id, raw)
		}
		return conformanceErrorView{code: object.Code, errorType: object.Type, message: object.Message}
	}
}

// A committed stream ends with the client protocol's native error frame, not
// a second HTTP response. Read that frame using the client's framing.
func conformanceStreamErrorOf(t *testing.T, id protocol.ID, raw []byte) conformanceErrorView {
	t.Helper()
	if id == protocol.Ollama {
		lines := bytes.TrimSpace(raw)
		return conformanceErrorEnvelopeOf(t, id, lines[bytes.LastIndexByte(lines, '\n')+1:])
	}
	frames := parseSSE(t, raw)
	if len(frames) == 0 {
		t.Fatal("client stream has no error frame")
	}
	last := frames[len(frames)-1]
	if (id == protocol.AnthropicMessages || id == protocol.OpenAIResponses) && last.event != "error" {
		t.Fatalf("last client event=%q want error: %s", last.event, raw)
	}
	if id == protocol.OpenAIResponses {
		var payload struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(last.data), &payload); err != nil {
			t.Fatalf("client error frame is not JSON: %v\n%s", err, raw)
		}
		return conformanceErrorView{code: payload.Code, message: payload.Message}
	}
	return conformanceErrorEnvelopeOf(t, id, []byte(last.data))
}

// validateConformanceSSE is the D2-only strict framing check: every event must
// end with a blank line, and the named-event protocols (Messages and Responses)
// must carry an event name that equals the data object's type. It deliberately
// does not change the shared protocolMatrix parser, which accepts a final
// unterminated frame for legacy cases.
func validateConformanceSSE(raw []byte, id protocol.ID) error {
	if id == protocol.Ollama {
		return nil
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return fmt.Errorf("empty stream")
	}
	if !bytes.HasSuffix(raw, []byte("\n\n")) && !bytes.HasSuffix(raw, []byte("\r\n\r\n")) {
		return fmt.Errorf("missing blank line terminator")
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	var event, data string
	hasData, frames := false, 0
	flush := func() error {
		if event == "" && !hasData {
			return nil
		}
		frames++
		if id == protocol.AnthropicMessages || id == protocol.OpenAIResponses {
			if event == "" {
				return fmt.Errorf("named-event frame has no event name")
			}
			if !hasData || strings.TrimSpace(data) == "" {
				return fmt.Errorf("event %q has no data", event)
			}
			var payload struct {
				Type string `json:"type"`
			}
			decoder := json.NewDecoder(strings.NewReader(data))
			if err := decoder.Decode(&payload); err != nil {
				var typeError *json.UnmarshalTypeError
				if errors.As(err, &typeError) {
					if typeError.Field != "" {
						return fmt.Errorf("event %q: data.type must be a JSON string", event)
					}
					return fmt.Errorf("event %q: data must be a JSON object", event)
				}
				return fmt.Errorf("event %q: %w", event, errConformanceMalformedJSON)
			}
			if err := conformanceTrailing(decoder); err != nil {
				return fmt.Errorf("event %q: %w", event, err)
			}
			if payload.Type == "" {
				return fmt.Errorf("event %q data has no type", event)
			}
			if payload.Type != event {
				return fmt.Errorf("event %q data type %q", event, payload.Type)
			}
		}
		event, data, hasData = "", "", false
		return nil
	}
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			if hasData {
				data += "\n"
			}
			data += strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
			hasData = true
			continue
		}
		// id:, retry: and unknown fields are ignored; they do not affect the
		// named-event/data-type contract.
	}
	if event != "" || hasData {
		return fmt.Errorf("missing blank line terminator")
	}
	if frames == 0 {
		return fmt.Errorf("empty stream")
	}
	return nil
}

// conformanceUsageOf reads the client's own wire usage counters. It intentionally
// mirrors the published protocol shapes instead of the internal representation.
func conformanceUsageOf(t *testing.T, id protocol.ID, raw []byte, stream bool) conformanceUsageExpect {
	t.Helper()
	if stream {
		return conformanceStreamUsageOf(t, id, raw)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("%s client response is not JSON: %v", id, err)
	}
	return conformanceUsageFromTop(t, id, top)
}

func conformanceUsageFromTop(t *testing.T, id protocol.ID, top map[string]json.RawMessage) conformanceUsageExpect {
	t.Helper()
	var out conformanceUsageExpect
	switch id {
	case protocol.OpenAIChat:
		var usage struct {
			Prompt     *int64 `json:"prompt_tokens"`
			Completion *int64 `json:"completion_tokens"`
			Total      *int64 `json:"total_tokens"`
			PromptInfo struct {
				Cached *int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			CompletionInfo struct {
				Reasoning *int64 `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		}
		unmarshalConformance(t, "usage", top["usage"], &usage)
		out.Input, out.Output, out.Total, out.Cached, out.Reasoning =
			usage.Prompt, usage.Completion, usage.Total, usage.PromptInfo.Cached, usage.CompletionInfo.Reasoning
		if rawUsage := top["usage"]; len(rawUsage) == 0 && hasConformanceCounter(top, "prompt_tokens") {
			var inline struct {
				Prompt     *int64 `json:"prompt_tokens"`
				Completion *int64 `json:"completion_tokens"`
			}
			unmarshalConformance(t, "inline usage", mustConformanceJSON(t, top), &inline)
			out.Input, out.Output = inline.Prompt, inline.Completion
		}
	case protocol.OpenAIResponses:
		var usage struct {
			Input     *int64 `json:"input_tokens"`
			Output    *int64 `json:"output_tokens"`
			Total     *int64 `json:"total_tokens"`
			InputInfo struct {
				Cached *int64 `json:"cached_tokens"`
			} `json:"input_tokens_details"`
			OutputInfo struct {
				Reasoning *int64 `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
		}
		unmarshalConformance(t, "usage", top["usage"], &usage)
		out.Input, out.Output, out.Total, out.Cached, out.Reasoning =
			usage.Input, usage.Output, usage.Total, usage.InputInfo.Cached, usage.OutputInfo.Reasoning
	case protocol.AnthropicMessages:
		var usage struct {
			Input      *int64 `json:"input_tokens"`
			CacheWrite *int64 `json:"cache_creation_input_tokens"`
			Cached     *int64 `json:"cache_read_input_tokens"`
			Output     *int64 `json:"output_tokens"`
		}
		unmarshalConformance(t, "usage", top["usage"], &usage)
		out.Input, out.CacheWrite, out.Cached, out.Output = usage.Input, usage.CacheWrite, usage.Cached, usage.Output
	case protocol.Gemini:
		var usage struct {
			Input      *int64 `json:"promptTokenCount"`
			Candidates *int64 `json:"candidatesTokenCount"`
			Reasoning  *int64 `json:"thoughtsTokenCount"`
			Cached     *int64 `json:"cachedContentTokenCount"`
			Total      *int64 `json:"totalTokenCount"`
		}
		unmarshalConformance(t, "usageMetadata", top["usageMetadata"], &usage)
		out.Input, out.Output, out.Reasoning, out.Cached, out.Total =
			usage.Input, usage.Candidates, usage.Reasoning, usage.Cached, usage.Total
	case protocol.Ollama:
		var usage struct {
			Input  *int64 `json:"prompt_eval_count"`
			Output *int64 `json:"eval_count"`
		}
		unmarshalConformance(t, "usage", mustConformanceJSON(t, top), &usage)
		out.Input, out.Output = usage.Input, usage.Output
	}
	return out
}

func conformanceStreamUsageOf(t *testing.T, id protocol.ID, raw []byte) conformanceUsageExpect {
	t.Helper()
	var out conformanceUsageExpect
	switch id {
	case protocol.OpenAIChat:
		for _, frame := range parseSSE(t, raw) {
			var chunk struct {
				Usage json.RawMessage `json:"usage"`
			}
			if json.Unmarshal([]byte(frame.data), &chunk) != nil || len(chunk.Usage) == 0 || string(bytes.TrimSpace(chunk.Usage)) == "null" {
				continue
			}
			var usage map[string]json.RawMessage
			_ = json.Unmarshal(chunk.Usage, &usage)
			mergeConformanceUsage(&out, conformanceChatUsage(t, usage))
		}
	case protocol.OpenAIResponses:
		for _, frame := range parseSSE(t, raw) {
			var event struct {
				Response struct {
					Usage json.RawMessage `json:"usage"`
				} `json:"response"`
			}
			if json.Unmarshal([]byte(frame.data), &event) != nil || len(event.Response.Usage) == 0 {
				continue
			}
			var usage map[string]json.RawMessage
			_ = json.Unmarshal(event.Response.Usage, &usage)
			mergeConformanceUsage(&out, conformanceResponsesUsage(t, usage))
		}
	case protocol.AnthropicMessages:
		for _, frame := range parseSSE(t, raw) {
			var event struct {
				Message struct {
					Usage json.RawMessage `json:"usage"`
				} `json:"message"`
				Usage json.RawMessage `json:"usage"`
			}
			if json.Unmarshal([]byte(frame.data), &event) != nil {
				continue
			}
			var usage map[string]json.RawMessage
			if len(event.Message.Usage) > 0 {
				_ = json.Unmarshal(event.Message.Usage, &usage)
				mergeConformanceUsage(&out, conformanceMessagesUsage(t, usage))
			}
			if len(event.Usage) > 0 {
				_ = json.Unmarshal(event.Usage, &usage)
				mergeConformanceUsage(&out, conformanceMessagesUsage(t, usage))
			}
		}
	case protocol.Gemini:
		for _, frame := range parseSSE(t, raw) {
			var chunk struct {
				UsageMetadata json.RawMessage `json:"usageMetadata"`
			}
			if json.Unmarshal([]byte(frame.data), &chunk) != nil || len(chunk.UsageMetadata) == 0 {
				continue
			}
			var usage map[string]json.RawMessage
			_ = json.Unmarshal(chunk.UsageMetadata, &usage)
			mergeConformanceUsage(&out, conformanceGeminiUsage(t, usage))
		}
	case protocol.Ollama:
		scanner := bufio.NewScanner(bytes.NewReader(raw))
		scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			var chunk struct {
				Input  *int64 `json:"prompt_eval_count"`
				Output *int64 `json:"eval_count"`
			}
			if json.Unmarshal(line, &chunk) != nil {
				continue
			}
			if chunk.Input != nil {
				out.Input = chunk.Input
			}
			if chunk.Output != nil {
				out.Output = chunk.Output
			}
		}
	}
	return out
}

func conformanceChatUsage(t *testing.T, top map[string]json.RawMessage) conformanceUsageExpect {
	t.Helper()
	var out conformanceUsageExpect
	var usage struct {
		Prompt     *int64 `json:"prompt_tokens"`
		Completion *int64 `json:"completion_tokens"`
		Total      *int64 `json:"total_tokens"`
		PromptInfo struct {
			Cached *int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionInfo struct {
			Reasoning *int64 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	}
	unmarshalConformance(t, "usage", mustConformanceJSON(t, top), &usage)
	out.Input, out.Output, out.Total, out.Cached, out.Reasoning =
		usage.Prompt, usage.Completion, usage.Total, usage.PromptInfo.Cached, usage.CompletionInfo.Reasoning
	return out
}

func conformanceResponsesUsage(t *testing.T, top map[string]json.RawMessage) conformanceUsageExpect {
	t.Helper()
	var out conformanceUsageExpect
	var usage struct {
		Input     *int64 `json:"input_tokens"`
		Output    *int64 `json:"output_tokens"`
		Total     *int64 `json:"total_tokens"`
		InputInfo struct {
			Cached *int64 `json:"cached_tokens"`
		} `json:"input_tokens_details"`
		OutputInfo struct {
			Reasoning *int64 `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	}
	unmarshalConformance(t, "usage", mustConformanceJSON(t, top), &usage)
	out.Input, out.Output, out.Total, out.Cached, out.Reasoning =
		usage.Input, usage.Output, usage.Total, usage.InputInfo.Cached, usage.OutputInfo.Reasoning
	return out
}

func conformanceMessagesUsage(t *testing.T, top map[string]json.RawMessage) conformanceUsageExpect {
	t.Helper()
	var out conformanceUsageExpect
	var usage struct {
		Input      *int64 `json:"input_tokens"`
		CacheWrite *int64 `json:"cache_creation_input_tokens"`
		Cached     *int64 `json:"cache_read_input_tokens"`
		Output     *int64 `json:"output_tokens"`
	}
	unmarshalConformance(t, "usage", mustConformanceJSON(t, top), &usage)
	out.Input, out.CacheWrite, out.Cached, out.Output = usage.Input, usage.CacheWrite, usage.Cached, usage.Output
	return out
}

func conformanceGeminiUsage(t *testing.T, top map[string]json.RawMessage) conformanceUsageExpect {
	t.Helper()
	var out conformanceUsageExpect
	var usage struct {
		Input      *int64 `json:"promptTokenCount"`
		Candidates *int64 `json:"candidatesTokenCount"`
		Reasoning  *int64 `json:"thoughtsTokenCount"`
		Cached     *int64 `json:"cachedContentTokenCount"`
		Total      *int64 `json:"totalTokenCount"`
	}
	unmarshalConformance(t, "usageMetadata", mustConformanceJSON(t, top), &usage)
	out.Input, out.Output, out.Reasoning, out.Cached, out.Total =
		usage.Input, usage.Candidates, usage.Reasoning, usage.Cached, usage.Total
	return out
}

func mergeConformanceUsage(dst *conformanceUsageExpect, src conformanceUsageExpect) {
	if src.Input != nil {
		dst.Input = src.Input
	}
	if src.Cached != nil {
		dst.Cached = src.Cached
	}
	if src.CacheWrite != nil {
		dst.CacheWrite = src.CacheWrite
	}
	if src.Output != nil {
		dst.Output = src.Output
	}
	if src.Reasoning != nil {
		dst.Reasoning = src.Reasoning
	}
	if src.Total != nil {
		dst.Total = src.Total
	}
}

func unmarshalConformance(t *testing.T, field string, raw json.RawMessage, target any) {
	t.Helper()
	if len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return
	}
	if err := json.Unmarshal(raw, target); err != nil {
		t.Fatalf("client %s: %v", field, err)
	}
}

func hasConformanceCounter(top map[string]json.RawMessage, key string) bool {
	_, ok := top[key]
	return ok
}

func mustConformanceJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal conformance value: %v", err)
	}
	return raw
}

// conformanceJSONText keeps a JSON-encoded string's native outer type: it
// compares equal only to another encoded string with the same embedded value,
// never to an actual JSON object or array.
type conformanceJSONText struct {
	Value any
}

func requireConformanceJSON(t *testing.T, field string, got, want []byte) {
	t.Helper()
	ok, err := conformanceJSONEqual(got, want)
	if err != nil {
		t.Fatalf("%s: %v\n got %s\nwant %s", field, err, got, want)
	}
	if !ok {
		gotValue, _ := decodeConformanceJSON(got)
		wantValue, _ := decodeConformanceJSON(want)
		t.Fatalf("%s differs:\n got %s\nwant %s", field, canonicalConformanceJSON(t, normalizeConformanceJSONStrings(gotValue)), canonicalConformanceJSON(t, normalizeConformanceJSONStrings(wantValue)))
	}
}

// requireExactConformanceJSON compares a complete format-2 client value: no
// projections, no member normalisation, exact array order and JSON types, and
// lossless numeric equality. Duplicate members or trailing tokens in either
// document are load failures, not differences.
func requireExactConformanceJSON(t *testing.T, field string, got, want []byte) {
	t.Helper()
	differences, err := exactConformanceJSONDifferences(got, want)
	if err != nil {
		t.Fatalf("%s: %v\n got %s\nwant %s", field, err, got, want)
	}
	if len(differences) != 0 {
		t.Fatalf("%s differs:\n%s\n got %s\nwant %s", field, strings.Join(differences, "\n"), got, want)
	}
}

func conformanceJSONEqual(got, want []byte) (bool, error) {
	gotValue, err := decodeConformanceJSON(got)
	if err != nil {
		return false, fmt.Errorf("actual is not JSON: %w", err)
	}
	wantValue, err := decodeConformanceJSON(want)
	if err != nil {
		return false, fmt.Errorf("expectation is not JSON: %w", err)
	}
	gotValue = normalizeConformanceJSONStrings(gotValue)
	wantValue = normalizeConformanceJSONStrings(wantValue)
	return reflect.DeepEqual(gotValue, wantValue), nil
}

func decodeConformanceJSON(raw []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("trailing JSON")
	}
	return value, nil
}

// normalizeConformanceJSONStrings wraps JSON text carried by a string-valued
// "arguments" field. The wrapper keeps the native outer wire type distinct:
// a JSON string never equals an object or array merely because its content
// parses as JSON. Embedded whitespace is still insignificant.
func normalizeConformanceJSONStrings(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			text, ok := item.(string)
			if ok && key == "arguments" {
				trimmed := strings.TrimSpace(text)
				if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
					if embedded, err := decodeConformanceJSON([]byte(trimmed)); err == nil {
						v[key] = conformanceJSONText{Value: normalizeConformanceJSONStrings(embedded)}
						continue
					}
				}
			}
			v[key] = normalizeConformanceJSONStrings(item)
		}
		return v
	case []any:
		for i, item := range v {
			v[i] = normalizeConformanceJSONStrings(item)
		}
		return v
	default:
		return value
	}
}

func canonicalConformanceJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("canonical JSON: %v", err)
	}
	return string(raw)
}

// TestProtocolConformanceCoverage keeps the first-batch coverage explicit:
// every conversation protocol appears in both directions, and the suite keeps
// streaming, tools, cached usage and error cases. Deferred Go skips are visible
// but not counted; they cannot hide an executable fixture from coverage.
func TestProtocolConformanceCoverage(t *testing.T) {
	cases := loadConformanceReplayCases(t)
	requests, responses, errors := map[protocol.ID]bool{}, map[protocol.ID]bool{}, map[protocol.ID]bool{}
	streamErrorOrigins, streamErrorClients := map[protocol.ID]bool{}, map[protocol.ID]bool{}
	var streamRequests, streamResponses, toolRequests, toolResponses, cached, errorCases, deferred int
	for _, c := range cases {
		if c.skipReason != "" {
			deferred++
			continue
		}
		if c.request == nil && c.response == nil && c.error == nil {
			t.Fatalf("conformance fixture %s was neither validated nor deferred", c.id)
		}
		switch c.kind {
		case "request":
			requests[c.request.Inbound] = true
			requests[c.request.Target] = true
			if c.request.Stream {
				streamRequests++
			}
			if len(c.request.Expect.Body) > 0 && bytes.Contains(c.request.Expect.Body, []byte(`"tools"`)) {
				toolRequests++
			}
		case "response":
			responses[c.response.Upstream] = true
			responses[c.response.Client] = true
			if c.response.Stream {
				streamResponses++
			}
			if c.response.Format == 2 {
				continue
			}
			if strings.TrimSpace(c.response.Expect.Response.Text) == "" && len(c.response.Expect.Response.ToolCalls) > 0 {
				toolResponses++
			}
			if c.response.Expect.Response.Usage != nil && c.response.Expect.Response.Usage.Cached != nil {
				cached++
			}
		case "error":
			errors[c.error.Upstream] = true
			errors[c.error.Client] = true
			if c.error.Stream && c.error.Expect.Text != "" {
				streamErrorOrigins[c.error.Upstream] = true
				streamErrorClients[c.error.Client] = true
			}
			errorCases++
		}
	}
	if deferred > 0 {
		t.Logf("coverage excludes %d Go-deferred fixture(s)", deferred)
	}
	for _, desc := range protocolConversationDescriptors() {
		id := desc.ID
		if !requests[id] {
			t.Fatalf("%s has no request-conversion fixture", id)
		}
		if !responses[id] {
			t.Fatalf("%s has no response-conversion fixture", id)
		}
		if !errors[id] {
			t.Fatalf("%s has no error fixture", id)
		}
		if !streamErrorOrigins[id] || !streamErrorClients[id] {
			t.Fatalf("%s must appear as both upstream and client in text-then-error stream fixtures; upstream=%t client=%t", id, streamErrorOrigins[id], streamErrorClients[id])
		}
	}
	if streamRequests < 5 {
		t.Fatalf("streaming request fixtures=%d want at least 5", streamRequests)
	}
	if streamResponses < 10 {
		t.Fatalf("streaming response fixtures=%d want at least 10", streamResponses)
	}
	if toolRequests < 2 || toolResponses < 2 {
		t.Fatalf("tool fixtures request=%d response=%d want at least 2 each", toolRequests, toolResponses)
	}
	if cached < 4 {
		t.Fatalf("cached-usage response fixtures=%d want at least 4", cached)
	}
	if errorCases < 10 {
		t.Fatalf("error fixtures=%d want at least 10", errorCases)
	}
}

// TestProtocolConformanceJSONPreservesOuterType proves a JSON string carrying an
// object is not silently folded into an actual object: the native wire type
// stays distinct, while whitespace inside the embedded JSON is ignored.
func TestProtocolConformanceJSONPreservesOuterType(t *testing.T) {
	spaced := []byte(`{"arguments":"{\"path\": \"alpha.txt\"}"}`)
	compact := []byte(`{"arguments":"{\"path\":\"alpha.txt\"}"}`)
	object := []byte(`{"arguments":{"path":"alpha.txt"}}`)
	if ok, err := conformanceJSONEqual(spaced, compact); err != nil || !ok {
		t.Fatalf("equivalent embedded JSON strings: ok=%v err=%v", ok, err)
	}
	if ok, err := conformanceJSONEqual(spaced, object); err != nil || ok {
		t.Fatalf("JSON string and object were folded together: ok=%v err=%v", ok, err)
	}
}

// TestProtocolConformanceStrictSSE proves the D2 framing check rejects an unterminated
// frame and a named event whose data type differs, without changing the shared
// protocolMatrix SSE parser.
func TestProtocolConformanceStrictSSE(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   protocol.ID
		raw  string
		ok   bool
	}{
		{"chat_data_only", protocol.OpenAIChat, "data: {\"x\":1}\n\n", true},
		{"chat_unterminated", protocol.OpenAIChat, "data: {\"x\":1}", false},
		{"messages_named", protocol.AnthropicMessages, "event: message_start\ndata: {\"type\":\"message_start\"}\n\n", true},
		{"messages_mismatch", protocol.AnthropicMessages, "event: message_start\ndata: {\"type\":\"message_delta\"}\n\n", false},
		{"messages_missing_event", protocol.AnthropicMessages, "data: {\"type\":\"message_start\"}\n\n", false},
		{"responses_named", protocol.OpenAIResponses, "event: response.created\ndata: {\"type\":\"response.created\"}\n\n", true},
		{"responses_mismatch", protocol.OpenAIResponses, "event: response.created\ndata: {\"type\":\"response.completed\"}\n\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateConformanceSSE([]byte(tc.raw), tc.id)
			if tc.ok && err != nil {
				t.Fatalf("strict SSE rejected valid input: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("strict SSE accepted invalid input")
			}
		})
	}
}

// TestProtocolConformanceCredentialCarriers proves the absent-header contract is real:
// an unexpected carrier is visible to the check and a declared expected carrier
// cannot also be declared absent.
func TestProtocolConformanceCredentialCarriers(t *testing.T) {
	if !conformanceUnexpectedHeader(http.Header{"Authorization": {"Bearer synthetic"}}, "Authorization") {
		t.Fatal("present carrier was not detected")
	}
	if conformanceUnexpectedHeader(http.Header{"X-Other": {"value"}}, "Authorization") {
		t.Fatal("absent carrier was reported present")
	}
	if err := conformanceAbsentHeadersError(map[string]string{"Authorization": "Bearer synthetic"}, []string{"authorization"}); err == nil {
		t.Fatal("overlap between expected and absent headers was accepted")
	}
}

// TestProtocolConformanceUsesFixtureUpstreamModel proves the route is configured from
// the fixture model before boot rather than hardcoded to wire-large.
func TestProtocolConformanceUsesFixtureUpstreamModel(t *testing.T) {
	const model = "fixture-wire-model"
	f := newProtocolCoreWithModel(t, protocol.OpenAIChat, protocol.OpenAIChat, model)
	setJSONReply(t, f, wireJSON(map[string]any{
		"id": "fixture-model", "object": "chat.completion", "created": 1, "model": model,
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
		"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1},
	}))
	status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, false))
	if status != http.StatusOK {
		t.Fatalf("client status=%d body=%s", status, raw)
	}
	sends := f.Upstream.Sends()
	if len(sends) != 1 {
		t.Fatalf("sends=%d", len(sends))
	}
	var sent map[string]json.RawMessage
	if json.Unmarshal(sends[0].Body, &sent) != nil || string(sent["model"]) != `"`+model+`"` {
		t.Fatalf("upstream model was not the fixture model: %s", sends[0].Body)
	}
	if view := protocolResponseView(t, protocol.OpenAIChat, raw); view.Model != model {
		t.Fatalf("client model=%q want %q", view.Model, model)
	}
}
