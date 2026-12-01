package ratelimit

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestRateLimitStoreExpiry(t *testing.T) {
	base := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	t.Run("ttl boundary", func(t *testing.T) {
		store := testStoreAt(t, 16, maxAge, base)
		req := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer ttl", "", "")
		store.Observe(store.Prepare(Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}, req), liveObservation(base, base.Add(5*time.Minute)))
		if _, ok := store.Snapshot(Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}, req, base.Add(maxAge-time.Nanosecond)); !ok {
			t.Fatal("observation expired before its TTL")
		}
		if _, ok := store.Snapshot(Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}, req, base.Add(maxAge)); ok {
			t.Fatal("observation survived its TTL boundary")
		}
	})
	t.Run("reset boundary and zero", func(t *testing.T) {
		store := testStoreAt(t, 16, maxAge, base)
		req := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer reset", "", "")
		target := Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}
		store.Observe(store.Prepare(target, req), liveObservation(base, base.Add(10*time.Second)))
		if _, ok := store.Snapshot(target, req, base.Add(9*time.Second)); !ok {
			t.Fatal("window expired before reset")
		}
		if _, ok := store.Snapshot(target, req, base.Add(10*time.Second)); ok {
			t.Fatal("window survived reset boundary")
		}
		store.Observe(store.Prepare(target, req), liveObservation(base, base))
		if _, ok := store.Snapshot(target, req, base); ok {
			t.Fatal("bare zero reset was usable")
		}
	})
	t.Run("no reset", func(t *testing.T) {
		store := testStoreAt(t, 16, maxAge, base)
		req := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer no-reset", "", "")
		target := Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}
		obs := liveObservation(base, time.Time{})
		store.Observe(store.Prepare(target, req), obs)
		if got, ok := store.Snapshot(target, req, base); ok {
			t.Fatalf("window without reset was usable: %+v", got)
		}
	})
	t.Run("read does not renew", func(t *testing.T) {
		store := testStoreAt(t, 16, maxAge, base)
		req := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer read", "", "")
		target := Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}
		store.Observe(store.Prepare(target, req), liveObservation(base, base.Add(5*time.Minute)))
		for i := 0; i < 3; i++ {
			if _, ok := store.Snapshot(target, req, base.Add(59*time.Second)); !ok {
				t.Fatal("snapshot unexpectedly unavailable before TTL")
			}
		}
		if _, ok := store.Snapshot(target, req, base.Add(maxAge)); ok {
			t.Fatal("read extended the observation")
		}
	})
	t.Run("complete replacement", func(t *testing.T) {
		store := testStoreAt(t, 16, maxAge, base)
		req := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer replace", "", "")
		target := Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}
		handle := store.Prepare(target, req)
		store.Observe(handle, liveObservation(base, base.Add(time.Minute)))
		store.Observe(handle, Observation{ObservedAt: base, Requests: Window{ResetAt: base.Add(time.Minute)}})
		got, ok := store.Snapshot(target, req, base)
		if !ok || got.Requests.Limit.Known || got.Requests.Remaining.Known || !got.Tokens.ResetAt.IsZero() || !got.ProjectTokens.ResetAt.IsZero() {
			t.Fatalf("missing fields were inherited: %+v %v", got, ok)
		}
	})
	t.Run("partial validity", func(t *testing.T) {
		store := testStoreAt(t, 16, maxAge, base)
		req := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer partial", "", "")
		target := Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}
		handle := store.Prepare(target, req)
		store.Observe(handle, Observation{
			ObservedAt:    base,
			Requests:      Window{Remaining: Number{Value: 1, Known: true}, ResetAt: base.Add(time.Minute)},
			Tokens:        Window{Limit: Number{Value: 5, Known: true}, Remaining: Number{Value: 4, Known: true}},
			ProjectTokens: Window{Limit: Number{Value: 9, Known: true}, ResetAt: base.Add(time.Minute)},
		})
		got, ok := store.Snapshot(target, req, base)
		if !ok || got.Requests.Remaining.Value != 1 || !got.Requests.Remaining.Known || !got.ProjectTokens.Limit.Known {
			t.Fatalf("partial windows lost: %+v %v", got, ok)
		}
		if got.Tokens.Limit.Known || got.Tokens.Remaining.Known {
			t.Fatal("invalid window was not cleared")
		}
	})
}

