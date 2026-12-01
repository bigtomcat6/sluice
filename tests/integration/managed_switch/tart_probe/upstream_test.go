//go:build tartprobe

package tartprobe

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"sluice/internal/gateway"
	"sluice/internal/protocol"
)

// Call the real fake-upstream HTTP handler with memory-backed streams. This
// exercises its HTTP serialization and Core's real relay without starting a VM,
// opening a port, or copying the SSE fixture into Go.
func TestTartResponsesFixtureThroughCoreRelay(t *testing.T) {
	const request = `{"model":"modelresponses","stream":true,"input":[{"type":"message","role":"user","content":"TURN-3"}]}`
	req, _, err := protocol.DecodeRequest(protocol.OpenAIResponses, []byte(request), protocol.RequestOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "python3", "-IB", "-c", `
import io, os, sys
sys.path.insert(0, ".")
import upstream

body = sys.stdin.buffer.read()
upstream.LOG_PATH = os.devnull
handler = upstream.Handler.__new__(upstream.Handler)
handler.request_version = "HTTP/1.1"
handler.command = "POST"
handler.path = "/v1/responses"
handler.requestline = "POST /v1/responses HTTP/1.1"
handler.headers = {"Host": "127.0.0.1:19000", "Content-Type": "application/json",
                   "Content-Length": str(len(body))}
handler.request = None  # The API upstream uses plain HTTP, not subscription TLS.
handler.client_address = ("127.0.0.1", 1)
handler.rfile = io.BytesIO(body)
handler.wfile = sys.stdout.buffer
handler.do_POST()
`)
	cmd.Stdin = strings.NewReader(request)
	wire, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("synthetic HTTP handler: %v\n%s", err, wire)
	}
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(wire)), &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	out := httptest.NewRecorder()
	result, err := gateway.Relay(t.Context(), out, resp, gateway.RelayOptions{
		RequestID: strings.Repeat("a", 32), ProviderID: "a", ExpectedStream: req.Stream,
		ClientProtocol: protocol.OpenAIResponses, UpstreamProtocol: protocol.OpenAIResponses,
	})
	if err != nil || out.Code != http.StatusOK || result.TerminalState != gateway.TerminalCompleted || result.FirstTextAt == nil {
		decoder, decErr := protocol.NewDecoder(protocol.OpenAIResponses)
		if decErr == nil {
			_, decErr = decoder.Feed(body)
		}
		t.Fatalf("upstream=%d downstream=%d commit=%s terminal=%s code=%s: %v (decoder: %v)",
			result.UpstreamStatus, out.Code, result.CommitState, result.TerminalState, result.ErrorCode, err, decErr)
	}
	decoder, err := protocol.NewDecoder(protocol.OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	frames, err := decoder.Feed(out.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decoder.Close(); err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	for _, frame := range frames {
		for _, event := range frame.Events {
			if event.Kind == protocol.EventText {
				text.WriteString(event.Text)
			}
		}
	}
	if text.String() != "ANSWER-3" {
		t.Fatal("Core relay did not deliver the exact round-three sentinel")
	}
}
