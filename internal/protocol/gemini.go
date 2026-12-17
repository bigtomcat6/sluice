package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
)

// geminiCodec is Google Gemini generateContent. Its model and streaming mode
// travel in the URL path, so a decoded request takes both from the options.
type geminiCodec struct{}

// geminiEfforts is the verified thinkingLevel vocabulary. A value outside it
// has no exact Gemini spelling and is refused instead of approximated.
var geminiEfforts = map[string]bool{
	"low": true, "medium": true, "high": true,
}

func (geminiCodec) decodeRequest(body []byte, ctx *requestContext) (*Request, error) {
	top, err := decodeObject(body, "request")
	if err != nil {
		return nil, err
	}
	return decodeGeminiRequest(top, ctx.opts.Model, ctx.opts.Stream, ctx.losses)
}

func decodeGeminiRequest(top object, model string, stream bool, l *losses) (*Request, error) {
	f := newFields(top)
	req := &Request{Model: model, Stream: stream}
	for _, key := range []string{"model", "stream", "cachedContent"} {
		if _, ok := f.takePresent(key); ok {
			return nil, unsupportedf("Gemini request carries unsupported state")
		}
	}
	rawContents, ok := f.take("contents")
	if !ok {
		return nil, invalidf("contents is required")
	}
	contents, err := decodeArray(rawContents, "contents")
	if err != nil {
		return nil, err
	}
	for _, raw := range contents {
		content, err := decodeObject(raw, "content")
		if err != nil {
			return nil, err
		}
		if len(restOf(content, "role", "parts")) > 0 {
			return nil, unsupportedf("content contains an unsupported field")
		}
		role, err := content.str("role", "content role")
		if err != nil {
			return nil, err
		}
		boundary := geminiOutputBoundary
		if role == "user" || role == "" {
			boundary = geminiRequestBoundary
		}
		parts, err := decodeGeminiParts(content, l, boundary)
		if err != nil {
			return nil, err
		}
		if len(parts) == 0 {
			continue
		}
		switch role {
		case "model":
			req.Messages = appendAssistantParts(req.Messages, parts...)
		case "user", "":
			req.Messages = append(req.Messages, Message{Role: RoleUser, Parts: parts})
		default:
			return nil, invalidf("content role is not recognized")
		}
	}
	if len(req.Messages) == 0 {
		return nil, invalidf("contents must contain a conversation turn")
	}
	if raw, ok := f.take("systemInstruction"); ok {
		system, err := decodeObject(raw, "systemInstruction")
		if err != nil {
			return nil, err
		}
		if len(restOf(system, "parts")) > 0 {
			return nil, unsupportedf("systemInstruction contains an unsupported field")
		}
		parts, err := decodeGeminiParts(system, l, geminiOutputBoundary)
		if err != nil {
			return nil, err
		}
		for _, p := range parts {
			if p.Kind != PartText || p.Signature != "" || p.Opaque != "" {
				return nil, invalidf("systemInstruction must be text")
			}
			req.System = append(req.System, Part{Kind: PartText, Text: p.Text})
		}
	}
	if raw, ok := f.take("tools"); ok {
		if req.Tools, err = decodeGeminiTools(raw); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.take("toolConfig"); ok {
		if req.ToolChoice, err = decodeGeminiToolConfig(raw, l); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.take("generationConfig"); ok {
		if err := decodeGeminiGeneration(raw, req, l); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.take("safetySettings"); ok {
		settings, err := decodeArray(raw, "safetySettings")
		if err != nil {
			return nil, err
		}
		if len(settings) > 0 {
			return nil, unsupportedf("safety settings cannot be converted")
		}
	}
	if keys := f.rest(); len(keys) > 0 {
		return nil, unsupportedf("request contains an unsupported field")
	}
	if err := assignToolCallIDs(req.Messages); err != nil {
		return nil, err
	}
	return req, nil
}

// geminiPartBoundary marks whether a parts array is request input or response
// output. The wire shape is shared, but this release admits inline images only
// in user request content; model history, system instructions, responses and
// streams stay closed.
type geminiPartBoundary uint8

const (
	geminiRequestBoundary geminiPartBoundary = iota
	geminiOutputBoundary
)

func decodeGeminiParts(content object, l *losses, boundary geminiPartBoundary) ([]Part, error) {
	raw, ok := content.get("parts")
	if !ok {
		return nil, nil
	}
	items, err := decodeArray(raw, "parts")
	if err != nil {
		return nil, err
	}
	var parts []Part
	for _, rawPart := range items {
		part, keep, err := decodeGeminiPart(rawPart, l, boundary)
		if err != nil {
			return nil, err
		}
		if keep {
			parts = append(parts, part)
		}
	}
	return parts, nil
}

func decodeGeminiPart(raw json.RawMessage, l *losses, boundary geminiPartBoundary) (Part, bool, error) {
	p, err := decodeObject(raw, "part")
	if err != nil {
		return Part{}, false, err
	}
	return decodeGeminiPartObject(p, l, nil, boundary)
}

func decodeGeminiPartObject(p object, l *losses, native *GeminiPart, boundary geminiPartBoundary) (Part, bool, error) {
	sig, err := p.str("thoughtSignature", "thoughtSignature")
	if err != nil {
		return Part{}, false, err
	}
	thought, err := p.optBool("thought", "thought")
	if err != nil {
		return Part{}, false, err
	}
	if rawText, ok := p.get("text"); ok {
		if len(restOf(p, "text", "thought", "thoughtSignature")) > 0 {
			return Part{}, false, unsupportedf("part contains an unsupported field")
		}
		text, err := decodeString(rawText, "text")
		if err != nil {
			return Part{}, false, err
		}
		if thought != nil && *thought {
			return Part{Kind: PartThinking, Text: text, Signature: sig, Origin: Gemini}, true, nil
		}
		origin := ID("")
		if sig != "" {
			origin = Gemini
		}
		return Part{Kind: PartText, Text: text, Signature: sig, Origin: origin}, true, nil
	}
	if rawCall, ok := p.get("functionCall"); ok {
		if len(restOf(p, "functionCall", "thoughtSignature")) > 0 {
			return Part{}, false, unsupportedf("part contains an unsupported field")
		}
		call, err := decodeObject(rawCall, "functionCall")
		if err != nil {
			return Part{}, false, err
		}
		if native != nil {
			native.HasID, native.HasArgs = call.has("id"), call.has("args")
			for _, key := range []string{"id", "args"} {
				if value, ok := call[key]; ok && isNull(value) {
					return Part{}, false, unsupportedf("native call null fields cannot be preserved")
				}
			}
		}
		if len(restOf(call, "id", "name", "args")) > 0 {
			return Part{}, false, unsupportedf("functionCall contains an unsupported field")
		}
		id, err := call.str("id", "functionCall id")
		if err != nil {
			return Part{}, false, err
		}
		name, err := call.requiredStr("name", "functionCall name")
		if err != nil {
			return Part{}, false, err
		}
		args := json.RawMessage(`{}`)
		if rawArgs, ok := call.get("args"); ok {
			if firstByte(rawArgs) != '{' {
				return Part{}, false, invalidf("functionCall args must be an object")
			}
			args = rawArgs
		}
		origin := ID("")
		if sig != "" {
			origin = Gemini
		}
		return Part{Kind: PartToolCall, ID: id, Name: name, Args: args, Signature: sig, Origin: origin}, true, nil
	}
	if rawResult, ok := p.get("functionResponse"); ok {
		if len(restOf(p, "functionResponse", "thoughtSignature")) > 0 {
			return Part{}, false, unsupportedf("part contains an unsupported field")
		}
		result, err := decodeObject(rawResult, "functionResponse")
		if err != nil {
			return Part{}, false, err
		}
		if len(restOf(result, "id", "name", "response")) > 0 {
			return Part{}, false, unsupportedf("functionResponse contains an unsupported field")
		}
		id, err := result.str("id", "functionResponse id")
		if err != nil {
			return Part{}, false, err
		}
		name, err := result.requiredStr("name", "functionResponse name")
		if err != nil {
			return Part{}, false, err
		}
		part := Part{Kind: PartToolResult, CallID: id, Name: name}
		if rawResponse, ok := result.get("response"); ok {
			text, isError, err := geminiResponseText(rawResponse)
			if err != nil {
				return Part{}, false, err
			}
			part.Content, part.IsError = []Part{{Kind: PartText, Text: text}}, isError
		}
		return part, true, nil
	}
	if _, ok := p["inlineData"]; ok {
		if boundary != geminiRequestBoundary {
			return Part{}, false, unsupportedf("inline media is only accepted in user content")
		}
		if len(restOf(p, "inlineData", "videoMetadata")) > 0 {
			return Part{}, false, unsupportedf("part contains an unsupported field")
		}
		rawInline, present := p.get("inlineData")
		if !present {
			return Part{}, false, unsupportedf("inlineData cannot be null")
		}
		inline, err := decodeObject(rawInline, "inlineData")
		if err != nil {
			return Part{}, false, err
		}
		if len(restOf(inline, "mimeType", "data")) > 0 {
			return Part{}, false, unsupportedf("inlineData contains an unsupported field")
		}
		mediaType, err := inline.requiredStr("mimeType", "inlineData mimeType")
		if err != nil {
			return Part{}, false, err
		}
		data, err := inline.requiredStr("data", "inlineData data")
		if err != nil {
			return Part{}, false, err
		}
		switch mediaType {
		case documentPDF:
			if p.has("videoMetadata") {
				return Part{}, false, unsupportedf("video metadata requires inline video")
			}
			part := Part{Kind: PartDocument, Document: &DocumentInput{MediaType: mediaType, Data: data}}
			if err := ValidateDocumentPart(part); err != nil {
				return Part{}, false, err
			}
			return part, true, nil
		case audioWAV, audioMP3, audioMPEG:
			if p.has("videoMetadata") {
				return Part{}, false, unsupportedf("video metadata requires inline video")
			}
			part := Part{Kind: PartAudio, Audio: &AudioInput{MediaType: mediaType, Data: data}}
			if err := ValidateAudioPart(part); err != nil {
				return Part{}, false, err
			}
			return part, true, nil
		case videoMP4:
			video, err := geminiVideoInput(p, mediaType, data)
			if err != nil {
				return Part{}, false, err
			}
			return Part{Kind: PartVideo, Video: &video}, true, nil
		}
		if p.has("videoMetadata") {
			return Part{}, false, unsupportedf("video metadata requires inline video")
		}
		if strings.HasPrefix(mediaType, "audio/") {
			return Part{}, false, unsupportedf("audio media type is not supported")
		}
		if strings.HasPrefix(mediaType, "video/") {
			return Part{}, false, unsupportedf("video media type is not supported")
		}
		// The broader cross-protocol GIF and image/jpg tolerance does not
		// extend to Gemini's documented inline image set.
		if mediaType == imageGIF || mediaType == "image/jpg" {
			return Part{}, false, unsupportedf("image media type is not supported")
		}
		part := Part{Kind: PartImage, MediaType: mediaType, Data: data}
		if err := ValidateImagePart(part); err != nil {
			return Part{}, false, err
		}
		return part, true, nil
	}
	for _, key := range []string{"fileData", "executableCode", "codeExecutionResult", "media_resolution"} {
		if p.has(key) {
			return Part{}, false, unsupportedf("multimodal or server tool content cannot be converted")
		}
	}
	if sig != "" {
		return Part{Kind: PartText, Signature: sig, Origin: Gemini}, true, nil
	}
	return Part{}, false, unsupportedf("part type is not supported")
}

// geminiResponseText reads a functionResponse.response object. The common
// single-string wrappers become plain text; any other object is its JSON.
func geminiResponseText(raw json.RawMessage) (string, bool, error) {
	response, err := decodeObject(raw, "functionResponse response")
	if err != nil {
		return "", false, err
	}
	if len(response) == 1 {
		for _, key := range []string{"output", "result", "content", "error"} {
			if v, ok := response.get(key); ok && firstByte(v) == '"' {
				text, err := decodeString(v, "functionResponse text")
				return text, key == "error", err
			}
		}
	}
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		return "", false, invalidf("functionResponse response must be an object")
	}
	return b.String(), false, nil
}

func decodeGeminiTools(raw json.RawMessage) ([]Tool, error) {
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
		for key, value := range item {
			if key != "functionDeclarations" {
				if !isNull(value) {
					return nil, unsupportedf("builtin tools cannot be converted")
				}
				continue
			}
			if isNull(value) {
				continue
			}
			decls, err := decodeArray(value, "functionDeclarations")
			if err != nil {
				return nil, err
			}
			for _, rawDecl := range decls {
				decl, err := decodeObject(rawDecl, "functionDeclaration")
				if err != nil {
					return nil, err
				}
				_, hasSchema := decl.get("parametersJsonSchema")
				_, hasOpenAPI := decl.get("parameters")
				if hasSchema && hasOpenAPI {
					return nil, unsupportedf("functionDeclaration carries two schemas")
				}
				schemaKey := "parametersJsonSchema"
				if !hasSchema {
					schemaKey = "parameters"
				}
				tool, err := decodeToolDefinitionSchema(decl, schemaKey, "functionDeclaration")
				if err != nil {
					return nil, err
				}
				if schemaKey == "parameters" {
					tool.Parameters = jsonSchemaFromOpenAPI(tool.Parameters)
				}
				tools = append(tools, tool)
			}
		}
	}
	return tools, nil
}

// jsonSchemaFromOpenAPI lowercases the enum-style type names Gemini's
// OpenAPI subset schema uses ("OBJECT", "STRING") into JSON Schema names.
// Every other keyword keeps its value; numbers keep their text.
func jsonSchemaFromOpenAPI(raw json.RawMessage) json.RawMessage {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return raw
	}
	var walk func(any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			for key, value := range n {
				if s, ok := value.(string); ok && key == "type" {
					n[key] = strings.ToLower(s)
					continue
				}
				walk(value)
			}
		case []any:
			for _, value := range n {
				walk(value)
			}
		}
	}
	walk(v)
	out, err := marshal(v)
	if err != nil {
		return raw
	}
	return out
}

