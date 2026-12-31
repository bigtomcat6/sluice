package protocol

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
)

// responsesCodec is OpenAI Responses. Conversion is stateless: a request that
// refers to server-held state cannot be converted, and converted requests ask
// the upstream not to store the exchange.
type responsesCodec struct{}

// responsesEfforts is the verified reasoning.effort vocabulary. A value outside
// it has no exact Responses spelling and is refused instead of approximated.
var responsesEfforts = map[string]bool{
	"minimal": true, "low": true, "medium": true, "high": true, "xhigh": true,
}

// responsesTransformationReasons is the finite input_transformations reason
// vocabulary. Only these values may reach a diagnostic; any other reason is
// reported as the fixed "unknown" token rather than upstream text.
var responsesTransformationReasons = set(
	"organization_mismatch", "end_user_mismatch", "model_mismatch",
	"prefix_mismatch", "turn_boundary",
)

// responsesDocumentMediaTypes is the official Responses input_file MIME list.
// A protocol-specific allowlist is required here: the shared document validator
// checks modality and source shape but does not enumerate every target's types.
var responsesDocumentMediaTypes = set(
	"application/pdf",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"application/vnd.ms-excel",
	"text/csv", "application/csv", "text/tsv", "text/x-iif", "application/x-iif",
	"application/vnd.google-apps.spreadsheet",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"application/msword", "application/rtf", "text/rtf",
	"application/vnd.oasis.opendocument.text",
	"application/vnd.apple.pages", "application/vnd.google-apps.document",
	"application/vnd.apple.iwork",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"application/vnd.ms-powerpoint", "application/vnd.apple.keynote",
	"application/vnd.google-apps.presentation",
	"application/javascript", "application/typescript", "text/xml",
	"text/x-shellscript", "text/x-rst", "text/x-makefile", "text/x-lisp",
	"text/x-asm", "text/vbscript", "text/css", "message/rfc822",
	"application/x-sql", "application/x-scala", "application/x-rust",
	"application/x-powershell", "text/x-diff", "text/x-patch",
	"application/x-patch", "text/plain", "text/markdown", "text/x-java",
	"text/x-script.python", "text/x-python", "text/x-c", "text/x-c++",
	"text/x-golang", "text/html", "text/x-php", "application/x-php",
	"application/x-httpd-php", "application/x-httpd-php-source",
	"text/x-ruby", "text/x-sh", "text/x-bash", "application/x-bash",
	"text/x-zsh", "text/x-tex", "text/x-csharp", "application/json",
	"text/x-typescript", "text/javascript", "text/x-go", "text/x-rust",
	"text/x-scala", "text/x-kotlin", "text/x-swift", "text/x-lua",
	"text/x-r", "text/x-julia", "text/x-perl", "text/x-objectivec",
	"text/x-objectivec++", "text/x-erlang", "text/x-elixir",
	"text/x-haskell", "text/x-clojure", "text/x-groovy", "text/x-dart",
	"text/x-awk", "application/x-awk", "text/jsx", "text/tsx",
	"text/x-handlebars", "text/x-mustache", "text/x-ejs", "text/x-jinja2",
	"text/x-liquid", "text/x-erb", "text/x-twig", "text/x-pug",
	"text/x-jade", "text/x-tmpl", "text/x-cmake", "text/x-dockerfile",
	"text/x-gradle", "text/x-ini", "text/x-properties",
	"text/x-protobuf", "application/x-protobuf", "text/x-sql",
	"text/x-sass", "text/x-scss", "text/x-less", "text/x-hcl",
	"text/x-terraform", "application/x-terraform", "text/x-toml",
	"application/x-toml", "application/graphql", "application/x-graphql",
	"text/x-graphql", "application/x-ndjson", "application/json5",
	"application/x-json5", "text/x-yaml", "application/toml",
	"application/x-yaml", "application/yaml", "text/x-astro",
	"text/srt", "application/x-subrip", "text/x-subrip", "text/vtt",
	"text/x-vcard", "text/calendar",
)

// responsesDocumentExtensions is the filename extension allowlist from the
// same Responses file guide. A filename without an extension cannot be checked
// and is kept; any extension that is present must be listed.
var responsesDocumentExtensions = set(
	"pdf",
	"xla", "xlb", "xlc", "xlm", "xls", "xlsx", "xlt", "xlw",
	"csv", "tsv", "iif",
	"doc", "docx", "dot", "odt", "rtf",
	"pot", "ppa", "pps", "ppt", "pptx", "pwz", "wiz",
	"asm", "bat", "c", "cc", "conf", "cpp", "css", "cxx", "def", "dic",
	"eml", "h", "hh", "htm", "html", "ics", "ifb", "in", "js", "json",
	"ksh", "list", "log", "markdown", "md", "mht", "mhtml", "mime", "mjs",
	"nws", "pl", "py", "rst", "s", "sql", "srt", "text", "txt", "vcf",
	"vtt", "xml",
)

func (responsesCodec) decodeRequest(body []byte, ctx *requestContext) (*Request, error) {
	top, err := decodeObject(body, "request")
	if err != nil {
		return nil, err
	}
	l := ctx.losses
	f := newFields(top)
	req := &Request{}

	for _, key := range []string{"previous_response_id", "conversation", "prompt"} {
		if _, ok := f.takePresent(key); ok {
			return nil, unsupportedFieldf(key, "stateful Responses field %s cannot be converted", key)
		}
	}
	if _, ok := f.takePresent("item_reference"); ok {
		return nil, unsupportedFieldf("item_reference", "stateful Responses field item_reference cannot be converted")
	}
	if req.Store, err = takeStrictBool(f, "store"); err != nil {
		return nil, err
	}
	if raw, ok := f.takePresent("background"); ok {
		background, berr := decodeBool(raw, "background")
		if berr != nil || background {
			return nil, unsupportedFieldf("background", "background Responses requests cannot be converted")
		}
	}
	if raw, ok := f.takePresent("include"); ok {
		if isNull(raw) {
			return nil, invalidf("include must be an array")
		}
		include, ierr := decodeArray(raw, "include")
		if ierr != nil {
			return nil, ierr
		}
		for _, rawEntry := range include {
			value, verr := decodeString(rawEntry, "include")
			if verr != nil {
				return nil, verr
			}
			if value != "reasoning.encrypted_content" {
				return nil, unsupportedFieldf("include", "include only supports reasoning.encrypted_content")
			}
			req.IncludeEncrypted = true
		}
	}
	if raw, ok := f.takePresent("stream_options"); ok {
		options, oerr := decodeObject(raw, "stream_options")
		if oerr != nil || len(options) != 0 {
			return nil, unsupportedFieldf("stream_options", "stream_options requests cannot be converted")
		}
	}
	if err := responsesMessageFields(top, f, req, l, ctx.strictImages); err != nil {
		return nil, err
	}
	if raw, ok := f.takePresent("prompt_cache_options"); ok {
		if isNull(raw) {
			return nil, invalidf("prompt_cache_options must be an object")
		}
		if _, err := decodeObject(raw, "prompt_cache_options"); err != nil {
			return nil, err
		}
		l.note(LossHintField)
	}
	if raw, ok := f.take("prompt_cache_retention"); ok {
		if _, err := decodeString(raw, "prompt_cache_retention"); err != nil {
			return nil, err
		}
		l.note(LossHintField)
	}
	if keys := f.rest(); len(keys) > 0 {
		return nil, unsupportedRestf(f, "request")
	}
	if err := assignToolCallIDs(req.Messages); err != nil {
		return nil, err
	}
	return req, nil
}

