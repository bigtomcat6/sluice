package upstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"sluice/internal/configured"
	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
)

// FailureClass is the finite internal reason for one upstream failure. It is
// never derived from an upstream string and is not a public error code.
type FailureClass uint8

const (
	FailureNone FailureClass = iota
	FailureRequest
	FailureContext
	FailureContent
	FailureUnknown401
	FailureUnknown402
	FailureUnknown403
	FailureUnknown404
	FailureTemporary
	FailureRateLimit
	FailureModel
	FailureCapability
	FailureCredential
	FailureAccount
	FailureQuota
)

// FailureEvidence records how the reason was established.
type FailureEvidence uint8

const (
	EvidenceNone FailureEvidence = iota
	EvidenceHTTPStatus
	EvidenceChatProtocol
	EvidenceVendorRule
	EvidenceNativeProtocol
)

// FailureScope limits which health identity may record the failure.
type FailureScope uint8

const (
	ScopeNone FailureScope = iota
	ScopeCandidate
	ScopeCredential
)

// Penalty is the fixed cooling tier selected for a failure.
type Penalty uint8

const (
	PenaltyNone Penalty = iota
	PenaltyT30
	PenaltyR
	PenaltyC60
	PenaltyA300
)

// ErrorEnvelopeKind limits a rule to the shape and context it was verified for.
type ErrorEnvelopeKind uint8

const (
	EnvelopeHTTP ErrorEnvelopeKind = iota
	EnvelopeChat
	EnvelopeSSE
	// Native protocol error envelopes. Each is valid only for the protocol
	// selected by the frozen provider API, never by the body's own claim.
	EnvelopeResponses
	EnvelopeMessages
	EnvelopeGemini
	EnvelopeOllama
)

// ClassMask is a bitset of FailureClass values; bit N represents class N.
type ClassMask uint64

const (
	// maxFailureObservationBytes is the complete error-body bound. Reading one
	// extra byte distinguishes a real EOF from LimitReader's artificial EOF.
	maxFailureObservationBytes = 64 << 10

	// A final verified business success covers ordinary candidate availability,
	// including rate limits, unknown statuses, model/capability failures and the
	// unclassified 400/422 request rejection that carries a candidate penalty.
	// Credential rate limits and quota still require explicit scoped proof.
	ordinaryCandidateRecovery ClassMask = 1<<uint(FailureRequest) |
		1<<uint(FailureTemporary) |
		1<<uint(FailureRateLimit) |
		1<<uint(FailureUnknown401) |
		1<<uint(FailureUnknown402) |
		1<<uint(FailureUnknown403) |
		1<<uint(FailureUnknown404) |
		1<<uint(FailureModel) |
		1<<uint(FailureCapability)

	recoverableFailureClasses ClassMask = (1<<(uint(FailureQuota)+1) - 1) &^ (1 << uint(FailureNone))
)

var (
	errFailureBodyRead     = errors.New("upstream failure body read failed")
	errFailureBodyTooLarge = errors.New("upstream failure body exceeds the 65536-byte limit")
)

// RecoveryEvidence carries the independently fenced candidate and credential
// class coverage proven by one verified business success.
type RecoveryEvidence struct {
	Candidate  ClassMask
	Credential ClassMask
}

// Failure is one finite classification result.
type Failure struct {
	Class       FailureClass
	Evidence    FailureEvidence
	Scope       FailureScope
	Penalty     Penalty
	CanFallback bool
	// Ambiguous403 marks a 403 whose finite meaning does not prove a shared
	// credential or account failure: a bare status, or an exact native
	// permission denial whose cause can be specific to the calling client. The
	// health layer may treat it as a client-scoped rejection. Explicit
	// credential/account 403 meanings keep their established shared cooldown.
	Ambiguous403 bool
}

