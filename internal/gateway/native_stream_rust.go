package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"sluice/internal/decisions"
	"sluice/internal/protocol"
	"sluice/internal/responsemodel"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

// rustNativeStreamCodec is the candidate stream backend backed by the linked
// Rust coupled event codec. It is never selected by the default factory: tests
// inject it through the seam, and production streaming remains Go for the
// follow-up cutover. The shared nativeStream policy still owns
// answer timing, thinking, carry, privacy restoration, provisional/commit
// rules, the client encoder surface and every write.
//
// The adapter consumes only typed decisions.EventDecodeResult records and
// facts. It never parses the source stream as JSON: the Rust decoder owns that
// strict parse and its bounded validation. The local in-stream fail frame is
// still the Go client encoder, because this pilot has no Rust fail operation.
//
// Supported shape: the Chat/Messages cross pairs. Other pairs could be decoded
// by the linked handle, but their typed facts do not carry input
// transformations, Responses phases or Gemini provenance, so this adapter
// refuses them instead of silently treating missing facts as equivalent. The
// explicit trial build keeps the Go codec for those pairs and for carry
// requests, because this pilot cannot encode a filtered record.
//
// Known gaps that are not claimed as parity:
//   - the coupled event decoder rejects a malformed usage counter before the
//     typed invalid-usage fact is produced;
//   - only the fixed upstream-failed issue is mapped; other typed issues have no
//     Go-specific status/error classification;
//   - no raw error frame, finite failure class, fallback/cooldown evidence or
//     vendor-rule credential recovery is available;
//   - the in-stream fail frame is the local Go encoder, not a Rust operation.
type rustNativeStreamCodec struct {
	upstream   protocol.ID
	client     protocol.ID
	model      string
	responseID string
	classifier upstream.FailureClassifier
	observe    nativeRustObserver

	stream  *decisions.EventStream
	pending []rustNativeStreamPending
	events  map[uint64]protocol.Event
	out     []byte

	// The target encoder needs the client-visible model at construction, before
	// the first source frame is decoded. Start with the supplied model (usually
	// empty), hold the decoded prefix until the first Start record, and replay
	// it once on a handle built with the model that Start actually declared.
	learning       bool
	learnPrefix    []byte
	held           []decisions.EventDecodeResult
	decodeNotified bool
	encodeNotified bool
}

type rustNativeStreamPending struct {
	index uint64
	kind  protocol.EventKind
}

const (
	nativeStreamRustDecodeOperation = "stream-events-decode"
	nativeStreamRustEncodeOperation = "stream-events-encode"

	// A shared protocol must establish EventStart before it produces content.
	// The prefix bound only guards a malicious or broken source that would
	// otherwise retain bytes indefinitely before that Start.
	rustNativeStreamMaxSteps    = 1 << 20
	rustNativeStreamLearnFrames = 256
	rustNativeStreamLearnBytes  = 4 * MaxSSEEventBytes
)

var (
	errRustNativeStreamPair          = errors.New("rust stream events: pair is not in the pilot Chat/Messages cross")
	errRustNativeStreamClosed        = errors.New("rust stream events: handle is closed")
	errRustNativeStreamLearningBound = errors.New("rust stream events: no Start record within the bounded learning prefix")
	errRustNativeStreamStartModel    = errors.New("rust stream events: Start model is inconsistent with the typed model facts")
	errRustNativeStreamBranch        = errors.New("rust stream events: answer branch is outside its contract")
	errRustNativeStreamReasoning     = errors.New("rust stream events: terminal reasoning origin is not representable")
	errRustNativeStreamRecord        = errors.New("rust stream events: unknown record kind")
	errRustNativeStreamFinish        = errors.New("rust stream events: finish reason is not representable")
	errRustNativeStreamRewrite       = errors.New("rust stream events: event kind cannot be materialized")
)

