package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
)

// DiagnosticReason is the closed local cause recorded on RelayResult. Every
// value is a fixed token chosen by a local branch; an upstream error code,
// type, message or other observed value can never become one. The tokens align
// with the private failure-evidence vocabulary, so callers may persist a token
// but never the error value or text it came from.
type DiagnosticReason string

const (
	DiagnosticUnknown                DiagnosticReason = "unknown"
	DiagnosticHTTP                   DiagnosticReason = "http"
	DiagnosticUpstreamStream         DiagnosticReason = "upstream_stream"
	DiagnosticToolIdentityIDConflict DiagnosticReason = "tool_identity_id_conflict"
	DiagnosticStream                 DiagnosticReason = "stream"
	DiagnosticTimeout                DiagnosticReason = "timeout"
	DiagnosticCancel                 DiagnosticReason = "cancel"
	DiagnosticDNS                    DiagnosticReason = "dns"
	DiagnosticConnect                DiagnosticReason = "connect"
	DiagnosticTLS                    DiagnosticReason = "tls"
)

// RoundTripWithTLSObservation detects handshake errors without inspecting text:
// not all TLS alerts have a public Go error type. Match the hook's error to
// the returned error so an unused dial's failure is not blamed on the request.
func RoundTripWithTLSObservation(rt http.RoundTripper, req *http.Request) (*http.Response, error, bool) {
	var handshakeErr atomic.Pointer[error]
	trace := &httptrace.ClientTrace{TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
		if err != nil {
			handshakeErr.CompareAndSwap(nil, &err)
		}
	}}
	resp, err := rt.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	// Hooks can run after RoundTrip returns. Clear the transient error and
	// prevent a late callback from storing another one.
	var finished error
	observed := handshakeErr.Swap(&finished)
	return resp, err, observed != nil && errors.Is(err, *observed)
}

// ClassifyTransportError maps one failed transport operation to a fixed local
// cause. It inspects only standard-library error types and sentinels; error
// text is never read or retained. A non-nil error with no more specific
// classification is a transport/connect failure.
func ClassifyTransportError(err error) DiagnosticReason {
	if err == nil {
		return DiagnosticUnknown
	}
	if errors.Is(err, context.Canceled) {
		return DiagnosticCancel
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return DiagnosticTimeout
	}
	// A DNS failure is checked before the generic net.Error timeout because it
	// also implements that interface; a timeout is still a timeout.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsTimeout {
			return DiagnosticTimeout
		}
		return DiagnosticDNS
	}
	var certificateErr *tls.CertificateVerificationError
	if errors.As(err, &certificateErr) {
		return DiagnosticTLS
	}
	// The standard library returns this one by value; a wrapped pointer form is
	// accepted as the same TLS cause.
	var recordErr tls.RecordHeaderError
	if errors.As(err, &recordErr) {
		return DiagnosticTLS
	}
	var recordErrPtr *tls.RecordHeaderError
	if errors.As(err, &recordErrPtr) {
		return DiagnosticTLS
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return DiagnosticTimeout
	}
	return DiagnosticConnect
}
