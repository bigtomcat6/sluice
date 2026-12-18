package upstream

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/jsonstrict"
	"sluice/internal/mistralkey"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
)

// PrepareNativeRequest builds one target's final URL, headers and frozen body.
// stream is the mode already frozen for the admitted request; this function
// never derives it from the body or lets a body value override it.
func PrepareNativeRequest(route configured.Route, assembled json.RawMessage, stream bool, credential, sessionHMAC string) (PreparedRequest, error) {
	return PrepareNativeRequestWithin(route, assembled, stream, credential, sessionHMAC, 0)
}

// PrepareNativeRequestWithin is PrepareNativeRequest with the admitted decoded
// bound for the frozen body. Assembly and privacy already charged it to the
// request hold; this only verifies the final size against the same bound.
func PrepareNativeRequestWithin(route configured.Route, assembled json.RawMessage, stream bool, credential, sessionHMAC string, limit int64) (PreparedRequest, error) {
	return prepareNativeRequest(route, assembled, stream, credential, sessionHMAC, limit, nil, false)
}

// PrepareNativeRequestWithLimits is PrepareNativeRequestWithin for a request
// that carries its shared reservation. A normalized Mistral Chat body reserves
// the conversion envelope against that reservation only when it actually
// inserts thinking text, so a plain or no-op body keeps its caller's smaller
// assembly reservation instead of paying for a rewrite it never performs.
func PrepareNativeRequestWithLimits(route configured.Route, assembled json.RawMessage, stream bool, credential, sessionHMAC string, limits requestbudget.Limits) (PreparedRequest, error) {
	limits = limits.Normalized()
	bodyLen := int64(len(assembled))
	reserve := func() error {
		return limits.ReserveConservative(requestbudget.ConversionBound(bodyLen))
	}
	return prepareNativeRequest(route, assembled, stream, credential, sessionHMAC, limits.HardCapLimit(), reserve, false)
}

// PrepareDecisionRequestWithLimits prepares one body that the Rust decision
// codec already translated and validated for this exact target. It reuses the
// ordinary path, headers and final size reservation but skips the second Go
// schema validation, which would otherwise apply the legacy System One text
// profile to a valid converted assets body.
func PrepareDecisionRequestWithLimits(route configured.Route, assembled json.RawMessage, stream bool, credential, sessionHMAC string, limits requestbudget.Limits) (PreparedRequest, error) {
	limits = limits.Normalized()
	bodyLen := int64(len(assembled))
	reserve := func() error {
		return limits.ReserveConservative(requestbudget.ConversionBound(bodyLen))
	}
	return prepareNativeRequest(route, assembled, stream, credential, sessionHMAC, limits.HardCapLimit(), reserve, true)
}

// prepareNativeRequest owns the shared preparation path; reserve is the
// optional bounded-expansion charge a normalization may need before it
// allocates its output.
func prepareNativeRequest(route configured.Route, assembled json.RawMessage, stream bool, credential, sessionHMAC string, limit int64, reserve func() error, translatedDecision bool) (PreparedRequest, error) {
	if !credentials.ValidKey(credential) {
		return PreparedRequest{}, errf(CodeMissingCredential, "target credential is unavailable")
	}
	id, ok := configured.ProtocolForAPI(route.API)
	if !ok {
		return PreparedRequest{}, errf(CodeInvalidTarget, "configured route is invalid")
	}
	base, err := configured.CanonicalBaseURL(route.BaseURL)
	if err != nil {
		base, err = configured.CanonicalModelBaseURL(route.BaseURL)
	}
	if err != nil {
		return PreparedRequest{}, errf(CodeInvalidTarget, "configured route is invalid")
	}
	// A body translated by the Rust decision codec has already been validated
	// against the exact target wire. The native System One profile must not
	// re-reject the codec's own output (for example convertible assets).
	if !translatedDecision {
		if err := ValidateNativeBodyWithin(id, assembled, stream, limit); err != nil {
			return PreparedRequest{}, err
		}
	}
	mistralChat := id == protocol.OpenAIChat && base == mistralChatBase
	if mistralChat {
		assembled, err = normalizeMistralChat(assembled, limit, reserve)
		if err != nil {
			return PreparedRequest{}, err
		}
	}
	// The vendor wire is the final authority: no client identity hint may be
	// reintroduced by a configured overlay or a converted body. This runs
	// before attribution so the generated quartet keeps Vibe's exact byte order
	// and cannot carry a client user_id.
	assembled, err = stripVendorIdentity(assembled, limit)
	if err != nil {
		return PreparedRequest{}, err
	}
	vibeAttribution := false
	if mistralChat && mistralkey.Kind(credential) == mistralkey.Chat {
		assembled, vibeAttribution, err = withVibeAttribution(assembled, limit)
		if err != nil {
			return PreparedRequest{}, err
		}
	}
	header, err := trustedInferenceHeaders(route, id, credential, stream, sessionHMAC)
	if err != nil {
		return PreparedRequest{}, err
	}
	reasoningField := ""
	if id == protocol.OpenAIChat {
		reasoningField = route.ReasoningField
	}
	path, err := nativeTargetPath(id, route.UpstreamModel, stream)
	if err != nil {
		return PreparedRequest{}, err
	}
	if route.SystemOneUpstreamFormat != "" {
		if id != protocol.SystemOne || route.SystemOneUpstreamFormat != protocol.SystemOneUpstreamCloudflare {
			return PreparedRequest{}, errf(CodeInvalidTarget, "configured route is invalid")
		}
		// Keep the ordinary body until the dispatcher's final policy checks.
		path = "/ai/run"
	}
	return PreparedRequest{
		URL: base + path, Header: header,
		Body: append([]byte(nil), assembled...), ExpectedStream: stream,
		ReasoningField: reasoningField, VibeAttribution: vibeAttribution,
	}, nil
}

