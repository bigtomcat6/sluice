package decisions

/*
#include "chatresponserender.h"
*/
import "C"

import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"unsafe"
)

// ChatRenderFormatVersion is the fixed Go -> Rust edit-image and render-result
// envelope version. It is independent of ChatResponseFormatVersion, ABIVersion
// and every other conversation bound.
const ChatRenderFormatVersion uint32 = 2

// The render request and result mirror the Rust renderer bounds. Every section
// still has its own tighter bound in either direction.
const (
	// ChatRenderMaxOccurrences is the largest complete occurrence image.
	ChatRenderMaxOccurrences = ChatResponseMaxOccurrences
	// ChatRenderMaxStringBytes bounds the source scope, edited field names and
	// edited values.
	ChatRenderMaxStringBytes = ChatResponseMaxRetainedBytes
	// ChatRenderMaxFrames bounds the frame-length table. Each frame data
	// payload has its own tighter bound.
	ChatRenderMaxFrames = 1 << 20
	// ChatRenderMaxRequestBytes is the aggregate edit-image bound.
	ChatRenderMaxRequestBytes = chatRenderHeaderBytes +
		ChatRenderMaxOccurrences*chatResponseOccurrenceBytes +
		ChatRenderMaxStringBytes +
		ChatResponseMaxBodyBytes +
		ChatResponseMaxReasoningFieldBytes
	// ChatRenderMaxResultBytes is the aggregate body-or-frames result bound.
	ChatRenderMaxResultBytes = chatRenderResultHeaderBytes +
		ChatRenderMaxFrames*4 +
		ChatResponseMaxBodyBytes
)

const (
	chatRenderHeaderBytes              = 32
	chatRenderResultHeaderBytes        = 16
	chatRenderFlagStream        uint32 = 1
	chatRenderKindBody          uint32 = 1
	chatRenderKindFrames        uint32 = 2
)

// Compile-time parity with the C header. A mismatch makes the array index
// invalid instead of silently accepting a different bound or issue value.
var (
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RENDER_FORMAT_VERSION)-ChatRenderFormatVersion]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RENDER_HEADER_BYTES)-uint32(chatRenderHeaderBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RENDER_RESULT_HEADER_BYTES)-uint32(chatRenderResultHeaderBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RENDER_MAX_OCCURRENCES)-uint32(ChatRenderMaxOccurrences)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RENDER_MAX_STRING_BYTES)-uint32(ChatRenderMaxStringBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RENDER_MAX_FRAMES)-uint32(ChatRenderMaxFrames)]
	_ = [1]struct{}{}[uint64(C.SLUICE_CHAT_RENDER_MAX_REQUEST_BYTES)-uint64(ChatRenderMaxRequestBytes)]
	_ = [1]struct{}{}[uint64(C.SLUICE_CHAT_RENDER_MAX_RESULT_BYTES)-uint64(ChatRenderMaxResultBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RENDER_ISSUE_FOREIGN_ID)-uint32(ChatRenderForeignID)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RENDER_ISSUE_DUPLICATE_ID)-uint32(ChatRenderDuplicateID)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RENDER_ISSUE_STALE_ID)-uint32(ChatRenderStaleID)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RENDER_ISSUE_MISSING_ID)-uint32(ChatRenderMissingID)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RENDER_ISSUE_INVALID_BASE)-uint32(ChatRenderInvalidBase)]
	_ = [1]struct{}{}[uint32(C.SLUICE_CHAT_RENDER_ISSUE_TOO_LARGE)-uint32(ChatRenderTooLarge)]
)

// ChatRenderIssue is one fixed, non-textual render failure category. The values
// match the Rust Chat renderer and never carry an observed upstream value.
type ChatRenderIssue int

