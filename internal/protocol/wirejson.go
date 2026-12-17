package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"sort"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
)

// Resource bounds mirror config/config.go and gateway/limits.go so a converted
// exchange can never exceed what the native path admits. They are duplicated
// here to keep protocol a leaf package: the configuration stack imports
// protocol.ID and must not be imported back. The cross-stream frame override is
// the one exception: it exists only on the explicit image-capable route and is
// never a default constructor or legacy/raw-path bound.
const (
	maxRequestBytes  = 8 << 20
	maxResponseBytes = 32 << 20
	// maxFrameBytes bounds one SSE event or NDJSON line for every ordinary
	// constructor. It stays at the legacy 1 MiB so unrelated protocols and
	// legacy/raw paths keep their previous resource bound.
	maxFrameBytes = 1 << 20
	// maxCrossStreamFrameBytes is the one larger frame bound, enabled only by
	// NewDecoderForTarget/NewEncoderForTarget for the exact Chat-to-Responses
	// and Chat-to-Messages image routes. One 5 MiB assistant image is about
	// 7 MiB of base64 in a single data line and must fit that route's raw
	// framing, Chat JSON validation and Responses output frame.
	maxCrossStreamFrameBytes = 16 << 20
	// maxAccumulatedBytes bounds what a stream encoder may hold to rebuild a
	// whole object (a Responses final response, a buffered tool argument).
	maxAccumulatedBytes = 32 << 20
)

// checkDocument applies the strict structural boundary to one whole JSON
// document: size, UTF-8, escaped Unicode, duplicate keys at any depth, depth
// and trailing data.
func checkDocument(raw []byte, limit int64) error {
	if int64(len(raw)) > limit {
		return errorf(CodeTooLarge, "body exceeds the size limit")
	}
	if err := checkUnicode(raw); err != nil {
		return err
	}
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		if errors.Is(err, jsonstrict.ErrDuplicateKey) {
			return errorf(CodeInvalidJSON, "body repeats an object key")
		}
		return errorf(CodeInvalidJSON, "body fails strict JSON validation")
	}
	return nil
}

// checkUnicode is the encoding half of the strict document boundary: bytes
// must be valid UTF-8 and every escaped UTF-16 unit must pair. A validator that
// already proved size and duplicate keys still runs it before it may hand the
// exact bytes to a snapshot, so the snapshot never stands in for an unproven
// document.
func checkUnicode(raw []byte) error {
	if !utf8.Valid(raw) || !jsonstrict.ValidUnicode(raw) {
		return errorf(CodeInvalidJSON, "body is not valid UTF-8")
	}
	return nil
}

// CheckDocumentWithin applies the complete strict document boundary to bytes a
// validator has not proven at this bound: size, UTF-8 and paired escapes,
// duplicate keys at every depth, and the fixed structural budgets. It is the
// exported form of the scan NewRequestSnapshot performs, for a caller that
// already decoded the top-level object and must not decode it again.
func CheckDocumentWithin(body []byte, limit int64) error {
	if limit <= 0 {
		limit = maxRequestBytes
	}
	return checkDocument(body, limit)
}

// object is one decoded JSON object whose values stay raw until a codec asks
// for them with an explicit type. A JSON null is treated as absent by get.
type object map[string]json.RawMessage

func isNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func firstByte(raw json.RawMessage) byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0
	}
	return trimmed[0]
}

func decodeObject(raw json.RawMessage, what string) (object, error) {
	if firstByte(raw) != '{' {
		return nil, invalidf("%s must be an object", what)
	}
	var o object
	if err := json.Unmarshal(raw, &o); err != nil {
		return nil, invalidf("%s must be an object", what)
	}
	return o, nil
}

func decodeArray(raw json.RawMessage, what string) ([]json.RawMessage, error) {
	if firstByte(raw) != '[' {
		return nil, invalidf("%s must be an array", what)
	}
	var a []json.RawMessage
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, invalidf("%s must be an array", what)
	}
	return a, nil
}

