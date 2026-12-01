package store

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
	"unsafe"
)

func failureTestID(n int) string { return fmt.Sprintf("%032x", n) }

func newTestFailureCache(t *testing.T, now *int64) *Store {
	t.Helper()
	return &Store{failures: newFailureCache(), now: func() int64 { return *now }}
}

func TestFailureCacheRoundTripAndFirstObservationWins(t *testing.T) {
	now := int64(1_000)
	st := newTestFailureCache(t, &now)
	value := UpstreamFailure{Message: "upstream boom", Truncated: true}
	if !st.RecordUpstreamFailure(failureTestID(1), 2, value) {
		t.Fatal("record rejected")
	}
	if got, ok := st.UpstreamFailure(failureTestID(1), 2); !ok || got != value {
		t.Fatalf("read = %+v/%v, want %+v", got, ok, value)
	}
	if st.RecordUpstreamFailure(failureTestID(1), 2, UpstreamFailure{Message: "later"}) != true {
		t.Fatal("duplicate record rejected")
	}
	if got, _ := st.UpstreamFailure(failureTestID(1), 2); got != value {
		t.Fatalf("duplicate replaced original: %+v", got)
	}
	if _, ok := st.UpstreamFailure(failureTestID(1), 1); ok {
		t.Fatal("wrong attempt number matched")
	}
	if _, ok := st.UpstreamFailure(failureTestID(2), 2); ok {
		t.Fatal("wrong request id matched")
	}
}

func TestFailureCacheOwnsOnlyBoundedText(t *testing.T) {
	cache := newFailureCache()
	for i := 1; i <= MaxUpstreamFailures; i++ {
		backing := strings.Repeat("x", 64<<10)
		value := UpstreamFailure{Message: backing[:MaxUpstreamFailureMessageBytes], Truncated: true}
		if !cache.record(1_000, failureTestID(i), 1, value) {
			t.Fatal("record rejected")
		}
		got, ok := cache.read(1_000, failureTestID(i), 1)
		if !ok || got != value {
			t.Fatal("bounded text did not round trip")
		}
		if unsafe.StringData(got.Message) == unsafe.StringData(backing) {
			t.Fatal("cache retains the original 64KiB allocation")
		}
	}
	if cache.bytes != 400<<10 {
		t.Fatalf("payload budget = %d", cache.bytes)
	}
}

func TestFailureCacheRejectsInvalidInput(t *testing.T) {
	now := int64(1_000)
	st := newTestFailureCache(t, &now)
	valid := UpstreamFailure{Message: "boom"}
	for _, tc := range []struct {
		name      string
		requestID string
		attempt   int64
		value     UpstreamFailure
	}{
		{name: "empty request id", requestID: "", attempt: 1, value: valid},
		{name: "short request id", requestID: strings.Repeat("a", 31), attempt: 1, value: valid},
		{name: "non-hex request id", requestID: strings.Repeat("z", 32), attempt: 1, value: valid},
		{name: "zero attempt", requestID: failureTestID(1), attempt: 0, value: valid},
		{name: "over-limit attempt", requestID: failureTestID(1), attempt: MaxAttempts + 1, value: valid},
		{name: "empty message", requestID: failureTestID(1), attempt: 1, value: UpstreamFailure{}},
		{name: "over-limit message", requestID: failureTestID(1), attempt: 1, value: UpstreamFailure{Message: strings.Repeat("a", MaxUpstreamFailureMessageBytes+1)}},
		{name: "invalid utf8 message", requestID: failureTestID(1), attempt: 1, value: UpstreamFailure{Message: "\xff"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if st.RecordUpstreamFailure(tc.requestID, tc.attempt, tc.value) {
				t.Fatal("invalid input accepted")
			}
		})
	}
	var nilStore *Store
	if nilStore.RecordUpstreamFailure(failureTestID(1), 1, valid) {
		t.Fatal("nil store recorded")
	}
	if _, ok := nilStore.UpstreamFailure(failureTestID(1), 1); ok {
		t.Fatal("nil store read")
	}
}

func TestFailureCacheTTLDoesNotRefreshOnRead(t *testing.T) {
	now := int64(10_000)
	st := newTestFailureCache(t, &now)
	if !st.RecordUpstreamFailure(failureTestID(1), 1, UpstreamFailure{Message: "boom"}) {
		t.Fatal("record rejected")
	}
	now += UpstreamFailureTTL.Milliseconds() - 1
	if _, ok := st.UpstreamFailure(failureTestID(1), 1); !ok {
		t.Fatal("entry expired before its TTL")
	}
	// A read must not extend the collection time.
	now += 1
	if _, ok := st.UpstreamFailure(failureTestID(1), 1); ok {
		t.Fatal("entry survived its original TTL")
	}
	if !st.RecordUpstreamFailure(failureTestID(2), 1, UpstreamFailure{Message: "boom"}) {
		t.Fatal("record rejected")
	}
	now += UpstreamFailureTTL.Milliseconds()
	if !st.RecordUpstreamFailure(failureTestID(3), 1, UpstreamFailure{Message: "boom"}) {
		t.Fatal("record rejected")
	}
	if _, ok := st.UpstreamFailure(failureTestID(2), 1); ok {
		t.Fatal("expired entry was not pruned on record")
	}
}

