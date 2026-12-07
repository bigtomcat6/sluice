package gateway

import (
	"encoding/json"

	"sluice/internal/protocol"
	"sluice/internal/responsemodel"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

// nativeStreamCodec is the replaceable decoder/encoder boundary for one native
// stream relay. The Go protocol decoder/encoder remains the only production
// backend; tests may select the Rust event backend to run the same nativeStream
// policy against typed records. The raw Responses bypass does not consult this
// seam because it must forward the exact upstream wire.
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
// stands in for a value the backend did not observe. The current Rust
// EventRecord format has no answer branch, dropped-tool raw-shape, terminal
// sealed-reasoning or finite upstream-failure evidence, so a backend leaves
// those channels unset instead of guessing.
type nativeStreamFrameFacts struct {
	// ModelObserved reports that the backend inspected this frame's model
	// declaration channel. Go sets it for every validated native frame, even
	// when no declaration is present, matching the unconditional observation.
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
	// Only the Go oracle adapter can establish it from the raw frame.
	DroppedTool bool

	// TerminalReasoning lists sealed reasoning values carried only by a
	// terminal Responses output snapshot, in source order. Only the Go oracle
	// adapter can establish them.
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
// always resolves to the Go oracle adapter; the variable is a test-only
// selection point, never a user or configuration setting.
var nativeStreamCodecFactory = func(r *relayRun) nativeStreamCodec {
	return goNativeStreamCodec{
		upstream:   r.upstreamID,
		client:     r.clientID,
		classifier: r.classifier,
	}
}

type goNativeStreamCodec struct {
	upstream   protocol.ID
	client     protocol.ID
	classifier upstream.FailureClassifier
}

func (c goNativeStreamCodec) NewDecoder() (nativeStreamDecoder, error) {
	decoder, err := protocol.NewDecoder(c.upstream)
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
	return protocol.NewEncoder(c.client)
}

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