func decodeGeminiToolConfig(raw json.RawMessage, l *losses) (*ToolChoice, error) {
	config, err := decodeObject(raw, "toolConfig")
	if err != nil {
		return nil, err
	}
	if len(restOf(config, "functionCallingConfig")) > 0 {
		return nil, unsupportedf("toolConfig contains an unsupported field")
	}
	rawCalling, ok := config.get("functionCallingConfig")
	if !ok {
		return nil, nil
	}
	calling, err := decodeObject(rawCalling, "functionCallingConfig")
	if err != nil {
		return nil, err
	}
	if len(restOf(calling, "mode", "allowedFunctionNames")) > 0 {
		return nil, unsupportedf("functionCallingConfig contains an unsupported field")
	}
	mode, err := calling.str("mode", "functionCallingConfig mode")
	if err != nil {
		return nil, err
	}
	var names []string
	if rawNames, ok := calling.get("allowedFunctionNames"); ok {
		if names, err = decodeStop(rawNames); err != nil {
			return nil, err
		}
	}
	switch strings.ToUpper(mode) {
	case "", "AUTO":
		if len(names) > 0 {
			return nil, unsupportedf("allowedFunctionNames requires an ANY mode")
		}
		return &ToolChoice{Mode: ToolChoiceAuto}, nil
	case "NONE":
		if len(names) > 0 {
			return nil, unsupportedf("allowedFunctionNames requires an ANY mode")
		}
		return &ToolChoice{Mode: ToolChoiceNone}, nil
	case "ANY", "VALIDATED":
		if strings.ToUpper(mode) == "VALIDATED" {
			if err := l.add(LossToolChoice); err != nil {
				return nil, err
			}
		}
		if len(names) == 1 {
			return &ToolChoice{Mode: ToolChoiceTool, Name: names[0]}, nil
		}
		if len(names) > 1 {
			if err := l.add(LossToolChoice); err != nil {
				return nil, err
			}
		}
		return &ToolChoice{Mode: ToolChoiceRequired}, nil
	}
	return nil, invalidf("functionCallingConfig mode is not recognized")
}