func responsesMessageFields(top object, f *fields, req *Request, l *losses, strictImages bool) error {
	var err error
	if raw, ok := f.take("model"); ok {
		if req.Model, err = decodeString(raw, "model"); err != nil {
			return err
		}
	}
	if raw, ok := f.take("stream"); ok {
		if req.Stream, err = decodeBool(raw, "stream"); err != nil {
			return err
		}
	}
	if raw, ok := f.take("instructions"); ok {
		text, err := decodeString(raw, "instructions")
		if err != nil {
			return err
		}
		if text != "" {
			req.System = append(req.System, Part{Kind: PartText, Text: text})
		}
	}
	rawInput, ok := f.take("input")
	if !ok {
		return invalidf("input is required")
	}
	if firstByte(rawInput) == '"' {
		text, err := decodeString(rawInput, "input")
		if err != nil {
			return err
		}
		req.Messages = append(req.Messages, Message{Role: RoleUser, Parts: []Part{{Kind: PartText, Text: text}}})
	} else {
		items, err := decodeArray(rawInput, "input")
		if err != nil {
			return err
		}
		for _, raw := range items {
			if err := decodeResponsesItem(raw, req, l, strictImages); err != nil {
				return err
			}
		}
	}
	if len(req.Messages) == 0 {
		return invalidf("input must contain a conversation turn")
	}
	if raw, ok := f.take("tools"); ok {
		tools, err := decodeResponsesTools(raw, l)
		if err != nil {
			return err
		}
		// Mid-conversation additional_tools declarations were already merged
		// while input was decoded; the top-level list keeps its own order ahead
		// of those request-scoped declarations.
		req.Tools = append(tools, req.Tools...)
	}
	if raw, ok := f.take("tool_choice"); ok {
		if req.ToolChoice, err = decodeResponsesToolChoice(raw); err != nil {
			return err
		}
	}
	if raw, ok := f.takePresent("parallel_tool_calls"); ok {
		value, err := decodeBool(raw, "parallel_tool_calls")
		if err != nil {
			return err
		}
		req.ParallelToolCalls = &value
	}
	if req.MaxTokens, err = top.optInt("max_output_tokens", "max_output_tokens"); err != nil {
		return err
	}
	f.take("max_output_tokens")
	if req.MaxTokens != nil && *req.MaxTokens < 0 {
		return invalidf("max_output_tokens must not be negative")
	}
	if err := decodeSampling(f, req, samplingKeys{temperature: "temperature", topP: "top_p"}); err != nil {
		return err
	}
	if raw, ok := f.take("reasoning"); ok {
		if req.Reasoning, req.ReasoningSummary, err = decodeResponsesReasoningRequest(raw, l); err != nil {
			return err
		}
	}
	if raw, ok := f.take("text"); ok {
		var verbosity *string
		if req.ResponseFormat, verbosity, err = decodeResponsesTextRequest(raw); err != nil {
			return err
		}
		req.Verbosity = verbosity
	}
	// opencode v2's Responses builder merges model variants into the body
	// verbatim, so the same Chat spellings can arrive beside the native
	// Responses members. They describe the same two hints; a disagreement is
	// invalid instead of choosing one.
	if raw, ok := f.take("reasoning_effort"); ok && !isNull(raw) {
		effort, eerr := decodeString(raw, "reasoning_effort")
		if eerr != nil {
			return eerr
		}
		if effort, eerr = normalizeEffort(effort); eerr != nil {
			return eerr
		}
		if req.Reasoning != nil && req.Reasoning.Effort != "" && req.Reasoning.Effort != effort {
			return invalidf("reasoning.effort and reasoning_effort conflict")
		}
		if req.Reasoning == nil {
			req.Reasoning = &Reasoning{}
		}
		req.Reasoning.Effort = effort
	}
	if raw, ok := f.take("verbosity"); ok && !isNull(raw) {
		value, verr := decodeString(raw, "verbosity")
		if verr != nil {
			return verr
		}
		if req.Verbosity != nil && *req.Verbosity != value {
			return invalidf("text.verbosity and verbosity conflict")
		}
		req.Verbosity = &value
	}
	if raw, ok := f.take("textVerbosity"); ok && !isNull(raw) {
		value, verr := decodeString(raw, "textVerbosity")
		if verr != nil {
			return verr
		}
		if req.Verbosity != nil && *req.Verbosity != value {
			return invalidf("text.verbosity and textVerbosity conflict")
		}
		req.Verbosity = &value
	}
	if req.PromptCacheKey, err = takeString(f, "prompt_cache_key"); err != nil {
		return err
	}
	if req.SafetyIdentifier, err = takeString(f, "safety_identifier"); err != nil {
		return err
	}
	if req.User, err = takeString(f, "user"); err != nil {
		return err
	}
	if req.Metadata, err = takeObject(f, "metadata"); err != nil {
		return err
	}
	if req.ClientMetadata, err = takeObject(f, "client_metadata"); err != nil {
		return err
	}
	if req.ServiceTier, err = takeString(f, "service_tier"); err != nil {
		return err
	}
	return nil
}

func decodeResponsesReasoningRequest(raw json.RawMessage, l *losses) (*Reasoning, *string, error) {
	reasoning, err := decodeObject(raw, "reasoning")
	if err != nil {
		return nil, nil, err
	}
	if len(restOf(reasoning, "effort", "summary", "context")) > 0 {
		return nil, nil, unsupportedFieldf("reasoning", "reasoning options cannot be converted")
	}
	effort, err := reasoning.str("effort", "reasoning effort")
	if err != nil {
		return nil, nil, err
	}
	summary, err := reasoning.str("summary", "reasoning summary")
	if err != nil {
		return nil, nil, err
	}
	if raw, ok := reasoning.get("context"); ok && !isNull(raw) {
		context, err := decodeString(raw, "reasoning context")
		if err != nil {
			return nil, nil, err
		}
		switch context {
		case "auto", "current_turn", "all_turns":
		default:
			return nil, nil, invalidf("reasoning context is not recognized")
		}
		l.note(LossHintField)
	}
	var intent *Reasoning
	if effort != "" {
		if effort, err = normalizeEffort(effort); err != nil {
			return nil, nil, err
		}
		intent = &Reasoning{Effort: effort}
	}
	var summaryPtr *string
	if summary != "" {
		summaryPtr = &summary
	}
	return intent, summaryPtr, nil
}

func decodeResponsesTextRequest(raw json.RawMessage) (*ResponseFormat, *string, error) {
	text, err := decodeObject(raw, "text")
	if err != nil {
		return nil, nil, err
	}
	if len(restOf(text, "format", "verbosity")) > 0 {
		return nil, nil, unsupportedFieldf("text", "text options cannot be converted")
	}
	verbosity, err := text.str("verbosity", "text verbosity")
	if err != nil {
		return nil, nil, err
	}
	rawFormat, ok := text.get("format")
	if !ok {
		if verbosity == "" {
			return nil, nil, nil
		}
		return nil, &verbosity, nil
	}
	format, err := decodeObject(rawFormat, "text format")
	if err != nil {
		return nil, nil, err
	}
	kind, err := format.requiredStr("type", "text format type")
	if err != nil {
		return nil, nil, err
	}
	var out *ResponseFormat
	switch kind {
	case FormatText, FormatJSONObject:
		if len(restOf(format, "type")) > 0 {
			return nil, nil, unsupportedFieldf("text", "text format contains an unsupported field")
		}
		out = &ResponseFormat{Type: kind}
	case FormatJSONSchema:
		// The official Responses builder writes the schema members flat beside
		// `type`; the shared Chat parser takes the nested object without it.
		delete(format, "type")
		out, err = decodeSchemaFormat(format)
	default:
		return nil, nil, invalidf("text format type is not recognized")
	}
	if err != nil {
		return nil, nil, err
	}
	if verbosity == "" {
		return out, nil, nil
	}
	return out, &verbosity, nil
}

func decodeResponsesItem(raw json.RawMessage, req *Request, l *losses, strictImages bool) error {
	item, err := decodeObject(raw, "input item")
	if err != nil {
		return err
	}
	kind, err := item.str("type", "input item type")
	if err != nil {
		return err
	}
	if kind == "" {
		if _, hasRole := item.get("role"); hasRole {
			kind = "message"
		}
	}
	switch kind {
	case "message":
		return decodeResponsesMessage(item, req, l, strictImages)
	case "additional_tools":
		return decodeResponsesAdditionalTools(item, req, l)
	case "function_call":
		return decodeResponsesCallItem(item, req)
	case "custom_tool_call":
		return decodeResponsesCustomCallItem(item, req)
	case "function_call_output", "custom_tool_call_output":
		return decodeResponsesCallOutput(item, req, kind == "custom_tool_call_output")
	case "reasoning":
		part, err := decodeResponsesReasoningItem(item)
		if err != nil {
			return err
		}
		req.Messages = appendAssistantParts(req.Messages, part)
	case "compaction":
		part, err := decodeResponsesCompactionItem(item)
		if err != nil {
			return err
		}
		req.Messages = appendAssistantParts(req.Messages, part)
	case "item_reference":
		return unsupportedFieldf("item_reference", "stateful Responses field item_reference cannot be converted")
	default:
		if isWebSearchItem(kind) {
			return unsupportedFieldf("input", "web search items cannot be converted")
		}
		// The item type is client-chosen, so only the owning known field is
		// named; the key itself is never echoed.
		return unsupportedFieldf("input", "input contains an unsupported item type")
	}
	return nil
}

// decodeResponsesAdditionalTools merges one mid-conversation developer tool
// declaration into the request tool set. The declaration's in-conversation
// position has no target spelling; a caller that converts records that loss.
// Same-protocol Responses keeps the raw body, so this decode only supplies the
// tools-presence preflight and a foreign-target conversion.
func decodeResponsesAdditionalTools(item object, req *Request, l *losses) error {
	if len(restOf(item, "type", "role", "tools", "id")) > 0 {
		return unsupportedf("additional_tools item contains an unsupported field")
	}
	role, err := item.requiredStr("role", "additional_tools role")
	if err != nil {
		return err
	}
	if role != "developer" {
		return unsupportedf("additional_tools requires the developer role")
	}
	if raw, ok := item.get("id"); ok && !isNull(raw) {
		if _, err := decodeString(raw, "additional_tools id"); err != nil {
			return err
		}
	}
	raw, ok := item.get("tools")
	if !ok {
		return invalidf("additional_tools tools is required")
	}
	tools, err := decodeResponsesTools(raw, l)
	if err != nil {
		return err
	}
	req.Tools = append(req.Tools, tools...)
	return nil
}

