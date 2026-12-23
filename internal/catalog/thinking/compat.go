package thinking

import (
	"encoding/json"
	"slices"
	"strings"
)

// ProtocolOpenAIChat is the wire protocol named by the Chat compatibility table.
const ProtocolOpenAIChat = "openai-chat"

// The native protocol names and canonical bases below key the exact native
// target rows. They deliberately match the wire protocol IDs, not provider or
// public model names.
const (
	ProtocolOpenAIResponses   = "openai-responses"
	ProtocolAnthropicMessages = "anthropic-messages"
	ProtocolGemini            = "gemini"
	ProtocolOllama            = "ollama"

	OpenAIResponsesBaseURL   = "https://api.openai.com/v1"
	AnthropicMessagesBaseURL = "https://api.anthropic.com"
	GeminiBaseURL            = "https://generativelanguage.googleapis.com/v1beta"
	OllamaBaseURL            = "http://127.0.0.1:11434"
)

// MistralChatBaseURL is the exact canonical Chat endpoint whose address rules
// (store removal and history thinking conversion) are maintained by the
// upstream package. It is also the base of the model-specific rows below.
const MistralChatBaseURL = "https://api.mistral.ai/v1"

// The official OpenAI table distinguishes Chat capabilities that the generic
// Rule and NativeRule rows do not carry: whether "none" is accepted, the
// model's own default when no intent is sent, whether Chat may carry tools, and
// whether "max" is verified.
const (
	OfficialDefaultNonNone = "non-none"
	OfficialDefaultNone    = "none"
	OfficialDefaultMedium  = "medium"

	OfficialChatToolsUnsupported = "unsupported"
	OfficialChatToolsNoneOnly    = "none-only"

	OfficialMaxUnsupported = "unsupported"
	OfficialMaxSupported   = "supported"
	OfficialMaxFollow      = "follow"
)

// OfficialRule is one exact official model's thinking contract. DefaultEffort
// names the upstream default when the request carries no intent; it never
// causes a control to be injected on a follow request.
type OfficialRule struct {
	None          bool
	DefaultEffort string
	ChatTools     string
	Max           string
}

var officialRules = map[string]OfficialRule{
	// Checked 2026-12-23: the model page lists low, medium, high, xhigh and max
	// without none, and the reasoning guide gives medium as the default. Chat
	// Completions takes tools only with effort none, so tools need Responses.
	// https://developers.openai.com/api/docs/models/gpt-6.3-astra
	// https://developers.openai.com/api/docs/guides/migrate-to-responses
	"gpt-6.3-astra": {DefaultEffort: OfficialDefaultMedium, ChatTools: OfficialChatToolsUnsupported, Max: OfficialMaxSupported},
	"gpt-6.2-astra": {DefaultEffort: OfficialDefaultNonNone, ChatTools: OfficialChatToolsUnsupported, Max: OfficialMaxFollow},
	"gpt-6.2-sol":   {DefaultEffort: OfficialDefaultNonNone, ChatTools: OfficialChatToolsUnsupported, Max: OfficialMaxFollow},
	"gpt-6.1-sol":   {DefaultEffort: OfficialDefaultNonNone, ChatTools: OfficialChatToolsUnsupported, Max: OfficialMaxSupported},
	"gpt-6-astra":   {DefaultEffort: OfficialDefaultNonNone, ChatTools: OfficialChatToolsUnsupported, Max: OfficialMaxSupported},
	"gpt-6.1-terra": {None: true, DefaultEffort: OfficialDefaultMedium, ChatTools: OfficialChatToolsUnsupported, Max: OfficialMaxSupported},
	"gpt-6-sol":     {None: true, DefaultEffort: OfficialDefaultMedium, ChatTools: OfficialChatToolsNoneOnly, Max: OfficialMaxSupported},
	"gpt-6-luna":    {None: true, DefaultEffort: OfficialDefaultMedium, ChatTools: OfficialChatToolsNoneOnly, Max: OfficialMaxSupported},
	"gpt-5.6-sol":   {None: true, DefaultEffort: OfficialDefaultMedium, ChatTools: OfficialChatToolsNoneOnly, Max: OfficialMaxSupported},
	"gpt-5.6-terra": {None: true, DefaultEffort: OfficialDefaultMedium, ChatTools: OfficialChatToolsNoneOnly, Max: OfficialMaxSupported},
	"gpt-5.6-luna":  {None: true, DefaultEffort: OfficialDefaultMedium, ChatTools: OfficialChatToolsNoneOnly, Max: OfficialMaxSupported},
	"gpt-5.5":       {None: true, DefaultEffort: OfficialDefaultMedium, ChatTools: OfficialChatToolsNoneOnly, Max: OfficialMaxUnsupported},
	"gpt-5.4":       {None: true, DefaultEffort: OfficialDefaultNone, ChatTools: OfficialChatToolsNoneOnly, Max: OfficialMaxUnsupported},
}

// OfficialAddress reports whether the exact protocol and canonical base URL are
// the official OpenAI conversational endpoints. An unlisted model still
// belongs to the official address.
func OfficialAddress(protocol, baseURL string) bool {
	return (protocol == ProtocolOpenAIChat || protocol == ProtocolOpenAIResponses) &&
		baseURL == OpenAIResponsesBaseURL
}

