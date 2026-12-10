// Package rejection is the shared non-2xx rejection reader for the Rust typed
// failure projection. It owns the exact bounded read through internal/upstream
// and converts the payload evidence returned by internal/decisions without
// parsing the upstream body in Go. Provider, actual-status, class, scope,
// penalty, fallback and client-rendering policy stay with the existing Go
// owners; this package adds none of them.
package rejection

import (
	"encoding/json"
	"io"

	"sluice/internal/decisions"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// ConversationUpstream reports whether id is one of the five conversation
// protocols this projection owns. Decision protocols keep the existing Go
// reader because their vendor error rules are outside this projection.
func ConversationUpstream(id protocol.ID) bool {
	descriptor, ok := protocol.Lookup(id)
	return ok && descriptor.Family == protocol.FamilyConversation
}

// ReadHTTPFailureMessage observes one non-2xx HTTP rejection body through the
// linked Rust failure projection. protocolID must be one of the five
// conversation protocols; a decision protocol keeps the existing Go reader
// because its vendor error rules are outside this projection. The reader
// preserves the existing Go reader's exact 64 KiB bound, partial-read errors,
// opaque edge-response handling and transient-message sink. The returned
// message must not be persisted, logged or returned to a client without the
// caller's existing sanitization rules.
func ReadHTTPFailureMessage(
	body io.Reader,
	status int,
	classifier upstream.FailureClassifier,
	protocolID protocol.ID,
) (upstream.FailureObservation, string, error) {
	return upstream.ReadHTTPFailureMessageProjected(
		body,
		status,
		classifier,
		func(unit []byte) (upstream.ProjectedFailureEvidence, error) {
			projection, err := decisions.ProjectFailure(decisions.FailureUnit{
				Protocol: protocolID,
				Origin:   decisions.FailureOriginHTTPResponse,
				Status:   status,
				Body:     unit,
			})
			if err != nil {
				return upstream.ProjectedFailureEvidence{}, err
			}
			return projectedEvidence(projection), nil
		},
	)
}

func projectedEvidence(projection decisions.FailureProjection) upstream.ProjectedFailureEvidence {
	return upstream.ProjectedFailureEvidence{
		Class:                    upstream.FailureClass(projection.Class),
		Evidence:                 upstream.FailureEvidence(projection.Evidence),
		Ambiguous403:             projection.Ambiguous403,
		UpstreamMessage:          projection.UpstreamMessage,
		RawUsage:                 json.RawMessage(projection.RawUsage),
		ContextOverflow:          projection.ContextOverflow,
		RateLimitSignal:          projection.RateLimitSignal,
		QuotaSignal:              projection.QuotaSignal,
		ImageRefusalVeto:         projection.ImageRefusalVeto,
		RequestBodyTooLarge:      projection.RequestBodyTooLarge,
		InsufficientCreditsShape: projection.InsufficientCreditsShape,
		UnknownField: upstream.UnknownFieldSignal{
			Field:        upstream.UnknownField(projection.UnknownField),
			Location:     upstream.UnknownFieldLocation(projection.UnknownFieldLocation),
			MessageIndex: unknownFieldIndex(upstream.UnknownField(projection.UnknownField), projection.UnknownFieldMessageIndex),
		},
		InvalidEncryptedContent: projection.InvalidEncryptedContent,
	}
}

func unknownFieldIndex(field upstream.UnknownField, index *int) int {
	if field == upstream.UnknownFieldNone {
		return 0
	}
	if index == nil {
		return -1
	}
	return *index
}
