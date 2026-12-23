package app

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"sluice/internal/protocol"
)

const officialTableZeroBody = `{"model":"build","messages":[{"role":"user","content":"synthetic-official"}],"stream":false,"reasoning_effort":"high"}`

// TestOfficialTableTargetZeroReasoningNeverBlocks pins Task C's central rule:
// a table model on the official address may answer normally without reasoning
// tokens as often as it likes. Five consecutive explicit-thinking turns must all
// reach the client; none may become a 502 or a later pre-send refusal.
func TestOfficialTableTargetZeroReasoningNeverBlocks(t *testing.T) {
	capture := &appOfficialCapture{}
	d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{{
		id: "official", baseURL: appOfficialBase, upstream: "gpt-6.2-sol",
	}}, capture.roundTrip(t, func(*http.Request) *http.Response {
		return selectedResponsesFixture(false, false, "0")
	}))
	for turn := 1; turn <= 5; turn++ {
		w, err := thinkingDispatch(d, "official-zero", officialTableZeroBody)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("turn %d: status=%d err=%v body=%s", turn, w.Code, err, w.Body)
		}
		if !strings.Contains(w.Body.String(), "synthetic-answer") || strings.Contains(w.Body.String(), "thinking_not_observed") {
			t.Fatalf("turn %d: answer was not delivered cleanly: %s", turn, w.Body)
		}
		waitCompletionIdle(t, d.queue)
	}
	capture.mu.Lock()
	sends := len(capture.bodies)
	capture.mu.Unlock()
	if sends != 5 {
		t.Fatalf("official zero turns sent %d requests, want 5", sends)
	}
}

// TestOfficialChatRefusalOnlyZeroReasoningIsDelivered pins the refusal edge:
// a legal Chat refusal has answer text but no content and no reasoning, so it
// must still count as a normal official answer instead of a 502.
func TestOfficialChatRefusalOnlyZeroReasoningIsDelivered(t *testing.T) {
	const refusalBody = `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"refusal":"cannot comply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":6,"completion_tokens_details":{"reasoning_tokens":0}}}`
	const refusalWire = "data: {\"choices\":[{\"index\":0,\"delta\":{\"refusal\":\"cannot comply\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":6,\"completion_tokens_details\":{\"reasoning_tokens\":0}}}\n\n" +
		"data: [DONE]\n\n"
	for _, stream := range []bool{false, true} {
		name := "nonstream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{{
				id: "official", baseURL: appOfficialBase, upstream: "gpt-6.2-sol",
			}}, roundTripFunc(func(*http.Request) (*http.Response, error) {
				if stream {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(refusalWire))}, nil
				}
				return hotResponse(http.StatusOK, refusalBody), nil
			}))
			w, err := thinkingDispatch(d, "official-refusal-"+name, string(knownChatBody(stream, `"reasoning_effort":"high"`)))
			if err != nil || w.Code != http.StatusOK {
				t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body)
			}
			if !strings.Contains(w.Body.String(), "cannot comply") || stream && !strings.Contains(w.Body.String(), "[DONE]") {
				t.Fatalf("refusal was not delivered: %s", w.Body)
			}
			waitCompletionIdle(t, d.queue)
		})
	}
}

// TestOfficialResponsesExplicitThinkingZeroReasoningIsDelivered covers the
// native Responses edge: the first explicit-thinking request returns zero
// reasoning tokens, and the client still receives the answer instead of 502.
func TestOfficialResponsesExplicitThinkingZeroReasoningIsDelivered(t *testing.T) {
	capture := &appOfficialCapture{}
	d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{{
		id: "official", baseURL: appOfficialBase, upstream: "gpt-6.2-sol", protocol: protocol.OpenAIResponses,
	}}, capture.roundTrip(t, func(*http.Request) *http.Response {
		return selectedResponsesFixture(true, false, "0")
	}))
	w, err := appOfficialDispatchResponses(d, "official-responses-zero",
		`{"model":"build","input":"synthetic-official","stream":false,"reasoning":{"effort":"high"}}`)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body)
	}
	if !strings.Contains(w.Body.String(), "synthetic-answer") || strings.Contains(w.Body.String(), "thinking_not_observed") {
		t.Fatalf("explicit official zero was not delivered cleanly: %s", w.Body)
	}
	waitCompletionIdle(t, d.queue)
	if capture.only(t) == "" {
		t.Fatal("explicit official zero did not reach the upstream")
	}
}

