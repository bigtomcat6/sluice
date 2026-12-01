package privacy

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	rawStableAlpha = "SYNTHETIC_ALPHA_7f3c9d"
	rawStableBeta  = "SYNTHETIC_BETA_1a2b3c"
	rawKnownOne    = "SYNTHETIC_KNOWN_42f17a"
	rawAllowedOne  = "SYNTHETIC_ALLOWED_93b2e1"
	rawCustomOne   = "gw_synthetic_custom_5d20af"
	rawPinnedOne   = "SYNTHETIC_PINNED_c18d42"
	rawSecondOne   = "SYNTHETIC_SECOND_6e90af"
	rawThirdOne    = "SYNTHETIC_THIRD_0b48ce"
)

var testTokenKey = []byte("synthetic-token-key-0123456789ab")

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Unix(1_800_000_000, 0).UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func privacyTestPolicy(t *testing.T, mutate func(*Settings)) Policy {
	t.Helper()
	repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
	snapshot := repo.Inspect()
	settings := snapshot.Settings
	settings.Enabled = true
	if mutate != nil {
		mutate(&settings)
	}
	updated, err := repo.Update(context.Background(), UpdateRequest{
		BaseRevision: snapshot.Revision,
		Settings:     settings,
	})
	if err != nil {
		t.Fatalf("prepare privacy policy: %v", err)
	}
	if !updated.Available {
		t.Fatalf("prepare privacy policy unavailable: %s", updated.ErrorCode)
	}
	return repo.Freeze()
}

func testMemoryLimits(clock *fakeClock) MemoryLimits {
	limits := DefaultMemoryLimits()
	limits.IdleMaxPartitions = 8
	limits.IdleMaxValues = 256
	limits.IdleBytes = 1 << 20
	limits.IdleTTL = time.Hour
	limits.ActiveBytes = 1 << 20
	if clock != nil {
		limits.now = clock.Now
	}
	return limits
}

func mustTokenStore(t *testing.T, key []byte, limits MemoryLimits) *TokenStore {
	t.Helper()
	store, err := NewTokenStore(key, limits)
	if err != nil {
		t.Fatalf("new token store: %v", err)
	}
	if store == nil {
		t.Fatal("new token store returned nil")
	}
	return store
}

func mustBegin(t *testing.T, store *TokenStore, scope Scope, p Policy) *MappingLease {
	t.Helper()
	lease, err := store.Begin(scope, p)
	if err != nil {
		t.Fatalf("begin mapping lease: %v", err)
	}
	if lease == nil {
		t.Fatal("begin returned a nil lease")
	}
	return lease
}

func mustReplace(t *testing.T, lease *MappingLease, kind, value string) string {
	t.Helper()
	replacement, err := lease.Replace(kind, value)
	if err != nil {
		t.Fatalf("replace %s: %v", kind, err)
	}
	return replacement
}

func publishLease(t *testing.T, store *TokenStore, p Policy, session, kind, value string) string {
	t.Helper()
	lease := mustBegin(t, store, Scope{SessionHMAC: session, LinkID: "synthetic-link"}, p)
	replacement := mustReplace(t, lease, kind, value)
	if err := lease.PublishKnown(); err != nil {
		t.Fatalf("publish known value: %v", err)
	}
	lease.Close()
	return replacement
}

// TestPrivacyStableTokensAndRebuild covers P03/P04: the tag depends on the
// key, kind, format, and value only. It is not salted by the session, and a
// rebuilt store reproduces the same replacement before it can be restored.
func TestPrivacyStableTokensAndRebuild(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.PreserveFormat = false
	})
	limits := testMemoryLimits(nil)
	store := mustTokenStore(t, testTokenKey, limits)

	first := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-a", LinkID: "link-a"}, p)
	alpha := mustReplace(t, first, "API_KEY", rawStableAlpha)
	if strings.Contains(alpha, rawStableAlpha) {
		t.Fatal("replacement contains the original value")
	}
	if len(store.tagFor("API_KEY", rawStableAlpha)) != 16 {
		t.Fatal("token tag is not 128 bits")
	}

	second := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-b", LinkID: "link-b"}, p)
	if again := mustReplace(t, second, "API_KEY", rawStableAlpha); again != alpha {
		t.Fatalf("same key/kind/value token changed across sessions: %q != %q", again, alpha)
	}
	if otherKind := mustReplace(t, second, "TOKEN", rawStableAlpha); otherKind == alpha {
		t.Fatal("different kinds produced the same token")
	}
	if otherValue := mustReplace(t, second, "API_KEY", rawStableBeta); otherValue == alpha {
		t.Fatal("different values produced the same token")
	}

	rebuilt := mustTokenStore(t, testTokenKey, limits)
	afterRestart := mustBegin(t, rebuilt, Scope{SessionHMAC: "synthetic-session-c"}, p)
	restoredTag := mustReplace(t, afterRestart, "API_KEY", rawStableAlpha)
	if restoredTag != alpha {
		t.Fatalf("rebuilt store changed token identity: %q != %q", restoredTag, alpha)
	}
	if got, ok := afterRestart.snapshotMappings()[restoredTag]; !ok || got != rawStableAlpha {
		t.Fatal("rebuilt lease cannot restore the original it actually referenced")
	}

	capture := newCapture(map[string]string{"hit-1": rawStableAlpha})
	if got, ok := capture.Reveal("hit-1"); !ok || got != rawStableAlpha {
		t.Fatal("capture did not expose the bound hit")
	}
	if _, ok := capture.Reveal(restoredTag); ok {
		t.Fatal("capture revealed by a replacement instead of a hit ID")
	}
}

