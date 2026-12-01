package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/strictselection"
	"sluice/internal/targetgroup"
)

// thinkingLowBody is a Chat request whose explicit reasoning effort the
// Mistral DeepSeek row cannot express. The unrelated prompt marker proves a
// terminal message never echoes request content.
const thinkingLowBody = `{"model":"build","messages":[{"role":"user","content":"synthetic-thinking-prompt"}],"stream":false,"reasoning_effort":"low"}`

// thinkingTarget is one exact provider target in a synthetic route. An empty
// protocol keeps the legacy openai-chat spelling.
type thinkingTarget struct {
	id       string
	baseURL  string
	upstream string
	protocol protocol.ID
}

const (
	thinkingMistralBaseURL = "https://api.mistral.ai/v1"
	thinkingMistralModel   = "deepseek-v4-1-flash-1017"
)

func thinkingLegacyDispatcher(t *testing.T, attempts int, targets []thinkingTarget, rt http.RoundTripper, options ...func(*seams)) (*Dispatcher, *store.Store) {
	t.Helper()
	var sequence atomic.Int64
	d, runtime, _, path, p := c2MutationCompositionFull(t, func(s *seams) {
		s.roundTrip = rt
		s.newRequestID = func() (string, error) { return fmt.Sprintf("%032x", sequence.Add(1)), nil }
		for _, option := range options {
			option(s)
		}
	})
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	route := make([]routepolicy.Card, 0, len(targets))
	for _, target := range targets {
		targetProtocol := target.protocol
		if targetProtocol == "" {
			targetProtocol = protocol.OpenAIChat
		}
		doc.Providers = append(doc.Providers, credentials.RouterProvider{
			ID: target.id, Protocol: targetProtocol, BaseURL: target.baseURL,
			Auth:   credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "KEY_" + target.id},
			Models: []credentials.RouterProviderModel{{Model: "large", Upstream: target.upstream}},
		})
		route = append(route, routepolicy.Card{Provider: target.id})
	}
	doc.Links[0].Route = route
	doc.Links[0].Model = "large"
	doc.Links[0].Attempts = attempts
	doc.Links[0].Providers = nil
	doc.Links[0].Failover = nil
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers,
		Links: doc.Links, Schedules: &doc.Schedules, Groups: &doc.Groups,
	}); err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
	if err := d.router.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	return d, p.store
}

type thinkingHosts struct {
	mu     sync.Mutex
	counts map[string]int
	status int
}

func (h *thinkingHosts) RoundTrip(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	if h.counts == nil {
		h.counts = map[string]int{}
	}
	h.counts[r.URL.Host]++
	status := h.status
	h.mu.Unlock()
	if status == 0 {
		status = http.StatusOK
	}
	if status == http.StatusOK {
		return hotResponse(status, hotOK), nil
	}
	return hotResponse(status, `{}`), nil
}

func (h *thinkingHosts) count(host string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.counts[host]
}

type thinkingReads struct {
	mu    sync.Mutex
	byID  map[string]int
	total int
}

func (r *thinkingReads) resolve(ctx context.Context, ref credentials.Ref) (string, error) {
	r.mu.Lock()
	if r.byID == nil {
		r.byID = map[string]int{}
	}
	r.byID[ref.ProviderID]++
	r.total++
	r.mu.Unlock()
	return credentials.Resolve(ctx, ref)
}

func (r *thinkingReads) count(provider string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byID[provider]
}

// reset clears reads made by pre-request primary reconciliation so a test can
// isolate the admission and send path it actually observes.
func (r *thinkingReads) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byID = nil
	r.total = 0
}

func thinkingDispatch(d *Dispatcher, session, body string) (*httptest.ResponseRecorder, error) {
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"},
		http.Header{"X-Session-Id": []string{session}}, json.RawMessage(body))
	return w, err
}

func thinkingHistory(t *testing.T, st *store.Store) store.HistoryDetail {
	t.Helper()
	row, err := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	return row
}

func thinkingCooling(d *Dispatcher, provider string) *time.Time {
	spec, ok := d.runtime.Load().Graph().Provider(provider)
	if !ok {
		return nil
	}
	return d.health.CoolingReadOnly(providerHealthConfig(spec), provider, "large")
}

func TestThinkingRefusalSkipsLegacyCandidate(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		t.Run(fmt.Sprintf("attempts_%d", attempts), func(t *testing.T) {
			hosts := &thinkingHosts{}
			reads := &thinkingReads{}
			d, st := thinkingLegacyDispatcher(t, attempts, []thinkingTarget{
				{id: "refuse", baseURL: thinkingMistralBaseURL, upstream: thinkingMistralModel},
				{id: "good", baseURL: "https://good.invalid/v1", upstream: "vendor/good"},
			}, hosts, func(s *seams) { s.resolveCredential = reads.resolve })
			reads.reset()
			w, err := thinkingDispatch(d, "thinking-skip", thinkingLowBody)
			if err != nil || w.Code != http.StatusOK {
				t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
			}
			waitCompletionIdle(t, d.queue)
			if hosts.count("api.mistral.ai") != 0 || hosts.count("good.invalid") != 1 {
				t.Fatalf("sends = %v", hosts.counts)
			}
			if reads.count("refuse") != 0 || reads.count("good") == 0 {
				t.Fatalf("credential reads = %v", reads.byID)
			}
			if thinkingCooling(d, "refuse") != nil {
				t.Fatal("typed refusal cooled the skipped target")
			}
			row := thinkingHistory(t, st)
			if row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Attempts[0].Provider != "good" {
				t.Fatalf("attempt metadata = %+v attempts=%+v", row.Request, row.Attempts)
			}
			if row.Request.FailoverSkips != "" {
				t.Fatalf("typed skip wrote durable skip rows: %q", row.Request.FailoverSkips)
			}
			for _, scope := range d.runtime.Capacity().Snapshot(0).Scopes {
				if scope.InFlight != 0 || scope.Waiting != 0 {
					t.Fatalf("typed skip leaked capacity: %+v", scope)
				}
			}
		})
	}
}

