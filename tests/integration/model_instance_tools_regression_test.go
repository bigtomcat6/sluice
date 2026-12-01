package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

func TestModelInstanceRoutingToolsBeforeConversion(t *testing.T) {
	t.Setenv("G1_UNREAD_KEY", "")
	f := newInstanceDispatchFixture(t, func(doc *credentials.RouterDocument) {
		first := doc.Providers[0]
		first.ID, first.Protocol = "no-tools", protocol.AnthropicMessages
		first.Auth.Env = "G1_UNREAD_KEY"
		first.Models = first.Models[:1]
		doc.Providers = append(doc.Providers, first)
		doc.Links[0].Attempts = 1
		doc.Links[0].Route = []routepolicy.Card{{Provider: "no-tools", Model: "large"}, {Provider: "p", Model: "small"}}
		doc.Links[0].Body = map[string]json.RawMessage{"max_tokens": json.RawMessage(`7`)}
	})
	const raw = `{"model":"build","max_tokens":333,"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"call_x","type":"function","function":{"name":"x","arguments":"not an object"}}]},{"role":"tool","tool_call_id":"call_x","content":"result"},{"role":"user","content":"summarize"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}]}`
	w := httptest.NewRecorder()
	before := time.Now().UnixMilli()
	err := f.d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat", Protocol: protocol.OpenAIChat}, http.Header{"X-Session-Id": {"g1-cross-protocol"}}, json.RawMessage(raw))
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v", w.Code, err)
	}
	calls := f.upstream.snapshot()
	if len(calls) != 1 || calls[0].Model != "t17-small" || calls[0].MaxTokens != 333 {
		t.Fatalf("calls=%+v", calls)
	}
	if !bytes.Contains(calls[0].Body, []byte(`"arguments":"not an object"`)) {
		t.Fatal("raw Chat arguments were changed")
	}
	request := f.waitLatest(t, "build", before)
	attempts := f.attempts(t, request.RequestID)
	if request.AttemptCount != 1 || len(attempts) != 1 || attempts[0].Number != 1 || attempts[0].Provider != "p" || attempts[0].Model != "small" {
		t.Fatalf("attempts=%+v", attempts)
	}
	if binding := f.binding(t, request.SessionHash, "build"); binding.ProviderID != "p" || binding.ModelID != "small" {
		t.Fatalf("binding=%+v", binding)
	}
}
