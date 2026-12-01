package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/gateway"
)

// TestInstanceAdmissionFastPathExactMistralPrivacyBody pins an actually fast
// admission against the pinned d58c5bf6 transport bytes for the first send and
// one failover. The preparation path (Mistral rewrite, privacy engine, final
// checks) is unchanged and real.
func TestInstanceAdmissionFastPathExactMistralPrivacyBody(t *testing.T) {
	var bodies []string
	calls := 0
	d, _ := instanceDispatchFixtureDocument(t, 2, func(doc *credentials.RouterDocument) {
		doc.Providers[0].BaseURL = "https://api.mistral.ai/v1"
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
	privacyModelFixture(t, d, true, "mask", nil, []byte(strings.Repeat("p", 32)))
	raw := `{"model":"build","messages":[{"role":"assistant","reasoning_content":"synthetic-prompt think","content":"answer"},{"role":"user","content":"follow"}],"max_tokens":100}`
	request, err := gateway.ValidateRequest([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("c", 64)
	ctx := context.Background()
	sel, _, err := d.router.Begin(ctx, "build", hash, request, time.Now())
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if !sel.AdmissionFastPath() || sel.Route.UpstreamModel != "vendor/large" {
		t.Fatalf("initial model=%s fast=%v; want vendor/large on the fast path", sel.Route.UpstreamModel, sel.AdmissionFastPath())
	}
	w := httptest.NewRecorder()
	if err := d.runFailover(ctx, w, sel); err != nil || w.Code != http.StatusOK {
		t.Fatalf("dispatch: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	if len(bodies) != 2 {
		t.Fatalf("upstream sends=%d, want 2", len(bodies))
	}
	// Bytes captured from the same fixture on pinned d58c5bf6 (Go 1.25.14).
	want := []string{
		`{"max_tokens":100,"messages":[{"content":[{"type":"thinking","thinking":[{"type":"text","text":"{{TERM_r5aahpfpz2lbvna2grnonbwrti}} think"}]},{"type":"text","text":"answer"}],"role":"assistant"},{"role":"user","content":"follow"}],"model":"vendor/large"}`,
		`{"max_tokens":100,"messages":[{"content":[{"type":"thinking","thinking":[{"type":"text","text":"{{TERM_r5aahpfpz2lbvna2grnonbwrti}} think"}]},{"type":"text","text":"answer"}],"role":"assistant"},{"role":"user","content":"follow"}],"model":"vendor/small"}`,
	}
	for i, body := range bodies {
		if strings.Contains(body, `"reasoning_content"`) || strings.Contains(body, "synthetic-prompt") ||
			!strings.Contains(body, `"type":"thinking"`) || !strings.Contains(body, "{{TERM_") {
			t.Fatalf("send %d did not rewrite and mask reasoning: %s", i, body)
		}
		if body != want[i] {
			t.Errorf("send %d bytes differ from d58c5bf6:\n got %s\nwant %s", i, body, want[i])
		}
	}
}
