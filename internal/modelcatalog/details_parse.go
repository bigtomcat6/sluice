package modelcatalog

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

const (
	maxDetailModalities   = 16
	maxDetailModalitySize = 32
)

// providerRow keeps every optional detail as raw JSON so a malformed extra never
// invalidates a list that was otherwise valid. Only id and name are strict, as
// before. Field names are the whitelisted common spellings; unknown fields are
// ignored and supported_parameters is deliberately not interpreted.
type providerRow struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`

	ContextWindow     json.RawMessage `json:"context_window"`
	MaxContextWindow  json.RawMessage `json:"max_context_window"`
	ContextLength     json.RawMessage `json:"context_length"`
	MaxContextLength  json.RawMessage `json:"max_context_length"`
	MaxInputTokens    json.RawMessage `json:"max_input_tokens"`
	InputTokenLimit   json.RawMessage `json:"input_token_limit"`
	InputTokenLimitC  json.RawMessage `json:"inputTokenLimit"`
	MaxOutputTokens   json.RawMessage `json:"max_output_tokens"`
	MaxCompletion     json.RawMessage `json:"max_completion_tokens"`
	OutputTokenLimit  json.RawMessage `json:"output_token_limit"`
	OutputTokenLimitC json.RawMessage `json:"outputTokenLimit"`
	MaxOutputLength   json.RawMessage `json:"max_output_length"`

	InputModalities  json.RawMessage `json:"input_modalities"`
	OutputModalities json.RawMessage `json:"output_modalities"`

	Tools             json.RawMessage `json:"tools"`
	SupportsTools     json.RawMessage `json:"supports_tools"`
	ToolCall          json.RawMessage `json:"tool_call"`
	Vision            json.RawMessage `json:"vision"`
	SupportsVision    json.RawMessage `json:"supports_vision"`
	Reasoning         json.RawMessage `json:"reasoning"`
	SupportsReasoning json.RawMessage `json:"supports_reasoning"`
	Architecture      json.RawMessage `json:"architecture"`
	Modalities        json.RawMessage `json:"modalities"`
	Capabilities      json.RawMessage `json:"capabilities"`
	Limit             json.RawMessage `json:"limit"`
	TopProvider       json.RawMessage `json:"top_provider"`
}

type providerNestedLimit struct {
	Context json.RawMessage `json:"context"`
	Input   json.RawMessage `json:"input"`
	Output  json.RawMessage `json:"output"`
}

type providerNestedArchitecture struct {
	Input  json.RawMessage `json:"input_modalities"`
	Output json.RawMessage `json:"output_modalities"`
}

type providerNestedModalities struct {
	Input  json.RawMessage `json:"input"`
	Output json.RawMessage `json:"output"`
}

type providerNestedCapabilities struct {
	Tools           json.RawMessage `json:"tools"`
	ToolCall        json.RawMessage `json:"tool_call"`
	FunctionCalling json.RawMessage `json:"function_calling"`
	Vision          json.RawMessage `json:"vision"`
	Reasoning       json.RawMessage `json:"reasoning"`
}

type providerNestedTop struct {
	ContextLength json.RawMessage `json:"context_length"`
	MaxCompletion json.RawMessage `json:"max_completion_tokens"`
}

func rawNull(raw json.RawMessage) bool {
	return len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// detailInt accepts only non-negative integers within the same safe bound used
// by the rest of the catalog. Zero is a real provider declaration.
func detailInt(raw json.RawMessage) *int64 {
	if rawNull(raw) {
		return nil
	}
	// Parse the literal so a JSON string such as "128000" (which json.Number
	// would otherwise accept) stays unknown.
	v, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64)
	if err != nil || v < 0 || v > 9007199254740991 {
		return nil
	}
	return &v
}

func detailBool(raw json.RawMessage) *bool {
	if rawNull(raw) {
		return nil
	}
	var v bool
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return &v
}

// detailStrings preserves an explicit empty array as a non-nil empty slice. An
// invalid or oversized entry makes the whole field unknown rather than
// returning a partial list.
func detailStrings(raw json.RawMessage) *[]string {
	if rawNull(raw) {
		return nil
	}
	var values []string
	if json.Unmarshal(raw, &values) != nil || len(values) > maxDetailModalities {
		return nil
	}
	for _, value := range values {
		if !safeText(value, maxDetailModalitySize) {
			return nil
		}
	}
	if values == nil {
		values = []string{}
	}
	return &values
}

// firstInt/firstBool/firstStrings take the first spelling that carries a usable
// value. A higher-priority null or malformed alias does not hide a later one.
func firstInt(raws ...json.RawMessage) *int64 {
	for _, raw := range raws {
		if v := detailInt(raw); v != nil {
			return v
		}
	}
	return nil
}

func firstBool(raws ...json.RawMessage) *bool {
	for _, raw := range raws {
		if v := detailBool(raw); v != nil {
			return v
		}
	}
	return nil
}

func firstStrings(raws ...json.RawMessage) *[]string {
	for _, raw := range raws {
		if v := detailStrings(raw); v != nil {
			return v
		}
	}
	return nil
}

func decodeNested(raw json.RawMessage, out any) {
	if rawNull(raw) {
		return
	}
	_ = json.Unmarshal(raw, out)
}

// ImageInput resolves whether this provider row declares image input. An
// explicit vision boolean wins across the whitelisted spellings. Otherwise an
// input-modality list decides: "image" and media types such as "image/jpeg"
// both count, and an explicit empty list is a real unsupported declaration.
// Only when neither source supplied a usable value is the answer unknown.
// Output modalities never imply image input.
func (d *CatalogItemDetails) ImageInput() *bool {
	if d == nil {
		return nil
	}
	if d.Vision != nil {
		value := *d.Vision
		return &value
	}
	if d.InputModalities == nil {
		return nil
	}
	for _, modality := range *d.InputModalities {
		if imageModality(modality) {
			value := true
			return &value
		}
	}
	value := false
	return &value
}

// imageModality accepts the bare kind and the media-type spelling. Parameters
// after a semicolon are not part of the modality identity.
func imageModality(modality string) bool {
	value := strings.ToLower(strings.TrimSpace(modality))
	if i := strings.IndexByte(value, ';'); i >= 0 {
		value = strings.TrimSpace(value[:i])
	}
	return value == "image" || strings.HasPrefix(value, "image/")
}

func parseProviderDetails(row providerRow) *CatalogItemDetails {
	var limit providerNestedLimit
	decodeNested(row.Limit, &limit)
	var architecture providerNestedArchitecture
	decodeNested(row.Architecture, &architecture)
	var modalities providerNestedModalities
	decodeNested(row.Modalities, &modalities)
	var capabilities providerNestedCapabilities
	decodeNested(row.Capabilities, &capabilities)
	var top providerNestedTop
	decodeNested(row.TopProvider, &top)

	contextWindow := firstInt(row.ContextWindow, row.MaxContextWindow, row.ContextLength, row.MaxContextLength, limit.Context, top.ContextLength)
	maxInput := firstInt(row.MaxInputTokens, row.InputTokenLimit, row.InputTokenLimitC, limit.Input)
	maxOutput := firstInt(row.MaxOutputTokens, row.MaxCompletion, row.OutputTokenLimit, row.OutputTokenLimitC, row.MaxOutputLength, limit.Output, top.MaxCompletion)
	inputModalities := firstStrings(row.InputModalities, architecture.Input, modalities.Input)
	outputModalities := firstStrings(row.OutputModalities, architecture.Output, modalities.Output)
	tools := firstBool(row.Tools, row.SupportsTools, row.ToolCall, capabilities.Tools, capabilities.ToolCall, capabilities.FunctionCalling)
	vision := firstBool(row.Vision, row.SupportsVision, capabilities.Vision)
	reasoning := firstBool(row.Reasoning, row.SupportsReasoning, capabilities.Reasoning)

	if contextWindow == nil && maxInput == nil && maxOutput == nil &&
		inputModalities == nil && outputModalities == nil &&
		tools == nil && vision == nil && reasoning == nil {
		return nil
	}
	return &CatalogItemDetails{
		Source:           DetailsSourceProvider,
		ContextWindow:    contextWindow,
		MaxInputTokens:   maxInput,
		MaxOutputTokens:  maxOutput,
		InputModalities:  inputModalities,
		OutputModalities: outputModalities,
		Tools:            tools,
		Vision:           vision,
		Reasoning:        reasoning,
		Comparison: CatalogItemComparison{
			Status:          ComparisonUnknown,
			DifferingFields: []string{},
			ReferenceSource: ComparisonReferenceModelsDev,
		},
	}
}