// FailureObservation is the bounded observation of one non-2xx HTTP rejection.
// RawUsage is the original usage value only; the body itself is discarded.
// ContextOverflow is the client mapping for genuine context evidence within the
// legacy 400/413/422 statuses: the structured context code/type already
// recognized by Failure, or one documented context-window phrase on a
// Chat-compatible API. An explicit body-size signal wins over prose, and a JSON
// body is matched only on its actual error message. A bare or unclassified 413
// is a body-size rejection and never sets it. RateLimitSignal is the independent
// short-resend signal: a real 429 whose body carried unambiguous, structured
// request/token throttling vocabulary. Neither signal changes Failure or the
// ordinary failover classification.
type FailureObservation struct {
	Failure         Failure
	RawUsage        json.RawMessage
	ContextOverflow bool
	RateLimitSignal bool
	// QuotaSignal independently reports one exact structured quota or billing
	// exhaustion marker in a complete bounded 402/429 unit. Like
	// RateLimitSignal it never changes Failure, fallback eligibility or health;
	// the account-wide gate may use it as immediate exhaustion evidence. Prose,
	// generic RESOURCE_EXHAUSTED, unknown codes and request-local statuses prove
	// nothing on their own.
	QuotaSignal bool
	// InsufficientCredits is the verified Command Code denial: a 400 from the
	// official upstream with the exact vendor message and BAD_REQUEST code. It
	// is not a machine quota code, so it never becomes FailureQuota or
	// QuotaSignal. The observation keeps a neutral Failure (no class, scope or
	// health penalty); the account-wide gate uses it for the repeated
	// low-quota path, and the dispatcher may move one uncommitted request to
	// the next ordinary candidate. It never applies to another provider,
	// status, code or prose.
	InsufficientCredits bool
	// ImageRefusalVeto lets an explicit rejection win over a coincidental
	// image-capability phrase without changing ordinary failure classification.
	ImageRefusalVeto bool
	// RequestBodyTooLarge is the exact structured request-body-size marker
	// (request_too_large and its finite synonyms). It is deliberately separate
	// from ImageRefusalVeto: it is terminal and health-neutral without making
	// content, context or quota vetoes terminal. The ordinary failure
	// classification and client mapping stay unchanged.
	RequestBodyTooLarge bool
	// UnknownField is the single exact allowlisted field and finite location
	// this complete 400/422 unit proves was rejected as unknown. It is
	// memory-only evidence for a later in-memory decision, never a value or
	// message, and it keeps the ordinary Failure classification unchanged.
	UnknownField UnknownFieldSignal
	// InvalidEncryptedContent marks the exact OpenAI 400 error code for sealed
	// reasoning that the selected target could not decrypt. It is a
	// request-history mismatch, not endpoint illness. Like the other signals it
	// never changes Failure or fallback eligibility by itself.
	InvalidEncryptedContent bool
}

// failureRule is the test-only injection seam for finite, provider-scoped
// rules. Production construction never supplies a rule while no vendor source
// has been admitted by the approved plan.
type failureRule struct {
	applies  func(configured.ProviderSpec) bool
	failure  func(ErrorEnvelopeKind, int, map[string]json.RawMessage) (Failure, bool)
	recovery func(map[string]json.RawMessage) RecoveryEvidence
}

// FailureClassifier holds only the finite static rules selected for one frozen
// provider configuration. It never retains the ProviderSpec or a credential.
type FailureClassifier struct {
	protocol protocol.ID
	rules    []failureRule
	// Cloudflare platform error bodies are opaque even on HTTP rejections.
	cloudflareSystemOne bool
	// commandCode is set only for the verified official Command Code upstream.
	// It gates one vendor-owned denial shape; no other provider inherits it.
	commandCode bool
}

// productionFailureRules is intentionally empty: this plan admits no real
// vendor rule and provides no runtime registration or configuration path.
// Native protocol vocabulary is fixed in native_failure.go instead.
var productionFailureRules []failureRule

// NewFailureClassifier binds the production rule set to a frozen saved
// provider configuration.
func NewFailureClassifier(p configured.ProviderSpec) FailureClassifier {
	return newFailureClassifier(p, productionFailureRules)
}

func newFailureClassifier(p configured.ProviderSpec, rules []failureRule) FailureClassifier {
	selected := make([]failureRule, 0, len(rules))
	for _, rule := range rules {
		if rule.applies != nil && !rule.applies(p) {
			continue
		}
		// Only the selected behavior is retained; the applicability predicate
		// and the ProviderSpec it inspected are not part of the classifier.
		selected = append(selected, failureRule{failure: rule.failure, recovery: rule.recovery})
	}
	return FailureClassifier{protocol: nativeProtocolForAPI(p.API), rules: selected, commandCode: isCommandCodeUpstream(p.BaseURL), cloudflareSystemOne: p.SystemOneUpstreamFormat == protocol.SystemOneUpstreamCloudflare}
}

// ReadHTTPFailure observes one non-2xx response body within the fixed bound. A
// read failure or an oversized body returns a fixed local error and no semantic
// prefix; a complete but invalid body keeps the status fallback with no error.
func ReadHTTPFailure(body io.Reader, status int, classifier FailureClassifier) (FailureObservation, error) {
	observation, _, err := readHTTPFailure(body, status, classifier, nil)
	return observation, err
}

