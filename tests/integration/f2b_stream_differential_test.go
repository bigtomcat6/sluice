package integration

// F2b generated stream/read-partition differential (temporary, pre-cutover).
//
// This file is test-only. It drives the frozen Go decoder/encoder seam and the
// Rust event codec through the same deterministic source bytes and the same
// random read partitions. It is the decoder-level complement to the real-Core
// binary comparison in f2b_response_differential_test.go: the binary side owns
// HTTP status/header/error surfaces and both output modes, while this side owns
// deterministic generated frames, arbitrary Feed/DecodeNext boundaries, exact
// prefix/error/terminal comparison, and the generated-ID normalization proof.
//
// The Rust candidate is the linked internal/decisions stream event codec, not
// the gateway or the production response path. The separate non-stream FFI
// entry is exercised by the binary response harness, not this stream seam.
//
// Opt-in:
//
//	SLUICE_F2B_STREAM_DIFFERENTIAL=1 go test ./tests/integration -run '^TestF2bGeneratedStreamDifferential$' -count=1 -v
//
// No fixture is excluded to make the Rust side pass. Same-protocol OpenAI
// Responses fixtures are not run through the event codec because the settled
// F2b boundary keeps that stateless passthrough in Go; the binary harness still
// compares those cases end to end. Non-2xx HTTP classification also belongs to
// the binary harness, not the stream codec. Filtered subtest runs are smoke only.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"sluice/internal/decisions"
	"sluice/internal/protocol"
)

const f2bStreamDifferentialEnv = "SLUICE_F2B_STREAM_DIFFERENTIAL"

type f2bSeamCase struct {
	id       string
	upstream protocol.ID
	client   protocol.ID
	model    string
	body     []byte
	origin   string
}

type f2bSeamResult struct {
	body     []byte
	terminal bool
	err      string
}

var f2bSeamForceMismatch func(*f2bSeamResult)

func TestF2bGeneratedStreamDifferential(t *testing.T) {
	if os.Getenv(f2bStreamDifferentialEnv) != "1" {
		t.Skipf("NOT_RUN: set %s=1 to compare the frozen Go stream codec with the linked Rust event codec on generated frames and random read partitions", f2bStreamDifferentialEnv)
	}
	if err := decisions.Verify(); err != nil {
		t.Fatalf("linked Rust candidate is unavailable or stale: %v", err)
	}
	if got := decisions.EventCodecFormat(); got != decisions.EventCodecFormatVersion {
		t.Fatalf("linked Rust event codec format=%d want %d", got, decisions.EventCodecFormatVersion)
	}
	cases := f2bSeamCases(t)
	if len(cases) == 0 {
		t.Fatal("no stream differential cases were generated")
	}
	t.Logf("F2b generated stream differential: %d case(s); Go protocol decoder/encoder vs internal/decisions event codec; non-stream conversion is covered only by the binary fixture differential", len(cases))

	var planned, matched, mismatches int
	for _, c := range cases {
		c := c
		partitions := f2bReadPartitions(f2bSeed(c.id))
		planned += len(partitions)
		t.Run(f2bSubtestName(c.id), func(t *testing.T) {
			upstreamIDs := f2bUpstreamIDsForBody(c.upstream, true, c.body)
			for _, partition := range partitions {
				partition := partition
				chunks := f2bPartitionChunks(c.body, partition)
				goResult := f2bRunGoSeam(t, &c, chunks)
				rustResult := f2bRunRustSeam(t, &c, chunks)
				if f2bSeamForceMismatch != nil {
					f2bSeamForceMismatch(&rustResult)
				}
				diffs := f2bCompareSeamResults(t, &c, goResult, rustResult, upstreamIDs)
				for _, diff := range diffs {
					t.Errorf("%s/%s: %s", c.id, partition.name, diff)
				}
				mismatches += len(diffs)
				if len(diffs) == 0 {
					matched++
				}
			}
		})
	}
	if mismatches != 0 {
		t.Fatalf("F2b generated stream differential reported %d mismatch(es); see the subtests above", mismatches)
	}
	if t.Failed() {
		t.Fatalf("F2b generated stream differential did not complete; see the failed subtests above")
	}
	if matched != planned {
		t.Skipf("SMOKE ONLY: %d/%d stream partitions matched; not a full differential", matched, planned)
	}
	t.Logf("F2b generated stream differential: %d/%d stream partitions matched", matched, planned)
}

