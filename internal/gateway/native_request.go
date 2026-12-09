package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"unicode/utf8"

	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
	"sluice/internal/upstream"
)

// ValidateNativeRequest extracts the security, route and continuation facts one
// generation entry needs before any target is chosen. It deliberately does not
// decode the request into the shared IR: a later candidate-specific stage owns
// the full semantic audit and exact conversion. Chat keeps the existing raw
// validator so empty or non-object function arguments remain valid history.
func ValidateNativeRequest(rc configured.RequestContext, raw []byte) (ValidatedRequest, error) {
	limits := requestbudget.Limits{HardCap: config.MaxRequestBodyBytes}
	if err := reserveInput(limits, raw); err != nil {
		return ValidatedRequest{}, err
	}
	return validateNativeRequestWithin(rc, raw, limits)
}

// ValidateNativeRequestWithin is ValidateNativeRequest for a request that
// already carries the HTTP edge's shared byte reservation.
func ValidateNativeRequestWithin(rc configured.RequestContext, raw []byte, limits requestbudget.Limits) (ValidatedRequest, error) {
	if err := reserveInput(limits, raw); err != nil {
		return ValidatedRequest{}, err
	}
	return validateNativeRequestWithin(rc, raw, limits)
}

func validateNativeRequestWithin(rc configured.RequestContext, raw []byte, limits requestbudget.Limits) (ValidatedRequest, error) {
	id := rc.Protocol
	if id == "" {
		id = protocol.OpenAIChat
	}
	if id != protocol.SystemOne && protocol.IsDecision(id) {
		return validateDecisionAdmission(id, raw, limits)
	}
	if err := validateNativeDocument(raw, limits); err != nil {
		return ValidatedRequest{}, err
	}
	descriptor, ok := protocol.Lookup(id)
	if !ok {
		return ValidatedRequest{}, errf(CodeInvalidRequest, "the request protocol is not supported")
	}
	if id == protocol.OpenAIChat {
		request, err := validateChatRequest(raw, limits)
		if err != nil {
			return ValidatedRequest{}, err
		}
		if !credentials.ValidLinkID(request.Model) {
			return ValidatedRequest{}, errf(CodeInvalidRequest, "model must be a valid route id")
		}
		request.Protocol = id
		return request, nil
	}

	if id == protocol.SystemOne {
		if err := protocol.ValidateSystemOneRequestWithin(raw, limits.HardCap); err != nil {
			return ValidatedRequest{}, nativeSystemOneError(err)
		}
		top, err := decodeTopLevel(raw)
		if err != nil {
			return ValidatedRequest{}, configuredError(err)
		}
		model, err := nativeRouteModel(top)
		if err != nil {
			return ValidatedRequest{}, err
		}
		// A decision admission is an independent request: state and questions
		// never describe a conversation turn, tool history or session, and the
		// wire has no streaming variant. new_turn labels decision bookkeeping
		// only; decision identity stays outside this validator.
		return newValidatedNative(id, model, false, raw, "new_turn", limits, top), nil
	}

	top, err := decodeTopLevel(raw)
	if err != nil {
		return ValidatedRequest{}, configuredError(err)
	}
	// Refuse origin/routing controls before unknown-member sanitation can
	// remove them from a same-wire body.
	if err := rejectRoutingOverrides(top); err != nil {
		return ValidatedRequest{}, err
	}
	if id == protocol.Gemini {
		if _, exists := top["model"]; exists {
			return ValidatedRequest{}, errf(CodeUnsupportedParam, "Gemini selects the model by request path")
		}
		if _, exists := top["stream"]; exists {
			return ValidatedRequest{}, errf(CodeUnsupportedParam, "Gemini selects the stream mode by request path")
		}
		if !credentials.ValidLinkID(rc.EndpointID) {
			return ValidatedRequest{}, errf(CodeInvalidRequest, "the route id is invalid")
		}
		turn, err := geminiTurn(top)
		if err != nil {
			return ValidatedRequest{}, err
		}
		return newValidatedNative(id, rc.EndpointID, rc.Stream, raw, turn, limits, top), nil
	}

	model, err := nativeRouteModel(top)
	if err != nil {
		return ValidatedRequest{}, err
	}
	stream, err := nativeBodyStream(top, descriptor.DefaultStream)
	if err != nil {
		return ValidatedRequest{}, err
	}
	var turn string
	switch id {
	case protocol.OpenAIResponses:
		if err := upstream.ValidateResponsesStateless(top); err != nil {
			var stateful *upstream.ResponsesStatefulError
			if errors.As(err, &stateful) {
				return ValidatedRequest{}, unsupportedFieldErr(stateful.Field, stateful.Error())
			}
			return ValidatedRequest{}, errf(CodeInvalidRequest, "the request does not match the Responses profile")
		}
		if err := nativeResponsesHints(top); err != nil {
			return ValidatedRequest{}, err
		}
		turn, err = responsesTurn(top)
	case protocol.AnthropicMessages:
		if err := nativeMessagesMaxTokens(top); err != nil {
			return ValidatedRequest{}, err
		}
		if err := nativeMessagesHints(top); err != nil {
			return ValidatedRequest{}, err
		}
		turn, err = messagesTurn(top)
	case protocol.Ollama:
		turn, err = ollamaTurn(top)
	default:
		err = errf(CodeInvalidRequest, "the request protocol is not supported")
	}
	if err != nil {
		return ValidatedRequest{}, err
	}
	return newValidatedNative(id, model, stream, raw, turn, limits, top), nil
}

