package gateway

// F2b stream benchmark baseline.
//
// This file freezes the upstream input and a semantic client-output snapshot for
// native OpenAI Chat SSE -> Anthropic Messages, the fast path the inactive Rust
// pilot will replace first. The Go baseline below runs the real Go protocol
// decoder, the real pre-cutover raw-frame model/usage observation, the Go event
// boundary and the real Go encoder including End finalization. HTTP, timers,
// disk, the fixture build and assertion work stay outside the timed region.
//
// A later FFI comparator implements f2bStreamCodec with the Rust event
// decoder/encoder and reuses f2bStreamFixture, f2bRunStream and f2bStreamWriter.
// It sets rawObservation=false because the Rust decoder owns usage/model
// extraction, while the shared event observer still records them from events.
// The writer therefore stays identical for both backends.
//
// Frame accounting uses one upstream SSE data frame as the workload unit. The
// Go benchmark reports frames/op, events/op, out-frames/op, input/output byte
// totals and ns/frame from b.Elapsed(). `-benchmem` remains the canonical
// allocation result: the comparator divides B/op and allocs/op by frames/op in
// its report. The timed writer counts write calls and bytes without scanning;
// the untimed capture pass validates the complete SSE frame count and the
// stable write/byte totals that give those per-frame units meaning.

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"sluice/internal/protocol"
	"sluice/internal/responsemodel"
	"sluice/internal/usage"
)

const (
	f2bUpstream = protocol.OpenAIChat
	f2bClient   = protocol.AnthropicMessages
	f2bModel    = "bench-model"
	f2bReadSize = StreamCopyBufferBytes

	f2bTextDeltaCount = 3200
	f2bToolChunkBytes = 512
	// One large-transfer argument fragment per production read buffer, so each
	// upstream frame crosses read boundaries instead of arriving whole.
	f2bLargeToolChunkBytes = f2bReadSize

	f2bTextPromptCount     = 123
	f2bTextCachedTokens    = 32
	f2bTextCompletionCount = 456
	f2bToolPromptCount     = 321
	f2bToolCachedTokens    = 64
	f2bToolCompletionCount = 654
)

// f2bStreamFixture is one frozen full upstream wire stream plus the facts the
// benchmark and its future FFI comparator assert before timing.
type f2bStreamFixture struct {
	name string

	wire     []byte
	reads    [][]byte
	maxFrame int

	inputFrames  int
	inputBytes   int
	sourceEvents int
	inputSHA256  string

	text       string
	textDeltas int

	toolID        string
	toolName      string
	toolArgs      string
	toolArgDeltas int

	promptTokens     int64
	cachedTokens     int64
	completionTokens int64
	finish           protocol.Finish

	outputFrames int
	semanticSHA  string
}

type f2bChatChunk struct {
	ID      string          `json:"id"`
	Object  string          `json:"object"`
	Created int64           `json:"created"`
	Model   string          `json:"model"`
	Choices []f2bChatChoice `json:"choices"`
	Usage   *f2bChatUsage   `json:"usage,omitempty"`
}

type f2bChatChoice struct {
	Index        int          `json:"index"`
	Delta        f2bChatDelta `json:"delta"`
	FinishReason *string      `json:"finish_reason"`
}

type f2bChatDelta struct {
	Role      string            `json:"role,omitempty"`
	Content   string            `json:"content,omitempty"`
	ToolCalls []f2bChatToolCall `json:"tool_calls,omitempty"`
}

type f2bChatToolCall struct {
	Index    int              `json:"index"`
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"`
	Function *f2bChatFunction `json:"function,omitempty"`
}

type f2bChatFunction struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

type f2bChatUsage struct {
	PromptTokens        int64                 `json:"prompt_tokens"`
	CompletionTokens    int64                 `json:"completion_tokens"`
	TotalTokens         int64                 `json:"total_tokens"`
	PromptTokensDetails *f2bChatPromptDetails `json:"prompt_tokens_details,omitempty"`
}

type f2bChatPromptDetails struct {
	CachedTokens int64 `json:"cached_tokens"`
}

type f2bToolItem struct {
	ID   int    `json:"id"`
	Note string `json:"note"`
}

var (
	f2bFixturesOnce sync.Once
	f2bFixtures     []f2bStreamFixture
	f2bFixturesErr  error

	f2bLargeFixtureOnce sync.Once
	f2bLargeFixture     f2bStreamFixture
	f2bLargeFixtureErr  error
)

// f2bStreamFixtures builds the two workloads once. Building before ResetTimer
// keeps fixture allocation out of `-benchmem`; the sync.Once cache keeps the
// setup out of every repeated benchmark run.
func f2bStreamFixtures(tb testing.TB) []f2bStreamFixture {
	tb.Helper()
	f2bFixturesOnce.Do(func() {
		text, err := f2bBuildTextFixture()
		if err != nil {
			f2bFixturesErr = err
			return
		}
		tool, err := f2bBuildToolFixture()
		if err != nil {
			f2bFixturesErr = err
			return
		}
		f2bFixtures = []f2bStreamFixture{text, tool}
	})
	if f2bFixturesErr != nil {
		tb.Fatalf("build F2b stream fixture: %v", f2bFixturesErr)
	}
	return f2bFixtures
}

