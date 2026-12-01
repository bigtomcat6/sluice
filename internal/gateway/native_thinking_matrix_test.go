package gateway

import (
	"encoding/json"
	"errors"
	"sort"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// thinkingMatrixCell is one hand-written expectation. want is the exact set of
// thinking-control members the target must receive, in canonical form. A cell
// marked must-send must not fail locally; a cell marked reject must fail with
// the typed pre-send refusal and produce no body.
type thinkingMatrixCell struct {
	want   string
	reject bool
}

func matrixCell(want string) thinkingMatrixCell { return thinkingMatrixCell{want: want} }
func matrixReject() thinkingMatrixCell          { return thinkingMatrixCell{reject: true} }

// The forced level owns the outcome: every client intent below must be
// replaced before the source codec or the target encoder sees it.
var (
	matrixForcedOff = map[protocol.ID]thinkingMatrixCell{
		protocol.OpenAIChat:        matrixCell(`{"reasoning_effort":"none"}`),
		protocol.OpenAIResponses:   matrixCell(`{"reasoning":{"effort":"none"}}`),
		protocol.AnthropicMessages: matrixCell(`{"thinking":{"type":"disabled"}}`),
		protocol.Gemini:            matrixCell(`{"thinkingConfig":{"thinkingBudget":0}}`),
		protocol.Ollama:            matrixReject(),
	}
	matrixForcedHigh = map[protocol.ID]thinkingMatrixCell{
		protocol.OpenAIChat:        matrixCell(`{"reasoning_effort":"high"}`),
		protocol.OpenAIResponses:   matrixCell(`{"reasoning":{"effort":"high"}}`),
		protocol.AnthropicMessages: matrixCell(`{"output_config":{"effort":"high"},"thinking":{"type":"adaptive"}}`),
		protocol.Gemini:            matrixReject(),
		protocol.Ollama:            matrixCell(`{"think":"high"}`),
	}
	// The forced level is checked for expressibility on its own, independently
	// of any client intent: an unsupported value is never downgraded. The exact
	// Chat row has no verified low, Gemini has no verified named effort, and
	// Ollama only has the three think strings. The official Responses address
	// owns every model there, including the legacy gpt-5.2 row.
	matrixForcedLow = map[protocol.ID]thinkingMatrixCell{
		protocol.OpenAIChat:        matrixReject(),
		protocol.OpenAIResponses:   matrixCell(`{"reasoning":{"effort":"low"}}`),
		protocol.AnthropicMessages: matrixCell(`{"output_config":{"effort":"low"},"thinking":{"type":"adaptive"}}`),
		protocol.Gemini:            matrixReject(),
		protocol.Ollama:            matrixCell(`{"think":"low"}`),
	}
	matrixForcedMax = map[protocol.ID]thinkingMatrixCell{
		protocol.OpenAIChat:        matrixCell(`{"reasoning_effort":"max"}`),
		protocol.OpenAIResponses:   matrixCell(`{"reasoning":{"effort":"max"}}`),
		protocol.AnthropicMessages: matrixCell(`{"output_config":{"effort":"max"},"thinking":{"type":"adaptive"}}`),
		protocol.Gemini:            matrixReject(),
		protocol.Ollama:            matrixReject(),
	}
)

// matrixForcedLevels is the route-level dimension. Every entry must be a valid
// level for the matrix model, so the cell value is about target expressibility
// rather than a configuration error.
var matrixForcedLevels = []struct {
	level string
	want  map[protocol.ID]thinkingMatrixCell
}{
	{"off", matrixForcedOff},
	{"low", matrixForcedLow},
	{"high", matrixForcedHigh},
	{"max", matrixForcedMax},
}

// Follow expectations are keyed by the client's semantic intent, not by the
// source spelling. The Chat target is the Mistral DeepSeek row: default-on,
// high/max only, and an on-without-level client intent becomes its known high
// spelling. Native targets use their own exact native spelling.
var matrixFollow = map[string]map[protocol.ID]thinkingMatrixCell{
	"none": {
		protocol.OpenAIChat:        matrixCell(`{"reasoning_effort":"high"}`),
		protocol.OpenAIResponses:   matrixCell(`{}`),
		protocol.AnthropicMessages: matrixCell(`{}`),
		protocol.Gemini:            matrixCell(`{}`),
		protocol.Ollama:            matrixCell(`{}`),
	},
	"off": {
		protocol.OpenAIChat:        matrixCell(`{"reasoning_effort":"none"}`),
		protocol.OpenAIResponses:   matrixCell(`{"reasoning":{"effort":"none"}}`),
		protocol.AnthropicMessages: matrixCell(`{"thinking":{"type":"disabled"}}`),
		protocol.Gemini:            matrixCell(`{"thinkingConfig":{"thinkingBudget":0}}`),
		protocol.Ollama:            matrixReject(),
	},
	"on": {
		protocol.OpenAIChat:        matrixCell(`{"reasoning_effort":"high"}`),
		protocol.OpenAIResponses:   matrixReject(),
		protocol.AnthropicMessages: matrixCell(`{"thinking":{"type":"adaptive"}}`),
		protocol.Gemini:            matrixCell(`{"thinkingConfig":{"thinkingBudget":-1}}`),
		protocol.Ollama:            matrixReject(),
	},
	"high": {
		protocol.OpenAIChat:        matrixCell(`{"reasoning_effort":"high"}`),
		protocol.OpenAIResponses:   matrixCell(`{"reasoning":{"effort":"high"}}`),
		protocol.AnthropicMessages: matrixCell(`{"output_config":{"effort":"high"},"thinking":{"type":"adaptive"}}`),
		protocol.Gemini:            matrixReject(),
		protocol.Ollama:            matrixCell(`{"think":"high"}`),
	},
	"medium": {
		protocol.OpenAIChat:        matrixReject(),
		protocol.OpenAIResponses:   matrixCell(`{"reasoning":{"effort":"medium"}}`),
		protocol.AnthropicMessages: matrixCell(`{"output_config":{"effort":"medium"},"thinking":{"type":"adaptive"}}`),
		protocol.Gemini:            matrixReject(),
		protocol.Ollama:            matrixCell(`{"think":"medium"}`),
	},
	"max": {
		protocol.OpenAIChat:        matrixCell(`{"reasoning_effort":"max"}`),
		protocol.OpenAIResponses:   matrixReject(),
		protocol.AnthropicMessages: matrixCell(`{"output_config":{"effort":"max"},"thinking":{"type":"adaptive"}}`),
		protocol.Gemini:            matrixReject(),
		protocol.Ollama:            matrixReject(),
	},
	"xhigh": {
		protocol.OpenAIChat:        matrixReject(),
		protocol.OpenAIResponses:   matrixCell(`{"reasoning":{"effort":"xhigh"}}`),
		protocol.AnthropicMessages: matrixReject(),
		protocol.Gemini:            matrixReject(),
		protocol.Ollama:            matrixReject(),
	},
	"minimal": {
		protocol.OpenAIChat:        matrixReject(),
		protocol.OpenAIResponses:   matrixCell(`{"reasoning":{"effort":"minimal"}}`),
		protocol.AnthropicMessages: matrixReject(),
		protocol.Gemini:            matrixReject(),
		protocol.Ollama:            matrixReject(),
	},
	"budget": {
		protocol.OpenAIChat:        matrixReject(),
		protocol.OpenAIResponses:   matrixReject(),
		protocol.AnthropicMessages: matrixCell(`{"thinking":{"type":"enabled","budget_tokens":4096}}`),
		protocol.Gemini:            matrixCell(`{"thinkingConfig":{"thinkingBudget":4096}}`),
		protocol.Ollama:            matrixReject(),
	},
	"budget-max": {
		protocol.OpenAIChat:        matrixReject(),
		protocol.OpenAIResponses:   matrixReject(),
		protocol.AnthropicMessages: matrixCell(`{"thinking":{"type":"enabled","budget_tokens":24576}}`),
		protocol.Gemini:            matrixCell(`{"thinkingConfig":{"thinkingBudget":24576}}`),
		protocol.Ollama:            matrixReject(),
	},
	"budget-over": {
		protocol.OpenAIChat:        matrixReject(),
		protocol.OpenAIResponses:   matrixReject(),
		protocol.AnthropicMessages: matrixCell(`{"thinking":{"type":"enabled","budget_tokens":24577}}`),
		protocol.Gemini:            matrixReject(),
		protocol.Ollama:            matrixReject(),
	},
}

// thinkingMatrixIntent maps one source protocol's wire spelling to the semantic
// client intent used by matrixFollow.
type thinkingMatrixIntent struct {
	name     string
	controls string
	kind     string
}

func matrixIntents(source protocol.ID) []thinkingMatrixIntent {
	switch source {
	case protocol.OpenAIChat:
		return []thinkingMatrixIntent{
			{name: "none", kind: "none"},
			{name: "off", controls: `"reasoning_effort":"none"`, kind: "off"},
			{name: "switch disabled", controls: `"thinking":{"type":"disabled"}`, kind: "off"},
			{name: "template off", controls: `"chat_template_kwargs":{"thinking":false}`, kind: "off"},
			{name: "on", controls: `"thinking":{"type":"enabled"}`, kind: "on"},
			{name: "enable thinking", controls: `"enable_thinking":true`, kind: "on"},
			{name: "reasoning enabled", controls: `"reasoning":{"enabled":true}`, kind: "on"},
			{name: "template on", controls: `"chat_template_kwargs":{"thinking":true}`, kind: "on"},
			{name: "high", controls: `"reasoning_effort":"high"`, kind: "high"},
			{name: "reasoning effort", controls: `"reasoning":{"effort":"high"}`, kind: "high"},
			{name: "medium", controls: `"reasoning_effort":"medium"`, kind: "medium"},
			{name: "xhigh", controls: `"reasoning_effort":"xhigh"`, kind: "xhigh"},
			{name: "minimal", controls: `"reasoning_effort":"minimal"`, kind: "minimal"},
			{name: "budget", controls: `"thinking":{"type":"enabled","budget_tokens":4096}`, kind: "budget"},
			{name: "budget without type", controls: `"thinking":{"budget_tokens":4096}`, kind: "budget"},
		}
	case protocol.OpenAIResponses:
		return []thinkingMatrixIntent{
			{name: "none", kind: "none"},
			{name: "off", controls: `"reasoning":{"effort":"none"}`, kind: "off"},
			{name: "high", controls: `"reasoning":{"effort":"high"}`, kind: "high"},
			{name: "medium", controls: `"reasoning":{"effort":"medium"}`, kind: "medium"},
			{name: "xhigh", controls: `"reasoning":{"effort":"xhigh"}`, kind: "xhigh"},
			{name: "minimal", controls: `"reasoning":{"effort":"minimal"}`, kind: "minimal"},
		}
	case protocol.AnthropicMessages:
		return []thinkingMatrixIntent{
			{name: "none", kind: "none"},
			{name: "off", controls: `"thinking":{"type":"disabled"}`, kind: "off"},
			{name: "on", controls: `"thinking":{"type":"adaptive"}`, kind: "on"},
			{name: "output effort high", controls: `"output_config":{"effort":"high"}`, kind: "high"},
			{name: "output effort medium", controls: `"output_config":{"effort":"medium"}`, kind: "medium"},
			{name: "output effort max", controls: `"output_config":{"effort":"max"}`, kind: "max"},
			{name: "output effort xhigh", controls: `"output_config":{"effort":"xhigh"}`, kind: "xhigh"},
			{name: "output effort minimal", controls: `"output_config":{"effort":"minimal"}`, kind: "minimal"},
			{name: "budget", controls: `"thinking":{"type":"enabled","budget_tokens":4096}`, kind: "budget"},
			{name: "adaptive medium", controls: `"thinking":{"type":"adaptive"},"output_config":{"effort":"medium"}`, kind: "medium"},
		}
	case protocol.Gemini:
		return []thinkingMatrixIntent{
			{name: "none", kind: "none"},
			{name: "off", controls: `"thinkingConfig":{"thinkingBudget":0}`, kind: "off"},
			{name: "on", controls: `"thinkingConfig":{"thinkingBudget":-1}`, kind: "on"},
			{name: "on empty config", controls: `"thinkingConfig":{}`, kind: "on"},
			{name: "high", controls: `"thinkingConfig":{"thinkingLevel":"high"}`, kind: "high"},
			{name: "medium", controls: `"thinkingConfig":{"thinkingLevel":"medium"}`, kind: "medium"},
			{name: "budget", controls: `"thinkingConfig":{"thinkingBudget":4096}`, kind: "budget"},
			{name: "budget max", controls: `"thinkingConfig":{"thinkingBudget":24576}`, kind: "budget-max"},
			{name: "budget over", controls: `"thinkingConfig":{"thinkingBudget":24577}`, kind: "budget-over"},
		}
	case protocol.Ollama:
		return []thinkingMatrixIntent{
			{name: "none", kind: "none"},
			{name: "off", controls: `"think":false`, kind: "off"},
			{name: "on", controls: `"think":true`, kind: "on"},
			{name: "high", controls: `"think":"high"`, kind: "high"},
			{name: "medium", controls: `"think":"medium"`, kind: "medium"},
		}
	}
	panic("unknown source protocol")
}

func matrixRequest(t *testing.T, source protocol.ID, controls string) ValidatedRequest {
	t.Helper()
	switch source {
	case protocol.OpenAIChat:
		body := `{"model":"build","messages":[{"role":"user","content":"x"}]`
		if controls != "" {
			body += "," + controls
		}
		return selectedChatRequest(t, body+`}`)
	case protocol.OpenAIResponses:
		body := `{"model":"build","input":"x"`
		if controls != "" {
			body += "," + controls
		}
		return nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, body+`}`)
	case protocol.AnthropicMessages:
		body := `{"model":"build","max_tokens":32768,"messages":[{"role":"user","content":"x"}]`
		if controls != "" {
			body += "," + controls
		}
		return nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages}, body+`}`)
	case protocol.Gemini:
		return nativeRequest(t, configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "build"},
			`{"contents":[{"role":"user","parts":[{"text":"x"}]}],"generationConfig":{`+controls+`}}`)
	case protocol.Ollama:
		body := `{"model":"build","stream":false,"messages":[{"role":"user","content":"x"}]`
		if controls != "" {
			body += "," + controls
		}
		return nativeRequest(t, configured.RequestContext{Protocol: protocol.Ollama}, body+`}`)
	}
	panic("unknown source protocol")
}