// validateDecisionAdmission accepts the decision-family envelope before a
// target is chosen. It checks only the shared byte/Unicode bounds, extracts the
// route model and freezes the non-stream mode; the Rust codec owns the complete
// per-wire schema and duplicate-key validation when a candidate is assembled.
// In particular, duplicate keys are not collapsed here so the codec can return
// its own invalid_json outcome.
func validateDecisionAdmission(id protocol.ID, raw []byte, limits requestbudget.Limits) (ValidatedRequest, error) {
	if err := reserveInput(limits, raw); err != nil {
		return ValidatedRequest{}, err
	}
	if !utf8.Valid(raw) || !jsonstrict.ValidUnicode(raw) {
		return ValidatedRequest{}, errf(CodeInvalidJSON, "body is not valid UTF-8 JSON")
	}
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		// The decision codecs report duplicate keys as invalid_json, including
		// escaped spellings of the same key. Keep that code instead of letting
		// the shared conversation duplicate-field code win.
		return ValidatedRequest{}, errf(CodeInvalidJSON, "body fails strict JSON validation")
	}
	top, err := decodeTopLevel(raw)
	if err != nil {
		var field *Error
		if errors.As(err, &field) && (field.Code == CodeDuplicateField || field.Code == CodeInvalidJSON) {
			return ValidatedRequest{}, errf(CodeInvalidJSON, "body fails strict JSON validation")
		}
		return ValidatedRequest{}, configuredError(err)
	}
	model, err := nativeRouteModel(top)
	if err != nil {
		return ValidatedRequest{}, err
	}
	return newValidatedNative(id, model, false, raw, "new_turn", limits, top), nil
}

// nativeSystemOneError maps the native profile's fixed categories onto the
// existing stable gateway codes without carrying request content or profile
// detail to the client.
func nativeSystemOneError(err error) error {
	var profileError *protocol.Error
	if errors.As(err, &profileError) {
		switch profileError.Code {
		case protocol.CodeUnsupported:
			return errf(CodeUnsupportedFeature, "the request contains an unsupported System One field")
		case protocol.CodeInvalidJSON:
			return errf(CodeInvalidJSON, "body fails strict JSON validation")
		case protocol.CodeTooLarge:
			return errf(CodeBodyTooLarge, "request body exceeds size limit")
		}
	}
	return errf(CodeInvalidRequest, "the request does not match the System One profile")
}

func validateNativeDocument(raw []byte, limits requestbudget.Limits) error {
	if err := reserveInput(limits, raw); err != nil {
		return err
	}
	if !utf8.Valid(raw) || !jsonstrict.ValidUnicode(raw) {
		return errf(CodeInvalidJSON, "body is not valid UTF-8 JSON")
	}
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		switch {
		case errors.Is(err, jsonstrict.ErrDuplicateKey):
			return errf(CodeDuplicateField, "json contains a duplicate object field")
		case errors.Is(err, jsonstrict.ErrTooDeep):
			return errf(CodeDepthExceeded, "body fails strict JSON validation")
		default:
			return errf(CodeInvalidJSON, "body fails strict JSON validation")
		}
	}
	return nil
}

