package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/session"
)

func c7Await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("C7 synchronization timed out")
		var zero T
		return zero
	}
}

func TestC7LiveThinkingUsesPinnedModelInCurrentConfig(t *testing.T) {
	t.Skip("rewritten in Task 11: pins replace selections")
	d, runtime, _, path, _ := c2MutationCompositionFull(t)
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	doc.Models[0].Thinking, doc.Models[1].Thinking = "high", "off"
	doc.Links[0].Thinking = map[string]string{"large": "low"}
	put := func(selections map[string]string) {
		t.Helper()
		_ = selections
		if _, err := api.Put(context.Background(), control.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
			t.Fatal(err)
		}
	}
	begin := func(role, provider, model, level string) *session.RequestSelection {
		t.Helper()
		req, err := gateway.ValidateRequest([]byte(`{"model":"build","messages":[{"role":"` + role + `","content":"x"}],"reasoning_effort":"inbound"}`))
		if err != nil {
			t.Fatal(err)
		}
		sel, _, err := d.router.Begin(context.Background(), "build", strings.Repeat("b", 64), req, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if sel.Route.ProviderID != provider || sel.Route.ModelID != model || sel.Route.Thinking != level {
			t.Fatalf("wrong live/pinned thinking: %+v", sel.Route)
		}
		return sel
	}
	put(nil)
	first := begin("user", "fake", "large", "low")
	frozen := string(first.Body)
	other := doc.Providers[0]
	other.ID = "other"
	doc.Providers = append(doc.Providers, other)
	doc.Links[0].Providers = append(doc.Links[0].Providers, "other")
	doc.Links[0].Model = "small"
	doc.Models[0].Thinking = "max"
	doc.Links[0].Thinking = nil
	put(map[string]string{"build": "other"})
	if first.Route.Thinking != "low" || string(first.Body) != frozen {
		t.Fatal("inflight frozen body changed")
	}
	d.router.End(first, time.Now(), nil, false)
	continued := begin("assistant", "fake", "large", "max")
	var body map[string]json.RawMessage
	_ = json.Unmarshal(continued.Body, &body)
	if string(body["reasoning_effort"]) != `"max"` {
		t.Fatal("pinned route did not assemble new global thinking", string(continued.Body))
	}
	d.router.End(continued, time.Now(), nil, false)
	doc.Links[0].Thinking = map[string]string{"large": "follow"}
	put(nil)
	continued = begin("assistant", "fake", "large", "follow")
	body = nil
	_ = json.Unmarshal(continued.Body, &body)
	if string(body["reasoning_effort"]) != `"inbound"` || body["thinking"] != nil {
		t.Fatal("explicit follow inherited global/current model thinking", string(continued.Body))
	}
	d.router.End(continued, time.Now(), nil, false)
	next := begin("user", "other", "small", "off")
	d.router.End(next, time.Now(), nil, false)
	// The preserved standalone model endpoint keeps the selection and all thinking.
	if _, err := api.SwitchModel(context.Background(), "build", "large"); err != nil {
		t.Fatal(err)
	}
	next = begin("user", "other", "large", "follow")
	d.router.End(next, time.Now(), nil, false)
}
