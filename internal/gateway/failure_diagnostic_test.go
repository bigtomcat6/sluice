package gateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// diagnosticTimeoutError is a typed net.Error timeout with no useful text.
type diagnosticTimeoutError struct{}

func (diagnosticTimeoutError) Error() string   { return "synthetic timeout" }
func (diagnosticTimeoutError) Timeout() bool   { return true }
func (diagnosticTimeoutError) Temporary() bool { return true }

type diagnosticTimeoutReader struct{}

func (diagnosticTimeoutReader) Read([]byte) (int, error) {
	return 0, diagnosticTimeoutError{}
}

// assertRelayDiagnostic keeps the public failure shape fixed while checking the
// new local cause. Status and commit state are the relay's existing fields and
// must remain the real observed values, never a diagnostic rewrite.
func assertRelayDiagnostic(t *testing.T, result RelayResult, want DiagnosticReason) {
	t.Helper()
	if result.TerminalState != TerminalFailed {
		t.Fatalf("terminal = %s, want failed", result.TerminalState)
	}
	if result.Diagnostic != want {
		t.Fatalf("diagnostic = %q, want %q (result=%+v)", result.Diagnostic, want, result)
	}
}

// A Chat stream tool identity conflict is a fixed local parser cause. It must
// survive the commit boundary and keep the real upstream HTTP 200 plus the
// actual commit state alongside it.
func TestRelayDiagnosticToolIdentityConflictKeepsObservedStatusAndCommit(t *testing.T) {
	prefix := `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call-synthetic","type":"function","function":{"name":"synthetic_tool","arguments":"{}"}}]}}]}` + "\n\n"
	conflict := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-private","type":"function","function":{"arguments":""}}]}}]}` + "\n\n"
	// Before the first frame is committed the conflict has to happen inside
	// that single frame: a second frame would already be committed output.
	conflictBeforeCommit := `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call-synthetic","type":"function","function":{"name":"synthetic_tool","arguments":"{}"}},{"index":0,"id":"call-private","type":"function","function":{"arguments":""}}]}}]}` + "\n\n"

	for _, tc := range []struct {
		name       string
		wire       string
		committed  bool
		downstream int
	}{
		{
			name:       "before commit",
			wire:       conflictBeforeCommit + "data: [DONE]\n\n",
			committed:  false,
			downstream: http.StatusBadGateway,
		},
		{
			name:       "after commit",
			wire:       prefix + conflict + "data: [DONE]\n\n",
			committed:  true,
			downstream: http.StatusOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			result, err := Relay(context.Background(), rec, sseResponse([]byte(tc.wire)), relayOpts("", testRequestID, true))
			if err == nil {
				t.Fatal("tool identity conflict must fail the relay")
			}
			assertRelayDiagnostic(t, result, DiagnosticToolIdentityIDConflict)
			if result.UpstreamStatus != http.StatusOK {
				t.Fatalf("observed upstream status = %d, want the real 200", result.UpstreamStatus)
			}
			if result.CommitState != CommitYes || result.DownstreamStatus != tc.downstream {
				t.Fatalf("commit/status = %s/%d, want yes/%d", result.CommitState, result.DownstreamStatus, tc.downstream)
			}
			if result.ChatShape == nil || result.ChatShape.Reason != chatShapeReasonToolIdentityIDConflict || result.ChatShape.Committed != tc.committed {
				t.Fatalf("chat shape = %+v, want the fixed conflict attribution", result.ChatShape)
			}
			if strings.Contains(rec.Body.String(), "call-private") {
				t.Fatalf("conflicting tool identity reached the client: %q", rec.Body.String())
			}
			if tc.committed && !strings.Contains(rec.Body.String(), "call-synthetic") {
				t.Fatalf("committed prefix was not preserved: %q", rec.Body.String())
			}
		})
	}
}

