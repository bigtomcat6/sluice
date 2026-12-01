// Package guardort drives the optional AstrLink Guard ONNX Runtime helper.
//
// The helper is a separate logits-only executable: this package owns only the
// local wire protocol and the child process lifecycle. Tokenization, window
// selection, thresholding, label mapping, policy and cache identity stay in the
// Core. A failed helper is never silently replaced by another backend.
package guardort

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"unicode/utf8"
)

// ProtocolVersion is the only accepted wire version. It changes whenever a
// frame layout, bound or semantic changes.
const ProtocolVersion = 1

// LabelCount is the model's output width: the publisher's fixed BIO order.
const LabelCount = 21

// MaxWindowTokens is one independent model window: 510 content token ids plus
// the leading <s> and trailing </s>. A request never carries more than one
// window.
const MaxWindowTokens = 510 + 2

// VocabSize is the pinned tokenizer's vocabulary. Ids are bounds-checked here
// and by the helper before any tensor is allocated.
const VocabSize = 40003

// Frame bounds. A logits response is at most 8 + 4*(512*21) bytes. The outer
// cap leaves headroom while keeping every peer-declared length bounded before
// an allocation; the per-message bounds below are checked first.
const (
	frameHeaderSize = 16
	maxFramePayload = 64 << 10
	maxHelloPayload = 1 << 10
	maxLabelBytes   = 32
)

// Frame kinds. The request and response kinds are distinct; a peer can never
// mistake a request for a response. Bad-request is the only recoverable error:
// it says this one request was refused and the helper is still healthy.
const (
	kindHello = iota + 1
	kindRequest
	kindLogits
	kindError
)

// refusalBadRequest is the helper's only error-frame code. The helper process
// stays alive after it.
const refusalBadRequest = 1

// bioLabels is the pinned model's labels.json order. It is duplicated here as
// the wire contract; guard/guard.go owns the detection-side mapping.
var bioLabels = [LabelCount]string{
	"O",
	"B-email", "I-email", "B-phone", "I-phone", "B-account", "I-account",
	"B-payment_card", "I-payment_card", "B-ip_address", "I-ip_address",
	"B-url", "I-url", "B-common_secret", "I-common_secret",
	"B-private_address", "I-private_address", "B-private_date", "I-private_date",
	"B-private_person", "I-private_person",
}

// errProtocol is an internal sentinel: a malformed, oversized, unknown or
// inconsistent frame. It never carries peer bytes, paths or counts.
var errProtocol = errors.New("guardort: protocol error")

// errRequestRefused reports a complete error frame for one request. It is a
// request-level refusal, not a helper failure: the process is kept and the
// caller must not fall back to another backend for it.
var errRequestRefused = errors.New("guardort: request refused")

// frame is one little-endian frame:
//
//	u16 version
//	u16 kind
//	u32 payload length
//	u64 request id
//	payload
type frame struct {
	version uint16
	kind    uint16
	id      uint64
	payload []byte
}

// encode serializes one frame. The caller has already bounded the payload.
func (f frame) encode() []byte {
	out := make([]byte, frameHeaderSize+len(f.payload))
	binary.LittleEndian.PutUint16(out[0:2], f.version)
	binary.LittleEndian.PutUint16(out[2:4], f.kind)
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(f.payload)))
	binary.LittleEndian.PutUint64(out[8:16], f.id)
	copy(out[frameHeaderSize:], f.payload)
	return out
}

// readFrame reads one frame. headerOK runs on the parsed header before the
// payload is allocated: the caller requires the expected kind, echoed id and
// message-specific length bound there. Version and the outer cap are enforced
// here. io errors are returned unchanged; callers map every read failure to a
// fixed helper failure without retaining it.
func readFrame(source io.Reader, headerOK func(kind uint16, id uint64, length uint32) bool) (frame, error) {
	var header [frameHeaderSize]byte
	if _, err := io.ReadFull(source, header[:]); err != nil {
		return frame{}, err
	}
	f := frame{
		version: binary.LittleEndian.Uint16(header[0:2]),
		kind:    binary.LittleEndian.Uint16(header[2:4]),
		id:      binary.LittleEndian.Uint64(header[8:16]),
	}
	length := binary.LittleEndian.Uint32(header[4:8])
	if f.version != ProtocolVersion || f.kind < kindHello || f.kind > kindError {
		return frame{}, errProtocol
	}
	if length == 0 || length > maxFramePayload || !headerOK(f.kind, f.id, length) {
		return frame{}, errProtocol
	}
	f.payload = make([]byte, int(length))
	if _, err := io.ReadFull(source, f.payload); err != nil {
		return frame{}, err
	}
	return f, nil
}

