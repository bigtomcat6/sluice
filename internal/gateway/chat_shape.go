package gateway

import (
	"encoding/json"
	"errors"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
)

var errChatShape = errors.New("unsupported chat response representation")

// Stable, finite chat shape rejection reasons. They are safe to log: each names
// only the structural rule that failed, never an observed value.
const (
	chatShapeReasonInvalidUTF8              = "invalid_utf8"
	chatShapeReasonInvalidJSON              = "invalid_json"
	chatShapeReasonDuplicateKey             = "duplicate_key"
	chatShapeReasonJSONDepthExceeded        = "json_depth_exceeded"
	chatShapeReasonTopNotObject             = "top_not_object"
	chatShapeReasonErrorField               = "error_field"
	chatShapeReasonChoicesInvalid           = "choices_invalid"
	chatShapeReasonUsageInvalid             = "usage_invalid"
	chatShapeReasonChoicesCount             = "choices_count"
	chatShapeReasonChoiceInvalid            = "choice_invalid"
	chatShapeReasonChoiceIndexInvalid       = "choice_index_invalid"
	chatShapeReasonContainerInvalid         = "container_invalid"
	chatShapeReasonFinishReasonInvalid      = "finish_reason_invalid"
	chatShapeReasonRoleInvalid              = "role_invalid"
	chatShapeReasonRoleMissing              = "role_missing"
	chatShapeReasonContentInvalid           = "content_invalid"
	chatShapeReasonContentMissing           = "content_missing"
	chatShapeReasonToolCallsInvalid         = "tool_calls_invalid"
	chatShapeReasonToolCallInvalid          = "tool_call_invalid"
	chatShapeReasonToolIndexInvalid         = "tool_index_invalid"
	chatShapeReasonToolFieldInvalid         = "tool_field_invalid"
	chatShapeReasonToolTypeInvalid          = "tool_type_invalid"
	chatShapeReasonToolFunctionInvalid      = "tool_function_invalid"
	chatShapeReasonToolFunctionFieldInvalid = "tool_function_field_invalid"
	chatShapeReasonToolIdentityIDConflict   = "tool_identity_id_conflict"
	chatShapeReasonToolIdentityNameConflict = "tool_identity_name_conflict"
	chatShapeReasonToolIdentityBudget       = "tool_identity_budget"
	chatShapeReasonFrameInvalidUTF8         = "frame_invalid_utf8"
	chatShapeReasonPrivacyRestore           = "privacy_restore_shape"
)

const (
	chatShapeStageStream    = "stream"
	chatShapeStageNonStream = "nonstream"
)

// ChatShapeDiagnostic is the bounded, content-free attribution of one rejected
// chat representation. Indices are -1 when the frame did not reach that element.
// Field is a fixed protocol field name. It is memory-only: callers may log the
// values below but must never persist or forward them.
type ChatShapeDiagnostic struct {
	Reason       string
	Stage        string
	Committed    bool
	ChoiceIndex  int64
	ToolIndex    int64
	Field        string
	FieldPresent bool
	FieldNull    bool
}

// chatShapeError wraps errChatShape so existing errors.Is checks keep working
// while the actual rejection point records its safe structural attribution.
type chatShapeError struct {
	reason       string
	choiceIndex  int64
	toolIndex    int64
	field        string
	fieldPresent bool
	fieldNull    bool
}

func (e *chatShapeError) Error() string {
	return "unsupported chat response representation: " + e.reason
}
func (e *chatShapeError) Unwrap() error { return errChatShape }

func (e *chatShapeError) atChoice(index int64) *chatShapeError {
	e.choiceIndex = index
	return e
}

func (e *chatShapeError) atTool(index int64) *chatShapeError {
	e.toolIndex = index
	return e
}

func chatShapeRejected(reason string) *chatShapeError {
	return &chatShapeError{reason: reason, choiceIndex: -1, toolIndex: -1}
}

func chatShapeRejectedField(reason, field string, raw json.RawMessage, exists bool) *chatShapeError {
	return &chatShapeError{reason: reason, choiceIndex: -1, toolIndex: -1, field: field, fieldPresent: exists, fieldNull: exists && isJSONNull(raw)}
}