// ReadHTTPFailureMessage is ReadHTTPFailure with the protocol-owned error
// message of one fully decoded, bounded error unit when one was recognized.
// The message is transient memory-only evidence: the caller must sanitize and
// bound it before any detail-only retention, and must never persist, log or
// return it to a client.
func ReadHTTPFailureMessage(body io.Reader, status int, classifier FailureClassifier) (FailureObservation, string, error) {
	return readHTTPFailure(body, status, classifier, nil)
}

func readHTTPFailure(body io.Reader, status int, classifier FailureClassifier, project FailureProjector) (FailureObservation, string, error) {
	// A bare 413 is a body-size or unclassified rejection: without a complete
	// bounded body it keeps the generic status mapping and never becomes
	// context. An unreadable or oversized body therefore carries no semantic
	// flag.
	statusOnly := FailureObservation{}
	if body == nil {
		return statusOnly, "", errFailureBodyRead
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxFailureObservationBytes+1))
	if err != nil {
		return statusOnly, "", errFailureBodyRead
	}
	if len(raw) > maxFailureObservationBytes {
		return statusOnly, "", errFailureBodyTooLarge
	}
	if classifier.cloudflareSystemOne {
		return FailureObservation{Failure: classifier.classify(EnvelopeHTTP, status, nil, nil, false)}, "", nil
	}

	if project != nil {
		// An independent projector replaces the Go parser after the shared
		// bound and opaque-body check; it must not read the unit again.
		evidence, err := project(raw)
		if err != nil {
			return statusOnly, "", errFailureProjection
		}
		failure := ApplyProjectedFailure(
			evidence.Class,
			evidence.Evidence,
			evidence.Ambiguous403,
			EnvelopeHTTP,
			status,
		)
		quotaSignal := evidence.QuotaSignal && !isVetoClass(failure.Class)
		insufficientCredits := classifier.AcceptsProjectedInsufficientCredits(status, failure, evidence.InsufficientCreditsShape)
		// Request-local and vendor-denial evidence owns its local
		// classification policy. Keeping the status-derived request class here
		// would grant the generic 400/422 candidate penalty that these signals
		// deliberately suppress; the dispatcher's gated move is separate.
		if insufficientCredits || !evidence.UnknownField.IsZero() && statusRequestFailure(failure, status) {
			failure = Failure{}
		}
		return FailureObservation{
			Failure:                 failure,
			RawUsage:                cloneRawMessage(evidence.RawUsage),
			ContextOverflow:         evidence.ContextOverflow,
			RateLimitSignal:         evidence.RateLimitSignal,
			QuotaSignal:             quotaSignal,
			InsufficientCredits:     insufficientCredits,
			ImageRefusalVeto:        evidence.ImageRefusalVeto,
			RequestBodyTooLarge:     evidence.RequestBodyTooLarge,
			UnknownField:            evidence.UnknownField,
			InvalidEncryptedContent: evidence.InvalidEncryptedContent,
		}, evidence.UpstreamMessage, nil
	}

	top, legacyRawText := strictFailureObject(raw)
	if top == nil {
		text := ""
		if legacyRawText {
			text = string(raw)
		}
		failure := classifier.classify(EnvelopeHTTP, status, nil, nil, false)
		return FailureObservation{
			Failure:         failure,
			ContextOverflow: classifier.contextOverflow(status, failure, "", text, false),
		}, "", nil
	}

	envelope, envelopeOK := failureErrorObject(top)
	code, explicitBodySize := legacyContextEvidence(top, envelope, envelopeOK)
	upstreamMessage, _ := upstreamErrorMessage(top)
	failure := classifier.classify(EnvelopeHTTP, status, top, envelope, envelopeOK)
	contextOverflow := classifier.contextOverflow(status, failure, code, upstreamMessage, explicitBodySize)
	quotaSignal := quota429Signal(status, top, envelope, envelopeOK) && !isVetoClass(failure.Class)
	imageRefusalVeto := imageRefusalVeto(top, envelope, failure.Class)
	unknownField := unknownFieldSignal(status, top)
	insufficientCredits := classifier.commandCode &&
		commandCodeInsufficientCredits(status, failure, top, envelope, envelopeOK)
	// Request-local and vendor-denial evidence owns its local classification
	// policy. Keeping the status-derived request class here would grant the
	// generic 400/422 candidate penalty that these signals deliberately
	// suppress; the dispatcher's gated move is separate.
	if insufficientCredits || !unknownField.IsZero() && statusRequestFailure(failure, status) {
		failure = Failure{}
	}
	return FailureObservation{
		Failure:                 failure,
		RawUsage:                cloneRawMessage(top["usage"]),
		ContextOverflow:         contextOverflow,
		RateLimitSignal:         rateLimit429Signal(status, top, envelope, envelopeOK),
		QuotaSignal:             quotaSignal,
		ImageRefusalVeto:        imageRefusalVeto,
		RequestBodyTooLarge:     explicitBodySize,
		UnknownField:            unknownField,
		InvalidEncryptedContent: invalidEncryptedContent(status, top, envelope, envelopeOK),
		InsufficientCredits:     insufficientCredits,
	}, upstreamMessage, nil
}

