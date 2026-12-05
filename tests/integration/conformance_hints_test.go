package integration

import "testing"

// Task A's new OpenAI hint fixtures are Go-executable and deferred only in the
// Rust manifest. The shared inventory still validates every header; a stale or
// misspelled Rust ID is a setup failure, not a silent skip.
func TestTaskAConformanceManifest(t *testing.T) {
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
		if rust[id] == "" {
			t.Fatalf("fixture %q is not deferred in the Rust manifest", id)
		}
	}
	cases := loadConformanceReplayCases(t)
	for _, c := range cases {
		for _, id := range ids {
			if c.id == id && c.skipReason != "" {
				t.Fatalf("fixture %q is skipped by the Go manifest", id)
			}
		}
	}
}
