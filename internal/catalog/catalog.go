// Package catalog holds the frozen provider catalog. In product builds it is a
// constant declaration; the routertest build tag adds a literal-loopback
// override used only by zero-cost synthetic tests. No catalog value is ever
// read from the network or from the user's OpenCode configuration.
package catalog

import (
	"encoding/json"
	"maps"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
)

// PublicModel is the single model id this router version exposes to clients and
// declares in schema-3 endpoints. It is a code constant; it is never read from
// the network or from a user file.
const PublicModel = "deepseek-v4.1-flash"

// Template is one frozen provider entry. Headers, Body, ThinkingStyle and
// ReasoningField carry only the differences this router applies on top of an
// OpenAI-compatible request; they never carry credentials.
type Template struct {
	ID             string
	Name           string
	BaseURL        string
	WireModel      string
	ReasoningField string
	ThinkingStyle  string
	Headers        map[string]string
	Body           map[string]json.RawMessage
	Limit          configured.Limit
	Verified       bool
}

// builtinTemplates is the frozen catalog. Every value below is a code constant
// whose evidence is recorded inline; none of it is read from a real user file or
// a live provider. Callers only ever receive deep copies.
//
// Evidence: docs/superpowers/specs/2026-10-12-provider-accounts-design.md §3.1
// (IDs, names, base URLs, wire models, per-provider limits; DeepSeek is 1M/384K
// per the corrected §3.1 table) and §13.6/§13.7 (freeze, OpenRouter unverified).
var builtinTemplates = []Template{
	{
		ID:        "opencode-go",
		Name:      "OpenCode Go",
		BaseURL:   "https://opencode.ai/zen/go/v1",
		WireModel: "deepseek-v4.1-flash",
		Limit:     configured.Limit{Context: 1_000_000, Output: 384_000},
		// configs/live-opencode-profiles.json "session_header"; the {session}
		// placeholder is substituted by internal/upstream/assemble.go:101 and the
		// header name is reserved in internal/session/identity.go.
		Headers: map[string]string{"x-opencode-session": "{session}"},
		// Common default; configured/routing_graph.go:108-110 and
		// internal/upstream/profile.go LocalReasoningField.
		ReasoningField: "reasoning_content",
		Verified:       true,
	},
	{
		ID:        "commandcode",
		Name:      "Command Code",
		BaseURL:   "https://api.commandcode.ai/provider/v1",
		WireModel: "deepseek/deepseek-v4.1-flash",
		Limit:     configured.Limit{Context: 1_000_000, Output: 393_216},
		// configs/live-opencode-profiles.json "session_header": null.
		ReasoningField: "reasoning_content",
		Verified:       true,
	},
	{
		ID:        "deepseek",
		Name:      "DeepSeek",
		BaseURL:   "https://api.deepseek.com",
		WireModel: "deepseek-flash",
		Limit:     configured.Limit{Context: 1_000_000, Output: 384_000},
		// configs/live-opencode-profiles.json "session_header": null.
		ReasoningField: "reasoning_content",
		Verified:       true,
	},
	{
		ID:        "openrouter",
		Name:      "OpenRouter",
		BaseURL:   "https://openrouter.ai/api/v1",
		WireModel: "deepseek/deepseek-v4.1-flash",
		Limit:     configured.Limit{Context: 1_048_576, Output: 943_718},
		// OpenRouter reasoning_details and any backend pin are NOT_RUN
		// (design §10 item 2), so no special reasoning field or body is set: the
		// value below is the common opaque passthrough.
		ReasoningField: "reasoning_content",
		Verified:       false,
	},
	{
		ID:        "bigmodel",
		Name:      "智谱 BigModel",
		BaseURL:   "https://open.bigmodel.cn/api/coding/paas/v4",
		WireModel: PublicModel,
		Limit:     configured.Limit{Context: 1_000_000, Output: 128_000},
		// Live evidence 2026-11-04: the coding-plan endpoint answered
		// GET /models with an OpenAI data[] list and accepted chat completions
		// including the DeepSeek thinking overlay for glm-5.3-flash (HTTP 200).
		// Limits follow the working user configuration for that plan.
		ReasoningField: "reasoning_content",
		Verified:       true,
	},
	{
		ID:        "zai",
		Name:      "Z.ai",
		BaseURL:   "https://api.z.ai/api/paas/v4",
		WireModel: PublicModel,
		Limit:     configured.Limit{Context: 1_000_000, Output: 128_000},
		// Endpoint per the 3rd-magpie zai preset; no live key was available, so
		// the endpoint and limits stay unverified like OpenRouter.
		ReasoningField: "reasoning_content",
		Verified:       false,
	},
	{
		ID:        "amd-radeon-cloud",
		Name:      "AMD Radeon Cloud",
		BaseURL:   "https://developer.amd.com.cn/radeon/api/v1",
		WireModel: "DeepSeek-V4-Flash",
		Limit:     configured.Limit{Context: 1_000_000, Output: 384_000},
		// Live evidence 2026-11-04: chat completions for DeepSeek-V4-Flash
		// answered HTTP 200; thinking is switched by chat_template_kwargs (see
		// thinking.StyleChatTemplate) and the DeepSeek thinking field is
		// rejected. Streamed reasoning arrives as delta.reasoning and is relayed
		// unchanged; the gateway accepts reasoning_content in history.
		ReasoningField: "reasoning_content",
		ThinkingStyle:  thinking.StyleChatTemplate,
		Verified:       true,
	},
	{
		ID:        "zro",
		Name:      "Zro",
		BaseURL:   "https://zro.moonmath.ai/v1",
		WireModel: "deepseek-v4.1-flash",
		Limit:     configured.Limit{Context: 1_000_000, Output: 65_536},
		// Docs evidence 2026-11-19, no live key or probe:
		// https://zro.moonmath.ai/docs/api — Chat Completions and GET /models
		// under /v1 with a bearer key, streaming with usage in the final chunk,
		// tools; unsupported parameters are dropped rather than rejected.
		// https://zro.moonmath.ai/docs/models/deepseek-v4.1-flash — 1M context,
		// 64K (65536) max output, and the recommended default model.
		// Chat accepts reasoning_effort, reasoning or thinking (precedence
		// reasoning_effort > reasoning > thinking) and ignores unrecognized
		// reasoning fields, so the default DeepSeek wire shape is safe without a
		// new style; the entry stays unverified like the other docs-only presets.
		ReasoningField: "reasoning_content",
		Verified:       false,
	},
	{
		ID:        "ratecloud",
		Name:      "Rate Cloud",
		BaseURL:   "https://llm.rate-cloud.com/v1",
		WireModel: "deepseek-v4.1-flash",
		// Docs evidence 2026-11-27, no live key or probe:
		// https://rate-cloud.com/en/docs and /en/how-it-works — OpenAI-compatible
		// base https://llm.rate-cloud.com/v1 with Bearer auth; chat completions,
		// responses and GET /models are documented. Wire model ID
		// "deepseek-v4.1-flash" is listed verbatim in the official model table
		// and matches this router's PublicModel. The docs publish no context or
		// output ceiling, so the preset keeps the catalog's declared default
		// minimum (1M/64K) instead of claiming an undocumented higher bound;
		// per-provider concurrency and RPM live in provider/model limits.
		// Slots are account-scoped: mapping slots to model concurrency avoids
		// the measured slot-full 429. Unverified until a live key confirms the
		// exact slot-exhaustion rejection shape.
		Limit:          configured.Limit{Context: 1_000_000, Output: 65_536},
		ReasoningField: "reasoning_content",
		Verified:       false,
	},
	{
		ID:        "openscale",
		Name:      "OpenScale",
		BaseURL:   "https://api.openscale.so/v1",
		WireModel: "deepseek/deepseek-v4.1-flash",
		// Docs evidence 2026-11-27, no live key or probe:
		// https://openscale.so/docs + /docs/models + /docs/rate-limits +
		// /setup/opencode.md — OpenAI Chat Completions base
		// https://api.openscale.so/v1 with Bearer auth;
		// deepseek/deepseek-v4.1-flash is the documented plan model with
		// context 1,048,568 and output 384,000. Reasoning arrives in
		// reasoning_content and is billed as output tokens. X-Wait-For-Slot:
		// false opts out of server-side slot queuing so the router receives an
		// immediate 429 plan_slots_busy with Retry-After instead of blocking
		// upstream; capacity wait/failover stays local. Plan-key errors
		// (plan_ended, plan_payment_failed, model_not_in_plan) follow existing
		// account/quota paths. Unverified until a live key confirms the exact
		// 429 body and header shape.
		Limit:          configured.Limit{Context: 1_048_568, Output: 384_000},
		Headers:        map[string]string{"X-Wait-For-Slot": "false"},
		ReasoningField: "reasoning_content",
		Verified:       false,
	},
	{
		ID:        "openkodo",
		Name:      "OpenKodo",
		BaseURL:   "https://api.openkodo.dev/v1",
		WireModel: "deepseek-v4.1-flash-1017",
		// Docs evidence 2026-12-02, no live key or probe:
		// https://openkodo.dev/docs/api — OpenAI Chat Completions and Responses
		// share the https://api.openkodo.dev/v1 base; Anthropic Messages uses
		// https://api.openkodo.dev. Bearer auth; GET /v1/models is documented
		// with context_length and max_output_tokens. The same page shows
		// deepseek-v4.1-flash-1017 with context_length 1000000 and
		// max_output_tokens 65536. https://openkodo.dev/docs/models states every
		// catalog model supports up to 1,000,000 context tokens.
		// https://openkodo.dev/docs/getting-started documents the Chat
		// Completions curl and model switch by the model field. Thinking is
		// upstream-specific (thinking/reasoning_effort passthrough), so no
		// provider-specific body or thinking style is set; the common
		// reasoning_content field remains the opaque passthrough. Unverified
		// until a live key confirms the exact response shape and plan errors.
		Limit:          configured.Limit{Context: 1_000_000, Output: 65_536},
		ReasoningField: "reasoning_content",
		Verified:       false,
	},
}

// Builtins returns a deep copy of the frozen catalog so a caller can never mutate
// the package constants, including the header and body maps.
func Builtins() []Template {
	return cloneTemplates(builtinTemplates)
}

// Load returns the catalog for the current build. The product build ignores any
// test override; the routertest build applies the literal-loopback overlay
// compiled by override_routertest.go. Both paths return deep copies.
func Load() ([]Template, error) {
	return load()
}

func cloneTemplates(in []Template) []Template {
	out := make([]Template, len(in))
	for i, tpl := range in {
		out[i] = cloneTemplate(tpl)
	}
	return out
}

func cloneTemplate(tpl Template) Template {
	tpl.Headers = maps.Clone(tpl.Headers)
	tpl.Body = cloneBody(tpl.Body)
	return tpl
}

func cloneBody(body map[string]json.RawMessage) map[string]json.RawMessage {
	if body == nil {
		return nil
	}
	out := make(map[string]json.RawMessage, len(body))
	for key, value := range body {
		out[key] = append(json.RawMessage(nil), value...)
	}
	return out
}
