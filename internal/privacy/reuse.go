package privacy

import "context"

// CachedProof is the exact cache and install state a cache-only answer was read
// from. It carries no text, value or position. A handoff rechecks it after the
// lookup, so a reset, key or identity change, removal or reinstall that happened
// in between turns the copied result into a miss rather than a stale source.
type CachedProof struct {
	// Generation is the detector cache generation the hit belongs to.
	Generation uint64
	// KeyTag is the detector cache file identity derived from the current key,
	// model/helper identity and detector format.
	KeyTag [32]byte
	// InstallEpoch is the artifact publication/removal epoch of this detector.
	InstallEpoch uint64
}

// CachedFindResult is one cache-only detection lookup. Matches, Hits and
// Malformed are parallel to the texts the lookup was asked about. A true Hit
// means Matches is that detector's complete stored result for the text,
// including an empty result: the detector read the text and found nothing.
// Chunked is nil or parallel; only a hit may be marked chunked. Malformed marks
// a record that exists under this detector's current key, identity and
// generation but is corrupt (an invalid span or label, or a damaged file): it is
// not a miss and must fail a reuse handoff closed. Proof identifies that exact
// read scope. ModelArtifact is the detector's own fixed identity and must be
// compared with the expected one.
type CachedFindResult struct {
	Matches       [][]Found
	Hits          []bool
	Chunked       []bool
	Malformed     []bool
	Proof         CachedProof
	ModelArtifact ModelIdentity
	// ActualModelArtifact is the engine that produced the cached hits when it
	// differs from the requested frozen identity. Zero keeps the legacy shape.
	ActualModelArtifact ModelIdentity
}

// CachedFinder is the cache-only half of one installed detector. It must not
// load a model, start a helper, repair artifacts or enter the detector's
// inference queue: a miss is simply absent. Every returned hit is the same
// result the detector's own Find would serve from its cache, with the same
// identity, version and generation fences.
type CachedFinder interface {
	FindCached(ctx context.Context, texts []string, expected ModelIdentity) (CachedFindResult, error)
}

// CachedReuseVerifier rechecks a cache-only proof at handoff. A real detector
// reports whether the same cache generation/key is still current and whether
// its artifacts are still present on disk; it never loads or starts anything.
type CachedReuseVerifier interface {
	CachedReuseCurrent(proof CachedProof) bool
}

// ReuseSource is one other installed detector whose already-read results may
// stand in for texts the current detector never read. Identity is frozen when
// the request starts. Available receives the proof read with the hits and is
// checked only for a candidate hit or corruption, so a concurrently
// reset, removed, replaced or removed-in-progress detector becomes a miss rather
// than a stale source. A nil Available is only for a test double that has no
// cache or removal lifecycle.
type ReuseSource struct {
	Identity  ModelIdentity
	Finder    CachedFinder
	Available func(CachedProof) bool
}

// cacheOnlyResultShape verifies one cache-only answer against the source's
// frozen identity and the texts it was asked about. A malformed chunk flag, a
// foreign identity or a misaligned batch is a detector failure: a damaged
// source must never be silently accepted or partially used.
func cacheOnlyResultShape(result CachedFindResult, expected ModelIdentity, texts int) error {
	if result.ModelArtifact != expected || len(result.Matches) != texts || len(result.Hits) != texts {
		return unavailableReasonError(ReasonDetectorFailure)
	}
	if result.Chunked != nil && len(result.Chunked) != texts {
		return unavailableReasonError(ReasonDetectorFailure)
	}
	if result.Malformed != nil && len(result.Malformed) != texts {
		return unavailableReasonError(ReasonDetectorFailure)
	}
	for index := range result.Hits {
		if result.Chunked != nil && result.Chunked[index] && !result.Hits[index] {
			return unavailableReasonError(ReasonDetectorFailure)
		}
		if result.Malformed != nil && result.Malformed[index] && result.Chunked != nil && result.Chunked[index] {
			return unavailableReasonError(ReasonDetectorFailure)
		}
	}
	return nil
}

// cacheOnlyResultMalformed reports whether any text is a same-scope corrupt
// record. Such a record is a detector failure, never a miss: the current
// detector must not silently rescan around a source whose own cache says a
// result exists but cannot be trusted.
func cacheOnlyResultMalformed(result CachedFindResult) bool {
	for _, malformed := range result.Malformed {
		if malformed {
			return true
		}
	}
	return false
}

// cacheOnlyResultCandidate detects any claim beyond a pure miss, including
// invalid chunk flags. The slices need not be aligned until shape validation.
func cacheOnlyResultCandidate(result CachedFindResult) bool {
	for _, flags := range [][]bool{result.Hits, result.Malformed, result.Chunked} {
		for _, flag := range flags {
			if flag {
				return true
			}
		}
	}
	return false
}
