// Package outboundtest provides assertions for verifying that HTTP requests
// leaving the router carry no Sluice identity. Test doubles that stand in
// for upstream servers call these on the received request headers.
package outboundtest

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
)

// identityTokens are matched case-insensitively against header names, header
// values and captured request bodies: no request may carry or mention a
// router identity or a client-owned identity field that must stay on the first
// hop. "router/" covers a synthesized product agent such as Router/<version>;
// go-http-client is net/http's default agent, which must never be allowed to
// stand in for a blank User-Agent.
var identityTokens = []string{"sluice", "local-llm-router", "x-modelrouter-", "router/", "go-http-client", "opencode-session", "prompt_cache_key", "safety_identifier"}

// AssertNoRouterIdentity reports via t.Errorf when h contains a header whose
// name starts with X-ModelRouter- (case-insensitive) or whose name or value
// contains a router identity substring. It never calls t.Fatal, so it is safe
// to call from goroutines other than the test's.
func AssertNoRouterIdentity(t testing.TB, h http.Header) {
	t.Helper()
	for name, values := range h {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-modelrouter-") {
			t.Errorf("header %s is a router identity header; outbound requests must not carry it", name)
			continue
		}
		if containsAny(lower) {
			t.Errorf("header name %s mentions the router identity", name)
			continue
		}
		for _, value := range values {
			if containsAny(strings.ToLower(value)) {
				t.Errorf("header %s value %q mentions the router identity", name, value)
			}
		}
	}
}

// AssertBlankUserAgent reports via t.Errorf unless h sends User-Agent as
// exactly one empty value, which keeps net/http from adding a default agent.
// It never calls t.Fatal, so it is safe to call from goroutines other than the
// test's.
func AssertBlankUserAgent(t testing.TB, h http.Header) {
	t.Helper()
	values, ok := h["User-Agent"]
	if !ok || len(values) != 1 || values[0] != "" {
		t.Errorf("User-Agent must be exactly one empty value, got %#v", values)
	}
}

// WireRequest is one captured vendor request: the bytes and metadata a test
// observed either just before the transport reached its destination or, for
// receiver evidence, after a real HTTP server parsed it back from the wire.
type WireRequest struct {
	Method string
	URL    string
	Header http.Header
	Body   []byte
}

// CaptureWire copies req into a WireRequest and restores its body so the
// request can still be delivered. Tests call it inside the injected transport,
// after outbound.Transport has sanitized the headers, or inside a real HTTP
// receiver handler, where it sees only bytes that crossed a socket. A server
// request carries an origin-form URL, so the absolute URL is rebuilt from the
// received Host, TLS state and RequestURI.
func CaptureWire(t testing.TB, req *http.Request) WireRequest {
	t.Helper()
	wire := WireRequest{Method: req.Method, URL: receivedURL(req), Header: req.Header.Clone()}
	if req.Body == nil || req.Body == http.NoBody {
		return wire
	}
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		t.Errorf("capture vendor request body: %v", err)
		return wire
	}
	_ = req.Body.Close()
	wire.Body = raw
	req.Body = io.NopCloser(bytes.NewReader(raw))
	return wire
}

// receivedURL reconstructs the absolute request URL for a server-side request.
// net/http parses an origin-form request target into URL.Path/Query only, so a
// capture that calls URL.String() at a receiver would otherwise lose the scheme
// and Host that selected the vendor.
func receivedURL(req *http.Request) string {
	if req.URL == nil {
		return ""
	}
	if req.URL.IsAbs() {
		return req.URL.String()
	}
	scheme := "http"
	if req.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + req.Host + req.URL.RequestURI()
}