const (
	// ChatRenderForeignID reports an edit id outside the source occurrence set.
	ChatRenderForeignID ChatRenderIssue = iota + 1
	// ChatRenderDuplicateID reports two edits for one occurrence id.
	ChatRenderDuplicateID
	// ChatRenderStaleID reports an edit whose non-value source slot changed, or
	// whose source scope differs from the rest of the image.
	ChatRenderStaleID
	// ChatRenderMissingID reports an occurrence id omitted from the image.
	ChatRenderMissingID
	// ChatRenderInvalidBase reports a source payload that cannot be re-projected
	// under the same stream mode and reasoning member.
	ChatRenderInvalidBase
	// ChatRenderTooLarge reports a body, frame or aggregate render bound.
	ChatRenderTooLarge
)

func (i ChatRenderIssue) String() string {
	switch i {
	case ChatRenderForeignID:
		return "foreign occurrence id"
	case ChatRenderDuplicateID:
		return "duplicate occurrence id"
	case ChatRenderStaleID:
		return "stale occurrence id"
	case ChatRenderMissingID:
		return "missing occurrence id"
	case ChatRenderInvalidBase:
		return "invalid source payload"
	case ChatRenderTooLarge:
		return "exceeds a documented bound"
	default:
		return "unknown"
	}
}

// ChatRenderError is one typed render outcome. ID is set only for a
// patch-specific issue. It never contains upstream text or a request value.
type ChatRenderError struct {
	Issue ChatRenderIssue
	ID    *uint32
}

func (e *ChatRenderError) Error() string {
	if e.ID != nil {
		return fmt.Sprintf("chat render %s: %d", e.Issue, *e.ID)
	}
	return fmt.Sprintf("chat render %s", e.Issue)
}

// IsChatRenderError reports whether err is a typed Chat render outcome.
func IsChatRenderError(err error) bool {
	var failure *ChatRenderError
	return errors.As(err, &failure)
}

// ErrChatRenderTooLarge reports an edit image or render result over its
// documented independent bound. It is distinct from ErrChatResponseTooLarge,
// ErrTooLarge and ErrResponseEventsTooLarge.
var ErrChatRenderTooLarge = errors.New("chat render exceeds a documented bound")

// ChatRendered is one render outcome. Exactly one member is set: Unchanged
// means the caller forwards the projection output byte-for-byte; Body is one
// replacement non-stream body; Frames are replacement stream data payloads in
// order, still without SSE framing.
type ChatRendered struct {
	Unchanged bool
	Body      []byte
	Frames    [][]byte
}

// ChatRenderFormat reports the linked library's render envelope version.
func ChatRenderFormat() uint32 {
	return uint32(C.sluice_chat_render_format_v1())
}

func verifyChatRenderFormat(actual uint32) error {
	if actual == ChatRenderFormatVersion {
		return nil
	}
	return fmt.Errorf("chat render format mismatch: Core requires %d, linked sluice-ffi reports %d; rebuild the Rust static library and Core from the same commit (go run ./scripts/build-ffi --target <host>)", ChatRenderFormatVersion, actual)
}

// RenderChatResponse renders one complete edited occurrence image back to the
// same-wire Chat body or stream data payloads.
//
// source is the exact body or SSE data payload the caller originally projected.
// edits is the complete occurrence image: start from ChatProjection.Facts
// occurrences, replace only Value with the final Go-restored text, and keep ID,
// Source and every other occurrence field unchanged. The Rust renderer
// re-projects source under the same stream mode and reasoningField, checks the
// image's Source against that exact payload, and rejects stale, foreign,
// duplicate and missing ids rather than applying values by position.
//
// For a stream, this is a frame-local render: it proves one data payload at a
// time and does not claim full stream compatibility. Cross-frame policy such as
// withholding an unfinished privacy tail, carry across frames, SSE framing and
// the [DONE] marker stays with the caller. This additive pilot is not yet wired
// into the gateway.
//
// The returned body or frames are Go-owned copies. Go never parses the source
// or rendered Chat JSON in this path; only Rust does.
func RenderChatResponse(stream bool, reasoningField string, source []byte, edits []ChatOccurrence) (ChatRendered, error) {
	if actual := ChatRenderFormat(); actual != ChatRenderFormatVersion {
		return ChatRendered{}, verifyChatRenderFormat(actual)
	}
	if len(reasoningField) > ChatResponseMaxReasoningFieldBytes {
		return ChatRendered{}, ErrChatRenderTooLarge
	}
	limit := ChatResponseMaxBodyBytes
	if stream {
		limit = ChatResponseMaxStreamBytes
	}
	if len(source) > limit {
		return ChatRendered{}, ErrChatRenderTooLarge
	}
	if len(edits) > ChatRenderMaxOccurrences {
		return ChatRendered{}, ErrChatRenderTooLarge
	}
	request, err := encodeChatRenderRequest(stream, reasoningField, source, edits)
	if err != nil {
		return ChatRendered{}, err
	}
	var out C.SluiceChatRenderOutput
	transport := C.sluice_chat_response_render_v1(
		bytePointer(request), C.size_t(len(request)),
		&out,
	)
	runtime.KeepAlive(request)
	if err := classifyChatRenderTransport(transport); err != nil {
		releaseChatRender(&out)
		return ChatRendered{}, err
	}
	return finishChatRender(&out)
}

