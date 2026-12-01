package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
)

// A still-live provider binding cannot make an invalid recorded occurrence
// override the current entry or attach allocation facts to an outside send.
func TestReviewFixAllocationContinuationInvalidSourceUsesCurrentEntry(t *testing.T) {
	for _, change := range []string{"reordered occurrence", "all allocation removed", "group replaced", "rule epoch changed", "binding revision stale"} {
		t.Run(change, func(t *testing.T) {
			var sends [3]atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for i, id := range []string{"a", "b", "c"} {
					if r.URL.Path == "/"+id+"/v1/chat/completions" {
						sends[i].Add(1)
						w.Header().Set("Content-Type", "application/json")
						_, _ = fmt.Fprint(w, hotOK)
						return
					}
				}
				t.Errorf("unexpected upstream path %s", r.URL.Path)
				http.NotFound(w, r)
			}))
			defer server.Close()
			doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}, {Provider: "c"}}, allocationSequentialAB(), 2)
			ttl := 300
			for i := range doc.Providers {
				doc.Providers[i].CacheTTLSeconds = &ttl
				doc.Providers[i].BaseURL = server.URL + "/" + doc.Providers[i].ID + "/v1"
			}
			f := newAllocationAppFixture(t, doc, time.Second, func(s *seams) { s.roundTrip = http.DefaultTransport })
			const id = "review-invalid-source"
			if w, err := f.dispatch(id); err != nil || w.Code != http.StatusOK || sends[0].Load() != 1 {
				t.Fatalf("first allocation turn: status=%d err=%v sends=%d/%d/%d", w.Code, err, sends[0].Load(), sends[1].Load(), sends[2].Load())
			}
			waitCompletionIdle(t, f.d.queue)
			before, err := f.st.LoadAllocationState(context.Background(), f.sessionHash(id), "build")
			if err != nil || before.Continuation == nil || len(before.Bindings) != 1 {
				t.Fatalf("initial allocation evidence: %+v err=%v", before, err)
			}
			switch change {
			case "reordered occurrence":
				doc.Links[0].Route = []routepolicy.Card{{Provider: "c"}, {Group: "pool"}}
			case "all allocation removed":
				doc.Links[0].Route = []routepolicy.Card{{Provider: "c"}, {Provider: "a"}}
				doc.Groups = nil
			case "group replaced":
				doc.Groups[0].ID = "replacement"
				doc.Links[0].Route = []routepolicy.Card{{Provider: "c"}, {Group: "replacement"}}
			case "rule epoch changed":
				doc.Groups[0].Mode = "balanced"
			case "binding revision stale":
				if _, err := f.db.Exec(`UPDATE allocation_bindings SET revision=revision+1 WHERE session_hash=? AND endpoint_id='build'`, f.sessionHash(id)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.d.router.PutConfig(context.Background(), session.ConfigUpdate{
				BaseRevision: f.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers,
				Links: doc.Links, Schedules: &doc.Schedules, Groups: &doc.Groups,
			}); err != nil {
				t.Fatal(err)
			}
			if change == "rule epoch changed" || change == "binding revision stale" {
				if _, err := f.d.router.Pin(context.Background(), "build", "c", ""); err != nil {
					t.Fatal(err)
				}
			}
			before, err = f.st.LoadAllocationState(context.Background(), f.sessionHash(id), "build")
			if err != nil {
				t.Fatal(err)
			}
			turn, err := f.st.LoadTurnBinding(context.Background(), f.sessionHash(id), "build")
			if err != nil {
				t.Fatal(err)
			}
			f.clock.advance(time.Second)
			request, err := gateway.ValidateRequest([]byte(`{"model":"build","messages":[{"role":"user","content":"allocation"},{"role":"assistant","content":"allocation"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			path, live, err := f.d.router.AllocationContinuationEntry(context.Background(), "build", f.sessionHash(id), request, f.clock.now())
			if err != nil || path != nil || live {
				t.Fatalf("invalid source remained authoritative: path=%+v live=%v err=%v", path, live, err)
			}
			checked, err := f.st.LoadAllocationState(context.Background(), f.sessionHash(id), "build")
			if err != nil || !reflect.DeepEqual(before, checked) || f.requestCount(id) != 1 {
				t.Fatalf("entry precheck mutated durable state: before=%+v after=%+v err=%v", before, checked, err)
			}
			checkedTurn, err := f.st.LoadTurnBinding(context.Background(), f.sessionHash(id), "build")
			if err != nil || turn != checkedTurn {
				t.Fatalf("entry precheck changed activity/TTL: before=%+v after=%+v err=%v", turn, checkedTurn, err)
			}
			w, err := reviewContinuationResponse(t, f, id)
			if err != nil || w.Code != http.StatusOK || sends[0].Load() != 1 || sends[1].Load() != 0 || sends[2].Load() != 1 {
				t.Fatalf("invalid source continuation: status=%d err=%v sends=%d/%d/%d; want 200 on c", w.Code, err, sends[0].Load(), sends[1].Load(), sends[2].Load())
			}
			waitCompletionIdle(t, f.d.queue)
			after, err := f.st.LoadAllocationState(context.Background(), f.sessionHash(id), "build")
			if err != nil || after.HeadRequestID == nil || after.Continuation != nil || len(after.Bindings) != 1 || after.Bindings[0] != before.Bindings[0] {
				t.Fatalf("outside send changed allocation bindings: before=%+v after=%+v err=%v", before, after, err)
			}
			detail, err := f.st.ReadHistoryDetail(context.Background(), *after.HeadRequestID)
			if err != nil || detail.Allocation != nil || len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "c" {
				t.Fatalf("outside send allocation facts: %+v err=%v", detail, err)
			}
			if detail.Request.TurnKind != "continuation" {
				t.Fatalf("source invalidation changed the real turn kind: %s", detail.Request.TurnKind)
			}
			if record, err := f.st.LoadAllocationRecord(context.Background(), *after.HeadRequestID); err != nil || record != nil {
				t.Fatalf("outside send fabricated allocation record: %+v err=%v", record, err)
			}
		})
	}
}

func TestReviewFixAllocationContinuationSourceRaces(t *testing.T) {
	for _, race := range []string{"publication before legacy Begin", "new head before legacy Begin", "publication after allocation freeze", "new head after allocation freeze", "binding revision after allocation freeze"} {
		t.Run(race, func(t *testing.T) {
			doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}, {Provider: "c"}}, allocationSequentialAB(), 2)
			ttl := 300
			for i := range doc.Providers {
				doc.Providers[i].CacheTTLSeconds = &ttl
			}
			var armed atomic.Bool
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			t.Cleanup(unblock)
			target := "c"
			if race == "publication after allocation freeze" || race == "new head after allocation freeze" || race == "binding revision after allocation freeze" {
				target = "a"
			}
			f := newAllocationAppFixture(t, doc, time.Second, func(s *seams) {
				s.resolveCredential = func(ctx context.Context, ref credentials.Ref) (string, error) {
					if ref.ProviderID == target && armed.CompareAndSwap(true, false) {
						close(entered)
						select {
						case <-release:
						case <-ctx.Done():
							return "", ctx.Err()
						}
					}
					return credentials.Resolve(ctx, ref)
				}
			})
			const id = "review-source-race"
			if w, err := f.dispatch(id); err != nil || w.Code != http.StatusOK {
				t.Fatalf("initial allocation: status=%d err=%v", w.Code, err)
			}
			waitCompletionIdle(t, f.d.queue)
			publish := func(route []routepolicy.Card) {
				t.Helper()
				doc.Links[0].Route = route
				if _, err := f.d.router.PutConfig(context.Background(), session.ConfigUpdate{
					BaseRevision: f.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers,
					Links: doc.Links, Schedules: &doc.Schedules, Groups: &doc.Groups,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if target == "c" {
				publish([]routepolicy.Card{{Provider: "c"}, {Group: "pool"}})
			}
			if err := f.d.router.EnsurePrimary(context.Background(), "build"); err != nil {
				t.Fatal(err)
			}
			armed.Store(true)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			done := make(chan allocationDispatchResult, 1)
			go func() {
				w := httptest.NewRecorder()
				raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"allocation"},{"role":"assistant","content":"allocation"}],"stream":false}`)
				err := f.d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": []string{id}}, raw)
				done <- allocationDispatchResult{w: w, err: err}
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("credential preflight did not reach the barrier")
			}
			switch race {
			case "publication before legacy Begin":
				publish([]routepolicy.Card{{Group: "pool"}, {Provider: "c"}})
			case "new head before legacy Begin":
				if _, err := f.d.router.Pin(ctx, "build", "b", ""); err != nil {
					t.Fatal(err)
				}
				if w, err := f.dispatch(id); err != nil || w.Code != http.StatusOK {
					t.Fatalf("new provider-only head: status=%d err=%v", w.Code, err)
				}
				waitCompletionIdle(t, f.d.queue)
				if _, err := f.d.router.Unpin(ctx, "build"); err != nil {
					t.Fatal(err)
				}
			case "publication after allocation freeze":
				publish([]routepolicy.Card{{Provider: "c"}, {Group: "pool"}})
			case "new head after allocation freeze":
				if _, err := f.d.router.Pin(ctx, "build", "c", ""); err != nil {
					t.Fatal(err)
				}
				if w, err := f.dispatch(id); err != nil || w.Code != http.StatusOK {
					t.Fatalf("new outside head: status=%d err=%v", w.Code, err)
				}
				waitCompletionIdle(t, f.d.queue)
			case "binding revision after allocation freeze":
				if _, err := f.db.Exec(`UPDATE allocation_bindings SET revision=revision+1 WHERE session_hash=? AND endpoint_id='build'`, f.sessionHash(id)); err != nil {
					t.Fatal(err)
				}
			}
			unblock()
			var result allocationDispatchResult
			select {
			case result = <-done:
			case <-ctx.Done():
				t.Fatal("entry transition deadlocked")
			}
			if target == "a" {
				var appErr *Error
				if !errors.As(result.err, &appErr) || appErr.Code != "config_changed" || result.w.Code != http.StatusServiceUnavailable || f.transport.count("a.invalid") != 1 {
					t.Fatalf("revoked frozen source sent: status=%d err=%v hosts=%v", result.w.Code, result.err, f.transport.hosts)
				}
			} else {
				if result.err != nil || result.w.Code != http.StatusOK || f.transport.count("c.invalid") != 0 {
					t.Fatalf("stale legacy entry survived: status=%d err=%v hosts=%v", result.w.Code, result.err, f.transport.hosts)
				}
				if race == "publication before legacy Begin" && f.transport.count("a.invalid") != 2 || race == "new head before legacy Begin" && f.transport.count("b.invalid") != 2 {
					t.Fatalf("new authority was not used: hosts=%v", f.transport.hosts)
				}
			}
			for _, scope := range f.d.runtime.Capacity().Snapshot(0).Scopes {
				if scope.InFlight != 0 || scope.Waiting != 0 {
					t.Fatalf("entry transition leaked capacity: %+v", scope)
				}
			}
		})
	}
}