// statusRequestFailure reports the bare status policy for an ordinary 400/422.
// A structured class keeps its own evidence and is never suppressed by a
// request-local signal.
func statusRequestFailure(failure Failure, status int) bool {
	return (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) &&
		failure.Class == FailureRequest && failure.Evidence == EvidenceHTTPStatus
}

// invalidEncryptedContent reports the exact OpenAI 400 error code for a sealed
// reasoning item the selected target could not decrypt. The code must be a
// string in the recognized error object or at the top level. Any other status,
// code spelling or malformed unit proves nothing.
func invalidEncryptedContent(status int, top, envelope map[string]json.RawMessage, envelopeOK bool) bool {
	if status != http.StatusBadRequest {
		return false
	}
	if envelopeOK && rawString(envelope["code"]) == "invalid_encrypted_content" {
		return true
	}
	return top != nil && rawString(top["code"]) == "invalid_encrypted_content"
}

// InvalidEncryptedContent reports the same finite 400 mismatch from one
// complete bounded error body. It is the dispatcher's pre-commit retry gate;
// it classifies no failure and retains no body or message.
func InvalidEncryptedContent(status int, unit []byte) bool {
	if status != http.StatusBadRequest || len(unit) == 0 || len(unit) > maxFailureObservationBytes {
		return false
	}
	top, legacy := strictFailureObject(unit)
	if top == nil || legacy {
		return false
	}
	envelope, envelopeOK := failureErrorObject(top)
	return invalidEncryptedContent(status, top, envelope, envelopeOK)
}

func imageRefusalVeto(top, envelope map[string]json.RawMessage, class FailureClass) bool {
	switch class {
	case FailureContext, FailureContent, FailureQuota:
		return true
	}
	for _, object := range []map[string]json.RawMessage{top, envelope} {
		for _, field := range []string{"code", "type"} {
			switch rawString(object[field]) {
			case "content_policy_violation", "content_filter", "insufficient_quota", "quota_exceeded", "insufficient_balance", "insufficient_credits":
				return true
			}
		}
	}
	return requestBodySizeSignal(top, envelope)
}

// rateLimit429Signal reports whether one bounded error unit independently proves
// request/token throttling: a real HTTP 429 whose recognized error fields carry
// one exact structured rate-limit token. It is deliberately narrower than
// Failure, which keeps its ordinary classification. Known quota or billing
// markers in the same unit win. Generic exhaustion (including Gemini's
// RESOURCE_EXHAUSTED), prose and unknown codes prove nothing on their own.
func rateLimit429Signal(status int, top, envelope map[string]json.RawMessage, envelopeOK bool) bool {
	if status != http.StatusTooManyRequests {
		return false
	}
	rate, quota := false, false
	observe := func(object map[string]json.RawMessage) {
		if object == nil {
			return
		}
		for _, field := range []string{"code", "type", "status"} {
			switch rawString(object[field]) {
			case "rate_limit_exceeded", "rate_limit_error":
				rate = true
			case "insufficient_quota", "quota_exceeded", "insufficient_balance", "insufficient_credits",
				"billing_error", "billing_hard_limit_reached":
				quota = true
			}
		}
	}
	observe(top)
	if envelopeOK {
		observe(envelope)
	}
	return rate && !quota
}

// quota429Signal reports one exact machine-readable quota/billing exhaustion
// marker in a complete bounded 402/429 unit. It is independent evidence for the
// account gate, not a change to Failure: fallback eligibility, health penalties
// and client messages stay exactly as the ordinary classification produced.
// Generic throttling tokens and prose never qualify.
func quota429Signal(status int, top, envelope map[string]json.RawMessage, envelopeOK bool) bool {
	if status != http.StatusPaymentRequired && status != http.StatusTooManyRequests {
		return false
	}
	found := false
	observe := func(object map[string]json.RawMessage) {
		if object == nil {
			return
		}
		for _, field := range []string{"code", "type", "status"} {
			switch rawString(object[field]) {
			// quota_exceeded is deliberately absent: it can mean a per-request
			// or per-minute quota rather than an account allowance, so it stays
			// on the ambiguous repeated-failure path with a report.
			case "insufficient_quota", "insufficient_balance", "insufficient_credits",
				"billing_error", "billing_hard_limit_reached":
				found = true
			}
		}
	}
	observe(top)
	if envelopeOK {
		observe(envelope)
	}
	return found
}

