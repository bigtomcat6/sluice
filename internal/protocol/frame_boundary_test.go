package protocol

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestNativeFrameBounds(t *testing.T) {
	t.Run("bytewise", func(t *testing.T) {
		for _, ndjson := range []bool{false, true} {
			f := &framer{ndjson: ndjson}
			wire := "data: {\"text\":\"雪\"}\r\n\r\n"
			if ndjson {
				wire = "{\"text\":\"雪\"}\n"
			}
			var frames []frame
			for _, b := range []byte(wire) {
				out, err := f.push([]byte{b})
				if err != nil {
					t.Fatal(err)
				}
				frames = append(frames, out...)
			}
			if len(frames) != 1 || string(frames[0].data) != `{"text":"雪"}` {
				t.Fatalf("framing = %#v", frames)
			}
			if _, err := f.finish(); err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Run("strict_documents", func(t *testing.T) {
		for _, raw := range []string{`{"x":1,"x":2}`, `{"x":"\ud800"}`, `{"x":"\udfff"}`, `{"x":` + strings.Repeat("[", 65) + "0" + strings.Repeat("]", 65) + "}", "{\"x\":\"\xff\"}"} {
			if err := checkDocument([]byte(raw), maxResponseBytes); err == nil {
				t.Fatal("accepted non-strict document")
			}
		}
	})
	t.Run("frame_limit_and_truncation", func(t *testing.T) {
		for _, ndjson := range []bool{false, true} {
			f := &framer{ndjson: ndjson}
			wire := strings.Repeat("x", maxFrameBytes+1)
			if !ndjson {
				wire = "data: " + wire
			}
			if _, err := f.push([]byte(wire)); err == nil {
				t.Fatal("accepted oversized unterminated frame")
			}
		}
		f := &framer{}
		if _, err := f.push([]byte("data: {}\n")); err != nil {
			t.Fatal(err)
		}
		if _, err := f.finish(); err == nil {
			t.Fatal("accepted truncated SSE")
		}
	})
	t.Run("output_limit", func(t *testing.T) {
		e, _ := NewEncoder(OpenAIChat)
		if _, err := e.Encode(Event{Kind: EventText, Text: strings.Repeat("x", maxFrameBytes)}); err == nil {
			t.Fatal("accepted oversized output event")
		}
	})
	t.Run("shared_accumulation", func(t *testing.T) {
		a := &argBuffer{}
		chunk := strings.Repeat("x", 1<<20)
		for i := 0; i < 32; i++ {
			if err := a.add(i, chunk); err != nil {
				t.Fatal(err)
			}
		}
		if err := a.add(33, "x"); err == nil {
			t.Fatal("per-tool instead of shared budget")
		}
	})
	t.Run("native_owned", func(t *testing.T) {
		d, _ := NewDecoder(OpenAIChat)
		wire := []byte("data: {\"model\":\"native\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n")
		frames, err := d.Feed(wire)
		if err != nil || len(frames) != 1 {
			t.Fatalf("feed %v", err)
		}
		clear(wire)
		if !bytes.Contains(frames[0].Native, []byte(`"model":"native"`)) || len(frames[0].Events) == 0 {
			t.Fatal("native frame not retained independently")
		}
	})
}

// TestPendingLineScanIsLinearAcrossChunks pins the incremental scan cursor
// deterministically through a byte-count seam rather than wall-clock timing.
// The target-aware 16 MiB SSE frame arrives through many small reads; scanning
// or copying the whole pending line on every read would be quadratic.
func TestPendingLineScanIsLinearAcrossChunks(t *testing.T) {
	const chunkSize = 4 << 10
	for _, tc := range []struct {
		name   string
		ndjson bool
		wire   []byte
	}{
		{
			name: "sse",
			// A comment line plus its LF fills the 16 MiB cross-stream bound.
			wire: []byte(":" + strings.Repeat("x", maxCrossStreamFrameBytes-2) + "\n\n"),
		},
		{
			name:   "ndjson",
			ndjson: true,
			wire:   []byte(strings.Repeat("x", maxCrossStreamFrameBytes-1) + "\n"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var scanFramer *framer
			var feed func([]byte) error
			if tc.ndjson {
				f := &framer{ndjson: true, limit: maxCrossStreamFrameBytes}
				scanFramer = f
				feed = func(p []byte) error {
					_, err := f.push(p)
					return err
				}
			} else {
				decoder, err := NewDecoderForTarget(OpenAIChat, OpenAIResponses)
				if err != nil {
					t.Fatal(err)
				}
				if decoder.framer.limit != maxCrossStreamFrameBytes {
					t.Fatalf("target-aware framer limit = %d, want %d", decoder.framer.limit, maxCrossStreamFrameBytes)
				}
				scanFramer = decoder.framer
				feed = func(p []byte) error {
					_, err := decoder.Feed(p)
					return err
				}
			}
			for start := 0; start < len(tc.wire); start += chunkSize {
				end := min(start+chunkSize, len(tc.wire))
				if err := feed(tc.wire[start:end]); err != nil {
					t.Fatalf("feed at %d: %v", start, err)
				}
				if scanFramer.workBytes > end {
					t.Fatalf("framing work after %d appended bytes = %d, want at most the appended bytes", end, scanFramer.workBytes)
				}
			}
		})
	}
}

func TestFramerChunkBoundaryEquivalence(t *testing.T) {
	type capturedFrame struct {
		event string
		data  string
	}
	type captured struct {
		frames []capturedFrame
		err    string
	}
	capture := func(ndjson bool, limit int, wire []byte, chunkSize int) captured {
		f := &framer{ndjson: ndjson, limit: limit}
		var out captured
		emit := func(fr frame) error {
			out.frames = append(out.frames, capturedFrame{event: fr.event, data: string(fr.data)})
			return nil
		}
		for start := 0; start < len(wire); start += chunkSize {
			end := min(start+chunkSize, len(wire))
			if err := f.pushTo(wire[start:end], emit); err != nil {
				out.err = err.Error()
				return out
			}
		}
		tail, err := f.finish()
		if err != nil {
			out.err = err.Error()
			return out
		}
		for _, fr := range tail {
			out.frames = append(out.frames, capturedFrame{event: fr.event, data: string(fr.data)})
		}
		return out
	}
	sizes := func(wire []byte) []int {
		candidates := []int{1, 2, 3, 7, 13, 64, 127, 301, 4096, len(wire) - 1, len(wire)}
		if i := bytes.IndexByte(wire, '\r'); i >= 0 {
			candidates = append(candidates, i+1, i+2)
		}
		var out []int
		seen := map[int]bool{}
		for _, size := range candidates {
			if size > 0 && size <= len(wire) && !seen[size] {
				seen[size] = true
				out = append(out, size)
			}
		}
		return out
	}
	longLine := strings.Repeat("a", 300)
	for _, tc := range []struct {
		name       string
		ndjson     bool
		wire       []byte
		wantFrames int
		wantErr    bool
	}{
		{
			name: "sse",
			wire: []byte(": keepalive\n" +
				"event: delta\r\n" +
				"id: 7\n" +
				"data: " + longLine + "\r\n" +
				"data: second\n" +
				"retry: 10\n" +
				"\n" +
				"\n" +
				"data: short\n" +
				"\n" +
				"data: unterminated"),
			wantFrames: 2,
			wantErr:    true,
		},
		{
			name:   "ndjson",
			ndjson: true,
			wire: []byte(`{"a":1}` + "\n" +
				strings.Repeat(" ", 5) + "\n" +
				`{"b":"` + longLine + `"}` + "\r\n" +
				`{"c":3}` + "\n" +
				`{"d":4}`),
			wantFrames: 4,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := capture(tc.ndjson, maxCrossStreamFrameBytes, tc.wire, len(tc.wire))
			if len(ref.frames) != tc.wantFrames || (ref.err != "") != tc.wantErr {
				t.Fatalf("one-shot capture = %+v, want %d frames and error=%v", ref, tc.wantFrames, tc.wantErr)
			}
			for _, size := range sizes(tc.wire) {
				got := capture(tc.ndjson, maxCrossStreamFrameBytes, tc.wire, size)
				if !reflect.DeepEqual(got, ref) {
					t.Fatalf("chunk size %d differs from one-shot: got %+v, want %+v", size, got, ref)
				}
			}
		})
	}
	t.Run("limit_error_prefix", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			ndjson bool
			wire   []byte
		}{
			{"sse", false, []byte("data: ok\n\ndata: " + strings.Repeat("x", 80))},
			{"ndjson", true, []byte(`{"a":1}` + "\n" + strings.Repeat("x", 80) + "\n")},
		} {
			ref := capture(tc.ndjson, 64, tc.wire, len(tc.wire))
			if ref.err == "" || len(ref.frames) != 1 {
				t.Fatalf("%s reference = %+v, want one prefix frame and a limit error", tc.name, ref)
			}
			for _, size := range sizes(tc.wire) {
				got := capture(tc.ndjson, 64, tc.wire, size)
				if !reflect.DeepEqual(got, ref) {
					t.Fatalf("%s chunk size %d differs from one-shot: got %+v, want %+v", tc.name, size, got, ref)
				}
			}
		}
	})
}

