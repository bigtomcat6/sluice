// Package thinking is the dependency-free thinking catalog shared by document
// validation, control projections, and request assembly.
package thinking

import (
	"encoding/json"
	"slices"
)

const Follow = "follow"

// Parameter styles name the wire shape a gateway accepts for thinking control.
// StyleDeepSeek injects DeepSeek's official thinking-mode switch alongside
// reasoning_effort. StyleChatTemplate is the vLLM/SGLang shape: the switch is
// chat_template_kwargs.thinking and reasoning_effort only sets depth. Live AMD
// Radeon Cloud evidence 2026-11-04 (DeepSeek-V4-Flash): the top-level thinking
// field is rejected with HTTP 400, reasoning_effort alone is accepted but
// produces zero reasoning tokens, and chat_template_kwargs.thinking=true (with
// or without reasoning_effort low..max) produces reasoning; false disables it.
const (
	StyleDefault      = ""
	StyleDeepSeek     = "deepseek"
	StyleChatTemplate = "chat_template_kwargs"
)

// ChatTemplateKwargs is the top-level body field StyleChatTemplate switches.
const ChatTemplateKwargs = "chat_template_kwargs"

var styles = []string{StyleDefault, StyleDeepSeek, StyleChatTemplate}

// ValidStyle owns the accepted provider thinking_style spellings.
func ValidStyle(style string) bool {
	return slices.Contains(styles, style)
}

var defaultLevels = []string{Follow, "off", "low", "high", "max"}
var officialLevels = []string{Follow, "off", "on", "low", "medium", "high", "max"}
var modelLevels = map[string][]string{
	"deepseek-v4.1-flash": defaultLevels,
	"deepseek-v4.1-pro":   defaultLevels,
	"glm-4.6":             {Follow, "off", "on"},
	"gpt-oss-120b":        {Follow, "low", "medium", "high"},
	"gpt-6.3-astra":       officialLevels,
	"gpt-6.2-astra":       officialLevels,
	"gpt-6.2-sol":         officialLevels,
	"gpt-6.1-sol":         officialLevels,
	"gpt-6-astra":         officialLevels,
	"gpt-6.1-terra":       officialLevels,
	"gpt-6-sol":           officialLevels,
	"gpt-6-luna":          officialLevels,
	"gpt-5.6-sol":         officialLevels,
	"gpt-5.6-terra":       officialLevels,
	"gpt-5.6-luna":        officialLevels,
	"gpt-5.5":             officialLevels,
	"gpt-5.4":             officialLevels,
}

// Levels owns its result; callers cannot change subsequent validation or GETs.
func Levels(modelID string) ([]string, bool) {
	levels, known := modelLevels[modelID]
	if !known {
		levels = defaultLevels
	}
	return slices.Clone(levels), known
}

func Valid(modelID, level string) bool {
	levels, _ := Levels(modelID)
	return slices.Contains(levels, level)
}

// ExactChatParameters keeps the exact row's wire contract even when a provider
// requests a different spelling. Projection and dispatch use the same check.
func (r Rule) ExactChatParameters(level, style string, openRouter bool) (map[string]json.RawMessage, bool) {
	exact, ok := r.Parameters(level)
	if !ok || style == "" {
		return exact, ok
	}
	var canonical string
	if json.Unmarshal(exact[r.ControlField], &canonical) != nil {
		return nil, false
	}
	parameters, ok := StyleParameters(style, canonical, openRouter)
	if !ok {
		return nil, false
	}
	for _, field := range []string{"thinking", "reasoning", "reasoning_effort", "enable_thinking", ChatTemplateKwargs} {
		raw, exists := parameters[field]
		if field == r.ControlField {
			if !exists || string(raw) != string(exact[field]) {
				return nil, false
			}
		} else if exists {
			return nil, false
		}
	}
	return parameters, true
}

// Parameters implements C7 §4 for the default DeepSeek wire shape.
// Documentation rechecked 2026-10-21:
// https://api-docs.deepseek.com/zh-cn/guides/thinking_mode/
// https://openrouter.ai/docs/guides/best-practices/reasoning-tokens
// Returned raw values and maps are owned by the caller, never shared constants.
func Parameters(modelID, level string, openRouter bool) (map[string]json.RawMessage, bool) {
	return ParametersForStyle(StyleDeepSeek, modelID, level, openRouter)
}

// ParametersForStyle selects the wire shape for the configured provider style.
// Returned values are owned by the caller.
func ParametersForStyle(style, modelID, level string, openRouter bool) (map[string]json.RawMessage, bool) {
	if !Valid(modelID, level) || !ValidStyle(style) {
		return nil, false
	}
	if level == Follow {
		return nil, true
	}
	if style == StyleChatTemplate {
		return decodeParameters(chatTemplateParameters[level])
	}
	row := normalParameters[level]
	if modelID == "gpt-oss-120b" {
		row = threeLevelParameters[level]
	}
	if openRouter {
		row = openRouterParameters[level]
	}
	return decodeParameters(row)
}

// StyleParameters selects an explicit style's wire shape for a canonical level.
// Unlike ParametersForStyle it does not consult the public model's level
// vocabulary: an exact target row owns which levels exist, and the style only
// chooses how the same intent is spelled.
func StyleParameters(style, level string, openRouter bool) (map[string]json.RawMessage, bool) {
	if !ValidStyle(style) {
		return nil, false
	}
	switch {
	case style == StyleChatTemplate:
		return decodeParameters(chatTemplateParameters[level])
	case openRouter:
		return decodeParameters(openRouterParameters[level])
	default:
		return decodeParameters(normalParameters[level])
	}
}

func decodeParameters(row string) (map[string]json.RawMessage, bool) {
	if row == "" {
		return nil, false
	}
	var out map[string]json.RawMessage
	if json.Unmarshal([]byte(row), &out) != nil {
		return nil, false
	}
	return out, true
}

var chatTemplateParameters = map[string]string{
	"off":    `{"chat_template_kwargs":{"thinking":false}}`,
	"on":     `{"chat_template_kwargs":{"thinking":true}}`,
	"low":    `{"chat_template_kwargs":{"thinking":true},"reasoning_effort":"low"}`,
	"medium": `{"chat_template_kwargs":{"thinking":true},"reasoning_effort":"medium"}`,
	"high":   `{"chat_template_kwargs":{"thinking":true},"reasoning_effort":"high"}`,
	"max":    `{"chat_template_kwargs":{"thinking":true},"reasoning_effort":"max"}`,
}

var normalParameters = map[string]string{
	"off":  `{"thinking":{"type":"disabled"}}`,
	"low":  `{"thinking":{"type":"enabled"},"reasoning_effort":"low"}`,
	"high": `{"thinking":{"type":"enabled"},"reasoning_effort":"high"}`,
	"max":  `{"thinking":{"type":"enabled"},"reasoning_effort":"max"}`,
	"on":   `{"thinking":{"type":"enabled"}}`,
}
var threeLevelParameters = map[string]string{
	"low":    `{"reasoning_effort":"low"}`,
	"medium": `{"reasoning_effort":"medium"}`,
	"high":   `{"reasoning_effort":"high"}`,
}
var openRouterParameters = map[string]string{
	"off":    `{"reasoning":{"effort":"none"}}`,
	"low":    `{"reasoning":{"effort":"low"}}`,
	"medium": `{"reasoning":{"effort":"medium"}}`,
	"high":   `{"reasoning":{"effort":"high"}}`,
	"max":    `{"reasoning":{"effort":"max"}}`,
	"on":     `{"reasoning":{"enabled":true}}`,
}