// f2bSeamCases combines the actual streaming response corpus with deterministic
// generated frames for every conversation protocol. Actual response/error
// fixtures stay exact; generated variants add truncation and embedded upstream
// failure shapes that the corpus does not spell for every source protocol.
func f2bSeamCases(t testing.TB) []f2bSeamCase {
	t.Helper()
	var cases []f2bSeamCase
	fixtures, _ := f2bLoadResponseCases(t)
	for _, fixture := range fixtures {
		if !fixture.stream || fixture.httpErrorClassificationOnly() {
			continue
		}
		if fixture.upstream == protocol.OpenAIResponses && fixture.client == protocol.OpenAIResponses {
			// The settled F2b boundary keeps stateless same-protocol Responses
			// passthrough in Go; the binary harness still compares it.
			continue
		}
		cases = append(cases, f2bSeamCase{
			id:       fixture.id,
			upstream: fixture.upstream,
			client:   fixture.client,
			model:    fixture.upstreamModel,
			body:     bytes.Clone(fixture.upstreamBody),
			origin:   "fixture",
		})
	}

	targets := protocolConversationDescriptors()
	for _, source := range targets {
		body, err := f2bGeneratedStream(source.ID)
		if err != nil {
			t.Fatalf("generate %s stream: %v", source.ID, err)
		}
		for _, target := range targets {
			if source.ID == protocol.OpenAIResponses && target.ID == protocol.OpenAIResponses {
				// Same-protocol stateless Responses passthrough remains Go in
				// the settled F2b boundary and is compared by the binary harness.
				continue
			}
			cases = append(cases, f2bSeamCase{
				id:       "generated-" + string(source.ID) + "-to-" + string(target.ID),
				upstream: source.ID,
				client:   target.ID,
				model:    protocolWireModel,
				body:     body,
				origin:   "generated",
			})
		}
		alternate := f2bAlternateProtocol(source.ID)
		truncated := f2bDropTerminalFrame(source.ID, body)
		if len(truncated) > 0 {
			cases = append(cases, f2bSeamCase{
				id:       "generated-" + string(source.ID) + "-truncated-to-" + string(alternate),
				upstream: source.ID,
				client:   alternate,
				model:    protocolWireModel,
				body:     truncated,
				origin:   "generated-truncated",
			})
		}
		embedded := f2bEmbedUpstreamError(source.ID, body)
		if len(embedded) > 0 {
			cases = append(cases, f2bSeamCase{
				id:       "generated-" + string(source.ID) + "-embedded-error-to-" + string(alternate),
				upstream: source.ID,
				client:   alternate,
				model:    protocolWireModel,
				body:     embedded,
				origin:   "generated-error",
			})
		}
	}
	return cases
}

func f2bAlternateProtocol(id protocol.ID) protocol.ID {
	all := protocolConversationDescriptors()
	for i, descriptor := range all {
		if descriptor.ID == id {
			return all[(i+1)%len(all)].ID
		}
	}
	return protocol.OpenAIChat
}