func TestTargetDecoderChunkEquivalence(t *testing.T) {
	wire := largeChatImageWire(largePNGBase64(64 << 10))
	feed := func(t *testing.T, target ID, chunkSize int) []Event {
		t.Helper()
		decoder, err := NewDecoderForTarget(OpenAIChat, target)
		if err != nil {
			t.Fatal(err)
		}
		var events []Event
		for start := 0; start < len(wire); start += chunkSize {
			end := min(start+chunkSize, len(wire))
			frames, err := decoder.Feed(wire[start:end])
			if err != nil {
				t.Fatalf("feed at %d: %v", start, err)
			}
			for _, frame := range frames {
				events = append(events, frame.Events...)
			}
		}
		frames, err := decoder.Close()
		if err != nil {
			t.Fatalf("close: %v", err)
		}
		for _, frame := range frames {
			events = append(events, frame.Events...)
		}
		return events
	}
	for _, target := range []ID{OpenAIResponses, AnthropicMessages} {
		t.Run(string(target), func(t *testing.T) {
			want := feed(t, target, len(wire))
			foundImage := false
			for _, event := range want {
				if event.Kind == EventImage && event.ImageData != "" {
					foundImage = true
				}
			}
			if !foundImage {
				t.Fatal("reference stream has no decoded image event")
			}
			for _, size := range []int{1, 7, 64, 4096, 64 << 10, len(wire) - 1} {
				got := feed(t, target, size)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("chunk size %d changed decoded events", size)
				}
			}
		})
	}
}
