package compatibility

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/app"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

// All compatibility fixtures are synthetic. These names and values are never
// read from a real user home, credential file, or provider environment.
const (
	compatModel         = "chat"
	compatWireModel     = "compat-wire-model"
	compatDataToken     = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"
	compatControlToken  = "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXpBQkNERUY"
	compatHMACKey       = "compat-hmac-key-0123456789abcdef"
	compatSession       = "compat-synthetic-session"
	compatUpstreamEnv   = "COMPAT_UPSTREAM_KEY"
	compatUpstreamKey   = "compat-synthetic-upstream-key"
	compatDataPath      = "/v1/chat/completions"
	compatStartupWait   = 5 * time.Second
	compatShutdownWait  = 8 * time.Second
	compatRequestWait   = 15 * time.Second
	compatStartupMarker = "sluice serving"
)

const (
	categorySupportedPreserved   = "supported_preserved"
	categorySupportedTransformed = "supported_transformed"
	categoryRejectedBeforeCommit = "rejected_before_commit"
	categoryFailedAfterCommit    = "failed_after_commit"
)

var (
	caseIDRE           = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,79}$`)
	headerRE           = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	routingErrorCodeRE = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	categories         = map[string]bool{
		categorySupportedPreserved:   true,
		categorySupportedTransformed: true,
		categoryRejectedBeforeCommit: true,
		categoryFailedAfterCommit:    true,
	}
)

// ChatCase is the complete, strictly decoded fixture envelope. Request keeps
// json.RawMessage so numeric literals and unknown extension fields are never
// routed through float64 or normalized by the loader.
type ChatCase struct {
	ID              string            `json:"id"`
	Category        string            `json:"category"`
	Request         json.RawMessage   `json:"request"`
	UpstreamStatus  int               `json:"upstream_status"`
	UpstreamHeaders map[string]string `json:"upstream_headers"`
	Chunks          []string          `json:"chunks"`
	Expect          ChatExpect        `json:"expect"`
}

// ChatExpect is the fixed expectation surface from the spec. PreservedFields
// values are exact JSON value token text unless the key is one of the documented
// whole-body/raw/fragment keys (downstream_arguments, *.raw). TerminalState,
// CommitState and UsageState are nullable test-only expectations: null means no
// durable request row exists (for example an admission rejection), never an
// invented persisted "failed"/"no"/"missing" value. The three must all be null
// or all be set. When no row exists, ErrorCode is compared with the safe
// error.code read from the local HTTP response.
type ChatExpect struct {
	LocalStatus           int               `json:"local_status"`
	UpstreamCalls         int               `json:"upstream_calls"`
	TerminalState         *string           `json:"terminal_state"`
	CommitState           *string           `json:"commit_state"`
	OrderedSemanticEvents []string          `json:"ordered_semantic_events"`
	PreservedFields       map[string]string `json:"preserved_fields"`
	UsageState            *string           `json:"usage_state"`
	ErrorCode             string            `json:"error_code"`
}

// Outcome is the observed real-handler result. Durable fields come from the
// production store after the real Core has stopped and flushed its queue.
// DurableObserved distinguishes "no request row exists" from a row whose values
// happen to be empty; the harness never fills in defaults for a missing row.
// HTTPErrorCode retains only an allowlisted error.code from the local response,
// never a message or response body. DownstreamBody preserves the partial bytes
// of a deliberately aborted committed SSE response. BodyReadErr and CloseErr
// stay typed and separate so an expected HTTP/1.1 truncation is never inferred
// from a joined diagnostic string; SSETail is the nonempty unterminated tail,
// which is diagnostic and never a semantic event.
//
// ProviderID, ModelID, UpstreamModel and SelectionGeneration are the frozen
// route read back from the durable row, not from the current config. The token
// pointers are the actual nullable counters persisted by the store; nil stays
// distinct from a known zero. Both groups are zero/nil when no row exists.
type Outcome struct {
	LocalStatus           int
	OrderedSemanticEvents []string
	Fields                map[string]string
	UpstreamCalls         int
	DurableObserved       bool
	TerminalState         string
	CommitState           string
	UsageState            string
	ErrorCode             string
	HTTPErrorCode         string
	DownstreamBody        string
	BodyReadErr           error
	CloseErr              error
	SSETail               string
	ProviderID            string
	ModelID               string
	UpstreamModel         string
	SelectionGeneration   int64
	PromptTokens          *int64
	CachedTokens          *int64
	OutputTokens          *int64
}

var chatCaseKeys = []string{"id", "category", "request", "upstream_status", "upstream_headers", "chunks", "expect"}
var chatExpectKeys = []string{"local_status", "upstream_calls", "terminal_state", "commit_state", "ordered_semantic_events", "preserved_fields", "usage_state", "error_code"}

// LoadChatCases reads every strict fixture. It is test-only and never reads a
// user path or contacts a provider.
func LoadChatCases(t *testing.T) []ChatCase {
	t.Helper()
	entries, err := os.ReadDir("chat_cases")
	if err != nil {
		t.Fatalf("read chat_cases: %v", err)
	}
	cases := []ChatCase{}
	seen := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("chat_cases", entry.Name()))
		if err != nil {
			t.Fatalf("read fixture %s: %v", entry.Name(), err)
		}
		c, err := decodeChatCase(raw)
		if err != nil {
			t.Fatalf("fixture %s: %v", entry.Name(), err)
		}
		if seen[c.ID] {
			t.Fatalf("duplicate fixture id %q", c.ID)
		}
		seen[c.ID] = true
		cases = append(cases, c)
	}
	if len(cases) == 0 {
		t.Fatal("no compatibility fixtures")
	}
	sort.Slice(cases, func(i, j int) bool { return cases[i].ID < cases[j].ID })
	return cases
}

// decodeChatCase rejects unknown or missing envelope/expect keys and inert
// values before the harness can act on them. Request itself is intentionally
// opaque raw JSON so production validation remains the authority for it.
func decodeChatCase(raw []byte) (ChatCase, error) {
	fixture, err := requireKeys(raw, "fixture", chatCaseKeys)
	if err != nil {
		return ChatCase{}, err
	}
	expect, err := requireKeys(fixture["expect"], "fixture.expect", chatExpectKeys)
	if err != nil {
		return ChatCase{}, err
	}
	// encoding/json silently leaves a string target empty for a null value.
	// Require the nested containers and every entry to be actual strings so a
	// null cannot become an empty chunk, header, preserved field, or event.
	if err := requireStringArray(fixture["chunks"], "fixture.chunks"); err != nil {
		return ChatCase{}, err
	}
	if err := requireStringMap(fixture["upstream_headers"], "fixture.upstream_headers"); err != nil {
		return ChatCase{}, err
	}
	if err := requireStringArray(expect["ordered_semantic_events"], "fixture.expect.ordered_semantic_events"); err != nil {
		return ChatCase{}, err
	}
	if err := requireStringMap(expect["preserved_fields"], "fixture.expect.preserved_fields"); err != nil {
		return ChatCase{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var c ChatCase
	if err := decoder.Decode(&c); err != nil {
		return ChatCase{}, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return ChatCase{}, fmt.Errorf("fixture has trailing data")
	}
	if err := c.validate(); err != nil {
		return ChatCase{}, err
	}
	return c, nil
}

func requireKeys(raw []byte, path string, required []string) (map[string]json.RawMessage, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return nil, fmt.Errorf("%s must be a JSON object", path)
	}
	allowed := make(map[string]bool, len(required))
	for _, key := range required {
		allowed[key] = true
		if _, ok := object[key]; !ok {
			return nil, fmt.Errorf("%s: missing field %q", path, key)
		}
	}
	for key := range object {
		if !allowed[key] {
			return nil, fmt.Errorf("%s: unknown field %q", path, key)
		}
	}
	return object, nil
}

func requireStringArray(raw json.RawMessage, path string) error {
	var entries []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &entries) != nil || entries == nil {
		return fmt.Errorf("%s must be an array of strings", path)
	}
	for index, entry := range entries {
		if !isJSONString(entry) {
			return fmt.Errorf("%s[%d] must be a string", path, index)
		}
	}
	return nil
}

func requireStringMap(raw json.RawMessage, path string) error {
	var fields map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &fields) != nil || fields == nil {
		return fmt.Errorf("%s must be an object of string values", path)
	}
	for key, value := range fields {
		if !isJSONString(value) {
			return fmt.Errorf("%s[%q] must be a string", path, key)
		}
	}
	return nil
}

func isJSONString(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return false
	}
	var value string
	return json.Unmarshal(trimmed, &value) == nil
}

func (c ChatCase) validate() error {
	if !caseIDRE.MatchString(c.ID) {
		return fmt.Errorf("invalid id %q", c.ID)
	}
	if !categories[c.Category] {
		return fmt.Errorf("invalid category %q", c.Category)
	}
	if len(c.Request) == 0 || !json.Valid(c.Request) {
		return fmt.Errorf("request must be valid JSON")
	}
	if c.UpstreamStatus < 100 || c.UpstreamStatus > 599 {
		return fmt.Errorf("invalid upstream_status %d", c.UpstreamStatus)
	}
	if c.UpstreamStatus >= 200 && c.UpstreamStatus < 300 && c.UpstreamHeaders["Content-Type"] == "" {
		return fmt.Errorf("successful response requires Content-Type")
	}
	for name, value := range c.UpstreamHeaders {
		if !headerRE.MatchString(name) {
			return fmt.Errorf("invalid header name %q", name)
		}
		if strings.EqualFold(name, "Location") || strings.EqualFold(name, "Content-Location") {
			return fmt.Errorf("fixture may not direct a response URL")
		}
		if strings.Contains(value, "://") || strings.HasPrefix(value, "//") {
			return fmt.Errorf("fixture header %q may not contain a URL", name)
		}
		if strings.ContainsAny(value, "\r\n\x00") {
			return fmt.Errorf("fixture header %q contains a control character", name)
		}
	}
	if len(c.Chunks) == 0 {
		return fmt.Errorf("chunks must not be empty")
	}
	if c.Expect.LocalStatus < 100 || c.Expect.LocalStatus > 599 {
		return fmt.Errorf("invalid expect.local_status %d", c.Expect.LocalStatus)
	}
	if c.Expect.UpstreamCalls != 0 && c.Expect.UpstreamCalls != 1 {
		return fmt.Errorf("expect.upstream_calls must be 0 or 1")
	}
	if err := validateOptionalState(c.Expect.TerminalState, "expect.terminal_state", "completed", "failed", "cancelled"); err != nil {
		return err
	}
	if err := validateOptionalState(c.Expect.CommitState, "expect.commit_state", "no", "yes", "unknown"); err != nil {
		return err
	}
	if err := validateOptionalState(c.Expect.UsageState, "expect.usage_state", "complete", "partial", "missing", "invalid"); err != nil {
		return err
	}
	if (c.Expect.TerminalState == nil) != (c.Expect.CommitState == nil) ||
		(c.Expect.TerminalState == nil) != (c.Expect.UsageState == nil) {
		return fmt.Errorf("expect durable states must be all null (no request row) or all set")
	}
	if c.Expect.OrderedSemanticEvents == nil {
		return fmt.Errorf("expect.ordered_semantic_events must be an array")
	}
	if c.Expect.PreservedFields == nil {
		return fmt.Errorf("expect.preserved_fields must be an object")
	}
	return nil
}

func validateOptionalState(value *string, path string, allowed ...string) error {
	if value == nil {
		return nil
	}
	for _, candidate := range allowed {
		if *value == candidate {
			return nil
		}
	}
	return fmt.Errorf("invalid %s %q", path, *value)
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fixtureUpstream struct {
	mu      sync.Mutex
	status  int
	headers http.Header
	chunks  []string
	calls   int
	bodies  []string
}

func (u *fixtureUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.calls++
	u.bodies = append(u.bodies, string(body))
	u.mu.Unlock()

	for name, values := range u.headers {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	w.WriteHeader(u.status)
	flusher, _ := w.(http.Flusher)
	for _, chunk := range u.chunks {
		if _, err := io.WriteString(w, chunk); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func (u *fixtureUpstream) callCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

func (u *fixtureUpstream) lastBody() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.bodies) == 0 {
		return ""
	}
	return u.bodies[len(u.bodies)-1]
}

type testSSEEvent struct {
	Raw  string
	Data string
}

// splitSSE is an independent oracle parser, not the production gateway parser.
// It retains each complete frame's exact bytes so CRLF/multiline preservation is
// observable instead of normalized away. An unterminated nonempty tail is not a
// frame: parseSSE returns it separately as diagnostic bytes.
func splitSSE(raw []byte) []testSSEEvent {
	events, _ := parseSSE(raw)
	return events
}

func parseSSE(raw []byte) ([]testSSEEvent, string) {
	var events []testSSEEvent
	var frame []byte
	var data bytes.Buffer
	dataOn := false
	finish := func() {
		events = append(events, testSSEEvent{Raw: string(frame), Data: data.String()})
		frame = nil
		data.Reset()
		dataOn = false
	}
	rest := raw
	for len(rest) > 0 {
		index := bytes.IndexByte(rest, '\n')
		var line []byte
		if index >= 0 {
			line, rest = rest[:index+1], rest[index+1:]
		} else {
			line, rest = rest, nil
		}
		// A blank-line delimiter must be newline-terminated, matching production
		// trimLineEnding: a lone CR at EOF is not a delimiter.
		terminated := len(line) > 0 && line[len(line)-1] == '\n'
		text := line
		if terminated {
			text = text[:len(text)-1]
			if len(text) > 0 && text[len(text)-1] == '\r' {
				text = text[:len(text)-1]
			}
		}
		if len(text) == 0 && terminated {
			if len(frame) == 0 {
				continue
			}
			frame = append(frame, line...)
			finish()
			continue
		}
		frame = append(frame, line...)
		if bytes.HasPrefix(text, []byte("data:")) {
			value := text[len("data:"):]
			if len(value) > 0 && value[0] == ' ' {
				value = value[1:]
			}
			if dataOn {
				data.WriteByte('\n')
			}
			dataOn = true
			data.Write(value)
		}
	}
	return events, string(frame)
}

func classifySSE(events []testSSEEvent) []string {
	var out []string
	for _, event := range events {
		out = append(out, classifyData([]byte(event.Data))...)
	}
	return out
}

func classifyData(data []byte) []string {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return []string{"data_empty"}
	}
	// Match the production Event.IsDone rule: the data bytes must be exactly
	// "[DONE]". Whitespace-wrapped markers are invalid data, not terminal.
	if bytes.Equal(data, []byte("[DONE]")) {
		return []string{"done"}
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return []string{"invalid_json"}
	}
	out := []string{}
	if raw, ok := top["error"]; ok && !isJSONNull(raw) {
		out = append(out, "error")
	}
	var choices []json.RawMessage
	if raw, ok := top["choices"]; ok {
		_ = json.Unmarshal(raw, &choices)
	}
	for _, rawChoice := range choices {
		var choice map[string]json.RawMessage
		if err := json.Unmarshal(rawChoice, &choice); err != nil {
			out = append(out, "invalid_choice")
			continue
		}
		containerName := "delta"
		container, ok := choice["delta"]
		if !ok {
			containerName, container = "message", choice["message"]
		}
		before := len(out)
		if object, ok := rawObject(container); ok {
			if role, ok := rawString(object["role"]); ok {
				out = append(out, "role:"+role)
			}
			if raw, ok := object["content"]; ok && !isJSONNull(raw) {
				if content, ok := rawString(raw); ok {
					if content == "" {
						out = append(out, "content_empty")
					} else {
						out = append(out, "content:"+content)
					}
				}
			}
			if raw, ok := object["tool_calls"]; ok && !isJSONNull(raw) {
				var calls []json.RawMessage
				if json.Unmarshal(raw, &calls) == nil {
					for range calls {
						out = append(out, "tool_call")
					}
				}
			}
		}
		if reason, ok := rawString(choice["finish_reason"]); ok {
			out = append(out, "finish:"+reason)
		}
		if len(out) == before {
			out = append(out, containerName+"_empty")
		}
	}
	if raw, ok := top["usage"]; ok && !isJSONNull(raw) {
		out = append(out, "usage")
	}
	return out
}

func rawObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	var object map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &object) != nil || object == nil {
		return nil, false
	}
	return object, true
}

func rawString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || isJSONNull(raw) {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func lookupRaw(raw []byte, path string) (string, bool) {
	current := json.RawMessage(raw)
	for _, segment := range strings.Split(path, ".") {
		name := segment
		var indices []int
		if open := strings.IndexByte(segment, '['); open >= 0 {
			name = segment[:open]
			rest := segment[open:]
			for len(rest) > 0 {
				if rest[0] != '[' {
					return "", false
				}
				end := strings.IndexByte(rest, ']')
				if end < 0 {
					return "", false
				}
				index, err := strconv.Atoi(rest[1:end])
				if err != nil || index < 0 {
					return "", false
				}
				indices = append(indices, index)
				rest = rest[end+1:]
			}
		}
		if name != "" {
			object, ok := rawObject(current)
			if !ok {
				return "", false
			}
			next, ok := object[name]
			if !ok {
				return "", false
			}
			current = next
		}
		for _, index := range indices {
			var array []json.RawMessage
			if json.Unmarshal(current, &array) != nil || index >= len(array) {
				return "", false
			}
			current = array[index]
		}
	}
	return string(current), true
}

func downstreamArguments(downstream string, events []testSSEEvent) string {
	var builder strings.Builder
	if len(events) == 0 {
		appendArguments(&builder, []byte(downstream))
		return builder.String()
	}
	for _, event := range events {
		if event.Data == "[DONE]" {
			continue
		}
		appendArguments(&builder, []byte(event.Data))
	}
	return builder.String()
}

// downstreamArgumentsIndex recognizes the test-only per-call selector
// "downstream_arguments_by_index[N]". Unlike downstream_arguments, which
// concatenates every fragment in wire order, this selector groups fragments by
// the streamed tool-call index so an interleaved call cannot be mixed with its
// neighbor.
func downstreamArgumentsIndex(key string) (int, bool) {
	const prefix = "downstream_arguments_by_index["
	const suffix = "]"
	if !strings.HasPrefix(key, prefix) || !strings.HasSuffix(key, suffix) {
		return 0, false
	}
	index, err := strconv.Atoi(key[len(prefix) : len(key)-len(suffix)])
	if err != nil || index < 0 {
		return 0, false
	}
	return index, true
}

func downstreamArgumentsByIndex(downstream string, events []testSSEEvent, index int) string {
	var builder strings.Builder
	if len(events) == 0 {
		appendArgumentsForIndex(&builder, []byte(downstream), index)
		return builder.String()
	}
	for _, event := range events {
		if event.Data == "[DONE]" {
			continue
		}
		appendArgumentsForIndex(&builder, []byte(event.Data), index)
	}
	return builder.String()
}

func appendArgumentsForIndex(builder *strings.Builder, data []byte, index int) {
	var top struct {
		Choices []struct {
			Delta   json.RawMessage `json:"delta"`
			Message json.RawMessage `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &top) != nil {
		return
	}
	for _, choice := range top.Choices {
		container := choice.Delta
		if len(container) == 0 {
			container = choice.Message
		}
		var message struct {
			ToolCalls []struct {
				Index    *int `json:"index"`
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		}
		if json.Unmarshal(container, &message) != nil {
			continue
		}
		for _, call := range message.ToolCalls {
			if call.Index != nil && *call.Index == index {
				builder.WriteString(call.Function.Arguments)
			}
		}
	}
}

