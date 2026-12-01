package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/app"
	"sluice/internal/protocol"
)

// Offline wire compatibility, not an actual OpenCode process. The v2 Responses
// runtime uses POST /responses, including these logical-session headers. Source:
// anomalyco/opencode commit 9bbb8ce18c80f099e0e448775f59d965ead40a21 (2.2.5),
// packages/core/src/session/model-request.ts and
// packages/ai/src/providers/openai-compatible/responses.ts.
func TestOpenCodeV2FragmentRoutesStreamingAndToolContinuations(t *testing.T) {
	f := newConfiguredCoreFixture(t, "")
	_, stop := startConfiguredCore(t, f)
	defer stop()
	var out, stderr bytes.Buffer
	if code := app.Run(context.Background(), []string{"--config", f.ConfigPath, "--state-dir", f.StateDir, "integrate", "opencode", "--print", "--opencode-version", "2"}, &out, &stderr); code != 0 {
		t.Fatalf("fragment failed: %d %s", code, stderr.String())
	}
	var fragment struct {
		Providers map[string]struct {
			Package  string
			Settings struct {
				BaseURL, APIKey string
				Include         []string
			}
			Models map[string]json.RawMessage
		}
	}
	if err := json.Unmarshal(out.Bytes(), &fragment); err != nil {
		t.Fatal(err)
	}
	p := fragment.Providers["sluice"]
	if p.Package != "@opencode/ai/providers/openai-compatible/responses" || p.Settings.APIKey != "{file:"+filepath.Join(f.StateDir, "data-token")+"}" || p.Settings.Include == nil || len(p.Settings.Include) != 0 || len(p.Models) != 3 || p.Models["plan"] == nil {
		t.Fatal("v2 Responses runtime/route/token contract")
	}
	for _, stream := range []bool{false, true} {
		affinity := "opencode-v2-json"
		if stream {
			affinity = "opencode-v2-stream"
		}
		before := len(f.spy.records())
		openCodeSetReply(f, stream, protocolUpstreamResponse(protocol.OpenAIChat, true, stream))
		status, raw := openCodeResponsesPost(t, f, p.Settings.BaseURL, affinity, openCodeResponsesToolRequest(stream))
		if status != http.StatusOK {
			t.Fatalf("stream=%t initial status=%d body=%s", stream, status, raw)
		}
		var first wireResponseView
		if stream {
			first = protocolStreamView(t, protocol.OpenAIResponses, []byte(raw))
			if !first.Terminal {
				t.Fatalf("stream=%t initial Responses stream has no terminal: %s", stream, raw)
			}
		} else {
			first = protocolResponseView(t, protocol.OpenAIResponses, []byte(raw))
		}
		requireToolCalls(t, first.Calls)
		results := protocolToolResults()
		openCodeSetReply(f, stream, protocolUpstreamResponseText(protocol.OpenAIChat, false, stream, protocolTextFinal))
		follow := strings.Replace(string(protocolFollowupRequest(protocol.OpenAIResponses, stream, first.Calls, results, false)), `"model":"build"`, `"model":"plan"`, 1)
		status, raw = openCodeResponsesPost(t, f, p.Settings.BaseURL, affinity, []byte(follow))
		if status != http.StatusOK {
			t.Fatalf("stream=%t follow-up status=%d body=%s", stream, status, raw)
		}
		var final wireResponseView
		if stream {
			final = protocolStreamView(t, protocol.OpenAIResponses, []byte(raw))
			if !final.Terminal {
				t.Fatalf("stream=%t follow-up Responses stream has no terminal: %s", stream, raw)
			}
		} else {
			final = protocolResponseView(t, protocol.OpenAIResponses, []byte(raw))
		}
		requireText(t, final.Text, protocolTextFinal)
		records := f.spy.records()
		if len(records) != before+2 {
			t.Fatalf("stream=%t upstream attempts=%d want=%d", stream, len(records), before+2)
		}
		upstream := protocolRequestView(t, protocol.OpenAIChat, []byte(records[before+1].body))
		if !sameStrings(upstream.Tools, []string{"read_file", "list_dir"}) {
			t.Fatalf("stream=%t upstream tool declarations=%v", stream, upstream.Tools)
		}
		requireExactTools(t, upstream.Calls, first.Calls)
		requireToolResults(t, upstream.Calls, upstream.Results, results, false)
	}
	if records := f.spy.records(); len(records) != 4 {
		t.Fatalf("want exactly one upstream attempt per step, got %d", len(records))
	}
}

func openCodeResponsesToolRequest(stream bool) []byte {
	return openCodeResponsesRequest(stream, []any{
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "Review the synthetic file."}}},
	})
}

func openCodeResponsesRequest(stream bool, input []any) []byte {
	return wireJSON(map[string]any{
		"model": "plan", "stream": stream, "max_output_tokens": 128,
		"tools": []any{map[string]any{"type": "function", "name": "read_file", "parameters": map[string]any{
			"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "exact_integer": 9007199254740993,
		}}},
		"input": input,
	})
}

func openCodeSetReply(f *configuredCoreFixture, stream bool, body []byte) {
	f.spy.mu.Lock()
	f.spy.responses["Bearer synthetic-chat-key"] = reply{body: string(body), sse: stream}
	f.spy.mu.Unlock()
}

func openCodeResponsesPost(t *testing.T, f *configuredCoreFixture, base, affinity string, body []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/responses", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+t16DataToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-opencode-session-id", "ses_logical_distinct_from_affinity")
	req.Header.Set("x-opencode-session", affinity)
	req.Header.Set("x-session-affinity", affinity)
	req.Header.Set("X-Session-Id", affinity)
	req.Header.Set("x-opencode-client", "opencode")
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(raw)
}
