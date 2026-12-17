package decisions

/*
#include "ffi.h"
*/
import "C"

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
	"unsafe"

	"sluice/internal/protocol"
)

// EventCodecFormatVersion is the byte-format version this Go wrapper and the
// Rust event codec agree on. It is independent of ABIVersion and of the
// conversation request schema. Version 3 adds the bounded Responses phase and
// finite input-transformation fact sections after terminal sealed reasoning.
const EventCodecFormatVersion uint32 = 3

const (
	eventRecordsHeaderBytes     = 32
	eventRecordBytes            = 112
	eventFactsBytes             = 64
	eventTerminalReasoningBytes = 32
	eventMaxTerminalReasoning   = 4096
	eventPhaseBytes             = 32
	eventMaxPhases              = 4096
	eventTransformationBytes    = 1
	eventMaxTransformations     = 4096
	eventEditHeaderBytes        = 48
	eventMaxEditBytes           = 8 << 20
	eventMaxRecordsBlob         = 8 << 20
	eventMaxStepBytes           = 32 << 20
	eventMaxFrameRecords        = 4096
	eventMaxChunkBytes          = 8 << 20
	eventDetailVersion          = 9
	eventDetailReference        = 13
	eventDetailEdit             = 14
)

// Edit-envelope string presence bits. They select the optional values carried
// by EventEdits; the mask itself is EventEditMask.
const (
	eventEditText uint16 = 1 << iota
	eventEditSignature
	eventEditID
	eventEditName
	eventEditStopSequence
	eventEditPresenceMask = eventEditText | eventEditSignature | eventEditID |
		eventEditName | eventEditStopSequence
)

// Frame-fact flags in the fixed facts block.
const (
	eventFactModel        uint16 = 1
	eventFactUsage        uint16 = 2
	eventFactAnswerBranch uint16 = 4
	eventFactDroppedTool  uint16 = 8
	eventFactRecovered    uint16 = 16
)

// Usage counter presence bits in the fixed facts block.
const (
	eventUsageFlagInput      uint8 = 1
	eventUsageFlagCachedRead uint8 = 2
	eventUsageFlagOutput     uint8 = 4
	eventUsageFlagReasoning  uint8 = 8
)

// EventCodecIssue is one fixed, non-textual event codec failure category.
type EventCodecIssue int

const (
	EventCodecMalformed EventCodecIssue = iota + 1
	EventCodecTruncated
	EventCodecUnsupportedSource
	EventCodecUnrepresentable
	EventCodecOrder
	EventCodecState
	EventCodecBackpressure
	EventCodecTooLarge
	EventCodecUpstreamFailed
)

func (i EventCodecIssue) String() string {
	switch i {
	case EventCodecMalformed:
		return "malformed"
	case EventCodecTruncated:
		return "truncated"
	case EventCodecUnsupportedSource:
		return "unsupported source"
	case EventCodecUnrepresentable:
		return "unrepresentable"
	case EventCodecOrder:
		return "order"
	case EventCodecState:
		return "state"
	case EventCodecBackpressure:
		return "backpressure"
	case EventCodecTooLarge:
		return "too large"
	case EventCodecUpstreamFailed:
		return "upstream failed"
	default:
		return "unknown"
	}
}

// EventCodecError is one typed event codec outcome. Detail is a fixed numeric
// boundary code; neither it nor Error carries an upstream value or sentence.
type EventCodecError struct {
	Issue  EventCodecIssue
	Detail uint16
}

func (e *EventCodecError) Error() string {
	return fmt.Sprintf("event codec %s (detail %d)", e.Issue, e.Detail)
}

// IsEventCodecError reports whether err is a typed event codec outcome.
func IsEventCodecError(err error) bool {
	var failure *EventCodecError
	return errors.As(err, &failure)
}

// EventBlockKind is the public streaming block channel.
type EventBlockKind uint8

const (
	EventBlockText     EventBlockKind = 1
	EventBlockThinking EventBlockKind = 2
	EventBlockTool     EventBlockKind = 3
)

// EventFinishReason is the public streaming finish reason.
type EventFinishReason uint8

const (
	EventFinishStop          EventFinishReason = 1
	EventFinishLength        EventFinishReason = 2
	EventFinishToolCalls     EventFinishReason = 3
	EventFinishContentFilter EventFinishReason = 4
	EventFinishRefusal       EventFinishReason = 5
)

// EventUsage is one typed usage observation. A nil pointer means absent; it is
// never replaced by zero.
type EventUsage struct {
	Input      *int64
	Output     *int64
	CachedRead *int64
	CacheWrite *int64
	Reasoning  *int64
}

// EventDecodedPayload is the validated native payload shape one decoded frame
// was projected from. It is a wire tag, not an inferred JSON type.
type EventDecodedPayload uint8

const (
	// EventPayloadAbsent is a decoder-synthesized or payloadless frame. No
	// model, usage or recovery fact may be attributed to it.
	EventPayloadAbsent EventDecodedPayload = 0
	// EventPayloadJSON is one frame whose payload passed the strict native
	// JSON parse.
	EventPayloadJSON EventDecodedPayload = 1
	// EventPayloadChatDone is the exact Chat `[DONE]` terminal marker.
	EventPayloadChatDone EventDecodedPayload = 2
)

// EventModelObservation is one frame's model declaration channel.
// Observed distinguishes "the payload has no model channel" from an observed
// payload without a declaration; Declared with Model is a usable declaration;
// Invalid is a declaration the strict observation rejected.
type EventModelObservation struct {
	Observed bool
	Declared bool
	Model    string
	Invalid  bool
}

// EventUsageState mirrors the native usage report state.
type EventUsageState uint8

const (
	EventUsageMissing  EventUsageState = 0
	EventUsagePartial  EventUsageState = 1
	EventUsageComplete EventUsageState = 2
	EventUsageInvalid  EventUsageState = 3
)

// EventUsageObservation is one frame's typed usage channel. Observed is false
// for the Chat `[DONE]` marker and a payloadless frame. A nil counter is
// absent, never zero.
type EventUsageObservation struct {
	Observed   bool
	State      EventUsageState
	Input      *int64
	CachedRead *int64
	Output     *int64
	Reasoning  *int64
}

// EventTerminalReasoning is one terminal-only sealed reasoning item, in source
// order. Origin names the protocol that owns the sealed value.
type EventTerminalReasoning struct {
	ID               string
	ItemIndex        uint64
	EncryptedContent string
	Origin           protocol.ID
}

// EventMessagePhase is one Responses assistant-message phase a decoded frame
// established or changed. Block is the stable item identity shared with the
// frame's Text/BlockStart records. Before is the record index the phase applies
// before; nil means the phase arrived after the frame's last record and is
// carried to the next emission. Phase is always explicit: an absent source
// member never produces a fact.
type EventMessagePhase struct {
	Block  uint64
	Before *uint64
	Phase  ResponsePhase
}

