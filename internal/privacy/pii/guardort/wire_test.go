package guardort

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"testing"
)

// anyFrameHeader accepts every kind and length that readFrame itself bounds;
// tests that are not exercising one message's expectations use it.
func anyFrameHeader(uint16, uint64, uint32) bool { return true }

// helloBytes builds the fixture hello independently of the decoder.
func helloBytes(labels []string) []byte {
	out := make([]byte, 2)
	binary.LittleEndian.PutUint16(out, uint16(len(labels)))
	for _, label := range labels {
		var length [2]byte
		binary.LittleEndian.PutUint16(length[:], uint16(len(label)))
		out = append(out, length[:]...)
		out = append(out, label...)
	}
	return out
}

func TestDecodeHelloAcceptsFixedBIOOrder(t *testing.T) {
	if got := len(bioLabels); got != LabelCount {
		t.Fatalf("labels=%d", got)
	}
	if err := decodeHello(helloBytes(bioLabels[:])); err != nil {
		t.Fatalf("decode valid hello: %v", err)
	}
}

func TestDecodeHelloRejects(t *testing.T) {
	mutate := func(index int, value string) []byte {
		labels := make([]string, LabelCount)
		copy(labels, bioLabels[:])
		labels[index] = value
		return helloBytes(labels)
	}
	trailing := append(helloBytes(bioLabels[:]), 0)
	swapped := make([]string, LabelCount)
	copy(swapped, bioLabels[:])
	swapped[1], swapped[2] = swapped[2], swapped[1]
	cases := map[string][]byte{
		"empty":       nil,
		"short":       {1, 0},
		"count-zero":  {0, 0},
		"count-short": helloBytes(bioLabels[:LabelCount-1]),
		"count-long":  helloBytes(append(bioLabels[:], "O")),
		"label":       mutate(0, "X"),
		"order":       helloBytes(swapped),
		"trailing":    trailing,
		"label-long":  mutate(1, string(bytes.Repeat([]byte("a"), maxLabelBytes+1))),
		"oversized":   make([]byte, maxHelloPayload+1),
		"count-only":  {LabelCount, 0},
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			if err := decodeHello(payload); !errors.Is(err, errProtocol) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestFrameLayout(t *testing.T) {
	encoded, err := encodeRequest(7, []int{0, 5, 6, 2})
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{
		0x01, 0x00, // version
		0x02, 0x00, // kind request
		0x14, 0x00, 0x00, 0x00, // payload length 20
		0x07, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // request id
		0x01, 0x00, // rows
		0x04, 0x00, // seq
		0x00, 0x00, 0x00, 0x00, // <s>
		0x05, 0x00, 0x00, 0x00,
		0x06, 0x00, 0x00, 0x00,
		0x02, 0x00, 0x00, 0x00, // </s>
	}
	if !bytes.Equal(encoded, want) {
		t.Fatalf("encoded=%x", encoded)
	}
	decoded, err := readFrame(bytes.NewReader(encoded), anyFrameHeader)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.version != ProtocolVersion || decoded.kind != kindRequest || decoded.id != 7 {
		t.Fatalf("frame=%+v", decoded)
	}
	if !bytes.Equal(decoded.payload, want[16:]) {
		t.Fatalf("payload=%x", decoded.payload)
	}
}

func TestReadFrameRejectsBeforeAllocation(t *testing.T) {
	header := func(version, kind uint16, length uint32) []byte {
		out := make([]byte, frameHeaderSize)
		binary.LittleEndian.PutUint16(out[0:2], version)
		binary.LittleEndian.PutUint16(out[2:4], kind)
		binary.LittleEndian.PutUint32(out[4:8], length)
		return out
	}
	cases := map[string][]byte{
		"version":      header(ProtocolVersion+1, kindHello, 2),
		"kind-zero":    header(ProtocolVersion, 0, 2),
		"kind-unknown": header(ProtocolVersion, kindError+1, 2),
		"length-zero":  header(ProtocolVersion, kindHello, 0),
		"length-over":  header(ProtocolVersion, kindHello, maxFramePayload+1),
		"short-header": header(ProtocolVersion, kindError, 2)[:frameHeaderSize-1],
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := readFrame(bytes.NewReader(raw), anyFrameHeader); err == nil {
				t.Fatalf("accepted")
			}
		})
	}
	// A complete request frame followed by a truncated payload must fail even
	// though the header is valid.
	raw := header(ProtocolVersion, kindRequest, 8)
	raw = append(raw, 1, 2)
	if _, err := readFrame(bytes.NewReader(raw), anyFrameHeader); err == nil {
		t.Fatalf("accepted truncated payload")
	}
}

