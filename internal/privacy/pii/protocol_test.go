package pii

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/privacy"
)

// u32s appends little-endian u32 values.
func u32s(values ...uint32) []byte {
	out := make([]byte, 0, 4*len(values))
	for _, value := range values {
		out = binary.LittleEndian.AppendUint32(out, value)
	}
	return out
}

// spanRecord is one span as pf-serve writes it: i32 start, i32 end, f32 score,
// u8 label length and the label bytes.
func spanRecord(start, end int32, score float32, label []byte) []byte {
	out := u32s(uint32(start), uint32(end), math.Float32bits(score))
	out = append(out, byte(len(label)))
	return append(out, label...)
}

// textRecord is one text's span count followed by its spans.
func textRecord(spans ...[]byte) []byte {
	out := u32s(uint32(len(spans)))
	for _, span := range spans {
		out = append(out, span...)
	}
	return out
}

// classificationResponse is status 0 followed by each text's record.
func classificationResponse(texts ...[]byte) []byte {
	out := u32s(0)
	for _, text := range texts {
		out = append(out, text...)
	}
	return out
}

func classificationReader(body []byte) *bufio.Reader {
	return bufio.NewReaderSize(bytes.NewReader(body), 1024)
}

func decodeClassification(t *testing.T, body []byte, texts []string) ([][]privacy.Found, error) {
	t.Helper()
	return readClassification(classificationReader(body), texts)
}

func countSpans(spans [][]privacy.Found) int {
	total := 0
	for _, text := range spans {
		total += len(text)
	}
	return total
}

