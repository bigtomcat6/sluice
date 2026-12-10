package decisions

/*
#include "ffi.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"sluice/internal/protocol"
)

// FailureEvidenceFormatVersion is the fixed failure-projection format this Go
// wrapper and the Rust bridge agree on. It is independent of ABIVersion and of
// every other codec format. Version 3 adds the exact request-body-size flag.
const FailureEvidenceFormatVersion uint32 = 3

// FailureEvidenceMaxUnitBytes is the exact complete error-unit bound. One more
// byte is rejected; a shorter unit is still allowed to be malformed, which the
// evidence layer reports as absence of typed semantic evidence.
const FailureEvidenceMaxUnitBytes = 64 << 10

// ErrFailureEvidenceTooLarge reports an error unit over the exact 64 KiB bound.
var ErrFailureEvidenceTooLarge = errors.New("failure evidence unit exceeds the 65536-byte limit")

// FailureOrigin is the transport position that carried one error unit. It is an
// input; a payload can never select it.
type FailureOrigin uint8

const (
	FailureOriginHTTPResponse FailureOrigin = iota
	FailureOriginSuccessBody
	FailureOriginStreamFrame
)

// FailureEvent is the only SSE event spelling that participates in the shape
// fact. Any other event is FailureEventNone; the evidence layer never inspects
// event text beyond these two exact names.
type FailureEvent uint8

const (
	FailureEventNone FailureEvent = iota
	FailureEventError
	FailureEventResponseFailed
)

// FailureClass is the finite failure vocabulary projected from one error unit.
// Its numeric values match upstream.FailureClass exactly so a caller can
// convert without reinterpreting evidence.
type FailureClass uint8

const (
	FailureClassNone FailureClass = iota
	FailureClassRequest
	FailureClassContext
	FailureClassContent
	FailureClassUnknown401
	FailureClassUnknown402
	FailureClassUnknown403
	FailureClassUnknown404
	FailureClassTemporary
	FailureClassRateLimit
	FailureClassModel
	FailureClassCapability
	FailureClassCredential
	FailureClassAccount
	FailureClassQuota
)

// FailureEvidence records how a finite class was established. Numeric values
// match upstream.FailureEvidence; FailureEvidenceVendorRule stays reserved
// because configured-provider recognition is caller policy, never payload
// evidence, and this projection never emits it.
type FailureEvidence uint8

const (
	FailureEvidenceNone FailureEvidence = iota
	FailureEvidenceHTTPStatus
	FailureEvidenceChatProtocol
	FailureEvidenceVendorRule
	FailureEvidenceNativeProtocol
)

// UnknownField is one exact allowlisted wire field. Numeric values match
// upstream.UnknownField.
type UnknownField uint8

const (
	UnknownFieldNone UnknownField = iota
	UnknownFieldPromptCacheKey
	UnknownFieldSafetyIdentifier
	UnknownFieldStore
	UnknownFieldPromptCacheRetention
	UnknownFieldStreamOptions
	UnknownFieldThinking
	UnknownFieldReasoning
	UnknownFieldReasoningEffort
	UnknownFieldChatTemplateKwargs
	UnknownFieldEnableThinking
	UnknownFieldReasoningContent
	UnknownFieldReasoningDetails
)

// UnknownFieldLocation is the finite wire location class one rejection proves.
// Numeric values match upstream.UnknownFieldLocation.
type UnknownFieldLocation uint8

const (
	UnknownFieldLocationNone UnknownFieldLocation = iota
	UnknownFieldLocationTopLevel
	UnknownFieldLocationAssistantMessage
	UnknownFieldLocationBare
)

// FailureUnit is one complete bounded error observation. Protocol, Origin,
// Status, Event and Provisional are caller inputs; Body can never select them.
// An empty Protocol keeps the decisions package's legacy Chat-compatible
// default; any other value must be one of the five conversation protocol ids.
// Body must not exceed FailureEvidenceMaxUnitBytes.
type FailureUnit struct {
	Protocol    protocol.ID
	Origin      FailureOrigin
	Status      int
	Event       FailureEvent
	Provisional bool
	Body        []byte
}

// FailureProjection is the finite typed evidence one error unit carries. It
// deliberately has no scope, penalty, fallback eligibility, cooldown or
// configured-provider rule; the existing caller keeps every decision.
//
// UpstreamMessage is transient observation data. It must not be persisted,
// logged or returned to a client without the caller's existing sanitization and
// transient-sink rules. RawUsage is the exact top-level usage token of a
// non-2xx HTTP body, including an explicit null; it is nil when that member was
// absent. InsufficientCreditsShape is payload-only evidence: the caller still
// applies its official-provider, actual-status and veto/quota gates. The
// type's String and GoString render the message and raw usage as redacted.
type FailureProjection struct {
	Class        FailureClass
	Evidence     FailureEvidence
	Ambiguous403 bool
	// Declared is the payload's own failure-shape fact. It is not the caller's
	// aggregate gateway decision: for a Chat stream frame that aggregate also
	// needs a finite class and an exact status candidate.
	Declared    bool
	Provisional bool

	// ChatStatusCandidate is the exact three-digit Chat stream error code, when
	// one was present. It is never promoted to the actual HTTP status.
	ChatStatusCandidate *int

	UpstreamMessage string
	RawUsage        []byte

	ContextOverflow          bool
	RateLimitSignal          bool
	QuotaSignal              bool
	ImageRefusalVeto         bool
	RequestBodyTooLarge      bool
	InsufficientCreditsShape bool
	UnknownField             UnknownField
	UnknownFieldLocation     UnknownFieldLocation
	UnknownFieldMessageIndex *int
	InvalidEncryptedContent  bool
}

// String renders typed evidence without the transient message or raw usage.
func (p FailureProjection) String() string {
	message := "absent"
	if p.UpstreamMessage != "" {
		message = "[redacted]"
	}
	usage := "absent"
	if p.RawUsage != nil {
		usage = fmt.Sprintf("[redacted %d bytes]", len(p.RawUsage))
	}
	return fmt.Sprintf(
		"failure projection class=%d evidence=%d ambiguous403=%t declared=%t provisional=%t context=%t rate=%t quota=%t imageVeto=%t bodyTooLarge=%t insufficientCreditsShape=%t unknownField=%d unknownLocation=%d invalidEncryptedContent=%t message=%s usage=%s",
		p.Class, p.Evidence, p.Ambiguous403, p.Declared, p.Provisional,
		p.ContextOverflow, p.RateLimitSignal, p.QuotaSignal, p.ImageRefusalVeto, p.RequestBodyTooLarge,
		p.InsufficientCreditsShape, p.UnknownField, p.UnknownFieldLocation,
		p.InvalidEncryptedContent, message, usage,
	)
}

// GoString applies the same redaction to %#v formatting.
func (p FailureProjection) GoString() string { return p.String() }

// FailureEvidenceFormat reports the linked library's failure-projection format.
func FailureEvidenceFormat() uint32 {
	return uint32(C.sluice_failure_evidence_format_v1())
}

func verifyFailureEvidenceFormat(actual uint32) error {
	if actual == FailureEvidenceFormatVersion {
		return nil
	}
	return fmt.Errorf("failure evidence format mismatch: Core requires %d, linked sluice-ffi reports %d; rebuild the Rust static library and Core from the same commit (go run ./scripts/build-ffi --target <host>)", FailureEvidenceFormatVersion, actual)
}

// ProjectFailure projects one complete bounded error unit through Rust. The
// returned message and usage are Go-owned copies; Go never parses the upstream
// JSON. A malformed or truncated unit still yields the same status-only / shape
// evidence the existing Go reader establishes, while an over-bound unit is
// rejected before any slice crosses the boundary.
func ProjectFailure(unit FailureUnit) (FailureProjection, error) {
	if len(unit.Body) > FailureEvidenceMaxUnitBytes {
		return FailureProjection{}, ErrFailureEvidenceTooLarge
	}
	if unit.Status < 0 || unit.Status > 65535 {
		return FailureProjection{}, ErrInvalidArgument
	}
	if unit.Origin > FailureOriginStreamFrame || unit.Event > FailureEventResponseFailed {
		return FailureProjection{}, ErrInvalidArgument
	}
	protocolText := protocolText(unit.Protocol)
	var out C.SluiceFailureOutput
	transport := C.sluice_failure_project_v1(
		stringPointer(protocolText),
		C.size_t(len(protocolText)),
		C.uint32_t(uint32(unit.Origin)),
		C.uint16_t(unit.Status),
		C.uint32_t(uint32(unit.Event)),
		C.uint32_t(boolBit(unit.Provisional)),
		bytePointer(unit.Body),
		C.size_t(len(unit.Body)),
		&out,
	)
	runtime.KeepAlive(protocolText)
	runtime.KeepAlive(unit.Body)
	if err := classifyFailureTransport(transport); err != nil {
		releaseFailure(&out)
		return FailureProjection{}, err
	}
	defer releaseFailure(&out)
	return finishFailure(&out)
}

func boolBit(value bool) uint32 {
	if value {
		return 1
	}
	return 0
}

const (
	failureFlagAmbiguous403             uint32 = 1 << 0
	failureFlagDeclared                 uint32 = 1 << 1
	failureFlagProvisional              uint32 = 1 << 2
	failureFlagContextOverflow          uint32 = 1 << 3
	failureFlagRateLimitSignal          uint32 = 1 << 4
	failureFlagQuotaSignal              uint32 = 1 << 5
	failureFlagImageRefusalVeto         uint32 = 1 << 6
	failureFlagInvalidEncrypted         uint32 = 1 << 7
	failureFlagChatStatusCandidate      uint32 = 1 << 8
	failureFlagUnknownMessageIndex      uint32 = 1 << 9
	failureFlagInsufficientCreditsShape uint32 = 1 << 10
	failureFlagRequestBodyTooLarge      uint32 = 1 << 11
	failureEvidenceNativeWireID                = 3
	failureEvidenceFlagMask             uint32 = failureFlagAmbiguous403 |
		failureFlagDeclared |
		failureFlagProvisional |
		failureFlagContextOverflow |
		failureFlagRateLimitSignal |
		failureFlagQuotaSignal |
		failureFlagImageRefusalVeto |
		failureFlagInvalidEncrypted |
		failureFlagChatStatusCandidate |
		failureFlagUnknownMessageIndex |
		failureFlagInsufficientCreditsShape |
		failureFlagRequestBodyTooLarge
)

// Compile-time parity with both C headers. A mismatch makes the array index
// invalid instead of silently accepting a different bound or id.
var (
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_EVIDENCE_FORMAT_VERSION)-FailureEvidenceFormatVersion]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_EVIDENCE_MAX_UNIT_BYTES)-uint32(FailureEvidenceMaxUnitBytes)]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_ORIGIN_STREAM_FRAME)-uint32(FailureOriginStreamFrame)]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_EVENT_RESPONSE_FAILED)-uint32(FailureEventResponseFailed)]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_FLAG_AMBIGUOUS_403)-failureFlagAmbiguous403]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_FLAG_DECLARED)-failureFlagDeclared]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_FLAG_PROVISIONAL)-failureFlagProvisional]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_FLAG_CONTEXT_OVERFLOW)-failureFlagContextOverflow]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_FLAG_RATE_LIMIT_SIGNAL)-failureFlagRateLimitSignal]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_FLAG_QUOTA_SIGNAL)-failureFlagQuotaSignal]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_FLAG_IMAGE_REFUSAL_VETO)-failureFlagImageRefusalVeto]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_FLAG_INVALID_ENCRYPTED_CONTENT)-failureFlagInvalidEncrypted]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_FLAG_CHAT_STATUS_CANDIDATE)-failureFlagChatStatusCandidate]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_FLAG_UNKNOWN_MESSAGE_INDEX)-failureFlagUnknownMessageIndex]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_FLAG_INSUFFICIENT_CREDITS_SHAPE)-failureFlagInsufficientCreditsShape]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_FLAG_REQUEST_BODY_TOO_LARGE)-failureFlagRequestBodyTooLarge]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_CLASS_QUOTA)-uint32(FailureClassQuota)]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_EVIDENCE_NATIVE_PROTOCOL)-failureEvidenceNativeWireID]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_UNKNOWN_FIELD_REASONING_DETAILS)-uint32(UnknownFieldReasoningDetails)]
	_ = [1]struct{}{}[uint32(C.SLUICE_FAILURE_UNKNOWN_LOCATION_BARE)-uint32(UnknownFieldLocationBare)]
)

func classifyFailureTransport(transport C.uint32_t) error {
	switch uint32(transport) {
	case uint32(C.SLUICE_FFI_STATUS_OK):
		return nil
	case uint32(C.SLUICE_FFI_STATUS_TOO_LARGE):
		return ErrFailureEvidenceTooLarge
	case uint32(C.SLUICE_FFI_STATUS_PANIC):
		return ErrPanic
	default:
		return ErrInvalidArgument
	}
}

func releaseFailure(out *C.SluiceFailureOutput) {
	if out.message != nil {
		C.sluice_ffi_buffer_free(out.message, out.message_len)
		out.message = nil
		out.message_len = 0
	}
	if out.usage != nil {
		C.sluice_ffi_buffer_free(out.usage, out.usage_len)
		out.usage = nil
		out.usage_len = 0
	}
}

func finishFailure(out *C.SluiceFailureOutput) (FailureProjection, error) {
	if out.reserved != 0 {
		return FailureProjection{}, ErrInvalidArgument
	}
	flags := uint32(out.flags)
	if flags&^failureEvidenceFlagMask != 0 {
		return FailureProjection{}, ErrInvalidArgument
	}
	class, ok := failureClassValue(out.failure_class)
	if !ok {
		return FailureProjection{}, ErrInvalidArgument
	}
	evidence, ok := failureEvidenceValue(out.evidence)
	if !ok {
		return FailureProjection{}, ErrInvalidArgument
	}
	if uint8(out.unknown_field) > uint8(C.SLUICE_FAILURE_UNKNOWN_FIELD_REASONING_DETAILS) {
		return FailureProjection{}, ErrInvalidArgument
	}
	if uint8(out.unknown_location) > uint8(C.SLUICE_FAILURE_UNKNOWN_LOCATION_BARE) {
		return FailureProjection{}, ErrInvalidArgument
	}
	if out.message_len > C.SLUICE_FAILURE_EVIDENCE_MAX_UNIT_BYTES ||
		out.usage_len > C.SLUICE_FAILURE_EVIDENCE_MAX_UNIT_BYTES {
		return FailureProjection{}, ErrInvalidArgument
	}

	projection := FailureProjection{
		Class:                    class,
		Evidence:                 evidence,
		Ambiguous403:             flags&failureFlagAmbiguous403 != 0,
		Declared:                 flags&failureFlagDeclared != 0,
		Provisional:              flags&failureFlagProvisional != 0,
		ContextOverflow:          flags&failureFlagContextOverflow != 0,
		RateLimitSignal:          flags&failureFlagRateLimitSignal != 0,
		QuotaSignal:              flags&failureFlagQuotaSignal != 0,
		ImageRefusalVeto:         flags&failureFlagImageRefusalVeto != 0,
		RequestBodyTooLarge:      flags&failureFlagRequestBodyTooLarge != 0,
		InsufficientCreditsShape: flags&failureFlagInsufficientCreditsShape != 0,
		UnknownField:             UnknownField(out.unknown_field),
		UnknownFieldLocation:     UnknownFieldLocation(out.unknown_location),
		InvalidEncryptedContent:  flags&failureFlagInvalidEncrypted != 0,
	}
	if flags&failureFlagChatStatusCandidate != 0 {
		candidate := int(out.chat_status_candidate)
		projection.ChatStatusCandidate = &candidate
	}
	if flags&failureFlagUnknownMessageIndex != 0 {
		index := int(out.message_index)
		if uint64(index) != uint64(out.message_index) {
			return FailureProjection{}, ErrInvalidArgument
		}
		projection.UnknownFieldMessageIndex = &index
	}
	if out.message_len != 0 {
		if out.message == nil {
			return FailureProjection{}, ErrInvalidArgument
		}
		projection.UpstreamMessage = string(unsafe.Slice((*byte)(unsafe.Pointer(out.message)), int(out.message_len)))
	}
	if out.usage_len != 0 {
		if out.usage == nil {
			return FailureProjection{}, ErrInvalidArgument
		}
		projection.RawUsage = make([]byte, int(out.usage_len))
		copy(projection.RawUsage, unsafe.Slice((*byte)(unsafe.Pointer(out.usage)), int(out.usage_len)))
	}
	return projection, nil
}

func failureClassValue(value C.uint8_t) (FailureClass, bool) {
	class := FailureClass(value)
	if class > FailureClassQuota {
		return FailureClassNone, false
	}
	return class, true
}

func failureEvidenceValue(value C.uint8_t) (FailureEvidence, bool) {
	switch uint8(value) {
	case 0:
		return FailureEvidenceNone, true
	case 1:
		return FailureEvidenceHTTPStatus, true
	case 2:
		return FailureEvidenceChatProtocol, true
	case failureEvidenceNativeWireID:
		// The C bridge uses the Rust-native evidence id 3; the Go vocabulary
		// reserves 3 for the never-projected vendor overlay.
		return FailureEvidenceNativeProtocol, true
	default:
		return FailureEvidenceNone, false
	}
}
