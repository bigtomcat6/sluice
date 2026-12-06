package integration

// Test-only validation of the per-language conformance skip manifests and the
// header inventory that lets an exactly listed future-schema fixture defer
// strict validation. See docs/protocol-conformance.md.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func syntheticConformanceCases(ids ...string) []conformanceCase {
	cases := make([]conformanceCase, len(ids))
	for i, id := range ids {
		cases[i] = conformanceCase{kind: "request", id: id}
	}
	return cases
}

func conformanceSource(kind, path, raw string) conformanceFixtureSource {
	return conformanceFixtureSource{path: path, kind: kind, raw: []byte(raw)}
}

func TestConformanceSkipPlanEmptyManifestsMarkNothing(t *testing.T) {
	all := syntheticConformanceCases("request-one", "response-two")
	for _, manifest := range [][]byte{
		[]byte("[]"),
		[]byte("[]\n"),
		[]byte(" \n[\n]\n"),
	} {
		plan, err := conformanceSkipPlan(all, manifest, manifest)
		if err != nil {
			t.Fatalf("empty manifest %q: %v", manifest, err)
		}
		if len(plan) != len(all) {
			t.Fatalf("empty manifest %q: planned cases=%d want %d", manifest, len(plan), len(all))
		}
		for _, c := range plan {
			if c.skipReason != "" {
				t.Fatalf("empty manifest %q: %s unexpectedly skipped: %s", manifest, c.id, c.skipReason)
			}
		}
	}
}

func TestConformanceSkipPlanAppliesOnlyExactGoSkips(t *testing.T) {
	all := syntheticConformanceCases("request-one", "response-two")
	goManifest := []byte(`[{"id":"response-two","reason":"Go response replay is pending"}]`)
	rustManifest := []byte(`[{"id":"request-one","reason":"Rust request codec is pending"}]`)
	plan, err := conformanceSkipPlan(all, goManifest, rustManifest)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != len(all) {
		t.Fatalf("planned cases=%d want %d", len(plan), len(all))
	}
	if plan[0].skipReason != "" {
		t.Fatalf("Rust skip was applied to the Go replay for %s", plan[0].id)
	}
	if plan[1].skipReason != "Go response replay is pending" {
		t.Fatalf("Go skip reason=%q", plan[1].skipReason)
	}
}

func TestConformanceSkipPlanUnknownGoIDFailsSetup(t *testing.T) {
	all := syntheticConformanceCases("request-one")
	_, err := conformanceSkipPlan(all,
		[]byte(`[{"id":"request-missing","reason":"pending"}]`), []byte("[]"))
	if err == nil {
		t.Fatal("unknown Go skip ID was accepted")
	}
	if !strings.Contains(err.Error(), `"request-missing"`) || !strings.Contains(err.Error(), "not a conformance fixture") {
		t.Fatalf("unexpected setup error: %v", err)
	}
}

func TestConformanceSkipPlanUnknownRustIDFailsSetup(t *testing.T) {
	all := syntheticConformanceCases("request-one")
	_, err := conformanceSkipPlan(all,
		[]byte("[]"), []byte(`[{"id":"request-missing","reason":"pending"}]`))
	if err == nil {
		t.Fatal("unknown Rust skip ID was accepted")
	}
	if !strings.Contains(err.Error(), `"request-missing"`) || !strings.Contains(err.Error(), "not a conformance fixture") {
		t.Fatalf("unexpected setup error: %v", err)
	}
}