// TrustedInferenceHeaders rebuilds the final vendor header map for route. It is
// the single allowlist for inference egress, exported so app dispatch and the
// standalone doctor can enforce it after an injected preparation path. It never
// copies an inbound header.
func TrustedInferenceHeaders(route configured.Route, credential string, stream bool, sessionHMAC string) (http.Header, error) {
	id, ok := configured.ProtocolForAPI(route.API)
	if !ok {
		return nil, errf(CodeInvalidTarget, "configured route is invalid")
	}
	return trustedInferenceHeaders(route, id, credential, stream, sessionHMAC)
}

// trustedInferenceHeaders builds the complete target header map. The protocol
// descriptor owns media, authentication and fixed compatibility headers. The
// selected OpenScale Chat preset owns the only preset compatibility option,
// always with its fixed value; no route header map entry is copied. Native
// protocols never inherit a template. Local credential, session, observation,
// RPC/tenant and forwarding categories are never copied.
func trustedInferenceHeaders(route configured.Route, id protocol.ID, credential string, stream bool, sessionHMAC string) (http.Header, error) {
	descriptor, ok := protocol.Lookup(id)
	if !ok {
		return nil, errf(CodeInvalidTarget, "configured route is invalid")
	}
	header := make(http.Header)
	header.Set("Content-Type", "application/json")
	accept := "application/json"
	if stream {
		accept = descriptor.StreamContentType
	}
	header.Set("Accept", accept)
	header.Set(descriptor.AuthHeader, descriptor.AuthPrefix+credential)
	for name, value := range descriptor.FixedHeaders {
		header.Set(name, value)
	}
	if id == protocol.OpenAIChat {
		if err := validateConfiguredHeaders(route.Headers, sessionHMAC); err != nil {
			return nil, err
		}
		if route.TemplateID == openScaleTemplateID {
			header.Set(openScaleWaitForSlotHeader, openScaleWaitForSlotValue)
		}
	}
	// Command Code requires a session ID on every provider API request,
	// whatever the wire protocol; its catalog template cannot express one and a
	// custom account has no header configuration. Derive it per target so the
	// same conversation keeps one value per account without linking accounts.
	if isCommandCodeBaseURL(route.BaseURL) {
		header.Set(commandCodeSessionHeader, commandCodeSessionID(sessionHMAC, route.ProviderID))
	}
	return header, nil
}

const (
	commandCodeBaseHost      = "api.commandcode.ai"
	commandCodeSessionHeader = "CommandCode-Session-Id"
	commandCodeSessionDomain = "sluice/commandcode-session/v1"
)

// isCommandCodeBaseURL matches only the exact configured host, ignoring case
// and port; lookalike prefix and suffix hosts do not match.
func isCommandCodeBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && strings.EqualFold(u.Hostname(), commandCodeBaseHost)
}