// EventFrameFacts are the typed facts the Rust decoder established for one
// frame. They are derived from the same strict source parse as Records and
// never move record order or identity. The caller still owns answer timing,
// thinking policy, privacy restoration, recovery-class masks and every other
// decision.
type EventFrameFacts struct {
	Payload         EventDecodedPayload
	Model           EventModelObservation
	Usage           EventUsageObservation
	HasAnswerBranch bool
	// AnswerBranch is meaningful only when HasAnswerBranch is true. It is the
	// source answer owner; the unknown state is HasAnswerBranch=false, not -1.
	AnswerBranch      int64
	DroppedTool       bool
	TerminalReasoning []EventTerminalReasoning
	// Phases are the Responses assistant-message phase updates this frame
	// established, in source order. The caller replays them on the identified
	// block and decides whether a late change is its own event.
	Phases []EventMessagePhase
	// InputTransformations are the finite Responses input_transformations
	// reasons from the frame's finish record, in source order. Ids, actions and
	// free text never cross this boundary; an unrecognized reason is
	// ResponseInputTransformationUnknown.
	InputTransformations []ResponseInputTransformation
	Recovered            bool
}

// EventKind is one decoded record tag.
type EventKind uint8

const (
	EventStart      EventKind = 1
	EventBlockStart EventKind = 2
	EventText       EventKind = 3
	EventThinking   EventKind = 4
	EventSignature  EventKind = 5
	EventOpaque     EventKind = 6
	EventToolStart  EventKind = 7
	EventToolArgs   EventKind = 8
	EventBlockEnd   EventKind = 9
	EventUsageEvent EventKind = 10
	EventFinish     EventKind = 11
	EventImage      EventKind = 12
)

// EventRecord is one owned decoded record. Index is the stream-order identity
// used by EventStream.EncodeOne; it is ignored when materializing a rewrite.
// Fields that do not apply to Kind are zero and are rejected if set.
type EventRecord struct {
	Index uint64
	Kind  EventKind

	Block     uint64
	BlockKind EventBlockKind
	ToolIndex uint64

	Text         string
	Signature    string
	HasSignature bool
	ID           string
	Name         string

	// Image source fields. Exactly one source is set: ImageData with
	// ImageMediaType for an inline image, or ImageURL for an HTTPS reference.
	// All empty is the fixed notice for an unsupported source. The other record
	// fields stay empty on an EventImage.
	ImageData      string
	ImageURL       string
	ImageMediaType string

	StopSequence    string
	HasStopSequence bool
	Finish          EventFinishReason

	Usage EventUsage
}

// EventEditMask is the finite set of record fields a session emission may
// replace. A bit is valid only where the emitted record kind owns that field; a
// set bit requires its value in EventEdits, and an editable value with no bit
// is rejected before any downstream byte is produced.
type EventEditMask uint16

const (
	EventEditNone EventEditMask = 0
	// EventEditText replaces Text on a text, thinking or tool-argument record.
	EventEditText EventEditMask = 1 << 0
	// EventEditSignature replaces the optional signature on a text or tool-start
	// record.
	EventEditSignature EventEditMask = 1 << 1
	// EventEditSignatureClear removes the optional signature from a text or
	// tool-start record. It may not be combined with EventEditSignature.
	EventEditSignatureClear EventEditMask = 1 << 2
	// EventEditID replaces the durable tool call id on a tool-start record.
	EventEditID EventEditMask = 1 << 3
	// EventEditName replaces the durable tool name on a tool-start record.
	EventEditName EventEditMask = 1 << 4
	// EventEditStopSequence replaces the stop sequence on a finish record.
	EventEditStopSequence EventEditMask = 1 << 5
	// EventEditStopSequenceClear removes the stop sequence from a finish record.
	// It may not be combined with EventEditStopSequence.
	EventEditStopSequenceClear EventEditMask = 1 << 6
	// EventEditMaskAll is every bit this version defines.
	EventEditMaskAll EventEditMask = (1 << 7) - 1
)

// EventEdits carries the replacement values selected by an EventEditMask.
// Fields whose bit is not set must be empty; a clear bit needs no value.
type EventEdits struct {
	Text         string
	Signature    string
	ID           string
	Name         string
	StopSequence string
}

// EventDecodeStatus is one decode step outcome.
type EventDecodeStatus int

const (
	EventDecodeFrame     EventDecodeStatus = 1
	EventDecodeNeedInput EventDecodeStatus = 2
	EventDecodeEnd       EventDecodeStatus = 3
)

// EventDecodeResult is one bounded decode step. Records, ObservedModel and
// every Facts string are copied into Go-owned memory before the call returns.
type EventDecodeResult struct {
	Status         EventDecodeStatus
	Consumed       int
	FrameIndex     uint64
	SourceTerminal bool
	ObservedModel  string
	Records        []EventRecord
	Facts          EventFrameFacts
}

// EventEncodeResult is one bounded encode step. Frames are complete target wire
// frames, each copied into Go-owned memory.
type EventEncodeResult struct {
	Frames   [][]byte
	Semantic bool
	Terminal bool
}

// EventStream is one single-owner Rust stream codec handle. It must be closed
// exactly once. It is not safe for concurrent use.
type EventStream struct {
	handle *C.SluiceEventStream
	closed bool
}

// ErrEventTooLarge reports a chunk, record envelope or encode step over its
// documented independent bound.
var ErrEventTooLarge = errors.New("event codec exceeds its bound")

// EventCodecFormat reports the linked library's event byte-format version.
func EventCodecFormat() uint32 {
	return uint32(C.sluice_event_codec_format_v1())
}

func verifyEventCodecFormat(actual uint32) error {
	if actual == EventCodecFormatVersion {
		return nil
	}
	return fmt.Errorf("event codec format mismatch: Core requires %d, linked sluice-ffi reports %d; rebuild the Rust static library and Core from the same commit (go run ./scripts/build-ffi --target <host>)", EventCodecFormatVersion, actual)
}

// NewEventStream creates one single-owner stream codec handle. Source and
// target are conversation protocol ids; model is the client-visible public
// model and responseID is the runtime's stable response identity.
func NewEventStream(source, target protocol.ID, model, responseID string) (*EventStream, error) {
	sourceText, targetText := protocolText(source), protocolText(target)
	var out *C.SluiceEventStream
	transport := C.sluice_event_stream_new_v1(
		stringPointer(sourceText), C.size_t(len(sourceText)),
		stringPointer(targetText), C.size_t(len(targetText)),
		stringPointer(model), C.size_t(len(model)),
		stringPointer(responseID), C.size_t(len(responseID)),
		&out,
	)
	runtime.KeepAlive(sourceText)
	runtime.KeepAlive(targetText)
	runtime.KeepAlive(model)
	runtime.KeepAlive(responseID)
	if err := classifyEventTransport(transport); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, ErrInvalidArgument
	}
	return &EventStream{handle: out}, nil
}

