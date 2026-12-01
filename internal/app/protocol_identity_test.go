package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/modelcatalog"
	"sluice/internal/opendesign"
	"sluice/internal/protocol"
)

func protocolCatalogCode(t *testing.T, err error) string {
	t.Helper()
	var fixed *control.ConfigError
	if !errors.As(err, &fixed) || fixed == nil {
		t.Fatalf("missing fixed catalog error: %v", err)
	}
	return fixed.Code
}

// TestProtocolIdentityInvalidation proves a protocol-only edit is an inference
// identity change everywhere configuration already owns an identity: the
// persistent quota binding is retired before the commit, the frozen route and
// health configuration acquire the new protocol, and a late cached quota result
// cannot survive the commit.
func TestProtocolIdentityInvalidation(t *testing.T) {
	f := newQuotaAuthFixture(t, nil)
	ctx := context.Background()
	bound := f.bind(t)

	oldView := f.runtime.Load()
	oldSpec, ok := oldView.Graph().Provider("od")
	if !ok {
		t.Fatal("fixture provider missing")
	}
	oldRoute, err := oldView.Graph().RouteModel("build", "od", "large")
	if err != nil {
		t.Fatal(err)
	}
	oldHealth := providerHealthConfig(oldSpec)
	oldFingerprint, err := f.coordinator.providerFingerprint(ctx, oldSpec)
	if err != nil {
		t.Fatal(err)
	}

	var beforeCommit opendesign.AuthState
	f.setBeforePut(func() { beforeCommit = f.status(t) })
	f.put(t, func(doc *credentials.RouterDocument) {
		doc.Providers[0].Protocol = protocol.OpenAIResponses
	})
	if beforeCommit.Status != opendesign.AuthStatusNone || beforeCommit.BindingRevision != "" {
		t.Fatalf("binding was still usable at commit time: %+v", beforeCommit)
	}

	after := f.status(t)
	if after.Status != opendesign.AuthStatusNone || after.BindingRevision != "" || after.BindingRevision == bound.BindingRevision {
		t.Fatalf("protocol change preserved the old binding: %+v", after)
	}

	newView := f.runtime.Load()
	newSpec, ok := newView.Graph().Provider("od")
	if !ok {
		t.Fatal("updated provider missing")
	}
	if newSpec.API != "openai-responses" {
		t.Fatalf("protocol change did not publish the responses API: %+v", newSpec)
	}
	newRoute, err := newView.Graph().RouteModel("build", "od", "large")
	if err != nil {
		t.Fatal(err)
	}
	if configured.SameTarget(oldRoute, newRoute) {
		t.Fatal("protocol change kept the frozen target usable")
	}
	if newHealth := providerHealthConfig(newSpec); newHealth == oldHealth {
		t.Fatal("protocol change kept the old health identity")
	}
	newFingerprint, err := f.coordinator.providerFingerprint(ctx, newSpec)
	if err != nil {
		t.Fatal(err)
	}
	if newFingerprint == oldFingerprint {
		t.Fatal("protocol change kept the cached quota identity")
	}
}

// TestProtocolDiscoveryChatOnly keeps explicit provider discovery on the
// audited Chat path only. Every other protocol is rejected before any credential
// resolution or HTTP probe, including after a Chat cache was populated.
func TestProtocolDiscoveryChatOnly(t *testing.T) {
	f := newTask6ControlFixture(t)
	var probes, resolves atomic.Int32
	service := modelcatalog.NewService(modelcatalog.Dependencies{Transport: catalogRoundTrip(func(*http.Request) (*http.Response, error) {
		probes.Add(1)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"chat-only"}]}`))}, nil
	})})
	catalog := catalogForControl(f.runtime, service, func(context.Context, credentials.Ref) (string, error) {
		resolves.Add(1)
		return "synthetic", nil
	}, nil, "")

	if _, err := catalog.RefreshProvider(context.Background(), "p1"); err != nil {
		t.Fatalf("chat refresh: %v", err)
	}
	if probes.Load() == 0 || resolves.Load() == 0 {
		t.Fatalf("chat discovery did not run: probes=%d resolves=%d", probes.Load(), resolves.Load())
	}
	page, err := catalog.List(context.Background(), "p1", modelcatalog.PageQuery{})
	if err != nil || page.Total != 1 {
		t.Fatalf("chat list=%+v err=%v", page, err)
	}

	for _, id := range []protocol.ID{protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini, protocol.Ollama} {
		providers := append([]credentials.RouterProvider(nil), f.doc.Providers...)
		providers[0].Protocol = id
		if _, err := f.api.Put(context.Background(), control.ConfigUpdate{
			BaseRevision: f.runtime.Load().Revision(),
			Models:       f.doc.Models,
			Providers:    providers,
			Links:        f.doc.Links,
		}); err != nil {
			t.Fatalf("%s put: %v", id, err)
		}
		probeBaseline, resolveBaseline := probes.Load(), resolves.Load()
		if _, err := catalog.List(context.Background(), "p1", modelcatalog.PageQuery{}); protocolCatalogCode(t, err) != "catalog_unsupported" {
			t.Fatalf("%s list error=%v", id, err)
		}
		if _, err := catalog.RefreshProvider(context.Background(), "p1"); protocolCatalogCode(t, err) != "catalog_unsupported" {
			t.Fatalf("%s refresh error=%v", id, err)
		}
		if probes.Load() != probeBaseline || resolves.Load() != resolveBaseline {
			t.Fatalf("%s reached credential or network: probes %d->%d resolves %d->%d", id, probeBaseline, probes.Load(), resolveBaseline, resolves.Load())
		}
	}

	// Returning to Chat restores the original explicit discovery path.
	providers := append([]credentials.RouterProvider(nil), f.doc.Providers...)
	if _, err := f.api.Put(context.Background(), control.ConfigUpdate{
		BaseRevision: f.runtime.Load().Revision(),
		Models:       f.doc.Models,
		Providers:    providers,
		Links:        f.doc.Links,
	}); err != nil {
		t.Fatalf("restore chat: %v", err)
	}
	if _, err := catalog.RefreshProvider(context.Background(), "p1"); err != nil {
		t.Fatalf("restored chat refresh: %v", err)
	}
}
