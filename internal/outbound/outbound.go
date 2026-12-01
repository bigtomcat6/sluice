// Package outbound is the single exit point for HTTP requests leaving the
// router: it drops every X-ModelRouter-* header and sends User-Agent only
// from the inbound client (inference) or, in a later slice, a provider's
// custom value; otherwise it sends a blank User-Agent so net/http cannot add
// its default. Every external client must wrap its transport with
// Transport next to where it builds its client; TestOutboundClientInventory
// guards that registration.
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
// missing value returns ctx unchanged, treating it as absent.
func WithClientUserAgent(ctx context.Context, h http.Header) context.Context {
	values, ok := h["User-Agent"]
	if !ok || !validUserAgent(values) {
		return ctx
	}
	return context.WithValue(ctx, clientUserAgentKey{}, values[0])
}

// ClientUserAgent returns the client User-Agent stored by
// WithClientUserAgent, or "" when there is none.
func ClientUserAgent(ctx context.Context) string {
	ua, _ := ctx.Value(clientUserAgentKey{}).(string)
	return ua
}

type clientUserAgentKey struct{}

type transport struct {
	base http.RoundTripper
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if clone.Header == nil {
		clone.Header = make(http.Header)
	}
	sanitizeHeaders(clone.Header)
	if _, ok := clone.Header["User-Agent"]; !ok {
		if ua := ClientUserAgent(clone.Context()); ua != "" {
			clone.Header["User-Agent"] = []string{ua}
		} else {
			clone.Header["User-Agent"] = []string{""}
		}
	}
	return t.base.RoundTrip(clone)
}

// sanitizeHeaders removes router identity headers in every spelling and folds
// non-canonically spelled User-Agent keys into the canonical one. Go only
// recognizes the canonical key, so leaving e.g. "user-agent" in place would
// let net/http add its default agent alongside the intended value.
func sanitizeHeaders(h http.Header) {
	var userAgentValues []string
	for name, values := range h {
		if strings.HasPrefix(strings.ToLower(name), "x-modelrouter-") {
			delete(h, name)
			continue
		}
		if strings.EqualFold(name, "User-Agent") && name != http.CanonicalHeaderKey("User-Agent") {
			userAgentValues = append(userAgentValues, values...)
			delete(h, name)
		}
	}
	if len(userAgentValues) > 0 {
		h["User-Agent"] = append(h["User-Agent"], userAgentValues...)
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
