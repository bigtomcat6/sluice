package thinking

import (
	"encoding/json"
	"reflect"
	"testing"
)

// TestValidStyle pins the accepted provider thinking_style spellings. A typo
// would silently fall back to the DeepSeek switch or fail every request.
func TestValidStyle(t *testing.T) {
	for _, style := range []string{StyleDefault, StyleDeepSeek, StyleChatTemplate} {
		if !ValidStyle(style) {
			t.Errorf("ValidStyle(%q) = false, want true", style)
		}
	}
	for _, style := range []string{"DEEPSEEK", "effort", "reasoning_effort", "openrouter", "strict"} {
		if ValidStyle(style) {
			t.Errorf("ValidStyle(%q) = true, want false", style)
		}
	}
}

// TestParametersForStyleMatrix pins the wire shape per style: the DeepSeek
// default keeps the frozen switch+effort overlay, and the chat-template style
// switches chat_template_kwargs.thinking with reasoning_effort only for depth
// (live AMD evidence 2026-11-04).
func TestParametersForStyleMatrix(t *testing.T) {
	for _, tc := range []struct {
		style, model, level string
		openRouter          bool
		want                string
		ok                  bool
	}{
		{"", "deepseek-v4.1-flash", "low", false, `{"thinking":{"type":"enabled"},"reasoning_effort":"low"}`, true},
		{StyleDeepSeek, "custom", "off", false, `{"thinking":{"type":"disabled"}}`, true},
		{StyleDeepSeek, "custom", "max", true, `{"reasoning":{"effort":"max"}}`, true},
		{StyleChatTemplate, "deepseek-v4.1-flash", "low", false, `{"chat_template_kwargs":{"thinking":true},"reasoning_effort":"low"}`, true},
		{StyleChatTemplate, "deepseek-v4.1-flash", "high", false, `{"chat_template_kwargs":{"thinking":true},"reasoning_effort":"high"}`, true},
		{StyleChatTemplate, "deepseek-v4.1-flash", "high", true, `{"chat_template_kwargs":{"thinking":true},"reasoning_effort":"high"}`, true},
		{StyleChatTemplate, "deepseek-v4.1-flash", "max", false, `{"chat_template_kwargs":{"thinking":true},"reasoning_effort":"max"}`, true},
		{StyleChatTemplate, "deepseek-v4.1-flash", "off", false, `{"chat_template_kwargs":{"thinking":false}}`, true},
		{StyleChatTemplate, "glm-4.6", "on", false, `{"chat_template_kwargs":{"thinking":true}}`, true},
		{StyleChatTemplate, "gpt-oss-120b", "medium", false, `{"chat_template_kwargs":{"thinking":true},"reasoning_effort":"medium"}`, true},
		{StyleChatTemplate, "deepseek-v4.1-flash", Follow, false, ``, true},
		{StyleChatTemplate, "deepseek-v4.1-flash", "HIGH", false, ``, false},
		{"bogus", "deepseek-v4.1-flash", "low", false, ``, false},
	} {
		t.Run(tc.style+"/"+tc.model+"/"+tc.level, func(t *testing.T) {
			got, ok := ParametersForStyle(tc.style, tc.model, tc.level, tc.openRouter)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if !tc.ok {
				return
			}
			if tc.want == "" {
				if got != nil {
					t.Fatalf("parameters = %v, want none", got)
				}
				return
			}
			var want map[string]json.RawMessage
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("parameters = %v, want %s", got, tc.want)
			}
		})
	}
}

// TestStyleParametersUsesTheStyleVocabulary proves the exact-target path can
// request a style spelling without the public model's level list rejecting it.
// The model row, not the public alias, decides which levels exist.
func TestStyleParametersUsesTheStyleVocabulary(t *testing.T) {
	for _, tc := range []struct {
		style, level string
		openRouter   bool
		want         string
		ok           bool
	}{
		{StyleDeepSeek, "on", false, `{"thinking":{"type":"enabled"}}`, true},
		{StyleDeepSeek, "max", true, `{"reasoning":{"effort":"max"}}`, true},
		{StyleChatTemplate, "on", false, `{"chat_template_kwargs":{"thinking":true}}`, true},
		{StyleChatTemplate, "max", false, `{"chat_template_kwargs":{"thinking":true},"reasoning_effort":"max"}`, true},
		{StyleDeepSeek, "none", false, ``, false},
		{"bogus", "high", false, ``, false},
	} {
		t.Run(tc.style+"/"+tc.level, func(t *testing.T) {
			got, ok := StyleParameters(tc.style, tc.level, tc.openRouter)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if !tc.ok {
				return
			}
			var want map[string]json.RawMessage
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("parameters = %v, want %s", got, tc.want)
			}
		})
	}
}

// TestParametersDefaultsToDeepSeekStyle proves the legacy entry point and the
// style-aware selector agree on the pre-feature behavior.
func TestParametersDefaultsToDeepSeekStyle(t *testing.T) {
	for _, level := range []string{"off", "low", "high", "max"} {
		legacy, okLegacy := Parameters("deepseek-v4.1-flash", level, false)
		styled, okStyled := ParametersForStyle(StyleDeepSeek, "deepseek-v4.1-flash", level, false)
		if okLegacy != okStyled || !reflect.DeepEqual(legacy, styled) {
			t.Fatalf("level %s: legacy %v/%v, styled %v/%v", level, legacy, okLegacy, styled, okStyled)
		}
	}
}