// A known upstream error envelope event is distinct from a local malformed
// frame and from a truncated stream, before and after commit.
func TestRelayDiagnosticUpstreamStreamEnvelope(t *testing.T) {
	envelope := `data: {"error":{"code":429,"message":"synthetic upstream text"}}` + "\n\n"
	content := `data: {"choices":[{"index":0,"delta":{"content":"hello"}}]}` + "\n\n"

	for _, tc := range []struct {
		name       string
		wire       string
		committed  bool
		downstream int
	}{
		{"before commit", envelope, false, http.StatusBadGateway},
		{"after commit", content + envelope, true, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			result, err := Relay(context.Background(), rec, sseResponse([]byte(tc.wire)), relayOpts("", testRequestID, true))
			if err == nil {
				t.Fatal("an upstream error event must fail the relay")
			}
			assertRelayDiagnostic(t, result, DiagnosticUpstreamStream)
			if result.UpstreamStatus != http.StatusOK || result.CommitState != CommitYes || result.DownstreamStatus != tc.downstream {
				t.Fatalf("status/commit = %d/%s/%d, want 200/yes/%d", result.UpstreamStatus, result.CommitState, result.DownstreamStatus, tc.downstream)
			}
			if result.ErrorCode != CodeStreamFailed {
				t.Fatalf("error code = %s, want the existing stream failure", result.ErrorCode)
			}
			if strings.Contains(rec.Body.String(), "synthetic upstream text") {
				t.Fatalf("upstream text reached the client: %q", rec.Body.String())
			}
		})
	}
}

func TestRelayDiagnosticTruncatedAndMalformed(t *testing.T) {
	for _, tc := range []struct {
		name       string
		resp       *http.Response
		stream     bool
		wantReason DiagnosticReason
		wantCode   string
	}{
		{
			name:       "stream truncated without terminal",
			resp:       sseResponse([]byte(`data: {"choices":[{"index":0,"delta":{"content":"hello"}}]}` + "\n\n")),
			stream:     true,
			wantReason: DiagnosticStream,
			wantCode:   CodeStreamTruncated,
		},
		{
			name:       "stream malformed frame",
			resp:       sseResponse([]byte(`data: {"choices":[` + "\n\n")),
			stream:     true,
			wantReason: DiagnosticStream,
			wantCode:   CodeUpstreamProtocolMismatch,
		},
		{
			name:       "nonstream malformed representation",
			resp:       jsonResponse([]byte(`{"choices":[]}`)),
			wantReason: DiagnosticStream,
			wantCode:   CodeUpstreamProtocolMismatch,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := Relay(context.Background(), httptest.NewRecorder(), tc.resp, relayOpts("", testRequestID, tc.stream))
			if err == nil {
				t.Fatal("a malformed or truncated body must fail")
			}
			assertRelayDiagnostic(t, result, tc.wantReason)
			if result.ErrorCode != tc.wantCode {
				t.Fatalf("error code = %s, want %s", result.ErrorCode, tc.wantCode)
			}
			if result.UpstreamStatus != http.StatusOK {
				t.Fatalf("observed upstream status = %d, want the real 200", result.UpstreamStatus)
			}
		})
	}
}

func TestRelayDiagnosticHTTPRejection(t *testing.T) {
	resp := jsonResponse([]byte(`{"error":{"message":"synthetic upstream text"}}`))
	resp.StatusCode = http.StatusServiceUnavailable
	result, err := Relay(context.Background(), httptest.NewRecorder(), resp, relayOpts("", testRequestID, false))
	if err == nil {
		t.Fatal("a non-2xx response must fail")
	}
	assertRelayDiagnostic(t, result, DiagnosticHTTP)
	if result.UpstreamStatus != http.StatusServiceUnavailable {
		t.Fatalf("observed upstream status = %d, want the real 503", result.UpstreamStatus)
	}
	if result.Failure.Class != upstream.FailureTemporary {
		t.Fatalf("failure class = %d, want temporary", result.Failure.Class)
	}
}

