package credentials

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"sluice/internal/platform"
)

// maxAuthFileBytes bounds the OpenCode credential file. One extra byte is read
// so an oversized file is detected instead of being silently truncated.
const maxAuthFileBytes = 1 << 20

// errIncomplete marks a first read that ended mid-JSON, which can happen while
// an atomic replacement is in flight. It is internal: callers only see a
// stable *Error.
var errIncomplete = errors.New("credential file appears incomplete")

// authReader reads a validated local credential file. It is the narrow seam
// tests inject to simulate a concurrent writer deterministically; it is not a
// general filesystem abstraction.
type authReader func(string) ([]byte, error)

// readAuthFile validates and reads the file through the platform boundary. The
// platform API opens without following a symlink, validates the opened
// descriptor and then reads from that same descriptor, so there is no
// path-check/read race.
func readAuthFile(path string) ([]byte, error) {
	return platform.ReadPrivateFile(path, maxAuthFileBytes)
}

// resolveOpenCode validates the explicitly configured file, reads it and
// returns only the selected provider's api key. A single incomplete local read
// may be retried once; other invalid input is reported without looping.
func resolveOpenCode(ctx context.Context, ref Ref, read authReader) (string, error) {
	if ref.ProviderID == "" {
		return "", credErr(CodeMissing, "credential provider id is empty")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	key, err := readSelectedKey(ref.Path, ref.ProviderID, read)
	if errors.Is(err, errIncomplete) {
		// A concurrent atomic replacement can expose one partially written
		// file. Exactly one local reread is allowed; there is no upstream retry.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		key, err = readSelectedKey(ref.Path, ref.ProviderID, read)
	}
	if err == nil {
		return key, nil
	}
	if errors.Is(err, errIncomplete) {
		return "", credErr(CodeFileInvalid, "credential file is incomplete")
	}
	return "", err
}

// readSelectedKey performs one bounded local read and selects the entry.
func readSelectedKey(path, providerID string, read authReader) (string, error) {
	raw, err := read(path)
	if err != nil {
		return "", mapSourceError(err)
	}
	if len(raw) > maxAuthFileBytes {
		return "", credErr(CodeFileInvalid, "credential file exceeds %d bytes", maxAuthFileBytes)
	}
	return selectAPIKey(raw, providerID)
}

// selectAPIKey decodes only the top-level object and the selected entry's
// type/key fields. Unselected entries, and OAuth access/refresh fields, never
// become business objects.
func selectAPIKey(raw []byte, providerID string) (string, error) {
	top, err := decodeTopObject(raw)
	if err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return "", errIncomplete
		}
		return "", credErr(CodeFileInvalid, "credential file is not a valid JSON object")
	}
	entryRaw, ok := top[providerID]
	if !ok {
		return "", credErr(CodeMissing, "selected provider is not present")
	}
	var entry struct {
		Type string `json:"type"`
		Key  string `json:"key"`
	}
	if err := json.Unmarshal(entryRaw, &entry); err != nil {
		return "", credErr(CodeFileInvalid, "selected provider entry is not valid")
	}
	if entry.Type != "api" {
		return "", credErr(CodeTypeNotSupported, "selected provider credential type is not api")
	}
	if entry.Key == "" {
		return "", credErr(CodeMissing, "selected provider has no api key")
	}
	return entry.Key, nil
}

// decodeTopObject strictly decodes exactly one JSON object and rejects any
// trailing content. A streaming decoder reports a truncated read as
// io.ErrUnexpectedEOF instead of a generic syntax error, which is what lets the
// caller distinguish a mid-write file from ordinary malformed JSON.
func decodeTopObject(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var top map[string]json.RawMessage
	if err := dec.Decode(&top); err != nil {
		return nil, err
	}
	if err := ensureDecoderEOF(dec); err != nil {
		return nil, err
	}
	return top, nil
}

// ensureDecoderEOF reports whether dec has consumed exactly one complete JSON
// value. It is shared by the OpenCode entry reader and the accounts reader so
// both reject trailing content identically.
func ensureDecoderEOF(dec *json.Decoder) error {
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("trailing data after JSON value")
		}
		return err
	}
	return nil
}
