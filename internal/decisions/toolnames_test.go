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

func flaggedToolNameBlob(entries []protocol.ToolName) []byte {
	raw := make([]byte, 4)
	binary.LittleEndian.PutUint32(raw, uint32(len(entries)))
	appendString := func(value string) {
		var length [4]byte
		binary.LittleEndian.PutUint32(length[:], uint32(len(value)))
		raw = append(raw, length[:]...)
		raw = append(raw, value...)
	}
	for _, entry := range entries {
		aliasLength := uint32(len(entry.Alias))
		if entry.Custom {
			aliasLength |= toolNamesCustomFlag
		}
		var length [4]byte
		binary.LittleEndian.PutUint32(length[:], aliasLength)
		raw = append(raw, length[:]...)
		raw = append(raw, entry.Alias...)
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
	base := legacyToolNameBlob([]protocol.ToolName{{
		Alias: "alias", Namespace: "ns", Name: "name",
	}})
	namespaceLength := 4 + 4 + len("alias")
	nameLength := namespaceLength + 4 + len("ns")
	for _, offset := range []int{namespaceLength, nameLength} {
		raw := append([]byte(nil), base...)
		length := binary.LittleEndian.Uint32(raw[offset:])
		binary.LittleEndian.PutUint32(raw[offset:], length|toolNamesCustomFlag)
		if _, err := decodeToolNameBlob(raw); err == nil {
			t.Fatalf("reserved flag on a length word at %d was accepted", offset)
		}
	}
}

func TestToolNameBlobPlainOrdinaryEntryRoundTrips(t *testing.T) {
	entries := []protocol.ToolName{{
		Alias: "synthetic_plain_alias", Name: "synthetic_plain_original_name",
	}}
	raw, err := encodeToolNameBlob(protocol.NewToolNameMap(entries))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, legacyToolNameBlob(entries)) {
		t.Fatalf("plain record bytes changed:\n got=%x\nwant=%x", raw, legacyToolNameBlob(entries))
	}
	aliasLength := binary.LittleEndian.Uint32(raw[4:])
	if aliasLength&toolNamesCustomFlag != 0 {
		t.Fatal("plain ordinary record set the custom flag")
	}
	if namespaceLength := binary.LittleEndian.Uint32(raw[8+int(aliasLength&^toolNamesCustomFlag):]); namespaceLength != 0 {
		t.Fatalf("plain ordinary record namespace length = %d, want 0", namespaceLength)
	}
	decoded, err := decodeToolNameBlob(raw)
	if err != nil || decoded.Len() != 1 {
		t.Fatalf("plain decode = %#v err=%v", decoded, err)
	}
	namespace, name, ok := decoded.Restore(entries[0].Alias)
	if !ok || namespace != "" || name != entries[0].Name {
		t.Fatalf("plain restore = %q/%q/%v", namespace, name, ok)
	}
	if _, _, ok := decoded.RestoreCustom(entries[0].Alias); ok {
		t.Fatal("plain ordinary record restored as custom")
	}
	decodedEntries := decoded.Entries()
	if len(decodedEntries) != 1 || decodedEntries[0].Custom || decodedEntries[0].Namespace != "" {
		t.Fatalf("plain entries = %+v", decodedEntries)
	}
}

func TestToolNameBlobPlainRecordBytesMatchRustCodec(t *testing.T) {
	raw := []byte{
		1, 0, 0, 0, // entry count
		1, 0, 0, 0, 'a', // alias length and bytes, custom bit clear
		0, 0, 0, 0, // empty namespace length
		8, 0, 0, 0, 'o', 'r', 'i', 'g', 'i', 'n', 'a', 'l',
	}
	decoded, err := decodeToolNameBlob(raw)
	if err != nil {
		t.Fatal(err)
	}
	if namespace, name, ok := decoded.Restore("a"); !ok || namespace != "" || name != "original" {
		t.Fatalf("plain record restore = %q/%q/%v", namespace, name, ok)
	}
	encoded, err := encodeToolNameBlob(protocol.NewToolNameMap([]protocol.ToolName{{Alias: "a", Name: "original"}}))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encoded, raw) {
		t.Fatalf("plain record bytes = %x, want %x", encoded, raw)
	}
}