// Native streams use the same closed causes: a decoder-validated upstream error
// frame is upstream_stream, while a missing normal terminal is the local stream
// cause. Before and after commit keep the real HTTP status and commit state.
func TestRelayDiagnosticNativeStream(t *testing.T) {
	classifier := upstream.NewFailureClassifier(configured.ProviderSpec{API: "openai-compatible"})
	options := RelayOptions{
		RequestID:         testRequestID,
		ProviderID:        "a",
		ExpectedStream:    true,
		ClientProtocol:    protocol.AnthropicMessages,
		UpstreamProtocol:  protocol.OpenAIChat,
		FailureClassifier: classifier,
	}
	envelope := []byte(`data: {"error":{"code":429,"message":"synthetic upstream text"}}` + "\n\n")
	prefix := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
		{Kind: protocol.EventStart, ID: "chatcmpl-diagnostic", Model: "vendor/chat"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: "hello"},
	}, false)

	t.Run("upstream error envelope", func(t *testing.T) {
		result, err := Relay(context.Background(), httptest.NewRecorder(), nativeStreamResponse(t, protocol.OpenAIChat, envelope, false), options)
		if err == nil {
			t.Fatal("a native upstream error event must fail the relay")
		}
		assertRelayDiagnostic(t, result, DiagnosticUpstreamStream)
		if result.UpstreamStatus != http.StatusOK {
			t.Fatalf("observed upstream status = %d, want the real 200", result.UpstreamStatus)
		}
	})

	t.Run("upstream error after committed output", func(t *testing.T) {
		wire := append(append([]byte(nil), prefix...), envelope...)
		// One byte at a time proves the prefix was read and committed before the
		// error frame; a single read would surface both in one decoder error.
		result, err := Relay(context.Background(), httptest.NewRecorder(), nativeStreamResponse(t, protocol.OpenAIChat, wire, true), options)
		if err == nil {
			t.Fatal("a native upstream error event must fail the relay")
		}
		assertRelayDiagnostic(t, result, DiagnosticUpstreamStream)
		if result.UpstreamStatus != http.StatusOK || result.CommitState != CommitYes || result.DownstreamStatus != http.StatusOK {
			t.Fatalf("status/commit = %d/%s/%d, want 200/yes/200", result.UpstreamStatus, result.CommitState, result.DownstreamStatus)
		}
	})

	t.Run("upstream error in one read keeps committed output", func(t *testing.T) {
		wire := append(append([]byte(nil), prefix...), envelope...)
		// A bytes.Reader hands the whole wire to the relay's single read, so the
		// text frame and the failing frame reach one Feed call. The decoded
		// prefix must still commit and be delivered exactly as when the frames
		// arrive in separate reads.
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, wire, false), options)
		if err == nil {
			t.Fatal("a native upstream error event must fail the relay")
		}
		assertRelayDiagnostic(t, result, DiagnosticUpstreamStream)
		if result.UpstreamStatus != http.StatusOK || result.CommitState != CommitYes || result.DownstreamStatus != http.StatusOK {
			t.Fatalf("status/commit = %d/%s/%d, want 200/yes/200", result.UpstreamStatus, result.CommitState, result.DownstreamStatus)
		}
		if !strings.Contains(recorder.Body.String(), "hello") {
			t.Fatalf("committed text was dropped from one read: %s", recorder.Body.String())
		}
	})

	t.Run("truncated without terminal", func(t *testing.T) {
		result, err := Relay(context.Background(), httptest.NewRecorder(), nativeStreamResponse(t, protocol.OpenAIChat, prefix, false), options)
		if err == nil {
			t.Fatal("a native stream without its terminal must fail")
		}
		assertRelayDiagnostic(t, result, DiagnosticStream)
		if result.ErrorCode != CodeStreamTruncated || result.UpstreamStatus != http.StatusOK {
			t.Fatalf("code/status = %s/%d, want truncated/200", result.ErrorCode, result.UpstreamStatus)
		}
	})
}

func TestRelayDiagnosticTimeoutAndCancel(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		resp := jsonResponse(nil)
		resp.Body = io.NopCloser(diagnosticTimeoutReader{})
		result, err := Relay(context.Background(), httptest.NewRecorder(), resp, relayOpts("", testRequestID, false))
		if err == nil {
			t.Fatal("a read timeout must fail")
		}
		assertRelayDiagnostic(t, result, DiagnosticTimeout)
		if result.ErrorCode != CodeUpstreamTimeout {
			t.Fatalf("error code = %s, want timeout", result.ErrorCode)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		result, err := Relay(ctx, httptest.NewRecorder(), sseResponse([]byte(`data: {"choices":[{"index":0,"delta":{"content":"hello"}}]}`+"\n\n")), relayOpts("", testRequestID, true))
		if err == nil {
			t.Fatal("a cancelled relay must fail")
		}
		if result.TerminalState != TerminalCancelled || result.Diagnostic != DiagnosticCancel {
			t.Fatalf("terminal/diagnostic = %s/%q, want cancelled/cancel", result.TerminalState, result.Diagnostic)
		}
	})
}

