package privacy

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"
)

func TestPrivacyIdleTTLAndLRU(t *testing.T) {
	clock := newFakeClock()
	limits := testMemoryLimits(clock)
	limits.IdleMaxPartitions = 1
	limits.IdleTTL = 10 * time.Minute
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
	})
	store := mustTokenStore(t, testTokenKey, limits)

	publishLease(t, store, p, "synthetic-session-lru-a", "API_KEY", rawKnownOne)
	publishLease(t, store, p, "synthetic-session-lru-b", "API_KEY", rawStableBeta)

	old := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-lru-a"}, p)
	if got := old.Known(rawKnownOne); len(got) != 0 {
		t.Fatal("LRU did not evict the least recently used idle partition")
	}
	current := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-lru-b"}, p)
	if got := current.Known(rawStableBeta); len(got) != 1 {
		t.Fatal("LRU evicted the most recently used idle partition")
	}

	clock.Advance(11 * time.Minute)
	expired := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-lru-b"}, p)
	if got := expired.Known(rawStableBeta); len(got) != 0 {
		t.Fatal("idle partition survived its TTL")
	}
}

func TestPrivacyIdleValueAndByteBounds(t *testing.T) {
	clock := newFakeClock()
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
	})

	valueLimits := testMemoryLimits(clock)
	valueLimits.IdleMaxPartitions = 4
	valueLimits.IdleMaxValues = 1
	valueStore := mustTokenStore(t, testTokenKey, valueLimits)
	publishLease(t, valueStore, p, "synthetic-session-bytes-a", "API_KEY", rawKnownOne)
	publishLease(t, valueStore, p, "synthetic-session-bytes-b", "API_KEY", rawStableBeta)
	first := mustBegin(t, valueStore, Scope{SessionHMAC: "synthetic-session-bytes-a"}, p)
	if got := first.Known(rawKnownOne); len(got) != 0 {
		t.Fatal("idle value count exceeded its bound without eviction")
	}
	second := mustBegin(t, valueStore, Scope{SessionHMAC: "synthetic-session-bytes-b"}, p)
	if got := second.Known(rawStableBeta); len(got) != 1 {
		t.Fatal("idle value bound evicted the newest partition")
	}

	probe := mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
	probeLease := mustBegin(t, probe, Scope{SessionHMAC: "synthetic-session-size-probe"}, p)
	mustReplace(t, probeLease, "API_KEY", rawKnownOne)
	entrySize := probeLease.activeBytes
	probeLease.Close()

	sameLimits := testMemoryLimits(clock)
	sameLimits.IdleMaxPartitions = 4
	sameLimits.IdleMaxValues = 1
	sameStore := mustTokenStore(t, testTokenKey, sameLimits)
	publishLease(t, sameStore, p, "synthetic-session-same", "API_KEY", rawKnownOne)
	publishLease(t, sameStore, p, "synthetic-session-same", "API_KEY", rawStableBeta)
	sameLease := mustBegin(t, sameStore, Scope{SessionHMAC: "synthetic-session-same"}, p)
	if got := sameLease.Known(rawKnownOne); len(got) != 0 {
		t.Fatal("same-session capacity did not evict the oldest idle value")
	}
	if got := sameLease.Known(rawStableBeta); len(got) != 1 {
		t.Fatal("same-session capacity lost the newest idle value")
	}

	byteLimits := testMemoryLimits(clock)
	byteLimits.IdleMaxPartitions = 4
	byteLimits.IdleBytes = entrySize
	byteStore := mustTokenStore(t, testTokenKey, byteLimits)
	publishLease(t, byteStore, p, "synthetic-session-size-a", "API_KEY", rawKnownOne)
	publishLease(t, byteStore, p, "synthetic-session-size-b", "API_KEY", rawStableBeta)
	oldBytes := mustBegin(t, byteStore, Scope{SessionHMAC: "synthetic-session-size-a"}, p)
	if got := oldBytes.Known(rawKnownOne); len(got) != 0 {
		t.Fatal("idle byte budget exceeded without LRU eviction")
	}
	newBytes := mustBegin(t, byteStore, Scope{SessionHMAC: "synthetic-session-size-b"}, p)
	if got := newBytes.Known(rawStableBeta); len(got) != 1 {
		t.Fatal("idle byte budget evicted the newest partition")
	}

	rollbackLimits := testMemoryLimits(clock)
	rollbackLimits.IdleMaxValues = 1
	rollbackStore := mustTokenStore(t, testTokenKey, rollbackLimits)
	failed := mustBegin(t, rollbackStore, Scope{SessionHMAC: "synthetic-session-rollback"}, p)
	kept := mustReplace(t, failed, "API_KEY", rawPinnedOne)
	_ = mustReplace(t, failed, "API_KEY", rawSecondOne)
	if err := failed.PublishKnown(); err == nil {
		t.Fatal("oversized idle publish was accepted")
	}
	if got, ok := failed.snapshotMappings()[kept]; !ok || got != rawPinnedOne {
		t.Fatal("failed publish revoked the active mapping")
	}
	failed.Close()
	failed.Close()
	afterRollback := mustBegin(t, rollbackStore, Scope{SessionHMAC: "synthetic-session-rollback"}, p)
	if got := afterRollback.Known(rawPinnedOne); len(got) != 0 {
		t.Fatal("failed publish polluted idle known state")
	}
}