// rustNativeStreamPairSupported keeps the pilot honest about the facts this
// adapter can consume. Chat/Messages carries no Responses phase or input
// transformation, and no Gemini provenance/signature semantics.
func rustNativeStreamPairSupported(upstreamID, clientID protocol.ID) bool {
	return (upstreamID == protocol.OpenAIChat && clientID == protocol.AnthropicMessages) ||
		(upstreamID == protocol.AnthropicMessages && clientID == protocol.OpenAIChat)
}

func (c *rustNativeStreamCodec) NewDecoder() (nativeStreamDecoder, error) {
	if c.stream != nil {
		return nil, errors.New("rust stream events: decoder created twice")
	}
	if !rustNativeStreamPairSupported(c.upstream, c.client) {
		return nil, errRustNativeStreamPair
	}
	stream, err := decisions.NewEventStream(c.upstream, c.client, c.model, c.responseID)
	if err != nil {
		return nil, err
	}
	c.stream = stream
	c.events = make(map[uint64]protocol.Event)
	c.learning = true
	return c, nil
}

func (c *rustNativeStreamCodec) NewEncoder() (nativeStreamEncoder, error) {
	if c.stream == nil {
		return nil, errors.New("rust stream events: encoder created before decoder")
	}
	if !rustNativeStreamPairSupported(c.upstream, c.client) {
		return nil, errRustNativeStreamPair
	}
	return c, nil
}

func (c *rustNativeStreamCodec) Release() {
	if c.stream != nil {
		c.stream.Close()
		c.stream = nil
	}
	c.pending = nil
	c.events = nil
	c.learnPrefix = nil
	c.held = nil
}

// UpstreamErrorFrame reports that this backend keeps no raw source JSON. A
// decoder-validated upstream failure is a typed issue only, so the shared relay
// must not scan a raw frame or claim the Go finite classification.
func (c *rustNativeStreamCodec) UpstreamErrorFrame() json.RawMessage { return nil }

func (c *rustNativeStreamCodec) Feed(chunk []byte) ([]nativeStreamFrame, error) {
	return c.decode(chunk, false)
}

func (c *rustNativeStreamCodec) Close() ([]nativeStreamFrame, error) {
	return c.decode(nil, true)
}

// decode drains every complete source frame this call can produce. While the
// Start record is still unknown, decoded frames are held and the whole prefix
// is replayed on a handle built with the observed model, so the target encoder
// uses exactly the model the Go baseline would carry into EventStart.
func (c *rustNativeStreamCodec) decode(input []byte, eof bool) ([]nativeStreamFrame, error) {
	if c.stream == nil {
		return nil, errRustNativeStreamClosed
	}
	if c.learning {
		if len(c.learnPrefix)+len(input) > rustNativeStreamLearnBytes {
			return nil, errRustNativeStreamLearningBound
		}
		c.learnPrefix = append(c.learnPrefix, input...)
	}
	results, ended, err := c.decodeResults(input, eof)
	if !c.learning {
		frames, takeErr := c.takeResults(results)
		if takeErr != nil {
			return frames, takeErr
		}
		return frames, err
	}

	if start := rustNativeStreamStartIndex(results); start >= 0 {
		learned := results[start].ObservedModel
		if learned != c.model {
			frames, replayErr := c.replay(learned, eof)
			c.learning = false
			c.learnPrefix = nil
			c.held = nil
			if replayErr != nil {
				return frames, replayErr
			}
			return frames, nil
		}
		frames, takeErr := c.takeResults(append(c.held, results...))
		c.learning = false
		c.learnPrefix = nil
		c.held = nil
		if takeErr != nil {
			return frames, takeErr
		}
		return frames, err
	}

	c.held = append(c.held, results...)
	if len(c.held) > rustNativeStreamLearnFrames {
		return nil, errRustNativeStreamLearningBound
	}
	if err != nil || ended {
		// No Start will arrive. Release the valid prefix with the model we have
		// (normally empty) and let the shared encoder report the missing start
		// through its ordinary truncated/encode path.
		frames, takeErr := c.takeResults(c.held)
		c.learning = false
		c.learnPrefix = nil
		c.held = nil
		if takeErr != nil {
			return frames, takeErr
		}
		return frames, err
	}
	return nil, nil
}

