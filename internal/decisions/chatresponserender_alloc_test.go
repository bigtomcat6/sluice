//go:build sluice_ffi_alloc_counter

package decisions

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestLinkedChatRenderPeakAllocationIsBounded proves the body renderer does not
// retain one large escaped scratch value per edited tool call before it notices
// the aggregate body bound. The child process gives the peak counter a fresh
// Rust allocation baseline; the parent only reports the child's result.
func TestLinkedChatRenderPeakAllocationIsBounded(t *testing.T) {
	const child = "SLUICE_CHAT_RENDER_PEAK_CHILD"
	if os.Getenv(child) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestLinkedChatRenderPeakAllocationIsBounded$")
		cmd.Env = append(os.Environ(), child+"=1")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("child render peak test: %v\n%s", err, output)
		}
		return
	}

	// Warm lazy projector/renderer state before taking the peak baseline.
	warmBody := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"warm"},"finish_reason":"stop"}]}`)
	warmProjection, err := ProjectChatResponse(false, "", warmBody)
	if err != nil {
		t.Fatalf("warm project: %v", err)
	}
	warmImage := chatRenderImage(warmProjection.Facts)
	warmImage[0].Value = "warm restored"
	if _, err := RenderChatResponse(false, "", warmBody, warmImage); err != nil {
		t.Fatalf("warm render: %v", err)
	}

	const (
		calls    = 12
		argSize  = 1 << 20
		editSize = 4 << 20
	)
	var body strings.Builder
	body.WriteString(`{"choices":[{"index":0,"message":{"role":"assistant","content":"mask","tool_calls":[`)
	for index := 0; index < calls; index++ {
		if index > 0 {
			body.WriteByte(',')
		}
		fmt.Fprintf(&body, `{"id":"call-%d","type":"function","function":{"name":"f","arguments":"`, index)
		body.WriteString(strings.Repeat("x", argSize))
		body.WriteString(`"}}`)
	}
	body.WriteString(`]},"finish_reason":"tool_calls"}]}`)
	source := []byte(body.String())

	projection, err := ProjectChatResponse(false, "", source)
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	image := chatRenderImage(projection.Facts)
	edited := 0
	for index := range image {
		if image[index].Field != ChatOccurrenceFieldToolArguments {
			continue
		}
		image[index].Value = strings.Repeat("<", editSize)
		edited++
	}
	if edited != calls {
		t.Fatalf("edited tool calls = %d, want %d", edited, calls)
	}

	baseline := ffiTestPeakBytes()
	_, err = RenderChatResponse(false, "", source, image)
	var failure *ChatRenderError
	if !errors.As(err, &failure) || failure.Issue != ChatRenderTooLarge {
		t.Fatalf("oversized multi-edit render = %v", err)
	}
	peak := ffiTestPeakBytes()
	const limit = uint64(192 << 20)
	if peak-baseline > limit {
		t.Fatalf("render peak grew %d bytes, want <= %d", peak-baseline, limit)
	}
	t.Logf("render peak delta = %d bytes", peak-baseline)
}