// f2bLargeTransferFixture is the independent large-transfer workload. It is
// deliberately not part of f2bStreamFixtures: the compact text and 512-byte tool
// shapes stay frozen as-is, while this shape reuses the same >1 MiB tool
// document cut into one-read 64 KiB argument fragments.
func f2bLargeTransferFixture(tb testing.TB) f2bStreamFixture {
	tb.Helper()
	f2bLargeFixtureOnce.Do(func() {
		f2bLargeFixture, f2bLargeFixtureErr = f2bBuildLargeTransferFixture()
	})
	if f2bLargeFixtureErr != nil {
		tb.Fatalf("build F2b large-transfer fixture: %v", f2bLargeFixtureErr)
	}
	return f2bLargeFixture
}

func f2bBuildTextFixture() (f2bStreamFixture, error) {
	const id = "chatcmpl-bench-text"
	var wire bytes.Buffer
	inputFrames := 0
	maxFrame := 0
	add := func(choices []f2bChatChoice, usage *f2bChatUsage) error {
		return f2bAppendChatFrame(&wire, id, choices, usage, &inputFrames, &maxFrame)
	}

	if err := add([]f2bChatChoice{{Index: 0, Delta: f2bChatDelta{Role: "assistant"}}}, nil); err != nil {
		return f2bStreamFixture{}, err
	}

	deltas := f2bTextDeltas()
	var text strings.Builder
	for _, delta := range deltas {
		if err := add([]f2bChatChoice{{Index: 0, Delta: f2bChatDelta{Content: delta}}}, nil); err != nil {
			return f2bStreamFixture{}, err
		}
		text.WriteString(delta)
	}

	stop := "stop"
	if err := add([]f2bChatChoice{{Index: 0, Delta: f2bChatDelta{}, FinishReason: &stop}}, nil); err != nil {
		return f2bStreamFixture{}, err
	}
	usageChunk := &f2bChatUsage{
		PromptTokens:     f2bTextPromptCount,
		CompletionTokens: f2bTextCompletionCount,
		TotalTokens:      f2bTextPromptCount + f2bTextCompletionCount,
		PromptTokensDetails: &f2bChatPromptDetails{
			CachedTokens: f2bTextCachedTokens,
		},
	}
	if err := add(nil, usageChunk); err != nil {
		return f2bStreamFixture{}, err
	}
	wire.WriteString("data: [DONE]\n\n")
	inputFrames++
	if len("data: [DONE]\n\n") > maxFrame {
		maxFrame = len("data: [DONE]\n\n")
	}

	fixture := f2bStreamFixture{
		name:             "text_deltas",
		wire:             bytes.Clone(wire.Bytes()),
		maxFrame:         maxFrame,
		inputFrames:      inputFrames,
		inputBytes:       wire.Len(),
		sourceEvents:     len(deltas) + 3,
		text:             text.String(),
		textDeltas:       len(deltas),
		promptTokens:     f2bTextPromptCount,
		cachedTokens:     f2bTextCachedTokens,
		completionTokens: f2bTextCompletionCount,
		finish:           protocol.FinishStop,
		outputFrames:     len(deltas) + 5,
	}
	fixture.reads = f2bReadChunks(fixture.wire)
	fixture.inputSHA256 = f2bSHA256(fixture.wire)
	fixture.semanticSHA = f2bSemanticSHA(fixture, "msg", 28)
	if err := f2bCheckFixture(fixture, f2bTextInputSHA256, f2bTextSemanticSHA256); err != nil {
		return f2bStreamFixture{}, err
	}
	return fixture, nil
}

func f2bBuildToolFixture() (f2bStreamFixture, error) {
	return f2bBuildToolChunkFixture("tool_arguments", "chatcmpl-bench-tool", f2bToolChunkBytes, f2bToolInputSHA256, f2bToolSemanticSHA256)
}

// f2bBuildLargeTransferFixture keeps the compact tool fragments workload and
// reuses the same >1 MiB argument document with 64 KiB fragments, one per
// production read buffer.
func f2bBuildLargeTransferFixture() (f2bStreamFixture, error) {
	return f2bBuildToolChunkFixture("tool_arguments_64k", "chatcmpl-bench-tool-64k", f2bLargeToolChunkBytes, f2bLargeToolInputSHA256, f2bLargeToolSemanticSHA256)
}