// isWebSearchItem names only the fixed server-side web-search item types. Any
// other client-chosen type keeps the anonymous owning-field refusal.
func isWebSearchItem(kind string) bool {
	return kind == "web_search_call" || kind == "web_search_call_output"
}

// decodeResponsesCompactionItem reads a sealed compaction history item. The
// ciphertext is opaque to this package; a same-origin Responses target keeps
// the raw passthrough body, while any other target treats this as history.
func decodeResponsesCompactionItem(item object) (Part, error) {
	if len(restOf(item, "type", "id", "encrypted_content")) > 0 {
		return Part{}, unsupportedFieldf("input", "compaction item contains an unsupported field")
	}
	id, err := item.str("id", "compaction id")
	if err != nil {
		return Part{}, err
	}
	ciphertext, err := item.requiredStr("encrypted_content", "compaction encrypted_content")
	if err != nil {
		return Part{}, err
	}
	if ciphertext == "" {
		return Part{}, invalidf("compaction item requires an encrypted_content string")
	}
	return Part{Kind: PartThinking, ID: id, Opaque: ciphertext, Compaction: true, Origin: OpenAIResponses}, nil
}

func decodeResponsesMessage(item object, req *Request, l *losses, strictImages bool) error {
	role, err := item.requiredStr("role", "message role")
	if err != nil {
		return err
	}
	// The 2.2.5 Responses builder replays assistant text as a completed input
	// item with an optional server item id; both are stateless bookkeeping.
	// Other roles and fields stay strict, and state references remain rejected.
	var itemID, phase string
	var hasPhase, phaseNull bool
	if role == "assistant" {
		if len(restOf(item, "type", "role", "content", "id", "status", "phase")) > 0 {
			return unsupportedf("message contains an unsupported field")
		}
		if itemID, err = item.str("id", "message id"); err != nil {
			return err
		}
		if rawStatus, ok := item.get("status"); ok {
			status, err := decodeString(rawStatus, "message status")
			if err != nil {
				return err
			}
			if status != "completed" {
				return unsupportedf("assistant message status cannot be converted")
			}
		}
		if phase, hasPhase, phaseNull, err = decodeResponsesMessagePhase(item); err != nil {
			return err
		}
	} else {
		if len(restOf(item, "type", "role", "content", "id")) > 0 {
			return unsupportedf("message contains an unsupported field")
		}
		if _, err := item.str("id", "message id"); err != nil {
			return err
		}
	}
	rawContent, ok := item.get("content")
	if !ok {
		return invalidf("message content is required")
	}
	// Images and files are user content only. Tool results and every other role
	// keep the text-only contract.
	parts, err := decodeResponsesContent(rawContent, role == "user", strictImages)
	if err != nil {
		return err
	}
	if role == "assistant" {
		for i := range parts {
			parts[i].ID = itemID
			parts[i].Phase, parts[i].HasPhase, parts[i].PhaseNull = phase, hasPhase, phaseNull
		}
	}
	switch role {
	case "system", "developer":
		for _, p := range parts {
			if p.Kind != PartText {
				return invalidf("system content must be text")
			}
		}
		if len(req.Messages) == 0 {
			req.System = append(req.System, parts...)
		} else {
			// A system entry after a conversation turn keeps its position.
			req.Messages = append(req.Messages, Message{Role: RoleSystem, Parts: parts})
		}
	case "user":
		req.Messages = append(req.Messages, Message{Role: RoleUser, Parts: parts})
	case "assistant":
		req.Messages = appendAssistantParts(req.Messages, parts...)
	default:
		return invalidf("message role is not recognized")
	}
	return nil
}

// decodeResponsesContent reads a string or an array of content parts. Images
// and files are accepted only where allowMedia is set, which is reserved for a
// user message; audio and unknown parts are outside this release.
func decodeResponsesContent(raw json.RawMessage, allowMedia, strictImages bool) ([]Part, error) {
	if firstByte(raw) == '"' {
		text, err := decodeString(raw, "content")
		if err != nil {
			return nil, err
		}
		return []Part{{Kind: PartText, Text: text}}, nil
	}
	items, err := decodeArray(raw, "content")
	if err != nil {
		return nil, err
	}
	var parts []Part
	for _, rawItem := range items {
		item, err := decodeObject(rawItem, "content part")
		if err != nil {
			return nil, err
		}
		kind, err := item.requiredStr("type", "content part type")
		if err != nil {
			return nil, err
		}
		switch kind {
		case "input_text", "output_text":
			if len(restOf(item, "type", "text", "annotations")) > 0 {
				return nil, unsupportedFieldf("input", "input contains an unsupported text field")
			}
			if rawAnnotations, ok := item.get("annotations"); ok && !emptyArray(rawAnnotations) {
				return nil, unsupportedf("content citations cannot be converted")
			}
			text, err := item.requiredStr("text", "text part")
			if err != nil {
				return nil, err
			}
			parts = append(parts, Part{Kind: PartText, Text: text})
		case "text":
			if len(restOf(item, "type", "text")) > 0 {
				return nil, unsupportedf("content part contains an unsupported field")
			}
			text, err := item.requiredStr("text", "text part")
			if err != nil {
				return nil, err
			}
			parts = append(parts, Part{Kind: PartText, Text: text})
		case "refusal":
			if len(restOf(item, "type", "refusal")) > 0 {
				return nil, unsupportedf("content part contains an unsupported field")
			}
			text, err := item.requiredStr("refusal", "refusal part")
			if err != nil {
				return nil, err
			}
			parts = append(parts, Part{Kind: PartText, Text: text})
		case "input_image":
			if !allowMedia {
				return nil, unsupportedf("multimodal content cannot be converted")
			}
			part, err := decodeResponsesImage(item, strictImages)
			if err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case "input_file":
			if !allowMedia {
				return nil, unsupportedf("multimodal content cannot be converted")
			}
			part, err := decodeResponsesDocumentPart(item)
			if err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case "input_audio":
			return nil, unsupportedf("multimodal content cannot be converted")
		default:
			return nil, unsupportedf("content part type is not supported")
		}
	}
	return parts, nil
}

// decodeResponsesDocumentPart reads one user input_file. The shared inspector
// owns the strict source exclusivity and null/unknown field rules; this pass
// materializes the already-validated source, filename and PDF detail, then
// applies Responses' own media-type and filename allowlists.
func decodeResponsesDocumentPart(item object) (Part, error) {
	if err := inspectResponsesDocumentPart(item); err != nil {
		return Part{}, err
	}
	filename, err := documentWireString(item, "filename", "file filename", false)
	if err != nil {
		return Part{}, err
	}
	detail, err := documentWireDetail(item)
	if err != nil {
		return Part{}, err
	}
	var document DocumentInput
	if _, hasData := item["file_data"]; hasData {
		ref, err := documentWireString(item, "file_data", "file data", true)
		if err != nil {
			return Part{}, err
		}
		document, err = documentPartFromWireSource(ref, filename, detail, false)
		if err != nil {
			return Part{}, err
		}
	} else {
		ref, err := documentWireString(item, "file_url", "file URL", true)
		if err != nil {
			return Part{}, err
		}
		document = DocumentInput{URL: ref, Filename: filename, Detail: detail}
	}
	if err := validateResponsesDocumentInput(document); err != nil {
		return Part{}, err
	}
	if err := ValidateDocumentPart(Part{Kind: PartDocument, Document: &document}); err != nil {
		return Part{}, err
	}
	return Part{Kind: PartDocument, Document: &document}, nil
}

// validateResponsesDocumentInput applies the Responses file guide's MIME and
// filename allowlists. An ordinary file_url carries no MIME, so only its
// optional filename can be checked. Detail is preserved only when the source
// is evidenceably a PDF: inline MIME or a .pdf filename.
func validateResponsesDocumentInput(d DocumentInput) error {
	if d.URL == "" && !responsesDocumentMediaTypes[d.MediaType] {
		return unsupportedf("document media type is not supported")
	}
	if ext := documentFileExtension(d.Filename); ext != "" && !responsesDocumentExtensions[ext] {
		return unsupportedf("document filename extension is not supported")
	}
	if d.Detail != "" && !responsesDocumentIsPDF(d) {
		return unsupportedf("document detail applies only to PDF")
	}
	return nil
}

func responsesDocumentIsPDF(d DocumentInput) bool {
	return d.MediaType == documentPDF || documentFileExtension(d.Filename) == "pdf"
}

