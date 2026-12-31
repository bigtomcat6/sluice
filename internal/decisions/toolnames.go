package decisions

import (
	"encoding/binary"
	"errors"
	"unicode/utf8"

	"sluice/internal/protocol"
)

// The namespace-tool alias table is one additive fixed little-endian record
// shared by the conversation request and response encode exports. It is never
// part of the decision ABI, the conversation request schema or the response
// event envelope.
//
// Layout: one uint32 entry count, then for each entry a uint32 length and its
// UTF-8 bytes for alias, namespace and original name. The high bit of the alias
// length is the custom-tool flag (0 = ordinary, 1 = Responses custom tool); the
// remaining bits are the alias byte length. Every other length word keeps the
// high bit clear. Every entry uses the same three length-prefixed strings as
// the legacy format, so a namespaced-function table keeps its former bytes. An
// ordinary entry with a non-empty namespace is a namespaced function alias; an
// ordinary entry with an empty namespace is a plain flat alias for a name that
// had no namespace. A custom top-level tool carries an empty namespace; a
// namespace custom child carries its namespace. Older Rust and Go decoders
// rejected the plain ordinary record. A mixed-version Core rejects it until
// both the linked Rust static library and the Go Core are rebuilt from the
// same source; the C layout, symbols and ABI version do not change.
const (
	// ToolNamesMaxBytes bounds the complete alias table.
	ToolNamesMaxBytes = 1 << 20
	// ToolNamesMaxEntries is the exact entry-count ceiling.
	ToolNamesMaxEntries = 65536
	toolNamesCustomFlag = uint32(1 << 31)
)

// ErrInvalidToolNames reports a malformed or duplicate alias table. It is a
// local boundary failure, never an upstream outcome.
var ErrInvalidToolNames = errors.New("tool name alias table is invalid")

func decodeToolNameBlob(raw []byte) (*protocol.ToolNameMap, error) {
	if len(raw) < 4 || len(raw) > ToolNamesMaxBytes {
		return nil, ErrInvalidToolNames
	}
	count := int(binary.LittleEndian.Uint32(raw))
	if count > ToolNamesMaxEntries {
		return nil, ErrInvalidToolNames
	}
	entries := make([]protocol.ToolName, 0, count)
	seenAliases := make(map[string]struct{}, count)
	seenOriginals := make(map[[2]string]struct{}, count)
	cursor := 4
	readLength := func() (uint32, bool) {
		if cursor+4 > len(raw) {
			return 0, false
		}
		length := binary.LittleEndian.Uint32(raw[cursor:])
		cursor += 4
		return length, true
	}
	readString := func(length uint32) (string, bool) {
		if length&toolNamesCustomFlag != 0 || int64(cursor)+int64(length) > int64(len(raw)) {
			return "", false
		}
		value := string(raw[cursor : cursor+int(length)])
		cursor += int(length)
		if !utf8.ValidString(value) {
			return "", false
		}
		return value, true
	}
	for i := 0; i < count; i++ {
		aliasLength, ok := readLength()
		if !ok {
			return nil, ErrInvalidToolNames
		}
		custom := aliasLength&toolNamesCustomFlag != 0
		alias, ok := readString(aliasLength &^ toolNamesCustomFlag)
		if !ok {
			return nil, ErrInvalidToolNames
		}
		namespaceLength, ok := readLength()
		if !ok {
			return nil, ErrInvalidToolNames
		}
		namespace, ok := readString(namespaceLength)
		if !ok {
			return nil, ErrInvalidToolNames
		}
		nameLength, ok := readLength()
		if !ok {
			return nil, ErrInvalidToolNames
		}
		name, ok := readString(nameLength)
		if !ok {
			return nil, ErrInvalidToolNames
		}
		if alias == "" || name == "" {
			return nil, ErrInvalidToolNames
		}
		if _, duplicate := seenAliases[alias]; duplicate {
			return nil, ErrInvalidToolNames
		}
		original := [2]string{namespace, name}
		if _, duplicate := seenOriginals[original]; duplicate {
			return nil, ErrInvalidToolNames
		}
		seenAliases[alias] = struct{}{}
		seenOriginals[original] = struct{}{}
		entries = append(entries, protocol.ToolName{Alias: alias, Namespace: namespace, Name: name, Custom: custom})
	}
	if cursor != len(raw) {
		return nil, ErrInvalidToolNames
	}
	return protocol.NewToolNameMap(entries), nil
}

func encodeToolNameBlob(names *protocol.ToolNameMap) ([]byte, error) {
	entries := names.Entries()
	if len(entries) > ToolNamesMaxEntries {
		return nil, ErrInvalidToolNames
	}
	raw := make([]byte, 4, 4+len(entries)*24)
	binary.LittleEndian.PutUint32(raw, uint32(len(entries)))
	appendString := func(value string) error {
		if len(value) > int(toolNamesCustomFlag-1) || !utf8.ValidString(value) {
			return ErrInvalidToolNames
		}
		var length [4]byte
		binary.LittleEndian.PutUint32(length[:], uint32(len(value)))
		raw = append(raw, length[:]...)
		raw = append(raw, value...)
		return nil
	}
	seenAliases := make(map[string]struct{}, len(entries))
	seenOriginals := make(map[[2]string]struct{}, len(entries))
	for _, entry := range entries {
		if entry.Alias == "" || entry.Name == "" {
			return nil, ErrInvalidToolNames
		}
		if _, duplicate := seenAliases[entry.Alias]; duplicate {
			return nil, ErrInvalidToolNames
		}
		original := [2]string{entry.Namespace, entry.Name}
		if _, duplicate := seenOriginals[original]; duplicate {
			return nil, ErrInvalidToolNames
		}
		seenAliases[entry.Alias] = struct{}{}
		seenOriginals[original] = struct{}{}
		if len(entry.Alias) > int(toolNamesCustomFlag-1) || !utf8.ValidString(entry.Alias) {
			return nil, ErrInvalidToolNames
		}
		aliasLength := uint32(len(entry.Alias))
		if entry.Custom {
			aliasLength |= toolNamesCustomFlag
		}
		var length [4]byte
		binary.LittleEndian.PutUint32(length[:], aliasLength)
		raw = append(raw, length[:]...)
		raw = append(raw, entry.Alias...)
		if err := appendString(entry.Namespace); err != nil {
			return nil, err
		}
		if err := appendString(entry.Name); err != nil {
			return nil, err
		}
		if len(raw) > ToolNamesMaxBytes {
			return nil, ErrInvalidToolNames
		}
	}
	return raw, nil
}
