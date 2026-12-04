package upstream

import (
	"bytes"
	"encoding/json"
	"maps"
	"sort"
	"unicode/utf8"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
)

// AssembleBody applies top-level overlays and the saved Chat target policy.
// Raw values never pass through float64 or json.Marshal's compactor.
func AssembleBody(route configured.Route, raw json.RawMessage) (json.RawMessage, error) {
	return AssembleBodyWithin(route, raw, 0)
}

// AssembleBodyWithin is AssembleBody for a request admitted up to limit decoded
// bytes. The overlays can replace or add top-level values, so the assembled body
// is measured against the same limit.
func AssembleBodyWithin(route configured.Route, raw json.RawMessage, limit int64) (json.RawMessage, error) {
	body, _, err := AssembleBodyWithThinkingRequirementWithin(route, raw, limit)
	return body, err
}

// AssembleBodyWithThinkingRequirementWithin returns the Chat body and the
// thinking decision made while applying its target policy.
func AssembleBodyWithThinkingRequirementWithin(route configured.Route, raw json.RawMessage, limit int64) (json.RawMessage, ThinkingSendRequirement, error) {
	return assembleChatBody(route, raw, limit, true)
}

// AssembleChatTargetBody applies only the configured Chat target policy to a
// body the protocol codecs already converted to Chat Completions. Provider,
// model and endpoint overlays are deliberately not reapplied: they were applied
// to the source body before conversion, and a second application could inject
// source-protocol fields into the Chat wire body or change the selected model.
// Thinking, precision, stream_options and reasoning renaming share the legacy
// Chat path's implementation and order.
func AssembleChatTargetBody(route configured.Route, converted json.RawMessage) (json.RawMessage, error) {
	return AssembleChatTargetBodyWithin(route, converted, 0)
}

// AssembleChatTargetBodyWithin is AssembleChatTargetBody with the admitted body
// bound applied to the final body.
func AssembleChatTargetBodyWithin(route configured.Route, converted json.RawMessage, limit int64) (json.RawMessage, error) {
	body, _, err := AssembleChatTargetBodyWithThinkingRequirementWithin(route, converted, limit)
	return body, err
}

// AssembleChatTargetBodyWithThinkingRequirementWithin also returns the Chat
// policy decision, including defaults for a converted request with no intent.
func AssembleChatTargetBodyWithThinkingRequirementWithin(route configured.Route, converted json.RawMessage, limit int64) (json.RawMessage, ThinkingSendRequirement, error) {
	return assembleChatBody(route, converted, limit, false)
}

func assembleChatBody(route configured.Route, raw json.RawMessage, limit int64, applyOverlays bool) (json.RawMessage, ThinkingSendRequirement, error) {
	top, err := strictBodyObject(raw)
	if err != nil {
		return nil, ThinkingSendUnset, err
	}
	return assembleChatTop(route, top, limit, applyOverlays)
}

// CandidateSourceBody is the strictly parsed, read-only source shared by
// candidate assembly stages. Each assembly still validates its complete output.
type CandidateSourceBody struct {
	top map[string]json.RawMessage
}

func ParseCandidateSourceBody(raw json.RawMessage) (*CandidateSourceBody, error) {
	top, err := strictBodyObject(raw)
	if err != nil {
		return nil, err
	}
	return &CandidateSourceBody{top: top}, nil
}

// CandidateSourceBodyFromTop wraps an already strictly decoded top-level object.
// The caller retains ownership; CandidateSourceBody only reads it and copies on
// assembly.
func CandidateSourceBodyFromTop(top map[string]json.RawMessage) *CandidateSourceBody {
	return &CandidateSourceBody{top: top}
}

func (s *CandidateSourceBody) AssembleChatWithin(route configured.Route, limit int64) (json.RawMessage, ThinkingSendRequirement, error) {
	return assembleChatTop(route, maps.Clone(s.top), limit, true)
}

func (s *CandidateSourceBody) AssembleNativeWithin(route configured.Route, limit int64) (json.RawMessage, error) {
	return assembleNativeTop(route, maps.Clone(s.top), limit)
}

// AssembleChatTopWithin applies the same overlays, model rewrite, thinking
// policy and Chat target policy as AssembleChatWithin, but stops before the
// body is serialized and re-validated. Admission uses it to derive one
// candidate's exact top-level facts without allocating another full body.
// The returned map is owned by the caller and its raw values are read-only.
func (s *CandidateSourceBody) AssembleChatTopWithin(route configured.Route) (map[string]json.RawMessage, ThinkingSendRequirement, error) {
	top := maps.Clone(s.top)
	return assembleChatTopMembers(route, top)
}

