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
	"sync"
	"unicode/utf8"
	"unsafe"
)

// ChatResponseFormatVersion is the fixed legacy Chat projection envelope
// version this Go wrapper and the linked Rust codec agree on. Version 3 carries
// the legacy-observed non-null top-level usage token, so the legacy RawUsage
// side channel never needs a Go JSON parse. Older linked layouts are rejected at startup. It
// is independent of ABIVersion, of the stream event format, of the non-stream
// response event envelope, and of the conversation request schema.
const ChatResponseFormatVersion uint32 = 3

// The Chat projection envelope mirrors the Rust protocol bounds. They are
// independent of the decision codec's 32 MiB aggregate and of every other
// conversation bound.
const (
	// ChatResponseMaxStreamBytes is the largest single SSE data payload the
	// streaming projector accepts.
	ChatResponseMaxStreamBytes = 1 << 20
	// ChatResponseMaxBodyBytes is the largest complete Chat body the
	// non-streaming projector accepts.
	ChatResponseMaxBodyBytes = 32 << 20
	// ChatResponseMaxReasoningFieldBytes bounds the configured reasoning
	// member name.
	ChatResponseMaxReasoningFieldBytes = 1024
	// ChatResponseMaxModelBytes bounds one declared model observation.
	ChatResponseMaxModelBytes = 256
	// ChatResponseMaxOccurrences is the largest number of ordered occurrence
	// facts in one projection.
	ChatResponseMaxOccurrences = 65536
	// ChatResponseMaxRetainedBytes is the bound on owned fact strings.
	ChatResponseMaxRetainedBytes = 64 << 20
	// ChatResponseMaxRewrittenBytes is the bound on one Rust-encoded
	// replacement data payload.
	ChatResponseMaxRewrittenBytes = 32 << 20
	// ChatResponseMaxRawUsageBytes is the bound on the observed raw usage
	// token.
	ChatResponseMaxRawUsageBytes = 32 << 20
	// ChatResponseMaxProjectionBytes is the aggregate envelope refusal checked
	// before any section is sliced. Each section has its own tighter bound.
	ChatResponseMaxProjectionBytes = ChatResponseMaxRetainedBytes +
		ChatResponseMaxRewrittenBytes +
		ChatResponseMaxRawUsageBytes +
		ChatResponseMaxOccurrences*chatResponseOccurrenceBytes +
		chatResponseHeaderBytes
)

const (
	chatResponseHeaderBytes           = 128
	chatResponseOccurrenceBytes       = 64
	chatResponseDiagnosticHeaderBytes = 48
	chatResponseMaxFieldBytes         = 64
	chatResponseCollisionHeaderBytes  = 12
	chatResponseMaxCollisionBytes     = chatResponseCollisionHeaderBytes + ChatResponseMaxModelBytes
	chatResponseMaxSentenceBytes      = 256
)

// Compile-time parity with the C header. A mismatch makes the array index
// invalid instead of silently accepting a different bound or code value.
var (
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_FORMAT_VERSION)-ChatResponseFormatVersion]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_MAX_STREAM_BYTES)-uint32(ChatResponseMaxStreamBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_MAX_BODY_BYTES)-uint32(ChatResponseMaxBodyBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_MAX_REASONING_FIELD_BYTES)-uint32(ChatResponseMaxReasoningFieldBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_MAX_MODEL_BYTES)-uint32(ChatResponseMaxModelBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_MAX_OCCURRENCES)-uint32(ChatResponseMaxOccurrences)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_MAX_RETAINED_BYTES)-uint32(ChatResponseMaxRetainedBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_MAX_REWRITTEN_BYTES)-uint32(ChatResponseMaxRewrittenBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_MAX_RAW_USAGE_BYTES)-uint32(ChatResponseMaxRawUsageBytes)]
	_ = [1]struct{}{}[uint64(C.SLUICE_CHAT_RESPONSE_MAX_PROJECTION_BYTES)-uint64(ChatResponseMaxProjectionBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_DIAGNOSTIC_BYTES)-uint32(chatResponseDiagnosticHeaderBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_MAX_FIELD_BYTES)-uint32(chatResponseMaxFieldBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_COLLISION_BYTES)-uint32(chatResponseCollisionHeaderBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_MAX_COLLISION_BYTES)-uint32(chatResponseMaxCollisionBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_CODE_MALFORMED)-uint32(ChatCodecMalformed)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_CODE_VERSION)-uint32(ChatCodecVersion)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_CODE_TOO_LARGE)-uint32(ChatCodecTooLarge)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_CODE_SHAPE)-uint32(ChatCodecShape)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RESPONSE_CODE_REASONING_COLLISION)-uint32(ChatCodecReasoningCollision)]
)

// Envelope header flags.
const (
	chatResponseFlagOutputUnchanged uint32 = 1
	chatResponseFlagUsageOnly       uint32 = 2
	chatResponseFlagHasChoice       uint32 = 4
	chatResponseFlagRawUsage        uint32 = 8
	chatResponseFlagMask                   = chatResponseFlagOutputUnchanged |
		chatResponseFlagUsageOnly |
		chatResponseFlagHasChoice |
		chatResponseFlagRawUsage
)

// Model states.
const (
	chatResponseModelAbsent uint8 = iota
	chatResponseModelDeclared
	chatResponseModelInvalid
)

// Semantic fact bits.
const (
	chatResponseSemanticContent uint8 = 1 << iota
	chatResponseSemanticReasoning
	chatResponseSemanticTool
	chatResponseSemanticRefusal
	chatResponseSemanticMask = chatResponseSemanticContent |
		chatResponseSemanticReasoning |
		chatResponseSemanticTool |
		chatResponseSemanticRefusal
)

// Answer kind tags.
const (
	chatResponseAnswerNone uint8 = iota
	chatResponseAnswerText
	chatResponseAnswerReasoning
	chatResponseAnswerTool
	chatResponseAnswerUnsupported
)

// Finish class tags. Zero means the class was not observed.
const (
	chatResponseFinishAbsent uint8 = iota
	chatResponseFinishStop
	chatResponseFinishLength
	chatResponseFinishToolCalls
	chatResponseFinishContentFilter
	chatResponseFinishFunctionCall
	chatResponseFinishOther
)

// Tool-order field tags. Zero means the field was not observed.
const (
	chatResponseToolOrderAbsent uint8 = iota
	chatResponseToolOrderID
	chatResponseToolOrderName
	chatResponseToolOrderArguments
	chatResponseToolOrderCustomInput
)

// Usage state tags.
const (
	chatResponseUsageMissing uint8 = iota
	chatResponseUsagePartial
	chatResponseUsageComplete
	chatResponseUsageInvalid
)

// Usage counter presence bits.
const (
	chatResponseUsageInput uint8 = 1 << iota
	chatResponseUsageOutput
	chatResponseUsageCachedRead
	chatResponseUsageReasoning
	chatResponseUsageMask = chatResponseUsageInput |
		chatResponseUsageOutput |
		chatResponseUsageCachedRead |
		chatResponseUsageReasoning
)