func TestConformanceSkipManifestRejectsInvalidManifests(t *testing.T) {
	known := map[string]bool{"request-one": true}
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"empty file", "", "is empty"},
		{"null", "null", "not null"},
		{"malformed", "[", "malformed JSON"},
		{"object root", "{}", "JSON array"},
		{"trailing data", "[] []", "trailing data"},
		{"malformed suffix", "[] {", "malformed JSON"},
		{"invalid UTF-8", "[{\"id\":\"request-one\",\"reason\":\"\xff\"}]", "UTF-8"},
		{"unknown field", `[{"id":"request-one","reason":"pending","extra":true}]`, "unknown field"},
		{"case alias id", `[{"ID":"request-one","reason":"pending"}]`, "unknown field"},
		{"case alias reason", `[{"id":"request-one","Reason":"pending"}]`, "unknown field"},
		{"duplicate entry key", `[{"id":"request-one","id":"request-one","reason":"pending"}]`, "duplicate key"},
		{"duplicate reason key", `[{"id":"request-one","reason":"one","reason":"two"}]`, "duplicate key"},
		{"missing id", `[{"reason":"pending"}]`, "id is required"},
		{"empty id", `[{"id":"","reason":"pending"}]`, "id is required"},
		{"wildcard star", `[{"id":"*","reason":"pending"}]`, "not a wildcard"},
		{"wildcard suffix", `[{"id":"request-*","reason":"pending"}]`, "not a wildcard"},
		{"wildcard question", `[{"id":"request-?","reason":"pending"}]`, "not a wildcard"},
		{"path separator", `[{"id":"request/one","reason":"pending"}]`, "not a wildcard"},
		{"unknown id", `[{"id":"request-two","reason":"pending"}]`, "not a conformance fixture"},
		{"duplicate id", `[{"id":"request-one","reason":"first"},{"id":"request-one","reason":"second"}]`, "duplicate id"},
		{"blank reason", `[{"id":"request-one","reason":" \t\n"}]`, "reason is required"},
		{"missing reason", `[{"id":"request-one"}]`, "reason is required"},
		{"null reason", `[{"id":"request-one","reason":null}]`, "reason is required"},
		{"non-string id", `[{"id":1,"reason":"pending"}]`, "id must be a JSON string"},
		{"non-string reason", `[{"id":"request-one","reason":1}]`, "reason must be a JSON string"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseConformanceSkips("Go", []byte(tc.raw), known)
			if err == nil {
				t.Fatalf("manifest %q was accepted", tc.raw)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "cannot unmarshal") || strings.Contains(err.Error(), "unexpected EOF") {
				t.Fatalf("manifest error leaked decoder wording: %v", err)
			}
		})
	}
}

func TestConformanceSkipManifestNamesMalformedSuffixFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unimplemented-go.json")
	if err := os.WriteFile(path, []byte(`[] {`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := readConformanceSkipManifest(path, "Go", map[string]bool{"request-one": true})
	if err == nil {
		t.Fatal("malformed suffix manifest was accepted")
	}
	if !strings.Contains(err.Error(), "malformed JSON") ||
		!strings.Contains(err.Error(), "unimplemented-go.json") ||
		strings.Contains(err.Error(), "trailing data") {
		t.Fatalf("unexpected manifest diagnostic: %v", err)
	}
}

func TestConformanceSkipManifestAbsentFailsSetup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unimplemented-go.json")
	_, err := readConformanceSkipManifest(path, "Go", map[string]bool{"request-one": true})
	if err == nil {
		t.Fatal("missing skip manifest was accepted")
	}
	if !strings.Contains(err.Error(), "unimplemented-go.json") {
		t.Fatalf("error does not name the missing manifest: %v", err)
	}
}

func TestConformanceSkipManifestsLoadAgainstCompleteInventory(t *testing.T) {
	inventory := loadConformanceInventory(t)
	known := make(map[string]bool, len(inventory))
	for _, c := range inventory {
		known[c.id] = true
	}
	if _, err := readConformanceSkipManifest(conformanceGoSkipPath, "Go", known); err != nil {
		t.Fatal(err)
	}
	if _, err := readConformanceSkipManifest(conformanceRustSkipPath, "Rust", known); err != nil {
		t.Fatal(err)
	}
}

// conformanceFatalCapture records a strict validator failure and stops the
// validator goroutine the way testing.T.Fatalf would.
type conformanceFatalCapture struct {
	message string
}

func (c *conformanceFatalCapture) Helper() {}

func (c *conformanceFatalCapture) Fatalf(format string, args ...any) {
	c.message = fmt.Sprintf(format, args...)
	panic(c)
}

// runConformanceValidation runs fn with a capturing fatal sink. A normal return
// yields err and an empty fatal string; a captured validation failure yields the
// fatal message. Any other panic is propagated.
func runConformanceValidation(fn func(tb conformanceTestFatal) error) (err error, fatal string) {
	capture := &conformanceFatalCapture{}
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		if recovered != capture {
			panic(recovered)
		}
		fatal = capture.message
	}()
	err = fn(capture)
	return err, ""
}

func TestConformanceReplayExactGoSkipDefersFormatTwoFixture(t *testing.T) {
	raw := []byte(`{
		"format": 2,
		"kind": "request",
		"id": "request-deferred-future",
		"description": "deferred cross-protocol fixture",
		"inbound": "future-protocol",
		"target": "future-protocol",
		"unknown_future_field": {"nested": true}
	}`)
	inventory, err := inventoryConformanceFixtures([]conformanceFixtureSource{
		conformanceSource("request", "testdata/conformance/request/request-deferred-future.json", string(raw)),
	})
	if err != nil {
		t.Fatal(err)
	}
	goManifest := []byte(`[{"id":"request-deferred-future","reason":"protocol and schema are not implemented yet"}]`)
	var cases []conformanceCase
	err, fatal := runConformanceValidation(func(tb conformanceTestFatal) error {
		var err error
		cases, err = prepareConformanceReplay(tb, inventory, goManifest, []byte("[]"))
		return err
	})
	if err != nil {
		t.Fatalf("manifest setup: %v", err)
	}
	if fatal != "" {
		t.Fatalf("exact Go skip was strict-validated: %s", fatal)
	}
	if len(cases) != 1 {
		t.Fatalf("cases=%d want 1", len(cases))
	}
	if cases[0].skipReason == "" {
		t.Fatal("future fixture was not marked skipped")
	}
	if cases[0].request != nil {
		t.Fatal("skipped future fixture was strict-decoded")
	}
}

