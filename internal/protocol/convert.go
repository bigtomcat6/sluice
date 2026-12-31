package protocol

import (
	"encoding/json"
	"strconv"
	"strings"
)

// codec is one conversation protocol's translator to and from the shared
// representation. Stream codecs live beside each protocol's request codec.
type codec interface {
	decodeRequest(body []byte, ctx *requestContext) (*Request, error)
	encodeRequest(req *Request, ctx *requestContext) ([]byte, error)
	decodeResponse(body []byte, l *losses) (*Response, error)
	encodeResponse(resp *Response, l *losses) ([]byte, error)
	newStreamDecoder(l *losses) streamDecoder
	newStreamEncoder(l *losses) streamEncoder
	encodeError(status int, info ErrorInfo) []byte
}

// codecFor registers the five conversation codecs. System One is deliberately
// absent: it is a decision protocol with no shared conversation representation.
func codecFor(id ID) (codec, bool) {
	switch id {
	case OpenAIChat:
		return chatCodec{}, true
	case OpenAIResponses:
		return responsesCodec{}, true
	case AnthropicMessages:
		return anthropicCodec{}, true
	case Gemini:
		return geminiCodec{}, true
	case Ollama:
		return ollamaCodec{}, true
	}
	return nil, false
}

func codecPair(from, to ID) (codec, codec, error) {
	src, okSrc := codecFor(from)
	dst, okDst := codecFor(to)
	if !okSrc || !okDst {
		if _, known := Lookup(from); !known {
			return nil, nil, errorf(CodeUnknownProtocol, "source protocol is not registered")
		}
		if _, known := Lookup(to); !known {
			return nil, nil, errorf(CodeUnknownProtocol, "target protocol is not registered")
		}
		return nil, nil, errorf(CodeIncompatible, "protocol has no conversation codec")
	}
	return src, dst, nil
}

// RequestOptions tunes one request conversion.
type RequestOptions struct {
	// Model replaces the decoded model. Gemini requests carry no model in
	// their body, so converting one requires Model.
	Model string
	// Stream is the streaming mode of a request whose protocol selects it by
	// path. Ignored for body-selected sources.
	Stream bool
	// DefaultMaxTokens is the output limit used when the target requires one
	// and the source request has none. Zero means none is known.
	DefaultMaxTokens int64
	// ChatReasoningField names the assistant-message field that carries
	// thinking history to a Chat Completions upstream. Empty drops that
	// history and reports the loss.
	ChatReasoningField string
	// AllowMaxEffort admits the exact official target's "max" reasoning level,
	// which the generic conversion vocabulary still refuses.
	AllowMaxEffort bool
	// Strict rejects any conversion that would drop or approximate a value.
	Strict bool
}

// RequestResult is one converted request.
type RequestResult struct {
	Body   []byte
	Model  string
	Stream bool
	// Lossy lists the Loss labels of everything dropped or approximated.
	Lossy []string
	// UnknownFields lists the RFC 6901 paths of unknown members stripped from
	// known source protocol objects. Paths are sorted, deduplicated and
	// value-free. The C FFI request ABI is unchanged and does not carry them;
	// only Go request decode/convert APIs expose this diagnostic.
	UnknownFields []string
	// ToolNames is the attempt-local alias table for ordinary Messages names
	// shortened for a Chat or Responses target. Nil when no name changed.
	ToolNames *ToolNameMap
}

type requestContext struct {
	opts         RequestOptions
	losses       *losses
	strictImages bool
	// limit is the admitted decoded request bound for this conversion. Zero
	// keeps the leaf default for direct protocol callers.
	limit int64
}

func (r *requestContext) documentLimit() int64 {
	if r != nil && r.limit > 0 {
		return r.limit
	}
	return maxRequestBytes
}

// ConvertRequest converts one complete request body from one conversation
// protocol to another. Same-protocol conversion still decodes and encodes
// through the audited codecs; it is not a raw bypass.
func ConvertRequest(from, to ID, body []byte, opts RequestOptions) (RequestResult, error) {
	return ConvertRequestWithin(from, to, body, opts, 0)
}