func f2bGeneratedStream(upstream protocol.ID) ([]byte, error) {
	switch upstream {
	case protocol.OpenAIChat:
		return []byte(strings.Join([]string{
			`data: {"id":"chatcmpl-generated","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
			`data: {"id":"chatcmpl-generated","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{"content":"gen-α"},"finish_reason":null}]}`,
			`data: {"id":"chatcmpl-generated","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{"content":"-β"},"finish_reason":null}]}`,
			`data: {"id":"chatcmpl-generated","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_generated","type":"function","function":{"name":"lookup","arguments":"{\"pa"}}]}}]}`,
			`data: {"id":"chatcmpl-generated","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"x\"}"}}]}}]}`,
			`data: {"id":"chatcmpl-generated","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: {"id":"chatcmpl-generated","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`,
			"data: [DONE]",
		}, "\n\n") + "\n\n"), nil
	case protocol.OpenAIResponses:
		return f2bJoinSSE([][2]string{
			{"response.created", `{"type":"response.created","sequence_number":0,"response":{"id":"resp_generated","object":"response","model":"wire-large","status":"in_progress","output":[]}}`},
			{"response.output_item.added", `{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"message","id":"msg_generated","status":"in_progress","role":"assistant","content":[]}}`},
			{"response.content_part.added", `{"type":"response.content_part.added","sequence_number":2,"item_id":"msg_generated","output_index":0,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}`},
			{"response.output_text.delta", `{"type":"response.output_text.delta","sequence_number":3,"item_id":"msg_generated","output_index":0,"content_index":0,"delta":"gen-α"}`},
			{"response.output_text.delta", `{"type":"response.output_text.delta","sequence_number":4,"item_id":"msg_generated","output_index":0,"content_index":0,"delta":"-β"}`},
			{"response.output_text.done", `{"type":"response.output_text.done","sequence_number":5,"item_id":"msg_generated","output_index":0,"content_index":0,"text":"gen-α-β"}`},
			{"response.content_part.done", `{"type":"response.content_part.done","sequence_number":6,"item_id":"msg_generated","output_index":0,"content_index":0,"part":{"type":"output_text","text":"gen-α-β","annotations":[]}}`},
			{"response.output_item.done", `{"type":"response.output_item.done","sequence_number":7,"output_index":0,"item":{"type":"message","id":"msg_generated","status":"completed","role":"assistant","content":[{"type":"output_text","text":"gen-α-β","annotations":[]}]}}`},
			{"response.completed", `{"type":"response.completed","sequence_number":8,"response":{"id":"resp_generated","object":"response","status":"completed","model":"wire-large","output":[{"type":"message","id":"msg_generated","status":"completed","role":"assistant","content":[{"type":"output_text","text":"gen-α-β","annotations":[]}]}],"usage":{"input_tokens":3,"output_tokens":4}}}`},
		}), nil
	case protocol.AnthropicMessages:
		return f2bJoinSSE([][2]string{
			{"message_start", `{"type":"message_start","message":{"id":"msg_generated","model":"wire-large","role":"assistant","content":[],"usage":{"input_tokens":3,"output_tokens":0}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"gen-α"}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"-β"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`},
			{"message_stop", `{"type":"message_stop"}`},
		}), nil
	case protocol.Gemini:
		return []byte(strings.Join([]string{
			`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"gen-α"}]},"index":0}],"modelVersion":"wire-large"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"-β"}]},"index":0}],"modelVersion":"wire-large"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":4,"totalTokenCount":7},"modelVersion":"wire-large"}`,
		}, "\n\n") + "\n\n"), nil
	case protocol.Ollama:
		return []byte(strings.Join([]string{
			`{"model":"wire-large","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"gen-α"},"done":false}`,
			`{"model":"wire-large","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"-β"},"done":false}`,
			`{"model":"wire-large","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":3,"eval_count":4}`,
		}, "\n") + "\n"), nil
	}
	return nil, fmt.Errorf("unsupported generated source protocol %q", upstream)
}

func f2bJoinSSE(frames [][2]string) []byte {
	var builder strings.Builder
	for i, frame := range frames {
		if i > 0 {
			builder.WriteString("\n\n")
		}
		builder.WriteString("event: ")
		builder.WriteString(frame[0])
		builder.WriteString("\ndata: ")
		builder.WriteString(frame[1])
	}
	builder.WriteString("\n\n")
	return []byte(builder.String())
}

// f2bDropTerminalFrame removes the source's genuine final frame. The result is
// a valid prefix with a missing terminal, which must produce the same typed
// truncation on both implementations.
func f2bDropTerminalFrame(upstream protocol.ID, body []byte) []byte {
	descriptor, _ := protocol.Lookup(upstream)
	if descriptor.StreamFraming == protocol.FramingNDJSON {
		lines := strings.Split(strings.TrimRight(string(body), "\n"), "\n")
		if len(lines) < 2 {
			return nil
		}
		return []byte(strings.Join(lines[:len(lines)-1], "\n") + "\n")
	}
	frames := strings.Split(strings.TrimRight(string(body), "\n"), "\n\n")
	if len(frames) < 2 {
		return nil
	}
	return []byte(strings.Join(frames[:len(frames)-1], "\n\n") + "\n\n")
}

// f2bEmbedUpstreamError replaces the source terminal with the protocol's native
// upstream failure envelope after a delivered text prefix.
func f2bEmbedUpstreamError(upstream protocol.ID, body []byte) []byte {
	prefix := f2bDropTerminalFrame(upstream, body)
	if len(prefix) == 0 {
		return nil
	}
	switch upstream {
	case protocol.OpenAIChat:
		return append(prefix, []byte(`data: {"error":{"message":"synthetic generated upstream failure","type":"api_error"}}`+"\n\n")...)
	case protocol.OpenAIResponses:
		return append(prefix, []byte("event: error\ndata: {\"type\":\"error\",\"code\":\"synthetic_generated_failure\",\"message\":\"synthetic generated upstream failure\"}\n\n")...)
	case protocol.AnthropicMessages:
		return append(prefix, []byte("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"synthetic generated upstream failure\"}}\n\n")...)
	case protocol.Gemini:
		return append(prefix, []byte(`data: {"error":{"code":500,"status":"INTERNAL","message":"synthetic generated upstream failure"}}`+"\n\n")...)
	case protocol.Ollama:
		return append(prefix, []byte(`{"error":"synthetic generated upstream failure"}`+"\n")...)
	}
	return nil
}

type f2bReadPartition struct {
	name string
	seed int64
}

func f2bReadPartitions(seed int64) []f2bReadPartition {
	return []f2bReadPartition{
		{name: "whole", seed: 0},
		{name: "bytes", seed: -1},
		{name: "random", seed: seed},
	}
}

func f2bPartitionChunks(body []byte, partition f2bReadPartition) [][]byte {
	if len(body) == 0 {
		return nil
	}
	if partition.seed == 0 {
		return [][]byte{bytes.Clone(body)}
	}
	if partition.seed == -1 {
		chunks := make([][]byte, 0, len(body))
		for i := 0; i < len(body); i++ {
			chunks = append(chunks, []byte{body[i]})
		}
		return chunks
	}
	random := newF2BRand(partition.seed)
	var chunks [][]byte
	for offset := 0; offset < len(body); {
		size := 1 + random.intn(37)
		if size > len(body)-offset {
			size = len(body) - offset
		}
		chunks = append(chunks, bytes.Clone(body[offset:offset+size]))
		offset += size
	}
	return chunks
}

func f2bRunGoSeam(t *testing.T, c *f2bSeamCase, chunks [][]byte) f2bSeamResult {
	t.Helper()
	decoder, err := protocol.NewDecoder(c.upstream)
	if err != nil {
		t.Fatalf("%s: new Go source decoder: %v", c.id, err)
	}
	encoder, err := protocol.NewEncoder(c.client)
	if err != nil {
		t.Fatalf("%s: new Go target encoder: %v", c.id, err)
	}
	var out bytes.Buffer
	process := func(frames []protocol.Frame) error {
		for _, frame := range frames {
			for _, event := range frame.Events {
				raw, err := encoder.Encode(event)
				if err != nil {
					return err
				}
				out.Write(raw)
			}
		}
		return nil
	}
	for _, chunk := range chunks {
		frames, feedErr := decoder.Feed(chunk)
		if err := process(frames); err != nil {
			return f2bSeamResult{body: out.Bytes(), err: f2bGoErrorIdentity(err)}
		}
		if feedErr != nil {
			return f2bSeamResult{body: out.Bytes(), err: f2bGoErrorIdentity(feedErr)}
		}
	}
	frames, closeErr := decoder.Close()
	if err := process(frames); err != nil {
		return f2bSeamResult{body: out.Bytes(), err: f2bGoErrorIdentity(err)}
	}
	if closeErr != nil {
		return f2bSeamResult{body: out.Bytes(), err: f2bGoErrorIdentity(closeErr)}
	}
	end, err := encoder.End()
	if err != nil {
		return f2bSeamResult{body: out.Bytes(), err: f2bGoErrorIdentity(err)}
	}
	out.Write(end)
	return f2bSeamResult{body: out.Bytes(), terminal: f2bClientTerminal(c.client, out.Bytes())}
}

// f2bRustDecodeGuard enforces the documented End contract: a clean End may be
// returned only after transport EOF and, except for Gemini's finish-reason
// clean EOF, only after a frame established the source's genuine terminal. An
// early End is a Rust-side state defect, not an acceptable truncation.
type f2bRustDecodeGuard struct {
	sourceTerminal bool
}

func (g *f2bRustDecodeGuard) observeFrame(result decisions.EventDecodeResult) {
	g.sourceTerminal = g.sourceTerminal || result.SourceTerminal
}

func (g *f2bRustDecodeGuard) end(eof bool, upstream protocol.ID) error {
	if !eof {
		return errors.New("Rust decoder reported clean end before transport EOF")
	}
	// Gemini is the one protocol whose documented terminal can be established
	// by a clean source EOF after a finish reason; every other protocol needs
	// an explicit terminal frame before the clean End.
	if upstream != protocol.Gemini && !g.sourceTerminal {
		return errors.New("Rust decoder reported clean end without a source terminal frame")
	}
	return nil
}

// f2bRustEndConsistency requires EndOutput's terminal fact to agree with the
// actual complete terminal marker in the emitted client bytes. An OR of the two
// would let either side invent or omit a terminal without a differential.
func f2bRustEndConsistency(client protocol.ID, body []byte, end decisions.EventEncodeResult) error {
	emitted := f2bClientTerminal(client, body)
	if end.Terminal != emitted {
		return fmt.Errorf("Rust EndOutput terminal=%t but the emitted client stream terminal=%t", end.Terminal, emitted)
	}
	if !end.Terminal {
		return errors.New("Rust EndOutput did not report a terminal after a clean EOF")
	}
	return nil
}

func f2bRunRustSeam(t *testing.T, c *f2bSeamCase, chunks [][]byte) f2bSeamResult {
	t.Helper()
	stream, err := decisions.NewEventStream(c.upstream, c.client, c.model, f2bSeamResponseID(c.client))
	if err != nil {
		t.Fatalf("%s: new Rust event stream: %v", c.id, err)
	}
	defer stream.Close()
	var out bytes.Buffer
	var guard f2bRustDecodeGuard
	consume := func(result decisions.EventDecodeResult) error {
		for _, record := range result.Records {
			encoded, err := stream.EncodeOne(record.Index, nil)
			if err != nil {
				return err
			}
			if encoded.Terminal {
				return errors.New("rust: terminal escaped before EndOutput")
			}
			for _, frame := range encoded.Frames {
				out.Write(frame)
			}
		}
		return nil
	}
	for _, chunk := range chunks {
		input := chunk
		first := true
		for {
			result, err := stream.DecodeNext(input, false)
			if err != nil {
				return f2bSeamResult{body: out.Bytes(), err: f2bRustErrorIdentity(err)}
			}
			if first {
				if result.Consumed != len(chunk) {
					t.Fatalf("%s: Rust decoder consumed %d of %d fed bytes", c.id, result.Consumed, len(chunk))
				}
				first = false
			} else if result.Consumed != 0 {
				t.Fatalf("%s: Rust decoder consumed %d queued bytes", c.id, result.Consumed)
			}
			input = nil
			switch result.Status {
			case decisions.EventDecodeFrame:
				guard.observeFrame(result)
				if err := consume(result); err != nil {
					return f2bSeamResult{body: out.Bytes(), err: f2bRustErrorIdentity(err)}
				}
			case decisions.EventDecodeNeedInput:
				goto nextChunk
			case decisions.EventDecodeEnd:
				t.Fatalf("%s: %v", c.id, guard.end(false, c.upstream))
			default:
				t.Fatalf("%s: unknown Rust decode status %d", c.id, result.Status)
			}
		}
	nextChunk:
	}
	for {
		result, err := stream.DecodeNext(nil, true)
		if err != nil {
			return f2bSeamResult{body: out.Bytes(), err: f2bRustErrorIdentity(err)}
		}
		switch result.Status {
		case decisions.EventDecodeFrame:
			guard.observeFrame(result)
			if err := consume(result); err != nil {
				return f2bSeamResult{body: out.Bytes(), err: f2bRustErrorIdentity(err)}
			}
		case decisions.EventDecodeEnd:
			if err := guard.end(true, c.upstream); err != nil {
				t.Fatalf("%s: %v", c.id, err)
			}
			goto finish
		case decisions.EventDecodeNeedInput:
			return f2bSeamResult{body: out.Bytes(), err: "rust: requested input after EOF"}
		default:
			t.Fatalf("%s: unknown Rust decode status %d", c.id, result.Status)
		}
	}
finish:
	end, err := stream.EndOutput()
	if err != nil {
		return f2bSeamResult{body: out.Bytes(), err: f2bRustErrorIdentity(err)}
	}
	for _, frame := range end.Frames {
		out.Write(frame)
	}
	if err := f2bRustEndConsistency(c.client, out.Bytes(), end); err != nil {
		t.Fatalf("%s: %v", c.id, err)
	}
	return f2bSeamResult{body: out.Bytes(), terminal: end.Terminal}
}

func f2bCompareSeamResults(t *testing.T, c *f2bSeamCase, baseline, candidate f2bSeamResult, upstreamIDs map[string]bool) []string {
	t.Helper()
	var diffs []string
	if baseline.err != candidate.err {
		left, right := f2bComparableError(baseline.err), f2bComparableError(candidate.err)
		if left != right {
			diffs = append(diffs, fmt.Sprintf("typed failure=%q want %q (baseline raw=%q candidate raw=%q)", candidate.err, baseline.err, baseline.err, candidate.err))
		}
	}
	if baseline.terminal != candidate.terminal {
		diffs = append(diffs, fmt.Sprintf("client success terminal=%t want %t", candidate.terminal, baseline.terminal))
	}
	diffs = append(diffs, f2bCompareClientStreams(t, c.client, baseline.body, candidate.body, upstreamIDs)...)
	return diffs
}

func f2bGoErrorIdentity(err error) string {
	if err == nil {
		return ""
	}
	var protocolErr *protocol.Error
	if errors.As(err, &protocolErr) {
		return "protocol:" + protocolErr.Code
	}
	return fmt.Sprintf("%T:%v", err, err)
}

func f2bRustErrorIdentity(err error) string {
	if err == nil {
		return ""
	}
	var codecErr *decisions.EventCodecError
	if errors.As(err, &codecErr) {
		return "event-codec:" + codecErr.Issue.String()
	}
	if errors.Is(err, decisions.ErrEventTooLarge) {
		return "event-codec:too large"
	}
	if errors.Is(err, decisions.ErrInvalidArgument) {
		return "event-codec:invalid argument"
	}
	if errors.Is(err, decisions.ErrPanic) {
		return "event-codec:panic"
	}
	return fmt.Sprintf("%T:%v", err, err)
}

func f2bComparableError(identity string) string {
	switch identity {
	case "protocol:upstream_failed", "event-codec:upstream failed":
		return "upstream_failed"
	case "protocol:stream_truncated", "event-codec:truncated":
		return "truncated"
	case "protocol:stream_protocol_error", "protocol:invalid_json", "event-codec:malformed":
		return "malformed"
	case "protocol:unsupported_feature", "event-codec:unsupported source":
		return "unsupported"
	case "event-codec:unrepresentable":
		return "unrepresentable"
	case "protocol:output_too_large", "protocol:frame_too_large", "event-codec:too large":
		return "too_large"
	default:
		return identity
	}
}

// f2bSeamResponseID is a deterministic runtime response identity of the
// target protocol's generated shape. Go generates its own random identity; the
// comparator normalizes both only as generated values. A Responses-shaped ID on
// a Chat target would be a real representation difference, not a normalized
// identity, so the shape is selected per target.
func f2bSeamResponseID(client protocol.ID) string {
	switch client {
	case protocol.OpenAIChat:
		return "chatcmpl-0123456789abcdef01234567"
	case protocol.OpenAIResponses:
		return "resp_0123456789abcdef01234567"
	case protocol.AnthropicMessages:
		return "msg_0123456789abcdef01234567"
	case protocol.Gemini:
		return "0123456789abcdef01234567"
	default:
		return "call_0123456789abcdef01234567"
	}
}

func f2bUpstreamIDsForBody(upstream protocol.ID, stream bool, body []byte) map[string]bool {
	c := f2bResponseCase{upstream: upstream, stream: stream, upstreamBody: body}
	return f2bUpstreamIDs(&c)
}

func TestF2bStreamFramingStrictness(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		frames  int
		partial bool
	}{
		{"complete", "data: {\"x\":1}\n\n", 1, false},
		{"single trailing LF", "data: {\"x\":1}\n", 1, true},
		{"no terminator", "data: {\"x\":1}", 1, true},
		{"crlf complete", "data: {\"x\":1}\r\n\r\n", 1, false},
		{"two blank lines", "data: {\"x\":1}\n\n\n", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := f2bParseSSEFrames([]byte(tc.raw))
			if len(frames) != tc.frames {
				t.Fatalf("frames=%d want %d: %+v", len(frames), tc.frames, frames)
			}
			if frames[0].partial != tc.partial {
				t.Fatalf("partial=%t want %t", frames[0].partial, tc.partial)
			}
			if !frames[0].hasData || !frames[0].jsonData {
				t.Fatalf("complete data frame was not parsed: %+v", frames[0])
			}
		})
	}

	multi := f2bParseSSEFrames([]byte("event: custom\ndata: a\ndata: b\n\n"))
	if len(multi) != 1 || multi[0].event != "custom" || multi[0].dataText != "a\nb" || multi[0].partial {
		t.Fatalf("multi-line SSE frame = %+v", multi)
	}
	empty := f2bParseSSEFrames([]byte("data:\n\n"))
	if len(empty) != 1 || !empty[0].hasData || empty[0].dataText != "" || empty[0].jsonData {
		t.Fatalf("empty SSE data frame = %+v", empty)
	}
	comment := f2bParseSSEFrames([]byte(": keepalive\n\n"))
	if len(comment) != 1 || len(comment[0].comments) != 1 || comment[0].comments[0] != "keepalive" || comment[0].hasData {
		t.Fatalf("keepalive comment frame = %+v", comment)
	}
}

