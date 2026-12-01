package app

import (
	"net"
	"net/http"
	"time"
)

// Router-owned upstream connection bounds. These end the wait for a usable
// connection and for the first response header before Relay can begin; they are
// independent of the relay write/idle/total bounds and of the overall dispatch
// context.
const (
	upstreamDialTimeout           = 10 * time.Second
	upstreamTLSHandshakeTimeout   = 10 * time.Second
	upstreamResponseHeaderTimeout = 180 * time.Second
)

// upstreamKeepAlive is the TCP keep-alive interval for pooled upstream
// connections. It is not a request-lifetime bound.
const upstreamKeepAlive = 30 * time.Second

// productionDialer is the single private dialer behind every production
// upstream connection. A function, not a package variable, so no mutable
// process-global transport state exists.
func productionDialer() *net.Dialer {
	return &net.Dialer{Timeout: upstreamDialTimeout, KeepAlive: upstreamKeepAlive}
}

// cloneUpstreamTransport is the testable construction seam for the production
// round tripper. Production always supplies productionDialer and the fixed
// bounds; tests replace this function to record exactly which dialer, base and
// bounds production hands to the clone, then restore it. It defaults to the real
// constructor, so production behavior is unchanged and no mutable transport
// state exists.
var cloneUpstreamTransport = func(base http.RoundTripper, dialer *net.Dialer, tlsHandshakeTimeout, responseHeaderTimeout time.Duration) http.RoundTripper {
	return boundedRoundTripper(base, dialer, tlsHandshakeTimeout, responseHeaderTimeout)
}

// productionRoundTripper wraps the process-default transport with the fixed
// Router-owned dial, TLS handshake and response-header bounds. A base that is
// not a real *http.Transport (the deterministic test fakes) is returned
// unchanged so injected seams keep their exact behavior. The base is cloned
// rather than mutated, so the process-global transport is never altered and
// there is no automatic retry.
func productionRoundTripper(base http.RoundTripper) http.RoundTripper {
	return cloneUpstreamTransport(base, productionDialer(), upstreamTLSHandshakeTimeout, upstreamResponseHeaderTimeout)
}

// V2 always dials the configured destination directly. Reuse the bounded clone
// for real transports; fake RoundTrippers keep the existing test seam intact.
func configuredRoundTripper(base http.RoundTripper) http.RoundTripper {
	bounded := productionRoundTripper(base)
	if transport, ok := bounded.(*http.Transport); ok {
		transport.Proxy = nil
	}
	return bounded
}

// boundedRoundTripper is the factored constructor. Production passes the
// private production dialer and the fixed constants above; tests pass a dialer
// and short bounds to exercise the response-header timeout without waiting for
// the production durations.
func boundedRoundTripper(base http.RoundTripper, dialer *net.Dialer, tlsHandshakeTimeout, responseHeaderTimeout time.Duration) http.RoundTripper {
	transport, ok := base.(*http.Transport)
	if !ok {
		return base
	}
	clone := transport.Clone()
	clone.DialContext = dialer.DialContext
	clone.TLSHandshakeTimeout = tlsHandshakeTimeout
	clone.ResponseHeaderTimeout = responseHeaderTimeout
	return clone
}
