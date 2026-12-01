package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	"sluice/internal/gateway"
	"sluice/internal/managedselection"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/strictselection"
	"sluice/internal/upstream"
)

func publishExclusive(t *testing.T, f *allocationAppFixture, enabled bool) {
	t.Helper()
	doc, err := credentials.ReadRouter(f.path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: f.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links, Groups: &doc.Groups, UpstreamAccountExclusive: &enabled})
	if err != nil {
		t.Fatal(err)
	}
}

// Real loopback data listener -> dispatcher -> loopback SSE upstream, with real
// credentials, SQLite attempts, capacity ledger and body lifecycle on all edges.
func TestUpstreamAccountExclusiveProductionEntries(t *testing.T) {
	for _, mode := range []string{"ordinary", "instance", "allocation", "strict", "managed"} {
		t.Run(mode, func(t *testing.T) {
			type arrival struct {
				key     string
				release func()
			}
			arrivals := make(chan arrival, 8)
			var activeA, maxA atomic.Int32
			var overlap atomic.Bool
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				if key != "KEY_a" && key != "KEY_b" {
					http.Error(w, "synthetic auth rejected", 401)
					return
				}
				if key == "KEY_a" {
					n := activeA.Add(1)
					for old := maxA.Load(); n > old && !maxA.CompareAndSwap(old, n); old = maxA.Load() {
					}
					defer activeA.Add(-1)
				} else if activeA.Load() != 0 {
					overlap.Store(true)
				}
				release := make(chan struct{})
				var once sync.Once
				arrivals <- arrival{key, func() { once.Do(func() { close(release) }) }}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"synthetic\",\"model\":\"wire\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"}}]}\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				case <-ctx.Done():
					return
				}
				fmt.Fprint(w, "data: {\"id\":\"synthetic\",\"model\":\"wire\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer up.Close()
			var groups []routepolicy.Group
			route := []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
			if mode == "allocation" {
				groups = []routepolicy.Group{{ID: "pool", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: route}}
				route = []routepolicy.Card{{Group: "pool"}}
			}
			doc := allocationAppDocument(route, groups, 1)
			doc.Models[0].ContextLimit = 10000 // Includes the existing instance input allowance.
			if mode == "instance" {
				doc.Links[0].SpecMode = routepolicy.SpecModeMin
				for i := range doc.Links[0].Route {
					doc.Links[0].Route[i].Model = "m1"
				}
			}
			limit := 4
			for i := range doc.Providers {
				doc.Providers[i].BaseURL = up.URL + "/" + doc.Providers[i].ID
				doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &limit}
			}
			doc.Links = append(doc.Links, credentials.RouterLink{ID: "broute", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Provider: "b"}}, Attempts: 1})
			f := newAllocationAppFixture(t, doc, 5*time.Second)
			publishExclusive(t, f, true)
			if mode == "allocation" {
				f.seedBinding("B", "pool", "provider", "b")
			}
			f.transport.set(http.DefaultTransport.RoundTrip)
			authority := strictselection.NewAuthority()
			managed := managedselection.NewAuthority()
			data := httptest.NewUnstartedServer(nil)
			data.Config.Handler = &dataHandler{runtime: f.runtime, hostPort: data.Listener.Addr().String(), token: "synthetic-data-token", dispatcher: f.d, limiter: gateway.NewLimiter(16), strict: authority, managed: managed}
			data.Start()
			defer data.Close()
			start := func(id, provider string) <-chan error {
				endpoint, handle := "build", ""
				token := "synthetic-data-token"
				if provider == "b" && (mode == "ordinary" || mode == "instance") {
					endpoint = "broute"
				}
				if mode == "strict" {
					pair, err := authority.Register("client-"+id, "/synthetic/"+id)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := authority.SetSelection(pair.Scope.ID, 0, "build", provider, "build", f.runtime.Load()); err != nil {
						t.Fatal(err)
					}
					claim, err := authority.Claim(ctx, pair.Capability, strictselection.ClaimInput{Session: id, HumanRoot: "root-" + id, Endpoint: "build", Model: "build"}, f.d)
					if err != nil {
						t.Fatal(err)
					}
					handle = claim.Handle
				}
				if mode == "managed" {
					pair, err := managed.Pair("client-"+id, "/synthetic/"+id, "1")
					if err != nil {
						t.Fatal(err)
					}
					target := managedselection.Target{Kind: managedselection.TargetAPI, Endpoint: "build", Provider: provider, Model: "m1", ConfigRevision: f.runtime.Load().Revision()}
					if _, err := managed.SetSelection(pair.Scope.ScopeID, "0", target, managedTestValidator(f.runtime)); err != nil {
						t.Fatal(err)
					}
					claim, err := managed.Claim(ctx, pair.Capability, managedselection.ClaimRequest{SelectionRevision: "1", Session: id, Affinity: id, HumanRoot: "root-" + id}, managedFreezer{f.d})
					if err != nil {
						t.Fatal(err)
					}
					permit, err := managed.Permit(pair.Capability, managedselection.SendPermitRequest{BindingID: claim.BindingID, RequestID: "request-" + id}, data.URL)
					if err != nil {
						t.Fatal(err)
					}
					token = permit.Receipt
				}
				result := make(chan error, 1)
				go func() {
					path, body, terminal := "/v1/chat/completions", `{"model":"`+endpoint+`","stream":true,"messages":[{"role":"user","content":"synthetic"}]}`, "[DONE]"
					if mode == "managed" {
						path, body, terminal = "/v1/responses", `{"model":"build","stream":true,"input":"synthetic"}`, "response.completed"
					}
					req, _ := http.NewRequestWithContext(ctx, "POST", data.URL+path, strings.NewReader(body))
					req.Header.Set("Authorization", "Bearer "+token)
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("X-Session-Id", id)
					if handle != "" {
						req.Header.Set("X-ModelRouter-Strict-Handle", handle)
					}
					resp, err := data.Client().Do(req)
					if err != nil {
						result <- err
						return
					}
					defer resp.Body.Close()
					reply, err := io.ReadAll(resp.Body)
					if err == nil && (resp.StatusCode != 200 || !strings.Contains(string(reply), terminal)) {
						err = fmt.Errorf("data status %d: %s", resp.StatusCode, reply)
					}
					result <- err
				}()
				return result
			}
			arrivalA := func(done <-chan error) arrival {
				select {
				case a := <-arrivals:
					if a.key != "KEY_a" {
						t.Fatal("B overlapped A")
					}
					return a
				case err := <-done:
					t.Fatalf("A ended before reaching upstream: %v", err)
					return arrival{}
				case <-ctx.Done():
					t.Fatal("A was serialized or never sent")
					return arrival{}
				}
			}
			first := start("A1", "a")
			a1 := arrivalA(first)
			defer a1.release()
			second := start("A2", "a")
			a2 := arrivalA(second)
			defer a2.release()
			third := start("B", "b")
			f.waitCapacityWaiter()
			a1.release()
			if err := <-first; err != nil {
				t.Fatal(err)
			}
			select {
			case a := <-arrivals:
				a.release()
				t.Fatal("B sent before last A body closed")
			case <-time.After(30 * time.Millisecond):
			}
			a2.release()
			if err := <-second; err != nil {
				t.Fatal(err)
			}
			select {
			case b := <-arrivals:
				if b.key != "KEY_b" {
					t.Fatal("wrong waiting account")
				}
				b.release()
			case <-ctx.Done():
				t.Fatal("B never received released origin")
			}
			if err := <-third; err != nil {
				t.Fatal(err)
			}
			if overlap.Load() || maxA.Load() < 2 {
				t.Fatalf("overlap=%v maximum A concurrency=%d", overlap.Load(), maxA.Load())
			}
			waitCompletionIdle(t, f.d.queue)
			for _, scope := range f.runtime.Capacity().Snapshot(0).Scopes {
				if scope.InFlight != 0 || scope.Waiting != 0 {
					t.Fatalf("leaked ledger: %+v", scope)
				}
			}
		})
	}
}

