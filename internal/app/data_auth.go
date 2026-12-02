package app

import (
	"net/http"
	"strings"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

// dataCredential resolves exactly one local data-token carrier for one native
// generation entry. Bearer is accepted everywhere; Messages may use x-api-key
// and Gemini may use x-goog-api-key instead. Native carrier headers are never
// ignored: presenting one on another protocol, on /v1/models or alongside a
// Bearer fails closed rather than falling back.
func dataCredential(header http.Header, rc configured.RequestContext) (string, bool) {
	authorization, authorizationKeys := credentialHeader(header, "Authorization")
	apiKeys, apiKeyHeaders := credentialHeader(header, "x-api-key")
	googKeys, googKeyHeaders := credentialHeader(header, "x-goog-api-key")

	if apiKeyHeaders > 0 || googKeyHeaders > 0 {
		if authorizationKeys > 0 || apiKeyHeaders > 0 && googKeyHeaders > 0 {
			return "", false
		}
		if rc.Resource == "models" || rc.Protocol == "" {
			return "", false
		}
		if apiKeyHeaders > 0 {
			if rc.Protocol != protocol.AnthropicMessages || apiKeyHeaders != 1 || len(apiKeys) != 1 || !validDataToken(apiKeys[0]) {
				return "", false
			}
			return apiKeys[0], true
		}
		if rc.Protocol != protocol.Gemini || googKeyHeaders != 1 || len(googKeys) != 1 || !validDataToken(googKeys[0]) {
			return "", false
		}
		return googKeys[0], true
	}

	if authorizationKeys != 1 || len(authorization) != 1 {
		return "", false
	}
	value := authorization[0]
	if !strings.HasPrefix(value, "Bearer ") {
		return "", false
	}
	token := strings.TrimPrefix(value, "Bearer ")
	if !validDataToken(token) {
		return "", false
	}
	return token, true
}

// credentialHeader collects every value of a header name case-insensitively
// from the raw map. The key count makes a differently-cased duplicate visible
// even when Header.Values would only read the canonical spelling.
func credentialHeader(header http.Header, name string) ([]string, int) {
	var values []string
	keys := 0
	for key, entries := range header {
		if strings.EqualFold(key, name) {
			keys++
			values = append(values, entries...)
		}
	}
	return values, keys
}

// dataTokenAbsent reports whether the request carried no data-token credential
// at all, so the 401 can say "no token sent" rather than the generic "valid
// data token required". Only an absent Authorization header or an empty Bearer
// credential counts as absent. Go's net/http trims trailing OWS, so a wire
// `Authorization: Bearer ` arrives as bare `Bearer`; both forms are empty
// credentials. A protocol-native carrier, a duplicate/malformed Authorization
// header, or a non-Bearer scheme is malformed rather than absent and keeps the
// generic message. This is classification only; it does not change acceptance.
func dataTokenAbsent(header http.Header) bool {
	if _, keys := credentialHeader(header, "x-api-key"); keys > 0 {
		return false
	}
	if _, keys := credentialHeader(header, "x-goog-api-key"); keys > 0 {
		return false
	}
	authorization, keys := credentialHeader(header, "Authorization")
	if keys == 0 {
		return true
	}
	if keys != 1 || len(authorization) != 1 {
		return false
	}
	return strings.TrimRight(authorization[0], " \t") == "Bearer"
}

func validDataToken(token string) bool {
	if token == "" || strings.Contains(token, ",") {
		return false
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 0x21 || token[i] > 0x7e {
			return false
		}
	}
	return true
}

// writeProtocolDataError writes a router-owned, already sanitized error in the
// client's protocol envelope. It never carries an upstream body or a secret.
func writeProtocolDataError(w http.ResponseWriter, id protocol.ID, status int, code, message string) {
	if logged, ok := w.(*requestLogWriter); ok {
		logged.facts.errorCode = code
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(protocol.EncodeError(id, status, protocol.ErrorInfo{Type: code, Message: message}))
}

// writeDataErrorFor preserves the existing Chat error shape and uses the
// client protocol envelope only for the new native entries.
func writeDataErrorFor(w http.ResponseWriter, id protocol.ID, status int, code, message string) {
	if id == "" || id == protocol.OpenAIChat {
		writeDataError(w, status, code, message)
		return
	}
	writeProtocolDataError(w, id, status, code, message)
}

func writeDataMethodNotAllowedFor(w http.ResponseWriter, id protocol.ID, allow string) {
	w.Header().Set("Allow", allow)
	writeDataErrorFor(w, id, http.StatusMethodNotAllowed, "method_not_allowed", "the method is not allowed for this path")
}

// protocolRequestHeaders applies the fixed inbound version contract for
// Messages and the unsupported capability boundary for System One. It runs
// after authentication and before any body read.
func protocolRequestHeaders(r *http.Request, id protocol.ID) (status int, code, message string) {
	if id == protocol.SystemOne {
		for name, values := range r.Header {
			lower := strings.ToLower(name)
			if strings.HasPrefix(lower, "typesafe-danger-zone-") {
				return http.StatusBadRequest, "unsupported_feature", "TypeSafe danger-zone capabilities are not supported"
			}
			if lower != "content-encoding" {
				continue
			}
			for _, value := range values {
				if encoding := strings.TrimSpace(strings.ToLower(value)); encoding != "" && encoding != "identity" {
					return http.StatusBadRequest, "unsupported_feature", "compressed request bodies are not supported"
				}
			}
		}
		return 0, "", ""
	}
	if id != protocol.AnthropicMessages {
		return 0, "", ""
	}
	if _, beta := credentialHeader(r.Header, "anthropic-beta"); beta > 0 {
		return http.StatusBadRequest, "unsupported_feature", "beta capabilities are not supported"
	}
	versions, keys := credentialHeader(r.Header, "anthropic-version")
	if keys > 0 && (keys != 1 || len(versions) != 1 || versions[0] != "2023-06-01") {
		return http.StatusBadRequest, "invalid_request", "the messages version is not supported"
	}
	return 0, "", ""
}