// TestThinkingRefusalKeepsCapableFirstCandidate pins that admission only drops
// inexpressible candidates: a capable first target is never moved aside.
func TestThinkingRefusalKeepsCapableFirstCandidate(t *testing.T) {
	hosts := &thinkingHosts{}
	reads := &thinkingReads{}
	d, st := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
		{id: "good", baseURL: "https://good.invalid/v1", upstream: "vendor/good"},
		{id: "refuse", baseURL: thinkingMistralBaseURL, upstream: thinkingMistralModel},
	}, hosts, func(s *seams) { s.resolveCredential = reads.resolve })
	reads.reset()
	w, err := thinkingDispatch(d, "thinking-capable-first", thinkingLowBody)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	if hosts.count("good.invalid") != 1 || hosts.count("api.mistral.ai") != 0 {
		t.Fatalf("sends = %v", hosts.counts)
	}
	if reads.count("refuse") != 0 {
		t.Fatalf("inexpressible later target resolved a credential: %v", reads.byID)
	}
	row := thinkingHistory(t, st)
	if row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Attempts[0].Provider != "good" {
		t.Fatalf("attempt metadata = %+v attempts=%+v", row.Request, row.Attempts)
	}
}

// TestThinkingRefusalLaterCandidateNotSentAfterSwitchableFailure covers the
// completion case "capable first, inexpressible later": the first target's real
// fallback-eligible rejection ends the route because the only later candidate
// was removed at admission. The inexpressible target is never sent, read or
// recorded, and the real rejection still consumes its one attempt.
func TestThinkingRefusalLaterCandidateNotSentAfterSwitchableFailure(t *testing.T) {
	hosts := &thinkingHosts{status: http.StatusServiceUnavailable}
	reads := &thinkingReads{}
	d, st := thinkingLegacyDispatcher(t, 2, []thinkingTarget{
		{id: "good", baseURL: "https://good.invalid/v1", upstream: "vendor/good"},
		{id: "refuse", baseURL: thinkingMistralBaseURL, upstream: thinkingMistralModel},
	}, hosts, func(s *seams) { s.resolveCredential = reads.resolve })
	reads.reset()
	w, err := thinkingDispatch(d, "thinking-switchable-first", thinkingLowBody)
	if err == nil || w.Code != http.StatusBadGateway {
		t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	if hosts.count("good.invalid") != 1 || hosts.count("api.mistral.ai") != 0 {
		t.Fatalf("switchable-failure sends = %v", hosts.counts)
	}
	if reads.count("refuse") != 0 {
		t.Fatalf("inexpressible later target resolved a credential: %v", reads.byID)
	}
	row := thinkingHistory(t, st)
	if row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Attempts[0].Provider != "good" {
		t.Fatalf("attempt metadata = %+v attempts=%+v", row.Request, row.Attempts)
	}
	if row.Request.FailoverSkips != "" {
		t.Fatalf("typed skip wrote durable skip rows: %q", row.Request.FailoverSkips)
	}
	if thinkingCooling(d, "refuse") != nil {
		t.Fatal("typed skip cooled the inexpressible target")
	}
}

// TestThinkingRefusalAllCandidatesTerminal proves an all-inexpressible route is
// a zero-send client error naming only the target and control field.
func TestThinkingRefusalAllCandidatesTerminal(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		t.Run(fmt.Sprintf("attempts_%d", attempts), func(t *testing.T) {
			hosts := &thinkingHosts{}
			reads := &thinkingReads{}
			d, st := thinkingLegacyDispatcher(t, attempts, []thinkingTarget{
				{id: "refuse1", baseURL: thinkingMistralBaseURL, upstream: thinkingMistralModel},
				{id: "refuse2", baseURL: thinkingMistralBaseURL, upstream: thinkingMistralModel},
			}, hosts, func(s *seams) { s.resolveCredential = reads.resolve })
			reads.reset()
			w, err := thinkingDispatch(d, "thinking-all", thinkingLowBody)
			if err == nil || w.Code != http.StatusBadRequest {
				t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
			}
			body := w.Body.String()
			for _, want := range []string{"thinking_unsupported", thinkingMistralModel, "reasoning_effort"} {
				if !strings.Contains(body, want) {
					t.Fatalf("terminal body %q lacks %q", body, want)
				}
			}
			for _, secret := range []string{"synthetic-thinking-prompt", `"low"`} {
				if strings.Contains(body, secret) {
					t.Fatalf("terminal body echoed %q: %s", secret, body)
				}
			}
			waitCompletionIdle(t, d.queue)
			if hosts.counts != nil {
				t.Fatalf("all-refused route sent: %v", hosts.counts)
			}
			if reads.total != 0 {
				t.Fatalf("all-refused route read credentials: %v", reads.byID)
			}
			if _, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1)); readErr == nil {
				t.Fatal("all-refused admission manufactured a request row")
			}
			if thinkingCooling(d, "refuse1") != nil {
				t.Fatal("typed refusal cooled a skipped target")
			}
		})
	}
}

// TestThinkingRefusalN1BypassUsesLaterCandidate keeps the N=1 health bypass on
// the first otherwise compatible frozen candidate and never revives a target
// whose thinking intent is inexpressible.
func TestThinkingRefusalN1BypassUsesLaterCandidate(t *testing.T) {
	hosts := &thinkingHosts{}
	d, st := thinkingLegacyDispatcher(t, 1, []thinkingTarget{
		{id: "refuse", baseURL: thinkingMistralBaseURL, upstream: thinkingMistralModel},
		{id: "cooling", baseURL: "https://cooling.invalid/v1", upstream: "vendor/cooling"},
	}, hosts)
	coolingProvider(t, d, "cooling", "large", providerKey("cooling"), "60")
	w, err := thinkingDispatch(d, "thinking-n1", thinkingLowBody)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	if hosts.count("api.mistral.ai") != 0 || hosts.count("cooling.invalid") != 1 {
		t.Fatalf("N=1 bypass sends = %v", hosts.counts)
	}
	row := thinkingHistory(t, st)
	if row.Request.AttemptCount != 1 || len(row.Attempts) != 1 || row.Attempts[0].Provider != "cooling" || row.Request.FailoverSkips != "" {
		t.Fatalf("N=1 metadata = %+v attempts=%+v", row.Request, row.Attempts)
	}
}