func TestUpstreamAllocationCommitKeyDriftRefundsBeforeRequeue(t *testing.T) {
	groups := []routepolicy.Group{{ID: "pool", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}}}}
	doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, groups, 1)
	limit := 4
	doc.Providers[0].Limits = &credentials.RouterLimits{Concurrency: &limit}
	var armed atomic.Bool
	var reads atomic.Int32
	f := newAllocationAppFixture(t, doc, 5*time.Second, func(s *seams) {
		s.resolveCredential = func(_ context.Context, ref credentials.Ref) (string, error) {
			if armed.Load() && ref.ProviderID == "a" {
				if reads.Add(1) == 1 {
					return "old-key", nil
				}
				return "new-key", nil
			}
			return credentials.Resolve(context.Background(), ref)
		}
	})
	publishExclusive(t, f, true)
	armed.Store(true)
	old, err := f.runtime.Capacity().TryAcquire(capacity.Holder{Session: "old", Route: "build"}, capacity.Want{Provider: "a", Model: "m1", CredentialDigest: credentials.CredentialDigest("old-key")})
	if err != nil {
		t.Fatal(err)
	}
	defer old.Finish(capacity.Finish{})
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer new-key" {
			t.Error("sent stale credential")
		}
		return hotResponse(200, hotOK), nil
	})
	done := f.dispatchAsync(context.Background(), "rotated")
	f.waitCapacityWaiter()
	old.Finish(capacity.Finish{})
	select {
	case result := <-done:
		if result.err != nil || result.w.Code != 200 {
			t.Fatalf("rotation: %d %v", result.w.Code, result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("rotation held its stale ticket while waiting")
	}
	waitCompletionIdle(t, f.d.queue)
	row := f.requestRow("rotated")
	detail, err := f.st.ReadHistoryDetail(context.Background(), row.RequestID)
	if err != nil || len(detail.Attempts) != 1 {
		t.Fatalf("key drift manufactured an attempt: %+v %v", detail, err)
	}
}

func TestUpstreamExclusiveTransportFailureReleases(t *testing.T) {
	doc := allocationAppDocument([]routepolicy.Card{{Provider: "a"}}, nil, 1)
	f := newAllocationAppFixture(t, doc, time.Second)
	publishExclusive(t, f, true)
	f.transport.set(func(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("synthetic transport failure") })
	_, _ = f.dispatch("failed")
	ticket, err := f.runtime.Capacity().TryAcquire(capacity.Holder{}, capacity.Want{Provider: "a", Model: "m1", CredentialDigest: credentials.CredentialDigest("different-key")})
	if err != nil {
		t.Fatalf("failure leaked identity: %v", err)
	}
	ticket.Finish(capacity.Finish{})
}

func TestUpstreamExclusiveLiveEnableScenarios(t *testing.T) {
	for _, finishBeforeEnable := range []bool{true, false} {
		t.Run(fmt.Sprint("finish_before_enable=", finishBeforeEnable), func(t *testing.T) {
			doc := allocationAppDocument([]routepolicy.Card{{Provider: "a"}}, nil, 1)
			doc.Providers[1].BaseURL = doc.Providers[0].BaseURL
			limit := 4
			for i := range doc.Providers {
				doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &limit}
			}
			doc.Links = append(doc.Links, credentials.RouterLink{ID: "broute", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Provider: "b"}}, Attempts: 1})
			f := newAllocationAppFixture(t, doc, 5*time.Second)
			type arrival struct {
				key     string
				release func()
			}
			arrivals := make(chan arrival, 4)
			f.transport.set(func(r *http.Request) (*http.Response, error) {
				release := make(chan struct{})
				var once sync.Once
				arrivals <- arrival{r.Header.Get("Authorization"), func() { once.Do(func() { close(release) }) }}
				select {
				case <-release:
					return hotResponse(200, hotOK), nil
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := func(id, endpoint string) <-chan error {
				done := make(chan error, 1)
				go func() {
					w := httptest.NewRecorder()
					done <- f.d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {id}}, json.RawMessage(`{"model":"`+endpoint+`","messages":[{"role":"user","content":"synthetic"}]}`))
				}()
				return done
			}
			next := func() arrival {
				select {
				case a := <-arrivals:
					return a
				case <-ctx.Done():
					t.Fatal("send never arrived")
					return arrival{}
				}
			}
			first := start("A1", "build")
			a1 := next()
			defer a1.release()
			second := start("B1", "broute")
			b1 := next()
			defer b1.release()
			if a1.key == b1.key {
				t.Fatal("fixture did not use distinct identities")
			}
			if finishBeforeEnable {
				b1.release()
				if err := <-second; err != nil {
					t.Fatal(err)
				}
			}
			publishExclusive(t, f, true)
			third := start("A2", "build")
			if !finishBeforeEnable {
				f.waitCapacityWaiter()
				b1.release()
				if err := <-second; err != nil {
					t.Fatal(err)
				}
				select {
				case a := <-arrivals:
					a.release()
					t.Fatal("drain latch cleared with one identity still live")
				case <-time.After(25 * time.Millisecond):
				}
				a1.release()
				if err := <-first; err != nil {
					t.Fatal(err)
				}
			}
			a2 := next()
			if a2.key != a1.key {
				t.Fatal("continuing request changed active account")
			}
			a2.release()
			if err := <-third; err != nil {
				t.Fatal(err)
			}
			if finishBeforeEnable {
				a1.release()
				if err := <-first; err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestUpstreamExclusiveCancelledCommunicationReleases(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Provider: "a"}}, nil, 1), time.Second)
	publishExclusive(t, f, true)
	entered := make(chan struct{})
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		close(entered)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := f.dispatchAsync(ctx, "cancel-live")
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no live send")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation did not settle")
	}
	ticket, err := f.runtime.Capacity().TryAcquire(capacity.Holder{}, capacity.Want{Provider: "a", Model: "m1", CredentialDigest: credentials.CredentialDigest("new-account-key")})
	if err != nil {
		t.Fatalf("cancel leaked live identity: %v", err)
	}
	ticket.Finish(capacity.Finish{})
}

