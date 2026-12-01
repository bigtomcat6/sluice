package control

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
)

// PrivacyAPI is bound once, before either listener is opened.
type PrivacyAPI interface {
	ServePrivacy(http.ResponseWriter, *http.Request)
}

func WithPrivacy(h http.Handler, api PrivacyAPI) http.Handler {
	h.(*Handler).privacy = api
	return h
}

// PrivacyRoute recognizes only the literal wire spelling. There is no mux
// cleaning, decoding, redirect or permissive query alias at this boundary.
func PrivacyRoute(uri string) (path, methods string) {
	path, query, hasQuery := strings.Cut(uri, "?")
	switch path {
	case "/api/v3/privacy":
		methods = "GET, PUT"
	case "/api/v3/privacy/preview", "/api/v3/privacy/model/download", "/api/v3/privacy/model/cancel", "/api/v3/privacy/model/remove", "/api/v3/privacy/masking/clear":
		methods = "POST"
	case "/api/v3/privacy/masking/summary", "/api/v3/privacy/masking/records":
		methods = "GET"
	default:
		const prefix = "/api/v3/privacy/masking/records/"
		if !strings.HasPrefix(path, prefix) {
			return "", ""
		}
		parts := strings.Split(strings.TrimPrefix(path, prefix), "/")
		if !PrivacyID(parts[0], 128) {
			return "", ""
		}
		if len(parts) == 1 {
			methods = "GET"
		} else if len(parts) == 2 && parts[1] == "payload" {
			methods = "GET"
		} else if len(parts) == 2 && parts[1] == "reveal" {
			methods = "POST"
		} else {
			return "", ""
		}
	}
	if hasQuery {
		if query == "" || (path != "/api/v3/privacy/masking/summary" && path != "/api/v3/privacy/masking/records") {
			return "", ""
		}
		seen := map[string]bool{}
		for _, pair := range strings.Split(query, "&") {
			key, value, ok := strings.Cut(pair, "=")
			if !ok || seen[key] || !PrivacyID(value, 256) {
				return "", ""
			}
			seen[key] = true
			switch key {
			case "days":
			case "cursor", "limit", "provider", "model", "link", "kind", "by", "action":
				if path != "/api/v3/privacy/masking/records" {
					return "", ""
				}
			default:
				return "", ""
			}
		}
	}
	return path, methods
}

func PrivacyID(s string, max int) bool {
	if len(s) == 0 || len(s) > max || strings.Contains(s, "..") {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

// PrivacyDetailsHeader is the optional fixed native opt-in for additive
// detail fields: detector-failure counters on model statuses and reuse facts on
// masking records. A privacy document is version 2 and both directions still
// decode: an older Core omits the fields and the new GUI defaults them to
// zero/false, while an older strict decoder never sees them unless the native
// transport sent exactly this value. It follows the established usage-details
// negotiation pattern: one fixed header, no query, body or version bump. The
// newer engine settings and actual-identity shape uses the distinct
// PrivacyWireHeader because baseline natives already send this header.
const (
	PrivacyDetailsHeader = "X-ModelRouter-Privacy-Details"
	PrivacyDetailsValue  = "1"
)

// PrivacyDetailsRequested reports the fixed native opt-in exactly. A missing,
// duplicate or differently valued header is not an opt-in, so an older GUI keeps
// receiving the legacy privacy v2 shapes.
func PrivacyDetailsRequested(r *http.Request) bool {
	if r == nil {
		return false
	}
	values := r.Header.Values(PrivacyDetailsHeader)
	return len(values) == 1 && values[0] == PrivacyDetailsValue
}

// PrivacyWireHeader is the distinct versioned native opt-in for the newer
// additive privacy wire shape: engine settings in the document and the actual
// model identity on masking records. The older details header stays exactly as
// it was because every baseline native client already sends it.
const (
	PrivacyWireHeader = "X-ModelRouter-Privacy-Wire"
	PrivacyWireValue  = "1"
)

// PrivacyWireRequested reports the fixed versioned wire opt-in exactly. A
// missing, duplicate or differently valued header is not an opt-in, so an older
// GUI keeps receiving the baseline privacy v2 shapes.
func PrivacyWireRequested(r *http.Request) bool {
	if r == nil {
		return false
	}
	values := r.Header.Values(PrivacyWireHeader)
	return len(values) == 1 && values[0] == PrivacyWireValue
}

// PrivacyCoresHeader is the distinct fixed native opt-in for the managed-core
// setting and paired model core facts. It is independent of PrivacyWireHeader:
// an older GUI that already sends the engine-wire header still never sees these
// keys, and a client that sends only this header does not receive the engine
// shape. The setting changes speed only; it never changes detection semantics.
const (
	PrivacyCoresHeader = "X-ModelRouter-Privacy-Cores"
	PrivacyCoresValue  = "1"
)

// PrivacyCoresRequested reports the fixed cores opt-in exactly. A missing,
// duplicate or differently valued header is not an opt-in.
func PrivacyCoresRequested(r *http.Request) bool {
	if r == nil {
		return false
	}
	values := r.Header.Values(PrivacyCoresHeader)
	return len(values) == 1 && values[0] == PrivacyCoresValue
}

// WritePrivacyError retains the existing control error envelope. The generated
// correlation ID is a header, never caller-supplied sensitive text.
func WritePrivacyError(w http.ResponseWriter, status int, code string) {
	var id [16]byte
	_, _ = rand.Read(id[:])
	w.Header().Set("X-Request-ID", hex.EncodeToString(id[:]))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code}})
}