// ConvertRequestWithin converts one request admitted up to limit decoded
// bytes. The converted output is held to the same limit.
func ConvertRequestWithin(from, to ID, body []byte, opts RequestOptions, limit int64) (RequestResult, error) {
	src, dst, err := codecPair(from, to)
	if err != nil {
		return RequestResult{}, err
	}
	ctx := &requestContext{opts: opts, losses: newLosses(opts.Strict), limit: limit}
	ctx.strictImages = from == OpenAIResponses && to == from || to == Gemini || to == Ollama
	if err := checkDocument(body, ctx.documentLimit()); err != nil {
		return RequestResult{}, err
	}
	body, unknown, err := stripUnknownRequestFields(from, body)
	if err != nil {
		return RequestResult{}, err
	}
	if len(unknown) > 0 {
		// Unknown siblings are accepted, so this observation never trips
		// strict mode. The paths stay on the result for diagnostics.
		ctx.losses.note(LossUnknownField)
	}
	req, err := src.decodeRequest(body, ctx)
	if err != nil {
		return RequestResult{}, err
	}
	if err := rejectFlatTargetToolCollision(from, to, req.Tools); err != nil {
		return RequestResult{}, err
	}
	var toolNames *ToolNameMap
	if from == AnthropicMessages && (to == OpenAIChat || to == OpenAIResponses) {
		toolNames, err = shortenMessagesOrdinaryToolNames(req)
		if err != nil {
			return RequestResult{}, err
		}
	}
	if opts.Model != "" {
		req.Model = opts.Model
	}
	if req.Model == "" {
		return RequestResult{}, errorf(CodeMissingModel, "request names no model")
	}
	out, err := dst.encodeRequest(req, ctx)
	if err != nil {
		return RequestResult{}, err
	}
	// A conversion can expand a legal ingress body (JSON escaping, wrapping
	// inline bytes). The converted body is subject to the same limit.
	if err := checkDocument(out, ctx.documentLimit()); err != nil {
		return RequestResult{}, err
	}
	return RequestResult{
		Body: out, Model: req.Model, Stream: req.Stream,
		Lossy: ctx.losses.list(), UnknownFields: unknown, ToolNames: toolNames,
	}, nil
}

// DecodeRequest parses one request into the shared representation.
func DecodeRequest(from ID, body []byte, opts RequestOptions) (*Request, []string, error) {
	req, losses, _, err := DecodeRequestDetailed(from, body, opts)
	return req, losses, err
}

// DecodeRequestDetailed is DecodeRequest with the exact RFC 6901 paths of
// unknown members stripped from known protocol objects. Paths are sorted,
// deduplicated and value-free; the losses list carries the single fixed
// unknown_field label when any path was removed.
func DecodeRequestDetailed(from ID, body []byte, opts RequestOptions) (*Request, []string, []string, error) {
	return DecodeRequestDetailedWithin(from, body, opts, 0)
}

// DecodeRequestWithin is DecodeRequest for a body admitted up to limit decoded
// bytes.
func DecodeRequestWithin(from ID, body []byte, opts RequestOptions, limit int64) (*Request, []string, error) {
	req, losses, _, err := DecodeRequestDetailedWithin(from, body, opts, limit)
	return req, losses, err
}

// DecodeRequestDetailedWithin is DecodeRequestDetailed for a body admitted up
// to limit decoded bytes.
func DecodeRequestDetailedWithin(from ID, body []byte, opts RequestOptions, limit int64) (*Request, []string, []string, error) {
	src, ok := codecFor(from)
	if !ok {
		if _, known := Lookup(from); !known {
			return nil, nil, nil, errorf(CodeUnknownProtocol, "source protocol is not registered")
		}
		return nil, nil, nil, errorf(CodeIncompatible, "protocol has no conversation codec")
	}
	ctx := &requestContext{opts: opts, losses: newLosses(opts.Strict), limit: limit}
	if err := checkDocument(body, ctx.documentLimit()); err != nil {
		return nil, nil, nil, err
	}
	return decodeRequest(from, src, body, ctx, opts)
}

// DecodeRequestValidatedWithin decodes a body whose exact bytes have already
// passed checkDocument with the same limit. The caller owns that proof; this
// entry point exists so one request-level analysis does not scan the same
// source again for every candidate.
func DecodeRequestValidatedWithin(from ID, body []byte, opts RequestOptions, limit int64) (*Request, []string, error) {
	src, ok := codecFor(from)
	if !ok {
		if _, known := Lookup(from); !known {
			return nil, nil, errorf(CodeUnknownProtocol, "source protocol is not registered")
		}
		return nil, nil, errorf(CodeIncompatible, "protocol has no conversation codec")
	}
	ctx := &requestContext{opts: opts, losses: newLosses(opts.Strict), limit: limit}
	req, losses, _, err := decodeRequest(from, src, body, ctx, opts)
	return req, losses, err
}

