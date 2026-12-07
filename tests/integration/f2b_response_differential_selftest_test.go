package integration

// Focused always-run self-test for the retained streaming comparator. The
// non-stream differential is removed; this only proves the Ollama generated
// clock scope on ordered stream frames.

import (
	"strings"
	"testing"

	"sluice/internal/protocol"
)

func TestF2bOllamaStreamGeneratedClockScope(t *testing.T) {
	baseline := []byte(
		`{"model":"wire-large","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"hi"},"done":false}` + "\n" +
			`{"model":"wire-large","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop"}` + "\n")
	candidate := []byte(
		`{"model":"wire-large","created_at":"2030-02-03T04:05:06.789Z","message":{"role":"assistant","content":"hi"},"done":false}` + "\n" +
			`{"model":"wire-large","created_at":"2030-02-03T04:05:06.789Z","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop"}` + "\n")
	if diffs := f2bCompareClientStreams(t, protocol.Ollama, baseline, candidate, nil); len(diffs) != 0 {
		t.Fatalf("two real generated clocks must compare equal:\n%s", strings.Join(diffs, "\n"))
	}

	for _, tc := range []struct{ name, clock string }{
		{name: "empty", clock: ""},
		{name: "not a timestamp", clock: "not-a-clock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			malformed := []byte(strings.ReplaceAll(string(candidate), "2030-02-03T04:05:06.789Z", tc.clock))
			if diffs := f2bCompareClientStreams(t, protocol.Ollama, baseline, malformed, nil); len(diffs) == 0 {
				t.Fatal("an invalid stream clock was normalized away")
			}
		})
	}
}
