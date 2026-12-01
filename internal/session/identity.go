// Package session owns the inbound session identity and the per-session
// binding lifecycle. It hashes a raw session header into a stable HMAC key,
// coordinates one in-memory keyed state per (session, model), and selects the
// one scheduled target before any credential or network work happens.
//
// A raw affinity session value exists only for the duration of Identify. It is
// never persisted, logged or returned; only the installation-keyed HMAC leaves
// this package. The separate x-opencode-session-id is not an affinity alias: it
// is recorded as the request's optional logical client session (see
// ClientSessionFromHeader) and is never used as routing identity.
package session

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Stable session error codes. Callers switch on Code, never on Detail, and
// Detail never contains a raw session value.
const (
	CodeSessionRequired       = "session_required"
	CodeSessionHeaderConflict = "session_header_conflict"
	CodeSessionInvalid        = "session_invalid"
	CodeModelRequired         = "model_required"
	CodeSecretInvalid         = "installation_secret_invalid"
	CodeCredentialUnavailable = "credential_unavailable"
	CodeSessionCapacity       = "session_capacity"
	CodeInternal              = "internal_error"
	// CodeNoAccount is the distinct zero-account result: the endpoint has no
	// valid upstream and dispatch must stop before any store or network work.
	CodeNoAccount = "no_account"
)

// Error is a session failure carrying a stable category.
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func sessionErr(code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// sessionAliases are the four accepted session headers. HTTP header names are
// matched case-insensitively; none has priority over another.
var sessionAliases = []string{
	"x-router-session",
	"x-opencode-session",
	"x-session-affinity",
	"x-session-id",
}

// maxSessionValueBytes is the fixed accepted raw session length. It is not
// configuration.
const maxSessionValueBytes = 256

// IdentifyEndpoint keeps configured sessions in a domain separate from V1.
// Paths, defaults, agent names and body models are deliberately not identity.
func IdentifyEndpoint(h http.Header, endpointID string, installationSecret []byte) (string, error) {
	if len(installationSecret) == 0 {
		return "", sessionErr(CodeSecretInvalid, "installation secret is empty")
	}
	if endpointID == "" {
		return "", sessionErr(CodeModelRequired, "endpoint id is required")
	}
	raw, err := extractSessionID(h)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, installationSecret)
	writeLengthPrefixed(mac, "local-llm-router/v2/endpoint-session")
	writeLengthPrefixed(mac, endpointID)
	writeLengthPrefixed(mac, raw)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// decisionEndpointSessionDomain is deliberately separate from the configured
// conversation-session domain. A decision identity never implies, reads or
// extends a conversation turn binding.
const decisionEndpointSessionDomain = "local-llm-router/v1/decision-endpoint-session"

// IdentifyDecisionEndpoint hashes one independent decision request. A missing
// session header is valid and receives a request-unique nonce; a present
// header keeps the existing alias, duplicate and character rules. The returned
// identity is generated once and frozen through admission and every attempt.
func IdentifyDecisionEndpoint(h http.Header, endpointID string, installationSecret []byte) (string, error) {
	if len(installationSecret) == 0 {
		return "", sessionErr(CodeSecretInvalid, "installation secret is empty")
	}
	if endpointID == "" {
		return "", sessionErr(CodeModelRequired, "endpoint id is required")
	}
	source := "request"
	var value string
	if len(collectAliasValues(h)) == 0 {
		nonce, err := randomDecisionNonce()
		if err != nil {
			return "", sessionErr(CodeInternal, "a decision request identity could not be generated")
		}
		value = nonce
	} else {
		// A present but empty, joined or conflicting header is rejected; it never
		// degrades into the headerless nonce path.
		raw, err := extractSessionID(h)
		if err != nil {
			return "", err
		}
		source, value = "header", raw
	}
	mac := hmac.New(sha256.New, installationSecret)
	writeLengthPrefixed(mac, decisionEndpointSessionDomain)
	writeLengthPrefixed(mac, endpointID)
	writeLengthPrefixed(mac, source)
	writeLengthPrefixed(mac, value)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

func randomDecisionNonce() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// extractSessionID gathers the alias values case-insensitively and enforces the
// conflict and validity rules.
func extractSessionID(h http.Header) (string, error) {
	found := collectAliasValues(h)
	if len(found) == 0 {
		return "", sessionErr(CodeSessionRequired, "a session header is required")
	}

	// One alias carrying several values is a conflict regardless of equality.
	// A present alias with no value is invalid, never absent.
	for _, values := range found {
		if len(values) == 0 {
			return "", sessionErr(CodeSessionInvalid, "session value must be 1..256 bytes")
		}
		if len(values) > 1 {
			return "", sessionErr(CodeSessionHeaderConflict, "a session alias carried multiple values")
		}
	}

	selected := ""
	seen := false
	for _, values := range found {
		value := values[0]
		if err := validateSessionValue(value); err != nil {
			return "", err
		}
		if !seen {
			selected, seen = value, true
			continue
		}
		if value != selected {
			return "", sessionErr(CodeSessionHeaderConflict, "session aliases carried conflicting values")
		}
	}
	return selected, nil
}

// collectAliasValues finds every alias case-insensitively, including a header
// map built with non-canonical keys, and groups the raw values by alias.
func collectAliasValues(h http.Header) map[string][]string {
	found := make(map[string][]string)
	for name, values := range h {
		lower := strings.ToLower(name)
		for _, alias := range sessionAliases {
			if lower == alias {
				found[alias] = append(found[alias], values...)
			}
		}
	}
	return found
}

// validateSessionValue enforces the exact byte contract: 1..256 bytes of
// printable ASCII 0x21..0x7e with no comma.
func validateSessionValue(value string) error {
	if len(value) < 1 || len(value) > maxSessionValueBytes {
		return sessionErr(CodeSessionInvalid, "session value must be 1..256 bytes")
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == ',' {
			return sessionErr(CodeSessionHeaderConflict, "session value must not be comma joined")
		}
		if c < 0x21 || c > 0x7e {
			return sessionErr(CodeSessionInvalid, "session value must be printable ASCII without whitespace")
		}
	}
	return nil
}

// sessionHMAC hashes the unambiguous length-prefixed tuple. Length prefixes
// keep a value boundary from matching a differently split tuple.
func writeLengthPrefixed(w io.Writer, value string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = w.Write(length[:])
	_, _ = w.Write([]byte(value))
}