// TestReadFrameChecksExpectedMessageBeforeBody passes header-only bytes for
// every wrong hello or reply shape. A header refusal must be errProtocol, not
// the io error a body read would produce.
func TestReadFrameChecksExpectedMessageBeforeBody(t *testing.T) {
	header := func(version, kind uint16, length uint32, id uint64) []byte {
		out := make([]byte, frameHeaderSize)
		binary.LittleEndian.PutUint16(out[0:2], version)
		binary.LittleEndian.PutUint16(out[2:4], kind)
		binary.LittleEndian.PutUint32(out[4:8], length)
		binary.LittleEndian.PutUint64(out[8:16], id)
		return out
	}
	hello := readHelloFrame
	reply := func(r io.Reader) (frame, error) { return readReplyFrame(r, 1, 2) }
	helloLen := uint32(len(helloBytes(bioLabels[:])))
	cases := []struct {
		name string
		raw  []byte
		read func(io.Reader) (frame, error)
	}{
		{"hello-kind", header(ProtocolVersion, kindRequest, helloLen, 0), hello},
		{"hello-id", header(ProtocolVersion, kindHello, helloLen, 1), hello},
		{"hello-short", header(ProtocolVersion, kindHello, helloLen-1, 0), hello},
		{"hello-long", header(ProtocolVersion, kindHello, helloLen+1, 0), hello},
		{"hello-over", header(ProtocolVersion, kindHello, maxHelloPayload+1, 0), hello},
		{"reply-id", header(ProtocolVersion, kindLogits, 8+4*2*LabelCount, 2), reply},
		{"reply-kind", header(ProtocolVersion, kindHello, 2, 1), reply},
		// These sizes are valid for other windows, but not the current two ids.
		{"reply-logits-short", header(ProtocolVersion, kindLogits, 8+4*LabelCount, 1), reply},
		{"reply-logits-long", header(ProtocolVersion, kindLogits, 8+4*3*LabelCount, 1), reply},
		{"reply-logits-over", header(ProtocolVersion, kindLogits, 8+4*MaxWindowTokens*LabelCount+1, 1), reply},
		{"reply-error-short", header(ProtocolVersion, kindError, 1, 1), reply},
		{"reply-error-long", header(ProtocolVersion, kindError, 3, 1), reply},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.read(bytes.NewReader(tc.raw)); !errors.Is(err, errProtocol) {
				t.Fatalf("err=%v", err)
			}
		})
	}
	if _, err := hello(bytes.NewReader(header(ProtocolVersion, kindHello, helloLen, 0))); err != io.EOF {
		t.Fatalf("valid hello header with missing body: %v", err)
	}
	if _, err := reply(bytes.NewReader(header(ProtocolVersion, kindLogits, 8+4*2*LabelCount, 1))); err != io.EOF {
		t.Fatalf("valid reply header with missing body: %v", err)
	}
}

