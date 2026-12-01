package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
)

const systemOneCapacityAnswer = `{"answers":{"kind":{"noul":0}},"usage":{"input_tokens":11,"output_tokens":7}}`

func dispatchSystemOneCapacity(ctx context.Context, f *capacityFixture, id string) capacityResult {
	facts := &requestFacts{}
	w := httptest.NewRecorder()
	err := f.d.DispatchRequest(context.WithValue(ctx, requestLogKey{}, facts), w,
		configured.RequestContext{Resource: "system-one", Protocol: protocol.SystemOne},
		http.Header{"X-Session-Id": {id}}, systemOneDispatchBody())
	return capacityResult{w: w, err: err, facts: facts}
}

func TestSystemOneSuccessDoesNotCreateCapacityHold(t *testing.T) {
	f := newCapacityFixture(t, 1, nil, []string{"fake"}, newCapacityClock(time.Unix(434000, 0)))
	protocolProvider(t, f.d, map[string]protocol.ID{"fake": protocol.SystemOne})
	f.limitConcurrency("fake", 1)
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, systemOneCapacityAnswer), nil })
	for i := 0; i < 2; i++ {
		res := dispatchSystemOneCapacity(context.Background(), f, "same-decision")
		if res.err != nil || res.w.Code != http.StatusOK {
			t.Fatalf("decision %d: status=%d err=%v", i, res.w.Code, res.err)
		}
		if snapshot := f.d.runtime.Capacity().Snapshot(256); snapshot.HoldsTotal != 0 {
			t.Fatalf("decision answer created a TTL hold: %+v", snapshot.Holds)
		}
	}
}

func TestSystemOneSuccessDoesNotReorderOrPriorityWait(t *testing.T) {
	for _, mode := range []string{"order", "full"} {
		t.Run(mode, func(t *testing.T) {
			f := newCapacityFixture(t, 2, []string{"b", "c"}, []string{"fake", "b", "c"}, newCapacityClock(time.Unix(435000, 0)))
			protocolProvider(t, f.d, map[string]protocol.ID{"fake": protocol.SystemOne, "b": protocol.SystemOne, "c": protocol.SystemOne})
			f.limitConcurrency("c", 1)
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, systemOneCapacityAnswer), nil })
			if _, err := f.d.router.Pin(context.Background(), "build", "c", ""); err != nil {
				t.Fatal(err)
			}
			seed := dispatchSystemOneCapacity(context.Background(), f, "same-decision")
			if seed.err != nil {
				t.Fatal(seed.err)
			}
			waitCompletionIdle(t, f.d.queue)
			if _, err := f.d.router.Pin(context.Background(), "build", "fake", ""); err != nil {
				t.Fatal(err)
			}
			if mode == "full" {
				occupant := f.occupy("other", "c", 1)
				defer occupant.Finish(capacity.Finish{})
			}
			f.transport.resetHosts()
			f.cooling("fake", "300")
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			res := dispatchSystemOneCapacity(ctx, f, "same-decision")
			if res.err != nil || res.w.Code != http.StatusOK || f.transport.count("b.invalid") != 1 || f.transport.count("c.invalid") != 0 || res.facts.capacityWait != 0 {
				t.Fatalf("decision consumed hot affinity: status=%d b=%d c=%d waited=%d err=%v", res.w.Code, f.transport.count("b.invalid"), f.transport.count("c.invalid"), res.facts.capacityWait, res.err)
			}
		})
	}
}

