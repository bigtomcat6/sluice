package pii

import (
	"context"
	"strings"
	"testing"

	"sluice/internal/privacy"
)

// A cut can land anywhere, including inside a value. The overlap means the value
// is whole in the next piece, so it is still found — a piece boundary must never
// turn a secret into an unmasked one.
func TestGuardPiecesFindValueAtEveryCutOffsets(t *testing.T) {
	backend := guardRoundtripBackend(t)
	if backend == nil {
		return
	}
	const email = "synthetic.cut.probe@example.com"
	// Place the value so that it straddles a piece boundary at several offsets.
	for _, shift := range []int{0, 1, 7, guardPieceBytes/2 - 3, guardPieceBytes - 5, guardPieceBytes - 1} {
		prefix := strings.Repeat("plain agent output line\n", (guardPieceBytes+shift)/len("plain agent output line\n")+1)
		prefix = prefix[:len(prefix)-1]
		text := prefix + " " + email + " trailing text\n"
		result, err := backend.Find(context.Background(), []string{text}, privacy.RequestPriority, backend.ArtifactIdentity())
		if err != nil {
			t.Fatalf("case=guard-cut-refused shift=%d code=%s", shift, findCode(err))
		}
		found := false
		for _, span := range result.Matches[0] {
			if span.Start < 0 || span.End > len(text) || span.Start >= span.End {
				t.Fatalf("case=guard-cut-span-out-of-range shift=%d", shift)
			}
			if text[span.Start:span.End] == email && span.Label == "private_email" {
				found = true
			}
		}
		if !found {
			t.Fatalf("case=guard-cut-lost-email shift=%d offset=%d", shift, strings.Index(text, email))
		}
	}
}