func decodeGeminiGeneration(raw json.RawMessage, req *Request, l *losses) error {
	config, err := decodeObject(raw, "generationConfig")
	if err != nil {
		return err
	}
	f := newFields(config)
	if req.MaxTokens, err = config.optInt("maxOutputTokens", "maxOutputTokens"); err != nil {
		return err
	}
	f.take("maxOutputTokens")
	if err := decodeSampling(f, req, samplingKeys{
		temperature: "temperature", topP: "topP", topK: "topK", seed: "seed",
		presence: "presencePenalty", frequency: "frequencyPenalty",
	}); err != nil {
		return err
	}
	if raw, ok := f.take("stopSequences"); ok {
		if req.Stop, err = decodeStop(raw); err != nil {
			return err
		}
	}
	if raw, ok := f.take("candidateCount"); ok {
		n, err := decodeInt(raw, "candidateCount")
		if err != nil || n != 1 {
			return unsupportedf("only a single candidate can be converted")
		}
	}
	mimeType, err := config.str("responseMimeType", "responseMimeType")
	if err != nil {
		return err
	}
	f.take("responseMimeType")
	schemaRaw, hasSchema := f.take("responseJsonSchema")
	if !hasSchema {
		if schemaRaw, hasSchema = f.take("responseSchema"); hasSchema {
			schemaRaw = jsonSchemaFromOpenAPI(schemaRaw)
		}
	} else if _, both := f.take("responseSchema"); both {
		return unsupportedf("generationConfig carries two schemas")
	}
	switch {
	case hasSchema:
		if mimeType != "" && mimeType != "application/json" {
			return unsupportedf("response schema conflicts with its MIME type")
		}
		if firstByte(schemaRaw) != '{' {
			return invalidf("response schema must be an object")
		}
		req.ResponseFormat = &ResponseFormat{Type: FormatJSONSchema, Schema: schemaRaw}
	case mimeType == "application/json":
		req.ResponseFormat = &ResponseFormat{Type: FormatJSONObject}
	case mimeType != "" && mimeType != "text/plain":
		return unsupportedf("response MIME type is not supported")
	}
	if raw, ok := f.take("thinkingConfig"); ok {
		if req.Reasoning, err = decodeGeminiThinking(raw); err != nil {
			return err
		}
	}
	if raw, ok := f.take("responseModalities"); ok {
		modalities, err := decodeStop(raw)
		if err != nil {
			return err
		}
		for _, m := range modalities {
			if strings.ToUpper(m) != "TEXT" {
				return unsupportedf("non-text response modalities cannot be converted")
			}
		}
	}
	if keys := f.rest(); len(keys) > 0 {
		return unsupportedf("generationConfig contains an unsupported field")
	}
	return nil
}