// chatShapeReasonForStrictJSON attributes one strict-scanner error to its fixed
// category. The scanner also fails on malformed JSON, trailing values and its
// structural budgets, so only a real duplicate may claim duplicate_key, and a
// scanner message derived from input is never copied into the reason. The
// remaining failures reuse the gateway's existing generic invalid_json category.
func chatShapeReasonForStrictJSON(err error) string {
	switch {
	case errors.Is(err, jsonstrict.ErrDuplicateKey):
		return chatShapeReasonDuplicateKey
	case errors.Is(err, jsonstrict.ErrTooDeep):
		return chatShapeReasonJSONDepthExceeded
	default:
		return chatShapeReasonInvalidJSON
	}
}

func chatShapeDiagnosticOf(err error, stage string, committed bool) *ChatShapeDiagnostic {
	var shape *chatShapeError
	if !errors.As(err, &shape) {
		return nil
	}
	return &ChatShapeDiagnostic{
		Reason:       shape.reason,
		Stage:        stage,
		Committed:    committed,
		ChoiceIndex:  shape.choiceIndex,
		ToolIndex:    shape.toolIndex,
		Field:        shape.field,
		FieldPresent: shape.fieldPresent,
		FieldNull:    shape.fieldNull,
	}
}

// Validate the standard chat shape, never vendor extras or the JSON
// encoded inside an arguments string. Raw bytes remain the forwarding source.
// Optional stream fields may be explicitly null: that delta carries no update.
// A complete nonstream message must still supply concrete required values.
func validateChatResponse(data []byte, stream bool) error {
	return validateChatResponseState(data, stream, nil)
}

