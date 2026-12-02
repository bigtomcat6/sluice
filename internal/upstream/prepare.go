package upstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

type PreparedRequest struct {
	URL            string
	Header         http.Header
	Body           []byte
	ExpectedStream bool
	ReasoningField string
	// VibeAttribution reports that Body contains the four metadata values
	// Sluice generated for a Mistral Vibe key. Privacy uses this provenance to
	// skip only those generated protocol values; client and configured
	// metadata are not covered.
	VibeAttribution bool
}

const (
	CodeInvalidTarget           = "invalid_target"
	CodeMissingCredential       = "missing_credential"
	CodeMissingSession          = "missing_session"
	CodeInvalidBody             = "invalid_body"
	CodeTooLarge                = "body_too_large"
	CodeReasoningFieldCollision = "reasoning_field_collision"
)

type Error struct{ Code, Detail string }

func (e *Error) Error() string { return e.Code + ": " + e.Detail }
func errf(code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// parseObject rejects duplicate keys, trailing values and non-object roots.
func parseObject(body json.RawMessage) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	token, err := dec.Token()
	if err != nil {
		return nil, errf(CodeInvalidBody, "chat body is not valid JSON")
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return nil, errf(CodeInvalidBody, "chat body must be a JSON object")
	}
	top := make(map[string]json.RawMessage)
	for dec.More() {
		keyToken, err := dec.Token()
		if err != nil {
			return nil, errf(CodeInvalidBody, "chat body is not valid JSON")
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, errf(CodeInvalidBody, "chat body has a non-string key")
		}
		if _, duplicate := top[key]; duplicate {
			return nil, errf(CodeInvalidBody, "chat body repeats a top-level field")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, errf(CodeInvalidBody, "chat body is not valid JSON")
		}
		top[key] = value
	}
	if _, err := dec.Token(); err != nil {
		return nil, errf(CodeInvalidBody, "chat body is not valid JSON")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errf(CodeInvalidBody, "chat body must contain a single JSON value")
	}
	return top, nil
}

func roleOf(message map[string]json.RawMessage) string { return rawString(message["role"]) }
func rawString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return value
}
func optionalBool(raw json.RawMessage) (bool, error) {
	if len(raw) == 0 || isNull(raw) {
		return false, nil
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, errf(CodeInvalidBody, "stream must be a boolean")
	}
	return value, nil
}
func mustJSONString(value string) json.RawMessage { blob, _ := json.Marshal(value); return blob }
func isNull(raw json.RawMessage) bool             { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }
