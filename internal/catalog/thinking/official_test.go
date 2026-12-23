package thinking

import (
	"slices"
	"testing"
)

// officialCells is the Task VI table written cell by cell, independent of the
// implementation's row spelling. A missing or different value must fail here
// before any routing or wire test can mask it.
var officialCells = map[string]struct {
	none      bool
	def       string
	chatTools string
	max       string
}{
	"gpt-6.3-astra": {false, OfficialDefaultMedium, OfficialChatToolsUnsupported, OfficialMaxSupported},
	"gpt-6.2-astra": {false, OfficialDefaultNonNone, OfficialChatToolsUnsupported, OfficialMaxFollow},
	"gpt-6.2-sol":   {false, OfficialDefaultNonNone, OfficialChatToolsUnsupported, OfficialMaxFollow},
	"gpt-6.1-sol":   {false, OfficialDefaultNonNone, OfficialChatToolsUnsupported, OfficialMaxSupported},
	"gpt-6-astra":   {false, OfficialDefaultNonNone, OfficialChatToolsUnsupported, OfficialMaxSupported},
	"gpt-6.1-terra": {true, OfficialDefaultMedium, OfficialChatToolsUnsupported, OfficialMaxSupported},
	"gpt-6-sol":     {true, OfficialDefaultMedium, OfficialChatToolsNoneOnly, OfficialMaxSupported},
	"gpt-6-luna":    {true, OfficialDefaultMedium, OfficialChatToolsNoneOnly, OfficialMaxSupported},
	"gpt-5.6-sol":   {true, OfficialDefaultMedium, OfficialChatToolsNoneOnly, OfficialMaxSupported},
	"gpt-5.6-terra": {true, OfficialDefaultMedium, OfficialChatToolsNoneOnly, OfficialMaxSupported},
	"gpt-5.6-luna":  {true, OfficialDefaultMedium, OfficialChatToolsNoneOnly, OfficialMaxSupported},
	"gpt-5.5":       {true, OfficialDefaultMedium, OfficialChatToolsNoneOnly, OfficialMaxUnsupported},
	"gpt-5.4":       {true, OfficialDefaultNone, OfficialChatToolsNoneOnly, OfficialMaxUnsupported},
}

// TestOfficialModelTable pins every table cell. A model absent from the table
// has no guessed default or capability.
func TestOfficialModelTable(t *testing.T) {
	for model, want := range officialCells {
		t.Run(model, func(t *testing.T) {
			rule, ok := OfficialModelRule(model)
			if !ok {
				t.Fatalf("%s has no official rule", model)
			}
			if rule.None != want.none {
				t.Fatalf("%s none = %v, want %v", model, rule.None, want.none)
			}
			if rule.DefaultEffort != want.def {
				t.Fatalf("%s default = %q, want %q", model, rule.DefaultEffort, want.def)
			}
			if rule.ChatTools != want.chatTools {
				t.Fatalf("%s chat tools = %q, want %q", model, rule.ChatTools, want.chatTools)
			}
			if rule.Max != want.max {
				t.Fatalf("%s max = %q, want %q", model, rule.Max, want.max)
			}
		})
	}
	for _, model := range []string{"gpt-5.2", "gpt-6.2-astra-preview", "GPT-5.4", ""} {
		if _, ok := OfficialModelRule(model); ok {
			t.Fatalf("unlisted model %q got an official rule", model)
		}
	}
}

// TestOfficialAddressIsExact pins that both conversational official protocols
// match the canonical base, while lookalike bases, other protocols and a
// non-canonical spelling do not.
func TestOfficialAddressIsExact(t *testing.T) {
	for _, protocol := range []string{ProtocolOpenAIChat, ProtocolOpenAIResponses} {
		if !OfficialAddress(protocol, "https://api.openai.com/v1") {
			t.Fatalf("%s official address did not match", protocol)
		}
	}
	for _, tc := range []struct {
		name     string
		protocol string
		base     string
	}{
		{"trailing slash", ProtocolOpenAIChat, "https://api.openai.com/v1/"},
		{"lookalike", ProtocolOpenAIResponses, "https://api.openai.com/v1.evil"},
		{"proxy path", ProtocolOpenAIChat, "https://api.openai.com/proxy/v1"},
		{"default port", ProtocolOpenAIResponses, "https://api.openai.com:443/v1"},
		{"other host", ProtocolOpenAIChat, "https://api.openai.com.evil/v1"},
		{"messages", ProtocolAnthropicMessages, "https://api.openai.com/v1"},
		{"gemini", ProtocolGemini, "https://api.openai.com/v1"},
		{"empty", ProtocolOpenAIChat, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if OfficialAddress(tc.protocol, tc.base) {
				t.Fatalf("%+v matched the official address", tc)
			}
		})
	}
}

// TestOfficialModelLevels makes the forced-medium allowance visible to the
// existing public-model level vocabulary without widening every model.
func TestOfficialModelLevels(t *testing.T) {
	want := []string{Follow, "off", "on", "low", "medium", "high", "max"}
	for model := range officialCells {
		levels, known := Levels(model)
		if !known {
			t.Fatalf("%s is not a known public model level row", model)
		}
		if !slices.Equal(levels, want) {
			t.Fatalf("%s levels = %v, want %v", model, levels, want)
		}
	}
	levels, _ := Levels("unlisted")
	if slices.Contains(levels, "medium") {
		t.Fatalf("unlisted model gained medium: %v", levels)
	}
}
