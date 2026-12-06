// Package gateway validates inbound Chat Completions requests against the fixed
// local contract before any upstream work happens.
//
// It contacts no upstream, extracts no session and guesses nothing from a
// prompt, credential or client address. Validation failures carry stable codes
// and never echo the request body.
package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
	"sluice/internal/upstream"
)

// Stable validation error codes. Callers switch on Code, never on Detail.
const (
	CodeInvalidJSON    = "invalid_json"
	CodeInvalidRequest = "invalid_request"
	CodeBodyTooLarge   = "request_too_large"
	// CodeBudgetUnavailable is the fixed 503 refusal when a representation
	// cannot be admitted into the shared live-request byte budget.
	CodeBudgetUnavailable  = "request_budget_unavailable"
	CodeDepthExceeded      = "json_depth_exceeded"
	CodeDuplicateField     = "duplicate_field"
	CodeUnsupportedParam   = "unsupported_parameter"
	CodeUnsupportedFeature = "unsupported_feature"
	CodeUnknownModel       = "unknown_model"
	CodeInvalidMessages    = "invalid_messages"
	CodeUnsupportedContent = "unsupported_content"
	CodeInvalidToolHistory = "invalid_tool_history"
	CodeConflictingTokens  = "conflicting_max_tokens"
)

// Error is a validation failure carrying a stable category.
type Error struct {
	Code   string
	Detail string
	reason validationReason
	// field and clientMessage are set only for a field-shaped conversion
	// refusal. Both come from fixed package-owned text.
	field         string
	clientMessage string
	// Candidate incompatibility is independent of the safe presentation reason.
	candidateIncompatible bool
}

// A reason refines presentation only, never the existing external code. Detail
// is diagnostic data and may contain client roles or tool IDs; do not expose it.
type validationReason uint8

const (
	reasonSingleChoice validationReason = iota + 1
	reasonRoutingOverride
	reasonOutputLimit
	reasonReasoningCollision
	reasonOutputBudgetChanged
	reasonNoImageCandidate
	reasonFrozenImageUnsupported
	reasonFrozenImageRefused
	reasonUnsupportedField
	// reasonDecisionConversion carries the decision codec's fixed public
	// diagnostic (question, field, limit) as the client message.
	reasonDecisionConversion
)

