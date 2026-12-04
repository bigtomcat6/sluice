// Command fake_helper is a synthetic guard-ort used only by this package's
// tests. It is compiled at test time with the mode and control directory baked
// in by ldflags. It speaks only the documented little-endian protocol, never
// loads a model or runtime, and never ships in a release.
package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// mode and controlDir are set with -ldflags at test-build time. The production
// start path passes neither; the fixture never reads its mode from arguments or
// the environment.
var (
	mode       = "ok"
	controlDir = ""
)

const (
	protocolVersion = 1
	kindHello       = 1
	kindRequest     = 2
	kindLogits      = 3
	kindError       = 4

	labelCount     = 21
	maxWindow      = 512
	vocabSize      = 40003
	maxFrame       = 64 << 10
	refusalCode    = 1
	stderrSentinel = "SYNTHETIC_GUARD_ORT_STDERR_SENTINEL"
)

var labels = [labelCount]string{
	"O",
	"B-email", "I-email", "B-phone", "I-phone", "B-account", "I-account",
	"B-payment_card", "I-payment_card", "B-ip_address", "I-ip_address",
	"B-url", "I-url", "B-common_secret", "I-common_secret",
	"B-private_address", "I-private_address", "B-private_date", "I-private_date",
	"B-private_person", "I-private_person",
}

type frame struct {
	version uint16
	kind    uint16
	id      uint64
	payload []byte
}

func (f frame) bytes() []byte {
	out := make([]byte, 16+len(f.payload))
	binary.LittleEndian.PutUint16(out[0:2], f.version)
	binary.LittleEndian.PutUint16(out[2:4], f.kind)
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(f.payload)))
	binary.LittleEndian.PutUint64(out[8:16], f.id)
	copy(out[16:], f.payload)
	return out
}

func main() {
	requested := readMode()
	checkStart(requested)
	switch {
	case requested == "exit":
		os.Exit(3)
	case requested == "hang":
		time.Sleep(time.Hour)
		return
	}
	if requested == "late-hello" {
		time.Sleep(300 * time.Millisecond)
	}
	if err := hello(requested); err != nil {
		os.Exit(1)
	}
	if requested == "idle-exit" {
		// Healthy hello, then an exit no Close or request caused.
		time.Sleep(200 * time.Millisecond)
		return
	}
	if requested == "stderr-flood" {
		floodStderr()
	}
	if requested == "stdout-noise" {
		_, _ = os.Stdout.Write([]byte("not a frame....."))
	}
	serve(requested)
}

func readMode() string {
	raw, err := os.ReadFile(filepath.Join(controlDir, "mode"))
	if err != nil {
		return mode
	}
	return strings.TrimSpace(string(raw))
}

// checkStart proves the production start used the fixed argument order and an
// empty environment. A failure exits before hello, so Start reports a helper
// failure and the test fails.
func checkStart(requested string) {
	checked := requested == "check" || requested == "fp16-check"
	if !checked && requested != "ok" {
		return
	}
	args := 7
	if requested == "fp16-check" {
		args = 8
	}
	if len(os.Args) != args ||
		os.Args[1] != "--dylib" || os.Args[3] != "--model-dir" || os.Args[5] != "--threads" ||
		filepath.Base(os.Args[2]) != "libonnxruntime.dylib" ||
		!filepath.IsAbs(os.Args[4]) ||
		len(os.Environ()) != 0 {
		os.Exit(4)
	}
	if args == 8 && os.Args[7] != "--fp16-coreml" {
		os.Exit(4)
	}
	threads, err := strconv.Atoi(os.Args[6])
	if err != nil || threads < 1 || threads > 64 {
		os.Exit(4)
	}
	if requested == "check" {
		_, _ = os.Stderr.WriteString(stderrSentinel)
	}
}

func hello(requested string) error {
	payload := helloPayload()
	f := frame{version: protocolVersion, kind: kindHello, id: 0, payload: payload}
	switch requested {
	case "bad-hello-version":
		f.version = protocolVersion + 1
	case "bad-hello-kind":
		f.kind = kindRequest
	case "bad-hello-id":
		f.id = 1
	case "bad-hello-label":
		payload = helloPayloadLabel(0, "X")
		f.payload = payload
	case "bad-hello-count":
		payload = append([]byte(nil), payload...)
		binary.LittleEndian.PutUint16(payload[0:2], labelCount-1)
		f.payload = payload
	case "bad-hello-empty":
		f.payload = nil
	case "bad-hello-over":
		f.payload = make([]byte, maxFrame+1)
	case "bad-hello-short":
		f.payload = []byte{labelCount, 0}
	}
	if requested == "bad-hello-short" {
		// A frame whose declared length is larger than the bytes actually sent.
		header := make([]byte, 16)
		binary.LittleEndian.PutUint16(header[0:2], protocolVersion)
		binary.LittleEndian.PutUint16(header[2:4], kindHello)
		binary.LittleEndian.PutUint32(header[4:8], 64)
		_, _ = os.Stdout.Write(header)
		return errors.New("short hello sent")
	}
	if requested == "bad-hello-trailing" {
		f.payload = append(append([]byte(nil), f.payload...), 0)
	}
	_, err := os.Stdout.Write(f.bytes())
	if err != nil {
		return err
	}
	if requested == "bad-hello-short" || requested == "bad-hello-over" || requested == "bad-hello-empty" {
		return errors.New("bad hello sent")
	}
	return nil
}

func helloPayload() []byte {
	out := make([]byte, 2, 2+labelCount*8)
	binary.LittleEndian.PutUint16(out, labelCount)
	for _, label := range labels {
		var length [2]byte
		binary.LittleEndian.PutUint16(length[:], uint16(len(label)))
		out = append(out, length[:]...)
		out = append(out, label...)
	}
	return out
}

