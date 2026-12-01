package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/privacy"
	"sluice/internal/routepolicy"
)

// TestInstanceMistralPrivacyFirstSendAndFailover pins the send-side contract
// around the new admission path: the first send and one failover both receive
// the same Mistral reasoning rewrite and privacy masking produced by the
// unchanged preparation pipeline. The admission body is only an input; it is
// never treated as the final wire body.
func TestInstanceMistralPrivacyFirstSendAndFailover(t *testing.T) {
	var bodies []string
	calls := 0
	d, _ := instanceDispatchFixtureDocument(t, 2, func(doc *credentials.RouterDocument) {
		doc.Providers[0].BaseURL = "https://api.mistral.ai/v1"
		doc.Links[0].Route = []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "fake", Model: "small"}}
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, string(raw))
		calls++
		if calls == 1 {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return instanceOK("vendor/small"), nil
	}))
	svc, _ := privacyFixture(t, d, true, "")
	mediaAppUpdatePrivacy(t, svc, func(settings *privacy.Settings) {
		settings.Words = append(settings.Words, "PRIVATE_TOKEN")
	})
	raw := `{"model":"build","messages":[{"role":"assistant","reasoning_content":"PRIVATE_TOKEN think","content":"answer"},{"role":"user","content":"follow up"}],"store":false,"max_tokens":100}`
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"mistral-a3"}}, json.RawMessage(raw))
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("dispatch: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	if len(bodies) != 2 {
		t.Fatalf("upstream sends=%d, want 2", len(bodies))
	}
	for i, body := range bodies {
		if strings.Contains(body, "PRIVATE_TOKEN") {
			t.Fatalf("send %d retained unmasked text: %s", i, body)
		}
		if !strings.Contains(body, `"type":"thinking"`) {
			t.Fatalf("send %d lost the Mistral thinking rewrite: %s", i, body)
		}
		if strings.Contains(body, `"store"`) || strings.Contains(body, `"reasoning_content"`) {
			t.Fatalf("send %d retained a Mistral-rejected field: %s", i, body)
		}
	}
	if !strings.Contains(bodies[0], `"model":"vendor/large"`) || !strings.Contains(bodies[1], `"model":"vendor/small"`) {
		t.Fatalf("send targets differ:\n first=%s\n second=%s", bodies[0], bodies[1])
	}
}
