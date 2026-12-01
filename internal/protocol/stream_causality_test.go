package protocol

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
	"testing"
)

func TestDecoderStopsAtFirstFailure(t *testing.T) {
	const first = "data: {\"type\":\"error\",\"error\":{\"type\":\"mystery_error\"}}\n\n"
	for _, later := range []string{
		"id: \xff\ndata: {}\n\n",
		strings.Repeat(": padding\n", maxFrameBytes/10+1) + "\n",
		"data: " + strings.Repeat("x", maxFrameBytes+1),
	} {
		for _, size := range []int{1, len(first) - 1, len(first + later)} {
			d, err := NewDecoder(AnthropicMessages)
			if err != nil {
				t.Fatal(err)
			}
			wire := []byte(first + later)
			for start := 0; start < len(wire); start += size {
				_, err = d.Feed(wire[start:min(start+size, len(wire))])
				if err != nil {
					break
				}
			}
			var failure *Error
			if !errors.As(err, &failure) || failure.Code != CodeUpstreamFailed {
				t.Fatalf("later framing failure overrode first decoder failure, chunk=%d: %v", size, err)
			}
		}
	}
}

func TestDecoderFailureFrameEvidence(t *testing.T) {
	const unknown = `{"type":"error","error":{"type":"mystery_error"}}`
	const known = "data: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\"}}\n\n"
	for _, tc := range []struct {
		name string
		wire string
		want string
	}{
		{"unknown first", "data: " + unknown + "\n\n" + known, unknown},
		{"normal first", "data: {\"type\":\"ping\"}\n\ndata: " + unknown + "\n\n" + known, unknown},
		{"invalid metadata", "id: \xff\n" + known + known, ""},
		{"event mismatch", "event: ping\n" + known + known, ""},
		{"malformed", "data: {\n\n" + known, ""},
		{"duplicate", "data: {\"type\":\"error\",\"type\":\"error\"}\n\n" + known, ""},
		{"truncated", strings.TrimSuffix(known, "\n"), ""},
	} {
		for _, size := range []int{1, len(tc.wire) - 1, len(tc.wire)} {
			t.Run(tc.name+"/"+strconv.Itoa(size), func(t *testing.T) {
				d, err := NewDecoder(AnthropicMessages)
				if err != nil {
					t.Fatal(err)
				}
				wire := []byte(tc.wire)
				for start := 0; start < len(wire); start += size {
					_, err = d.Feed(wire[start:min(start+size, len(wire))])
					if err != nil {
						break
					}
				}
				if err == nil {
					_, err = d.Close()
				}
				clear(wire)
				if err == nil || !bytes.Equal(d.UpstreamErrorFrame(), []byte(tc.want)) {
					t.Fatalf("failure frame is not owned by first decoder error: frame=%q want=%q err=%v", d.UpstreamErrorFrame(), tc.want, err)
				}
				if _, err := d.Feed([]byte(known)); err == nil || !bytes.Equal(d.UpstreamErrorFrame(), []byte(tc.want)) {
					t.Fatal("a later feed replaced the failure frame")
				}
			})
		}
	}
}