func matrixTargetRoute(target protocol.ID, level string) configured.Route {
	route := configured.Route{
		ModelID:       "deepseek-v4.1-flash",
		UpstreamModel: "wire",
		Thinking:      level,
		Limit:         configured.Limit{Output: 32768},
	}
	switch target {
	case protocol.OpenAIChat:
		// The exact Mistral DeepSeek row: default-on, high/max only.
		route.API = "openai-compatible"
		route.BaseURL = "https://api.mistral.ai/v1"
		route.UpstreamModel = "deepseek-v4-1-flash-1017"
	case protocol.OpenAIResponses:
		route.API = "openai-responses"
		route.BaseURL = "https://api.openai.com/v1"
		route.UpstreamModel = "gpt-5.2"
	case protocol.AnthropicMessages:
		route.API = "anthropic-messages"
		route.BaseURL = "https://api.anthropic.com"
		route.UpstreamModel = "claude-opus-4-6"
	case protocol.Gemini:
		route.API = "gemini"
		route.BaseURL = "https://generativelanguage.googleapis.com/v1beta"
		route.UpstreamModel = "gemini-2.5-flash"
	case protocol.Ollama:
		route.API = "ollama"
		route.BaseURL = "http://127.0.0.1:11434"
		route.UpstreamModel = "gpt-oss:20b"
	default:
		panic("unknown target protocol")
	}
	return route
}