// Occurrence kind tags.
const (
	chatResponseOccurrenceText uint8 = iota + 1
	chatResponseOccurrenceRefusal
	chatResponseOccurrenceThinking
	chatResponseOccurrenceToolArguments
)

// Occurrence field tags.
const (
	chatResponseOccurrenceFieldContent uint8 = iota + 1
	chatResponseOccurrenceFieldRefusal
	chatResponseOccurrenceFieldReasoning
	chatResponseOccurrenceFieldToolArguments
)

// Container tags.
const (
	chatResponseContainerMessage uint8 = iota + 1
	chatResponseContainerDelta
)

// ChatCodecIssue is one fixed, non-textual Chat projection failure category.
// The values and numbers match the Rust Chat event vocabulary.
type ChatCodecIssue int

const (
	ChatCodecMalformed ChatCodecIssue = iota + 1
	ChatCodecVersion
	ChatCodecTooLarge
	ChatCodecShape
	ChatCodecReasoningCollision
)

func (i ChatCodecIssue) String() string {
	switch i {
	case ChatCodecMalformed:
		return "malformed"
	case ChatCodecVersion:
		return "version"
	case ChatCodecTooLarge:
		return "too large"
	case ChatCodecShape:
		return "shape"
	case ChatCodecReasoningCollision:
		return "reasoning field collision"
	default:
		return "unknown"
	}
}

// ChatCodecError is one typed Chat projection outcome. Detail is a fixed
// diagnostic chosen by the Rust codec or this wrapper; it never contains an
// upstream value, response text, or a client field key. Model is the declared
// model fact observed before a reasoning-collision failure; every other issue
// leaves it absent.
type ChatCodecError struct {
	Issue  ChatCodecIssue
	Shape  *ChatShapeError
	Model  ChatModelFact
	Detail string
}

func (e *ChatCodecError) Error() string {
	if e.Shape != nil {
		return fmt.Sprintf("chat response shape %s", e.Shape.Issue)
	}
	if e.Detail == "" {
		return fmt.Sprintf("chat response %s", e.Issue)
	}
	return fmt.Sprintf("chat response %s: %s", e.Issue, e.Detail)
}

// IsChatCodecError reports whether err is a typed Chat projection outcome.
func IsChatCodecError(err error) bool {
	var failure *ChatCodecError
	return errors.As(err, &failure)
}

// ErrChatResponseTooLarge reports an input, retained payload, occurrence
// section or projection envelope over its documented independent bound. It is
// distinct from ErrTooLarge, ErrEventTooLarge and ErrResponseEventsTooLarge.
var ErrChatResponseTooLarge = errors.New("chat projection exceeds a documented bound")

// ChatShapeIssue is one fixed structural rejection category. The values and
// reason strings match the Rust projector and the legacy Go diagnostic.
type ChatShapeIssue int

const (
	ChatShapeInvalidUTF8 ChatShapeIssue = iota + 1
	ChatShapeInvalidJSON
	ChatShapeDuplicateKey
	ChatShapeJSONDepthExceeded
	ChatShapeTopNotObject
	ChatShapeErrorField
	ChatShapeChoicesInvalid
	ChatShapeUsageInvalid
	ChatShapeChoicesCount
	ChatShapeChoiceInvalid
	ChatShapeChoiceIndexInvalid
	ChatShapeContainerInvalid
	ChatShapeFinishReasonInvalid
	ChatShapeRoleInvalid
	ChatShapeRoleMissing
	ChatShapeContentInvalid
	ChatShapeContentMissing
	ChatShapeToolCallsInvalid
	ChatShapeToolCallInvalid
	ChatShapeToolIndexInvalid
	ChatShapeToolFieldInvalid
	ChatShapeToolTypeInvalid
	ChatShapeToolFunctionInvalid
	ChatShapeToolFunctionFieldInvalid
	ChatShapeToolIdentityIDConflict
	ChatShapeToolIdentityNameConflict
	ChatShapeToolIdentityBudget
)

func (i ChatShapeIssue) String() string {
	switch i {
	case ChatShapeInvalidUTF8:
		return "invalid_utf8"
	case ChatShapeInvalidJSON:
		return "invalid_json"
	case ChatShapeDuplicateKey:
		return "duplicate_key"
	case ChatShapeJSONDepthExceeded:
		return "json_depth_exceeded"
	case ChatShapeTopNotObject:
		return "top_not_object"
	case ChatShapeErrorField:
		return "error_field"
	case ChatShapeChoicesInvalid:
		return "choices_invalid"
	case ChatShapeUsageInvalid:
		return "usage_invalid"
	case ChatShapeChoicesCount:
		return "choices_count"
	case ChatShapeChoiceInvalid:
		return "choice_invalid"
	case ChatShapeChoiceIndexInvalid:
		return "choice_index_invalid"
	case ChatShapeContainerInvalid:
		return "container_invalid"
	case ChatShapeFinishReasonInvalid:
		return "finish_reason_invalid"
	case ChatShapeRoleInvalid:
		return "role_invalid"
	case ChatShapeRoleMissing:
		return "role_missing"
	case ChatShapeContentInvalid:
		return "content_invalid"
	case ChatShapeContentMissing:
		return "content_missing"
	case ChatShapeToolCallsInvalid:
		return "tool_calls_invalid"
	case ChatShapeToolCallInvalid:
		return "tool_call_invalid"
	case ChatShapeToolIndexInvalid:
		return "tool_index_invalid"
	case ChatShapeToolFieldInvalid:
		return "tool_field_invalid"
	case ChatShapeToolTypeInvalid:
		return "tool_type_invalid"
	case ChatShapeToolFunctionInvalid:
		return "tool_function_invalid"
	case ChatShapeToolFunctionFieldInvalid:
		return "tool_function_field_invalid"
	case ChatShapeToolIdentityIDConflict:
		return "tool_identity_id_conflict"
	case ChatShapeToolIdentityNameConflict:
		return "tool_identity_name_conflict"
	case ChatShapeToolIdentityBudget:
		return "tool_identity_budget"
	default:
		return "unknown"
	}
}

// ChatContentIssue is one fixed content-part normalization detail. It refines
// ChatShapeContentInvalid and never carries an observed value.
type ChatContentIssue int

const (
	ChatContentNotArray ChatContentIssue = iota + 1
	ChatContentPartNotObject
	ChatContentPartTypeMissing
	ChatContentPartTypeInvalid
	ChatContentUnsupportedPartType
	ChatContentUnsupportedPartField
	ChatContentTextMissing
	ChatContentTextInvalid
	ChatContentAnnotationsUnsupported
	ChatContentThinkingMissing
	ChatContentThinkingInvalid
	ChatContentThinkingChunk
	ChatContentClosedInvalid
	ChatContentSignatureInvalid
	ChatContentLegacyRefusalPart
	ChatContentTwoReasoningFields
	ChatContentReasoningFieldInvalid
	ChatContentReasoningConflict
)

