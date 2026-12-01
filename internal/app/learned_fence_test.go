package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/session"
	"sluice/internal/strictselection"
	"sluice/internal/upstream"
)

// capacityWaiterRegistered waits until some capacity scope has a real waiter.
func capacityWaiterRegistered(t *testing.T, d *Dispatcher) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, scope := range d.runtime.Capacity().Snapshot(0).Scopes {
			if scope.Waiting > 0 {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no capacity waiter registered")
}

// learnedLimitConcurrency publishes a concurrency limit for one exact provider
// in the learned-field legacy fixture.
func learnedLimitConcurrency(t *testing.T, d *Dispatcher, provider string, concurrency int) {
	t.Helper()
	doc, err := credentials.ReadRouter(routerPath(t, d))
	if err != nil {
		t.Fatal(err)
	}
	for i := range doc.Providers {
		if doc.Providers[i].ID == provider {
			doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &concurrency}
		}
	}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers,
		Links: doc.Links, Schedules: &doc.Schedules, Groups: &doc.Groups,
	}); err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
}

// routerPath returns the router document path the composition created for the
// current test HOME.
func routerPath(t *testing.T, _ *Dispatcher) string {
	t.Helper()
	home := os.Getenv("HOME")
	if home == "" {
		t.Fatal("test HOME missing")
	}
	return filepath.Join(home, "router.json")
}

func storeSignal(t *testing.T, body []byte) upstream.UnknownFieldSignal {
	t.Helper()
	top, _ := upstream.SentFieldLocations(body)
	if !top.Has(upstream.UnknownFieldStore) {
		t.Fatalf("fixture body has no top-level store: %s", body)
	}
	return upstream.UnknownFieldSignal{Field: upstream.UnknownFieldStore, Location: upstream.UnknownFieldLocationTopLevel, MessageIndex: -1}
}

// Finding 4: an ordinary request admitted before another request teaches the
// exact target keeps its admission-time eligibility through the real capacity
// wait and its send. It is not skipped. The next request captures fresh evidence
// and skips without a send.
func TestLearnedEvidenceDuringCapacityWaitDoesNotSkipInFlightRequest(t *testing.T) {
	upstreamFake := &learnedUpstream{}
	upstreamFake.setReject("store")
	d, _ := learnedDispatcher(t, 1, upstreamFake,
		thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
	)
	learnedLimitConcurrency(t, d, "a", 1)
	occupant, err := d.runtime.Capacity().TryAcquire(
		capacity.Holder{Session: "occupant", Route: "build"},
		capacity.Want{Provider: "a", Model: "large", Tokens: 1},
	)
	if err != nil || occupant == nil {
		t.Fatalf("occupy: %v %v", occupant, err)
	}
	body := `{"model":"build","store":false,"messages":[{"role":"user","content":"synthetic"}]}`
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		_ = d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"},
			http.Header{"X-Session-Id": []string{"fence-wait"}}, json.RawMessage(body))
		done <- w
	}()
	capacityWaiterRegistered(t, d)

	// While this request is already admitted and waiting, the exact target is
	// taught by a request that observed a real rejection.
	route, err := d.runtime.Load().Graph().Route("build", "a")
	if err != nil {
		t.Fatal(err)
	}
	if !d.router.LearnUnknownField(route, storeSignal(t, []byte(body)), []byte(body), d.router.NewEligibilityFence("").For(route)) {
		t.Fatal("late evidence was not accepted")
	}
	occupant.Finish(capacity.Finish{})
	w := <-done
	waitCompletionIdle(t, d.queue)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("in-flight status=%d body=%s", w.Code, w.Body.String())
	}
	if upstreamFake.count() != 1 {
		t.Fatalf("in-flight sends=%d, want exactly one", upstreamFake.count())
	}
	// A later request captures fresh evidence: a zero-send typed skip.
	before := upstreamFake.count()
	if w := learnedDispatch(t, d, "fence-later", body); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "store") {
		t.Fatalf("later status=%d body=%s", w.Code, w.Body.String())
	}
	if upstreamFake.count() != before {
		t.Fatalf("later request sent %d new request(s)", upstreamFake.count()-before)
	}
}

// Finding 4 strict ruling: the claim reads no credential value. A body refused
// before eligibility performs zero lookups; an eligible one resolves once.
func TestStrictCredentialLookupHappensOnlyForAnEligibleBody(t *testing.T) {
	var lookups int
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) {
			lookups++
			return "KEY-" + ref.Env, nil
		},
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return hotResponse(200, hotOK), nil
		}),
	})
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictClaim(t, a, pair, "prompt-1", d)
	if lookups != 0 {
		t.Fatalf("claim performed %d credential lookups", lookups)
	}
	recorder := httptest.NewRecorder()
	bad := json.RawMessage(`{"model":"deepseek","n":2,"messages":[{"role":"user","content":"x"}]}`)
	if err := d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), bad, a, claimed.Handle); err == nil {
		t.Fatal("policy-ineligible body succeeded")
	}
	if lookups != 0 {
		t.Fatalf("refused body performed %d credential lookups", lookups)
	}
	next := strictClaim(t, a, pair, "prompt-2", d)
	recorder = httptest.NewRecorder()
	if err := d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), strictTestBody(), a, next.Handle); err != nil {
		t.Fatalf("eligible request: %v", err)
	}
	if lookups != 1 {
		t.Fatalf("eligible request lookups = %d, want exactly one", lookups)
	}
}
