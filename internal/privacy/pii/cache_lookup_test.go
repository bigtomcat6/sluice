package pii

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"sluice/internal/platform"
	"sluice/internal/privacy"
)

func countTrue(flags []bool) int {
	count := 0
	for _, flag := range flags {
		if flag {
			count++
		}
	}
	return count
}

func cacheLookupIdentity(id string) privacy.ModelIdentity {
	return privacy.ModelIdentity{
		ModelSHA256:         "synthetic-model-sha-" + id,
		HelperArchiveSHA256: "synthetic-helper-sha-" + id,
		Target:              "darwin-arm64",
		DetectorVersion:     "privacy-detection/v2",
	}
}

// cacheLookupBackend pairs one cache with the exact key callback both built-in
// lookup methods use, without an installer, process or queue.
func cacheLookupBackend(t *testing.T, identity privacy.ModelIdentity) (*Backend, *GuardBackend, *detectionCache, cacheKey, []byte) {
	t.Helper()
	cache := newDetectionCache("", nil)
	go cache.loop()
	t.Cleanup(cache.stopAndWait)
	base := []byte(strings.Repeat("k", 32))
	key, err := deriveCacheKey(base, identity)
	if err != nil {
		t.Fatalf("case=cache-lookup-key-failed")
	}
	cache.use(key)
	keys := func() ([]byte, error) { return base, nil }
	return &Backend{identity: identity, cache: cache, cacheKey: keys},
		&GuardBackend{identity: identity, cache: cache, cacheKey: keys}, cache, key, base
}

// TestFindCachedQ8ServesOnlyStoredResults proves the Privacy Filter cache-only
// surface: an empty stored result is a valid hit, an absent text is a miss, and
// a fenced generation or foreign identity is never served.
func TestFindCachedQ8ServesOnlyStoredResults(t *testing.T) {
	identity := cacheLookupIdentity("q8")
	backend, _, cache, key, base := cacheLookupBackend(t, identity)
	spanText := "employee Alice Example"
	emptyText := "old text with nothing flagged"
	missingText := "never scanned"
	cache.put(key, spanText, []privacy.Found{{Start: 9, End: 22, Label: "private_person"}}, cache.generationNow())
	cache.put(key, emptyText, nil, cache.generationNow())

	result, err := backend.FindCached(context.Background(), []string{spanText, emptyText, missingText}, identity)
	if err != nil {
		t.Fatalf("case=cache-lookup-q8-failed")
	}
	if result.ModelArtifact != identity {
		t.Fatalf("case=cache-lookup-q8-identity")
	}
	if result.Chunked != nil {
		t.Fatalf("case=cache-lookup-q8-chunked")
	}
	if len(result.Hits) != 3 || !result.Hits[0] || !result.Hits[1] || result.Hits[2] {
		t.Fatalf("case=cache-lookup-q8-hits count=%d", countTrue(result.Hits))
	}
	if len(result.Matches[0]) != 1 || result.Matches[0][0].Label != "private_person" {
		t.Fatalf("case=cache-lookup-q8-span")
	}
	if len(result.Matches[1]) != 0 || result.Matches[2] != nil {
		t.Fatalf("case=cache-lookup-q8-empty")
	}

	// A reset fences every earlier entry even though the memory is cleared in
	// the same step, and a foreign expected identity is refused before any hit.
	cache.fence()
	fenced, err := backend.FindCached(context.Background(), []string{spanText}, identity)
	if err != nil {
		t.Fatalf("case=cache-lookup-q8-fenced-failed")
	}
	if fenced.Hits[0] {
		t.Fatal("case=cache-lookup-q8-fenced-hit")
	}
	foreign := identity
	foreign.DetectorVersion = "privacy-detection/v1"
	if _, err := backend.FindCached(context.Background(), []string{spanText}, foreign); err == nil {
		t.Fatal("case=cache-lookup-q8-foreign-accepted")
	}
	// An entry of another detector version is a different key identity and is
	// never served as this one's result.
	otherKey, err := deriveCacheKey(base, foreign)
	if err != nil {
		t.Fatalf("case=cache-lookup-q8-version-key")
	}
	cache.use(otherKey)
	cache.put(otherKey, spanText, []privacy.Found{{Start: 9, End: 22, Label: "private_person"}}, cache.generationNow())
	versioned, err := backend.FindCached(context.Background(), []string{spanText}, identity)
	if err != nil {
		t.Fatalf("case=cache-lookup-q8-version-failed")
	}
	if versioned.Hits[0] {
		t.Fatal("case=cache-lookup-q8-version-hit")
	}
}

