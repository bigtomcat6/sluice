package decisions

/*
#include "ffi.h"
#include "responseeventsseed.h"
*/
import "C"

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
	"time"
	"unicode/utf8"
	"unsafe"

	"sluice/internal/protocol"
)

// ResponseEventsFormatVersion is the original fixed response event envelope
// version. It stays 1 for the v1 exports and callers that pinned it.
const ResponseEventsFormatVersion uint32 = 1

// ResponseEventsFormatVersionV2 is the additive envelope version that carries
// the tool-call namespace lane. The ordinary gateway path uses it; the v1
// export remains available and unchanged.
const ResponseEventsFormatVersionV2 uint32 = 2

// The response event envelope mirrors the Rust protocol bounds. They are
// independent of the decision codec's 32 MiB aggregate and of every
// conversation request bound.
const (
	// ResponseEventMaxBodyBytes is the largest upstream body accepted by the
	// strict event decoder.
	ResponseEventMaxBodyBytes = 32 << 20
	// ResponseEventMaxParts is the largest number of ordered parts.
	ResponseEventMaxParts = 4096
	// ResponseEventMaxRetainedBytes is the bound on owned part payload.
	ResponseEventMaxRetainedBytes = 64 << 20
	// ResponseEventMaxEncodedBytes is the bound on one serialized target body.
	ResponseEventMaxEncodedBytes = 32 << 20
)

const (
	responseCodecHeaderBytes = 112
	responseCodecPartBytes   = 128
	// The transformation section is one byte per entry, so its byte bound and
	// entry count are the same number. Both directions check it before
	// allocating the section.
	responseCodecMaxTransformations = ResponseEventMaxBodyBytes
	// The envelope carries retained strings, a raw Responses rewrite and the
	// transformation section. Each section has its own tighter bound; this is
	// only the aggregate refusal checked before any section is sliced.
	responseCodecMaxEventsBytes = ResponseEventMaxRetainedBytes +
		ResponseEventMaxBodyBytes +
		responseCodecMaxTransformations +
		ResponseEventMaxParts*responseCodecPartBytes +
		responseCodecHeaderBytes
)

const (
	responseEventFlagUsagePresent = 1 << iota
	responseEventFlagUsageInvalid
	responseEventFlagBypassPresent
	responseEventFlagCleanedBody
	responseEventFlagStopSequence
	responseEventFlagMask = responseEventFlagUsagePresent |
		responseEventFlagUsageInvalid |
		responseEventFlagBypassPresent |
		responseEventFlagCleanedBody |
		responseEventFlagStopSequence
)

const (
	responseUsageInput = 1 << iota
	responseUsageCached
	responseUsageCacheWrite
	responseUsageOutput
	responseUsageReasoning
	responseUsageMask = responseUsageInput | responseUsageCached | responseUsageCacheWrite |
		responseUsageOutput | responseUsageReasoning
)

const (
	responsePartPresenceText = 1 << iota
	responsePartPresenceID
	responsePartPresenceName
	responsePartPresenceArgumentsText
	responsePartPresenceArgumentsJSON
	responsePartPresenceSignature
	responsePartPresenceOpaque
	responsePartPresencePhaseValue
	responsePartPresenceGeminiRaw
	responsePartPresenceNamespace
	responsePartPresenceMask = responsePartPresenceText |
		responsePartPresenceID |
		responsePartPresenceName |
		responsePartPresenceArgumentsText |
		responsePartPresenceArgumentsJSON |
		responsePartPresenceSignature |
		responsePartPresenceOpaque |
		responsePartPresencePhaseValue |
		responsePartPresenceGeminiRaw |
		responsePartPresenceNamespace
)

const (
	responsePhaseAbsent uint8 = iota
	responsePhaseNull
	responsePhaseValue
)

const (
	responsePartTagText uint8 = iota + 1
	responsePartTagThinking
	responsePartTagToolCall
	responsePartTagGeminiOpaque
	responsePartTagImage
)

const (
	responseFinishTagStop uint8 = iota + 1
	responseFinishTagLength
	responseFinishTagToolCalls
	responseFinishTagContentFilter
	responseFinishTagRefusal
)

const (
	responseProtocolTagOpenAIChat uint8 = iota + 1
	responseProtocolTagOpenAIResponses
	responseProtocolTagAnthropicMessages
	responseProtocolTagGemini
	responseProtocolTagOllama
)

const (
	responseTransformationTagOrganizationMismatch uint8 = iota + 1
	responseTransformationTagEndUserMismatch
	responseTransformationTagModelMismatch
	responseTransformationTagPrefixMismatch
	responseTransformationTagTurnBoundary
	responseTransformationTagUnknown
)

// ResponseCodecIssue is one fixed, non-textual response event failure
// category. The values and numbers match the Rust response event vocabulary;
// Version is added for the fixed envelope only.
type ResponseCodecIssue int

const (
	ResponseCodecMalformed ResponseCodecIssue = iota + 1
	ResponseCodecDuplicateKey
	ResponseCodecTooLarge
	ResponseCodecUnsupported
	ResponseCodecUpstreamFailed
	ResponseCodecUnmappedFinish
	ResponseCodecInvalidToolCallID
	ResponseCodecUnrepresentable
	ResponseCodecVersion
)

func (i ResponseCodecIssue) String() string {
	switch i {
	case ResponseCodecMalformed:
		return "malformed"
	case ResponseCodecDuplicateKey:
		return "duplicate key"
	case ResponseCodecTooLarge:
		return "too large"
	case ResponseCodecUnsupported:
		return "unsupported"
	case ResponseCodecUpstreamFailed:
		return "upstream failed"
	case ResponseCodecUnmappedFinish:
		return "unmapped finish"
	case ResponseCodecInvalidToolCallID:
		return "invalid tool call id"
	case ResponseCodecUnrepresentable:
		return "unrepresentable"
	case ResponseCodecVersion:
		return "version"
	default:
		return "unknown"
	}
}

// ResponseCodecError is one typed response event outcome. Detail is a fixed
// diagnostic chosen by the Rust codec or this wrapper; it never contains an
// upstream value, response text, or a client field key.
type ResponseCodecError struct {
	Issue  ResponseCodecIssue
	Detail string
}

func (e *ResponseCodecError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("response events %s", e.Issue)
	}
	return fmt.Sprintf("response events %s: %s", e.Issue, e.Detail)
}

// IsResponseCodecError reports whether err is a typed response event outcome.
func IsResponseCodecError(err error) bool {
	var failure *ResponseCodecError
	return errors.As(err, &failure)
}

// ErrResponseEventsTooLarge reports a body, part count, retained payload,
// envelope or encoded response over its documented independent bound. It is
// distinct from the decision codec's ErrTooLarge and the conversation bound.
var ErrResponseEventsTooLarge = errors.New("response events exceed a documented bound")

// ResponseFinishReason is the shared successful finish vocabulary. A decoded
// response always has one; an unknown upstream value is a typed failure.
type ResponseFinishReason uint8

const (
	ResponseFinishStop ResponseFinishReason = iota + 1
	ResponseFinishLength
	ResponseFinishToolCalls
	ResponseFinishContentFilter
	ResponseFinishRefusal
)