// CommandCode's verified insufficient-credits denial. The public report
// CommandCodeAI/command-code#1081 shows the billing endpoints reporting a
// healthy account while every completion is rejected with exactly this body.
// The body is a request-shaped 400, so it must never become FailureQuota or
// QuotaSignal.
const commandCodeInsufficientCreditsMessage = "You have insufficient credits to make this request. Please purchase more credits to continue using the service."

// isCommandCodeUpstream accepts only the official Command Code inference base.
// A custom provider pointing elsewhere never inherits this vendor rule.
func isCommandCodeUpstream(base string) bool {
	return strings.EqualFold(strings.TrimSuffix(base, "/"), "https://api.commandcode.ai/provider/v1")
}

// commandCodeInsufficientCredits matches the one verified denial: HTTP 400 with
// exactly the vendor message, request type and code in the owned error object.
// The public report shows both the top-level and nested `error` shapes, so
// either one owned object may carry the triple; any other status, code, shape or
// prose proves nothing. A context/content/quota veto is never overridden; an
// ordinary request class is exactly the shape this denial has.
func commandCodeInsufficientCredits(status int, failure Failure, top, envelope map[string]json.RawMessage, envelopeOK bool) bool {
	if status != http.StatusBadRequest || failure.Class == FailureContext ||
		failure.Class == FailureContent || failure.Class == FailureQuota {
		return false
	}
	objects := []map[string]json.RawMessage{top}
	if envelopeOK {
		objects = append(objects, envelope)
	}
	for _, object := range objects {
		if object == nil {
			continue
		}
		if rawString(object["code"]) != "BAD_REQUEST" || rawString(object["type"]) != "invalid_request_error" {
			continue
		}
		if message, ok := failureStringField(object["message"]); ok && message == commandCodeInsufficientCreditsMessage {
			return true
		}
	}
	return false
}

// ExtractUpstreamErrorMessage returns the protocol-owned error message of one
// complete bounded error unit. The unit must decode fully as one strict JSON
// object; a malformed, duplicate-key, invalid-Unicode or oversized unit, or a
// unit without a recognized message field, yields no message. The value is
// never retained beyond the caller's transient use.
func ExtractUpstreamErrorMessage(unit []byte) (string, bool) {
	if len(unit) == 0 || len(unit) > maxFailureObservationBytes {
		return "", false
	}
	top, _ := strictFailureObject(unit)
	if top == nil {
		return "", false
	}
	return upstreamErrorMessage(top)
}

// upstreamErrorMessage reads only the frozen protocols' error message field:
// a top-level error object's message, a top-level string error (Ollama), the
// nested error object of a Responses response.failed envelope, and a typed
// Responses error event's top-level message. No other body text participates.
func upstreamErrorMessage(top map[string]json.RawMessage) (string, bool) {
	if top == nil {
		return "", false
	}
	if raw, exists := top["error"]; exists && !isNull(raw) {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			if text != "" {
				return text, true
			}
			return "", false
		}
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil {
			return "", false
		}
		if message, ok := failureStringField(object["message"]); ok && message != "" {
			return message, true
		}
		return "", false
	}
	if raw, exists := top["response"]; exists && !isNull(raw) {
		var response map[string]json.RawMessage
		if json.Unmarshal(raw, &response) != nil {
			return "", false
		}
		if rawError, exists := response["error"]; exists && !isNull(rawError) {
			var object map[string]json.RawMessage
			if json.Unmarshal(rawError, &object) != nil {
				return "", false
			}
			if message, ok := failureStringField(object["message"]); ok && message != "" {
				return message, true
			}
		}
	}
	if rawString(top["type"]) == "error" {
		if message, ok := failureStringField(top["message"]); ok && message != "" {
			return message, true
		}
	}
	return "", false
}

// ClassifyErrorEnvelope classifies an already recognized Chat, SSE or native
// protocol error view. The view is never allowed to grant fallback, including
// for an HTTP 200 envelope or a post-commit stream error.
func (c FailureClassifier) ClassifyErrorEnvelope(kind ErrorEnvelopeKind, status int, data []byte) Failure {
	if len(data) == 0 || len(data) > maxFailureObservationBytes {
		return Failure{}
	}
	top, _ := strictFailureObject(data)
	if top == nil {
		return Failure{}
	}
	envelope, envelopeOK := failureErrorObject(top)
	if isNativeEnvelopeKind(kind) {
		failure, ok := c.nativeFailure(kind, status, top, envelope, envelopeOK)
		if !ok {
			return Failure{}
		}
		return finalizeFailure(failure, kind, status)
	}
	if !envelopeOK {
		return Failure{}
	}
	return c.classify(kind, status, top, envelope, true)
}

