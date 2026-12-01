package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
)

// Chat response content arrays carrying only text/thinking parts are scoped
// inbound compatibility: they are rewritten to the canonical string fields
// before shape validation, restoration, timing and forwarding.

func chatInboundPartsText(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		t.Fatalf("value is not a string: %s", raw)
	}
	return text
}

func TestChatInboundPartsNonStreamNormalizesAndKeepsStrings(t *testing.T) {
	body := []byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"wire","choices":[{"index":0,` +
		`"message":{"role":"assistant","content":[` +
		`{"type":"thinking","closed":true,"signature":"synthetic-signature","thinking":[{"type":"text","text":"plan "},{"type":"text","text":"carefully"}]},` +
		`{"type":"text","text":"answer "},{"type":"text","text":"now"}]},"finish_reason":"stop"}]}`)
	result, rec := relayOK(t, jsonResponse(body), "", testRequestID, false)
	if result.FirstSemanticAt == nil {
		t.Fatal("normalized text must record the semantic instant")
	}
	out := rec.Body.Bytes()
	for _, dropped := range [][]byte{[]byte(`"thinking"`), []byte(`"type":"text"`), []byte(`"closed"`), []byte(`"signature"`)} {
		if bytes.Contains(out, dropped) {
			t.Fatalf("normalized content array leaked %s downstream: %s", dropped, out)
		}
	}
	var decoded struct {
		Choices []struct {
			Message map[string]json.RawMessage `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("decode relayed body: %v", err)
	}
	message := decoded.Choices[0].Message
	if got := chatInboundPartsText(t, message["content"]); got != "answer now" {
		t.Fatalf("content = %q, want joined text parts", got)
	}
	if got := chatInboundPartsText(t, message["reasoning_content"]); got != "plan carefully" {
		t.Fatalf("reasoning_content = %q, want joined thinking parts", got)
	}

	plain := []byte(`{ "id":"chatcmpl-2", "choices" : [{"index":0,"message":{"role":"assistant","content":"kept","reasoning":"original alias"},"finish_reason":"stop"}] }`)
	_, plainRec := relayOK(t, jsonResponse(plain), "", testRequestID, false)
	if !bytes.Equal(plainRec.Body.Bytes(), plain) {
		t.Fatalf("a string-only body changed bytes:\n got %q\nwant %q", plainRec.Body.Bytes(), plain)
	}
}

func TestChatInboundPartsStreamNormalizesAndKeepsOtherFrames(t *testing.T) {
	role := []byte("data: { \"id\":\"chunk\",\"model\":\"wire\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}] }\n\n")
	first := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":[{\"type\":\"thinking\",\"closed\":true,\"signature\":\"synthetic-signature\",\"thinking\":[{\"type\":\"text\",\"text\":\"t1\"}]}]},\"finish_reason\":null}]}\n\n")
	second := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":[{\"type\":\"thinking\",\"closed\":true,\"thinking\":[{\"type\":\"text\",\"text\":\"t2\"}]},{\"type\":\"text\",\"text\":\"a\"}]},\"finish_reason\":null}]}\n\n")
	// This frame already has the canonical string shape and unusual whitespace:
	// the relay must forward its bytes exactly, without re-encoding it.
	plain := []byte("data: { \"choices\" : [ {\"index\":0,\"delta\":{\"content\":\"b\"},\"finish_reason\":null} ] }\n\n")
	wire := bytes.Join([][]byte{role, first, second, plain, []byte("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")}, nil)

	result, rec := relayOK(t, sseResponse(wire), "", testRequestID, true)
	if result.FirstSemanticAt == nil {
		t.Fatal("normalized thinking must record the semantic instant")
	}
	if result.FirstTextAt == nil {
		t.Fatal("normalized text must record the first-text instant")
	}
	if !bytes.HasPrefix(rec.Body.Bytes(), role) || !bytes.Contains(rec.Body.Bytes(), plain) {
		t.Fatalf("an unchanged frame was re-encoded:\n%s", rec.Body.Bytes())
	}
	var thinking, texts []string
	for _, delta := range deltaObjects(t, rec.Body.Bytes()) {
		if raw, ok := delta["reasoning_content"]; ok {
			thinking = append(thinking, chatInboundPartsText(t, raw))
		}
		if raw, ok := delta["content"]; ok {
			texts = append(texts, chatInboundPartsText(t, raw))
		}
	}
	if strings.Join(thinking, ",") != "t1,t2" || strings.Join(texts, ",") != "a,b" {
		t.Fatalf("thinking=%v texts=%v, want the parts in order", thinking, texts)
	}
}

