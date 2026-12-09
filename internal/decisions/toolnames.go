package decisions

import (
	"encoding/binary"
	"errors"

	"sluice/internal/protocol"
)

// The namespace-tool alias table is one additive fixed little-endian record
// shared by the conversation request and response encode exports. It is never
// part of the decision ABI, the conversation request schema or the response
// event envelope.
//
// Layout: one uint32 entry count, then for each entry a uint32 length and its
// UTF-8 bytes for alias, namespace and original name. The high bit of the alias
// length is the custom-tool flag (0 = function, 1 = Responses custom tool); the
// remaining bits are the alias byte length. Every other length word keeps the
// high bit clear. A custom-free table is byte-identical to the legacy format
// because it carries no extra word. A custom top-level tool has an empty
// namespace; a namespace custom child carries its namespace.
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
		if !custom && namespace == "" {
			return nil, ErrInvalidToolNames
		}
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
		if len(value) > int(toolNamesCustomFlag-1) {
			return ErrInvalidToolNames
		}
		var length [4]byte
		binary.LittleEndian.PutUint32(length[:], uint32(len(value)))
		raw = append(raw, length[:]...)
		raw = append(raw, value...)
		return nil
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
