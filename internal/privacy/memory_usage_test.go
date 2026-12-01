package privacy

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestExpireIdleMatchesNextRequestCleanup(t *testing.T) {
	clock := newFakeClock()
	limits := testMemoryLimits(clock)
	limits.IdleTTL = 10 * time.Minute
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
	})
	early := mustTokenStore(t, testTokenKey, limits)
	control := mustTokenStore(t, testTokenKey, limits)
	publishLease(t, early, p, "synthetic-session-early-a", "API_KEY", rawKnownOne)
	publishLease(t, early, p, "synthetic-session-early-b", "API_KEY", rawStableBeta)
	publishLease(t, control, p, "synthetic-session-early-a", "API_KEY", rawKnownOne)
	publishLease(t, control, p, "synthetic-session-early-b", "API_KEY", rawStableBeta)

	clock.Advance(11 * time.Minute)
	if !early.ExpireIdle(context.Background(), nil) {
		t.Fatal("early cleanup reported an unavailable store")
	}
	// The next request performs the ordinary cleanup on the control store at the
	// same instant. Both stores must now be identical.
	_ = mustBegin(t, control, Scope{SessionHMAC: "synthetic-session-early-a"}, p)

	for name, store := range map[string]*TokenStore{"early": early, "control": control} {
		store.mu.Lock()
		partitions := len(store.partitions)
		idleValues := store.idleValues
		idleBytes := store.idleBytes
		activeBytes := store.activeBytes
		store.mu.Unlock()
		if partitions != 0 || idleValues != 0 || idleBytes != 0 || activeBytes != 0 {
			t.Fatalf("case=expiry-mismatch store=%s partitions=%d values=%d idle=%d active=%d",
				name, partitions, idleValues, idleBytes, activeBytes)
		}
	}
	probe := mustBegin(t, early, Scope{SessionHMAC: "synthetic-session-early-a"}, p)
	if got := probe.Known(rawKnownOne); len(got) != 0 {
		t.Fatal("early cleanup left known history visible")
	}
}

func TestExpireIdleKeepsLivePartitionsAndLeases(t *testing.T) {
	clock := newFakeClock()
	limits := testMemoryLimits(clock)
	limits.IdleTTL = 10 * time.Minute
	p := privacyTestPolicy(t, func(s *Settings) { s.Secrets = true })
	store := mustTokenStore(t, testTokenKey, limits)

	clock.Advance(11 * time.Minute)
	publishLease(t, store, p, "synthetic-session-live", "API_KEY", rawKnownOne)
	active := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-live"}, p)
	replacement := mustReplace(t, active, "API_KEY", rawStableAlpha)

	if !store.ExpireIdle(context.Background(), nil) {
		t.Fatal("expiry reported an unavailable store")
	}
	if got := active.Known(rawKnownOne); len(got) != 1 {
		t.Fatal("expiry removed a live partition")
	}
	if got, ok := active.snapshotMappings()[replacement]; !ok || got != rawStableAlpha {
		t.Fatal("expiry removed an active lease mapping")
	}
	usage, ok := store.Usage()
	if !ok || usage.ActiveBytes <= 0 || usage.IdleBytes <= 0 {
		t.Fatalf("usage after expiry = %+v, %v", usage, ok)
	}
	active.Close()
	usage, ok = store.Usage()
	if !ok || usage.ActiveBytes != 0 || usage.IdleBytes <= 0 {
		t.Fatalf("usage after close = %+v, %v", usage, ok)
	}
}

func TestStoreUsageAndExpireRespectAdmission(t *testing.T) {
	clock := newFakeClock()
	svc := &Service{limits: testMemoryLimits(clock)}
	if usage, ok := svc.StoreUsage(); ok || usage != (MemoryUsage{}) {
		t.Fatalf("empty service usage = %+v, %v", usage, ok)
	}
	if svc.ExpireIdle(context.Background(), nil) {
		t.Fatal("empty service cleanup claimed success")
	}
	store := mustTokenStore(t, testTokenKey, testMemoryLimits(clock))
	svc.mu.Lock()
	svc.store = store
	svc.admissionOpen = true
	svc.mu.Unlock()
	if usage, ok := svc.StoreUsage(); !ok || usage != (MemoryUsage{}) {
		t.Fatalf("fresh service usage = %+v, %v", usage, ok)
	}
	if !svc.ExpireIdle(context.Background(), nil) {
		t.Fatal("admitted service cleanup reported unavailable")
	}
	svc.mu.Lock()
	svc.closed = true
	svc.mu.Unlock()
	if _, ok := svc.StoreUsage(); ok {
		t.Fatal("closed service reported token-store usage")
	}
	if svc.ExpireIdle(context.Background(), nil) {
		t.Fatal("closed service performed cleanup")
	}
}

func TestExpireIdleDoesNotStartAfterLockWaitWhenCanceledOrStale(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cancelWaiting bool
	}{{"canceled", true}, {"stale epoch", false}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clock := newFakeClock()
				limits := testMemoryLimits(clock)
				limits.IdleTTL = time.Minute
				p := privacyTestPolicy(t, func(s *Settings) { s.Secrets = true })
				store := mustTokenStore(t, testTokenKey, limits)
				publishLease(t, store, p, "synthetic-session", "API_KEY", rawKnownOne)
				clock.Advance(2 * time.Minute)

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				idle, expired := true, false
				done := make(chan struct{})
				store.mu.Lock()
				go func() {
					expired = store.ExpireIdle(ctx, func() bool { return idle })
					close(done)
				}()
				synctest.Wait()
				if tc.cancelWaiting {
					cancel()
					synctest.Wait()
					select {
					case <-done:
					default:
						t.Error("expiration did not abandon the contended lock after cancellation")
					}
				} else {
					// Admission invalidates the epoch before the watcher has polled.
					idle = false
				}
				store.mu.Unlock()
				<-done
				if usage, _ := store.Usage(); expired || usage.IdleBytes == 0 {
					t.Fatal("expiry mutated the token store for an invalidated reclaim")
				}
			})
		})
	}
}
