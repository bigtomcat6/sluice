package rejection

import (
	"reflect"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/decisions"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

func classifierForProtocol(t *testing.T, id protocol.ID) upstream.FailureClassifier {
	t.Helper()
	api, ok := configured.APIForProtocol(id)
	if !ok {
		t.Fatalf("no compiled API spelling for %s", id)
	}
	return upstream.NewFailureClassifier(configured.ProviderSpec{API: api})
}

func TestConversationUpstreamKeepsDecisionOnGo(t *testing.T) {
	for _, id := range []protocol.ID{
		protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini, protocol.Ollama,
	} {
		if !ConversationUpstream(id) {
			t.Fatalf("%s was not selected as a conversation protocol", id)
		}
	}
	for _, id := range []protocol.ID{
		protocol.SystemOne, protocol.OpenAIDecisions, protocol.GeminiDecisions, protocol.OpenRouterDecisions,
	} {
		if ConversationUpstream(id) {
			t.Fatalf("%s decision protocol entered the conversation failure projection", id)
		}
	}
	if ConversationUpstream("unregistered") {
		t.Fatal("an unregistered protocol entered the conversation failure projection")
	}
}

func TestReadHTTPFailureMessageMatchesGoReader(t *testing.T) {
	for _, tc := range []struct {
		name   string
		id     protocol.ID
		status int
		body   string
	}{
		{name: "status only", id: protocol.OpenAIChat, status: 401, body: `{"error":{"message":"synthetic"}}`},
		{name: "chat context", id: protocol.OpenAIChat, status: 413, body: `{"error":{"code":"context_length_exceeded","message":"synthetic"}}`},
		{name: "chat rate", id: protocol.OpenAIChat, status: 429, body: `{"error":{"code":"rate_limit_exceeded","message":"synthetic"}}`},
		{name: "chat quota", id: protocol.OpenAIChat, status: 429, body: `{"error":{"code":"insufficient_quota","message":"synthetic"}}`},
		{name: "chat unknown field", id: protocol.OpenAIChat, status: 400, body: `{"error":{"type":"extra_forbidden","loc":["body","store"]}}`},
		{name: "chat assistant field", id: protocol.OpenAIChat, status: 422, body: `{"detail":[{"type":"extra_forbidden","loc":["body","messages",3,"reasoning_content"]}]}`},
		{name: "chat invalid encrypted", id: protocol.OpenAIChat, status: 400, body: `{"error":{"code":"invalid_encrypted_content"}}`},
		{name: "nullable raw usage", id: protocol.OpenAIChat, status: 429, body: `{"error":{"message":"synthetic"},"usage":null}`},
		{name: "lexical raw usage", id: protocol.OpenAIChat, status: 429, body: `{"error":{"message":"synthetic"},"usage":{"prompt_tokens":1e400}}`},
		{name: "responses quota", id: protocol.OpenAIResponses, status: 402, body: `{"error":{"code":"insufficient_quota","message":"synthetic"}}`},
		{name: "messages billing", id: protocol.AnthropicMessages, status: 402, body: `{"type":"error","error":{"type":"billing_error","message":"synthetic"}}`},
		{name: "gemini unavailable", id: protocol.Gemini, status: 500, body: `{"error":{"code":500,"status":"UNAVAILABLE","message":"synthetic"}}`},
		{name: "ollama plain", id: protocol.Ollama, status: 401, body: `{"error":"synthetic"}`},
		{name: "malformed", id: protocol.OpenAIChat, status: 500, body: `{"error":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			classifier := classifierForProtocol(t, tc.id)
			want, wantMessage, wantErr := upstream.ReadHTTPFailureMessage(strings.NewReader(tc.body), tc.status, classifier)
			got, gotMessage, gotErr := ReadHTTPFailureMessage(
				strings.NewReader(tc.body), tc.status, classifier, tc.id,
			)
			if wantErr != nil || gotErr != nil {
				t.Fatalf("errors want=%v got=%v", wantErr, gotErr)
			}
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("observation differs:\nwant=%+v\ngot =%+v", want, got)
			}
			if gotMessage != wantMessage {
				t.Fatalf("message = %q, want %q", gotMessage, wantMessage)
			}
		})
	}
}

// The Rust projection proves the exact payload shape only. A classifier without
// the frozen official-provider permission must never turn it into the final
// insufficient-credits fact, even though the shape survived the bridge.
func TestInsufficientCreditsShapeStaysBelowTheProviderGate(t *testing.T) {
	const body = `{"error":{"code":"BAD_REQUEST","type":"invalid_request_error","message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service."}}`
	classifier := classifierForProtocol(t, protocol.OpenAIChat)
	projection, err := decisions.ProjectFailure(decisions.FailureUnit{
		Protocol: protocol.OpenAIChat,
		Origin:   decisions.FailureOriginHTTPResponse,
		Status:   400,
		Body:     []byte(body),
	})
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	if !projection.InsufficientCreditsShape {
		t.Fatal("Rust projection lost the payload shape")
	}
	if projection.UpstreamMessage == "" {
		t.Fatal("Rust projection lost the transient message")
	}
	observation, message, err := ReadHTTPFailureMessage(strings.NewReader(body), 400, classifier, protocol.OpenAIChat)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if observation.InsufficientCredits {
		t.Fatal("provider gate accepted the shape without the official upstream")
	}
	if message != projection.UpstreamMessage {
		t.Fatalf("message = %q, want %q", message, projection.UpstreamMessage)
	}
}
