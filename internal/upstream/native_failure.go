package upstream

import (
	"encoding/json"
	"net/http"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

// nativeProtocolForAPI reads the protocol only from the compiled provider
// configuration. An unknown API spelling stays unknown so no native body can
// select a protocol by itself.
func nativeProtocolForAPI(api string) protocol.ID {
	id, ok := configured.ProtocolForAPI(api)
	if !ok {
		return ""
	}
	return id
}

// chatCompatible reports whether this classifier keeps the original Chat
// error semantics. The zero classifier is the legacy Chat call shape.
func (c FailureClassifier) chatCompatible() bool {
	return c.protocol == "" || c.protocol == protocol.OpenAIChat
}

func isNativeEnvelopeKind(kind ErrorEnvelopeKind) bool {
	switch kind {
	case EnvelopeResponses, EnvelopeMessages, EnvelopeGemini, EnvelopeOllama:
		return true
	}
	return false
}

// nativeDiscriminatorsValid rejects a body whose owned error fields are present
// with a non-string JSON type. A missing or null field stays missing; the real
// HTTP status remains the only fallback evidence.
func nativeDiscriminatorsValid(fields ...json.RawMessage) bool {
	for _, field := range fields {
		if _, ok := failureStringField(field); !ok {
			return false
		}
	}
	return true
}

// nativeKindMatches keeps each native envelope kind bound to the protocol
// chosen by the saved provider. A body cannot promote another protocol's shape.
func nativeKindMatches(id protocol.ID, kind ErrorEnvelopeKind) bool {
	switch kind {
	case EnvelopeHTTP:
		return id == protocol.OpenAIResponses || id == protocol.AnthropicMessages ||
			id == protocol.Gemini || id == protocol.Ollama
	case EnvelopeResponses:
		return id == protocol.OpenAIResponses
	case EnvelopeMessages:
		return id == protocol.AnthropicMessages
	case EnvelopeGemini:
		return id == protocol.Gemini
	case EnvelopeOllama:
		return id == protocol.Ollama
	}
	return false
}

// nativeFailure applies only the finite, exact error vocabulary of the frozen
// provider protocol. Prose, vendor fields, headers and nested details are never
// consulted; an unknown shape returns no native evidence.
func (c FailureClassifier) nativeFailure(kind ErrorEnvelopeKind, status int, top, envelope map[string]json.RawMessage, envelopeOK bool) (Failure, bool) {
	if c.chatCompatible() || !nativeKindMatches(c.protocol, kind) || top == nil {
		return Failure{}, false
	}
	var object map[string]json.RawMessage
	switch c.protocol {
	case protocol.OpenAIResponses:
		// Non-2xx Responses errors use an error object. The typed stream error
		// event carries the finite code at the top level instead. A body that
		// combines a top-level error type with an error object is another
		// protocol's envelope, not a Responses shape.
		if !nativeDiscriminatorsValid(top["type"]) {
			return Failure{}, false
		}
		topType := rawString(top["type"])
		switch {
		case envelopeOK && topType == "error":
			return Failure{}, false
		case envelopeOK:
			object = envelope
		case topType == "error":
			object = top
		case topType == "response.failed":
			object = responsesFailedError(top)
		}
	case protocol.AnthropicMessages:
		if rawString(top["type"]) != "error" || !envelopeOK {
			return Failure{}, false
		}
		object = envelope
	case protocol.Gemini:
		if !envelopeOK {
			return Failure{}, false
		}
		object = envelope
	default:
		return Failure{}, false
	}
	if object == nil {
		return Failure{}, false
	}

	var failure Failure
	var ok bool
	switch c.protocol {
	case protocol.OpenAIResponses:
		failure, ok = responsesNativeFailure(object, kind == EnvelopeHTTP && status == http.StatusForbidden)
	case protocol.AnthropicMessages:
		failure, ok = messagesNativeFailure(object)
	case protocol.Gemini:
		failure, ok = geminiNativeFailure(object)
	}
	if !ok {
		return Failure{}, false
	}
	failure.Evidence = EvidenceNativeProtocol
	return normalizeFailure(failure), true
}

// responsesFailedError extracts only the nested error object of a
// response.failed event. No other field of the failed response is consulted.
func responsesFailedError(top map[string]json.RawMessage) map[string]json.RawMessage {
	var response map[string]json.RawMessage
	if json.Unmarshal(top["response"], &response) != nil {
		return nil
	}
	object, _ := failureErrorObject(response)
	return object
}

func responsesNativeFailure(object map[string]json.RawMessage, http403 bool) (Failure, bool) {
	if !nativeDiscriminatorsValid(object["code"], object["type"]) {
		return Failure{}, false
	}
	typeFailure, typeOK := responsesNativeType(rawString(object["type"]))
	// A concrete content or context veto is the safety-relevant fact and is
	// never overridden by a generic code.
	if typeOK && typeFailure.Class != FailureRequest && isVetoClass(typeFailure.Class) {
		return typeFailure, true
	}
	codeFailure, codeOK := responsesNativeCode(rawString(object["code"]))
	if codeOK && isVetoClass(codeFailure.Class) {
		return codeFailure, true
	}
	// An exact auth/account code can disambiguate a generic HTTP 403 permission
	// denial. Keep the existing type precedence on other statuses/envelopes.
	if http403 && typeFailure.Ambiguous403 && codeOK &&
		(codeFailure.Class == FailureUnknown401 || codeFailure.Class == FailureUnknown403) {
		return codeFailure, true
	}
	if typeOK && typeFailure.Class == FailureRequest {
		if codeOK {
			return codeFailure, true
		}
		return typeFailure, true
	}
	if typeOK {
		return typeFailure, true
	}
	if codeOK {
		return codeFailure, true
	}
	return Failure{}, false
}

// Native authentication and account strings stay on the finite unknown classes
// so they remain candidate-scoped C60. These protocols have no verified
// credential recovery, so a body alone never authorizes credential-wide A300.
func responsesNativeCode(code string) (Failure, bool) {
	switch code {
	case "invalid_api_key", "authentication_error":
		return Failure{Class: FailureUnknown401}, true
	case "insufficient_quota":
		return Failure{Class: FailureQuota}, true
	case "rate_limit_exceeded":
		return Failure{Class: FailureRateLimit}, true
	case "model_not_found":
		return Failure{Class: FailureModel}, true
	case "context_length_exceeded":
		return Failure{Class: FailureContext}, true
	case "content_policy_violation", "content_filter":
		return Failure{Class: FailureContent}, true
	case "account_deactivated":
		return Failure{Class: FailureUnknown403}, true
	case "server_error":
		return Failure{Class: FailureTemporary}, true
	}
	return Failure{}, false
}

func responsesNativeType(kind string) (Failure, bool) {
	switch kind {
	case "invalid_request_error":
		return Failure{Class: FailureRequest}, true
	case "invalid_api_key", "authentication_error":
		return Failure{Class: FailureUnknown401}, true
	case "permission_error":
		// The exact permission denial does not prove a shared account/credential
		// failure; it remains eligible for the client-scoped 403 exception.
		return Failure{Class: FailureUnknown403, Ambiguous403: true}, true
	case "account_deactivated":
		return Failure{Class: FailureUnknown403}, true
	case "not_found_error":
		return Failure{Class: FailureUnknown404}, true
	case "rate_limit_error":
		return Failure{Class: FailureRateLimit}, true
	case "insufficient_quota", "billing_error":
		return Failure{Class: FailureQuota}, true
	case "api_error", "server_error", "overloaded_error":
		return Failure{Class: FailureTemporary}, true
	case "content_policy_violation", "content_filter":
		return Failure{Class: FailureContent}, true
	case "context_length_exceeded":
		return Failure{Class: FailureContext}, true
	}
	return Failure{}, false
}

func messagesNativeFailure(object map[string]json.RawMessage) (Failure, bool) {
	if !nativeDiscriminatorsValid(object["type"]) {
		return Failure{}, false
	}
	switch rawString(object["type"]) {
	case "invalid_request_error", "request_too_large":
		return Failure{Class: FailureRequest}, true
	case "authentication_error":
		return Failure{Class: FailureUnknown401}, true
	case "permission_error":
		// As with the Responses permission type, the exact permission denial is
		// only as specific as the bare status for client-scoped health.
		return Failure{Class: FailureUnknown403, Ambiguous403: true}, true
	case "not_found_error":
		return Failure{Class: FailureUnknown404}, true
	case "billing_error":
		return Failure{Class: FailureQuota}, true
	case "rate_limit_error":
		return Failure{Class: FailureRateLimit}, true
	case "api_error", "overloaded_error", "timeout_error":
		return Failure{Class: FailureTemporary}, true
	}
	return Failure{}, false
}

func geminiNativeFailure(object map[string]json.RawMessage) (Failure, bool) {
	if !nativeDiscriminatorsValid(object["status"]) {
		return Failure{}, false
	}
	// FAILED_PRECONDITION is not proof of Capability from HTTP 400 alone.
	switch rawString(object["status"]) {
	case "INVALID_ARGUMENT", "OUT_OF_RANGE":
		return Failure{Class: FailureRequest}, true
	case "UNAUTHENTICATED":
		return Failure{Class: FailureUnknown401}, true
	case "PERMISSION_DENIED":
		// PERMISSION_DENIED alone is not proof of a shared credential or
		// account failure; it remains eligible for the client-scoped exception.
		return Failure{Class: FailureUnknown403, Ambiguous403: true}, true
	case "NOT_FOUND":
		return Failure{Class: FailureUnknown404}, true
	case "RESOURCE_EXHAUSTED":
		return Failure{Class: FailureRateLimit}, true
	case "ABORTED", "INTERNAL", "UNAVAILABLE", "DEADLINE_EXCEEDED":
		return Failure{Class: FailureTemporary}, true
	}
	return Failure{}, false
}