// f2bBuildToolChunkFixture builds one tool-argument stream shape. Only the
// fragment size and fixture identity vary; the document, framing, read split
// and frozen fixture check are shared by every tool workload.
func f2bBuildToolChunkFixture(name, id string, chunkBytes int, wantInputSHA, wantSemanticSHA string) (f2bStreamFixture, error) {
	args, err := f2bToolArguments()
	if err != nil {
		return f2bStreamFixture{}, err
	}
	chunks := f2bChunkString(args, chunkBytes)
	if len(chunks) == 0 {
		return f2bStreamFixture{}, errors.New("tool arguments produced no stream chunks")
	}

	var wire bytes.Buffer
	inputFrames := 0
	maxFrame := 0
	add := func(choices []f2bChatChoice, usage *f2bChatUsage) error {
		return f2bAppendChatFrame(&wire, id, choices, usage, &inputFrames, &maxFrame)
	}

	if err := add([]f2bChatChoice{{Index: 0, Delta: f2bChatDelta{Role: "assistant"}}}, nil); err != nil {
		return f2bStreamFixture{}, err
	}
	const toolID, toolName = "call_bench_0", "bench_tool"
	for i, chunk := range chunks {
		call := f2bChatToolCall{Index: 0, Function: &f2bChatFunction{Arguments: chunk}}
		if i == 0 {
			call.ID, call.Type = toolID, "function"
			call.Function.Name = toolName
		}
		choices := []f2bChatChoice{{Index: 0, Delta: f2bChatDelta{ToolCalls: []f2bChatToolCall{call}}}}
		if err := add(choices, nil); err != nil {
			return f2bStreamFixture{}, err
		}
	}

	toolFinish := "tool_calls"
	if err := add([]f2bChatChoice{{Index: 0, Delta: f2bChatDelta{}, FinishReason: &toolFinish}}, nil); err != nil {
		return f2bStreamFixture{}, err
	}
	usageChunk := &f2bChatUsage{
		PromptTokens:     f2bToolPromptCount,
		CompletionTokens: f2bToolCompletionCount,
		TotalTokens:      f2bToolPromptCount + f2bToolCompletionCount,
		PromptTokensDetails: &f2bChatPromptDetails{
			CachedTokens: f2bToolCachedTokens,
		},
	}
	if err := add(nil, usageChunk); err != nil {
		return f2bStreamFixture{}, err
	}
	wire.WriteString("data: [DONE]\n\n")
	inputFrames++
	if len("data: [DONE]\n\n") > maxFrame {
		maxFrame = len("data: [DONE]\n\n")
	}

	fixture := f2bStreamFixture{
		name:             name,
		wire:             bytes.Clone(wire.Bytes()),
		maxFrame:         maxFrame,
		inputFrames:      inputFrames,
		inputBytes:       wire.Len(),
		sourceEvents:     len(chunks) + 4,
		toolID:           toolID,
		toolName:         toolName,
		toolArgs:         args,
		toolArgDeltas:    len(chunks),
		promptTokens:     f2bToolPromptCount,
		cachedTokens:     f2bToolCachedTokens,
		completionTokens: f2bToolCompletionCount,
		finish:           protocol.FinishToolCalls,
		outputFrames:     len(chunks) + 5,
	}
	fixture.reads = f2bReadChunks(fixture.wire)
	fixture.inputSHA256 = f2bSHA256(fixture.wire)
	fixture.semanticSHA = f2bSemanticSHA(fixture, "msg", 28)
	if err := f2bCheckFixture(fixture, wantInputSHA, wantSemanticSHA); err != nil {
		return f2bStreamFixture{}, err
	}
	return fixture, nil
}

func f2bAppendChatFrame(buf *bytes.Buffer, id string, choices []f2bChatChoice, usage *f2bChatUsage, frames, maxFrame *int) error {
	if choices == nil {
		choices = []f2bChatChoice{}
	}
	chunk := f2bChatChunk{
		ID:      id,
		Object:  "chat.completion.chunk",
		Created: 1700000000,
		Model:   f2bModel,
		Choices: choices,
		Usage:   usage,
	}
	data, err := json.Marshal(chunk)
	if err != nil {
		return fmt.Errorf("marshal chat frame: %w", err)
	}
	frameLen := len("data: ") + len(data) + len("\n\n")
	if frameLen > MaxSSEEventBytes {
		return fmt.Errorf("chat frame is %d bytes, over the %d-byte SSE event limit", frameLen, MaxSSEEventBytes)
	}
	buf.WriteString("data: ")
	buf.Write(data)
	buf.WriteString("\n\n")
	*frames++
	if frameLen > *maxFrame {
		*maxFrame = frameLen
	}
	return nil
}

func f2bTextDeltas() []string {
	patterns := []string{
		"The quick brown fox jumps over the lazy dog. ",
		`He said "quoted text" and wrote C:\path\to\file. `,
		"水流穿过山谷，café déjà vu, 🙂. ",
		`JSON snippet: {"key":"value","n":42}. `,
	}
	deltas := make([]string, 0, f2bTextDeltaCount)
	for i := 0; i < f2bTextDeltaCount; i++ {
		// Vary the frame payload while keeping it deterministic. The index
		// makes every text delta distinguishable, so a lost frame is visible
		// in the decoded semantic snapshot.
		delta := fmt.Sprintf("%04d ", i) + strings.Repeat(patterns[i%len(patterns)], 1+i%3)
		deltas = append(deltas, delta)
	}
	return deltas
}

func f2bToolArguments() (string, error) {
	var query strings.Builder
	for i := 0; query.Len() < 1<<20; i++ {
		fmt.Fprintf(&query, `segment %04d: "quoted" C:\path\to\file 水流 café 🙂; `, i)
	}
	items := make([]f2bToolItem, 256)
	for i := range items {
		items[i] = f2bToolItem{ID: i, Note: fmt.Sprintf(`item %d "quoted" \ 水流`, i)}
	}
	document := struct {
		Query string        `json:"query"`
		Items []f2bToolItem `json:"items"`
		Tail  string        `json:"tail"`
	}{
		Query: query.String(),
		Items: items,
		Tail:  `done "quoted" \ 水流`,
	}
	raw, err := json.Marshal(document)
	if err != nil {
		return "", fmt.Errorf("marshal tool arguments: %w", err)
	}
	if !json.Valid(raw) {
		return "", errors.New("synthetic tool arguments are not valid JSON")
	}
	return string(raw), nil
}

func f2bChunkString(s string, max int) []string {
	var chunks []string
	for len(s) > 0 {
		end := max
		if end > len(s) {
			end = len(s)
		}
		for end > 0 && end < len(s) && !utf8.RuneStart(s[end]) {
			end--
		}
		if end == 0 {
			_, size := utf8.DecodeRuneInString(s)
			end = size
		}
		chunks = append(chunks, s[:end])
		s = s[end:]
	}
	return chunks
}

func f2bReadChunks(wire []byte) [][]byte {
	reads := make([][]byte, 0, (len(wire)+f2bReadSize-1)/f2bReadSize)
	for len(wire) > 0 {
		n := f2bReadSize
		if n > len(wire) {
			n = len(wire)
		}
		reads = append(reads, wire[:n])
		wire = wire[n:]
	}
	return reads
}