// VerifiedSuccessEvidence is the coverage a validated business success proves
// without reading the source body. Production admits no vendor recovery rule,
// so this is the complete configured coverage; a typed codec that never parses
// the raw body can still publish it.
func VerifiedSuccessEvidence() RecoveryEvidence {
	return RecoveryEvidence{Candidate: ordinaryCandidateRecovery}
}

// SuccessEvidence returns recovery coverage proven by a verified business
// success. Ordinary candidate availability is always covered; vendor rules may
// add only their explicitly verified scope. It never retains the observed bytes.
func (c FailureClassifier) SuccessEvidence(data []byte) RecoveryEvidence {
	evidence := RecoveryEvidence{Candidate: ordinaryCandidateRecovery}
	if len(data) == 0 || len(data) > maxFailureObservationBytes {
		return evidence
	}
	top, _ := strictFailureObject(data)
	if top == nil {
		return evidence
	}
	for _, rule := range c.rules {
		if rule.recovery == nil {
			continue
		}
		ruleEvidence := rule.recovery(top)
		evidence.Candidate |= ruleEvidence.Candidate & recoverableFailureClasses
		evidence.Credential |= ruleEvidence.Credential & recoverableFailureClasses
	}
	return evidence
}

// contextOverflow decides the client's context mapping from observed evidence.
// A recognized structured context veto qualifies for Chat and native protocols,
// but only within the legacy 400/413/422 client-mapping statuses. An explicit
// structured body-size signal always keeps the generic rejection, and the
// documented Chat phrase vocabulary is matched only on the actual error message.
// A bare or unclassified 413 has neither and keeps the generic rejection.
func (c FailureClassifier) contextOverflow(status int, failure Failure, code, text string, explicitBodySize bool) bool {
	switch status {
	case 400, 413, 422:
	default:
		return false
	}
	if failure.Class == FailureContext {
		return true
	}
	if explicitBodySize || !c.chatCompatible() {
		return false
	}
	return legacyContextOverflow(status, code, text)
}

// requestBodySizeSignal reports whether the body names an explicit HTTP
// request-body size limit in one of its recognized objects. Only the finite
// structured code/type vocabulary qualifies; prose never does.
func requestBodySizeSignal(top, envelope map[string]json.RawMessage) bool {
	for _, object := range []map[string]json.RawMessage{top, envelope} {
		for _, field := range []string{"code", "type"} {
			switch strings.ToLower(rawString(object[field])) {
			case "request_too_large", "request_entity_too_large", "payload_too_large",
				"body_too_large", "entity_too_large":
				return true
			}
		}
	}
	return false
}

