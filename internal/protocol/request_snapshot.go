package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"sync"
)

// RequestSnapshot is the request-level structural view built once from one
// admitted request body. It contains only facts the protocol can derive from
// the exact bytes: top-level members, Chat messages, media counts, the typed
// Responses ciphertext flag and whether Chat tool history is present. It
// depends on no route, budget, store or privacy policy, so the same input
// always yields the same facts; it is intended to later become one Rust
// input-to-read-only-struct crate unchanged.
//
// The snapshot keeps a digest of the admitted bytes, not the body itself, and
// every accessor returns an owned copy. Consumers therefore cannot mutate the
// parsed members or make Matches approve a body whose facts were changed;
// every fact and every identity check is immutable. Facts are computed once on
// first use and then read-only; the snapshot is safe for concurrent readers.
type RequestSnapshot struct {
	id     ID
	digest [32]byte
	length int
	limit  int64
	top    object
	chat   bool

	messages []json.RawMessage

	mediaOnce sync.Once
	media     MediaSummary
	sealed    bool
	mediaErr  error

	toolsOnce  sync.Once
	tools      []json.RawMessage
	needsTools bool
	toolsErr   error
}

// NewValidatedRequestSnapshot builds a snapshot for bytes whose strict document
// boundary the caller already proved for exactly this limit. The top members
// may come from that same validation; Chat messages may too, so their array
// unmarshalling is not repeated. A nil messages slice is decoded here.
//
// The constructor still re-proves the encoding half of that boundary (valid
// UTF-8 and paired UTF-16 escapes). Chat's legacy validator checks duplicate
// keys and UTF-8 but leaves escaped surrogates to the protocol layer, and the
// snapshot replaces that protocol parse; a snapshot must never describe bytes
// the strict document scan would reject.
func NewValidatedRequestSnapshot(id ID, body []byte, limit int64, top map[string]json.RawMessage, messages []json.RawMessage) (*RequestSnapshot, error) {
	if _, ok := Lookup(id); !ok {
		return nil, errorf(CodeUnknownProtocol, "protocol is not registered")
	}
	if limit <= 0 {
		limit = maxRequestBytes
	}
	if int64(len(body)) > limit {
		return nil, errorf(CodeTooLarge, "body exceeds the size limit")
	}
	if err := checkUnicode(body); err != nil {
		return nil, err
	}
	if top == nil {
		return nil, invalidf("request must be an object")
	}
	return newRequestSnapshot(id, body, limit, cloneRawTop(top), cloneRawMessages(messages))
}

// NewRequestSnapshot builds the snapshot with the full strict document scan. It
// is the production boundary for bytes that have not already been admitted.
func NewRequestSnapshot(id ID, body []byte, limit int64) (*RequestSnapshot, error) {
	if _, ok := Lookup(id); !ok {
		return nil, errorf(CodeUnknownProtocol, "protocol is not registered")
	}
	if limit <= 0 {
		limit = maxRequestBytes
	}
	if err := checkDocument(body, limit); err != nil {
		return nil, err
	}
	top, err := decodeObject(body, "request")
	if err != nil {
		return nil, err
	}
	return newRequestSnapshot(id, body, limit, top, nil)
}

// newRequestSnapshot builds the read-only view after the caller proved the
// document boundary for exactly these bytes.
func newRequestSnapshot(id ID, body []byte, limit int64, top map[string]json.RawMessage, messages []json.RawMessage) (*RequestSnapshot, error) {
	s := &RequestSnapshot{id: id, digest: sha256.Sum256(body), length: len(body), limit: limit, top: object(top)}
	if id != OpenAIChat {
		return s, nil
	}
	s.chat = true
	if messages == nil {
		if raw, ok := s.top["messages"]; ok && !isNull(raw) {
			decoded, err := decodeArray(raw, "messages")
			if err != nil {
				return nil, err
			}
			messages = decoded
		}
	}
	s.messages = messages
	return s, nil
}

// Media returns the bounded media count at this protocol's exact request slots
// and the first structural inspection error. The result is computed once.
func (s *RequestSnapshot) Media() (MediaSummary, error) {
	if s == nil {
		return MediaSummary{}, nil
	}
	s.mediaOnce.Do(func() {
		var err error
		if s.chat {
			s.media, err = inspectChatMessages(s.messages)
		} else {
			s.media, s.sealed, err = inspectRequestPrivacyTop(s.id, s.top)
		}
		s.mediaErr = err
	})
	return s.media, copyInspectionError(s.mediaErr)
}

// SealedReasoning reports typed Responses ciphertext at the exact slots. It
// never grants media permission by itself.
func (s *RequestSnapshot) SealedReasoning() bool {
	if s == nil {
		return false
	}
	_, _ = s.Media()
	return s.sealed
}

// NeedsTools reports Chat tool declarations or tool call/result history. Other
// protocols return false; their selected conversion owns that fact. The Chat
// tools array is decoded here, after the media check in the normal validation
// order.
func (s *RequestSnapshot) NeedsTools() (bool, error) {
	if s == nil || !s.chat {
		return false, nil
	}
	s.toolsOnce.Do(func() {
		if raw, ok := s.top["tools"]; ok && !isNull(raw) {
			tools, err := decodeArray(raw, "tools")
			if err != nil {
				s.toolsErr = err
				return
			}
			s.tools = tools
		}
		if raw, ok := s.top["functions"]; ok && !isNull(raw) {
			fns, err := decodeArray(raw, "functions")
			if err != nil {
				s.toolsErr = err
				return
			}
			if len(fns) > 0 {
				s.needsTools = true
			}
		}
		if s.toolsErr == nil {
			s.needsTools = s.needsTools || len(s.tools) > 0 || chatMessagesNeedTools(s.messages)
		}
	})
	return s.needsTools, copyInspectionError(s.toolsErr)
}