func f2bSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum)
}

func f2bInt64Pointer(value int64) *int64 { return &value }

// f2bSemanticSnapshot is the exact client-visible semantic shape used before
// timing. Generated message IDs are checked by prefix and length, while fixed
// source IDs and every counter are kept verbatim. Raw JSON key order and
// default-field spelling are deliberately not part of the snapshot: both
// backends must produce the same semantics, not byte-identical JSON.
type f2bSemanticSnapshot struct {
	Model         string                `json:"model"`
	StartIDPrefix string                `json:"start_id_prefix"`
	StartIDLength int                   `json:"start_id_length"`
	Text          string                `json:"text"`
	TextDeltas    int                   `json:"text_deltas"`
	ToolID        string                `json:"tool_id"`
	ToolName      string                `json:"tool_name"`
	ToolArgs      string                `json:"tool_args"`
	ToolArgDeltas int                   `json:"tool_arg_deltas"`
	Usage         f2bUsageSnapshot      `json:"usage"`
	WireUsage     f2bAnthropicWireUsage `json:"wire_usage"`
	Finish        protocol.Finish       `json:"finish"`
	Terminal      bool                  `json:"terminal"`
	SourceFrames  int                   `json:"source_frames"`
	SourceEvents  int                   `json:"source_events"`
	OutputFrames  int                   `json:"output_frames"`
}

// f2bUsageSnapshot keeps unknown counters as null. Chat's prompt count cannot
// be reconstructed from a Messages stream that carries no cache-write counter,
// so the client event leaves InputTokens unknown rather than inventing zero.
type f2bUsageSnapshot struct {
	InputTokens      *int64 `json:"input_tokens"`
	CachedTokens     *int64 `json:"cached_tokens"`
	CacheWriteTokens *int64 `json:"cache_write_tokens"`
	OutputTokens     *int64 `json:"output_tokens"`
}

type f2bAnthropicWireUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
}

func f2bAnthropicWireUsageFromFrame(raw []byte) f2bAnthropicWireUsage {
	var frame struct {
		Usage f2bAnthropicWireUsage `json:"usage"`
	}
	if json.Unmarshal(raw, &frame) != nil {
		return f2bAnthropicWireUsage{}
	}
	return frame.Usage
}

func f2bSemanticSHA(fixture f2bStreamFixture, startIDPrefix string, startIDLength int) string {
	snapshot := f2bSemanticSnapshot{
		Model:         f2bModel,
		StartIDPrefix: startIDPrefix,
		StartIDLength: startIDLength,
		Text:          fixture.text,
		TextDeltas:    fixture.textDeltas,
		ToolID:        fixture.toolID,
		ToolName:      fixture.toolName,
		ToolArgs:      fixture.toolArgs,
		ToolArgDeltas: fixture.toolArgDeltas,
		Usage: f2bUsageSnapshot{
			CachedTokens: f2bInt64Pointer(fixture.cachedTokens),
			OutputTokens: f2bInt64Pointer(fixture.completionTokens),
		},
		WireUsage: f2bAnthropicWireUsage{
			InputTokens:          f2bInt64Pointer(fixture.promptTokens - fixture.cachedTokens),
			CacheReadInputTokens: f2bInt64Pointer(fixture.cachedTokens),
			OutputTokens:         f2bInt64Pointer(fixture.completionTokens),
		},
		Finish:       fixture.finish,
		Terminal:     true,
		SourceFrames: fixture.inputFrames,
		SourceEvents: fixture.sourceEvents,
		OutputFrames: fixture.outputFrames,
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		panic("sluice: marshal F2b semantic snapshot: " + err.Error())
	}
	return f2bSHA256(raw)
}

func f2bCheckFixture(fixture f2bStreamFixture, wantInputSHA, wantSemanticSHA string) error {
	if fixture.inputBytes > MaxNonStreamResponseBytes {
		return fmt.Errorf("%s fixture is %d bytes, over the aggregate sanity bound %d", fixture.name, fixture.inputBytes, MaxNonStreamResponseBytes)
	}
	if fixture.maxFrame > MaxSSEEventBytes {
		return fmt.Errorf("%s fixture max frame is %d bytes, over %d", fixture.name, fixture.maxFrame, MaxSSEEventBytes)
	}
	if fixture.inputSHA256 != wantInputSHA {
		return fmt.Errorf("%s input SHA-256 = %s, want frozen shape %s", fixture.name, fixture.inputSHA256, wantInputSHA)
	}
	if fixture.semanticSHA != wantSemanticSHA {
		return fmt.Errorf("%s semantic SHA-256 = %s, want frozen shape %s", fixture.name, fixture.semanticSHA, wantSemanticSHA)
	}
	return nil
}

// f2bStreamCodec is the replaceable decoder/encoder boundary. The Go baseline
// binds it to protocol.NewDecoder/NewEncoder; the later FFI comparator binds it
// to the Rust event decoder and encoder while reusing the shared runner,
// observer, writer and frozen fixtures.
type f2bStreamCodec interface {
	NewDecoder() (f2bStreamDecoder, error)
	NewEncoder() (f2bStreamEncoder, error)
}

type f2bStreamDecoder interface {
	Feed([]byte) ([]protocol.Frame, error)
	Close() ([]protocol.Frame, error)
}

type f2bStreamEncoder interface {
	Encode(protocol.Event) ([]byte, error)
	End() ([]byte, error)
}

