package integration

import (
	"os"
	"path/filepath"
	"testing"

	"sluice/internal/protocol"
)

// These fixtures are the sanitized field shapes captured from an isolated
// loopback stub on 2026-12-05: opencode 2.2.7 with synthetic high/xhigh/
// xhigh-low variants, and Codex CLI 0.163.0 with the same synthetic prompt and
// dummy key. No real account, prompt or credential is present.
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
			name:        "opencode xhigh-low",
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
