package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
	"sluice/internal/store"
)

// failureGuardKey carries the per-request failure-message guard. It is absent
// on direct internal dispatch calls that did not pass through the HTTP edge.
type failureGuardKey struct{}

// failureMessageGuard decides whether one decoded upstream error message may
// become the detail-only recent-failure observation. It is built per logical
// request and fails closed: a request body that cannot be fully inspected,
// a credential echo that survives removal, or any request-text echo rejects
// the whole message. It never changes a relay, retry, health or client
// response. It holds no copy of the request body and never copies one into
// the failure cache.
type failureMessageGuard struct {
	protocol protocol.ID
	body     []byte
	// secrets are the known client/upstream credentials seen by this logical
	// request. Each attempt's actual key is added before its response is
	// observed, so a retry that switched credentials is covered too.
	secrets          map[string]bool
	unsafeCredential bool
	pending          []pendingUpstreamFailure
	pendingBytes     int
}

const maxPendingUpstreamFailureBytes = 4 * (64 << 10)

type pendingUpstreamFailure struct {
	requestID string
	attempt   int64
	message   string
}

func newFailureMessageGuard(id protocol.ID, body []byte) *failureMessageGuard {
	if id == "" {
		id = protocol.OpenAIChat
	}
	return &failureMessageGuard{protocol: id, body: body, secrets: map[string]bool{}}
}

func withFailureMessageGuard(ctx context.Context, id protocol.ID, body []byte) context.Context {
	return context.WithValue(ctx, failureGuardKey{}, newFailureMessageGuard(id, body))
}

func failureMessageGuardFromContext(ctx context.Context) *failureMessageGuard {
	g, _ := ctx.Value(failureGuardKey{}).(*failureMessageGuard)
	return g
}

// addSecret records one known credential value. Escaped variants are produced
// at use time, so a later retry key is covered as soon as it is observed.
func (g *failureMessageGuard) addSecret(value string) {
	if g == nil || value == "" {
		return
	}
	if len(value) > 8192 {
		g.unsafeCredential = true
		return
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e {
			g.unsafeCredential = true
			return
		}
	}
	g.secrets[value] = true
}

// sanitize returns the bounded, credential-free message, and false when the
// message must not be collected at all. The order is fixed: fully decode the
// request, remove the known credentials and their escaped forms (dropping the
// whole message when an unrecognized escape form survives), reject any
// request-text echo, then strip controls and bound the UTF-8 text.
func (g *failureMessageGuard) sanitize(message string) (store.UpstreamFailure, bool) {
	if g == nil || len(message) == 0 || len(message) > 64<<10 || !utf8.ValidString(message) {
		return store.UpstreamFailure{}, false
	}
	if g.unsafeCredential || !g.inspectable() {
		return store.UpstreamFailure{}, false
	}
	message = g.redact(message)
	if !g.safeFailureText(message) {
		return store.UpstreamFailure{}, false
	}
	failure, ok := boundFailureMessage(message)
	if !ok || failure.Message != message && !g.safeFailureText(failure.Message) {
		return store.UpstreamFailure{}, false
	}
	return failure, true
}

// Scan a decoded projection, not just a list of exact spellings. Mixed JSON/URL
// escapes and control removal can recreate a credential or request-text echo.
func (g *failureMessageGuard) safeFailureText(message string) bool {
	for round := 0; round < 8; round++ {
		// Check every layer: a credential can itself contain escape syntax.
		for secret := range g.secrets {
			if strings.Contains(message, secret) {
				return false
			}
		}
		if g.echoesRequest(message) {
			return false
		}
		normalized, ok := normalizeFailureText(message)
		if !ok {
			return false
		}
		if normalized == message {
			return true
		}
		message = normalized
	}
	return false
}

// Normalization is only a safety projection; it never rewrites the displayed
// error. Ambiguous/malformed or deeply layered escapes fail closed.
func normalizeFailureText(message string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(message); {
		switch message[i] {
		case '%':
			if i+3 > len(message) {
				return "", false
			}
			n, err := strconv.ParseUint(message[i+1:i+3], 16, 8)
			if err != nil {
				return "", false
			}
			b.WriteByte(byte(n))
			i += 3
		case '\\':
			if i+1 < len(message) && message[i+1] == '/' {
				b.WriteByte('/')
				i += 2
				continue
			}
			r, _, tail, err := strconv.UnquoteChar(message[i:], '"')
			if err != nil {
				return "", false
			}
			b.WriteRune(r)
			i = len(message) - len(tail)
		default:
			r, size := utf8.DecodeRuneInString(message[i:])
			if !unicode.IsControl(r) {
				b.WriteRune(r)
			}
			i += size
		}
	}
	next := b.String()
	return next, utf8.ValidString(next)
}

