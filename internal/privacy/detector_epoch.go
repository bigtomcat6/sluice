package privacy

import "context"

// detectorEpochKey carries the detector-selection epoch a policy handle froze
// with its settings into the detector call. The epoch travels in the request
// context so ModelFinder keeps its narrow signature.
type detectorEpochKey struct{}

// WithDetectorEpoch binds the frozen detector-selection epoch to one request's
// detector calls. It is exported for the detector implementations, which live in
// the pii subpackage; callers outside this package use Service.Freeze instead.
func WithDetectorEpoch(ctx context.Context, epoch uint64) context.Context {
	return context.WithValue(ctx, detectorEpochKey{}, epoch)
}

// DetectorEpochFromContext reports the detector-selection epoch frozen for this
// request. A false result means the caller supplied no frozen epoch; a detector
// then falls back to its own adopted epoch for compatibility with direct calls.
func DetectorEpochFromContext(ctx context.Context) (uint64, bool) {
	epoch, ok := ctx.Value(detectorEpochKey{}).(uint64)
	return epoch, ok
}