func newValidatedNative(id protocol.ID, model string, stream bool, raw []byte, turn string, limits requestbudget.Limits, top map[string]json.RawMessage) ValidatedRequest {
	// validateNativeDocument already proved size, UTF-8, escaped Unicode and
	// duplicate keys for these exact bytes, and top came from that same decode,
	// so the snapshot constructor cannot refuse them. A nil snapshot would only
	// disable reuse and keep the complete path.
	snapshot, _ := protocol.NewValidatedRequestSnapshot(id, raw, limits.HardCapLimit(), top, nil)
	return ValidatedRequest{
		Model:    model,
		Stream:   stream,
		Body:     append(json.RawMessage(nil), raw...),
		TurnKind: turn,
		Protocol: id,
		Limits:   limits,
		snapshot: snapshot,
		audit:    snapshot.NewAuditCache(),
	}
}

func nativeRouteModel(top map[string]json.RawMessage) (string, error) {
	raw, ok := top["model"]
	if !ok || isNull(raw) {
		return "", errf(CodeInvalidRequest, "model is required")
	}
	var model string
	if json.Unmarshal(raw, &model) != nil {
		return "", errf(CodeInvalidRequest, "model must be a string")
	}
	if !credentials.ValidLinkID(model) {
		return "", errf(CodeInvalidRequest, "model must be a valid route id")
	}
	return model, nil
}

func nativeBodyStream(top map[string]json.RawMessage, defaultValue bool) (bool, error) {
	raw, ok := top["stream"]
	if !ok {
		return defaultValue, nil
	}
	if isNull(raw) {
		return false, errf(CodeInvalidRequest, "stream must be a boolean")
	}
	var stream bool
	if json.Unmarshal(raw, &stream) != nil {
		return false, errf(CodeInvalidRequest, "stream must be a boolean")
	}
	return stream, nil
}

func nativeMessagesMaxTokens(top map[string]json.RawMessage) error {
	raw, ok := top["max_tokens"]
	if !ok || isNull(raw) {
		return errf(CodeInvalidRequest, "max_tokens is required")
	}
	var maxTokens int64
	if json.Unmarshal(raw, &maxTokens) != nil || maxTokens <= 0 {
		return errf(CodeInvalidRequest, "max_tokens must be a positive integer")
	}
	return nil
}

// nativeMessagesHints validates the C4 native hint shapes that the governed
// thinking strip or the raw same-protocol path can otherwise hide from the
// selected codec. The values stay raw: a target that can carry them keeps the
// exact bytes, and the conversion stage owns any loss observation.
func nativeMessagesHints(top map[string]json.RawMessage) error {
	if raw, ok := top["thinking"]; ok && !isNull(raw) {
		thinking, err := nativeObject(raw, "thinking")
		if err != nil {
			return err
		}
		if raw, ok := thinking["display"]; ok && !isNull(raw) {
			var display string
			if json.Unmarshal(raw, &display) != nil {
				return errf(CodeInvalidMessages, "thinking display must be a string")
			}
			if display != "summarized" && display != "omitted" {
				return errf(CodeInvalidMessages, "thinking display is not recognized")
			}
		}
	}
	raw, ok := top["tools"]
	if !ok || isNull(raw) {
		return nil
	}
	tools, err := nativeArray(raw, "tools")
	if err != nil {
		return err
	}
	for _, rawTool := range tools {
		tool, err := nativeObject(rawTool, "tool")
		if err != nil {
			return err
		}
		raw, ok := tool["defer_loading"]
		if !ok || isNull(raw) {
			continue
		}
		var deferLoading bool
		if json.Unmarshal(raw, &deferLoading) != nil {
			return errf(CodeInvalidMessages, "tool defer_loading must be a boolean")
		}
	}
	return nil
}

// nativeResponsesHints validates the C4 Responses hint envelopes that a raw
// same-protocol target would otherwise forward without the selected codec's
// source-compatible shape check.
func nativeResponsesHints(top map[string]json.RawMessage) error {
	raw, ok := top["reasoning"]
	if !ok || isNull(raw) {
		return nil
	}
	reasoning, err := nativeObject(raw, "reasoning")
	if err != nil {
		return err
	}
	raw, ok = reasoning["context"]
	if !ok || isNull(raw) {
		return nil
	}
	var context string
	if json.Unmarshal(raw, &context) != nil {
		return errf(CodeInvalidMessages, "reasoning context must be a string")
	}
	switch context {
	case "auto", "current_turn", "all_turns":
		return nil
	}
	return errf(CodeInvalidMessages, "reasoning context is not recognized")
}

