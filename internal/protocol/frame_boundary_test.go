package protocol

import (
	"bytes"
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
