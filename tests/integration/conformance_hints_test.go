package integration

import "testing"

// The Task A OpenAI hint fixtures have graduated in both languages: Go replays
// them without a skip, and the Rust conformance replay now passes them too. The
// Rust manifest must therefore stop deferring these exact IDs, and they must not
// regress back into it. The shared inventory still validates every manifest
// header, so a stale or misspelled entry stays a setup failure, not a silent
// skip.
func TestTaskAConformanceHintsGraduatedInRust(t *testing.T) {
	ids := []string{
		"request-cross-openai-chat-to-openai-responses-hints",
		"request-cross-openai-responses-to-openai-chat-hints",
		"request-cross-openai-responses-to-anthropic-messages-hints",
		"request-same-openai-chat-hints",
	}
	inventory := loadConformanceInventory(t)
	known := make(map[string]bool, len(inventory))
	for _, c := range inventory {
		known[c.id] = true
	}
	rust, err := readConformanceSkipManifest(conformanceRustSkipPath, "Rust", known)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if !known[id] {
			t.Fatalf("fixture %q is missing from the corpus", id)
		}
		if reason, deferred := rust[id]; deferred {
			t.Fatalf("fixture %q regressed into the Rust skip manifest (%q); Rust must replay it", id, reason)
		}
	}
	cases := loadConformanceReplayCases(t)
	executed := make(map[string]conformanceCase, len(cases))
	for _, c := range cases {
		executed[c.id] = c
	}
	for _, id := range ids {
		c, present := executed[id]
		if !present {
			t.Fatalf("fixture %q is missing from the Go replay cases", id)
		}
		if c.skipReason != "" {
			t.Fatalf("fixture %q is skipped by the Go manifest: %s", id, c.skipReason)
		}
		if c.request == nil {
			t.Fatalf("fixture %q was not strict-decoded as a request case", id)
		}
	}
}