// ResponseUsage is one original usage observation. A nil pointer means the
// counter was absent; it is never replaced by zero. Present distinguishes an
// absent usage member from a present empty or zero report. Invalid means a
// present report was malformed; all counters are then unknown.
type ResponseUsage struct {
	Input      *int64
	Cached     *int64
	CacheWrite *int64
	Output     *int64
	Reasoning  *int64
	Present    bool
	Invalid    bool
}

// ResponseInputTransformation is one finite Responses diagnostic reason.
// Unknown upstream values collapse to ResponseInputTransformationUnknown.
type ResponseInputTransformation uint8

const (
	ResponseInputTransformationOrganizationMismatch ResponseInputTransformation = iota + 1
	ResponseInputTransformationEndUserMismatch
	ResponseInputTransformationModelMismatch
	ResponseInputTransformationPrefixMismatch
	ResponseInputTransformationTurnBoundary
	ResponseInputTransformationUnknown
)

// ResponsePartKind is one ordered part channel.
type ResponsePartKind uint8

const (
	ResponsePartText ResponsePartKind = iota + 1
	ResponsePartThinking
	ResponsePartToolCall
	// ResponsePartImage is one assistant output image. Text carries the bare
	// base64 payload of an inline image and Name its media type; ID carries the
	// exact HTTPS source when the image is a URL reference. Exactly one source
	// is set, or all three are empty for the fixed notice an unsupported source
	// becomes.
	ResponsePartImage
	// ResponsePartGeminiOpaque is a native Gemini part outside the semantic
	// model. GeminiRaw carries its exact JSON object and may only be emitted to
	// Gemini.
	ResponsePartGeminiOpaque
)

// ResponsePhaseState is the Responses assistant-message phase tri-state.
type ResponsePhaseState uint8

const (
	ResponsePhaseAbsent ResponsePhaseState = iota
	ResponsePhaseNull
	ResponsePhaseValue
)

// ResponsePhase distinguishes an absent member, an explicit JSON null, and a
// string value.
type ResponsePhase struct {
	State ResponsePhaseState
	Value string
}

// ResponseArguments is one tool call's exact argument payload. Text is the
// exact string form a string-argument protocol carried; JSON is exact object
// JSON. Both may be present when the source protocol had both spellings.
type ResponseArguments struct {
	Text    string
	HasText bool
	JSON    string
	HasJSON bool
}

// ResponseOrigin identifies the protocol family that produced a signature or
// sealed reasoning payload.
type ResponseOrigin struct {
	Present  bool
	Protocol protocol.ID
}

// ResponsePart is one ordered, mutable response event. Index is its source
// order. Fields that do not apply to Kind are empty and are rejected if set.
type ResponsePart struct {
	Kind  ResponsePartKind
	Index uint64

	Text string
	ID   string
	Name string
	// Namespace is the original Responses function-call namespace. A native
	// Responses source keeps it so a same-wire re-encode restores it.
	Namespace string

	Arguments ResponseArguments
	Signature string
	Opaque    string
	Origin    ResponseOrigin
	Phase     ResponsePhase
	GeminiRaw string
}

// ResponseFacts are original observations that privacy restoration must not
// rewrite.
type ResponseFacts struct {
	Source               protocol.ID
	ID                   string
	Model                string
	Finish               ResponseFinishReason
	StopSequence         string
	HasStopSequence      bool
	Usage                ResponseUsage
	InputTransformations []ResponseInputTransformation
}

// ResponseBypass is validated same-wire Responses bypass information. Present
// is true only for an openai-responses source. HasCleanedBody is true only
// when private input_transformations diagnostics had to be removed; otherwise
// the caller's exact input bytes are already clean.
type ResponseBypass struct {
	Present        bool
	CleanedBody    []byte
	HasCleanedBody bool
}

// ResponseEvents is one strict decoded response: separate original facts,
// ordered mutable parts, and raw Responses bypass metadata.
type ResponseEvents struct {
	Facts        ResponseFacts
	Parts        []ResponsePart
	RawResponses ResponseBypass
}

// ResponseEventsFormat reports the linked library's original response event
// envelope version.
func ResponseEventsFormat() uint32 {
	return uint32(C.sluice_response_events_format_v1())
}

// ResponseEventsFormatV2 reports the linked library's namespace-carrying
// response envelope version.
func ResponseEventsFormatV2() uint32 {
	return uint32(C.sluice_response_events_format_v2())
}

func verifyResponseEventsFormat(actual uint32) error {
	if actual == ResponseEventsFormatVersion {
		return nil
	}
	return responseEventsFormatError(ResponseEventsFormatVersion, actual)
}

func verifyResponseEventsFormatV2(actual uint32) error {
	if actual == ResponseEventsFormatVersionV2 {
		return nil
	}
	return responseEventsFormatError(ResponseEventsFormatVersionV2, actual)
}

func responseEventsFormatError(want, actual uint32) error {
	return fmt.Errorf("response events format mismatch: Core requires %d, linked sluice-ffi reports %d; rebuild the Rust static library and Core from the same commit (go run ./scripts/build-ffi --target <host>)", want, actual)
}

// DecodeCrossResponseEvents decodes one complete successful response body for
// the exact Chat-to-Responses/Messages pairs. The ordinary strict rules apply,
// plus Chat's output-image extension. A same-wire or other-pair
// caller keeps DecodeResponseEvents.
func DecodeCrossResponseEvents(source protocol.ID, body []byte) (ResponseEvents, error) {
	return decodeResponseEvents(source, body, true)
}

// DecodeResponseEvents strictly decodes one complete successful response body.
// The returned facts, parts and bypass are Go-owned: every string and byte
// slice is copied before the Rust allocation is released. Go never parses the
// upstream wire document.
func DecodeResponseEvents(source protocol.ID, body []byte) (ResponseEvents, error) {
	return decodeResponseEvents(source, body, false)
}

func decodeResponseEvents(source protocol.ID, body []byte, cross bool) (ResponseEvents, error) {
	if len(body) > ResponseEventMaxBodyBytes {
		return ResponseEvents{}, ErrResponseEventsTooLarge
	}
	sourceText := string(source)
	var out C.SluiceResponseEventsOutput
	var transport C.uint32_t
	if cross {
		transport = C.sluice_response_events_decode_cross_v2(
			stringPointer(sourceText), C.size_t(len(sourceText)),
			bytePointer(body), C.size_t(len(body)),
			&out,
		)
	} else {
		transport = C.sluice_response_events_decode_v2(
			stringPointer(sourceText), C.size_t(len(sourceText)),
			bytePointer(body), C.size_t(len(body)),
			&out,
		)
	}
	runtime.KeepAlive(sourceText)
	runtime.KeepAlive(body)
	if err := classifyResponseTransport(transport); err != nil {
		releaseResponseEvents(&out)
		return ResponseEvents{}, err
	}
	defer releaseResponseEvents(&out)
	if out.code != 0 {
		return ResponseEvents{}, responseEventsFailure(&out)
	}
	if out.len > C.SLUICE_RESPONSE_EVENTS_MAX_EVENTS_BYTES {
		return ResponseEvents{}, ErrResponseEventsTooLarge
	}
	if out.len == 0 {
		return ResponseEvents{}, ErrInvalidArgument
	}
	if out.data == nil {
		return ResponseEvents{}, ErrInvalidArgument
	}
	return parseResponseEvents(unsafe.Slice((*byte)(unsafe.Pointer(out.data)), int(out.len)))
}

