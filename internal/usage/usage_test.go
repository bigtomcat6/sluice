package usage

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// wireFixture reads a frozen T01 fixture without modifying it.
func wireFixture(t *testing.T, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "tests", "fixtures", "wire", rel))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// usageObjectFromResponse extracts the nested usage object exactly as T06 does
// for a non-stream response. It does not interpret fields.
func usageObjectFromResponse(t *testing.T, body []byte) json.RawMessage {
	t.Helper()
	var top struct {
		Usage json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	if top.Usage == nil {
		t.Fatal("fixture has no usage object")
	}
	return top.Usage
}

// usageObjectFromSSE extracts the nested usage object from the usage-bearing
// SSE data event, matching T06's RelayResult.RawUsage boundary.
func usageObjectFromSSE(t *testing.T, body []byte) json.RawMessage {
	t.Helper()
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if !strings.HasPrefix(payload, "{") {
			continue
		}
		var top struct {
			Usage json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(payload), &top); err != nil {
			t.Fatal(err)
		}
		if top.Usage != nil {
			return top.Usage
		}
	}
	t.Fatal("no usage event in SSE fixture")
	return nil
}

func ptrEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func codeOf(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	var uerr *Error
	if !errors.As(err, &uerr) {
		t.Fatalf("error %v is not a *usage.Error", err)
	}
	return uerr.Code
}

func TestNormalizeFrozenFixtureMatrix(t *testing.T) {
	cases := []struct {
		name    string
		rel     string
		stream  bool
		p, c, o int64
	}{
		{"go nonstream", filepath.Join("go", "nonstream-response.json"), false, 18, 0, 1},
		{"go stream", filepath.Join("go", "stream-response.sse"), true, 18, 0, 1},
		{"openrouter nonstream", filepath.Join("openrouter", "nonstream-response.json"), false, 20, 0, 1},
		{"openrouter stream", filepath.Join("openrouter", "stream-response.sse"), true, 20, 0, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := wireFixture(t, tc.rel)
			var raw json.RawMessage
			if tc.stream {
				raw = usageObjectFromSSE(t, body)
			} else {
				raw = usageObjectFromResponse(t, body)
			}
			u, state, err := NormalizeChat(raw)
			if err != nil {
				t.Fatalf("normalize: %v", err)
			}
			if state != UsageComplete {
				t.Fatalf("state = %q, want complete", state)
			}
			if !ptrEqual(u.PromptTokens, &tc.p) || !ptrEqual(u.CachedTokens, &tc.c) || !ptrEqual(u.OutputTokens, &tc.o) {
				t.Fatalf("usage = %+v, want P=%d C=%d O=%d", u, tc.p, tc.c, tc.o)
			}
		})
	}
}

// Normalize consumes the raw usage object, not a whole response. Passing the
// whole frozen response must not accidentally find counts.
func TestNormalizeConsumesUsageObjectNotWholeResponse(t *testing.T) {
	body := wireFixture(t, filepath.Join("go", "nonstream-response.json"))
	u, state, err := NormalizeChat(body)
	if err != nil {
		t.Fatalf("normalize whole response: %v", err)
	}
	if state != UsageMissing || u.PromptTokens != nil || u.CachedTokens != nil || u.OutputTokens != nil {
		t.Fatalf("whole response was interpreted as usage: state=%q usage=%+v", state, u)
	}
}

func TestNormalizeMissingStates(t *testing.T) {
	inputs := []struct {
		name string
		raw  string
	}{
		{"absent", ""},
		{"empty bytes", ""},
		{"whitespace", "   "},
		{"null", "null"},
		{"empty object", "{}"},
		{"total only", `{"total_tokens":19}`},
		{"nested usage only", `{"usage":{"prompt_tokens":18}}`},
		{"all null", `{"prompt_tokens":null,"completion_tokens":null,"prompt_tokens_details":null}`},
		{"cached null only", `{"prompt_tokens_details":{"cached_tokens":null}}`},
		{"unrecognized counters", `{"cache_creation_input_tokens":5,"audio_tokens":2}`},
	}
	for _, tc := range inputs {
		t.Run(tc.name, func(t *testing.T) {
			u, state, err := NormalizeChat(json.RawMessage(tc.raw))
			if err != nil {
				t.Fatalf("normalize: %v", err)
			}
			if state != UsageMissing {
				t.Fatalf("state = %q, want missing", state)
			}
			if u.PromptTokens != nil || u.CachedTokens != nil || u.OutputTokens != nil {
				t.Fatalf("missing counters must stay nil, got %+v", u)
			}
		})
	}
}

func TestNormalizePartialStates(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		p, c, o *int64
	}{
		{"prompt only", `{"prompt_tokens":5}`, i64(5), nil, nil},
		{"output zero only", `{"completion_tokens":0}`, nil, nil, i64(0)},
		{"prompt and output", `{"prompt_tokens":5,"completion_tokens":1}`, i64(5), nil, i64(1)},
		{"cached and output", `{"prompt_tokens_details":{"cached_tokens":2},"completion_tokens":1}`, nil, i64(2), i64(1)},
		{"prompt with null output", `{"prompt_tokens":9,"completion_tokens":null}`, i64(9), nil, nil},
		{"output with null prompt", `{"prompt_tokens":null,"completion_tokens":4}`, nil, nil, i64(4)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, state, err := NormalizeChat(json.RawMessage(tc.raw))
			if err != nil {
				t.Fatalf("normalize: %v", err)
			}
			if state != UsagePartial {
				t.Fatalf("state = %q, want partial", state)
			}
			if !ptrEqual(u.PromptTokens, tc.p) || !ptrEqual(u.CachedTokens, tc.c) || !ptrEqual(u.OutputTokens, tc.o) {
				t.Fatalf("usage = %+v, want P=%v C=%v O=%v", u, tc.p, tc.c, tc.o)
			}
		})
	}
}

