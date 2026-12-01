package pii

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"unicode/utf8"

	"sluice/internal/privacy"
)

// Bounds of the pf-serve wire protocol. A hello line, one classification
// response, the total spans in one response and one request batch are each
// bounded before any allocation derived from the peer's bytes.
const (
	maxHelloBytes    = 64 << 10
	maxResponseBytes = 32 << 20
	maxRequestBytes  = 32 << 20
	maxSpans         = 200_000
	maxBatchTexts    = maxSpans
	maxLabelBytes    = 32
	// minSpanBytes is one span's fixed part: i32 start, i32 end, f32 score and
	// the u8 label length.
	minSpanBytes = 13
	// maxDeviceBytes bounds the hello's device label, which is only used to prove
	// the model loaded on some device.
	maxDeviceBytes = 128
)

// errProtocol is an internal sentinel. Callers map it to a fixed, safe code;
// no helper text, byte offset or count is attached to it.
var errProtocol = errors.New("privacy helper protocol error")

// errClassifyRefused reports that the helper answered one batch with the
// separate, explicit request-local refusal frame (status 2) and stayed alive.
//
// Status 1 is NOT this signal: the pinned pf-serve writes it for any pf_classify
// failure, and pf_classify's context error is sticky, so that frame is ambiguous
// and keeps the existing helper-failure and crash-backoff path. A helper may send
// status 2 only where it can prove this batch's own input is unreadable, so an
// old helper keeps the old behaviour and a process that can no longer answer is
// never mistaken for an input problem.
var errClassifyRefused = errors.New("privacy helper refused the batch")

// helperLabels is exactly the eight output-shape labels of the pinned OpenAI
// Privacy Filter model card. private_url and private_date are accepted here and
// ignored later by the parent engine's detection mapping; any other label means
// the helper is not the pinned model.
var helperLabels = map[string]bool{
	"account_number":  true,
	"private_address": true,
	"private_email":   true,
	"private_person":  true,
	"private_phone":   true,
	"private_url":     true,
	"private_date":    true,
	"secret":          true,
}

// helperHello is the single JSON line pf-serve writes once the model is loaded
// or it failed. Only the fields this package actually needs are decoded: the
// helper's own error and GPU-error wording is never retained.
type helperHello struct {
	Device string `json:"device"`
	GPU    bool   `json:"gpu"`
	MS     int    `json:"ms"`
	Error  string `json:"error"`
}

// readHello reads one newline-terminated hello line and bounds it at
// maxHelloBytes including the newline. A line that is malformed, reports an
// error, or has no device is refused: the helper is never treated as ready on
// partial output.
func readHello(source *bufio.Reader) (helperHello, error) {
	line, err := readBoundedLine(source, maxHelloBytes)
	if err != nil {
		return helperHello{}, err
	}
	var hello helperHello
	if err := json.Unmarshal(line, &hello); err != nil {
		return helperHello{}, errProtocol
	}
	if !utf8.Valid(line) || hello.Error != "" || hello.Device == "" || len(hello.Device) > maxDeviceBytes {
		return helperHello{}, errProtocol
	}
	return hello, nil
}

// readBoundedLine reads through the next newline without buffering more than
// max bytes. The bound includes the newline.
func readBoundedLine(source *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		fragment, err := source.ReadSlice('\n')
		if len(line)+len(fragment) > max {
			return nil, errProtocol
		}
		line = append(line, fragment...)
		switch {
		case err == nil:
			return line, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return nil, errProtocol
		}
	}
}

// protocolReader charges every consumed byte against the single-response
// budget before it reads, so a declared length or span count cannot force an
// unbounded allocation.
type protocolReader struct {
	source *bufio.Reader
	used   int
}

func newProtocolReader(source *bufio.Reader) *protocolReader {
	return &protocolReader{source: source}
}

func (p *protocolReader) charge(n int) error {
	if n < 0 || n > maxResponseBytes-p.used {
		return errProtocol
	}
	p.used += n
	return nil
}

func (p *protocolReader) readFull(buffer []byte) error {
	if err := p.charge(len(buffer)); err != nil {
		return err
	}
	if _, err := io.ReadFull(p.source, buffer); err != nil {
		return errProtocol
	}
	return nil
}

