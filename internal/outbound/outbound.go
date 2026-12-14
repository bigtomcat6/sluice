// Package outbound is the single exit point for HTTP requests leaving the
// router: it drops every X-ModelRouter-* header and forwards at most the exact
// neutral inbound User-Agent, http-client/1.0. Every other inbound value,
// including a printable product identifier kept in the context for internal
// attribution, and any explicit or configured UA value becomes a blank
// User-Agent so net/http cannot add its default. Every external client must
// wrap its transport with Transport next to where it builds its client;
// TestOutboundClientInventory guards that registration.
package outbound

import (
	"context"
	"net/http"
	"strings"
)

// Transport wraps base so requests it sends carry no router identity. base
// nil means the default transport. Wrapping an already wrapped RoundTripper
// returns it unchanged, so nested registration is harmless.
func Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if _, ok := base.(*transport); ok {
		return base
	}
	return &transport{base: base}
}

// Unwrap returns the transport that rt wraps, or rt itself when it is not an
// outbound wrapper. Tests use it to check what an outbound client sits on.
func Unwrap(rt http.RoundTripper) http.RoundTripper {
	if t, ok := rt.(*transport); ok {
		return t.base
	}
	return rt
}

// WithClientUserAgent stores the inbound request's User-Agent in ctx when it
// is valid: exactly one value of 1-256 bytes, each 0x20-0x7E. An invalid or
// missing value returns ctx unchanged, treating it as absent. Every valid
// value is preserved for internal attribution even when the egress policy
// blanks it on the vendor wire.
func WithClientUserAgent(ctx context.Context, h http.Header) context.Context {
	values, ok := h["User-Agent"]
	if !ok || !validUserAgent(values) {
		return ctx
	}
	return context.WithValue(ctx, clientUserAgentKey{}, values[0])
}

// ClientUserAgent returns the client User-Agent stored by
// WithClientUserAgent, or "" when there is none. It returns the raw inbound
// value, including identifying products that Transport does not forward.
func ClientUserAgent(ctx context.Context) string {
	ua, _ := ctx.Value(clientUserAgentKey{}).(string)
	return ua
}

type clientUserAgentKey struct{}

// neutralClientUserAgent is the only inbound User-Agent allowed at vendor
// egress. A machine client may send this neutral value and it names no
// product. Case, version and whitespace variants are not accepted: only this
// exact value forwards.
const neutralClientUserAgent = "http-client/1.0"

type transport struct {
	base http.RoundTripper
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if clone.Header == nil {
		clone.Header = make(http.Header)
	}
	sanitizeHeaders(clone.Header)
	clone.Header["User-Agent"] = []string{egressUserAgent(clone.Context())}
	return t.base.RoundTrip(clone)
}

// egressUserAgent returns the one User-Agent the vendor hop may carry: the
// exact neutral inbound value, else a canonical blank so net/http does not add
// its default agent. Explicit headers are not an exception because an outbound
// request must never choose its own public identity.
func egressUserAgent(ctx context.Context) string {
	if ClientUserAgent(ctx) == neutralClientUserAgent {
		return neutralClientUserAgent
	}
	return ""
}

// sanitizeHeaders removes router identity headers and every User-Agent
// spelling. RoundTrip then installs the single canonical policy value. Go only
// recognizes the canonical key, so leaving e.g. "user-agent" in place would
// let net/http add its default agent alongside the policy value.
func sanitizeHeaders(h http.Header) {
	for name := range h {
		if strings.HasPrefix(strings.ToLower(name), "x-modelrouter-") || strings.EqualFold(name, "User-Agent") {
			delete(h, name)
		}
	}
}

func validUserAgent(values []string) bool {
	if len(values) != 1 {
		return false
	}
	value := values[0]
	if len(value) < 1 || len(value) > 256 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] > 0x7e {
			return false
		}
	}
	return true
}