// TestInstanceThinkingRefusalSkipsToCompatibleModel drives the instance
// admission through the real request edge: the first real model cannot express
// the route's forced level, so exactly one send reaches the compatible second
// model and no credential, attempt or health fact belongs to the skipped one.
func TestInstanceThinkingRefusalSkipsToCompatibleModel(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		t.Run(fmt.Sprintf("attempts_%d", attempts), func(t *testing.T) {
			var calls atomic.Int64
			d, st := instanceDispatchFixtureDocument(t, attempts, func(doc *credentials.RouterDocument) {
				doc.Providers[0].BaseURL = thinkingMistralBaseURL
				doc.Providers[0].Models[0].Upstream = thinkingMistralModel
				doc.Links[0].Thinking = map[string]string{"large": "low"}
			}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				model := dispatchedModel(t, r)
				if model != "vendor/small" {
					t.Fatalf("instance thinking skip dispatched %q", model)
				}
				return instanceOK(model), nil
			}))
			w, err := thinkingDispatch(d, "instance-thinking", thinkingLowBody)
			if err != nil || w.Code != http.StatusOK || calls.Load() != 1 {
				t.Fatalf("status=%d calls=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
			}
			waitCompletionIdle(t, d.queue)
			row, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1))
			if err != nil {
				t.Fatal(err)
			}
			if row.AttemptCount != 1 || row.ProviderID != "fake" || row.ModelID != "small" || row.UpstreamModel != "vendor/small" {
				t.Fatalf("instance terminal = %+v", row)
			}
			list, err := st.ReadAttempts(context.Background(), row.RequestID)
			if err != nil || len(list) != 1 || list[0].Model != "small" || list[0].UpstreamModel != "vendor/small" {
				t.Fatalf("instance attempts = %+v err=%v", list, err)
			}
			if thinkingCooling(d, "fake") != nil {
				t.Fatal("typed instance skip cooled the provider")
			}
		})
	}
}

// TestInstanceThinkingRefusalLaterTargetNotSentAfterSwitchableFailure keeps an
// inexpressible instance out of the frozen plan even when the capable first
// model returns a switchable HTTP rejection and attempts still remain.
func TestInstanceThinkingRefusalLaterTargetNotSentAfterSwitchableFailure(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		t.Run(fmt.Sprintf("attempts_%d", attempts), func(t *testing.T) {
			var calls atomic.Int64
			d, st := instanceDispatchFixtureDocument(t, attempts, func(doc *credentials.RouterDocument) {
				doc.Providers[0].BaseURL = thinkingMistralBaseURL
				doc.Links[0].Route = []routepolicy.Card{{Provider: "fake", Model: "small"}, {Provider: "fake", Model: "large"}}
				doc.Links[0].Thinking = map[string]string{"large": "low"}
			}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				if model := dispatchedModel(t, r); model != "vendor/small" {
					t.Fatalf("switchable instance failure dispatched %q", model)
				}
				return hotResponse(http.StatusTooManyRequests, `{}`), nil
			}))
			w, err := thinkingDispatch(d, "instance-thinking-later", thinkingLowBody)
			if err == nil || w.Code == http.StatusOK {
				t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
			}
			waitCompletionIdle(t, d.queue)
			if calls.Load() != 1 {
				t.Fatalf("switchable instance sends = %d", calls.Load())
			}
			row, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1))
			if err != nil {
				t.Fatal(err)
			}
			list, err := st.ReadAttempts(context.Background(), row.RequestID)
			if err != nil || len(list) != 1 || list[0].Model != "small" {
				t.Fatalf("switchable instance attempts = %+v err=%v", list, err)
			}
		})
	}
}

// TestInstanceThinkingRefusalAllTargetsTerminal proves an instance family whose
// every model cannot express the route's forced level is a zero-send 400 naming
// only the safe target and field, with no credential read or request row.
func TestInstanceThinkingRefusalAllTargetsTerminal(t *testing.T) {
	var calls atomic.Int64
	d, st := instanceDispatchFixtureDocument(t, 2, func(doc *credentials.RouterDocument) {
		doc.Providers[0].BaseURL = thinkingMistralBaseURL
		doc.Providers[0].Models[0].Upstream = thinkingMistralModel
		doc.Providers[0].Models[1].Upstream = thinkingMistralModel
		doc.Links[0].Thinking = map[string]string{"large": "low", "small": "low"}
	}, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	w, err := thinkingDispatch(d, "instance-thinking-all", thinkingLowBody)
	if err == nil || w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{"thinking_unsupported", thinkingMistralModel, "reasoning_effort"} {
		if !strings.Contains(body, want) {
			t.Fatalf("terminal body %q lacks %q", body, want)
		}
	}
	for _, secret := range []string{"synthetic-thinking-prompt", `"low"`} {
		if strings.Contains(body, secret) {
			t.Fatalf("terminal body echoed %q: %s", secret, body)
		}
	}
	waitCompletionIdle(t, d.queue)
	if calls.Load() != 0 {
		t.Fatalf("all-refused instance family reached upstream %d times", calls.Load())
	}
	if _, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1)); err == nil {
		t.Fatal("all-refused instance admission manufactured a request row")
	}
}