// Close frees the Rust handle. It is safe to call more than once.
func (s *EventStream) Close() {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	C.sluice_event_stream_free_v1(s.handle)
	s.handle = nil
}

func (s *EventStream) available() bool {
	return s != nil && !s.closed && s.handle != nil
}

// DecodeNext feeds one source chunk and returns at most one ordered frame. A
// non-empty chunk is consumed in full; the caller passes each read chunk once.
// eof reports transport EOF and is remembered until the clean End is returned.
func (s *EventStream) DecodeNext(chunk []byte, eof bool) (EventDecodeResult, error) {
	return s.decodeEvent(chunk, eof, false)
}

// DecodeFrame is the session-mode decode. It returns one frame whose record
// indices are handle-local references accepted by Emit until FinishFrame
// releases them. No second frame may be decoded before that release. It must
// not be mixed with EncodeOne on the same handle.
func (s *EventStream) DecodeFrame(chunk []byte, eof bool) (EventDecodeResult, error) {
	return s.decodeEvent(chunk, eof, true)
}

func (s *EventStream) decodeEvent(chunk []byte, eof bool, session bool) (EventDecodeResult, error) {
	if !s.available() {
		return EventDecodeResult{}, ErrInvalidArgument
	}
	if len(chunk) > eventMaxChunkBytes {
		return EventDecodeResult{}, ErrEventTooLarge
	}
	eofFlag := C.uint32_t(0)
	if eof {
		eofFlag = 1
	}
	var out C.SluiceEventDecodeOutput
	var transport C.uint32_t
	if session {
		transport = C.sluice_event_decode_frame_v1(
			s.handle,
			bytePointer(chunk), C.size_t(len(chunk)),
			eofFlag,
			&out,
		)
	} else {
		transport = C.sluice_event_decode_next_v1(
			s.handle,
			bytePointer(chunk), C.size_t(len(chunk)),
			eofFlag,
			&out,
		)
	}
	runtime.KeepAlive(chunk)
	if err := classifyEventTransport(transport); err != nil {
		return EventDecodeResult{}, err
	}
	if out.code != 0 {
		return EventDecodeResult{}, eventCodecFailure(out.code, out.detail)
	}
	result := EventDecodeResult{
		Consumed:       int(out.consumed),
		FrameIndex:     uint64(out.frame_index),
		SourceTerminal: uint32(out.flags)&uint32(C.SLUICE_EVENT_FLAG_SOURCE_TERMINAL) != 0,
	}
	switch uint16(out.state) {
	case uint16(C.SLUICE_EVENT_DECODE_FRAME):
		result.Status = EventDecodeFrame
		if out.len > C.SLUICE_EVENT_CODEC_MAX_RECORDS_BLOB_BYTES {
			return EventDecodeResult{}, ErrEventTooLarge
		}
		if out.len > 0 {
			if out.data == nil {
				return EventDecodeResult{}, ErrInvalidArgument
			}
			records, model, facts, err := parseEventRecords(unsafe.Slice((*byte)(unsafe.Pointer(out.data)), int(out.len)))
			if err != nil {
				return EventDecodeResult{}, err
			}
			result.Records = records
			result.ObservedModel = model
			result.Facts = facts
		}
	case uint16(C.SLUICE_EVENT_DECODE_NEED_INPUT):
		result.Status = EventDecodeNeedInput
	case uint16(C.SLUICE_EVENT_DECODE_END):
		result.Status = EventDecodeEnd
	default:
		return EventDecodeResult{}, ErrInvalidArgument
	}
	return result, nil
}

// EncodeOne encodes one stream-order record. Pass nil to use the retained
// decoded record at index; pass a record to encode a materialized rewrite.
func (s *EventStream) EncodeOne(index uint64, record *EventRecord) (EventEncodeResult, error) {
	if !s.available() {
		return EventEncodeResult{}, ErrInvalidArgument
	}
	var materialized []byte
	if record != nil {
		var err error
		materialized, err = encodeEventRecord(*record)
		if err != nil {
			return EventEncodeResult{}, err
		}
	}
	var out C.SluiceEventEncodeOutput
	transport := C.sluice_event_encode_one_v1(
		s.handle,
		C.uint64_t(index),
		bytePointer(materialized), C.size_t(len(materialized)),
		&out,
	)
	runtime.KeepAlive(materialized)
	if err := classifyEventTransport(transport); err != nil {
		return EventEncodeResult{}, err
	}
	return classifyEventEncode(out)
}

// Emit encodes one live session reference with a finite edit set. The reference
// is not consumed; a delta-shaped record (text, thinking or tool arguments) may
// be emitted again with a new value while it is current, which is how one
// source record becomes a split target sequence. A structural record may be
// emitted exactly once. Emitting a later reference drops every skipped record;
// a stale reference fails before any byte is produced.
func (s *EventStream) Emit(reference uint64, mask EventEditMask, edits EventEdits) (EventEncodeResult, error) {
	if !s.available() {
		return EventEncodeResult{}, ErrInvalidArgument
	}
	encoded, err := encodeEventEdits(mask, edits)
	if err != nil {
		return EventEncodeResult{}, err
	}
	var out C.SluiceEventEncodeOutput
	transport := C.sluice_event_emit_v1(
		s.handle,
		C.uint64_t(reference),
		C.uint32_t(mask),
		bytePointer(encoded), C.size_t(len(encoded)),
		&out,
	)
	runtime.KeepAlive(encoded)
	if err := classifyEventTransport(transport); err != nil {
		return EventEncodeResult{}, err
	}
	return classifyEventEncode(out)
}

// EmitValue encodes a caller-supplied record with no source reference. It is
// the synthesized-record and detached-tail path after a clean EOF. A live
// session frame must be finished first.
func (s *EventStream) EmitValue(record EventRecord) (EventEncodeResult, error) {
	if !s.available() {
		return EventEncodeResult{}, ErrInvalidArgument
	}
	encoded, err := encodeEventRecord(record)
	if err != nil {
		return EventEncodeResult{}, err
	}
	var out C.SluiceEventEncodeOutput
	transport := C.sluice_event_emit_value_v1(
		s.handle,
		bytePointer(encoded), C.size_t(len(encoded)),
		&out,
	)
	runtime.KeepAlive(encoded)
	if err := classifyEventTransport(transport); err != nil {
		return EventEncodeResult{}, err
	}
	return classifyEventEncode(out)
}

// FinishFrame releases the live session frame's remaining references without
// emitting them. It never flushes deferred closes and never reports a commit.
// After it returns, every reference from that frame is stale.
func (s *EventStream) FinishFrame() error {
	if !s.available() {
		return ErrInvalidArgument
	}
	var out C.SluiceEventFrameStatus
	transport := C.sluice_event_finish_frame_v1(s.handle, &out)
	if err := classifyEventTransport(transport); err != nil {
		return err
	}
	if out.code != 0 {
		return eventCodecFailure(out.code, out.detail)
	}
	if out.reserved != 0 {
		return ErrInvalidArgument
	}
	return nil
}

