//go:build sluice_ffi_alloc_counter

package decisions

import (
	"bytes"
	"os"
	"os/exec"
	"testing"

	"sluice/internal/protocol"
)

func TestLinkedPanicIsSilentAndTheNextCallReleasesOutput(t *testing.T) {
	const child = "SLUICE_FFI_PANIC_TEST_CHILD"
	if os.Getenv(child) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestLinkedPanicIsSilentAndTheNextCallReleasesOutput$")
		cmd.Env = append(os.Environ(), child+"=1", "RUST_BACKTRACE=1")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, err := cmd.Output()
		if stderr.Len() != 0 {
			t.Fatalf("linked Rust panic wrote to stderr: %s", stderr.Bytes())
		}
		if err != nil {
			t.Fatalf("linked panic test process: %v\n%s", err, stdout)
		}
		return
	}
	if result, err := ffiTestPanic(); err != ErrPanic || err.Error() != "decision codec panicked" || result.Body != nil || result.Status != 0 {
		t.Fatalf("panic crossed ABI as %+v, %v", result, err)
	}
	if current := ffiTestLiveBytes(); current != 0 {
		t.Fatalf("live Rust bytes after panic = %d, want zero", current)
	}
	total := ffiTestTotalBytes()
	result, err := TranslateRequest(protocol.SystemOne, protocol.OpenAIDecisions, "gpt-6-luna", Capabilities{}, requestBody())
	if err != nil || result.Status != 200 || !bytes.Contains(result.Body, []byte(`"model":"gpt-6-luna"`)) {
		t.Fatalf("next call = %+v, %v", result, err)
	}
	if ffiTestTotalBytes() <= total {
		t.Fatal("allocation counter did not observe the translation")
	}
	if current := ffiTestLiveBytes(); current != 0 {
		t.Fatalf("live Rust bytes after output release = %d, want zero", current)
	}
	// An error outcome reuses the same data/len pair for its diagnostic; the
	// Go wrapper must copy and release it exactly like a success body.
	rejected := []byte(`{"model":"build","state":"x","questions":{"team":{"type":"choice","instructions":"?","criteria":{"only":"One"}}}}`)
	if _, err := TranslateRequest(protocol.SystemOne, protocol.OpenAIDecisions, "gpt-6-luna", Capabilities{}, rejected); err == nil {
		t.Fatal("one-option choice was accepted")
	}
	if current := ffiTestLiveBytes(); current != 0 {
		t.Fatalf("live Rust bytes after diagnostic release = %d, want zero", current)
	}
}

func TestOversizedFFIOutputIsRejectedBeforeCopy(t *testing.T) {
	if result, err := ffiTestOversizedOutput(); err != ErrTooLarge || result.Body != nil {
		t.Fatalf("oversized output = %+v, %v; want ErrTooLarge and no body", result, err)
	}
}

func TestEventCodecHandleReleaseLeavesNoLiveRustAllocation(t *testing.T) {
	// Warm the shared panic hook and allocator bookkeeping before the baseline.
	warm, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "m", "r")
	if err != nil {
		t.Fatalf("warm stream: %v", err)
	}
	warm.Close()
	baseline := ffiTestLiveBytes()
	stream, err := NewEventStream(protocol.OpenAIChat, protocol.AnthropicMessages, "m", "r")
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	result, err := stream.DecodeNext(chatEventStream(), true)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if result.Status != EventDecodeFrame || len(result.Records) == 0 {
		t.Fatalf("decode = %+v", result)
	}
	for {
		result, err = stream.DecodeNext(nil, true)
		if err != nil {
			t.Fatalf("drain: %v", err)
		}
		if result.Status != EventDecodeFrame {
			break
		}
	}
	// Close with decoded-but-unencoded records retained; every Rust byte must
	// return to the allocator.
	stream.Close()
	if current := ffiTestLiveBytes(); current != baseline {
		t.Fatalf("live Rust bytes after event close = %d, want %d", current, baseline)
	}
}