func TestSystemOneCapacityScopesAndUnsentRefund(t *testing.T) {
	for _, mode := range []string{"provider", "model", "rate", "cancel", "publication", "privacy"} {
		t.Run(mode, func(t *testing.T) {
			f := newCapacityFixture(t, 1, nil, []string{"fake"}, newCapacityClock(time.Unix(436000, 0)))
			protocolProvider(t, f.d, map[string]protocol.ID{"fake": protocol.SystemOne})
			if mode == "model" {
				f.limitModelConcurrency("fake", "large", 1)
			} else {
				f.limitConcurrencyAndRate("fake", 1, "tokens", "second", 1)
			}
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, systemOneCapacityAnswer), nil })
			if mode == "privacy" {
				privacyFixture(t, f.d, true, "")
				res := dispatchSystemOneCapacity(context.Background(), f, "decision")
				var appErr *Error
				if !errors.As(res.err, &appErr) || appErr.Code != privacy.CodeBlocked || res.w.Code != http.StatusBadRequest {
					t.Fatalf("privacy refusal: status=%d err=%v", res.w.Code, res.err)
				}
				if f.transport.count("127.0.0.1:12345") != 0 {
					t.Fatal("privacy refusal dispatched")
				}
				f.assertAcquirable("probe", "fake")
				return
			}
			occupant := f.occupy("other", "fake", 1)
			defer occupant.Finish(capacity.Finish{})
			if mode == "rate" {
				occupant.Dispatched()
				occupant.Finish(capacity.Finish{})
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.clock.drainArmed()
			done := make(chan capacityResult, 1)
			go func() { done <- dispatchSystemOneCapacity(ctx, f, "decision") }()
			f.clock.waitArmed(t)
			switch mode {
			case "cancel":
				cancel()
			case "publication":
				f.publish(func(doc *credentials.RouterDocument) { doc.Links = nil })
			default:
				f.clock.advance(250 * time.Millisecond)
			}
			res := <-done
			if res.err == nil || f.transport.count("127.0.0.1:12345") != 0 {
				t.Fatalf("full N=1 decision dispatched: status=%d err=%v", res.w.Code, res.err)
			}
			if mode != "cancel" && mode != "publication" && res.w.Code != http.StatusTooManyRequests {
				t.Fatalf("full decision status=%d want 429", res.w.Code)
			}
			if mode == "publication" {
				var appErr *Error
				if !errors.As(res.err, &appErr) || appErr.Code != "config_changed" {
					t.Fatalf("publication did not fence waiting decision: %v", res.err)
				}
			}
			waitCompletionIdle(t, f.d.queue)
			if row := f.row(res); row.AttemptCount != 0 {
				t.Fatalf("unsent decision wrote attempts: %d", row.AttemptCount)
			}
			occupant.Finish(capacity.Finish{})
			if mode != "rate" {
				f.assertAcquirable("probe", "fake")
			}
			for _, scope := range f.d.runtime.Capacity().Snapshot(256).Scopes {
				if scope.InFlight != 0 || scope.Waiting != 0 {
					t.Fatalf("unsent decision leaked capacity: %+v", scope)
				}
			}
		})
	}
}

func TestSystemOnePartialUsageKeepsCapacityEstimate(t *testing.T) {
	f := newCapacityFixture(t, 1, nil, []string{"fake"}, newCapacityClock(time.Unix(437000, 0)))
	protocolProvider(t, f.d, map[string]protocol.ID{"fake": protocol.SystemOne})
	estimate := int64((len(systemOneDispatchBody()) + 3) / 4)
	f.limitRate("fake", "tokens", "second", estimate)
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, systemOneCapacityAnswer), nil })
	res := dispatchSystemOneCapacity(context.Background(), f, "decision")
	if res.err != nil {
		t.Fatal(res.err)
	}
	waitCompletionIdle(t, f.d.queue)
	detail := f.history(res)
	if len(detail.Attempts) != 1 || detail.Attempts[0].UsageState == nil || *detail.Attempts[0].UsageState != "partial" || detail.Attempts[0].CachedTokens != nil {
		t.Fatalf("decision fabricated complete/cache usage: %+v", detail.Attempts)
	}
	for _, scope := range f.d.runtime.Capacity().Snapshot(0).Scopes {
		if len(scope.Rates) != 1 || scope.Rates[0].UsedUnknown || scope.Rates[0].Used != estimate {
			t.Fatalf("partial usage did not retain estimate %d: %+v", estimate, scope)
		}
	}
	ticket, err := f.tryAcquire("probe", "fake", 1)
	if ticket != nil {
		ticket.Finish(capacity.Finish{})
	}
	var full *capacity.Full
	if !errors.As(err, &full) {
		t.Fatalf("sent decision estimate was refunded: %v", err)
	}
}

func TestHotMixedFamilyTailRejectsBeforeCapacityOrAdmission(t *testing.T) {
	f := newCapacityFixture(t, 1, []string{"b", "c"}, []string{"fake", "b", "c"}, newCapacityClock(time.Unix(438000, 0)))
	if _, err := f.d.router.Pin(context.Background(), "build", "c", ""); err != nil {
		t.Fatal(err)
	}
	f.seedHot("same-conversation")
	if _, err := f.d.router.Pin(context.Background(), "build", "fake", ""); err != nil {
		t.Fatal(err)
	}
	protocolProvider(t, f.d, map[string]protocol.ID{"b": protocol.SystemOne})
	f.limitConcurrency("b", 1)
	occupant := f.occupy("other", "b", 1)
	defer occupant.Finish(capacity.Finish{})
	f.cooling("b", "300")
	f.transport.resetHosts()
	db := policyDB(t)
	before := countDispatchRows(t, db, `SELECT COUNT(*) FROM request_records`)
	res := f.dispatch("same-conversation")
	if res.err == nil || res.w.Code != http.StatusBadRequest {
		t.Fatalf("hot reordered plan admitted mixed tail: status=%d err=%v", res.w.Code, res.err)
	}
	if countDispatchRows(t, db, `SELECT COUNT(*) FROM request_records`) != before || f.transport.count("127.0.0.1:12345")+f.transport.count("b.invalid")+f.transport.count("c.invalid") != 0 {
		t.Fatal("mixed tail beyond N/cooling/full persisted admission or sent")
	}
}