// EndOutput flushes one bounded target-terminal step after a clean source EOF.
// An ordinary tail completes in one call. A tail larger than one step returns a
// non-terminal prefix; use EndOutputStep to drain it and do not treat that
// prefix as success.
func (s *EventStream) EndOutput() (EventEncodeResult, error) {
	return s.endOutputOnce()
}

// EndOutputStep performs exactly one bounded end-output call. done is true only
// when the returned step carried the genuine terminal; a non-terminal step is a
// prefix, not success. While done is false, concatenate the step's frames in
// order and call again. The stream is complete only after a done step.
func (s *EventStream) EndOutputStep() (result EventEncodeResult, done bool, err error) {
	result, err = s.endOutputOnce()
	if err != nil {
		return EventEncodeResult{}, false, err
	}
	return result, result.Terminal, nil
}

func (s *EventStream) endOutputOnce() (EventEncodeResult, error) {
	if !s.available() {
		return EventEncodeResult{}, ErrInvalidArgument
	}
	var out C.SluiceEventEncodeOutput
	transport := C.sluice_event_end_output_v1(s.handle, &out)
	if err := classifyEventTransport(transport); err != nil {
		return EventEncodeResult{}, err
	}
	return classifyEventEncode(out)
}

func classifyEventTransport(transport C.uint32_t) error {
	switch uint32(transport) {
	case uint32(C.SLUICE_FFI_STATUS_OK):
		return nil
	case uint32(C.SLUICE_FFI_STATUS_TOO_LARGE):
		return ErrEventTooLarge
	case uint32(C.SLUICE_FFI_STATUS_PANIC):
		return ErrPanic
	default:
		return ErrInvalidArgument
	}
}

func eventCodecFailure(code C.uint32_t, detail C.uint32_t) error {
	issue, ok := eventIssue(uint32(code))
	if !ok {
		return ErrInvalidArgument
	}
	return &EventCodecError{Issue: issue, Detail: uint16(detail)}
}

func eventIssue(code uint32) (EventCodecIssue, bool) {
	switch code {
	case uint32(C.SLUICE_EVENT_CODE_MALFORMED):
		return EventCodecMalformed, true
	case uint32(C.SLUICE_EVENT_CODE_TRUNCATED):
		return EventCodecTruncated, true
	case uint32(C.SLUICE_EVENT_CODE_UNSUPPORTED_SOURCE):
		return EventCodecUnsupportedSource, true
	case uint32(C.SLUICE_EVENT_CODE_UNREPRESENTABLE):
		return EventCodecUnrepresentable, true
	case uint32(C.SLUICE_EVENT_CODE_ORDER):
		return EventCodecOrder, true
	case uint32(C.SLUICE_EVENT_CODE_STATE):
		return EventCodecState, true
	case uint32(C.SLUICE_EVENT_CODE_BACKPRESSURE):
		return EventCodecBackpressure, true
	case uint32(C.SLUICE_EVENT_CODE_TOO_LARGE):
		return EventCodecTooLarge, true
	case uint32(C.SLUICE_EVENT_CODE_UPSTREAM_FAILED):
		return EventCodecUpstreamFailed, true
	default:
		return 0, false
	}
}

func classifyEventEncode(out C.SluiceEventEncodeOutput) (EventEncodeResult, error) {
	if out.code != 0 {
		return EventEncodeResult{}, eventCodecFailure(out.code, out.detail)
	}
	if out.len > C.SLUICE_EVENT_CODEC_MAX_STEP_BYTES {
		return EventEncodeResult{}, ErrEventTooLarge
	}
	result := EventEncodeResult{
		Semantic: uint32(out.flags)&uint32(C.SLUICE_EVENT_ENCODE_SEMANTIC) != 0,
		Terminal: uint32(out.flags)&uint32(C.SLUICE_EVENT_ENCODE_TERMINAL) != 0,
	}
	if out.len > 0 {
		if out.data == nil {
			return EventEncodeResult{}, ErrInvalidArgument
		}
		frames, err := parseEventStep(unsafe.Slice((*byte)(unsafe.Pointer(out.data)), int(out.len)))
		if err != nil {
			return EventEncodeResult{}, err
		}
		result.Frames = frames
	}
	return result, nil
}

// parseEventRecords copies every record and fact string into Go-owned memory.
// The input view must not be retained; the caller parses it before the next FFI
// call. Every section is bounded before any record or fact field is parsed.
func parseEventRecords(blob []byte) ([]EventRecord, string, EventFrameFacts, error) {
	var facts EventFrameFacts
	if len(blob) < eventRecordsHeaderBytes || len(blob) > eventMaxRecordsBlob {
		return nil, "", facts, malformedEvent()
	}
	if binary.LittleEndian.Uint32(blob[0:4]) != EventCodecFormatVersion {
		return nil, "", facts, &EventCodecError{Issue: EventCodecState, Detail: eventDetailVersion}
	}
	count := int(binary.LittleEndian.Uint32(blob[4:8]))
	stringBytes := int(binary.LittleEndian.Uint32(blob[8:12]))
	modelOffset := int(binary.LittleEndian.Uint32(blob[12:16]))
	modelLen := int(binary.LittleEndian.Uint32(blob[16:20]))
	factsOffset := int(binary.LittleEndian.Uint32(blob[20:24]))
	factsLen := int(binary.LittleEndian.Uint32(blob[24:28]))
	reserved := binary.LittleEndian.Uint32(blob[28:32])
	if reserved != 0 || count < 0 || count > eventMaxFrameRecords {
		return nil, "", facts, malformedEvent()
	}
	fixedBytes := eventRecordsHeaderBytes + count*eventRecordBytes
	if fixedBytes < eventRecordsHeaderBytes || fixedBytes > len(blob) {
		return nil, "", facts, malformedEvent()
	}
	if factsOffset != fixedBytes || factsLen < eventFactsBytes || factsLen > len(blob)-fixedBytes {
		return nil, "", facts, malformedEvent()
	}
	stringsOffset := fixedBytes + factsLen
	if stringBytes < 0 || stringsOffset > len(blob) || stringBytes > len(blob)-stringsOffset ||
		stringsOffset+stringBytes != len(blob) {
		return nil, "", facts, malformedEvent()
	}
	factsBlob := blob[fixedBytes:stringsOffset]
	strings := blob[stringsOffset:]
	copied := 0
	model, ok := eventRecordString(strings, modelOffset, modelLen, modelOffset != 0 || modelLen != 0, &copied)
	if !ok {
		return nil, "", facts, malformedEvent()
	}
	facts, ok = parseEventFrameFacts(factsBlob, strings, &copied)
	if !ok {
		return nil, "", EventFrameFacts{}, malformedEvent()
	}
	records := make([]EventRecord, 0, count)
	for position := 0; position < count; position++ {
		base := eventRecordsHeaderBytes + position*eventRecordBytes
		record := blob[base : base+eventRecordBytes]
		parsed, ok := parseEventRecord(record, strings, &copied)
		if !ok {
			return nil, "", EventFrameFacts{}, malformedEvent()
		}
		records = append(records, parsed)
	}
	return records, model, facts, nil
}

