package decisions

/*
#include "ffi.h"
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"unsafe"

	"sluice/internal/protocol"
)

// The conversation request operation is additive: it shares the same cgo
// package, static library and ABI version as the decision codecs, and keeps
// their layout and 32 MiB bound untouched.

// ConversationMaxIOBytes is the independent ceiling for each admitted request
// body and each serialized output body. It is not an aggregate: options and
// carry metadata have their own separate bounds and are never charged to it.
// The decision codec's 32 MiB bound is untouched.
const ConversationMaxIOBytes = 512 << 20

// Conversation options JSON is a small fixed record, bounded independently
// from the request body and the carry metadata.
const conversationMaxOptionsBytes = 1 << 20

// Carry metadata is bounded independently from the request body and output.
// It may be as large as the admitted conversation ceiling itself, but it never
// consumes any part of that ceiling.
const conversationMaxCarryBytes = 512 << 20

// ErrConversationTooLarge reports an input body, options document, carry
// document or serialized output over its own conversation bound. It is
// intentionally distinct from the decision codec's ErrTooLarge so a caller
// cannot confuse the 32 MiB decision bound with the 512 MiB conversation bound.
// A serialized-output refusal that completed the carry restore is returned as a
// ConversationError with Code ConversationCodeTooLarge: it still matches this
// sentinel through errors.Is and retains the completed restore losses.
var ErrConversationTooLarge = errors.New("conversation request exceeds its admitted bound")

// ConversationError codes are stable and map onto the gateway's existing
// selected-conversion categories.
const (
	ConversationCodeUnsupportedFeature = 1
	ConversationCodeInvalidToolCallID  = 2
	ConversationCodeMissingMaxTokens   = 3
	ConversationCodeInvalidBody        = 4
	ConversationCodeTooLarge           = 5
	ConversationCodeCarryState         = 6
	ConversationCodeStreamChanged      = 7
)

const (
	conversationFlagHintDropped      = 1
	conversationFlagUnsupportedField = 2
)

// Conversation loss bits mirror the crate's fixed request-loss vocabulary.
// They are decoded into the gateway's existing sorted labels.
const (
	conversationLossThinking          = 1
	conversationLossThinkingSignature = 2
)

// ConversationError is one stable conversion outcome. Field is a fixed known
// request-field name for a field-shaped refusal, or empty for an anonymous
// unknown field. Detail is the codec's fixed diagnostic and never carries a
// request value.
type ConversationError struct {
	Code        int
	FieldShaped bool
	Field       string
	Detail      string
	// Losses are the fixed request-loss labels completed before a later
	// bound or encode failure. A restore failure carries none.
	Losses []string
}

func (e *ConversationError) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("conversation code %d: %s: %s", e.Code, e.Field, e.Detail)
	}
	return fmt.Sprintf("conversation code %d", e.Code)
}

// Is keeps a serialized-output bound refusal on the documented conversation
// overflow identity. errors.Is(err, ErrConversationTooLarge) therefore stays
// true even though the typed failure also carries the restore losses that were
// completed before the bound check. No other code matches the sentinel.
func (e *ConversationError) Is(target error) bool {
	return e != nil && e.Code == ConversationCodeTooLarge && target == ErrConversationTooLarge
}

// ConversationIntent is the resolved thinking intent. Exactly one of Disabled,
// BudgetTokens or Effort applies; none set means an explicit on-without-level.
type ConversationIntent struct {
	Disabled     bool
	BudgetTokens *int64
	Effort       string
}

// CarryPhase is one assistant text phase: absent, explicit JSON null or a
// value. Set distinguishes a recorded phase from an absent member.
type CarryPhase struct {
	Set   bool
	Null  bool
	Value string
}

// CarryItem is one ordered sealed reasoning item.
type CarryItem struct {
	ID         string
	Summary    string
	Ciphertext string
}

// CarryRecord is one admitted reasoning-carry record, already verified by the
// gateway. It contains no store, owner, issuer or endpoint authority. Sealed is
// the gateway's per-record decision: only a sealed record carries its original
// call IDs and item ciphertext, and only a sealed record may replace both.
type CarryRecord struct {
	Replacement string
	Original    string
	Round       string
	BeforeCall  int
	HasText     bool
	Sealed      bool
	Phase       *CarryPhase
	Items       []CarryItem
}

// ConversationOptions are the frozen facts of one request conversion.
type ConversationOptions struct {
	Model              string
	Stream             bool
	DefaultMaxTokens   *int64
	MaxTokensOverride  *int64
	Intent             *ConversationIntent
	AllowMaxEffort     bool
	Strict             bool
	ChatReasoningField string
	OutputLimit        *int64
	HardCap            int64
}

// ConversationLossCounts are the exact occurrence counts of the fixed request
// loss categories. Zero means the category did not occur. Counts are
// occurrences, never bytes or tokens.
type ConversationLossCounts struct {
	Thinking             int
	ThinkingSignature    int
	HintField            int
	CacheControl         int
	ToolError            int
	Compaction           int
	PromptCacheOptions   int
	PromptCacheRetention int
}

// Total reports the exact sum of all fixed loss observations.
func (c ConversationLossCounts) Total() int {
	return c.Thinking + c.ThinkingSignature + c.HintField + c.CacheControl +
		c.ToolError + c.Compaction + c.PromptCacheOptions + c.PromptCacheRetention
}

// ConversationResult is one successful conversion. Body is a read-only view of
// the Rust-owned wire body and stays valid only until Release. The caller must
// defer Release and make its own single Go-owned copy before returning the
// body to any longer-lived owner.
type ConversationResult struct {
	Body         []byte
	DroppedHints bool
	// Losses are the sorted, deduplicated fixed request-loss labels: the
	// completed restore losses plus the target encoder losses. They exist only
	// after the output was bounded and encoded.
	Losses []string
	// LossCounts carries the exact occurrence count behind each label. It is
	// the zero value when the conversion had no fixed loss.
	LossCounts ConversationLossCounts
	// ToolNames is the immutable alias map this exact conversion produced. Nil
	// for every request without namespaced or custom Responses tools.
	ToolNames *protocol.ToolNameMap
	owned     conversationOwned
}

type conversationOwned struct {
	data     *C.uint8_t
	length   C.size_t
	field    *C.uint8_t
	fieldLen C.size_t
	names    *C.uint8_t
	namesLen C.size_t
	released bool
}

// Release frees the Rust-owned body, field and alias table. It is safe to call
// more than once and must be called even when the body was ignored.
func (r *ConversationResult) Release() {
	if r == nil || r.owned.released {
		return
	}
	r.owned.released = true
	r.Body = nil
	r.ToolNames = nil
	releaseConversationPair(&r.owned.data, &r.owned.length)
	releaseConversationPair(&r.owned.field, &r.owned.fieldLen)
	releaseConversationPair(&r.owned.names, &r.owned.namesLen)
}

func releaseConversationPair(data **C.uint8_t, length *C.size_t) {
	if *data != nil {
		C.sluice_ffi_buffer_free(*data, *length)
		*data = nil
		*length = 0
	}
}

type optionsDocument struct {
	Model              string      `json:"model"`
	Stream             bool        `json:"stream"`
	DefaultMaxTokens   *int64      `json:"default_max_tokens,omitempty"`
	MaxTokensOverride  *int64      `json:"max_tokens_override,omitempty"`
	Intent             *intentJSON `json:"intent,omitempty"`
	AllowMaxEffort     bool        `json:"allow_max_effort"`
	Strict             bool        `json:"strict"`
	ChatReasoningField string      `json:"chat_reasoning_field"`
	OutputLimit        *int64      `json:"output_limit,omitempty"`
}

type intentJSON struct {
	Disabled     bool    `json:"disabled,omitempty"`
	BudgetTokens *int64  `json:"budget_tokens,omitempty"`
	Effort       *string `json:"effort,omitempty"`
}

type carryDocument struct {
	Replacement string     `json:"replacement"`
	Original    string     `json:"original"`
	Round       string     `json:"round"`
	BeforeCall  int        `json:"before_call"`
	HasText     bool       `json:"has_text,omitempty"`
	Sealed      bool       `json:"sealed"`
	Phase       *phaseJSON `json:"phase,omitempty"`
	Items       []itemJSON `json:"items"`
}

type phaseJSON struct {
	Set   bool    `json:"set"`
	Null  bool    `json:"null,omitempty"`
	Value *string `json:"value,omitempty"`
}

type itemJSON struct {
	ID         string `json:"id"`
	Summary    string `json:"summary,omitempty"`
	Ciphertext string `json:"ciphertext"`
}

// conversationPartsWithin applies each documented conversation bound on its
// own. It never sums the parts: an admitted body, an options record and carry
// metadata each get their full bound.
func conversationPartsWithin(bodyLen, optionsLen, carryLen int64) error {
	if bodyLen < 0 || bodyLen > ConversationMaxIOBytes ||
		optionsLen < 0 || optionsLen > conversationMaxOptionsBytes ||
		carryLen < 0 || carryLen > conversationMaxCarryBytes {
		return ErrConversationTooLarge
	}
	return nil
}

// ConvertRequest decodes, adjusts, restores and encodes one conversation
// request. Inputs are borrowed only for the duration of the call. The returned
// body aliases Rust memory until Release; the caller makes the single
// ownership copy.
func ConvertRequest(source, target protocol.ID, body []byte, options ConversationOptions, carry []CarryRecord) (*ConversationResult, error) {
	if options.HardCap <= 0 || options.HardCap > ConversationMaxIOBytes {
		return nil, ErrInvalidArgument
	}
	optionsBytes, err := encodeOptions(options)
	if err != nil {
		return nil, ErrInvalidArgument
	}
	carryBytes, err := encodeCarry(carry)
	if err != nil {
		return nil, ErrInvalidArgument
	}
	// Every part is held to its own bound. The request body and the output use
	// the caller's effective hard cap; options and carry stay independent so a
	// valid combination is never rejected by a synthetic aggregate.
	if err := conversationPartsWithin(int64(len(body)), int64(len(optionsBytes)), int64(len(carryBytes))); err != nil {
		return nil, err
	}
	if int64(len(body)) > options.HardCap {
		return nil, ErrConversationTooLarge
	}
	sourceText, targetText := string(source), string(target)
	var out C.SluiceConversationOutputV2
	transport := C.sluice_conversation_request_v2(
		stringPointer(sourceText), C.size_t(len(sourceText)),
		stringPointer(targetText), C.size_t(len(targetText)),
		bytePointer(optionsBytes), C.size_t(len(optionsBytes)),
		bytePointer(carryBytes), C.size_t(len(carryBytes)),
		bytePointer(body), C.size_t(len(body)),
		C.size_t(options.HardCap),
		&out,
	)
	// The borrowed inputs must stay live until the synchronous call returns.
	runtime.KeepAlive(body)
	runtime.KeepAlive(optionsBytes)
	runtime.KeepAlive(carryBytes)
	runtime.KeepAlive(sourceText)
	runtime.KeepAlive(targetText)
	return classifyConversation(transport, &out, options.HardCap)
}

// classifyConversation projects the C result. A successful body is a
// read-only view; every error copies only its fixed, safe diagnostics.
func classifyConversation(transport C.uint32_t, out *C.SluiceConversationOutputV2, hardCap int64) (*ConversationResult, error) {
	if uint32(transport) != uint32(C.SLUICE_FFI_STATUS_OK) {
		releaseConversation(out)
		switch uint32(transport) {
		case uint32(C.SLUICE_FFI_STATUS_TOO_LARGE):
			return nil, ErrConversationTooLarge
		case uint32(C.SLUICE_FFI_STATUS_PANIC):
			return nil, ErrPanic
		default:
			return nil, ErrInvalidArgument
		}
	}
	result := &ConversationResult{
		owned: conversationOwned{data: out.data, length: out.len, field: out.field, fieldLen: out.field_len, names: out.names, namesLen: out.names_len},
	}
	if out.len > C.SLUICE_CONVERSATION_MAX_IO_BYTES ||
		out.field_len > C.SLUICE_CONVERSATION_MAX_OPTIONS_BYTES ||
		out.names_len > C.SLUICE_CONVERSATION_MAX_NAMES_BYTES ||
		int64(out.len) > hardCap {
		result.Release()
		return nil, ErrConversationTooLarge
	}
	if out.status == 200 {
		if out.code != 0 {
			result.Release()
			return nil, ErrInvalidArgument
		}
		if uint32(out.flags)&conversationFlagHintDropped != 0 {
			result.DroppedHints = true
		}
		result.LossCounts = conversationLossCounts(*out)
		result.Losses = conversationLossLabels(uint32(out.losses), result.LossCounts)
		if result.DroppedHints && !hasConversationLoss(result.Losses, protocol.LossHintField) {
			result.Losses = append(result.Losses, protocol.LossHintField)
			sort.Strings(result.Losses)
		}
		if out.len > 0 {
			if out.data == nil {
				result.Release()
				return nil, ErrInvalidArgument
			}
			result.Body = unsafe.Slice((*byte)(unsafe.Pointer(out.data)), int(out.len))
		}
		if out.names_count == 0 {
			if out.names != nil || out.names_len != 0 {
				result.Release()
				return nil, ErrInvalidArgument
			}
		} else {
			if out.names_count > C.SLUICE_CONVERSATION_MAX_NAMES_ENTRIES ||
				out.names == nil || out.names_len == 0 ||
				uint32(out.names_count) == ^uint32(0) {
				result.Release()
				return nil, ErrInvalidArgument
			}
			names, err := decodeToolNameBlob(unsafe.Slice((*byte)(unsafe.Pointer(out.names)), int(out.names_len)))
			if err != nil || names.Len() != int(out.names_count) {
				result.Release()
				return nil, ErrInvalidArgument
			}
			result.ToolNames = names
		}
		return result, nil
	}
	failureCounts := conversationLossCounts(*out)
	failure := &ConversationError{Code: int(out.code), Losses: conversationLossLabels(uint32(out.losses), failureCounts)}
	switch failure.Code {
	case ConversationCodeUnsupportedFeature, ConversationCodeInvalidToolCallID,
		ConversationCodeMissingMaxTokens, ConversationCodeInvalidBody,
		ConversationCodeTooLarge, ConversationCodeCarryState, ConversationCodeStreamChanged:
	default:
		result.Release()
		return nil, ErrInvalidArgument
	}
	if failure.Code == ConversationCodeTooLarge {
		// The codec's own bound is the same typed conversation overflow as the
		// pre-call checks, and never the decision codec's 32 MiB error.
		// Return the typed failure so completed restore losses survive a later
		// bound/encode refusal. A restore failure itself publishes none.
		result.Release()
		return nil, failure
	}
	if uint32(out.flags)&conversationFlagUnsupportedField != 0 {
		failure.FieldShaped = true
		if out.field_len > 0 {
			if out.field == nil {
				result.Release()
				return nil, ErrInvalidArgument
			}
			failure.Field = string(unsafe.Slice((*byte)(unsafe.Pointer(out.field)), int(out.field_len)))
		}
	}
	if out.len > 0 {
		if out.data == nil {
			result.Release()
			return nil, ErrInvalidArgument
		}
		failure.Detail = string(unsafe.Slice((*byte)(unsafe.Pointer(out.data)), int(out.len)))
	} else if failure.Code == ConversationCodeUnsupportedFeature && failure.FieldShaped {
		result.Release()
		return nil, ErrInvalidArgument
	}
	result.Release()
	return nil, failure
}

// releaseConversation frees all three pairs of a still-unprojected result.
func releaseConversation(out *C.SluiceConversationOutputV2) {
	releaseConversationPair(&out.data, &out.len)
	releaseConversationPair(&out.field, &out.field_len)
	releaseConversationPair(&out.names, &out.names_len)
}

func encodeOptions(options ConversationOptions) ([]byte, error) {
	document := optionsDocument{
		Model:              options.Model,
		Stream:             options.Stream,
		DefaultMaxTokens:   options.DefaultMaxTokens,
		MaxTokensOverride:  options.MaxTokensOverride,
		AllowMaxEffort:     options.AllowMaxEffort,
		Strict:             options.Strict,
		ChatReasoningField: options.ChatReasoningField,
		OutputLimit:        options.OutputLimit,
	}
	if options.Intent != nil {
		intent := &intentJSON{Disabled: options.Intent.Disabled, BudgetTokens: options.Intent.BudgetTokens}
		if !options.Intent.Disabled && options.Intent.BudgetTokens == nil && options.Intent.Effort != "" {
			effort := options.Intent.Effort
			intent.Effort = &effort
		}
		document.Intent = intent
	}
	return json.Marshal(document)
}

func encodeCarry(carry []CarryRecord) ([]byte, error) {
	if len(carry) == 0 {
		return nil, nil
	}
	document := make([]carryDocument, 0, len(carry))
	for _, record := range carry {
		entry := carryDocument{
			Replacement: record.Replacement,
			Original:    record.Original,
			Round:       record.Round,
			BeforeCall:  record.BeforeCall,
			HasText:     record.HasText,
			Sealed:      record.Sealed,
			Items:       make([]itemJSON, 0, len(record.Items)),
		}
		if record.HasText && record.Phase != nil {
			phase := &phaseJSON{Set: record.Phase.Set, Null: record.Phase.Null}
			if record.Phase.Set && !record.Phase.Null {
				value := record.Phase.Value
				phase.Value = &value
			}
			entry.Phase = phase
		}
		for _, item := range record.Items {
			entry.Items = append(entry.Items, itemJSON{ID: item.ID, Summary: item.Summary, Ciphertext: item.Ciphertext})
		}
		document = append(document, entry)
	}
	return json.Marshal(document)
}

// conversationLossCounts reads the exact fixed-category counts from the
// additive v2 struct. The v1 decoder leaves them zero.
func conversationLossCounts(out C.SluiceConversationOutputV2) ConversationLossCounts {
	return ConversationLossCounts{
		Thinking:             int(out.thinking_losses),
		ThinkingSignature:    int(out.thinking_signature_losses),
		HintField:            int(out.hint_field_losses),
		CacheControl:         int(out.cache_control_losses),
		ToolError:            int(out.tool_error_losses),
		Compaction:           int(out.compaction_losses),
		PromptCacheOptions:   int(out.prompt_cache_options_losses),
		PromptCacheRetention: int(out.prompt_cache_retention_losses),
	}
}

// conversationLossLabels materializes the exact counts (and the legacy bits as
// a fallback) into the protocol package's sorted label vocabulary. Empty stays
// nil.
func conversationLossLabels(bits uint32, counts ConversationLossCounts) []string {
	var labels []string
	if counts.Thinking != 0 {
		labels = append(labels, protocol.LossThinking)
	}
	if counts.ThinkingSignature != 0 {
		labels = append(labels, protocol.LossThinkingSignature)
	}
	if counts.HintField != 0 {
		labels = append(labels, protocol.LossHintField)
	}
	if counts.CacheControl != 0 {
		labels = append(labels, protocol.LossCacheControl)
	}
	if counts.ToolError != 0 {
		labels = append(labels, protocol.LossToolError)
	}
	if counts.Compaction != 0 {
		labels = append(labels, protocol.LossCompaction)
	}
	if counts.PromptCacheOptions != 0 {
		labels = append(labels, protocol.LossPromptCacheOptions)
	}
	if counts.PromptCacheRetention != 0 {
		labels = append(labels, protocol.LossPromptCacheRetention)
	}
	if len(labels) == 0 {
		// A linked v1 conversation archive has no counts; the two thinking
		// bits stay the compatibility fallback. Hint is carried by its own
		// flag and appended by the caller.
		if bits&conversationLossThinking != 0 {
			labels = append(labels, protocol.LossThinking)
		}
		if bits&conversationLossThinkingSignature != 0 {
			labels = append(labels, protocol.LossThinkingSignature)
		}
	}
	if len(labels) > 1 {
		sort.Strings(labels)
	}
	return labels
}

func hasConversationLoss(labels []string, want string) bool {
	for _, label := range labels {
		if label == want {
			return true
		}
	}
	return false
}

// ConversationLosses returns the fixed labels a conversion completed before a
// later bound or encode failure. A restore failure reports none, a serialized
// overflow keeps the restore losses completed before it, and an unrecognized
// error has no labels.
func ConversationLosses(err error) []string {
	var failure *ConversationError
	if !errors.As(err, &failure) {
		return nil
	}
	return failure.Losses
}

// IsConversationError reports whether err is a typed conversion outcome.
func IsConversationError(err error) bool {
	var failure *ConversationError
	return errors.As(err, &failure)
}