// TestPrivacyCollisionAndPinnedBudget injects a narrow tag collision and a
// small active budget. Collisions and over-budget replacements fail closed,
// while an existing active mapping remains readable.
func TestPrivacyCollisionAndPinnedBudget(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.PreserveFormat = false
	})
	limits := testMemoryLimits(nil)

	store := mustTokenStore(t, testTokenKey, limits)
	store.tagOverride = func(kind, value string) [16]byte {
		return [16]byte{0x5a}
	}
	first := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-collision"}, p)
	pinned := mustReplace(t, first, "API_KEY", rawPinnedOne)
	if _, err := first.Replace("API_KEY", rawSecondOne); err == nil {
		t.Fatal("collision accepted against the current active mapping")
	}
	if got, ok := first.snapshotMappings()[pinned]; !ok || got != rawPinnedOne {
		t.Fatal("collision evicted the active pinned mapping")
	}
	if err := first.PublishKnown(); err != nil {
		t.Fatalf("publish collision fixture: %v", err)
	}
	first.Close()
	first.Close()
	store.mu.Lock()
	activeAfterClose := store.activeBytes
	idleRetained := store.partitions["synthetic-session-collision"] != nil
	store.mu.Unlock()
	if activeAfterClose != 0 || !idleRetained {
		t.Fatalf("idle-only collision fixture state: active=%d idle=%t", activeAfterClose, idleRetained)
	}

	retained := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-collision"}, p)
	if _, err := retained.Replace("API_KEY", rawThirdOne); err == nil {
		t.Fatal("collision accepted against a retained idle mapping")
	}
	retained.Close()

	probe := mustTokenStore(t, testTokenKey, limits)
	probeLease := mustBegin(t, probe, Scope{SessionHMAC: "synthetic-session-probe"}, p)
	mustReplace(t, probeLease, "API_KEY", rawPinnedOne)
	exactActive := probeLease.activeBytes
	if exactActive <= 0 {
		t.Fatal("test did not observe the billed active size")
	}
	probeLease.Close()

	smallLimits := limits
	smallLimits.ActiveBytes = exactActive
	small := mustTokenStore(t, testTokenKey, smallLimits)
	budgeted := mustBegin(t, small, Scope{SessionHMAC: "synthetic-session-budget"}, p)
	pinnedAgain := mustReplace(t, budgeted, "API_KEY", rawPinnedOne)
	if _, err := budgeted.Replace("API_KEY", rawSecondOne); err == nil {
		t.Fatal("active capacity overrun accepted")
	}
	if got, ok := budgeted.snapshotMappings()[pinnedAgain]; !ok || got != rawPinnedOne {
		t.Fatal("capacity failure evicted the active mapping")
	}

	other := mustBegin(t, small, Scope{SessionHMAC: "synthetic-session-other"}, p)
	if _, err := other.Replace("API_KEY", rawThirdOne); err == nil {
		t.Fatal("aggregate active capacity overrun accepted by a second lease")
	}
	other.Close()
	other.Close()
	if got, ok := budgeted.snapshotMappings()[pinnedAgain]; !ok || got != rawPinnedOne {
		t.Fatal("another lease's Close revoked an active mapping")
	}
	budgeted.Close()
	afterClose := mustBegin(t, small, Scope{SessionHMAC: "synthetic-session-after-close"}, p)
	mustReplace(t, afterClose, "API_KEY", rawThirdOne)
	afterClose.Close()

	revokeStore := mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
	pinnedLease := mustBegin(t, revokeStore, Scope{SessionHMAC: "synthetic-session-revoke"}, p)
	pinnedReplacement := mustReplace(t, pinnedLease, "API_KEY", rawPinnedOne)
	racing := mustBegin(t, revokeStore, Scope{SessionHMAC: "synthetic-session-revoke-other"}, p)
	mustReplace(t, racing, "API_KEY", rawThirdOne)
	racing.Close()
	racing.Close()
	if got, ok := pinnedLease.snapshotMappings()[pinnedReplacement]; !ok || got != rawPinnedOne {
		t.Fatal("another lease's Close revoked an active mapping")
	}
	pinnedLease.Close()
}