// validateChatResponseState validates one frame. A stream carries the per-index
// identity state across frames so a repeated identical id/name is accepted while
// a changed one is rejected before the frame can be forwarded. A nil state means
// this call only validates the frame in isolation (non-streaming, or a direct
// single-frame test).
func validateChatResponseState(data []byte, stream bool, state *chatToolIdentityState) error {
	// encoding/json replaces invalid UTF-8; forwarding the raw bytes must not.
	if !utf8.Valid(data) {
		return chatShapeRejected(chatShapeReasonInvalidUTF8)
	}
	if err := jsonstrict.CheckNoDuplicateKeys(data); err != nil {
		return chatShapeRejected(chatShapeReasonForStrictJSON(err))
	}
	top, ok := chatObject(data)
	if !ok {
		return chatShapeRejected(chatShapeReasonTopNotObject)
	}
	if raw, exists := top["error"]; exists && !isJSONNull(raw) {
		return chatShapeRejectedField(chatShapeReasonErrorField, "error", raw, true)
	}
	var choices []json.RawMessage
	raw, exists := top["choices"]
	if !exists || isJSONNull(raw) || json.Unmarshal(raw, &choices) != nil {
		return chatShapeRejectedField(chatShapeReasonChoicesInvalid, "choices", raw, exists)
	}
	if stream && len(choices) == 0 {
		raw, exists := top["usage"]
		if _, ok := chatObject(raw); !exists || !ok {
			return chatShapeRejectedField(chatShapeReasonUsageInvalid, "usage", raw, exists)
		}
		return nil
	}
	if len(choices) != 1 {
		return chatShapeRejectedField(chatShapeReasonChoicesCount, "choices", raw, true)
	}
	choice, ok := chatObject(choices[0])
	if !ok {
		return chatShapeRejected(chatShapeReasonChoiceInvalid)
	}
	choiceIndex, ok := chatIndexValue(choice["index"], true)
	if !ok {
		return chatShapeRejectedField(chatShapeReasonChoiceIndexInvalid, "index", choice["index"], choice["index"] != nil)
	}
	container := "message"
	if stream {
		container = "delta"
	}
	box, ok := chatObject(choice[container])
	if !ok {
		return chatShapeRejectedField(chatShapeReasonContainerInvalid, container, choice[container], choice[container] != nil).atChoice(choiceIndex)
	}
	if stream {
		if raw, exists := choice["finish_reason"]; exists && !isJSONNull(raw) && !chatString(raw) {
			return chatShapeRejectedField(chatShapeReasonFinishReasonInvalid, "finish_reason", raw, true).atChoice(choiceIndex)
		}
	} else if !chatString(choice["finish_reason"]) {
		return chatShapeRejectedField(chatShapeReasonFinishReasonInvalid, "finish_reason", choice["finish_reason"], choice["finish_reason"] != nil).atChoice(choiceIndex)
	}
	if raw, exists := box["role"]; exists && !(stream && isJSONNull(raw)) {
		var role string
		if json.Unmarshal(raw, &role) != nil || role != "assistant" {
			return chatShapeRejectedField(chatShapeReasonRoleInvalid, "role", raw, true).atChoice(choiceIndex)
		}
	} else if !stream {
		return chatShapeRejectedField(chatShapeReasonRoleMissing, "role", raw, exists).atChoice(choiceIndex)
	}
	if raw, exists := box["content"]; exists {
		if !isJSONNull(raw) && !chatString(raw) {
			return chatShapeRejectedField(chatShapeReasonContentInvalid, "content", raw, true).atChoice(choiceIndex)
		}
	} else if !stream {
		return chatShapeRejectedField(chatShapeReasonContentMissing, "content", raw, exists).atChoice(choiceIndex)
	}
	if stream && state == nil {
		state = newChatToolIdentityState()
	}
	if raw, exists := box["tool_calls"]; exists && !isJSONNull(raw) {
		var calls []json.RawMessage
		if json.Unmarshal(raw, &calls) != nil {
			return chatShapeRejectedField(chatShapeReasonToolCallsInvalid, "tool_calls", raw, true).atChoice(choiceIndex)
		}
		for _, raw := range calls {
			call, ok := chatObject(raw)
			if !ok {
				return chatShapeRejected(chatShapeReasonToolCallInvalid).atChoice(choiceIndex)
			}
			var index int64 = -1
			if stream {
				value, ok := chatIndexValue(call["index"], false)
				if !ok {
					return chatShapeRejectedField(chatShapeReasonToolIndexInvalid, "index", call["index"], call["index"] != nil).atChoice(choiceIndex)
				}
				index = value
			}
			var identity chatToolIdentity
			for _, name := range []string{"id", "type"} {
				raw, exists := call[name]
				if stream && (!exists || isJSONNull(raw)) {
					continue
				}
				if !chatString(raw) {
					return chatShapeRejectedField(chatShapeReasonToolFieldInvalid, name, raw, exists).atChoice(choiceIndex).atTool(index)
				}
				if name == "id" {
					var id string
					_ = json.Unmarshal(raw, &id)
					identity.id, identity.hasID = id, true
				}
				if name == "type" {
					var typ string
					_ = json.Unmarshal(raw, &typ)
					if typ != "function" {
						return chatShapeRejectedField(chatShapeReasonToolTypeInvalid, "type", raw, true).atChoice(choiceIndex).atTool(index)
					}
				}
			}
			raw, exists := call["function"]
			if stream && (!exists || isJSONNull(raw)) {
				if outcome := state.observeOutcome(index, identity); outcome != chatToolIdentityOK {
					return chatToolIdentityRejected(outcome, choiceIndex, index)
				}
				continue
			}
			fn, ok := chatObject(raw)
			if !ok {
				return chatShapeRejectedField(chatShapeReasonToolFunctionInvalid, "function", raw, exists).atChoice(choiceIndex).atTool(index)
			}
			for _, name := range []string{"name", "arguments"} {
				raw, exists := fn[name]
				if stream && (!exists || isJSONNull(raw)) {
					continue
				}
				if !chatString(raw) {
					return chatShapeRejectedField(chatShapeReasonToolFunctionFieldInvalid, name, raw, exists).atChoice(choiceIndex).atTool(index)
				}
				if name == "name" {
					var fnName string
					_ = json.Unmarshal(raw, &fnName)
					// Some providers repeat an empty name on later deltas of
					// the same call. Like an omitted or null name, it carries
					// no identity update; a non-empty value still has to match.
					if fnName != "" {
						identity.name, identity.hasName = fnName, true
					}
				}
			}
			if stream {
				if outcome := state.observeOutcome(index, identity); outcome != chatToolIdentityOK {
					return chatToolIdentityRejected(outcome, choiceIndex, index)
				}
			}
		}
	}
	return nil
}