func TestRateLimitStoreIsolation(t *testing.T) {
	store := testStore(t, 16, maxAge)
	now := time.Date(2026, 11, 14, 13, 0, 0, 0, time.UTC)
	chat := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer key", "org", "project")
	responses := identityRequest(t, "https://api.openai.com/v1/responses", "Bearer key", "org", "project")
	target := Target{Revision: "rev-a", ProviderID: "provider-a", UpstreamModel: "wire-a"}
	store.Observe(store.Prepare(target, chat), liveObservation(now, now.Add(time.Minute)))
	for name, candidate := range map[string]struct {
		target Target
		req    *http.Request
	}{
		"revision":     {Target{Revision: "rev-b", ProviderID: target.ProviderID, UpstreamModel: target.UpstreamModel}, chat},
		"provider":     {Target{Revision: target.Revision, ProviderID: "provider-b", UpstreamModel: target.UpstreamModel}, chat},
		"wire model":   {Target{Revision: target.Revision, ProviderID: target.ProviderID, UpstreamModel: "wire-b"}, chat},
		"endpoint":     {target, responses},
		"other key":    {target, identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer other", "org", "project")},
		"missing org":  {target, identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer key", "", "project")},
		"missing proj": {target, identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer key", "org", "")},
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok := store.Snapshot(candidate.target, candidate.req, now); ok {
				t.Fatal("scope crossed")
			}
		})
	}
	if _, ok := store.Snapshot(target, identityRequest(t, "https://api.openai.com:443/v1/chat/completions", "Bearer key", "org", "project"), now); !ok {
		t.Fatal("same actual identity was isolated")
	}
}

func TestRateLimitStoreEviction(t *testing.T) {
	now := time.Date(2026, 11, 14, 14, 0, 0, 0, time.UTC)
	t.Run("oldest handle cannot revive", func(t *testing.T) {
		store := testStoreAt(t, 2, maxAge, now)
		target := Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}
		reqs := []*http.Request{
			identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer one", "", ""),
			identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer two", "", ""),
			identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer three", "", ""),
		}
		first := store.Prepare(target, reqs[0])
		second := store.Prepare(target, reqs[1])
		store.Observe(first, liveObservation(now, now.Add(time.Minute)))
		store.Observe(second, liveObservation(now, now.Add(time.Minute)))
		third := store.Prepare(target, reqs[2])
		store.Observe(first, liveObservation(now, now.Add(time.Minute)))
		if _, ok := store.Snapshot(target, reqs[0], now); ok {
			t.Fatal("evicted handle revived its entry")
		}
		store.Observe(third, liveObservation(now, now.Add(time.Minute)))
		if _, ok := store.Snapshot(target, reqs[1], now); !ok {
			t.Fatal("non-evicted entry was lost")
		}
		if _, ok := store.Snapshot(target, reqs[2], now); !ok {
			t.Fatal("replacement entry was not observable")
		}
	})
	t.Run("expired windows before oldest", func(t *testing.T) {
		now := time.Date(2026, 11, 14, 14, 30, 0, 0, time.UTC)
		store := testStoreClock(t, 2, maxAge, func() time.Time { return now })
		target := Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}
		long := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer long", "", "")
		short := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer short", "", "")
		pending := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer pending", "", "")
		oneWindow := func(resetAt time.Time) Observation {
			return Observation{ObservedAt: now, Requests: Window{Remaining: Number{Value: 1, Known: true}, ResetAt: resetAt}}
		}
		store.Observe(store.Prepare(target, long), oneWindow(now.Add(30*time.Second)))
		store.Observe(store.Prepare(target, short), oneWindow(now.Add(time.Second)))
		now = now.Add(2 * time.Second)
		third := store.Prepare(target, pending)
		store.Observe(third, oneWindow(now.Add(time.Minute)))
		if _, ok := store.Snapshot(target, short, now); ok {
			t.Fatal("entry whose windows all expired survived capacity eviction")
		}
		if _, ok := store.Snapshot(target, long, now); !ok {
			t.Fatal("entry with a live window was evicted before an expired one")
		}
		if _, ok := store.Snapshot(target, pending, now); !ok {
			t.Fatal("first Observe of the pending handle was dropped")
		}
		if len(store.entries) != 2 {
			t.Fatalf("entry index = %d, want 2", len(store.entries))
		}
	})
	t.Run("pending entry uses creation ttl", func(t *testing.T) {
		now := time.Date(2026, 11, 14, 14, 45, 0, 0, time.UTC)
		store := testStoreClock(t, 2, maxAge, func() time.Time { return now })
		target := Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}
		observed := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer observed", "", "")
		pending := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer pending", "", "")
		newest := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer newest", "", "")
		store.Observe(store.Prepare(target, observed), liveObservation(now, now.Add(time.Minute)))
		pendingHandle := store.Prepare(target, pending)
		now = now.Add(time.Second)
		store.Prepare(target, newest)
		store.Observe(pendingHandle, liveObservation(now, now.Add(time.Minute)))
		if _, ok := store.Snapshot(target, observed, now); ok {
			t.Fatal("oldest observed entry was not evicted at the hard bound")
		}
		if _, ok := store.Snapshot(target, pending, now); !ok {
			t.Fatal("unobserved entry was treated as an expired observation")
		}
	})
	t.Run("expired before oldest", func(t *testing.T) {
		store := testStoreAt(t, 2, maxAge, now)
		target := Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}
		older := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer older", "", "")
		expired := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer expired", "", "")
		fresh := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer fresh", "", "")
		store.Observe(store.Prepare(target, older), liveObservation(now, now.Add(time.Minute)))
		store.Observe(store.Prepare(target, expired), liveObservation(now.Add(-2*maxAge), now.Add(time.Minute)))
		store.Observe(store.Prepare(target, fresh), liveObservation(now, now.Add(time.Minute)))
		if _, ok := store.Snapshot(target, older, now); !ok {
			t.Fatal("an expired entry was evicted before an older live one")
		}
		if _, ok := store.Snapshot(target, expired, now); ok {
			t.Fatal("expired entry survived eviction")
		}
	})
	t.Run("foreign store handle", func(t *testing.T) {
		a := testStore(t, 2, maxAge)
		b := testStore(t, 2, maxAge)
		target := Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}
		req := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer foreign", "", "")
		foreign := b.Prepare(target, req)
		a.Observe(foreign, liveObservation(now, now.Add(time.Minute)))
		if _, ok := a.Snapshot(target, req, now); ok {
			t.Fatal("foreign handle wrote into this store")
		}
		if _, ok := b.Snapshot(target, req, now); ok {
			t.Fatal("foreign Observe fabricated an entry")
		}
	})
	t.Run("all indexes bounded at 4096", func(t *testing.T) {
		store := testStoreAt(t, maxEntries, maxAge, now)
		target := Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}
		var first *http.Request
		for i := 0; i < maxEntries+1; i++ {
			req := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer key-"+time.Duration(i).String(), "", "")
			if i == 0 {
				first = req
			}
			store.Observe(store.Prepare(target, req), liveObservation(now, now.Add(time.Minute)))
		}
		if len(store.entries) != maxEntries {
			t.Fatalf("entry index = %d, want %d", len(store.entries), maxEntries)
		}
		if _, ok := store.Snapshot(target, first, now); ok {
			t.Fatal("oldest entry survived the hard bound")
		}
	})
}

