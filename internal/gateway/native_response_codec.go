package gateway

import (
	"encoding/json"

	"sluice/internal/protocol"
	"sluice/internal/responsemodel"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

// nativeResponseCodec is the replaceable decode/encode boundary for one native
// non-stream relay. The Go protocol codec remains the only production backend;
// tests may select another implementation to run the same relay policy from
// typed source facts. The raw Responses bypass does not consult this seam
// because it must forward the exact validated upstream wire.
type nativeResponseCodec interface {
	// Decode validates one complete source body and returns the mutable source
	// response plus observations that restoration must not change.
	Decode(body []byte) (nativeResponseDecoded, error)
	// Encode writes the restored response in the client protocol. Facts are
	// the unchanged source observations from Decode.
	Encode(decoded nativeResponseDecoded) ([]byte, error)
	// AllowsGoErrorClassification reports whether the relay may parse the raw
	// source body after Decode fails. Only the Go oracle, whose decoder owns
	// that same raw shape validation, may do so. Another backend returns false;
	// it may still establish the same finite evidence through the optional
	// nativeFailureProjector capability, and otherwise fails closed rather than
	// reusing a Go parse it cannot prove.
	AllowsGoErrorClassification() bool
	// Release releases any single-owner backend handle after decoder and
	// encoder use has ended. It is safe to call more than once.
	Release()
}

// nativeResponseDecoded is one validated complete source response. Response
// starts as the source shape; the relay may replace it with the carry-adjusted
// response before encoding. Facts are the source observations and never follow
// that replacement.
type nativeResponseDecoded struct {
	Response *protocol.Response
	Facts    nativeResponseFacts
}

// nativeResponseFacts are the typed, validated facts the relay applies. A zero
// value means the backend established no fact for that channel; it never
// stands in for a value the backend did not observe.
type nativeResponseFacts struct {
	// ModelObserved reports that the backend inspected this body's model
	// declaration channel. Model then carries the bounded observation.
	ModelObserved bool
	Model         responsemodel.Observation

	// UsageObserved reports that the backend inspected this body's usage
	// channel. Usage then carries the normalized report; an absent report is
	// State UsageMissing, not a fabricated zero.
	UsageObserved bool
	Usage         usage.Observation

	// Recovery is the success coverage proven by this validated body, and
	// Recovered reports that the backend could inspect it.
	Recovery  upstream.RecoveryEvidence
	Recovered bool

	// CleanedResponses is the exact source body with private Responses
	// input_transformations diagnostics removed, or nil when the validated
	// source bytes need no rewrite. Only a same-protocol Responses relay sets
	// it.
	CleanedResponses json.RawMessage
}

// nativeResponseCodecFactory builds the codec for one relay run. Production
// always resolves to the Go oracle adapter; the variable is a test-only
// selection point, never a user or configuration setting.
var nativeResponseCodecFactory = func(r *relayRun) nativeResponseCodec {
	return goNativeResponseCodec{
		upstream:   r.upstreamID,
		client:     r.clientID,
		classifier: r.classifier,
	}
}

type goNativeResponseCodec struct {
	upstream   protocol.ID
	client     protocol.ID
	classifier upstream.FailureClassifier
}

func (c goNativeResponseCodec) Decode(body []byte) (nativeResponseDecoded, error) {
	response, _, err := protocol.DecodeResponse(c.upstream, body, protocol.ResponseOptions{Strict: true})
	if err != nil {
		return nativeResponseDecoded{}, err
	}
	// Observation happens once on the shape-validated native bytes, before any
	// carry, restoration or local identifier generation. A missing/invalid
	// usage or model never fails an otherwise valid body.
	facts := nativeResponseFacts{
		ModelObserved:    true,
		UsageObserved:    true,
		Usage:            usage.NormalizeNative(c.upstream, body),
		Recovery:         c.classifier.SuccessEvidence(body),
		Recovered:        true,
		CleanedResponses: nativeCleanedResponses(c.upstream, c.client, body),
	}
	facts.Model.ObserveNative(c.upstream, body)
	return nativeResponseDecoded{Response: response, Facts: facts}, nil
}

func (c goNativeResponseCodec) Encode(decoded nativeResponseDecoded) ([]byte, error) {
	out, _, err := protocol.EncodeResponse(c.client, decoded.Response, protocol.ResponseOptions{Strict: true})
	return out, err
}

func (goNativeResponseCodec) AllowsGoErrorClassification() bool { return true }

func (goNativeResponseCodec) Release() {}

// nativeCleanedResponses keeps upstream transformation IDs and free text
// private for the only pair that may forward it: same-protocol Responses. The
// validated decoder already records the finite reasons separately. A nil result
// means the exact source bytes are already clean or the client cannot reuse
// them.
func nativeCleanedResponses(upstreamID, clientID protocol.ID, body []byte) json.RawMessage {
	if upstreamID != protocol.OpenAIResponses || clientID != protocol.OpenAIResponses {
		return nil
	}
	return withoutResponsesDiagnostics(body, false)
}
