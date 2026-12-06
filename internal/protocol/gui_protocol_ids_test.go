package protocol

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestGUIProtocolIDsMatchCore(t *testing.T) {
	// The GUI keeps this tuple in its own module so we can decode the whole
	// declaration without a TypeScript runtime or skipping unrecognized entries.
	source, err := os.ReadFile("../../apps/gui/src/control/protocol-ids.ts")
	if err != nil {
		t.Fatal(err)
	}
	tuple, hasPrefix := strings.CutPrefix(strings.TrimSpace(string(source)), "export const PROTOCOLS =")
	tuple, hasSuffix := strings.CutSuffix(tuple, "as const;")
	if !hasPrefix || !hasSuffix {
		t.Fatal("GUI protocol-ids.ts must contain only `export const PROTOCOLS = [ ... ] as const;`")
	}
	var guiIDs []ID
	if err := json.Unmarshal([]byte(tuple), &guiIDs); err != nil {
		t.Fatalf("GUI PROTOCOLS must be a JSON-compatible string tuple: %v", err)
	}
	if len(guiIDs) == 0 {
		t.Fatal("GUI PROTOCOLS is empty")
	}
	seen := make(map[ID]bool, len(guiIDs))
	for _, id := range guiIDs {
		if id == "" || seen[id] {
			t.Fatalf("GUI PROTOCOLS contains an empty or repeated ID %q", id)
		}
		seen[id] = true
	}

	coreIDs := make([]ID, 0, len(guiIDs))
	for _, descriptor := range All() {
		coreIDs = append(coreIDs, descriptor.ID)
	}
	if !slices.Equal(guiIDs, coreIDs) {
		t.Fatalf("GUI PROTOCOLS = %q; Core protocol.All() = %q", guiIDs, coreIDs)
	}
}