func encodeChatRenderRequest(stream bool, reasoningField string, source []byte, edits []ChatOccurrence) ([]byte, error) {
	stringBytes := 0
	var imageScope ChatSourceScope
	if len(edits) > 0 {
		imageScope = edits[0].Source
		for index := range edits {
			if edits[index].Source != imageScope {
				id := uint32(index)
				return nil, &ChatRenderError{Issue: ChatRenderStaleID, ID: &id}
			}
		}
		stringBytes = len(imageScope)
	}
	for index := range edits {
		nameLen := len(edits[index].FieldName)
		valueLen := len(edits[index].Value)
		if nameLen > ChatResponseMaxReasoningFieldBytes {
			return nil, ErrChatRenderTooLarge
		}
		if nameLen+valueLen > ChatRenderMaxStringBytes-stringBytes {
			return nil, ErrChatRenderTooLarge
		}
		stringBytes += nameLen + valueLen
	}
	records := len(edits) * chatResponseOccurrenceBytes
	total := chatRenderHeaderBytes + records + stringBytes + len(source) + len(reasoningField)
	if total < chatRenderHeaderBytes || total > ChatRenderMaxRequestBytes {
		return nil, ErrChatRenderTooLarge
	}
	request := make([]byte, total)
	binary.LittleEndian.PutUint32(request[0:4], ChatRenderFormatVersion)
	flags := uint32(0)
	if stream {
		flags = chatRenderFlagStream
	}
	binary.LittleEndian.PutUint32(request[4:8], flags)
	binary.LittleEndian.PutUint32(request[8:12], uint32(len(edits)))
	binary.LittleEndian.PutUint32(request[12:16], uint32(stringBytes))
	binary.LittleEndian.PutUint32(request[16:20], uint32(len(source)))
	binary.LittleEndian.PutUint32(request[20:24], uint32(len(reasoningField)))
	scopeBytes := 0
	if len(edits) > 0 {
		scopeBytes = len(imageScope)
		binary.LittleEndian.PutUint32(request[24:28], 0)
		binary.LittleEndian.PutUint32(request[28:32], uint32(scopeBytes))
	}

	stringsAt := chatRenderHeaderBytes + records
	baseAt := stringsAt + stringBytes
	reasoningAt := baseAt + len(source)
	cursor := stringsAt
	if scopeBytes > 0 {
		copy(request[cursor:], imageScope[:])
		cursor += scopeBytes
	}
	for index := range edits {
		occurrence := &edits[index]
		kind, ok := chatRenderOccurrenceKind(occurrence.Kind)
		if !ok {
			return nil, ErrInvalidArgument
		}
		field, ok := chatRenderOccurrenceField(occurrence.Field)
		if !ok {
			return nil, ErrInvalidArgument
		}
		container, ok := chatRenderContainerKind(occurrence.Container)
		if !ok {
			return nil, ErrInvalidArgument
		}
		record := request[chatRenderHeaderBytes+index*chatResponseOccurrenceBytes : chatRenderHeaderBytes+(index+1)*chatResponseOccurrenceBytes]
		binary.LittleEndian.PutUint32(record[0:4], occurrence.ID)
		record[4] = kind
		record[5] = field
		record[6] = container
		nameOffset := cursor - stringsAt
		copy(request[cursor:], occurrence.FieldName)
		cursor += len(occurrence.FieldName)
		valueOffset := cursor - stringsAt
		copy(request[cursor:], occurrence.Value)
		cursor += len(occurrence.Value)
		binary.LittleEndian.PutUint32(record[8:12], uint32(nameOffset))
		binary.LittleEndian.PutUint32(record[12:16], uint32(len(occurrence.FieldName)))
		binary.LittleEndian.PutUint32(record[16:20], uint32(valueOffset))
		binary.LittleEndian.PutUint32(record[20:24], uint32(len(occurrence.Value)))
		binary.LittleEndian.PutUint64(record[24:32], occurrence.Choice)
		if occurrence.Tool != nil {
			record[32] = 1
			binary.LittleEndian.PutUint64(record[40:48], *occurrence.Tool)
		}
		if occurrence.Call != nil {
			record[48] = 1
			binary.LittleEndian.PutUint64(record[56:64], *occurrence.Call)
		}
	}
	copy(request[baseAt:], source)
	copy(request[reasoningAt:], reasoningField)
	return request, nil
}