// OfficialModelRule returns the exact official model row. A missing row means
// the model's default and capabilities are unknown, not that nothing may be
// sent.
func OfficialModelRule(model string) (OfficialRule, bool) {
	rule, ok := officialRules[model]
	return rule, ok
}

// OfficialModelSpelled reports whether model names a table model, reading "-"
// and "." as one character.
func OfficialModelSpelled(model string) bool {
	plain := strings.ReplaceAll(model, ".", "-")
	for name := range officialRules {
		if strings.ReplaceAll(name, ".", "-") == plain {
			return true
		}
	}
	return false
}

// Target identifies one exact outbound Chat target. Provider IDs, template IDs
// and public model aliases deliberately take no part in the key: two providers
// at the same URL with the same configured upstream model share the same wire
// facts.
type Target struct {
	Protocol string
	BaseURL  string
	Model    string
}

// Rule is one exact target's thinking contract. ControlField names the wire
// field the target uses, and DefaultOn marks a target that thinks when the
// client expresses no intent. Parameters returns only levels whose shape is
// backed by evidence; a level absent from the rows is never downgraded.
type Rule struct {
	ControlField string
	DefaultOn    bool
	Efforts      []string
	rows         map[string]string
}

// Parameters returns a caller-owned map for an expressible forced level.
func (r Rule) Parameters(level string) (map[string]json.RawMessage, bool) {
	row, ok := r.rows[level]
	if !ok {
		return nil, false
	}
	var out map[string]json.RawMessage
	if json.Unmarshal([]byte(row), &out) != nil {
		return nil, false
	}
	return out, true
}

// SupportsEffort reports whether a client's explicit effort value is a known
// level for this target. "none" is an off intent, not an effort.
func (r Rule) SupportsEffort(effort string) bool {
	return slices.Contains(r.Efforts, effort)
}

// NativeRule is one exact native target's verified thinking contract. Off, On
// and Budget describe which intent shapes have a known spelling. MaxBudget is
// the largest verified positive budget; zero means no verified upper bound.
// A level absent from Efforts is never downgraded.
type NativeRule struct {
	Off       bool
	On        bool
	Budget    bool
	MaxBudget int64
	Efforts   []string
}

// SupportsEffort reports whether an explicit effort has a verified spelling.
func (r NativeRule) SupportsEffort(effort string) bool {
	return slices.Contains(r.Efforts, effort)
}

type endpoint struct {
	Protocol string
	BaseURL  string
}

var addressRules = map[endpoint]bool{
	{ProtocolOpenAIChat, MistralChatBaseURL}: true,
}

var targetRules = map[Target]Rule{
	{ProtocolOpenAIChat, MistralChatBaseURL, "deepseek-v4-1-flash-1017"}: {
		ControlField: "reasoning_effort",
		DefaultOn:    true,
		Efforts:      []string{"high", "max"},
		rows: map[string]string{
			"off":  `{"reasoning_effort":"none"}`,
			"on":   `{"reasoning_effort":"high"}`,
			"high": `{"reasoning_effort":"high"}`,
			"max":  `{"reasoning_effort":"max"}`,
		},
	},
}

// nativeTargetRules are the exact native rows. Only these wire identities get
// a verified spelling; protocol-wide guesses are deliberately absent. The
// public model alias and provider ID take no part in the key.
var nativeTargetRules = map[Target]NativeRule{
	{ProtocolOpenAIResponses, OpenAIResponsesBaseURL, "gpt-5.2"}: {
		Off:     true,
		Efforts: []string{"low", "medium", "high", "xhigh"},
	},
	{ProtocolAnthropicMessages, AnthropicMessagesBaseURL, "claude-opus-4-6"}: {
		Off:     true,
		On:      true,
		Budget:  true,
		Efforts: []string{"low", "medium", "high", "max"},
	},
	{ProtocolGemini, GeminiBaseURL, "gemini-2.5-flash"}: {
		Off:       true,
		On:        true,
		Budget:    true,
		MaxBudget: 24576,
	},
	{ProtocolOllama, OllamaBaseURL, "gpt-oss:20b"}: {
		Efforts: []string{"low", "medium", "high"},
	},
	// Both loopback spellings are the same local Ollama address; the canonical
	// configured base keeps whichever the user wrote.
	{ProtocolOllama, "http://localhost:11434", "gpt-oss:20b"}: {
		Efforts: []string{"low", "medium", "high"},
	},
}

// AddressRule reports whether the exact protocol and canonical base URL have
// address-specific behavior. An explicit thinking_style never disables it.
func AddressRule(protocol, baseURL string) bool {
	return addressRules[endpoint{protocol, baseURL}]
}

// TargetRule returns the exact model-specific rule, if one exists. The returned
// Efforts slice is owned by the caller; Parameters results are fresh maps.
func TargetRule(target Target) (Rule, bool) {
	rule, ok := targetRules[target]
	if !ok {
		return Rule{}, false
	}
	rule.Efforts = slices.Clone(rule.Efforts)
	return rule, true
}

// NativeTargetRule returns the exact native model-specific rule, if one
// exists. The returned Efforts slice is owned by the caller.
func NativeTargetRule(target Target) (NativeRule, bool) {
	rule, ok := nativeTargetRules[target]
	if !ok {
		return NativeRule{}, false
	}
	rule.Efforts = slices.Clone(rule.Efforts)
	return rule, true
}