// matrixThinkingControls returns the target body's thinking-control members in
// a canonical, hand-comparable form. Unrelated request fields are excluded.
func matrixThinkingControls(t *testing.T, target protocol.ID, body json.RawMessage) string {
	t.Helper()
	top := selectedBodyTop(t, body)
	var keys []string
	switch target {
	case protocol.OpenAIChat:
		keys = []string{"thinking", "reasoning", "reasoning_effort", "enable_thinking", "chat_template_kwargs"}
	case protocol.OpenAIResponses:
		keys = []string{"reasoning"}
	case protocol.AnthropicMessages:
		keys = []string{"thinking", "output_config"}
	case protocol.Gemini:
		keys = []string{"thinkingConfig"}
	case protocol.Ollama:
		keys = []string{"think"}
	}
	selected := make(map[string]json.RawMessage)
	for _, key := range keys {
		if raw, ok := top[key]; ok {
			selected[key] = raw
		}
	}
	if target == protocol.Gemini {
		var generation struct {
			ThinkingConfig json.RawMessage `json:"thinkingConfig"`
		}
		if raw, ok := top["generationConfig"]; ok {
			if err := json.Unmarshal(raw, &generation); err != nil {
				t.Fatalf("decode generationConfig: %v", err)
			}
			if len(generation.ThinkingConfig) > 0 {
				selected["thinkingConfig"] = generation.ThinkingConfig
			}
		}
	}
	names := make([]string, 0, len(selected))
	for key := range selected {
		names = append(names, key)
	}
	sort.Strings(names)
	out := []byte{'{'}
	for i, key := range names {
		if i > 0 {
			out = append(out, ',')
		}
		name, _ := json.Marshal(key)
		out = append(out, name...)
		out = append(out, ':')
		out = append(out, selected[key]...)
	}
	out = append(out, '}')
	return string(out)
}

