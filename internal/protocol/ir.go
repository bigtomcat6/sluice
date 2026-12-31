package protocol

import (
	"encoding/json"
	"sort"
	"strings"
)

// Role is a conversation turn's author. Leading system instructions live in
// Request.System; a system entry that appears after a conversation turn keeps
// its position as a RoleSystem message. Tool results are parts of a user turn.
type Role string

const (
	RoleUser      Role = "user"
	RoleSystem    Role = "system"
	RoleAssistant Role = "assistant"
)

// PartKind is what one content part holds.
type PartKind string

const (
	PartText       PartKind = "text"
	PartImage      PartKind = "image"
	PartDocument   PartKind = "document"
	PartAudio      PartKind = "audio"
	PartVideo      PartKind = "video"
	PartToolCall   PartKind = "tool_call"
	PartToolResult PartKind = "tool_result"
	PartThinking   PartKind = "thinking"
)

// Part is one block of a turn.
type Part struct {
	Kind PartKind
	// Text is text, thinking text, or nothing for other kinds.
	Text string

	// Image: exactly one source, either bare base64 Data with MediaType or a
	// URL (absolute HTTPS, kept byte for byte, or a data URL). Detail is empty
	// or auto/low/high. ValidateImagePart checks the source; codecs and gateway
	// admission decide where an image may appear. Only user top-level image
	// content is in scope, and only JPEG, PNG and WebP are accepted inline.
	MediaType string
	Data      string
	URL       string
	Detail    string

	// Document: a typed user document. Codecs set Document and keep the media
	// scalars above empty; ValidateDocumentPart checks its one source, metadata
	// and the citations closure. Only user top-level document content is in
	// scope, and a document never expands output media.
	Document *DocumentInput

	// Audio and Video: typed user inline media with no URL or file ID.
	// Codecs set exactly one of these and keep the media scalars above empty.
	// ValidateAudioPart and ValidateVideoPart own their native wire labels,
	// bytes, and (for video) the audited metadata. Neither is output media.
	Audio *AudioInput
	Video *VideoInput

	// Tool call: ID, Name and Args (one JSON object). For Responses assistant
	// text or thinking, ID identifies its original output item.
	ID   string
	Name string
	// Namespace is the original Responses function-call namespace carried with
	// a tool call. Ordinary flat tools leave it empty.
	Namespace string
	Args      json.RawMessage
	// ArgsText is the exact tool-argument string a string-argument protocol
	// (Chat) supplied. Chat encoders emit it byte for byte, including empty
	// and non-object strings; cross-protocol encoders use Args instead.
	ArgsText string
	// Custom marks a Responses custom tool call or result. A Chat target keeps the
	// `{"input": ...}` function envelope; a target without the agreed custom
	// spelling refuses it.
	Custom bool

	// Tool result: CallID names the call it answers, Name the tool when the
	// source said it, Content its text and image parts.
	CallID  string
	Content []Part
	IsError bool

	// Phase is the Responses assistant-message phase. HasPhase distinguishes an
	// explicit JSON null from an absent member so both directions replay
	// exactly; it applies only to text parts of an assistant message.
	Phase     string
	HasPhase  bool
	PhaseNull bool

	// Signature is an opaque thinking signature (Anthropic thinking block,
	// Gemini thoughtSignature on any part). Opaque is sealed reasoning
	// (Anthropic redacted_thinking data, Responses encrypted_content).
	// Compaction marks a Responses sealed compaction item, whose origin-bound
	// history is counted separately from a sealed reasoning item.
	// Origin is the protocol family that produced either.
	Signature  string
	Opaque     string
	Compaction bool
	Origin     ID
}

// Message is one turn.
type Message struct {
	Role  Role
	Parts []Part
}

