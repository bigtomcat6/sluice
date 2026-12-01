package compatibility

import (
	"slices"
	"testing"
)

// TestSSEOracleDoesNotDispatchIncompleteTail proves that EOF inside an
// unterminated frame is diagnostic only. The production scanner reports
// ErrTruncatedEvent and never dispatches that tail; the independent oracle must
// agree instead of treating an unterminated [DONE] or JSON frame as an event.
func TestSSEOracleDoesNotDispatchIncompleteTail(t *testing.T) {
	const firstFrame = "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n"
	for _, tc := range []struct {
		name     string
		raw      string
		want     []string
		wantTail string
	}{
		{"bare marker", "data: [DONE]", nil, "data: [DONE]"},
		{"marker with LF but no blank line", "data: [DONE]\n", nil, "data: [DONE]\n"},
		{"marker with CRLF but no blank line", "data: [DONE]\r\n", nil, "data: [DONE]\r\n"},
		{"marker with CRLF and lone CR terminator", "data: [DONE]\r\n\r", nil, "data: [DONE]\r\n\r"},
		{"complete frame then unterminated marker", firstFrame + "data: [DONE]", []string{"role:assistant"}, "data: [DONE]"},
		{"complete frame then unterminated JSON", firstFrame + `data: {"choices":[]}`, []string{"role:assistant"}, `data: {"choices":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events, tail := parseSSE([]byte(tc.raw))
			got := classifySSE(events)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("semantic events = %#v, want %#v", got, tc.want)
			}
			if tail != tc.wantTail {
				t.Fatalf("diagnostic tail = %q, want %q", tail, tc.wantTail)
			}
		})
	}
}

// TestSSEOracleDoneMarkerIsExact pins the marker semantics to the production
// Event.IsDone rule: raw data must be exactly "[DONE]" with no surrounding
// whitespace. CRLF is only a line terminator; it must not hide whitespace that
// is part of the data value.
func TestSSEOracleDoneMarkerIsExact(t *testing.T) {
	for _, tc := range []struct {
		name     string
		raw      string
		wantDone bool
	}{
		{"exact LF frame", "data: [DONE]\n\n", true},
		{"exact CRLF frame", "data: [DONE]\r\n\r\n", true},
		{"leading space", "data:  [DONE]\n\n", false},
		{"trailing space", "data: [DONE] \n\n", false},
		{"leading tab", "data: \t[DONE]\n\n", false},
		{"embedded CR", "data: \r[DONE]\r\n\r\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classifySSE(splitSSE([]byte(tc.raw)))
			if done := slices.Contains(got, "done"); done != tc.wantDone {
				t.Fatalf("semantic events = %#v, done=%t want %t", got, done, tc.wantDone)
			}
		})
	}
}