// TestStrictThinkingRefusalIsZeroSendTerminal pins the strict edge: its frozen
// target never re-ranks, and a typed refusal is a 400 before any capacity,
// attempt or send.
func TestStrictThinkingRefusalIsZeroSendTerminal(t *testing.T) {
	templates := hotCatalog()
	templates[0].BaseURL = thinkingMistralBaseURL
	templates[0].WireModel = thinkingMistralModel
	calls := 0
	d, _, _, _, runtime := hotHarnessCatalogRT(t, seams{
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(http.StatusOK, hotOK), nil
		}),
	}, templates)
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictClaim(t, a, pair, "prompt-1", d)
	recorder := httptest.NewRecorder()
	body := json.RawMessage(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic-thinking-prompt"}],"reasoning_effort":"low"}`)
	err = d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), body, a, claimed.Handle)
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != "thinking_unsupported" || recorder.Code != http.StatusBadRequest {
		t.Fatalf("strict refusal err=%v status=%d body=%s", err, recorder.Code, recorder.Body.String())
	}
	if calls != 0 {
		t.Fatalf("strict refusal reached upstream %d times", calls)
	}
	for _, want := range []string{thinkingMistralModel, "reasoning_effort"} {
		if !strings.Contains(recorder.Body.String(), want) {
			t.Fatalf("strict refusal body %q lacks %q", recorder.Body.String(), want)
		}
	}
	if strings.Contains(recorder.Body.String(), `"low"`) || strings.Contains(recorder.Body.String(), "synthetic-thinking-prompt") {
		t.Fatalf("strict refusal echoed request content: %s", recorder.Body.String())
	}
}

// TestManagedFixedThinkingRefusalIsZeroSendTerminal pins the managed edge: the
// frozen target is never replaced, so an inexpressible thinking intent is a
// 400 with no capacity, attempt row or send.
func TestManagedFixedThinkingRefusalIsZeroSendTerminal(t *testing.T) {
	templates := hotCatalog()
	templates[0].BaseURL = thinkingMistralBaseURL
	templates[0].WireModel = thinkingMistralModel
	calls := 0
	d, st, _, _, runtime := hotHarnessCatalogRT(t, seams{
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(http.StatusOK, hotOK), nil
		}),
	}, templates)
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-thinking")
	frozen := managedConsume(t, authority, permit.Receipt)
	body := json.RawMessage(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic managed prompt"}],"reasoning_effort":"low"}`)
	recorder := managedDispatch(d, authority, frozen, body)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("managed refusal status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	for _, want := range []string{"thinking_unsupported", thinkingMistralModel, "reasoning_effort"} {
		if !strings.Contains(recorder.Body.String(), want) {
			t.Fatalf("managed refusal body %q lacks %q", recorder.Body.String(), want)
		}
	}
	if strings.Contains(recorder.Body.String(), `"low"`) || strings.Contains(recorder.Body.String(), "synthetic managed prompt") {
		t.Fatalf("managed refusal echoed request content: %s", recorder.Body.String())
	}
	if calls != 0 {
		t.Fatalf("managed fixed refusal reached upstream %d times", calls)
	}
	if _, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1)); err == nil {
		t.Fatal("managed fixed refusal manufactured a request row")
	}
}

func thinkingAllocationDocument(refusing map[string]bool, route []routepolicy.Card, groups []routepolicy.Group, attempts int) credentials.RouterDocument {
	doc := allocationAppDocument(route, groups, attempts)
	for i := range doc.Providers {
		if !refusing[doc.Providers[i].ID] {
			continue
		}
		doc.Providers[i].BaseURL = thinkingMistralBaseURL
		doc.Providers[i].Models[0].Upstream = thinkingMistralModel
	}
	return doc
}

