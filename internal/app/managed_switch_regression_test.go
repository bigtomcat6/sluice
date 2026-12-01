package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/managedselection"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
)

// managedTwoProviderFixture publishes the ordinary build route with two
// providers that resolve the same credential value. It is the minimal shape
// that distinguishes a frozen managed target from the ordinary failover plan.
func managedTwoProviderFixture(t *testing.T, mutate func(*credentials.RouterDocument), configure ...func(*seams)) (*Dispatcher, *session.Runtime) {
	t.Helper()
	d, runtime, _ := rateLimitOfficialDispatcher(t, func(doc *credentials.RouterDocument, _ string) {
		original := doc.Providers[0]
		second := original
		second.ID = "b"
		second.Name = "B"
		second.BaseURL = "https://b.invalid/v1"
		second.Auth = original.Auth // The two providers resolve the same key value.
		second.Models = append([]credentials.RouterProviderModel(nil), original.Models...)
		for i := range second.Models {
			second.Models[i].Upstream = "b/" + second.Models[i].Model
		}
		doc.Providers = append(doc.Providers, second)
		doc.Links[0].Route = []routepolicy.Card{{Provider: "fake"}, {Provider: "b"}}
		doc.Links[0].Attempts = 2
		doc.Links[0].Providers = nil
		doc.Links[0].Failover = nil
		if mutate != nil {
			mutate(doc)
		}
	}, configure...)
	return d, runtime
}

func managedTwoProviderTarget(runtime *session.Runtime) managedselection.Target {
	return managedselection.Target{
		Kind: managedselection.TargetAPI, Endpoint: "build", Provider: "fake", Model: "large",
		ConfigRevision: runtime.Load().Revision(),
	}
}

var managedBuildBody = json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"synthetic managed build"}]}`)

func TestManagedFixedTargetDoesNotSkipToAnotherProviderOnCooling(t *testing.T) {
	var calls atomic.Int64
	var mu sync.Mutex
	var hosts []string
	d, runtime := managedTwoProviderFixture(t, nil, func(s *seams) {
		s.resolveCredential = func(context.Context, credentials.Ref) (string, error) { return "SAME_KEY", nil }
		s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			mu.Lock()
			hosts = append(hosts, r.URL.Host)
			mu.Unlock()
			if r.URL.Host == "api.openai.com" {
				return hotResponse(http.StatusTooManyRequests, `{"error":{"message":"rate limited"}}`), nil
			}
			return hotResponse(http.StatusOK, hotOK), nil
		})
	})
	target := managedTwoProviderTarget(runtime)
	authority, pair, _ := managedTestSetupFor(t, d, runtime, target)
	_, first := managedClaimAndPermit(t, d, authority, pair, "root-managed-cooling-1")
	recorder := managedDispatch(d, authority, managedConsume(t, authority, first.Receipt), managedBuildBody)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("first managed response = %d %s", recorder.Code, recorder.Body.String())
	}
	// The fixed provider is now cooling. A second managed turn must not take
	// the ordinary frozen plan's second provider, even though both resolve the
	// same key value.
	_, second := managedClaimAndPermit(t, d, authority, pair, "root-managed-cooling-2")
	recorder = managedDispatch(d, authority, managedConsume(t, authority, second.Receipt), managedBuildBody)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("cooling managed response = %d %s", recorder.Code, recorder.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if calls.Load() != 1 || len(hosts) != 1 || hosts[0] != "api.openai.com" {
		t.Fatalf("managed cooling sent beyond the fixed provider: calls=%d hosts=%v", calls.Load(), hosts)
	}
}

func TestManagedFixedTargetDoesNotSkipToAnotherProviderOnCapacity(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var calls atomic.Int64
	var mu sync.Mutex
	var hosts []string
	d, runtime := managedTwoProviderFixture(t, func(doc *credentials.RouterDocument) {
		one := 1
		doc.Providers[0].Models[0].Limits = &credentials.RouterLimits{Concurrency: &one}
	}, func(s *seams) {
		s.capacityWaitBudget = 150 * time.Millisecond
		s.resolveCredential = func(context.Context, credentials.Ref) (string, error) { return "SAME_KEY", nil }
		s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			mu.Lock()
			hosts = append(hosts, r.URL.Host)
			mu.Unlock()
			if r.URL.Host == "api.openai.com" {
				once.Do(func() {
					close(entered)
					<-release
				})
			}
			return hotResponse(http.StatusOK, hotOK), nil
		})
	})
	target := managedTwoProviderTarget(runtime)
	authority, pair, _ := managedTestSetupFor(t, d, runtime, target)
	_, firstPermit := managedClaimAndPermit(t, d, authority, pair, "root-managed-capacity-1")
	firstFrozen := managedConsume(t, authority, firstPermit.Receipt)
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- d.DispatchManaged(context.Background(), httptest.NewRecorder(), configured.RequestContext{Resource: "chat", Protocol: protocol.OpenAIChat},
			http.Header{"X-Session-Id": {"managed-session"}}, managedBuildBody, firstFrozen, authority)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first managed request did not reach the fixed provider")
	}
	// The fixed provider is full. The second managed turn must wait within its
	// controlled budget and terminate, never move to the other provider.
	_, second := managedClaimAndPermit(t, d, authority, pair, "root-managed-capacity-2")
	recorder := managedDispatch(d, authority, managedConsume(t, authority, second.Receipt), managedBuildBody)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("capacity managed response = %d %s", recorder.Code, recorder.Body.String())
	}
	mu.Lock()
	if calls.Load() != 1 || len(hosts) != 1 || hosts[0] != "api.openai.com" {
		mu.Unlock()
		t.Fatalf("managed capacity sent beyond the fixed provider: calls=%d hosts=%v", calls.Load(), hosts)
	}
	mu.Unlock()
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
}

func managedInstanceFixture(t *testing.T, options ...func(*seams)) (*Dispatcher, *session.Runtime) {
	t.Helper()
	d, _ := instanceDispatchFixture(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return hotResponse(http.StatusOK, hotOK), nil
	}), options...)
	return d, d.runtime
}

func managedInstanceTarget(runtime *session.Runtime, model string) managedselection.Target {
	return managedselection.Target{
		Kind: managedselection.TargetAPI, Endpoint: "build", Provider: "fake", Model: model,
		ConfigRevision: runtime.Load().Revision(),
	}
}

func managedInstanceTextBody(text string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{
		"model": "build",
		"input": []any{map[string]any{
			"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": text}},
		}},
		"stream": false,
	})
	return raw
}

func managedInstanceToolsBody() json.RawMessage {
	return json.RawMessage(`{"model":"build","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"use a tool"}]}],"tools":[{"type":"function","name":"lookup","description":"Lookup","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}],"stream":false}`)
}

// managedInstanceToolResultBody replays a function call and a large result so
// the decoded tool content alone can exceed a small instance's window.
func managedInstanceToolResultBody(result string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{
		"model": "build",
		"input": []any{
			map[string]any{"type": "function_call", "call_id": "call_1", "name": "lookup", "arguments": `{"q":"x"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_1", "output": result},
		},
		"tools":  []any{map[string]any{"type": "function", "name": "lookup", "parameters": map[string]any{"type": "object"}}},
		"stream": false,
	})
	return raw
}

