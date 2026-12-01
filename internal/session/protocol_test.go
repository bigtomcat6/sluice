package session

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

// protocolSessionDoc keeps the v6 fixture typed and explicit: every provider
// declares its real protocol, and the link offers both candidates for the
// same public model.
func protocolSessionDoc(overrides map[string]protocol.ID) credentials.RouterDocument {
	d := c2Document()
	d.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	d.Links[0].Attempts = 2
	// c2Document carries a Chat endpoint overlay. Native client protocols must
	// be audited without a Chat-only body field forcing an early rejection.
	d.Links[0].Body = nil
	for i := range d.Providers {
		if id, ok := overrides[d.Providers[i].ID]; ok {
			d.Providers[i].Protocol = id
		}
	}
	return d
}

func protocolNativeRequest(t *testing.T, rc configured.RequestContext, body string) gateway.ValidatedRequest {
	t.Helper()
	request, err := gateway.ValidateNativeRequest(rc, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func geminiRequest(t *testing.T, stream bool, contents string) gateway.ValidatedRequest {
	t.Helper()
	return protocolNativeRequest(t, configured.RequestContext{EndpointID: "build", Resource: string(protocol.Gemini), Protocol: protocol.Gemini, Stream: stream}, `{"contents":`+contents+`}`)
}

func beginProtocol(t *testing.T, h *configHarness, hash string, request gateway.ValidatedRequest) *RequestSelection {
	t.Helper()
	sel, key, err := h.r.Begin(context.Background(), "build", hash, request, h.now)
	if err != nil {
		t.Fatal(err)
	}
	if key != "fake-"+sel.Route.ProviderID {
		t.Fatalf("credential = %q for route %s", key, sel.Route.ProviderID)
	}
	return sel
}

func TestProtocolSessionFreezeAndContinuation(t *testing.T) {
	h := newConfigHarness(t, protocolSessionDoc(map[string]protocol.ID{"b": protocol.OpenAIResponses}))
	hash := strings.Repeat("a", 64)

	first := geminiRequest(t, false, `[{"role":"user","parts":[{"text":"hello"}]}]`)
	sel := beginProtocol(t, h, hash, first)
	if sel.ClientProtocol != protocol.Gemini || sel.SessionHMAC != hash || sel.Route.ProviderID != "a" || sel.TurnKind != "new_turn" {
		t.Fatalf("admission: protocol=%q hash=%q route=%s turn=%q", sel.ClientProtocol, sel.SessionHMAC, sel.Route.ProviderID, sel.TurnKind)
	}
	firstLease, key, err := h.r.BeginAttempt(context.Background(), sel, "a")
	if err != nil || key != "fake-a" || firstLease.Stream {
		t.Fatalf("first attempt: key=%q lease=%+v err=%v", key, firstLease, err)
	}
	firstLease.End()

	// Every later candidate is rebuilt from the frozen original, never from the
	// first candidate's target body.
	sel.Body = json.RawMessage(`{"model":"tampered"}`)
	first.Stream = true
	first.Body = json.RawMessage(`{"model":"tampered"}`)
	secondLease, key, err := h.r.BeginAttempt(context.Background(), sel, "b")
	if err != nil || key != "fake-b" || secondLease.Stream || secondLease.Route.API != "openai-responses" {
		t.Fatalf("second attempt: key=%q lease=%+v err=%v", key, secondLease, err)
	}
	var rebuilt map[string]json.RawMessage
	if json.Unmarshal(secondLease.Body, &rebuilt) != nil || string(rebuilt["model"]) != `"b-one"` {
		t.Fatalf("second candidate not rebuilt from original: %s", secondLease.Body)
	}
	secondLease.End()
	h.r.End(sel, h.now, nil, false)

	// A different client protocol in the same session keeps the same session
	// identity and the same routing authority.
	cross := protocolNativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, `{"model":"router","input":"next"}`)
	crossSel := beginProtocol(t, h, hash, cross)
	if crossSel.ClientProtocol != protocol.OpenAIResponses || crossSel.SessionHMAC != hash || crossSel.Route.ProviderID != "a" {
		t.Fatalf("cross protocol: protocol=%q hash=%q route=%s", crossSel.ClientProtocol, crossSel.SessionHMAC, crossSel.Route.ProviderID)
	}
	h.r.End(crossSel, h.now, nil, false)

	mixed := geminiRequest(t, false, `[{"role":"model","parts":[{"functionCall":{"name":"f","args":{}}}]},`+
		`{"role":"user","parts":[{"text":"next"},{"functionResponse":{"name":"f","response":{"ok":true}}}]}]`)
	mixedSel := beginProtocol(t, h, hash, mixed)
	if mixedSel.TurnKind != "new_turn" || mixedSel.ClientProtocol != protocol.Gemini || mixedSel.Route.ProviderID != "a" {
		t.Fatalf("mixed turn: turn=%q protocol=%q route=%s", mixedSel.TurnKind, mixedSel.ClientProtocol, mixedSel.Route.ProviderID)
	}
	h.r.End(mixedSel, h.now, nil, false)

	if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
		t.Fatal(err)
	}
	toolOnly := geminiRequest(t, false, `[{"role":"model","parts":[{"functionCall":{"name":"f","args":{"x":1}}}]},{"role":"user","parts":[{"functionResponse":{"name":"f","response":{"ok":true}}}]}]`)
	continuation := beginProtocol(t, h, hash, toolOnly)
	if continuation.TurnKind != "continuation" || continuation.Decision != "turn_continuation" ||
		continuation.Route.ProviderID != "a" || continuation.ClientProtocol != protocol.Gemini {
		t.Fatalf("continuation: turn=%q decision=%q route=%s protocol=%q", continuation.TurnKind, continuation.Decision, continuation.Route.ProviderID, continuation.ClientProtocol)
	}
	h.r.End(continuation, h.now, nil, false)

	// A pin or TTL change only affects later admissions; the established
	// continuation still starts at its bound provider.
	h.now = h.now.Add(301 * time.Second)
	expired := beginProtocol(t, h, hash, toolOnly)
	if expired.Decision != "cache_expired" || expired.Route.ProviderID != "b" || expired.ClientProtocol != protocol.Gemini {
		t.Fatalf("expired continuation: decision=%q route=%s protocol=%q", expired.Decision, expired.Route.ProviderID, expired.ClientProtocol)
	}
	h.r.End(expired, h.now, nil, false)
}