func TestSelectedNativeThinkingIntentMatrix(t *testing.T) {
	for _, source := range conversationThinkingProtocols() {
		for _, intent := range matrixIntents(source) {
			controls := intent.controls
			t.Run(string(source)+"/"+intent.name+"/follow", func(t *testing.T) {
				matrixAssertCells(t, matrixRequest(t, source, controls), source, intent.kind, "follow", matrixFollow[intent.kind])
			})
			for _, forced := range matrixForcedLevels {
				t.Run(string(source)+"/"+intent.name+"/"+forced.level, func(t *testing.T) {
					matrixAssertCells(t, matrixRequest(t, source, controls), source, intent.kind, forced.level, forced.want)
				})
			}
		}
	}
}

// matrixResponsesCell applies the official Responses address policy. A
// non-Responses source may only reach that target with an explicit off because
// its thinking cannot be carried back; forced levels obey the same guard. The
// Responses source itself keeps the matrix's own intent.
func matrixResponsesCell(source protocol.ID, intentKind, level string) (thinkingMatrixCell, bool) {
	if source == protocol.OpenAIResponses {
		return thinkingMatrixCell{}, false
	}
	if level == "off" || level == "follow" && intentKind == "off" {
		return matrixCell(`{"reasoning":{"effort":"none"}}`), true
	}
	return matrixReject(), true
}

