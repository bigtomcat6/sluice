package thinking

import (
	"slices"
	"testing"
)

// Task A records the official metadata it checked: gpt-6.2-sol's verified
// thinking levels do not include xhigh. A client xhigh is therefore not
// silently accepted as an exact official level; the gateway reports a typed
// refusal naming reasoning.effort instead.
func TestOfficialGPT62SolHasNoXHighLevel(t *testing.T) {
	levels, known := Levels("gpt-6.2-sol")
	if !known {
		t.Fatal("gpt-6.2-sol has no level row")
	}
	if slices.Contains(levels, "xhigh") {
		t.Fatalf("gpt-6.2-sol unexpectedly lists xhigh: %v", levels)
	}
}