// TestPrivacyAggregateActiveBudget reserves one store-wide active budget. Only
// the entries admitted before the aggregate limit may succeed; failed
// replacements reserve nothing, and each Close releases its reservation once.
func TestPrivacyAggregateActiveBudget(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.PreserveFormat = false
	})
	probeValue := fmt.Sprintf("SYNTHETIC_AGG_VALUE_%02d_%s", 0, strings.Repeat("z", 16))
	probe := mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
	probeLease := mustBegin(t, probe, Scope{SessionHMAC: "synthetic-session-aggregate-probe"}, p)
	mustReplace(t, probeLease, "API_KEY", probeValue)
	entrySize := probeLease.activeBytes
	probeLease.Close()
	if entrySize <= 0 {
		t.Fatal("case 1: aggregate probe size was not billed")
	}

	limits := testMemoryLimits(nil)
	limits.ActiveBytes = entrySize * 2
	store := mustTokenStore(t, testTokenKey, limits)
	const attempts = 8
	type attempt struct {
		lease *MappingLease
		err   error
	}
	results := make([]attempt, attempts)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			lease, err := store.Begin(Scope{SessionHMAC: "synthetic-session-aggregate"}, p)
			if err != nil {
				results[i] = attempt{err: err}
				return
			}
			value := fmt.Sprintf("SYNTHETIC_AGG_VALUE_%02d_%s", i, strings.Repeat("z", 16))
			_, err = lease.Replace("API_KEY", value)
			results[i] = attempt{lease: lease, err: err}
		}()
	}
	close(start)
	wg.Wait()

	successes := 0
	for _, result := range results {
		if result.err == nil {
			successes++
			if result.lease == nil {
				t.Fatal("case 2: successful aggregate replacement returned no lease")
			}
			continue
		}
		if result.lease == nil {
			continue
		}
		store.mu.Lock()
		mappings := len(result.lease.mappings)
		store.mu.Unlock()
		if mappings != 0 {
			t.Fatalf("case 3: failed aggregate replacement retained %d mappings", mappings)
		}
		result.lease.Close()
	}
	if successes != 2 {
		t.Fatalf("case 4: aggregate budget admitted %d entries, want 2", successes)
	}
	store.mu.Lock()
	active := store.activeBytes
	store.mu.Unlock()
	if active != entrySize*2 {
		t.Fatalf("case 5: aggregate active bytes=%d, want %d", active, entrySize*2)
	}

	for _, result := range results {
		if result.err == nil {
			result.lease.Close()
			result.lease.Close()
		}
	}
	store.mu.Lock()
	active = store.activeBytes
	store.mu.Unlock()
	if active != 0 {
		t.Fatalf("case 6: aggregate active bytes after Close=%d, want 0", active)
	}

	oneLimit := testMemoryLimits(nil)
	oneLimit.ActiveBytes = entrySize
	one := mustTokenStore(t, testTokenKey, oneLimit)
	first := mustBegin(t, one, Scope{SessionHMAC: "synthetic-session-aggregate-one"}, p)
	mustReplace(t, first, "API_KEY", probeValue)
	first.Close()
	first.Close()
	second := mustBegin(t, one, Scope{SessionHMAC: "synthetic-session-aggregate-one"}, p)
	mustReplace(t, second, "API_KEY", probeValue)
	third := mustBegin(t, one, Scope{SessionHMAC: "synthetic-session-aggregate-one"}, p)
	if _, err := third.Replace("API_KEY", probeValue); err == nil {
		t.Fatal("case 7: a double Close released more than one reservation")
	}
	second.Close()
	third.Close()
}

// TestPrivacySafeSerialization checks every public raw-holding object has a
// safe default printable and JSON surface. Capture serialization must reject
// without returning any value. TokenStore and MappingLease marshal only a
// safe empty/summary shape.
func TestPrivacySafeSerialization(t *testing.T) {
	key := []byte("synthetic-serialization-key-0123456789")
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
	})
	store := mustTokenStore(t, key, testMemoryLimits(nil))
	lease := mustBegin(t, store, Scope{SessionHMAC: "synthetic-session-serialize"}, p)
	replacement := mustReplace(t, lease, "API_KEY", rawStableAlpha)
	capture := newCapture(map[string]string{"hit-serialize": rawStableAlpha})

	for _, object := range []any{store, lease, capture, *store, *lease} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			printed := fmt.Sprintf(verb, object)
			for _, secret := range []string{rawStableAlpha, replacement, string(key)} {
				if secret != "" && strings.Contains(printed, secret) {
					t.Fatalf("%s leaked a raw value, key, or mapping", verb)
				}
			}
		}
	}

	for _, object := range []any{store, lease, *store, *lease} {
		encoded, err := json.Marshal(object)
		if err == nil {
			for _, secret := range []string{rawStableAlpha, replacement, string(key)} {
				if strings.Contains(string(encoded), secret) {
					t.Fatal("TokenStore/MappingLease JSON leaked raw state")
				}
			}
		}
	}

	encoded, err := json.Marshal(capture)
	if err == nil {
		t.Fatal("Capture JSON serialization was accepted")
	}
	for _, secret := range []string{rawStableAlpha, replacement, string(key)} {
		if strings.Contains(string(encoded), secret) || strings.Contains(err.Error(), secret) {
			t.Fatal("Capture serialization error leaked sensitive content")
		}
	}
}
