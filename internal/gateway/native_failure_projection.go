package gateway

import (
	"sluice/internal/decisions"
	"sluice/internal/upstream"
)

// nativeFailureProjector is the optional backend capability the shared relay
// uses after Decode rejects one complete bounded body. A backend that selects
// the typed path projects source-fact evidence through an independent reader;
// it never authorizes the relay to parse the source JSON with the Go reader.
type nativeFailureProjector interface {
	ProjectFailure(unit decisions.FailureUnit) (decisions.FailureProjection, error)
}

// projectedNativeFailureCodec decorates one backend that cannot use the Go
// reader. Decode, Encode and Release stay the wrapped backend's own; only a
// complete bounded error unit's typed evidence crosses the failure-projection
// bridge. The ordinary Rust backend is always wrapped; saved configuration and
// request values cannot select or disable it.
type projectedNativeFailureCodec struct {
	inner nativeResponseCodec
}

// rawResponsesNativeResponseCodec is the raw same-protocol Responses success
// validator. Its Go Decode still proves and cleans the exact success bytes, but
// it never lets that parse classify a rejected HTTP-200 body: the shared relay
// must take the linked Rust typed projection instead.
type rawResponsesNativeResponseCodec struct {
	goNativeResponseCodec
}

// AllowsGoErrorClassification refuses the Go post-rejection parse even though
// the embedded decoder validated the same body shape on success.
func (rawResponsesNativeResponseCodec) AllowsGoErrorClassification() bool { return false }

// projectNativeFailure is the one linked Rust typed projection boundary. Tests
// may replace it to observe that a rejected body took this path; production
// always calls decisions.ProjectFailure.
var projectNativeFailure = decisions.ProjectFailure

func (c projectedNativeFailureCodec) Decode(body []byte) (nativeResponseDecoded, error) {
	return c.inner.Decode(body)
}

func (c projectedNativeFailureCodec) Encode(decoded nativeResponseDecoded) ([]byte, error) {
	return c.inner.Encode(decoded)
}

func (c projectedNativeFailureCodec) AllowsGoErrorClassification() bool {
	return c.inner.AllowsGoErrorClassification()
}

func (c projectedNativeFailureCodec) ProjectFailure(unit decisions.FailureUnit) (decisions.FailureProjection, error) {
	return projectNativeFailure(unit)
}

func (c projectedNativeFailureCodec) Release() { c.inner.Release() }

// withNativeFailureProjection gives one selected backend the typed projection
// path. The Go oracle used by parity tests keeps its existing reader; the raw
// Responses success validator refuses that reader itself, so it is wrapped
// even though Decode stays Go-owned. A backend that already projects is
// returned unchanged.
func withNativeFailureProjection(codec nativeResponseCodec) nativeResponseCodec {
	if codec.AllowsGoErrorClassification() {
		return codec
	}
	if _, ok := codec.(nativeFailureProjector); ok {
		return codec
	}
	return projectedNativeFailureCodec{inner: codec}
}

// applyProjectedFailure mirrors the shared relay's Go-reader branch over one
// typed projection: the same finite class/evidence policy, the same transient
// message sink and the same aggregate "declared upstream failure" decision. A
// transport or over-bound projection establishes nothing; the failed Decode
// already owns the local protocol rejection, so no new diagnostic is invented.
func (r *relayRun) applyProjectedFailure(projector nativeFailureProjector, data []byte) {
	projection, err := projector.ProjectFailure(decisions.FailureUnit{
		Protocol: r.upstreamID,
		Origin:   decisions.FailureOriginSuccessBody,
		Status:   r.resp.StatusCode,
		Body:     data,
	})
	if err != nil {
		return
	}
	// The frozen route binds the classifier and the upstream protocol to the
	// same saved API, so the projection protocol is the envelope kind the Go
	// reader would classify. The projection supplies the class and evidence
	// only; scope, penalty, fallback and client rendering stay here.
	r.res.Failure = upstream.ApplyProjectedFailure(
		upstream.FailureClass(projection.Class),
		upstream.FailureEvidence(projection.Evidence),
		projection.Ambiguous403,
		nativeEnvelopeKind(r.upstreamID),
		r.resp.StatusCode,
	)
	r.reportUpstreamFailure(projection.UpstreamMessage)
	if r.res.Failure.Class != upstream.FailureNone {
		r.res.declaredUpstreamFailure = true
	}
}