func TestReviewFixAllocationContinuationMetadataErrorIsNotLegacy(t *testing.T) {
	doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}, {Provider: "c"}}, allocationSequentialAB(), 2)
	f := newAllocationAppFixture(t, doc, time.Second)
	const id = "review-source-store-error"
	if w, err := f.dispatch(id); err != nil || w.Code != http.StatusOK {
		t.Fatalf("initial allocation: status=%d err=%v", w.Code, err)
	}
	waitCompletionIdle(t, f.d.queue)
	doc.Links[0].Route = []routepolicy.Card{{Provider: "c"}, {Provider: "a"}}
	doc.Groups = nil
	if _, err := f.d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: f.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers,
		Links: doc.Links, Schedules: &doc.Schedules, Groups: &doc.Groups,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`ALTER TABLE allocation_continuations RENAME TO unavailable_continuations`); err != nil {
		t.Fatal(err)
	}
	w, err := reviewContinuationResponse(t, f, id)
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != "store_unavailable" || w.Code != http.StatusServiceUnavailable || f.requestCount(id) != 1 || f.transport.count("a.invalid") != 1 || f.transport.count("c.invalid") != 0 {
		t.Fatalf("metadata failure silently fell back: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
	}
}

func TestReviewFixAllocationContinuationKeepsValidPathAcrossCosmeticPublishAndPin(t *testing.T) {
	doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}, {Provider: "c"}}, allocationSequentialAB(), 2)
	f := newAllocationAppFixture(t, doc, time.Second)
	const id = "review-source-cosmetic"
	if w, err := f.dispatch(id); err != nil || w.Code != http.StatusOK {
		t.Fatalf("initial allocation: status=%d err=%v", w.Code, err)
	}
	waitCompletionIdle(t, f.d.queue)
	before, err := f.st.LoadAllocationState(context.Background(), f.sessionHash(id), "build")
	if err != nil || before.Continuation == nil || len(before.Bindings) != 1 {
		t.Fatalf("initial allocation source: %+v err=%v", before, err)
	}
	doc.Groups[0].Name = "Renamed pool"
	limit := 1
	doc.Providers[0].Limits = &credentials.RouterLimits{Concurrency: &limit}
	if _, err := f.d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: f.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers,
		Links: doc.Links, Schedules: &doc.Schedules, Groups: &doc.Groups,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.router.Pin(context.Background(), "build", "c", ""); err != nil {
		t.Fatal(err)
	}
	published, err := f.st.LoadAllocationState(context.Background(), f.sessionHash(id), "build")
	if err != nil || !reflect.DeepEqual(before.Bindings, published.Bindings) || !reflect.DeepEqual(before.Continuation, published.Continuation) {
		t.Fatalf("cosmetic publication changed source/epoch: before=%+v after=%+v err=%v", before, published, err)
	}
	if w, err := reviewContinuationResponse(t, f, id); err != nil || w.Code != http.StatusOK || f.transport.count("a.invalid") != 2 || f.transport.count("c.invalid") != 0 {
		t.Fatalf("valid source lost precedence: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	after, err := f.st.LoadAllocationState(context.Background(), f.sessionHash(id), "build")
	if err != nil || len(after.Bindings) != 1 || after.Bindings[0].Member != before.Bindings[0].Member || after.Bindings[0].RuleEpoch != before.Bindings[0].RuleEpoch ||
		after.Continuation == nil || !reflect.DeepEqual(before.Continuation.Source, after.Continuation.Source) {
		t.Fatalf("valid continuation lost its member/source: before=%+v after=%+v err=%v", before, after, err)
	}
}

func TestReviewFixAllocationContinuationFailedProviderOnlyUsesTree(t *testing.T) {
	doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}, {Provider: "c"}}, allocationSequentialAB(), 1)
	ttl := 300
	for i := range doc.Providers {
		doc.Providers[i].CacheTTLSeconds = &ttl
	}
	f := newAllocationAppFixture(t, doc, time.Second)
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "c.invalid" {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	})
	if _, err := f.d.router.Pin(context.Background(), "build", "c", ""); err != nil {
		t.Fatal(err)
	}
	const id = "review-source-failed"
	if w, err := f.dispatch(id); err == nil || w.Code != http.StatusBadGateway || f.transport.count("c.invalid") != 1 {
		t.Fatalf("first provider-only send did not fail: status=%d err=%v", w.Code, err)
	}
	waitCompletionIdle(t, f.d.queue)
	if _, err := f.d.router.Unpin(context.Background(), "build"); err != nil {
		t.Fatal(err)
	}
	if w, err := reviewContinuationResponse(t, f, id); err != nil || w.Code != http.StatusOK || f.transport.count("a.invalid") != 1 || f.transport.count("c.invalid") != 1 {
		t.Fatalf("failed provider-only continuation did not re-enter tree: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
	}
}
