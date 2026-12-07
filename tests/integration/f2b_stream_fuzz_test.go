package integration

// F2b generated stream fuzz differential (temporary, pre-cutover).
//
// This file is test-only. It complements the deterministic generated-frame
// check in f2b_stream_differential_test.go with a fuzz target that derives both
// the source frame sequence and every read boundary from the fuzz input. The
// compared seam is the frozen Go protocol decoder/encoder and the linked Rust
// event codec, not the gateway or the production response path.
//
// The generated grammar is deliberately small and bounded:
//
//   - every conversation protocol pair is selectable, except the settled
//     stateless same-protocol Responses passthrough (that pair stays in Go and
//     is covered by the binary harness, so the fuzz target maps it to a
//     different target instead of comparing a path production does not use);
//   - a source sequence always has a start/text group, and optionally a
//     thinking group, a tool-call group and a usage observation;
//   - the terminal is either genuine, dropped (valid-prefix truncation),
//     replaced by the source protocol's native upstream error frame, or
//     followed by a malformed frame;
//   - four-byte offset windows truncate the complete source body before any
//     read and produce random cut positions across the whole retained body
//     (including duplicate positions, which become empty reads, and adjacent
//     positions, which become single-byte reads), or a bounded byte-wise
//     schedule.
//
// Caps are fixed by the constants below. The fuzz input is truncated to the
// input cap, the generated body is bounded by the fixed frame grammar, chunk
// count is capped, and emitted client bytes/frames are checked before the
// comparison. Go's own -fuzztime bounds the number of fuzz iterations.
//
// Opt-in:
//
//	SLUICE_F2B_STREAM_FUZZ=1 go test ./tests/integration \
//	  -run '^$' -fuzz '^FuzzF2bStreamDifferential$' -fuzztime 60s
//
// The seed corpus runs with the target in normal test mode:
//
//	SLUICE_F2B_STREAM_FUZZ=1 go test ./tests/integration \
//	  -run '^FuzzF2bStreamDifferential$' -count=1 -v
//
// No difference is skipped, filtered, or normalized into equality. The shared
// seam comparator checks the typed failure category, the client terminal fact,
// and every ordered client frame (including an unterminated partial tail), so a
// failure reports the preserved valid prefix as well as the exact error kind.
// If a specimen fails, the fuzz engine writes the replayable input under
// testdata/fuzz/FuzzF2bStreamDifferential/ and the failure message includes the
// protocol pair, flags, source body and chunk sizes. A corpus entry that still
// mismatches is preserved and rerun, never skipped.

import (
	"encoding/binary"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"sluice/internal/decisions"
	"sluice/internal/protocol"
)

const (
	f2bStreamFuzzEnv       = "SLUICE_F2B_STREAM_FUZZ"
	f2bFuzzMaxInputBytes   = 4096
	f2bFuzzMaxSourceBytes  = 64 << 10
	f2bFuzzMaxClientBytes  = 256 << 10
	f2bFuzzMaxSourceFrames = 32
	f2bFuzzMaxFrames       = 64
	f2bFuzzMaxChunks       = 64
	f2bFuzzScriptBytes     = 4
	f2bFuzzOffsetBytes     = 4
)

type f2bFuzzOptions struct {
	source protocol.ID
	target protocol.ID

	thinking     bool
	tool         bool
	usage        bool
	extraText    bool
	errorFrame   bool
	malformed    bool
	dropTerminal bool
	byteCuts     bool

	truncateMode byte
}