func (i ChatContentIssue) String() string {
	switch i {
	case ChatContentNotArray:
		return "not_array"
	case ChatContentPartNotObject:
		return "part_not_object"
	case ChatContentPartTypeMissing:
		return "part_type_missing"
	case ChatContentPartTypeInvalid:
		return "part_type_invalid"
	case ChatContentUnsupportedPartType:
		return "unsupported_part_type"
	case ChatContentUnsupportedPartField:
		return "unsupported_part_field"
	case ChatContentTextMissing:
		return "text_missing"
	case ChatContentTextInvalid:
		return "text_invalid"
	case ChatContentAnnotationsUnsupported:
		return "annotations_unsupported"
	case ChatContentThinkingMissing:
		return "thinking_missing"
	case ChatContentThinkingInvalid:
		return "thinking_invalid"
	case ChatContentThinkingChunk:
		return "thinking_chunk"
	case ChatContentClosedInvalid:
		return "closed_invalid"
	case ChatContentSignatureInvalid:
		return "signature_invalid"
	case ChatContentLegacyRefusalPart:
		return "legacy_refusal_part"
	case ChatContentTwoReasoningFields:
		return "two_reasoning_fields"
	case ChatContentReasoningFieldInvalid:
		return "reasoning_field_invalid"
	case ChatContentReasoningConflict:
		return "reasoning_conflict"
	default:
		return "unknown"
	}
}

// ChatShapeError is one bounded shape rejection. Field is a fixed protocol
// member name; ChoiceIndex and ToolIndex are nil when the frame did not reach
// that element. No observed value is retained.
type ChatShapeError struct {
	Issue        ChatShapeIssue
	Content      ChatContentIssue
	ChoiceIndex  *uint64
	ToolIndex    *uint64
	Field        string
	FieldPresent bool
	FieldNull    bool
}

// ChatModelState is the tri-state declared-model observation.
type ChatModelState uint8

const (
	ChatModelAbsent ChatModelState = iota
	ChatModelDeclared
	ChatModelInvalid
)

// ChatModelFact is one declared-model observation. Model is set only for
// ChatModelDeclared; an invalid declaration retains no value.
type ChatModelFact struct {
	State ChatModelState
	Model string
}

// ChatUsageState is the native Chat usage completeness state.
type ChatUsageState uint8

const (
	ChatUsageMissing ChatUsageState = iota
	ChatUsagePartial
	ChatUsageComplete
	ChatUsageInvalid
)

// ChatUsageFacts is one original usage observation. A nil counter means it was
// absent; it is never replaced by zero. Present distinguishes an absent usage
// member from a present empty or zero report. Null preserves an explicit
// JSON null. Invalid clears every counter.
type ChatUsageFacts struct {
	Present    bool
	Null       bool
	State      ChatUsageState
	Input      *int64
	Output     *int64
	CachedRead *int64
	Reasoning  *int64
}

// ChatErrorFacts is the bounded top-level error observation. Message text and
// failure classification stay with the Go policy layer; Status only recognizes
// an exact three-digit numeric or quoted string code.
type ChatErrorFacts struct {
	Present   bool
	Null      bool
	Object    bool
	HasStatus bool
	Status    uint16
}

// ChatSemanticFacts is the normalized pre-transform output shape.
type ChatSemanticFacts struct {
	Content   bool
	Reasoning bool
	Tool      bool
	Refusal   bool
}

// ChatAnswerKind classifies one streaming attempt for the answer window.
type ChatAnswerKind uint8

const (
	ChatAnswerNone ChatAnswerKind = iota
	ChatAnswerText
	ChatAnswerReasoning
	ChatAnswerTool
	ChatAnswerUnsupported
)

// ChatAnswerFacts mirrors inspectChatAnswer. The policy decision stays in Go.
type ChatAnswerFacts struct {
	Kind   ChatAnswerKind
	Text   bool
	Branch *uint64
}

// ChatFinishClass is the bounded finish vocabulary.
type ChatFinishClass uint8

const (
	ChatFinishAbsent ChatFinishClass = iota
	ChatFinishStop
	ChatFinishLength
	ChatFinishToolCalls
	ChatFinishContentFilter
	ChatFinishFunctionCall
	ChatFinishOther
)

// ChatFinishFacts is one valid finish observation. The raw value is retained
// as an observation only; Class is what diagnostics and policy may consume.
type ChatFinishFacts struct {
	Choice uint64
	Value  string
	Class  ChatFinishClass
}

// ChatToolOrderField is the first meaningful tool-delta field.
type ChatToolOrderField uint8

const (
	ChatToolOrderFieldAbsent ChatToolOrderField = iota
	ChatToolOrderFieldID
	ChatToolOrderFieldName
	ChatToolOrderFieldArguments
	ChatToolOrderFieldCustomInput
)

// ChatToolOrderFacts are the two per-frame facts the Go tool-frame tracker
// reads. Frame ordinals stay with the caller/tracker.
type ChatToolOrderFacts struct {
	Finish    ChatFinishClass
	ToolField ChatToolOrderField
}

// ChatOccurrenceKind is one occurrence channel.
type ChatOccurrenceKind uint8

const (
	ChatOccurrenceText ChatOccurrenceKind = iota + 1
	ChatOccurrenceRefusal
	ChatOccurrenceThinking
	ChatOccurrenceToolArguments
)

// ChatOccurrenceField is the exact effective member that carried one
// occurrence.
type ChatOccurrenceField uint8

const (
	ChatOccurrenceFieldContent ChatOccurrenceField = iota + 1
	ChatOccurrenceFieldRefusal
	ChatOccurrenceFieldReasoning
	ChatOccurrenceFieldToolArguments
)

// ChatContainerKind distinguishes a non-stream message from a stream delta.
type ChatContainerKind uint8

const (
	ChatContainerMessage ChatContainerKind = iota + 1
	ChatContainerDelta
)

// ChatSourceScope is the opaque 32-byte SHA-256 binding between one projection
// and the exact source payload it was produced from. Go copies it from a
// projection occurrence into the edited image; the Rust renderer rejects an
// image whose scope does not match the source it re-projects.
type ChatSourceScope [32]byte

// ChatOccurrence is one ordered, immutable text occurrence fact. ID is the
// stable occurrence position in this projection; the caller may use it as a
// key when mutating its own copy. Container, Choice, Tool and Call address the
// wire path without re-parsing the envelope. Source binds the occurrence to the
// exact projected payload and must survive an edit unchanged.
type ChatOccurrence struct {
	ID        uint32
	Kind      ChatOccurrenceKind
	Field     ChatOccurrenceField
	FieldName string
	Container ChatContainerKind
	Choice    uint64
	Tool      *uint64
	Call      *uint64
	Value     string
	Source    ChatSourceScope
}

// ChatFacts are the bounded facts one projection produces.
type ChatFacts struct {
	Model       ChatModelFact
	Usage       ChatUsageFacts
	RawUsage    []byte
	Error       ChatErrorFacts
	Occurrences []ChatOccurrence
	Semantic    ChatSemanticFacts
	Answer      ChatAnswerFacts
	Finish      *ChatFinishFacts
	ToolOrder   ChatToolOrderFacts
	UsageOnly   bool
	Choice      *uint64
}

