package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/session"
	"sluice/internal/upstream"
)

func TestModelCapabilitiesPublishedSnapshotAndGET(t *testing.T) {
	d, runtime, _, path, producer := c2MutationCompositionFull(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	on, off := true, false
	doc.Models[0].Capabilities = &credentials.CapabilityValues{Tools: &off, Images: &on, Reasoning: &on}
	doc.Providers[0].Models[0].DeclaredCapabilities = &credentials.CapabilityValues{Tools: &on}
	_, err = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
	if err != nil {
		t.Fatal(err)
	}
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil)
	got, err := api.Get(context.Background())
	if err != nil || got.Models[0].Capabilities == nil || got.Providers[0].Models[0].DeclaredCapabilities == nil || got.Providers[0].Models[0].Spec != nil {
		t.Fatalf("GET lost raw declaration or materialized spec: %+v err=%v", got, err)
	}
	snapshot := producer.routingStaticSnapshot(producer.now())
	want, ok := runtime.Load().Graph().AdvertisedSpec("build")
	caps := snapshot.Endpoints[0].Capabilities
	if !ok || caps == nil || caps.Tools != want.Tools || caps.Images != want.Images || caps.Reasoning != want.Reasoning || caps.Tools || !caps.Images || !caps.Reasoning {
		t.Fatalf("live/disk capability mismatch: live=%+v advertised=%+v", caps, want)
	}
}

func TestModelCapabilitiesFinalBodyCannotEnableTools(t *testing.T) {
	for _, instance := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "instance"}[instance], func(t *testing.T) {
			calls := 0
			rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return hotResponse(200, hotOK), nil
			})
			option := func(s *seams) {
				s.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, hash string) (upstream.PreparedRequest, error) {
					prepared, err := upstream.PrepareNativeRequest(route, body, stream, key, hash)
					if err == nil {
						prepared.Body = append(prepared.Body[:len(prepared.Body)-1], []byte(`,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]}`)...)
					}
					return prepared, err
				}
			}
			var d *Dispatcher
			if instance {
				d, _ = instanceDispatchFixture(t, rt, option)
			} else {
				d, _ = attemptDispatcher(t, 2, rt, option)
			}
			if !instance {
				mediaAppConfig(t, d, func(doc *credentials.RouterDocument) {
					off := false
					for i := range doc.Models {
						doc.Models[i].Capabilities = &credentials.CapabilityValues{Tools: &off}
					}
				})
			}
			w, err := failoverDispatch(d, context.Background(), false)
			if err == nil || calls != 0 || w.Code != 400 || !strings.Contains(w.Body.String(), "unsupported_feature") {
				t.Fatalf("final tools sent/fell back: status=%d calls=%d err=%v body=%s", w.Code, calls, err, w.Body)
			}
		})
	}
}
