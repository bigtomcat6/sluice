// Package decisions is the only cgo boundary for the Rust decision codecs.
//
// Every other package uses this typed API. It copies a returned body before
// releasing the Rust allocation, never retains an input, and reports a fixed
// error for an ABI mismatch, a panic, an invalid argument or a bound breach.
// Translation failures carry the codec's stable code and status; vendor text
// never crosses the boundary.
package decisions

/*
#cgo CFLAGS: -I${SRCDIR}
#include <stdlib.h>
#include "ffi.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"sluice/internal/protocol"
)

// ABIVersion is the C layout and semantic version this Go wrapper requires.
const ABIVersion = 1

// Capabilities are the target facts the codec trusts. Production passes none;
// only the conformance test harness registers an exact route/case grant.
type Capabilities struct {
	Images     bool
	Structured bool
	Boxes      bool
	ExactModel bool
}

// Route identifies one exact frozen target for a test-only capability grant.
type Route struct {
	EndpointID    string
	ProviderID    string
	UpstreamModel string
	Protocol      protocol.ID
}

// Usage is one translated response's observed counters. A nil pointer means the
// counter was absent; it is never replaced by zero.
type Usage struct {
	InputTokens      *int64
	OutputTokens     *int64
	TotalTokens      *int64
	CachedTokens     *int64
	CacheWriteTokens *int64
	ReasoningTokens  *int64
}

// Result is one successful codec call. Status is 200. A request result may
// require the TypeSafe danger-zone image header; a response may carry usage.
type Result struct {
	Body             []byte
	DangerZoneImages bool
	Status           int
	Usage            *Usage
}

// Error is one stable codec outcome. Status is the client HTTP status and Code
// is the documented adapter code. Detail is optional public context naming the
// question, field and limit or constraint; neither it nor any other member ever
// carries upstream bytes or request values.
type Error struct {
	Status int
	Code   string
	Detail string
}

func (e *Error) Error() string {
	if e.Detail != "" {
		return "decision " + e.Code + ": " + e.Detail
	}
	return "decision " + e.Code
}

// ErrPanic reports a caught Rust panic. The process stays alive and the next
// call is independent.
var ErrPanic = errors.New("decision codec panicked")

// ErrTooLarge reports an input aggregate or serialized output over 32 MiB.
var ErrTooLarge = errors.New("decision codec exceeds the 32 MiB bound")

// ErrInvalidArgument reports a malformed id, model or pointer/length pair.
var ErrInvalidArgument = errors.New("decision codec rejected an invalid argument")

// Version reports the linked library's ABI version.
func Version() uint32 {
	return uint32(C.sluice_ffi_abi_version())
}

// Verify compares the linked library with ABIVersion and the event byte-format
// version. Startup calls it; a mismatch is fatal for the process and names the
// rebuild command. The event format check is independent of the request codec
// schema and of the decision C ABI version.
func Verify() error {
	if err := verify(Version()); err != nil {
		return fmt.Errorf("%w (linked archive SHA-256: %s)", err, linkedArchiveSHA256())
	}
	if err := verifyEventCodecFormat(EventCodecFormat()); err != nil {
		return fmt.Errorf("%w (linked archive SHA-256: %s)", err, linkedArchiveSHA256())
	}
	if err := verifyResponseEventsFormat(ResponseEventsFormat()); err != nil {
		return fmt.Errorf("%w (linked archive SHA-256: %s)", err, linkedArchiveSHA256())
	}
	if err := verifyResponseEventsFormatV2(ResponseEventsFormatV2()); err != nil {
		return fmt.Errorf("%w (linked archive SHA-256: %s)", err, linkedArchiveSHA256())
	}
	if err := verifyChatResponseFormat(ChatResponseFormat()); err != nil {
		return fmt.Errorf("%w (linked archive SHA-256: %s)", err, linkedArchiveSHA256())
	}
	if err := verifyFailureEvidenceFormat(FailureEvidenceFormat()); err != nil {
		return fmt.Errorf("%w (linked archive SHA-256: %s)", err, linkedArchiveSHA256())
	}
	return nil
}

func verify(actual uint32) error {
	if actual == ABIVersion {
		return nil
	}
	return fmt.Errorf("decision ABI mismatch: Core requires %d, linked sluice-ffi reports %d; rebuild the Rust static library and Core from the same commit (go run ./scripts/build-ffi --target <host>)", ABIVersion, actual)
}

var codeNames = map[uint32]string{
	0: "",
	1: "invalid_json",
	2: "invalid_body",
	3: "unsupported_feature",
	4: "upstream_failed",
	5: "content_blocked",
	6: "upstream_rejected",
}

func capabilitiesBits(capabilities Capabilities) C.uint32_t {
	var bits C.uint32_t
	if capabilities.Images {
		bits |= C.SLUICE_FFI_CAP_IMAGES
	}
	if capabilities.Structured {
		bits |= C.SLUICE_FFI_CAP_STRUCTURED
	}
	if capabilities.Boxes {
		bits |= C.SLUICE_FFI_CAP_BOXES
	}
	if capabilities.ExactModel {
		bits |= C.SLUICE_FFI_CAP_EXACT_MODEL
	}
	return bits
}

func bytePointer(value []byte) *C.uint8_t {
	if len(value) == 0 {
		return nil
	}
	return (*C.uint8_t)(unsafe.Pointer(&value[0]))
}

func stringPointer(value string) *C.uint8_t {
	if value == "" {
		return nil
	}
	return (*C.uint8_t)(unsafe.Pointer(unsafe.StringData(value)))
}

func argumentLength(value []byte) C.size_t { return C.size_t(len(value)) }

func protocolText(id protocol.ID) string {
	if id == "" {
		return string(protocol.OpenAIChat)
	}
	return string(id)
}

func classify(transport C.uint32_t, out *C.SluiceOutput, result *Result) (Result, error) {
	switch uint32(transport) {
	case uint32(C.SLUICE_FFI_STATUS_OK):
	case uint32(C.SLUICE_FFI_STATUS_TOO_LARGE):
		return Result{}, ErrTooLarge
	case uint32(C.SLUICE_FFI_STATUS_PANIC):
		return Result{}, ErrPanic
	default:
		return Result{}, ErrInvalidArgument
	}
	if out.len > C.SLUICE_FFI_MAX_IO_BYTES {
		return Result{}, ErrTooLarge
	}
	result.Status = int(out.status)
	if out.status == 200 {
		if out.code != 0 {
			return Result{}, ErrInvalidArgument
		}
		if uint32(out.flags)&uint32(C.SLUICE_FFI_FLAG_DANGER_ZONE_IMAGES) != 0 {
			result.DangerZoneImages = true
		}
		if out.usage_present != 0 {
			result.Usage = &Usage{
				InputTokens:      counter(out.input_tokens),
				OutputTokens:     counter(out.output_tokens),
				TotalTokens:      counter(out.total_tokens),
				CachedTokens:     counter(out.cached_tokens),
				CacheWriteTokens: counter(out.cache_write_tokens),
				ReasoningTokens:  counter(out.reasoning_tokens),
			}
		}
		if out.len > 0 {
			if out.data == nil {
				return Result{}, ErrInvalidArgument
			}
			result.Body = append([]byte(nil), unsafe.Slice((*byte)(unsafe.Pointer(out.data)), int(out.len))...)
		}
		return *result, nil
	}
	code, ok := codeNames[uint32(out.code)]
	if !ok || code == "" {
		return Result{}, ErrInvalidArgument
	}
	detail := ""
	if out.len > 0 {
		if out.data == nil {
			return Result{}, ErrInvalidArgument
		}
		// An error outcome reuses the body pair for an optional UTF-8
		// diagnostic. Copy it before release; it is never a response body.
		detail = string(unsafe.Slice((*byte)(unsafe.Pointer(out.data)), int(out.len)))
	}
	return *result, &Error{Status: int(out.status), Code: code, Detail: detail}
}

func counter(value C.int64_t) *int64 {
	if value < 0 {
		return nil
	}
	n := int64(value)
	return &n
}

// release frees the original pointer/length pair even if copying failed.
func release(out *C.SluiceOutput) {
	if out.data != nil {
		C.sluice_ffi_buffer_free(out.data, out.len)
		out.data = nil
		out.len = 0
	}
}

// TranslateRequest converts one client decision request for one target.
func TranslateRequest(source, target protocol.ID, model string, capabilities Capabilities, body []byte) (Result, error) {
	sourceText, targetText, modelText := protocolText(source), protocolText(target), model
	pointer := bytePointer(body)
	var out C.SluiceOutput
	transport := C.sluice_decision_translate_request(
		stringPointer(sourceText), C.size_t(len(sourceText)),
		stringPointer(targetText), C.size_t(len(targetText)),
		stringPointer(modelText), C.size_t(len(modelText)),
		pointer, argumentLength(body),
		capabilitiesBits(capabilities),
		&out,
	)
	defer release(&out)
	return classify(transport, &out, &Result{})
}

// TranslateResponse converts one complete upstream 2xx decision response.
func TranslateResponse(upstream, client protocol.ID, model string, capabilities Capabilities, clientBody, upstreamBody []byte) (Result, error) {
	upstreamText, clientText, modelText := protocolText(upstream), protocolText(client), model
	clientPointer, upstreamPointer := bytePointer(clientBody), bytePointer(upstreamBody)
	var out C.SluiceOutput
	transport := C.sluice_decision_translate_response(
		stringPointer(upstreamText), C.size_t(len(upstreamText)),
		stringPointer(clientText), C.size_t(len(clientText)),
		stringPointer(modelText), C.size_t(len(modelText)),
		clientPointer, argumentLength(clientBody),
		upstreamPointer, argumentLength(upstreamBody),
		capabilitiesBits(capabilities),
		&out,
	)
	defer release(&out)
	return classify(transport, &out, &Result{})
}

// TranslateError classifies one non-2xx upstream decision reply. The real HTTP
// status is the result status; vendor text is never returned.
func TranslateError(upstream, client protocol.ID, upstreamStatus int, body []byte) (*Error, error) {
	upstreamText, clientText := protocolText(upstream), protocolText(client)
	pointer := bytePointer(body)
	var out C.SluiceOutput
	transport := C.sluice_decision_translate_error(
		stringPointer(upstreamText), C.size_t(len(upstreamText)),
		stringPointer(clientText), C.size_t(len(clientText)),
		C.uint16_t(upstreamStatus),
		pointer, argumentLength(body),
		&out,
	)
	defer release(&out)
	status := int(out.status)
	code := codeNames[uint32(out.code)]
	// The error path has no body and never exposes vendor text.
	switch uint32(transport) {
	case uint32(C.SLUICE_FFI_STATUS_OK):
		if code == "" {
			return nil, ErrInvalidArgument
		}
		return &Error{Status: status, Code: code}, nil
	case uint32(C.SLUICE_FFI_STATUS_TOO_LARGE):
		return nil, ErrTooLarge
	case uint32(C.SLUICE_FFI_STATUS_PANIC):
		return nil, ErrPanic
	default:
		return nil, ErrInvalidArgument
	}
}

// grantKey and grants are the test-only capability seam. Production code never
// registers a grant, so its capabilities stay the conservative native text
// profile. The conformance harness scopes one grant to the exact fixture target.
type grantKey struct {
	route Route
}

var testGrants sync.Map

// RegisterTestGrant scopes capabilities to one exact frozen route. It returns a
// restore function. Only tests call it; it is not configuration and cannot be
// reached from a request, provider, model alias or header.
func RegisterTestGrant(route Route, capabilities Capabilities) func() {
	key := grantKey{route: route}
	testGrants.Store(key, capabilities)
	return func() { testGrants.Delete(key) }
}

// CapabilitiesFor returns the registered test grant for this exact route, or
// the conservative production defaults.
func CapabilitiesFor(route Route) Capabilities {
	if value, ok := testGrants.Load(grantKey{route: route}); ok {
		return value.(Capabilities)
	}
	return Capabilities{}
}