// ChatProjection is one projected Chat data payload. When Unchanged is true the
// caller forwards its original bytes; otherwise Rewritten holds the exact
// replacement payload and is never empty. The caller owns every value. Source is
// the opaque binding to the exact projected payload; it is copied onto every
// occurrence and must survive an edit image into RenderChatResponse. Error
// message text is not retained: Error carries only the typed
// presence/null/object/status observation.
type ChatProjection struct {
	Facts     ChatFacts
	Unchanged bool
	Rewritten []byte
	Source    ChatSourceScope
}

// ChatResponseFormat reports the linked library's Chat projection envelope
// version.
func ChatResponseFormat() uint32 {
	return uint32(C.sluice_chat_response_format_v1())
}

func verifyChatResponseFormat(actual uint32) error {
	if actual == ChatResponseFormatVersion {
		return nil
	}
	return fmt.Errorf("chat response format mismatch: Core requires %d, linked sluice-ffi reports %d; rebuild the Rust static library and Core from the same commit (go run ./scripts/build-ffi --target <host>)", ChatResponseFormatVersion, actual)
}

// ProjectChatResponse projects one Chat body or SSE data payload through the
// linked Rust projector. stream selects the per-frame bounds and container
// name; reasoningField is the configured upstream reasoning member, with the
// empty string selecting canonical reasoning_content.
//
// For streaming frames that need the projector's cross-frame tool identity
// state, use NewChatResponseStream instead; this one-shot form validates one
// frame in isolation.
//
// The returned facts are Go-owned: every string and byte slice is copied before
// the Rust allocation is released. Go never parses the upstream Chat document.
func ProjectChatResponse(stream bool, reasoningField string, data []byte) (ChatProjection, error) {
	if len(reasoningField) > ChatResponseMaxReasoningFieldBytes {
		return ChatProjection{}, ErrChatResponseTooLarge
	}
	limit := ChatResponseMaxBodyBytes
	if stream {
		limit = ChatResponseMaxStreamBytes
	}
	if len(data) > limit {
		return ChatProjection{}, ErrChatResponseTooLarge
	}
	streamFlag := C.uint32_t(0)
	if stream {
		streamFlag = 1
	}
	var out C.SluiceChatResponseOutput
	transport := C.sluice_chat_response_project_v1(
		streamFlag,
		stringPointer(reasoningField), C.size_t(len(reasoningField)),
		bytePointer(data), C.size_t(len(data)),
		&out,
	)
	runtime.KeepAlive(reasoningField)
	runtime.KeepAlive(data)
	if err := classifyChatResponseTransport(transport); err != nil {
		releaseChatResponse(&out)
		return ChatProjection{}, err
	}
	return finishChatResponse(&out)
}

// ChatResponseStream is one streaming Chat projector. It keeps the cross-frame
// tool identity state, so frames must be projected in order.
//
// A value copy shares the handle and close state with the original. Closing any
// copy closes every copy, repeats are no-ops, and the Rust handle is freed
// exactly once. Project and Close serialize on the shared owner, so a Close
// racing with Project cannot free a handle still in use. Frame ordering across
// concurrent Project calls remains the caller's responsibility.
type ChatResponseStream struct {
	owner *chatResponseStreamOwner
}

type chatResponseStreamOwner struct {
	mu     sync.Mutex
	handle *C.SluiceChatResponseStream
}

// chatResponseStreamFree is the release seam for same-package tests; production
// calls the linked free exactly once from Close.
var chatResponseStreamFree = func(handle unsafe.Pointer) {
	C.sluice_chat_response_stream_free_v1((*C.SluiceChatResponseStream)(handle))
}

// NewChatResponseStream creates one streaming projector. reasoningField is the
// configured upstream reasoning member, with the empty string selecting
// canonical reasoning_content.
func NewChatResponseStream(reasoningField string) (*ChatResponseStream, error) {
	if len(reasoningField) > ChatResponseMaxReasoningFieldBytes {
		return nil, ErrChatResponseTooLarge
	}
	var handle *C.SluiceChatResponseStream
	transport := C.sluice_chat_response_stream_new_v1(
		stringPointer(reasoningField), C.size_t(len(reasoningField)),
		&handle,
	)
	runtime.KeepAlive(reasoningField)
	if err := classifyChatResponseTransport(transport); err != nil {
		if handle != nil {
			C.sluice_chat_response_stream_free_v1(handle)
		}
		return nil, err
	}
	if handle == nil {
		return nil, ErrInvalidArgument
	}
	return &ChatResponseStream{owner: &chatResponseStreamOwner{handle: handle}}, nil
}

// Project projects one Chat SSE data payload and returns Go-owned facts. The
// shared handle keeps the cross-frame tool identity state between calls.
func (s *ChatResponseStream) Project(data []byte) (ChatProjection, error) {
	if s == nil || s.owner == nil {
		return ChatProjection{}, ErrInvalidArgument
	}
	transport, out, err := s.owner.project(data)
	if err != nil {
		return ChatProjection{}, err
	}
	if err := classifyChatResponseTransport(transport); err != nil {
		releaseChatResponse(&out)
		return ChatProjection{}, err
	}
	return finishChatResponse(&out)
}

func (o *chatResponseStreamOwner) project(data []byte) (C.uint32_t, C.SluiceChatResponseOutput, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out C.SluiceChatResponseOutput
	if o.handle == nil {
		return 0, out, ErrInvalidArgument
	}
	if len(data) > ChatResponseMaxStreamBytes {
		return 0, out, ErrChatResponseTooLarge
	}
	transport := C.sluice_chat_response_stream_project_v1(
		o.handle,
		bytePointer(data), C.size_t(len(data)),
		&out,
	)
	runtime.KeepAlive(data)
	return transport, out, nil
}

// Close frees the Rust handle. It is safe to call more than once, on any copy,
// including concurrently with Project.
func (s *ChatResponseStream) Close() {
	if s == nil || s.owner == nil {
		return
	}
	s.owner.close()
}

func (o *chatResponseStreamOwner) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	handle := o.handle
	if handle == nil {
		return
	}
	// Detach first so a re-entrant or concurrent Close observes the closure,
	// then release the one handle while the owner still serializes Project.
	o.handle = nil
	chatResponseStreamFree(unsafe.Pointer(handle))
}

func finishChatResponse(out *C.SluiceChatResponseOutput) (ChatProjection, error) {
	defer releaseChatResponse(out)
	if out.code != 0 {
		return ChatProjection{}, chatResponseFailure(out)
	}
	if out.len > C.SLUICE_CHAT_RESPONSE_MAX_PROJECTION_BYTES {
		return ChatProjection{}, ErrChatResponseTooLarge
	}
	if out.len == 0 {
		return ChatProjection{}, ErrInvalidArgument
	}
	if out.data == nil {
		return ChatProjection{}, ErrInvalidArgument
	}
	return parseChatResponseProjection(unsafe.Slice((*byte)(unsafe.Pointer(out.data)), int(out.len)))
}

func releaseChatResponse(out *C.SluiceChatResponseOutput) {
	if out.data != nil {
		C.sluice_ffi_buffer_free(out.data, out.len)
		out.data = nil
		out.len = 0
	}
}