// FuzzF2bStreamDifferential drives both codecs with the same fuzz-derived
// source sequence, truncation and read partitions. It is opt-in so the default
// test entry stays unchanged.
func FuzzF2bStreamDifferential(f *testing.F) {
	if os.Getenv(f2bStreamFuzzEnv) != "1" {
		f.Skipf("NOT_RUN: set %s=1 to fuzz the frozen Go stream codec against the linked Rust event codec on generated frames and read partitions", f2bStreamFuzzEnv)
	}
	if err := decisions.Verify(); err != nil {
		f.Fatalf("linked Rust candidate is unavailable or stale: %v", err)
	}
	if got := decisions.EventCodecFormat(); got != decisions.EventCodecFormatVersion {
		f.Fatalf("linked Rust event codec format=%d want %d", got, decisions.EventCodecFormatVersion)
	}
	for _, seed := range f2bFuzzSeeds() {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > f2bFuzzMaxInputBytes {
			raw = raw[:f2bFuzzMaxInputBytes]
		}
		opts := f2bFuzzDecodeScript(raw)
		body, err := f2bFuzzSourceBody(opts)
		if err != nil {
			t.Fatalf("generate %s source body: %v", opts.source, err)
		}
		if len(body) > f2bFuzzMaxSourceBytes {
			t.Fatalf("generated source body is %d bytes, over the %d-byte cap", len(body), f2bFuzzMaxSourceBytes)
		}
		if frames := len(f2bParseStreamFrames(opts.source, body)); frames > f2bFuzzMaxSourceFrames {
			t.Fatalf("generated %d source frames, over the %d-frame cap", frames, f2bFuzzMaxSourceFrames)
		}
		body = f2bFuzzTruncate(body, opts, raw)
		chunks := f2bFuzzChunks(body, opts, raw)
		if len(chunks) > f2bFuzzMaxChunks {
			t.Fatalf("generated %d read chunks, over the %d-chunk cap", len(chunks), f2bFuzzMaxChunks)
		}
		c := f2bSeamCase{
			id:       fmt.Sprintf("fuzz-%016x", uint64(f2bSeed(string(raw)))),
			upstream: opts.source,
			client:   opts.target,
			model:    protocolWireModel,
			body:     body,
			origin:   "fuzz",
		}
		goResult := f2bRunGoSeam(t, &c, chunks)
		rustResult := f2bRunRustSeam(t, &c, chunks)
		for _, side := range []struct {
			name   string
			result f2bSeamResult
		}{
			{"Go", goResult},
			{"Rust", rustResult},
		} {
			if len(side.result.body) > f2bFuzzMaxClientBytes {
				t.Fatalf("%s emitted %d client bytes, over the %d-byte cap", side.name, len(side.result.body), f2bFuzzMaxClientBytes)
			}
			if frames := len(f2bParseStreamFrames(opts.target, side.result.body)); frames > f2bFuzzMaxFrames {
				t.Fatalf("%s emitted %d client frames, over the %d-frame cap", side.name, frames, f2bFuzzMaxFrames)
			}
		}
		diffs := f2bCompareSeamResults(t, &c, goResult, rustResult, f2bUpstreamIDsForBody(opts.source, true, body))
		if len(diffs) != 0 {
			t.Fatalf("F2b stream fuzz mismatch: %s\n%s", diffs[0], f2bFuzzDiagnostic(raw, opts, body, chunks, goResult, rustResult))
		}
	})
}

func f2bFuzzDecodeScript(raw []byte) f2bFuzzOptions {
	all := protocolConversationDescriptors()
	opts := f2bFuzzOptions{
		source: all[0].ID,
		target: all[1%len(all)].ID,
	}
	if len(raw) > 0 {
		opts.source = all[int(raw[0])%len(all)].ID
	}
	if len(raw) > 1 {
		opts.target = all[int(raw[1])%len(all)].ID
	}
	if opts.source == protocol.OpenAIResponses && opts.target == protocol.OpenAIResponses {
		// The settled boundary keeps stateless same-protocol Responses
		// passthrough in Go. It is not an event-codec pair, so generate a
		// different pair rather than comparing a path production never uses.
		opts.target = protocol.OpenAIChat
	}
	if len(raw) > 2 {
		flags := raw[2]
		opts.thinking = flags&1 != 0
		opts.tool = flags&2 != 0
		opts.usage = flags&4 != 0
		opts.extraText = flags&8 != 0
		opts.errorFrame = flags&16 != 0
		opts.malformed = flags&32 != 0
		opts.dropTerminal = flags&64 != 0
		opts.byteCuts = flags&128 != 0
	}
	if len(raw) > 3 {
		opts.truncateMode = raw[3] % 4
	}
	return opts
}