// TestAdaptiveModelZeroReasoningNeverBlocks extends the central rule to every
// place the same model can be reached: a relay forwards the model's own zero, so
// a streak is not evidence that the relay swallowed the request.
func TestAdaptiveModelZeroReasoningNeverBlocks(t *testing.T) {
	const relayBase = "https://relay-a.example/v1"
	for _, tc := range []struct {
		name   string
		target thinkingTarget
	}{
		{"official newer model", thinkingTarget{id: "official", baseURL: appOfficialBase, upstream: "gpt-6.3-astra", protocol: protocol.OpenAIResponses}},
		{"chat relay", thinkingTarget{id: "relay-a", baseURL: relayBase, upstream: "gpt-6.2-sol"}},
		{"chat relay with channel", thinkingTarget{id: "relay-a", baseURL: relayBase, upstream: "channel/gpt-6.2-sol"}},
		{"responses relay with channel", thinkingTarget{id: "relay-a", baseURL: relayBase, upstream: "channel/gpt-6.2-sol", protocol: protocol.OpenAIResponses}},
		{"responses relay with hyphenated version", thinkingTarget{id: "relay-a", baseURL: relayBase, upstream: "channel/gpt-6-1-sol", protocol: protocol.OpenAIResponses}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := &appOfficialCapture{}
			d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{tc.target}, capture.roundTrip(t, func(*http.Request) *http.Response {
				return selectedResponsesFixture(tc.target.protocol == protocol.OpenAIResponses, false, "0")
			}))
			d.reasoningCarry = testReasoningCarryStore(t)
			for turn := 1; turn <= 5; turn++ {
				w, err := thinkingDispatch(d, "adaptive-zero", officialTableZeroBody)
				if err != nil || w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "synthetic-answer") {
					t.Fatalf("turn %d: status=%d err=%v body=%s", turn, w.Code, err, w.Body)
				}
				waitCompletionIdle(t, d.queue)
			}
			capture.mu.Lock()
			defer capture.mu.Unlock()
			if len(capture.bodies) != 5 {
				t.Fatalf("sent %d requests, want 5", len(capture.bodies))
			}
		})
	}
}

// TestNonOfficialThinkingBlockExpiresAndNamesRecovery keeps the proxy behavior:
// three normal zero-reasoning turns still stop a non-official target, but the
// learned block now carries an expiry and a client-visible recovery hint, and
// expires without restarting Core.
func TestNonOfficialThinkingBlockExpiresAndNamesRecovery(t *testing.T) {
	start := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{at: start}
	capture := &appOfficialCapture{}
	d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{{
		id: "proxy", baseURL: "https://proxy.example/v1", upstream: "vendor/fake",
	}}, capture.roundTrip(t, func(*http.Request) *http.Response {
		return selectedResponsesFixture(false, false, "0")
	}), func(s *seams) { s.now = clock.now })
	body := `{"model":"build","messages":[{"role":"user","content":"synthetic-proxy"}],"stream":false,"reasoning_effort":"high"}`

	for turn := 1; turn <= 2; turn++ {
		w, err := thinkingDispatch(d, "proxy-zero", body)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("priming turn %d: status=%d err=%v body=%s", turn, w.Code, err, w.Body)
		}
		waitCompletionIdle(t, d.queue)
	}
	w, _ := thinkingDispatch(d, "proxy-zero", body)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "thinking_not_observed") {
		t.Fatalf("third zero status=%d body=%s, want the existing 502 detection", w.Code, w.Body)
	}
	waitCompletionIdle(t, d.queue)

	blocked, _ := thinkingDispatch(d, "proxy-zero", body)
	until := start.Add(10 * time.Minute).UTC().Format(time.RFC3339)
	for _, want := range []string{"thinking_unsupported", "proxy.example", until, "restart Sluice Core"} {
		if !strings.Contains(blocked.Body.String(), want) {
			t.Fatalf("blocked response %q lacks %q", blocked.Body, want)
		}
	}
	capture.mu.Lock()
	sends := len(capture.bodies)
	capture.mu.Unlock()
	if sends != 3 {
		t.Fatalf("blocked request sent upstream: %d sends, want 3", sends)
	}

	clock.set(start.Add(10 * time.Minute))
	recovered, err := thinkingDispatch(d, "proxy-zero", body)
	if err != nil || recovered.Code != http.StatusOK || !strings.Contains(recovered.Body.String(), "synthetic-answer") {
		t.Fatalf("expired block did not recover: status=%d err=%v body=%s", recovered.Code, err, recovered.Body)
	}
	waitCompletionIdle(t, d.queue)
	capture.mu.Lock()
	sends = len(capture.bodies)
	capture.mu.Unlock()
	if sends != 4 {
		t.Fatalf("recovered request sent %d times, want 4", sends)
	}
}