type f2bGoCodec struct{}

func (f2bGoCodec) NewDecoder() (f2bStreamDecoder, error) { return protocol.NewDecoder(f2bUpstream) }
func (f2bGoCodec) NewEncoder() (f2bStreamEncoder, error) { return protocol.NewEncoder(f2bClient) }

// f2bEventObservation is the shared event-level observation seam. Both the Go
// decoder and the future Rust decoder emit usage/model/finish here; the writer
// remains identical for both backends.
type f2bEventObservation struct {
	model  string
	usage  protocol.Usage
	finish protocol.Finish
}

func (o *f2bEventObservation) observe(event protocol.Event) {
	switch event.Kind {
	case protocol.EventStart:
		if event.Model != "" {
			o.model = event.Model
		}
	case protocol.EventUsage:
		o.usage = f2bMergeProtocolUsage(o.usage, event.Usage)
	case protocol.EventFinish:
		o.finish = event.Finish
	}
}

func f2bMergeProtocolUsage(previous, next protocol.Usage) protocol.Usage {
	pick := func(old, new *int64) *int64 {
		if new != nil {
			return new
		}
		return old
	}
	return protocol.Usage{
		InputTokens:      pick(previous.InputTokens, next.InputTokens),
		CachedTokens:     pick(previous.CachedTokens, next.CachedTokens),
		CacheWriteTokens: pick(previous.CacheWriteTokens, next.CacheWriteTokens),
		OutputTokens:     pick(previous.OutputTokens, next.OutputTokens),
		ReasoningTokens:  pick(previous.ReasoningTokens, next.ReasoningTokens),
	}
}

// f2bRawObservation mirrors the pre-cutover Go gateway's extra model/usage
// parse of each shape-validated native frame. It stays explicit so the FFI
// comparator can disable it when the Rust decoder owns extraction.
type f2bRawObservation struct {
	model responsemodel.Observation
	usage usage.Observation
}

func (o *f2bRawObservation) observe(upstream protocol.ID, frame protocol.Frame) {
	if len(frame.Native) == 0 {
		return
	}
	o.model.ObserveNative(upstream, frame.Native)
	if upstream == protocol.OpenAIChat && frame.Terminal && bytes.Equal(bytes.TrimSpace(frame.Native), []byte("[DONE]")) {
		return
	}
	o.usage = usage.MergeNative(o.usage, usage.NormalizeNative(upstream, frame.Native))
}

type f2bStreamResult struct {
	sourceFrames   int
	sourceEvents   int
	terminal       bool
	bytesBeforeEnd int
	observation    f2bEventObservation
	raw            f2bRawObservation
}

// f2bStreamWriter is the shared sink. It always counts write calls and bytes.
// Complete SSE frames and the exact client wire are only captured off-clock:
// the untimed validation pass enables capture, while the timed benchmark path
// leaves it nil so it never scans frame boundaries and allocates nothing.
type f2bStreamWriter struct {
	writes  int
	bytes   int
	frames  int
	capture *bytes.Buffer
}

func (w *f2bStreamWriter) reset() {
	w.writes, w.bytes, w.frames, w.capture = 0, 0, 0, nil
}

func (w *f2bStreamWriter) write(out []byte) {
	if len(out) == 0 {
		return
	}
	w.writes++
	w.bytes += len(out)
	if w.capture != nil {
		w.frames += f2bCountSSEFrames(out)
		w.capture.Write(out)
	}
}

func f2bCountSSEFrames(out []byte) int {
	frames := 0
	for i := 0; i+1 < len(out); i++ {
		if out[i] == '\n' && out[i+1] == '\n' {
			frames++
			i++
		}
	}
	return frames
}

// f2bRunStream runs one complete upstream stream through the chosen codec and
// the shared observation/writer path. The fixture reads use the production
// 64 KiB transfer size; HTTP, timers, restoration and privacy are outside this
// benchmark on purpose.
func f2bRunStream(fixture *f2bStreamFixture, codec f2bStreamCodec, rawObservation bool, writer *f2bStreamWriter) (f2bStreamResult, error) {
	decoder, err := codec.NewDecoder()
	if err != nil {
		return f2bStreamResult{}, err
	}
	encoder, err := codec.NewEncoder()
	if err != nil {
		return f2bStreamResult{}, err
	}

	var result f2bStreamResult
	process := func(frames []protocol.Frame) error {
		for _, frame := range frames {
			result.sourceFrames++
			if rawObservation {
				result.raw.observe(f2bUpstream, frame)
			}
			for _, event := range frame.Events {
				result.sourceEvents++
				result.observation.observe(event)
				out, err := encoder.Encode(event)
				if err != nil {
					return fmt.Errorf("encode event: %w", err)
				}
				writer.write(out)
			}
			if frame.Terminal {
				result.terminal = true
			}
		}
		return nil
	}

	for _, read := range fixture.reads {
		frames, err := decoder.Feed(read)
		if err != nil {
			return result, fmt.Errorf("decode feed: %w", err)
		}
		if err := process(frames); err != nil {
			return result, err
		}
	}
	frames, err := decoder.Close()
	if err != nil {
		return result, fmt.Errorf("decode close: %w", err)
	}
	if err := process(frames); err != nil {
		return result, err
	}
	// Record what the incremental encoder has already delivered before End, so
	// validation can assert streaming output rather than a single final flush.
	result.bytesBeforeEnd = writer.bytes
	end, err := encoder.End()
	if err != nil {
		return result, fmt.Errorf("encode end: %w", err)
	}
	writer.write(end)
	return result, nil
}