func parseEventRecord(record []byte, strings []byte, copied *int) (EventRecord, bool) {
	kind := EventKind(record[0])
	blockKind := EventBlockKind(record[1])
	finish := EventFinishReason(record[2])
	if record[3] != 0 || binary.LittleEndian.Uint16(record[6:8]) != 0 {
		return EventRecord{}, false
	}
	presence := binary.LittleEndian.Uint16(record[4:6])
	block := binary.LittleEndian.Uint64(record[8:16])
	index := binary.LittleEndian.Uint64(record[16:24])
	toolIndex := binary.LittleEndian.Uint64(record[24:32])
	usage := [5]uint64{
		binary.LittleEndian.Uint64(record[32:40]),
		binary.LittleEndian.Uint64(record[40:48]),
		binary.LittleEndian.Uint64(record[48:56]),
		binary.LittleEndian.Uint64(record[56:64]),
		binary.LittleEndian.Uint64(record[64:72]),
	}
	text, ok := eventStringField(strings, record[72:76], record[76:80], presence&1 != 0, copied)
	if !ok {
		return EventRecord{}, false
	}
	signature, ok := eventStringField(strings, record[80:84], record[84:88], presence&2 != 0, copied)
	if !ok {
		return EventRecord{}, false
	}
	id, ok := eventStringField(strings, record[88:92], record[92:96], presence&4 != 0, copied)
	if !ok {
		return EventRecord{}, false
	}
	name, ok := eventStringField(strings, record[96:100], record[100:104], presence&8 != 0, copied)
	if !ok {
		return EventRecord{}, false
	}
	stop, ok := eventStringField(strings, record[104:108], record[108:112], presence&16 != 0, copied)
	if !ok {
		return EventRecord{}, false
	}
	const stringPresence = uint16(0x1f)
	const usagePresence = uint16(0x3e0)
	if presence&^(stringPresence|usagePresence) != 0 {
		return EventRecord{}, false
	}
	noUsage := presence&usagePresence == 0
	parsed := EventRecord{
		Index:           index,
		Kind:            kind,
		Block:           block,
		BlockKind:       blockKind,
		ToolIndex:       toolIndex,
		Text:            text,
		Signature:       signature,
		HasSignature:    presence&2 != 0,
		ID:              id,
		Name:            name,
		StopSequence:    stop,
		HasStopSequence: presence&16 != 0,
		Finish:          finish,
	}
	switch kind {
	case EventStart:
		return parsed, presence == 0
	case EventBlockStart:
		return parsed, presence == 0 && validEventBlockKind(blockKind)
	case EventText:
		return parsed, noUsage && (presence&0x1f == 1 || presence&0x1f == 3)
	case EventThinking:
		return parsed, presence == 1 && !parsed.HasSignature
	case EventSignature:
		return parsed, presence == 2 && parsed.HasSignature
	case EventOpaque:
		return parsed, presence == 1
	case EventToolStart:
		return parsed, noUsage && (presence&0x1f == 12 || presence&0x1f == 14) && parsed.HasSignature == (presence&2 != 0)
	case EventToolArgs:
		return parsed, presence == 1
	case EventBlockEnd:
		return parsed, presence == 0
	case EventUsageEvent:
		if presence&^usagePresence != 0 {
			return EventRecord{}, false
		}
		if value := usage[0]; presence&32 != 0 {
			parsed.Usage.Input = eventCounter(value)
			if parsed.Usage.Input == nil {
				return EventRecord{}, false
			}
		}
		if value := usage[1]; presence&64 != 0 {
			parsed.Usage.Output = eventCounter(value)
			if parsed.Usage.Output == nil {
				return EventRecord{}, false
			}
		}
		if value := usage[2]; presence&128 != 0 {
			parsed.Usage.CachedRead = eventCounter(value)
			if parsed.Usage.CachedRead == nil {
				return EventRecord{}, false
			}
		}
		if value := usage[3]; presence&256 != 0 {
			parsed.Usage.CacheWrite = eventCounter(value)
			if parsed.Usage.CacheWrite == nil {
				return EventRecord{}, false
			}
		}
		if value := usage[4]; presence&512 != 0 {
			parsed.Usage.Reasoning = eventCounter(value)
			if parsed.Usage.Reasoning == nil {
				return EventRecord{}, false
			}
		}
		return parsed, true
	case EventFinish:
		return parsed, (presence == 0 || presence == 16) && validEventFinish(finish)
	case EventImage:
		if !noUsage || parsed.HasSignature || blockKind != 0 || toolIndex != 0 {
			return EventRecord{}, false
		}
		switch presence {
		case 1 | 8:
			parsed.ImageData = parsed.Text
			parsed.ImageMediaType = parsed.Name
			parsed.Text, parsed.Name = "", ""
		case 4:
			parsed.ImageURL = parsed.ID
			parsed.ID = ""
		case 0:
			// The empty source is the fixed notice for an unsupported image;
			// no payload, media type or URL is carried.
		default:
			return EventRecord{}, false
		}
		return parsed, true
	default:
		return EventRecord{}, false
	}
}