// inspectable proves the complete request body can be decoded under the same
// strict limits as admission before any of its values are compared.
func (g *failureMessageGuard) inspectable() bool {
	if len(g.body) == 0 || len(g.body) > jsonstrict.MaxBytes || !jsonstrict.ValidUnicode(g.body) {
		return false
	}
	return jsonstrict.CheckNoDuplicateKeys(g.body) == nil
}

// redact removes every known credential and its JSON/URL-escaped forms.
// Longer variants run first so a partial escape cannot leave the remainder.
// The caller rechecks the result for echoes; this is not a rewrite-proof
// guarantee.
func (g *failureMessageGuard) redact(message string) string {
	var variants []string
	for secret := range g.secrets {
		variants = append(variants, credentialVariants(secret)...)
	}
	sort.Slice(variants, func(i, j int) bool { return len(variants[i]) > len(variants[j]) })
	for _, variant := range variants {
		if variant != "" {
			message = strings.ReplaceAll(message, variant, "[redacted]")
		}
	}
	return message
}

func credentialVariants(secret string) []string {
	out := []string{secret}
	if quoted, err := json.Marshal(secret); err == nil {
		out = append(out, string(quoted[1:len(quoted)-1]))
	}
	if quoted := strconv.Quote(secret); len(quoted) >= 2 {
		out = append(out, quoted[1:len(quoted)-1])
	}
	out = append(out, url.QueryEscape(secret), url.PathEscape(secret), slashEscapedJSON(secret), percentEscapedLower(secret))
	return out
}

func slashEscapedJSON(secret string) string {
	if !strings.Contains(secret, "/") {
		return secret
	}
	return strings.ReplaceAll(secret, "/", `\/`)
}

func percentEscapedLower(secret string) string {
	var b strings.Builder
	b.Grow(len(secret) * 3)
	const hex = "0123456789abcdef"
	for i := 0; i < len(secret); i++ {
		c := secret[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&0x0f])
	}
	return b.String()
}

// echoesRequest reports whether the message contains any request-text echo:
// a complete short value, or any 8-Unicode-character window of a longer one.
// The request body is streamed as tokens; no request text is retained.
func (g *failureMessageGuard) echoesRequest(message string) bool {
	windows := make(map[uint64][]echoWindow)
	eachRuneWindow(message, echoWindowRunes, func(hash uint64, start, end int) {
		windows[hash] = append(windows[hash], echoWindow{start: start, end: end})
	})
	hit := false
	check := func(value string) bool {
		if hit || value == "" {
			return !hit
		}
		if utf8.RuneCountInString(value) < echoWindowRunes {
			if strings.Contains(message, value) {
				hit = true
			}
			return !hit
		}
		eachRuneWindow(value, echoWindowRunes, func(hash uint64, start, end int) {
			if hit {
				return
			}
			for _, window := range windows[hash] {
				// The rolling hash only buckets candidates; the decision is the
				// exact byte comparison so a hash collision cannot hide an echo.
				if message[window.start:window.end] == value[start:end] {
					hit = true
					return
				}
			}
		})
		return !hit
	}
	if !walkRequestStrings(g.body, check) {
		// The strict check above proved the body decodable, so a truncated
		// walk is a local inconsistency and the whole message is rejected.
		return true
	}
	return hit
}

// walkRequestStrings streams every string value and every non-protocol key
// name through check. It never accumulates body text. A decode failure or a
// depth beyond the shared limit returns false.
func walkRequestStrings(body []byte, check func(string) bool) bool {
	return walkRequestJSON(body, check, 1, false)
}

func walkRequestJSON(body []byte, check func(string) bool, depth int, argumentOwned bool) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var walk func(depth int, argumentOwned, serialized bool) bool
	walk = func(depth int, argumentOwned, serialized bool) bool {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		switch value := token.(type) {
		case json.Delim:
			switch value {
			case '{':
				if depth > jsonstrict.MaxDepth {
					return false
				}
				for decoder.More() {
					keyToken, err := decoder.Token()
					if err != nil {
						return false
					}
					key, ok := keyToken.(string)
					if !ok {
						return false
					}
					if (argumentOwned || !protocolKeyNames[key]) && !check(key) {
						return false
					}
					// Tool arguments own every nested key, even a name that is
					// protocol vocabulary elsewhere. Top-level Responses input
					// remains a protocol container rather than a tool argument.
					args := key == "arguments" || key == "args" || key == "input" && depth > 1
					if !walk(depth+1, argumentOwned || args, !argumentOwned && key == "arguments") {
						return false
					}
				}
				_, err = decoder.Token()
				return err == nil
			case '[':
				if depth > jsonstrict.MaxDepth {
					return false
				}
				for decoder.More() {
					if !walk(depth+1, argumentOwned, false) {
						return false
					}
				}
				_, err = decoder.Token()
				return err == nil
			}
			return false
		case string:
			if !check(value) {
				return false
			}
			if serialized {
				raw := []byte(value)
				if !jsonstrict.ValidUnicode(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
					return false
				}
				return walkRequestJSON(raw, check, depth, true)
			}
			return true
		default:
			return true
		}
	}
	if !walk(depth, argumentOwned, false) {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}