func TestPrivacyConcurrentLeasesAndClose(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
	})
	limits := testMemoryLimits(nil)
	limits.IdleMaxPartitions = 8
	limits.IdleMaxValues = 128
	store := mustTokenStore(t, testTokenKey, limits)

	const leases = 24
	values := make([]string, leases)
	var wg sync.WaitGroup
	for i := 0; i < leases; i++ {
		i := i
		values[i] = fmt.Sprintf("SYNTHETIC_CONCURRENT_%02d_value", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-concurrent"}, p)
			if _, err := lease.Replace("API_KEY", values[i]); err != nil {
				t.Errorf("concurrent replace: %v", err)
				return
			}
			if err := lease.PublishKnown(); err != nil {
				t.Errorf("concurrent publish: %v", err)
				return
			}
			lease.Close()
			lease.Close()
		}()
	}
	wg.Wait()

	reader := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-concurrent"}, p)
	for _, value := range values {
		if got := reader.Known(value); len(got) != 1 {
			t.Fatalf("concurrent lease value was lost: %d candidates", len(got))
		}
	}

	once := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-close"}, p)
	mustReplace(t, once, "API_KEY", rawStableAlpha)
	var closes sync.WaitGroup
	for i := 0; i < 8; i++ {
		closes.Add(1)
		go func() {
			defer closes.Done()
			once.Close()
		}()
	}
	closes.Wait()

	pinned := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-pinned"}, p)
	pinnedReplacement := mustReplace(t, pinned, "API_KEY", rawPinnedOne)
	var others sync.WaitGroup
	for i := 0; i < 8; i++ {
		i := i
		others.Add(1)
		go func() {
			defer others.Done()
			other := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-pinned"}, p)
			if _, err := other.Replace("API_KEY", fmt.Sprintf("SYNTHETIC_PINNED_OTHER_%02d_value", i)); err != nil {
				t.Errorf("other replace: %v", err)
				return
			}
			other.Close()
			other.Close()
		}()
	}
	others.Wait()
	if got, ok := pinned.snapshotMappings()[pinnedReplacement]; !ok || got != rawPinnedOne {
		t.Fatal("another concurrent lease's Close revoked an active mapping")
	}
}