// f2bValidateGoBaseline decodes the exact client wire once before timing. It
// asserts the frozen input shape, nonempty output, every text/tool delta,
// preserved tool ID and usage counters, a valid finish and the terminal frame.
// It returns the validated per-operation write and byte totals that the timed
// path checks without rescanning SSE frame boundaries.
func f2bValidateGoBaseline(tb testing.TB, fixture *f2bStreamFixture) (outputWrites, outputBytes int) {
	tb.Helper()
	capture := &bytes.Buffer{}
	writer := &f2bStreamWriter{capture: capture}
	result, err := f2bRunStream(fixture, f2bGoCodec{}, true, writer)
	if err != nil {
		tb.Fatalf("%s: run baseline: %v", fixture.name, err)
	}
	if result.sourceFrames != fixture.inputFrames {
		tb.Fatalf("%s: decoded %d source frames, want %d", fixture.name, result.sourceFrames, fixture.inputFrames)
	}
	if result.sourceEvents != fixture.sourceEvents {
		tb.Fatalf("%s: decoded %d source events, want %d", fixture.name, result.sourceEvents, fixture.sourceEvents)
	}
	if !result.terminal {
		tb.Fatalf("%s: source terminal was not observed", fixture.name)
	}
	if writer.frames != fixture.outputFrames {
		tb.Fatalf("%s: wrote %d client frames, want %d", fixture.name, writer.frames, fixture.outputFrames)
	}
	if writer.writes == 0 || writer.writes > writer.frames {
		tb.Fatalf("%s: counted %d client writes for %d frames", fixture.name, writer.writes, writer.frames)
	}
	if writer.bytes == 0 || capture.Len() == 0 {
		tb.Fatalf("%s: client output is empty", fixture.name)
	}
	if writer.bytes != capture.Len() {
		tb.Fatalf("%s: counted %d client bytes, captured %d", fixture.name, writer.bytes, capture.Len())
	}
	if result.bytesBeforeEnd == 0 {
		tb.Fatalf("%s: encoder delivered no client payload before End", fixture.name)
	}
	if fixture.inputSHA256 != f2bSHA256(fixture.wire) {
		tb.Fatalf("%s: input hash changed during the benchmark", fixture.name)
	}
	if fixture.maxFrame > MaxSSEEventBytes {
		tb.Fatalf("%s: max frame %d over %d", fixture.name, fixture.maxFrame, MaxSSEEventBytes)
	}

	if result.observation.model != f2bModel {
		tb.Fatalf("%s: observed model %q, want %q", fixture.name, result.observation.model, f2bModel)
	}
	if result.observation.finish != fixture.finish {
		tb.Fatalf("%s: observed finish %q, want %q", fixture.name, result.observation.finish, fixture.finish)
	}
	if got := f2bUsageValues(result.observation.usage); got != [2]int64{fixture.promptTokens, fixture.completionTokens} {
		tb.Fatalf("%s: event usage = %v, want [%d %d]", fixture.name, got, fixture.promptTokens, fixture.completionTokens)
	}
	if result.observation.usage.CachedTokens == nil || *result.observation.usage.CachedTokens != fixture.cachedTokens {
		tb.Fatalf("%s: event cached tokens = %v, want %d", fixture.name, result.observation.usage.CachedTokens, fixture.cachedTokens)
	}
	if result.raw.model.ReturnedModel != f2bModel {
		tb.Fatalf("%s: raw model = %q, want %q", fixture.name, result.raw.model.ReturnedModel, f2bModel)
	}
	if got := f2bUsageObservationValues(result.raw.usage); got != [2]int64{fixture.promptTokens, fixture.completionTokens} {
		tb.Fatalf("%s: raw usage = %v, want [%d %d]", fixture.name, got, fixture.promptTokens, fixture.completionTokens)
	}
	if result.raw.usage.Usage.CachedTokens == nil || *result.raw.usage.Usage.CachedTokens != fixture.cachedTokens {
		tb.Fatalf("%s: raw cached tokens = %v, want %d", fixture.name, result.raw.usage.Usage.CachedTokens, fixture.cachedTokens)
	}

	decoder, err := protocol.NewDecoder(f2bClient)
	if err != nil {
		tb.Fatalf("new client decoder: %v", err)
	}
	var (
		startID        string
		model          string
		text           strings.Builder
		toolID         string
		toolName       string
		toolArgs       strings.Builder
		textDeltas     int
		toolArgDeltas  int
		outputEvents   int
		outputTerminal bool
		outputUsage    protocol.Usage
		wireUsage      f2bAnthropicWireUsage
		outputFinish   protocol.Finish
	)
	consume := func(frames []protocol.Frame) {
		for _, frame := range frames {
			if frame.Terminal {
				outputTerminal = true
			}
			for _, event := range frame.Events {
				outputEvents++
				switch event.Kind {
				case protocol.EventStart:
					startID, model = event.ID, event.Model
				case protocol.EventText:
					textDeltas++
					text.WriteString(event.Text)
				case protocol.EventToolStart:
					toolID, toolName = event.ID, event.Name
				case protocol.EventToolArgs:
					toolArgDeltas++
					toolArgs.WriteString(event.Text)
				case protocol.EventUsage:
					outputUsage = f2bMergeProtocolUsage(outputUsage, event.Usage)
					if len(frame.Native) != 0 {
						wireUsage = f2bAnthropicWireUsageFromFrame(frame.Native)
					}
				case protocol.EventFinish:
					outputFinish = event.Finish
				}
			}
		}
	}
	frames, err := decoder.Feed(capture.Bytes())
	if err != nil {
		tb.Fatalf("%s: client wire decode: %v", fixture.name, err)
	}
	consume(frames)
	frames, err = decoder.Close()
	if err != nil {
		tb.Fatalf("%s: client wire close: %v", fixture.name, err)
	}
	consume(frames)

	if model != f2bModel {
		tb.Fatalf("%s: client model %q, want %q", fixture.name, model, f2bModel)
	}
	prefix, length := f2bGeneratedIDShape(startID, "msg_")
	if prefix != "msg" || length != 28 {
		tb.Fatalf("%s: generated message ID %q is not the frozen msg_ shape", fixture.name, startID)
	}
	if text.String() != fixture.text {
		tb.Fatalf("%s: client text is not the source text (%d vs %d bytes)", fixture.name, text.Len(), len(fixture.text))
	}
	if textDeltas != fixture.textDeltas {
		tb.Fatalf("%s: client text deltas = %d, want %d", fixture.name, textDeltas, fixture.textDeltas)
	}
	if toolID != fixture.toolID || toolName != fixture.toolName {
		tb.Fatalf("%s: client tool = %q/%q, want %q/%q", fixture.name, toolID, toolName, fixture.toolID, fixture.toolName)
	}
	if toolArgs.String() != fixture.toolArgs {
		tb.Fatalf("%s: client tool arguments are not the source arguments (%d vs %d bytes)", fixture.name, toolArgs.Len(), len(fixture.toolArgs))
	}
	if toolArgDeltas != fixture.toolArgDeltas {
		tb.Fatalf("%s: client tool argument deltas = %d, want %d", fixture.name, toolArgDeltas, fixture.toolArgDeltas)
	}
	if outputUsage.InputTokens != nil {
		tb.Fatalf("%s: client event invented a full input count %d", fixture.name, *outputUsage.InputTokens)
	}
	if outputUsage.CachedTokens == nil || *outputUsage.CachedTokens != fixture.cachedTokens {
		tb.Fatalf("%s: client cached tokens = %v, want %d", fixture.name, outputUsage.CachedTokens, fixture.cachedTokens)
	}
	if outputUsage.CacheWriteTokens != nil {
		tb.Fatalf("%s: client invented a cache-write count %d", fixture.name, *outputUsage.CacheWriteTokens)
	}
	if outputUsage.OutputTokens == nil || *outputUsage.OutputTokens != fixture.completionTokens {
		tb.Fatalf("%s: client output tokens = %v, want %d", fixture.name, outputUsage.OutputTokens, fixture.completionTokens)
	}
	wantUncached := fixture.promptTokens - fixture.cachedTokens
	if wireUsage.InputTokens == nil || *wireUsage.InputTokens != wantUncached {
		tb.Fatalf("%s: client wire input_tokens = %v, want %d", fixture.name, wireUsage.InputTokens, wantUncached)
	}
	if wireUsage.CacheReadInputTokens == nil || *wireUsage.CacheReadInputTokens != fixture.cachedTokens {
		tb.Fatalf("%s: client wire cache_read_input_tokens = %v, want %d", fixture.name, wireUsage.CacheReadInputTokens, fixture.cachedTokens)
	}
	if wireUsage.CacheCreationInputTokens != nil {
		tb.Fatalf("%s: client wire invented cache_creation_input_tokens=%d", fixture.name, *wireUsage.CacheCreationInputTokens)
	}
	if wireUsage.OutputTokens == nil || *wireUsage.OutputTokens != fixture.completionTokens {
		tb.Fatalf("%s: client wire output_tokens = %v, want %d", fixture.name, wireUsage.OutputTokens, fixture.completionTokens)
	}
	if outputFinish != fixture.finish {
		tb.Fatalf("%s: client finish %q, want %q", fixture.name, outputFinish, fixture.finish)
	}
	if !outputTerminal {
		tb.Fatalf("%s: client terminal was not observed", fixture.name)
	}
	if outputEvents != fixture.sourceEvents {
		tb.Fatalf("%s: client events = %d, want %d", fixture.name, outputEvents, fixture.sourceEvents)
	}

	snapshot := f2bSemanticSnapshot{
		Model:         model,
		StartIDPrefix: prefix,
		StartIDLength: length,
		Text:          text.String(),
		TextDeltas:    textDeltas,
		ToolID:        toolID,
		ToolName:      toolName,
		ToolArgs:      toolArgs.String(),
		ToolArgDeltas: toolArgDeltas,
		Usage: f2bUsageSnapshot{
			InputTokens:      outputUsage.InputTokens,
			CachedTokens:     outputUsage.CachedTokens,
			CacheWriteTokens: outputUsage.CacheWriteTokens,
			OutputTokens:     outputUsage.OutputTokens,
		},
		WireUsage:    wireUsage,
		Finish:       outputFinish,
		Terminal:     outputTerminal,
		SourceFrames: result.sourceFrames,
		SourceEvents: result.sourceEvents,
		OutputFrames: writer.frames,
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		tb.Fatalf("%s: marshal semantic snapshot: %v", fixture.name, err)
	}
	if got := f2bSHA256(raw); got != fixture.semanticSHA {
		tb.Fatalf("%s: semantic SHA-256 = %s, want frozen shape %s", fixture.name, got, fixture.semanticSHA)
	}
	return writer.writes, writer.bytes
}

