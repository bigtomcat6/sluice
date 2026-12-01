package gateway

import (
	"errors"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/upstream"
)

// A selected Chat target that cannot express the route's forced thinking level
// must keep the typed refusal. Routing may only skip a candidate when it can
// recognize this exact error; mapping it to CodeInvalidRequest would make the
// whole route fail instead.
func TestValidateSelectedRequestPreservesThinkingRefusal(t *testing.T) {
	request, err := ValidateRequest([]byte(`{"model":"build","messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	route := configured.Route{
		API:           "openai-compatible",
		BaseURL:       "https://api.mistral.ai/v1",
		UpstreamModel: "deepseek-v4-1-flash-1017",
		Thinking:      "low",
		Limit:         configured.Limit{Output: 100},
	}
	body, err := ValidateSelectedRequest(request, route)
	if err == nil || body != nil {
		t.Fatalf("body=%s err=%v, want typed refusal", body, err)
	}
	var refusal *upstream.ThinkingUnsupportedError
	if !errors.As(err, &refusal) {
		t.Fatalf("err=%T %v, want *upstream.ThinkingUnsupportedError", err, err)
	}
	if refusal.Field != "reasoning_effort" || refusal.Target.UpstreamModel != "deepseek-v4-1-flash-1017" {
		t.Fatalf("refusal=%+v", refusal)
	}
}