func TestProtocolSessionLocalFailure(t *testing.T) {
	forcedTools := hotRaw(t, `{"model":"router","messages":[{"role":"user","content":"x"}],`+
		`"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}}}}],`+
		`"tool_choice":{"type":"function","function":{"name":"f"}}}`)
	hash := strings.Repeat("a", 64)

	t.Run("later candidate cannot convert", func(t *testing.T) {
		h := newConfigHarness(t, protocolSessionDoc(map[string]protocol.ID{"b": protocol.Ollama}))
		sel := beginProtocol(t, h, hash, forcedTools)
		if sel.ClientProtocol != "" && sel.ClientProtocol != protocol.OpenAIChat {
			t.Fatalf("client protocol = %q", sel.ClientProtocol)
		}
		lease, _, err := h.r.BeginAttempt(context.Background(), sel, "a")
		if err != nil {
			t.Fatal(err)
		}
		if h.r.runtime.accountCounter("a").Load() != 1 {
			t.Fatal("first attempt was not counted")
		}
		if _, _, err := h.r.BeginAttempt(context.Background(), sel, "b"); err == nil {
			t.Fatal("unconvertible candidate was admitted")
		}
		attempts, err := h.st.ReadAttempts(context.Background(), sel.RequestID)
		if err != nil || len(attempts) != 1 || attempts[0].Provider != "a" {
			t.Fatalf("attempt rows=%+v err=%v", attempts, err)
		}
		if h.r.runtime.accountCounter("b").Load() != 0 || sel.failover.next != 1 {
			t.Fatalf("failed candidate changed send budget: b=%d next=%d", h.r.runtime.accountCounter("b").Load(), sel.failover.next)
		}
		lease.End()
		h.r.End(sel, h.now, nil, true)
	})

	for _, tc := range []struct {
		name   string
		change func(*credentials.RouterProvider)
	}{
		{"protocol", func(p *credentials.RouterProvider) { p.Protocol = protocol.OpenAIResponses }},
		{"base url", func(p *credentials.RouterProvider) { p.BaseURL = "https://changed.invalid/v1" }},
		{"credential key", func(p *credentials.RouterProvider) { p.Auth.Key = "rotated-key" }},
		{"wire model", func(p *credentials.RouterProvider) { p.Models[0].Upstream = "changed-upstream" }},
	} {
		t.Run("same target fence "+tc.name, func(t *testing.T) {
			h := newConfigHarness(t, protocolSessionDoc(nil))
			sel := beginProtocol(t, h, hash, forcedTools)
			lease, _, err := h.r.BeginAttempt(context.Background(), sel, "a")
			if err != nil {
				t.Fatal(err)
			}
			defer lease.End()
			doc := protocolSessionDoc(nil)
			tc.change(&doc.Providers[1])
			h.update(t, doc)
			_, _, err = h.r.BeginAttempt(context.Background(), sel, "b")
			hotCode(t, err, CodeConfigConflict)
			if h.r.runtime.accountCounter("b").Load() != 0 {
				t.Fatal("fenced target consumed an attempt")
			}
			h.r.End(sel, h.now, nil, true)
		})
	}
}

func TestProtocolSessionStreamFreeze(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "generate", true: "stream"}[stream], func(t *testing.T) {
			h := newConfigHarness(t, protocolSessionDoc(map[string]protocol.ID{"b": protocol.OpenAIResponses}))
			hash := strings.Repeat("a", 64)
			request := geminiRequest(t, stream, `[{"role":"user","parts":[{"text":"hello"}]}]`)
			if request.Stream != stream {
				t.Fatalf("validated stream = %v", request.Stream)
			}
			sel := beginProtocol(t, h, hash, request)
			if sel.ClientProtocol != protocol.Gemini {
				t.Fatalf("client protocol = %q", sel.ClientProtocol)
			}
			// A caller-side mutation cannot reach the frozen original copy.
			request.Stream = !stream
			request.Body = json.RawMessage(`{"model":"tampered"}`)
			first, _, err := h.r.BeginAttempt(context.Background(), sel, "a")
			if err != nil || first.Stream != stream || first.Route.API != "openai-compatible" {
				t.Fatalf("first lease=%+v err=%v", first, err)
			}
			first.End()
			// The next candidate uses a different target protocol after the
			// first send. Its target default must not change the frozen mode.
			sel.Body = json.RawMessage(`{"model":"tampered"}`)
			second, _, err := h.r.BeginAttempt(context.Background(), sel, "b")
			if err != nil || second.Stream != stream || second.Route.API != "openai-responses" {
				t.Fatalf("second lease=%+v err=%v", second, err)
			}
			var body map[string]json.RawMessage
			if json.Unmarshal(second.Body, &body) != nil || string(body["model"]) != `"b-one"` {
				t.Fatalf("second target body: %s", second.Body)
			}
			if raw, ok := body["stream"]; ok && string(raw) != map[bool]string{false: "false", true: "true"}[stream] {
				t.Fatalf("stream body = %s want %v", raw, stream)
			}
			second.End()
			h.r.End(sel, h.now, nil, true)
		})
	}
}