func TestNormalizeCompleteLiteralZerosAreKnown(t *testing.T) {
	raw := json.RawMessage(`{"prompt_tokens":0,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens":0}`)
	u, state, err := NormalizeChat(raw)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if state != UsageComplete {
		t.Fatalf("state = %q, want complete", state)
	}
	if u.PromptTokens == nil || u.CachedTokens == nil || u.OutputTokens == nil {
		t.Fatal("literal zero must be a known non-nil zero")
	}
	if *u.PromptTokens != 0 || *u.CachedTokens != 0 || *u.OutputTokens != 0 {
		t.Fatalf("usage = %+v, want known zeros", u)
	}
}

func TestNormalizeInvalidStates(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		code string
	}{
		{"truncated object", `{"prompt_tokens":`, CodeMalformedUsage},
		{"not json", `not json`, CodeMalformedUsage},
		{"array", `[1,2]`, CodeMalformedUsage},
		{"string", `"hello"`, CodeMalformedUsage},
		{"number", `123`, CodeMalformedUsage},
		{"prompt wrong type", `{"prompt_tokens":"18"}`, CodeInvalidUsage},
		{"completion wrong type", `{"completion_tokens":true}`, CodeInvalidUsage},
		{"prompt fraction", `{"prompt_tokens":18.5}`, CodeInvalidUsage},
		{"completion fraction", `{"completion_tokens":1.0}`, CodeInvalidUsage},
		{"prompt exponent", `{"prompt_tokens":1e3}`, CodeInvalidUsage},
		{"prompt overflow", `{"prompt_tokens":99999999999999999999}`, CodeInvalidUsage},
		{"output overflow", `{"completion_tokens":18446744073709551616}`, CodeInvalidUsage},
		{"negative prompt", `{"prompt_tokens":-1}`, CodeInvalidUsage},
		{"negative output", `{"completion_tokens":-5}`, CodeInvalidUsage},
		{"negative cached", `{"prompt_tokens_details":{"cached_tokens":-1}}`, CodeInvalidUsage},
		{"cached greater than prompt", `{"prompt_tokens":5,"prompt_tokens_details":{"cached_tokens":6}}`, CodeInvalidUsage},
		{"details wrong type", `{"prompt_tokens_details":5}`, CodeInvalidUsage},
		{"details array", `{"prompt_tokens_details":[]}`, CodeInvalidUsage},
		{"cached wrong type", `{"prompt_tokens_details":{"cached_tokens":"3"}}`, CodeInvalidUsage},
		{"cached fraction", `{"prompt_tokens_details":{"cached_tokens":0.5}}`, CodeInvalidUsage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, state, err := NormalizeChat(json.RawMessage(tc.raw))
			if state != UsageInvalid {
				t.Fatalf("state = %q, want invalid", state)
			}
			if got := codeOf(t, err); got != tc.code {
				t.Fatalf("code = %q, want %q", got, tc.code)
			}
			if u.PromptTokens != nil || u.CachedTokens != nil || u.OutputTokens != nil {
				t.Fatalf("invalid usage must not retain counts: %+v", u)
			}
		})
	}
}

// Reasoning is already part of completion_tokens (O) and any reasoning/total
// counters must be ignored, never added a second time.
func TestNormalizeIgnoresExtraFieldsAndReasoning(t *testing.T) {
	raw := json.RawMessage(`{
		"prompt_tokens":100,
		"completion_tokens":40,
		"total_tokens":140,
		"prompt_tokens_details":{"cached_tokens":10,"audio_tokens":2},
		"completion_tokens_details":{"reasoning_tokens":30},
		"reasoning_tokens":30,
		"cache_creation_input_tokens":7,
		"unknown":{"nested":true}
	}`)
	u, state, err := NormalizeChat(raw)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if state != UsageComplete {
		t.Fatalf("state = %q, want complete", state)
	}
	if !ptrEqual(u.PromptTokens, i64(100)) || !ptrEqual(u.CachedTokens, i64(10)) || !ptrEqual(u.OutputTokens, i64(40)) {
		t.Fatalf("usage = %+v, want P=100 C=10 O=40", u)
	}
}

func TestNormalizeErrorMessagesDoNotContainRawJSON(t *testing.T) {
	cases := []string{
		`{"prompt_tokens":"SENTINEL_RAW_JSON_VALUE"}`,
		`{"prompt_tokens":99999999999999999999}`,
		`{"prompt_tokens":SENTINEL_BAD_JSON}`,
	}
	for _, raw := range cases {
		_, _, err := NormalizeChat(json.RawMessage(raw))
		if err == nil {
			t.Fatalf("expected error for %q", raw)
		}
		msg := err.Error()
		if strings.Contains(msg, "SENTINEL") || strings.Contains(msg, raw) {
			t.Fatalf("error leaks raw JSON: %q", msg)
		}
	}
}

func i64(v int64) *int64 { return &v }