func thinkingAllocationDispatch(f *allocationAppFixture, sessionID string) (*httptest.ResponseRecorder, error) {
	w := httptest.NewRecorder()
	raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"allocation-thinking"}],"stream":false,"reasoning_effort":"low"}`)
	err := f.d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"},
		http.Header{"X-Session-Id": []string{sessionID}}, raw)
	return w, err
}

func thinkingAllocationReadsWrapper(reads *thinkingReads) func(*seams) {
	return func(s *seams) {
		real := s.resolveCredential
		s.resolveCredential = func(ctx context.Context, ref credentials.Ref) (string, error) {
			if real != nil {
				reads.mu.Lock()
				if reads.byID == nil {
					reads.byID = map[string]int{}
				}
				reads.byID[ref.ProviderID]++
				reads.total++
				reads.mu.Unlock()
				return real(ctx, ref)
			}
			return reads.resolve(ctx, ref)
		}
	}
}

func thinkingAllocationRaw(f *allocationAppFixture, sessionID string, raw json.RawMessage) (*httptest.ResponseRecorder, error) {
	return thinkingAllocationRawContext(f, context.Background(), sessionID, raw)
}

func thinkingAllocationRawContext(f *allocationAppFixture, ctx context.Context, sessionID string, raw json.RawMessage) (*httptest.ResponseRecorder, error) {
	w := httptest.NewRecorder()
	err := f.d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"},
		http.Header{"X-Session-Id": []string{sessionID}}, raw)
	return w, err
}

// The fixture clock starts at 02:26:40 UTC. Crossing 02:27 changes only the
// selected rule leaf, not the allocation group's occurrence or bindings.
func thinkingScheduledPool(doc *credentials.RouterDocument) {
	doc.Schedules = []routepolicy.Schedule{{ID: "day", Timezone: "UTC", When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "02:00", End: "02:27"}}}}
	doc.Groups[0].Members = []routepolicy.Card{{Group: "chooser"}}
	doc.Groups = append(doc.Groups, routepolicy.Group{ID: "chooser", Name: "Chooser", Kind: routepolicy.KindRules,
		Rules: []routepolicy.Rule{{ID: "day", If: "day", Then: routepolicy.Card{Provider: "a"}}}, Else: &routepolicy.Card{Provider: "b"}})
}

// TestAllocationLiveContinuationThinkingRefusalPrecedesHealthAndCapacity pins a
// live recorded allocation continuation as fixed. Its exact target's typed
// refusal must be returned before the cooling/capacity path can skip or switch
// it, while a compatible later member is never selected.
func TestAllocationLiveContinuationThinkingRefusalPrecedesHealthAndCapacity(t *testing.T) {
	for _, tc := range []struct {
		name, blocked string
		scheduled     bool
	}{
		{"cooling", "cooling", false}, {"capacity", "capacity", false},
		{"scheduled_cooling", "cooling", true}, {"scheduled_capacity", "capacity", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocked := tc.blocked
			reads := &thinkingReads{}
			doc := thinkingAllocationDocument(map[string]bool{"a": true},
				[]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2)
			member := store.AllocationMember{Kind: "provider", ID: "a"}
			if tc.scheduled {
				thinkingScheduledPool(&doc)
				ttl := 60
				doc.Providers[0].CacheTTLSeconds = &ttl
				member = store.AllocationMember{Kind: "group", ID: "chooser"}
			}
			f := newAllocationAppFixture(t, doc, 25*time.Millisecond, thinkingAllocationReadsWrapper(reads))
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(http.StatusOK, hotOK), nil })

			first := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"synthetic-thinking-prompt"}],"stream":false,"reasoning_effort":"high"}`)
			w, err := thinkingAllocationRaw(f, "continuation-thinking", first)
			if err != nil || w.Code != http.StatusOK {
				t.Fatalf("first turn: status=%d err=%v body=%s hosts=%v", w.Code, err, w.Body.String(), f.transport.hosts)
			}
			waitCompletionIdle(t, f.d.queue)
			if f.transport.count("api.mistral.ai") != 1 {
				t.Fatalf("first turn sends = %v", f.transport.hosts)
			}
			if tc.scheduled {
				f.clock.advance(20 * time.Second)
			}

			var occupant *capacity.Ticket
			if blocked == "cooling" {
				f.cooling("a", "60")
			} else {
				f.limitConcurrency("a", 1)
				occupant = f.occupy("other", "a", 1)
				defer occupant.Finish(capacity.Finish{})
			}
			reads.reset()
			second := json.RawMessage(`{"model":"build","messages":[{"role":"assistant","content":"synthetic-thinking-prompt"}],"stream":false,"reasoning_effort":"low"}`)
			// The bound capacity wait uses the fixture clock; without an advance a
			// pre-fix request would block until the process timeout. The bounded
			// request context keeps the RED case deterministic instead.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			w, err = thinkingAllocationRawContext(f, ctx, "continuation-thinking", second)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s: status=%d err=%v body=%s hosts=%v", blocked, w.Code, err, w.Body.String(), f.transport.hosts)
			}
			body := w.Body.String()
			for _, want := range []string{"thinking_unsupported", thinkingMistralModel, "reasoning_effort"} {
				if !strings.Contains(body, want) {
					t.Fatalf("%s: terminal body %q lacks %q", blocked, body, want)
				}
			}
			for _, secret := range []string{`"low"`, "synthetic-thinking-prompt"} {
				if strings.Contains(body, secret) {
					t.Fatalf("%s: terminal body echoed %q", blocked, secret)
				}
			}
			waitCompletionIdle(t, f.d.queue)
			if f.transport.count("api.mistral.ai") != 1 || f.transport.count("b.invalid") != 0 {
				t.Fatalf("%s: refusal sends = %v", blocked, f.transport.hosts)
			}
			if reads.count("a") != 0 || reads.count("b") != 0 {
				t.Fatalf("%s: refusal resolved a credential: %v", blocked, reads.byID)
			}
			if count := f.requestCount("continuation-thinking"); count != 1 {
				t.Fatalf("%s: refusal wrote a second request row: %d", blocked, count)
			}
			state, stateErr := f.st.LoadAllocationState(context.Background(), f.sessionHash("continuation-thinking"), "build")
			if stateErr != nil || state.Continuation == nil || len(state.Bindings) != 1 || state.Bindings[0].Member != member {
				t.Fatalf("%s: refusal changed the binding: %+v %v", blocked, state, stateErr)
			}
		})
	}
}

func TestLegacyPrefixThinkingSkipKeepsSurvivingLegacySource(t *testing.T) {
	groups := allocationSequentialAB()
	groups[0].Members = []routepolicy.Card{{Provider: "b"}}
	doc := thinkingAllocationDocument(map[string]bool{"a": true, "b": true},
		[]routepolicy.Card{{Provider: "a"}, {Group: "pool"}, {Provider: "c"}}, groups, 1)
	reads := &thinkingReads{}
	f := newAllocationAppFixture(t, doc, time.Second, thinkingAllocationReadsWrapper(reads))
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(http.StatusOK, hotOK), nil })
	if err := f.d.router.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	reads.reset()
	assertLegacyThinkingCSend(t, f, "legacy-after-pool", 0, thinkingAllocationDispatch)
	if reads.count("a") != 0 || reads.count("b") != 0 {
		t.Fatalf("typed skips read credentials: %v", reads.byID)
	}
}