func TestPrivacyCaptureBoundedClone(t *testing.T) {
	source := map[string]string{
		"hit-1": rawStableAlpha,
		"hit-2": "SYNTHETIC_CAPTURE_SECOND_8c17ad",
	}
	capture := newCapture(source)
	source["hit-1"] = "SYNTHETIC_MUTATED_e4a90c"
	if got, ok := capture.Reveal("hit-1"); !ok || got != rawStableAlpha {
		t.Fatal("capture retained the caller's mutable map")
	}
	if got, ok := capture.Reveal("hit-2"); !ok || got != "SYNTHETIC_CAPTURE_SECOND_8c17ad" {
		t.Fatal("capture lost a bound hit")
	}
	if _, ok := capture.Reveal("{{API_KEY_aaaaaaaaaaaaaaaaaaaaaaaaaa}}"); ok {
		t.Fatal("capture revealed by an arbitrary replacement")
	}
	if _, ok := capture.Reveal(""); ok {
		t.Fatal("capture revealed an empty hit ID")
	}
	if capture.SizeBytes() <= 0 {
		t.Fatal("capture size was not billed")
	}

	clone, ok := capture.Clone(capture.SizeBytes())
	if !ok || clone.SizeBytes() != capture.SizeBytes() {
		t.Fatal("capture clone at its exact size failed")
	}
	if got, ok := clone.Reveal("hit-1"); !ok || got != rawStableAlpha {
		t.Fatal("capture clone did not hold the same bounded hits")
	}
	failed, ok := capture.Clone(capture.SizeBytes() - 1)
	if ok || failed.SizeBytes() != 0 {
		t.Fatal("oversized capture clone was accepted or retained state")
	}
	if _, ok := failed.Reveal("hit-1"); ok {
		t.Fatal("failed capture clone exposed a hidden mapping")
	}

	empty := newCapture(nil)
	if empty.SizeBytes() != 0 {
		t.Fatal("empty capture has a non-zero size")
	}
	if _, ok := empty.Clone(0); !ok {
		t.Fatal("empty capture clone with zero budget failed")
	}

	ignored := newCapture(map[string]string{"": rawStableAlpha})
	if _, ok := ignored.Reveal(""); ok {
		t.Fatal("capture accepted an empty hit ID")
	}
	if strings.Contains(fmt.Sprintf("%v", capture), rawStableAlpha) {
		t.Fatal("capture String leaked an original")
	}
}

// TestPrivacyTargetEvictionKeepsAllPendingKnown reproduces the target-partition
// eviction plan: history {A,C} plus pending {A,B} at a two-value idle limit.
// Evicting the target must re-plan both A and B, not keep the stale A dedupe.
func TestPrivacyTargetEvictionKeepsAllPendingKnown(t *testing.T) {
	clock := newFakeClock()
	limits := testMemoryLimits(clock)
	limits.IdleMaxPartitions = 4
	limits.IdleMaxValues = 2
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
	})
	store := mustTokenStore(t, testTokenKey, limits)
	const session = "synthetic-session-target-eviction"
	const firstValue = "SYNTHETIC_TARGET_EVICT_A_5b71"
	const secondValue = "SYNTHETIC_TARGET_EVICT_B_9c42"
	const retainedValue = "SYNTHETIC_TARGET_EVICT_C_3d80"

	publishLease(t, store, p, session, "API_KEY", firstValue)
	publishLease(t, store, p, session, "API_KEY", retainedValue)

	lease := mustBegin(t, store, Scope{SessionHMAC: session}, p)
	mustReplace(t, lease, "API_KEY", firstValue)
	mustReplace(t, lease, "API_KEY", secondValue)
	if err := lease.PublishKnown(); err != nil {
		t.Fatalf("case 1: publish target eviction: %v", err)
	}
	lease.Close()

	reader := mustBegin(t, store, Scope{SessionHMAC: session}, p)
	if got := reader.Known(firstValue); len(got) != 1 {
		t.Fatalf("case 2: target eviction lost pending value A: %d candidates", len(got))
	}
	if got := reader.Known(secondValue); len(got) != 1 {
		t.Fatalf("case 3: target eviction lost pending value B: %d candidates", len(got))
	}
	store.mu.Lock()
	active := store.activeBytes
	store.mu.Unlock()
	if active != 0 {
		t.Fatalf("case 4: active bytes after publish+Close=%d, want 0", active)
	}
	reader.Close()

	failLimits := testMemoryLimits(clock)
	failLimits.IdleMaxValues = 1
	failStore := mustTokenStore(t, testTokenKey, failLimits)
	failed := mustBegin(t, failStore, Scope{SessionHMAC: "synthetic-session-target-fail"}, p)
	mustReplace(t, failed, "API_KEY", firstValue)
	mustReplace(t, failed, "API_KEY", secondValue)
	if err := failed.PublishKnown(); err == nil {
		t.Fatal("case 5: oversized target replacement was accepted")
	}
	failStore.mu.Lock()
	failedPartition := failStore.partitions["synthetic-session-target-fail"]
	failedActive := failStore.activeBytes
	failStore.mu.Unlock()
	if failedPartition != nil {
		t.Fatal("case 6: failed target publish left idle state")
	}
	if failedActive <= 0 {
		t.Fatal("case 7: failed target publish revoked the active lease")
	}
	failed.Close()
}

