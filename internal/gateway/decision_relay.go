package gateway

import (
	"errors"
	"io"

	"sluice/internal/decisions"
	"sluice/internal/protocol"
	"sluice/internal/responsemodel"
	"sluice/internal/usage"
)

// decisionNonStream relays one complete decision exchange. It is used for every
// decision pair except the native System One-to-System One path, which keeps its
// existing Go validation and byte-preserving write. The Rust codec owns
// correlation, representability, usage mapping and failure classification; this
// method only applies the frozen bounds and the existing commit/write order.
func (r *relayRun) decisionNonStream() (RelayResult, error) {
	if r.expectedStream {
		return r.fail(CodeTransformFailed, "decision protocols do not support streaming")
	}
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
	translated, err := decisions.TranslateResponse(r.upstreamID, r.clientID, r.decisionModel, r.decisionCapabilities, r.clientBody, data)
	if err != nil {
		return r.failDecision(err)
	}
	r.res.Usage = decisionUsage(translated.Usage)
	r.res.ResponseModel = &responsemodel.Observation{}
	r.res.ResponseModel.ObserveNative(protocol.OpenAIChat, translated.Body)
	if err := r.write(translated.Body); err != nil {
		return r.writeFailure()
	}
	r.res.BytesForwarded += int64(len(translated.Body))
	if r.ctx.Err() != nil || r.idleFired.Load() || r.totalFired.Load() {
		return r.writeFailure()
	}
	r.recordRecovery(translated.Body)
	r.markSemantic()
	return r.complete()
}

// failDecision writes one sanitized decision client error. The codec outcome's
// status and stable code are authoritative; no vendor text or body is used.
func (r *relayRun) failDecision(err error) (RelayResult, error) {
	status, code := decisionFailure(err)
	r.res.Diagnostic = DiagnosticStream
	if !r.headersSent() {
		r.res.DownstreamStatus = status
		message := "the upstream decision response could not be represented"
		if status == 400 && code == "content_blocked" {
			message = "the upstream decision response was blocked"
		} else if codec := decisionErrorDetail(err); codec != "" {
			// A transient omission names the exact usage or answer field; no
			// upstream bytes or request values cross this boundary.
			message = codec
		}
		body := r.errorBody(status, code, message)
		if !r.committer.commitLocal(status, "") {
			return r.commitDenied()
		}
		if writeErr := r.writeRaw(body); writeErr != nil {
			return r.writeFailure()
		}
		r.res.BytesForwarded += int64(len(body))
	}
	return r.fail(code, "decision response translation failed")
}

// decisionErrorDetail returns the codec's fixed public diagnostic, or empty.
func decisionErrorDetail(err error) string {
	var codec *decisions.Error
	if errors.As(err, &codec) {
		return codec.Detail
	}
	return ""
}

// decisionFailure maps the codec outcome and the fixed FFI transport failures
// onto the existing client status space. A panic or bound breach is a local
// 502, never a retryable upstream statement.
func decisionFailure(err error) (int, string) {
	var codec *decisions.Error
	if errors.As(err, &codec) {
		return codec.Status, codec.Code
	}
	switch {
	case errors.Is(err, decisions.ErrTooLarge):
		return 502, "upstream_failed"
	default:
		return 502, "upstream_failed"
	}
}

// decisionUsage preserves absent counters and the existing known/complete
// semantics. The translated response is already the client wire.
func decisionUsage(translated *decisions.Usage) *usage.Observation {
	if translated == nil {
		return nil
	}
	out := usage.Observation{Usage: usage.Usage{
		PromptTokens:    translated.InputTokens,
		CachedTokens:    translated.CachedTokens,
		OutputTokens:    translated.OutputTokens,
		ReasoningTokens: translated.ReasoningTokens,
	}}
	if out.Usage.PromptTokens == nil && out.Usage.CachedTokens == nil && out.Usage.OutputTokens == nil {
		out.State = usage.UsageMissing
		return &out
	}
	out.State = usage.UsagePartial
	if out.Usage.PromptTokens != nil && out.Usage.CachedTokens != nil && out.Usage.OutputTokens != nil {
		out.State = usage.UsageComplete
	}
	return &out
}