// parseEventFrameFacts validates the fixed facts block and the ordered,
// bounded terminal sealed-reasoning records. Every string is copied against the
// shared string-section budget; no Rust view is retained.
func parseEventFrameFacts(blob, strings []byte, copied *int) (EventFrameFacts, bool) {
	if len(blob) < eventFactsBytes {
		return EventFrameFacts{}, false
	}
	flags := binary.LittleEndian.Uint16(blob[0:2])
	payload := EventDecodedPayload(blob[2])
	modelTag := blob[3]
	usageState := EventUsageState(blob[4])
	usageFlags := blob[5]
	phaseCount := int(binary.LittleEndian.Uint16(blob[6:8]))
	terminalCount := int(binary.LittleEndian.Uint32(blob[56:60]))
	transformationCount := int(binary.LittleEndian.Uint32(blob[60:64]))
	if flags&^uint16(0x1f) != 0 ||
		payload > EventPayloadChatDone ||
		modelTag > 2 ||
		usageState > EventUsageInvalid ||
		usageFlags&^uint8(0x0f) != 0 ||
		terminalCount > eventMaxTerminalReasoning ||
		phaseCount > eventMaxPhases ||
		transformationCount > eventMaxTransformations {
		return EventFrameFacts{}, false
	}
	expected := eventFactsBytes + terminalCount*eventTerminalReasoningBytes +
		phaseCount*eventPhaseBytes + transformationCount*eventTransformationBytes
	if expected < eventFactsBytes || expected != len(blob) {
		return EventFrameFacts{}, false
	}
	facts := EventFrameFacts{Payload: payload}
	branch := int64(binary.LittleEndian.Uint64(blob[8:16]))
	if flags&eventFactAnswerBranch != 0 {
		facts.HasAnswerBranch = true
		facts.AnswerBranch = branch
	} else if branch != 0 {
		return EventFrameFacts{}, false
	}
	counters := [4]int64{
		int64(binary.LittleEndian.Uint64(blob[16:24])),
		int64(binary.LittleEndian.Uint64(blob[24:32])),
		int64(binary.LittleEndian.Uint64(blob[32:40])),
		int64(binary.LittleEndian.Uint64(blob[40:48])),
	}
	usageBits := [4]uint8{
		eventUsageFlagInput,
		eventUsageFlagCachedRead,
		eventUsageFlagOutput,
		eventUsageFlagReasoning,
	}
	for slot, value := range counters {
		if value < 0 {
			return EventFrameFacts{}, false
		}
		if usageFlags&usageBits[slot] == 0 && value != 0 {
			return EventFrameFacts{}, false
		}
	}
	facts.Usage.Observed = flags&eventFactUsage != 0
	if facts.Usage.Observed {
		facts.Usage.State = usageState
		if usageFlags&eventUsageFlagInput != 0 {
			facts.Usage.Input = eventFactCounter(counters[0])
		}
		if usageFlags&eventUsageFlagCachedRead != 0 {
			facts.Usage.CachedRead = eventFactCounter(counters[1])
		}
		if usageFlags&eventUsageFlagOutput != 0 {
			facts.Usage.Output = eventFactCounter(counters[2])
		}
		if usageFlags&eventUsageFlagReasoning != 0 {
			facts.Usage.Reasoning = eventFactCounter(counters[3])
		}
		main := usageFlags & (eventUsageFlagInput | eventUsageFlagCachedRead | eventUsageFlagOutput)
		switch usageState {
		case EventUsageInvalid:
			if usageFlags != 0 {
				return EventFrameFacts{}, false
			}
		case EventUsageMissing:
			if main != 0 {
				return EventFrameFacts{}, false
			}
		case EventUsageComplete:
			if main != eventUsageFlagInput|eventUsageFlagCachedRead|eventUsageFlagOutput {
				return EventFrameFacts{}, false
			}
		case EventUsagePartial:
			if main == 0 || main == eventUsageFlagInput|eventUsageFlagCachedRead|eventUsageFlagOutput {
				return EventFrameFacts{}, false
			}
		}
		if facts.Usage.Input != nil && facts.Usage.CachedRead != nil &&
			*facts.Usage.CachedRead > *facts.Usage.Input {
			return EventFrameFacts{}, false
		}
	} else if usageState != EventUsageMissing || usageFlags != 0 {
		return EventFrameFacts{}, false
	}

	modelOffset := int(binary.LittleEndian.Uint32(blob[48:52]))
	modelLen := int(binary.LittleEndian.Uint32(blob[52:56]))
	facts.Model.Observed = flags&eventFactModel != 0
	switch modelTag {
	case 0:
		if modelOffset != 0 || modelLen != 0 {
			return EventFrameFacts{}, false
		}
	case 1:
		if !facts.Model.Observed {
			return EventFrameFacts{}, false
		}
		model, ok := eventRecordString(strings, modelOffset, modelLen, true, copied)
		if !ok {
			return EventFrameFacts{}, false
		}
		facts.Model.Declared = true
		facts.Model.Model = model
	case 2:
		if !facts.Model.Observed || modelOffset != 0 || modelLen != 0 {
			return EventFrameFacts{}, false
		}
		facts.Model.Invalid = true
	}

	if terminalCount > 0 {
		facts.TerminalReasoning = make([]EventTerminalReasoning, 0, terminalCount)
	}
	for position := 0; position < terminalCount; position++ {
		base := eventFactsBytes + position*eventTerminalReasoningBytes
		terminal := blob[base : base+eventTerminalReasoningBytes]
		if terminal[25] != 0 || terminal[26] != 0 || terminal[27] != 0 ||
			terminal[28] != 0 || terminal[29] != 0 || terminal[30] != 0 || terminal[31] != 0 {
			return EventFrameFacts{}, false
		}
		id, ok := eventRecordString(
			strings,
			int(binary.LittleEndian.Uint32(terminal[0:4])),
			int(binary.LittleEndian.Uint32(terminal[4:8])),
			true,
			copied,
		)
		if !ok {
			return EventFrameFacts{}, false
		}
		encrypted, ok := eventRecordString(
			strings,
			int(binary.LittleEndian.Uint32(terminal[8:12])),
			int(binary.LittleEndian.Uint32(terminal[12:16])),
			true,
			copied,
		)
		if !ok {
			return EventFrameFacts{}, false
		}
		origin, ok := eventProtocolFromTag(terminal[24])
		if !ok {
			return EventFrameFacts{}, false
		}
		facts.TerminalReasoning = append(facts.TerminalReasoning, EventTerminalReasoning{
			ID:               id,
			ItemIndex:        binary.LittleEndian.Uint64(terminal[16:24]),
			EncryptedContent: encrypted,
			Origin:           origin,
		})
	}
	if phaseCount > 0 {
		facts.Phases = make([]EventMessagePhase, 0, phaseCount)
	}
	for position := 0; position < phaseCount; position++ {
		base := eventFactsBytes + terminalCount*eventTerminalReasoningBytes + position*eventPhaseBytes
		phaseBlob := blob[base : base+eventPhaseBytes]
		state := phaseBlob[24]
		beforePresent := phaseBlob[25]
		if state < responsePhaseNull || state > responsePhaseValue || beforePresent > 1 ||
			phaseBlob[26] != 0 || phaseBlob[27] != 0 || phaseBlob[28] != 0 ||
			phaseBlob[29] != 0 || phaseBlob[30] != 0 || phaseBlob[31] != 0 {
			return EventFrameFacts{}, false
		}
		beforeValue := binary.LittleEndian.Uint64(phaseBlob[8:16])
		if beforePresent == 0 && beforeValue != 0 {
			return EventFrameFacts{}, false
		}
		phase := EventMessagePhase{Block: binary.LittleEndian.Uint64(phaseBlob[0:8])}
		if beforePresent != 0 {
			before := beforeValue
			phase.Before = &before
		}
		valueOffset := int(binary.LittleEndian.Uint32(phaseBlob[16:20]))
		valueLen := int(binary.LittleEndian.Uint32(phaseBlob[20:24]))
		switch state {
		case responsePhaseNull:
			if valueOffset != 0 || valueLen != 0 {
				return EventFrameFacts{}, false
			}
			phase.Phase = ResponsePhase{State: ResponsePhaseNull}
		case responsePhaseValue:
			value, ok := eventRecordString(strings, valueOffset, valueLen, true, copied)
			if !ok {
				return EventFrameFacts{}, false
			}
			phase.Phase = ResponsePhase{State: ResponsePhaseValue, Value: value}
		}
		facts.Phases = append(facts.Phases, phase)
	}
	if transformationCount > 0 {
		base := eventFactsBytes + terminalCount*eventTerminalReasoningBytes + phaseCount*eventPhaseBytes
		facts.InputTransformations = make([]ResponseInputTransformation, 0, transformationCount)
		for position := 0; position < transformationCount; position++ {
			transformation, ok := responseTransformationFromTag(blob[base+position])
			if !ok {
				return EventFrameFacts{}, false
			}
			facts.InputTransformations = append(facts.InputTransformations, transformation)
		}
	}
	facts.DroppedTool = flags&eventFactDroppedTool != 0
	facts.Recovered = flags&eventFactRecovered != 0
	return facts, true
}