func decodeGeminiThinking(raw json.RawMessage) (*Reasoning, error) {
	config, err := decodeObject(raw, "thinkingConfig")
	if err != nil {
		return nil, err
	}
	if len(restOf(config, "thinkingLevel", "thinkingBudget")) > 0 {
		return nil, unsupportedf("thinkingConfig contains an unsupported field")
	}
	level, err := config.str("thinkingLevel", "thinkingLevel")
	if err != nil {
		return nil, err
	}
	if level != "" {
		if _, hasBudget := config.get("thinkingBudget"); hasBudget {
			return nil, unsupportedf("thinkingConfig carries two controls")
		}
		effort, err := normalizeEffort(level)
		if err != nil {
			return nil, err
		}
		return &Reasoning{Effort: effort}, nil
	}
	budget, err := config.optInt("thinkingBudget", "thinkingBudget")
	if err != nil {
		return nil, err
	}
	switch {
	case budget == nil, *budget == -1:
		return &Reasoning{}, nil
	case *budget == 0:
		return &Reasoning{Disabled: true}, nil
	case *budget < 0:
		return nil, invalidf("thinkingBudget is invalid")
	}
	return &Reasoning{BudgetTokens: budget}, nil
}

func (geminiCodec) encodeRequest(req *Request, ctx *requestContext) ([]byte, error) {
	dropForeignRequestThinking(req, Gemini, ctx.losses)
	if err := ensureRequestSignatures(Gemini, req); err != nil {
		return nil, err
	}
	ctx.losses.dropHints(req)
	systemParts := append([]Part(nil), req.System...)
	var contents []any
	for _, m := range mergeTurns(req.Messages) {
		if m.Role == RoleSystem {
			for _, p := range m.Parts {
				if p.Kind != PartText {
					return nil, unsupportedf("system content cannot be represented")
				}
				systemParts = append(systemParts, p)
			}
			// Gemini only has one leading instruction block, so a system entry
			// after a turn keeps its text but not its position.
			ctx.losses.note(LossSystemPosition)
			continue
		}
		parts, err := geminiParts(m, ctx.losses, m.Role == RoleUser)
		if err != nil {
			return nil, err
		}
		if len(parts) == 0 {
			continue
		}
		role := "user"
		if m.Role == RoleAssistant {
			role = "model"
		}
		contents = append(contents, obj().set("role", role).set("parts", parts))
	}
	out := obj().set("contents", contents)
	if len(systemParts) > 0 {
		for _, p := range systemParts {
			if p.Kind != PartText {
				return nil, unsupportedf("system content cannot be represented")
			}
		}
		out.set("systemInstruction", obj().set("parts", []any{obj().set("text", textOf(systemParts, "\n\n"))}))
	}
	if len(req.Tools) > 0 {
		var decls []any
		for _, t := range req.Tools {
			if t.Custom {
				return nil, unsupportedf("Responses custom tools cannot be represented in Gemini")
			}
			decl := obj().set("name", t.Name)
			if t.Description != "" {
				decl.set("description", t.Description)
			}
			params := t.Parameters
			if params == nil {
				params = emptySchema
			}
			decl.set("parametersJsonSchema", params)
			if t.Strict != nil && *t.Strict {
				if err := ctx.losses.add(LossToolStrict); err != nil {
					return nil, err
				}
			}
			decls = append(decls, decl)
		}
		out.set("tools", []any{obj().set("functionDeclarations", decls)})
	}
	if req.ToolChoice != nil {
		calling := obj()
		switch req.ToolChoice.Mode {
		case ToolChoiceAuto:
			calling.set("mode", "AUTO")
		case ToolChoiceNone:
			calling.set("mode", "NONE")
		case ToolChoiceRequired:
			calling.set("mode", "ANY")
		case ToolChoiceTool:
			calling.set("mode", "ANY").set("allowedFunctionNames", []string{req.ToolChoice.Name})
		}
		out.set("toolConfig", obj().set("functionCallingConfig", calling))
	}
	if req.ParallelToolCalls != nil && !*req.ParallelToolCalls {
		if err := ctx.losses.add(LossParallelToolCalls); err != nil {
			return nil, err
		}
	}
	generation, err := geminiGeneration(req, ctx)
	if err != nil {
		return nil, err
	}
	if len(generation.keys) > 0 {
		out.set("generationConfig", generation)
	}
	return marshal(out)
}