func TestAllocationThinkingRechecksEntryWhenContinuationExpiresDuringAdmission(t *testing.T) {
	doc := thinkingAllocationDocument(map[string]bool{"a": true, "b": true},
		[]routepolicy.Card{{Group: "pool"}, {Provider: "c"}}, allocationSequentialAB(), 1)
	thinkingScheduledPool(&doc)
	ttl := 2
	doc.Providers[0].CacheTTLSeconds = &ttl
	var f *allocationAppFixture
	var expire atomic.Bool
	var ids atomic.Int64
	f = newAllocationAppFixture(t, doc, time.Second, func(s *seams) {
		s.newRequestID = func() (string, error) {
			if expire.Swap(false) {
				f.clock.advance(2 * time.Second)
			}
			return fmt.Sprintf("%032x", ids.Add(1)), nil
		}
	})
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(http.StatusOK, hotOK), nil })
	const id = "expires-during-admission"
	f.clock.advance(19 * time.Second)
	w, err := thinkingAllocationRaw(f, id, json.RawMessage(strings.Replace(thinkingLowBody, `"low"`, `"high"`, 1)))
	if err != nil || w.Code != http.StatusOK || f.transport.count("api.mistral.ai") != 1 {
		t.Fatalf("initial A: status=%d err=%v body=%s sends=%v", w.Code, err, w.Body.String(), f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	f.clock.advance(time.Second)
	if err := f.d.router.EnsurePrimary(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	expire.Store(true)
	assertLegacyThinkingCSend(t, f, id, 1, func(f *allocationAppFixture, id string) (*httptest.ResponseRecorder, error) {
		return thinkingAllocationRaw(f, id, json.RawMessage(strings.Replace(thinkingLowBody, `"role":"user"`, `"role":"assistant"`, 1)))
	})
}

func assertLegacyThinkingCSend(t *testing.T, f *allocationAppFixture, id string, priorAllocationSends int, dispatch func(*allocationAppFixture, string) (*httptest.ResponseRecorder, error)) {
	t.Helper()
	w, err := dispatch(f, id)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s sends=%v", w.Code, err, w.Body.String(), f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("api.mistral.ai") != priorAllocationSends || f.transport.count("c.invalid") != 1 {
		t.Fatalf("sends = %v", f.transport.hosts)
	}
	detail := f.history(id)
	if detail.Request.AttemptCount != 1 || len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "c" || detail.Request.FailoverSkips != "" {
		t.Fatalf("legacy metadata = %+v attempts=%+v", detail.Request, detail.Attempts)
	}
	state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash(id), "build")
	if err != nil || len(state.Bindings) != priorAllocationSends || state.Continuation != nil {
		t.Fatalf("legacy allocation state = %+v %v", state, err)
	}
	if record, err := f.st.LoadAllocationRecord(context.Background(), detail.Request.RequestID); err != nil || record != nil {
		t.Fatalf("legacy allocation record = %+v %v", record, err)
	}
}

// TestLegacyPrefixThinkingSkipEntersFrozenAllocationSource proves the typed
// skip of a legacy first entry does not downgrade a later pool to the flat
// plan. With attempts=1 the exact frozen source is admitted as allocation, and
// the inexpressible prefix never touches auth, capacity, attempts or skips.
func TestLegacyPrefixThinkingSkipEntersFrozenAllocationSource(t *testing.T) {
	reads := &thinkingReads{}
	doc := thinkingAllocationDocument(map[string]bool{"a": true},
		[]routepolicy.Card{{Provider: "a"}, {Group: "pool"}}, allocationSequentialAB(), 1)
	f := newAllocationAppFixture(t, doc, 50*time.Millisecond, thinkingAllocationReadsWrapper(reads))
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(http.StatusOK, hotOK), nil })

	w, err := thinkingAllocationDispatch(f, "prefix-thinking")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s hosts=%v", w.Code, err, w.Body.String(), f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("api.mistral.ai") != 0 || f.transport.count("b.invalid") != 1 || f.transport.count("c.invalid") != 0 {
		t.Fatalf("prefix sends = %v", f.transport.hosts)
	}
	if reads.count("a") != 0 {
		t.Fatalf("inexpressible prefix resolved a credential: %v", reads.byID)
	}
	detail := f.history("prefix-thinking")
	if detail.Request.AttemptCount != 1 || len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "b" || detail.Request.FailoverSkips != "" {
		t.Fatalf("prefix metadata = %+v attempts=%+v", detail.Request, detail.Attempts)
	}
	state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("prefix-thinking"), "build")
	if err != nil || len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) {
		t.Fatalf("prefix binding = %+v %v", state, err)
	}
	record, err := f.st.LoadAllocationRecord(context.Background(), detail.Request.RequestID)
	if err != nil || record == nil || record.Scope != "allocation" || record.Path == nil ||
		len(record.Attempts) != 1 || record.Attempts[0].Scope != "allocation" || record.Attempts[0].Path == nil {
		t.Fatalf("prefix allocation record = %+v %v", record, err)
	}
	if thinkingCooling(f.d, "a") != nil {
		t.Fatal("typed prefix skip cooled the inexpressible target")
	}
}