func TestUpstreamExclusiveOriginDriftBeforeSendRefunds(t *testing.T) {
	doc := allocationAppDocument([]routepolicy.Card{{Provider: "a"}}, nil, 1)
	doc.Providers[1].BaseURL = doc.Providers[0].BaseURL
	f := newAllocationAppFixture(t, doc, time.Second)
	publishExclusive(t, f, true)
	real := upstream.PrepareNativeRequest
	f.d.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, hash string) (upstream.PreparedRequest, error) {
		prepared, err := real(route, body, stream, key, hash)
		current, readErr := credentials.ReadRouter(f.path)
		if readErr != nil {
			return prepared, readErr
		}
		current.Providers[0].BaseURL = "https://moved.invalid/v1"
		_, publishErr := f.d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: f.runtime.Load().Revision(), Models: current.Models, Providers: current.Providers, Links: current.Links})
		if publishErr != nil {
			return prepared, publishErr
		}
		return prepared, err
	}
	f.transport.set(func(*http.Request) (*http.Response, error) {
		t.Error("drifted target reached transport")
		return hotResponse(200, hotOK), nil
	})
	w, err := f.dispatch("moved")
	if err == nil || w.Code != 503 {
		t.Fatalf("drift should stop before send: %d %v", w.Code, err)
	}
	for _, provider := range []string{"a", "b"} {
		ticket, err := f.runtime.Capacity().TryAcquire(capacity.Holder{}, capacity.Want{Provider: provider, Model: "m1", CredentialDigest: credentials.CredentialDigest("after-drift")})
		if err != nil {
			t.Fatalf("old/new origin leaked after drift: %v", err)
		}
		ticket.Finish(capacity.Finish{})
	}
	waitCompletionIdle(t, f.d.queue)
	row := f.requestRow("moved")
	detail, err := f.st.ReadHistoryDetail(context.Background(), row.RequestID)
	if err != nil || len(detail.Attempts) != 1 || detail.Attempts[0].DispatchStarted == nil || *detail.Attempts[0].DispatchStarted {
		t.Fatalf("drift durable unsent fact: %+v %v", detail, err)
	}
}