func (p *protocolReader) u32() (uint32, error) {
	var word [4]byte
	if err := p.readFull(word[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(word[:]), nil
}

func (p *protocolReader) u8() (byte, error) {
	if err := p.charge(1); err != nil {
		return 0, err
	}
	value, err := p.source.ReadByte()
	if err != nil {
		return 0, errProtocol
	}
	return value, nil
}

func (p *protocolReader) bytes(n int) ([]byte, error) {
	if err := p.charge(n); err != nil {
		return nil, err
	}
	out := make([]byte, n)
	if _, err := io.ReadFull(p.source, out); err != nil {
		return nil, errProtocol
	}
	return out, nil
}

// readClassification decodes one reply for the texts already sent. Status 0
// carries exactly one span list per text. Status 1 is any pf_classify failure
// from a legacy helper: its error text is consumed and discarded, and the
// failure stays ambiguous (the model, its context or the input may be at fault),
// so it is a helper failure, never a proven request-local refusal. Status 2 is
// the separate explicit request-local refusal a helper may send only when it can
// prove that this batch's input is unreadable; the pinned helper never sends it,
// so old helper behaviour is unchanged. Both error frames are bounded and no
// helper wording reaches a caller.
func readClassification(source *bufio.Reader, texts []string) ([][]privacy.Found, error) {
	if len(texts) > maxBatchTexts {
		return nil, errProtocol
	}
	reader := newProtocolReader(source)
	status, err := reader.u32()
	if err != nil {
		return nil, err
	}
	switch status {
	case 0:
	case 1, 2:
		length, err := reader.u32()
		if err != nil {
			return nil, err
		}
		if length > maxResponseBytes {
			return nil, errProtocol
		}
		if _, err := reader.bytes(int(length)); err != nil {
			return nil, err
		}
		if status == 2 {
			return nil, errClassifyRefused
		}
		return nil, errProtocol
	default:
		return nil, errProtocol
	}

	out := make([][]privacy.Found, len(texts))
	total := 0
	for index, text := range texts {
		count, err := reader.u32()
		if err != nil {
			return nil, err
		}
		// Bounds are checked before any span is read: the remaining span
		// budget, the bytes the declared count must occupy (a multiplication
		// that cannot overflow here because both factors are bounded), and a
		// defensive per-text bound so a count cannot buy allocation beyond the
		// text it describes.
		if int64(count) > int64(maxSpans-total) ||
			int64(count)*minSpanBytes > int64(maxResponseBytes-reader.used) ||
			int64(count) > int64(len(text))+1 {
			return nil, errProtocol
		}
		total += int(count)
		capacity := int(count)
		if capacity > 64 {
			capacity = 64
		}
		var found []privacy.Found
		if count > 0 {
			found = make([]privacy.Found, 0, capacity)
		}
		for spanIndex := 0; spanIndex < int(count); spanIndex++ {
			span, err := readSpan(reader, text)
			if err != nil {
				return nil, err
			}
			found = append(found, span)
		}
		out[index] = found
	}
	return out, nil
}

// readSpan validates one span against its own text: finite score, known label,
// byte range in order and inside the text, and no split UTF-8 rune at either
// edge. Offsets are byte offsets into the decoded text.
func readSpan(reader *protocolReader, text string) (privacy.Found, error) {
	var raw [12]byte
	if err := reader.readFull(raw[:]); err != nil {
		return privacy.Found{}, err
	}
	start := int32(binary.LittleEndian.Uint32(raw[0:4]))
	end := int32(binary.LittleEndian.Uint32(raw[4:8]))
	score := math.Float32frombits(binary.LittleEndian.Uint32(raw[8:12]))
	if math.IsNaN(float64(score)) || math.IsInf(float64(score), 0) {
		return privacy.Found{}, errProtocol
	}
	length, err := reader.u8()
	if err != nil {
		return privacy.Found{}, err
	}
	if length == 0 || int(length) > maxLabelBytes {
		return privacy.Found{}, errProtocol
	}
	rawLabel, err := reader.bytes(int(length))
	if err != nil {
		return privacy.Found{}, err
	}
	if !utf8.Valid(rawLabel) || !helperLabels[string(rawLabel)] {
		return privacy.Found{}, errProtocol
	}
	if start < 0 || end <= start || int(end) > len(text) {
		return privacy.Found{}, errProtocol
	}
	if !utf8.RuneStart(text[start]) || (int(end) < len(text) && !utf8.RuneStart(text[end])) {
		return privacy.Found{}, errProtocol
	}
	return privacy.Found{Start: int(start), End: int(end), Label: string(rawLabel)}, nil
}

// encodeBatch builds one request: u32 text count, then each text's u32 byte
// length and bytes. It validates the whole batch before writing anything.
func encodeBatch(texts []string) ([]byte, error) {
	if len(texts) > maxBatchTexts {
		return nil, errProtocol
	}
	total := int64(4)
	for _, text := range texts {
		if !utf8.ValidString(text) {
			return nil, errProtocol
		}
		total += 4 + int64(len(text))
		if total > maxRequestBytes {
			return nil, errProtocol
		}
	}
	out := make([]byte, 0, total)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(texts)))
	for _, text := range texts {
		out = binary.LittleEndian.AppendUint32(out, uint32(len(text)))
		out = append(out, text...)
	}
	return out, nil
}

// writeBatch writes one encoded request. A partial write is retried; a write
// error is returned so the caller can reclaim the helper.
func writeBatch(dest io.Writer, texts []string) error {
	encoded, err := encodeBatch(texts)
	if err != nil {
		return err
	}
	return writeEncoded(dest, encoded)
}
