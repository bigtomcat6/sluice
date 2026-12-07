package gateway

import (
	"encoding/json"
	"errors"
	"math"

	"sluice/internal/decisions"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
	"sluice/internal/responsemodel"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

// legacyChatResponseCodec is the typed projection/render boundary for one
// legacy Chat-to-Chat non-stream relay. Production selects the linked Rust
// adapter; the shared relay keeps order, observation, restoration, thinking and
// commit policy.
//
// Project validates one complete source body and returns typed facts plus the
// exact rewritten data payload when normalization or the configured reasoning
// mapping changed it. Render receives the complete occurrence image with only
// Value restored by the caller's existing privacy policy; it re-projects the
// same source and returns the exact replacement body or Unchanged.
type legacyChatResponseCodec interface {
	Project(data []byte) (decisions.ChatProjection, error)
	Render(source []byte, edits []decisions.ChatOccurrence) (decisions.ChatRendered, error)
}

// rustLegacyChatResponseCodec adapts the linked legacy Chat projection and
// renderer. It never parses the source body or the rendered body as JSON in Go.
type rustLegacyChatResponseCodec struct {
	reasoningField string
}

func (c rustLegacyChatResponseCodec) Project(data []byte) (decisions.ChatProjection, error) {
	return decisions.ProjectChatResponse(false, c.reasoningField, data)
}

func (c rustLegacyChatResponseCodec) Render(source []byte, edits []decisions.ChatOccurrence) (decisions.ChatRendered, error) {
	return decisions.RenderChatResponse(false, c.reasoningField, source, edits)
}

var errLegacyChatRenderResult = errors.New("legacy chat render returned an invalid non-stream result")

// nonStreamLegacyChat is the ordinary legacy Chat non-stream path. It keeps the
// shared relay's order and observations: bounded read, typed projection,
// error-before-shape, model/semantic/recovery observation, the existing Go
// restoration policy over typed occurrences, exact rendered output, then the
// existing commit/write/accounting paths.
func (r *relayRun) nonStreamLegacyChat(codec legacyChatResponseCodec, data []byte) (RelayResult, error) {
	projection, err := codec.Project(data)
	if err != nil {
		return r.failLegacyChatProjection(err, data)
	}

	// A declared non-null error is recognized before any shape validation. The
	// Rust projection preserves that precedence and returns only typed error
	// facts; the finite classification stays with the existing failure policy.
	if projection.Facts.Error.Present && !projection.Facts.Error.Null {
		r.recordChatShape(legacyChatErrorFieldShape(), chatShapeStageNonStream)
		r.observeLegacyChatFailure(data)
		return r.failChatShape()
	}

	r.observeNativeFrameModel(legacyChatModelObservation(projection.Facts.Model))

	semantic := projection.Facts.Semantic.Content || projection.Facts.Semantic.Reasoning || projection.Facts.Semantic.Tool
	if semantic {
		// Production admits no vendor recovery rule, so the ordinary candidate
		// coverage every verified business success proves is complete here and
		// requires no body read.
		r.recordRecovery(nil)
	}

	edits, restoredCounts, restoreErr := restoreLegacyChatOccurrences(projection.Facts.Occurrences, r.restorer)
	if restoreErr != nil {
		return r.failPrivacy()
	}
	rendered, renderErr := codec.Render(data, edits)
	if renderErr != nil {
		return r.failPrivacy()
	}
	out, outErr := legacyChatRenderedBody(rendered, projection, data)
	if outErr != nil {
		return r.failPrivacy()
	}
	if int64(len(out)) > MaxNonStreamResponseBytes {
		return r.failPrivacy()
	}

	if len(projection.Facts.RawUsage) != 0 {
		r.res.RawUsage = append(json.RawMessage(nil), projection.Facts.RawUsage...)
	}
	r.observeNativeFrameUsage(legacyChatUsageObservation(projection.Facts.Usage))
	r.observeLegacyChatFinish(projection.Facts.Finish)
	r.thinking.answerOrTool = projection.Facts.Semantic.Content || projection.Facts.Semantic.Tool || projection.Facts.Semantic.Refusal
	r.observeThinking(projection.Facts.Semantic.Reasoning)
	if r.rejectThinkingTerminal() {
		return r.failThinkingNotObserved()
	}

	if r.restorer != nil {
		// Preserve the restored branch's accepted-byte accounting, including a
		// partial write that then failed, and claim restored counts only after
		// the complete body was written.
		if err := r.commit(); err != nil {
			return r.writeFailure()
		}
		n, werr := r.writeRawCount(out)
		r.res.BytesForwarded += int64(n)
		if werr != nil {
			return r.writeFailure()
		}
		if semantic {
			r.markSemantic()
		}
		r.addPrivacyRestored(restoredCounts)
		return r.complete()
	}

	if err := r.write(out); err != nil {
		return r.writeFailure()
	}
	if semantic {
		r.markSemantic()
	}
	r.res.BytesForwarded += int64(len(out))
	return r.complete()
}

// failLegacyChatProjection maps the typed Rust failure categories to the
// established local outcomes. A normalization failure is not classified as
// upstream failure evidence because projection fails before the validation and
// classification stage.
func (r *relayRun) failLegacyChatProjection(err error, data []byte) (RelayResult, error) {
	var codecErr *decisions.ChatCodecError
	switch {
	case errors.As(err, &codecErr):
		switch codecErr.Issue {
		case decisions.ChatCodecShape:
			if codecErr.Shape != nil {
				r.recordChatShape(legacyChatShapeError(*codecErr.Shape), chatShapeStageNonStream)
				if codecErr.Shape.Content == 0 {
					r.observeLegacyChatFailure(data)
				}
			} else {
				r.observeLegacyChatFailure(data)
			}
			return r.failChatShape()
		case decisions.ChatCodecReasoningCollision:
			// The legacy relay observes the returned model after shape
			// validation and before the reasoning mapping. Keep that order even
			// though the mapping itself fails the response.
			r.observeNativeFrameModel(legacyChatModelObservation(codecErr.Model))
			return r.failTransform()
		case decisions.ChatCodecTooLarge:
			return r.fail(CodeResponseTooLarge, "non-stream response exceeds the fixed limit")
		default:
			return r.failResponseLocally(CodeUpstreamProtocolMismatch, "upstream response is not a supported chat representation")
		}
	case errors.Is(err, decisions.ErrChatResponseTooLarge):
		return r.fail(CodeResponseTooLarge, "non-stream response exceeds the fixed limit")
	default:
		return r.failResponseLocally(CodeUpstreamProtocolMismatch, "upstream response is not a supported chat representation")
	}
}

// observeLegacyChatFailure fills the finite failure evidence from the typed
// error-unit projection. It deliberately does not use the Go raw JSON reader,
// and it never promotes a 200 envelope to a declared upstream failure.
func (r *relayRun) observeLegacyChatFailure(data []byte) {
	if len(data) > decisions.FailureEvidenceMaxUnitBytes {
		return
	}
	projection, err := decisions.ProjectFailure(decisions.FailureUnit{
		Protocol: protocol.OpenAIChat,
		Origin:   decisions.FailureOriginSuccessBody,
		Status:   r.resp.StatusCode,
		Body:     data,
	})
	if err != nil {
		return
	}
	r.res.Failure = upstream.ApplyProjectedFailure(
		upstream.FailureClass(projection.Class),
		upstream.FailureEvidence(projection.Evidence),
		projection.Ambiguous403,
		upstream.EnvelopeChat,
		r.resp.StatusCode,
	)
	r.reportUpstreamFailure(projection.UpstreamMessage)
}

// restoreLegacyChatOccurrences applies the existing Go restoration policy to
// typed occurrence values. Text and thinking are plain text; tool arguments use
// the inner-JSON mode. A refusal is intentionally not restored, matching the
// legacy body policy. No source or rendered Chat JSON is parsed here.
func restoreLegacyChatOccurrences(occurrences []decisions.ChatOccurrence, restorer *privacy.Restorer) ([]decisions.ChatOccurrence, map[string]uint64, error) {
	edits := append([]decisions.ChatOccurrence(nil), occurrences...)
	if restorer == nil {
		return edits, nil, nil
	}
	counts := make(map[string]uint64)
	for i := range edits {
		var mode privacy.TextMode
		switch edits[i].Kind {
		case decisions.ChatOccurrenceText, decisions.ChatOccurrenceThinking:
			mode = privacy.PlainText
		case decisions.ChatOccurrenceToolArguments:
			mode = privacy.JSONArguments
		case decisions.ChatOccurrenceRefusal:
			// The legacy Go body restoration never rewrites a refusal.
			continue
		default:
			continue
		}
		result, err := restorer.RestoreText(edits[i].Value, mode)
		if err != nil {
			return nil, nil, err
		}
		for replacement, count := range result.Restored {
			counts[replacement] += count
		}
		edits[i].Value = result.Text
	}
	if len(counts) == 0 {
		counts = nil
	}
	return edits, counts, nil
}

// legacyChatRenderedBody selects the exact bytes the projection/render pair
// produced. Unchanged means the caller forwards the projection output, which is
// the original source when no normalization or mapping changed it.
//
// A normalization- or mapping-only rewrite preserves the source's member order.
// Unchanged bodies keep their exact bytes, and a restored image uses the
// renderer's established sorted marshal so the value and escaping stay exact.
func legacyChatRenderedBody(rendered decisions.ChatRendered, projection decisions.ChatProjection, source []byte) ([]byte, error) {
	if !rendered.Unchanged {
		if rendered.Body == nil {
			return nil, errLegacyChatRenderResult
		}
		return rendered.Body, nil
	}
	if projection.Unchanged {
		return source, nil
	}
	if len(projection.Rewritten) == 0 {
		return nil, errLegacyChatRenderResult
	}
	return projection.Rewritten, nil
}

func legacyChatErrorFieldShape() *chatShapeError {
	return &chatShapeError{
		reason:       chatShapeReasonErrorField,
		choiceIndex:  -1,
		toolIndex:    -1,
		field:        "error",
		fieldPresent: true,
	}
}

func legacyChatShapeError(shape decisions.ChatShapeError) *chatShapeError {
	out := &chatShapeError{
		reason:       shape.Issue.String(),
		choiceIndex:  -1,
		toolIndex:    -1,
		field:        shape.Field,
		fieldPresent: shape.FieldPresent,
		fieldNull:    shape.FieldNull,
	}
	if shape.ChoiceIndex != nil {
		out.choiceIndex = legacyChatIndex(*shape.ChoiceIndex)
	}
	if shape.ToolIndex != nil {
		out.toolIndex = legacyChatIndex(*shape.ToolIndex)
	}
	return out
}

func legacyChatIndex(value uint64) int64 {
	if value > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(value)
}

func legacyChatModelObservation(fact decisions.ChatModelFact) responsemodel.Observation {
	switch fact.State {
	case decisions.ChatModelDeclared:
		return responsemodel.Observation{ReturnedModel: fact.Model}
	case decisions.ChatModelInvalid:
		return responsemodel.Observation{Invalid: true}
	default:
		return responsemodel.Observation{}
	}
}

func legacyChatUsageObservation(facts decisions.ChatUsageFacts) usage.Observation {
	if facts.State == decisions.ChatUsageInvalid {
		return usage.Observation{State: usage.UsageInvalid}
	}
	observation := usage.Observation{Usage: usage.Usage{
		PromptTokens:    legacyChatCount(facts.Input),
		CachedTokens:    legacyChatCount(facts.CachedRead),
		OutputTokens:    legacyChatCount(facts.Output),
		ReasoningTokens: legacyChatCount(facts.Reasoning),
	}}
	switch facts.State {
	case decisions.ChatUsagePartial:
		observation.State = usage.UsagePartial
	case decisions.ChatUsageComplete:
		observation.State = usage.UsageComplete
	default:
		observation.State = usage.UsageMissing
	}
	return observation
}

func legacyChatCount(value *int64) *int64 {
	if value == nil {
		return nil
	}
	count := *value
	return &count
}

func (r *relayRun) observeLegacyChatFinish(facts *decisions.ChatFinishFacts) {
	if facts == nil {
		return
	}
	value := facts.Value
	r.res.FinishReason = &value
}

var _ legacyChatResponseCodec = rustLegacyChatResponseCodec{}
