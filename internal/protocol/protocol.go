// Package protocol holds the conversation wire protocols the router supports,
// the shared representation used to convert between them, and the four
// decision protocols' wire identities. Only System One keeps its existing
// native Go decision profile; the other decision wires are translated through
// the Rust decision codecs.
//
// System One is not a conversation: it never enters the shared representation,
// a conversation request or response encoder, or a stream codec.
//
// It is pure: it never dispatches HTTP, reads configuration or credentials, or
// persists anything. Every input is bounded and strictly parsed; errors carry
// fixed text only. Unknown usage stays unknown, and a stream that ends before
// its protocol terminal is a truncation, never a manufactured success.
package protocol

// ID names one supported wire protocol.
type ID string

const (
	// OpenAIChat is OpenAI Chat Completions.
	OpenAIChat ID = "openai-chat"
	// OpenAIResponses is OpenAI Responses.
	OpenAIResponses ID = "openai-responses"
	// AnthropicMessages is Anthropic Messages.
	AnthropicMessages ID = "anthropic-messages"
	// Gemini is Google Gemini generateContent with the model in the path.
	Gemini ID = "gemini"
	// Ollama is Ollama's native chat API with NDJSON streaming.
	Ollama ID = "ollama"
	// SystemOne is the System One decision API, POST {base}/systemone.
	SystemOne ID = "system-one"
	// OpenAIDecisions is the OpenAI Decisions API, POST {base}/decisions.
	OpenAIDecisions ID = "openai-decisions"
	// GeminiDecisions is the Gemini Decisions API, POST {base}/decisions.
	GeminiDecisions ID = "gemini-decisions"
	// OpenRouterDecisions is the OpenRouter Decisions API, POST {base}/alpha/decisions.
	OpenRouterDecisions ID = "openrouter-decisions"
)

// IsDecision reports whether id belongs to the decision family. The family is
// the authority for protocol pairing; an individual ID is never inferred from a
// body, model, host or header.
func IsDecision(id ID) bool {
	descriptor, ok := Lookup(id)
	return ok && descriptor.Family == FamilyDecision
}

// Family groups protocols that can participate in the same kind of exchange.
type Family string

const (
	// FamilyConversation protocols share the conversation representation and
	// convert into each other.
	FamilyConversation Family = "conversation"
	// FamilyDecision protocols carry typed decision questions and answers and
	// never convert into or out of a conversation.
	FamilyDecision Family = "decision"
)

// Framing is how a protocol frames a streamed response.
type Framing string

const (
	FramingNone   Framing = "none"
	FramingSSE    Framing = "sse"
	FramingNDJSON Framing = "ndjson"
)

// Descriptor is one protocol's static wire facts.
type Descriptor struct {
	ID     ID
	Name   string
	Family Family
	// ModelInPath reports that the model is part of the request URL path
	// rather than the body (Gemini). StreamInPath reports that streaming is
	// selected by the path rather than a body field.
	ModelInPath  bool
	StreamInPath bool
	// DefaultStream is the body's streaming mode when the field is absent.
	DefaultStream bool
	// StreamFraming and StreamContentType describe a streamed response.
	StreamFraming     Framing
	StreamContentType string
	// AuthHeader and AuthPrefix are the conventional credential header for
	// an API key: value = AuthPrefix + key.
	AuthHeader string
	AuthPrefix string
	// FixedHeaders are protocol version headers every request carries.
	FixedHeaders map[string]string
	// BaseExample is a documentation example of the base URL.
	BaseExample string
}

var registry = []Descriptor{
	{
		ID: OpenAIChat, Name: "OpenAI Chat Completions", Family: FamilyConversation,
		StreamFraming: FramingSSE, StreamContentType: "text/event-stream",
		AuthHeader: "Authorization", AuthPrefix: "Bearer ",
		BaseExample: "https://api.openai.com/v1",
	},
	{
		ID: OpenAIResponses, Name: "OpenAI Responses", Family: FamilyConversation,
		StreamFraming: FramingSSE, StreamContentType: "text/event-stream",
		AuthHeader: "Authorization", AuthPrefix: "Bearer ",
		BaseExample: "https://api.openai.com/v1",
	},
	{
		ID: AnthropicMessages, Name: "Anthropic Messages", Family: FamilyConversation,
		StreamFraming: FramingSSE, StreamContentType: "text/event-stream",
		AuthHeader: "x-api-key", FixedHeaders: map[string]string{"anthropic-version": "2023-06-01"},
		BaseExample: "https://api.anthropic.com",
	},
	{
		ID: Gemini, Name: "Google Gemini generateContent", Family: FamilyConversation,
		ModelInPath: true, StreamInPath: true,
		StreamFraming: FramingSSE, StreamContentType: "text/event-stream",
		AuthHeader:  "x-goog-api-key",
		BaseExample: "https://generativelanguage.googleapis.com/v1beta",
	},
	{
		ID: Ollama, Name: "Ollama Chat", Family: FamilyConversation, DefaultStream: true,
		StreamFraming: FramingNDJSON, StreamContentType: "application/x-ndjson",
		AuthHeader: "Authorization", AuthPrefix: "Bearer ",
		BaseExample: "http://127.0.0.1:11434",
	},
	{
		ID: SystemOne, Name: "System One decisions", Family: FamilyDecision,
		StreamFraming: FramingNone,
		AuthHeader:    "Authorization", AuthPrefix: "Bearer ",
		BaseExample: "https://api.typesafe.ai/v1",
	},
	{
		ID: OpenAIDecisions, Name: "OpenAI decisions", Family: FamilyDecision,
		StreamFraming: FramingNone,
		AuthHeader:    "Authorization", AuthPrefix: "Bearer ",
		BaseExample: "https://api.openai.com/v1",
	},
	{
		ID: GeminiDecisions, Name: "Gemini decisions", Family: FamilyDecision,
		StreamFraming: FramingNone,
		AuthHeader:    "x-goog-api-key",
		BaseExample:   "https://generativelanguage.googleapis.com/v1beta",
	},
	{
		ID: OpenRouterDecisions, Name: "OpenRouter decisions", Family: FamilyDecision,
		StreamFraming: FramingNone,
		AuthHeader:    "Authorization", AuthPrefix: "Bearer ",
		BaseExample: "https://openrouter.ai/api",
	},
}

// All returns every supported protocol in a stable order. The returned
// descriptors are copies; their header maps are fresh.
func All() []Descriptor {
	out := make([]Descriptor, len(registry))
	for i, d := range registry {
		out[i] = d.clone()
	}
	return out
}

// Lookup returns the descriptor for id.
func Lookup(id ID) (Descriptor, bool) {
	for _, d := range registry {
		if d.ID == id {
			return d.clone(), true
		}
	}
	return Descriptor{}, false
}

// Parse validates a canonical protocol ID. Aliases, aliases with different
// case, surrounding whitespace and protocols outside the supported six are
// rejected.
func Parse(name string) (ID, error) {
	for _, d := range registry {
		if string(d.ID) == name {
			return d.ID, nil
		}
	}
	return "", errorf(CodeUnknownProtocol, "protocol name is not registered")
}

func (d Descriptor) clone() Descriptor {
	if d.FixedHeaders != nil {
		headers := make(map[string]string, len(d.FixedHeaders))
		for k, v := range d.FixedHeaders {
			headers[k] = v
		}
		d.FixedHeaders = headers
	}
	return d
}