func appendArguments(builder *strings.Builder, data []byte) {
	var top struct {
		Choices []struct {
			Delta   json.RawMessage `json:"delta"`
			Message json.RawMessage `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &top) != nil {
		return
	}
	for _, choice := range top.Choices {
		container := choice.Delta
		if len(container) == 0 {
			container = choice.Message
		}
		var message struct {
			ToolCalls []struct {
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		}
		if json.Unmarshal(container, &message) != nil {
			continue
		}
		for _, call := range message.ToolCalls {
			builder.WriteString(call.Function.Arguments)
		}
	}
}

func resolveField(key, upstreamBody, downstreamBody string, events []testSSEEvent) (string, bool) {
	switch key {
	case "upstream_request.raw":
		return upstreamBody, true
	case "downstream.raw":
		return downstreamBody, true
	case "downstream_arguments":
		return downstreamArguments(downstreamBody, events), true
	}
	if index, ok := downstreamArgumentsIndex(key); ok {
		return downstreamArgumentsByIndex(downstreamBody, events, index), true
	}
	if strings.HasPrefix(key, "downstream_event_") {
		rest := strings.TrimPrefix(key, "downstream_event_")
		dot := strings.IndexByte(rest, '.')
		if dot < 0 {
			return "", false
		}
		index, err := strconv.Atoi(rest[:dot])
		if err != nil || index < 0 || index >= len(events) {
			return "", false
		}
		suffix := rest[dot+1:]
		if suffix == "raw" {
			return events[index].Raw, true
		}
		return lookupRaw([]byte(events[index].Data), suffix)
	}
	if strings.HasPrefix(key, "upstream_request.") {
		return lookupRaw([]byte(upstreamBody), strings.TrimPrefix(key, "upstream_request."))
	}
	if strings.HasPrefix(key, "downstream.") {
		return lookupRaw([]byte(downstreamBody), strings.TrimPrefix(key, "downstream."))
	}
	return "", false
}

func collectFields(selectors map[string]string, upstreamBody, downstreamBody string, events []testSSEEvent) map[string]string {
	fields := make(map[string]string, len(selectors))
	for key := range selectors {
		if value, ok := resolveField(key, upstreamBody, downstreamBody, events); ok {
			fields[key] = value
		}
	}
	return fields
}

type compatibilityEnvironment struct {
	stateDir    string
	configPath  string
	dataAddr    string
	controlAddr string
	base        string
	client      *http.Client
	stop        func()
}

// startCompatibilityEnvironment composes one isolated real Core over the given
// router document. Every case owns fresh temp state, synthetic secrets, two
// loopback ports, a fake upstream URL chosen by the caller, and one app.Run
// lifecycle. No user path or real credential is read.
func startCompatibilityEnvironment(t *testing.T, doc credentials.RouterDocument) *compatibilityEnvironment {
	t.Helper()
	// The Core canonicalizes explicit test paths. Pin the fixture container at
	// that same canonical spelling so the privacy boundary contains the state.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("canonical compatibility root: %v", err)
	}
	isolateCompatibilityEnv(t, root)
	dataAddr := freeLoopbackAddr(t)
	controlAddr := freeLoopbackAddr(t)
	for controlAddr == dataAddr {
		controlAddr = freeLoopbackAddr(t)
	}
	stateDir := filepath.Join(root, "state")
	if err := platform.EnsurePrivateDir(stateDir); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		platform.SecretDataToken:      compatDataToken,
		platform.SecretControlToken:   compatControlToken,
		platform.SecretSessionHMACKey: compatHMACKey,
	} {
		if err := platform.WritePrivateFile(filepath.Join(stateDir, name), []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	routerPath := filepath.Join(stateDir, "router.json")
	if _, err := credentials.WriteRouter(routerPath, doc); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "config.toml")
	config := fmt.Sprintf("schema_version = 4\n[server]\ndata_addr = %q\ncontrol_addr = %q\n", dataAddr, controlAddr)
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	base, stop := startCompatibilityCore(t, configPath, stateDir, dataAddr)
	client := &http.Client{
		Transport: &http.Transport{Proxy: nil},
		Timeout:   compatRequestWait,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	t.Cleanup(client.CloseIdleConnections)
	return &compatibilityEnvironment{
		stateDir: stateDir, configPath: configPath,
		dataAddr: dataAddr, controlAddr: controlAddr, base: base, client: client, stop: stop,
	}
}

// TestCompatibilityEnvironmentCanonicalizesSymlinkedTMPDIR forces the macOS
// /var spelling of the synthetic temp root. The Core canonicalizes explicit
// test paths, so a privacy container pinned at the raw spelling would no
// longer contain the canonical state and every request would fail as
// unavailable. One real request exercises the fixture, Core and durable row.
func TestCompatibilityEnvironmentCanonicalizesSymlinkedTMPDIR(t *testing.T) {
	target, err := os.MkdirTemp("", "compat-tmp-target-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(target) })
	parent, err := os.MkdirTemp("", "compat-tmp-alias-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	alias := filepath.Join(parent, "tmp")
	if err := os.Symlink(target, alias); err != nil {
		t.Skipf("symlinked TMPDIR unsupported: %v", err)
	}
	t.Setenv("TMPDIR", alias)
	got := runControlledStream(t, &StreamScenario{
		Name:      "symlinked-tmpdir",
		Request:   []byte(controlledJSONRequest),
		Upstreams: []ControlledUpstream{controlledJSON(controlledJSONResponse)},
	})
	assertCleanTransport(t, got)
	if got.LocalStatus != http.StatusOK || got.UpstreamCalls != 1 {
		t.Fatalf("status/calls = %d/%d, want 200/1", got.LocalStatus, got.UpstreamCalls)
	}
	assertDurableOutcome(t, got, "completed", "yes", "missing", "")
}

// compatibilityRouterDocument builds the synthetic current-version routing
// graph. The first provider is the default; additional providers exist so a
// control switch can target a distinct provider and wire model without a real
// catalog entry. Every provider names its Chat protocol, and the link carries
// the equivalent ordered route with a single send, preserving the fixture's
// original one-attempt compatibility behavior.
func compatibilityRouterDocument(upstreamURLs []string) credentials.RouterDocument {
	doc := credentials.EmptyRouter()
	doc.Models = append(doc.Models, credentials.RouterModel{
		ID:           compatModel,
		ContextLimit: 1_000_000,
		OutputLimit:  384_000,
	})
	route := make([]routepolicy.Card, 0, len(upstreamURLs))
	for index, upstreamURL := range upstreamURLs {
		providerID := "compat"
		wireModel := compatWireModel
		if index > 0 {
			providerID = fmt.Sprintf("compat-%d", index)
			wireModel = fmt.Sprintf("%s-%d", compatWireModel, index)
		}
		route = append(route, routepolicy.Card{Provider: providerID})
		doc.Providers = append(doc.Providers, credentials.RouterProvider{
			ID:       providerID,
			Name:     "Synthetic Upstream",
			Preset:   nil,
			BaseURL:  upstreamURL,
			Protocol: protocol.OpenAIChat,
			Auth:     credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: compatUpstreamEnv},
			Models:   []credentials.RouterProviderModel{{Model: compatModel, Upstream: wireModel}},
		})
	}
	doc.Links = append(doc.Links, credentials.RouterLink{
		ID:       compatModel,
		Models:   []string{compatModel},
		Model:    compatModel,
		Route:    route,
		Attempts: 1,
	})
	return doc
}

// TestCompatibilityRouterDocumentIsExplicitCurrentV6 pins the fixture contract
// against both version upgrades: the current document must name each Chat
// protocol and keep the original single-send route instead of inheriting a
// newer default attempts count.
func TestCompatibilityRouterDocumentIsExplicitCurrentV6(t *testing.T) {
	doc := compatibilityRouterDocument([]string{"http://127.0.0.1:1", "http://127.0.0.1:2"})
	if doc.Version != credentials.RouterVersionCurrent {
		t.Fatalf("version = %d, want current %d", doc.Version, credentials.RouterVersionCurrent)
	}
	if len(doc.Links) != 1 {
		t.Fatalf("links = %d, want 1", len(doc.Links))
	}
	link := doc.Links[0]
	if link.Attempts != 1 {
		t.Fatalf("attempts = %d, want the original single-send 1", link.Attempts)
	}
	if link.Providers != nil {
		t.Fatalf("legacy provider list = %v, want route cards", link.Providers)
	}
	if len(link.Route) != len(doc.Providers) {
		t.Fatalf("route cards = %d, want %d", len(link.Route), len(doc.Providers))
	}
	for index, card := range link.Route {
		if card.Provider != doc.Providers[index].ID || card.Group != "" {
			t.Fatalf("route[%d] = %+v, want provider %q", index, card, doc.Providers[index].ID)
		}
	}
	for index, provider := range doc.Providers {
		if provider.Protocol != protocol.OpenAIChat {
			t.Fatalf("providers[%d].protocol = %q, want %q", index, provider.Protocol, protocol.OpenAIChat)
		}
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := credentials.ParseRouter(raw); err != nil {
		t.Fatalf("fixture document rejected: %v", err)
	}
}

func runChatCase(t *testing.T, c ChatCase) Outcome {
	t.Helper()
	upstream := &fixtureUpstream{
		status:  c.UpstreamStatus,
		headers: make(http.Header, len(c.UpstreamHeaders)),
		chunks:  append([]string(nil), c.Chunks...),
	}
	for name, value := range c.UpstreamHeaders {
		upstream.headers.Set(name, value)
	}
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	env := startCompatibilityEnvironment(t, compatibilityRouterDocument([]string{server.URL}))

	req, err := http.NewRequest(http.MethodPost, env.base+compatDataPath, bytes.NewReader(c.Request))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+compatDataToken)
	req.Header.Set("X-Session-ID", compatSession)
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	// A deliberately aborted committed SSE response yields partial bytes and a
	// truncated body read. Keep the read and close failures typed and separate,
	// then still stop/join the Core and read the durable row. Callers decide
	// whether that exact transport failure was expected.
	events, ordered, tail := observeDownstream(resp.Header.Get("Content-Type"), body)
	// A response read can finish while the dispatcher is still draining, so
	// join the Core before sampling any fake-upstream or durable state.
	env.stop()
	calls := upstream.callCount()
	fields := collectFields(c.Expect.PreservedFields, upstream.lastBody(), string(body), events)
	record, found := readCompatibilityRecord(t, env.stateDir)
	out := Outcome{
		LocalStatus:           resp.StatusCode,
		OrderedSemanticEvents: ordered,
		Fields:                fields,
		UpstreamCalls:         calls,
		HTTPErrorCode:         safeResponseErrorCode(body),
		DownstreamBody:        string(body),
		BodyReadErr:           readErr,
		CloseErr:              closeErr,
		SSETail:               tail,
	}
	if found {
		populateDurableOutcome(&out, record)
	}
	return out
}

// joinedSample joins the isolated Core before running sample. A downstream read
// can finish while the dispatcher is still draining, so fake-upstream calls and
// other run observations must be sampled only after the join returns.
func joinedSample[T any](join func(), sample func() T) T {
	join()
	return sample()
}

// TestJoinedSampleReadsAfterJoin pins the lifecycle boundary with channels: a
// late dispatcher call lands while the join is in progress, and the sample must
// still observe it. This is a test-helper regression, not a fake product retry.
func TestJoinedSampleReadsAfterJoin(t *testing.T) {
	calls := 0
	joinStarted := make(chan struct{})
	lateCallDone := make(chan struct{})
	join := func() {
		close(joinStarted)
		<-lateCallDone
	}
	go func() {
		<-joinStarted
		calls++
		close(lateCallDone)
	}()
	got := joinedSample(join, func() int { return calls })
	if got != 1 {
		t.Fatalf("sample before join = %d, want the late call counted after join", got)
	}
}

func observeDownstream(mediaType string, body []byte) ([]testSSEEvent, []string, string) {
	events := []testSSEEvent(nil)
	ordered := []string{}
	tail := ""
	if strings.HasPrefix(mediaType, "text/event-stream") {
		events, tail = parseSSE(body)
		ordered = classifySSE(events)
	} else {
		ordered = classifyData(body)
	}
	return events, ordered, tail
}

func populateDurableOutcome(out *Outcome, record store.TurnRequestRecord) {
	out.DurableObserved = true
	out.TerminalState = terminalState(record.Status)
	out.CommitState = record.CommitState
	out.UsageState = pointerText(record.UsageState)
	out.ErrorCode = pointerText(record.ErrorCode)
	out.ProviderID = record.ProviderID
	out.ModelID = record.ModelID
	out.UpstreamModel = record.UpstreamModel
	out.SelectionGeneration = record.SelectionGeneration
	out.PromptTokens = record.PromptTokens
	out.CachedTokens = record.CachedTokens
	out.OutputTokens = record.OutputTokens
}

// expectedHTTP1Abort recognizes only the typed truncation net/http reports when
// a committed HTTP/1.1 response is aborted after its prefix. A close-only
// failure, timeout, cancellation, or a diagnostic string that merely says
// "unexpected EOF" is not enough.
func expectedHTTP1Abort(bodyReadErr, closeErr error) bool {
	if bodyReadErr == nil {
		return false
	}
	for _, err := range []error{bodyReadErr, closeErr} {
		if err == nil {
			continue
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
			return false
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return false
		}
	}
	return errors.Is(bodyReadErr, io.ErrUnexpectedEOF)
}

// requestCancelledByClient recognizes only the cancellation the test requested
// through its own request context. A deadline or timeout is a different failure
// and must not be reported as the expected client cancellation.
func requestCancelledByClient(err error) bool {
	if err == nil || !errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return false
	}
	var netErr net.Error
	return !(errors.As(err, &netErr) && netErr.Timeout())
}

// safeResponseErrorCode reads only the stable error.code field from a local
// response. It never retains the message, request id, or another body field.
func safeResponseErrorCode(body []byte) string {
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return ""
	}
	if !routingErrorCodeRE.MatchString(envelope.Error.Code) {
		return ""
	}
	return envelope.Error.Code
}

func isolateCompatibilityEnv(t *testing.T, root string) {
	t.Helper()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("APPDATA", filepath.Join(root, "appdata"))
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "localappdata"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data-home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config-home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state-home"))
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	t.Setenv(compatUpstreamEnv, compatUpstreamKey)
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	return addr
}

func startCompatibilityCore(t *testing.T, configPath, stateDir, dataAddr string) (string, func()) {
	t.Helper()
	// This harness owns the synthetic state parent. Supply that explicit
	// provisioning capability; an environment-selected temporary HOME is not an
	// OS-provisioned privacy container.
	container, err := os.OpenRoot(filepath.Dir(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	done := make(chan int, 1)
	stdout, stderr := &lockedBuffer{}, &lockedBuffer{}
	go func() {
		defer container.Close()
		done <- app.RunWithPrivacyContainer(ctx, []string{"--config", configPath, "--state-dir", stateDir, "serve"}, stdout, stderr, container)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case code := <-done:
				if code != app.ExitSuccess {
					t.Errorf("Core exit=%d want=%d stderr=%s", code, app.ExitSuccess, stderr.String())
				}
				logs := stdout.String() + stderr.String()
				for _, sentinel := range []string{compatUpstreamKey, compatSession, compatDataToken} {
					if strings.Contains(logs, sentinel) {
						t.Error("private compatibility sentinel in Core logs")
					}
				}
			case <-time.After(compatShutdownWait):
				t.Fatal("Core join timeout")
			}
		})
	}
	t.Cleanup(stop)
	deadline := time.Now().Add(compatStartupWait)
	for time.Now().Before(deadline) {
		if strings.Contains(stdout.String(), compatStartupMarker) {
			return "http://" + dataAddr, stop
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	t.Fatalf("Core start timeout stderr=%s", stderr.String())
	return "", nil
}

func readCompatibilityRecord(t *testing.T, stateDir string) (store.TurnRequestRecord, bool) {
	t.Helper()
	st, err := store.Open(filepath.Join(stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	data, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if data.RequestsRetainedTotal == 0 {
		return store.TurnRequestRecord{}, false
	}
	if data.RequestsRetainedTotal != 1 || len(data.RecentRequests) != 1 {
		t.Fatalf("durable requests retained/total=%d/%d, want one isolated request", len(data.RecentRequests), data.RequestsRetainedTotal)
	}
	return data.RecentRequests[0], true
}

func terminalState(status string) string {
	switch status {
	case "completed":
		return "completed"
	case "failed", "interrupted":
		return "failed"
	case "cancelled":
		return "cancelled"
	default:
		return status
	}
}

func pointerText(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