func geminiGeneration(req *Request, ctx *requestContext) (*ordered, error) {
	g := obj()
	if req.MaxTokens != nil {
		g.set("maxOutputTokens", *req.MaxTokens)
	}
	setNumber(g, "temperature", req.Temperature)
	setNumber(g, "topP", req.TopP)
	if req.TopK != nil {
		g.set("topK", *req.TopK)
	}
	if len(req.Stop) > 0 {
		g.set("stopSequences", req.Stop)
	}
	if req.Seed != nil {
		g.set("seed", *req.Seed)
	}
	setNumber(g, "presencePenalty", req.PresencePenalty)
	setNumber(g, "frequencyPenalty", req.FrequencyPenalty)
	if f := req.ResponseFormat; f != nil && f.Type != FormatText {
		g.set("responseMimeType", "application/json")
		if f.Type == FormatJSONSchema && f.Schema != nil {
			g.set("responseJsonSchema", f.Schema)
		}
	}
	if r := req.Reasoning; r != nil {
		thinking := obj()
		switch {
		case r.Disabled || r.Effort == "none":
			thinking.set("thinkingBudget", 0)
		case r.BudgetTokens != nil:
			if *r.BudgetTokens < 0 {
				return nil, unsupportedf("thinking budget is not a non-negative integer")
			}
			thinking.set("thinkingBudget", *r.BudgetTokens)
		case r.Effort != "":
			if !geminiEfforts[r.Effort] {
				return nil, unsupportedf("reasoning effort has no exact Gemini spelling")
			}
			thinking.set("thinkingLevel", r.Effort)
		default:
			thinking.set("thinkingBudget", -1)
		}
		g.set("thinkingConfig", thinking)
	}
	return g, nil
}