// TestPrivacyOwnedStringBacking checks the store owns exact-sized strings
// rather than retaining caller backing arrays. Address comparison is test-only
// and never mutates string data.
func TestPrivacyOwnedStringBacking(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
	})
	store := mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
	const rawValue = "SYNTHETIC_OWNED_VALUE_5f20"
	const rawSession = "synthetic-session-owned-7a13"

	valuePad := strings.Repeat("V", 1<<20)
	valueBacking := valuePad + rawValue + strings.Repeat("v", 64)
	valueView := valueBacking[len(valuePad) : len(valuePad)+len(rawValue)]

	sessionPad := strings.Repeat("S", 1<<20)
	sessionBacking := sessionPad + rawSession
	sessionView := sessionBacking[len(sessionBacking)-len(rawSession):]

	hitPad := strings.Repeat("H", 1<<20)
	hitBacking := hitPad + "hit-owned-1"
	hitView := hitBacking[len(hitPad):]

	lease, err := store.Begin(Scope{SessionHMAC: sessionView, LinkID: sessionView}, p)
	if err != nil {
		t.Fatalf("case 1: begin: %v", err)
	}
	replacement := mustReplace(t, lease, "API_KEY", valueView)

	store.mu.Lock()
	entry := lease.mappings[replacement]
	binding := store.tokens[replacement]
	ownedSession := lease.scope.SessionHMAC
	store.mu.Unlock()
	if entry == nil || binding.value != rawValue {
		t.Fatal("case 2: owned mapping/binding missing")
	}
	if entry.value != rawValue || ownedSession != rawSession {
		t.Fatal("case 3: owned strings changed content")
	}
	if unsafe.StringData(entry.value) == unsafe.StringData(valueView) {
		t.Fatal("case 4: mapping retains the caller's large value backing")
	}
	if unsafe.StringData(binding.value) != unsafe.StringData(entry.value) {
		t.Fatal("case 5: token binding does not reference the lease's owned value")
	}
	if unsafe.StringData(ownedSession) == unsafe.StringData(sessionView) {
		t.Fatal("case 6: lease retains the caller's large session backing")
	}

	if err := lease.PublishKnown(); err != nil {
		t.Fatalf("case 7: publish owned value: %v", err)
	}
	store.mu.Lock()
	var knownEntry *knownValueEntry
	if partition := store.partitions[rawSession]; partition != nil {
		knownEntry = partition.known.values[rawValue]
	}
	var storedSession *byte
	for key := range store.partitions {
		if key == rawSession {
			storedSession = unsafe.StringData(key)
		}
	}
	store.mu.Unlock()
	if knownEntry == nil {
		t.Fatal("case 8: published known entry missing")
	}
	if unsafe.StringData(knownEntry.value) != unsafe.StringData(entry.value) {
		t.Fatal("case 9: known index does not reference the owned value")
	}
	if storedSession == unsafe.StringData(sessionView) {
		t.Fatal("case 10: partition key retains the caller's large session backing")
	}

	capture := newCapture(map[string]string{hitView: valueView})
	if got, ok := capture.Reveal("hit-owned-1"); !ok || got != rawValue {
		t.Fatal("case 11: capture changed the owned hit value")
	}
	for hitID, value := range capture.values {
		if unsafe.StringData(hitID) == unsafe.StringData(hitView) {
			t.Fatal("case 12: capture retains the caller's large hit-ID backing")
		}
		if unsafe.StringData(value) == unsafe.StringData(valueView) {
			t.Fatal("case 13: capture retains the caller's large value backing")
		}
	}
	clone, ok := capture.Clone(capture.SizeBytes())
	if !ok {
		t.Fatal("case 14: owned capture clone failed")
	}
	for hitID, value := range clone.values {
		if unsafe.StringData(hitID) == unsafe.StringData(hitView) ||
			unsafe.StringData(value) == unsafe.StringData(valueView) {
			t.Fatal("case 15: capture clone retains a caller backing")
		}
	}
	if got, ok := clone.Reveal("hit-owned-1"); !ok || got != rawValue {
		t.Fatal("case 16: capture clone lost its independently scoped hit")
	}
	if strings.Contains(fmt.Sprintf("%v", capture), rawValue) ||
		strings.Contains(fmt.Sprintf("%+v", lease), rawValue) {
		t.Fatal("case 17: safe output printed an original value")
	}
	lease.Close()
}

