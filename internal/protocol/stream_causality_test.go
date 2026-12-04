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

// TestFeedReturnsFramesBeforeFailure pins the decoder contract that a Feed
// error never discards frames it already decoded. The relay relies on this to
// deliver upstream text that shares one network read with a later failing
// frame, exactly as it would if the frames arrived in separate reads.
func TestFeedReturnsFramesBeforeFailure(t *testing.T) {
	text := []byte("data: {\"id\":\"chatcmpl-text\",\"model\":\"wire-large\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"kept\"},\"finish_reason\":null}]}\n\n")
	errorFrame := []byte(`{"error":{"code":429,"message":"synthetic"}}`)
	wire := append(append([]byte(nil), text...), []byte("data: "+string(errorFrame)+"\n\n")...)

	collect := func(t *testing.T, chunks ...[]byte) ([]Frame, error) {
		t.Helper()
		d, err := NewDecoder(OpenAIChat)
		if err != nil {
			t.Fatal(err)
		}
		var frames []Frame
		for _, chunk := range chunks {
			more, err := d.Feed(chunk)
			frames = append(frames, more...)
			if err != nil {
				return frames, err
			}
		}
		return frames, nil
	}

	whole, wholeErr := collect(t, wire)
	single, singleErr := collect(t, text, []byte("data: "+string(errorFrame)+"\n\n"))
	for name, err := range map[string]error{"whole": wholeErr, "single": singleErr} {
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != CodeUpstreamFailed {
			t.Fatalf("%s feed err = %v, want upstream-failed", name, err)
		}
	}
	if len(whole) != 1 || len(single) != 1 {
		t.Fatalf("frames whole=%d single=%d, want the one text frame before the failure", len(whole), len(single))
	}
	for name, frames := range map[string][]Frame{"whole": whole, "single": single} {
		if got := string(frames[0].Native); got != string(textFrameData(text)) {
			t.Fatalf("%s retained frame = %q", name, got)
		}
		found := false
		for _, event := range frames[0].Events {
			if event.Kind == EventText && event.Text == "kept" {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s text event was discarded: %+v", name, frames[0].Events)
		}
	}
	d, err := NewDecoder(OpenAIChat)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Feed(wire); err == nil {
		t.Fatal("expected the error frame to fail")
	}
	if got := d.UpstreamErrorFrame(); string(got) != string(errorFrame) {
		t.Fatalf("failure evidence = %q want %q", got, errorFrame)
	}
}

func textFrameData(frame []byte) []byte {
	data := bytes.TrimPrefix(bytes.TrimSpace(frame), []byte("data: "))
	return bytes.TrimSpace(data)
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
