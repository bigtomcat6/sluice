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
// UTF-8 bytes for alias, namespace and original name. The count is explicit so
// no caller infers it from trailing bytes.
const (
	// ToolNamesMaxBytes bounds the complete alias table.
	ToolNamesMaxBytes = 1 << 20
	// ToolNamesMaxEntries is the exact entry-count ceiling.
	ToolNamesMaxEntries = 65536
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
	readString := func() (string, bool) {
		if cursor+4 > len(raw) {
			return "", false
		}
		length := int(binary.LittleEndian.Uint32(raw[cursor:]))
		cursor += 4
		if length < 0 || cursor+length > len(raw) {
			return "", false
		}
		value := string(raw[cursor : cursor+length])
		cursor += length
		return value, true
	}
	for i := 0; i < count; i++ {
		alias, ok := readString()
		if !ok {
			return nil, ErrInvalidToolNames
		}
		namespace, ok := readString()
		if !ok {
			return nil, ErrInvalidToolNames
		}
		name, ok := readString()
		if !ok {
			return nil, ErrInvalidToolNames
		}
		entries = append(entries, protocol.ToolName{Alias: alias, Namespace: namespace, Name: name})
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
		if len(raw) > ToolNamesMaxBytes {
			return nil, ErrInvalidToolNames
		}
	}
	return raw, nil
}