func TestPIIProtocolBoundsAndUTF8(t *testing.T) {
	person := []byte("private_person")

	t.Run("valid spans map to their own text", func(t *testing.T) {
		body := classificationResponse(
			textRecord(spanRecord(3, 8, 0.98, person)),
			textRecord(),
			textRecord(spanRecord(1, 3, 0.5, []byte("secret"))),
		)
		got, err := decodeClassification(t, body, []string{"hi Alice", "nothing", "aéx"})
		if err != nil {
			t.Fatalf("case=valid-response-rejected")
		}
		want := [][]privacy.Found{
			{{Start: 3, End: 8, Label: "private_person"}},
			nil,
			{{Start: 1, End: 3, Label: "secret"}},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("case=valid-span-mismatch got_spans=%d", countSpans(got))
		}
	})

	t.Run("all eight published labels are accepted", func(t *testing.T) {
		labels := []string{
			"account_number", "private_address", "private_email", "private_person",
			"private_phone", "private_url", "private_date", "secret",
		}
		spans := make([][]byte, 0, len(labels))
		for index, label := range labels {
			spans = append(spans, spanRecord(int32(index), int32(index+1), 0.9, []byte(label)))
		}
		got, err := decodeClassification(t, classificationResponse(textRecord(spans...)), []string{"abcdefghij"})
		if err != nil {
			t.Fatalf("case=known-label-rejected count=%d", len(labels))
		}
		if len(got) != 1 || len(got[0]) != len(labels) {
			t.Fatalf("case=known-label-count spans=%d", countSpans(got))
		}
		for index, span := range got[0] {
			if span.Label != labels[index] {
				t.Fatalf("case=known-label-mismatch index=%d label_len=%d", index, len(span.Label))
			}
		}
	})

	t.Run("disabled known labels stay in the protocol result", func(t *testing.T) {
		// The parent engine is the mapping layer that ignores private_url and
		// private_date. Task 8 validates and forwards them.
		body := classificationResponse(textRecord(
			spanRecord(0, 5, 0.9, []byte("private_url")),
			spanRecord(6, 16, 0.9, []byte("private_date")),
		))
		got, err := decodeClassification(t, body, []string{"a.com 2026-01-02"})
		if err != nil {
			t.Fatalf("case=disabled-label-rejected")
		}
		if len(got[0]) != 2 {
			t.Fatalf("case=disabled-label-count spans=%d", len(got[0]))
		}
	})

	truncatedSpan := append(u32s(0, 1), u32s(0, 2)...)
	truncatedSpan = append(truncatedSpan, u32s(math.Float32bits(0.9))...)
	truncatedLabel := append([]byte{}, truncatedSpan...)
	truncatedLabel = append(truncatedLabel, 0x05, 'a', 'b')

	bad := []struct {
		name string
		body []byte
	}{
		{name: "negative start", body: classificationResponse(textRecord(spanRecord(-1, 4, 0.9, person)))},
		{name: "end past the text", body: classificationResponse(textRecord(spanRecord(0, 9, 0.9, person)))},
		{name: "empty span", body: classificationResponse(textRecord(spanRecord(4, 4, 0.9, person)))},
		{name: "reversed span", body: classificationResponse(textRecord(spanRecord(5, 4, 0.9, person)))},
		{name: "NaN score", body: classificationResponse(textRecord(spanRecord(0, 2, float32(math.NaN()), person)))},
		{name: "infinite score", body: classificationResponse(textRecord(spanRecord(0, 2, float32(math.Inf(1)), person)))},
		{name: "unknown label", body: classificationResponse(textRecord(spanRecord(0, 2, 0.9, []byte("private_ssn"))))},
		{name: "empty label", body: classificationResponse(textRecord(spanRecord(0, 2, 0.9, nil)))},
		{name: "invalid utf8 label", body: classificationResponse(textRecord(spanRecord(0, 2, 0.9, []byte{0xff, 0xfe})))},
		{name: "span count over the total bound", body: u32s(0, maxSpans+1)},
		{name: "span count over the text length", body: u32s(0, uint32(len("hi Alice")+2))},
		{name: "missing text record", body: u32s(0)},
		{name: "truncated span", body: truncatedSpan},
		{name: "truncated label", body: truncatedLabel},
		{name: "unknown status", body: u32s(2)},
		{name: "helper error text", body: append(u32s(1, 4), []byte("boom")...)},
		{name: "helper error length past the cap", body: u32s(1, ^uint32(0))},
	}
	for _, fixture := range bad {
		t.Run(fixture.name, func(t *testing.T) {
			if _, err := decodeClassification(t, fixture.body, []string{"hi Alice"}); err == nil {
				t.Fatalf("case=malformed-response-accepted")
			}
		})
	}

	t.Run("status 1 stays an ambiguous helper failure", func(t *testing.T) {
		if _, err := decodeClassification(t, append(u32s(1, 4), []byte("boom")...), []string{"hi"}); !errors.Is(err, errProtocol) {
			t.Fatalf("case=legacy-error-reclassified")
		}
	})
	t.Run("status 2 is the explicit request-local refusal", func(t *testing.T) {
		if _, err := decodeClassification(t, append(u32s(2, 4), []byte("boom")...), []string{"hi"}); !errors.Is(err, errClassifyRefused) {
			t.Fatalf("case=explicit-refusal-not-recognized")
		}
	})

	t.Run("span boundaries must not split a rune", func(t *testing.T) {
		for _, span := range [][2]int32{{2, 3}, {0, 2}} {
			body := classificationResponse(textRecord(spanRecord(span[0], span[1], 0.9, person)))
			if _, err := decodeClassification(t, body, []string{"aéb"}); err == nil {
				t.Fatalf("case=rune-boundary-accepted start=%d end=%d", span[0], span[1])
			}
		}
	})

	t.Run("a length past the response budget is refused before reading", func(t *testing.T) {
		reader := newProtocolReader(classificationReader(u32s(0)))
		reader.used = maxResponseBytes - 2
		if _, err := reader.bytes(4); err == nil {
			t.Fatal("case=response-cap-ignored")
		}
	})

	t.Run("a huge declared text count is refused", func(t *testing.T) {
		if _, err := decodeClassification(t, u32s(0, maxBatchTexts+1), []string{"hi"}); err == nil {
			t.Fatal("case=text-count-accepted")
		}
	})
}