func f2bFuzzSourceBody(opts f2bFuzzOptions) ([]byte, error) {
	var full []byte
	var err error
	switch opts.source {
	case protocol.OpenAIChat:
		full, err = f2bFuzzChatBody(opts)
	case protocol.OpenAIResponses:
		full, err = f2bFuzzResponsesBody(opts)
	case protocol.AnthropicMessages:
		full, err = f2bFuzzAnthropicBody(opts)
	case protocol.Gemini:
		full, err = f2bFuzzGeminiBody(opts)
	case protocol.Ollama:
		full, err = f2bFuzzOllamaBody(opts)
	default:
		err = fmt.Errorf("unsupported source protocol %q", opts.source)
	}
	if err != nil {
		return nil, err
	}
	if len(full) == 0 {
		return nil, fmt.Errorf("empty generated body for %s", opts.source)
	}
	// The error kind is the strongest terminal signal, so an upstream error
	// wins over a malformed suffix and over a plain dropped terminal.
	switch {
	case opts.errorFrame:
		body := f2bEmbedUpstreamError(opts.source, full)
		if len(body) == 0 {
			return nil, fmt.Errorf("cannot embed a native upstream error for %s", opts.source)
		}
		return body, nil
	case opts.malformed:
		body := f2bDropTerminalFrame(opts.source, full)
		if len(body) == 0 {
			return nil, fmt.Errorf("cannot drop the terminal before a malformed frame for %s", opts.source)
		}
		return append(body, f2bFuzzMalformedFrame(opts.source)...), nil
	case opts.dropTerminal:
		body := f2bDropTerminalFrame(opts.source, full)
		if len(body) == 0 {
			return nil, fmt.Errorf("cannot drop the terminal for %s", opts.source)
		}
		return body, nil
	}
	return full, nil
}

func f2bFuzzChatBody(opts f2bFuzzOptions) ([]byte, error) {
	const id = "chatcmpl-fuzz"
	frame := func(delta, finish string) string {
		return fmt.Sprintf("data: {\"id\":%q,\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":%q,\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":%s}]}\n\n",
			id, protocolWireModel, delta, finish)
	}
	var body strings.Builder
	body.WriteString(frame(`{"role":"assistant","content":"A0"}`, "null"))
	if opts.thinking {
		body.WriteString(frame(`{"reasoning_content":"think-0"}`, "null"))
	}
	body.WriteString(frame(`{"content":"A1"}`, "null"))
	if opts.extraText {
		body.WriteString(frame(`{"content":"A2"}`, "null"))
	}
	finish := `"stop"`
	if opts.tool {
		body.WriteString(frame(`{"tool_calls":[{"index":0,"id":"call_fuzz","type":"function","function":{"name":"lookup","arguments":"{\"pa"}}]}`, "null"))
		body.WriteString(frame(`{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"x\"}"}}]}`, "null"))
		finish = `"tool_calls"`
	}
	body.WriteString(frame(`{}`, finish))
	if opts.usage {
		body.WriteString(fmt.Sprintf("data: {\"id\":%q,\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":%q,\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4,\"total_tokens\":7}}\n\n",
			id, protocolWireModel))
	}
	body.WriteString("data: [DONE]\n\n")
	return []byte(body.String()), nil
}