func eventFactCounter(value int64) *int64 {
	counter := value
	return &counter
}

func eventProtocolFromTag(tag byte) (protocol.ID, bool) {
	switch tag {
	case 1:
		return protocol.OpenAIChat, true
	case 2:
		return protocol.OpenAIResponses, true
	case 3:
		return protocol.AnthropicMessages, true
	case 4:
		return protocol.Gemini, true
	case 5:
		return protocol.Ollama, true
	default:
		return "", false
	}
}

func eventStringField(section []byte, offsetBytes []byte, lengthBytes []byte, present bool, copied *int) (string, bool) {
	offset := int(binary.LittleEndian.Uint32(offsetBytes))
	length := int(binary.LittleEndian.Uint32(lengthBytes))
	return eventRecordString(section, offset, length, present, copied)
}

func eventRecordString(section []byte, offset, length int, present bool, copied *int) (string, bool) {
	if !present {
		return "", offset == 0 && length == 0
	}
	if offset < 0 || length < 0 || offset > len(section) || length > len(section)-offset {
		return "", false
	}
	if length > len(section)-*copied {
		return "", false
	}
	*copied += length
	return string(section[offset : offset+length]), true
}

func eventCounter(value uint64) *int64 {
	if value > math.MaxInt64 {
		return nil
	}
	counter := int64(value)
	return &counter
}

func malformedEvent() error {
	return &EventCodecError{Issue: EventCodecMalformed}
}

func editEvent() error {
	return &EventCodecError{Issue: EventCodecState, Detail: eventDetailEdit}
}

// encodeEventEdits materializes the finite edit envelope. The mask selects the
// presence bits; a value without its bit, a missing value, a field that cannot
// belong to any record kind, or both set and clear bits fails locally before
// the FFI call.
func encodeEventEdits(mask EventEditMask, edits EventEdits) ([]byte, error) {
	if mask&^EventEditMaskAll != 0 {
		return nil, editEvent()
	}
	if mask&EventEditSignature != 0 && mask&EventEditSignatureClear != 0 {
		return nil, editEvent()
	}
	if mask&EventEditStopSequence != 0 && mask&EventEditStopSequenceClear != 0 {
		return nil, editEvent()
	}
	if mask&EventEditText == 0 && edits.Text != "" ||
		mask&EventEditSignature == 0 && edits.Signature != "" ||
		mask&EventEditID == 0 && edits.ID != "" ||
		mask&EventEditName == 0 && edits.Name != "" ||
		mask&EventEditStopSequence == 0 && edits.StopSequence != "" {
		return nil, editEvent()
	}
	if mask&EventEditSignatureClear != 0 && edits.Signature != "" ||
		mask&EventEditStopSequenceClear != 0 && edits.StopSequence != "" {
		return nil, editEvent()
	}
	fixed := make([]byte, eventEditHeaderBytes)
	binary.LittleEndian.PutUint32(fixed[0:4], EventCodecFormatVersion)
	var presence uint16
	var strings []byte
	put := func(bit uint16, value string, offsetAt int) {
		presence |= bit
		binary.LittleEndian.PutUint32(fixed[offsetAt:offsetAt+4], uint32(len(strings)))
		binary.LittleEndian.PutUint32(fixed[offsetAt+4:offsetAt+8], uint32(len(value)))
		strings = append(strings, value...)
	}
	if mask&EventEditText != 0 {
		put(eventEditText, edits.Text, 8)
	}
	if mask&EventEditSignature != 0 {
		put(eventEditSignature, edits.Signature, 16)
	}
	if mask&EventEditID != 0 {
		put(eventEditID, edits.ID, 24)
	}
	if mask&EventEditName != 0 {
		put(eventEditName, edits.Name, 32)
	}
	if mask&EventEditStopSequence != 0 {
		put(eventEditStopSequence, edits.StopSequence, 40)
	}
	if len(fixed)+len(strings) > eventMaxEditBytes {
		return nil, ErrEventTooLarge
	}
	binary.LittleEndian.PutUint16(fixed[4:6], presence)
	return append(fixed, strings...), nil
}