// ID is the protocol whose request slots this snapshot describes.
func (s *RequestSnapshot) ID() ID {
	if s == nil {
		return ""
	}
	return s.id
}

// Limit is the effective decoded bound proven for this body.
func (s *RequestSnapshot) Limit() int64 {
	if s == nil {
		return 0
	}
	return s.limit
}

// Length is the exact admitted body length this snapshot's digest describes.
func (s *RequestSnapshot) Length() int {
	if s == nil {
		return 0
	}
	return s.length
}

// DecodeChatEstimate reuses the parsed message array after admission strips
// source thinking controls from a copy of Top. It must not decode a changed
// message payload with the original array.
func (s *RequestSnapshot) DecodeChatEstimate(top map[string]json.RawMessage) (*Request, error) {
	if !s.Chat() || !bytes.Equal(s.top["messages"], top["messages"]) {
		return nil, invalidf("the estimate requires the original Chat messages")
	}
	ctx := &requestContext{losses: newLosses(false), limit: s.limit}
	request, err := chatCodec{}.decodeRequestTop(top, s.messages, ctx)
	if err == nil {
		return request, nil
	}
	// Admission's estimate uses the snapshot's original top. If that body
	// carried unknown siblings, the strict codec reports them before any
	// estimate exists; sanitize a copy and retry so admission observes the
	// same C4b vocabulary as every other request entry. A clean body never
	// pays this path.
	body, marshalErr := marshal(top)
	if marshalErr != nil {
		return nil, err
	}
	stripped, paths, stripErr := stripUnknownRequestFields(OpenAIChat, body)
	if stripErr != nil || len(paths) == 0 {
		return nil, err
	}
	strippedTop, decodeErr := decodeObject(stripped, "request")
	if decodeErr != nil {
		return nil, err
	}
	ctx = &requestContext{losses: newLosses(false), limit: s.limit}
	return chatCodec{}.decodeRequestTop(strippedTop, nil, ctx)
}

// Top returns an owned copy of the top-level members. Mutating it never changes
// the snapshot.
func (s *RequestSnapshot) Top() map[string]json.RawMessage {
	if s == nil {
		return nil
	}
	return cloneRawTop(s.top)
}

// Messages returns an owned copy of the Chat messages, or nil for another
// protocol or an absent member.
func (s *RequestSnapshot) Messages() []json.RawMessage {
	if s == nil {
		return nil
	}
	return cloneRawMessages(s.messages)
}

// Tools returns an owned copy of the Chat tools array, or nil.
func (s *RequestSnapshot) Tools() []json.RawMessage {
	if s == nil {
		return nil
	}
	_, _ = s.NeedsTools()
	return cloneRawMessages(s.tools)
}

// ChatOutputLimits returns owned copies of the two Chat output-limit members
// the budget freeze reads. It copies only these two values, never the top-level
// map, and returns nil for either member that is absent (or for another
// protocol), so a caller can tell absence from a present JSON null. Presence
// therefore needs no separate flag and no key lookup over the full top level.
func (s *RequestSnapshot) ChatOutputLimits() (maxTokens, maxCompletionTokens json.RawMessage) {
	if s == nil || !s.chat {
		return nil, nil
	}
	return slices.Clone(s.top["max_tokens"]), slices.Clone(s.top["max_completion_tokens"])
}

func cloneRawTop(top map[string]json.RawMessage) map[string]json.RawMessage {
	copy := make(map[string]json.RawMessage, len(top))
	for key, raw := range top {
		copy[key] = slices.Clone(raw)
	}
	return copy
}

func cloneRawMessages(raw []json.RawMessage) []json.RawMessage {
	copy := slices.Clone(raw)
	for i, member := range copy {
		copy[i] = slices.Clone(member)
	}
	return copy
}

// Chat reports whether this snapshot carries the Chat structural members.
func (s *RequestSnapshot) Chat() bool {
	return s != nil && s.chat
}

// Matches proves the snapshot describes exactly these bytes at this bound. The
// digest was fixed at admission, so a replaced or in-place changed body can
// never share the original facts.
func (s *RequestSnapshot) Matches(id ID, body []byte, limit int64) bool {
	if s == nil {
		return false
	}
	if limit <= 0 {
		limit = maxRequestBytes
	}
	return s.id == id && s.limit == limit && s.length == len(body) && sha256.Sum256(body) == s.digest
}

// inspectRequestPrivacyTop computes the media summary from an already decoded
// request object, avoiding another top-level unmarshal.
func inspectRequestPrivacyTop(id ID, top object) (MediaSummary, bool, error) {
	var summary MediaSummary
	var sealedReasoning bool
	var err error
	switch id {
	case OpenAIChat:
		summary, err = inspectChatMedia(top)
	case OpenAIResponses:
		summary, err = inspectResponsesMedia(top, &sealedReasoning, false)
	case AnthropicMessages:
		summary, err = inspectAnthropicMedia(top, false)
	case Gemini:
		summary, err = inspectGeminiMedia(top)
	case Ollama:
		summary, err = inspectOllamaMedia(top)
	}
	return summary, sealedReasoning, err
}

// chatMessagesNeedTools is the structural Chat tool test over already decoded
// members: declarations plus tool/function history. It never echoes values.
func chatMessagesNeedTools(messages []json.RawMessage) bool {
	for _, raw := range messages {
		var m struct {
			Role         string
			ToolCalls    []json.RawMessage `json:"tool_calls"`
			FunctionCall json.RawMessage   `json:"function_call"`
		}
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		if m.Role == "tool" || m.Role == "function" || len(m.ToolCalls) > 0 || len(m.FunctionCall) > 0 && !isNull(m.FunctionCall) {
			return true
		}
	}
	return false
}
