package protocol

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestGeminiCodecNativeRejectsUnpreservable(t *testing.T) {
	for _, part := range []string{
		`{"thoughtSignature":"SIG","unknown":true}`,
		`{"text":"x","thought":null,"thoughtSignature":"SIG"}`,
		`{"functionCall":{"name":"f","args":null},"thoughtSignature":"SIG"}`,
	} {
		t.Run(part, func(t *testing.T) {
			d, _ := NewDecoder(Gemini)
			if _, err := d.Feed([]byte("data: " + `{"candidates":[{"index":0,"content":{"parts":[` + part + `]}}]}` + "\n\n")); err == nil {
				t.Fatal("unpreservable signed part silently lost a field")
			}
		})
	}
}

func TestGeminiCodecStreamPartProvenance(t *testing.T) {
	d, err := NewDecoder(Gemini)
	if err != nil {
		t.Fatal(err)
	}
	frames := feedDecoder(t, d, []byte("data: "+`{"candidates":[{"index":0,"content":{"parts":[{"text":"a"},{},{"text":"","thoughtSignature":"SIG"},{"functionCall":{"name":"f","args":{}}}]}}]}`+"\n\n"+
		"data: "+`{"candidates":[{"index":0,"content":{"parts":[{"text":"b"}]},"finishReason":"STOP"}]}`+"\n\n"), 7)
	if _, err := d.Close(); err != nil {
		t.Fatal(err)
	}
	var content []Event
	for _, ev := range eventsOf(frames) {
		if ev.GeminiPart != nil && ev.GeminiPart.Position >= 0 {
			content = append(content, ev)
		}
	}
	want := []int{0, 1, 2, 3, 3, 4}
	if len(content) != len(want) {
		t.Fatalf("content events=%d", len(content))
	}
	for i, ev := range content {
		if ev.ItemIndex != want[i] {
			t.Fatalf("event %d item=%d want=%d", i, ev.ItemIndex, want[i])
		}
	}
	if content[2].Signature != "SIG" || !content[2].GeminiPart.HasText || !content[2].PartEnd {
		t.Fatal("signature lost native empty text attachment")
	}
	if content[3].Index != 0 || content[4].Index != 0 || content[3].GeminiPart != content[4].GeminiPart {
		t.Fatal("tool identity was conflated with part occurrence")
	}
	if content[0].GeminiPart.Frame == content[5].GeminiPart.Frame || content[5].GeminiPart.Position != 0 {
		t.Fatal("frame-local position reused as global item identity")
	}
}

func TestGeminiCodecNativeEncoderReservations(t *testing.T) {
	const payload = `{"candidates":[{"index":0,"content":{"parts":[{"text":"\"\\\n中文\u2028<>&","thoughtSignature":"SIG"}]},"finishReason":"STOP"}]}`
	decode := func() []Event {
		d, _ := NewDecoder(Gemini)
		return eventsOf(feedDecoder(t, d, []byte("data: "+payload+"\n\n"), 0))
	}
	encode := func(events []Event) ([]byte, error) {
		e, _ := NewEncoder(Gemini)
		var wire []byte
		for _, ev := range events {
			out, err := e.Encode(ev)
			if err != nil {
				return nil, err
			}
			wire = append(wire, out...)
		}
		return wire, nil
	}
	normal, err := encode(decode())
	if err != nil || len(normal) == 0 {
		t.Fatalf("baseline encode: bytes=%d err=%v", len(normal), err)
	}
	for _, delta := range []int{-1, 0, 1} {
		t.Run(fmt.Sprintf("remaining_minus_wire_%d", delta), func(t *testing.T) {
			events := decode()
			for _, ev := range events {
				if ev.GeminiPart != nil && ev.GeminiPart.Position >= 0 {
					ev.GeminiPart.budget.held = maxGeminiActivityBytes - len(normal) + delta
				}
			}
			wire, err := encode(events)
			if delta > 0 {
				if err == nil || len(wire) != 0 {
					t.Fatal("output allocated without room for the native frame")
				}
				return
			}
			if err != nil || len(wire) != len(normal) {
				t.Fatalf("exact reservation failed: bytes=%d err=%v", len(wire), err)
			}
		})
	}
}

func TestGeminiCodecNativeToolsShareAccumulationBound(t *testing.T) {
	// Every native part individually fits both the 1 MiB frame and 2 MiB activity
	// budget. Releasing a part must not restart the shared tool accumulation cap.
	const size = 400 << 10
	payload := `{"candidates":[{"index":0,"content":{"parts":[{"functionCall":{"name":"f","args":{"x":"` + strings.Repeat("a", size) + `"}}}]}}]}`
	d, _ := NewDecoder(Gemini)
	e, _ := NewEncoder(Gemini)
	var failure error
	for i := 0; i < 84 && failure == nil; i++ {
		frames, err := d.Feed([]byte("data: " + payload + "\n\n"))
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range eventsOf(frames) {
			if _, err := e.Encode(ev); err != nil {
				failure = err
				break
			}
		}
	}
	var typed *Error
	if !errors.As(failure, &typed) || typed.Code != CodeOutputTooLarge {
		t.Fatalf("shared tool budget did not reject: %v", failure)
	}
}