func TestFailureCacheBoundsAndEvictionOrder(t *testing.T) {
	now := int64(1_000)
	st := newTestFailureCache(t, &now)
	for i := 1; i <= MaxUpstreamFailures; i++ {
		if !st.RecordUpstreamFailure(failureTestID(i), 1, UpstreamFailure{Message: "boom"}) {
			t.Fatalf("record %d rejected", i)
		}
	}
	if !st.RecordUpstreamFailure(failureTestID(MaxUpstreamFailures+1), 1, UpstreamFailure{Message: "boom"}) {
		t.Fatal("record over count bound rejected")
	}
	if _, ok := st.UpstreamFailure(failureTestID(1), 1); ok {
		t.Fatal("oldest entry was not evicted")
	}
	for i := 2; i <= MaxUpstreamFailures+1; i++ {
		if _, ok := st.UpstreamFailure(failureTestID(i), 1); !ok {
			t.Fatalf("entry %d missing", i)
		}
	}
	cache := st.failures
	if len(cache.entries) != MaxUpstreamFailures || len(cache.order) != MaxUpstreamFailures || cache.bytes != MaxUpstreamFailures*len("boom") {
		t.Fatalf("bounds = %d/%d/%d", len(cache.entries), len(cache.order), cache.bytes)
	}
	// The largest admitted message times the entry bound equals the total-byte
	// bound, so the byte accounting must stay exact at its limit.
	if MaxUpstreamFailures*MaxUpstreamFailureMessageBytes != maxUpstreamFailureTotalBytes {
		t.Fatalf("per-entry and total bounds disagree: %d != %d", MaxUpstreamFailures*MaxUpstreamFailureMessageBytes, maxUpstreamFailureTotalBytes)
	}
}

func TestFailureCacheDuplicateOfExpiredEntryIsReplaced(t *testing.T) {
	now := int64(5_000)
	st := newTestFailureCache(t, &now)
	if !st.RecordUpstreamFailure(failureTestID(1), 1, UpstreamFailure{Message: "first"}) {
		t.Fatal("record rejected")
	}
	now += UpstreamFailureTTL.Milliseconds()
	if !st.RecordUpstreamFailure(failureTestID(1), 1, UpstreamFailure{Message: "second"}) {
		t.Fatal("record rejected")
	}
	if got, ok := st.UpstreamFailure(failureTestID(1), 1); !ok || got.Message != "second" {
		t.Fatalf("read = %+v/%v", got, ok)
	}
}

func TestFailureCacheClearAndStoreClose(t *testing.T) {
	now := int64(1_000)
	st := newTestFailureCache(t, &now)
	if !st.RecordUpstreamFailure(failureTestID(1), 1, UpstreamFailure{Message: "boom"}) {
		t.Fatal("record rejected")
	}
	st.failures.clear()
	if _, ok := st.UpstreamFailure(failureTestID(1), 1); ok {
		t.Fatal("clear kept an entry")
	}
	if len(st.failures.entries) != 0 || len(st.failures.order) != 0 || st.failures.bytes != 0 {
		t.Fatalf("clear left state: %+v", st.failures)
	}
	if !st.RecordUpstreamFailure(failureTestID(2), 1, UpstreamFailure{Message: "boom"}) {
		t.Fatal("record rejected")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.failures.read(now, failureTestID(2), 1); ok {
		t.Fatal("Close kept an entry")
	}
}

func TestFailureCacheConcurrentUse(t *testing.T) {
	now := int64(1_000)
	st := newTestFailureCache(t, &now)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for n := 1; n <= 50; n++ {
				id := failureTestID(i*50 + n)
				st.RecordUpstreamFailure(id, 1, UpstreamFailure{Message: "boom"})
				st.UpstreamFailure(id, 1)
				if n%25 == 0 {
					st.failures.clear()
				}
			}
		}(i)
	}
	wg.Wait()
	for _, entry := range st.failures.entries {
		if !utf8.ValidString(entry.value.Message) || len(entry.value.Message) > MaxUpstreamFailureMessageBytes {
			t.Fatalf("invalid retained entry: %+v", entry)
		}
	}
}