// encodeEventRecord materializes one Go-owned record into the versioned
// little-endian envelope. It is immediately consumed by the synchronous FFI
// call and never retained by Rust.
func encodeEventRecord(record EventRecord) ([]byte, error) {
	if record.Kind == 0 || record.Kind > EventImage {
		return nil, malformedEvent()
	}
	if record.Kind != EventImage &&
		(record.ImageData != "" || record.ImageURL != "" || record.ImageMediaType != "") {
		return nil, malformedEvent()
	}
	fixed := make([]byte, eventRecordBytes)
	fixed[0] = byte(record.Kind)
	fixed[1] = byte(record.BlockKind)
	fixed[2] = byte(record.Finish)
	binary.LittleEndian.PutUint64(fixed[8:16], record.Block)
	binary.LittleEndian.PutUint64(fixed[24:32], record.ToolIndex)
	var presence uint16
	var strings []byte
	putField := func(bits uint16, value string, present bool, offsetAt, lengthAt int) error {
		if !present {
			if value != "" {
				return malformedEvent()
			}
			return nil
		}
		if len(strings) > math.MaxUint32 || len(value) > math.MaxUint32 {
			return ErrEventTooLarge
		}
		presence |= bits
		binary.LittleEndian.PutUint32(fixed[offsetAt:offsetAt+4], uint32(len(strings)))
		binary.LittleEndian.PutUint32(fixed[lengthAt:lengthAt+4], uint32(len(value)))
		strings = append(strings, value...)
		return nil
	}
	usageField := func(value *int64, bit uint16, slot int) error {
		if value == nil {
			return nil
		}
		if *value < 0 {
			return malformedEvent()
		}
		presence |= bit
		binary.LittleEndian.PutUint64(fixed[32+slot*8:40+slot*8], uint64(*value))
		return nil
	}
	switch record.Kind {
	case EventStart:
		if record.Text != "" || record.Signature != "" || record.HasSignature || record.ID != "" || record.Name != "" || record.StopSequence != "" || record.HasStopSequence || record.Block != 0 || record.ToolIndex != 0 {
			return nil, malformedEvent()
		}
	case EventBlockStart:
		if !validEventBlockKind(record.BlockKind) || record.Text != "" || record.HasSignature {
			return nil, malformedEvent()
		}
	case EventText:
		if !record.HasSignature && record.Signature != "" {
			return nil, malformedEvent()
		}
		if err := putField(1, record.Text, true, 72, 76); err != nil {
			return nil, err
		}
		if err := putField(2, record.Signature, record.HasSignature, 80, 84); err != nil {
			return nil, err
		}
	case EventThinking:
		if record.HasSignature || record.Signature != "" {
			return nil, malformedEvent()
		}
		if err := putField(1, record.Text, true, 72, 76); err != nil {
			return nil, err
		}
	case EventSignature:
		if !record.HasSignature {
			return nil, malformedEvent()
		}
		if err := putField(2, record.Signature, true, 80, 84); err != nil {
			return nil, err
		}
	case EventOpaque:
		if record.HasSignature {
			return nil, malformedEvent()
		}
		if err := putField(1, record.Text, true, 72, 76); err != nil {
			return nil, err
		}
	case EventToolStart:
		if err := putField(4, record.ID, true, 88, 92); err != nil {
			return nil, err
		}
		if err := putField(8, record.Name, true, 96, 100); err != nil {
			return nil, err
		}
		if err := putField(2, record.Signature, record.HasSignature, 80, 84); err != nil {
			return nil, err
		}
	case EventToolArgs:
		if record.HasSignature {
			return nil, malformedEvent()
		}
		if err := putField(1, record.Text, true, 72, 76); err != nil {
			return nil, err
		}
	case EventBlockEnd:
		if record.Text != "" || record.HasSignature {
			return nil, malformedEvent()
		}
	case EventUsageEvent:
		if record.Block != 0 || record.ToolIndex != 0 || record.Text != "" || record.HasSignature {
			return nil, malformedEvent()
		}
		if err := usageField(record.Usage.Input, 32, 0); err != nil {
			return nil, err
		}
		if err := usageField(record.Usage.Output, 64, 1); err != nil {
			return nil, err
		}
		if err := usageField(record.Usage.CachedRead, 128, 2); err != nil {
			return nil, err
		}
		if err := usageField(record.Usage.CacheWrite, 256, 3); err != nil {
			return nil, err
		}
		if err := usageField(record.Usage.Reasoning, 512, 4); err != nil {
			return nil, err
		}
	case EventFinish:
		if !validEventFinish(record.Finish) || record.Text != "" || record.HasSignature {
			return nil, malformedEvent()
		}
		if err := putField(16, record.StopSequence, record.HasStopSequence, 104, 108); err != nil {
			return nil, err
		}
	case EventImage:
		if record.BlockKind != 0 || record.ToolIndex != 0 ||
			record.Text != "" || record.Signature != "" || record.HasSignature ||
			record.ID != "" || record.Name != "" ||
			record.StopSequence != "" || record.HasStopSequence || record.Finish != 0 {
			return nil, malformedEvent()
		}
		switch {
		case record.ImageData == "" && record.ImageMediaType == "" && record.ImageURL == "":
			// The empty source is the fixed notice; it carries no fields.
		case record.ImageData != "" && record.ImageMediaType != "" && record.ImageURL == "":
			if err := putField(1, record.ImageData, true, 72, 76); err != nil {
				return nil, err
			}
			if err := putField(8, record.ImageMediaType, true, 96, 100); err != nil {
				return nil, err
			}
		case record.ImageData == "" && record.ImageMediaType == "" && record.ImageURL != "":
			if err := putField(4, record.ImageURL, true, 88, 92); err != nil {
				return nil, err
			}
		default:
			return nil, malformedEvent()
		}
	}
	binary.LittleEndian.PutUint16(fixed[4:6], presence)
	if eventRecordsHeaderBytes+len(fixed)+eventFactsBytes+len(strings) > eventMaxRecordsBlob {
		return nil, ErrEventTooLarge
	}
	blob := make([]byte, eventRecordsHeaderBytes, eventRecordsHeaderBytes+len(fixed)+eventFactsBytes+len(strings))
	binary.LittleEndian.PutUint32(blob[0:4], EventCodecFormatVersion)
	binary.LittleEndian.PutUint32(blob[4:8], 1)
	binary.LittleEndian.PutUint32(blob[8:12], uint32(len(strings)))
	binary.LittleEndian.PutUint32(blob[20:24], eventRecordsHeaderBytes+eventRecordBytes)
	binary.LittleEndian.PutUint32(blob[24:28], eventFactsBytes)
	blob = append(blob, fixed...)
	blob = append(blob, make([]byte, eventFactsBytes)...)
	blob = append(blob, strings...)
	return blob, nil
}

func parseEventStep(blob []byte) ([][]byte, error) {
	if len(blob) < 16 {
		return nil, malformedEvent()
	}
	if binary.LittleEndian.Uint32(blob[0:4]) != EventCodecFormatVersion {
		return nil, &EventCodecError{Issue: EventCodecState, Detail: eventDetailVersion}
	}
	count := int(binary.LittleEndian.Uint32(blob[4:8]))
	total := int(binary.LittleEndian.Uint32(blob[8:12]))
	flags := binary.LittleEndian.Uint32(blob[12:16])
	if count < 0 || total < 0 || total > eventMaxStepBytes || flags&^uint32(3) != 0 {
		return nil, malformedEvent()
	}
	expected := 16 + count*4 + total
	if expected < 16 || expected != len(blob) {
		return nil, malformedEvent()
	}
	frames := make([][]byte, 0, count)
	offset := 16
	for position := 0; position < count; position++ {
		if offset+4 > len(blob) {
			return nil, malformedEvent()
		}
		length := int(binary.LittleEndian.Uint32(blob[offset : offset+4]))
		offset += 4
		if length < 0 || length > len(blob)-offset {
			return nil, malformedEvent()
		}
		frame := append([]byte(nil), blob[offset:offset+length]...)
		frames = append(frames, frame)
		offset += length
	}
	if offset != len(blob) || total != len(blob)-16-count*4 {
		return nil, malformedEvent()
	}
	return frames, nil
}

func validEventBlockKind(kind EventBlockKind) bool {
	return kind >= EventBlockText && kind <= EventBlockTool
}

func validEventFinish(finish EventFinishReason) bool {
	return finish >= EventFinishStop && finish <= EventFinishRefusal
}