// Tool is a function the model may call.
type Tool struct {
	Name        string
	Description string
	// Parameters is the JSON Schema of the arguments object. It is data: this
	// package never resolves $ref or fetches referenced resources.
	Parameters json.RawMessage
	Strict     *bool
	// Custom marks a Responses custom tool declared as a Chat function. Only
	// the Chat target has the agreed function declaration; other targets
	// refuse the source rather than treating the custom input as a plain schema.
	Custom bool
	// generatedAlias marks a Responses namespace child whose joined flat name
	// exceeded 64 bytes and was shortened with the deterministic hash suffix.
	// Only these generated aliases need the flat-target collision check.
	generatedAlias bool
}

// Tool choice modes.
const (
	ToolChoiceAuto     = "auto"
	ToolChoiceNone     = "none"
	ToolChoiceRequired = "required"
	ToolChoiceTool     = "tool"
)

// ToolChoice constrains tool use. Name is set only for ToolChoiceTool.
type ToolChoice struct {
	Mode string
	Name string
}

// Reasoning is the requested thinking behavior.
type Reasoning struct {
	Effort       string
	BudgetTokens *int64
	Disabled     bool
}

// Response format types.
const (
	FormatText       = "text"
	FormatJSONObject = "json_object"
	FormatJSONSchema = "json_schema"
)

// ResponseFormat is a structured-output request.
type ResponseFormat struct {
	Type        string
	Name        string
	Description string
	Schema      json.RawMessage
	Strict      *bool
}

// Request is one generation request, whichever protocol it arrived in.
// Numbers that a protocol carries as JSON numbers keep their original text.
type Request struct {
	Model    string
	Stream   bool
	System   []Part
	Messages []Message

	Tools             []Tool
	ToolChoice        *ToolChoice
	ParallelToolCalls *bool

	MaxTokens        *int64
	Temperature      json.Number
	TopP             json.Number
	TopK             *int64
	Stop             []string
	Seed             *int64
	PresencePenalty  json.Number
	FrequencyPenalty json.Number

	Reasoning      *Reasoning
	ResponseFormat *ResponseFormat
	// ContextManagement is the exact Messages context_management object. It is
	// a server-side history control: a Messages target replays it byte for
	// byte, while a foreign target's conversion reports the dropped edits.
	ContextManagement json.RawMessage

	// Hint fields are provider guidance, not conversation semantics. OpenAI
	// Chat and Responses copy the members they share; a target without an
	// equivalent drops them and reports LossHintField instead of failing.
	// Store and IncludeEncrypted still describe output behavior, so the two
	// OpenAI protocols keep them exact.
	Verbosity        *string
	PromptCacheKey   *string
	SafetyIdentifier *string
	User             *string
	Metadata         json.RawMessage
	ServiceTier      *string
	Store            *bool
	IncludeEncrypted bool
	// ClientMetadata is the Codex Responses client_metadata object. OpenAI
	// Responses keeps it; Chat and every other target drop it as a hint.
	ClientMetadata json.RawMessage
	// ReasoningSummary is the Responses reasoning.summary hint. It is separate
	// from a thinking intent so a summary-only request never enables thinking
	// on a target that has no such member.
	ReasoningSummary *string
}

// Finish is why generation ended, on a shared scale.
type Finish string

const (
	FinishStop          Finish = "stop"
	FinishLength        Finish = "length"
	FinishToolCalls     Finish = "tool_calls"
	FinishContentFilter Finish = "content_filter"
	FinishRefusal       Finish = "refusal"
)

// Usage is nullable token accounting. A nil counter is unknown, never zero.
// InputTokens is the whole prompt (cache reads and writes included);
// OutputTokens is the whole completion (reasoning included).
type Usage struct {
	InputTokens      *int64
	CachedTokens     *int64
	CacheWriteTokens *int64
	OutputTokens     *int64
	ReasoningTokens  *int64
}

// Known reports whether any counter is known.
func (u Usage) Known() bool {
	return u.InputTokens != nil || u.CachedTokens != nil || u.CacheWriteTokens != nil || u.OutputTokens != nil || u.ReasoningTokens != nil
}

