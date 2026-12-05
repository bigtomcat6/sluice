package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"sluice/internal/protocol"
)

// These fixtures are the sanitized field shapes captured from an isolated
// loopback stub on 2026-12-05: opencode 2.2.7 with synthetic high/xhigh/
// xhigh-low variants (both the Chat and Responses packages), and Codex CLI
// 0.163.0 with the same synthetic prompt and dummy key. No real account,
// prompt or credential is present.
func TestCapturedOpenAIHintRequestsDecode(t *testing.T) {
	cases := []struct {
		name         string
		path         string
		wantEffort   string
		wantSummary  bool
		wantVerbose  string
		wantMetadata bool
	}{
		{
			name:        "opencode responses xhigh-low",
			path:        filepath.Join("..", "fixtures", "wire", "opencode-v2", "responses-variant-hints.json"),
			wantEffort:  "xhigh",
			wantVerbose: "low",
		},
		{
			name:         "codex",
			path:         filepath.Join("..", "fixtures", "wire", "codex", "responses-client-metadata.json"),
			wantSummary:  true,
			wantMetadata: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			req, _, err := protocol.DecodeRequest(protocol.OpenAIResponses, raw, protocol.RequestOptions{Strict: true})
			if err != nil {
				t.Fatalf("captured request rejected: %v", err)
			}
			if tc.wantEffort == "" {
				if req.Reasoning != nil {
					t.Fatalf("reasoning = %+v, want none", req.Reasoning)
				}
			} else if got := req.Reasoning; got == nil || got.Effort != tc.wantEffort {
				t.Fatalf("reasoning = %+v, want effort %q", req.Reasoning, tc.wantEffort)
			}
			if (req.ReasoningSummary != nil) != tc.wantSummary {
				t.Fatalf("reasoning summary = %v, want %v", req.ReasoningSummary, tc.wantSummary)
			}
			if tc.wantVerbose == "" {
				if req.Verbosity != nil {
					t.Fatalf("verbosity = %q, want none", *req.Verbosity)
				}
			} else if req.Verbosity == nil || *req.Verbosity != tc.wantVerbose {
				t.Fatalf("verbosity = %v, want %q", req.Verbosity, tc.wantVerbose)
			}
			if !req.IncludeEncrypted {
				t.Fatal("include encrypted reasoning was lost")
			}
			if req.Store == nil || *req.Store {
				t.Fatalf("store = %v, want explicit false", req.Store)
			}
			if req.PromptCacheKey == nil || *req.PromptCacheKey == "" {
				t.Fatal("prompt_cache_key was lost")
			}
			if (req.ClientMetadata != nil) != tc.wantMetadata {
				t.Fatalf("client_metadata = %s, want present=%v", req.ClientMetadata, tc.wantMetadata)
			}
		})
	}
}

// TestCapturedOpenCodeChatVariantsDecode covers the Chat package captures that
// the Responses fixtures cannot: the real variant shape places reasoning_effort
// and optionally verbosity at the Chat top level.
func TestCapturedOpenCodeChatVariantsDecode(t *testing.T) {
	cases := []struct {
		name          string
		file          string
		wantEffort    string
		wantVerbosity bool
	}{
		{name: "high", file: "chat-variant-high.json", wantEffort: "high"},
		{name: "xhigh", file: "chat-variant-xhigh.json", wantEffort: "xhigh"},
		{name: "xhigh-low", file: "chat-variant-xhigh-low.json", wantEffort: "xhigh", wantVerbosity: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "fixtures", "wire", "opencode-v2", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			req, _, err := protocol.DecodeRequest(protocol.OpenAIChat, raw, protocol.RequestOptions{Strict: true})
			if err != nil {
				t.Fatalf("captured request rejected: %v", err)
			}
			if req.Reasoning == nil || req.Reasoning.Effort != tc.wantEffort {
				t.Fatalf("reasoning = %+v, want effort %q", req.Reasoning, tc.wantEffort)
			}
			if (req.Verbosity != nil) != tc.wantVerbosity {
				t.Fatalf("verbosity = %v, want present=%v", req.Verbosity, tc.wantVerbosity)
			}
			if req.MaxTokens == nil || *req.MaxTokens != 100000 {
				t.Fatalf("max_completion_tokens = %v, want 100000", req.MaxTokens)
			}
			if !req.Stream {
				t.Fatal("captured request is not streaming")
			}
			if len(req.Tools) != 1 || req.Tools[0].Name != "read_file" {
				t.Fatalf("tools = %+v, want one read_file function", req.Tools)
			}
		})
	}
}