// SafeReason returns only fixed allowlisted text, or empty for other failures.
func (e *Error) SafeReason() string {
	switch e.reason {
	case reasonSingleChoice:
		return "n must be omitted or 1"
	case reasonRoutingOverride:
		return "routing override fields are not allowed"
	case reasonOutputLimit:
		return "the effective output token limit must be a positive integer within the selected model's output limit"
	case reasonOutputBudgetChanged:
		return "the output token limit must not change after routing"
	case reasonReasoningCollision:
		return "assistant reasoning_content conflicts with the selected provider's reasoning field"
	case reasonNoImageCandidate:
		return "this link has no instance that supports images"
	case reasonFrozenImageUnsupported:
		return "the frozen instance does not support images"
	case reasonFrozenImageRefused:
		return "the frozen instance was recorded as unable to read images"
	case reasonUnsupportedField, reasonDecisionConversion:
		return e.clientMessage
	}
	switch e.Code {
	case CodeCarryState:
		return carryStateDetail
	case CodeCarryUnavailable:
		return carryWriteDetail
	case CodeConflictingTokens:
		return "max_tokens and max_completion_tokens cannot both be set"
	}
	return ""
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

// unknownFieldLabel is the fixed placeholder recorded when a field-shaped
// refusal names no field from the known table. It is never a client key.
const unknownFieldLabel = "unknown field"

// SafeField names the request field of a field-shaped conversion refusal, from
// the protocol package's fixed table, or the fixed unknown-field placeholder
// when the refused key is outside that table. A client key is never returned.
func (e *Error) SafeField() string {
	if e.reason == reasonDecisionConversion {
		// The codec's diagnostic already names the field; an absent field must
		// stay absent instead of reading as an unknown client key.
		return e.field
	}
	if e.reason != reasonUnsupportedField {
		return ""
	}
	if e.field == "" {
		return unknownFieldLabel
	}
	return e.field
}

// Is lets a caller identify one fixed local refusal (for example the
// image-incapable candidate sentinel) by its stable category and diagnostic
// text, without exporting mutable state.
func (e *Error) Is(target error) bool {
	other, ok := target.(*Error)
	return ok && e.Code == other.Code && e.Detail == other.Detail
}

// IsCandidateIncompatible reports a target that cannot represent the source
// request. Admission skips only that frozen candidate; a malformed or globally
// invalid request keeps its own terminal error.
func IsCandidateIncompatible(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.candidateIncompatible
}

func errf(code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// unsupportedFieldErr builds a field-shaped unsupported_feature refusal. The
// field and message are package-owned constants from a fixed vocabulary; a
// client key or value is never passed or echoed.
func unsupportedFieldErr(field, message string) *Error {
	return &Error{Code: CodeUnsupportedFeature, Detail: message, reason: reasonUnsupportedField, field: field, clientMessage: message}
}

// ValidatedRequest is an accepted inbound request. Body keeps the original raw
// JSON so numeric literals are never routed through a float. Limits carries the
// request's shared byte reservation; later stages charge their own
// representations to it before allocating.
type ValidatedRequest struct {
	Carry *ReasoningCarryRequest
	// History names the previous-turn signer of sealed Responses input items.
	// Session admission sets it before candidate validation; nil keeps the raw
	// same-protocol passthrough behavior for directly constructed requests.
	History  *ResponsesHistory
	Model    string
	Stream   bool
	Body     json.RawMessage
	TurnKind string
	Protocol protocol.ID
	Limits   requestbudget.Limits

	// audit is the single request-local memo shared by admission, selected
	// audits, privacy preparation and the final failover gates. It is keyed by
	// exact bytes, protocol and effective limit; it stores no policy verdicts.
	audit *protocol.RequestAuditCache
	// snapshot is the protocol-owned read-only structural view of Body at the
	// admission bound. It is built once by the original validator and shared by
	// admission, audits and candidate evaluation; it is never rebuilt from a
	// rewritten body.
	snapshot *protocol.RequestSnapshot
}

// AuditCache returns the request-local exact-body memo attached by the original
// validator. It is nil only for a directly constructed internal request.
func (r ValidatedRequest) AuditCache() *protocol.RequestAuditCache { return r.audit }

// RequestSnapshot returns the immutable source snapshot when it describes the
// request's current exact bytes and bound; otherwise nil.
func (r ValidatedRequest) RequestSnapshot() *protocol.RequestSnapshot {
	if r.snapshot == nil || !r.snapshot.Matches(sourceProtocol(r), r.Body, r.bodyLimits().HardCapLimit()) {
		return nil
	}
	return r.snapshot
}

// withLimits returns the request with an explicit reservation source.
func (r ValidatedRequest) withLimits(limits requestbudget.Limits) ValidatedRequest {
	if limits.HardCap <= 0 {
		limits.HardCap = requestbudget.DefaultHardCap
	}
	if r.Limits.Hold == nil {
		r.Limits = limits
	}
	return r
}

// bodyLimits is the request's reservation, falling back to the hard cap alone
// for a direct internal caller.
func (r ValidatedRequest) bodyLimits() requestbudget.Limits {
	return r.Limits.Normalized()
}

// sizeError maps a measured representation above the admitted limit onto the
// fixed 413 category. It returns nil for any other failure.
func sizeError(err error) error {
	var upstreamError *upstream.Error
	if errors.As(err, &upstreamError) && upstreamError.Code == upstream.CodeTooLarge {
		return errf(CodeBodyTooLarge, "the selected request exceeds the size limit")
	}
	var conversion *protocol.Error
	if errors.As(err, &conversion) && conversion.Code == protocol.CodeTooLarge {
		return errf(CodeBodyTooLarge, "the selected request exceeds the size limit")
	}
	return nil
}

// sizeRefusal maps a reservation refusal onto the stable client categories:
// above the hard cap is 413, missing shared room is 503.
func sizeRefusal(err error) error {
	switch {
	case errors.Is(err, requestbudget.ErrOverHardCap):
		return errf(CodeBodyTooLarge, "request body exceeds size limit")
	case errors.Is(err, requestbudget.ErrNoSpace):
		return &Error{Code: CodeBudgetUnavailable, Detail: "the request body does not fit the shared live-request budget"}
	}
	return err
}

// reserveInput checks the admitted raw body against the hard cap and the shared
// budget before any decoding or conversion allocates for it.
func reserveInput(limits requestbudget.Limits, raw []byte) error {
	if err := limits.ReserveMeasured(int64(len(raw))); err != nil {
		return sizeRefusal(err)
	}
	return nil
}

var validRoles = map[string]bool{
	"system": true, "user": true, "assistant": true, "tool": true,
}

// decodeTopLevel decodes one strict JSON object and rejects duplicate top-level
// keys and trailing values.
func decodeTopLevel(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	token, err := dec.Token()
	if err != nil {
		return nil, errf(CodeInvalidJSON, "body is not valid JSON")
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return nil, errf(CodeInvalidJSON, "body must be a single JSON object")
	}
	top := make(map[string]json.RawMessage)
	for dec.More() {
		keyToken, err := dec.Token()
		if err != nil {
			return nil, errf(CodeInvalidJSON, "body is not valid JSON")
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, errf(CodeInvalidJSON, "body has a non-string key")
		}
		if _, duplicate := top[key]; duplicate {
			// Defense in depth behind the recursive scanner; the detail stays
			// content-free so a key value can never be echoed.
			return nil, errf(CodeDuplicateField, "json contains a duplicate object field")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, errf(CodeInvalidJSON, "body is not valid JSON")
		}
		top[key] = value
	}
	if _, err := dec.Token(); err != nil {
		return nil, errf(CodeInvalidJSON, "body is not valid JSON")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errf(CodeInvalidJSON, "body must contain a single JSON value")
	}
	return top, nil
}

func requiredString(top map[string]json.RawMessage, field string) (string, error) {
	raw, ok := top[field]
	if !ok {
		return "", errf(CodeInvalidRequest, "%s is required", field)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", errf(CodeInvalidRequest, "%s must be a string", field)
	}
	return value, nil
}

func optionalBool(top map[string]json.RawMessage, field string) (bool, error) {
	raw, ok := top[field]
	if !ok {
		return false, nil
	}
	if isNull(raw) {
		return false, errf(CodeInvalidRequest, "%s must not be null", field)
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, errf(CodeInvalidRequest, "%s must be a boolean", field)
	}
	return value, nil
}

func validateMessages(raw json.RawMessage) error {
	_, err := decodeMessages(raw)
	return err
}

// decodeMessages validates the array shape and returns the decoded members so
// the same unmarshal can seed the request snapshot.
func decodeMessages(raw json.RawMessage) ([]json.RawMessage, error) {
	if len(raw) == 0 || isNull(raw) {
		return nil, errf(CodeInvalidMessages, "messages is required")
	}
	var messages []json.RawMessage
	if err := json.Unmarshal(raw, &messages); err != nil {
		return nil, errf(CodeInvalidMessages, "messages must be an array")
	}
	if len(messages) == 0 {
		return nil, errf(CodeInvalidMessages, "messages must not be empty")
	}
	for _, message := range messages {
		if err := validateMessage(message); err != nil {
			return nil, err
		}
	}
	if err := validateToolSequence(messages); err != nil {
		return nil, err
	}
	return messages, nil
}

// decodeStructuralFields looks up standard fields by exact JSON key, not Go's
// case-folded struct matching. Unknown fields are ignored here, never rewritten
// or rejected; callers retain the original raw body and their existing policy.
func decodeStructuralFields(raw json.RawMessage, fields map[string]any) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return err
	}
	for key, target := range fields {
		if value, exists := object[key]; exists {
			if err := json.Unmarshal(value, target); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateToolSequence tracks outstanding assistant tool-call IDs and requires
// each tool result to match exactly one of them in a valid position. Orphan,
// duplicate, unknown and unresolved histories are rejected before any upstream
// work can happen.
func validateToolSequence(messages []json.RawMessage) error {
	pending := make(map[string]bool)
	declared := make(map[string]bool)
	for _, raw := range messages {
		role, ids, err := chatToolMessage(raw)
		if err != nil {
			return err
		}
		switch role {
		case "assistant":
			if len(pending) > 0 {
				return errf(CodeInvalidToolHistory, "tool results must resolve before the next assistant turn")
			}
			for _, id := range ids {
				if declared[id] {
					return errf(CodeInvalidToolHistory, "tool call id %q is declared twice", id)
				}
				declared[id] = true
				pending[id] = true
			}
		case "tool":
			if !pending[ids[0]] {
				return errf(CodeInvalidToolHistory, "tool result %q does not match an outstanding tool call", ids[0])
			}
			delete(pending, ids[0])
		default:
			if len(pending) > 0 {
				return errf(CodeInvalidToolHistory, "tool results are unresolved")
			}
		}
	}
	if len(pending) > 0 {
		return errf(CodeInvalidToolHistory, "tool results are unresolved")
	}
	return nil
}

func chatToolMessage(raw json.RawMessage) (string, []string, error) {
	var role, resultID string
	var calls json.RawMessage
	if err := decodeStructuralFields(raw, map[string]any{
		"role": &role, "tool_calls": &calls, "tool_call_id": &resultID,
	}); err != nil {
		return "", nil, errf(CodeInvalidMessages, "each message must be an object")
	}
	switch role {
	case "assistant":
		ids, err := assistantToolCallIDs(calls)
		return role, ids, err
	case "tool":
		return role, []string{resultID}, nil
	default:
		return role, nil, nil
	}
}

func assistantToolCallIDs(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || isNull(raw) {
		return nil, nil
	}
	var calls []json.RawMessage
	if err := json.Unmarshal(raw, &calls); err != nil {
		return nil, errf(CodeInvalidToolHistory, "tool_calls must be an array")
	}
	ids := make([]string, 0, len(calls))
	for _, call := range calls {
		var id string
		if err := decodeStructuralFields(call, map[string]any{"id": &id}); err != nil {
			return nil, errf(CodeInvalidToolHistory, "each tool call must be an object")
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func validateMessage(raw json.RawMessage) error {
	var message struct {
		Role             string          `json:"role"`
		Content          json.RawMessage `json:"content"`
		ToolCalls        json.RawMessage `json:"tool_calls"`
		ToolCallID       string          `json:"tool_call_id"`
		FunctionCall     json.RawMessage `json:"function_call"`
		ReasoningContent json.RawMessage `json:"reasoning_content"`
	}
	if err := decodeStructuralFields(raw, map[string]any{
		"role": &message.Role, "content": &message.Content, "tool_calls": &message.ToolCalls,
		"tool_call_id": &message.ToolCallID, "function_call": &message.FunctionCall,
		"reasoning_content": &message.ReasoningContent,
	}); err != nil {
		return errf(CodeInvalidMessages, "each message must be an object")
	}
	if !validRoles[message.Role] {
		return errf(CodeInvalidMessages, "message role %q is not supported", message.Role)
	}
	if len(message.FunctionCall) > 0 && !isNull(message.FunctionCall) {
		return errf(CodeUnsupportedFeature, "legacy function_call is not supported")
	}
	hasToolCalls := len(message.ToolCalls) > 0 && !isNull(message.ToolCalls)
	if hasToolCalls && message.Role != "assistant" {
		return errf(CodeInvalidToolHistory, "tool_calls are only valid on assistant messages")
	}
	switch message.Role {
	case "assistant":
		hasContent := len(message.Content) > 0 && !isNull(message.Content)
		hasReasoning := len(message.ReasoningContent) > 0 && !isNull(message.ReasoningContent)
		if !hasContent && !hasToolCalls && !hasReasoning {
			return errf(CodeInvalidMessages, "assistant message must carry content, tool calls or reasoning")
		}
		if hasContent {
			if err := validateContent(message.Content); err != nil {
				return err
			}
		}
		if hasToolCalls {
			if err := validateToolCalls(message.ToolCalls); err != nil {
				return err
			}
		}
	case "tool":
		if message.ToolCallID == "" {
			return errf(CodeInvalidToolHistory, "tool message requires tool_call_id")
		}
		if len(message.Content) == 0 || isNull(message.Content) {
			return errf(CodeInvalidMessages, "tool message requires content")
		}
		if err := validateContent(message.Content); err != nil {
			return err
		}
	default:
		validate := validateContent
		if message.Role == "user" {
			validate = validateUserContent
		}
		if err := validate(message.Content); err != nil {
			return err
		}
		if isEmptyContent(message.Content) {
			return errf(CodeInvalidMessages, "message content must not be empty")
		}
	}
	return nil
}

// validateContent accepts a string or an array of text-only content parts.
func validateContent(raw json.RawMessage) error {
	return validateContentParts(raw, false)
}

// validateUserContent additionally admits image_url, input_audio and Chat's
// inline PDF file part at the top level of a user message. The shared
// request-media inspector owns every source, media type, field and size rule
// for all three; this whitelist only decides which roles may carry the part.
// System, assistant and tool content remain text-only.
func validateUserContent(raw json.RawMessage) error {
	return validateContentParts(raw, true)
}

func validateContentParts(raw json.RawMessage, allowMedia bool) error {
	if len(raw) == 0 || isNull(raw) {
		return errf(CodeInvalidMessages, "message content is required")
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return nil
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return errf(CodeInvalidMessages, "message content must be a string or content-part array")
	}
	for _, part := range parts {
		var block struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		}
		if err := decodeStructuralFields(part, map[string]any{"type": &block.Type, "text": &block.Text}); err != nil {
			return errf(CodeInvalidMessages, "content part must be an object")
		}
		switch block.Type {
		case "text":
			if block.Text == nil {
				return errf(CodeInvalidMessages, "text content part requires text")
			}
		case "image_url":
			if !allowMedia {
				return errf(CodeUnsupportedContent, "image content is only supported in a user message")
			}
			if err := validateImageContentPart(part); err != nil {
				return err
			}
		case "input_audio":
			if !allowMedia {
				return errf(CodeUnsupportedContent, "audio content is only supported in a user message")
			}
			if err := validateAudioContentPart(part); err != nil {
				return err
			}
		case "file":
			// Chat's user document slot is an inline PDF. Its exact source,
			// media type and field shape are validated by the shared request
			// media inspector over the whole body below.
			if !allowMedia {
				return errf(CodeUnsupportedContent, "document content is only supported in a user message")
			}
		default:
			return errf(CodeUnsupportedContent, "content part type %q is not supported", block.Type)
		}
	}
	return nil
}

// validateImageContentPart checks Chat's nested image shape. The shared
// request-media inspector owns the URL, data URL, base64, media type and
// detail vocabulary, so an image part never inherits a file ID or an unknown
// field from a vendor extension.
func validateImageContentPart(part json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(part, &fields); err != nil {
		return errf(CodeInvalidMessages, "content part must be an object")
	}
	for key := range fields {
		if key != "type" && key != "image_url" {
			return errf(CodeUnsupportedContent, "image content part contains an unsupported field")
		}
	}
	rawImage, ok := fields["image_url"]
	if !ok {
		return errf(CodeInvalidMessages, "image content part requires image_url")
	}
	var image map[string]json.RawMessage
	if err := json.Unmarshal(rawImage, &image); err != nil || image == nil {
		return errf(CodeInvalidMessages, "image_url must be an object")
	}
	for key := range image {
		if key != "url" && key != "detail" {
			return errf(CodeUnsupportedContent, "image source contains an unsupported field")
		}
	}
	rawURL, ok := image["url"]
	if !ok {
		return errf(CodeInvalidMessages, "image_url requires url")
	}
	var ref string
	if err := json.Unmarshal(rawURL, &ref); err != nil {
		return errf(CodeInvalidMessages, "image_url url must be a string")
	}
	var detail string
	if rawDetail, ok := image["detail"]; ok {
		if isNull(rawDetail) {
			return errf(CodeUnsupportedContent, "image detail cannot be null")
		}
		if err := json.Unmarshal(rawDetail, &detail); err != nil {
			return errf(CodeInvalidMessages, "image detail must be a string")
		}
	}
	return nil
}

// validateAudioContentPart checks Chat's exact user input_audio shape. Chat
// carries no URL, file ID or MIME type in this part: only data and format are
// admitted. The shared request-media inspector still owns the base64, format
// and byte-signature rules, so this whitelist cannot admit an unsupported
// format or inline source.
func validateAudioContentPart(part json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(part, &fields); err != nil || fields == nil {
		return errf(CodeInvalidMessages, "content part must be an object")
	}
	for key := range fields {
		if key != "type" && key != "input_audio" {
			return errf(CodeUnsupportedContent, "audio content part contains an unsupported field")
		}
	}
	rawAudio, ok := fields["input_audio"]
	if !ok {
		return errf(CodeInvalidMessages, "audio content part requires input_audio")
	}
	if isNull(rawAudio) {
		return errf(CodeUnsupportedContent, "input_audio cannot be null")
	}
	var audio map[string]json.RawMessage
	if err := json.Unmarshal(rawAudio, &audio); err != nil || audio == nil {
		return errf(CodeInvalidMessages, "input_audio must be an object")
	}
	for key := range audio {
		if key != "data" && key != "format" {
			return errf(CodeUnsupportedContent, "input_audio contains an unsupported field")
		}
	}
	for _, field := range []string{"data", "format"} {
		raw, ok := audio[field]
		if !ok {
			return errf(CodeInvalidMessages, "input_audio requires %s", field)
		}
		if isNull(raw) {
			return errf(CodeUnsupportedContent, "input_audio %s cannot be null", field)
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return errf(CodeInvalidMessages, "input_audio %s must be a string", field)
		}
	}
	return nil
}

// gatewayMediaError maps the shared validator's fixed categories onto the
// gateway's stable content codes without carrying media values.
func gatewayMediaError(err error) error {
	if conversion, ok := err.(*protocol.Error); ok {
		switch conversion.Code {
		case protocol.CodeTooLarge:
			return errf(CodeBodyTooLarge, "media content exceeds the size limit")
		case protocol.CodeInvalidBody:
			return errf(CodeInvalidMessages, "media content is invalid")
		}
	}
	return errf(CodeUnsupportedContent, "media content is not supported")
}

func isEmptyContent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return bytes.Equal(trimmed, []byte(`""`)) || bytes.Equal(trimmed, []byte("[]"))
}

func validateToolCalls(raw json.RawMessage) error {
	var calls []json.RawMessage
	if err := json.Unmarshal(raw, &calls); err != nil {
		return errf(CodeInvalidToolHistory, "tool_calls must be an array")
	}
	for _, call := range calls {
		var entry struct {
			ID       string
			Type     string
			Function json.RawMessage
		}
		if err := decodeStructuralFields(call, map[string]any{
			"id": &entry.ID, "type": &entry.Type, "function": &entry.Function,
		}); err != nil {
			return errf(CodeInvalidToolHistory, "each tool call must be an object")
		}
		var function struct {
			Name      string
			Arguments json.RawMessage
		}
		if len(entry.Function) > 0 {
			if err := decodeStructuralFields(entry.Function, map[string]any{
				"name": &function.Name, "arguments": &function.Arguments,
			}); err != nil {
				return errf(CodeInvalidToolHistory, "tool call function must be an object")
			}
		}
		if entry.ID == "" {
			return errf(CodeInvalidToolHistory, "tool call requires an id")
		}
		if entry.Type != "function" {
			return errf(CodeInvalidToolHistory, "only function tool calls are supported")
		}
		if function.Name == "" {
			return errf(CodeInvalidToolHistory, "tool call function requires a name")
		}
		var arguments string
		if len(function.Arguments) == 0 || isNull(function.Arguments) || json.Unmarshal(function.Arguments, &arguments) != nil {
			return errf(CodeInvalidToolHistory, "tool call arguments must be a string")
		}
	}
	return nil
}

func validateTools(top map[string]json.RawMessage) error {
	if raw, ok := top["tools"]; ok && !isNull(raw) {
		var tools []json.RawMessage
		if err := json.Unmarshal(raw, &tools); err != nil {
			return errf(CodeInvalidToolHistory, "tools must be an array")
		}
		for _, tool := range tools {
			var entry struct {
				Type     string
				Function json.RawMessage
			}
			if err := decodeStructuralFields(tool, map[string]any{"type": &entry.Type, "function": &entry.Function}); err != nil {
				return errf(CodeInvalidToolHistory, "each tool must be an object")
			}
			var name string
			if len(entry.Function) > 0 {
				if err := decodeStructuralFields(entry.Function, map[string]any{"name": &name}); err != nil {
					return errf(CodeInvalidToolHistory, "tool function must be an object")
				}
			}
			if entry.Type != "function" {
				return errf(CodeUnsupportedFeature, "only function tools are supported")
			}
			if name == "" {
				return errf(CodeInvalidToolHistory, "tool function requires a name")
			}
		}
	}
	if raw, ok := top["tool_choice"]; ok && !isNull(raw) {
		if err := validateToolChoice(raw); err != nil {
			return err
		}
	}
	return nil
}

func validateToolChoice(raw json.RawMessage) error {
	var choice string
	if err := json.Unmarshal(raw, &choice); err == nil {
		switch choice {
		case "auto", "none", "required":
			return nil
		default:
			return errf(CodeUnsupportedFeature, "tool_choice %q is not supported", choice)
		}
	}
	var object struct {
		Type     string
		Function json.RawMessage
	}
	if err := decodeStructuralFields(raw, map[string]any{"type": &object.Type, "function": &object.Function}); err != nil {
		return errf(CodeInvalidToolHistory, "tool_choice must be a string or object")
	}
	var name string
	if len(object.Function) > 0 {
		if err := decodeStructuralFields(object.Function, map[string]any{"name": &name}); err != nil {
			return errf(CodeInvalidToolHistory, "tool_choice function must be an object")
		}
	}
	if object.Type != "function" || name == "" {
		return errf(CodeUnsupportedFeature, "only function tool_choice is supported")
	}
	return nil
}

func isNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