// TestFindCachedGuardKeepsChunkPlanning proves Guard's cache-only surface keeps
// the source's own long-text planning without changing the cache format: a hit
// longer than one guard piece is marked chunked, an empty result included,
// while short and missing texts are not.
func TestFindCachedGuardKeepsChunkPlanning(t *testing.T) {
	identity := cacheLookupIdentity("guard")
	_, backend, cache, key, _ := cacheLookupBackend(t, identity)
	longText := strings.Repeat("a", guardPieceBytes+1)
	shortText := "short text"
	longEmpty := strings.Repeat("b", guardPieceBytes+1)
	cache.put(key, longText, []privacy.Found{{Start: 0, End: 8, Label: "private_person"}}, cache.generationNow())
	cache.put(key, longEmpty, nil, cache.generationNow())
	cache.put(key, shortText, []privacy.Found{{Start: 0, End: 5, Label: "private_person"}}, cache.generationNow())

	result, err := backend.FindCached(context.Background(), []string{longText, longEmpty, shortText, "missing"}, identity)
	if err != nil {
		t.Fatalf("case=cache-lookup-guard-failed")
	}
	if len(result.Hits) != 4 || !result.Hits[0] || !result.Hits[1] || !result.Hits[2] || result.Hits[3] {
		t.Fatalf("case=cache-lookup-guard-hits count=%d", countTrue(result.Hits))
	}
	if result.Chunked == nil || len(result.Chunked) != 4 || !result.Chunked[0] || !result.Chunked[1] || result.Chunked[2] || result.Chunked[3] {
		t.Fatalf("case=cache-lookup-guard-chunked count=%d", countTrue(result.Chunked))
	}
}