// legacyContextOverflow preserves the gateway's original 400/413/422 phrase
// mapping. A 413 alone is not proof: it still needs the structured context code
// or one documented context phrase, so an explicit body-size limit keeps the
// generic rejection. Body-size prose wins over a context phrase in the same
// message: a payload that is too large would otherwise loop the client through
// futile compaction. It is deliberately separate from Failure: a matched phrase
// never becomes vendor classification evidence or a health penalty.
func legacyContextOverflow(status int, code, text string) bool {
	switch status {
	case 400, 413, 422:
	default:
		return false
	}
	if code == "context_length_exceeded" {
		return true
	}
	text = strings.ToLower(text)
	for _, phrase := range []string{
		"request too large",
		"request body too large",
		"request entity too large",
		"payload too large",
		"body too large",
		"entity too large",
	} {
		if strings.Contains(text, phrase) {
			return false
		}
	}
	for _, phrase := range []string{
		"maximum context length",
		"context length exceeded",
		"context_length_exceeded",
		"prompt is too long",
		"exceeds the context window",
		"too many tokens",
	} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

func (c FailureClassifier) classify(kind ErrorEnvelopeKind, status int, top, envelope map[string]json.RawMessage, envelopeOK bool) Failure {
	var protocolFailure Failure
	var protocolOK bool
	if c.chatCompatible() {
		protocolFailure, protocolOK = chatProtocolFailure(kind, envelope, envelopeOK)
	} else {
		protocolFailure, protocolOK = c.nativeFailure(kind, status, top, envelope, envelopeOK)
	}
	if protocolOK && isVetoClass(protocolFailure.Class) {
		return finalizeFailure(protocolFailure, kind, status)
	}

	veto, vetoOK, vendor, vendorOK := c.vendorFailure(kind, status, top, envelopeOK)
	if vetoOK {
		return finalizeFailure(veto, kind, status)
	}
	if vendorOK {
		return finalizeFailure(vendor, kind, status)
	}
	if protocolOK {
		return finalizeFailure(protocolFailure, kind, status)
	}
	if kind == EnvelopeHTTP {
		return finalizeFailure(statusFailure(status), kind, status)
	}
	return Failure{}
}

// chatProtocolFailure applies only the finite Chat protocol semantics already
// present in the repository: structured context_length_exceeded and the exact
// SSE error code set 408/429/5xx. The SSE set is not generalized to native
// envelopes.
func chatProtocolFailure(kind ErrorEnvelopeKind, envelope map[string]json.RawMessage, envelopeOK bool) (Failure, bool) {
	if !envelopeOK {
		return Failure{}, false
	}
	if rawString(envelope["code"]) == "context_length_exceeded" {
		return Failure{Class: FailureContext, Evidence: EvidenceChatProtocol}, true
	}
	if kind != EnvelopeSSE {
		return Failure{}, false
	}
	code, ok := declaredErrorCode(envelope["code"])
	if !ok || !(code == 408 || code == 429 || code >= 500 && code <= 599) {
		return Failure{}, false
	}
	failure := statusFailure(code)
	failure.Evidence = EvidenceChatProtocol
	return failure, true
}

func (c FailureClassifier) vendorFailure(kind ErrorEnvelopeKind, status int, top map[string]json.RawMessage, envelopeOK bool) (veto Failure, vetoOK bool, vendor Failure, vendorOK bool) {
	if top == nil || !envelopeOK {
		return Failure{}, false, Failure{}, false
	}
	for _, rule := range c.rules {
		if rule.failure == nil {
			continue
		}
		failure, ok := rule.failure(kind, status, top)
		if !ok {
			continue
		}
		failure = normalizeFailure(failure)
		if isVetoClass(failure.Class) {
			if !vetoOK {
				veto, vetoOK = failure, true
			}
			continue
		}
		if !vendorOK {
			vendor, vendorOK = failure, true
		}
	}
	return veto, vetoOK, vendor, vendorOK
}

// normalizeFailure keeps every rule or native result inside the finite class,
// scope, penalty and evidence sets even if a future producer is written loosely.
func normalizeFailure(failure Failure) Failure {
	if failure.Class > FailureQuota {
		failure.Class = FailureNone
	}
	if failure.Evidence > EvidenceNativeProtocol {
		failure.Evidence = EvidenceNone
	}
	if failure.Scope > ScopeCredential {
		failure.Scope = ScopeNone
	}
	if failure.Penalty > PenaltyA300 {
		failure.Penalty = PenaltyNone
	}
	if failure.Evidence == EvidenceNone && failure.Class != FailureNone {
		failure.Evidence = EvidenceVendorRule
	}
	// Only a bare status or the exact native permission meanings are ambiguous
	// client-rejection evidence. A vendor rule, explicit account/credential
	// class or any other status keeps the shared meaning.
	if failure.Class != FailureUnknown403 ||
		failure.Evidence != EvidenceHTTPStatus && failure.Evidence != EvidenceNativeProtocol {
		failure.Ambiguous403 = false
	}

	switch failure.Class {
	case FailureNone:
		failure.Evidence = EvidenceNone
		failure.Scope, failure.Penalty = ScopeNone, PenaltyNone
	case FailureRequest:
		// A request class established only by the HTTP status is the bare
		// 400/422 ordinary rejection: candidate-scoped C60. A structured
		// request/vendor rule keeps no health penalty.
		if failure.Evidence == EvidenceHTTPStatus {
			failure.Scope, failure.Penalty = ScopeCandidate, PenaltyC60
		} else {
			failure.Scope, failure.Penalty = ScopeNone, PenaltyNone
		}
	case FailureContext, FailureContent:
		failure.Scope, failure.Penalty = ScopeNone, PenaltyNone
	case FailureUnknown401, FailureUnknown402, FailureUnknown403, FailureUnknown404:
		failure.Scope, failure.Penalty = ScopeCandidate, PenaltyC60
	case FailureTemporary:
		failure.Scope, failure.Penalty = ScopeCandidate, PenaltyT30
	case FailureRateLimit:
		if failure.Scope != ScopeCredential {
			failure.Scope = ScopeCandidate
		}
		failure.Penalty = PenaltyR
	case FailureModel, FailureCapability:
		failure.Scope, failure.Penalty = ScopeCandidate, PenaltyC60
	case FailureCredential, FailureAccount:
		failure.Scope, failure.Penalty = ScopeCredential, PenaltyA300
	case FailureQuota:
		if failure.Scope == ScopeCredential {
			failure.Penalty = PenaltyA300
		} else {
			failure.Scope, failure.Penalty = ScopeCandidate, PenaltyC60
		}
	}
	failure.CanFallback = false
	return failure
}

func statusFailure(status int) Failure {
	switch status {
	case 400, 422:
		// A bare or unclassified 400/422 is an ordinary request-shaped
		// rejection. It keeps the request semantic class and client message,
		// but takes the candidate-scoped C60 tier and fallback eligibility of
		// an unknown 404. A structured request/context/content class keeps its
		// no-penalty policy in normalizeFailure.
		return Failure{Class: FailureRequest, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60}
	case 401:
		return Failure{Class: FailureUnknown401, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60}
	case 402:
		return Failure{Class: FailureUnknown402, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60}
	case 403:
		return Failure{Class: FailureUnknown403, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60, Ambiguous403: true}
	case 404:
		return Failure{Class: FailureUnknown404, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyC60}
	case 408:
		return Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30}
	case 429:
		return Failure{Class: FailureRateLimit, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyR}
	}
	if status >= 500 && status <= 599 {
		return Failure{Class: FailureTemporary, Evidence: EvidenceHTTPStatus, Scope: ScopeCandidate, Penalty: PenaltyT30}
	}
	return Failure{}
}