func TestChatInboundPartsUsesConfiguredReasoningAlias(t *testing.T) {
	wire := []byte("data: {\"id\":\"chunk\",\"model\":\"wire\",\"choices\":[{\"index\":0,\"delta\":{\"content\":[{\"type\":\"thinking\",\"thinking\":[{\"type\":\"text\",\"text\":\"why\"}]}]},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	result, rec := relayOK(t, sseResponse(wire), "reasoning", testRequestID, true)
	if result.FirstSemanticAt == nil {
		t.Fatal("thinking on the configured alias must record the semantic instant")
	}
	out := rec.Body.Bytes()
	if bytes.Contains(out, []byte(`"reasoning":`)) {
		t.Fatal("configured reasoning alias leaked downstream")
	}
	if !bytes.Contains(out, []byte(`"reasoning_content":"why"`)) {
		t.Fatalf("thinking was not mapped through the configured alias: %s", out)
	}
}

func TestChatInboundPartsConfiguredAliasReasoning(t *testing.T) {
	streamBody := func(delta string) []byte {
		return []byte("data: {\"id\":\"chunk\",\"model\":\"wire\",\"choices\":[{\"index\":0,\"delta\":" + delta + ",\"finish_reason\":null}]}\n\n" +
			"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}
	for _, tc := range []struct {
		name  string
		delta string
		want  string
	}{
		{
			name:  "equal existing alias is emitted once",
			delta: `{"thinking":"thought","content":[{"type":"thinking","thinking":[{"type":"text","text":"thought"}]},{"type":"text","text":"answer"}]}`,
			want:  "thought",
		},
		{
			name:  "null existing alias is filled",
			delta: `{"thinking":null,"content":[{"type":"thinking","thinking":[{"type":"text","text":"thought"}]}]}`,
			want:  "thought",
		},
		{
			name:  "empty existing alias is filled",
			delta: `{"thinking":"","content":[{"type":"thinking","thinking":"thought"}]}`,
			want:  "thought",
		},
		{
			name:  "text-only parts leave the existing alias alone",
			delta: `{"thinking":"keep","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}`,
			want:  "keep",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, rec := relayOK(t, sseResponse(streamBody(tc.delta)), "thinking", testRequestID, true)
			var got string
			for _, delta := range deltaObjects(t, rec.Body.Bytes()) {
				if raw, ok := delta["reasoning_content"]; ok {
					got = chatInboundPartsText(t, raw)
				}
				if _, leaked := delta["thinking"]; leaked {
					t.Fatalf("configured alias leaked downstream: %s", rec.Body.Bytes())
				}
			}
			if got != tc.want {
				t.Fatalf("reasoning_content = %q, want %q; body=%s", got, tc.want, rec.Body.Bytes())
			}
		})
	}

	for _, tc := range []struct {
		name  string
		delta string
	}{
		{
			name:  "differing existing alias is a collision",
			delta: `{"thinking":"different","content":[{"type":"thinking","thinking":[{"type":"text","text":"thought"}]}]}`,
		},
		{
			name:  "two fields still collide when one is empty",
			delta: `{"reasoning":"","thinking":"thought","content":[{"type":"thinking","thinking":"thought"}]}`,
		},
		{
			name:  "non-string existing alias is a collision",
			delta: `{"thinking":42,"content":[{"type":"thinking","thinking":[{"type":"text","text":"thought"}]}]}`,
		},
		{
			name:  "canonical reasoning and the alias are a collision",
			delta: `{"reasoning":"same","thinking":"same","content":[{"type":"thinking","thinking":[{"type":"text","text":"same"}]}]}`,
		},
		{
			name:  "configured mapping still rejects a present null local field",
			delta: `{"reasoning_content":null,"thinking":"same","content":[{"type":"thinking","thinking":[{"type":"text","text":"same"}]}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, rec, err := relayPrivacy(t, streamBody(tc.delta), true, relayOpts("thinking", testRequestID, true))
			if err == nil {
				t.Fatal("collision was accepted")
			}
			if rec.Code == http.StatusOK || bytes.Contains(rec.Body.Bytes(), []byte("different")) || bytes.Contains(rec.Body.Bytes(), []byte("thought")) {
				t.Fatalf("collision leaked upstream content: status=%d body=%s", rec.Code, rec.Body.Bytes())
			}
		})
	}
}

func TestChatInboundPartsPrivacyRestoresAcrossParts(t *testing.T) {
	const (
		visible = "SYNTHETIC_INBOUND_VISIBLE_VALUE"
		hidden  = "SYNTHETIC_INBOUND_THINKING_VALUE"
	)
	fixture := newPrivacyWordFixture(t, visible, hidden)
	visibleReplacement := fixture.replacement[visible]
	hiddenReplacement := fixture.replacement[hidden]
	split := len(visibleReplacement) / 2
	hiddenSplit := len(hiddenReplacement) / 2
	content := []any{
		map[string]any{"type": "thinking", "thinking": []any{
			map[string]any{"type": "text", "text": hiddenReplacement[:hiddenSplit]},
			map[string]any{"type": "text", "text": hiddenReplacement[hiddenSplit:]},
		}},
		map[string]any{"type": "text", "text": visibleReplacement[:split]},
		map[string]any{"type": "text", "text": visibleReplacement[split:]},
	}
	message := map[string]any{"role": "assistant", "content": content, "reasoning": hiddenReplacement}
	payload := map[string]any{
		"id": "chatcmpl-1", "object": "chat.completion", "model": "wire",
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": "stop"}},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("build synthetic body: %v", err)
	}
	result, rec, relayErr := relayPrivacy(t, body, false, privacyRelayOpts("", testRequestID, false, fixture.restorer))
	if relayErr != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("privacy relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, relayErr)
	}
	var decoded struct {
		Choices []struct {
			Message map[string]json.RawMessage `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode relayed body: %v", err)
	}
	restored := decoded.Choices[0].Message
	if got := chatInboundPartsText(t, restored["content"]); got != visible {
		t.Fatalf("content = %q, want the restored value", got)
	}
	if got := chatInboundPartsText(t, restored["reasoning_content"]); got != hidden {
		t.Fatalf("reasoning_content = %q, want the restored value", got)
	}
	if result.PrivacyRestored[visibleReplacement] != 1 || result.PrivacyRestored[hiddenReplacement] != 1 {
		t.Fatalf("restored counts = %v", result.PrivacyRestored)
	}
}

func TestChatInboundPartsStreamAliasPrivacyAndTiming(t *testing.T) {
	const original = "SYNTHETIC_INBOUND_STREAM_THINKING_VALUE"
	fixture := newPrivacyWordFixture(t, original)
	replacement := fixture.replacement[original]
	split := len(replacement) / 2
	body := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
		`data: {"choices":[{"index":0,"delta":{"reasoning":"` + replacement + `","content":[{"type":"thinking","thinking":[` +
		`{"type":"text","text":"` + replacement[:split] + `"},{"type":"text","text":"` + replacement[split:] + `"}]}]}}]}` + "\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	result, rec, err := relayPrivacy(t, body, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("stream relay: terminal=%s err=%v", result.TerminalState, err)
	}
	if got := downstreamReasoning(t, rec.Body.Bytes()); got != original || strings.Contains(rec.Body.String(), replacement) {
		t.Fatalf("reasoning was not restored exactly once: %q", rec.Body.Bytes())
	}
	if result.FirstSemanticAt == nil || result.FirstTextAt != nil || result.PrivacyRestored[replacement] != 1 {
		t.Fatalf("reasoning was not counted as restored semantic output only: %+v", result)
	}
}

func TestChatInboundPartsStreamCrossProtocol(t *testing.T) {
	body := []byte(`data: {"id":"chunk","model":"wire","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"why"}]}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"why"}]},{"type":"text","text":"answer"}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`)
	opts := relayOpts("", testRequestID, true)
	opts.UpstreamProtocol, opts.ClientProtocol = protocol.OpenAIChat, protocol.Ollama
	result, rec, err := relayPrivacy(t, body, true, opts)
	if err != nil || result.TerminalState != TerminalCompleted || result.FirstSemanticAt == nil || result.FirstTextAt == nil {
		t.Fatalf("cross-protocol stream: terminal=%s err=%v", result.TerminalState, err)
	}
	if text, complete := decodeNativeClientStream(t, protocol.Ollama, rec.Body.Bytes()); text != "answer" || !complete {
		t.Fatalf("Ollama stream: text=%q complete=%t", text, complete)
	}
	if n := bytes.Count(rec.Body.Bytes(), []byte(`"thinking":"why"`)); n != 2 {
		t.Fatalf("wanted two identical thinking deltas, got %d: %s", n, rec.Body.Bytes())
	}
}

func TestChatInboundPartsTextOnlyAliasRestoration(t *testing.T) {
	const original = "SYNTHETIC_INBOUND_ALIAS_VALUE"
	fixture := newPrivacyWordFixture(t, original)
	replacement := fixture.replacement[original]
	box := `{"role":"assistant","reasoning":"` + replacement + `","content":[{"type":"text","text":"answer"}]}`
	for _, tc := range []struct {
		name   string
		body   string
		stream bool
	}{
		{name: "nonstream", body: `{"choices":[{"index":0,"message":` + box + `,"finish_reason":"stop"}]}`},
		{name: "stream", body: `data: {"choices":[{"index":0,"delta":` + box + `,"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n", stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, rec, err := relayPrivacy(t, []byte(tc.body), tc.stream, privacyRelayOpts("", testRequestID, tc.stream, fixture.restorer))
			if err != nil || result.TerminalState != TerminalCompleted {
				t.Fatalf("text-only alias relay failed: terminal=%s err=%v", result.TerminalState, err)
			}
			out := rec.Body.String()
			if strings.Contains(out, replacement) || !strings.Contains(out, `"reasoning_content":"`+original+`"`) || result.PrivacyRestored[replacement] != 1 {
				t.Fatalf("reasoning alias was not restored exactly once: %s", out)
			}
		})
	}
}

func TestChatInboundPartsLegacyRefusalNonStream(t *testing.T) {
	body := []byte(`{"model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":[` +
		`{"type":"text","text":"Sorry: "},{"type":"refusal","refusal":"cannot do that"},{"type":"text","text":"."}]},"finish_reason":"stop"}]}`)
	opts := relayOpts("", testRequestID, false)
	opts.UpstreamProtocol, opts.ClientProtocol = protocol.OpenAIChat, protocol.Ollama
	result, rec, err := relayPrivacy(t, body, false, opts)
	if err != nil || result.TerminalState != TerminalCompleted || !strings.Contains(rec.Body.String(), `"content":"Sorry: cannot do that."`) {
		t.Errorf("native refusal array: terminal=%s err=%v body=%s", result.TerminalState, err, rec.Body.Bytes())
	}
	result, _, err = relayPrivacy(t, body, false, relayOpts("", testRequestID, false))
	if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch {
		t.Errorf("raw relay widened to refusal arrays: err=%v code=%s", err, result.ErrorCode)
	}
}

func TestChatInboundPartsStructuralCheckPrecedesChoiceExpansion(t *testing.T) {
	// Reach the depth limit before the choices member. A strict scan rejects
	// this early without allocating one RawMessage per choice.
	body := []byte(`{"meta":` + strings.Repeat("[", jsonstrict.MaxDepth) + "0" + strings.Repeat("]", jsonstrict.MaxDepth) +
		`,"choices":[` + strings.Repeat("null,", 4096) + `null]}`)
	allocations := testing.AllocsPerRun(1, func() {
		out, changed, err := protocol.NormalizeChatContentParts(body, false, "")
		if changed || err != nil || !bytes.Equal(out, body) {
			t.Fatalf("normalization concealed the original verifier failure: changed=%t err=%v", changed, err)
		}
	})
	if allocations >= 1024 {
		t.Errorf("preflight allocated %.0f objects before rejecting the over-depth document", allocations)
	}
	result, _, err := relayPrivacy(t, body, false, relayOpts("", testRequestID, false))
	if err == nil || result.ChatShape == nil || result.ChatShape.Reason != chatShapeReasonJSONDepthExceeded {
		t.Fatalf("expected original depth rejection; err=%v diagnostic=%+v", err, result.ChatShape)
	}
}

func TestChatInboundPartsRejectedBeforeCommit(t *testing.T) {
	const secret = "SYNTHETIC_INBOUND_REJECTED_URL"
	for _, tc := range []struct {
		name   string
		body   []byte
		stream bool
	}{
		{
			name:   "nonstream",
			stream: false,
			body: []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":[` +
				`{"type":"image_url","image_url":{"url":"https://example.invalid/` + secret + `"}}]},"finish_reason":"stop"}]}`),
		},
		{
			name:   "stream",
			stream: true,
			body: []byte(`data: {"choices":[{"index":0,"delta":{"content":[` +
				`{"type":"image_url","image_url":{"url":"https://example.invalid/` + secret + `"}}]},"finish_reason":null}]}` + "\n\n"),
		},
		{
			name: "invalid JSON whitespace is not normalized away",
			body: []byte("\u00a0" + `{"choices":[{"index":0,"message":{"role":"assistant","content":[` +
				`{"type":"text","text":"` + secret + `"}]},"finish_reason":"stop"}]}`),
		},
		{
			name:   "invalid JSON whitespace is not a blank SSE frame",
			stream: true,
			body:   []byte("data: \u00a0\n\ndata: [DONE]\n\n"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, rec, err := relayPrivacy(t, tc.body, tc.stream, relayOpts("", testRequestID, tc.stream))
			if err == nil {
				t.Fatal("invalid response was accepted")
			}
			if rec.Code != 502 || bytes.Contains(rec.Body.Bytes(), []byte(secret)) || bytes.Contains(rec.Body.Bytes(), []byte("[DONE]")) {
				t.Fatalf("rejection leaked upstream content: status=%d body=%s", rec.Code, rec.Body.Bytes())
			}
		})
	}
}