func matrixAssertCells(t *testing.T, request ValidatedRequest, source protocol.ID, intentKind, level string, want map[protocol.ID]thinkingMatrixCell) {
	t.Helper()
	for _, target := range conversationThinkingProtocols() {
		cell, ok := want[target]
		if !ok {
			t.Fatalf("matrix has no expectation for target %s", target)
		}
		if target == protocol.OpenAIResponses {
			if override, ok := matrixResponsesCell(source, intentKind, level); ok {
				cell = override
			}
		}
		body, err := ValidateSelectedRequest(request, matrixTargetRoute(target, level))
		if cell.reject {
			if err == nil || body != nil {
				t.Fatalf("%s: body=%s err=%v, want typed refusal", target, body, err)
			}
			var refusal *upstream.ThinkingUnsupportedError
			if !errors.As(err, &refusal) {
				t.Fatalf("%s: err=%T %v, want *upstream.ThinkingUnsupportedError", target, err, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: local rejection of a must-send cell: %v", target, err)
		}
		if got := matrixThinkingControls(t, target, body); got != cell.want {
			t.Fatalf("%s: controls=%s want=%s body=%s", target, got, cell.want, body)
		}
	}
}

func conversationThinkingProtocols() []protocol.ID {
	return []protocol.ID{
		protocol.OpenAIChat,
		protocol.OpenAIResponses,
		protocol.AnthropicMessages,
		protocol.Gemini,
		protocol.Ollama,
	}
}