// TestFindCachedRefusesUnavailableState covers the fences around the cache read
// itself: a missing key is an aligned all-miss answer, a canceled context is an
// error, and a closed or removing detector never reports a stale hit.
func TestFindCachedRefusesUnavailableState(t *testing.T) {
	identity := cacheLookupIdentity("fence")
	q8, guard, cache, key, _ := cacheLookupBackend(t, identity)
	text := "employee Alice Example"
	cache.put(key, text, []privacy.Found{{Start: 9, End: 22, Label: "private_person"}}, cache.generationNow())

	noKey := &Backend{identity: identity, cache: cache}
	miss, err := noKey.FindCached(context.Background(), []string{text}, identity)
	if err != nil || len(miss.Hits) != 1 || miss.Hits[0] {
		t.Fatal("case=cache-lookup-no-key")
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := q8.FindCached(canceled, []string{text}, identity); err == nil {
		t.Fatal("case=cache-lookup-canceled-accepted")
	}
	q8.mu.Lock()
	q8.closed = true
	q8.mu.Unlock()
	if _, err := q8.FindCached(context.Background(), []string{text}, identity); err == nil {
		t.Fatal("case=cache-lookup-closed-accepted")
	}

	guard.mu.Lock()
	guard.removing = true
	guard.mu.Unlock()
	if _, err := guard.FindCached(context.Background(), []string{text}, identity); err == nil {
		t.Fatal("case=cache-lookup-removing-accepted")
	}
	guard.mu.Lock()
	guard.removing = false
	guard.closed = true
	guard.mu.Unlock()
	if _, err := guard.FindCached(context.Background(), []string{text}, identity); err == nil {
		t.Fatal("case=cache-lookup-guard-closed-accepted")
	}
}

// TestFindCachedProofAndDiskPresenceSurviveRestart covers the cold-reopen
// contract: the installer's in-memory Installed flag is false after a restart,
// but the same private artifact layout on disk still makes a persisted hit a
// valid handoff. The proof is invalidated by a reset. No helper is started and
// no inference is counted by any of these cache-only reads.
func TestFindCachedProofAndDiskPresenceSurviveRestart(t *testing.T) {
	fixture := newBackendFixture(t, "ok")
	fixture.keys.set([]byte(strings.Repeat("p", 32)))
	backend := fixture.open(t, true)
	identity := backend.ArtifactIdentity()
	text := "hi Alice"
	if _, err := backend.Find(context.Background(), []string{text}, privacy.RequestPriority, identity); err != nil {
		t.Fatalf("case=proof-first-failed")
	}
	warm, err := backend.FindCached(context.Background(), []string{text}, identity)
	if err != nil || len(warm.Hits) != 1 || !warm.Hits[0] {
		t.Fatalf("case=proof-warm-miss")
	}
	if !backend.CachedReuseCurrent(warm.Proof) {
		t.Fatal("case=proof-warm-not-current")
	}
	afterFirst := fixture.batchCount(t)
	fixture.close(t)

	// A restart rebuilds the installer over the same private state: its
	// Installed flag must still be false until this process verifies bytes, yet
	// the persisted cache hit and on-disk artifacts are a valid reuse source.
	fixture.reinstall(t)
	fixture.recorder = newStartRecorder()
	fixture.factory = &factoryRecorder{inner: StartHelper}
	backend = fixture.open(t, true)
	defer fixture.close(t)
	if backend.Status().Installed {
		t.Fatal("case=proof-cold-status-installed")
	}
	cold, err := backend.FindCached(context.Background(), []string{text}, identity)
	if err != nil || len(cold.Hits) != 1 || !cold.Hits[0] {
		t.Fatalf("case=proof-cold-miss")
	}
	if !backend.CachedReuseCurrent(cold.Proof) {
		t.Fatal("case=proof-cold-not-current")
	}
	if got := fixture.batchCount(t); got != afterFirst {
		t.Fatalf("case=proof-cold-inferred count=%d want=%d", got, afterFirst)
	}
	if got := int(fixture.recorder.starts.Load()); got != 0 {
		t.Fatalf("case=proof-cold-started-helper count=%d", got)
	}

	// The same proof is rejected once an artifact file is gone even though the
	// in-memory cache and install epoch have not changed: presence is a real disk
	// fact, not the cached Installed status.
	if err := os.Remove(filepath.Join(cacheDirectory(fixture.state), modelFilename())); err != nil {
		t.Fatalf("case=proof-remove-artifact-failed")
	}
	if backend.CachedReuseCurrent(cold.Proof) {
		t.Fatal("case=proof-missing-artifact-still-current")
	}

	// A reset fences the proof independently of artifact presence.
	if err := backend.ResetCache(context.Background()); err != nil {
		t.Fatalf("case=proof-reset-failed")
	}
	if backend.CachedReuseCurrent(cold.Proof) {
		t.Fatal("case=proof-reset-still-current")
	}
	afterReset, err := backend.FindCached(context.Background(), []string{text}, identity)
	if err != nil || afterReset.Hits[0] || countTrue(afterReset.Malformed) != 0 {
		t.Fatalf("case=proof-reset-did-not-miss hits=%d malformed=%d", countTrue(afterReset.Hits), countTrue(afterReset.Malformed))
	}
}

// TestFindCachedDistinguishesCorruptFromStaleForeignAndAbsent uses real cache
// files. A record under this detector's own authenticated key scope that fails
// span/label or file validation is marked Malformed so reuse can fail closed; a
// foreign tag, a missing file and a fenced entry stay ordinary misses.
func TestFindCachedDistinguishesCorruptFromStaleForeignAndAbsent(t *testing.T) {
	fixture := newBackendFixture(t, "ok")
	key := []byte(strings.Repeat("d", 32))
	fixture.keys.set(key)
	// Open and close once so the private detection directory exists before a
	// fixture writes the file directly.
	fixture.open(t, true)
	fixture.close(t)
	identity := fixture.installer.manifest.Identity()
	derived, err := deriveCacheKey(key, identity)
	if err != nil {
		t.Fatalf("case=corrupt-key-failed")
	}
	foreignIdentity := identity
	foreignIdentity.DetectorVersion = identity.DetectorVersion + "-foreign"
	foreignKey, err := deriveCacheKey(key, foreignIdentity)
	if err != nil {
		t.Fatalf("case=corrupt-foreign-key-failed")
	}
	path := filepath.Join(detectionDirectory(fixture.state), cacheFileName)
	text := "employee Alice Example"

	read := func(t *testing.T, raw []byte) privacy.CachedFindResult {
		t.Helper()
		if raw == nil {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				t.Fatalf("case=corrupt-remove-failed")
			}
		} else {
			writePrivateFixture(t, path, raw)
		}
		fixture.reinstall(t)
		fixture.recorder = newStartRecorder()
		fixture.factory = &factoryRecorder{inner: StartHelper}
		backend := fixture.open(t, true)
		t.Cleanup(func() { fixture.close(t) })
		result, findErr := backend.FindCached(context.Background(), []string{text}, identity)
		if findErr != nil {
			t.Fatalf("case=corrupt-find-failed")
		}
		return result
	}

	t.Run("same-scope invalid label is malformed", func(t *testing.T) {
		result := read(t, rawCacheFile(derived, text, 9, 22, "not_a_label"))
		if len(result.Malformed) != 1 || !result.Malformed[0] || result.Hits[0] {
			t.Fatalf("case=corrupt-label malformed=%d hits=%d", countTrue(result.Malformed), countTrue(result.Hits))
		}
	})
	t.Run("same-scope span past the text is malformed", func(t *testing.T) {
		result := read(t, rawCacheFile(derived, text, 9, uint32(len(text)+1), "private_person"))
		if len(result.Malformed) != 1 || !result.Malformed[0] || result.Hits[0] {
			t.Fatalf("case=corrupt-range malformed=%d hits=%d", countTrue(result.Malformed), countTrue(result.Hits))
		}
	})
	t.Run("same-scope truncated file is malformed", func(t *testing.T) {
		raw := rawCacheFile(derived, text, 9, 22, "private_person")
		result := read(t, raw[:len(raw)-3])
		if len(result.Malformed) != 1 || !result.Malformed[0] || result.Hits[0] {
			t.Fatalf("case=corrupt-truncated malformed=%d hits=%d", countTrue(result.Malformed), countTrue(result.Hits))
		}
		if !fixture.backend.CachedReuseCurrent(result.Proof) {
			t.Fatal("same-scope damage must reach the engine as eligible corruption")
		}
	})
	t.Run("foreign key identity is a miss", func(t *testing.T) {
		result := read(t, rawCacheFile(foreignKey, text, 9, 22, "private_person"))
		if countTrue(result.Malformed) != 0 || result.Hits[0] {
			t.Fatalf("case=corrupt-foreign malformed=%d hits=%d", countTrue(result.Malformed), countTrue(result.Hits))
		}
	})
	t.Run("absent file is a miss", func(t *testing.T) {
		result := read(t, nil)
		if countTrue(result.Malformed) != 0 || result.Hits[0] {
			t.Fatalf("case=corrupt-absent malformed=%d hits=%d", countTrue(result.Malformed), countTrue(result.Hits))
		}
	})
	t.Run("fenced generation is a miss", func(t *testing.T) {
		result := read(t, rawCacheFile(derived, text, 9, 22, "private_person"))
		if !result.Hits[0] {
			t.Fatal("case=corrupt-fence-fixture-miss")
		}
		backend := fixture.backend
		backend.cache.fence()
		fenced, findErr := backend.FindCached(context.Background(), []string{text}, identity)
		if findErr != nil || fenced.Hits[0] || countTrue(fenced.Malformed) != 0 {
			t.Fatalf("case=corrupt-fenced hits=%d malformed=%d", countTrue(fenced.Hits), countTrue(fenced.Malformed))
		}
	})
}