// merge overlays every counter known in next, keeping earlier observations of
// counters next leaves unknown. Streaming protocols report cumulative counts.
func (u Usage) merge(next Usage) Usage {
	pick := func(old, new *int64) *int64 {
		if new != nil {
			return new
		}
		return old
	}
	return Usage{
		InputTokens:      pick(u.InputTokens, next.InputTokens),
		CachedTokens:     pick(u.CachedTokens, next.CachedTokens),
		CacheWriteTokens: pick(u.CacheWriteTokens, next.CacheWriteTokens),
		OutputTokens:     pick(u.OutputTokens, next.OutputTokens),
		ReasoningTokens:  pick(u.ReasoningTokens, next.ReasoningTokens),
	}
}

// Response is one complete generation.
type Response struct {
	ID    string
	Model string
	// Parts holds assistant output: text, thinking and tool calls in order.
	Parts []Part
	// Finish is always set on a decoded response; StopSequence names the
	// matched stop sequence when the source reported one.
	Finish       Finish
	StopSequence string
	Usage        Usage
	// InputTransformations lists only the reasons an upstream reported for
	// dropping replayed reasoning. The values are a fixed vocabulary, never
	// wire payload, and are delivered as a diagnostic rather than failing.
	InputTransformations []string
}

// Loss labels name what a conversion could not represent exactly. They form a
// fixed vocabulary so a report never carries wire content.
const (
	LossThinking          = "thinking"
	LossThinkingSignature = "thinking_signature"
	LossCompaction        = "compaction"
	LossImage             = "image"
	LossImageURL          = "image_url"
	LossDocument          = "document"
	LossAudio             = "audio"
	LossToolChoice        = "tool_choice"
	LossParallelToolCalls = "parallel_tool_calls"
	LossBuiltinTool       = "builtin_tool"
	LossResponseFormat    = "response_format"
	LossStop              = "stop"
	LossSampling          = "sampling"
	LossReasoning         = "reasoning_approximated"
	LossCacheControl      = "cache_control"
	LossSystemPosition    = "system_position"
	LossSafetySettings    = "safety_settings"
	LossIgnoredField      = "ignored_field"
	LossHintField         = "hint_field"
	// LossUnknownField is one observation for any number of unknown members
	// stripped from known request objects. Exact RFC 6901 paths travel only on
	// the Go request decode/convert results, never through the C FFI.
	LossUnknownField   = "unknown_field"
	LossUnknownContent = "unknown_content"
	LossInvalidUsage   = "usage_invalid"
	LossToolError      = "tool_error_flag"
	LossToolStrict     = "tool_strict"
	LossCitations      = "citations"
	// Rust request conversion's typed prompt-cache observations. They are
	// separate from hint_field so a whole dropped field is not double-counted.
	LossPromptCacheOptions   = "prompt_cache_options"
	LossPromptCacheRetention = "prompt_cache_retention"
)

// losses collects Loss labels. In strict mode add turns the first loss into an
// error; note records an observational fact without making the body fail.
type losses struct {
	strict bool
	seen   map[string]bool
}

func newLosses(strict bool) *losses { return &losses{strict: strict, seen: map[string]bool{}} }

func (l *losses) add(label string) error {
	if l.strict {
		return errorf(CodeUnsupported, "conversion cannot represent %s", label)
	}
	l.seen[label] = true
	return nil
}

// note records a label even in strict mode. It is reserved for observations
// that must not fail an otherwise valid body, such as invalid usage.
func (l *losses) note(label string) { l.seen[label] = true }

func (l *losses) list() []string {
	out := make([]string, 0, len(l.seen))
	for label := range l.seen {
		out = append(out, label)
	}
	sort.Strings(out)
	return out
}

func set(keys ...string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}

// textOf joins the text parts of parts with sep.
func textOf(parts []Part, sep string) string {
	var b strings.Builder
	first := true
	for _, p := range parts {
		if p.Kind != PartText {
			continue
		}
		if !first {
			b.WriteString(sep)
		}
		b.WriteString(p.Text)
		first = false
	}
	return b.String()
}

func int64p(v int64) *int64 { return &v }