// protocolKeyNames is the union of the five frozen protocols' body vocabulary.
// A key outside it is request-owned text and is protected like a value.
var protocolKeyNames = map[string]bool{
	"allowedFunctionNames": true, "annotations": true, "args": true, "arguments": true,
	"background": true, "blockReason": true, "call_id": true, "candidateCount": true,
	"candidates": true, "choices": true, "citationMetadata": true, "content": true,
	"contents": true, "data": true, "description": true, "disable_parallel_tool_use": true,
	"done": true, "done_reason": true, "effort": true, "encrypted_content": true,
	"error": true, "finishReason": true, "finish_reason": true, "format": true,
	"frequency_penalty": true, "function": true, "functionCall": true,
	"functionCallingConfig": true, "functionResponse": true, "generationConfig": true,
	"groundingMetadata": true, "id": true, "images": true, "include": true,
	"include_usage": true, "incomplete_details": true, "input": true, "instructions": true,
	"is_error": true, "item_reference": true, "json_schema": true,
	"maxOutputTokens": true, "max_output_tokens": true, "max_completion_tokens": true,
	"max_tokens": true, "message": true, "messages": true, "mode": true, "model": true,
	"modelVersion": true, "n": true, "name": true, "num_predict": true, "object": true,
	"options": true, "output": true, "parallel_tool_calls": true, "parameters": true,
	"parametersJsonSchema": true, "parts": true, "presence_penalty": true,
	"promptFeedback": true, "reason": true, "reasoning": true, "reasoning_content": true,
	"reasoning_details": true, "reasoning_effort": true, "refusal": true, "response": true,
	"responseId": true, "responseJsonSchema": true, "responseMimeType": true,
	"responseModalities": true, "responseSchema": true, "response_format": true, "role": true,
	"safetySettings": true, "schema": true, "seed": true, "signature": true, "status": true,
	"stop": true, "stopSequences": true, "stop_reason": true, "stop_sequence": true,
	"stop_sequences": true, "store": true, "stream": true, "stream_options": true,
	"strict": true, "system": true, "systemInstruction": true, "temperature": true,
	"text": true, "think": true, "thinking": true, "thinkingBudget": true,
	"thinkingConfig": true, "thinkingLevel": true, "thought": true, "thoughtSignature": true,
	"top_k": true, "top_p": true, "tool_call_id": true, "tool_calls": true, "tool_choice": true,
	"tool_name": true, "tool_use_id": true, "tools": true, "type": true,
}

const echoWindowRunes = 8

type echoWindow struct{ start, end int }

// eachRuneWindow calls fn for every complete rune window of n runes. Both
// inputs are valid UTF-8 by construction; only rolling hashes leave the loop.
func eachRuneWindow(s string, n int, fn func(hash uint64, start, end int)) {
	if n <= 0 {
		return
	}
	const base = uint64(1099511628211)
	pow := uint64(1)
	for i := 1; i < n; i++ {
		pow *= base
	}
	var runes [echoWindowRunes]rune
	var starts [echoWindowRunes]int
	count := 0
	hash := uint64(0)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			return
		}
		start := i
		i += size
		if count < n {
			hash = hash*base + uint64(r)
			runes[count], starts[count] = r, start
			count++
			if count == n {
				fn(hash, starts[0], i)
			}
			continue
		}
		outRune := runes[0]
		copy(runes[:], runes[1:])
		copy(starts[:], starts[1:])
		runes[n-1], starts[n-1] = r, start
		hash = (hash-uint64(outRune)*pow)*base + uint64(r)
		fn(hash, starts[0], i)
	}
}

// boundFailureMessage applies the final detail bound with the shared
// client-message rules: valid UTF-8, no control characters, at most 2,048
// bytes without splitting a rune.
func boundFailureMessage(message string) (store.UpstreamFailure, bool) {
	message = strings.ToValidUTF8(message, "\uFFFD")
	var b strings.Builder
	b.Grow(len(message))
	for _, r := range message {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	message = b.String()
	if message == "" {
		return store.UpstreamFailure{}, false
	}
	if len(message) > store.MaxUpstreamFailureMessageBytes {
		end := store.MaxUpstreamFailureMessageBytes
		for end > 0 && !utf8.RuneStart(message[end]) {
			end--
		}
		return store.UpstreamFailure{Message: strings.Clone(message[:end]), Truncated: true}, true
	}
	return store.UpstreamFailure{Message: message}, true
}
