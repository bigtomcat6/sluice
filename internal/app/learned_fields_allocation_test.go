package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/strictselection"
)

// learnedAllocationDispatch drives the real allocation request edge with one
// extra top-level body member so a learned field can be observed.
func learnedAllocationDispatch(f *allocationAppFixture, sessionID, extra string) (*httptest.ResponseRecorder, error) {
	f.t.Helper()
	w := httptest.NewRecorder()
	raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"allocation"}]` + extra + `}`)
	err := f.d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"},
		http.Header{"X-Session-Id": []string{sessionID}}, raw)
	return w, err
}

// A learned non-removable field skips an allocation member before any
// credential, capacity, attempt row or binding write; the next member is sent
// exactly once. Once every member has learned it, the route is a zero-send 400.
func TestAllocationLearnedFieldSkipsMember(t *testing.T) {
	upstreamFake := &learnedUpstream{}
	upstreamFake.setReject("store")
	f := newAllocationAppFixture(t, allocationAppDocument(
		[]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 50*time.Millisecond)
	f.transport.set(upstreamFake.RoundTrip)
	const id = "allocation-learned"
	extra := `,"store":false`
	w, err := learnedAllocationDispatch(f, id, extra)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("first status=%d err=%v body=%s hosts=%v", w.Code, err, w.Body.String(), f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("first sends = %v", f.transport.hosts)
	}
	w, err = learnedAllocationDispatch(f, id, extra)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("second status=%d err=%v body=%s hosts=%v", w.Code, err, w.Body.String(), f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("second sends = %v", f.transport.hosts)
	}
	before := f.requestCount(id)
	w, err = learnedAllocationDispatch(f, id, extra)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("third status=%d err=%v body=%s hosts=%v", w.Code, err, w.Body.String(), f.transport.hosts)
	}
	if !strings.Contains(w.Body.String(), "thinking_unsupported") || !strings.Contains(w.Body.String(), "store") {
		t.Fatalf("third body %q lacks the typed refusal", w.Body.String())
	}
	if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("third sends = %v", f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if after := f.requestCount(id); after != before {
		t.Fatalf("all-skipped allocation request wrote a row: before=%d after=%d", before, after)
	}
}

func TestAllocationLearnedEvidenceDuringCapacityWaitDoesNotSkip(t *testing.T) {
	upstreamFake := &learnedUpstream{}
	upstreamFake.setReject("store")
	f := newAllocationAppFixture(t, allocationAppDocument(
		[]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 1), 10*time.Second)
	f.transport.set(upstreamFake.RoundTrip)
	f.limitConcurrency("a", 1)
	f.limitConcurrency("b", 1)
	a := f.occupy("occupant-a", "a", 1)
	b := f.occupy("occupant-b", "b", 1)
	defer a.Finish(capacity.Finish{})
	defer b.Finish(capacity.Finish{})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	body := json.RawMessage(`{"model":"build","store":false,"messages":[{"role":"user","content":"allocation"}]}`)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		_ = f.d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"}, sessionHeader("allocation-fence-wait"), body)
		done <- w
	}()
	capacityWaiterRegistered(t, f.d)
	route, err := f.runtime.Load().Graph().Route("build", "a")
	if err != nil {
		t.Fatal(err)
	}
	if !f.d.router.LearnUnknownField(route, storeSignal(t, body), body, f.d.router.NewEligibilityFence(protocol.OpenAIChat).For(route)) {
		t.Fatal("could not teach the target while allocation was waiting")
	}
	a.Finish(capacity.Finish{})
	w := <-done
	waitCompletionIdle(t, f.d.queue)
	if w.Code != http.StatusUnprocessableEntity || f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("admitted allocation status=%d a=%d b=%d body=%s", w.Code, f.transport.count("a.invalid"), f.transport.count("b.invalid"), w.Body.String())
	}
	b.Finish(capacity.Finish{})
	w, _ = learnedAllocationDispatch(f, "allocation-fence-later", `,"store":false`)
	if w.Code != http.StatusUnprocessableEntity || f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("later allocation status=%d a=%d b=%d body=%s", w.Code, f.transport.count("a.invalid"), f.transport.count("b.invalid"), w.Body.String())
	}
}

// The same learned evidence drives an instance plan: the exact instance target
// is skipped without a credential read or attempt row, and the compatible
// instance is sent once.
func TestInstanceLearnedFieldSkipsTarget(t *testing.T) {
	var sent []string
	mutate := func(doc *credentials.RouterDocument) {
		doc.Links[0].Route = []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "fake", Model: "small"}}
	}
	d, st := instanceDispatchFixtureDocument(t, 2, mutate, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		model := dispatchedModel(t, r)
		sent = append(sent, model)
		if len(sent) == 1 {
			return hotResponse(http.StatusUnprocessableEntity, `{"detail":[{"type":"extra_forbidden","loc":["body","store"]}]}`), nil
		}
		return instanceOK(model), nil
	}))
	body := json.RawMessage(`{"model":"build","store":false,"messages":[{"role":"user","content":"synthetic"}]}`)
	dispatch := func(session string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, sessionHeader(session), body)
		if err != nil && w.Code < 400 {
			t.Fatalf("instance dispatch: status=%d err=%v", w.Code, err)
		}
		waitCompletionIdle(t, d.queue)
		return w
	}
	if w := dispatch("instance-learned"); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("first status=%d body=%s", w.Code, w.Body.String())
	}
	if len(sent) != 1 || sent[0] != "vendor/large" {
		t.Fatalf("first sends=%v", sent)
	}
	w := dispatch("instance-learned")
	if w.Code == http.StatusBadRequest || len(sent) != 2 || sent[1] != "vendor/small" {
		t.Fatalf("second status=%d sends=%v body=%s", w.Code, sent, w.Body.String())
	}
	row, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 2))
	if err != nil {
		t.Fatal(err)
	}
	if row.AttemptCount != 1 || row.ModelID != "small" {
		t.Fatalf("second instance terminal = %+v", row)
	}
}

// The strict edge records for its exact frozen target and applies the learned
// skip on the next turn without a send.
func TestStrictLearnedFieldSkipsLaterTurn(t *testing.T) {
	templates := hotCatalog()
	calls := 0
	d, _, _, _, runtime := hotHarnessCatalogRT(t, seams{
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(http.StatusUnprocessableEntity, `{"detail":[{"type":"extra_forbidden","loc":["body","store"]}]}`), nil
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
	body := json.RawMessage(`{"model":"deepseek","store":false,"messages":[{"role":"user","content":"synthetic"}]}`)
	claimed := strictClaim(t, a, pair, "strict-learn-1", d)
	recorder := httptest.NewRecorder()
	if err := d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), body, a, claimed.Handle); err == nil {
		t.Fatal("strict synthetic rejection reported success")
	}
	if calls != 1 {
		t.Fatalf("first strict sends=%d", calls)
	}
	next := strictClaim(t, a, pair, "strict-learn-2", d)
	recorder = httptest.NewRecorder()
	err = d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), body, a, next.Handle)
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != "thinking_unsupported" || recorder.Code != http.StatusBadRequest {
		t.Fatalf("strict learned skip err=%v status=%d body=%s", err, recorder.Code, recorder.Body.String())
	}
	if calls != 1 {
		t.Fatalf("strict learned skip reached upstream: sends=%d", calls)
	}
	for _, want := range []string{"store"} {
		if !strings.Contains(recorder.Body.String(), want) {
			t.Fatalf("strict body %q lacks %q", recorder.Body.String(), want)
		}
	}
}

func TestStrictLearnedEvidenceRejectsHeldResponseAcrossABA(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	fake := &learnedUpstream{}
	fake.setReject("store")
	fake.setGate(func() {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	d, _ := learnedDispatcher(t, 1, fake, thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"})
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "build", "a", "build", d.runtime.Load()); err != nil {
		t.Fatal(err)
	}
	body := json.RawMessage(`{"model":"build","store":false,"messages":[{"role":"user","content":"synthetic"}]}`)
	rc := configured.RequestContext{EndpointID: "build", Resource: "chat", Protocol: protocol.OpenAIChat}
	send := func(handle string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		_ = d.DispatchStrict(ctx, w, rc, sessionHeader("strict-session"), body, a, handle)
		return w
	}
	old := strictMediaClaim(t, a, pair, "strict-old", "build", d)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- send(old.Handle) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("strict send never reached upstream")
	}
	doc, err := credentials.ReadRouter(routerPath(t, d))
	if err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"https://replacement.invalid/v1", "https://a.invalid/v1"} {
		for i := range doc.Providers {
			if doc.Providers[i].ID == "a" {
				doc.Providers[i].BaseURL = base
			}
		}
		if _, err := d.router.PutConfig(ctx, session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links, Schedules: &doc.Schedules, Groups: &doc.Groups}); err != nil {
			t.Fatal(err)
		}
	}
	fake.setGate(nil)
	close(release)
	if w := <-done; w.Code != http.StatusBadGateway || fake.count() != 1 {
		t.Fatalf("held strict rejection: status=%d sends=%d body=%s", w.Code, fake.count(), w.Body.String())
	}
	next := strictMediaClaim(t, a, pair, "strict-new", "build", d)
	if w := send(next.Handle); fake.count() != 2 || w.Code != http.StatusBadGateway {
		t.Fatalf("held strict response taught the recreated target: status=%d sends=%d body=%s", w.Code, fake.count(), w.Body.String())
	}
}

// The managed fixed edge is a fixed target: its exact target is never replaced,
// so a learned field is a zero-send 400 on the next turn.
func TestManagedLearnedFieldSkipsLaterTurn(t *testing.T) {
	templates := hotCatalog()
	calls := 0
	d, _, _, _, runtime := hotHarnessCatalogRT(t, seams{
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(http.StatusUnprocessableEntity, `{"detail":[{"type":"extra_forbidden","loc":["body","store"]}]}`), nil
		}),
	}, templates)
	authority, pair, _ := managedTestSetup(t, d, runtime)
	body := json.RawMessage(`{"model":"deepseek","store":false,"messages":[{"role":"user","content":"synthetic managed prompt"}]}`)
	send := func(root string) *httptest.ResponseRecorder {
		t.Helper()
		_, permit := managedClaimAndPermit(t, d, authority, pair, root)
		frozen := managedConsume(t, authority, permit.Receipt)
		return managedDispatch(d, authority, frozen, body)
	}
	if recorder := send("managed-learn-1"); recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("first managed status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if calls != 1 {
		t.Fatalf("first managed sends=%d", calls)
	}
	recorder := send("managed-learn-2")
	if recorder.Code != http.StatusBadRequest || calls != 1 {
		t.Fatalf("managed learned skip status=%d sends=%d body=%s", recorder.Code, calls, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "thinking_unsupported") || !strings.Contains(recorder.Body.String(), "store") {
		t.Fatalf("managed body %q lacks the typed refusal", recorder.Body.String())
	}
}

// The protocol spelling is part of the writing-form key; a different protocol
// or thinking style on the same provider/address/model never shares evidence.
func TestLearnedEvidenceScopedByWritingForm(t *testing.T) {
	upstreamFake := &learnedUpstream{}
	upstreamFake.setReject("store")
	d, _ := learnedDispatcher(t, 1, upstreamFake,
		thinkingTarget{id: "a", baseURL: "https://a.invalid/v1", upstream: "vendor/a"},
	)
	body := `{"model":"build","store":false,"messages":[{"role":"user","content":"x"}]}`
	if w := learnedDispatch(t, d, "learn-form", body); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("first status=%d body=%s", w.Code, w.Body.String())
	}
	doc, err := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	// Change only the configured thinking style of this exact provider: the same
	// address and wire model then become a different writing form.
	found := false
	for i := range doc.Providers {
		if doc.Providers[i].ID == "a" {
			doc.Providers[i].ThinkingStyle = "deepseek"
			found = true
		}
	}
	if !found {
		t.Fatal("fixture provider a missing")
	}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links, Schedules: &doc.Schedules, Groups: &doc.Groups}); err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
	if w := learnedDispatch(t, d, "learn-form", body); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("writing-form change reused evidence: status=%d body=%s", w.Code, w.Body.String())
	}
}
