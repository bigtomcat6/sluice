//go:build sluice_ffi_alloc_counter

package decisions

/*
#include "ffi.h"
int64_t sluice_ffi_alloc_current(void);
uint64_t sluice_ffi_alloc_total(void);
*/
import "C"

import (
	"testing"

	"sluice/internal/protocol"
)

// TestReleasedOutputLeavesNoLiveAllocation runs only against a static library
// built with the test-only alloc-counter feature. The ordinary Core build has
// no allocator instrumentation and no such exports.
func TestReleasedOutputLeavesNoLiveAllocation(t *testing.T) {
	for i := 0; i < 2; i++ {
		if _, err := TranslateRequest(protocol.SystemOne, protocol.OpenAIDecisions, "gpt-6-luna", Capabilities{}, requestBody()); err != nil {
			t.Fatal(err)
		}
	}
	baseline := int64(C.sluice_ffi_alloc_current())
	if _, err := TranslateRequest(protocol.SystemOne, protocol.OpenAIDecisions, "gpt-6-luna", Capabilities{}, requestBody()); err != nil {
		t.Fatal(err)
	}
	if current := int64(C.sluice_ffi_alloc_current()); current != baseline {
		t.Fatalf("live Rust allocation after release = %d, want %d", current, baseline)
	}
	if C.sluice_ffi_alloc_total() == 0 {
		t.Fatal("allocation counter did not observe the translation")
	}
}