// TestCapturedHintConversionsWholeBody asserts every member of the outgoing
// body for the real captured shapes, not merely that conversion succeeded.
func TestCapturedHintConversionsWholeBody(t *testing.T) {
	cases := []struct {
		name     string
		from     protocol.ID
		to       protocol.ID
		path     string
		wantLoss []string
		want     string
	}{
		{
			name: "chat high to responses",
			from: protocol.OpenAIChat, to: protocol.OpenAIResponses,
			path: filepath.Join("..", "fixtures", "wire", "opencode-v2", "chat-variant-high.json"),
			want: `{"model":"wire-large","instructions":"Synthetic isolated-capture instruction.","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"synthetic capture request"}]}],"tools":[{"type":"function","name":"read_file","description":"Read a file","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}],"max_output_tokens":100000,"reasoning":{"effort":"high"},"stream":true,"store":false}`,
		},
		{
			name: "chat xhigh to responses",
			from: protocol.OpenAIChat, to: protocol.OpenAIResponses,
			path: filepath.Join("..", "fixtures", "wire", "opencode-v2", "chat-variant-xhigh.json"),
			want: `{"model":"wire-large","instructions":"Synthetic isolated-capture instruction.","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"synthetic capture request"}]}],"tools":[{"type":"function","name":"read_file","description":"Read a file","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}],"max_output_tokens":100000,"reasoning":{"effort":"xhigh"},"stream":true,"store":false}`,
		},
		{
			name: "chat xhigh-low to responses",
			from: protocol.OpenAIChat, to: protocol.OpenAIResponses,
			path: filepath.Join("..", "fixtures", "wire", "opencode-v2", "chat-variant-xhigh-low.json"),
			want: `{"model":"wire-large","instructions":"Synthetic isolated-capture instruction.","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"synthetic capture request"}]}],"tools":[{"type":"function","name":"read_file","description":"Read a file","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}],"max_output_tokens":100000,"reasoning":{"effort":"xhigh"},"text":{"verbosity":"low"},"stream":true,"store":false}`,
		},
		{
			name: "opencode responses to chat",
			from: protocol.OpenAIResponses, to: protocol.OpenAIChat,
			path:     filepath.Join("..", "fixtures", "wire", "opencode-v2", "responses-variant-hints.json"),
			wantLoss: []string{protocol.LossHintField},
			want:     `{"model":"wire-large","messages":[{"role":"system","content":"Synthetic isolated-capture instruction. Name the message and nothing else."},{"role":"user","content":"synthetic capture request"}],"reasoning_effort":"xhigh","verbosity":"low","prompt_cache_key":"synthetic-opencode-session","store":false,"stream":true,"stream_options":{"include_usage":true}}`,
		},
		{
			name: "opencode responses to anthropic",
			from: protocol.OpenAIResponses, to: protocol.AnthropicMessages,
			path:     filepath.Join("..", "fixtures", "wire", "opencode-v2", "responses-variant-hints.json"),
			wantLoss: []string{protocol.LossHintField},
			want:     `{"model":"wire-large","max_tokens":128,"system":"Synthetic isolated-capture instruction. Name the message and nothing else.","messages":[{"role":"user","content":[{"type":"text","text":"synthetic capture request"}]}],"thinking":{"type":"adaptive"},"output_config":{"effort":"xhigh"},"stream":true}`,
		},
		{
			name: "codex to chat",
			from: protocol.OpenAIResponses, to: protocol.OpenAIChat,
			path:     filepath.Join("..", "fixtures", "wire", "codex", "responses-client-metadata.json"),
			wantLoss: []string{protocol.LossHintField},
			want:     `{"model":"wire-large","messages":[{"role":"user","content":"synthetic capture request"}],"tools":[{"type":"function","function":{"name":"exec_command","description":"Runs a synthetic command.","parameters":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]},"strict":false}}],"tool_choice":"auto","parallel_tool_calls":true,"prompt_cache_key":"synthetic-codex-thread","store":false,"stream":true,"stream_options":{"include_usage":true}}`,
		},
		{
			name: "codex to anthropic",
			from: protocol.OpenAIResponses, to: protocol.AnthropicMessages,
			path:     filepath.Join("..", "fixtures", "wire", "codex", "responses-client-metadata.json"),
			wantLoss: []string{protocol.LossHintField},
			want:     `{"model":"wire-large","max_tokens":128,"messages":[{"role":"user","content":[{"type":"text","text":"synthetic capture request"}]}],"tools":[{"name":"exec_command","description":"Runs a synthetic command.","input_schema":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}}],"tool_choice":{"type":"auto"},"stream":true}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			res, err := protocol.ConvertRequest(tc.from, tc.to, raw, protocol.RequestOptions{Model: "wire-large", DefaultMaxTokens: 128, Strict: true})
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			if got, want := append([]string{}, res.Lossy...), append([]string{}, tc.wantLoss...); !reflect.DeepEqual(got, want) {
				t.Fatalf("loss labels = %v, want %v", res.Lossy, tc.wantLoss)
			}
			var got, want any
			if err := json.Unmarshal(res.Body, &got); err != nil {
				t.Fatalf("converted body is not JSON: %v\n%s", err, res.Body)
			}
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatalf("expected body is not JSON: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("converted body mismatch\n got: %s\nwant: %s", res.Body, tc.want)
			}
		})
	}
}