func chatRenderOccurrenceKind(kind ChatOccurrenceKind) (uint8, bool) {
	switch kind {
	case ChatOccurrenceText:
		return chatResponseOccurrenceText, true
	case ChatOccurrenceRefusal:
		return chatResponseOccurrenceRefusal, true
	case ChatOccurrenceThinking:
		return chatResponseOccurrenceThinking, true
	case ChatOccurrenceToolArguments:
		return chatResponseOccurrenceToolArguments, true
	default:
		return 0, false
	}
}

func chatRenderOccurrenceField(field ChatOccurrenceField) (uint8, bool) {
	switch field {
	case ChatOccurrenceFieldContent:
		return chatResponseOccurrenceFieldContent, true
	case ChatOccurrenceFieldRefusal:
		return chatResponseOccurrenceFieldRefusal, true
	case ChatOccurrenceFieldReasoning:
		return chatResponseOccurrenceFieldReasoning, true
	case ChatOccurrenceFieldToolArguments:
		return chatResponseOccurrenceFieldToolArguments, true
	default:
		return 0, false
	}
}

func chatRenderContainerKind(container ChatContainerKind) (uint8, bool) {
	switch container {
	case ChatContainerMessage:
		return chatResponseContainerMessage, true
	case ChatContainerDelta:
		return chatResponseContainerDelta, true
	default:
		return 0, false
	}
}

func finishChatRender(out *C.SluiceChatRenderOutput) (ChatRendered, error) {
	defer releaseChatRender(out)
	if out.reserved != 0 || out.id_present > 1 {
		return ChatRendered{}, ErrInvalidArgument
	}
	if out.issue != 0 {
		issue, ok := chatRenderIssue(uint32(out.issue))
		if !ok {
			return ChatRendered{}, ErrInvalidArgument
		}
		var id *uint32
		if out.id_present == 1 {
			value := uint32(out.id)
			id = &value
		} else if out.id != 0 {
			return ChatRendered{}, ErrInvalidArgument
		}
		return ChatRendered{}, &ChatRenderError{Issue: issue, ID: id}
	}
	if out.id_present != 0 || out.id != 0 {
		return ChatRendered{}, ErrInvalidArgument
	}
	if out.len == 0 || out.data == nil {
		return ChatRendered{}, ErrInvalidArgument
	}
	if out.len > ChatRenderMaxResultBytes {
		return ChatRendered{}, ErrChatRenderTooLarge
	}
	return parseChatRenderResult(unsafe.Slice((*byte)(unsafe.Pointer(out.data)), int(out.len)))
}

func releaseChatRender(out *C.SluiceChatRenderOutput) {
	if out.data != nil {
		C.sluice_ffi_buffer_free(out.data, out.len)
		out.data = nil
		out.len = 0
	}
}