// TestAllocationHTTPFallbackThinkingBlockedBindingExpands pins a late HTTP
// entry: only a bound branch whose every leaf refuses may expand, and a nested
// compatible branch keeps its outer binding while moving inside.
func TestAllocationHTTPFallbackThinkingBlockedBindingExpands(t *testing.T) {
	t.Run("direct bound member", func(t *testing.T) {
		groups := []routepolicy.Group{
			{ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Members: []routepolicy.Card{{Provider: "b"}, {Provider: "c"}}},
		}
		doc := thinkingAllocationDocument(map[string]bool{"b": true},
			[]routepolicy.Card{{Provider: "a"}, {Group: "pool"}}, groups, 2)
		f := newAllocationAppFixture(t, doc, 50*time.Millisecond)
		f.seedBinding("late-thinking", "pool", "provider", "b")
		f.transport.set(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "a.invalid" {
				return hotResponse(http.StatusServiceUnavailable, `{}`), nil
			}
			return hotResponse(http.StatusOK, hotOK), nil
		})
		w, err := thinkingAllocationDispatch(f, "late-thinking")
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("status=%d err=%v body=%s hosts=%v", w.Code, err, w.Body.String(), f.transport.hosts)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 || f.transport.count("c.invalid") != 1 {
			t.Fatalf("late sends = %v", f.transport.hosts)
		}
		detail := f.history("late-thinking")
		if len(detail.Attempts) != 2 || detail.Attempts[0].Provider != "a" || detail.Attempts[1].Provider != "c" {
			t.Fatalf("late attempts = %+v", detail.Attempts)
		}
		state, stateErr := f.st.LoadAllocationState(context.Background(), f.sessionHash("late-thinking"), "build")
		if stateErr != nil || len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "c"}) {
			t.Fatalf("late binding = %+v %v", state, stateErr)
		}
		record, recordErr := f.st.LoadAllocationRecord(context.Background(), detail.Request.RequestID)
		if recordErr != nil || record == nil || len(record.Attempts) != 2 ||
			record.Attempts[0].Scope != "legacy" || record.Attempts[1].Scope != "allocation" || record.Attempts[1].Path == nil {
			t.Fatalf("late accounting = %+v %v", record, recordErr)
		}
	})

	t.Run("nested compatible branch stays bound", func(t *testing.T) {
		groups := []routepolicy.Group{
			{ID: "inner", Name: "Inner", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Members: []routepolicy.Card{{Provider: "b"}, {Provider: "c"}}},
			{ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Members: []routepolicy.Card{{Group: "inner"}, {Provider: "d"}}},
		}
		doc := thinkingAllocationDocument(map[string]bool{"b": true},
			[]routepolicy.Card{{Provider: "a"}, {Group: "pool"}}, groups, 2)
		f := newAllocationAppFixture(t, doc, 50*time.Millisecond)
		f.seedBinding("late-inner-thinking", "pool", "group", "inner")
		f.seedBinding("late-inner-thinking", "inner", "provider", "b")
		f.transport.set(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "a.invalid" {
				return hotResponse(http.StatusServiceUnavailable, `{}`), nil
			}
			return hotResponse(http.StatusOK, hotOK), nil
		})
		w, err := thinkingAllocationDispatch(f, "late-inner-thinking")
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("status=%d err=%v body=%s hosts=%v", w.Code, err, w.Body.String(), f.transport.hosts)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 ||
			f.transport.count("c.invalid") != 1 || f.transport.count("d.invalid") != 0 {
			t.Fatalf("nested late sends = %v", f.transport.hosts)
		}
		state, stateErr := f.st.LoadAllocationState(context.Background(), f.sessionHash("late-inner-thinking"), "build")
		if stateErr != nil || len(state.Bindings) != 2 {
			t.Fatalf("nested late bindings = %+v %v", state, stateErr)
		}
		members := map[string]store.AllocationMember{}
		for _, binding := range state.Bindings {
			members[binding.GroupID] = binding.Member
		}
		if members["pool"] != (store.AllocationMember{Kind: "group", ID: "inner"}) ||
			members["inner"] != (store.AllocationMember{Kind: "provider", ID: "c"}) {
			t.Fatalf("nested late bindings = %+v", members)
		}
	})
}

func TestAllocationThinkingRefusalSkipsMember(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		t.Run(fmt.Sprintf("attempts_%d", attempts), func(t *testing.T) {
			reads := &thinkingReads{}
			doc := thinkingAllocationDocument(map[string]bool{"a": true},
				[]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), attempts)
			f := newAllocationAppFixture(t, doc, 50*time.Millisecond, thinkingAllocationReadsWrapper(reads))
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(http.StatusOK, hotOK), nil })
			w, err := thinkingAllocationDispatch(f, "alloc-thinking")
			if err != nil || w.Code != http.StatusOK {
				t.Fatalf("status=%d err=%v body=%s hosts=%v", w.Code, err, w.Body.String(), f.transport.hosts)
			}
			waitCompletionIdle(t, f.d.queue)
			if f.transport.count("api.mistral.ai") != 0 || f.transport.count("b.invalid") != 1 {
				t.Fatalf("allocation sends = %v", f.transport.hosts)
			}
			if reads.count("a") != 0 {
				t.Fatalf("skipped member resolved a credential: %v", reads.byID)
			}
			detail := f.history("alloc-thinking")
			if detail.Request.AttemptCount != 1 || len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "b" {
				t.Fatalf("allocation attempts = %+v %+v", detail.Request, detail.Attempts)
			}
			if detail.Request.FailoverSkips != "" {
				t.Fatalf("typed skip wrote durable skip rows: %q", detail.Request.FailoverSkips)
			}
			state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("alloc-thinking"), "build")
			if err != nil || len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) {
				t.Fatalf("allocation binding = %+v %v", state, err)
			}
		})
	}
}

// TestAllocationThinkingRefusalBypassesBlockedBinding proves a durable binding
// whose whole member is inexpressible may move to a later frozen member, while
// the old binding remains untuched until the new member actually commits.
func TestAllocationThinkingRefusalBypassesBlockedBinding(t *testing.T) {
	reads := &thinkingReads{}
	doc := thinkingAllocationDocument(map[string]bool{"a": true},
		[]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2)
	f := newAllocationAppFixture(t, doc, 50*time.Millisecond, thinkingAllocationReadsWrapper(reads))
	f.seedBinding("alloc-bound", "pool", "provider", "a")
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(http.StatusOK, hotOK), nil })
	w, err := thinkingAllocationDispatch(f, "alloc-bound")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s hosts=%v", w.Code, err, w.Body.String(), f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("api.mistral.ai") != 0 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("bound allocation sends = %v", f.transport.hosts)
	}
	if reads.count("a") != 0 {
		t.Fatalf("blocked bound member resolved a credential: %v", reads.byID)
	}
	state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("alloc-bound"), "build")
	if err != nil || len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) {
		t.Fatalf("bound allocation state = %+v %v", state, err)
	}
	detail := f.history("alloc-bound")
	if detail.Request.AttemptCount != 1 || len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "b" {
		t.Fatalf("bound allocation attempts = %+v %+v", detail.Request, detail.Attempts)
	}
}