func nativeObject(raw json.RawMessage, what string) (map[string]json.RawMessage, error) {
	var object map[string]json.RawMessage
	if len(raw) == 0 || isNull(raw) || json.Unmarshal(raw, &object) != nil || object == nil {
		return nil, errf(CodeInvalidMessages, "%s must be an object", what)
	}
	return object, nil
}

func nativeArray(raw json.RawMessage, what string) ([]json.RawMessage, error) {
	var items []json.RawMessage
	if len(raw) == 0 || isNull(raw) || json.Unmarshal(raw, &items) != nil {
		return nil, errf(CodeInvalidMessages, "%s must be an array", what)
	}
	return items, nil
}

func nativeRequiredString(object map[string]json.RawMessage, field, what string) (string, error) {
	raw, ok := object[field]
	if !ok || isNull(raw) {
		return "", errf(CodeInvalidMessages, "%s is required", what)
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", errf(CodeInvalidMessages, "%s must be a string", what)
	}
	return value, nil
}

func nativeOptionalString(object map[string]json.RawMessage, field string) (string, error) {
	raw, ok := object[field]
	if !ok || isNull(raw) {
		return "", nil
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", errf(CodeInvalidMessages, "%s must be a string", field)
	}
	return value, nil
}

func nativeIsString(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '"'
}

type nativeOpenCall struct {
	id, name string
	custom   bool
}

type nativeToolCalls struct {
	open []nativeOpenCall
	seen map[string]bool
}

func (c *nativeToolCalls) pending() int { return len(c.open) }

func (c *nativeToolCalls) add(id, name string, requireID, custom bool) error {
	if name == "" {
		return errf(CodeInvalidToolHistory, "tool call requires a name")
	}
	if requireID && id == "" {
		return errf(CodeInvalidToolHistory, "tool call requires an id")
	}
	if id != "" {
		if c.seen == nil {
			c.seen = make(map[string]bool)
		}
		if c.seen[id] {
			return errf(CodeInvalidToolHistory, "tool call id is duplicated")
		}
		c.seen[id] = true
	}
	c.open = append(c.open, nativeOpenCall{id: id, name: name, custom: custom})
	return nil
}

func (c *nativeToolCalls) answer(id, name string, requireID, requireName, custom bool) error {
	if requireID && id == "" {
		return errf(CodeInvalidToolHistory, "tool result requires a tool call id")
	}
	if requireName && name == "" {
		return errf(CodeInvalidToolHistory, "tool result requires a tool name")
	}
	if id == "" && name == "" {
		return errf(CodeInvalidToolHistory, "tool result names no tool call")
	}
	found := -1
	if id != "" {
		for i, call := range c.open {
			if call.id == id {
				found = i
				break
			}
		}
		if found < 0 {
			return errf(CodeInvalidToolHistory, "tool result matches no outstanding tool call")
		}
		if c.open[found].custom != custom || name != "" && c.open[found].name != name {
			return errf(CodeInvalidToolHistory, "tool result conflicts with its tool call")
		}
	} else {
		matches := 0
		for i, call := range c.open {
			if call.name == name {
				found = i
				matches++
			}
		}
		if matches == 0 {
			return errf(CodeInvalidToolHistory, "tool result matches no outstanding tool call")
		}
		if matches > 1 {
			return errf(CodeInvalidToolHistory, "tool result matches more than one tool call")
		}
	}
	c.open = append(c.open[:found], c.open[found+1:]...)
	return nil
}