func TestManagedInstanceFixedTargetAdmitsOnlyItsExplicitInstance(t *testing.T) {
	t.Run("text reaches the frozen instance", func(t *testing.T) {
		var calls int
		var sent string
		d, runtime := managedInstanceFixture(t, func(s *seams) {
			s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				sent = dispatchedModel(t, r)
				return hotResponse(http.StatusOK, hotOK), nil
			})
		})
		authority, pair, _ := managedTestSetupFor(t, d, runtime, managedInstanceTarget(runtime, "large"))
		_, permit := managedClaimAndPermit(t, d, authority, pair, "root-managed-instance-text")
		recorder := managedDispatchRC(d, authority, managedConsume(t, authority, permit.Receipt), managedResponsesRC, managedInstanceTextBody("hello"))
		if recorder.Code != http.StatusOK || calls != 1 || sent != "vendor/large" {
			t.Fatalf("managed instance text = %d calls=%d sent=%q body=%s", recorder.Code, calls, sent, recorder.Body.String())
		}
	})
	t.Run("tools are rejected by the frozen instance without fallback", func(t *testing.T) {
		var calls int
		d, runtime := managedInstanceFixture(t, func(s *seams) {
			s.roundTrip = roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return hotResponse(http.StatusOK, hotOK), nil
			})
		})
		authority, pair, _ := managedTestSetupFor(t, d, runtime, managedInstanceTarget(runtime, "large"))
		_, permit := managedClaimAndPermit(t, d, authority, pair, "root-managed-instance-tools")
		recorder := managedDispatchRC(d, authority, managedConsume(t, authority, permit.Receipt), managedResponsesRC, managedInstanceToolsBody())
		if recorder.Code != http.StatusBadRequest || calls != 0 {
			t.Fatalf("managed instance tools = %d calls=%d body=%s", recorder.Code, calls, recorder.Body.String())
		}
	})
	t.Run("long Chinese text is still sent to the lone frozen instance", func(t *testing.T) {
		var calls int
		var sent string
		d, runtime := managedInstanceFixture(t, func(s *seams) {
			s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				sent = dispatchedModel(t, r)
				return hotResponse(http.StatusOK, hotOK), nil
			})
		})
		authority, pair, _ := managedTestSetupFor(t, d, runtime, managedInstanceTarget(runtime, "large"))
		_, permit := managedClaimAndPermit(t, d, authority, pair, "root-managed-instance-context")
		// About 3750 estimated tokens exceed large's 4000 window with the
		// frozen output budget, but a lone candidate is never refused by the
		// advisory estimate.
		recorder := managedDispatchRC(d, authority, managedConsume(t, authority, permit.Receipt), managedResponsesRC, managedInstanceTextBody(strings.Repeat("中", 5000)))
		if recorder.Code != http.StatusOK || calls != 1 || sent != "vendor/large" {
			t.Fatalf("managed instance context = %d calls=%d sent=%q body=%s", recorder.Code, calls, sent, recorder.Body.String())
		}
	})
	t.Run("large tool result is still sent to the lone frozen instance", func(t *testing.T) {
		var calls int
		var sent string
		d, runtime := managedInstanceFixture(t, func(s *seams) {
			s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				sent = dispatchedModel(t, r)
				return hotResponse(http.StatusOK, hotOK), nil
			})
		})
		authority, pair, _ := managedTestSetupFor(t, d, runtime, managedInstanceTarget(runtime, "small"))
		_, permit := managedClaimAndPermit(t, d, authority, pair, "root-managed-instance-tool-result")
		recorder := managedDispatchRC(d, authority, managedConsume(t, authority, permit.Receipt), managedResponsesRC, managedInstanceToolResultBody(strings.Repeat("中", 10000)))
		if recorder.Code != http.StatusOK || calls != 1 || sent != "vendor/small" {
			t.Fatalf("managed instance tool result = %d calls=%d sent=%q body=%s", recorder.Code, calls, sent, recorder.Body.String())
		}
	})
	t.Run("an explicitly selected capable instance still sends tools", func(t *testing.T) {
		var calls int
		var sent string
		d, runtime := managedInstanceFixture(t, func(s *seams) {
			s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				sent = dispatchedModel(t, r)
				return hotResponse(http.StatusOK, hotOK), nil
			})
		})
		authority, pair, _ := managedTestSetupFor(t, d, runtime, managedInstanceTarget(runtime, "small"))
		_, permit := managedClaimAndPermit(t, d, authority, pair, "root-managed-instance-small")
		recorder := managedDispatchRC(d, authority, managedConsume(t, authority, permit.Receipt), managedResponsesRC, managedInstanceToolsBody())
		if recorder.Code != http.StatusOK || calls != 1 || sent != "vendor/small" {
			t.Fatalf("managed instance small tools = %d calls=%d sent=%q body=%s", recorder.Code, calls, sent, recorder.Body.String())
		}
	})
}