// responseEncodeSeed returns one fixed 128-bit identity seed. Randomness stays
// in Go, matching newID's per-response behavior; Rust never reads a random
// source or the system clock. The encode instant is supplied separately by
// EncodeResponseEvents in Go's own time.RFC3339Nano shape.
func responseEncodeSeed() (uint64, uint64, error) {
	var seed [16]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return 0, 0, fmt.Errorf("response events seed: %w", err)
	}
	return binary.LittleEndian.Uint64(seed[:8]), binary.LittleEndian.Uint64(seed[8:]), nil
}

// EncodeResponseEvents encodes one Go-owned response event revision for the
// selected target. Every call supplies a fresh identity seed so independently
// encoded responses do not repeat generated envelope, item or tool-call IDs.
// The same call also supplies the current UTC instant in Go's exact
// time.RFC3339Nano shape, which Ollama's created_at uses; Rust never formats or
// reads the clock. The raw Responses bypass metadata is accepted and ignored by
// the encoder; it exists so a decode result can be sent back unchanged.
func EncodeResponseEvents(target protocol.ID, events ResponseEvents) ([]byte, error) {
	return encodeResponseEvents(target, events, nil)
}

// EncodeResponseEventsWithToolNames is EncodeResponseEvents with the selected
// attempt's immutable tool-name map. Responses restores namespace, custom and
// plain aliases; Messages restores ordinary plain aliases; every other target
// ignores the map. A nil or empty map takes the ordinary path with no alias
// allocation. The map must be paired with the Rust static library built from
// the same source: older decoders reject the plain ordinary record for long
// Messages names.
func EncodeResponseEventsWithToolNames(target protocol.ID, events ResponseEvents, names *protocol.ToolNameMap) ([]byte, error) {
	if names.Len() == 0 {
		return EncodeResponseEvents(target, events)
	}
	return encodeResponseEvents(target, events, names)
}

func encodeResponseEvents(target protocol.ID, events ResponseEvents, names *protocol.ToolNameMap) ([]byte, error) {
	if len(events.Parts) > ResponseEventMaxParts {
		return nil, ErrResponseEventsTooLarge
	}
	envelope, err := encodeResponseEventsBlob(events)
	if err != nil {
		return nil, err
	}
	seedHigh, seedLow, err := responseEncodeSeed()
	if err != nil {
		return nil, err
	}
	createdAt := time.Now().UTC().Format(time.RFC3339Nano)
	targetText := string(target)
	namesBlob, err := encodeToolNameBlob(names)
	if err != nil {
		return nil, err
	}
	var out C.SluiceResponseEventsOutput
	transport := C.sluice_response_events_encode_seeded_clock_names_v1(
		stringPointer(targetText), C.size_t(len(targetText)),
		bytePointer(envelope), C.size_t(len(envelope)),
		C.uint64_t(seedHigh), C.uint64_t(seedLow),
		stringPointer(createdAt), C.size_t(len(createdAt)),
		bytePointer(namesBlob), C.size_t(len(namesBlob)),
		&out,
	)
	runtime.KeepAlive(targetText)
	runtime.KeepAlive(envelope)
	runtime.KeepAlive(createdAt)
	runtime.KeepAlive(namesBlob)
	if err := classifyResponseTransport(transport); err != nil {
		releaseResponseEvents(&out)
		return nil, err
	}
	return copyEncodedResponseEvents(&out)
}

func copyEncodedResponseEvents(out *C.SluiceResponseEventsOutput) ([]byte, error) {
	defer releaseResponseEvents(out)
	if out.code != 0 {
		return nil, responseEventsFailure(out)
	}
	if out.len > C.SLUICE_RESPONSE_EVENTS_MAX_ENCODED_BYTES {
		return nil, ErrResponseEventsTooLarge
	}
	if out.len == 0 {
		return nil, nil
	}
	if out.data == nil {
		return nil, ErrInvalidArgument
	}
	body := make([]byte, int(out.len))
	copy(body, unsafe.Slice((*byte)(unsafe.Pointer(out.data)), int(out.len)))
	return body, nil
}

func releaseResponseEvents(out *C.SluiceResponseEventsOutput) {
	if out.data != nil {
		C.sluice_ffi_buffer_free(out.data, out.len)
		out.data = nil
		out.len = 0
	}
}

func classifyResponseTransport(transport C.uint32_t) error {
	switch uint32(transport) {
	case uint32(C.SLUICE_FFI_STATUS_OK):
		return nil
	case uint32(C.SLUICE_FFI_STATUS_TOO_LARGE):
		return ErrResponseEventsTooLarge
	case uint32(C.SLUICE_FFI_STATUS_PANIC):
		return ErrPanic
	default:
		return ErrInvalidArgument
	}
}

func responseEventsFailure(out *C.SluiceResponseEventsOutput) error {
	issue, ok := responseCodecIssue(uint32(out.code))
	if !ok {
		return ErrInvalidArgument
	}
	detail := ""
	if out.len != 0 {
		if out.data == nil || out.len > C.SLUICE_RESPONSE_EVENTS_MAX_EVENTS_BYTES {
			return ErrInvalidArgument
		}
		detail = string(unsafe.Slice((*byte)(unsafe.Pointer(out.data)), int(out.len)))
	}
	return &ResponseCodecError{Issue: issue, Detail: detail}
}

func responseCodecIssue(code uint32) (ResponseCodecIssue, bool) {
	switch code {
	case uint32(C.SLUICE_RESPONSE_EVENTS_CODE_MALFORMED):
		return ResponseCodecMalformed, true
	case uint32(C.SLUICE_RESPONSE_EVENTS_CODE_DUPLICATE_KEY):
		return ResponseCodecDuplicateKey, true
	case uint32(C.SLUICE_RESPONSE_EVENTS_CODE_TOO_LARGE):
		return ResponseCodecTooLarge, true
	case uint32(C.SLUICE_RESPONSE_EVENTS_CODE_UNSUPPORTED):
		return ResponseCodecUnsupported, true
	case uint32(C.SLUICE_RESPONSE_EVENTS_CODE_UPSTREAM_FAILED):
		return ResponseCodecUpstreamFailed, true
	case uint32(C.SLUICE_RESPONSE_EVENTS_CODE_UNMAPPED_FINISH):
		return ResponseCodecUnmappedFinish, true
	case uint32(C.SLUICE_RESPONSE_EVENTS_CODE_INVALID_TOOL_CALL_ID):
		return ResponseCodecInvalidToolCallID, true
	case uint32(C.SLUICE_RESPONSE_EVENTS_CODE_UNREPRESENTABLE):
		return ResponseCodecUnrepresentable, true
	case uint32(C.SLUICE_RESPONSE_EVENTS_CODE_VERSION):
		return ResponseCodecVersion, true
	default:
		return 0, false
	}
}

func responseProtocolTag(id protocol.ID) (uint8, bool) {
	switch id {
	case protocol.OpenAIChat:
		return responseProtocolTagOpenAIChat, true
	case protocol.OpenAIResponses:
		return responseProtocolTagOpenAIResponses, true
	case protocol.AnthropicMessages:
		return responseProtocolTagAnthropicMessages, true
	case protocol.Gemini:
		return responseProtocolTagGemini, true
	case protocol.Ollama:
		return responseProtocolTagOllama, true
	default:
		return 0, false
	}
}