func TestToolNameBlobDistinguishesPlainFromCustomEmptyNamespace(t *testing.T) {
	plain := protocol.ToolName{Alias: "synthetic_alias", Name: "synthetic_original"}
	custom := plain
	custom.Custom = true
	plainRaw := flaggedToolNameBlob([]protocol.ToolName{plain})
	customRaw := flaggedToolNameBlob([]protocol.ToolName{custom})
	if len(plainRaw) != len(customRaw) {
		t.Fatalf("plain/custom lengths differ: %d/%d", len(plainRaw), len(customRaw))
	}
	plainLength := binary.LittleEndian.Uint32(plainRaw[4:])
	customLength := binary.LittleEndian.Uint32(customRaw[4:])
	if plainLength^customLength != toolNamesCustomFlag {
		t.Fatalf("plain/custom alias length words = %x/%x", plainLength, customLength)
	}
	decodedPlain, err := decodeToolNameBlob(plainRaw)
	if err != nil {
		t.Fatalf("plain decode: %v", err)
	}
	if _, _, ok := decodedPlain.RestoreCustom(plain.Alias); ok {
		t.Fatal("plain empty-namespace record restored as custom")
	}
	if namespace, name, ok := decodedPlain.Restore(plain.Alias); !ok || namespace != "" || name != plain.Name {
		t.Fatalf("plain restore = %q/%q/%v", namespace, name, ok)
	}
	decodedCustom, err := decodeToolNameBlob(customRaw)
	if err != nil {
		t.Fatalf("custom decode: %v", err)
	}
	if namespace, name, ok := decodedCustom.RestoreCustom(custom.Alias); !ok || namespace != "" || name != custom.Name {
		t.Fatalf("custom restore = %q/%q/%v", namespace, name, ok)
	}
}

func TestToolNameBlobNamespaceCustomEntryRoundTrips(t *testing.T) {
	entry := protocol.ToolName{
		Alias: "synthetic_namespace__custom", Namespace: "synthetic_namespace", Name: "custom", Custom: true,
	}
	raw, err := encodeToolNameBlob(protocol.NewToolNameMap([]protocol.ToolName{entry}))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, flaggedToolNameBlob([]protocol.ToolName{entry})) {
		t.Fatalf("namespace custom bytes changed:\n got=%x\nwant=%x", raw, flaggedToolNameBlob([]protocol.ToolName{entry}))
	}
	decoded, err := decodeToolNameBlob(raw)
	if err != nil || decoded.Len() != 1 {
		t.Fatalf("namespace custom decode = %#v err=%v", decoded, err)
	}
	if namespace, name, ok := decoded.RestoreCustom(entry.Alias); !ok || namespace != entry.Namespace || name != entry.Name {
		t.Fatalf("namespace custom restore = %q/%q/%v", namespace, name, ok)
	}
}