// replay discards the speculative handle and rebuilds it with the model the
// first Start frame declared. All bytes fed before that frame are replayed in
// one bounded chunk so source-frame order and the original EOF flag stay exact.
func (c *rustNativeStreamCodec) replay(model string, eof bool) ([]nativeStreamFrame, error) {
	c.stream.Close()
	c.pending = nil
	c.events = make(map[uint64]protocol.Event)
	c.out = nil
	stream, err := decisions.NewEventStream(c.upstream, c.client, model, c.responseID)
	if err != nil {
		c.stream = nil
		return nil, err
	}
	c.stream = stream
	c.model = model
	results, _, err := c.decodeResults(c.learnPrefix, eof)
	frames, takeErr := c.takeResults(results)
	if takeErr != nil {
		return frames, takeErr
	}
	return frames, err
}

// decodeResults calls the Rust decode operation until it needs input, ends or
// fails. Frames returned alongside an error are retained so the shared relay
// can deliver the valid prefix before acting on the failure.
func (c *rustNativeStreamCodec) decodeResults(input []byte, eof bool) ([]decisions.EventDecodeResult, bool, error) {
	results := make([]decisions.EventDecodeResult, 0, 1)
	first := true
	for step := 0; step < rustNativeStreamMaxSteps; step++ {
		var chunk []byte
		if first {
			chunk = input
		}
		result, err := c.stream.DecodeNext(chunk, eof)
		if !c.decodeNotified {
			c.decodeNotified = true
			c.observe.notify(nativeStreamRustDecodeOperation, c.upstream, c.client)
		}
		if err != nil {
			return results, false, rustNativeStreamError(err)
		}
		if first {
			if result.Consumed != len(input) {
				return results, false, fmt.Errorf("rust stream events: consumed %d of %d chunk bytes", result.Consumed, len(input))
			}
			first = false
		} else if result.Consumed != 0 {
			return results, false, fmt.Errorf("rust stream events: consumed %d queued bytes", result.Consumed)
		}
		switch result.Status {
		case decisions.EventDecodeFrame:
			results = append(results, result)
		case decisions.EventDecodeNeedInput:
			if eof {
				return results, false, errors.New("rust stream events: requested input after EOF")
			}
			return results, false, nil
		case decisions.EventDecodeEnd:
			if !eof {
				return results, false, errors.New("rust stream events: clean end before transport EOF")
			}
			return results, true, nil
		default:
			return results, false, fmt.Errorf("rust stream events: unknown decode status %d", result.Status)
		}
	}
	return results, false, errors.New("rust stream events: decode drain exceeded its bound")
}

func rustNativeStreamStartIndex(results []decisions.EventDecodeResult) int {
	for index, result := range results {
		for _, record := range result.Records {
			if record.Kind == decisions.EventStart {
				return index
			}
		}
	}
	return -1
}

func (c *rustNativeStreamCodec) takeResults(results []decisions.EventDecodeResult) ([]nativeStreamFrame, error) {
	if len(results) == 0 {
		return nil, nil
	}
	frames := make([]nativeStreamFrame, 0, len(results))
	for _, result := range results {
		frame, err := c.takeFrame(result)
		if err != nil {
			return frames, err
		}
		frames = append(frames, frame)
	}
	return frames, nil
}

func (c *rustNativeStreamCodec) takeFrame(result decisions.EventDecodeResult) (nativeStreamFrame, error) {
	frame := nativeStreamFrame{Terminal: result.SourceTerminal}
	branches := make([]int, 0, len(result.Records))
	for _, record := range result.Records {
		event, semantic, err := rustNativeStreamEvent(record, result.ObservedModel)
		if err != nil {
			return nativeStreamFrame{}, err
		}
		pending := rustNativeStreamPending{index: record.Index}
		if semantic {
			pending.kind = event.Kind
			frame.Events = append(frame.Events, event)
			c.events[record.Index] = event
			branch := -1
			if event.Kind == protocol.EventText && event.Text != "" {
				if !result.Facts.HasAnswerBranch {
					branch = -1
				} else if result.Facts.AnswerBranch < 0 {
					return nativeStreamFrame{}, errRustNativeStreamBranch
				} else {
					branch = int(result.Facts.AnswerBranch)
				}
			}
			branches = append(branches, branch)
		}
		c.pending = append(c.pending, pending)
	}
	facts, err := rustNativeStreamFrameFacts(result.Facts, branches, c.classifier)
	if err != nil {
		return nativeStreamFrame{}, err
	}
	frame.Facts = facts
	if result.ObservedModel != "" && !frame.Facts.ModelObserved {
		return nativeStreamFrame{}, errRustNativeStreamStartModel
	}
	return frame, nil
}

