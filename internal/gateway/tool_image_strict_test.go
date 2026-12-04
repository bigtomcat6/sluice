package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/jsonstrict"
)

// TestValidateChatToolImageRelocationKeepsStrictDocument pins the validator's
// changed-bytes branch: relocation produces different bytes and still passes
// the strict document check before the snapshot replaces the old media parse.
func TestValidateChatToolImageRelocationKeepsStrictDocument(t *testing.T) {
	signed := "https://media.example.test/a.png"
	raw := `{"model":"router","messages":[` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"one","type":"function","function":{"name":"f","arguments":""}}]},` +
		`{"role":"tool","tool_call_id":"one","content":[{"type":"image_url","image_url":{"url":"` + signed + `"}}]}]}`
	req, err := ValidateRequest([]byte(raw))
	if err != nil {
		t.Fatalf("relocated tool image rejected: %v", err)
	}
	// The admitted bytes are the normalized document, not the client bytes.
	if string(req.Body) == raw {
		t.Fatal("tool image was not relocated")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(req.Body, &top); err != nil {
		t.Fatalf("normalized body: %v", err)
	}
	var messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(top["messages"], &messages); err != nil || len(messages) != 3 {
		t.Fatalf("relocated messages: %v %d", err, len(messages))
	}
	if messages[2].Role != "user" {
		t.Fatalf("trailing message role = %q", messages[2].Role)
	}
}

func TestValidateChatToolImageRelocationRejectsMemberOverflow(t *testing.T) {
	// The client document uses all member slots; relocation adds a note and
	// a synthesized user message. The original media gate rejected it as
	// unsupported content, before the tools validator could reject the tools value.
	const prefix = `{"model":"router","messages":[` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"one","type":"function","function":{"name":"f","arguments":""}}]},` +
		`{"role":"tool","tool_call_id":"one","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}],"tools":{},"padding":[`
	raw := []byte(prefix + strings.Repeat(`{"x":0},`, jsonstrict.MaxBytes/4-19) + `{"x":0}]}`)
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		t.Fatalf("client document must fit the strict bound: %v", err)
	}
	if _, err := ValidateRequest(raw); gatewayCode(t, err) != CodeUnsupportedContent {
		t.Fatalf("normalized document returned %v, want unsupported_content", err)
	}
}