func responsesTurn(top map[string]json.RawMessage) (string, error) {
	raw, ok := top["input"]
	if !ok || isNull(raw) {
		return "", errf(CodeInvalidMessages, "input is required")
	}
	if nativeIsString(raw) {
		var input string
		if json.Unmarshal(raw, &input) != nil {
			return "", errf(CodeInvalidMessages, "input must be a string or array")
		}
		return "new_turn", nil
	}
	items, err := nativeArray(raw, "input")
	if err != nil {
		return "", err
	}
	if len(items) == 0 {
		return "", errf(CodeInvalidMessages, "input must not be empty")
	}
	calls := &nativeToolCalls{}
	lastNew := false
	for _, rawItem := range items {
		item, err := nativeObject(rawItem, "input item")
		if err != nil {
			return "", err
		}
		kind, err := nativeOptionalString(item, "type")
		if err != nil {
			return "", err
		}
		if kind == "" {
			if _, hasRole := item["role"]; hasRole {
				kind = "message"
			}
		}
		switch kind {
		case "message":
			role, err := nativeRequiredString(item, "role", "message role")
			if err != nil {
				return "", err
			}
			if _, err := nativeOptionalString(item, "id"); err != nil {
				return "", err
			}
			switch role {
			case "user", "system", "developer":
				if calls.pending() > 0 {
					return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
				}
				lastNew = true
			case "assistant":
				if calls.pending() > 0 {
					return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
				}
				lastNew = false
			default:
				return "", errf(CodeInvalidMessages, "message role is not supported")
			}
		case "additional_tools":
			// A mid-conversation tool declaration adds callable functions but is
			// not conversation text. Its tools are request-scoped, so it never
			// answers or resolves an outstanding call.
			if calls.pending() > 0 {
				return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
			}
			role, err := nativeRequiredString(item, "role", "additional_tools role")
			if err != nil {
				return "", err
			}
			if role != "developer" {
				return "", errf(CodeInvalidMessages, "additional_tools requires the developer role")
			}
			rawTools, ok := item["tools"]
			if !ok || isNull(rawTools) {
				return "", errf(CodeInvalidMessages, "additional_tools tools is required")
			}
			if _, err := nativeArray(rawTools, "additional_tools tools"); err != nil {
				return "", err
			}
			if _, err := nativeOptionalString(item, "id"); err != nil {
				return "", err
			}
			// Unknown siblings are stripped by the request boundary; admission
			// only retains the declaration facts it needs.
			lastNew = false
		case "function_call", "custom_tool_call":
			id, err := nativeRequiredString(item, "call_id", "function call id")
			if err != nil {
				return "", err
			}
			name, err := nativeRequiredString(item, "name", "function name")
			if err != nil {
				return "", err
			}
			if err := calls.add(id, name, true, kind == "custom_tool_call"); err != nil {
				return "", err
			}
			lastNew = false
		case "function_call_output", "custom_tool_call_output":
			id, err := nativeRequiredString(item, "call_id", "function call id")
			if err != nil {
				return "", err
			}
			if err := calls.answer(id, "", true, false, kind == "custom_tool_call_output"); err != nil {
				return "", err
			}
			lastNew = false
		case "reasoning":
			if calls.pending() > 0 {
				return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
			}
			lastNew = false
		case "compaction":
			// A sealed compaction item replays origin-bound history. It is
			// never new input, and it cannot stand between a tool call and its
			// result.
			if calls.pending() > 0 {
				return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
			}
			raw, ok := item["encrypted_content"]
			if !ok || !nativeIsString(raw) {
				return "", errf(CodeInvalidMessages, "compaction encrypted_content is required")
			}
			var encrypted string
			if json.Unmarshal(raw, &encrypted) != nil || encrypted == "" {
				return "", errf(CodeInvalidMessages, "compaction encrypted_content is required")
			}
			if _, err := nativeOptionalString(item, "id"); err != nil {
				return "", err
			}
			// Unknown siblings are stripped by the request boundary; the sealed
			// ciphertext and its origin decision stay unchanged.
			lastNew = false
		case "item_reference":
			return "", unsupportedFieldErr("item_reference", "stateful Responses field item_reference cannot be converted")
		default:
			if kind == "web_search_call" || kind == "web_search_call_output" {
				return "", unsupportedFieldErr("input", "web search items cannot be converted")
			}
			// The item type is client-chosen, so only the owning known field is
			// named; the key itself is never echoed.
			return "", unsupportedFieldErr("input", "input contains an unsupported item type")
		}
	}
	if calls.pending() > 0 {
		return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
	}
	if lastNew {
		return "new_turn", nil
	}
	return "continuation", nil
}

