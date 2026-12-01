package control

import (
	"crypto/subtle"
	"net"
	"net/http"
	"strconv"
	"strings"
)

// canonicalLoopback vets the configured control host:port. It accepts only the
// canonical IPv4 loopback form "127.0.0.1:<port>" with a port in the same range
// config enforces. Wildcard, hostname, IPv6 and any non-loopback address fail
// closed.
func canonicalLoopback(hostPort string) bool {
	if hostPort == "" {
		return false
	}
	host, portText, err := net.SplitHostPort(hostPort)
	if err != nil || host != "127.0.0.1" {
		return false
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1024 || port > 65535 {
		return false
	}
	return net.JoinHostPort(host, portText) == hostPort
}

// allowedOrigin is the only accepted Origin for the control listener. Browser
// clients are not supported; this exists so a cross-origin request is rejected
// rather than reflected.
func allowedOrigin(hostPort string) string { return "http://" + hostPort }

// bearerToken extracts exactly one well-formed "Bearer <token>" header. Empty,
// malformed, duplicated or comma-joined Authorization headers are rejected. The
// token value is compared in constant time by the caller and is never logged.
//
// Native data-plane credentials are never a control credential. Their presence
// fails closed before the Authorization header is considered, regardless of
// spelling, emptiness or repetition, so a correct Bearer cannot mask them.
func bearerToken(h http.Header) (string, bool) {
	for key := range h {
		if strings.EqualFold(key, "x-api-key") || strings.EqualFold(key, "x-goog-api-key") {
			return "", false
		}
	}
	var values []string
	authorizationKeys := 0
	for key, entries := range h {
		if strings.EqualFold(key, "Authorization") {
			authorizationKeys++
			values = append(values, entries...)
		}
	}
	if authorizationKeys != 1 || len(values) != 1 {
		return "", false
	}
	value := values[0]
	if !strings.HasPrefix(value, "Bearer ") {
		return "", false
	}
	token := strings.TrimPrefix(value, "Bearer ")
	if token == "" || strings.ContainsAny(token, " \t,") {
		return "", false
	}
	return token, true
}

// constantTimeEqual compares two secrets without leaking their length through
// timing. A different length returns false after a padded comparison.
func constantTimeEqual(a, b string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if len(a) != len(b) {
		// Compare against a same-length dummy so the result time depends only
		// on the configured length.
		_ = subtle.ConstantTimeCompare([]byte(a), []byte(a))
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// hostAllowed reports whether the request Host is exactly the configured
// loopback host:port.
func hostAllowed(r *http.Request, hostPort string) bool {
	return r.Host == hostPort
}

// originAllowed reports whether the request carries no Origin or exactly the
// one same-origin value. A duplicated or foreign Origin is rejected.
func originAllowed(r *http.Request, hostPort string) bool {
	values := r.Header.Values("Origin")
	if len(values) == 0 {
		return true
	}
	if len(values) != 1 {
		return false
	}
	return values[0] == allowedOrigin(hostPort)
}