func decodeRequest(from ID, src codec, body []byte, ctx *requestContext, opts RequestOptions) (*Request, []string, []string, error) {
	body, unknown, err := stripUnknownRequestFields(from, body)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(unknown) > 0 {
		ctx.losses.note(LossUnknownField)
	}
	req, err := src.decodeRequest(body, ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	if opts.Model != "" {
		req.Model = opts.Model
	}
	return req, ctx.losses.list(), unknown, nil
}

// EncodeRequest writes the shared representation in protocol to.
func EncodeRequest(to ID, req *Request, opts RequestOptions) ([]byte, []string, error) {
	return EncodeRequestWithin(to, req, opts, 0)
}

// EncodeRequestWithin is EncodeRequest for a body admitted up to limit decoded
// bytes. The encoded output is held to the same limit.
func EncodeRequestWithin(to ID, req *Request, opts RequestOptions, limit int64) ([]byte, []string, error) {
	dst, ok := codecFor(to)
	if !ok {
		if _, known := Lookup(to); !known {
			return nil, nil, errorf(CodeUnknownProtocol, "target protocol is not registered")
		}
		return nil, nil, errorf(CodeIncompatible, "protocol has no conversation codec")
	}
	if req == nil || req.Model == "" {
		return nil, nil, errorf(CodeMissingModel, "request names no model")
	}
	ctx := &requestContext{opts: opts, losses: newLosses(opts.Strict), limit: limit}
	out, err := dst.encodeRequest(req, ctx)
	if err != nil {
		return nil, nil, err
	}
	// Encoding may expand inline media or escaped text past the same limit the
	// ingress body had to satisfy.
	if err := checkDocument(out, ctx.documentLimit()); err != nil {
		return nil, nil, err
	}
	return out, ctx.losses.list(), nil
}

// ResponseOptions tunes one response or stream conversion.
type ResponseOptions struct {
	// Strict rejects any conversion that would drop or approximate a value.
	// Invalid usage is observational and never fails an otherwise valid
	// body, in strict mode too.
	Strict bool
	// ToolNames restores ordinary Messages tool aliases when encoding one
	// complete response back to Messages or Responses. Nil is the ordinary
	// path.
	ToolNames *ToolNameMap
}

// ResponseResult is one converted complete response.
type ResponseResult struct {
	Body   []byte
	Usage  Usage
	Finish Finish
	Lossy  []string
}

// DecodeResponse parses one complete successful response into the shared
// representation. A response that reports failure, an unknown finish reason,
// or unsupported content is an error, never a success.
func DecodeResponse(from ID, body []byte, opts ResponseOptions) (*Response, []string, error) {
	src, ok := codecFor(from)
	if !ok {
		if _, known := Lookup(from); !known {
			return nil, nil, errorf(CodeUnknownProtocol, "source protocol is not registered")
		}
		return nil, nil, errorf(CodeIncompatible, "protocol has no conversation codec")
	}
	if err := checkDocument(body, maxResponseBytes); err != nil {
		return nil, nil, err
	}
	l := newLosses(opts.Strict)
	resp, err := src.decodeResponse(body, l)
	if err != nil {
		return nil, nil, err
	}
	return resp, l.list(), nil
}

// EncodeResponse writes one complete response in protocol to.
func EncodeResponse(to ID, resp *Response, opts ResponseOptions) ([]byte, []string, error) {
	dst, ok := codecFor(to)
	if !ok {
		if _, known := Lookup(to); !known {
			return nil, nil, errorf(CodeUnknownProtocol, "target protocol is not registered")
		}
		return nil, nil, errorf(CodeIncompatible, "protocol has no conversation codec")
	}
	if resp == nil {
		return nil, nil, errorf(CodeInvalidBody, "response is required")
	}
	resp = restoreResponseToolNames(to, resp, opts.ToolNames)
	l := newLosses(opts.Strict)
	out, err := dst.encodeResponse(resp, l)
	if err != nil {
		return nil, nil, err
	}
	return out, l.list(), nil
}

// ConvertResponse converts one complete successful response. Same-protocol
// conversion still decodes and encodes through the audited codecs.
func ConvertResponse(from, to ID, body []byte, opts ResponseOptions) (ResponseResult, error) {
	src, dst, err := codecPair(from, to)
	if err != nil {
		return ResponseResult{}, err
	}
	if err := checkDocument(body, maxResponseBytes); err != nil {
		return ResponseResult{}, err
	}
	l := newLosses(opts.Strict)
	resp, err := src.decodeResponse(body, l)
	if err != nil {
		return ResponseResult{}, err
	}
	resp = restoreResponseToolNames(to, resp, opts.ToolNames)
	out, err := dst.encodeResponse(resp, l)
	if err != nil {
		return ResponseResult{}, err
	}
	return ResponseResult{Body: out, Usage: resp.Usage, Finish: resp.Finish, Lossy: l.list()}, nil
}

// ErrorInfo is a router-owned error to present in a client's protocol. Type
// is a short machine category; Message must already be safe to show.
type ErrorInfo struct {
	Type    string
	Message string
}

// EncodeError renders a router error in protocol id's error envelope. It is
// for router-owned, already sanitized errors; upstream error bodies are not
// converted, so provider diagnostics never reach a client this way.
func EncodeError(id ID, status int, info ErrorInfo) []byte {
	if id == SystemOne {
		return systemOneError(info)
	}
	if id == OpenAIDecisions || id == GeminiDecisions || id == OpenRouterDecisions {
		// Decision clients share one stable adapter envelope; no vendor text
		// ever crosses into a client error.
		return decisionError(info)
	}
	if c, ok := codecFor(id); ok {
		return c.encodeError(status, info)
	}
	return openAIError(info)
}

func openAIError(info ErrorInfo) []byte {
	body, _ := marshal(obj().set("error", obj().
		set("message", info.Message).
		set("type", info.Type).
		set("param", nil).
		set("code", info.Type)))
	return body
}

var validEfforts = set("none", "minimal", "low", "medium", "high", "xhigh")

func normalizeEffort(effort string) (string, error) {
	effort = strings.ToLower(effort)
	if !validEfforts[effort] {
		return "", invalidf("reasoning effort is not recognized")
	}
	return effort, nil
}

// toolCallID fills an absent tool call ID: a converted call and its result
// must stay matchable in every target protocol.
func toolCallID(id string) string {
	if id == "" {
		return newID("call_")
	}
	return id
}

// toolArgs validates a tool call's arguments as one JSON object. An empty
// string is the empty object, as models emit for parameterless tools.
func toolArgs(s string) (json.RawMessage, error) {
	if strings.TrimSpace(s) == "" {
		return json.RawMessage(`{}`), nil
	}
	if !validJSONObject([]byte(s)) {
		return nil, invalidf("tool call arguments must be one JSON object")
	}
	return json.RawMessage(s), nil
}

// emptySchema is the parameters schema of a tool that declared none.
var emptySchema = json.RawMessage(`{"type":"object","properties":{}}`)

// samplingKeys names a protocol's sampling fields in the shared representation.
type samplingKeys struct {
	temperature, topP, topK, seed, presence, frequency string
}

func decodeSampling(f *fields, req *Request, keys samplingKeys) error {
	var err error
	numbers := []struct {
		key string
		dst *json.Number
	}{{keys.temperature, &req.Temperature}, {keys.topP, &req.TopP}, {keys.presence, &req.PresencePenalty}, {keys.frequency, &req.FrequencyPenalty}}
	for _, n := range numbers {
		if n.key == "" {
			continue
		}
		if raw, ok := f.take(n.key); ok {
			if *n.dst, err = decodeNumber(raw, n.key); err != nil {
				return err
			}
		}
	}
	ints := []struct {
		key string
		dst **int64
	}{{keys.topK, &req.TopK}, {keys.seed, &req.Seed}}
	for _, n := range ints {
		if n.key == "" {
			continue
		}
		if raw, ok := f.take(n.key); ok {
			v, err := decodeInt(raw, n.key)
			if err != nil {
				return err
			}
			*n.dst = &v
		}
	}
	return nil
}

// decodeSchemaFormat reads {name, description, schema, strict}, shared by
// Chat's json_schema object and Responses text.format.
func decodeSchemaFormat(spec object) (*ResponseFormat, error) {
	if len(restOf(spec, "name", "description", "schema", "strict")) > 0 {
		return nil, unsupportedf("response format contains an unsupported field")
	}
	out := &ResponseFormat{Type: FormatJSONSchema}
	var err error
	if out.Name, err = spec.str("name", "response format name"); err != nil {
		return nil, err
	}
	if out.Description, err = spec.str("description", "response format description"); err != nil {
		return nil, err
	}
	if raw, ok := spec.get("schema"); ok {
		if firstByte(raw) != '{' {
			return nil, invalidf("response format schema must be an object")
		}
		out.Schema = raw
	}
	if out.Strict, err = spec.optBool("strict", "response format strict"); err != nil {
		return nil, err
	}
	return out, nil
}

// decodeToolDefinitionSchema reads a function declaration whose parameters
// live under schemaKey. It rejects members outside the audited definition.
func decodeToolDefinitionSchema(fn object, schemaKey, what string, extra ...string) (Tool, error) {
	known := append([]string{"name", "description", schemaKey, "strict"}, extra...)
	if len(restOf(fn, known...)) > 0 {
		return Tool{}, unsupportedf("%s contains an unsupported field", what)
	}
	name, err := fn.requiredStr("name", "tool name")
	if err != nil {
		return Tool{}, err
	}
	if name == "" {
		return Tool{}, invalidf("tool name must not be empty")
	}
	description, err := fn.str("description", "tool description")
	if err != nil {
		return Tool{}, err
	}
	params := emptySchema
	if raw, ok := fn.get(schemaKey); ok {
		if firstByte(raw) != '{' {
			return Tool{}, invalidf("tool parameters must be an object")
		}
		params = raw
	}
	strict, err := fn.optBool("strict", "tool strict")
	if err != nil {
		return Tool{}, err
	}
	return Tool{Name: name, Description: description, Parameters: params, Strict: strict}, nil
}

// merge sets every member of other on o, in other's order.
func (o *ordered) merge(other *ordered) *ordered {
	for i, key := range other.keys {
		o.set(key, other.vals[i])
	}
	return o
}

func hasKind(parts []Part, kind PartKind) bool {
	for _, p := range parts {
		if p.Kind == kind {
			return true
		}
	}
	return false
}

// appendAssistantParts appends parts to a trailing assistant turn, or starts one.
func appendAssistantParts(messages []Message, parts ...Part) []Message {
	if n := len(messages); n > 0 && messages[n-1].Role == RoleAssistant {
		messages[n-1].Parts = append(messages[n-1].Parts, parts...)
		return messages
	}
	return append(messages, Message{Role: RoleAssistant, Parts: parts})
}

// mergeTurns joins consecutive turns of the same role, for protocols that
// expect strictly alternating turns.
func mergeTurns(messages []Message) []Message {
	out := make([]Message, 0, len(messages))
	for _, m := range messages {
		if n := len(out); n > 0 && out[n-1].Role == m.Role {
			out[n-1].Parts = append(out[n-1].Parts, m.Parts...)
			continue
		}
		out = append(out, Message{Role: m.Role, Parts: append([]Part(nil), m.Parts...)})
	}
	return out
}

// objectArgs returns a tool call's arguments as one JSON object. A Chat raw
// empty string means the parameterless tool's empty object; an unparseable
// string is refused rather than repaired.
func objectArgs(p Part) (json.RawMessage, error) {
	if p.Args != nil {
		return p.Args, nil
	}
	if p.ArgsText == "" {
		return json.RawMessage(`{}`), nil
	}
	return toolArgs(p.ArgsText)
}

// assignToolCallIDs gives every tool call without an ID a stable synthetic
// one and links results to their calls. Sources without native call IDs
// (Gemini, older Ollama) correlate by name and order; explicit IDs must
// resolve to an open call, and conflicting or orphan results are errors.
func assignToolCallIDs(messages []Message) error {
	n := 0
	var open []*Part
	names := map[string]string{}
	for mi := range messages {
		for pi := range messages[mi].Parts {
			p := &messages[mi].Parts[pi]
			switch p.Kind {
			case PartToolCall:
				if p.ID == "" {
					p.ID = "call_" + strconv.Itoa(n)
				}
				if _, dup := names[p.ID]; dup {
					return errorf(CodeInvalidToolCallID, "tool call ID is duplicated")
				}
				n++
				names[p.ID] = p.Name
				open = append(open, p)
			case PartToolResult:
				if p.CallID == "" {
					if p.Name == "" {
						return errorf(CodeInvalidToolCallID, "tool result matches no earlier tool call")
					}
					found := -1
					for i, call := range open {
						if call.Name == p.Name {
							found = i
							break
						}
					}
					if found < 0 {
						return errorf(CodeInvalidToolCallID, "tool result matches no earlier tool call")
					}
					p.CallID = open[found].ID
					open = append(open[:found], open[found+1:]...)
					continue
				}
				found := -1
				for i, call := range open {
					if call.ID == p.CallID {
						found = i
						break
					}
				}
				if found < 0 {
					return errorf(CodeInvalidToolCallID, "tool result matches no earlier tool call")
				}
				if p.Custom != open[found].Custom {
					return unsupportedFieldf("input", "tool result kind does not match its tool call")
				}
				if p.Name == "" {
					p.Name = names[p.CallID]
				} else if p.Name != names[p.CallID] {
					return errorf(CodeInvalidToolCallID, "tool result conflicts with its tool call")
				}
				open = append(open[:found], open[found+1:]...)
			}
		}
	}
	return nil
}
