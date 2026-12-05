package session

import (
	"context"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
)

// multiWireDoc returns the established two-provider fixture with one declared
// additional protocol on both accounts.
func multiWireDoc(primary, additional protocol.ID) credentials.RouterDocument {
	d := protocolSessionDoc(nil)
	for i := range d.Providers {
		d.Providers[i].Protocol = primary
		d.Providers[i].AdditionalProtocols = []protocol.ID{additional}
	}
	return d
}

func responsesRequest(t *testing.T, body string) gateway.ValidatedRequest {
	t.Helper()
	return protocolNativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, body)
}

func TestMultiProtocolAdmissionFreezesInboundWire(t *testing.T) {
	h := newConfigHarness(t, multiWireDoc(protocol.OpenAIChat, protocol.OpenAIResponses))
	sel := beginProtocol(t, h, strings.Repeat("a", 64), responsesRequest(t, `{"model":"m1","input":"hello"}`))
	if sel.Route.API != "openai-responses" {
		t.Fatalf("admission wire = %q, want openai-responses", sel.Route.API)
	}
	if sel.Route.PreferredProtocol != protocol.OpenAIChat {
		t.Fatalf("preferred = %q", sel.Route.PreferredProtocol)
	}
	for _, target := range sel.FailoverTargets() {
		wire, ok := sel.failover.frozenWire(wireKey(target.Provider, target.Model))
		if !ok || wire != protocol.OpenAIResponses {
			t.Fatalf("target %+v wire = %q recorded=%v", target, wire, ok)
		}
	}
	lease, key, err := h.r.BeginAttempt(context.Background(), sel, "a")
	if err != nil || key != "fake-a" {
		t.Fatalf("attempt: key=%q err=%v", key, err)
	}
	if lease.Route.API != "openai-responses" || lease.Route.PreferredProtocol != protocol.OpenAIChat {
		t.Fatalf("lease route = %+v", lease.Route)
	}
	lease.End()
	h.r.End(sel, h.now, nil, false)
}

func TestMultiProtocolAdmissionHonorsResponsesOnlyModel(t *testing.T) {
	doc := multiWireDoc(protocol.OpenAIChat, protocol.OpenAIResponses)
	required := true
	doc.Providers[0].Models[0].ResponsesOnly = &required
	h := newConfigHarness(t, doc)
	request := protocolNativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIChat}, `{"model":"m1","messages":[{"role":"user","content":"hello"}]}`)
	sel := beginProtocol(t, h, strings.Repeat("c", 64), request)
	if sel.Route.ProviderID != "a" || sel.Route.API != "openai-responses" {
		t.Fatalf("admission route = %s/%q, want a/openai-responses", sel.Route.ProviderID, sel.Route.API)
	}
	if wire, ok := sel.failover.frozenWire(wireKey("b", "m1")); !ok || wire != protocol.OpenAIChat {
		t.Fatalf("sibling wire = %q recorded=%v, want chat", wire, ok)
	}
	lease, _, err := h.r.BeginAttempt(context.Background(), sel, "a")
	if err != nil {
		t.Fatal(err)
	}
	if lease.Route.API != "openai-responses" {
		t.Fatalf("lease wire = %q, want responses", lease.Route.API)
	}
	lease.End()
	h.r.End(sel, h.now, nil, false)
}

func TestMultiProtocolAdmissionPrefersInboundChat(t *testing.T) {
	h := newConfigHarness(t, multiWireDoc(protocol.OpenAIResponses, protocol.OpenAIChat))
	request := protocolNativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIChat}, `{"model":"m1","messages":[{"role":"user","content":"hello"}]}`)
	sel := beginProtocol(t, h, strings.Repeat("b", 64), request)
	if sel.Route.API != "openai-compatible" {
		t.Fatalf("admission wire = %q, want chat", sel.Route.API)
	}
	lease, _, err := h.r.BeginAttempt(context.Background(), sel, "a")
	if err != nil {
		t.Fatal(err)
	}
	if lease.Route.API != "openai-compatible" {
		t.Fatalf("lease wire = %q, want chat", lease.Route.API)
	}
	lease.End()
	h.r.End(sel, h.now, nil, false)
}
