package integration

// Test-only read boundary at the Core's outbound relay edge. The conformance
// harness uses it to replay the same upstream bytes with one whole-body read or
// one completed protocol frame per read, independent of TCP segmentation,
// upstream flush timing or the process-global default transport's buffering.

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

func TestProtocolConformanceErrorPairComparesHTTPJSON(t *testing.T) {
	whole := conformanceErrorOutcome{
		status: http.StatusBadGateway,
		header: http.Header{"Content-Type": {"application/json"}},
		raw:    []byte(`{"error":{"code":"stream_failed","message":"fixed message"},"request_id":"00000000000000000000000000000001"}`),
	}
	for _, tc := range []struct {
		name, wholeBody, framedBody string
		wantDiff                    bool
	}{
		{"different request ID and field order", "", `{"request_id":"00000000000000000000000000000002", "error":{"message":"fixed message", "code":"stream_failed"}}`, false},
		{"different message", "", `{"error":{"code":"stream_failed","message":"other message"},"request_id":"00000000000000000000000000000002"}`, true},
		{"extra property", "", `{"error":{"code":"stream_failed","message":"fixed message","id":"extra"},"request_id":"00000000000000000000000000000002"}`, true},
		{"missing request ID", "", `{"error":{"code":"stream_failed","message":"fixed message"}}`, true},
		{"different nested request ID", `{"error":{"code":"stream_failed","request_id":"00000000000000000000000000000001"}}`, `{"error":{"code":"stream_failed","request_id":"00000000000000000000000000000002"}}`, false},
		{"different non-generated ID property", `{"error":{"code":"stream_failed","id":"one"}}`, `{"error":{"code":"stream_failed","id":"two"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			whole := whole
			if tc.wholeBody != "" {
				whole.raw = []byte(tc.wholeBody)
			}
			framed := whole
			framed.raw = []byte(tc.framedBody)
			err := compareConformanceErrorPair(t, protocol.OpenAIChat, whole, framed)
			if tc.wantDiff {
				if err == nil || !strings.Contains(err.Error(), "changed the client JSON error") {
					t.Fatalf("want a JSON body mismatch, got %v", err)
				}
			} else if err != nil {
				t.Fatalf("volatile request IDs and object member order must not cause a mismatch: %v", err)
			}
		})
	}
}

type protocolReadMode uint8

const (
	protocolReadDefault protocolReadMode = iota
	protocolReadWhole
	protocolReadPerFrame
)

type protocolReadTransport struct {
	base     http.RoundTripper
	mode     protocolReadMode
	upstream protocol.ID
}

func (t *protocolReadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	switch t.mode {
	case protocolReadWhole:
		resp.Body = &protocolWholeBody{body: resp.Body}
	case protocolReadPerFrame:
		resp.Body = &protocolFrameBody{body: resp.Body, ndjson: t.upstream == protocol.Ollama}
	}
	return resp, nil
}

// protocolWholeBody returns the complete upstream body from its first Read.
// The relay's copy buffer is larger than every conformance stream, so the
// decoder sees exactly one Feed for the fixture body.
type protocolWholeBody struct {
	body   io.ReadCloser
	data   []byte
	err    error
	loaded bool
}

func (b *protocolWholeBody) Read(p []byte) (int, error) {
	if !b.loaded {
		b.loaded = true
		b.data, b.err = io.ReadAll(b.body)
	}
	if len(b.data) > 0 {
		n := copy(p, b.data)
		b.data = b.data[n:]
		return n, nil
	}
	if b.err != nil {
		err := b.err
		b.err = nil
		return 0, err
	}
	return 0, io.EOF
}

func (b *protocolWholeBody) Close() error { return b.body.Close() }

// protocolFrameBody never returns bytes from two protocol frames in one Read.
// A caller with a smaller buffer can still split one frame, but the next frame
// always starts a later Read.
type protocolFrameBody struct {
	body    io.ReadCloser
	ndjson  bool
	pending []byte
	eof     bool
	err     error
}

func (b *protocolFrameBody) Read(p []byte) (int, error) {
	for {
		if n := protocolFrameBoundary(b.pending, b.ndjson); n > 0 {
			if n > len(p) {
				n = len(p)
			}
			copy(p, b.pending[:n])
			b.pending = b.pending[n:]
			return n, nil
		}
		if b.eof {
			if len(b.pending) > 0 {
				n := copy(p, b.pending)
				b.pending = b.pending[n:]
				return n, nil
			}
			if b.err != nil {
				err := b.err
				b.err = nil
				return 0, err
			}
			return 0, io.EOF
		}
		var chunk [16 << 10]byte
		n, err := b.body.Read(chunk[:])
		b.pending = append(b.pending, chunk[:n]...)
		if err != nil {
			b.eof = true
			if err != io.EOF {
				b.err = err
			}
		}
	}
}

func (b *protocolFrameBody) Close() error { return b.body.Close() }

func protocolFrameBoundary(pending []byte, ndjson bool) int {
	if ndjson {
		if i := bytes.IndexByte(pending, '\n'); i >= 0 {
			return i + 1
		}
		return 0
	}
	n := 0
	if i := bytes.Index(pending, []byte("\n\n")); i >= 0 {
		n = i + 2
	}
	if i := bytes.Index(pending, []byte("\r\n\r\n")); i >= 0 {
		if n == 0 || i+4 < n {
			n = i + 4
		}
	}
	return n
}
