package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/app"
	"sluice/internal/protocol"
)

// These requests come from the frozen OpenCode 2.2.5 Responses builder through
// the generated provider settings, not hand-written reproductions. See the
// fixture note in docs/opencode.md for the generation method.
func openCodeV2Wire(t testing.TB, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "fixtures", "wire", "opencode-v2", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func openCodeV2Fragment(t testing.TB, f *configuredCoreFixture) string {
	t.Helper()
	var out, stderr strings.Builder
	if code := app.Run(context.Background(), []string{"--config", f.ConfigPath, "--state-dir", f.StateDir, "integrate", "opencode", "--print", "--opencode-version", "2"}, &out, &stderr); code != 0 {
		t.Fatalf("fragment failed: %d %s", code, stderr.String())
	}
	return out.String()
}

// The generated fragment must make the real builder omit fields the stateless
// Responses codec rejects. Asserting fragment strings alone would not prove
// that, so checked-in builder output is decoded here by the real codec.
func TestOpenCodeV2GeneratedBuilderPayloadIsAccepted(t *testing.T) {
	f := newConfiguredCoreFixture(t, "")
	var fragment struct {
		Providers map[string]struct {
			Compatibility struct {
				SupportsPromptCacheKey *bool `json:"supportsPromptCacheKey"`
			}
			Settings struct {
				Include *[]string `json:"include"`
			}
		}
	}
	if err := json.Unmarshal([]byte(openCodeV2Fragment(t, f)), &fragment); err != nil {
		t.Fatal(err)
	}
	generated := fragment.Providers["sluice"]
	if generated.Compatibility.SupportsPromptCacheKey == nil || *generated.Compatibility.SupportsPromptCacheKey {
		t.Fatal("v2 fragment must disable the provider prompt cache key")
	}
	if generated.Settings.Include == nil || len(*generated.Settings.Include) != 0 {
		t.Fatal("v2 fragment must send an explicit empty include")
	}

	for _, name := range []string{
		"responses-request.json",
		"responses-tool-followup.json",
		"responses-commentary-tool-followup.json",
		"responses-text-followup.json",
	} {
		req, _, err := protocol.DecodeRequest(protocol.OpenAIResponses, openCodeV2Wire(t, name), protocol.RequestOptions{Strict: true})
		if err != nil {
			t.Fatalf("%s rejected: %v", name, err)
		}
		assertOpenCodeV2AssistantReplay(t, name, req)
	}
	// Task A now accepts the builder's own include and prompt_cache_key hints,
	// so the same outputs decode even without the fragment's compatibility
	// settings. The fragment keeps them until the OpenCode integration change.
	for _, name := range []string{
		"responses-default-include.json",
		"responses-include-without-compatibility.json",
	} {
		if _, _, err := protocol.DecodeRequest(protocol.OpenAIResponses, openCodeV2Wire(t, name), protocol.RequestOptions{Strict: true}); err != nil {
			t.Fatalf("%s rejected: %v", name, err)
		}
	}
}

func assertOpenCodeV2AssistantReplay(t *testing.T, name string, req *protocol.Request) {
	t.Helper()
	if strings.HasPrefix(name, "responses-request") {
		return
	}
	found := false
	for _, message := range req.Messages {
		if message.Role != protocol.RoleAssistant {
			continue
		}
		for _, part := range message.Parts {
			if part.Kind == protocol.PartText &&
				(strings.HasPrefix(part.Text, "Synthetic") || part.Text == "First synthetic answer.") {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("%s lost replayed assistant text with id/status metadata", name)
	}
}

// Plain second turns and tool continuations replay the builder's assistant
// text with id/status. The real codec accepts them and Core converts them to
// Chat upstream instead of rejecting the replayed message.
func TestOpenCodeV2BuilderReplayFollowupsThroughCore(t *testing.T) {
	f := newConfiguredCoreFixture(t, "")
	_, stop := startConfiguredCore(t, f)
	defer stop()
	var fragment struct {
		Providers map[string]struct{ Settings struct{ BaseURL string } }
	}
	if err := json.Unmarshal([]byte(openCodeV2Fragment(t, f)), &fragment); err != nil {
		t.Fatal(err)
	}
	base := fragment.Providers["sluice"].Settings.BaseURL
	for _, tc := range []struct {
		name    string
		fixture string
		wants   []string
	}{
		{
			name:    "text",
			fixture: "responses-text-followup.json",
			wants:   []string{"First synthetic answer.", "First synthetic question.", "Second synthetic question."},
		},
		{
			name:    "commentary_tool",
			fixture: "responses-commentary-tool-followup.json",
			wants:   []string{"Synthetic comment before tool calls.", "alpha file contents", "beta directory listing"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(f.spy.records())
			openCodeSetReply(f, true, protocolUpstreamResponseText(protocol.OpenAIChat, false, true, protocolTextFinal))
			status, raw := openCodeResponsesPost(t, f, base, "opencode-v2-builder-"+tc.name, openCodeV2Wire(t, tc.fixture))
			if status != http.StatusOK {
				t.Fatalf("status=%d body=%s", status, raw)
			}
			view := protocolStreamView(t, protocol.OpenAIResponses, []byte(raw))
			if !view.Terminal {
				t.Fatalf("Responses stream has no terminal: %s", raw)
			}
			requireText(t, view.Text, protocolTextFinal)
			records := f.spy.records()
			if len(records) != before+1 {
				t.Fatalf("upstream attempts=%d want=%d", len(records), before+1)
			}
			upstream := records[before].body
			for _, want := range tc.wants {
				if !strings.Contains(upstream, want) {
					t.Fatalf("%s follow-up lost %q in upstream conversion: %s", tc.name, want, upstream)
				}
			}
		})
	}
}

// The live Core path with real builder bytes: the generated fragment's
// Responses provider is addressed as the builder would, and a follow-up that
// replays assistant text and tool history must convert to Chat upstream.
func TestOpenCodeV2BuilderToolFollowupThroughCore(t *testing.T) {
	f := newConfiguredCoreFixture(t, "")
	_, stop := startConfiguredCore(t, f)
	defer stop()
	var fragment struct {
		Providers map[string]struct{ Settings struct{ BaseURL string } }
	}
	if err := json.Unmarshal([]byte(openCodeV2Fragment(t, f)), &fragment); err != nil {
		t.Fatal(err)
	}
	base := fragment.Providers["sluice"].Settings.BaseURL
	before := len(f.spy.records())
	// The frozen builder always streams, so the upstream reply streams too.
	openCodeSetReply(f, true, protocolUpstreamResponse(protocol.OpenAIChat, true, true))
	status, raw := openCodeResponsesPost(t, f, base, "opencode-v2-builder-tool", openCodeV2Wire(t, "responses-request.json"))
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%s", status, raw)
	}
	first := protocolStreamView(t, protocol.OpenAIResponses, []byte(raw))
	if !first.Terminal {
		t.Fatalf("initial Responses stream has no terminal: %s", raw)
	}
	requireToolCalls(t, first.Calls)
	openCodeSetReply(f, true, protocolUpstreamResponseText(protocol.OpenAIChat, false, true, protocolTextFinal))
	status, raw = openCodeResponsesPost(t, f, base, "opencode-v2-builder-tool", openCodeV2Wire(t, "responses-tool-followup.json"))
	if status != http.StatusOK {
		t.Fatalf("follow-up status=%d body=%s", status, raw)
	}
	final := protocolStreamView(t, protocol.OpenAIResponses, []byte(raw))
	if !final.Terminal {
		t.Fatalf("follow-up Responses stream has no terminal: %s", raw)
	}
	requireText(t, final.Text, protocolTextFinal)
	records := f.spy.records()
	if len(records) != before+2 {
		t.Fatalf("upstream attempts=%d want=%d", len(records), before+2)
	}
	upstream := protocolRequestView(t, protocol.OpenAIChat, []byte(records[before+1].body))
	requireExactTools(t, upstream.Calls, first.Calls)
	if !strings.Contains(records[before+1].body, "Synthetic review complete.") {
		t.Fatalf("builder assistant replay lost in upstream conversion: %s", records[before+1].body)
	}
}