// commandCodeSessionID returns hex(HMAC-SHA256(sessionHMAC, domain || NUL ||
// providerID)). Empty sessionHMAC is not an error here: a fresh random 32-byte
// value keeps the request well-formed without ever exposing an empty value.
func commandCodeSessionID(sessionHMAC, providerID string) string {
	if sessionHMAC == "" {
		var nonce [32]byte
		_, _ = rand.Read(nonce[:])
		return hex.EncodeToString(nonce[:])
	}
	mac := hmac.New(sha256.New, []byte(sessionHMAC))
	mac.Write([]byte(commandCodeSessionDomain))
	mac.Write([]byte{0})
	mac.Write([]byte(providerID))
	return hex.EncodeToString(mac.Sum(nil))
}

// vendorIdentityFields are client identity hints with no trusted standalone
// replacement scope. They are removed from every final vendor body.
var vendorIdentityFields = []string{"prompt_cache_key", "safety_identifier", "user"}

// vendorReservedMetadata are the direct metadata members owned by the narrow
// Mistral Vibe exception plus the ordinary client user_id identity. No incoming
// or configured body may supply them: a verified Vibe target writes the four
// canonical values after this scrub, and every other target carries none.
var vendorReservedMetadata = []string{"user_id", "version", "call_type", "call_source", "host_kind"}

// stripVendorIdentity removes the client identity hints from one final vendor
// body. Only direct members of an object metadata value are removed; sibling
// members, nested lookalikes and a non-object metadata value stay untouched. A
// body with nothing to remove keeps its exact bytes.
func stripVendorIdentity(body json.RawMessage, limit int64) (json.RawMessage, error) {
	top, err := parseObject(body)
	if err != nil {
		return nil, err
	}
	changed := false
	for _, field := range vendorIdentityFields {
		if _, exists := top[field]; exists {
			delete(top, field)
			changed = true
		}
	}
	if raw, exists := top["metadata"]; exists && isJSONObject(raw) {
		metadata, err := parseObject(raw)
		if err != nil {
			return nil, err
		}
		metadataChanged := false
		for _, field := range vendorReservedMetadata {
			if _, exists := metadata[field]; exists {
				delete(metadata, field)
				metadataChanged = true
			}
		}
		if metadataChanged {
			top["metadata"] = marshalRawObject(metadata)
			changed = true
		}
	}
	if !changed {
		return body, nil
	}
	out := marshalRawObject(top)
	if limit <= 0 {
		limit = jsonstrict.MaxBytes
	}
	if int64(len(out)) > limit {
		return nil, errf(CodeTooLarge, "assembled body exceeds size limit")
	}
	return out, nil
}

// isJSONObject reports whether raw begins with an object delimiter. Syntax and
// duplicate-key errors are left to parseObject and the strict body boundary.
func isJSONObject(raw json.RawMessage) bool {
	for _, c := range raw {
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		case '{':
			return true
		default:
			return false
		}
	}
	return false
}

// ValidateNativeBody checks the final body's structure and that its native mode
// agrees with the frozen stream. It never returns or rewrites the mode.
func ValidateNativeBody(id protocol.ID, body json.RawMessage, stream bool) error {
	return ValidateNativeBodyWithin(id, body, stream, 0)
}

// ValidateNativeBodyWithin is ValidateNativeBody for a body admitted up to limit
// decoded bytes. Zero keeps the leaf default.
func ValidateNativeBodyWithin(id protocol.ID, body json.RawMessage, stream bool, limit int64) error {
	descriptor, ok := protocol.Lookup(id)
	if !ok {
		return errf(CodeInvalidTarget, "configured route is invalid")
	}
	if limit <= 0 {
		limit = jsonstrict.MaxBytes
	}
	if int64(len(body)) > limit {
		return errf(CodeTooLarge, "body exceeds size limit")
	}
	if id == protocol.SystemOne {
		// The decision wire is strictly non-streaming: the frozen mode must be
		// false even when the body carries no stream member, and any stream
		// member (including false or null) is outside the fixed profile.
		if stream {
			return errf(CodeInvalidBody, "System One does not support streaming")
		}
		if err := protocol.ValidateSystemOneRequestWithin(body, limit); err != nil {
			return errf(CodeInvalidBody, "body does not match the System One profile")
		}
		return nil
	}
	if descriptor.Family == protocol.FamilyDecision {
		// The Rust codec already validated this exact translated body. This
		// final guard repeats the shared envelope facts only: one complete
		// non-streaming JSON object with the target model.
		if stream {
			return errf(CodeInvalidBody, "decision protocols do not support streaming")
		}
		top, err := strictBodyObject(body)
		if err != nil {
			return err
		}
		if _, exists := top["stream"]; exists {
			return errf(CodeInvalidBody, "decision protocols do not support streaming")
		}
		if raw, exists := top["model"]; !exists || isNull(raw) {
			return errf(CodeInvalidBody, "decision body has no model")
		}
		return nil
	}
	top, err := strictBodyObject(body)
	if err != nil {
		return err
	}
	if descriptor.ModelInPath {
		if _, exists := top["model"]; exists {
			return errf(CodeInvalidBody, "model is selected by the target path")
		}
	}
	if descriptor.StreamInPath {
		if _, exists := top["stream"]; exists {
			return errf(CodeInvalidBody, "stream is selected by the target path")
		}
		return nil
	}
	bodyStream := descriptor.DefaultStream
	if raw, exists := top["stream"]; exists {
		if isNull(raw) {
			return errf(CodeInvalidBody, "stream must be a boolean")
		}
		value, err := optionalBool(raw)
		if err != nil {
			return err
		}
		bodyStream = value
	}
	if bodyStream != stream {
		return errf(CodeInvalidBody, "body stream mode does not match the frozen mode")
	}
	return nil
}