func TestToolNameBlobRejectsInvalidOrdinaryRecords(t *testing.T) {
	valid := func(entries ...protocol.ToolName) []byte {
		return flaggedToolNameBlob(entries)
	}
	invalidBlobs := map[string][]byte{
		"empty alias":           valid(protocol.ToolName{Alias: "", Namespace: "ns", Name: "name"}),
		"empty original":        valid(protocol.ToolName{Alias: "alias", Namespace: "ns", Name: ""}),
		"custom empty alias":    valid(protocol.ToolName{Alias: "", Name: "name", Custom: true}),
		"custom empty original": valid(protocol.ToolName{Alias: "alias", Custom: true}),
		"duplicate alias":       valid(protocol.ToolName{Alias: "alias", Namespace: "ns1", Name: "n1"}, protocol.ToolName{Alias: "alias", Namespace: "ns2", Name: "n2"}),
		"duplicate original":    valid(protocol.ToolName{Alias: "a1", Namespace: "ns", Name: "same"}, protocol.ToolName{Alias: "a2", Namespace: "ns", Name: "same"}),
		"duplicate plain original": valid(
			protocol.ToolName{Alias: "a1", Name: "same"},
			protocol.ToolName{Alias: "a2", Name: "same"},
		),
		"plain custom same original": valid(
			protocol.ToolName{Alias: "a1", Name: "same"},
			protocol.ToolName{Alias: "a2", Name: "same", Custom: true},
		),
	}
	truncated := valid(protocol.ToolName{Alias: "alias", Namespace: "ns", Name: "name"})
	invalidBlobs["truncated"] = truncated[:len(truncated)-1]
	invalidBlobs["trailing"] = append(append([]byte(nil), truncated...), 0)
	invalidBlobs["invalid alias utf8"] = valid(protocol.ToolName{Alias: "\xff", Namespace: "ns", Name: "name"})
	invalidBlobs["invalid namespace utf8"] = valid(protocol.ToolName{Alias: "alias", Namespace: "\xff", Name: "name"})
	invalidBlobs["invalid original utf8"] = valid(protocol.ToolName{Alias: "alias", Namespace: "ns", Name: "\xff"})
	for name, raw := range invalidBlobs {
		if _, err := decodeToolNameBlob(raw); err == nil {
			t.Fatalf("%s: malformed table was accepted", name)
		}
	}
	invalidMaps := map[string][]protocol.ToolName{
		"empty alias":        {{Alias: "", Namespace: "ns", Name: "name"}},
		"empty original":     {{Alias: "alias", Namespace: "ns"}},
		"duplicate alias":    {{Alias: "alias", Namespace: "ns1", Name: "n1"}, {Alias: "alias", Namespace: "ns2", Name: "n2"}},
		"duplicate original": {{Alias: "a1", Namespace: "", Name: "same"}, {Alias: "a2", Namespace: "", Name: "same"}},
		"invalid utf8":       {{Alias: "alias", Namespace: "ns", Name: "\xff"}},
	}
	for name, entries := range invalidMaps {
		if _, err := encodeToolNameBlob(protocol.NewToolNameMap(entries)); err == nil {
			t.Fatalf("%s: malformed map was encoded", name)
		}
	}
}

// TestConversationRequestReturnsPlainAliasForLongMessagesToolName covers the
// Rust producer to Go decoder direction: the v2 FFI request conversion emits a
// plain ordinary record (empty namespace, custom bit clear), and the Go
// decoder must return it as a non-custom flat alias for the original name.
func TestConversationRequestReturnsPlainAliasForLongMessagesToolName(t *testing.T) {
	longName := strings.Repeat("a", 72) + "z"
	body := []byte(`{"model":"wire","max_tokens":64,"tools":[{"name":"` + longName + `","description":"Synthetic lookup.","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"Synthetic question."}]}`)
	result, err := ConvertRequest(protocol.AnthropicMessages, protocol.OpenAIChat, body, conversationOptions(1<<20), nil)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	defer result.Release()
	if result.ToolNames == nil || result.ToolNames.Len() != 1 {
		t.Fatalf("tool names = %#v, want one entry", result.ToolNames)
	}
	entries := result.ToolNames.Entries()
	if len(entries) != 1 {
		t.Fatalf("tool name entries = %+v", entries)
	}
	entry := entries[0]
	if entry.Namespace != "" || entry.Custom || entry.Name != longName ||
		entry.Alias == longName || len(entry.Alias) != 64 {
		t.Fatalf("plain alias entry = %+v", entry)
	}
	if namespace, name, ok := result.ToolNames.Restore(entry.Alias); !ok || namespace != "" || name != longName {
		t.Fatalf("plain restore = %q/%q/%v", namespace, name, ok)
	}
	if _, _, ok := result.ToolNames.RestoreCustom(entry.Alias); ok {
		t.Fatal("plain alias restored as custom")
	}
	if !bytes.Contains(result.Body, []byte(`"name":"`+entry.Alias+`"`)) {
		t.Fatalf("converted body does not use the alias: %s", result.Body)
	}
	if bytes.Contains(result.Body, []byte(longName)) {
		t.Fatalf("converted body leaked the original long name: %s", result.Body)
	}
}