// decodeArrayCount counts the entries of an array from a document already
// validated by checkDocument. Each top-level comma proves another entry exists,
// so the scan can stop at the limit without buffering whitespace or entries.
func decodeArrayCount(raw json.RawMessage, max int, what string) (int, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '[' || raw[len(raw)-1] != ']' {
		return 0, invalidf("%s must be an array", what)
	}
	entries := bytes.TrimLeft(raw[1:len(raw)-1], " \t\n\r")
	if len(entries) == 0 || max < 1 {
		return 0, invalidf("%s must contain between 1 and %d entries", what, max)
	}

	count, depth := 1, 0
	inString := false
	for i := 0; i < len(entries); i++ {
		b := entries[i]
		if inString {
			switch b {
			case '\\':
				i++
			case '"':
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		case ',':
			if depth == 0 {
				count++
				if count > max {
					return 0, invalidf("%s must contain between 1 and %d entries", what, max)
				}
			}
		}
	}
	return count, nil
}

func decodeString(raw json.RawMessage, what string) (string, error) {
	if firstByte(raw) != '"' {
		return "", invalidf("%s must be a string", what)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", invalidf("%s must be a string", what)
	}
	return s, nil
}

func decodeBool(raw json.RawMessage, what string) (bool, error) {
	switch string(bytes.TrimSpace(raw)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, invalidf("%s must be a boolean", what)
}

func isNumberToken(raw json.RawMessage) bool {
	b := firstByte(raw)
	return b == '-' || (b >= '0' && b <= '9')
}

// decodeInt accepts only an integral JSON number token; strings, fractions and
// exponents are rejected rather than coerced.
func decodeInt(raw json.RawMessage, what string) (int64, error) {
	if !isNumberToken(raw) {
		return 0, invalidf("%s must be an integer", what)
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, invalidf("%s must be an integer", what)
	}
	return v, nil
}

// decodeNumber keeps a JSON number's original text so it is never routed
// through float64 on its way to another protocol.
func decodeNumber(raw json.RawMessage, what string) (json.Number, error) {
	if !isNumberToken(raw) {
		return "", invalidf("%s must be a number", what)
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return "", invalidf("%s must be a number", what)
	}
	return n, nil
}

// get returns a present, non-null member.
func (o object) get(key string) (json.RawMessage, bool) {
	raw, ok := o[key]
	if !ok || isNull(raw) {
		return nil, false
	}
	return raw, true
}

// has reports whether a key is present, including when its value is null.
func (o object) has(key string) bool {
	_, ok := o[key]
	return ok
}

func (o object) str(key, what string) (string, error) {
	raw, ok := o.get(key)
	if !ok {
		return "", nil
	}
	return decodeString(raw, what)
}

func (o object) requiredStr(key, what string) (string, error) {
	raw, ok := o.get(key)
	if !ok {
		return "", invalidf("%s is required", what)
	}
	return decodeString(raw, what)
}

func (o object) optInt(key, what string) (*int64, error) {
	raw, ok := o.get(key)
	if !ok {
		return nil, nil
	}
	v, err := decodeInt(raw, what)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (o object) optBool(key, what string) (*bool, error) {
	raw, ok := o.get(key)
	if !ok {
		return nil, nil
	}
	v, err := decodeBool(raw, what)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// optStrictBool keeps an explicit JSON null invalid instead of treating it as
// an absent optional member.
func (o object) optStrictBool(key, what string) (*bool, error) {
	raw, ok := o[key]
	if !ok {
		return nil, nil
	}
	if isNull(raw) {
		return nil, invalidf("%s must be a boolean", what)
	}
	v, err := decodeBool(raw, what)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (o object) optNumber(key, what string) (json.Number, error) {
	raw, ok := o.get(key)
	if !ok {
		return "", nil
	}
	return decodeNumber(raw, what)
}

// fields tracks which members of a top-level object a codec consumed, so the
// remainder can be rejected instead of disappearing silently.
type fields struct {
	o    object
	used map[string]bool
}

func newFields(o object) *fields { return &fields{o: o, used: make(map[string]bool, len(o))} }

func (f *fields) take(key string) (json.RawMessage, bool) {
	f.used[key] = true
	return f.o.get(key)
}

// takePresent is take without treating null as absent. It is used for fields
// whose explicit null is a different, unsupported value.
func (f *fields) takePresent(key string) (json.RawMessage, bool) {
	f.used[key] = true
	raw, ok := f.o[key]
	return raw, ok
}

// rest returns the unconsumed keys in sorted order for deterministic reports.
func (f *fields) rest() []string {
	var keys []string
	for key := range f.o {
		if !f.used[key] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// restOf lists an object's keys minus the known ones, sorted.
func restOf(o object, known ...string) []string {
	knownSet := set(known...)
	var keys []string
	for key := range o {
		if !knownSet[key] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// knownRequestFields is the fixed table a field-shaped refusal may name. A key
// outside it is reported as an unknown field, so a client-chosen extension key
// never reaches a message or log.
var knownRequestFields = set(
	"model", "stream", "messages", "input", "instructions", "system", "contents",
	"max_tokens", "max_completion_tokens", "max_output_tokens",
	"temperature", "top_p", "top_k", "seed", "stop",
	"presence_penalty", "frequency_penalty", "n",
	"tools", "tool_choice", "parallel_tool_calls",
	"response_format", "text", "reasoning", "reasoning_effort",
	"verbosity", "textVerbosity", "prompt_cache_key", "safety_identifier", "user", "metadata",
	"service_tier", "store", "include", "client_metadata",
	"previous_response_id", "conversation", "prompt", "background",
	"item_reference", "stream_options",
)

// unsupportedRestf rejects the first unconsumed member. A member in the known
// table is named; anything else stays an unknown field with no echo.
func unsupportedRestf(f *fields, what string) *Error {
	for _, key := range f.rest() {
		if knownRequestFields[key] {
			return unsupportedFieldf(key, "%s contains an unsupported field: %s", what, key)
		}
	}
	return &Error{Code: CodeUnsupported, Detail: what + " contains an unknown field", UnsupportedField: true}
}

// takeString consumes one optional string member.
func takeString(f *fields, key string) (*string, error) {
	raw, ok := f.take(key)
	if !ok {
		return nil, nil
	}
	value, err := decodeString(raw, key)
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// takeStrictBool consumes one optional boolean member and keeps null invalid.
func takeStrictBool(f *fields, key string) (*bool, error) {
	raw, ok := f.takePresent(key)
	if !ok {
		return nil, nil
	}
	if isNull(raw) {
		return nil, invalidf("%s must be a boolean", key)
	}
	value, err := decodeBool(raw, key)
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// takeObject consumes one optional object member and keeps its exact bytes for
// a same-name copy to another OpenAI protocol.
func takeObject(f *fields, key string) (json.RawMessage, error) {
	raw, ok := f.take(key)
	if !ok {
		return nil, nil
	}
	if firstByte(raw) != '{' {
		return nil, invalidf("%s must be an object", key)
	}
	if err := checkDocument(raw, maxRequestBytes); err != nil {
		return nil, err
	}
	return append(json.RawMessage(nil), raw...), nil
}

// requestHasHints reports whether a request carries guidance a non-OpenAI
// target has no member for.
func requestHasHints(req *Request) bool {
	return req.Verbosity != nil || req.PromptCacheKey != nil || req.SafetyIdentifier != nil ||
		req.User != nil || req.Metadata != nil || req.ServiceTier != nil ||
		req.Store != nil || req.IncludeEncrypted || req.ClientMetadata != nil || req.ReasoningSummary != nil
}

// dropHints records the one loss label for every hint a target cannot carry.
func (l *losses) dropHints(req *Request) {
	if requestHasHints(req) {
		l.note(LossHintField)
	}
}

// marshal encodes without HTML escaping so converted text keeps its bytes.
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, errorf(CodeInvalidBody, "converted body could not be encoded")
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// ordered is a JSON object that keeps insertion order, so converted bodies
// read like the target protocol's own documentation (model first, and so on).
type ordered struct {
	keys []string
	vals []any
}

func obj() *ordered { return &ordered{} }

func (o *ordered) set(key string, value any) *ordered {
	for i, k := range o.keys {
		if k == key {
			o.vals[i] = value
			return o
		}
	}
	o.keys = append(o.keys, key)
	o.vals = append(o.vals, value)
	return o
}

// value returns an already-set member, or nil when it is absent.
func (o *ordered) value(key string) any {
	for i, k := range o.keys {
		if k == key {
			return o.vals[i]
		}
	}
	return nil
}

func (o *ordered) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, key := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := marshal(key)
		if err != nil {
			return nil, err
		}
		v, err := marshal(o.vals[i])
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// validJSONObject reports whether raw is one complete JSON object.
func validJSONObject(raw []byte) bool {
	return firstByte(raw) == '{' && json.Valid(raw)
}
