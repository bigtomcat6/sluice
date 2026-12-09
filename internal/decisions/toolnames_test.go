package decisions

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

func legacyToolNameBlob(entries []protocol.ToolName) []byte {
	raw := make([]byte, 4)
	binary.LittleEndian.PutUint32(raw, uint32(len(entries)))
	appendString := func(value string) {
		var length [4]byte
		binary.LittleEndian.PutUint32(length[:], uint32(len(value)))
		raw = append(raw, length[:]...)
		raw = append(raw, value...)
	}
	for _, entry := range entries {
		appendString(entry.Alias)
		appendString(entry.Namespace)
		appendString(entry.Name)
	}
	return raw
}

func TestToolNameBlobKeepsLegacyBytesWithoutCustom(t *testing.T) {
	entries := []protocol.ToolName{{
		Alias:     "synthetic_namespace__lookup",
		Namespace: "synthetic_namespace",
		Name:      "lookup",
	}}
	raw, err := encodeToolNameBlob(protocol.NewToolNameMap(entries))
	if err != nil {
		t.Fatal(err)
	}
	want := legacyToolNameBlob(entries)
	if !bytes.Equal(raw, want) {
		t.Fatalf("legacy table bytes changed:\n got=%x\nwant=%x", raw, want)
	}
	decoded, err := decodeToolNameBlob(raw)
	if err != nil || decoded.Len() != 1 {
		t.Fatalf("legacy decode = %#v err=%v", decoded, err)
	}
	if namespace, name, ok := decoded.Restore(entries[0].Alias); !ok || namespace != entries[0].Namespace || name != entries[0].Name {
		t.Fatalf("legacy restore = %q/%q/%v", namespace, name, ok)
	}
}

func TestToolNameBlobBoundaryAndMixedCustomRoundTrip(t *testing.T) {
	namespace := strings.Repeat("n", 64)
	entries := make([]protocol.ToolName, 5100)
	for i := range entries {
		entries[i] = protocol.ToolName{
			Alias:     fmt.Sprintf("%064d", i),
			Namespace: namespace,
			Name:      fmt.Sprintf("%064d", 10000+i),
		}
	}
	raw, err := encodeToolNameBlob(protocol.NewToolNameMap(entries))
	if err != nil {
		t.Fatalf("formerly valid alias-only table (%d bytes legacy) was rejected: %v", len(legacyToolNameBlob(entries)), err)
	}
	if !bytes.Equal(raw, legacyToolNameBlob(entries)) {
		t.Fatalf("alias-only boundary table changed bytes")
	}
	decoded, err := decodeToolNameBlob(raw)
	if err != nil || decoded.Len() != len(entries) {
		t.Fatalf("boundary decode = %d/%v", decoded.Len(), err)
	}

	mixedEntries := []protocol.ToolName{
		{Alias: "synthetic_namespace__lookup", Namespace: "synthetic_namespace", Name: "lookup"},
		{Alias: "synthetic_custom", Name: "synthetic_custom", Custom: true},
	}
	mixed, err := encodeToolNameBlob(protocol.NewToolNameMap(mixedEntries))
	if err != nil {
		t.Fatal(err)
	}
	if len(mixed) != len(legacyToolNameBlob(mixedEntries)) {
		t.Fatalf("custom extension changed the entry payload size: got=%d want=%d", len(mixed), len(legacyToolNameBlob(mixedEntries)))
	}
	decoded, err = decodeToolNameBlob(mixed)
	if err != nil || decoded.Len() != 2 {
		t.Fatalf("mixed decode = %#v err=%v", decoded, err)
	}
	if _, name, ok := decoded.RestoreCustom("synthetic_custom"); !ok || name != "synthetic_custom" {
		t.Fatalf("custom restore = %q/%v", name, ok)
	}
}

func TestToolNameBlobRejectsReservedFlagOutsideAlias(t *testing.T) {
	raw := legacyToolNameBlob([]protocol.ToolName{{
		Alias: "alias", Namespace: "ns", Name: "name",
	}})
	namespaceLength := 4 + 4 + len("alias")
	length := binary.LittleEndian.Uint32(raw[namespaceLength:])
	binary.LittleEndian.PutUint32(raw[namespaceLength:], length|toolNamesCustomFlag)
	if _, err := decodeToolNameBlob(raw); err == nil {
		t.Fatal("reserved flag on a namespace length was accepted")
	}
}