func managedInstanceAggregateFixture(t *testing.T) (*Dispatcher, *session.Runtime) {
	t.Helper()
	_, _, runtime, d, path := instanceControlFixture(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	doc.Models = append(doc.Models, credentials.RouterModel{ID: "aggregate", ContextLimit: 1000, OutputLimit: 100})
	doc.Providers[0].Models = append(doc.Providers[0].Models, credentials.RouterProviderModel{Model: "aggregate", Upstream: "vendor/aggregate"})
	doc.Links[0].Models = append(doc.Links[0].Models, "aggregate")
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links,
		Schedules: &doc.Schedules, Groups: &doc.Groups,
	}); err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
	return d, runtime
}

func TestManagedFreezeRejectsTargetsThatAreNotExplicitEndpointInstances(t *testing.T) {
	d, runtime := managedInstanceAggregateFixture(t)
	// RouteModel would accept this public model-list entry; only RouteInstance
	// proves that it belongs to the endpoint's explicit instance route.
	target := managedInstanceTarget(runtime, "aggregate")
	if _, err := d.FreezeManaged(context.Background(), target); err == nil || codeOfManagedError(err) != managedselection.CodeTargetUnsupported {
		t.Fatalf("aggregate managed freeze = %v", err)
	}
	missing := managedInstanceTarget(runtime, "missing")
	if _, err := d.FreezeManaged(context.Background(), missing); err == nil || codeOfManagedError(err) != managedselection.CodeTargetUnsupported {
		t.Fatalf("missing managed freeze = %v", err)
	}
	wrongEndpoint := managedInstanceTarget(runtime, "large")
	wrongEndpoint.Endpoint = "deepseek"
	if _, err := d.FreezeManaged(context.Background(), wrongEndpoint); err == nil || codeOfManagedError(err) != managedselection.CodeTargetUnsupported {
		t.Fatalf("wrong endpoint managed freeze = %v", err)
	}
}

func TestManagedPreSendRejectsActualRouteThatDiffersFromFrozenTarget(t *testing.T) {
	d, runtime := managedTwoProviderFixture(t, nil)
	target := managedTwoProviderTarget(runtime)
	authority, pair, _ := managedTestSetupFor(t, d, runtime, target)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-managed-actual-route")
	frozen := managedConsume(t, authority, permit.Receipt)
	wrong := frozen.Route
	wrong.ProviderID = "b"
	wrong.BaseURL = "https://b.invalid/v1"
	if err := d.verifyManagedSend(frozen, wrong, frozen.Credential, authority); err == nil {
		t.Fatal("a different actual provider with the same key value passed the managed send fence")
	} else {
		var appErr *Error
		if !errors.As(err, &appErr) || appErr.Code != managedselection.CodeTargetUnavailable {
			t.Fatalf("actual route mismatch code = %v", err)
		}
	}
}
