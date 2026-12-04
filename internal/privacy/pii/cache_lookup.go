package pii

import (
	"context"
	"unicode/utf8"

	"sluice/internal/privacy"
)

// Both built-in detectors expose the same cache-only half to the parent
// engine; the compile-time assertion keeps that optional surface aligned.
var (
	_ privacy.CachedFinder        = (*Backend)(nil)
	_ privacy.CachedFinder        = (*GuardBackend)(nil)
	_ privacy.CachedReuseVerifier = (*Backend)(nil)
	_ privacy.CachedReuseVerifier = (*GuardBackend)(nil)
)

// FindCached returns Privacy Filter Q8's stored results for texts without
// loading the helper, occupying its queue or asking the model. Hits is parallel
// to texts: a true entry is that text's complete stored result under this
// detector's current key, version and generation, including a stored empty
// result. A Malformed entry exists in that same scope but failed validation and
// must fail reuse closed. Any other error is reported rather than rounded into a
// miss; a caller that treats the source as optional simply falls back to its own
// detector.
func (b *Backend) FindCached(ctx context.Context, texts []string, expected privacy.ModelIdentity) (privacy.CachedFindResult, error) {
	result := privacy.CachedFindResult{ModelArtifact: expected}
	if ctx == nil {
		return result, &privacy.Error{Code: privacy.CodeInvalid}
	}
	if expected != b.identity {
		return result, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	for _, text := range texts {
		if !utf8.ValidString(text) {
			return result, &privacy.Error{Code: privacy.CodeInvalid}
		}
	}
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return result, &privacy.Error{Code: privacy.CodeCanceled}
	}
	if err := ctx.Err(); err != nil {
		return result, backendError(err)
	}
	result.Matches = make([][]privacy.Found, len(texts))
	result.Hits = make([]bool, len(texts))
	if len(texts) == 0 {
		return result, nil
	}
	epoch := b.installer.reuseGeneration()
	key, keyOK := b.cacheKeyFor()
	if !keyOK {
		return result, nil
	}
	generation := b.cache.generationNow()
	result.Proof = privacy.CachedProof{
		Generation:   generation,
		KeyTag:       key.tag,
		InstallEpoch: epoch,
	}
	result.Matches, result.Hits, result.Malformed = cacheOnlyMatches(b.cache, key, generation, texts)
	return result, nil
}

// FindCached returns AstrLink Guard's stored results for texts without loading
// the model or occupying its queue. The chunked flags are derived from the same
// real planning rule Find uses (one piece per guardPieceBytes), so a reused long
// text keeps the exact chunk semantics the guard produced; the cache format is
// unchanged. A removal in progress is a configuration refusal, never a stale
// source.
func (b *GuardBackend) FindCached(ctx context.Context, texts []string, expected privacy.ModelIdentity) (privacy.CachedFindResult, error) {
	result := privacy.CachedFindResult{ModelArtifact: expected}
	if ctx == nil {
		return result, &privacy.Error{Code: privacy.CodeInvalid}
	}
	if expected != b.identity {
		return result, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	for _, text := range texts {
		if !utf8.ValidString(text) {
			return result, &privacy.Error{Code: privacy.CodeInvalid}
		}
	}
	b.mu.Lock()
	closed, removing := b.closed, b.removing
	b.mu.Unlock()
	if closed {
		return result, &privacy.Error{Code: privacy.CodeCanceled}
	}
	if removing {
		return result, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	if err := ctx.Err(); err != nil {
		return result, backendError(err)
	}
	result.Matches = make([][]privacy.Found, len(texts))
	result.Hits = make([]bool, len(texts))
	if len(texts) == 0 {
		return result, nil
	}
	engine, _ := b.requestEngine(ctx)
	if engine.experimentalFP16() {
		// The trial has no persistent result cache and must never read the
		// signed INT8 namespace as if it were its own.
		return result, nil
	}
	cache := b.engineCache(engine)
	if cache == nil {
		// A cache-only lookup never creates the optional cache or starts a
		// helper: it is a pure miss.
		return result, nil
	}
	epoch := b.installer.reuseGeneration()
	key, keyOK := b.cacheKeyForEngine(engine)
	if !keyOK {
		return result, nil
	}
	generation := cache.generationNow()
	result.Proof = privacy.CachedProof{
		Generation:   generation,
		KeyTag:       key.tag,
		InstallEpoch: epoch,
	}
	result.Matches, result.Hits, result.Malformed = cacheOnlyMatches(cache, key, generation, texts)
	anyHit := false
	for _, hit := range result.Hits {
		anyHit = anyHit || hit
	}
	if anyHit {
		result.ActualModelArtifact = b.actualEngineIdentity(engine)
	}
	for index, hit := range result.Hits {
		if !hit || len(texts[index]) <= guardPieceBytes {
			continue
		}
		if result.Chunked == nil {
			result.Chunked = make([]bool, len(texts))
		}
		result.Chunked[index] = true
	}
	return result, nil
}

// CachedReuseCurrent rechecks one cache-only proof after the read and before a
// handoff. The cache generation/key must still be current, the installer must
// still be in the same epoch and the artifacts must still exist on disk. The
// presence check is deliberately the installer's cheap private layout check: it
// never hashes, loads a model, starts a helper or enters a queue.
func (b *Backend) CachedReuseCurrent(proof privacy.CachedProof) bool {
	if b == nil || b.installer == nil {
		return false
	}
	return cacheReuseHandoff(proof, b.installer.InstalledPresenceAt, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return !b.closed && b.cache.proofCurrent(proof) && b.installer.reuseEpoch.current(proof.InstallEpoch)
	})
}

// CachedReuseCurrent is Guard's handoff proof check: the same cache proof, a
// stable installer epoch, no removal in progress and the artifact files still
// present. It never loads the ONNX model or queues inference.
func (b *GuardBackend) CachedReuseCurrent(proof privacy.CachedProof) bool {
	if b == nil || b.installer == nil {
		return false
	}
	return cacheReuseHandoff(proof, b.installer.InstalledPresenceAt, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return !b.closed && !b.removing && b.cache.proofCurrent(proof) && b.installer.reuseEpoch.current(proof.InstallEpoch)
	})
}

func cacheReuseHandoff(proof privacy.CachedProof, present func(uint64) bool, current func() bool) bool {
	// Presence is I/O, so do it before taking the backend and cache locks.
	// current rechecks the same monotonic install epoch *after* validating the
	// cache, so a success linearizes at that cache check, with both scopes live.
	return present(proof.InstallEpoch) && current()
}

// cacheOnlyMatches is the shared cache-only read of both built-in detectors. A
// hit is a valid stored result; a same-scope malformed entry is marked instead
// of being converted into a miss, while stale, foreign and absent scopes stay
// ordinary misses. The generation check rejects an entry fenced by a reset.
func cacheOnlyMatches(cache *detectionCache, key cacheKey, generation uint64, texts []string) ([][]privacy.Found, []bool, []bool) {
	matches := make([][]privacy.Found, len(texts))
	hits := make([]bool, len(texts))
	var malformed []bool
	for index, text := range texts {
		spans, state := cache.lookup(key, text, generation)
		switch state {
		case cacheLookupHit:
			matches[index], hits[index] = spans, true
		case cacheLookupCorrupt:
			if malformed == nil {
				malformed = make([]bool, len(texts))
			}
			malformed[index] = true
		}
	}
	return matches, hits, malformed
}