func helloPayloadLabel(index int, value string) []byte {
	items := make([]string, labelCount)
	copy(items, labels[:])
	items[index] = value
	out := make([]byte, 2, 2+labelCount*8)
	binary.LittleEndian.PutUint16(out, labelCount)
	for _, label := range items {
		var length [2]byte
		binary.LittleEndian.PutUint16(length[:], uint16(len(label)))
		out = append(out, length[:]...)
		out = append(out, label...)
	}
	return out
}

func serve(requested string) {
	reader := bufio.NewReaderSize(os.Stdin, 4<<10)
	for {
		f, err := readFrame(reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				closeHang(requested)
				return
			}
			os.Exit(1)
		}
		if f.kind != kindRequest || f.version != protocolVersion {
			os.Exit(1)
		}
		seq, ids, err := decodeRequest(f.payload)
		if err != nil {
			_ = writeFrame(frame{version: protocolVersion, kind: kindError, id: f.id, payload: []byte{refusalCode, 0}})
			continue
		}
		_ = ids
		switch requested {
		case "exit-infer":
			return
		case "bad-id":
			respond(f.id+1, seq, "normal")
			continue
		case "bad-kind":
			_ = writeFrame(frame{version: protocolVersion, kind: 9, id: f.id, payload: []byte{0, 0}})
			continue
		case "bad-shape":
			respond(f.id, seq, "shape")
			continue
		case "bad-count":
			respond(f.id, seq, "count")
			continue
		case "bad-float":
			respond(f.id, seq, "float")
			continue
		case "bad-short":
			header := make([]byte, 16)
			binary.LittleEndian.PutUint16(header[0:2], protocolVersion)
			binary.LittleEndian.PutUint16(header[2:4], kindLogits)
			binary.LittleEndian.PutUint32(header[4:8], 100)
			binary.LittleEndian.PutUint64(header[8:16], f.id)
			_, _ = os.Stdout.Write(header[:20])
			return
		case "refuse":
			_ = writeFrame(frame{version: protocolVersion, kind: kindError, id: f.id, payload: []byte{refusalCode, 0}})
			requested = "ok"
			continue
		case "slow":
			time.Sleep(2 * time.Second)
		case "block":
			_ = os.WriteFile(filepath.Join(controlDir, "blocked"), []byte("1"), 0o600)
			time.Sleep(5 * time.Second)
		case "leak-pipe":
			child := exec.Command("/bin/sleep", "0.3")
			child.Stdout = os.Stdout
			child.Stderr = os.Stderr
			_ = child.Start()
			time.Sleep(5 * time.Second)
			return
		}
		respond(f.id, seq, "normal")
	}
}

func closeHang(requested string) {
	if requested == "close-hang" {
		time.Sleep(5 * time.Second)
	}
}

func floodStderr() {
	chunk := make([]byte, 32<<10)
	for i := range chunk {
		chunk[i] = byte('a' + i%26)
	}
	for written := 0; written < 1<<20; written += len(chunk) {
		if _, err := os.Stderr.Write(chunk); err != nil {
			return
		}
	}
}

func readFrame(source io.Reader) (frame, error) {
	var header [16]byte
	if _, err := io.ReadFull(source, header[:]); err != nil {
		return frame{}, err
	}
	f := frame{
		version: binary.LittleEndian.Uint16(header[0:2]),
		kind:    binary.LittleEndian.Uint16(header[2:4]),
		id:      binary.LittleEndian.Uint64(header[8:16]),
	}
	length := binary.LittleEndian.Uint32(header[4:8])
	if f.version != protocolVersion || f.kind < kindHello || f.kind > kindError || length == 0 || length > maxFrame {
		return frame{}, errors.New("bad frame")
	}
	f.payload = make([]byte, int(length))
	if _, err := io.ReadFull(source, f.payload); err != nil {
		return frame{}, err
	}
	return f, nil
}

func decodeRequest(payload []byte) (int, []uint32, error) {
	if len(payload) < 4 {
		return 0, nil, errors.New("short")
	}
	rows := int(binary.LittleEndian.Uint16(payload[0:2]))
	seq := int(binary.LittleEndian.Uint16(payload[2:4]))
	if rows != 1 || seq < 1 || seq > maxWindow || len(payload) != 4+4*rows*seq {
		return 0, nil, errors.New("bad shape")
	}
	ids := make([]uint32, seq)
	for index := range ids {
		id := binary.LittleEndian.Uint32(payload[4+4*index:])
		if id >= vocabSize {
			return 0, nil, errors.New("bad id")
		}
		ids[index] = id
	}
	return seq, ids, nil
}

func respond(id uint64, seq int, shape string) {
	rows := 1
	count := rows * seq * labelCount
	switch shape {
	case "shape":
		rows = 2
	case "count":
		count--
	}
	payload := make([]byte, 8+4*count)
	binary.LittleEndian.PutUint16(payload[0:2], uint16(rows))
	binary.LittleEndian.PutUint16(payload[2:4], uint16(seq))
	binary.LittleEndian.PutUint32(payload[4:8], uint32(count))
	for index := 0; index < count; index++ {
		value := float32(index%13-6) * 0.125
		if shape == "float" && index == 0 {
			value = float32(math.NaN())
		}
		binary.LittleEndian.PutUint32(payload[8+4*index:], math.Float32bits(value))
	}
	_ = writeFrame(frame{version: protocolVersion, kind: kindLogits, id: id, payload: payload})
}

func writeFrame(f frame) error {
	encoded := f.bytes()
	for written := 0; written < len(encoded); {
		n, err := os.Stdout.Write(encoded[written:])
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