// TestPrivacyCanonicalOwnedEntryAcrossLeases proves an identical binding shares
// one immutable owned mapping entry across active leases and idle partitions,
// while each lease and the idle partition still bill their own entry cost.
func TestPrivacyCanonicalOwnedEntryAcrossLeases(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
	})
	store := mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
	const firstSession = "synthetic-session-canonical-a"
	const secondSession = "synthetic-session-canonical-b"
	const value = "SYNTHETIC_CANONICAL_VALUE_4d20"

	first := mustBegin(t, store, Scope{SessionHMAC: firstSession}, p)
	second := mustBegin(t, store, Scope{SessionHMAC: secondSession}, p)
	firstReplacement := mustReplace(t, first, "API_KEY", value)
	secondReplacement := mustReplace(t, second, "API_KEY", value)
	if firstReplacement != secondReplacement {
		t.Fatal("case 1: identical binding produced different replacements")
	}

	store.mu.Lock()
	firstEntry := first.mappings[firstReplacement]
	secondEntry := second.mappings[secondReplacement]
	canonicalBefore := store.tokens[firstReplacement]
	activeBefore := store.activeBytes
	store.mu.Unlock()
	if firstEntry == nil || secondEntry == nil || canonicalBefore.value != value {
		t.Fatal("case 2: canonical binding fixture missing")
	}
	if firstEntry != secondEntry {
		t.Fatal("case 3: identical binding allocated separate owned entries")
	}
	if unsafe.StringData(firstEntry.value) != unsafe.StringData(secondEntry.value) {
		t.Fatal("case 4: identical binding kept separate original backing")
	}
	if activeBefore != firstEntry.size*2 {
		t.Fatalf("case 5: per-lease active charges=%d, want %d", activeBefore, firstEntry.size*2)
	}

	// Publish only the second lease, then release both active leases.
	if err := second.PublishKnown(); err != nil {
		t.Fatalf("case 6: publish second lease: %v", err)
	}
	second.Close()
	first.Close()

	store.mu.Lock()
	partition := store.partitions[secondSession]
	var idleEntry *mappingEntry
	if partition != nil {
		idleEntry = partition.entries[firstReplacement]
	}
	canonicalAfter := store.tokens[firstReplacement]
	refs := store.tokenRefs[firstReplacement]
	activeAfter := store.activeBytes
	store.mu.Unlock()
	if partition == nil || idleEntry == nil || canonicalAfter.value != value {
		t.Fatal("case 7: idle partition or collision index lost the canonical entry")
	}
	if idleEntry != firstEntry {
		t.Fatal("case 8: idle partition retained a separate owned entry")
	}
	if unsafe.StringData(canonicalAfter.value) != unsafe.StringData(idleEntry.value) {
		t.Fatal("case 9: collision index and idle partition keep separate owned originals")
	}
	if refs != 1 {
		t.Fatalf("case 10: canonical references=%d, want 1 idle reference", refs)
	}
	if activeAfter != 0 {
		t.Fatalf("case 11: active bytes after both Close=%d, want 0", activeAfter)
	}

	reader := mustBegin(t, store, Scope{SessionHMAC: secondSession}, p)
	if got := reader.Known(value); len(got) != 1 {
		t.Fatalf("case 12: canonical idle value is not recognized: %d candidates", len(got))
	}
	reader.Close()

	oneLimit := testMemoryLimits(nil)
	oneLimit.ActiveBytes = firstEntry.size
	one := mustTokenStore(t, testTokenKey, oneLimit)
	holder := mustBegin(t, one, Scope{SessionHMAC: "synthetic-session-canonical-budget"}, p)
	mustReplace(t, holder, "API_KEY", value)
	waived := mustBegin(t, one, Scope{SessionHMAC: "synthetic-session-canonical-budget"}, p)
	if _, err := waived.Replace("API_KEY", value); err == nil {
		t.Fatal("case 13: canonical sharing waived the per-lease aggregate active charge")
	}
	holder.Close()
	waived.Close()
}