// AssembleNativeTopWithin is AssembleNativeBodyWithin without the serialized
// candidate. It exists only for the source-only tool/media preflight.
func (s *CandidateSourceBody) AssembleNativeTopWithin(route configured.Route) (map[string]json.RawMessage, error) {
	top := maps.Clone(s.top)
	if err := applyConfiguredOverlays(top, route); err != nil {
		return nil, err
	}
	return top, nil
}

// StripThinkingWithin removes the source's governed thinking controls from the
// already strictly parsed source. It is the request-level equivalent of
// StripSourceThinking and avoids validating the same bytes again.
func (s *CandidateSourceBody) StripThinkingWithin(source protocol.ID) (json.RawMessage, error) {
	top := maps.Clone(s.top)
	if err := stripThinkingControls(source, top); err != nil {
		return nil, err
	}
	return marshalRawObject(top), nil
}

// StripThinkingTop removes the source's governed thinking controls from an
// already assembled top-level member map. Admission uses it to prove the final
// estimate body has no member the source analysis did not already account for.
func StripThinkingTop(source protocol.ID, top map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	out := maps.Clone(top)
	if err := stripThinkingControls(source, out); err != nil {
		return nil, err
	}
	return out, nil
}

// MarshalTop serializes one assembled top-level member map with the same
// deterministic key order and raw value bytes as the complete assembly.
func MarshalTop(top map[string]json.RawMessage) json.RawMessage {
	return marshalRawObject(top)
}

// RawObjectSize reports the exact byte length marshalRawObject would produce.
// It lets admission check a candidate's size before allocating its body.
func RawObjectSize(top map[string]json.RawMessage) int64 {
	size := int64(2) // '{' and '}'
	first := true
	for key, value := range top {
		if !first {
			size++ // comma
		}
		first = false
		size += int64(len(mustJSONString(key))) + 1 + int64(len(value))
	}
	return size
}

func assembleChatTop(route configured.Route, top map[string]json.RawMessage, limit int64, applyOverlays bool) (json.RawMessage, ThinkingSendRequirement, error) {
	if route.UpstreamModel == "" {
		return nil, ThinkingSendUnset, errf(CodeInvalidTarget, "upstream model is required")
	}
	top["model"] = mustJSONString(route.UpstreamModel)
	if applyOverlays {
		if err := applyConfiguredOverlays(top, route); err != nil {
			return nil, ThinkingSendUnset, err
		}
	}
	requirement, err := assembleChatThinkingAndPolicy(route, top)
	if err != nil {
		return nil, ThinkingSendUnset, err
	}
	body, err := finishChatBody(top, limit)
	if err != nil {
		return nil, ThinkingSendUnset, err
	}
	return body, requirement, nil
}

func assembleChatTopMembers(route configured.Route, top map[string]json.RawMessage) (map[string]json.RawMessage, ThinkingSendRequirement, error) {
	if route.UpstreamModel == "" {
		return nil, ThinkingSendUnset, errf(CodeInvalidTarget, "upstream model is required")
	}
	top["model"] = mustJSONString(route.UpstreamModel)
	if err := applyConfiguredOverlays(top, route); err != nil {
		return nil, ThinkingSendUnset, err
	}
	requirement, err := assembleChatThinkingAndPolicy(route, top)
	if err != nil {
		return nil, ThinkingSendUnset, err
	}
	return top, requirement, nil
}

func assembleChatThinkingAndPolicy(route configured.Route, top map[string]json.RawMessage) (ThinkingSendRequirement, error) {
	requirement, err := applyChatThinking(top, route)
	if err != nil {
		return ThinkingSendUnset, err
	}
	if err := applyChatTargetPolicy(top, route); err != nil {
		return ThinkingSendUnset, err
	}
	return requirement, nil
}

