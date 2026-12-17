package gateway

import (
	"encoding/json"
	"errors"
	"strings"

	"sluice/internal/decisions"
	"sluice/internal/protocol"
	"sluice/internal/responsemodel"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

// rustNativeResponseCodec is the ordinary non-stream backend backed by the
// linked Rust response event codec; tests may still inject another codec
// through the seam. The shared relay policy owns order, restoration, reasoning
// carry, thinking checks and writes.
//
// This adapter never parses the source response body as JSON and never reads
// the client bytes. Decode consumes only decisions.ResponseEvents, whose facts
// and parts are already validated and owned by the Rust boundary. Production
// admits no vendor recovery rule, so a validated business success publishes the
// same ordinary candidate coverage the Go classifier establishes without a
// second body parse.
type rustNativeResponseCodec struct {
	upstream protocol.ID
	client   protocol.ID
	observe  nativeRustObserver
	// toolNames is the selected attempt's immutable namespace-tool map. Nil is
	// the ordinary path: no map, no lookup, no allocation.
	toolNames *protocol.ToolNameMap
}

// The F2b evidence wrapper must mark only an operation that actually entered
// the Rust boundary. Decode is called only after the relay's own body bound, so
// every invocation of the codec reaches the FFI. Encode may fail in the Go
// envelope writer before the FFI call, so it notifies only on success.
const (
	nativeResponseRustDecodeOperation = "response-events-decode"
	nativeResponseRustEncodeOperation = "response-events-encode"
)

type nativeRustObserver func(operation, source, target string)

func (observe nativeRustObserver) notify(operation string, source, target protocol.ID) {
	if observe != nil {
		observe(operation, string(source), string(target))
	}
}

var (
	errRustNativePart           = errors.New("rust response events: part kind is not representable")
	errRustNativeFinish         = errors.New("rust response events: finish reason is not representable")
	errRustNativeTransformation = errors.New("rust response events: input transformation is not representable")
	errRustNativePhase          = errors.New("rust response events: phase is not representable")
	errRustNativeBypass         = errors.New("rust response events: bypass metadata is not representable")
)

func (c rustNativeResponseCodec) Decode(body []byte) (nativeResponseDecoded, error) {
	decode := decisions.DecodeResponseEvents
	if c.upstream == protocol.OpenAIChat &&
		(c.client == protocol.OpenAIResponses || c.client == protocol.AnthropicMessages) {
		decode = decisions.DecodeCrossResponseEvents
	}
	events, err := decode(c.upstream, body)
	if len(body) <= decisions.ResponseEventMaxBodyBytes {
		c.observe.notify(nativeResponseRustDecodeOperation, c.upstream, c.client)
	}
	if err != nil {
		return nativeResponseDecoded{}, err
	}
	response, err := rustNativeResponse(c.upstream, events)
	if err != nil {
		return nativeResponseDecoded{}, err
	}
	facts, err := rustNativeResponseFacts(c.upstream, c.client, events)
	if err != nil {
		return nativeResponseDecoded{}, err
	}
	return nativeResponseDecoded{Response: response, Facts: facts}, nil
}

func (c rustNativeResponseCodec) Encode(decoded nativeResponseDecoded) ([]byte, error) {
	events, err := rustNativeResponseEvents(c.upstream, decoded)
	if err != nil {
		return nil, err
	}
	out, err := decisions.EncodeResponseEventsWithToolNames(c.client, events, c.toolNames)
	if err != nil {
		return nil, err
	}
	c.observe.notify(nativeResponseRustEncodeOperation, c.upstream, c.client)
	return out, nil
}

func (rustNativeResponseCodec) Release() {}

// AllowsGoErrorClassification keeps the shared relay from parsing raw bytes
// after this backend rejects a body. The Rust decoder returns only a typed
// issue, so a candidate attempt fails closed with no failure classification
// rather than reusing the Go oracle's parse and claiming error parity.
func (rustNativeResponseCodec) AllowsGoErrorClassification() bool { return false }

// rustNativeResponse translates the Rust-owned event revision into the shared
// Go response shape used by the existing restoration and carry policy. Source
// IDs, order, phases, signatures, opaque reasoning and exact tool argument forms
// are retained; the adapter does not regenerate any source identity. The Rust
// encoder generates target envelope and item identities where Go generates
// them, in the same prefix and 24-hex-digit shape.
func rustNativeResponse(source protocol.ID, events decisions.ResponseEvents) (*protocol.Response, error) {
	response := &protocol.Response{
		ID:                   events.Facts.ID,
		Model:                events.Facts.Model,
		Finish:               rustNativeProtocolFinish(events.Facts.Finish),
		StopSequence:         events.Facts.StopSequence,
		Usage:                rustNativeProtocolUsage(events.Facts.Usage),
		InputTransformations: make([]string, 0, len(events.Facts.InputTransformations)),
	}
	for _, transformation := range events.Facts.InputTransformations {
		value, ok := rustNativeTransformationString(transformation)
		if !ok {
			return nil, errRustNativeTransformation
		}
		response.InputTransformations = append(response.InputTransformations, value)
	}
	if len(response.InputTransformations) == 0 {
		response.InputTransformations = nil
	}
	response.Parts = make([]protocol.Part, 0, len(events.Parts))
	for _, part := range events.Parts {
		converted, err := rustNativeProtocolPart(part)
		if err != nil {
			return nil, err
		}
		response.Parts = append(response.Parts, converted)
	}
	return response, nil
}

// rustNativeResponseFacts carries only the observations this backend proved.
// Rust reports original usage counters and a finite usage validity bit, so the
// Go projection below is exact for the fields usage.NormalizeNative reads.
// Rust exposes only the model string, not Go's Invalid flag, so the adapter
// applies the same typed string bounds without re-reading the body. A validated
// body proves the production ordinary candidate recovery coverage; no vendor
// rule exists to add a credential or quota scope.
func rustNativeResponseFacts(source, client protocol.ID, events decisions.ResponseEvents) (nativeResponseFacts, error) {
	facts := nativeResponseFacts{
		ModelObserved: true,
		Model:         rustNativeModelObservation(events.Facts.Model),
		UsageObserved: true,
		Usage:         rustNativeUsageObservation(events.Facts.Usage),
		Recovery:      upstream.VerifiedSuccessEvidence(),
		Recovered:     true,
	}
	if events.RawResponses.Present && source != protocol.OpenAIResponses {
		return nativeResponseFacts{}, errRustNativeBypass
	}
	// The seam contract keeps the cleaned body only for the same-protocol
	// Responses relay. A cross-protocol encode never reuses source bytes.
	if source == protocol.OpenAIResponses && client == protocol.OpenAIResponses && events.RawResponses.Present {
		if events.RawResponses.HasCleanedBody {
			if len(events.RawResponses.CleanedBody) == 0 {
				return nativeResponseFacts{}, errRustNativeBypass
			}
			facts.CleanedResponses = append(json.RawMessage(nil), events.RawResponses.CleanedBody...)
		}
	}
	return facts, nil
}

func rustNativeModelObservation(model string) responsemodel.Observation {
	if model == "" {
		return responsemodel.Observation{}
	}
	if len(model) > responsemodel.MaxModelBytes || strings.TrimSpace(model) != model {
		return responsemodel.Observation{Invalid: true}
	}
	for i := range model {
		if model[i] < 0x20 || model[i] > 0x7e {
			return responsemodel.Observation{Invalid: true}
		}
	}
	return responsemodel.Observation{ReturnedModel: model}
}

// rustNativeUsageObservation mirrors usage.NormalizeNative's typed projection
// over the counters Rust already normalized. An invalid report clears every
// count; a missing or empty report is not zero.
func rustNativeUsageObservation(report decisions.ResponseUsage) usage.Observation {
	if report.Invalid {
		return usage.Observation{State: usage.UsageInvalid}
	}
	u := usage.Usage{
		PromptTokens:    rustNativeCount(report.Input),
		CachedTokens:    rustNativeCount(report.Cached),
		OutputTokens:    rustNativeCount(report.Output),
		ReasoningTokens: rustNativeCount(report.Reasoning),
	}
	if u.PromptTokens == nil && u.CachedTokens == nil && u.OutputTokens == nil {
		return usage.Observation{Usage: u, State: usage.UsageMissing}
	}
	if u.PromptTokens != nil && u.CachedTokens != nil && *u.CachedTokens > *u.PromptTokens {
		return usage.Observation{State: usage.UsageInvalid}
	}
	if u.PromptTokens != nil && u.CachedTokens != nil && u.OutputTokens != nil {
		return usage.Observation{Usage: u, State: usage.UsageComplete}
	}
	return usage.Observation{Usage: u, State: usage.UsagePartial}
}

func rustNativeProtocolUsage(report decisions.ResponseUsage) protocol.Usage {
	return protocol.Usage{
		InputTokens:      rustNativeCount(report.Input),
		CachedTokens:     rustNativeCount(report.Cached),
		CacheWriteTokens: rustNativeCount(report.CacheWrite),
		OutputTokens:     rustNativeCount(report.Output),
		ReasoningTokens:  rustNativeCount(report.Reasoning),
	}
}

// rustNativeCount copies one counter. The Rust envelope wrapper already
// narrowed each u64 to the same bounded int64 Go uses, so the adapter never
// performs an unchecked numeric conversion.
func rustNativeCount(value *int64) *int64 {
	if value == nil {
		return nil
	}
	converted := *value
	return &converted
}

func rustNativeProtocolFinish(finish decisions.ResponseFinishReason) protocol.Finish {
	switch finish {
	case decisions.ResponseFinishStop:
		return protocol.FinishStop
	case decisions.ResponseFinishLength:
		return protocol.FinishLength
	case decisions.ResponseFinishToolCalls:
		return protocol.FinishToolCalls
	case decisions.ResponseFinishContentFilter:
		return protocol.FinishContentFilter
	case decisions.ResponseFinishRefusal:
		return protocol.FinishRefusal
	default:
		return ""
	}
}

func rustNativeDecisionFinish(finish protocol.Finish) (decisions.ResponseFinishReason, error) {
	switch finish {
	case protocol.FinishStop:
		return decisions.ResponseFinishStop, nil
	case protocol.FinishLength:
		return decisions.ResponseFinishLength, nil
	case protocol.FinishToolCalls:
		return decisions.ResponseFinishToolCalls, nil
	case protocol.FinishContentFilter:
		return decisions.ResponseFinishContentFilter, nil
	case protocol.FinishRefusal:
		return decisions.ResponseFinishRefusal, nil
	default:
		return 0, errRustNativeFinish
	}
}

func rustNativeTransformationString(transformation decisions.ResponseInputTransformation) (string, bool) {
	switch transformation {
	case decisions.ResponseInputTransformationOrganizationMismatch:
		return "organization_mismatch", true
	case decisions.ResponseInputTransformationEndUserMismatch:
		return "end_user_mismatch", true
	case decisions.ResponseInputTransformationModelMismatch:
		return "model_mismatch", true
	case decisions.ResponseInputTransformationPrefixMismatch:
		return "prefix_mismatch", true
	case decisions.ResponseInputTransformationTurnBoundary:
		return "turn_boundary", true
	case decisions.ResponseInputTransformationUnknown:
		return "unknown", true
	default:
		return "", false
	}
}

func rustNativeTransformation(value string) (decisions.ResponseInputTransformation, error) {
	switch value {
	case "organization_mismatch":
		return decisions.ResponseInputTransformationOrganizationMismatch, nil
	case "end_user_mismatch":
		return decisions.ResponseInputTransformationEndUserMismatch, nil
	case "model_mismatch":
		return decisions.ResponseInputTransformationModelMismatch, nil
	case "prefix_mismatch":
		return decisions.ResponseInputTransformationPrefixMismatch, nil
	case "turn_boundary":
		return decisions.ResponseInputTransformationTurnBoundary, nil
	case "unknown":
		return decisions.ResponseInputTransformationUnknown, nil
	default:
		return 0, errRustNativeTransformation
	}
}

func rustNativeProtocolPart(part decisions.ResponsePart) (protocol.Part, error) {
	out := protocol.Part{
		ID:        part.ID,
		Signature: part.Signature,
		Opaque:    part.Opaque,
	}
	if part.Origin.Present {
		out.Origin = part.Origin.Protocol
	}
	switch part.Kind {
	case decisions.ResponsePartText:
		out.Kind = protocol.PartText
		out.Text = part.Text
		phase, hasPhase, phaseNull, err := rustNativeProtocolPhase(part.Phase)
		if err != nil {
			return protocol.Part{}, err
		}
		out.Phase, out.HasPhase, out.PhaseNull = phase, hasPhase, phaseNull
	case decisions.ResponsePartThinking:
		if part.Phase.State != decisions.ResponsePhaseAbsent {
			return protocol.Part{}, errRustNativePhase
		}
		out.Kind = protocol.PartThinking
		out.Text = part.Text
	case decisions.ResponsePartToolCall:
		if part.Phase.State != decisions.ResponsePhaseAbsent {
			return protocol.Part{}, errRustNativePhase
		}
		out.Kind = protocol.PartToolCall
		out.Name = part.Name
		out.Namespace = part.Namespace
		if part.Arguments.HasText {
			out.ArgsText = part.Arguments.Text
		}
		if part.Arguments.HasJSON {
			out.Args = append(json.RawMessage(nil), part.Arguments.JSON...)
		}
	case decisions.ResponsePartImage:
		if part.Phase.State != decisions.ResponsePhaseAbsent {
			return protocol.Part{}, errRustNativePhase
		}
		out.Kind = protocol.PartImage
		out.Data = part.Text
		out.URL = part.ID
		out.MediaType = part.Name
	default:
		return protocol.Part{}, errRustNativePart
	}
	return out, nil
}

func rustNativeProtocolPhase(phase decisions.ResponsePhase) (value string, present, null bool, err error) {
	switch phase.State {
	case decisions.ResponsePhaseAbsent:
		return "", false, false, nil
	case decisions.ResponsePhaseNull:
		return "", true, true, nil
	case decisions.ResponsePhaseValue:
		return phase.Value, true, false, nil
	default:
		return "", false, false, errRustNativePhase
	}
}

func rustNativeDecisionPhase(part protocol.Part) decisions.ResponsePhase {
	switch {
	case !part.HasPhase:
		return decisions.ResponsePhase{State: decisions.ResponsePhaseAbsent}
	case part.PhaseNull:
		return decisions.ResponsePhase{State: decisions.ResponsePhaseNull}
	default:
		return decisions.ResponsePhase{State: decisions.ResponsePhaseValue, Value: part.Phase}
	}
}

// rustNativeResponseEvents adapts the restored or carry-adjusted Go response
// back into one owned event revision. Only part payloads may have changed; the
// source facts stay the validated observations from Decode.
func rustNativeResponseEvents(source protocol.ID, decoded nativeResponseDecoded) (decisions.ResponseEvents, error) {
	response := decoded.Response
	if response == nil {
		return decisions.ResponseEvents{}, errRustNativePart
	}
	finish, err := rustNativeDecisionFinish(response.Finish)
	if err != nil {
		return decisions.ResponseEvents{}, err
	}
	events := decisions.ResponseEvents{
		Facts: decisions.ResponseFacts{
			Source:          source,
			ID:              response.ID,
			Model:           response.Model,
			Finish:          finish,
			StopSequence:    response.StopSequence,
			HasStopSequence: response.StopSequence != "",
			Usage: decisions.ResponseUsage{
				Input:      rustNativeCount(response.Usage.InputTokens),
				Cached:     rustNativeCount(response.Usage.CachedTokens),
				CacheWrite: rustNativeCount(response.Usage.CacheWriteTokens),
				Output:     rustNativeCount(response.Usage.OutputTokens),
				Reasoning:  rustNativeCount(response.Usage.ReasoningTokens),
				Present:    response.Usage.Known(),
			},
		},
		Parts: make([]decisions.ResponsePart, 0, len(response.Parts)),
	}
	for _, transformation := range response.InputTransformations {
		converted, err := rustNativeTransformation(transformation)
		if err != nil {
			return decisions.ResponseEvents{}, err
		}
		events.Facts.InputTransformations = append(events.Facts.InputTransformations, converted)
	}
	for index, part := range response.Parts {
		converted, err := rustNativeDecisionPart(part, uint64(index))
		if err != nil {
			return decisions.ResponseEvents{}, err
		}
		events.Parts = append(events.Parts, converted)
	}
	if source == protocol.OpenAIResponses && decoded.Facts.CleanedResponses != nil {
		events.RawResponses = decisions.ResponseBypass{
			Present:        true,
			CleanedBody:    append([]byte(nil), decoded.Facts.CleanedResponses...),
			HasCleanedBody: true,
		}
	}
	return events, nil
}

func rustNativeDecisionPart(part protocol.Part, index uint64) (decisions.ResponsePart, error) {
	out := decisions.ResponsePart{
		Index:     index,
		ID:        part.ID,
		Signature: part.Signature,
		Opaque:    part.Opaque,
	}
	if part.Origin != "" {
		out.Origin = decisions.ResponseOrigin{Present: true, Protocol: part.Origin}
	}
	switch part.Kind {
	case protocol.PartText:
		out.Kind = decisions.ResponsePartText
		out.Text = part.Text
		out.Phase = rustNativeDecisionPhase(part)
	case protocol.PartThinking:
		if part.HasPhase {
			return decisions.ResponsePart{}, errRustNativePhase
		}
		out.Kind = decisions.ResponsePartThinking
		out.Text = part.Text
	case protocol.PartToolCall:
		if part.HasPhase {
			return decisions.ResponsePart{}, errRustNativePhase
		}
		out.Kind = decisions.ResponsePartToolCall
		out.Name = part.Name
		out.Namespace = part.Namespace
		if part.ArgsText != "" {
			out.Arguments.Text = part.ArgsText
			out.Arguments.HasText = true
		}
		if part.Args != nil {
			out.Arguments.JSON = string(part.Args)
			out.Arguments.HasJSON = true
		}
	case protocol.PartImage:
		if part.HasPhase {
			return decisions.ResponsePart{}, errRustNativePhase
		}
		out.Kind = decisions.ResponsePartImage
		out.Text = part.Data
		out.ID = part.URL
		out.Name = part.MediaType
	default:
		return decisions.ResponsePart{}, errRustNativePart
	}
	return out, nil
}

// The ordinary factory selects the Rust backend; the Go adapter remains the
// raw Responses bypass validator. These assertions also cover the seam and
// fail compilation if either adapter misses the contract.
var _ nativeResponseCodec = rustNativeResponseCodec{}
var _ nativeResponseCodec = goNativeResponseCodec{}