func finalizeFailure(failure Failure, kind ErrorEnvelopeKind, status int) Failure {
	eligibleStatus := status == 400 || status == 401 || status == 402 || status == 403 || status == 404 ||
		status == 408 || status == 422 || status == 429 || status >= 500 && status <= 599
	failure.CanFallback = kind == EnvelopeHTTP && eligibleStatus && fallbackEligible(failure.Class)
	// Only a real HTTP 403 can be the ambiguous client-rejection meaning. Any
	// other status (including an HTTP 200 native envelope) keeps shared health.
	if status != 403 {
		failure.Ambiguous403 = false
	}
	return failure
}

// fallbackEligible admits every finite class. Request, context and content
// rejections are request-shaped, not endpoint illness: they may move without a
// health penalty (normalizeFailure keeps their scope and penalty empty). Only
// an unknown field vetoes a complete 400/422 rejection, and that veto is applied
// by the dispatch owner.
func fallbackEligible(class FailureClass) bool {
	return class != FailureNone && class <= FailureQuota
}

func isVetoClass(class FailureClass) bool {
	return class == FailureRequest || class == FailureContext || class == FailureContent
}

// strictFailureObject validates the bounded body with the existing strict JSON
// and Unicode checks before decoding one top-level object. The second result
// permits legacy raw-text mapping only for syntax/root-shape decode failures,
// never for stricter duplicate-key, Unicode or structural-limit rejection.
func strictFailureObject(raw []byte) (top map[string]json.RawMessage, legacyRawText bool) {
	if jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return nil, !json.Valid(raw)
	}
	if !jsonstrict.ValidUnicode(raw) {
		return nil, false
	}
	top, err := parseObject(json.RawMessage(raw))
	if err != nil {
		return nil, true
	}
	return top, false
}

// failureErrorObject requires the already recognized top-level error field to
// be an object. Rules never search elsewhere in the body.
func failureErrorObject(top map[string]json.RawMessage) (map[string]json.RawMessage, bool) {
	if top == nil {
		return nil, false
	}
	raw, exists := top["error"]
	if !exists || isNull(raw) {
		return nil, false
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(raw, &envelope) != nil {
		return nil, false
	}
	return envelope, true
}

// legacyContextEvidence extracts only the structured code and the explicit
// body-size signal from the recognized error objects. Context prose is matched
// separately against the protocol-owned error message, so no other raw field of
// a JSON body becomes context evidence.
func legacyContextEvidence(top, envelope map[string]json.RawMessage, envelopeOK bool) (string, bool) {
	code := ""
	if envelopeOK {
		code, _ = failureStringField(envelope["code"])
	}
	return code, requestBodySizeSignal(top, envelope)
}

// failureStringField requires an absent, null or string value; any other JSON
// type matches the original decoder's error path.
func failureStringField(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || isNull(raw) {
		return "", true
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

// declaredErrorCode mirrors the existing SSE rule: an exact three-digit JSON
// string or numeric code.
func declaredErrorCode(raw json.RawMessage) (int, bool) {
	code := bytes.TrimSpace(raw)
	if len(code) == 5 && code[0] == '"' && code[4] == '"' {
		code = code[1:4]
	}
	if len(code) != 3 {
		return 0, false
	}
	for _, c := range code {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	return int(code[0]-'0')*100 + int(code[1]-'0')*10 + int(code[2]-'0'), true
}

func cloneRawMessage(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}