func geminiParts(m Message, l *losses, allowMedia bool) ([]any, error) {
	var parts []any
	for _, p := range m.Parts {
		ownSig := p.Origin == Gemini && p.Signature != ""
		switch p.Kind {
		case PartText:
			if p.Text == "" && !ownSig {
				continue
			}
			part := obj().set("text", p.Text)
			if ownSig {
				part.set("thoughtSignature", p.Signature)
			}
			parts = append(parts, part)
		case PartThinking:
			if p.Origin != Gemini {
				// The foreign signature was removed before the guard. Gemini
				// keeps thinking text only when Gemini itself issued it.
				if p.Text != "" {
					l.note(LossThinking)
				}
				continue
			}
			part := obj().set("text", p.Text).set("thought", true)
			if ownSig {
				part.set("thoughtSignature", p.Signature)
			}
			parts = append(parts, part)
		case PartToolCall:
			if p.Custom {
				return nil, unsupportedf("Responses custom tool calls cannot be represented in Gemini")
			}
			args, err := objectArgs(p)
			if err != nil {
				return nil, err
			}
			call := obj()
			if p.ID != "" {
				call.set("id", p.ID)
			}
			part := obj().set("functionCall", call.set("name", p.Name).set("args", args))
			if ownSig {
				part.set("thoughtSignature", p.Signature)
			}
			parts = append(parts, part)
		case PartToolResult:
			if p.Name == "" {
				return nil, errorf(CodeInvalidToolCallID, "tool result names no tool call")
			}
			for _, c := range p.Content {
				if c.Kind != PartText {
					return nil, unsupportedf("tool result content cannot be represented")
				}
			}
			key := "output"
			if p.IsError {
				key = "error"
			}
			response := obj().set(key, textOf(p.Content, "\n"))
			result := obj()
			if p.CallID != "" {
				result.set("id", p.CallID)
			}
			parts = append(parts, obj().set("functionResponse", result.set("name", p.Name).set("response", response)))
		case PartImage:
			if !allowMedia {
				return nil, unsupportedf("image content cannot be represented")
			}
			if p.URL != "" {
				return nil, unsupportedf("image URLs cannot be represented as Gemini inline content")
			}
			if p.Detail != "" {
				return nil, unsupportedf("image detail cannot be represented in Gemini inline content")
			}
			if p.Signature != "" || p.Opaque != "" {
				return nil, unsupportedf("signed image content cannot be represented")
			}
			if p.MediaType == imageGIF || p.MediaType == "image/jpg" {
				return nil, unsupportedf("image media type is not supported")
			}
			if err := ValidateImagePart(p); err != nil {
				return nil, err
			}
			parts = append(parts, obj().set("inlineData", obj().set("mimeType", p.MediaType).set("data", p.Data)))
		case PartDocument:
			if !allowMedia {
				return nil, unsupportedf("document content cannot be represented")
			}
			part, err := geminiDocumentPart(p)
			if err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case PartAudio:
			if !allowMedia {
				return nil, unsupportedf("audio content cannot be represented")
			}
			part, err := geminiAudioPart(p)
			if err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case PartVideo:
			if !allowMedia {
				return nil, unsupportedf("video content cannot be represented")
			}
			part, err := geminiVideoPart(p)
			if err != nil {
				return nil, err
			}
			parts = append(parts, part)
		default:
			return nil, unsupportedf("message content cannot be represented")
		}
	}
	return parts, nil
}

// geminiAudioPart writes one user inline audio. Gemini carries the native MIME
// type only; a Chat-native format label is refused rather than aliased.
func geminiAudioPart(p Part) (*ordered, error) {
	if err := ValidateAudioPart(p); err != nil {
		return nil, err
	}
	a := p.Audio
	if a.Format != "" || a.MediaType == "" {
		return nil, unsupportedf("audio cannot be represented as Gemini inline content")
	}
	return obj().set("inlineData", obj().set("mimeType", a.MediaType).set("data", a.Data)), nil
}