func f2bUsageValues(u protocol.Usage) [2]int64 {
	var out [2]int64
	if u.InputTokens != nil {
		out[0] = *u.InputTokens
	}
	if u.OutputTokens != nil {
		out[1] = *u.OutputTokens
	}
	return out
}

func f2bUsageObservationValues(o usage.Observation) [2]int64 {
	var out [2]int64
	if o.Usage.PromptTokens != nil {
		out[0] = *o.Usage.PromptTokens
	}
	if o.Usage.OutputTokens != nil {
		out[1] = *o.Usage.OutputTokens
	}
	return out
}

func f2bGeneratedIDShape(id, prefix string) (string, int) {
	if !strings.HasPrefix(id, prefix) {
		return "", len(id)
	}
	return strings.TrimSuffix(prefix, "_"), len(id)
}

// BenchmarkF2bConversationStreamGoBaseline measures the real Go native
// Chat -> Messages stream path before any Rust replacement. It is the reference
// the FFI comparator will run against the same frozen fixtures.
func BenchmarkF2bConversationStreamGoBaseline(b *testing.B) {
	fixtures := f2bStreamFixtures(b)
	for i := range fixtures {
		fixture := fixtures[i]
		b.Run(fixture.name, func(b *testing.B) {
			f2bBenchmarkGoStream(b, &fixture)
		})
	}
}