func classifyChatRenderTransport(transport C.uint32_t) error {
	switch uint32(transport) {
	case uint32(C.SLUICE_FFI_STATUS_OK):
		return nil
	case uint32(C.SLUICE_FFI_STATUS_TOO_LARGE):
		return ErrChatRenderTooLarge
	case uint32(C.SLUICE_FFI_STATUS_PANIC):
		return ErrPanic
	default:
		return ErrInvalidArgument
	}
}

func chatRenderIssue(code uint32) (ChatRenderIssue, bool) {
	switch code {
	case uint32(C.SLUICE_CHAT_RENDER_ISSUE_FOREIGN_ID):
		return ChatRenderForeignID, true
	case uint32(C.SLUICE_CHAT_RENDER_ISSUE_DUPLICATE_ID):
		return ChatRenderDuplicateID, true
	case uint32(C.SLUICE_CHAT_RENDER_ISSUE_STALE_ID):
		return ChatRenderStaleID, true
	case uint32(C.SLUICE_CHAT_RENDER_ISSUE_MISSING_ID):
		return ChatRenderMissingID, true
	case uint32(C.SLUICE_CHAT_RENDER_ISSUE_INVALID_BASE):
		return ChatRenderInvalidBase, true
	case uint32(C.SLUICE_CHAT_RENDER_ISSUE_TOO_LARGE):
		return ChatRenderTooLarge, true
	default:
		return 0, false
	}
}

func parseChatRenderResult(blob []byte) (ChatRendered, error) {
	if len(blob) < chatRenderResultHeaderBytes {
		return ChatRendered{}, ErrInvalidArgument
	}
	if binary.LittleEndian.Uint32(blob[0:4]) != ChatRenderFormatVersion {
		return ChatRendered{}, ErrInvalidArgument
	}
	kind := binary.LittleEndian.Uint32(blob[4:8])
	count := int(binary.LittleEndian.Uint32(blob[8:12]))
	if binary.LittleEndian.Uint32(blob[12:16]) != 0 || count < 0 || count > ChatRenderMaxFrames {
		return ChatRendered{}, ErrInvalidArgument
	}
	if count > (len(blob)-chatRenderResultHeaderBytes)/4 {
		return ChatRendered{}, ErrInvalidArgument
	}
	tableEnd := chatRenderResultHeaderBytes + count*4
	payloadBytes := 0
	for index := 0; index < count; index++ {
		length := int(binary.LittleEndian.Uint32(blob[chatRenderResultHeaderBytes+index*4 : chatRenderResultHeaderBytes+(index+1)*4]))
		if length <= 0 || payloadBytes > ChatResponseMaxBodyBytes-length {
			return ChatRendered{}, ErrInvalidArgument
		}
		payloadBytes += length
	}
	if tableEnd+payloadBytes != len(blob) {
		return ChatRendered{}, ErrInvalidArgument
	}
	switch kind {
	case 0:
		if count != 0 || len(blob) != chatRenderResultHeaderBytes {
			return ChatRendered{}, ErrInvalidArgument
		}
		return ChatRendered{Unchanged: true}, nil
	case chatRenderKindBody:
		if count != 1 {
			return ChatRendered{}, ErrInvalidArgument
		}
		body := make([]byte, payloadBytes)
		copy(body, blob[tableEnd:])
		return ChatRendered{Body: body}, nil
	case chatRenderKindFrames:
		if count == 0 {
			return ChatRendered{}, ErrInvalidArgument
		}
		frames := make([][]byte, count)
		cursor := tableEnd
		for index := 0; index < count; index++ {
			length := int(binary.LittleEndian.Uint32(blob[chatRenderResultHeaderBytes+index*4 : chatRenderResultHeaderBytes+(index+1)*4]))
			frames[index] = make([]byte, length)
			copy(frames[index], blob[cursor:cursor+length])
			cursor += length
		}
		return ChatRendered{Frames: frames}, nil
	default:
		return ChatRendered{}, ErrInvalidArgument
	}
}
