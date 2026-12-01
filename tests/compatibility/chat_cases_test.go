package compatibility

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const validFixtureSchema = `{
  "id": "schema-base",
  "category": "supported_preserved",
  "request": {"model": "chat", "messages": [{"role": "user", "content": "synthetic"}]},
  "upstream_status": 200,
  "upstream_headers": {"Content-Type": "application/json"},
  "chunks": ["{}"],
  "expect": {
    "local_status": 200,
    "upstream_calls": 1,
    "terminal_state": "completed",
    "commit_state": "yes",
    "ordered_semantic_events": [],
    "preserved_fields": {},
    "usage_state": "missing",
    "error_code": ""
  }
}`

// TestFixtureSchemaRejectsUnknownFields proves the fixture loader is a strict,
// inert schema: no unknown key, no arbitrary response URL, and no executable
// script or sleep instruction can enter a case.
func TestFixtureSchemaRejectsUnknownFields(t *testing.T) {
	if _, err := decodeChatCase([]byte(validFixtureSchema)); err != nil {
		t.Fatalf("valid baseline schema rejected: %v", err)
	}
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"unknown top-level URL field", strings.Replace(validFixtureSchema, `"chunks":`, `"upstream_url":"https://evil.invalid/","chunks":`, 1)},
		{"unknown top-level script", strings.Replace(validFixtureSchema, `"chunks":`, `"script":"fetch('https://evil.invalid/')","chunks":`, 1)},
		{"unknown top-level sleep", strings.Replace(validFixtureSchema, `"chunks":`, `"sleep_ms":5,"chunks":`, 1)},
		{"unknown expect field", strings.Replace(validFixtureSchema, `"error_code": ""`, `"error_code": "", "sleep_ms": 5`, 1)},
		{"arbitrary response URL", strings.Replace(validFixtureSchema, `"Content-Type": "application/json"`, `"Content-Type": "application/json", "Location": "https://evil.invalid/"`, 1)},
		{"null chunk entry", strings.Replace(validFixtureSchema, `"chunks": ["{}"]`, `"chunks": [null]`, 1)},
		{"non-string chunk entry", strings.Replace(validFixtureSchema, `"chunks": ["{}"]`, `"chunks": [5]`, 1)},
		{"null header value", strings.Replace(validFixtureSchema, `{"Content-Type": "application/json"}`, `{"Content-Type": "application/json", "X-Null": null}`, 1)},
		{"null preserved field value", strings.Replace(validFixtureSchema, `"preserved_fields": {}`, `"preserved_fields": {"downstream.x": null}`, 1)},
		{"null semantic event entry", strings.Replace(validFixtureSchema, `"ordered_semantic_events": []`, `"ordered_semantic_events": [null]`, 1)},
		{"non-string semantic event entry", strings.Replace(validFixtureSchema, `"ordered_semantic_events": []`, `"ordered_semantic_events": [5]`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeChatCase([]byte(tc.raw)); err == nil {
				t.Fatal("non-inert fixture schema accepted")
			}
		})
	}
	cases := LoadChatCases(t)
	if len(cases) < 5 {
		t.Fatalf("loaded %d cases, want the initial role/usage, CRLF, precision, and admission matrix", len(cases))
	}
}

// TestFixtureNumericAndByteOracle fixes the literal bytes the fixture loader and
// harness must retain. It catches float conversion, JSON string re-encoding,
// escape normalization, and Unicode fragment loss before a product run.
func TestFixtureNumericAndByteOracle(t *testing.T) {
	cases := LoadChatCases(t)
	byID := make(map[string]ChatCase, len(cases))
	for _, c := range cases {
		byID[c.ID] = c
	}
	nonstream, ok := byID["nonstream-arguments-precision"]
	if !ok {
		t.Fatal("missing nonstream precision fixture")
	}
	split, ok := byID["stream-arguments-unicode-split"]
	if !ok {
		t.Fatal("missing streaming precision fixture")
	}

	if got, ok := lookupRaw(nonstream.Request, "synthetic_integer"); !ok || got != "9007199254740993" {
		t.Fatalf("request integer literal = %q present=%t, want exact 9007199254740993", got, ok)
	}
	if strings.Contains(string(nonstream.Request), "9.007199254740992e") {
		t.Fatal("request integer was converted through float")
	}

	const wantArguments = `{"path":"合成.txt","escaped_unicode":"\u5408\u6210","exact":9007199254740993,"escaped":"line\nquote\"slash\\"}`
	const wantNonstreamToken = `"{\"path\":\"合成.txt\",\"escaped_unicode\":\"\\u5408\\u6210\",\"exact\":9007199254740993,\"escaped\":\"line\\nquote\\\"slash\\\\\"}"`
	const wantPart0Token = `"{\"path\":\"合成."`
	const wantPart1Token = `"txt\",\"escaped_unicode\":\"\\u5408\\u6210\",\"exact\":9007199254740993,\"escaped\":\"line\\nquote\\\"slash\\\\\"}"`

	if got := nonstream.Expect.PreservedFields["downstream.choices[0].message.tool_calls[0].function.arguments"]; got != wantNonstreamToken {
		t.Fatalf("nonstream argument token changed:\n got %q\nwant %q", got, wantNonstreamToken)
	}
	if got := nonstream.Expect.PreservedFields["downstream_arguments"]; got != wantArguments {
		t.Fatalf("nonstream arguments changed:\n got %q\nwant %q", got, wantArguments)
	}
	if got := split.Expect.PreservedFields["downstream_event_0.choices[0].delta.tool_calls[0].function.arguments"]; got != wantPart0Token {
		t.Fatalf("stream first argument token changed:\n got %q\nwant %q", got, wantPart0Token)
	}
	if got := split.Expect.PreservedFields["downstream_event_1.choices[0].delta.tool_calls[0].function.arguments"]; got != wantPart1Token {
		t.Fatalf("stream second argument token changed:\n got %q\nwant %q", got, wantPart1Token)
	}
	if got := split.Expect.PreservedFields["downstream_arguments"]; got != wantArguments {
		t.Fatalf("stream assembled arguments changed:\n got %q\nwant %q", got, wantArguments)
	}

	var joined string
	for _, token := range []string{wantPart0Token, wantPart1Token} {
		var fragment string
		if err := json.Unmarshal([]byte(token), &fragment); err != nil {
			t.Fatalf("invalid expected argument token: %v", err)
		}
		joined += fragment
	}
	if joined != wantArguments {
		t.Fatalf("fragment fixture does not concatenate to the exact arguments:\n got %q\nwant %q", joined, wantArguments)
	}
}

