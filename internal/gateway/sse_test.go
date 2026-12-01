package gateway

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

// TestSSESplitAtEveryByte is the plan's mandated RED case: one legal event and
// one [DONE] must survive a split at every byte boundary.
func TestSSESplitAtEveryByte(t *testing.T) {
	raw := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"中\"}}]}\r\n\r\ndata: [DONE]\r\n\r\n")
	for cut := 1; cut < len(raw); cut++ {
		reader := io.MultiReader(bytes.NewReader(raw[:cut]), bytes.NewReader(raw[cut:]))
		events, err := ParseSSE(reader, 1024*1024)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 2 {
			t.Fatalf("cut %d lost an event", cut)
		}
	}
}

func TestSSELineEndingsAreEquivalent(t *testing.T) {
	lf := []byte("data: {\"a\":1}\ndata: {\"b\":2}\n\n")
	crlf := []byte("data: {\"a\":1}\r\ndata: {\"b\":2}\r\n\r\n")
	for name, raw := range map[string][]byte{"lf": lf, "crlf": crlf} {
		events, err := ParseSSE(bytes.NewReader(raw), MaxSSEEventBytes)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(events) != 1 || string(events[0].Data) != "{\"a\":1}\n{\"b\":2}" {
			t.Fatalf("%s: unexpected events %#v", name, events)
		}
	}
}