// The transport classifier reads only stdlib typed errors and sentinels; it
// never inspects error text. A non-nil error without a more specific type falls
// back to the fixed connect cause rather than an observed value.
func TestClassifyTransportError(t *testing.T) {
	dns := &url.Error{Op: "Post", URL: "https://synthetic.invalid", Err: &net.DNSError{Err: "synthetic", Name: "synthetic.invalid"}}
	dnsTimeout := &url.Error{Op: "Post", URL: "https://synthetic.invalid", Err: &net.DNSError{Err: "synthetic", Name: "synthetic.invalid", IsTimeout: true}}
	tlsVerification := &url.Error{Op: "Post", URL: "https://synthetic.invalid", Err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}}
	tlsRecord := &url.Error{Op: "Post", URL: "https://synthetic.invalid", Err: &tls.RecordHeaderError{Msg: "synthetic"}}
	tlsRecordValue := &url.Error{Op: "Post", URL: "https://synthetic.invalid", Err: tls.RecordHeaderError{Msg: "synthetic"}}
	tlsHandshake := &url.Error{Op: "Post", URL: "https://synthetic.invalid", Err: errors.New("tls: handshake failure")}
	connect := &url.Error{Op: "Post", URL: "https://synthetic.invalid", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("synthetic refusal")}}
	timeout := &url.Error{Op: "Post", URL: "https://synthetic.invalid", Err: &net.OpError{Op: "dial", Net: "tcp", Err: diagnosticTimeoutError{}}}

	for _, tc := range []struct {
		name string
		err  error
		want DiagnosticReason
	}{
		{"nil", nil, DiagnosticUnknown},
		{"cancel", fmt.Errorf("round trip: %w", context.Canceled), DiagnosticCancel},
		{"deadline", fmt.Errorf("round trip: %w", context.DeadlineExceeded), DiagnosticTimeout},
		{"timeout", timeout, DiagnosticTimeout},
		{"dns", dns, DiagnosticDNS},
		{"dns timeout is timeout", dnsTimeout, DiagnosticTimeout},
		{"tls verification", tlsVerification, DiagnosticTLS},
		{"tls record pointer", tlsRecord, DiagnosticTLS},
		{"tls record value", tlsRecordValue, DiagnosticTLS},
		{"opaque tls text is not inspected", tlsHandshake, DiagnosticConnect},
		{"connect", connect, DiagnosticConnect},
		{"unclassified transport", errors.New("synthetic opaque failure"), DiagnosticConnect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyTransportError(tc.err); got != tc.want {
				t.Fatalf("ClassifyTransportError(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

// Every diagnostic token is a fixed value aligned with the private failure
// evidence vocabulary; no value is derived from an error value or text.
func TestDiagnosticReasonVocabularyIsFinite(t *testing.T) {
	fixed := []struct {
		value DiagnosticReason
		token string
	}{
		{DiagnosticUnknown, "unknown"},
		{DiagnosticHTTP, "http"},
		{DiagnosticUpstreamStream, "upstream_stream"},
		{DiagnosticToolIdentityIDConflict, "tool_identity_id_conflict"},
		{DiagnosticStream, "stream"},
		{DiagnosticTimeout, "timeout"},
		{DiagnosticCancel, "cancel"},
		{DiagnosticDNS, "dns"},
		{DiagnosticConnect, "connect"},
		{DiagnosticTLS, "tls"},
	}
	for _, tc := range fixed {
		if string(tc.value) != tc.token {
			t.Fatalf("diagnostic token %q = %q, want the fixed %q", tc.value, string(tc.value), tc.token)
		}
	}
}
