package gateway

import (
	"errors"
	"io"

	"sluice/internal/protocol"
)

// systemOneNonStream relays one complete native System One decision answer.
// The validated answer (inside result for Workers AI) is written as received:
// no conversation IR, no dropped answer members and no rewritten JSON numbers.
// Observation reads the same raw bytes before the write, while business success
// and recovery are recorded only after the complete downstream write succeeds.
func (r *relayRun) systemOneNonStream() (RelayResult, error) {
	// Defense in depth: bindProtocols already rejected these combinations, and
	// execute dispatches here only after the JSON media-type barrier.
	if r.expectedStream || r.clientID != protocol.SystemOne || r.upstreamID != protocol.SystemOne {
		return r.fail(CodeTransformFailed, "decision relay requires System One on both sides in non-stream mode")
	}
	// System One has no masking/restoration profile. A non-nil restorer means
	// incompatible privacy preparation; fail closed before reading the upstream
	// body and never fall back to conversation restoration or invent counts.
	if r.restorer != nil || r.privacy != nil {
		return r.failPrivacy()
	}

	body := io.Reader(&reportingReader{r: r.resp.Body, onRead: r.onUpstreamBytes})
	data, err := io.ReadAll(io.LimitReader(body, MaxNonStreamResponseBytes+1))
	if err != nil || r.ctx.Err() != nil || r.idleFired.Load() || r.totalFired.Load() {
		return r.readFailure(err)
	}
	if int64(len(data)) > MaxNonStreamResponseBytes {
		return r.fail(CodeResponseTooLarge, "non-stream response exceeds the fixed limit")
	}
	switch r.systemOneUpstreamFormat {
	case "":
	case protocol.SystemOneUpstreamCloudflare:
		inner, err := protocol.UnwrapSystemOneCloudflareResponse(data)
		if err != nil {
			// Use only the finite error code, never the platform error text.
			var failure *protocol.Error
			if errors.As(err, &failure) && failure.Code == protocol.CodeUpstreamFailed {
				return r.failResponseLocally(CodeUpstreamUnavailable, "Cloudflare Workers AI reported an upstream failure")
			}
			return r.failResponseLocally(CodeUpstreamProtocolMismatch, "upstream response is not a supported Cloudflare System One representation")
		}
		data = inner
	default:
		return r.failResponseLocally(CodeUpstreamProtocolMismatch, "upstream response is not a supported System One representation")
	}
	if err := protocol.ValidateSystemOneResponse(data); err != nil {
		// The decision profile has no finite error vocabulary. A non-null error,
		// invalid answers, a duplicate key or a truncated document is only a
		// failed representation: no fallback, health penalty or model fact.
		return r.failResponseLocally(CodeUpstreamProtocolMismatch, "upstream response is not a supported System One representation")
	}

	// Missing or invalid model/usage is telemetry only and never changes the
	// delivered answers or the client body.
	r.observeResponseModel(data)
	r.observeNativeUsage(data)

	if err := r.write(data); err != nil {
		return r.writeFailure()
	}
	r.res.BytesForwarded += int64(len(data))
	// A writer may accept the whole body and still return after the request
	// context or a relay lifetime bound ended during that write. Those accepted
	// bytes remain the actual delivery count, but an interrupted write is not a
	// business success: the existing write-failure authority classifies the
	// cancellation or timeout, and no recovery, TTFT or second body is recorded.
	if r.ctx.Err() != nil || r.idleFired.Load() || r.totalFired.Load() {
		return r.writeFailure()
	}
	// Only valid answers that actually reached the client are business output.
	// Recovery and the semantic instant follow the complete, uninterrupted
	// write; a short write, cancellation, timeout or commit denial leaves them
	// unset.
	r.recordRecovery(data)
	r.markSemantic()
	return r.complete()
}