func TestUpstreamExclusiveEnableRevokesPendingSendWithoutSelfDrain(t *testing.T) {
	doc := allocationAppDocument([]routepolicy.Card{{Provider: "a"}}, nil, 1)
	doc.Providers[1].BaseURL = doc.Providers[0].BaseURL
	limit := 4
	for i := range doc.Providers {
		doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &limit}
	}
	doc.Providers[1].Limits.Rates = []credentials.RouterRate{{Unit: "requests", Per: "minute", Limit: 1}}
	doc.Links = append(doc.Links, credentials.RouterLink{ID: "broute", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Provider: "b"}}, Attempts: 1})
	f := newAllocationAppFixture(t, doc, 5*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	startedA, releaseA, pendingB, resumeB := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce, resumeOnce sync.Once
	unblockA := func() { releaseOnce.Do(func() { close(releaseA) }) }
	defer unblockA()
	unblockB := func() { resumeOnce.Do(func() { close(resumeB) }) }
	defer unblockB()
	real := upstream.PrepareNativeRequest
	f.d.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, hash string) (upstream.PreparedRequest, error) {
		prepared, err := real(route, body, stream, key, hash)
		if route.ProviderID == "b" {
			close(pendingB)
			select {
			case <-resumeB:
			case <-ctx.Done():
				return prepared, ctx.Err()
			}
		}
		return prepared, err
	}
	var bSends atomic.Int32
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") == "Bearer KEY_a" {
			close(startedA)
			select {
			case <-releaseA:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		} else {
			bSends.Add(1)
		}
		return hotResponse(200, hotOK), nil
	})
	first := f.dispatchAsync(ctx, "active-a")
	select {
	case <-startedA:
	case <-ctx.Done():
		t.Fatal("A never sent")
	}
	second := make(chan error, 1)
	go func() {
		w := httptest.NewRecorder()
		second <- f.d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"pending-b"}}, json.RawMessage(`{"model":"broute","messages":[{"role":"user","content":"synthetic"}]}`))
	}()
	select {
	case <-pendingB:
	case <-ctx.Done():
		t.Fatal("B never reserved")
	}
	publishExclusive(t, f, true)
	unblockB()
	f.waitCapacityWaiter()
	if bSends.Load() != 0 {
		t.Fatal("pending B sent through newly latched drain")
	}
	unblockA()
	select {
	case result := <-first:
		if result.err != nil {
			t.Fatal(result.err)
		}
	case <-ctx.Done():
		t.Fatal("A did not finish")
	}
	select {
	case err := <-second:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("B kept its own revoked lease while draining")
	}
	if bSends.Load() != 1 {
		t.Fatalf("B sends=%d", bSends.Load())
	}
	for _, scope := range f.runtime.Capacity().Snapshot(0).Scopes {
		if scope.Key.Provider == "b" && scope.Key.Model == "" && len(scope.Rates) > 0 && scope.Rates[0].Used != 1 {
			t.Fatalf("revoked pending reservation was charged: %+v", scope)
		}
	}
}