func TestFindCachedConcurrentColdLookup(t *testing.T) {
	const text = "employee Alice Example"
	for _, kind := range []string{"valid", "damaged", "fenced"} {
		t.Run(kind, func(t *testing.T) {
			q8, guard, _, key, _ := cacheLookupBackend(t, cacheLookupIdentity("cold"))
			cache := newDetectionCache(newStateDir(t), nil)
			raw := rawCacheFile(key, text, 9, 22, "private_person")
			if kind == "damaged" {
				raw = raw[:len(raw)-1]
			}
			writePrivateFixture(t, cache.path, raw)
			q8.cache, guard.cache = cache, cache
			synctest.Test(t, func(t *testing.T) {
				reading, release := make(chan struct{}), make(chan struct{})
				cache.read = func(path string, limit int64) ([]byte, error) {
					raw, err := platform.ReadPrivateFile(path, limit)
					close(reading)
					<-release
					return raw, err
				}
				type answer struct {
					result privacy.CachedFindResult
					err    error
				}
				launch := func(finder privacy.CachedFinder) <-chan answer {
					done := make(chan answer, 1)
					go func() {
						result, err := finder.FindCached(context.Background(), []string{text}, q8.identity)
						done <- answer{result, err}
					}()
					return done
				}
				first := launch(q8)
				<-reading
				second := launch(guard)
				synctest.Wait()
				if len(second) != 0 {
					t.Error("concurrent reader reported a miss before cold publication")
				}
				if kind == "fenced" {
					cache.fence()
				}
				close(release)
				for _, done := range []<-chan answer{first, second} {
					got := <-done
					if got.err != nil || (countTrue(got.result.Hits) == 1) != (kind == "valid") || (countTrue(got.result.Malformed) == 1) != (kind == "damaged") {
						t.Errorf("case=cold-lookup hits=%d malformed=%d failed=%t", countTrue(got.result.Hits), countTrue(got.result.Malformed), got.err != nil)
					}
				}
			})
		})
	}
}