func chatToolIdentityRejected(outcome chatToolIdentityOutcome, choiceIndex, toolIndex int64) *chatShapeError {
	reason := chatShapeReasonToolIdentityBudget
	field := ""
	switch outcome {
	case chatToolIdentityIDConflict:
		reason, field = chatShapeReasonToolIdentityIDConflict, "id"
	case chatToolIdentityNameConflict:
		reason, field = chatShapeReasonToolIdentityNameConflict, "name"
	}
	return &chatShapeError{reason: reason, choiceIndex: choiceIndex, toolIndex: toolIndex, field: field, fieldPresent: field != ""}
}

func chatObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	err := json.Unmarshal(raw, &obj)
	return obj, err == nil && obj != nil
}

func chatString(raw json.RawMessage) bool {
	if len(raw) == 0 || isJSONNull(raw) {
		return false
	}
	var s string
	return json.Unmarshal(raw, &s) == nil
}

func chatIndex(raw json.RawMessage, zero bool) bool {
	_, ok := chatIndexValue(raw, zero)
	return ok
}

func chatIndexValue(raw json.RawMessage, zero bool) (int64, bool) {
	if len(raw) == 0 || isJSONNull(raw) {
		return 0, false
	}
	var n int64
	if json.Unmarshal(raw, &n) != nil || n < 0 || (zero && n != 0) {
		return 0, false
	}
	return n, true
}

// chatToolIdentity is the optional identity one streaming tool-call delta
// supplies for its index. Omitted and explicit null fields leave hasID/hasName
// false so they never conflict with an earlier value.
type chatToolIdentity struct {
	id, name       string
	hasID, hasName bool
}

// chatToolIdentityState tracks the first id/name seen per tool-call index. It is
// bounded by MaxSSEEventBytes, the existing per-event relay budget, so a stream
// that invents an unlimited number of indexes cannot grow this map without
// bound. The fixed per-entry overhead accounts for the map key and metadata.
const chatToolIdentityEntryBytes = 64

type chatToolIdentityOutcome int

const (
	chatToolIdentityOK chatToolIdentityOutcome = iota
	chatToolIdentityIDConflict
	chatToolIdentityNameConflict
	chatToolIdentityBudget
)

type chatToolIdentityState struct {
	tools map[int64]chatToolIdentity
	bytes int
}

func newChatToolIdentityState() *chatToolIdentityState {
	return &chatToolIdentityState{tools: make(map[int64]chatToolIdentity)}
}

// observe records one index's identity fields and reports false when a later
// frame (or a second call in the same frame) changes either value, or when the
// bounded identity budget is exhausted. An unchanged repeated value is valid.
func (s *chatToolIdentityState) observe(index int64, next chatToolIdentity) bool {
	return s.observeOutcome(index, next) == chatToolIdentityOK
}

// observeOutcome is observe with a finite reason for the rejected identity rule.
func (s *chatToolIdentityState) observeOutcome(index int64, next chatToolIdentity) chatToolIdentityOutcome {
	if !next.hasID && !next.hasName {
		return chatToolIdentityOK
	}
	if s.tools == nil {
		s.tools = make(map[int64]chatToolIdentity)
	}
	current, exists := s.tools[index]
	updated := current
	added := 0
	if !exists {
		added += chatToolIdentityEntryBytes
	}
	if next.hasID {
		switch {
		case current.hasID && current.id != next.id:
			return chatToolIdentityIDConflict
		case !current.hasID:
			updated.id, updated.hasID = next.id, true
			added += len(next.id)
		}
	}
	if next.hasName {
		switch {
		case current.hasName && current.name != next.name:
			return chatToolIdentityNameConflict
		case !current.hasName:
			updated.name, updated.hasName = next.name, true
			added += len(next.name)
		}
	}
	if s.bytes+added > MaxSSEEventBytes {
		return chatToolIdentityBudget
	}
	s.bytes += added
	s.tools[index] = updated
	return chatToolIdentityOK
}