func messagesTurn(top map[string]json.RawMessage) (string, error) {
	raw, ok := top["messages"]
	if !ok || isNull(raw) {
		return "", errf(CodeInvalidMessages, "messages is required")
	}
	messages, err := nativeArray(raw, "messages")
	if err != nil {
		return "", err
	}
	if len(messages) == 0 {
		return "", errf(CodeInvalidMessages, "messages must not be empty")
	}
	calls := &nativeToolCalls{}
	lastNew := false
	for _, rawMessage := range messages {
		message, err := nativeObject(rawMessage, "message")
		if err != nil {
			return "", err
		}
		role, err := nativeRequiredString(message, "role", "message role")
		if err != nil {
			return "", err
		}
		switch role {
		case "assistant":
			if calls.pending() > 0 {
				return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
			}
			lastNew = false
			content, ok := message["content"]
			if ok && !isNull(content) {
				if err := messagesAssistantContent(content, calls); err != nil {
					return "", err
				}
			}
		case "system":
			// A system entry after a conversation turn is a real client shape.
			// It is new input like a user turn but never answers a tool call.
			if calls.pending() > 0 {
				return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
			}
			content, ok := message["content"]
			if !ok || isNull(content) {
				return "", errf(CodeInvalidMessages, "message content is required")
			}
			hasInput, sawResult, err := messagesUserContent(message, calls)
			if err != nil {
				return "", err
			}
			if sawResult {
				return "", errf(CodeInvalidMessages, "system message cannot carry a tool result")
			}
			lastNew = hasInput
		case "user":
			pendingBefore := calls.pending()
			hasInput, sawResult, err := messagesUserContent(message, calls)
			if err != nil {
				return "", err
			}
			if pendingBefore > 0 && !sawResult {
				return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
			}
			if hasInput && calls.pending() > 0 {
				return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
			}
			lastNew = hasInput
		default:
			return "", errf(CodeInvalidMessages, "message role is not supported")
		}
	}
	if calls.pending() > 0 {
		return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
	}
	if lastNew {
		return "new_turn", nil
	}
	return "continuation", nil
}

func messagesAssistantContent(raw json.RawMessage, calls *nativeToolCalls) error {
	if nativeIsString(raw) {
		return nil
	}
	blocks, err := nativeArray(raw, "message content")
	if err != nil {
		return err
	}
	for _, rawBlock := range blocks {
		block, err := nativeObject(rawBlock, "content block")
		if err != nil {
			return err
		}
		kind, err := nativeOptionalString(block, "type")
		if err != nil {
			return err
		}
		if kind != "tool_use" {
			continue
		}
		id, err := nativeRequiredString(block, "id", "tool use id")
		if err != nil {
			return err
		}
		name, err := nativeRequiredString(block, "name", "tool name")
		if err != nil {
			return err
		}
		if err := calls.add(id, name, true, false); err != nil {
			return err
		}
	}
	return nil
}

func messagesUserContent(message map[string]json.RawMessage, calls *nativeToolCalls) (bool, bool, error) {
	raw, ok := message["content"]
	if !ok || isNull(raw) {
		return false, false, errf(CodeInvalidMessages, "message content is required")
	}
	if nativeIsString(raw) {
		var content string
		if json.Unmarshal(raw, &content) != nil {
			return false, false, errf(CodeInvalidMessages, "message content must be a string or block array")
		}
		return content != "", false, nil
	}
	blocks, err := nativeArray(raw, "message content")
	if err != nil {
		return false, false, err
	}
	hasInput := false
	sawResult := false
	for _, rawBlock := range blocks {
		block, err := nativeObject(rawBlock, "content block")
		if err != nil {
			return false, false, err
		}
		kind, err := nativeOptionalString(block, "type")
		if err != nil {
			return false, false, err
		}
		if kind != "tool_result" {
			hasInput = true
			continue
		}
		sawResult = true
		id, err := nativeRequiredString(block, "tool_use_id", "tool result id")
		if err != nil {
			return false, false, err
		}
		if err := calls.answer(id, "", true, false, false); err != nil {
			return false, false, err
		}
	}
	return hasInput, sawResult, nil
}