func TestF2bStreamTerminalDetection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client protocol.ID
		raw    string
		want   bool
	}{
		{"chat done", protocol.OpenAIChat, "data: [DONE]\n\n", true},
		{"chat done with attached comment", protocol.OpenAIChat, "data: [DONE]\n: keepalive\n\n", true},
		{"chat done with attached comment partial", protocol.OpenAIChat, "data: [DONE]\n: keepalive\n", false},
		{"chat marker in comment only", protocol.OpenAIChat, ": [DONE]\n\n", false},
		{"chat marker substring", protocol.OpenAIChat, "data: prefix[DONE]\n\n", false},
		{"chat done partial", protocol.OpenAIChat, "data: [DONE]\n", false},
		{"chat literal marker in data", protocol.OpenAIChat, "data: {\"choices\":[{\"delta\":{\"content\":\"[DONE]\"}}]}\n\n", false},
		{"chat finish without done", protocol.OpenAIChat, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n", false},
		{"responses completed", protocol.OpenAIResponses, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n", true},
		{"responses partial", protocol.OpenAIResponses, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{}}\n", false},
		{"responses event mismatch", protocol.OpenAIResponses, "event: response.created\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n", false},
		{"anthropic stop", protocol.AnthropicMessages, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", true},
		{"anthropic partial", protocol.AnthropicMessages, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n", false},
		{"gemini finish", protocol.Gemini, "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n", true},
		{"gemini empty finish", protocol.Gemini, "data: {\"candidates\":[{\"finishReason\":\"\"}]}\n\n", false},
		{"gemini partial", protocol.Gemini, "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n", false},
		{"ollama done", protocol.Ollama, "{\"done\":true}\n", true},
		{"ollama not done", protocol.Ollama, "{\"done\":false}\n", false},
		{"ollama missing newline", protocol.Ollama, "{\"done\":true}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := f2bClientTerminal(tc.client, []byte(tc.raw)); got != tc.want {
				t.Fatalf("terminal=%t want %t: %s", got, tc.want, tc.raw)
			}
		})
	}
	left := []byte("data: [DONE]\n: keepalive\n\n")
	for _, changed := range []string{"data: [DONE]\n: changed\n\n", "data: [DONE]\n\n", "data: [DONE]\n:\n: keepalive\n\n"} {
		if diffs := f2bCompareClientStreams(t, protocol.OpenAIChat, left, []byte(changed), nil); len(diffs) == 0 || !strings.Contains(diffs[0], "comments=") {
			t.Fatalf("the attached comments must be compared separately: %v", diffs)
		}
	}
}

func TestF2bRustDecodeGuard(t *testing.T) {
	var guard f2bRustDecodeGuard
	if err := guard.end(false, protocol.OpenAIChat); err == nil {
		t.Fatal("clean end before EOF was accepted")
	}
	if err := guard.end(true, protocol.OpenAIChat); err == nil {
		t.Fatal("clean end without a source terminal was accepted")
	}
	guard.observeFrame(decisions.EventDecodeResult{SourceTerminal: true})
	if err := guard.end(true, protocol.OpenAIChat); err != nil {
		t.Fatalf("clean end with a source terminal was rejected: %v", err)
	}

	body := []byte("data: [DONE]\n\n")
	if err := f2bRustEndConsistency(protocol.OpenAIChat, body, decisions.EventEncodeResult{Terminal: true}); err != nil {
		t.Fatalf("consistent Rust terminal was rejected: %v", err)
	}
	partial := []byte("data: [DONE]\n")
	if err := f2bRustEndConsistency(protocol.OpenAIChat, partial, decisions.EventEncodeResult{Terminal: true}); err == nil {
		t.Fatal("EndOutput terminal disagreed with the emitted partial stream")
	}
	if err := f2bRustEndConsistency(protocol.OpenAIChat, body, decisions.EventEncodeResult{Terminal: false}); err == nil {
		t.Fatal("EndOutput without a terminal was accepted")
	}
}

func TestF2bGeneratedStreamDifferentialComparatorSelfTest(t *testing.T) {
	c := f2bSeamCase{
		id:       "generated-self-test",
		upstream: protocol.OpenAIChat,
		client:   protocol.AnthropicMessages,
		model:    protocolWireModel,
	}
	baseline := f2bSeamResult{
		body:     []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_0123456789abcdef01234567\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"wire-large\",\"content\":[],\"stop_reason\":null,\"stop_sequence\":null,\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n"),
		terminal: false,
		err:      "protocol:upstream_failed",
	}
	if diffs := f2bCompareSeamResults(t, &c, baseline, baseline, nil); len(diffs) != 0 {
		t.Fatalf("identical seam results reported a difference:\n%s", strings.Join(diffs, "\n"))
	}

	previous := f2bSeamForceMismatch
	t.Cleanup(func() { f2bSeamForceMismatch = previous })
	f2bSeamForceMismatch = func(result *f2bSeamResult) {
		result.terminal = !result.terminal
		result.body = append(result.body, []byte("forced")...)
	}
	mutated := baseline
	f2bSeamForceMismatch(&mutated)
	if diffs := f2bCompareSeamResults(t, &c, baseline, mutated, nil); len(diffs) == 0 {
		t.Fatal("the forced seam mismatch was not detected")
	}

	if got := f2bComparableError("protocol:upstream_failed"); got != "upstream_failed" {
		t.Fatalf("Go upstream failure mapped to %q", got)
	}
	if got := f2bComparableError("event-codec:upstream failed"); got != "upstream_failed" {
		t.Fatalf("Rust upstream failure mapped to %q", got)
	}
}