func classifyChatResponseTransport(transport C.uint32_t) error {
	switch uint32(transport) {
	case uint32(C.SLUICE_FFI_STATUS_OK):
		return nil
	case uint32(C.SLUICE_FFI_STATUS_TOO_LARGE):
		return ErrChatResponseTooLarge
	case uint32(C.SLUICE_FFI_STATUS_PANIC):
		return ErrPanic
	default:
		return ErrInvalidArgument
	}
}

func chatResponseFailure(out *C.SluiceChatResponseOutput) error {
	issue, ok := chatCodecIssue(uint32(out.code))
	if !ok {
		return ErrInvalidArgument
	}
	switch issue {
	case ChatCodecShape:
		if out.data == nil || out.len < chatResponseDiagnosticHeaderBytes ||
			out.len > chatResponseDiagnosticHeaderBytes+chatResponseMaxFieldBytes {
			return ErrInvalidArgument
		}
		shape, err := parseChatShapeDiagnostic(unsafe.Slice((*byte)(unsafe.Pointer(out.data)), int(out.len)))
		if err != nil {
			return ErrInvalidArgument
		}
		return &ChatCodecError{Issue: ChatCodecShape, Shape: &shape}
	case ChatCodecReasoningCollision:
		if out.data == nil || out.len < chatResponseCollisionHeaderBytes ||
			out.len > chatResponseMaxCollisionBytes {
			return ErrInvalidArgument
		}
		model, err := parseChatCollisionDiagnostic(unsafe.Slice((*byte)(unsafe.Pointer(out.data)), int(out.len)))
		if err != nil {
			return ErrInvalidArgument
		}
		return &ChatCodecError{
			Issue:  ChatCodecReasoningCollision,
			Model:  model,
			Detail: "configured reasoning field collided with an existing member",
		}
	case ChatCodecMalformed, ChatCodecVersion, ChatCodecTooLarge:
		detail := ""
		if out.len != 0 {
			if out.data == nil || out.len > chatResponseMaxSentenceBytes {
				return ErrInvalidArgument
			}
			detail = string(unsafe.Slice((*byte)(unsafe.Pointer(out.data)), int(out.len)))
		}
		return &ChatCodecError{Issue: issue, Detail: detail}
	default:
		return ErrInvalidArgument
	}
}

func parseChatShapeDiagnostic(blob []byte) (ChatShapeError, error) {
	if len(blob) < chatResponseDiagnosticHeaderBytes {
		return ChatShapeError{}, chatMalformed("chat shape diagnostic is truncated")
	}
	if binary.LittleEndian.Uint32(blob[0:4]) != ChatResponseFormatVersion {
		return ChatShapeError{}, &ChatCodecError{
			Issue:  ChatCodecVersion,
			Detail: "chat shape diagnostic version is not supported",
		}
	}
	issue, ok := chatShapeIssueFromCode(uint32(binary.LittleEndian.Uint32(blob[4:8])))
	if !ok {
		return ChatShapeError{}, chatMalformed("chat shape issue is not recognized")
	}
	var content ChatContentIssue
	if code := binary.LittleEndian.Uint32(blob[8:12]); code != 0 {
		content, ok = chatContentIssueFromCode(code)
		if !ok {
			return ChatShapeError{}, chatMalformed("chat content issue is not recognized")
		}
	}
	fieldPresent := binary.LittleEndian.Uint32(blob[12:16])
	fieldNull := binary.LittleEndian.Uint32(blob[16:20])
	if fieldPresent > 1 || fieldNull > 1 {
		return ChatShapeError{}, chatMalformed("chat shape field flags are not recognized")
	}
	if fieldNull == 1 && fieldPresent == 0 {
		return ChatShapeError{}, chatMalformed("null chat shape field was not present")
	}
	fieldLen := int(binary.LittleEndian.Uint32(blob[20:24]))
	if fieldLen > chatResponseMaxFieldBytes {
		return ChatShapeError{}, ErrChatResponseTooLarge
	}
	if len(blob) != chatResponseDiagnosticHeaderBytes+fieldLen {
		return ChatShapeError{}, chatMalformed("chat shape diagnostic length does not match its field")
	}
	if binary.LittleEndian.Uint32(blob[40:44]) != 0 || binary.LittleEndian.Uint32(blob[44:48]) != 0 {
		return ChatShapeError{}, chatMalformed("chat shape diagnostic reserved bytes are not zero")
	}
	field := ""
	if fieldLen != 0 {
		value := blob[chatResponseDiagnosticHeaderBytes:]
		if !utf8.Valid(value) {
			return ChatShapeError{}, chatMalformed("chat shape field is not UTF-8")
		}
		field = string(value)
	} else if fieldPresent != 0 || fieldNull != 0 {
		return ChatShapeError{}, chatMalformed("absent chat shape field carried flags")
	}
	return ChatShapeError{
		Issue:        issue,
		Content:      content,
		ChoiceIndex:  chatOptionalUint64(binary.LittleEndian.Uint64(blob[24:32])),
		ToolIndex:    chatOptionalUint64(binary.LittleEndian.Uint64(blob[32:40])),
		Field:        field,
		FieldPresent: fieldPresent == 1,
		FieldNull:    fieldNull == 1,
	}, nil
}

// parseChatCollisionDiagnostic decodes the fixed declared-model fact carried by
// a reasoning-collision failure. It never carries an upstream message.
func parseChatCollisionDiagnostic(blob []byte) (ChatModelFact, error) {
	if len(blob) < chatResponseCollisionHeaderBytes {
		return ChatModelFact{}, chatMalformed("chat collision diagnostic is truncated")
	}
	if binary.LittleEndian.Uint32(blob[0:4]) != ChatResponseFormatVersion {
		return ChatModelFact{}, &ChatCodecError{
			Issue:  ChatCodecVersion,
			Detail: "chat collision diagnostic version is not supported",
		}
	}
	if blob[5] != 0 || blob[6] != 0 || blob[7] != 0 {
		return ChatModelFact{}, chatMalformed("chat collision diagnostic reserved bytes are not zero")
	}
	length := int(binary.LittleEndian.Uint32(blob[8:12]))
	if length > ChatResponseMaxModelBytes {
		return ChatModelFact{}, ErrChatResponseTooLarge
	}
	if len(blob) != chatResponseCollisionHeaderBytes+length {
		return ChatModelFact{}, chatMalformed("chat collision diagnostic length does not match its model")
	}
	model := blob[chatResponseCollisionHeaderBytes:]
	switch blob[4] {
	case chatResponseModelAbsent:
		if length != 0 {
			return ChatModelFact{}, chatMalformed("absent colliding chat model carried bytes")
		}
		return ChatModelFact{State: ChatModelAbsent}, nil
	case chatResponseModelInvalid:
		if length != 0 {
			return ChatModelFact{}, chatMalformed("invalid colliding chat model carried bytes")
		}
		return ChatModelFact{State: ChatModelInvalid}, nil
	case chatResponseModelDeclared:
		if length == 0 {
			return ChatModelFact{}, chatMalformed("declared colliding chat model is empty")
		}
		if !utf8.Valid(model) {
			return ChatModelFact{}, chatMalformed("declared colliding chat model is not UTF-8")
		}
		return ChatModelFact{State: ChatModelDeclared, Model: string(model)}, nil
	default:
		return ChatModelFact{}, chatMalformed("chat collision model state is not recognized")
	}
}

