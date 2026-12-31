package gateway

import (
	"encoding/json"

	"sluice/internal/protocol"
	"sluice/internal/responsemodel"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

// nativeStreamCodec is the replaceable decoder/encoder boundary for one native
// stream relay. The Go protocol decoder/encoder remains the production backend
// while the stream cutover is a follow-up; tests may select the Rust event
// backend through the seam. The trial build tag installs no stream selection.
// The raw Responses bypass does not consult this seam because it must forward
// the exact upstream wire.
type nativeStreamCodec interface {
	NewDecoder() (nativeStreamDecoder, error)
	NewEncoder() (nativeStreamEncoder, error)
	// Release releases any single-owner backend handle after decoder and
	// encoder use has ended. It is safe to call more than once.
	Release()
}

// nativeStreamDecoder mirrors protocol.Decoder's bounded incremental interface.
// A frame carries ordered events, the source terminal fact and the typed frame
// facts shared policy may consume.
type nativeStreamDecoder interface {
	Feed([]byte) ([]nativeStreamFrame, error)
	Close() ([]nativeStreamFrame, error)
	// UpstreamErrorFrame returns only the complete raw payload of a validated
	// upstream failure frame. A backend without raw JSON returns nil.
	UpstreamErrorFrame() json.RawMessage
}

// nativeStreamEncoder mirrors the audited protocol.Encoder surface used by the
// relay: one event at a time, terminal close and an in-stream error frame.
type nativeStreamEncoder interface {
	Encode(protocol.Event) ([]byte, error)
	End() ([]byte, error)
	Fail(protocol.ErrorInfo) []byte
}

// nativeStreamFrame is one validated source frame plus the policy-facing facts
// the backend established for it. Native is the exact validated payload; only
// the Go oracle adapter and the raw Responses bypass retain it.
type nativeStreamFrame struct {
	Native   json.RawMessage
	Events   []protocol.Event
	Terminal bool
	Facts    nativeStreamFrameFacts
}

// nativeStreamFrameFacts are the typed, bounded facts shared policy reads. A
// zero value means the backend established no fact for that channel; it never
// stands in for a value the backend did not observe.
type nativeStreamFrameFacts struct {
	// ModelObserved reports that the backend inspected this frame's model
	// declaration channel. It is set for every payload the backend inspected,
	// even when no declaration is present, matching the unconditional
	// observation.
	ModelObserved bool

	// Model is the model declaration observed in this frame.
	Model responsemodel.Observation

	// UsageObserved reports that the backend inspected this frame's usage
	// channel. Usage then carries the normalized report; an absent report is
	// State UsageMissing, not a fabricated zero.
	UsageObserved bool
	Usage         usage.Observation

	// AnswerBranches is aligned one-to-one with Events and holds the source
	// answer branch of each event, or -1 when the backend cannot name one.
	// Only non-empty EventText occurrences consult it.
	AnswerBranches []int

	// DroppedTool reports tool/non-text output the decoder may have dropped.
	DroppedTool bool

	// TerminalReasoning lists sealed reasoning values carried only by a
	// terminal Responses output snapshot, in source order.
	TerminalReasoning []nativeTerminalReasoning

	// Recovery is the success coverage proven by this frame's validated raw
	// payload, and Recovered reports that the backend could inspect it.
	Recovery  upstream.RecoveryEvidence
	Recovered bool
}

func nativeFactAnswerBranch(branches []int, index int) int {
	if index < 0 || index >= len(branches) {
		return -1
	}
	return branches[index]
}

// nativeTerminalReasoning is one terminal-only sealed reasoning value. The raw
// JSON parse stays inside the Go oracle adapter; shared policy owns the
// already-seen filtering and event synthesis.
type nativeTerminalReasoning struct {
	ID               string
	ItemIndex        int
	EncryptedContent string
}

// nativeStreamCodecFactory builds the codec for one relay run. Production
// resolves to the Go adapter; the trial build tag never replaces this factory.
// The variable is a test-only seam, never a user or configuration setting.
var nativeStreamCodecFactory = func(r *relayRun) nativeStreamCodec {
	return goNativeStreamCodec{
		upstream:   r.upstreamID,
		client:     r.clientID,
		classifier: r.classifier,
		toolNames:  r.toolNames,
	}
}

type goNativeStreamCodec struct {
	upstream   protocol.ID
	client     protocol.ID
	classifier upstream.FailureClassifier
	// toolNames is the selected attempt's immutable tool-name map. The encoder
	// restores a flat alias for Responses and ordinary shortened Messages names.
	toolNames *protocol.ToolNameMap
}

func (c goNativeStreamCodec) NewDecoder() (nativeStreamDecoder, error) {
	var decoder *protocol.Decoder
	var err error
	if c.upstream == protocol.OpenAIChat &&
		(c.client == protocol.OpenAIResponses || c.client == protocol.AnthropicMessages) {
		decoder, err = protocol.NewDecoderForTarget(c.upstream, c.client)
	} else {
		decoder, err = protocol.NewDecoder(c.upstream)
	}
	if err != nil {
		return nil, err
	}
	return &goNativeStreamDecoder{
		decoder:    decoder,
		upstream:   c.upstream,
		classifier: c.classifier,
	}, nil
}

func (c goNativeStreamCodec) NewEncoder() (nativeStreamEncoder, error) {
	encoder, err := protocol.NewEncoderForTarget(c.upstream, c.client)
	if err != nil {
		return nil, err
	}
	if (c.client == protocol.OpenAIResponses || c.client == protocol.AnthropicMessages) && c.toolNames.Len() != 0 {
		return toolNameRestoreEncoder{inner: encoder, names: c.toolNames, client: c.client}, nil
	}
	return encoder, nil
}

// toolNameRestoreEncoder restores the selected attempt's original name before
// the Go client encoder writes one tool start. Responses restores the original
// namespace pair and custom item kind; Messages restores only an ordinary flat
// name that a flat target shortened, without inventing a namespace or custom
// block. Other events and client kinds are never rewritten.
type toolNameRestoreEncoder struct {
	inner  nativeStreamEncoder
	names  *protocol.ToolNameMap
	client protocol.ID
}

func (e toolNameRestoreEncoder) Encode(event protocol.Event) ([]byte, error) {
	if event.Kind == protocol.EventToolStart && event.Namespace == "" {
		switch e.client {
		case protocol.OpenAIResponses:
			if namespace, name, ok := e.names.RestoreCustom(event.Name); ok {
				event.Name = name
				event.Namespace = namespace
				event.Custom = true
			} else if namespace, name, ok := e.names.Restore(event.Name); ok {
				event.Name = name
				event.Namespace = namespace
			}
		case protocol.AnthropicMessages:
			// Only an ordinary empty-namespace entry has a Messages spelling.
			// A custom or namespaced Responses alias keeps its classification
			// rather than turning into a Messages tool_use name.
			if _, _, custom := e.names.RestoreCustom(event.Name); !custom {
				if namespace, name, ok := e.names.Restore(event.Name); ok && namespace == "" {
					event.Name = name
				}
			}
		}
	}
	return e.inner.Encode(event)
}

func (e toolNameRestoreEncoder) End() ([]byte, error) { return e.inner.End() }

func (e toolNameRestoreEncoder) Fail(info protocol.ErrorInfo) []byte { return e.inner.Fail(info) }

func (goNativeStreamCodec) Release() {}

type goNativeStreamDecoder struct {
	decoder    *protocol.Decoder
	upstream   protocol.ID
	classifier upstream.FailureClassifier
}

func (d *goNativeStreamDecoder) Feed(chunk []byte) ([]nativeStreamFrame, error) {
	frames, err := d.decoder.Feed(chunk)
	return d.facts(frames), err
}

func (d *goNativeStreamDecoder) Close() ([]nativeStreamFrame, error) {
	frames, err := d.decoder.Close()
	return d.facts(frames), err
}

func (d *goNativeStreamDecoder) UpstreamErrorFrame() json.RawMessage {
	return d.decoder.UpstreamErrorFrame()
}

// facts adapts protocol frames without adding a second validation pass: every
// raw read below is the observation, answer-shape, recovery and terminal
// extraction the relay previously performed inside its event loop.
func (d *goNativeStreamDecoder) facts(raw []protocol.Frame) []nativeStreamFrame {
	frames := make([]nativeStreamFrame, 0, len(raw))
	for _, frame := range raw {
		out := nativeStreamFrame{
			Native:   frame.Native,
			Events:   frame.Events,
			Terminal: frame.Terminal,
		}
		out.Facts.AnswerBranches = make([]int, len(frame.Events))
		for i := range out.Facts.AnswerBranches {
			out.Facts.AnswerBranches[i] = -1
		}
		if len(frame.Native) > 0 {
			out.Facts.ModelObserved = true
			out.Facts.Model.ObserveNative(d.upstream, frame.Native)
			if !nativeChatDoneFrame(d.upstream, frame) {
				out.Facts.UsageObserved = true
				out.Facts.Usage = usage.NormalizeNative(d.upstream, frame.Native)
			}
			out.Facts.DroppedTool = nativeDroppedToolFrame(d.upstream, frame.Native)
			out.Facts.Recovery = d.classifier.SuccessEvidence(frame.Native)
			out.Facts.Recovered = true
			if frame.Terminal && d.upstream == protocol.OpenAIResponses {
				out.Facts.TerminalReasoning = parseNativeTerminalReasoning(frame.Native)
			}
			for i, event := range frame.Events {
				if event.Kind == protocol.EventText && event.Text != "" {
					out.Facts.AnswerBranches[i] = nativeAnswerBranch(d.upstream, frame.Native)
				}
			}
		}
		frames = append(frames, out)
	}
	return frames
}

func parseNativeTerminalReasoning(raw json.RawMessage) []nativeTerminalReasoning {
	if len(raw) == 0 {
		return nil
	}
	var event struct {
		Response struct {
			Output []struct {
				Type             string `json:"type"`
				ID               string `json:"id"`
				EncryptedContent string `json:"encrypted_content"`
			} `json:"output"`
		} `json:"response"`
	}
	if json.Unmarshal(raw, &event) != nil {
		return nil
	}
	var out []nativeTerminalReasoning
	for index, item := range event.Response.Output {
		if item.Type != "reasoning" || item.ID == "" || item.EncryptedContent == "" {
			continue
		}
		out = append(out, nativeTerminalReasoning{
			ID:               item.ID,
			ItemIndex:        index,
			EncryptedContent: item.EncryptedContent,
		})
	}
	return out
}

// terminalSealedReasoningEvents filters terminal-only sealed reasoning against
// the items the client already received. It preserves the original condition:
// no reasoning item was seen, or the value was already sealed, produces no
// synthetic event.
func terminalSealedReasoningEvents(items []nativeTerminalReasoning, reasoningSeen, sealedSeen map[string]bool) []protocol.Event {
	if len(items) == 0 || len(reasoningSeen) == 0 {
		return nil
	}
	var out []protocol.Event
	for _, item := range items {
		if !reasoningSeen[item.ID] || sealedSeen[item.ID] {
			continue
		}
		out = append(out, protocol.Event{
			Kind:      protocol.EventOpaque,
			Text:      item.EncryptedContent,
			ID:        item.ID,
			ItemIndex: item.ItemIndex,
			Origin:    protocol.OpenAIResponses,
		})
	}
	return out
}

func insertNativeFactBranches(branches []int, at, count int) []int {
	if count == 0 {
		return branches
	}
	if at < 0 {
		at = 0
	} else if at > len(branches) {
		at = len(branches)
	}
	out := make([]int, 0, len(branches)+count)
	out = append(out, branches[:at]...)
	for i := 0; i < count; i++ {
		out = append(out, -1)
	}
	return append(out, branches[at:]...)
}

// observeNativeFrameModel merges one decoded model observation with the same
// first-model/first-conflict rules as responsemodel.Observation.ObserveNative.
// The adapter owns the raw parse; this merge is typed policy state.
func (r *relayRun) observeNativeFrameModel(next responsemodel.Observation) {
	if r.res.ResponseModel == nil {
		r.res.ResponseModel = &responsemodel.Observation{}
	}
	current := r.res.ResponseModel
	if next.Invalid {
		current.Invalid = true
	}
	if next.ReturnedModel != "" {
		if current.ReturnedModel == "" {
			current.ReturnedModel = next.ReturnedModel
		} else if next.ReturnedModel != current.ReturnedModel && current.ConflictingModel == "" {
			current.ConflictingModel = next.ReturnedModel
		}
	}
	if next.ConflictingModel != "" && current.ReturnedModel != "" &&
		next.ConflictingModel != current.ReturnedModel && current.ConflictingModel == "" {
		current.ConflictingModel = next.ConflictingModel
	}
}

// observeNativeFrameUsage applies one normalized typed report exactly as the
// raw observeNativeUsage path did: answer timing audit, thinking observation,
// then cumulative merge with unknown/invalid semantics.
func (r *relayRun) observeNativeFrameUsage(next usage.Observation) {
	r.answer.observeUsage(next)
	r.observeThinkingUsage(next)
	if r.res.Usage == nil {
		r.res.Usage = &next
		return
	}
	merged := usage.MergeNative(*r.res.Usage, next)
	r.res.Usage = &merged
}

func (r *relayRun) recordNativeFrameRecovery(evidence upstream.RecoveryEvidence) {
	r.pendingRecovery.Candidate |= evidence.Candidate
	r.pendingRecovery.Credential |= evidence.Credential
}