func TestUpstreamAllocationUnusedCredentialFailureStaysCandidateLocal(t *testing.T) {
	groups := []routepolicy.Group{{ID: "pool", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}}}
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, groups, 1), time.Second, func(s *seams) {
		s.resolveCredential = func(ctx context.Context, ref credentials.Ref) (string, error) {
			if ref.ProviderID == "b" {
				return "", &credentials.Error{Code: credentials.CodeMissing}
			}
			return credentials.Resolve(ctx, ref)
		}
	})
	publishExclusive(t, f, true)
	w, err := f.dispatch("candidate-local")
	if err != nil || w.Code != 200 {
		t.Fatalf("unused candidate poisoned whole group: %d %v", w.Code, err)
	}
	inspection := f.runtime.Capacity().Inspect(capacity.Holder{}, []capacity.Want{{Provider: "b", Model: "m1"}})
	if load := inspection.Entries[0]; load.Provider.Pending != 0 || load.Provider.Inflight != 0 {
		t.Fatalf("failed credential took capacity: %+v", load)
	}
}

func TestUpstreamAllocationCursorKeyDriftPreservesWaitFacts(t *testing.T) {
	groups := []routepolicy.Group{{ID: "pool", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}}}
	doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, groups, 2)
	limit := 4
	doc.Providers[1].Limits = &credentials.RouterLimits{Concurrency: &limit}
	doc.Providers[1].Auth = credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "EXCLUSIVE_ENV_LATE_B"}
	t.Setenv("EXCLUSIVE_ENV_LATE_B", "old-key")
	var armed atomic.Bool
	var reads atomic.Int32
	f := newAllocationAppFixture(t, doc, 5*time.Second, func(s *seams) {
		s.resolveCredential = func(ctx context.Context, ref credentials.Ref) (string, error) {
			if armed.Load() && ref.Env == "EXCLUSIVE_ENV_LATE_B" {
				if reads.Add(1) <= 2 {
					return "old-key", nil
				}
				return "new-key", nil
			}
			return credentials.Resolve(ctx, ref)
		}
	})
	publishExclusive(t, f, true)
	old, err := f.runtime.Capacity().TryAcquire(capacity.Holder{Session: "old-b", Route: "build"}, capacity.Want{Provider: "b", Model: "m1", CredentialDigest: credentials.CredentialDigest("old-key")})
	if err != nil {
		t.Fatal(err)
	}
	old.Dispatched()
	defer old.Finish(capacity.Finish{})
	armed.Store(true)
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") == "Bearer KEY_a" {
			return hotResponse(500, `{"error":{"message":"synthetic failure"}}`), nil
		}
		if r.Header.Get("Authorization") != "Bearer new-key" {
			t.Error("cursor sent a stale snapshot")
		}
		return hotResponse(200, hotOK), nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := f.dispatchAsync(ctx, "late-key")
	f.waitCapacityWaiter()
	f.waitAllocationState("late-key", "waiting_capacity")
	old.Finish(capacity.Finish{})
	select {
	case result := <-done:
		if result.err != nil || result.w.Code != 200 {
			t.Fatalf("cursor drift: %d %v", result.w.Code, result.err)
		}
	case <-ctx.Done():
		t.Fatal("cursor kept revoked capacity")
	}
	waitCompletionIdle(t, f.d.queue)
	record, _, ok := f.allocationRecord("late-key")
	if !ok || len(record.Attempts) != 2 {
		t.Fatalf("cursor drift changed attempt accounting: %+v", record)
	}
	found := false
	for _, wait := range record.Waits {
		if wait.Kind == "capacity" && wait.Attempt == 2 {
			found = true
		}
	}
	if !found {
		t.Fatalf("cursor drift wait missing from main allocation facts: %+v", record.Waits)
	}
}