func f2bFuzzResponsesBody(opts f2bFuzzOptions) ([]byte, error) {
	var body strings.Builder
	seq := 0
	nextSeq := func() int {
		value := seq
		seq++
		return value
	}
	event := func(name, data string) {
		body.WriteString("event: ")
		body.WriteString(name)
		body.WriteString("\ndata: ")
		body.WriteString(data)
		body.WriteString("\n\n")
	}

	event("response.created", fmt.Sprintf(`{"type":"response.created","sequence_number":%d,"response":{"id":"resp_fuzz","object":"response","model":%q,"status":"in_progress","output":[]}}`,
		nextSeq(), protocolWireModel))

	outputIndex := 0
	text := "A0A1"
	if opts.extraText {
		text += "A2"
	}
	var output []string
	if opts.thinking {
		event("response.output_item.added", fmt.Sprintf(`{"type":"response.output_item.added","sequence_number":%d,"output_index":%d,"item":{"type":"reasoning","id":"rs_fuzz","status":"in_progress","summary":[]}}`,
			nextSeq(), outputIndex))
		event("response.reasoning_summary_text.delta", fmt.Sprintf(`{"type":"response.reasoning_summary_text.delta","sequence_number":%d,"item_id":"rs_fuzz","output_index":%d,"summary_index":0,"delta":"think-0"}`,
			nextSeq(), outputIndex))
		event("response.reasoning_summary_text.done", fmt.Sprintf(`{"type":"response.reasoning_summary_text.done","sequence_number":%d,"item_id":"rs_fuzz","output_index":%d,"summary_index":0,"text":"think-0"}`,
			nextSeq(), outputIndex))
		event("response.output_item.done", fmt.Sprintf(`{"type":"response.output_item.done","sequence_number":%d,"output_index":%d,"item":{"type":"reasoning","id":"rs_fuzz","status":"completed","summary":[{"type":"summary_text","text":"think-0"}]}}`,
			nextSeq(), outputIndex))
		output = append(output, `{"type":"reasoning","id":"rs_fuzz","status":"completed","summary":[{"type":"summary_text","text":"think-0"}]}`)
		outputIndex++
	}

	messageIndex := outputIndex
	event("response.output_item.added", fmt.Sprintf(`{"type":"response.output_item.added","sequence_number":%d,"output_index":%d,"item":{"type":"message","id":"msg_fuzz","status":"in_progress","role":"assistant","content":[]}}`,
		nextSeq(), messageIndex))
	event("response.content_part.added", fmt.Sprintf(`{"type":"response.content_part.added","sequence_number":%d,"item_id":"msg_fuzz","output_index":%d,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}`,
		nextSeq(), messageIndex))
	event("response.output_text.delta", fmt.Sprintf(`{"type":"response.output_text.delta","sequence_number":%d,"item_id":"msg_fuzz","output_index":%d,"content_index":0,"delta":"A0"}`,
		nextSeq(), messageIndex))
	event("response.output_text.delta", fmt.Sprintf(`{"type":"response.output_text.delta","sequence_number":%d,"item_id":"msg_fuzz","output_index":%d,"content_index":0,"delta":"A1"}`,
		nextSeq(), messageIndex))
	if opts.extraText {
		event("response.output_text.delta", fmt.Sprintf(`{"type":"response.output_text.delta","sequence_number":%d,"item_id":"msg_fuzz","output_index":%d,"content_index":0,"delta":"A2"}`,
			nextSeq(), messageIndex))
	}
	event("response.output_text.done", fmt.Sprintf(`{"type":"response.output_text.done","sequence_number":%d,"item_id":"msg_fuzz","output_index":%d,"content_index":0,"text":%q}`,
		nextSeq(), messageIndex, text))
	event("response.content_part.done", fmt.Sprintf(`{"type":"response.content_part.done","sequence_number":%d,"item_id":"msg_fuzz","output_index":%d,"content_index":0,"part":{"type":"output_text","text":%q,"annotations":[]}}`,
		nextSeq(), messageIndex, text))
	event("response.output_item.done", fmt.Sprintf(`{"type":"response.output_item.done","sequence_number":%d,"output_index":%d,"item":{"type":"message","id":"msg_fuzz","status":"completed","role":"assistant","content":[{"type":"output_text","text":%q,"annotations":[]}]}}`,
		nextSeq(), messageIndex, text))
	output = append(output, fmt.Sprintf(`{"type":"message","id":"msg_fuzz","status":"completed","role":"assistant","content":[{"type":"output_text","text":%q,"annotations":[]}]}`, text))
	outputIndex++

	if opts.tool {
		toolIndex := outputIndex
		event("response.output_item.added", fmt.Sprintf(`{"type":"response.output_item.added","sequence_number":%d,"output_index":%d,"item":{"type":"function_call","id":"fc_fuzz","call_id":"call_fuzz","name":"lookup","arguments":"","status":"in_progress"}}`,
			nextSeq(), toolIndex))
		event("response.function_call_arguments.delta", fmt.Sprintf(`{"type":"response.function_call_arguments.delta","sequence_number":%d,"item_id":"fc_fuzz","output_index":%d,"delta":"{\"pa\""}`,
			nextSeq(), toolIndex))
		event("response.function_call_arguments.delta", fmt.Sprintf(`{"type":"response.function_call_arguments.delta","sequence_number":%d,"item_id":"fc_fuzz","output_index":%d,"delta":":\"th\"}"}`,
			nextSeq(), toolIndex))
		event("response.function_call_arguments.done", fmt.Sprintf(`{"type":"response.function_call_arguments.done","sequence_number":%d,"item_id":"fc_fuzz","output_index":%d,"arguments":"{\"pa\":\"th\"}"}`,
			nextSeq(), toolIndex))
		event("response.output_item.done", fmt.Sprintf(`{"type":"response.output_item.done","sequence_number":%d,"output_index":%d,"item":{"type":"function_call","id":"fc_fuzz","call_id":"call_fuzz","name":"lookup","arguments":"{\"pa\":\"th\"}","status":"completed"}}`,
			nextSeq(), toolIndex))
		output = append(output, `{"type":"function_call","id":"fc_fuzz","call_id":"call_fuzz","name":"lookup","arguments":"{\"pa\":\"th\"}","status":"completed"}`)
		outputIndex++
	}

	usage := ""
	if opts.usage {
		usage = `,"usage":{"input_tokens":3,"output_tokens":4}`
	}
	event("response.completed", fmt.Sprintf(`{"type":"response.completed","sequence_number":%d,"response":{"id":"resp_fuzz","object":"response","status":"completed","model":%q,"output":[%s]%s}}`,
		nextSeq(), protocolWireModel, strings.Join(output, ","), usage))
	return []byte(body.String()), nil
}