func responseProtocolFromTag(tag uint8) (protocol.ID, bool) {
	switch tag {
	case responseProtocolTagOpenAIChat:
		return protocol.OpenAIChat, true
	case responseProtocolTagOpenAIResponses:
		return protocol.OpenAIResponses, true
	case responseProtocolTagAnthropicMessages:
		return protocol.AnthropicMessages, true
	case responseProtocolTagGemini:
		return protocol.Gemini, true
	case responseProtocolTagOllama:
		return protocol.Ollama, true
	default:
		return "", false
	}
}

func responseFinishTag(finish ResponseFinishReason) (uint8, bool) {
	switch finish {
	case ResponseFinishStop:
		return responseFinishTagStop, true
	case ResponseFinishLength:
		return responseFinishTagLength, true
	case ResponseFinishToolCalls:
		return responseFinishTagToolCalls, true
	case ResponseFinishContentFilter:
		return responseFinishTagContentFilter, true
	case ResponseFinishRefusal:
		return responseFinishTagRefusal, true
	default:
		return 0, false
	}
}

func responseFinishFromTag(tag uint8) (ResponseFinishReason, bool) {
	switch tag {
	case responseFinishTagStop:
		return ResponseFinishStop, true
	case responseFinishTagLength:
		return ResponseFinishLength, true
	case responseFinishTagToolCalls:
		return ResponseFinishToolCalls, true
	case responseFinishTagContentFilter:
		return ResponseFinishContentFilter, true
	case responseFinishTagRefusal:
		return ResponseFinishRefusal, true
	default:
		return 0, false
	}
}

func responsePartTag(kind ResponsePartKind) (uint8, bool) {
	switch kind {
	case ResponsePartText:
		return responsePartTagText, true
	case ResponsePartThinking:
		return responsePartTagThinking, true
	case ResponsePartToolCall:
		return responsePartTagToolCall, true
	case ResponsePartImage:
		return responsePartTagImage, true
	case ResponsePartGeminiOpaque:
		return responsePartTagGeminiOpaque, true
	default:
		return 0, false
	}
}

func responsePartFromTag(tag uint8) (ResponsePartKind, bool) {
	switch tag {
	case responsePartTagText:
		return ResponsePartText, true
	case responsePartTagThinking:
		return ResponsePartThinking, true
	case responsePartTagToolCall:
		return ResponsePartToolCall, true
	case responsePartTagImage:
		return ResponsePartImage, true
	case responsePartTagGeminiOpaque:
		return ResponsePartGeminiOpaque, true
	default:
		return 0, false
	}
}

func responseTransformationTag(value ResponseInputTransformation) (uint8, bool) {
	switch value {
	case ResponseInputTransformationOrganizationMismatch:
		return responseTransformationTagOrganizationMismatch, true
	case ResponseInputTransformationEndUserMismatch:
		return responseTransformationTagEndUserMismatch, true
	case ResponseInputTransformationModelMismatch:
		return responseTransformationTagModelMismatch, true
	case ResponseInputTransformationPrefixMismatch:
		return responseTransformationTagPrefixMismatch, true
	case ResponseInputTransformationTurnBoundary:
		return responseTransformationTagTurnBoundary, true
	case ResponseInputTransformationUnknown:
		return responseTransformationTagUnknown, true
	default:
		return 0, false
	}
}

func responseTransformationFromTag(tag uint8) (ResponseInputTransformation, bool) {
	switch tag {
	case responseTransformationTagOrganizationMismatch:
		return ResponseInputTransformationOrganizationMismatch, true
	case responseTransformationTagEndUserMismatch:
		return ResponseInputTransformationEndUserMismatch, true
	case responseTransformationTagModelMismatch:
		return ResponseInputTransformationModelMismatch, true
	case responseTransformationTagPrefixMismatch:
		return ResponseInputTransformationPrefixMismatch, true
	case responseTransformationTagTurnBoundary:
		return ResponseInputTransformationTurnBoundary, true
	case responseTransformationTagUnknown:
		return ResponseInputTransformationUnknown, true
	default:
		return 0, false
	}
}

// responseStrings enforces the one retained-payload bound shared by facts and
// parts. Every string appended is charged to the same limit.
type responseStrings struct {
	bytes []byte
}

func (s *responseStrings) put(value string) (uint32, uint32, error) {
	if !utf8.ValidString(value) {
		return 0, 0, ErrInvalidArgument
	}
	if len(s.bytes) > math.MaxUint32 || len(value) > math.MaxUint32 {
		return 0, 0, ErrResponseEventsTooLarge
	}
	total := len(s.bytes) + len(value)
	if total < len(s.bytes) || total > ResponseEventMaxRetainedBytes {
		return 0, 0, ErrResponseEventsTooLarge
	}
	offset := uint32(len(s.bytes))
	length := uint32(len(value))
	s.bytes = append(s.bytes, value...)
	return offset, length, nil
}

func responseMalformed(detail string) error {
	return &ResponseCodecError{Issue: ResponseCodecMalformed, Detail: detail}
}

func putResponsePartString(
	record []byte,
	presence *uint16,
	strings *responseStrings,
	bits uint16,
	value string,
	present bool,
	offsetAt int,
	lengthAt int,
) error {
	if !present {
		return nil
	}
	offset, length, err := strings.put(value)
	if err != nil {
		return err
	}
	*presence |= bits
	binary.LittleEndian.PutUint32(record[offsetAt:offsetAt+4], offset)
	binary.LittleEndian.PutUint32(record[lengthAt:lengthAt+4], length)
	return nil
}