func TestConformanceReplayRustOnlySkipDoesNotHideFormatTwo(t *testing.T) {
	raw := []byte(`{
		"format": 2,
		"kind": "request",
		"id": "request-rust-only-future",
		"description": "Rust-only deferred fixture",
		"inbound": "future-protocol",
		"target": "future-protocol",
		"upstream_model": "fixture-model"
	}`)
	inventory, err := inventoryConformanceFixtures([]conformanceFixtureSource{
		conformanceSource("request", "testdata/conformance/request/request-rust-only-future.json", string(raw)),
	})
	if err != nil {
		t.Fatal(err)
	}
	rustManifest := []byte(`[{"id":"request-rust-only-future","reason":"Rust defers it"}]`)
	_, fatal := runConformanceValidation(func(tb conformanceTestFatal) error {
		_, err := prepareConformanceReplay(tb, inventory, []byte("[]"), rustManifest)
		return err
	})
	if fatal == "" {
		t.Fatal("Rust-only skip was applied to the Go replay")
	}
	if !strings.Contains(fatal, "format=2 want 1") {
		t.Fatalf("unexpected validation failure: %s", fatal)
	}
}

func TestConformanceUnlistedFixturesFailStrictValidation(t *testing.T) {
	tests := []struct {
		name    string
		format  int
		inbound string
		extra   string
		want    string
	}{
		{"unknown protocol", 1, "future-protocol", "", "future-protocol"},
		{"unsupported version", 2, "openai-chat", "", "format=2 want 1"},
		{"unknown field", 1, "openai-chat", `,"future_field":true`, "unknown field"},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf(`{
				"format": %d,
				"kind": "request",
				"id": "request-unlisted-%d",
				"description": "unlisted fixture",
				"inbound": %q,
				"target": "openai-chat",
				"upstream_model": "fixture-model",
				"stream": false,
				"client_body": {},
				"expect": {"path": "/v1/chat/completions", "headers": {"Authorization": "Bearer synthetic"}, "body": {}}%s
			}`, tc.format, i, tc.inbound, tc.extra)
			inventory, err := inventoryConformanceFixtures([]conformanceFixtureSource{
				conformanceSource("request", fmt.Sprintf("testdata/conformance/request/request-unlisted-%d.json", i), raw),
			})
			if err != nil {
				t.Fatal(err)
			}
			err, fatal := runConformanceValidation(func(tb conformanceTestFatal) error {
				_, err := prepareConformanceReplay(tb, inventory, []byte("[]"), []byte("[]"))
				return err
			})
			if err != nil {
				t.Fatalf("manifest setup: %v", err)
			}
			if fatal == "" {
				t.Fatal("unlisted fixture passed strict validation")
			}
			if !strings.Contains(fatal, tc.want) {
				t.Fatalf("validation failure %q does not contain %q", fatal, tc.want)
			}
		})
	}
}

func TestConformanceStrictLoaderOwnsTypeDiagnostics(t *testing.T) {
	raw := `{
		"format": 1,
		"kind": "request",
		"id": "request-wrong-type",
		"description": "wrong stream type",
		"inbound": "openai-chat",
		"target": "openai-chat",
		"upstream_model": "fixture-model",
		"stream": "false",
		"client_body": {},
		"expect": {"path": "/v1/chat/completions", "headers": {}, "body": {}}
	}`
	inventory, err := inventoryConformanceFixtures([]conformanceFixtureSource{
		conformanceSource("request", "testdata/conformance/request/request-wrong-type.json", raw),
	})
	if err != nil {
		t.Fatal(err)
	}
	err, fatal := runConformanceValidation(func(tb conformanceTestFatal) error {
		_, err := prepareConformanceReplay(tb, inventory, []byte("[]"), []byte("[]"))
		return err
	})
	if err != nil {
		t.Fatalf("manifest setup: %v", err)
	}
	if !strings.Contains(fatal, "stream: must be a JSON boolean") {
		t.Fatalf("unexpected strict diagnostic: %s", fatal)
	}
	if strings.Contains(fatal, "cannot unmarshal") {
		t.Fatalf("strict diagnostic leaked decoder wording: %s", fatal)
	}
}