// TestAllocationThinkingRefusalPrefersCompatibleLeafInsideBinding proves a
// bound member group keeps its outer binding when only its inner bound leaf is
// inexpressible: the compatible sibling inside the same member is selected, the
// outer member group stays bound, and only the inner member changes.
func TestAllocationThinkingRefusalPrefersCompatibleLeafInsideBinding(t *testing.T) {
	reads := &thinkingReads{}
	groups := []routepolicy.Group{
		{ID: "inner", Name: "Inner", Kind: routepolicy.KindAllocation, Mode: "sequential",
			Members: []routepolicy.Card{{Provider: "b"}, {Provider: "c"}}},
		{ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
			Members: []routepolicy.Card{{Group: "inner"}}},
	}
	doc := thinkingAllocationDocument(map[string]bool{"b": true},
		[]routepolicy.Card{{Group: "pool"}}, groups, 2)
	f := newAllocationAppFixture(t, doc, 50*time.Millisecond, thinkingAllocationReadsWrapper(reads))
	f.seedBinding("alloc-inner", "pool", "group", "inner")
	f.seedBinding("alloc-inner", "inner", "provider", "b")
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(http.StatusOK, hotOK), nil })
	w, err := thinkingAllocationDispatch(f, "alloc-inner")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s hosts=%v", w.Code, err, w.Body.String(), f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("b.invalid") != 0 || f.transport.count("c.invalid") != 1 {
		t.Fatalf("inner-member sends = %v", f.transport.hosts)
	}
	if reads.count("b") != 0 {
		t.Fatalf("inexpressible inner leaf resolved a credential: %v", reads.byID)
	}
	state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("alloc-inner"), "build")
	if err != nil || len(state.Bindings) != 2 {
		t.Fatalf("inner-member binding = %+v %v", state, err)
	}
	members := map[string]store.AllocationMember{}
	for _, binding := range state.Bindings {
		members[binding.GroupID] = binding.Member
	}
	if members["pool"] != (store.AllocationMember{Kind: "group", ID: "inner"}) ||
		members["inner"] != (store.AllocationMember{Kind: "provider", ID: "c"}) {
		t.Fatalf("inner-member bindings = %+v", members)
	}
	detail := f.history("alloc-inner")
	if detail.Request.AttemptCount != 1 || len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "c" {
		t.Fatalf("inner-member attempts = %+v %+v", detail.Request, detail.Attempts)
	}
}

// TestAllocationThinkingRefusalLaterMemberNotSentAfterSwitchableFailure proves
// a real switchable rejection on the capable member does not resurrect a frozen
// member that cannot express the thinking intent; the real terminal and the
// committed binding stay intact.
func TestAllocationThinkingRefusalLaterMemberNotSentAfterSwitchableFailure(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		t.Run(fmt.Sprintf("attempts_%d", attempts), func(t *testing.T) {
			doc := thinkingAllocationDocument(map[string]bool{"b": true},
				[]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), attempts)
			f := newAllocationAppFixture(t, doc, 50*time.Millisecond)
			f.transport.set(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "b.invalid" {
					return hotResponse(http.StatusOK, hotOK), nil
				}
				return hotResponse(http.StatusTooManyRequests, `{}`), nil
			})
			w, err := thinkingAllocationDispatch(f, "alloc-thinking-later")
			if err == nil || w.Code == http.StatusOK {
				t.Fatalf("status=%d err=%v body=%s hosts=%v", w.Code, err, w.Body.String(), f.transport.hosts)
			}
			waitCompletionIdle(t, f.d.queue)
			if f.transport.count("b.invalid") != 0 {
				t.Fatalf("inexpressible later member was sent: %v", f.transport.hosts)
			}
			detail := f.history("alloc-thinking-later")
			if len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "a" {
				t.Fatalf("allocation attempts = %+v", detail.Attempts)
			}
			state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("alloc-thinking-later"), "build")
			if err != nil || len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
				t.Fatalf("allocation binding = %+v %v", state, err)
			}
		})
	}
}

// TestAllocationThinkingRefusalAllMembersTerminal fails before a capacity
// selection: no request row, binding, attempt, credential read or send exists.
func TestAllocationThinkingRefusalAllMembersTerminal(t *testing.T) {
	reads := &thinkingReads{}
	doc := thinkingAllocationDocument(map[string]bool{"a": true, "b": true},
		[]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2)
	f := newAllocationAppFixture(t, doc, 50*time.Millisecond, thinkingAllocationReadsWrapper(reads))
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(http.StatusOK, hotOK), nil })
	w, err := thinkingAllocationDispatch(f, "alloc-all")
	if err == nil || w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{"thinking_unsupported", thinkingMistralModel, "reasoning_effort"} {
		if !strings.Contains(body, want) {
			t.Fatalf("terminal body %q lacks %q", body, want)
		}
	}
	if strings.Contains(body, `"low"`) || strings.Contains(body, "allocation-thinking") {
		t.Fatalf("terminal body echoed request content: %s", body)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.hosts != nil && (f.transport.hosts["api.mistral.ai"] != 0 || f.transport.hosts["b.invalid"] != 0) {
		t.Fatalf("all-blocked allocation sent: %v", f.transport.hosts)
	}
	if reads.total != 0 {
		t.Fatalf("all-blocked allocation read credentials: %v", reads.byID)
	}
	if count := f.requestCount("alloc-all"); count != 0 {
		t.Fatalf("all-blocked allocation wrote %d request rows", count)
	}
	state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("alloc-all"), "build")
	if err != nil || len(state.Bindings) != 0 || state.HeadRequestID != nil {
		t.Fatalf("all-blocked allocation state = %+v %v", state, err)
	}
	for _, scope := range f.d.runtime.Capacity().Snapshot(0).Scopes {
		if scope.InFlight != 0 || scope.Waiting != 0 {
			t.Fatalf("all-blocked allocation claimed capacity: %+v", scope)
		}
	}
}