// TestPrivacyCanonicalConcurrentIdenticalReplace checks that simultaneous
// identical Replace calls across sessions converge on one canonical entry.
func TestPrivacyCanonicalConcurrentIdenticalReplace(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
	})
	store := mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
	const value = "SYNTHETIC_CANONICAL_CONCURRENT_8e21"
	const count = 12
	type result struct {
		lease       *MappingLease
		entry       *mappingEntry
		replacement string
		err         error
	}
	results := make([]result, count)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			lease, err := store.Begin(Scope{SessionHMAC: fmt.Sprintf("synthetic-session-canonical-concurrent-%02d", i)}, p)
			if err != nil {
				results[i] = result{err: err}
				return
			}
			replacement, err := lease.Replace("API_KEY", value)
			if err != nil {
				results[i] = result{lease: lease, err: err}
				return
			}
			store.mu.Lock()
			entry := lease.mappings[replacement]
			store.mu.Unlock()
			results[i] = result{lease: lease, entry: entry, replacement: replacement}
		}()
	}
	close(start)
	wg.Wait()

	var canonical *mappingEntry
	var canonicalReplacement string
	for i, result := range results {
		if result.err != nil {
			if result.lease != nil {
				result.lease.Close()
			}
			t.Fatalf("case %d: concurrent identical replace failed", i+1)
		}
		if result.entry == nil {
			t.Fatalf("case %d: concurrent replacement has no entry", i+1)
		}
		if canonical == nil {
			canonical = result.entry
			canonicalReplacement = result.replacement
			continue
		}
		if result.entry != canonical || result.replacement != canonicalReplacement {
			t.Fatalf("case %d: concurrent identical binding did not share the canonical entry", i+1)
		}
	}
	store.mu.Lock()
	indexed := store.tokens[canonicalReplacement]
	active := store.activeBytes
	refs := store.tokenRefs[canonicalReplacement]
	store.mu.Unlock()
	if indexed != canonical {
		t.Fatal("case 13: collision index does not hold the concurrent canonical entry")
	}
	if active != canonical.size*count {
		t.Fatalf("case 14: per-lease active charges=%d, want %d", active, canonical.size*count)
	}
	if refs != count {
		t.Fatalf("case 15: canonical references=%d, want %d", refs, count)
	}
	for _, result := range results {
		result.lease.Close()
	}
	store.mu.Lock()
	active = store.activeBytes
	_, indexedPresent := store.tokens[canonicalReplacement]
	refs = store.tokenRefs[canonicalReplacement]
	store.mu.Unlock()
	if active != 0 || indexedPresent || refs != 0 {
		t.Fatalf("case 16: canonical leaked after all Close: active=%d indexed=%t refs=%d", active, indexedPresent, refs)
	}
}
