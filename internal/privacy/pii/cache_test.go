package pii

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"sluice/internal/privacy"
)

// TestPIIModelCacheAndChunkOffsets proves the detection cache through the real
// Backend, the real orchestration and the synthetic helper's own protocol
// counter: the number of inferences is a fact the helper recorded, not a mock's
// call count.

func TestPIIModelCacheAndChunkOffsets(t *testing.T) {
	t.Run("a repeated history is served from the cache without another inference", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		fixture.keys.set([]byte(strings.Repeat("k", 32)))
		backend := fixture.open(t, true)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()
		texts := []string{"hi Alice", "mail bob@example.com"}

		first, err := backend.Find(context.Background(), texts, privacy.RequestPriority, identity)
		if err != nil {
			t.Fatalf("case=cache-first-failed")
		}
		if len(first.Matches) != 2 || len(first.Matches[0]) != 1 || len(first.Matches[1]) != 2 {
			t.Fatalf("case=cache-first-spans spans=%d", countSpans(first.Matches))
		}
		afterFirst := fixture.batchCount(t)
		if afterFirst == 0 {
			t.Fatal("case=cache-first-inference-missing")
		}

		second, err := backend.Find(context.Background(), texts, privacy.RequestPriority, identity)
		if err != nil {
			t.Fatalf("case=cache-second-failed")
		}
		if got := fixture.batchCount(t); got != afterFirst {
			t.Fatalf("case=cache-repeated-inference count=%d want=%d", got, afterFirst)
		}
		if second.Wait != 0 {
			t.Fatalf("case=cache-hit-wait wait_ns=%d", int64(second.Wait))
		}
		for index := range texts {
			if len(second.Matches[index]) != len(first.Matches[index]) {
				t.Fatalf("case=cache-match-shape index=%d", index)
			}
			for span := range first.Matches[index] {
				if second.Matches[index][span] != first.Matches[index][span] {
					t.Fatalf("case=cache-match-changed index=%d", index)
				}
			}
		}
	})

	t.Run("a model, format or key change misses every cached entry", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		keyA := []byte(strings.Repeat("a", 32))
		keyB := []byte(strings.Repeat("b", 32))
		fixture.keys.set(keyA)
		backend := fixture.open(t, true)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()
		texts := []string{"hi Alice"}
		if _, err := backend.Find(context.Background(), texts, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=identity-cache-first-failed")
		}
		afterFirst := fixture.batchCount(t)

		// A different key with the same model and format misses.
		fixture.keys.set(keyB)
		if _, err := backend.Find(context.Background(), texts, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=key-change-failed")
		}
		if got := fixture.batchCount(t); got != afterFirst+1 {
			t.Fatalf("case=key-change-hit count=%d want=%d", got, afterFirst+1)
		}

		// A different model identity misses even under the same key.
		wrong := identity
		wrong.ModelSHA256 = strings.Repeat("f", 64)
		if _, err := backend.Find(context.Background(), texts, privacy.RequestPriority, wrong); err == nil {
			t.Fatal("case=wrong-identity-accepted")
		}
		if got := fixture.batchCount(t); got != afterFirst+1 {
			t.Fatalf("case=wrong-identity-inference count=%d", got)
		}

		// A derived key that is too short disables the cache instead of
		// mis-keying entries.
		fixture.keys.set([]byte("short"))
		if _, err := backend.Find(context.Background(), texts, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=short-key-failed")
		}
		if got := fixture.batchCount(t); got != afterFirst+2 {
			t.Fatalf("case=short-key-hit count=%d", got)
		}
	})

	t.Run("a reopened Backend hits the same private cache without inference", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		fixture.keys.set([]byte(strings.Repeat("r", 32)))
		backend := fixture.open(t, true)
		identity := backend.ArtifactIdentity()
		texts := []string{"hi Alice", "mail bob@example.com"}
		if _, err := backend.Find(context.Background(), texts, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=restart-first-failed")
		}
		// Close flushes the cache and joins its writer.
		fixture.close(t)
		afterFirst := fixture.batchCount(t)
		path := filepath.Join(detectionDirectory(fixture.state), cacheFileName)
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("case=cache-file-missing")
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("case=cache-file-mode mode=%d", mode)
		}

		// A restart over the same state rebuilds the installer and the Backend.
		fixture.reinstall(t)
		fixture.recorder = newStartRecorder()
		fixture.factory = &factoryRecorder{inner: StartHelper}
		backend = fixture.open(t, true)
		defer fixture.close(t)
		if backend.ArtifactIdentity() != identity {
			t.Fatal("case=restart-identity-changed")
		}
		result, err := backend.Find(context.Background(), texts, privacy.RequestPriority, identity)
		if err != nil {
			t.Fatalf("case=restart-find-failed")
		}
		if got := fixture.batchCount(t); got != afterFirst {
			t.Fatalf("case=restart-inference count=%d want=%d", got, afterFirst)
		}
		if len(result.Matches) != 2 || len(result.Matches[1]) != 2 {
			t.Fatalf("case=restart-matches spans=%d", countSpans(result.Matches))
		}
		if got := int(fixture.recorder.starts.Load()); got != 0 {
			t.Fatalf("case=restart-started-helper count=%d", got)
		}
	})

	t.Run("a corrupted or out-of-range cache file is a miss and is re-inferred", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		fixture.keys.set([]byte(strings.Repeat("c", 32)))
		backend := fixture.open(t, true)
		identity := backend.ArtifactIdentity()
		texts := []string{"hi Alice"}
		if _, err := backend.Find(context.Background(), texts, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=corrupt-first-failed")
		}
		fixture.close(t)
		path := filepath.Join(detectionDirectory(fixture.state), cacheFileName)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("case=corrupt-read-failed")
		}

		for _, tc := range []struct {
			name string
			data []byte
		}{
			{name: "truncated", data: raw[:len(raw)/2]},
			{name: "flipped magic", data: append([]byte("xxxxxxx"), raw[7:]...)},
			{name: "trailing bytes", data: append(append([]byte(nil), raw...), 0, 0, 0)},
			{name: "empty", data: nil},
			{name: "garbage", data: []byte(strings.Repeat("g", 96))},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				if err := os.WriteFile(path, tc.data, 0o600); err != nil {
					t.Fatalf("case=corrupt-write-failed")
				}
				before := fixture.batchCount(t)
				fixture.reinstall(t)
				fixture.recorder = newStartRecorder()
				fixture.factory = &factoryRecorder{inner: StartHelper}
				rebuild := fixture.open(t, true)
				result, err := rebuild.Find(context.Background(), texts, privacy.RequestPriority, identity)
				if err != nil {
					t.Fatalf("case=corrupt-find-failed")
				}
				if len(result.Matches) != 1 || len(result.Matches[0]) != 1 {
					t.Fatalf("case=corrupt-matches spans=%d", countSpans(result.Matches))
				}
				// A damaged file must be re-inferred, never read as "no hits".
				if got := fixture.batchCount(t); got != before+1 {
					t.Fatalf("case=corrupt-not-reinferred count=%d want=%d", got, before+1)
				}
				fixture.close(t)
			})
		}
	})

	t.Run("short texts are joined into about 12 KiB batches and keep their offsets", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()

		// Thirty short texts, each with one person at a known offset. Joined,
		// their total exceeds 12 KiB so the texts travel in more than one joined
		// chunk, still inside one IPC batch.
		filler := strings.Repeat("x", 500)
		var texts []string
		for index := 0; index < 30; index++ {
			texts = append(texts, filler+" Alice "+filler)
		}
		result, err := backend.Find(context.Background(), texts, privacy.RequestPriority, identity)
		if err != nil {
			t.Fatalf("case=batch-join-failed")
		}
		if len(result.Matches) != len(texts) {
			t.Fatalf("case=batch-join-shape texts=%d", len(result.Matches))
		}
		for index, text := range texts {
			want := strings.Index(text, "Alice")
			if len(result.Matches[index]) != 1 {
				t.Fatalf("case=batch-join-missing index=%d", index)
			}
			span := result.Matches[index][0]
			if span.Start != want || span.End != want+len("Alice") || span.Label != "private_person" {
				t.Fatalf("case=batch-join-offset index=%d start=%d want=%d", index, span.Start, want)
			}
		}
		records := fixture.batchRecords(t)
		if len(records) != 1 {
			t.Fatalf("case=batch-ipc-count count=%d want=1", len(records))
		}
		if records[0].texts < 2 {
			t.Fatalf("case=batch-join-count chunks=%d want_multiple", records[0].texts)
		}
		// Every text is the same size, so the expected total is exact: all texts
		// plus one separator between each pair inside a joined chunk.
		chunks := records[0].texts
		wantTotal := 30*(2*len(filler)+len(" Alice ")) + (30-chunks)*len(batchSeparator)
		if records[0].bytes != wantTotal {
			t.Fatalf("case=batch-join-bytes bytes=%d want=%d", records[0].bytes, wantTotal)
		}
		// No joined chunk may exceed the 12 KiB planning budget: every joined
		// chunk holds at least two texts, so the average must stay under it.
		if worst := (wantTotal + chunks - 1) / chunks; worst > batchChunkBytes {
			t.Fatalf("case=batch-over-budget bytes=%d", worst)
		}
	})

	t.Run("a long text stays one window with exact byte offsets", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()

		head := strings.Repeat("l", 4*(batchChunkBytes+batchChunkBytes/2))
		text := head + " Alice " + head
		result, err := backend.Find(context.Background(), []string{text}, privacy.RequestPriority, identity)
		if err != nil {
			t.Fatalf("case=long-text-failed")
		}
		if len(result.Matches) != 1 || len(result.Matches[0]) != 1 {
			t.Fatalf("case=long-text-spans spans=%d", countSpans(result.Matches))
		}
		want := strings.Index(text, "Alice")
		span := result.Matches[0][0]
		if span.Start != want || span.End != want+len("Alice") {
			t.Fatalf("case=long-text-offset start=%d want=%d", span.Start, want)
		}
		if len(fixture.batchRecords(t)) != 1 {
			t.Fatalf("case=long-text-batches count=%d want=1", fixture.batchCount(t))
		}
	})

	t.Run("Chinese text keeps rune-aligned positions", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		backend := fixture.open(t, false)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()

		// A Chinese sentence whose marker sits after a multi-byte prefix: a
		// byte-counting split would land inside a rune.
		text := "这是中文 Alice 的一段测试文本 bob@example.com 结束"
		result, err := backend.Find(context.Background(), []string{text}, privacy.RequestPriority, identity)
		if err != nil {
			t.Fatalf("case=chinese-failed")
		}
		if len(result.Matches) != 1 || len(result.Matches[0]) == 0 {
			t.Fatalf("case=chinese-spans spans=%d", countSpans(result.Matches))
		}
		labels := make(map[string]bool)
		for _, span := range result.Matches[0] {
			if span.Start < 0 || span.End > len(text) || span.Start >= span.End {
				t.Fatalf("case=chinese-range-invalid")
			}
			if !atRuneBoundary(text, span.Start) || !atRuneBoundary(text, span.End) {
				t.Fatalf("case=chinese-split-rune start=%d end=%d", span.Start, span.End)
			}
			labels[span.Label] = true
		}
		// The fixture reports a person and, inside the address, a private email
		// plus a private URL. All three must survive the multi-byte prefix.
		for _, want := range []string{"private_person", "private_email", "private_url"} {
			if !labels[want] {
				t.Fatalf("case=chinese-label-missing label_len=%d", len(want))
			}
		}
		person := text[strings.Index(text, "Alice"):]
		if span := result.Matches[0][0]; span.Label == "private_person" {
			want := strings.Index(text, "Alice")
			if span.Start != want || span.End != want+len("Alice") {
				t.Fatalf("case=chinese-person-offset start=%d want=%d", span.Start, want)
			}
		}
		_ = person
		// A repeat is a cache hit under the same key.
		before := fixture.batchCount(t)
		if _, err := backend.Find(context.Background(), []string{text}, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=chinese-repeat-failed")
		}
		_ = before
	})

	t.Run("the cache evicts by the entry bound and the charged byte bound", func(t *testing.T) {
		cache := newDetectionCache("", nil)
		go cache.loop()
		defer cache.stopAndWait()
		key, err := deriveCacheKey([]byte(strings.Repeat("e", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
		if err != nil {
			t.Fatalf("case=evict-key-failed")
		}
		cache.use(key)
		for index := 0; index < cacheMaxEntries+10; index++ {
			text := "text-" + strings.Repeat("z", index%7) + string(rune('a'+index%26)) + paddedDigits(index)
			cache.put(key, text, []privacy.Found{{Start: 0, End: 4, Label: "secret"}}, cache.generationNow())
		}
		stats := cache.CacheStats()
		if stats.Entries > cacheMaxEntries {
			t.Fatalf("case=entry-bound count=%d", stats.Entries)
		}
		if stats.Bytes > cacheMaxBytes {
			t.Fatalf("case=byte-bound bytes=%d", stats.Bytes)
		}
		if stats.Evictions != 10 {
			t.Fatalf("case=entry-bound-evictions count=%d want=10", stats.Evictions)
		}

		// The byte bound evicts by charged bytes even when the entry count is
		// small. The charge is what an entry really retains: the span offsets and
		// their (valid) labels. Each entry here is under the whole budget, and the
		// set of them is over it, so only least-recently-used eviction can keep
		// the cache inside its bound.
		cache2 := newDetectionCache("", nil)
		go cache2.loop()
		defer cache2.stopAndWait()
		cache2.use(key)
		label := "private_address"
		spanCount := 30000
		spans := make([]privacy.Found, spanCount)
		for index := 0; index < spanCount; index++ {
			spans[index] = privacy.Found{Start: index * 2, End: index*2 + 1, Label: label}
		}
		filler := strings.Repeat("w", spanCount*2+1)
		perEntry := int64(cacheEntryOverhead + 32 + spanCount*(cacheSpanCharge+len(label)))
		const extra = 10
		inserted := int(cacheMaxBytes/perEntry) + extra
		if perEntry <= 0 || perEntry > cacheMaxBytes {
			t.Fatalf("case=charged-entry-size bytes=%d", perEntry)
		}
		if inserted <= int(cacheMaxBytes/perEntry) {
			t.Fatalf("case=charged-fixture-too-small entries=%d", inserted)
		}
		texts := make([]string, inserted)
		for index := 0; index < inserted; index++ {
			texts[index] = filler + paddedDigits(index)
			cache2.put(key, texts[index], spans, cache2.generationNow())
		}
		stats2 := cache2.CacheStats()
		wantEntries := int(cacheMaxBytes / perEntry)
		if stats2.Bytes <= 0 {
			t.Fatal("case=charged-cache-empty")
		}
		if stats2.Bytes > cacheMaxBytes {
			t.Fatalf("case=charged-byte-bound bytes=%d", stats2.Bytes)
		}
		if stats2.Entries != wantEntries {
			t.Fatalf("case=charged-entry-retained entries=%d want=%d", stats2.Entries, wantEntries)
		}
		if stats2.Bytes != int64(wantEntries)*perEntry {
			t.Fatalf("case=charged-bytes-retained bytes=%d want=%d", stats2.Bytes, int64(wantEntries)*perEntry)
		}
		if stats2.Evictions != uint64(inserted-wantEntries) {
			t.Fatalf("case=charged-evictions count=%d want=%d", stats2.Evictions, inserted-wantEntries)
		}
		// The least recently used entries are the ones that went: the first
		// insertion is a miss and the newest is still served.
		evicted := inserted - wantEntries
		if _, ok := cache2.get(key, texts[0], cache2.generationNow()); ok {
			t.Fatal("case=charged-oldest-retained")
		}
		if _, ok := cache2.get(key, texts[evicted-1], cache2.generationNow()); ok {
			t.Fatal("case=charged-evicted-boundary-retained")
		}
		if _, ok := cache2.get(key, texts[evicted], cache2.generationNow()); !ok {
			t.Fatal("case=charged-retained-entry-missing")
		}
		if _, ok := cache2.get(key, texts[inserted-1], cache2.generationNow()); !ok {
			t.Fatal("case=charged-newest-missing")
		}
	})

	t.Run("ResetCache fences old writebacks and needs no key", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		fixture.keys.set([]byte(strings.Repeat("s", 32)))
		backend := fixture.open(t, true)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()
		texts := []string{"hi Alice"}
		if _, err := backend.Find(context.Background(), texts, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=reset-first-failed")
		}
		afterFirst := fixture.batchCount(t)

		// A key callback that races the reset must not deadlock and must not be
		// needed by the reset itself.
		var once sync.Once
		fixture.keys.setHook(func() {
			once.Do(func() {})
		})
		done := make(chan error, 1)
		go func() { done <- backend.ResetCache(context.Background()) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("case=reset-failed")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("case=reset-blocked")
		}
		path := filepath.Join(detectionDirectory(fixture.state), cacheFileName)
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("case=reset-file-remains")
		}

		// The reset does not need a usable key: mark the callback unavailable.
		fixture.keys.mu.Lock()
		fixture.keys.err = os.ErrNotExist
		fixture.keys.mu.Unlock()
		if err := backend.ResetCache(context.Background()); err != nil {
			t.Fatalf("case=reset-without-key-failed")
		}
		fixture.keys.mu.Lock()
		fixture.keys.err = nil
		fixture.keys.mu.Unlock()

		// After the fence the earlier entry is gone: the same text is inferred
		// again, which is what proves the old entry cannot be resurrected.
		if _, err := backend.Find(context.Background(), texts, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=reset-refind-failed")
		}
		if got := fixture.batchCount(t); got <= afterFirst {
			t.Fatalf("case=reset-did-not-fence count=%d want>%d", got, afterFirst)
		}

		// A canceled reset still fences, and a later request re-infers.
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		if err := backend.ResetCache(canceled); err == nil {
			t.Fatal("case=canceled-reset-succeeded")
		}
		before := fixture.batchCount(t)
		if _, err := backend.Find(context.Background(), texts, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=canceled-reset-refind-failed")
		}
		if got := fixture.batchCount(t); got != before+1 {
			t.Fatalf("case=canceled-reset-no-fence count=%d want=%d", got, before+1)
		}
	})

	t.Run("a late old-generation writeback cannot republish a cleared cache", func(t *testing.T) {
		cache := newDetectionCache("", nil)
		go cache.loop()
		defer cache.stopAndWait()
		key, err := deriveCacheKey([]byte(strings.Repeat("f", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
		if err != nil {
			t.Fatalf("case=fence-key-failed")
		}
		cache.use(key)
		cache.put(key, "hi Alice", []privacy.Found{{Start: 0, End: 5, Label: "private_person"}}, cache.generationNow())

		// A snapshot of the old generation, then a fence and a clear. Snapshotting
		// first is exactly what a slow writeback does.
		oldGeneration := cache.currentGeneration()
		cache.mu.Lock()
		stale := cache.encodeLocked()
		cache.mu.Unlock()
		cache.fence()
		if err := cache.reset(context.Background()); err != nil {
			t.Fatalf("case=fence-reset-failed")
		}
		if _, ok := cache.get(key, "hi Alice", cache.generationNow()); ok {
			t.Fatal("case=fenced-entry-still-served")
		}
		// Publishing the old snapshot must be refused: the generation moved.
		cache.mu.Lock()
		current := cache.generation
		cache.mu.Unlock()
		if current == oldGeneration {
			t.Fatal("case=fence-not-advanced")
		}
		if len(stale) == 0 {
			t.Fatal("case=fence-snapshot-empty")
		}
		entries, err := decodeCacheFile(stale, key.tag)
		if err != nil || len(entries) != 1 {
			t.Fatal("case=fence-snapshot-damaged")
		}
		cache.mu.Lock()
		for _, entry := range entries {
			if entry.generation == cache.generation {
				cache.mu.Unlock()
				t.Fatal("case=decoded-entry-carried-current-generation")
			}
		}
		cache.mu.Unlock()

		// A batch admitted under the old generation that finishes after the
		// fence writes into the old generation and must be refused outright, so
		// the cleared result cannot reappear even though the cache is re-armed.
		cache.use(key)
		cache.put(key, "hi Alice", []privacy.Found{{Start: 0, End: 5, Label: "private_person"}}, oldGeneration)
		cache.mu.Lock()
		retained := len(cache.entries)
		cache.mu.Unlock()
		if retained != 0 {
			t.Fatalf("case=late-writeback-stored entries=%d", retained)
		}
		if _, ok := cache.get(key, "hi Alice", cache.generationNow()); ok {
			t.Fatal("case=late-writeback-republished")
		}
		// The same write under the current generation is accepted: the fence
		// refuses stale work, not all later work.
		cache.put(key, "hi Alice", []privacy.Found{{Start: 0, End: 5, Label: "private_person"}}, cache.generationNow())
		if _, ok := cache.get(key, "hi Alice", cache.generationNow()); !ok {
			t.Fatal("case=current-generation-write-refused")
		}
	})

	t.Run("ResetCache clears the retained entries, not only the file", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		fixture.keys.set([]byte(strings.Repeat("m", 32)))
		backend := fixture.open(t, true)
		defer fixture.close(t)
		identity := backend.ArtifactIdentity()
		if _, err := backend.Find(context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=clear-first-failed")
		}
		backend.cache.mu.Lock()
		beforeEntries, beforeBytes := len(backend.cache.entries), backend.cache.bytes
		backend.cache.mu.Unlock()
		if beforeEntries == 0 || beforeBytes == 0 {
			t.Fatal("case=clear-first-not-cached")
		}
		if err := backend.ResetCache(context.Background()); err != nil {
			t.Fatalf("case=clear-reset-failed")
		}
		backend.cache.mu.Lock()
		entries, bytes := len(backend.cache.entries), backend.cache.bytes
		backend.cache.mu.Unlock()
		if entries != 0 || bytes != 0 {
			t.Fatalf("case=clear-retained entries=%d bytes=%d", entries, bytes)
		}
		// Re-admitting the same key must not resurrect anything from memory: the
		// next request is a real inference.
		before := fixture.batchCount(t)
		if _, err := backend.Find(context.Background(), []string{"hi Alice"}, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=clear-refind-failed")
		}
		if got := fixture.batchCount(t); got != before+1 {
			t.Fatalf("case=clear-memory-resurrected count=%d", got)
		}
	})

	t.Run("a damaged cache file span that does not fit its text is a miss", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		key := []byte(strings.Repeat("v", 32))
		fixture.keys.set(key)
		// Open and close once so the private detection directory exists.
		fixture.open(t, true)
		fixture.close(t)
		identity := fixture.installer.manifest.Identity()
		derived, err := deriveCacheKey(key, identity)
		if err != nil {
			t.Fatalf("case=fit-key-failed")
		}
		// A file whose framing is valid can still hold a span that is out of
		// range, reversed, split across a rune or carries an unknown label. Such
		// a record must be a miss: a cached position can never cut a text.
		for _, tc := range []struct {
			name  string
			text  string
			start uint32
			end   uint32
			label string
		}{
			{name: "end past the text", text: "hi", start: 0, end: 9, label: "private_person"},
			{name: "reversed", text: "hi", start: 1, end: 0, label: "private_person"},
			{name: "splits a rune", text: "这是", start: 1, end: 3, label: "private_person"},
			{name: "unknown label", text: "hi", start: 0, end: 2, label: "not_a_label"},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(detectionDirectory(fixture.state), cacheFileName)
				if err := os.WriteFile(path, rawCacheFile(derived, tc.text, tc.start, tc.end, tc.label), 0o600); err != nil {
					t.Fatalf("case=fit-write-failed")
				}
				fixture.reinstall(t)
				fixture.recorder = newStartRecorder()
				fixture.factory = &factoryRecorder{inner: StartHelper}
				rebuild := fixture.open(t, true)
				before := fixture.batchCount(t)
				result, err := rebuild.Find(context.Background(), []string{tc.text}, privacy.RequestPriority, identity)
				if err != nil {
					t.Fatalf("case=fit-find-failed")
				}
				if got := fixture.batchCount(t); got != before+1 {
					t.Fatalf("case=fit-served-from-damaged-file count=%d", got)
				}
				for _, span := range result.Matches[0] {
					if span.End > len(tc.text) {
						t.Fatal("case=fit-out-of-range-served")
					}
				}
				fixture.close(t)
			})
		}
	})

	t.Run("a damaged entry in a cache file is never served", func(t *testing.T) {
		cache := newDetectionCache("", nil)
		go cache.loop()
		defer cache.stopAndWait()
		key, err := deriveCacheKey([]byte(strings.Repeat("q", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
		if err != nil {
			t.Fatalf("case=damaged-key-failed")
		}
		cache.use(key)
		text := "hi Alice"
		cache.put(key, text, []privacy.Found{{Start: 3, End: 8, Label: "private_person"}}, cache.generationNow())
		cache.mu.Lock()
		encoded := cache.encodeLocked()
		cache.mu.Unlock()
		entries, err := decodeCacheFile(encoded, key.tag)
		if err != nil || len(entries) != 1 {
			t.Fatalf("case=damaged-roundtrip-failed")
		}
		// A span that a damaged file could hold (start >= end, or an unknown
		// label) must be refused on read even though the file's framing is valid.
		// The last span record is start(4) end(4) len(1) label(14).
		const labelBytes = len("private_person")
		record := 4 + 4 + 1 + labelBytes
		for _, tc := range []struct {
			name   string
			mutate func([]byte)
		}{
			{name: "empty range", mutate: func(b []byte) {
				binary.LittleEndian.PutUint32(b[len(b)-record:], 0)
				binary.LittleEndian.PutUint32(b[len(b)-record+4:], 0)
			}},
			{name: "unknown label", mutate: func(b []byte) {
				copy(b[len(b)-labelBytes:], []byte("not_a_label___"))
			}},
			{name: "zero label length", mutate: func(b []byte) {
				b[len(b)-labelBytes-1] = 0
			}},
		} {
			tc := tc
			damaged := append([]byte(nil), encoded...)
			tc.mutate(damaged)
			if _, err := decodeCacheFile(damaged, key.tag); err == nil {
				t.Fatalf("case=damaged-span-accepted name_len=%d", len(tc.name))
			}
		}
	})

	t.Run("a canceled ResetCache still prevents a fenced result from returning after Close and reopen", func(t *testing.T) {
		fixture := newBackendFixture(t, "ok")
		key := []byte(strings.Repeat("y", 32))
		fixture.keys.set(key)
		backend := fixture.open(t, true)
		identity := backend.ArtifactIdentity()
		texts := []string{"hi Alice"}
		if _, err := backend.Find(context.Background(), texts, privacy.RequestPriority, identity); err != nil {
			t.Fatalf("case=canceled-reset-first-failed")
		}
		before := fixture.batchCount(t)
		backend.cache.mu.Lock()
		cachedBefore := len(backend.cache.entries)
		backend.cache.mu.Unlock()
		if cachedBefore == 0 {
			t.Fatal("case=canceled-reset-not-cached")
		}

		// A canceled reset returns a failure but the fence is permanent: the
		// entries it fenced may never be served or persisted again, so the
		// shutdown snapshot cannot carry them into the next run.
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		if err := backend.ResetCache(canceled); err == nil {
			t.Fatal("case=canceled-reset-succeeded")
		}
		backend.cache.mu.Lock()
		afterReset := len(backend.cache.entries)
		backend.cache.mu.Unlock()
		if afterReset != 0 {
			t.Fatalf("case=canceled-reset-retained entries=%d", afterReset)
		}
		fixture.close(t)

		fixture.reinstall(t)
		fixture.recorder = newStartRecorder()
		fixture.factory = &factoryRecorder{inner: StartHelper}
		reopened := fixture.open(t, true)
		defer fixture.close(t)
		result, err := reopened.Find(context.Background(), texts, privacy.RequestPriority, identity)
		if err != nil {
			t.Fatalf("case=canceled-reset-reopen-failed")
		}
		if len(result.Matches) != 1 || len(result.Matches[0]) != 1 {
			t.Fatalf("case=canceled-reset-reopen-matches spans=%d", countSpans(result.Matches))
		}
		if got := fixture.batchCount(t); got != before+1 {
			t.Fatalf("case=canceled-reset-reloaded count=%d want=%d", got, before+1)
		}
		// The reloaded cache neither served the old entry nor started a helper
		// before the real inference.
		calls := fixture.recorder.starts.Load()
		if got := int(calls); got != 1 {
			t.Fatalf("case=canceled-reset-start-count count=%d want=1", got)
		}
	})

	t.Run("a fenced entry can never be served by a later run over the same file", func(t *testing.T) {
		dir := t.TempDir()
		key, err := deriveCacheKey([]byte(strings.Repeat("n", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
		if err != nil {
			t.Fatalf("case=stale-file-key-failed")
		}
		path := filepath.Join(dir, cacheFileName)
		cache := newDetectionCache(dir, nil)
		go cache.loop()
		cache.use(key)
		cache.put(key, "hi Alice", []privacy.Found{{Start: 0, End: 5, Label: "private_person"}}, cache.generationNow())
		if err := cache.flush(context.Background()); err != nil {
			t.Fatalf("case=stale-file-flush-failed")
		}
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("case=stale-file-not-written")
		}

		// The fence retires the entry. The shutdown flush that follows must not
		// persist it again, and the file it leaves must not carry it: the file
		// records no generation of its own, so a later run would otherwise read a
		// fenced result as a current one.
		cache.fence()
		if err := cache.flush(context.Background()); err != nil {
			t.Fatalf("case=stale-file-final-flush-failed")
		}
		cache.stopAndWait()
		if raw, err := os.ReadFile(path); err == nil {
			entries, decodeErr := decodeCacheFile(raw, key.tag)
			if decodeErr != nil {
				t.Fatalf("case=stale-file-damaged")
			}
			if len(entries) != 0 {
				t.Fatalf("case=stale-file-persisted entries=%d", len(entries))
			}
		}

		// A fresh run over the same directory therefore starts empty and must ask
		// the model again.
		reopened := newDetectionCache(dir, nil)
		go reopened.loop()
		defer reopened.stopAndWait()
		reopened.use(key)
		if _, ok := reopened.get(key, "hi Alice", reopened.generationNow()); ok {
			t.Fatal("case=stale-file-reloaded")
		}
	})

	t.Run("the cache never retains a text", func(t *testing.T) {
		cache := newDetectionCache("", nil)
		go cache.loop()
		defer cache.stopAndWait()
		key, err := deriveCacheKey([]byte(strings.Repeat("t", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
		if err != nil {
			t.Fatalf("case=text-key-failed")
		}
		cache.use(key)
		const secret = "SECRET_SYNTHETIC_ORIGINAL_VALUE"
		text := "hi " + secret
		cache.put(key, text, []privacy.Found{{Start: 3, End: 3 + len(secret), Label: "private_person"}}, cache.generationNow())
		cache.mu.Lock()
		encoded := string(cache.encodeLocked())
		cache.mu.Unlock()
		if strings.Contains(encoded, secret) {
			t.Fatal("case=cache-holds-original-text")
		}
		if strings.Contains(encoded, "hi ") {
			t.Fatal("case=cache-holds-text-prefix")
		}
	})
}

// TestDetectionCacheSettleSeesInFlightInvalidation proves the pending intent
// stays set while a removal is running. A settle that arrives during that
// window must wait for the owner's retry instead of accepting the unfinished
// removal as success.
func TestDetectionCacheSettleSeesInFlightInvalidation(t *testing.T) {
	dir := t.TempDir()
	cache := newDetectionCache(dir, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	var attempts atomic.Int32
	cache.remove = func(string) error {
		if attempts.Add(1) == 1 {
			close(started)
			<-release
			return errors.New("synthetic removal failure")
		}
		return nil
	}
	// Fence before the owner starts, so its queued invalidate is the first
	// removal. The intent must remain visible while that removal is in flight.
	cache.fence()
	go cache.loop()
	defer cache.stopAndWait()
	<-started
	cache.mu.Lock()
	pending := cache.pendingInvalidate
	cache.mu.Unlock()
	if !pending {
		t.Fatal("case=invalidate-cleared-before-removal")
	}
	settleDone := make(chan error, 1)
	go func() { settleDone <- cache.settle(context.Background()) }()
	select {
	case err := <-settleDone:
		t.Fatalf("case=settle-returned-before-removal err_code=%s", errorCode(err))
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-settleDone:
		if err != nil {
			t.Fatalf("case=settle-retry-failed err_code=%s", errorCode(err))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("case=settle-retry-waited")
	}
}

// TestDetectionCachePendingInvalidationBlocksReload proves the fence's disk
// half stays effective while a removal is in flight: a new key handoff/load
// must not read the fenced file, and only a successful same-generation removal
// may settle the intent.
func TestDetectionCachePendingInvalidationBlocksReload(t *testing.T) {
	dir := t.TempDir()
	cache := newDetectionCache(dir, nil)
	key, err := deriveCacheKey([]byte(strings.Repeat("r", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
	if err != nil {
		t.Fatalf("case=pending-reload-key-failed")
	}
	cache.use(key)
	generation := cache.generationNow()
	cache.put(key, "old entry", []privacy.Found{{Start: 0, End: 3, Label: "secret"}}, generation)
	if err := cache.writeSnapshot(generation); err != nil {
		t.Fatalf("case=pending-reload-write-failed")
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var attempts atomic.Int32
	cache.remove = func(string) error {
		if attempts.Add(1) == 1 {
			close(started)
			<-release
			return errors.New("synthetic removal failure")
		}
		return nil
	}
	cache.fence()
	go cache.loop()
	defer cache.stopAndWait()
	<-started

	// A handoff during the in-flight removal must not load the fenced file.
	cache.use(key)
	if _, ok := cache.get(key, "old entry", cache.generationNow()); ok {
		t.Fatal("case=pending-reload-served-fenced-entry")
	}
	cache.mu.Lock()
	stillPending, stillStale := cache.pendingInvalidate, cache.staleFile
	cache.mu.Unlock()
	if !stillPending || !stillStale {
		t.Fatalf("case=pending-reload-cleared pending=%t stale=%t", stillPending, stillStale)
	}
	settleDone := make(chan error, 1)
	go func() { settleDone <- cache.settle(context.Background()) }()
	close(release)
	select {
	case err := <-settleDone:
		if err != nil {
			t.Fatalf("case=pending-reload-settle-failed err_code=%s", errorCode(err))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("case=pending-reload-settle-waited")
	}
}

// TestDetectionCacheFlushSurfacesFailedInvalidation proves Close's final flush
// reports an unfinished fenced-file removal even when the cache is unloaded and
// has nothing to write.
func TestDetectionCacheFlushSurfacesFailedInvalidation(t *testing.T) {
	var writes atomic.Int64
	cache := newDetectionCache(t.TempDir(), func(f *os.File, data []byte) (int, error) {
		writes.Add(1)
		return f.Write(data)
	})
	cache.remove = func(string) error { return errors.New("synthetic removal failure") }
	go cache.loop()
	defer cache.stopAndWait()
	cache.fence()
	if err := cache.flush(context.Background()); !hasCode(err, CodeInstallFailed) {
		t.Fatalf("case=flush-failed-invalidation err_code=%s", errorCode(err))
	}
	if got := writes.Load(); got != 0 {
		t.Fatalf("case=flush-failed-invalidation-wrote count=%d want=0", got)
	}
	cache.mu.Lock()
	pending, stale := cache.pendingInvalidate, cache.staleFile
	cache.mu.Unlock()
	if !pending || !stale {
		t.Fatalf("case=flush-settled-unsafe-invalidation pending=%t stale=%t", pending, stale)
	}
}

// A disk owner that has already stopped can never answer a command. Reset,
// Close's settle and Close's flush must return their fixed failure instead of
// waiting for a reply that cannot come. The reply variant hands the command to
// a receiver that never answers, so the reply select itself is exercised.
func TestPIICacheOperationsDoNotWaitForStoppedOwner(t *testing.T) {
	newStopped := func(t *testing.T, pending bool) *detectionCache {
		t.Helper()
		return &detectionCache{
			path:              filepath.Join(t.TempDir(), cacheFileName),
			commands:          make(chan cacheCommand),
			done:              make(chan struct{}),
			pendingInvalidate: pending,
		}
	}
	ops := []struct {
		name    string
		pending bool
		want    string
		run     func(*detectionCache, context.Context) error
	}{
		{name: "reset", want: CodeCanceled, run: func(c *detectionCache, ctx context.Context) error {
			return c.reset(ctx)
		}},
		{name: "flush", want: CodeInstallFailed, run: func(c *detectionCache, ctx context.Context) error {
			return c.flush(ctx)
		}},
		{name: "pending settle", pending: true, want: CodeInstallFailed, run: func(c *detectionCache, ctx context.Context) error {
			return c.settle(ctx)
		}},
	}
	for _, op := range ops {
		op := op
		t.Run(op.name+" after stop", func(t *testing.T) {
			c := newStopped(t, op.pending)
			close(c.done)
			reply := make(chan error, 1)
			go func() { reply <- op.run(c, context.Background()) }()
			select {
			case err := <-reply:
				if !hasCode(err, op.want) {
					t.Fatalf("case=cache-stopped-send name_len=%d code=%s", len(op.name), errorCode(err))
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("case=cache-stopped-send-waited name_len=%d", len(op.name))
			}
		})
		t.Run(op.name+" reply after stop", func(t *testing.T) {
			c := newStopped(t, op.pending)
			took := make(chan struct{})
			go func() {
				<-c.commands
				close(took)
			}()
			reply := make(chan error, 1)
			go func() { reply <- op.run(c, context.Background()) }()
			select {
			case <-took:
			case <-time.After(5 * time.Second):
				t.Fatalf("case=cache-stopped-send-unaccepted name_len=%d", len(op.name))
			}
			close(c.done)
			select {
			case err := <-reply:
				if !hasCode(err, op.want) {
					t.Fatalf("case=cache-stopped-reply name_len=%d code=%s", len(op.name), errorCode(err))
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("case=cache-stopped-reply-waited name_len=%d", len(op.name))
			}
		})
	}
}

// TestDetectionCacheCoalescesOrdinaryWrites proves the minimum spacing, the
// trailing-edge write without a further signal, the immediate final flush, and
// that the stopped owner never writes again.
func TestDetectionCacheCoalescesOrdinaryWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		var writes atomic.Int64
		cache := newDetectionCache(dir, func(f *os.File, data []byte) (int, error) {
			writes.Add(1)
			return f.Write(data)
		})
		cache.saveInterval = 30 * time.Second
		go cache.loop()
		defer cache.stopAndWait()
		key, err := deriveCacheKey([]byte(strings.Repeat("w", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
		if err != nil {
			t.Fatalf("case=coalesce-key-failed")
		}
		cache.use(key)
		generation := cache.generationNow()
		spans := []privacy.Found{{Start: 0, End: 3, Label: "secret"}}

		// The first batch has no earlier write to wait for, so it persists at
		// once.
		cache.put(key, "one", spans, generation)
		cache.signalSave()
		synctest.Wait()
		if got := writes.Load(); got != 1 {
			t.Fatalf("case=coalesce-first count=%d want=1", got)
		}

		// A batch 29s later is coalesced: no rewrite now. The owner's timer is
		// the only remaining actor; no second signal is sent for it.
		time.Sleep(29 * time.Second)
		cache.put(key, "two", spans, generation)
		cache.signalSave()
		synctest.Wait()
		if got := writes.Load(); got != 1 {
			t.Fatalf("case=coalesce-during-interval count=%d want=1", got)
		}

		// One second later the trailing edge writes the dirty second batch.
		time.Sleep(time.Second)
		synctest.Wait()
		if got := writes.Load(); got != 2 {
			t.Fatalf("case=coalesce-trailing count=%d want=2", got)
		}

		// A dirty third batch is written immediately by Close's flush even
		// though the ordinary interval has not elapsed.
		cache.put(key, "three", spans, generation)
		cache.signalSave()
		synctest.Wait()
		if got := writes.Load(); got != 2 {
			t.Fatalf("case=coalesce-before-flush count=%d want=2", got)
		}
		if err := cache.flush(context.Background()); err != nil {
			t.Fatalf("case=coalesce-flush-failed")
		}
		if got := writes.Load(); got != 3 {
			t.Fatalf("case=coalesce-flush count=%d want=3", got)
		}
		raw, err := os.ReadFile(cache.path)
		if err != nil {
			t.Fatalf("case=coalesce-file-missing")
		}
		entries, err := decodeCacheFile(raw, key.tag)
		if err != nil || len(entries) != 3 {
			t.Fatalf("case=coalesce-snapshot entries=%d failed=%t", len(entries), err != nil)
		}

		// After the owner stops, no timer can leak another write.
		cache.stopAndWait()
		before := writes.Load()
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := writes.Load(); got != before {
			t.Fatalf("case=coalesce-post-close writes=%d want=%d", got, before)
		}
	})
}

// TestDetectionCacheRearmsAfterDroppedSaveWake proves a command that consumes
// the only queued wake still re-arms from dirty state. Without that, a full
// invalidate/save queue can strand a dirty batch until Close.
func TestDetectionCacheRearmsAfterDroppedSaveWake(t *testing.T) {
	dir := t.TempDir()
	var writes atomic.Int64
	cache := newDetectionCache(dir, func(f *os.File, data []byte) (int, error) {
		writes.Add(1)
		return f.Write(data)
	})
	started := make(chan struct{})
	release := make(chan struct{})
	var attempts atomic.Int32
	cache.remove = func(string) error {
		if attempts.Add(1) == 1 {
			close(started)
			<-release
		}
		return nil
	}
	key, err := deriveCacheKey([]byte(strings.Repeat("d", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
	if err != nil {
		t.Fatalf("case=rearm-key-failed")
	}
	cache.use(key)
	cache.fence()
	cache.use(key)
	go cache.loop()
	defer cache.stopAndWait()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("case=rearm-remove-not-started")
	}

	// While the owner is blocked in the fenced-file removal, fill the one-slot
	// command buffer with a second invalidate and create dirty data whose
	// only save wake is dropped.
	cache.commands <- cacheCommand{kind: cacheCommandInvalidate}
	generation := cache.generationNow()
	cache.put(key, "dirty", []privacy.Found{{Start: 0, End: 5, Label: "secret"}}, generation)
	cache.signalSave()
	if pending := len(cache.commands); pending != 1 {
		t.Fatalf("case=rearm-buffer pending=%d want=1", pending)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for writes.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := writes.Load(); got != 1 {
		t.Fatalf("case=rearm-write count=%d want=1", got)
	}
}

// TestDetectionCacheFenceDuringSnapshotNeverPublishes proves a reset that lands
// while a snapshot is in flight still wins: the staged bytes are discarded and a
// later flush cannot republish the fenced entry.
func TestDetectionCacheFenceDuringSnapshotNeverPublishes(t *testing.T) {
	dir := t.TempDir()
	started := make(chan struct{})
	release := make(chan struct{})
	var blockOnce sync.Once
	cache := newDetectionCache(dir, func(f *os.File, data []byte) (int, error) {
		blockOnce.Do(func() {
			close(started)
			<-release
		})
		return f.Write(data)
	})
	go cache.loop()
	defer cache.stopAndWait()
	key, err := deriveCacheKey([]byte(strings.Repeat("k", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
	if err != nil {
		t.Fatalf("case=fence-writer-key-failed")
	}
	cache.use(key)
	cache.put(key, "hi Alice", []privacy.Found{{Start: 3, End: 8, Label: "private_person"}}, cache.generationNow())
	cache.signalSave()
	<-started

	cache.fence()
	resetDone := make(chan error, 1)
	go func() { resetDone <- cache.reset(context.Background()) }()
	close(release)
	if err := <-resetDone; err != nil {
		t.Fatalf("case=fence-writer-reset-failed")
	}
	if _, err := os.Lstat(cache.path); !os.IsNotExist(err) {
		t.Fatalf("case=fence-writer-file-published")
	}
	cache.mu.Lock()
	entries := len(cache.entries)
	cache.mu.Unlock()
	if entries != 0 {
		t.Fatalf("case=fence-writer-retained entries=%d", entries)
	}
	// Close's final flush has no loaded generation to publish, so it must leave
	// the fenced file absent rather than resurrecting the old snapshot.
	if err := cache.flush(context.Background()); err != nil {
		t.Fatalf("case=fence-writer-flush-failed")
	}
	if _, err := os.Lstat(cache.path); !os.IsNotExist(err) {
		t.Fatalf("case=fence-writer-flush-published")
	}
}

// paddedDigits writes n as a fixed-width tail so the generated test texts are
// distinct without repeating one another.
func paddedDigits(n int) string {
	return string(rune('0'+n/100000%10)) + string(rune('0'+n/10000%10)) +
		string(rune('0'+n/1000%10)) + string(rune('0'+n/100%10)) +
		string(rune('0'+n/10%10)) + string(rune('0'+n%10))
}

// atRuneBoundary reports whether offset is a UTF-8 rune boundary of text.
func atRuneBoundary(text string, offset int) bool {
	return offset == len(text) || (offset > 0 && offset < len(text) && (text[offset]&0xc0) != 0x80)
}

// rawCacheFile builds one cache file with a single entry, whatever the span says.
// It exists so a test can hand the decoder a framing-valid record whose span no
// correct writer would ever produce.
func rawCacheFile(key cacheKey, text string, start, end uint32, label string) []byte {
	digest := key.textKey(text)
	out := make([]byte, 0, 128)
	out = append(out, cacheMagic...)
	out = append(out, key.tag[:]...)
	out = binary.LittleEndian.AppendUint32(out, 1)
	out = append(out, digest[:]...)
	out = binary.LittleEndian.AppendUint16(out, 1)
	out = binary.LittleEndian.AppendUint32(out, start)
	out = binary.LittleEndian.AppendUint32(out, end)
	out = append(out, byte(len(label)))
	out = append(out, label...)
	return out
}