// TestChatCases runs every fixture through the real Core handler and compares
// only the independently authored expectation. The outcome comes from the
// public HTTP response plus the durable store, never from predicted telemetry.
func TestChatCases(t *testing.T) {
	for _, c := range LoadChatCases(t) {
		c := c
		t.Run(c.ID, func(t *testing.T) {
			got := runChatCase(t, c)

			if got.LocalStatus != c.Expect.LocalStatus {
				t.Fatalf("local_status = %d, want %d", got.LocalStatus, c.Expect.LocalStatus)
			}
			if got.UpstreamCalls != c.Expect.UpstreamCalls {
				t.Fatalf("upstream_calls = %d, want %d", got.UpstreamCalls, c.Expect.UpstreamCalls)
			}
			if got.BodyReadErr != nil || got.CloseErr != nil {
				if !expectedCommittedAbort(c, got) {
					t.Fatalf("unexpected transport error: read=%v close=%v (partial downstream body %q)", got.BodyReadErr, got.CloseErr, got.DownstreamBody)
				}
			}
			assertDurable(t, "terminal_state", c.Expect.TerminalState, got.TerminalState, got.DurableObserved)
			assertDurable(t, "commit_state", c.Expect.CommitState, got.CommitState, got.DurableObserved)
			assertDurable(t, "usage_state", c.Expect.UsageState, got.UsageState, got.DurableObserved)
			if !slices.Equal(got.OrderedSemanticEvents, c.Expect.OrderedSemanticEvents) {
				t.Fatalf("ordered_semantic_events = %#v, want %#v", got.OrderedSemanticEvents, c.Expect.OrderedSemanticEvents)
			}
			if !reflect.DeepEqual(got.Fields, c.Expect.PreservedFields) {
				t.Fatalf("preserved_fields = %#v, want %#v", got.Fields, c.Expect.PreservedFields)
			}
			observedCode := got.ErrorCode
			if !got.DurableObserved {
				observedCode = got.HTTPErrorCode
			}
			if observedCode != c.Expect.ErrorCode {
				t.Fatalf("error_code = %q, want %q", observedCode, c.Expect.ErrorCode)
			}
		})
	}
}

// expectedCommittedAbort accepts the typed HTTP/1.1 truncation only when the
// fixture is a failed_after_commit case, expects a committed failure, and the
// real store independently persisted failed/cancelled with commit_state=yes. A
// rejected_before_commit row can also persist failed/yes, so its local truncated
// error is not accepted; a success case or any abort without that durable proof
// still fails.
func expectedCommittedAbort(c ChatCase, got Outcome) bool {
	if c.Category != categoryFailedAfterCommit {
		return false
	}
	if !expectedHTTP1Abort(got.BodyReadErr, got.CloseErr) {
		return false
	}
	if c.Expect.TerminalState == nil || c.Expect.CommitState == nil || *c.Expect.CommitState != "yes" {
		return false
	}
	if *c.Expect.TerminalState != "failed" && *c.Expect.TerminalState != "cancelled" {
		return false
	}
	if !got.DurableObserved || got.CommitState != "yes" {
		return false
	}
	return got.TerminalState == "failed" || got.TerminalState == "cancelled"
}

// assertDurable compares one durable observation with its nullable expectation.
// A missing request row is never compared as an empty persisted value.
func assertDurable(t *testing.T, field string, want *string, got string, observed bool) {
	t.Helper()
	switch {
	case !observed && want != nil:
		t.Fatalf("%s expectation %q but no durable request row exists", field, *want)
	case observed && want == nil:
		t.Fatalf("%s durable row value %q but expectation is null (no request row)", field, got)
	case observed && *want != got:
		t.Fatalf("%s = %q, want %q", field, got, *want)
	}
}