// rustNativeStreamFrameFacts maps only the typed facts the Rust parser proved.
// It never performs a second source parse and never fills a channel the Rust
// fact did not establish.
func rustNativeStreamFrameFacts(
	source decisions.EventFrameFacts,
	branches []int,
	classifier upstream.FailureClassifier,
) (nativeStreamFrameFacts, error) {
	facts := nativeStreamFrameFacts{
		AnswerBranches: branches,
		DroppedTool:    source.DroppedTool,
		Recovered:      source.Recovered,
	}
	if source.Model.Observed {
		facts.ModelObserved = true
		facts.Model = responsemodel.Observation{
			ReturnedModel: source.Model.Model,
			Invalid:       source.Model.Invalid,
		}
	}
	if source.Usage.Observed {
		observation, err := rustNativeStreamUsage(source.Usage)
		if err != nil {
			return nativeStreamFrameFacts{}, err
		}
		facts.UsageObserved = true
		facts.Usage = observation
	}
	if source.Recovered {
		// Rust proves the verified-success fact but not the classifier's vendor
		// rule overlay or finite class mask. The ordinary candidate coverage is
		// still caller policy and is safe to record; credential recovery from a
		// vendor rule remains unclaimed.
		facts.Recovery = classifier.SuccessEvidence(nil)
	}
	for _, item := range source.TerminalReasoning {
		if item.Origin != protocol.OpenAIResponses {
			return nativeStreamFrameFacts{}, errRustNativeStreamReasoning
		}
		facts.TerminalReasoning = append(facts.TerminalReasoning, nativeTerminalReasoning{
			ID:               item.ID,
			ItemIndex:        int(item.ItemIndex),
			EncryptedContent: item.EncryptedContent,
		})
	}
	return facts, nil
}

// rustNativeStreamUsage trusts the normalized state the Rust boundary already
// validated against the exact raw counter tokens. Invalid clears every count;
// missing is not zero; a lone reasoning count keeps the legacy missing state
// with its known value.
func rustNativeStreamUsage(source decisions.EventUsageObservation) (usage.Observation, error) {
	observation := usage.Observation{
		Usage: usage.Usage{
			PromptTokens:    source.Input,
			CachedTokens:    source.CachedRead,
			OutputTokens:    source.Output,
			ReasoningTokens: source.Reasoning,
		},
	}
	switch source.State {
	case decisions.EventUsageMissing:
		observation.State = usage.UsageMissing
	case decisions.EventUsagePartial:
		observation.State = usage.UsagePartial
	case decisions.EventUsageComplete:
		observation.State = usage.UsageComplete
	case decisions.EventUsageInvalid:
		return usage.Observation{State: usage.UsageInvalid}, nil
	default:
		return usage.Observation{}, fmt.Errorf("rust stream events: unknown usage state %d", source.State)
	}
	if observation.State != usage.UsageInvalid {
		u := observation.Usage
		if u.CachedTokens != nil && u.PromptTokens != nil && *u.CachedTokens > *u.PromptTokens {
			return usage.Observation{}, fmt.Errorf("rust stream events: inconsistent cached usage")
		}
	}
	return observation, nil
}