func TestCacheReuseHandoffRechecksScopeAfterPresence(t *testing.T) {
	_, _, cache, key, _ := cacheLookupBackend(t, cacheLookupIdentity("handoff"))
	proof := privacy.CachedProof{KeyTag: key.tag, Generation: cache.generationNow()}
	if cacheReuseHandoff(proof, func(uint64) bool {
		cache.fence()
		return true
	}, func() bool { return cache.proofCurrent(proof) }) {
		t.Fatal("accepted an old proof after a reset during artifact presence checking")
	}
}

func TestFindCachedMissDoesNotWaitForInstaller(t *testing.T) {
	identity := cacheLookupIdentity("installer-busy")
	q8, guard, _, _, _ := cacheLookupBackend(t, identity)
	q8.installer, guard.installer = &Installer{}, &guardInstaller{}
	for _, tc := range []struct {
		finder privacy.CachedFinder
		lock   interface {
			Lock()
			Unlock()
		}
	}{{q8, &q8.installer.mu}, {guard, &guard.installer.mu}} {
		func() {
			tc.lock.Lock() // Verify/consume hold this lock while hashing.
			defer tc.lock.Unlock()
			done := make(chan error, 1)
			go func() {
				got, err := tc.finder.FindCached(context.Background(), []string{"not cached"}, identity)
				if countTrue(got.Hits)+countTrue(got.Malformed) != 0 {
					err = codeError(CodeInvalid)
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("case=cache-miss-failed code=%s", errorCode(err))
				}
			case <-time.After(2 * time.Second):
				t.Error("case=cache-miss-waited-for-installer")
			}
		}()
	}
}
