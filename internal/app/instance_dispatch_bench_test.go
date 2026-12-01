package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

func benchmarkMistralBody() json.RawMessage {
	prefix := `{"model":"build","messages":[{"role":"assistant","reasoning_content":"synthetic-prompt think","content":"answer"},{"role":"user","content":"`
	suffix := `"}],"max_tokens":1024}`
	return json.RawMessage(prefix + strings.Repeat("x", (1<<20)-len(prefix)-len(suffix)) + suffix)
}

// benchmarkInstanceDocument builds the production-shaped A3 route: 19
// runnable instance targets in 10 rewrite groups, interleaved so equal groups
// are never adjacent.
func benchmarkInstanceDocument(doc *credentials.RouterDocument) {
	const groups, targets = 10, 19
	doc.Models = []credentials.RouterModel{{ID: "m1", ContextLimit: 1 << 20, OutputLimit: 8192}}
	spec := &credentials.RouterInstanceSpec{ContextLimit: 1 << 20, OutputLimit: 8192, Tools: true}
	providers := make([]credentials.RouterProvider, 0, targets)
	cards := make([]routepolicy.Card, 0, targets)
	for i := 0; i < targets; i++ {
		group := i % groups
		id := fmt.Sprintf("account-%02d", i)
		providers = append(providers, credentials.RouterProvider{
			ID: id, Name: id, BaseURL: "https://api.mistral.ai/v1", Protocol: protocol.OpenAIChat,
			Auth: credentials.RouterAuth{Type: "api", Key: "SYNTHETIC_A3_KEY"},
			Models: []credentials.RouterProviderModel{{
				Model: "m1", Upstream: fmt.Sprintf("vendor/wire-%02d", group), Spec: spec,
			}},
		})
		cards = append(cards, routepolicy.Card{Provider: id, Model: "m1"})
	}
	doc.Providers = providers
	doc.Groups = []routepolicy.Group{
		{ID: "group-00", Name: "Group 00", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMin, Members: cards[:16]},
		{ID: "group-01", Name: "Group 01", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMin, Members: cards[16:]},
	}
	doc.Links[0].Models = []string{"m1"}
	doc.Links[0].Model = "m1"
	doc.Links[0].SpecMode = routepolicy.SpecModeMin
	doc.Links[0].Route = []routepolicy.Card{{Group: "group-00"}, {Group: "group-01"}}
	doc.Links[0].Attempts = 2
}

// BenchmarkInstanceDispatchMistralPrivacy measures the real dispatch boundary:
// admission, first send through Mistral preparation and privacy masking, one
// failover, final body checks, response relay and completion bookkeeping.
func BenchmarkInstanceDispatchMistralPrivacy(b *testing.B) {
	var calls atomic.Int64
	d, _ := instanceDispatchFixtureDocument(b, 2, benchmarkInstanceDocument, roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return instanceOK("vendor/wire-01"), nil
	}))
	privacyFixture(b, d, true, "")
	body := benchmarkMistralBody()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		calls.Store(0)
		w := httptest.NewRecorder()
		header := http.Header{"X-Session-Id": {fmt.Sprintf("a3-bench-%d", i)}}
		b.StartTimer()
		if err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, header, body); err != nil || w.Code != http.StatusOK {
			b.Fatalf("dispatch: status=%d err=%v body=%s", w.Code, err, w.Body.String())
		}
		waitCompletionIdle(b, d.queue)
	}
}

// BenchmarkInstanceDispatchFirstSendMistralPrivacy measures an admitted
// request that sends once. Focus a profile on beginTargetAttempt to separate
// that first send from admission. Preparation and privacy remain real.
func BenchmarkInstanceDispatchFirstSendMistralPrivacy(b *testing.B) {
	var sends int
	d, _ := instanceDispatchFixtureDocument(b, 2, benchmarkInstanceDocument, roundTripFunc(func(*http.Request) (*http.Response, error) {
		sends++
		return instanceOK("vendor/wire-00"), nil
	}))
	privacyFixture(b, d, true, "")
	body := benchmarkMistralBody()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		w := httptest.NewRecorder()
		header := http.Header{"X-Session-Id": {fmt.Sprintf("a3-first-bench-%d", i)}}
		b.StartTimer()
		if err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, header, body); err != nil || w.Code != http.StatusOK {
			b.Fatalf("dispatch: status=%d err=%v body=%s", w.Code, err, w.Body.String())
		}
		waitCompletionIdle(b, d.queue)
	}
	if sends != b.N {
		b.Fatalf("upstream sends=%d, want %d", sends, b.N)
	}
}

// BenchmarkInstancePrepareMistralPrivacy times the actual app callback only:
// Mistral rewriting, privacy and the final validation/fit checks. Admission,
// failover body rebuilding, journal setup/finish and sends are outside the timer.
func BenchmarkInstancePrepareMistralPrivacy(b *testing.B) {
	for _, tc := range []struct {
		name string
		n    int
	}{{"first", 1}, {"first-and-failover", 2}} {
		b.Run(tc.name, func(b *testing.B) {
			d, _ := instanceDispatchFixtureDocument(b, 2, benchmarkInstanceDocument, roundTripFunc(func(*http.Request) (*http.Response, error) {
				b.Fatal("preparation must not send")
				return nil, nil
			}))
			privacyFixture(b, d, true, "")
			ctx := context.Background()
			request, err := gateway.ValidateRequest(benchmarkMistralBody())
			if err != nil {
				b.Fatal(err)
			}
			sel, _, err := d.router.Begin(ctx, "build", strings.Repeat("a", 64), request, time.Now())
			if err != nil {
				b.Fatal(err)
			}
			defer d.router.End(sel, time.Now(), nil, false)
			budget, ok := sel.RequestBudget()
			targets := sel.FailoverTargets()
			if !ok || len(targets) != 19 || targets[0].Provider != sel.Route.ProviderID {
				b.Fatalf("unexpected 19-target fixture: budget=%v targets=%v", ok, targets)
			}
			routes := [2]configured.Route{sel.Route}
			bodies := [2]json.RawMessage{sel.Body}
			if tc.n == 2 {
				routes[1], err = d.runtime.Load().Graph().RouteInstance("build", targets[1].Provider, targets[1].Model)
				if err != nil {
					b.Fatal(err)
				}
				evaluation, err := gateway.EvaluateCandidate(request, routes[1], budget)
				if err != nil {
					b.Fatal(err)
				}
				bodies[1] = evaluation.Body
			}
			// Demonstrate a real rewrite and mask on each body before timing.
			prepareCtx, _, finish := d.beginPrivacy(ctx, httptest.NewRecorder(), sel)
			for j := range tc.n {
				prepared, _, _, err := d.prepareInstanceCandidate(prepareCtx, sel, routes[j], bodies[j], false, "synthetic-key")
				if err != nil || !bytes.Contains(prepared.Body, []byte(`"type":"thinking"`)) ||
					!bytes.Contains(prepared.Body, []byte("{{TERM_")) || bytes.Contains(prepared.Body, []byte("synthetic-prompt")) {
					b.Fatalf("candidate %d did not rewrite and mask reasoning: %v", j, err)
				}
			}
			_ = finish(nil)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				prepareCtx, _, finish := d.beginPrivacy(ctx, httptest.NewRecorder(), sel)
				b.StartTimer()
				for j := range tc.n {
					if _, _, _, err := d.prepareInstanceCandidate(prepareCtx, sel, routes[j], bodies[j], false, "synthetic-key"); err != nil {
						b.Fatal(err)
					}
				}
				b.StopTimer()
				_ = finish(nil)
			}
		})
	}
}