// WireOptions selects the User-Agent policy and, optionally, the complete
// protocol header set for one captured vendor request.
type WireOptions struct {
	// InboundUserAgent is the exact trusted client User-Agent the request must
	// forward as one value. Empty expects the blank policy; see AtReceiver for
	// how a real receiver observes it.
	InboundUserAgent string
	// AcceptAnyUserAgent accepts exactly one nonempty printable value, for a
	// future provider custom value. It is not a client product agent.
	AcceptAnyUserAgent bool
	// AllowedHeaders, when nonempty, is the complete case-insensitive set of
	// header names the target protocol may carry. Any other header fails, so
	// the check is a positive protocol allowlist rather than a list of known
	// bad names. It includes User-Agent when the policy allows one.
	AllowedHeaders []string
	// AtReceiver selects real-receiver serialization semantics. net/http omits
	// a blank User-Agent value from the wire, so a blank policy is observed as
	// an absent header there; a nonblank default is still rejected.
	AtReceiver bool
}

// AssertVendorWire asserts the reviewed vendor-wire invariants on a captured
// request: no router identity in the method, URL, headers or body; the exact
// trusted User-Agent (or the blank policy, which a real receiver observes as an
// absent header); and no client network identity or session spelling carried
// to the vendor. It never calls t.Fatal, so it is safe to call from goroutines
// other than the test's.
func AssertVendorWire(t testing.TB, wire WireRequest, options ...WireOptions) {
	t.Helper()
	opt := WireOptions{}
	if len(options) > 0 {
		opt = options[0]
	}
	AssertNoRouterIdentity(t, wire.Header)
	if len(opt.AllowedHeaders) > 0 {
		allowed := make(map[string]bool, len(opt.AllowedHeaders))
		for _, name := range opt.AllowedHeaders {
			allowed[strings.ToLower(name)] = true
		}
		for name := range wire.Header {
			if !allowed[strings.ToLower(name)] {
				t.Errorf("vendor request carries header %s outside the protocol allowlist", name)
			}
		}
	}
	switch {
	case opt.InboundUserAgent != "":
		values, ok := wire.Header["User-Agent"]
		if !ok || len(values) != 1 || values[0] != opt.InboundUserAgent {
			t.Errorf("User-Agent must be exactly the trusted inbound value %q, got %#v", opt.InboundUserAgent, values)
		}
	case opt.AcceptAnyUserAgent:
		values, ok := wire.Header["User-Agent"]
		if !ok || len(values) != 1 || !validUserAgentValue(values[0]) {
			t.Errorf("User-Agent must be exactly one nonempty printable value, got %#v", values)
		}
	case opt.AtReceiver:
		// A real HTTP receiver never sees the canonical blank value: net/http
		// suppresses a blank User-Agent while serializing, which is the wire
		// form that prevents its default agent. Any nonblank value is a leak.
		values, ok := wire.Header["User-Agent"]
		if ok && (len(values) != 1 || values[0] != "") {
			t.Errorf("User-Agent must be absent after serialization for a blank policy, got %#v", values)
		}
	default:
		AssertBlankUserAgent(t, wire.Header)
	}
	for name := range wire.Header {
		lower := strings.ToLower(name)
		if strings.Contains(lower, "opencode-session") {
			t.Errorf("vendor request carries session header %s; the session stays on the first hop", name)
			continue
		}
		switch lower {
		case "origin", "referer", "forwarded", "via", "from", "x-real-ip", "cf-connecting-ip", "true-client-ip", "x-client-ip":
			t.Errorf("vendor request carries client network identity header %s", name)
			continue
		}
		if strings.HasPrefix(lower, "x-forwarded-") {
			t.Errorf("vendor request carries forwarding header %s", name)
		}
	}
	if len(wire.Body) > 0 {
		lower := strings.ToLower(string(wire.Body))
		for _, token := range identityTokens {
			if strings.Contains(lower, token) {
				t.Errorf("captured vendor body mentions router identity %q", token)
			}
		}
	}
}

func validUserAgentValue(value string) bool {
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

func containsAny(lower string) bool {
	for _, token := range identityTokens {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}