// readHelloFrame requires the exact size of the pinned label list.
func readHelloFrame(source io.Reader) (frame, error) {
	wantLength := 2 // u16 label count, then a u16 length and bytes for each label.
	for _, label := range bioLabels {
		wantLength += 2 + len(label)
	}
	return readFrame(source, func(kind uint16, id uint64, length uint32) bool {
		return kind == kindHello && id == 0 && int(length) == wantLength
	})
}

// readReplyFrame requires the exact logits size for the in-flight window or
// the exact two-byte refusal, with the matching request id in either case.
func readReplyFrame(source io.Reader, requestID uint64, wantSeq int) (frame, error) {
	return readFrame(source, func(kind uint16, id uint64, length uint32) bool {
		if id != requestID {
			return false
		}
		switch kind {
		case kindLogits:
			return int(length) == 8+4*wantSeq*LabelCount
		case kindError:
			return length == 2
		default:
			return false
		}
	})
}

// decodeHello checks the helper's identity: the fixed protocol version (already
// checked by readFrame), request id zero and exactly the pinned labels in
// order. A missing, extra, repeated or unknown label is a protocol failure, not
// a span.
func decodeHello(payload []byte) error {
	if len(payload) < 2 || len(payload) > maxHelloPayload {
		return errProtocol
	}
	count := int(binary.LittleEndian.Uint16(payload[0:2]))
	if count != LabelCount {
		return errProtocol
	}
	offset := 2
	for index := 0; index < LabelCount; index++ {
		if offset+2 > len(payload) {
			return errProtocol
		}
		length := int(binary.LittleEndian.Uint16(payload[offset : offset+2]))
		offset += 2
		if length == 0 || length > maxLabelBytes || offset+length > len(payload) {
			return errProtocol
		}
		label := payload[offset : offset+length]
		offset += length
		if !utf8.Valid(label) || string(label) != bioLabels[index] {
			return errProtocol
		}
	}
	if offset != len(payload) {
		return errProtocol
	}
	return nil
}

// encodeRequest builds one single-window request: shape [1, seq] and one u32
// little-endian token id per position. It validates the window before any
// allocation.
func encodeRequest(id uint64, ids []int) ([]byte, error) {
	if len(ids) == 0 || len(ids) > MaxWindowTokens {
		return nil, errProtocol
	}
	for _, token := range ids {
		if token < 0 || token >= VocabSize {
			return nil, errProtocol
		}
	}
	payload := make([]byte, 4+4*len(ids))
	binary.LittleEndian.PutUint16(payload[0:2], 1)
	binary.LittleEndian.PutUint16(payload[2:4], uint16(len(ids)))
	for index, token := range ids {
		binary.LittleEndian.PutUint32(payload[4+4*index:], uint32(token))
	}
	return frame{version: ProtocolVersion, kind: kindRequest, id: id, payload: payload}.encode(), nil
}

// decodeLogits decodes one logits reply for the request that was sent. The
// echoed id is checked by the caller; the shape and the declared float count
// must agree with that request and with the fixed 21-label width before any
// slice is allocated. Every value must be finite: a NaN or Inf is a protocol
// failure, never a score.
func decodeLogits(payload []byte, wantRows, wantSeq int) ([]float32, error) {
	if len(payload) < 8 {
		return nil, errProtocol
	}
	rows := int(binary.LittleEndian.Uint16(payload[0:2]))
	seq := int(binary.LittleEndian.Uint16(payload[2:4]))
	count := int(binary.LittleEndian.Uint32(payload[4:8]))
	if rows != wantRows || seq != wantSeq || rows != 1 || seq < 1 || seq > MaxWindowTokens {
		return nil, errProtocol
	}
	if count != rows*seq*LabelCount || len(payload) != 8+4*count {
		return nil, errProtocol
	}
	out := make([]float32, count)
	for index := range out {
		value := math.Float32frombits(binary.LittleEndian.Uint32(payload[8+4*index:]))
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return nil, errProtocol
		}
		out[index] = value
	}
	return out, nil
}

// decodeError decodes the only recoverable error frame. Its payload is exactly
// one u16 code; any other length or code is a protocol failure.
func decodeError(payload []byte) error {
	if len(payload) != 2 {
		return errProtocol
	}
	if binary.LittleEndian.Uint16(payload) != refusalBadRequest {
		return errProtocol
	}
	return errRequestRefused
}

// writeFull writes an encoded frame, retrying partial writes.
func writeFull(dest io.Writer, encoded []byte) error {
	for written := 0; written < len(encoded); {
		n, err := dest.Write(encoded[written:])
		written += n
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