// BenchmarkF2bConversationStreamLargeTransfer is the independent large-transfer
// workload. It keeps the compact text and 512-byte tool shapes above untouched
// and runs the same >1 MiB tool document with 64 KiB argument fragments read in
// 64 KiB transfers, so frames cross the production read-buffer boundary.
func BenchmarkF2bConversationStreamLargeTransfer(b *testing.B) {
	fixture := f2bLargeTransferFixture(b)
	b.Run(fixture.name, func(b *testing.B) {
		f2bBenchmarkGoStream(b, &fixture)
	})
}

// f2bBenchmarkGoStream is the shared timed body for one frozen workload. The
// untimed run returns the validated per-operation write and byte totals; the
// timed loop checks those counts without scanning SSE frame boundaries.
func f2bBenchmarkGoStream(b *testing.B, fixture *f2bStreamFixture) {
	b.Helper()
	outputWrites, outputBytes := f2bValidateGoBaseline(b, fixture)
	if b.N == 1 {
		b.Logf("fixture=%s upstream=openai-chat client=anthropic-messages input-frames=%d input-bytes=%d max-frame=%d events=%d output-frames=%d output-writes=%d output-bytes=%d input-sha256=%s semantic-sha256=%s",
			fixture.name, fixture.inputFrames, fixture.inputBytes, fixture.maxFrame, fixture.sourceEvents, fixture.outputFrames, outputWrites, outputBytes, fixture.inputSHA256, fixture.semanticSHA)
	}
	// Drop validation garbage before the framework resets its allocation
	// counters. This keeps GC work caused by setup out of the timed loop.
	runtime.GC()

	b.ReportAllocs()
	b.ResetTimer()
	var writer f2bStreamWriter
	for n := 0; n < b.N; n++ {
		writer.reset()
		result, err := f2bRunStream(fixture, f2bGoCodec{}, true, &writer)
		if err != nil {
			b.Fatalf("%s: run baseline: %v", fixture.name, err)
		}
		if result.sourceFrames != fixture.inputFrames || result.sourceEvents != fixture.sourceEvents ||
			!result.terminal || writer.writes != outputWrites || writer.bytes != outputBytes {
			b.Fatalf("%s: invalid stream result frames=%d/%d events=%d/%d terminal=%v writes=%d/%d bytes=%d/%d",
				fixture.name, result.sourceFrames, fixture.inputFrames, result.sourceEvents, fixture.sourceEvents,
				result.terminal, writer.writes, outputWrites, writer.bytes, outputBytes)
		}
	}
	elapsed := b.Elapsed()
	b.StopTimer()

	totalSourceFrames := b.N * fixture.inputFrames
	b.ReportMetric(float64(fixture.inputFrames), "frames/op")
	b.ReportMetric(float64(fixture.sourceEvents), "events/op")
	b.ReportMetric(float64(fixture.outputFrames), "out-frames/op")
	b.ReportMetric(float64(fixture.inputBytes), "input-B/op")
	b.ReportMetric(float64(fixture.maxFrame), "max-frame-B/op")
	b.ReportMetric(float64(outputBytes), "output-B/op")
	if totalSourceFrames > 0 {
		b.ReportMetric(float64(elapsed.Nanoseconds())/float64(totalSourceFrames), "ns/frame")
	}
}

// Frozen full input shapes. These hashes and counts identify the exact wire the
// Rust comparator must consume; changing the generator requires deliberately
// updating them. The large-transfer shape has its own pair and is only used by
// BenchmarkF2bConversationStreamLargeTransfer.
const (
	f2bTextInputSHA256         = "2cef633a9006491453dcc2bd899ed57d59e3b5ddf8d7b7ef7995c5c0156957a7"
	f2bToolInputSHA256         = "b9d9d0a04da6ee177d796b7d7690a83156b8fccc4d52adb00e5ec76701f005d6"
	f2bLargeToolInputSHA256    = "9c66fac9aefb6429621be2069a89a1c5d407abd79190a9053a62e980d7039505"
	f2bTextSemanticSHA256      = "7738ccf7d730c2514fbfedc8ce0f3bf1f9f446c7488f00cec5599e435b4960fb"
	f2bToolSemanticSHA256      = "65638d685afcbfa15002bccdd6317808c66a65e90246fcada5e6ca2b379985e4"
	f2bLargeToolSemanticSHA256 = "27db1585dc059b8fb683528a9c2fba32f1dbcb8a91d263b57ed7dfa3c783feef"
)
