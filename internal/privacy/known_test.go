package privacy

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPrivacyKnownScopeAndAllow covers same-session recognition under a new
// LinkID, cross-session isolation, allow-list suppression, and the current
// frozen policy's kind gate for custom kinds.
func TestPrivacyKnownScopeAndAllow(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.Personal = true
	})
	store := mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
	replacement := publishLease(t, store, p, "synthetic-session-known", "API_KEY", rawKnownOne)

	sameSession := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-known", LinkID: "different-link"}, p)
	text := "the value is " + rawKnownOne + " again"
	cands := sameSession.Known(text)
	if len(cands) != 1 {
		t.Fatalf("known candidates=%d, want 1", len(cands))
	}
	if got := text[cands[0].Start:cands[0].End]; got != rawKnownOne {
		t.Fatal("known candidate span is not the original value")
	}
	if cands[0].Kind != "API_KEY" || cands[0].By != ByKnown {
		t.Fatalf("known candidate metadata changed: %+v", cands[0])
	}
	if got, ok := sameSession.snapshotMappings()[replacement]; ok && got == rawKnownOne {
		t.Fatal("idle history was exposed as the current lease's restore mapping")
	}

	otherSession := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-other"}, p)
	if got := otherSession.Known("the value is " + rawKnownOne); len(got) != 0 {
		t.Fatalf("known value leaked across sessions: %d candidates", len(got))
	}

	allowedPolicy := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.Allow = []string{rawAllowedOne}
	})
	allowedStore := mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
	publishLease(t, allowedStore, allowedPolicy, "synthetic-session-allow", "API_KEY", rawAllowedOne)
	allowedLease := mustBegin(t, allowedStore, Scope{SessionHMAC: "synthetic-session-allow"}, allowedPolicy)
	if got := allowedLease.Known("allow " + rawAllowedOne); len(got) != 0 {
		t.Fatalf("allow-listed value was recognized as known: %d candidates", len(got))
	}

	customPolicy := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.Rules = []Rule{{Kind: "GW_KEY", Prefix: "gw_"}}
	})
	customStore := mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
	publishLease(t, customStore, customPolicy, "synthetic-session-custom", "GW_KEY", rawCustomOne)
	customLease := mustBegin(t, customStore, Scope{SessionHMAC: "synthetic-session-custom"}, customPolicy)
	if got := customLease.Known("custom " + rawCustomOne); len(got) != 1 || got[0].Kind != "GW_KEY" {
		t.Fatalf("custom kind was not recognized under its frozen policy: %+v", got)
	}

	secretsOff := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = false
		s.Personal = true
	})
	gatedLease := mustBegin(t, customStore, Scope{SessionHMAC: "synthetic-session-custom"}, secretsOff)
	if got := gatedLease.Known("custom " + rawCustomOne); len(got) != 0 {
		t.Fatalf("known kind bypassed the current frozen policy: %d candidates", len(got))
	}
}

// TestPrivacyKnownOverlapPreservesBlock publishes two real known values where
// one is a prefix of the other, then resolves the actual lease candidates. The
// longer value must not collapse the shorter eligible block candidate.
func TestPrivacyKnownOverlapPreservesBlock(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.Actions = map[string]string{
			"API_KEY": blockAction,
			"TOKEN":   warnAction,
		}
	})
	store := mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
	const session = "synthetic-session-known-overlap"
	const short = "SYNTHETIC_KNOWN_OVERLAP_7f3a"
	const long = short + "-long"

	publishLease(t, store, p, session, "API_KEY", short)
	publishLease(t, store, p, session, "TOKEN", long)

	lease := mustBegin(t, store, Scope{SessionHMAC: session}, p)
	text := "prefix " + long + " suffix"
	candidates := lease.Known(text)
	start := strings.Index(text, short)
	if start < 0 {
		t.Fatal("case 1: overlap fixture text is missing its value")
	}
	var shortSeen, longSeen bool
	for _, c := range candidates {
		if c.Start != start {
			continue
		}
		if c.End == start+len(short) && c.Kind == "API_KEY" && c.By == ByKnown {
			shortSeen = true
		}
		if c.End == start+len(long) && c.Kind == "TOKEN" && c.By == ByKnown {
			longSeen = true
		}
	}
	if !shortSeen || !longSeen {
		t.Fatalf("case 2: overlapping known values were collapsed: short=%t long=%t", shortSeen, longSeen)
	}

	resolved, err := ResolveCandidates(text, p, candidates)
	if err != nil {
		t.Fatalf("case 3: resolve known overlap: %v", err)
	}
	var blockSeen bool
	for _, c := range resolved {
		if c.Start == start && c.End == start+len(short) &&
			c.Kind == "API_KEY" && c.By == ByKnown && c.Action == blockAction {
			blockSeen = true
		}
	}
	if !blockSeen {
		t.Fatal("case 4: a longer known value hid the overlapping block candidate")
	}
}