func TestFormatOneLoaderReportsFirstTypeErrorInKeyOrder(t *testing.T) {
	const id = "request-multiple-bad-types"
	raw := `{"format":1,"kind":"request","id":"request-multiple-bad-types",
		"description":"multiple wrong types","upstream_model":123,"stream":"false"}`
	for range 32 {
		requireStrictConformanceFailure(t, "request", id, raw, "stream: must be a JSON boolean")
	}
}

func TestFormatOneLoaderOwnsEmbeddedSSEJSONDiagnostics(t *testing.T) {
	for _, tc := range []struct{ data, want string }{
		{`{"type":`, "malformed JSON"},
		{`{"type":1}`, "data.type must be a JSON string"},
		{`{"type":"response.created"} {}`, "trailing data"},
	} {
		const id = "response-bad-sse-json"
		fixture := fmt.Sprintf(`{"format":1,"kind":"response","id":%q,
			"description":"invalid SSE data","upstream_model":"fixture-model","stream":true,
			"upstream":"openai-responses","client":"openai-responses","client_body":{},
			"upstream_body":%q}`, id, "event: response.created\ndata: "+tc.data+"\n\n")
		requireStrictConformanceFailure(t, "response", id, fixture,
			"upstream_body is not strict SSE: event \"response.created\": "+tc.want)
	}
}

func TestConformanceInventoryRejectsInvalidCommonMetadata(t *testing.T) {
	header := func(format int, kind, id, description string) string {
		return fmt.Sprintf(`{"format":%d,"kind":%q,"id":%q,"description":%q}`, format, kind, id, description)
	}
	tests := []struct {
		name    string
		sources []conformanceFixtureSource
		want    string
	}{
		{
			"malformed json",
			[]conformanceFixtureSource{conformanceSource("request", "request-bad.json", `{"format":1,`)},
			"malformed JSON",
		},
		{
			"malformed suffix",
			[]conformanceFixtureSource{conformanceSource("request", "request-suffix.json", `{"format":1,"kind":"request","id":"request-one","description":"ok"} {`)},
			"malformed JSON",
		},
		{
			"deferred missing description",
			[]conformanceFixtureSource{conformanceSource("request", "request-one.json", `{"format":2,"kind":"request","id":"request-one"}`)},
			"missing required header field",
		},
		{
			"blank description",
			[]conformanceFixtureSource{conformanceSource("request", "request-one.json", header(1, "request", "request-one", " \t"))},
			"description is required",
		},
		{
			"duplicate header key",
			[]conformanceFixtureSource{conformanceSource("request", "request-one.json", `{"format":2,"kind":"request","id":"request-one","id":"request-two","description":"ok"}`)},
			"duplicate key",
		},
		{
			"case alias header key",
			[]conformanceFixtureSource{conformanceSource("request", "request-one.json", `{"format":1,"kind":"request","ID":"request-one","description":"ok"}`)},
			"must be written exactly",
		},
		{
			"invalid UTF-8 header",
			[]conformanceFixtureSource{conformanceSource("request", "request-one.json", "{\"format\":1,\"kind\":\"request\",\"id\":\"request-one\",\"description\":\"\xff\"}")},
			"invalid UTF-8",
		},
		{
			"non-positive format",
			[]conformanceFixtureSource{conformanceSource("request", "request-one.json", header(0, "request", "request-one", "ok"))},
			"must be positive",
		},
		{
			"invalid id",
			[]conformanceFixtureSource{conformanceSource("request", "request-one.json", header(1, "request", "Request One", "ok"))},
			"invalid id",
		},
		{
			"wrong directory kind",
			[]conformanceFixtureSource{conformanceSource("request", "request-one.json", header(1, "response", "request-one", "ok"))},
			"in request directory",
		},
		{
			"unknown directory kind",
			[]conformanceFixtureSource{conformanceSource("other", "other-one.json", header(1, "other", "other-one", "ok"))},
			"unknown directory kind",
		},
		{
			"duplicate id",
			[]conformanceFixtureSource{
				conformanceSource("request", "request-one.json", header(1, "request", "request-one", "first")),
				conformanceSource("response", "response-one.json", header(1, "response", "request-one", "second")),
			},
			"duplicate id",
		},
		{
			"empty inventory",
			nil,
			"no conformance fixtures",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := inventoryConformanceFixtures(tc.sources)
			if err == nil {
				t.Fatal("invalid inventory was accepted")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
			if tc.name == "malformed json" {
				// The loader owns this exact diagnostic, including the file.
				// The standard library's EOF wording is not part of it.
				want := "conformance fixture request-bad.json: malformed JSON"
				if err.Error() != want {
					t.Fatalf("malformed JSON error = %q, want %q", err, want)
				}
			}
		})
	}
}