func encodeResponsePart(part ResponsePart, strings *responseStrings) ([]byte, error) {
	tag, ok := responsePartTag(part.Kind)
	if !ok {
		return nil, ErrInvalidArgument
	}
	record := make([]byte, responseCodecPartBytes)
	record[0] = tag
	if part.Origin.Present {
		origin, ok := responseProtocolTag(part.Origin.Protocol)
		if !ok {
			return nil, ErrInvalidArgument
		}
		record[1] = origin
	} else if part.Origin.Protocol != "" {
		return nil, ErrInvalidArgument
	}
	binary.LittleEndian.PutUint64(record[8:16], part.Index)
	var presence uint16
	switch part.Kind {
	case ResponsePartText:
		if err := putResponsePartString(record, &presence, strings, responsePartPresenceText, part.Text, true, 16, 20); err != nil {
			return nil, err
		}
		if err := putResponsePartString(record, &presence, strings, responsePartPresenceID, part.ID, part.ID != "", 24, 28); err != nil {
			return nil, err
		}
		if err := putResponsePartString(record, &presence, strings, responsePartPresenceSignature, part.Signature, part.Signature != "", 56, 60); err != nil {
			return nil, err
		}
		switch part.Phase.State {
		case ResponsePhaseAbsent:
			if part.Phase.Value != "" {
				return nil, ErrInvalidArgument
			}
		case ResponsePhaseNull:
			if part.Phase.Value != "" {
				return nil, ErrInvalidArgument
			}
			record[2] = responsePhaseNull
		case ResponsePhaseValue:
			record[2] = responsePhaseValue
			if err := putResponsePartString(record, &presence, strings, responsePartPresencePhaseValue, part.Phase.Value, true, 72, 76); err != nil {
				return nil, err
			}
		default:
			return nil, ErrInvalidArgument
		}
		if part.Name != "" || part.Namespace != "" || part.Arguments.HasText || part.Arguments.HasJSON ||
			part.Arguments.Text != "" || part.Arguments.JSON != "" || part.Opaque != "" || part.GeminiRaw != "" {
			return nil, ErrInvalidArgument
		}
	case ResponsePartThinking:
		if part.Phase.State != ResponsePhaseAbsent || part.Phase.Value != "" {
			return nil, ErrInvalidArgument
		}
		if err := putResponsePartString(record, &presence, strings, responsePartPresenceText, part.Text, true, 16, 20); err != nil {
			return nil, err
		}
		if err := putResponsePartString(record, &presence, strings, responsePartPresenceID, part.ID, part.ID != "", 24, 28); err != nil {
			return nil, err
		}
		if err := putResponsePartString(record, &presence, strings, responsePartPresenceSignature, part.Signature, part.Signature != "", 56, 60); err != nil {
			return nil, err
		}
		if err := putResponsePartString(record, &presence, strings, responsePartPresenceOpaque, part.Opaque, part.Opaque != "", 64, 68); err != nil {
			return nil, err
		}
		if part.Name != "" || part.Namespace != "" || part.Arguments.HasText || part.Arguments.HasJSON ||
			part.Arguments.Text != "" || part.Arguments.JSON != "" || part.GeminiRaw != "" {
			return nil, ErrInvalidArgument
		}
	case ResponsePartToolCall:
		if part.Phase.State != ResponsePhaseAbsent || part.Phase.Value != "" ||
			part.Text != "" || part.Opaque != "" || part.GeminiRaw != "" ||
			(!part.Arguments.HasText && part.Arguments.Text != "") ||
			(!part.Arguments.HasJSON && part.Arguments.JSON != "") {
			return nil, ErrInvalidArgument
		}
		if err := putResponsePartString(record, &presence, strings, responsePartPresenceID, part.ID, true, 24, 28); err != nil {
			return nil, err
		}
		if err := putResponsePartString(record, &presence, strings, responsePartPresenceName, part.Name, true, 32, 36); err != nil {
			return nil, err
		}
		if err := putResponsePartString(record, &presence, strings, responsePartPresenceNamespace, part.Namespace, part.Namespace != "", 88, 92); err != nil {
			return nil, err
		}
		if err := putResponsePartString(record, &presence, strings, responsePartPresenceArgumentsText, part.Arguments.Text, part.Arguments.HasText, 40, 44); err != nil {
			return nil, err
		}
		if err := putResponsePartString(record, &presence, strings, responsePartPresenceArgumentsJSON, part.Arguments.JSON, part.Arguments.HasJSON, 48, 52); err != nil {
			return nil, err
		}
		if err := putResponsePartString(record, &presence, strings, responsePartPresenceSignature, part.Signature, part.Signature != "", 56, 60); err != nil {
			return nil, err
		}
	case ResponsePartImage:
		if part.Phase.State != ResponsePhaseAbsent || part.Phase.Value != "" ||
			part.Namespace != "" ||
			part.Arguments.HasText || part.Arguments.HasJSON ||
			part.Arguments.Text != "" || part.Arguments.JSON != "" ||
			part.Signature != "" || part.Opaque != "" || part.GeminiRaw != "" ||
			(part.Text == "") != (part.Name == "") ||
			(part.Text != "" && part.ID != "") {
			return nil, ErrInvalidArgument
		}
		switch {
		case part.Text != "":
			if err := putResponsePartString(record, &presence, strings, responsePartPresenceText, part.Text, true, 16, 20); err != nil {
				return nil, err
			}
			if err := putResponsePartString(record, &presence, strings, responsePartPresenceName, part.Name, true, 32, 36); err != nil {
				return nil, err
			}
		case part.ID != "":
			if err := putResponsePartString(record, &presence, strings, responsePartPresenceID, part.ID, true, 24, 28); err != nil {
				return nil, err
			}
		default:
			// No source is the fixed notice; the empty presence word carries it.
		}
	case ResponsePartGeminiOpaque:
		if part.Phase.State != ResponsePhaseAbsent || part.Phase.Value != "" ||
			part.Text != "" || part.ID != "" || part.Name != "" || part.Namespace != "" ||
			part.Arguments.HasText || part.Arguments.HasJSON ||
			part.Arguments.Text != "" || part.Arguments.JSON != "" ||
			part.Signature != "" || part.Opaque != "" {
			return nil, ErrInvalidArgument
		}
		if err := putResponsePartString(record, &presence, strings, responsePartPresenceGeminiRaw, part.GeminiRaw, true, 80, 84); err != nil {
			return nil, err
		}
	}
	binary.LittleEndian.PutUint16(record[4:6], presence)
	return record, nil
}