func f2bFuzzAnthropicBody(opts f2bFuzzOptions) ([]byte, error) {
	var body strings.Builder
	event := func(name, data string) {
		body.WriteString("event: ")
		body.WriteString(name)
		body.WriteString("\ndata: ")
		body.WriteString(data)
		body.WriteString("\n\n")
	}
	message := fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_fuzz","model":%q,"role":"assistant","content":[]`, protocolWireModel)
	if opts.usage {
		message += `,"usage":{"input_tokens":3,"output_tokens":0}`
	}
	message += "}}"
	event("message_start", message)

	index := 0
	if opts.thinking {
		event("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"thinking","thinking":""}}`, index))
		event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"thinking_delta","thinking":"think-0"}}`, index))
		event("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, index))
		index++
	}

	textIndex := index
	event("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, textIndex))
	event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":"A0"}}`, textIndex))
	event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":"A1"}}`, textIndex))
	if opts.extraText {
		event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":"A2"}}`, textIndex))
	}
	event("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, textIndex))
	index++

	stopReason := "end_turn"
	if opts.tool {
		toolIndex := index
		event("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"toolu_fuzz","name":"lookup","input":{}}}`, toolIndex))
		event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":"{\"pa"}}`, toolIndex))
		event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":"th\":\"x\"}"}}`, toolIndex))
		event("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, toolIndex))
		index++
		stopReason = "tool_use"
	}

	messageDelta := fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q}`, stopReason)
	if opts.usage {
		messageDelta += `,"usage":{"output_tokens":4}`
	}
	messageDelta += "}"
	event("message_delta", messageDelta)
	event("message_stop", `{"type":"message_stop"}`)
	return []byte(body.String()), nil
}

func f2bFuzzGeminiBody(opts f2bFuzzOptions) ([]byte, error) {
	var body strings.Builder
	chunk := func(candidates string, usage string) {
		body.WriteString("data: {\"candidates\":[")
		body.WriteString(candidates)
		body.WriteString("]")
		if usage != "" {
			body.WriteString(",\"usageMetadata\":")
			body.WriteString(usage)
		}
		body.WriteString(fmt.Sprintf(",\"modelVersion\":%q}\n\n", protocolWireModel))
	}
	text := func(value string, thought bool) string {
		if thought {
			return fmt.Sprintf(`{"content":{"role":"model","parts":[{"text":%q,"thought":true}]},"index":0}`, value)
		}
		return fmt.Sprintf(`{"content":{"role":"model","parts":[{"text":%q}]},"index":0}`, value)
	}

	chunk(text("A0", false), "")
	if opts.thinking {
		chunk(text("think-0", true), "")
	}
	chunk(text("A1", false), "")
	if opts.extraText {
		chunk(text("A2", false), "")
	}
	if opts.tool {
		chunk(`{"content":{"role":"model","parts":[{"functionCall":{"id":"call_fuzz","name":"lookup","args":{"pa":"th"}}}]},"index":0}`, "")
	}
	usage := ""
	if opts.usage {
		usage = `{"promptTokenCount":3,"candidatesTokenCount":4,"totalTokenCount":7}`
	}
	chunk(`{"content":{"role":"model","parts":[]},"finishReason":"STOP","index":0}`, usage)
	return []byte(body.String()), nil
}

func f2bFuzzOllamaBody(opts f2bFuzzOptions) ([]byte, error) {
	var body strings.Builder
	line := func(message string, done bool, doneReason string, usage bool) {
		body.WriteString(fmt.Sprintf(`{"model":%q,"created_at":"2026-01-01T00:00:00Z","message":%s,"done":%t`,
			protocolWireModel, message, done))
		if doneReason != "" {
			body.WriteString(fmt.Sprintf(`,"done_reason":%q`, doneReason))
		}
		if usage {
			body.WriteString(`,"prompt_eval_count":3,"eval_count":4`)
		}
		body.WriteString("}\n")
	}

	line(`{"role":"assistant","content":"A0"}`, false, "", false)
	if opts.thinking {
		line(`{"role":"assistant","content":"","thinking":"think-0"}`, false, "", false)
	}
	line(`{"role":"assistant","content":"A1"}`, false, "", false)
	if opts.extraText {
		line(`{"role":"assistant","content":"A2"}`, false, "", false)
	}
	if opts.tool {
		line(`{"role":"assistant","content":"","tool_calls":[{"id":"call_fuzz","type":"function","function":{"name":"lookup","arguments":{"pa":"th"}}}]}`, false, "", false)
	}
	line(`{"role":"assistant","content":""}`, true, "stop", opts.usage)
	return []byte(body.String()), nil
}

func f2bFuzzMalformedFrame(source protocol.ID) []byte {
	switch source {
	case protocol.OpenAIResponses:
		return []byte("event: response.output_text.delta\ndata: {not-json}\n\n")
	case protocol.AnthropicMessages:
		return []byte("event: content_block_delta\ndata: {not-json}\n\n")
	case protocol.Ollama:
		return []byte("{not-json}\n")
	default:
		return []byte("data: {not-json}\n\n")
	}
}

// f2bFuzzOffset decodes one bounded little-endian offset window. A single fuzz
// byte can only select offsets 0..255, so a late frame, a near-tail cut or an
// exact-EOF boundary would never be reachable in a longer body. Four bytes
// cover the whole 64 KiB body cap; the caller reduces the value to its limit.
func f2bFuzzOffset(raw []byte, index int) (uint32, bool) {
	if index < 0 || index+f2bFuzzOffsetBytes > len(raw) {
		return 0, false
	}
	return binary.LittleEndian.Uint32(raw[index : index+f2bFuzzOffsetBytes]), true
}

// f2bFuzzTruncate cuts the complete source body at a fuzz-selected offset. Modes
// 1 and 2 are the explicit empty and one-byte valid prefixes; mode 3 maps the
// first four-byte offset window after the script header across the whole body.
// Mode 0 keeps every frame.
func f2bFuzzTruncate(body []byte, opts f2bFuzzOptions, raw []byte) []byte {
	switch opts.truncateMode {
	case 1:
		return nil
	case 2:
		if len(body) == 0 {
			return nil
		}
		return body[:1]
	case 3:
		offset := 0
		if value, ok := f2bFuzzOffset(raw, f2bFuzzScriptBytes); ok {
			offset = int(value % uint32(len(body)+1))
		}
		return body[:offset]
	default:
		return body
	}
}

// f2bFuzzChunks turns the truncated body into the read partition. Random mode
// maps each four-byte offset window after the script header to an absolute cut
// position across the whole body; duplicate and boundary positions become
// empty reads, and adjacent positions become single-byte reads. Byte mode walks
// the body in bounded steps and uses the same bytes to insert empty reads. Both
// modes are deterministic for a given input.
func f2bFuzzChunks(body []byte, opts f2bFuzzOptions, raw []byte) [][]byte {
	if len(body) == 0 {
		return nil
	}
	if opts.byteCuts {
		step := len(body)
		if step > f2bFuzzMaxChunks-1 {
			step = (len(body) + f2bFuzzMaxChunks - 2) / (f2bFuzzMaxChunks - 1)
		}
		baseChunks := (len(body) + step - 1) / step
		emptyBudget := f2bFuzzMaxChunks - baseChunks
		var chunks [][]byte
		cutIndex := 0
		for offset := 0; offset < len(body); offset += step {
			end := offset + step
			if end > len(body) {
				end = len(body)
			}
			chunks = append(chunks, body[offset:end])
			if emptyBudget > 0 && len(raw) > f2bFuzzScriptBytes && raw[(f2bFuzzScriptBytes+cutIndex)%len(raw)]%8 == 0 {
				chunks = append(chunks, nil)
				emptyBudget--
			}
			cutIndex++
		}
		return chunks
	}

	cutBytes := raw
	if len(cutBytes) > f2bFuzzScriptBytes {
		cutBytes = cutBytes[f2bFuzzScriptBytes:]
	} else {
		cutBytes = nil
	}
	positions := make([]int, 0, f2bFuzzMaxChunks)
	for index := 0; index+f2bFuzzOffsetBytes <= len(cutBytes); index += f2bFuzzOffsetBytes {
		if len(positions) == f2bFuzzMaxChunks-2 {
			break
		}
		value, ok := f2bFuzzOffset(cutBytes, index)
		if !ok {
			break
		}
		positions = append(positions, int(value%uint32(len(body)+1)))
	}
	positions = append(positions, 0, len(body))
	sort.Ints(positions)
	var chunks [][]byte
	start := 0
	for _, end := range positions {
		if end < start {
			continue
		}
		if end > len(body) {
			end = len(body)
		}
		chunks = append(chunks, body[start:end])
		start = end
	}
	return chunks
}

// f2bFuzzOffsetScript builds a synthetic script header followed by multi-byte
// offset windows. It lets deterministic tests address offsets a single byte
// cannot express.
func f2bFuzzOffsetScript(truncateMode byte, offsets ...int) []byte {
	raw := make([]byte, f2bFuzzScriptBytes, f2bFuzzScriptBytes+f2bFuzzOffsetBytes*len(offsets))
	raw[f2bFuzzScriptBytes-1] = truncateMode
	for _, offset := range offsets {
		raw = binary.LittleEndian.AppendUint32(raw, uint32(offset))
	}
	return raw
}

// TestF2bStreamFuzzOffsetCoverage pins the multi-byte offset grammar. One-byte
// offsets could not select a late frame, an exact-EOF boundary or a near-tail
// cut in a body longer than 256 bytes.
func TestF2bStreamFuzzOffsetCoverage(t *testing.T) {
	opts := f2bFuzzOptions{
		source:    protocol.OpenAIChat,
		target:    protocol.AnthropicMessages,
		thinking:  true,
		tool:      true,
		usage:     true,
		extraText: true,
	}
	body, err := f2bFuzzSourceBody(opts)
	if err != nil {
		t.Fatalf("generate %s source body: %v", opts.source, err)
	}
	if len(body) <= 300 {
		t.Fatalf("generated source body is %d bytes, need more than 300", len(body))
	}
	// The final [DONE] frame follows the last blank-line separator.
	lateFrame := strings.LastIndex(string(body[:len(body)-2]), "\n\n") + len("\n\n") + 1
	if lateFrame <= 255 || lateFrame >= len(body) {
		t.Fatalf("late-frame offset %d in a %d-byte body is not past 255", lateFrame, len(body))
	}

	opts.truncateMode = 3
	for _, tc := range []struct {
		name   string
		offset int
	}{
		{"beyond 255", 300},
		{"late frame", lateFrame},
		{"near tail", len(body) - 1},
		{"exact EOF", len(body)},
	} {
		t.Run("truncate_"+tc.name, func(t *testing.T) {
			got := len(f2bFuzzTruncate(body, opts, f2bFuzzOffsetScript(3, tc.offset)))
			if got != tc.offset {
				t.Fatalf("truncation offset %d produced %d bytes", tc.offset, got)
			}
		})
	}

	raw := f2bFuzzOffsetScript(0, lateFrame, lateFrame+1, lateFrame, len(body)-1, len(body), len(body))
	chunks := f2bFuzzChunks(body, f2bFuzzOptions{}, raw)
	var empty, single bool
	boundaries := map[int]bool{0: true}
	at := 0
	for _, chunk := range chunks {
		if len(chunk) == 0 {
			empty = true
		}
		if len(chunk) == 1 {
			single = true
		}
		at += len(chunk)
		boundaries[at] = true
	}
	if at != len(body) {
		t.Fatalf("read partition covers %d of %d bytes", at, len(body))
	}
	if !empty {
		t.Fatalf("read partition has no empty read: sizes=%v", f2bFuzzChunkSizes(chunks))
	}
	if !single {
		t.Fatalf("read partition has no single-byte read: sizes=%v", f2bFuzzChunkSizes(chunks))
	}
	for _, offset := range []int{lateFrame, lateFrame + 1, len(body) - 1, len(body)} {
		if !boundaries[offset] {
			t.Fatalf("read partition has no cut at offset %d: sizes=%v", offset, f2bFuzzChunkSizes(chunks))
		}
	}
}

func f2bFuzzDiagnostic(raw []byte, opts f2bFuzzOptions, body []byte, chunks [][]byte, baseline, candidate f2bSeamResult) string {
	var diagnostic strings.Builder
	fmt.Fprintf(&diagnostic, "input=%x\n", raw)
	fmt.Fprintf(&diagnostic, "source=%s target=%s flags={thinking:%t tool:%t usage:%t extraText:%t errorFrame:%t malformed:%t dropTerminal:%t byteCuts:%t} truncateMode=%d\n",
		opts.source, opts.target, opts.thinking, opts.tool, opts.usage, opts.extraText, opts.errorFrame, opts.malformed, opts.dropTerminal, opts.byteCuts, opts.truncateMode)
	fmt.Fprintf(&diagnostic, "source body (%d bytes)=%q\n", len(body), f2bClip(body))
	fmt.Fprintf(&diagnostic, "chunks (%d sizes)=%v\n", len(chunks), f2bFuzzChunkSizes(chunks))
	fmt.Fprintf(&diagnostic, "go: terminal=%t err=%q body=%q\n", baseline.terminal, baseline.err, f2bClip(baseline.body))
	fmt.Fprintf(&diagnostic, "rust: terminal=%t err=%q body=%q\n", candidate.terminal, candidate.err, f2bClip(candidate.body))
	fmt.Fprintf(&diagnostic, "replay: set %s=1 and rerun the saved input under testdata/fuzz/FuzzF2bStreamDifferential/ (Go writes it on failure)\n", f2bStreamFuzzEnv)
	return diagnostic.String()
}

func f2bFuzzChunkSizes(chunks [][]byte) []int {
	sizes := make([]int, len(chunks))
	for i, chunk := range chunks {
		sizes[i] = len(chunk)
	}
	return sizes
}

// f2bFuzzSeeds covers every selectable protocol pair with a basic valid stream,
// then adds all event kinds, all terminal variants, explicit empty/one-byte
// truncation and random/byte-wise read partitions. The seeds are synthetic wire
// values only.
func f2bFuzzSeeds() [][]byte {
	all := protocolConversationDescriptors()
	var seeds [][]byte
	// Every pair, basic text and usage only.
	for sourceIndex := range all {
		for targetIndex := range all {
			if all[sourceIndex].ID == protocol.OpenAIResponses && all[targetIndex].ID == protocol.OpenAIResponses {
				continue
			}
			seeds = append(seeds, f2bFuzzSeed(sourceIndex, targetIndex, 0x04, 0, nil))
		}
	}
	for sourceIndex := range all {
		// A feature-rich stream to the Chat target, plus read-partition and
		// terminal variants against a stable target.
		chatIndex := 0
		for targetIndex := range all {
			if all[targetIndex].ID == protocol.OpenAIChat {
				chatIndex = targetIndex
			}
		}
		checks := []struct {
			flags    byte
			truncate byte
			cuts     []byte
		}{
			{0x07, 0, nil},
			{0x0f, 0, []byte{0, 1, 2, 3, 4, 5, 6, 7}},
			{0x0f, 0, []byte{255, 0, 128, 64, 32, 16, 8, 4, 2, 1}},
			{0x87, 0, []byte{0, 0, 0, 0}},
			{0x07, 1, nil},
			{0x07, 2, nil},
			{0x07, 3, []byte{128, 64, 32, 16, 8, 4, 2, 1}},
			{0x17, 0, nil},
			{0x27, 0, nil},
			{0x47, 0, nil},
		}
		for _, check := range checks {
			seeds = append(seeds, f2bFuzzSeed(sourceIndex, chatIndex, check.flags, check.truncate, check.cuts))
		}
	}
	return seeds
}

func f2bFuzzSeed(sourceIndex, targetIndex int, flags, truncate byte, cuts []byte) []byte {
	raw := make([]byte, 0, 4+len(cuts))
	raw = append(raw, byte(sourceIndex), byte(targetIndex), flags, truncate)
	raw = append(raw, cuts...)
	return raw
}