// TestPrivacyKnownDoesNotOutliveIdlePartition proves a lease holds no private
// snapshot of idle originals: after idle expiry, the live lookup has nothing.
func TestPrivacyKnownDoesNotOutliveIdlePartition(t *testing.T) {
	clock := newFakeClock()
	limits := testMemoryLimits(clock)
	limits.IdleTTL = 10 * time.Minute
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
	})
	store := mustTokenStore(t, testTokenKey, limits)
	const session = "synthetic-session-known-expiry"
	publishLease(t, store, p, session, "API_KEY", rawKnownOne)

	lease := mustBegin(t, store, Scope{SessionHMAC: session}, p)
	clock.Advance(11 * time.Minute)
	_ = mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-known-expiry-other"}, p)

	if got := lease.Known(rawKnownOne); len(got) != 0 {
		t.Fatalf("case 1: idle eviction left a lease snapshot: %d candidates", len(got))
	}
	store.mu.Lock()
	partition := store.partitions[session]
	store.mu.Unlock()
	if partition != nil {
		t.Fatal("case 2: expired idle partition was retained")
	}
	lease.Close()
}

func newSamePrefixKnownStore(t *testing.T, p Policy, count int) (*TokenStore, *knownIndex) {
	t.Helper()
	limits := testMemoryLimits(nil)
	limits.IdleMaxValues = 512
	limits.IdleBytes = 4 << 20
	store := mustTokenStore(t, testTokenKey, limits)
	const session = "synthetic-session-known-same-prefix"
	lease := mustBegin(t, store, Scope{SessionHMAC: session}, p)
	for i := 0; i < count; i++ {
		value := fmt.Sprintf("sk-proj-%012d", i)
		if _, err := lease.Replace("API_KEY", value); err != nil {
			t.Fatalf("case 1: seed replacement %d: %v", i, err)
		}
	}
	if err := lease.PublishKnown(); err != nil {
		t.Fatalf("case 2: publish same-prefix values: %v", err)
	}
	lease.Close()
	store.mu.Lock()
	partition := store.partitions[session]
	store.mu.Unlock()
	if partition == nil || partition.known == nil {
		t.Fatal("case 3: same-prefix idle partition missing")
	}
	return store, partition.known
}

// TestPrivacyKnownSamePrefixMissWorkBounded counts actual radix matching steps
// for a miss that shares the common vendor prefix. Work must not grow with the
// number of stored values sharing that prefix.
func TestPrivacyKnownSamePrefixMissWorkBounded(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
	})
	_, smallIndex := newSamePrefixKnownStore(t, p, 24)
	store, largeIndex := newSamePrefixKnownStore(t, p, 96)

	miss := strings.Repeat("sk-proj-", 64) + "Z"
	smallOut, smallWork := smallIndex.spansWork(miss, nil)
	largeOut, largeWork := largeIndex.spansWork(miss, nil)
	if len(smallOut) != 0 || len(largeOut) != 0 {
		t.Fatalf("case 1: same-prefix miss produced candidates: small=%d large=%d", len(smallOut), len(largeOut))
	}
	if smallWork == 0 || largeWork == 0 {
		t.Fatal("case 2: index work was not counted")
	}
	if largeWork > smallWork*2+16 {
		t.Fatalf("case 3: same-prefix miss work grew with stored values: %d -> %d", smallWork, largeWork)
	}
	if largeWork > len(miss)*16 {
		t.Fatalf("case 4: same-prefix miss work was not bounded by text length: %d for %d bytes", largeWork, len(miss))
	}

	const session = "synthetic-session-known-same-prefix"
	reader := mustBegin(t, store, Scope{SessionHMAC: session}, p)
	other := mustBegin(t, store, Scope{SessionHMAC: session}, p)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 16; i++ {
			if got := reader.Known(miss); len(got) != 0 {
				t.Errorf("case 5: concurrent miss produced %d candidates", len(got))
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		other.Close()
	}()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("case 6: bounded known progression did not finish with a simultaneous Close")
	}
	reader.Close()
}