func encodeResponseEventsBlob(events ResponseEvents) ([]byte, error) {
	if len(events.Parts) > ResponseEventMaxParts {
		return nil, ErrResponseEventsTooLarge
	}
	strings := &responseStrings{bytes: make([]byte, 0, 256)}
	partRecords := make([]byte, 0, len(events.Parts)*responseCodecPartBytes)
	for _, part := range events.Parts {
		record, err := encodeResponsePart(part, strings)
		if err != nil {
			return nil, err
		}
		partRecords = append(partRecords, record...)
	}
	if len(events.Facts.InputTransformations) > responseCodecMaxTransformations {
		return nil, ErrResponseEventsTooLarge
	}
	transformations := make([]byte, len(events.Facts.InputTransformations))
	for index, value := range events.Facts.InputTransformations {
		tag, ok := responseTransformationTag(value)
		if !ok {
			return nil, ErrInvalidArgument
		}
		transformations[index] = tag
	}
	usage := events.Facts.Usage
	if usage.Invalid && !usage.Present {
		return nil, ErrInvalidArgument
	}
	if usage.Invalid && (usage.Input != nil || usage.Cached != nil || usage.CacheWrite != nil ||
		usage.Output != nil || usage.Reasoning != nil) {
		return nil, ErrInvalidArgument
	}
	if !usage.Present && (usage.Input != nil || usage.Cached != nil || usage.CacheWrite != nil ||
		usage.Output != nil || usage.Reasoning != nil) {
		return nil, ErrInvalidArgument
	}
	for _, value := range []*int64{usage.Input, usage.Cached, usage.CacheWrite, usage.Output, usage.Reasoning} {
		if value != nil && *value < 0 {
			return nil, ErrInvalidArgument
		}
	}
	sourceTag, ok := responseProtocolTag(events.Facts.Source)
	if !ok {
		return nil, ErrInvalidArgument
	}
	finishTag, ok := responseFinishTag(events.Facts.Finish)
	if !ok {
		return nil, ErrInvalidArgument
	}
	if len(events.RawResponses.CleanedBody) > ResponseEventMaxBodyBytes {
		return nil, ErrResponseEventsTooLarge
	}
	if !events.Facts.HasStopSequence && events.Facts.StopSequence != "" {
		return nil, ErrInvalidArgument
	}
	if events.RawResponses.HasCleanedBody && !events.RawResponses.Present {
		return nil, ErrInvalidArgument
	}
	if !events.RawResponses.HasCleanedBody && len(events.RawResponses.CleanedBody) != 0 {
		return nil, ErrInvalidArgument
	}
	if events.RawResponses.Present && events.Facts.Source != protocol.OpenAIResponses {
		return nil, ErrInvalidArgument
	}

	idOffset, idLength, err := strings.put(events.Facts.ID)
	if err != nil {
		return nil, err
	}
	modelOffset, modelLength, err := strings.put(events.Facts.Model)
	if err != nil {
		return nil, err
	}
	var stopOffset, stopLength uint32
	if events.Facts.HasStopSequence {
		stopOffset, stopLength, err = strings.put(events.Facts.StopSequence)
		if err != nil {
			return nil, err
		}
	}
	if len(strings.bytes) > math.MaxUint32 || len(transformations) > math.MaxUint32 ||
		len(events.RawResponses.CleanedBody) > math.MaxUint32 {
		return nil, ErrResponseEventsTooLarge
	}
	total := responseCodecHeaderBytes + len(partRecords) + len(transformations) +
		len(strings.bytes) + len(events.RawResponses.CleanedBody)
	if total < responseCodecHeaderBytes || total > responseCodecMaxEventsBytes {
		return nil, ErrResponseEventsTooLarge
	}
	blob := make([]byte, 0, total)
	blob = binary.LittleEndian.AppendUint32(blob, ResponseEventsFormatVersionV2)
	blob = binary.LittleEndian.AppendUint32(blob, uint32(len(events.Parts)))
	blob = binary.LittleEndian.AppendUint32(blob, uint32(len(strings.bytes)))
	blob = binary.LittleEndian.AppendUint32(blob, uint32(len(transformations)))
	blob = binary.LittleEndian.AppendUint32(blob, idOffset)
	blob = binary.LittleEndian.AppendUint32(blob, idLength)
	blob = binary.LittleEndian.AppendUint32(blob, modelOffset)
	blob = binary.LittleEndian.AppendUint32(blob, modelLength)
	blob = binary.LittleEndian.AppendUint32(blob, stopOffset)
	blob = binary.LittleEndian.AppendUint32(blob, stopLength)
	blob = binary.LittleEndian.AppendUint32(blob, uint32(len(events.RawResponses.CleanedBody)))
	blob = binary.LittleEndian.AppendUint32(blob, 0)
	blob = append(blob, sourceTag, finishTag)
	var flags uint16
	if usage.Present {
		flags |= responseEventFlagUsagePresent
	}
	if usage.Invalid {
		flags |= responseEventFlagUsageInvalid
	}
	if events.RawResponses.Present {
		flags |= responseEventFlagBypassPresent
	}
	if events.RawResponses.HasCleanedBody {
		flags |= responseEventFlagCleanedBody
	}
	if events.Facts.HasStopSequence {
		flags |= responseEventFlagStopSequence
	}
	blob = binary.LittleEndian.AppendUint16(blob, flags)
	var usageBits uint16
	for _, field := range []struct {
		set bool
		bit uint16
	}{
		{usage.Input != nil, responseUsageInput},
		{usage.Cached != nil, responseUsageCached},
		{usage.CacheWrite != nil, responseUsageCacheWrite},
		{usage.Output != nil, responseUsageOutput},
		{usage.Reasoning != nil, responseUsageReasoning},
	} {
		if field.set {
			usageBits |= field.bit
		}
	}
	blob = binary.LittleEndian.AppendUint16(blob, usageBits)
	blob = binary.LittleEndian.AppendUint16(blob, 0)
	for _, value := range []*int64{usage.Input, usage.Cached, usage.CacheWrite, usage.Output, usage.Reasoning} {
		var number uint64
		if value != nil {
			number = uint64(*value)
		}
		blob = binary.LittleEndian.AppendUint64(blob, number)
	}
	blob = append(blob, make([]byte, 16)...)
	blob = append(blob, partRecords...)
	blob = append(blob, transformations...)
	blob = append(blob, strings.bytes...)
	blob = append(blob, events.RawResponses.CleanedBody...)
	if len(blob) != total {
		return nil, ErrInvalidArgument
	}
	return blob, nil
}