func TestSSEMultiLineDataIsJoinedWithNewline(t *testing.T) {
	raw := []byte("data: line one\ndata: line two\n\n")
	events, err := ParseSSE(bytes.NewReader(raw), MaxSSEEventBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || string(events[0].Data) != "line one\nline two" {
		t.Fatalf("got %#v", events)
	}
}

func TestSSECommentOnlyEventIsPreserved(t *testing.T) {
	raw := []byte(": keep-alive\n\n")
	events, err := ParseSSE(bytes.NewReader(raw), MaxSSEEventBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if len(events[0].Data) != 0 {
		t.Fatalf("comment leaked into data: %q", events[0].Data)
	}
	if !bytes.Equal(events[0].Raw, raw) {
		t.Fatalf("comment raw bytes changed: %q", events[0].Raw)
	}
}

func TestSSEBlankDataEventIsDispatched(t *testing.T) {
	events, err := ParseSSE(bytes.NewReader([]byte("data:\n\n")), MaxSSEEventBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || len(events[0].Data) != 0 {
		t.Fatalf("got %#v", events)
	}
}

func TestSSEStrayDelimiterIsNotAnEvent(t *testing.T) {
	events, err := ParseSSE(bytes.NewReader([]byte("\n\n\n")), MaxSSEEventBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("stray delimiters produced %d events", len(events))
	}
}

func TestSSEUTF8SplitBytes(t *testing.T) {
	payload := "中文字符串"
	raw := []byte("data: {\"content\":\"" + payload + "\"}\n\n")
	for cut := 1; cut < len(raw); cut++ {
		reader := io.MultiReader(bytes.NewReader(raw[:cut]), bytes.NewReader(raw[cut:]))
		events, err := ParseSSE(reader, MaxSSEEventBytes)
		if err != nil {
			t.Fatalf("cut %d: %v", cut, err)
		}
		if len(events) != 1 || !strings.Contains(string(events[0].Data), payload) {
			t.Fatalf("cut %d: payload corrupted: %q", cut, events[0].Data)
		}
	}
}

func TestSSEEventLargerThan64KiBIsAccepted(t *testing.T) {
	payload := strings.Repeat("a", 100<<10)
	raw := []byte("data: " + payload + "\n\n")
	events, err := ParseSSE(bytes.NewReader(raw), MaxSSEEventBytes)
	if err != nil {
		t.Fatalf("valid long event rejected: %v", err)
	}
	if len(events) != 1 || len(events[0].Data) != len(payload) {
		t.Fatalf("got %d events, data length %d", len(events), len(events[0].Data))
	}
}

func TestSSEEventOverOneMiBIsRejected(t *testing.T) {
	payload := strings.Repeat("a", MaxSSEEventBytes+16)
	raw := []byte("data: " + payload + "\n\n")
	_, err := ParseSSE(bytes.NewReader(raw), MaxSSEEventBytes)
	if !errors.Is(err, ErrEventTooLarge) {
		t.Fatalf("err = %v, want ErrEventTooLarge", err)
	}
}

func TestSSEDoneMarker(t *testing.T) {
	events, err := ParseSSE(bytes.NewReader([]byte("data: [DONE]\n\n")), MaxSSEEventBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || !events[0].IsDone() {
		t.Fatalf("done marker not recognized: %#v", events)
	}
	if (Event{}).IsDone() {
		t.Fatal("empty event must not look done")
	}
}

func TestSSENameAndIDFields(t *testing.T) {
	raw := []byte("event: reasoning\nid: 7\ndata: payload\n\n")
	events, err := ParseSSE(bytes.NewReader(raw), MaxSSEEventBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Name != "reasoning" || events[0].ID != "7" || string(events[0].Data) != "payload" {
		t.Fatalf("got %#v", events)
	}
}

func TestSSEUsageOnlyEventIsDispatched(t *testing.T) {
	raw := []byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1}}\n\n")
	events, err := ParseSSE(bytes.NewReader(raw), MaxSSEEventBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || extractUsage(events[0].Data) == nil {
		t.Fatalf("usage-only event not usable: %#v", events)
	}
}

func TestSSEEmptyFirstDataLineIsNotLost(t *testing.T) {
	// SSE multiline semantics join data values with "\n"; an empty first data
	// value must contribute that newline, so "\n[DONE]" is not the DONE marker.
	events, err := ParseSSE(bytes.NewReader([]byte("data:\ndata: [DONE]\n\n")), MaxSSEEventBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if string(events[0].Data) != "\n[DONE]" {
		t.Fatalf("Data = %q, want %q", events[0].Data, "\n[DONE]")
	}
	if events[0].IsDone() {
		t.Fatal("\\n[DONE] must not be treated as the normal terminal marker")
	}

	events, err = ParseSSE(bytes.NewReader([]byte("data:\ndata: {\"a\":1}\n\n")), MaxSSEEventBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || string(events[0].Data) != "\n{\"a\":1}" {
		t.Fatalf("empty-first multiline data corrupted: %#v", events)
	}
}

func TestSSEMultipleEventsPerReadPreserveOrderAndBytes(t *testing.T) {
	raw := []byte("data: one\n\ndata: two\n\ndata: [DONE]\n\n")
	events, err := ParseSSE(bytes.NewReader(raw), MaxSSEEventBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatalf("got %d events, want 3", len(events))
	}
	if string(events[0].Data) != "one" || string(events[1].Data) != "two" || !events[2].IsDone() {
		t.Fatalf("order lost: %#v", events)
	}
	var joined []byte
	for _, ev := range events {
		joined = append(joined, ev.Raw...)
	}
	if !bytes.Equal(joined, raw) {
		t.Fatalf("raw bytes not preserved:\n got %q\nwant %q", joined, raw)
	}
}

func TestSSEEOFWithoutTrailingDelimiterIsTruncated(t *testing.T) {
	events, err := ParseSSE(bytes.NewReader([]byte("data: {\"partial\":true}")), MaxSSEEventBytes)
	if !errors.Is(err, ErrTruncatedEvent) {
		t.Fatalf("err = %v, want ErrTruncatedEvent", err)
	}
	if len(events) != 0 {
		t.Fatalf("incomplete frame must not be dispatched, got %#v", events)
	}
}

func TestSSECleanEOFReturnsNoError(t *testing.T) {
	events, err := ParseSSE(bytes.NewReader([]byte("data: one\n\n")), MaxSSEEventBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events", len(events))
	}
	if _, err := ParseSSE(bytes.NewReader(nil), MaxSSEEventBytes); err != nil {
		t.Fatalf("empty input: %v", err)
	}
}

func FuzzParseSSE(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte("data: [DONE]\r\n\r\n"),
		[]byte(": comment\n\n"),
		[]byte("data: {\"a\":1}\ndata: {\"b\":2}\n\n"),
		[]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1}}\n\n"),
		[]byte("data:\n\n"),
		[]byte("event: x\nid: 1\ndata: y\n\n"),
		[]byte("data: {\"choices\":[{\"delta\":{\"content\":\"中\"}}]}\r\n\r\ndata: [DONE]\r\n\r\n"),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		events, err := ParseSSE(bytes.NewReader(data), MaxSSEEventBytes)
		if err != nil {
			return
		}
		// Complete frames must always be forwarded in order and unchanged.
		for _, ev := range events {
			if len(ev.Raw) == 0 {
				t.Fatal("empty raw frame")
			}
		}
	})
}