func chatOptionalUint64(value uint64) *uint64 {
	if value == math.MaxUint64 {
		return nil
	}
	return &value
}

func chatMalformed(detail string) error {
	return &ChatCodecError{Issue: ChatCodecMalformed, Detail: detail}
}

func chatCodecIssue(code uint32) (ChatCodecIssue, bool) {
	switch code {
	case uint32(C.SLUICE_CHAT_RESPONSE_CODE_MALFORMED):
		return ChatCodecMalformed, true
	case uint32(C.SLUICE_CHAT_RESPONSE_CODE_VERSION):
		return ChatCodecVersion, true
	case uint32(C.SLUICE_CHAT_RESPONSE_CODE_TOO_LARGE):
		return ChatCodecTooLarge, true
	case uint32(C.SLUICE_CHAT_RESPONSE_CODE_SHAPE):
		return ChatCodecShape, true
	case uint32(C.SLUICE_CHAT_RESPONSE_CODE_REASONING_COLLISION):
		return ChatCodecReasoningCollision, true
	default:
		return 0, false
	}
}

func chatShapeIssueFromCode(code uint32) (ChatShapeIssue, bool) {
	if code == 0 || code > uint32(ChatShapeToolIdentityBudget) {
		return 0, false
	}
	return ChatShapeIssue(code), true
}

func chatContentIssueFromCode(code uint32) (ChatContentIssue, bool) {
	if code == 0 || code > uint32(ChatContentReasoningConflict) {
		return 0, false
	}
	return ChatContentIssue(code), true
}

func chatOccurrenceKind(tag uint8) (ChatOccurrenceKind, bool) {
	switch tag {
	case chatResponseOccurrenceText:
		return ChatOccurrenceText, true
	case chatResponseOccurrenceRefusal:
		return ChatOccurrenceRefusal, true
	case chatResponseOccurrenceThinking:
		return ChatOccurrenceThinking, true
	case chatResponseOccurrenceToolArguments:
		return ChatOccurrenceToolArguments, true
	default:
		return 0, false
	}
}

func chatOccurrenceField(tag uint8) (ChatOccurrenceField, bool) {
	switch tag {
	case chatResponseOccurrenceFieldContent:
		return ChatOccurrenceFieldContent, true
	case chatResponseOccurrenceFieldRefusal:
		return ChatOccurrenceFieldRefusal, true
	case chatResponseOccurrenceFieldReasoning:
		return ChatOccurrenceFieldReasoning, true
	case chatResponseOccurrenceFieldToolArguments:
		return ChatOccurrenceFieldToolArguments, true
	default:
		return 0, false
	}
}

func chatContainerKind(tag uint8) (ChatContainerKind, bool) {
	switch tag {
	case chatResponseContainerMessage:
		return ChatContainerMessage, true
	case chatResponseContainerDelta:
		return ChatContainerDelta, true
	default:
		return 0, false
	}
}

func chatUsageState(tag uint8) (ChatUsageState, bool) {
	switch tag {
	case chatResponseUsageMissing:
		return ChatUsageMissing, true
	case chatResponseUsagePartial:
		return ChatUsagePartial, true
	case chatResponseUsageComplete:
		return ChatUsageComplete, true
	case chatResponseUsageInvalid:
		return ChatUsageInvalid, true
	default:
		return 0, false
	}
}

func chatAnswerKind(tag uint8) (ChatAnswerKind, bool) {
	switch tag {
	case chatResponseAnswerNone:
		return ChatAnswerNone, true
	case chatResponseAnswerText:
		return ChatAnswerText, true
	case chatResponseAnswerReasoning:
		return ChatAnswerReasoning, true
	case chatResponseAnswerTool:
		return ChatAnswerTool, true
	case chatResponseAnswerUnsupported:
		return ChatAnswerUnsupported, true
	default:
		return 0, false
	}
}

func chatFinishClass(tag uint8) (ChatFinishClass, bool) {
	switch tag {
	case chatResponseFinishAbsent:
		return ChatFinishAbsent, true
	case chatResponseFinishStop:
		return ChatFinishStop, true
	case chatResponseFinishLength:
		return ChatFinishLength, true
	case chatResponseFinishToolCalls:
		return ChatFinishToolCalls, true
	case chatResponseFinishContentFilter:
		return ChatFinishContentFilter, true
	case chatResponseFinishFunctionCall:
		return ChatFinishFunctionCall, true
	case chatResponseFinishOther:
		return ChatFinishOther, true
	default:
		return 0, false
	}
}

func chatToolOrderField(tag uint8) (ChatToolOrderField, bool) {
	switch tag {
	case chatResponseToolOrderAbsent:
		return ChatToolOrderFieldAbsent, true
	case chatResponseToolOrderID:
		return ChatToolOrderFieldID, true
	case chatResponseToolOrderName:
		return ChatToolOrderFieldName, true
	case chatResponseToolOrderArguments:
		return ChatToolOrderFieldArguments, true
	case chatResponseToolOrderCustomInput:
		return ChatToolOrderFieldCustomInput, true
	default:
		return 0, false
	}
}

func chatUsageCounter(blob []byte, bits uint8, bit uint8, offset int) (*int64, error) {
	if bits&bit == 0 {
		return nil, nil
	}
	value := binary.LittleEndian.Uint64(blob[offset : offset+8])
	if value > math.MaxInt64 {
		return nil, chatMalformed("chat usage counter exceeds its range")
	}
	counter := int64(value)
	return &counter, nil
}

func chatBytes(section []byte, offset uint32, length uint32, copied *int) ([]byte, error) {
	if int64(*copied)+int64(length) > int64(len(section)) {
		return nil, chatMalformed("overlapping chat string ranges exceed the string section")
	}
	start := int64(offset)
	end := start + int64(length)
	if end > int64(len(section)) {
		return nil, chatMalformed("chat string range is outside the string section")
	}
	*copied += int(length)
	return section[int(start):int(end)], nil
}

func chatString(section []byte, offset uint32, length uint32, copied *int) (string, error) {
	value, err := chatBytes(section, offset, length, copied)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(value) {
		return "", chatMalformed("chat string is not UTF-8")
	}
	return string(value), nil
}