func parseResponseEvents(blob []byte) (ResponseEvents, error) {
	if len(blob) > responseCodecMaxEventsBytes {
		return ResponseEvents{}, ErrResponseEventsTooLarge
	}
	if len(blob) < responseCodecHeaderBytes {
		return ResponseEvents{}, responseMalformed("response event envelope is truncated")
	}
	if binary.LittleEndian.Uint32(blob[0:4]) != ResponseEventsFormatVersionV2 {
		return ResponseEvents{}, &ResponseCodecError{
			Issue:  ResponseCodecVersion,
			Detail: "response event envelope version is not supported",
		}
	}
	partCount := int(binary.LittleEndian.Uint32(blob[4:8]))
	if partCount > ResponseEventMaxParts {
		return ResponseEvents{}, ErrResponseEventsTooLarge
	}
	stringBytes := int(binary.LittleEndian.Uint32(blob[8:12]))
	transformationBytes := binary.LittleEndian.Uint32(blob[12:16])
	if transformationBytes > responseCodecMaxTransformations {
		return ResponseEvents{}, ErrResponseEventsTooLarge
	}
	transformationCount := int(transformationBytes)
	idOffset := binary.LittleEndian.Uint32(blob[16:20])
	idLength := binary.LittleEndian.Uint32(blob[20:24])
	modelOffset := binary.LittleEndian.Uint32(blob[24:28])
	modelLength := binary.LittleEndian.Uint32(blob[28:32])
	stopOffset := binary.LittleEndian.Uint32(blob[32:36])
	stopLength := binary.LittleEndian.Uint32(blob[36:40])
	cleanedLength := int(binary.LittleEndian.Uint32(blob[40:44]))
	if binary.LittleEndian.Uint32(blob[44:48]) != 0 ||
		binary.LittleEndian.Uint16(blob[54:56]) != 0 ||
		!allZero(blob[96:responseCodecHeaderBytes]) {
		return ResponseEvents{}, responseMalformed("response event header reserved bytes are not zero")
	}
	if stringBytes > ResponseEventMaxRetainedBytes || cleanedLength > ResponseEventMaxBodyBytes {
		return ResponseEvents{}, ErrResponseEventsTooLarge
	}
	partsEnd := responseCodecHeaderBytes + partCount*responseCodecPartBytes
	transformationsEnd := partsEnd + transformationCount
	stringsEnd := transformationsEnd + stringBytes
	total := int64(stringsEnd) + int64(cleanedLength)
	if partsEnd < responseCodecHeaderBytes || transformationsEnd < partsEnd ||
		stringsEnd < transformationsEnd || total != int64(len(blob)) {
		return ResponseEvents{}, responseMalformed("response event envelope sections do not match its length")
	}
	flags := binary.LittleEndian.Uint16(blob[50:52])
	if flags&^uint16(responseEventFlagMask) != 0 {
		return ResponseEvents{}, responseMalformed("response event flags are not recognized")
	}
	usageBits := binary.LittleEndian.Uint16(blob[52:54])
	if usageBits&^uint16(responseUsageMask) != 0 {
		return ResponseEvents{}, responseMalformed("response usage presence bits are not recognized")
	}
	if flags&responseEventFlagUsageInvalid != 0 && flags&responseEventFlagUsagePresent == 0 {
		return ResponseEvents{}, responseMalformed("invalid usage was not present")
	}
	if flags&responseEventFlagUsageInvalid != 0 && usageBits != 0 {
		return ResponseEvents{}, responseMalformed("invalid usage carried known counters")
	}
	if flags&responseEventFlagUsagePresent == 0 && usageBits != 0 {
		return ResponseEvents{}, responseMalformed("absent usage carried counters")
	}
	source, ok := responseProtocolFromTag(blob[48])
	if !ok {
		return ResponseEvents{}, responseMalformed("response source is not a conversation protocol")
	}
	finish, ok := responseFinishFromTag(blob[49])
	if !ok {
		return ResponseEvents{}, responseMalformed("response finish reason is not recognized")
	}
	if flags&responseEventFlagBypassPresent == 0 {
		if flags&responseEventFlagCleanedBody != 0 || cleanedLength != 0 {
			return ResponseEvents{}, responseMalformed("raw Responses cleaned body is present without a bypass")
		}
	} else if source != protocol.OpenAIResponses {
		return ResponseEvents{}, responseMalformed("raw Responses bypass is only valid for an openai-responses source")
	}
	if flags&responseEventFlagCleanedBody == 0 && cleanedLength != 0 {
		return ResponseEvents{}, responseMalformed("raw Responses cleaned body is present without its flag")
	}
	transformations := blob[partsEnd:transformationsEnd]
	strings := blob[transformationsEnd:stringsEnd]
	raw := blob[stringsEnd:]
	copied := 0
	id, _, err := responseString(strings, idOffset, idLength, true, &copied)
	if err != nil {
		return ResponseEvents{}, err
	}
	model, _, err := responseString(strings, modelOffset, modelLength, true, &copied)
	if err != nil {
		return ResponseEvents{}, err
	}
	stopSequence, hasStop, err := responseString(strings, stopOffset, stopLength, flags&responseEventFlagStopSequence != 0, &copied)
	if err != nil {
		return ResponseEvents{}, err
	}
	inputTransformations := make([]ResponseInputTransformation, transformationCount)
	for index, tag := range transformations {
		value, ok := responseTransformationFromTag(tag)
		if !ok {
			return ResponseEvents{}, responseMalformed("response input transformation is not recognized")
		}
		inputTransformations[index] = value
	}
	usage := ResponseUsage{}
	if flags&responseEventFlagUsagePresent != 0 {
		usage.Present = true
		usage.Invalid = flags&responseEventFlagUsageInvalid != 0
		if !usage.Invalid {
			for _, field := range []struct {
				bit    uint16
				offset int
				target **int64
			}{
				{responseUsageInput, 56, &usage.Input},
				{responseUsageCached, 64, &usage.Cached},
				{responseUsageCacheWrite, 72, &usage.CacheWrite},
				{responseUsageOutput, 80, &usage.Output},
				{responseUsageReasoning, 88, &usage.Reasoning},
			} {
				if usageBits&field.bit == 0 {
					continue
				}
				counter := binary.LittleEndian.Uint64(blob[field.offset : field.offset+8])
				if counter > math.MaxInt64 {
					return ResponseEvents{}, responseMalformed("response usage counter exceeds its range")
				}
				value := int64(counter)
				*field.target = &value
			}
		}
	}
	parts := make([]ResponsePart, partCount)
	for index := 0; index < partCount; index++ {
		start := responseCodecHeaderBytes + index*responseCodecPartBytes
		part, err := parseResponsePart(blob[start:start+responseCodecPartBytes], strings, &copied)
		if err != nil {
			return ResponseEvents{}, err
		}
		parts[index] = part
	}
	bypass := ResponseBypass{}
	if flags&responseEventFlagBypassPresent != 0 {
		bypass.Present = true
		if flags&responseEventFlagCleanedBody != 0 {
			bypass.HasCleanedBody = true
			bypass.CleanedBody = make([]byte, len(raw))
			copy(bypass.CleanedBody, raw)
		}
	}
	return ResponseEvents{
		Facts: ResponseFacts{
			Source:               source,
			ID:                   id,
			Model:                model,
			Finish:               finish,
			StopSequence:         stopSequence,
			HasStopSequence:      hasStop,
			Usage:                usage,
			InputTransformations: inputTransformations,
		},
		Parts:        parts,
		RawResponses: bypass,
	}, nil
}