// A normalized body is re-encoded, and Go's JSON encoder expands U+2028 into
// its six-byte escape. A body under the upstream bound must not cross it here.
func TestChatInboundPartsNormalizedBodyLimit(t *testing.T) {
	content := strings.Repeat("\u2028", int(MaxNonStreamResponseBytes/6)+1)
	body := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"` + content + `"}]},"finish_reason":"stop"}]}`)
	if int64(len(body)) > MaxNonStreamResponseBytes {
		t.Fatalf("test body is %d bytes, above the upstream bound", len(body))
	}
	result, _, err := relayPrivacy(t, body, false, relayOpts("", testRequestID, false))
	if err == nil || result.ErrorCode != CodeResponseTooLarge {
		t.Fatalf("normalized body limit: error=%v code=%q, want %s", err, result.ErrorCode, CodeResponseTooLarge)
	}
}

func TestChatInboundPartsNormalizedStreamAliasLimit(t *testing.T) {
	thinking := strings.Repeat("<", MaxSSEEventBytes/6+1)
	body := []byte(`data: {"choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":"` + thinking + `"}]}}]}` + "\n\ndata: [DONE]\n\n")
	result, _, err := relayPrivacy(t, body, true, relayOpts("thinking", testRequestID, true))
	if err == nil || result.ErrorCode != CodeSSEEventTooLarge {
		t.Fatalf("mapped frame limit: error=%v code=%q, want %s", err, result.ErrorCode, CodeSSEEventTooLarge)
	}
}

func TestChatInboundPartsReasoningCollisionRejected(t *testing.T) {
	body := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"one",` +
		`"content":[{"type":"thinking","thinking":[{"type":"text","text":"two"}]}]},"finish_reason":"stop"}]}`)
	_, rec, err := relayPrivacy(t, body, false, relayOpts("", testRequestID, false))
	if err == nil {
		t.Fatal("conflicting thinking and reasoning text was accepted")
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("one")) || bytes.Contains(rec.Body.Bytes(), []byte("two")) {
		t.Fatalf("rejection leaked reasoning content: %s", rec.Body.Bytes())
	}
}