func rustNativeStreamEvent(record decisions.EventRecord, model string) (protocol.Event, bool, error) {
	switch record.Kind {
	case decisions.EventStart:
		return protocol.Event{Kind: protocol.EventStart, Model: model}, true, nil
	case decisions.EventBlockStart, decisions.EventBlockEnd:
		return protocol.Event{}, false, nil
	case decisions.EventText:
		return protocol.Event{Kind: protocol.EventText, ItemIndex: int(record.Block), Text: record.Text, Signature: record.Signature}, true, nil
	case decisions.EventThinking:
		return protocol.Event{Kind: protocol.EventThinking, ItemIndex: int(record.Block), Text: record.Text}, true, nil
	case decisions.EventSignature:
		return protocol.Event{Kind: protocol.EventSignature, ItemIndex: int(record.Block), Signature: record.Signature}, true, nil
	case decisions.EventOpaque:
		return protocol.Event{Kind: protocol.EventOpaque, ItemIndex: int(record.Block), Text: record.Text}, true, nil
	case decisions.EventImage:
		return protocol.Event{
			Kind:           protocol.EventImage,
			ItemIndex:      int(record.Block),
			ImageData:      record.ImageData,
			ImageURL:       record.ImageURL,
			ImageMediaType: record.ImageMediaType,
		}, true, nil
	case decisions.EventToolStart:
		return protocol.Event{Kind: protocol.EventToolStart, Index: int(record.ToolIndex), ID: record.ID, Name: record.Name, Signature: record.Signature}, true, nil
	case decisions.EventToolArgs:
		return protocol.Event{Kind: protocol.EventToolArgs, Index: int(record.ToolIndex), ItemIndex: int(record.Block), Text: record.Text}, true, nil
	case decisions.EventUsageEvent:
		return protocol.Event{Kind: protocol.EventUsage, Usage: protocol.Usage{
			InputTokens:      record.Usage.Input,
			CachedTokens:     record.Usage.CachedRead,
			CacheWriteTokens: record.Usage.CacheWrite,
			OutputTokens:     record.Usage.Output,
			ReasoningTokens:  record.Usage.Reasoning,
		}}, true, nil
	case decisions.EventFinish:
		finish, err := rustNativeStreamFinish(record.Finish)
		if err != nil {
			return protocol.Event{}, false, err
		}
		return protocol.Event{Kind: protocol.EventFinish, Finish: finish, StopSequence: record.StopSequence}, true, nil
	default:
		return protocol.Event{}, false, fmt.Errorf("%w %d", errRustNativeStreamRecord, record.Kind)
	}
}

func rustNativeStreamFinish(finish decisions.EventFinishReason) (protocol.Finish, error) {
	switch finish {
	case decisions.EventFinishStop:
		return protocol.FinishStop, nil
	case decisions.EventFinishLength:
		return protocol.FinishLength, nil
	case decisions.EventFinishToolCalls:
		return protocol.FinishToolCalls, nil
	case decisions.EventFinishContentFilter:
		return protocol.FinishContentFilter, nil
	case decisions.EventFinishRefusal:
		return protocol.FinishRefusal, nil
	default:
		return "", fmt.Errorf("%w %d", errRustNativeStreamFinish, finish)
	}
}

func (c *rustNativeStreamCodec) Encode(event protocol.Event) ([]byte, error) {
	if c.stream == nil {
		return nil, errRustNativeStreamClosed
	}
	c.out = c.out[:0]
	for {
		if len(c.pending) == 0 {
			return nil, fmt.Errorf("rust stream events: no decoded record for event %d", event.Kind)
		}
		step := c.pending[0]
		c.pending = c.pending[1:]
		var materialized *decisions.EventRecord
		if step.kind != 0 {
			if step.kind != event.Kind {
				return nil, fmt.Errorf("rust stream events: event %d reached record for %d", event.Kind, step.kind)
			}
			original, ok := c.events[step.index]
			if !ok {
				return nil, fmt.Errorf("rust stream events: no retained event for record %d", step.index)
			}
			if !reflect.DeepEqual(original, event) {
				rewrite, err := rustNativeStreamRewrite(original, event)
				if err != nil {
					return nil, err
				}
				materialized = &rewrite
			}
		}
		result, err := c.stream.EncodeOne(step.index, materialized)
		if err != nil {
			return nil, rustNativeStreamError(err)
		}
		if !c.encodeNotified {
			c.encodeNotified = true
			c.observe.notify(nativeStreamRustEncodeOperation, c.upstream, c.client)
		}
		if result.Terminal {
			return nil, errors.New("rust stream events: terminal escaped before EndOutput")
		}
		for _, frame := range result.Frames {
			c.out = append(c.out, frame...)
		}
		if step.kind == 0 {
			continue
		}
		return c.out, nil
	}
}