func parseResponsePart(record []byte, strings []byte, copied *int) (ResponsePart, error) {
	if len(record) != responseCodecPartBytes {
		return ResponsePart{}, responseMalformed("response part record is truncated")
	}
	if record[3] != 0 || record[6] != 0 || record[7] != 0 || !allZero(record[96:]) {
		return ResponsePart{}, responseMalformed("response part reserved bytes are not zero")
	}
	kind, ok := responsePartFromTag(record[0])
	if !ok {
		return ResponsePart{}, responseMalformed("response part kind is not recognized")
	}
	var origin ResponseOrigin
	if record[1] != 0 {
		protocolID, ok := responseProtocolFromTag(record[1])
		if !ok {
			return ResponsePart{}, responseMalformed("response part origin is not a conversation protocol")
		}
		origin = ResponseOrigin{Present: true, Protocol: protocolID}
	}
	phaseState := record[2]
	if phaseState > responsePhaseValue {
		return ResponsePart{}, responseMalformed("response phase state is not recognized")
	}
	presence := binary.LittleEndian.Uint16(record[4:6])
	if presence&^uint16(responsePartPresenceMask) != 0 {
		return ResponsePart{}, responseMalformed("response part presence bits are not recognized")
	}
	text, hasText, err := responseString(strings, binary.LittleEndian.Uint32(record[16:20]), binary.LittleEndian.Uint32(record[20:24]), presence&responsePartPresenceText != 0, copied)
	if err != nil {
		return ResponsePart{}, err
	}
	id, hasID, err := responseString(strings, binary.LittleEndian.Uint32(record[24:28]), binary.LittleEndian.Uint32(record[28:32]), presence&responsePartPresenceID != 0, copied)
	if err != nil {
		return ResponsePart{}, err
	}
	name, hasName, err := responseString(strings, binary.LittleEndian.Uint32(record[32:36]), binary.LittleEndian.Uint32(record[36:40]), presence&responsePartPresenceName != 0, copied)
	if err != nil {
		return ResponsePart{}, err
	}
	namespace, hasNamespace, err := responseString(strings, binary.LittleEndian.Uint32(record[88:92]), binary.LittleEndian.Uint32(record[92:96]), presence&responsePartPresenceNamespace != 0, copied)
	if err != nil {
		return ResponsePart{}, err
	}
	if !hasNamespace && (binary.LittleEndian.Uint32(record[88:92]) != 0 || binary.LittleEndian.Uint32(record[92:96]) != 0) {
		return ResponsePart{}, responseMalformed("response part namespace bytes are not zero")
	}
	argumentsText, hasArgumentsText, err := responseString(strings, binary.LittleEndian.Uint32(record[40:44]), binary.LittleEndian.Uint32(record[44:48]), presence&responsePartPresenceArgumentsText != 0, copied)
	if err != nil {
		return ResponsePart{}, err
	}
	argumentsJSON, hasArgumentsJSON, err := responseString(strings, binary.LittleEndian.Uint32(record[48:52]), binary.LittleEndian.Uint32(record[52:56]), presence&responsePartPresenceArgumentsJSON != 0, copied)
	if err != nil {
		return ResponsePart{}, err
	}
	signature, hasSignature, err := responseString(strings, binary.LittleEndian.Uint32(record[56:60]), binary.LittleEndian.Uint32(record[60:64]), presence&responsePartPresenceSignature != 0, copied)
	if err != nil {
		return ResponsePart{}, err
	}
	opaque, hasOpaque, err := responseString(strings, binary.LittleEndian.Uint32(record[64:68]), binary.LittleEndian.Uint32(record[68:72]), presence&responsePartPresenceOpaque != 0, copied)
	if err != nil {
		return ResponsePart{}, err
	}
	phaseValue, hasPhaseValue, err := responseString(strings, binary.LittleEndian.Uint32(record[72:76]), binary.LittleEndian.Uint32(record[76:80]), presence&responsePartPresencePhaseValue != 0, copied)
	if err != nil {
		return ResponsePart{}, err
	}
	geminiRaw, hasGeminiRaw, err := responseString(strings, binary.LittleEndian.Uint32(record[80:84]), binary.LittleEndian.Uint32(record[84:88]), presence&responsePartPresenceGeminiRaw != 0, copied)
	if err != nil {
		return ResponsePart{}, err
	}
	part := ResponsePart{
		Kind:   kind,
		Index:  binary.LittleEndian.Uint64(record[8:16]),
		Origin: origin,
	}
	switch kind {
	case ResponsePartText:
		if presence&^(responsePartPresenceText|responsePartPresenceID|responsePartPresenceSignature|responsePartPresencePhaseValue) != 0 {
			return ResponsePart{}, responseMalformed("text part carried kind-inappropriate fields")
		}
		if !hasText {
			return ResponsePart{}, responseMalformed("text part has no text field")
		}
		part.Text = text
		part.ID = id
		part.Signature = signature
		if hasName || hasNamespace || hasArgumentsText || hasArgumentsJSON || hasOpaque || hasGeminiRaw {
			return ResponsePart{}, responseMalformed("text part carried kind-inappropriate fields")
		}
		switch phaseState {
		case responsePhaseAbsent:
			if hasPhaseValue {
				return ResponsePart{}, responseMalformed("absent response phase carried a value")
			}
		case responsePhaseNull:
			if hasPhaseValue {
				return ResponsePart{}, responseMalformed("null response phase carried a value")
			}
			part.Phase = ResponsePhase{State: ResponsePhaseNull}
		case responsePhaseValue:
			if !hasPhaseValue {
				return ResponsePart{}, responseMalformed("value response phase has no value")
			}
			part.Phase = ResponsePhase{State: ResponsePhaseValue, Value: phaseValue}
		}
	case ResponsePartThinking:
		if phaseState != responsePhaseAbsent ||
			presence&^(responsePartPresenceText|responsePartPresenceID|responsePartPresenceSignature|responsePartPresenceOpaque) != 0 {
			return ResponsePart{}, responseMalformed("thinking part carried kind-inappropriate fields")
		}
		if !hasText {
			return ResponsePart{}, responseMalformed("thinking part has no text field")
		}
		part.Text = text
		part.ID = id
		part.Signature = signature
		part.Opaque = opaque
		if hasName || hasNamespace || hasArgumentsText || hasArgumentsJSON || hasPhaseValue || hasGeminiRaw {
			return ResponsePart{}, responseMalformed("thinking part carried kind-inappropriate fields")
		}
	case ResponsePartToolCall:
		if phaseState != responsePhaseAbsent ||
			presence&^(responsePartPresenceID|responsePartPresenceName|responsePartPresenceNamespace|responsePartPresenceArgumentsText|
				responsePartPresenceArgumentsJSON|responsePartPresenceSignature) != 0 {
			return ResponsePart{}, responseMalformed("tool part carried kind-inappropriate fields")
		}
		if !hasID || !hasName {
			return ResponsePart{}, responseMalformed("tool part has no identity")
		}
		part.ID = id
		part.Name = name
		part.Namespace = namespace
		part.Arguments = ResponseArguments{
			Text:    argumentsText,
			HasText: hasArgumentsText,
			JSON:    argumentsJSON,
			HasJSON: hasArgumentsJSON,
		}
		part.Signature = signature
		if hasText || hasOpaque || hasPhaseValue || hasGeminiRaw {
			return ResponsePart{}, responseMalformed("tool part carried kind-inappropriate fields")
		}
	case ResponsePartImage:
		if phaseState != responsePhaseAbsent || origin.Present ||
			presence&^(responsePartPresenceText|responsePartPresenceID|responsePartPresenceName) != 0 {
			return ResponsePart{}, responseMalformed("image part carried kind-inappropriate fields")
		}
		switch {
		case hasText && hasName && !hasID:
			part.Text = text
			part.Name = name
		case !hasText && !hasName && hasID:
			part.ID = id
		case !hasText && !hasName && !hasID:
			// The empty source is the fixed notice for an image the cross
			// decoder could not carry as bytes.
		default:
			return ResponsePart{}, responseMalformed("image part has no complete source")
		}
		if hasNamespace || hasArgumentsText || hasArgumentsJSON || hasSignature || hasOpaque ||
			hasPhaseValue || hasGeminiRaw {
			return ResponsePart{}, responseMalformed("image part carried kind-inappropriate fields")
		}
	case ResponsePartGeminiOpaque:
		if phaseState != responsePhaseAbsent || presence != responsePartPresenceGeminiRaw || !hasGeminiRaw {
			return ResponsePart{}, responseMalformed("opaque Gemini part carried kind-inappropriate fields")
		}
		part.GeminiRaw = geminiRaw
		if hasText || hasID || hasName || hasArgumentsText || hasArgumentsJSON ||
			hasSignature || hasOpaque || hasPhaseValue {
			return ResponsePart{}, responseMalformed("opaque Gemini part carried kind-inappropriate fields")
		}
	}
	return part, nil
}

// responseString copies one field into Go-owned memory. The copied length is
// charged against the shared string section so overlapping ranges cannot
// multiply materialized strings beyond the envelope.
func responseString(section []byte, offset uint32, length uint32, present bool, copied *int) (string, bool, error) {
	if !present {
		if offset != 0 || length != 0 {
			return "", false, responseMalformed("absent response string carried a range")
		}
		return "", false, nil
	}
	if int64(*copied)+int64(length) > int64(len(section)) {
		return "", false, responseMalformed("overlapping response string ranges exceed the string section")
	}
	start := int64(offset)
	end := start + int64(length)
	if end > int64(len(section)) {
		return "", false, responseMalformed("response string range is outside the string section")
	}
	value := section[int(start):int(end)]
	if !utf8.Valid(value) {
		return "", false, responseMalformed("response string is not UTF-8")
	}
	*copied += int(length)
	return string(value), true, nil
}

func allZero(value []byte) bool {
	for _, item := range value {
		if item != 0 {
			return false
		}
	}
	return true
}