func TestPIIProtocolRequestBounds(t *testing.T) {
	t.Run("batch encoding is little-endian and bounded", func(t *testing.T) {
		var buffer bytes.Buffer
		if err := writeBatch(&buffer, []string{"hi", "Alice"}); err != nil {
			t.Fatalf("case=batch-rejected")
		}
		want := append(u32s(2, 2), []byte("hi")...)
		want = append(want, append(u32s(5), []byte("Alice")...)...)
		if !bytes.Equal(buffer.Bytes(), want) {
			t.Fatalf("case=batch-bytes-mismatch length=%d", buffer.Len())
		}
	})

	t.Run("too many texts are refused", func(t *testing.T) {
		texts := make([]string, maxBatchTexts+1)
		if err := writeBatch(io.Discard, texts); err == nil {
			t.Fatal("case=text-count-accepted")
		}
	})

	t.Run("invalid UTF-8 text is refused", func(t *testing.T) {
		if err := writeBatch(io.Discard, []string{string([]byte{0xff})}); err == nil {
			t.Fatal("case=invalid-text-accepted")
		}
	})

	t.Run("request larger than the response cap is refused", func(t *testing.T) {
		if err := writeBatch(io.Discard, []string{strings.Repeat("a", maxResponseBytes)}); err == nil {
			t.Fatal("case=oversized-batch-accepted")
		}
	})

	t.Run("write errors are reported", func(t *testing.T) {
		if err := writeBatch(errorWriter{}, []string{"hi"}); err == nil {
			t.Fatal("case=write-error-swallowed")
		}
	})
}

type errorWriter struct{}

func (errorWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestPIIProtocolHelloBound(t *testing.T) {
	t.Run("valid hello", func(t *testing.T) {
		hello, err := readHello(classificationReader([]byte("{\"device\":\"MTL0\",\"gpu\":true,\"ms\":7}\n")))
		if err != nil {
			t.Fatalf("case=hello-rejected")
		}
		if hello.Device != "MTL0" || !hello.GPU || hello.MS != 7 {
			t.Fatalf("case=hello-mismatch device_len=%d gpu=%t ms=%d", len(hello.Device), hello.GPU, hello.MS)
		}
	})

	t.Run("hello error is refused", func(t *testing.T) {
		if _, err := readHello(classificationReader([]byte("{\"error\":\"synthetic failure\"}\n"))); err == nil {
			t.Fatal("case=hello-error-accepted")
		}
	})

	t.Run("hello without a device is refused", func(t *testing.T) {
		if _, err := readHello(classificationReader([]byte("{\"gpu\":true}\n"))); err == nil {
			t.Fatal("case=device-less-hello-accepted")
		}
	})

	t.Run("malformed hello is refused", func(t *testing.T) {
		if _, err := readHello(classificationReader([]byte("{not-json\n"))); err == nil {
			t.Fatal("case=malformed-hello-accepted")
		}
	})

	t.Run("hello line is bounded at 64 KiB", func(t *testing.T) {
		base := []byte("{\"device\":\"CPU\"}")
		exact := append(append([]byte{}, base...), bytes.Repeat([]byte{' '}, maxHelloBytes-1-len(base))...)
		exact = append(exact, '\n')
		if len(exact) != maxHelloBytes {
			t.Fatalf("case=fixture-length length=%d", len(exact))
		}
		if _, err := readHello(classificationReader(exact)); err != nil {
			t.Fatalf("case=exact-hello-bound-rejected")
		}
		over := append(append([]byte{}, base...), bytes.Repeat([]byte{' '}, maxHelloBytes-len(base))...)
		over = append(over, '\n')
		if _, err := readHello(classificationReader(over)); err == nil {
			t.Fatal("case=overlong-hello-accepted")
		}
	})

	t.Run("hello without a newline is refused", func(t *testing.T) {
		if _, err := readHello(classificationReader([]byte("{\"device\":\"CPU\"}"))); err == nil {
			t.Fatal("case=unterminated-hello-accepted")
		}
	})
}