func documentFileExtension(name string) string {
	dot := strings.LastIndexByte(name, '.')
	if dot < 0 || dot == len(name)-1 {
		return ""
	}
	if slash := strings.LastIndexAny(name, `/\`); slash > dot {
		return ""
	}
	return strings.ToLower(name[dot+1:])
}

// decodeResponsesImage reads one user input_image. Responses carries the
// source as a bare image_url string: a data URL becomes inline base64, while
// an ordinary URL keeps its original string. A file_id source and the Chat
// object form are not part of this release.
func decodeResponsesImage(item object, strictImages bool) (Part, error) {
	if _, exists := item["file_id"]; exists {
		return Part{}, unsupportedf("image file sources cannot be converted")
	}
	if len(restOf(item, "type", "image_url", "detail")) > 0 {
		return Part{}, unsupportedf("image part contains an unsupported field")
	}
	rawURL, ok := item.get("image_url")
	if !ok {
		return Part{}, invalidf("input_image image_url is required")
	}
	imageURL, err := decodeString(rawURL, "input_image image_url")
	if err != nil {
		return Part{}, err
	}
	part := Part{Kind: PartImage}
	if strings.HasPrefix(imageURL, "data:") {
		part.MediaType, part.Data, err = parseResponsesImageDataURL(imageURL)
		if err != nil {
			return Part{}, err
		}
		if !strictImages {
			if part.MediaType, err = canonicalImageMediaType(part.MediaType, part.Data); err != nil {
				return Part{}, err
			}
		}
	} else {
		part.URL = imageURL
	}
	if item.has("detail") {
		rawDetail, ok := item.get("detail")
		if !ok {
			return Part{}, invalidf("input_image detail must be a string")
		}
		detail, err := decodeString(rawDetail, "input_image detail")
		if err != nil {
			return Part{}, err
		}
		switch detail {
		case "auto", "low", "high":
			part.Detail = detail
		default:
			return Part{}, invalidf("input_image detail is not recognized")
		}
	}
	if strictImages && part.MediaType != "" {
		if err := validateInlineImageStrict(part.MediaType, part.Data); err != nil {
			return Part{}, err
		}
	}
	if err := ValidateImagePart(part); err != nil {
		return Part{}, err
	}
	return part, nil
}

// parseResponsesImageDataURL splits the only inline form Responses accepts:
// data:image/...;base64,<payload>. The shared validator checks the media type
// whitelist, base64 syntax and signature bytes.
func parseResponsesImageDataURL(value string) (string, string, error) {
	rest, ok := strings.CutPrefix(value, "data:")
	if !ok {
		return "", "", invalidf("image data URL is not recognized")
	}
	meta, data, ok := strings.Cut(rest, ",")
	if !ok {
		return "", "", invalidf("image data URL is not base64")
	}
	mediaType, isBase64 := strings.CutSuffix(meta, ";base64")
	if !isBase64 || !strings.HasPrefix(mediaType, "image/") || mediaType == "image/" || data == "" {
		return "", "", invalidf("image data URL is not base64")
	}
	return mediaType, data, nil
}

func decodeResponsesCallItem(item object, req *Request) error {
	if err := responsesCheckCallRequestFields(item); err != nil {
		return err
	}
	callID, err := item.requiredStr("call_id", "function_call call_id")
	if err != nil {
		return err
	}
	name, err := item.requiredStr("name", "function_call name")
	if err != nil {
		return err
	}
	if namespace, err := item.str("namespace", "function_call namespace"); err != nil {
		return err
	} else if namespace != "" {
		name, err = flattenNamespaceToolName(namespace, name)
		if err != nil {
			return err
		}
	}
	argText, err := item.str("arguments", "function_call arguments")
	if err != nil {
		return err
	}
	req.Messages = appendAssistantParts(req.Messages, responsesCallPart(callID, name, argText))
	return nil
}

// decodeResponsesCustomCallItem replays one custom tool call as the Chat
// function call whose single argument member is the original free-form input.
func decodeResponsesCustomCallItem(item object, req *Request) error {
	if len(restOf(item, "type", "id", "call_id", "name", "namespace", "input", "status")) > 0 {
		return unsupportedf("custom tool call contains an unsupported field")
	}
	callID, err := item.requiredStr("call_id", "custom_tool_call call_id")
	if err != nil {
		return err
	}
	name, err := item.requiredStr("name", "custom_tool_call name")
	if err != nil {
		return err
	}
	if namespace, err := item.str("namespace", "custom_tool_call namespace"); err != nil {
		return err
	} else if namespace != "" {
		name, err = flattenNamespaceToolName(namespace, name)
		if err != nil {
			return err
		}
	}
	input, err := item.requiredStr("input", "custom_tool_call input")
	if err != nil {
		return err
	}
	wrapped, err := json.Marshal(map[string]string{"input": input})
	if err != nil {
		return invalidf("custom tool input cannot be represented")
	}
	part := responsesCallPart(callID, name, string(wrapped))
	part.Custom = true
	req.Messages = appendAssistantParts(req.Messages, part)
	return nil
}

// decodeResponsesMessagePhase reads the assistant message phase. has reports an
// explicit null as well as a string, so absence and null stay distinct on the
// replay path.
func decodeResponsesMessagePhase(item object) (phase string, has, null bool, err error) {
	raw, ok := item["phase"]
	if !ok {
		return "", false, false, nil
	}
	if isNull(raw) {
		return "", true, true, nil
	}
	phase, err = decodeString(raw, "message phase")
	if err != nil {
		return "", false, false, err
	}
	return phase, true, false, nil
}

func setMessagePhase(item *ordered, phase string, null bool) {
	if null {
		item.set("phase", nil)
	} else {
		item.set("phase", phase)
	}
}

// responsesCheckCallMetadata accepts the official function_call bookkeeping
// members without retaining them: synchronous calls and a direct caller are
// the only supported forms.
func responsesCheckCallMetadata(item object) error {
	if raw, ok := item.get("async"); ok {
		async, err := decodeBool(raw, "function_call async")
		if err != nil {
			return err
		}
		if async {
			return unsupportedf("asynchronous function calls cannot be converted")
		}
	}
	if raw, ok := item.get("caller"); ok {
		caller, err := decodeObject(raw, "function_call caller")
		if err != nil {
			return err
		}
		if len(restOf(caller, "type")) > 0 {
			return unsupportedf("function call caller contains an unsupported field")
		}
		kind, err := caller.requiredStr("type", "function_call caller type")
		if err != nil {
			return err
		}
		if kind != "direct" {
			return unsupportedf("only a direct function call caller can be converted")
		}
	}
	return nil
}

// responsesCheckCallRequestFields is the strict request-history allowlist.
// async and caller are response bookkeeping; the request side does not relax
// for them even when a client replays a delivered output item.
func responsesCheckCallRequestFields(item object) error {
	if len(restOf(item, "type", "id", "call_id", "name", "namespace", "arguments", "status")) > 0 {
		return unsupportedf("function call contains an unsupported field")
	}
	return nil
}

// responsesCheckCallItemFields accepts exactly the known response function_call
// members and the only supported async/caller bookkeeping values. A namespace
// names the original namespaced function behind a flattened alias.
func responsesCheckCallItemFields(item object) error {
	if len(restOf(item, "type", "id", "call_id", "name", "namespace", "arguments", "status", "async", "caller")) > 0 {
		return unsupportedf("function call contains an unsupported field")
	}
	if raw, ok := item["namespace"]; ok && !isNull(raw) {
		if _, err := decodeString(raw, "function call namespace"); err != nil {
			return err
		}
	}
	return responsesCheckCallMetadata(item)
}

// responsesCheckMessageItemFields rejects unknown output-message members while
// allowing the optional phase in every direction.
func responsesCheckMessageItemFields(item object) error {
	if len(restOf(item, "type", "id", "status", "role", "content", "phase")) > 0 {
		return unsupportedf("output message contains an unsupported field")
	}
	return nil
}

func responsesCallPart(callID, name, argText string) Part {
	part := Part{Kind: PartToolCall, ID: callID, Name: name, ArgsText: argText}
	if validJSONObject([]byte(argText)) {
		part.Args = json.RawMessage(argText)
	} else if argText == "" {
		part.Args = json.RawMessage(`{}`)
	}
	return part
}

func decodeResponsesCallOutput(item object, req *Request, custom bool) error {
	if len(restOf(item, "type", "id", "call_id", "output", "status")) > 0 {
		return unsupportedf("function call output contains an unsupported field")
	}
	callID, err := item.requiredStr("call_id", "function_call_output call_id")
	if err != nil {
		return err
	}
	rawOutput, ok := item.get("output")
	if !ok {
		return invalidf("function_call_output output is required")
	}
	content, err := decodeResponsesContent(rawOutput, false, false)
	if err != nil {
		return err
	}
	part := Part{Kind: PartToolResult, CallID: callID, Content: content, Custom: custom}
	if n := len(req.Messages); n > 0 && endsWithToolResult(req.Messages[n-1]) {
		req.Messages[n-1].Parts = append(req.Messages[n-1].Parts, part)
	} else {
		req.Messages = append(req.Messages, Message{Role: RoleUser, Parts: []Part{part}})
	}
	return nil
}

func decodeResponsesReasoningItem(item object) (Part, error) {
	if len(restOf(item, "type", "id", "summary", "content", "encrypted_content", "status")) > 0 {
		return Part{}, unsupportedf("reasoning item contains an unsupported field")
	}
	part := Part{Kind: PartThinking, Origin: OpenAIResponses}
	var err error
	if part.ID, err = item.str("id", "reasoning id"); err != nil {
		return Part{}, err
	}
	if part.Opaque, err = item.str("encrypted_content", "reasoning encrypted_content"); err != nil {
		return Part{}, err
	}
	summary, hasSummary, err := decodeResponsesReasoningText(item, "summary")
	if err != nil {
		return Part{}, err
	}
	content, hasContent, err := decodeResponsesReasoningText(item, "content")
	if err != nil {
		return Part{}, err
	}
	if hasSummary && hasContent && summary != content {
		return Part{}, unsupportedf("reasoning summary and content conflict")
	}
	if hasSummary {
		part.Text = summary
	} else if hasContent {
		part.Text = content
	}
	return part, nil
}

func decodeResponsesReasoningText(item object, key string) (string, bool, error) {
	raw, ok := item.get(key)
	if !ok {
		return "", false, nil
	}
	entries, err := decodeArray(raw, "reasoning "+key)
	if err != nil {
		return "", false, err
	}
	var text []Part
	for _, rawEntry := range entries {
		entry, err := decodeObject(rawEntry, "reasoning entry")
		if err != nil {
			return "", false, err
		}
		if len(restOf(entry, "type", "text")) > 0 {
			return "", false, unsupportedf("reasoning entry contains an unsupported field")
		}
		kind, err := entry.requiredStr("type", "reasoning part type")
		if err != nil {
			return "", false, err
		}
		if (key == "summary" && kind != "summary_text") || (key == "content" && kind != "reasoning_text") {
			return "", false, unsupportedf("reasoning part type is not supported")
		}
		value, err := entry.requiredStr("text", "reasoning text")
		if err != nil {
			return "", false, err
		}
		text = append(text, Part{Kind: PartText, Text: value})
	}
	return textOf(text, "\n\n"), true, nil
}

func decodeResponsesTools(raw json.RawMessage, l *losses) ([]Tool, error) {
	items, err := decodeArray(raw, "tools")
	if err != nil {
		return nil, err
	}
	var tools []Tool
	for _, rawTool := range items {
		item, err := decodeObject(rawTool, "tool")
		if err != nil {
			return nil, err
		}
		kind, err := item.requiredStr("type", "tool type")
		if err != nil {
			return nil, err
		}
		switch kind {
		case "function":
			tool, err := decodeToolDefinitionSchema(item, "parameters", "tool function", "type")
			if err != nil {
				return nil, err
			}
			tools = append(tools, tool)
		case "custom":
			tool, err := decodeResponsesCustomTool(item, l)
			if err != nil {
				return nil, err
			}
			tools = append(tools, tool)
		case "namespace":
			namespaceTools, err := decodeResponsesNamespaceTools(item, l)
			if err != nil {
				return nil, err
			}
			tools = append(tools, namespaceTools...)
		default:
			if strings.HasPrefix(kind, "web_search") {
				return nil, unsupportedFieldf("tools", "web search tools cannot be converted")
			}
			return nil, unsupportedFieldf("tools", "only client function, custom and namespace tools can be converted")
		}
	}
	return tools, nil
}

// customToolSchema is the one Chat function declaration a Responses custom
// tool exposes. The free-form input travels as a single string member.
var customToolSchema = json.RawMessage(`{"type":"object","properties":{"input":{"type":"string"}},"required":["input"]}`)

// decodeResponsesCustomTool maps one Responses custom tool to the Chat
// function spelling. The original description is kept verbatim; an actual
// grammar/text format is a source-only control, dropped and counted once.
func decodeResponsesCustomTool(item object, l *losses) (Tool, error) {
	if len(restOf(item, "type", "name", "description", "format")) > 0 {
		return Tool{}, unsupportedFieldf("tools", "custom tool contains an unsupported field")
	}
	name, err := item.requiredStr("name", "custom tool name")
	if err != nil {
		return Tool{}, err
	}
	if name == "" {
		return Tool{}, invalidf("custom tool name must not be empty")
	}
	description, err := item.str("description", "custom tool description")
	if err != nil {
		return Tool{}, err
	}
	if raw, ok := item.get("format"); ok {
		format, err := decodeObject(raw, "custom tool format")
		if err != nil {
			return Tool{}, err
		}
		kind, err := format.requiredStr("type", "custom tool format type")
		if err != nil {
			return Tool{}, err
		}
		switch kind {
		case "text":
			if len(restOf(format, "type")) > 0 {
				return Tool{}, unsupportedFieldf("tools", "custom tool format contains an unsupported field")
			}
		case "grammar":
			if len(restOf(format, "type", "syntax", "definition")) > 0 {
				return Tool{}, unsupportedFieldf("tools", "custom tool format contains an unsupported field")
			}
			syntax, err := format.requiredStr("syntax", "custom tool grammar syntax")
			if err != nil {
				return Tool{}, err
			}
			if syntax != "lark" && syntax != "regex" {
				return Tool{}, unsupportedFieldf("tools", "custom tool grammar syntax is not supported")
			}
			if _, err := format.requiredStr("definition", "custom tool grammar definition"); err != nil {
				return Tool{}, err
			}
		default:
			return Tool{}, invalidf("custom tool format type is not recognized")
		}
		l.note(LossHintField)
	}
	return Tool{
		Name:        name,
		Description: description,
		Parameters:  append(json.RawMessage(nil), customToolSchema...),
		Custom:      true,
	}, nil
}

// decodeResponsesNamespaceTools flattens one namespace tool into the flat
// function vocabulary the shared representation carries. The deterministic
// `namespace__name` alias matches the converter's reversible namespace map, so
// a tools-presence audit cannot reject a real namespaced tool before the Rust
// request operation decides the target spelling.
func decodeResponsesNamespaceTools(item object, l *losses) ([]Tool, error) {
	if len(restOf(item, "type", "name", "description", "tools")) > 0 {
		return nil, unsupportedFieldf("tools", "namespace tool contains an unsupported field")
	}
	namespace, err := item.requiredStr("name", "namespace name")
	if err != nil {
		return nil, err
	}
	if namespace == "" {
		return nil, invalidf("namespace name must be nonempty")
	}
	if _, err := item.str("description", "namespace description"); err != nil {
		return nil, err
	}
	raw, ok := item.get("tools")
	if !ok {
		return nil, nil
	}
	items, err := decodeArray(raw, "namespace tools")
	if err != nil {
		return nil, err
	}
	var tools []Tool
	for _, rawTool := range items {
		entry, err := decodeObject(rawTool, "namespace tool")
		if err != nil {
			return nil, err
		}
		kind, err := entry.requiredStr("type", "namespace tool type")
		if err != nil {
			return nil, err
		}
		if kind == "custom" {
			tool, err := decodeResponsesCustomTool(entry, l)
			if err != nil {
				return nil, err
			}
			overlong := len(namespace)+2+len(tool.Name) > 64
			alias, err := flattenNamespaceToolName(namespace, tool.Name)
			if err != nil {
				return nil, err
			}
			tool.Name = alias
			tool.generatedAlias = overlong
			tools = append(tools, tool)
			continue
		}
		if kind != "function" {
			if strings.HasPrefix(kind, "web_search") {
				return nil, unsupportedFieldf("tools", "web search tools cannot be converted")
			}
			return nil, unsupportedFieldf("tools", "only namespace function and custom tools can be flattened")
		}
		name, err := entry.requiredStr("name", "tool name")
		if err != nil {
			return nil, err
		}
		overlong := len(namespace)+2+len(name) > 64
		alias, err := flattenNamespaceToolName(namespace, name)
		if err != nil {
			return nil, err
		}
		delete(entry, "name")
		entry["name"] = json.RawMessage(strconv.Quote(alias))
		tool, err := decodeToolDefinitionSchema(entry, "parameters", "tool function", "type")
		if err != nil {
			return nil, err
		}
		tool.generatedAlias = overlong
		tools = append(tools, tool)
	}
	return tools, nil
}

// rejectFlatTargetToolCollision keeps a flat target's single tool name slot
// unambiguous when a Responses namespace child was shortened to a generated
// alias that matches another declared tool. Unshortened namespace aliases and
// ordinary duplicates keep their previous Go conversion behavior. Native
// Responses passthrough never takes this boundary.
func rejectFlatTargetToolCollision(from, to ID, tools []Tool) error {
	if from != OpenAIResponses || to == OpenAIResponses {
		return nil
	}
	hasGenerated := false
	for i := range tools {
		if tools[i].generatedAlias {
			hasGenerated = true
			break
		}
	}
	if !hasGenerated {
		return nil
	}
	seen := make(map[string]bool, len(tools))
	for _, tool := range tools {
		generated, duplicate := seen[tool.Name]
		if !duplicate {
			seen[tool.Name] = tool.generatedAlias
			continue
		}
		if generated || tool.generatedAlias {
			return unsupportedFieldf("tools", "namespace functions collide with an existing tool name")
		}
	}
	return nil
}

// longOrdinaryToolName reports whether one Messages tool name exceeds the
// 64-byte flat target vocabulary while staying inside the admitted 128-byte
// source bound and the shared ASCII function-name vocabulary. Every other
// name is left unchanged.
func longOrdinaryToolName(name string) bool {
	if len(name) <= 64 || len(name) > 128 {
		return false
	}
	for i := 0; i < len(name); i++ {
		b := name[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-') {
			return false
		}
	}
	return true
}

// shortenOrdinaryToolName returns the deterministic 64-byte alias for one
// long ordinary Messages function name. Names outside that feature are
// returned unchanged so existing validation and output stay exactly as
// before.
//
// The alias is the first 46 bytes of the original name, then "__", then the
// first 16 lowercase hex digits of SHA-256 over the ASCII NUL-prefixed name.
// That is the empty-namespace framing of flattenNamespaceToolName's overlong
// form, with the joined prefix taken from the original name alone.
func shortenOrdinaryToolName(name string) (string, bool) {
	if !longOrdinaryToolName(name) {
		return name, false
	}
	digest := sha256.Sum256([]byte("\x00" + name))
	return name[:46] + "__" + hex.EncodeToString(digest[:8]), true
}

// flattenNamespaceToolName mirrors the Rust namespace map's deterministic flat
// alias. Both components must stay within their own 64-byte function-name
// vocabulary. A joined `namespace__name` alias that fits the common 64-byte
// bound is returned byte for byte. An overlong joined alias takes the first 46
// bytes of `namespace + "__" + name`, then `__` and the first 16 lowercase hex
// digits of SHA-256 over the ASCII `namespace + NUL + name`; the hash suffix
// keeps pairs that share the same 46-byte prefix distinct.
func flattenNamespaceToolName(namespace, name string) (string, error) {
	valid := func(component string) bool {
		if component == "" || len(component) > 64 {
			return false
		}
		for i := 0; i < len(component); i++ {
			b := component[i]
			if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-') {
				return false
			}
		}
		return true
	}
	if !valid(namespace) || !valid(name) {
		return "", invalidf("namespaced function name cannot be represented")
	}
	alias := namespace + "__" + name
	if len(alias) <= 64 {
		return alias, nil
	}
	digest := sha256.Sum256([]byte(namespace + "\x00" + name))
	return alias[:46] + "__" + hex.EncodeToString(digest[:8]), nil
}

func decodeResponsesToolChoice(raw json.RawMessage) (*ToolChoice, error) {
	if firstByte(raw) == '"' {
		mode, err := decodeString(raw, "tool_choice")
		if err != nil {
			return nil, err
		}
		switch mode {
		case ToolChoiceAuto, ToolChoiceNone, ToolChoiceRequired:
			return &ToolChoice{Mode: mode}, nil
		}
		return nil, invalidf("tool_choice is not recognized")
	}
	choice, err := decodeObject(raw, "tool_choice")
	if err != nil {
		return nil, err
	}
	if len(restOf(choice, "type", "name", "namespace")) > 0 {
		return nil, unsupportedf("tool_choice contains an unsupported field")
	}
	kind, err := choice.requiredStr("type", "tool_choice type")
	if err != nil {
		return nil, err
	}
	if kind != "function" {
		return nil, unsupportedf("only a named function tool_choice can be converted")
	}
	name, err := choice.requiredStr("name", "tool_choice name")
	if err != nil {
		return nil, err
	}
	if namespace, err := choice.str("namespace", "tool_choice namespace"); err != nil {
		return nil, err
	} else if namespace != "" {
		name, err = flattenNamespaceToolName(namespace, name)
		if err != nil {
			return nil, err
		}
	}
	return &ToolChoice{Mode: ToolChoiceTool, Name: name}, nil
}

func (responsesCodec) encodeRequest(req *Request, ctx *requestContext) ([]byte, error) {
	dropForeignRequestThinking(req, OpenAIResponses, ctx.losses)
	if err := ensureRequestSignatures(OpenAIResponses, req); err != nil {
		return nil, err
	}
	l := ctx.losses
	var input []any
	for _, m := range req.Messages {
		var err error
		switch m.Role {
		case RoleUser:
			input, err = responsesUserItems(input, m.Parts)
		case RoleSystem:
			input, err = responsesSystemItems(input, m.Parts)
		default:
			input, err = responsesAssistantItems(input, m.Parts, l)
		}
		if err != nil {
			return nil, err
		}
	}
	out := obj().set("model", req.Model)
	if len(req.System) > 0 {
		for _, p := range req.System {
			if p.Kind != PartText {
				return nil, unsupportedf("system content cannot be represented")
			}
		}
		out.set("instructions", textOf(req.System, "\n\n"))
	}
	out.set("input", input)
	if len(req.Tools) > 0 {
		for _, t := range req.Tools {
			if t.Custom {
				return nil, unsupportedf("Responses custom tools cannot be re-emitted on a Responses target")
			}
		}
		out.set("tools", openAITools(req.Tools, false))
	}
	if req.ToolChoice != nil {
		out.set("tool_choice", openAIToolChoice(*req.ToolChoice, false))
	}
	if req.ParallelToolCalls != nil {
		out.set("parallel_tool_calls", *req.ParallelToolCalls)
	}
	if req.MaxTokens != nil {
		out.set("max_output_tokens", *req.MaxTokens)
	}
	setNumber(out, "temperature", req.Temperature)
	setNumber(out, "top_p", req.TopP)
	if len(req.Stop) > 0 {
		if err := l.add(LossStop); err != nil {
			return nil, err
		}
	}
	if req.TopK != nil || req.Seed != nil || req.PresencePenalty != "" || req.FrequencyPenalty != "" {
		if err := l.add(LossSampling); err != nil {
			return nil, err
		}
	}
	if req.Reasoning != nil || req.ReasoningSummary != nil {
		reasoning := obj()
		if r := req.Reasoning; r != nil {
			switch {
			case r.Disabled || r.Effort == "none":
				reasoning.set("effort", "none")
			case r.BudgetTokens != nil:
				return nil, unsupportedf("reasoning budget has no exact Responses spelling")
			case r.Effort != "":
				if !responsesEfforts[r.Effort] && !(ctx.opts.AllowMaxEffort && r.Effort == "max") {
					return nil, unsupportedf("reasoning effort has no exact Responses spelling")
				}
				reasoning.set("effort", r.Effort)
			case req.ReasoningSummary == nil:
				return nil, unsupportedf("Responses cannot express thinking without a level")
			}
		}
		if req.ReasoningSummary != nil {
			reasoning.set("summary", *req.ReasoningSummary)
		}
		out.set("reasoning", reasoning)
	}
	text := obj()
	if req.ResponseFormat != nil {
		text.set("format", responsesFormat(*req.ResponseFormat))
	}
	if req.Verbosity != nil {
		text.set("verbosity", *req.Verbosity)
	}
	if len(text.keys) > 0 {
		out.set("text", text)
	}
	if req.PromptCacheKey != nil {
		out.set("prompt_cache_key", *req.PromptCacheKey)
	}
	if req.SafetyIdentifier != nil {
		out.set("safety_identifier", *req.SafetyIdentifier)
	}
	if req.User != nil {
		out.set("user", *req.User)
	}
	if req.Metadata != nil {
		out.set("metadata", req.Metadata)
	}
	if req.ClientMetadata != nil {
		out.set("client_metadata", req.ClientMetadata)
	}
	if req.ServiceTier != nil {
		out.set("service_tier", *req.ServiceTier)
	}
	if req.IncludeEncrypted {
		out.set("include", []string{"reasoning.encrypted_content"})
	}
	out.set("stream", req.Stream)
	if req.Store != nil {
		out.set("store", *req.Store)
	} else {
		out.set("store", false)
	}
	return marshal(out)
}

func responsesSystemItems(input []any, parts []Part) ([]any, error) {
	var content []any
	for _, p := range parts {
		if p.Kind != PartText {
			return nil, unsupportedf("system content cannot be represented")
		}
		content = append(content, obj().set("type", "input_text").set("text", p.Text))
	}
	if len(content) == 0 {
		return input, nil
	}
	return append(input, obj().set("type", "message").set("role", "system").set("content", content)), nil
}

func responsesUserItems(input []any, parts []Part) ([]any, error) {
	var content []any
	flush := func() {
		if len(content) > 0 {
			input = append(input, obj().set("type", "message").set("role", "user").set("content", content))
			content = nil
		}
	}
	for _, p := range parts {
		switch p.Kind {
		case PartText:
			content = append(content, obj().set("type", "input_text").set("text", p.Text))
		case PartImage:
			item, err := responsesImageItem(p)
			if err != nil {
				return nil, err
			}
			content = append(content, item)
		case PartDocument:
			if p.Document != nil && p.Document.URL == "" && p.Document.Context != "" {
				content = append(content, obj().set("type", "input_text").set("text", p.Document.Context))
			}
			item, err := responsesDocumentItem(p)
			if err != nil {
				return nil, err
			}
			content = append(content, item)
		case PartToolResult:
			for _, c := range p.Content {
				if c.Kind != PartText {
					return nil, unsupportedf("tool result content cannot be represented")
				}
			}
			flush()
			input = append(input, obj().set("type", "function_call_output").
				set("call_id", toolCallID(p.CallID)).set("output", textOf(p.Content, "\n")))
		default:
			return nil, unsupportedf("user content cannot be represented")
		}
	}
	flush()
	return input, nil
}

// responsesDocumentItem writes one user input_file. Inline bytes are wrapped
// back into a data URL; text/plain raw text is re-encoded because the wire form
// is always base64. An ordinary URL keeps its original string. Responses has no
// title or context: a title names the file, while context was written as a
// preceding input_text part. Citations are dropped on this target.
func responsesDocumentItem(p Part) (*ordered, error) {
	if err := validateResponsesDocumentPart(p); err != nil {
		return nil, err
	}
	d := p.Document
	item := obj().set("type", "input_file")
	if d.URL != "" {
		item.set("file_url", d.URL)
	} else if d.MediaType == documentText {
		item.set("file_data", "data:"+d.MediaType+";base64,"+base64.StdEncoding.EncodeToString([]byte(d.Data)))
	} else {
		item.set("file_data", "data:"+d.MediaType+";base64,"+d.Data)
	}
	if filename := responseDocumentFilename(d); filename != "" {
		item.set("filename", filename)
	}
	if d.Detail != "" {
		item.set("detail", d.Detail)
	}
	return item, nil
}

// responseDocumentFilename maps an explicit filename or a Messages title to the
// optional Responses filename. A PDF title gains .pdf like the Chat rule.
func responseDocumentFilename(d *DocumentInput) string {
	if d.Filename != "" {
		return d.Filename
	}
	if d.Title == "" {
		return ""
	}
	if d.MediaType == documentPDF && !strings.HasSuffix(strings.ToLower(d.Title), ".pdf") {
		return d.Title + ".pdf"
	}
	return d.Title
}

// validateResponsesDocumentPart keeps the Responses field vocabulary and the
// shared source/allowlist rules together before a document leaves this codec.
// A URL keeps the old metadata guard; inline PDF and plain-text documents may
// drop citations while a title names the file and context becomes a preceding
// text part.
func validateResponsesDocumentPart(p Part) error {
	if err := ValidateDocumentPart(p); err != nil {
		return err
	}
	d := p.Document
	if d.URL != "" {
		if d.Title != "" || d.Context != "" || d.CitationsEnabled != nil {
			return unsupportedf("document metadata cannot be represented")
		}
	}
	return validateResponsesDocumentInput(*d)
}

// responsesImageItem writes one user input_image. Inline data is wrapped back
// into a data URL byte for byte; an ordinary URL keeps its original string.
func responsesImageItem(p Part) (*ordered, error) {
	if err := ValidateImagePart(p); err != nil {
		return nil, err
	}
	var imageURL string
	switch {
	case p.URL != "":
		imageURL = p.URL
	case p.Data != "":
		imageURL = "data:" + p.MediaType + ";base64," + p.Data
	default:
		return nil, invalidf("image part has no source")
	}
	item := obj().set("type", "input_image").set("image_url", imageURL)
	switch p.Detail {
	case "":
	case "auto", "low", "high":
		item.set("detail", p.Detail)
	default:
		return nil, invalidf("image detail is not recognized")
	}
	return item, nil
}

func responsesAssistantItems(input []any, parts []Part, l *losses) ([]any, error) {
	var content []any
	var itemID, phase string
	var hasPhase, phaseNull bool
	flush := func() {
		if len(content) > 0 {
			item := obj().set("type", "message").set("role", "assistant")
			if itemID != "" {
				item.set("id", itemID)
			}
			if hasPhase {
				setMessagePhase(item, phase, phaseNull)
			}
			input = append(input, item.set("content", content))
			content = nil
		}
	}
	for _, p := range parts {
		switch p.Kind {
		case PartText:
			if len(content) > 0 && (itemID != p.ID || hasPhase != p.HasPhase || phase != p.Phase || phaseNull != p.PhaseNull) {
				flush()
			}
			itemID, phase, hasPhase, phaseNull = p.ID, p.Phase, p.HasPhase, p.PhaseNull
			content = append(content, obj().set("type", "output_text").set("text", p.Text))
		case PartThinking:
			if p.Origin == OpenAIResponses && p.Opaque != "" {
				if p.Signature != "" {
					return nil, unsupportedf("signed thinking cannot be converted")
				}
				flush()
				item := obj().set("type", "reasoning")
				if p.ID != "" {
					item.set("id", p.ID)
				}
				summary := []any{}
				if p.Text != "" {
					summary = append(summary, obj().set("type", "summary_text").set("text", p.Text))
				}
				item.set("summary", summary).set("encrypted_content", p.Opaque)
				input = append(input, item)
				continue
			}
			if p.Signature != "" || p.Opaque != "" {
				// A same-origin Responses reasoning item keeps its sealed
				// payload; any foreign signature was removed before the guard.
				return nil, unsupportedf("signed thinking cannot be converted")
			}
			if p.Text != "" {
				// Another protocol's historical reasoning text has no Responses
				// item shape without sealed content.
				l.note(LossThinking)
			}
		case PartToolCall:
			flush()
			input = append(input, obj().set("type", "function_call").
				set("call_id", toolCallID(p.ID)).set("name", p.Name).
				set("arguments", responsesArgumentText(p)))
		default:
			return nil, unsupportedf("assistant content cannot be represented")
		}
	}
	flush()
	return input, nil
}

func responsesArgumentText(p Part) string {
	if p.ArgsText != "" || p.Args == nil {
		return p.ArgsText
	}
	return string(p.Args)
}

func responsesFormat(f ResponseFormat) *ordered {
	out := obj().set("type", f.Type)
	if f.Type == FormatJSONSchema {
		out.set("name", schemaName(f))
		if f.Description != "" {
			out.set("description", f.Description)
		}
		if f.Schema != nil {
			out.set("schema", f.Schema)
		}
		if f.Strict != nil {
			out.set("strict", *f.Strict)
		}
	}
	return out
}

func (responsesCodec) decodeResponse(body []byte, l *losses) (*Response, error) {
	top, err := decodeObject(body, "response")
	if err != nil {
		return nil, err
	}
	if _, failed := top.get("error"); failed {
		return nil, errorf(CodeUpstreamFailed, "upstream reported an error")
	}
	// Unknown response-envelope members are ignored: the official API adds
	// response members compatibly. status, error, output and usage stay strict.
	resp := &Response{}
	if resp.InputTransformations, err = responsesInputTransformations(top); err != nil {
		return nil, err
	}
	if object, err := top.str("object", "response object"); err != nil {
		return nil, err
	} else if object != "" && object != "response" {
		return nil, invalidf("response object is not recognized")
	}
	if resp.ID, err = top.str("id", "response id"); err != nil {
		return nil, err
	}
	if resp.Model, err = top.str("model", "response model"); err != nil {
		return nil, err
	}
	status, err := top.requiredStr("status", "response status")
	if err != nil {
		return nil, err
	}
	refusal := false
	if raw, ok := top.get("output"); ok {
		items, err := decodeArray(raw, "output")
		if err != nil {
			return nil, err
		}
		for _, rawItem := range items {
			parts, refused, err := decodeResponsesOutputItem(rawItem)
			if err != nil {
				return nil, err
			}
			refusal = refusal || refused
			resp.Parts = append(resp.Parts, parts...)
		}
	}
	if resp.Finish, err = responsesFinish(status, top, hasKind(resp.Parts, PartToolCall), refusal); err != nil {
		return nil, err
	}
	observation := ReadUsage(OpenAIResponses, body)
	if observation.Invalid {
		l.note(LossInvalidUsage)
	}
	resp.Usage = observation.Usage
	return resp, nil
}

func decodeResponsesOutputItem(raw json.RawMessage) ([]Part, bool, error) {
	item, err := decodeObject(raw, "output item")
	if err != nil {
		return nil, false, err
	}
	kind, err := item.requiredStr("type", "output item type")
	if err != nil {
		return nil, false, err
	}
	switch kind {
	case "message":
		if err := responsesCheckMessageItemFields(item); err != nil {
			return nil, false, err
		}
		phase, hasPhase, phaseNull, err := decodeResponsesMessagePhase(item)
		if err != nil {
			return nil, false, err
		}
		rawContent, ok := item.get("content")
		if !ok {
			return nil, false, nil
		}
		entries, err := decodeArray(rawContent, "message content")
		if err != nil {
			return nil, false, err
		}
		var parts []Part
		refused := false
		for _, rawEntry := range entries {
			entry, err := decodeObject(rawEntry, "message content part")
			if err != nil {
				return nil, false, err
			}
			entryKind, err := entry.requiredStr("type", "content part type")
			if err != nil {
				return nil, false, err
			}
			switch entryKind {
			case "output_text", "text":
				if len(restOf(entry, "type", "text", "annotations", "logprobs")) > 0 {
					return nil, false, unsupportedf("content part contains an unsupported field")
				}
				if rawAnnotations, ok := entry.get("annotations"); ok && !emptyArray(rawAnnotations) {
					return nil, false, unsupportedf("content citations cannot be converted")
				}
				if rawLogprobs, ok := entry["logprobs"]; ok && !emptyOrNullArray(rawLogprobs) {
					return nil, false, unsupportedf("content logprobs cannot be converted")
				}
				text, err := entry.requiredStr("text", "output_text text")
				if err != nil {
					return nil, false, err
				}
				parts = append(parts, Part{Kind: PartText, Text: text, Phase: phase, HasPhase: hasPhase, PhaseNull: phaseNull})
			case "refusal":
				if len(restOf(entry, "type", "refusal")) > 0 {
					return nil, false, unsupportedf("content part contains an unsupported field")
				}
				text, err := entry.requiredStr("refusal", "refusal text")
				if err != nil {
					return nil, false, err
				}
				refused = true
				parts = append(parts, Part{Kind: PartText, Text: text, Phase: phase, HasPhase: hasPhase, PhaseNull: phaseNull})
			default:
				return nil, false, unsupportedf("output content cannot be converted")
			}
		}
		return parts, refused, nil
	case "function_call":
		if err := responsesCheckCallItemFields(item); err != nil {
			return nil, false, err
		}
		callID, err := item.requiredStr("call_id", "function_call call_id")
		if err != nil {
			return nil, false, err
		}
		name, err := item.requiredStr("name", "function_call name")
		if err != nil {
			return nil, false, err
		}
		namespace, err := optionalNamespace(item, "function_call namespace")
		if err != nil {
			return nil, false, err
		}
		argText, err := item.str("arguments", "function_call arguments")
		if err != nil {
			return nil, false, err
		}
		part := responsesCallPart(callID, name, argText)
		part.Namespace = namespace
		return []Part{part}, false, nil
	case "reasoning":
		part, err := decodeResponsesReasoningItem(item)
		if err != nil {
			return nil, false, err
		}
		return []Part{part}, false, nil
	}
	return nil, false, unsupportedf("output item type is not supported")
}

func emptyArray(raw json.RawMessage) bool {
	items, err := decodeArray(raw, "array")
	return err == nil && len(items) == 0
}

func emptyOrNullArray(raw json.RawMessage) bool {
	return isNull(raw) || emptyArray(raw)
}

// responsesInputTransformations reports why an upstream dropped replayed
// reasoning. Only the finite reason vocabulary reaches the result; the rest of
// each transformation is server bookkeeping and is not retained.
func responsesInputTransformations(top object) ([]string, error) {
	raw, ok := top.get("input_transformations")
	if !ok {
		return nil, nil
	}
	entries, err := decodeArray(raw, "input_transformations")
	if err != nil {
		return nil, err
	}
	var reasons []string
	for _, rawEntry := range entries {
		entry, err := decodeObject(rawEntry, "input transformation")
		if err != nil {
			return nil, err
		}
		reason, err := entry.str("reason", "input transformation reason")
		if err != nil {
			return nil, err
		}
		if reason == "" {
			continue
		}
		if !responsesTransformationReasons[reason] {
			reason = "unknown"
		}
		reasons = append(reasons, reason)
	}
	return reasons, nil
}

func responsesFinish(status string, top object, toolCalls, refusal bool) (Finish, error) {
	switch status {
	case "completed":
		switch {
		case toolCalls:
			return FinishToolCalls, nil
		case refusal:
			return FinishRefusal, nil
		}
		return FinishStop, nil
	case "incomplete":
		reason := ""
		if raw, ok := top.get("incomplete_details"); ok {
			details, err := decodeObject(raw, "incomplete_details")
			if err != nil {
				return "", err
			}
			if len(restOf(details, "reason")) > 0 {
				return "", unsupportedf("incomplete details contain an unsupported field")
			}
			if reason, err = details.str("reason", "incomplete reason"); err != nil {
				return "", err
			}
		}
		switch reason {
		case "max_output_tokens":
			return FinishLength, nil
		case "content_filter":
			return FinishContentFilter, nil
		}
		return "", errorf(CodeUnmappedFinish, "incomplete reason is not recognized")
	case "failed":
		return "", errorf(CodeUpstreamFailed, "upstream response failed")
	}
	return "", errorf(CodeUpstreamFailed, "upstream response is not complete")
}

func (responsesCodec) encodeResponse(resp *Response, l *losses) ([]byte, error) {
	if err := ensureResponseSignatures(OpenAIResponses, resp); err != nil {
		return nil, err
	}
	var output []any
	var text []Part
	flush := func() {
		if len(text) == 0 {
			return
		}
		var content []any
		for _, p := range text {
			if resp.Finish == FinishRefusal {
				content = append(content, obj().set("type", "refusal").set("refusal", p.Text))
			} else {
				content = append(content, obj().set("type", "output_text").set("text", p.Text).set("annotations", []any{}))
			}
		}
		item := obj().set("type", "message").set("id", newID("msg_")).
			set("status", "completed").set("role", "assistant")
		if text[0].HasPhase {
			setMessagePhase(item, text[0].Phase, text[0].PhaseNull)
		}
		output = append(output, item.set("content", content))
		text = nil
	}
	for _, p := range resp.Parts {
		switch p.Kind {
		case PartText:
			if len(text) > 0 && (text[0].HasPhase != p.HasPhase || text[0].Phase != p.Phase || text[0].PhaseNull != p.PhaseNull) {
				flush()
			}
			text = append(text, p)
		case PartThinking:
			flush()
			item, err := responsesReasoningOutput(p, l)
			if err != nil {
				return nil, err
			}
			if item != nil {
				output = append(output, item)
			}
		case PartToolCall:
			flush()
			if p.Custom {
				input, err := responsesCustomInput(responsesArgumentText(p))
				if err != nil {
					return nil, err
				}
				output = append(output, responsesCustomItem(newID("ctc_"), toolCallID(p.ID), p.Name, p.Namespace, input, "completed"))
				continue
			}
			output = append(output, responsesCallItem(newID("fc_"), toolCallID(p.ID), p.Name, p.Namespace, responsesArgumentText(p), "completed"))
		default:
			return nil, unsupportedf("response content cannot be represented")
		}
	}
	flush()
	if output == nil {
		output = []any{}
	}
	out := responsesEnvelope(newID("resp_"), resp.Model, now().Unix(), resp.Finish, output, resp.Usage)
	return marshal(out)
}

// responsesReasoningOutput presents thinking as a reasoning item. Sealed
// reasoning is replayed only to Responses itself; a foreign signature or
// sealed block is an error, never stripped into a plain answer.
func responsesReasoningOutput(p Part, l *losses) (*ordered, error) {
	if p.Signature != "" {
		return nil, unsupportedf("thinking signatures cannot be represented in Responses")
	}
	if p.Opaque != "" {
		if p.Origin != OpenAIResponses {
			return nil, unsupportedf("sealed reasoning cannot be converted")
		}
	} else if p.Origin != OpenAIResponses {
		if p.Text != "" {
			if err := l.add(LossThinking); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	if p.Text == "" && p.Opaque == "" {
		return nil, nil
	}
	id := p.ID
	if id == "" {
		id = newID("rs_")
	}
	summary := []any{}
	if p.Text != "" {
		summary = append(summary, obj().set("type", "summary_text").set("text", p.Text))
	}
	item := obj().set("type", "reasoning").set("id", id).set("summary", summary)
	if p.Opaque != "" {
		item.set("encrypted_content", p.Opaque)
	}
	return item, nil
}

func responsesCallItem(itemID, callID, name, namespace, args, status string) *ordered {
	item := obj().set("type", "function_call").set("id", itemID).set("call_id", callID).
		set("name", name)
	if namespace != "" {
		item.set("namespace", namespace)
	}
	return item.set("arguments", args).set("status", status)
}

func responsesStatus(f Finish) (string, string) {
	switch f {
	case FinishLength:
		return "incomplete", "max_output_tokens"
	case FinishContentFilter:
		return "incomplete", "content_filter"
	}
	return "completed", ""
}

func responsesEnvelope(id, model string, created int64, finish Finish, output []any, u Usage) *ordered {
	status, reason := responsesStatus(finish)
	out := obj().set("id", id).set("object", "response").set("created_at", created).
		set("status", status).set("model", model).set("output", output)
	if u.Known() {
		out.set("usage", responsesUsage(u))
	}
	if reason != "" {
		out.set("incomplete_details", obj().set("reason", reason))
	} else {
		out.set("incomplete_details", nil)
	}
	return out.set("error", nil)
}

func responsesUsage(u Usage) *ordered {
	out := obj()
	if u.InputTokens != nil {
		out.set("input_tokens", *u.InputTokens)
	}
	if u.CachedTokens != nil {
		out.set("input_tokens_details", obj().set("cached_tokens", *u.CachedTokens))
	}
	if u.OutputTokens != nil {
		out.set("output_tokens", *u.OutputTokens)
	}
	if u.ReasoningTokens != nil {
		out.set("output_tokens_details", obj().set("reasoning_tokens", *u.ReasoningTokens))
	}
	if u.InputTokens != nil && u.OutputTokens != nil {
		if total, ok := addMax(*u.InputTokens, *u.OutputTokens); ok {
			out.set("total_tokens", total)
		}
	}
	return out
}

func (responsesCodec) encodeError(_ int, info ErrorInfo) []byte { return openAIError(info) }
