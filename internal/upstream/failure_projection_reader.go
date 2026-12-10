package upstream

import (
	"encoding/json"
	"errors"
	"io"
)

// ProjectedFailureEvidence is the finite payload evidence one independent
// bounded error-unit reader establishes for a non-2xx rejection. It is the same
// evidence the existing Go reader extracts before this package applies status,
// provider, scope, penalty, fallback or client-rendering policy. It carries no
// provider identity and no decision.
type ProjectedFailureEvidence struct {
	Class        FailureClass
	Evidence     FailureEvidence
	Ambiguous403 bool

	UpstreamMessage string
	RawUsage        json.RawMessage

	ContextOverflow          bool
	RateLimitSignal          bool
	QuotaSignal              bool
	ImageRefusalVeto         bool
	RequestBodyTooLarge      bool
	InsufficientCreditsShape bool
	UnknownField             UnknownFieldSignal
	InvalidEncryptedContent  bool
}

// FailureProjector projects one complete bounded error unit into payload
// evidence. The shared reader owns the exact 64 KiB bound and the read-failure
// semantics; the projector must not read or parse the body a second time.
type FailureProjector func(unit []byte) (ProjectedFailureEvidence, error)

var errFailureProjection = errors.New("upstream failure projection failed")

// ReadHTTPFailureMessageProjected is the shared non-2xx rejection reader for an
// independent typed projection. It reuses the existing bounded reader's exact
// 64 KiB bound, partial-read failure behavior, opaque-body policy, actual-status
// policy and every known evidence field. The body is decoded only by the
// projector; Go never parses it. The transient message is returned separately
// and is never included in the observation or an error.
func ReadHTTPFailureMessageProjected(
	body io.Reader,
	status int,
	classifier FailureClassifier,
	project FailureProjector,
) (FailureObservation, string, error) {
	if project == nil {
		return FailureObservation{}, "", errFailureBodyRead
	}
	return readHTTPFailure(body, status, classifier, project)
}