func (c *rustNativeStreamCodec) End() ([]byte, error) {
	if c.stream == nil {
		return nil, errRustNativeStreamClosed
	}
	if c.learning {
		return nil, errRustNativeStreamClosed
	}
	defer c.Release()
	c.out = c.out[:0]
	for len(c.pending) > 0 {
		step := c.pending[0]
		c.pending = c.pending[1:]
		if step.kind != 0 {
			return nil, fmt.Errorf("rust stream events: unencoded event %d remains at end", step.kind)
		}
		result, err := c.stream.EncodeOne(step.index, nil)
		if err != nil {
			return nil, rustNativeStreamError(err)
		}
		if !c.encodeNotified {
			c.encodeNotified = true
			c.observe.notify(nativeStreamRustEncodeOperation, c.upstream, c.client)
		}
		if result.Terminal {
			return nil, errors.New("rust stream events: terminal escaped before EndOutput")
		}
		for _, frame := range result.Frames {
			c.out = append(c.out, frame...)
		}
	}
	result, err := c.stream.EndOutput()
	if err != nil {
		return nil, rustNativeStreamError(err)
	}
	if !result.Terminal {
		return nil, errors.New("rust stream events: EndOutput did not report a terminal")
	}
	if !c.encodeNotified {
		c.encodeNotified = true
		c.observe.notify(nativeStreamRustEncodeOperation, c.upstream, c.client)
	}
	for _, frame := range result.Frames {
		c.out = append(c.out, frame...)
	}
	return c.out, nil
}

// Fail still uses the local Go target encoder: this pilot has no Rust fail
// operation, and the error frame carries only local policy, never source
// bytes. The caller must not read that as Rust fail-frame parity.
func (c *rustNativeStreamCodec) Fail(info protocol.ErrorInfo) []byte {
	encoder, err := protocol.NewEncoder(c.client)
	if err != nil {
		return nil
	}
	return encoder.Fail(info)
}

// rustNativeStreamRewrite materializes only a same-shape content rewrite. Typed
// records the event path may not rewrite are refused rather than guessed.
func rustNativeStreamRewrite(original, event protocol.Event) (decisions.EventRecord, error) {
	switch event.Kind {
	case protocol.EventText:
		return decisions.EventRecord{Kind: decisions.EventText, Block: uint64(original.ItemIndex), Text: event.Text}, nil
	case protocol.EventThinking:
		return decisions.EventRecord{Kind: decisions.EventThinking, Block: uint64(original.ItemIndex), Text: event.Text}, nil
	case protocol.EventToolArgs:
		return decisions.EventRecord{Kind: decisions.EventToolArgs, Block: uint64(original.ItemIndex), ToolIndex: uint64(original.Index), Text: event.Text}, nil
	default:
		return decisions.EventRecord{}, fmt.Errorf("%w %d", errRustNativeStreamRewrite, event.Kind)
	}
}

// rustNativeStreamError maps only the fixed upstream-failure issue to the Go
// protocol identity the shared relay already recognizes. Every other typed
// issue stays typed and is not claimed as full error parity.
func rustNativeStreamError(err error) error {
	var codecErr *decisions.EventCodecError
	if errors.As(err, &codecErr) && codecErr.Issue == decisions.EventCodecUpstreamFailed {
		return &protocol.Error{Code: protocol.CodeUpstreamFailed, Detail: fmt.Sprintf("event codec upstream failure %d", codecErr.Detail)}
	}
	return err
}

var _ nativeStreamCodec = (*rustNativeStreamCodec)(nil)