// applyChatTargetPolicy applies the rest of the policy after thinking is resolved.
func applyChatTargetPolicy(top map[string]json.RawMessage, route configured.Route) error {
	if err := applyOfficialChatTarget(top, route); err != nil {
		return err
	}
	if err := applyAccountPrecision(top, route); err != nil {
		return err
	}
	stream, err := bodyStream(top)
	if err != nil {
		return err
	}
	if rawOptions, exists := top["stream_options"]; exists {
		options, err := strictBodyObject(rawOptions)
		if err != nil {
			return errf(CodeInvalidBody, "stream_options must be an object")
		}
		if flag, exists := options["include_usage"]; exists {
			var include bool
			if isNull(flag) || json.Unmarshal(flag, &include) != nil {
				return errf(CodeInvalidBody, "include_usage must be a boolean")
			}
		} else if stream {
			options["include_usage"] = json.RawMessage(`true`)
			top["stream_options"] = marshalRawObject(options)
		}
	} else if stream {
		top["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}
	return renameReasoning(top, route.ReasoningField)
}

func finishChatBody(top map[string]json.RawMessage, limit int64) (json.RawMessage, error) {
	body := marshalRawObject(top)
	if limit <= 0 {
		limit = jsonstrict.MaxBytes
	}
	if int64(len(body)) > limit {
		return nil, errf(CodeTooLarge, "assembled body exceeds size limit")
	}
	// Standalone overlay values can fit the scanner limits while the completed
	// request does not. Enforce PrepareRequest's boundary before returning it.
	if _, err := strictBodyObject(body); err != nil {
		return nil, err
	}
	return body, nil
}

// NativeSourceOverlayRoute selects the overlays for source-protocol assembly.
// A direct Mistral Chat target owns configured metadata after conversion, so
// the source codec must not see that target-only overlay.
func NativeSourceOverlayRoute(route configured.Route) configured.Route {
	if mistralMetadataOverridden(route) && IsMistralChat(route) {
		route.ProviderBody = withoutBodyMember(route.ProviderBody, "metadata")
		route.ModelBody = withoutBodyMember(route.ModelBody, "metadata")
		route.EndpointBody = withoutBodyMember(route.EndpointBody, "metadata")
	}
	return route
}

// AssembleNativeSourceBodyWithin applies only the overlays the frozen source
// protocol should see. Conversion reapplies target-owned metadata afterward.
func AssembleNativeSourceBodyWithin(route configured.Route, raw json.RawMessage, limit int64) (json.RawMessage, error) {
	return AssembleNativeBodyWithin(NativeSourceOverlayRoute(route), raw, limit)
}

// withoutBodyMember returns overlay without one top-level member, keeping every
// other raw value and its byte identity. The input map is never mutated.
func withoutBodyMember(overlay map[string]json.RawMessage, key string) map[string]json.RawMessage {
	if _, ok := overlay[key]; !ok {
		return overlay
	}
	out := make(map[string]json.RawMessage, len(overlay)-1)
	for name, value := range overlay {
		if name != key {
			out[name] = value
		}
	}
	return out
}

// AssembleNativeBody applies only the configured provider, model and endpoint
// top-level overlays. Unlike AssembleBody it performs no Chat-only thinking,
// precision, stream or reasoning translation: the target codec owns those
// semantics after the frozen client protocol has been decoded.
func AssembleNativeBody(route configured.Route, raw json.RawMessage) (json.RawMessage, error) {
	return AssembleNativeBodyWithin(route, raw, 0)
}

// AssembleNativeBodyWithin is AssembleNativeBody with the admitted body bound.
func AssembleNativeBodyWithin(route configured.Route, raw json.RawMessage, limit int64) (json.RawMessage, error) {
	top, err := strictBodyObject(raw)
	if err != nil {
		return nil, err
	}
	return assembleNativeTop(route, top, limit)
}

func assembleNativeTop(route configured.Route, top map[string]json.RawMessage, limit int64) (json.RawMessage, error) {
	if err := applyConfiguredOverlays(top, route); err != nil {
		return nil, err
	}
	body := marshalRawObject(top)
	if limit <= 0 {
		limit = jsonstrict.MaxBytes
	}
	if int64(len(body)) > limit {
		return nil, errf(CodeTooLarge, "assembled body exceeds size limit")
	}
	if _, err := strictBodyObject(body); err != nil {
		return nil, err
	}
	return body, nil
}

// AssembleSystemOneBody applies the configured provider, model and endpoint
// overlays once, then forces the saved wire model. System One has no Chat
// template, thinking, precision or stream semantics, so those fields are never
// injected; a configured thinking level the decision wire cannot represent is
// rejected instead of being dropped. The returned body is the complete strict
// profile that may be sent, with state and question values left as raw tokens.
func AssembleSystemOneBody(route configured.Route, raw json.RawMessage) (json.RawMessage, error) {
	return AssembleSystemOneBodyWithin(route, raw, 0)
}

// AssembleSystemOneBodyWithin is AssembleSystemOneBody with the admitted body
// bound.
func AssembleSystemOneBodyWithin(route configured.Route, raw json.RawMessage, limit int64) (json.RawMessage, error) {
	if route.Thinking != "" && route.Thinking != thinking.Follow {
		return nil, errf(CodeInvalidTarget, "configured thinking cannot be represented by System One")
	}
	if route.UpstreamModel == "" {
		return nil, errf(CodeInvalidTarget, "upstream model is required")
	}
	top, err := strictBodyObject(raw)
	if err != nil {
		return nil, err
	}
	if err := applyConfiguredOverlays(top, route); err != nil {
		return nil, err
	}
	top["model"] = mustJSONString(route.UpstreamModel)
	body := marshalRawObject(top)
	if limit <= 0 {
		limit = jsonstrict.MaxBytes
	}
	// Overlay values can each fit while the completed request does not.
	if int64(len(body)) > limit {
		return nil, errf(CodeTooLarge, "assembled body exceeds size limit")
	}
	if err := protocol.ValidateSystemOneRequestWithin(body, limit); err != nil {
		return nil, errf(CodeInvalidBody, "assembled body does not match the System One profile")
	}
	return body, nil
}

// WrapSystemOneCloudflareBody wraps one fully validated and assembled System
// One body for Workers AI, keeping the mapped model and each raw input value.
func WrapSystemOneCloudflareBody(ordinary json.RawMessage, limits requestbudget.Limits) (json.RawMessage, error) {
	if err := limits.ReserveConservative(requestbudget.ConversionBound(int64(len(ordinary)))); err != nil {
		return nil, err
	}
	top, err := parseObject(ordinary)
	if err != nil {
		return nil, errf(CodeInvalidBody, "body does not match the System One profile")
	}
	model := top["model"]
	delete(top, "model")
	body := marshalRawObject(map[string]json.RawMessage{
		"input": marshalRawObject(top),
		"model": model,
	})
	if int64(len(body)) > limits.HardCapLimit() {
		return nil, errf(CodeTooLarge, "assembled body exceeds size limit")
	}
	if err := jsonstrict.CheckNoDuplicateKeys(body); err != nil {
		return nil, errf(CodeInvalidBody, "assembled body does not match the Cloudflare System One profile")
	}
	return body, nil
}

// applyConfiguredOverlays merges each configured scope in priority order. Raw
// values are validated but never re-encoded, so numbers and strings keep their
// original bytes.
func applyConfiguredOverlays(top map[string]json.RawMessage, route configured.Route) error {
	for _, overlay := range []map[string]json.RawMessage{route.ProviderBody, route.ModelBody, route.EndpointBody} {
		for key, value := range overlay {
			if !utf8.Valid(value) || jsonstrict.CheckNoDuplicateKeys(value) != nil {
				return errf(CodeInvalidBody, "configured body value is invalid")
			}
			top[key] = value
		}
	}
	return nil
}

// mergeChatTemplateKwargs sets the configured switch inside an inbound
// chat_template_kwargs object, keeping the client's other template arguments.
func mergeChatTemplateKwargs(inbound, configured json.RawMessage) (json.RawMessage, error) {
	if inbound == nil {
		return configured, nil
	}
	out, err := strictBodyObject(inbound)
	if err != nil {
		return nil, errf(CodeInvalidBody, "chat_template_kwargs must be an object")
	}
	set, err := strictBodyObject(configured)
	if err != nil {
		return nil, err
	}
	for key, value := range set {
		out[key] = value
	}
	return marshalRawObject(out), nil
}

// openRouterTemplateID is the frozen catalog template whose accounts may carry
// provider.quantizations. It matches the catalog credential validation.
const openRouterTemplateID = "openrouter"

// applyAccountPrecision is the single approved exception to the top-level
// overlay order (design §14.4): after inbound → template provider/model →
// endpoint overlays, the actual selected/bound account's precision is applied
// last. An OpenRouter account must have an object or absent effective provider;
// its canonical non-default quantizations replace any lower-priority value,
// other provider members are kept, a default (nil) removes every
// quantizations key, and an empty provider object is omitted. Any other
// template strips the whole top-level provider object so a shared body can
// never leak OpenRouter-specific options. Unrelated fields, the model, the
// reasoning rename and the strict JSON boundary are untouched.
func applyAccountPrecision(top map[string]json.RawMessage, route configured.Route) error {
	if route.TemplateID != openRouterTemplateID {
		delete(top, "provider")
		return nil
	}
	rawProvider, exists := top["provider"]
	if !exists {
		if len(route.OpenRouterQuantizations) == 0 {
			return nil
		}
		top["provider"] = marshalRawObject(map[string]json.RawMessage{"quantizations": marshalQuantizations(route.OpenRouterQuantizations)})
		return nil
	}
	provider, err := strictBodyObject(rawProvider)
	if err != nil {
		return errf(CodeInvalidBody, "provider must be an object")
	}
	if len(route.OpenRouterQuantizations) > 0 {
		provider["quantizations"] = marshalQuantizations(route.OpenRouterQuantizations)
	} else {
		delete(provider, "quantizations")
	}
	if len(provider) == 0 {
		delete(top, "provider")
	} else {
		top["provider"] = marshalRawObject(provider)
	}
	return nil
}

// marshalQuantizations renders the already-canonical account precision as a raw
// JSON string array without passing through a general re-encoder.
func marshalQuantizations(values []string) json.RawMessage {
	out := make([]byte, 0, len(values)*8+2)
	out = append(out, '[')
	for i, value := range values {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, mustJSONString(value)...)
	}
	out = append(out, ']')
	return out
}

// PrepareRequest is the Chat-only compatibility wrapper. It derives the mode
// from the frozen Chat body with the old rule and delegates to
// PrepareNativeRequest; native targets must call that function directly.
func PrepareRequest(route configured.Route, assembled json.RawMessage, credential, sessionHMAC string) (PreparedRequest, error) {
	if !credentials.ValidKey(credential) {
		return PreparedRequest{}, errf(CodeMissingCredential, "target credential is unavailable")
	}
	if route.API != "openai-compatible" {
		return PreparedRequest{}, errf(CodeInvalidTarget, "configured route is invalid")
	}
	top, err := strictBodyObject(assembled)
	if err != nil {
		return PreparedRequest{}, err
	}
	stream, err := bodyStream(top)
	if err != nil {
		return PreparedRequest{}, err
	}
	return PrepareNativeRequest(route, assembled, stream, credential, sessionHMAC)
}

func strictBodyObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return nil, errf(CodeInvalidBody, "chat body is not valid JSON")
	}
	return parseObject(raw)
}