// geminiDocumentPart writes one user inline document. Gemini inlineData has no
// URL, metadata or citation fields, so every such value is refused rather than
// dropped; only PDF bytes with their original MIME are in this release.
func geminiDocumentPart(p Part) (*ordered, error) {
	if err := ValidateDocumentPart(p); err != nil {
		return nil, err
	}
	d := p.Document
	if d.URL != "" {
		return nil, unsupportedf("document URLs cannot be represented as Gemini inline content")
	}
	if d.MediaType != documentPDF {
		return nil, unsupportedf("Gemini inline documents only support PDF")
	}
	if d.Filename != "" || d.Title != "" || d.Context != "" || d.Detail != "" || d.CitationsEnabled != nil {
		return nil, unsupportedf("document metadata cannot be represented in Gemini inline content")
	}
	return obj().set("inlineData", obj().set("mimeType", d.MediaType).set("data", d.Data)), nil
}

func (geminiCodec) decodeResponse(body []byte, l *losses) (*Response, error) {
	top, err := decodeObject(body, "response")
	if err != nil {
		return nil, err
	}
	return decodeGeminiResponse(top, body, l)
}

func decodeGeminiResponse(top object, body []byte, l *losses) (*Response, error) {
	if _, failed := top.get("error"); failed {
		return nil, errorf(CodeUpstreamFailed, "upstream returned an error")
	}
	if len(restOf(top, "candidates", "promptFeedback", "usageMetadata", "modelVersion", "responseId")) > 0 {
		return nil, unsupportedf("response contains an unsupported field")
	}
	resp := &Response{}
	var err error
	if resp.ID, err = top.str("responseId", "responseId"); err != nil {
		return nil, err
	}
	if resp.Model, err = top.str("modelVersion", "modelVersion"); err != nil {
		return nil, err
	}
	candidate, blocked, err := geminiCandidate(top, l)
	if err != nil {
		return nil, err
	}
	if blocked {
		resp.Finish = FinishContentFilter
	} else {
		content, err := geminiContent(candidate)
		if err != nil {
			return nil, err
		}
		if resp.Parts, err = decodeGeminiParts(content, l, geminiOutputBoundary); err != nil {
			return nil, err
		}
		for i := range resp.Parts {
			p := &resp.Parts[i]
			if p.Kind == PartToolResult {
				return nil, invalidf("response content is not assistant output")
			}
			if p.Kind == PartToolCall && p.ID == "" {
				p.ID = newID("call_")
			}
		}
		reason, err := candidate.str("finishReason", "finishReason")
		if err != nil {
			return nil, err
		}
		if resp.Finish, err = geminiFinish(reason, hasKind(resp.Parts, PartToolCall)); err != nil {
			return nil, err
		}
	}
	observation := ReadUsage(Gemini, body)
	if observation.Invalid {
		l.note(LossInvalidUsage)
	}
	resp.Usage = observation.Usage
	return resp, nil
}

// geminiCandidate returns the single candidate; blocked reports a prompt the
// upstream refused before generating any candidate.
func geminiCandidate(top object, l *losses) (object, bool, error) {
	var candidates []json.RawMessage
	if raw, ok := top.get("candidates"); ok {
		var err error
		if candidates, err = decodeArray(raw, "candidates"); err != nil {
			return nil, false, err
		}
	}
	if len(candidates) == 0 {
		if rawFeedback, ok := top.get("promptFeedback"); ok {
			feedback, err := decodeObject(rawFeedback, "promptFeedback")
			if err != nil {
				return nil, false, err
			}
			if len(restOf(feedback, "blockReason", "safetyRatings")) > 0 {
				return nil, false, unsupportedf("promptFeedback contains an unsupported field")
			}
			if reason, _ := feedback.str("blockReason", "blockReason"); reason != "" {
				return nil, true, nil
			}
		}
		return nil, false, nil
	}
	if len(candidates) > 1 {
		return nil, false, unsupportedf("only a single candidate can be converted")
	}
	candidate, err := decodeObject(candidates[0], "candidate")
	if err != nil {
		return nil, false, err
	}
	if len(restOf(candidate, "content", "finishReason", "index", "safetyRatings", "citationMetadata", "groundingMetadata", "finishMessage")) > 0 {
		return nil, false, unsupportedf("candidate contains an unsupported field")
	}
	if _, ok := candidate.get("citationMetadata"); ok {
		return nil, false, unsupportedf("response citations cannot be converted")
	}
	if _, ok := candidate.get("groundingMetadata"); ok {
		return nil, false, unsupportedf("response grounding cannot be converted")
	}
	_ = l
	return candidate, false, nil
}

func geminiContent(candidate object) (object, error) {
	raw, ok := candidate.get("content")
	if !ok {
		return object{}, nil
	}
	return decodeObject(raw, "candidate content")
}