func geminiTurn(top map[string]json.RawMessage) (string, error) {
	raw, ok := top["contents"]
	if !ok || isNull(raw) {
		return "", errf(CodeInvalidMessages, "contents is required")
	}
	contents, err := nativeArray(raw, "contents")
	if err != nil {
		return "", err
	}
	if len(contents) == 0 {
		return "", errf(CodeInvalidMessages, "contents must not be empty")
	}
	calls := &nativeToolCalls{}
	lastNew := false
	for _, rawContent := range contents {
		content, err := nativeObject(rawContent, "content")
		if err != nil {
			return "", err
		}
		role, err := nativeOptionalString(content, "role")
		if err != nil {
			return "", err
		}
		if role == "" {
			role = "user"
		}
		if role != "user" && role != "model" {
			return "", errf(CodeInvalidMessages, "content role is not supported")
		}
		if role == "model" && calls.pending() > 0 {
			return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
		}
		pendingBefore := calls.pending()
		hasInput := false
		sawResult := false
		if rawParts, ok := content["parts"]; ok && !isNull(rawParts) {
			parts, err := nativeArray(rawParts, "parts")
			if err != nil {
				return "", err
			}
			for _, rawPart := range parts {
				part, err := nativeObject(rawPart, "part")
				if err != nil {
					return "", err
				}
				if rawCall, ok := part["functionCall"]; ok && !isNull(rawCall) {
					call, err := nativeObject(rawCall, "function call")
					if err != nil {
						return "", err
					}
					id, err := nativeOptionalString(call, "id")
					if err != nil {
						return "", err
					}
					name, err := nativeRequiredString(call, "name", "function name")
					if err != nil {
						return "", err
					}
					if err := calls.add(id, name, false, false); err != nil {
						return "", err
					}
					hasInput = true
					continue
				}
				if rawResult, ok := part["functionResponse"]; ok && !isNull(rawResult) {
					result, err := nativeObject(rawResult, "function response")
					if err != nil {
						return "", err
					}
					id, err := nativeOptionalString(result, "id")
					if err != nil {
						return "", err
					}
					name, err := nativeRequiredString(result, "name", "function name")
					if err != nil {
						return "", err
					}
					if err := calls.answer(id, name, false, true, false); err != nil {
						return "", err
					}
					sawResult = true
					continue
				}
				hasInput = true
			}
		}
		lastNew = role != "model" && hasInput
		if role != "model" {
			if pendingBefore > 0 && !sawResult {
				return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
			}
			if hasInput && calls.pending() > 0 {
				return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
			}
		}
	}
	if calls.pending() > 0 {
		return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
	}
	if lastNew {
		return "new_turn", nil
	}
	return "continuation", nil
}

func ollamaTurn(top map[string]json.RawMessage) (string, error) {
	raw, ok := top["messages"]
	if !ok || isNull(raw) {
		return "", errf(CodeInvalidMessages, "messages is required")
	}
	messages, err := nativeArray(raw, "messages")
	if err != nil {
		return "", err
	}
	if len(messages) == 0 {
		return "", errf(CodeInvalidMessages, "messages must not be empty")
	}
	calls := &nativeToolCalls{}
	lastNew := false
	for _, rawMessage := range messages {
		message, err := nativeObject(rawMessage, "message")
		if err != nil {
			return "", err
		}
		role, err := nativeRequiredString(message, "role", "message role")
		if err != nil {
			return "", err
		}
		switch role {
		case "system", "user":
			if calls.pending() > 0 {
				return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
			}
			lastNew = true
		case "assistant":
			if calls.pending() > 0 {
				return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
			}
			lastNew = false
			if rawCalls, ok := message["tool_calls"]; ok && !isNull(rawCalls) {
				toolCalls, err := nativeArray(rawCalls, "tool_calls")
				if err != nil {
					return "", err
				}
				for _, rawCall := range toolCalls {
					call, err := nativeObject(rawCall, "tool call")
					if err != nil {
						return "", err
					}
					rawFunction, ok := call["function"]
					if !ok || isNull(rawFunction) {
						return "", errf(CodeInvalidToolHistory, "tool call function is required")
					}
					function, err := nativeObject(rawFunction, "tool function")
					if err != nil {
						return "", err
					}
					id, err := nativeOptionalString(call, "id")
					if err != nil {
						return "", err
					}
					name, err := nativeRequiredString(function, "name", "tool name")
					if err != nil {
						return "", err
					}
					if err := calls.add(id, name, false, false); err != nil {
						return "", err
					}
				}
			}
		case "tool":
			lastNew = false
			id, err := nativeOptionalString(message, "tool_call_id")
			if err != nil {
				return "", err
			}
			name, err := nativeOptionalString(message, "tool_name")
			if err != nil {
				return "", err
			}
			if err := calls.answer(id, name, false, false, false); err != nil {
				return "", err
			}
		default:
			return "", errf(CodeInvalidMessages, "message role is not supported")
		}
	}
	if calls.pending() > 0 {
		return "", errf(CodeInvalidToolHistory, "tool results are unresolved")
	}
	if lastNew {
		return "new_turn", nil
	}
	return "continuation", nil
}