func TestRateLimitStoreConcurrent(t *testing.T) {
	store := testStore(t, 64, maxAge)
	target := Target{Revision: "r", ProviderID: "p", UpstreamModel: "m"}
	req := identityRequest(t, "https://api.openai.com/v1/chat/completions", "Bearer concurrent", "", "")
	now := time.Date(2026, 11, 14, 15, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(value int64) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				handle := store.Prepare(target, req)
				store.Observe(handle, Observation{ObservedAt: now, Requests: Window{Limit: Number{Value: value, Known: true}, ResetAt: now.Add(time.Minute)}})
				_, _ = store.Snapshot(target, req, now)
			}
		}(int64(i))
	}
	wg.Wait()
	store.Observe(store.Prepare(target, req), Observation{ObservedAt: now, Requests: Window{Limit: Number{Value: 1, Known: true}, ResetAt: now.Add(time.Minute)}})
	store.Observe(store.Prepare(target, req), Observation{ObservedAt: now, Requests: Window{Limit: Number{Value: 2, Known: true}, ResetAt: now.Add(time.Minute)}})
	got, ok := store.Snapshot(target, req, now)
	if !ok || got.Requests.Limit.Value != 2 || !got.Requests.Limit.Known {
		t.Fatalf("later Observe did not win: %+v %v", got, ok)
	}
}

func TestRateLimitStoreRandomFailure(t *testing.T) {
	failing := readerFunc(func([]byte) (int, error) { return 0, errors.New("synthetic entropy failure") })
	store, err := newStore(1, time.Minute, time.Now, failing)
	if err == nil || store != nil {
		t.Fatalf("failed entropy produced a store: %v %v", store, err)
	}
	if errors.Is(err, io.EOF) {
		t.Fatal("error was rewritten")
	}
}

func testStore(t *testing.T, entries int, age time.Duration) *Store {
	t.Helper()
	return testStoreAt(t, entries, age, time.Now())
}

func testStoreAt(t *testing.T, entries int, age time.Duration, at time.Time) *Store {
	t.Helper()
	return testStoreClock(t, entries, age, func() time.Time { return at })
}

func testStoreClock(t *testing.T, entries int, age time.Duration, clock func() time.Time) *Store {
	t.Helper()
	store, err := newStore(entries, age, clock, bytes.NewReader(bytes.Repeat([]byte{0x5a}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