func validConfiguredHeader(value string, max int) bool {
	if len(value) < 1 || len(value) > max {
		return false
	}
	for _, c := range []byte(value) {
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

func bodyStream(top map[string]json.RawMessage) (bool, error) {
	if raw, exists := top["stream"]; exists && isNull(raw) {
		return false, errf(CodeInvalidBody, "stream must be a boolean")
	}
	return optionalBool(top["stream"])
}

func marshalRawObject(top map[string]json.RawMessage) json.RawMessage {
	keys := make([]string, 0, len(top))
	for key := range top {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out bytes.Buffer
	out.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(mustJSONString(key))
		out.WriteByte(':')
		out.Write(top[key])
	}
	out.WriteByte('}')
	return out.Bytes()
}

func renameReasoning(top map[string]json.RawMessage, target string) error {
	if target == "" || target == "reasoning_content" {
		return nil
	}
	var messages []json.RawMessage
	if json.Unmarshal(top["messages"], &messages) != nil || len(messages) == 0 {
		return errf(CodeInvalidBody, "messages must be a nonempty array")
	}
	changed := false
	for i, raw := range messages {
		message, err := parseObject(raw)
		if err != nil {
			return err
		}
		if roleOf(message) != "assistant" {
			continue
		}
		value, exists := message["reasoning_content"]
		if !exists {
			continue
		}
		if _, collision := message[target]; collision {
			return errf(CodeReasoningFieldCollision, "assistant reasoning fields conflict")
		}
		message[target] = value
		delete(message, "reasoning_content")
		messages[i] = marshalRawObject(message)
		changed = true
	}
	if changed {
		var out bytes.Buffer
		out.WriteByte('[')
		for i, message := range messages {
			if i > 0 {
				out.WriteByte(',')
			}
			out.Write(message)
		}
		out.WriteByte(']')
		top["messages"] = out.Bytes()
	}
	return nil
}