func TestDecodeLogits(t *testing.T) {
	seq := 3
	count := seq * LabelCount
	payload := make([]byte, 8+4*count)
	binary.LittleEndian.PutUint16(payload[0:2], 1)
	binary.LittleEndian.PutUint16(payload[2:4], uint16(seq))
	binary.LittleEndian.PutUint32(payload[4:8], uint32(count))
	for index := 0; index < count; index++ {
		value := float32(index%7) * 0.5
		binary.LittleEndian.PutUint32(payload[8+4*index:], math.Float32bits(value))
	}
	logits, err := decodeLogits(payload, 1, seq)
	if err != nil {
		t.Fatal(err)
	}
	if len(logits) != count {
		t.Fatalf("len=%d", len(logits))
	}
	if logits[5] != 2.5 {
		t.Fatalf("logits[5]=%v", logits[5])
	}

	badFloat := func(mutate func(float32) float32) []byte {
		copyPayload := append([]byte(nil), payload...)
		binary.LittleEndian.PutUint32(copyPayload[8:12], math.Float32bits(mutate(0)))
		return copyPayload
	}
	wrongShape := append([]byte(nil), payload...)
	binary.LittleEndian.PutUint16(wrongShape[0:2], 2)
	wrongCount := append([]byte(nil), payload...)
	binary.LittleEndian.PutUint32(wrongCount[4:8], uint32(count-1))
	trailing := append(append([]byte(nil), payload...), 0)
	short := payload[:len(payload)-1]
	cases := map[string]struct {
		payload []byte
		rows    int
		seq     int
	}{
		"nan":         {badFloat(func(float32) float32 { return float32(math.NaN()) }), 1, seq},
		"inf":         {badFloat(func(float32) float32 { return float32(math.Inf(1)) }), 1, seq},
		"negative":    {badFloat(func(float32) float32 { return float32(math.Inf(-1)) }), 1, seq},
		"shape":       {wrongShape, 1, seq},
		"want-seq":    {payload, 1, seq + 1},
		"count":       {wrongCount, 1, seq},
		"trailing":    {trailing, 1, seq},
		"short":       {short, 1, seq},
		"too-short":   {[]byte{1, 0, 1, 0}, 1, 1},
		"zero-seq":    {payload, 1, 0},
		"over-window": {payload, 1, MaxWindowTokens + 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeLogits(tc.payload, tc.rows, tc.seq); !errors.Is(err, errProtocol) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestEncodeRequestRejects(t *testing.T) {
	cases := [][]int{
		nil,
		make([]int, MaxWindowTokens+1),
		{-1},
		{VocabSize},
	}
	for _, ids := range cases {
		if _, err := encodeRequest(1, ids); !errors.Is(err, errProtocol) {
			t.Fatalf("ids=%d err=%v", len(ids), err)
		}
	}
}

func TestDecodeError(t *testing.T) {
	if err := decodeError([]byte{refusalBadRequest, 0}); !errors.Is(err, errRequestRefused) {
		t.Fatalf("err=%v", err)
	}
	for _, payload := range [][]byte{nil, {0}, {0, 1}, {0, 2}, {0, refusalBadRequest, 0}} {
		if err := decodeError(payload); !errors.Is(err, errProtocol) {
			t.Fatalf("payload=%x err=%v", payload, err)
		}
	}
}

func FuzzReadFrame(f *testing.F) {
	valid, err := encodeRequest(1, []int{0, 7, 2})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(valid)
	f.Add([]byte{})
	f.Add(make([]byte, frameHeaderSize))
	f.Fuzz(func(t *testing.T, raw []byte) {
		decoded, err := readFrame(bytes.NewReader(raw), anyFrameHeader)
		if err != nil {
			return
		}
		if len(decoded.payload) == 0 || len(decoded.payload) > maxFramePayload {
			t.Fatalf("payload=%d", len(decoded.payload))
		}
	})
}

func FuzzDecodeHello(f *testing.F) {
	f.Add(helloBytes(bioLabels[:]))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, payload []byte) {
		_ = decodeHello(payload)
	})
}

func FuzzDecodeLogits(f *testing.F) {
	f.Add([]byte{1, 0, 1, 0, 21, 0, 0, 0})
	f.Fuzz(func(t *testing.T, payload []byte) {
		logits, err := decodeLogits(payload, 1, 1)
		if err != nil {
			return
		}
		if len(logits) != LabelCount {
			t.Fatalf("len=%d", len(logits))
		}
	})
}