// openScaleTemplateID is the frozen catalog preset that owns the
// X-Wait-For-Slot Chat compatibility option. TemplateID is trusted catalog
// provenance set when the account was created from the preset; a custom
// account ID or a matching base URL cannot opt in.
const openScaleTemplateID = "openscale"

// The OpenScale preset documents this fixed opt-out. Reading the value from a
// route header map would let any printable value override it.
const (
	openScaleWaitForSlotHeader = "X-Wait-For-Slot"
	openScaleWaitForSlotValue  = "false"
)

// validateConfiguredHeaders checks the compiled route/template header map. No
// map value is copied to the vendor wire: a value that depends on the inbound
// session still requires a valid HMAC, so a missing session fails closed
// instead of silently changing the target request.
func validateConfiguredHeaders(configuredHeaders map[string]string, sessionHMAC string) error {
	for _, value := range configuredHeaders {
		if strings.Contains(strings.ToLower(value), "{session}") && !validConfiguredHeader(sessionHMAC, 256) {
			return errf(CodeMissingSession, "session HMAC is required")
		}
	}
	return nil
}

func nativeTargetPath(id protocol.ID, model string, stream bool) (string, error) {
	switch id {
	case protocol.OpenAIChat:
		return "/chat/completions", nil
	case protocol.OpenAIResponses:
		return "/responses", nil
	case protocol.AnthropicMessages:
		return "/v1/messages", nil
	case protocol.Ollama:
		return "/api/chat", nil
	case protocol.Gemini:
		wire, err := geminiWireModel(model)
		if err != nil {
			return "", err
		}
		if stream {
			return "/models/" + wire + ":streamGenerateContent?alt=sse", nil
		}
		return "/models/" + wire + ":generateContent", nil
	case protocol.SystemOne:
		if stream {
			return "", errf(CodeInvalidBody, "System One does not support streaming")
		}
		return "/systemone", nil
	case protocol.OpenAIDecisions:
		if stream {
			return "", errf(CodeInvalidBody, "decision protocols do not support streaming")
		}
		return "/decisions", nil
	case protocol.GeminiDecisions:
		if stream {
			return "", errf(CodeInvalidBody, "decision protocols do not support streaming")
		}
		return "/decisions", nil
	case protocol.OpenRouterDecisions:
		if stream {
			return "", errf(CodeInvalidBody, "decision protocols do not support streaming")
		}
		return "/alpha/decisions", nil
	}
	return "", errf(CodeInvalidTarget, "configured route is invalid")
}

// geminiWireModel keeps exactly one optional models/ prefix and percent-encodes
// every byte outside the unreserved set, so a wire model cannot add a method,
// query or path segment.
func geminiWireModel(model string) (string, error) {
	wire := strings.TrimPrefix(model, "models/")
	if wire == "" || !utf8.ValidString(wire) || wire == "." || wire == ".." || strings.ContainsAny(wire, `/\`) {
		return "", errf(CodeInvalidTarget, "configured Gemini model is invalid")
	}
	var out strings.Builder
	out.Grow(len(wire) * 3)
	for i := 0; i < len(wire); i++ {
		c := wire[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' ||
			c == '-' || c == '.' || c == '_' || c == '~' {
			out.WriteByte(c)
			continue
		}
		out.WriteByte('%')
		out.WriteByte("0123456789ABCDEF"[c>>4])
		out.WriteByte("0123456789ABCDEF"[c&0x0f])
	}
	return out.String(), nil
}