func parseChatResponseProjection(blob []byte) (ChatProjection, error) {
	if len(blob) > ChatResponseMaxProjectionBytes {
		return ChatProjection{}, ErrChatResponseTooLarge
	}
	if len(blob) < chatResponseHeaderBytes {
		return ChatProjection{}, chatMalformed("chat event envelope is truncated")
	}
	if binary.LittleEndian.Uint32(blob[0:4]) != ChatResponseFormatVersion {
		return ChatProjection{}, &ChatCodecError{
			Issue:  ChatCodecVersion,
			Detail: "chat event envelope version is not supported",
		}
	}
	flags := binary.LittleEndian.Uint32(blob[4:8])
	if flags&^uint32(chatResponseFlagMask) != 0 {
		return ChatProjection{}, chatMalformed("chat event flags are not recognized")
	}
	if blob[35] != 0 {
		return ChatProjection{}, chatMalformed("chat event header reserved bytes are not zero")
	}
	occurrenceCount := int(binary.LittleEndian.Uint32(blob[8:12]))
	if occurrenceCount > ChatResponseMaxOccurrences {
		return ChatProjection{}, ErrChatResponseTooLarge
	}
	stringBytes := int(binary.LittleEndian.Uint32(blob[12:16]))
	if stringBytes > ChatResponseMaxRetainedBytes {
		return ChatProjection{}, ErrChatResponseTooLarge
	}
	rewrittenBytes := int(binary.LittleEndian.Uint32(blob[16:20]))
	if rewrittenBytes > ChatResponseMaxRewrittenBytes {
		return ChatProjection{}, ErrChatResponseTooLarge
	}
	rawUsageBytes := int(binary.LittleEndian.Uint32(blob[84:88]))
	if rawUsageBytes > ChatResponseMaxRawUsageBytes {
		return ChatProjection{}, ErrChatResponseTooLarge
	}
	if (flags&chatResponseFlagRawUsage != 0) != (rawUsageBytes != 0) {
		return ChatProjection{}, chatMalformed("chat raw usage flag did not match its byte count")
	}
	occurrenceBytes := occurrenceCount * chatResponseOccurrenceBytes
	stringsStart := chatResponseHeaderBytes + occurrenceBytes
	stringsEnd := stringsStart + stringBytes
	rewrittenEnd := stringsEnd + rewrittenBytes
	total := rewrittenEnd + rawUsageBytes
	if stringsStart < chatResponseHeaderBytes || stringsEnd < stringsStart ||
		rewrittenEnd < stringsEnd || total != len(blob) {
		return ChatProjection{}, chatMalformed("chat event envelope sections do not match its length")
	}
	occurrencesBlob := blob[chatResponseHeaderBytes:stringsStart]
	strings := blob[stringsStart:stringsEnd]
	rewritten := blob[stringsEnd:rewrittenEnd]
	var rawUsage []byte
	if rawUsageBytes != 0 {
		rawUsage = append([]byte(nil), blob[rewrittenEnd:]...)
	}
	copied := 0
	sourceBytes, err := chatBytes(
		strings,
		binary.LittleEndian.Uint32(blob[20:24]),
		binary.LittleEndian.Uint32(blob[52:56]),
		&copied,
	)
	if err != nil {
		return ChatProjection{}, err
	}
	if len(sourceBytes) != len(ChatSourceScope{}) {
		return ChatProjection{}, chatMalformed("chat source scope is not recognized")
	}
	var source ChatSourceScope
	copy(source[:], sourceBytes)

	var model ChatModelFact
	modelOffset := binary.LittleEndian.Uint32(blob[36:40])
	modelLength := binary.LittleEndian.Uint32(blob[40:44])
	switch blob[24] {
	case chatResponseModelAbsent:
		if modelOffset != 0 || modelLength != 0 {
			return ChatProjection{}, chatMalformed("absent chat model carried a range")
		}
		model = ChatModelFact{State: ChatModelAbsent}
	case chatResponseModelInvalid:
		if modelOffset != 0 || modelLength != 0 {
			return ChatProjection{}, chatMalformed("invalid chat model carried a range")
		}
		model = ChatModelFact{State: ChatModelInvalid}
	case chatResponseModelDeclared:
		value, err := chatString(strings, modelOffset, modelLength, &copied)
		if err != nil {
			return ChatProjection{}, err
		}
		if value == "" {
			return ChatProjection{}, chatMalformed("declared chat model is empty")
		}
		if len(value) > ChatResponseMaxModelBytes {
			return ChatProjection{}, ErrChatResponseTooLarge
		}
		model = ChatModelFact{State: ChatModelDeclared, Model: value}
	default:
		return ChatProjection{}, chatMalformed("chat model state is not recognized")
	}

	semanticBits := blob[25]
	if semanticBits&^uint8(chatResponseSemanticMask) != 0 {
		return ChatProjection{}, chatMalformed("chat semantic bits are not recognized")
	}
	semantic := ChatSemanticFacts{
		Content:   semanticBits&chatResponseSemanticContent != 0,
		Reasoning: semanticBits&chatResponseSemanticReasoning != 0,
		Tool:      semanticBits&chatResponseSemanticTool != 0,
		Refusal:   semanticBits&chatResponseSemanticRefusal != 0,
	}

	answerKind, ok := chatAnswerKind(blob[26])
	if !ok {
		return ChatProjection{}, chatMalformed("chat answer kind is not recognized")
	}
	if blob[27] > 1 || blob[28] > 1 {
		return ChatProjection{}, chatMalformed("chat answer flags are not recognized")
	}
	answerText := blob[27] == 1
	branchPresent := blob[28] == 1
	if branchPresent != (flags&chatResponseFlagHasChoice != 0) {
		return ChatProjection{}, chatMalformed("chat answer branch did not match its choice flag")
	}
	choiceRaw := binary.LittleEndian.Uint64(blob[56:64])
	branchRaw := binary.LittleEndian.Uint64(blob[64:72])
	if branchPresent {
		if choiceRaw != branchRaw {
			return ChatProjection{}, chatMalformed("chat choice did not match the answer branch")
		}
	} else if choiceRaw != 0 || branchRaw != 0 {
		return ChatProjection{}, chatMalformed("absent chat choice carried a value")
	}
	answer := ChatAnswerFacts{Kind: answerKind, Text: answerText}
	var choice *uint64
	if branchPresent {
		choice = &choiceRaw
		answer.Branch = &branchRaw
	}

	if blob[29] > 1 {
		return ChatProjection{}, chatMalformed("chat finish flag is not recognized")
	}
	finishClass, ok := chatFinishClass(blob[30])
	if !ok {
		return ChatProjection{}, chatMalformed("chat finish class is not recognized")
	}
	finishOffset := binary.LittleEndian.Uint32(blob[44:48])
	finishLength := binary.LittleEndian.Uint32(blob[48:52])
	finishChoice := binary.LittleEndian.Uint64(blob[72:80])
	var finish *ChatFinishFacts
	if blob[29] == 1 {
		value, err := chatString(strings, finishOffset, finishLength, &copied)
		if err != nil {
			return ChatProjection{}, err
		}
		finish = &ChatFinishFacts{Choice: finishChoice, Value: value, Class: finishClass}
	} else if finishClass != ChatFinishAbsent || finishOffset != 0 || finishLength != 0 || finishChoice != 0 {
		return ChatProjection{}, chatMalformed("absent chat finish carried facts")
	}

	if blob[31] > 1 || blob[33] > 1 {
		return ChatProjection{}, chatMalformed("chat tool-order flags are not recognized")
	}
	toolOrderFinish, ok := chatFinishClass(blob[32])
	if !ok {
		return ChatProjection{}, chatMalformed("chat tool-order finish is not recognized")
	}
	toolOrderField, ok := chatToolOrderField(blob[34])
	if !ok {
		return ChatProjection{}, chatMalformed("chat tool-order field is not recognized")
	}
	if blob[31] == 0 && toolOrderFinish != ChatFinishAbsent {
		return ChatProjection{}, chatMalformed("absent chat tool-order finish carried a class")
	}
	if blob[31] == 1 && toolOrderFinish == ChatFinishAbsent {
		return ChatProjection{}, chatMalformed("present chat tool-order finish had no class")
	}
	if blob[33] == 0 && toolOrderField != ChatToolOrderFieldAbsent {
		return ChatProjection{}, chatMalformed("absent chat tool-order field carried a value")
	}
	if blob[33] == 1 && toolOrderField == ChatToolOrderFieldAbsent {
		return ChatProjection{}, chatMalformed("present chat tool-order field had no value")
	}

	if blob[80] > 1 || blob[81] > 1 {
		return ChatProjection{}, chatMalformed("chat usage flags are not recognized")
	}
	usageBits := blob[83]
	if usageBits&^uint8(chatResponseUsageMask) != 0 {
		return ChatProjection{}, chatMalformed("chat usage presence bits are not recognized")
	}
	usageState, ok := chatUsageState(blob[82])
	if !ok {
		return ChatProjection{}, chatMalformed("chat usage state is not recognized")
	}
	input, err := chatUsageCounter(blob, usageBits, chatResponseUsageInput, 88)
	if err != nil {
		return ChatProjection{}, err
	}
	output, err := chatUsageCounter(blob, usageBits, chatResponseUsageOutput, 96)
	if err != nil {
		return ChatProjection{}, err
	}
	cachedRead, err := chatUsageCounter(blob, usageBits, chatResponseUsageCachedRead, 104)
	if err != nil {
		return ChatProjection{}, err
	}
	reasoning, err := chatUsageCounter(blob, usageBits, chatResponseUsageReasoning, 112)
	if err != nil {
		return ChatProjection{}, err
	}
	usage := ChatUsageFacts{
		Present:    blob[80] == 1,
		Null:       blob[81] == 1,
		State:      usageState,
		Input:      input,
		Output:     output,
		CachedRead: cachedRead,
		Reasoning:  reasoning,
	}
	if !usage.Present && (usage.Input != nil || usage.Output != nil ||
		usage.CachedRead != nil || usage.Reasoning != nil) {
		return ChatProjection{}, chatMalformed("absent chat usage carried counters")
	}

	if blob[120] > 1 || blob[121] > 1 || blob[122] > 1 || blob[123] > 1 ||
		binary.LittleEndian.Uint16(blob[126:128]) != 0 {
		return ChatProjection{}, chatMalformed("chat error flags are not recognized")
	}
	errorPresent := blob[120] == 1
	errorNull := blob[121] == 1
	errorObject := blob[122] == 1
	statusPresent := blob[123] == 1
	if !errorPresent && (errorNull || errorObject || statusPresent) {
		return ChatProjection{}, chatMalformed("absent chat error carried facts")
	}
	if errorNull && errorObject {
		return ChatProjection{}, chatMalformed("null chat error was an object")
	}
	if statusPresent && !errorObject {
		return ChatProjection{}, chatMalformed("chat error status appeared without an object")
	}
	if !statusPresent && binary.LittleEndian.Uint16(blob[124:126]) != 0 {
		return ChatProjection{}, chatMalformed("absent chat error carried a status")
	}
	chatError := ChatErrorFacts{
		Present:   errorPresent,
		Null:      errorNull,
		Object:    errorObject,
		HasStatus: statusPresent,
	}
	if statusPresent {
		chatError.Status = binary.LittleEndian.Uint16(blob[124:126])
	}

	occurrences := make([]ChatOccurrence, occurrenceCount)
	for index := 0; index < occurrenceCount; index++ {
		record := occurrencesBlob[index*chatResponseOccurrenceBytes : (index+1)*chatResponseOccurrenceBytes]
		if binary.LittleEndian.Uint32(record[0:4]) != uint32(index) {
			return ChatProjection{}, chatMalformed("chat occurrence id is not stable")
		}
		if record[7] != 0 || !allZero(record[33:40]) || !allZero(record[49:56]) {
			return ChatProjection{}, chatMalformed("chat occurrence reserved bytes are not zero")
		}
		kind, ok := chatOccurrenceKind(record[4])
		if !ok {
			return ChatProjection{}, chatMalformed("chat occurrence kind is not recognized")
		}
		field, ok := chatOccurrenceField(record[5])
		if !ok {
			return ChatProjection{}, chatMalformed("chat occurrence field is not recognized")
		}
		container, ok := chatContainerKind(record[6])
		if !ok {
			return ChatProjection{}, chatMalformed("chat occurrence container is not recognized")
		}
		fieldName, err := chatString(
			strings,
			binary.LittleEndian.Uint32(record[8:12]),
			binary.LittleEndian.Uint32(record[12:16]),
			&copied,
		)
		if err != nil {
			return ChatProjection{}, err
		}
		value, err := chatString(
			strings,
			binary.LittleEndian.Uint32(record[16:20]),
			binary.LittleEndian.Uint32(record[20:24]),
			&copied,
		)
		if err != nil {
			return ChatProjection{}, err
		}
		var tool *uint64
		switch record[32] {
		case 0:
			if !allZero(record[40:48]) {
				return ChatProjection{}, chatMalformed("absent chat occurrence tool carried a value")
			}
		case 1:
			value := binary.LittleEndian.Uint64(record[40:48])
			tool = &value
		default:
			return ChatProjection{}, chatMalformed("chat occurrence tool flag is not recognized")
		}
		var call *uint64
		switch record[48] {
		case 0:
			if !allZero(record[56:64]) {
				return ChatProjection{}, chatMalformed("absent chat occurrence call carried a value")
			}
		case 1:
			value := binary.LittleEndian.Uint64(record[56:64])
			call = &value
		default:
			return ChatProjection{}, chatMalformed("chat occurrence call flag is not recognized")
		}
		occurrences[index] = ChatOccurrence{
			ID:        uint32(index),
			Kind:      kind,
			Field:     field,
			FieldName: fieldName,
			Container: container,
			Choice:    binary.LittleEndian.Uint64(record[24:32]),
			Tool:      tool,
			Call:      call,
			Value:     value,
			Source:    source,
		}
	}

	projection := ChatProjection{
		Source: source,
		Facts: ChatFacts{
			Model:       model,
			Usage:       usage,
			RawUsage:    rawUsage,
			Error:       chatError,
			Occurrences: occurrences,
			Semantic:    semantic,
			Answer:      answer,
			Finish:      finish,
			ToolOrder: ChatToolOrderFacts{
				Finish:    toolOrderFinish,
				ToolField: toolOrderField,
			},
			UsageOnly: flags&chatResponseFlagUsageOnly != 0,
			Choice:    choice,
		},
	}
	if flags&chatResponseFlagOutputUnchanged != 0 {
		if rewrittenBytes != 0 {
			return ChatProjection{}, chatMalformed("unchanged chat output carried replacement bytes")
		}
		projection.Unchanged = true
	} else {
		if rewrittenBytes == 0 {
			return ChatProjection{}, chatMalformed("changed chat output carried no bytes")
		}
		projection.Rewritten = make([]byte, rewrittenBytes)
		copy(projection.Rewritten, rewritten)
	}
	return projection, nil
}
