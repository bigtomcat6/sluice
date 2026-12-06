package protocol

import (
	"strings"
	"testing"
)

func TestProtocolIdentityClosedSet(t *testing.T) {
	want := []ID{OpenAIChat, OpenAIResponses, AnthropicMessages, Gemini, Ollama, SystemOne, OpenAIDecisions, GeminiDecisions, OpenRouterDecisions}
	wantFamilies := []Family{
		FamilyConversation, FamilyConversation, FamilyConversation,
		FamilyConversation, FamilyConversation, FamilyDecision,
		FamilyDecision, FamilyDecision, FamilyDecision,
	}
	all := All()
	if len(all) != len(want) {
		t.Fatalf("protocol count = %d", len(all))
	}
	for i, id := range want {
		got, err := Parse(string(id))
		if err != nil || got != id || all[i].ID != id {
			t.Fatalf("canonical protocol %q: %v", id, err)
		}
		if all[i].Family != wantFamilies[i] {
			t.Fatalf("protocol %q family = %q, want %q", id, all[i].Family, wantFamilies[i])
		}
		if _, ok := Lookup(id); !ok {
			t.Fatalf("missing descriptor %q", id)
		}
	}
	for _, name := range []string{"", "chat", "responses", "anthropic", "google", "OpenAI-Chat", " openai-chat", "gemini-code-assist", "codeassist", "systemone", "System-One", "SystemOne", "SYSTEM-ONE", " system-one", "system-one ", "openai-decisions ", "OpenAI-Decisions", "gemini_decisions", "openrouterdecision", "private-input", " private-input"} {
		if _, err := Parse(name); err == nil || (name != "" && strings.Contains(err.Error(), name)) {
			t.Fatalf("unsafe parse rejection for %q: %v", name, err)
		}
	}
	all[2].FixedHeaders["anthropic-version"] = "changed"
	d, _ := Lookup(AnthropicMessages)
	if d.FixedHeaders["anthropic-version"] != "2023-06-01" {
		t.Fatal("descriptor aliases registry")
	}
}