func geminiFinish(reason string, toolCalls bool) (Finish, error) {
	switch reason {
	case "STOP":
		if toolCalls {
			return FinishToolCalls, nil
		}
		return FinishStop, nil
	case "MAX_TOKENS":
		return FinishLength, nil
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII",
		"IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION":
		return FinishContentFilter, nil
	case "":
		return "", errorf(CodeUpstreamFailed, "response has no finish reason")
	}
	return "", errorf(CodeUnmappedFinish, "finish reason is not recognized")
}

func geminiFinishReason(f Finish) string {
	switch f {
	case FinishLength:
		return "MAX_TOKENS"
	case FinishContentFilter, FinishRefusal:
		return "SAFETY"
	}
	return "STOP"
}

func geminiResponseParts(parts []Part, l *losses) ([]any, error) {
	var out []any
	for _, p := range parts {
		ownSig := p.Origin == Gemini && p.Signature != ""
		switch p.Kind {
		case PartText:
			if p.Text == "" && !ownSig {
				continue
			}
			part := obj().set("text", p.Text)
			if ownSig {
				part.set("thoughtSignature", p.Signature)
			}
			out = append(out, part)
		case PartThinking:
			if p.Origin != Gemini {
				if p.Signature != "" || p.Opaque != "" {
					return nil, unsupportedf("thinking signatures cannot be converted")
				}
				if p.Text != "" {
					if err := l.add(LossThinking); err != nil {
						return nil, err
					}
				}
				continue
			}
			part := obj().set("text", p.Text).set("thought", true)
			if ownSig {
				part.set("thoughtSignature", p.Signature)
			}
			out = append(out, part)
		case PartToolCall:
			if p.Custom {
				return nil, unsupportedf("Responses custom tool calls cannot be represented in Gemini")
			}
			args, err := objectArgs(p)
			if err != nil {
				return nil, err
			}
			part := obj().set("functionCall", obj().set("id", toolCallID(p.ID)).
				set("name", p.Name).set("args", args))
			if ownSig {
				part.set("thoughtSignature", p.Signature)
			}
			out = append(out, part)
		default:
			return nil, unsupportedf("response content cannot be represented")
		}
	}
	return out, nil
}

func geminiResponseBody(resp *Response, l *losses) (*ordered, error) {
	if resp.Finish == "" {
		return nil, errorf(CodeUpstreamFailed, "response has no finish reason")
	}
	parts, err := geminiResponseParts(resp.Parts, l)
	if err != nil {
		return nil, err
	}
	if parts == nil {
		parts = []any{obj().set("text", "")}
	}
	candidate := obj().set("content", obj().set("role", "model").set("parts", parts)).
		set("finishReason", geminiFinishReason(resp.Finish)).set("index", 0)
	out := obj().set("candidates", []any{candidate})
	if resp.Usage.Known() {
		out.set("usageMetadata", geminiUsage(resp.Usage))
	}
	if resp.Model != "" {
		out.set("modelVersion", resp.Model)
	}
	out.set("responseId", newID(""))
	return out, nil
}

func (geminiCodec) encodeResponse(resp *Response, l *losses) ([]byte, error) {
	if err := ensureResponseSignatures(Gemini, resp); err != nil {
		return nil, err
	}
	body, err := geminiResponseBody(resp, l)
	if err != nil {
		return nil, err
	}
	return marshal(body)
}

func geminiUsage(u Usage) *ordered {
	out := obj()
	if u.InputTokens != nil {
		out.set("promptTokenCount", *u.InputTokens)
	}
	if u.OutputTokens != nil {
		candidates := *u.OutputTokens
		if u.ReasoningTokens != nil {
			candidates = max(candidates-*u.ReasoningTokens, 0)
		}
		out.set("candidatesTokenCount", candidates)
	}
	if u.ReasoningTokens != nil {
		out.set("thoughtsTokenCount", *u.ReasoningTokens)
	}
	if u.CachedTokens != nil {
		out.set("cachedContentTokenCount", *u.CachedTokens)
	}
	if u.InputTokens != nil && u.OutputTokens != nil {
		if total, ok := addMax(*u.InputTokens, *u.OutputTokens); ok {
			out.set("totalTokenCount", total)
		}
	}
	return out
}

func geminiStatus(status int) string {
	switch {
	case status == 401:
		return "UNAUTHENTICATED"
	case status == 403:
		return "PERMISSION_DENIED"
	case status == 404:
		return "NOT_FOUND"
	case status == 429:
		return "RESOURCE_EXHAUSTED"
	case status == 503:
		return "UNAVAILABLE"
	case status == 504:
		return "DEADLINE_EXCEEDED"
	case status >= 500:
		return "INTERNAL"
	}
	return "INVALID_ARGUMENT"
}

func geminiError(status int, info ErrorInfo) []byte {
	if status == 0 {
		status = 500
	}
	body, _ := marshal(obj().set("error", obj().set("code", status).set("message", info.Message).
		set("status", geminiStatus(status))))
	return body
}

func (geminiCodec) encodeError(status int, info ErrorInfo) []byte { return geminiError(status, info) }
