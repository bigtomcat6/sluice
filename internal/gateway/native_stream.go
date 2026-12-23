package gateway

import (
	"bytes"
	"errors"
	"io"

	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// errNativeWrite marks a downstream write/flush failure while relaying a native
// stream. It is classified through the existing write-failure path so a
// cancellation or timeout cause keeps its authority.
var errNativeWrite = errors.New("gateway: native stream write failed")

// errNativeInterrupted marks a cancellation or lifecycle timer observed between
// decoder, restoration and write steps.
var errNativeInterrupted = errors.New("gateway: native stream interrupted")

type nativeEncodeFailure struct{ err error }

func (e *nativeEncodeFailure) Error() string { return e.err.Error() }
func (e *nativeEncodeFailure) Unwrap() error { return e.err }

type nativeRestoreFailure struct{ err error }

func (e *nativeRestoreFailure) Error() string { return e.err.Error() }
func (e *nativeRestoreFailure) Unwrap() error { return e.err }

// nativeStream relays one native stream through the frozen upstream decoder,
// the shared event restoration adapter and the client encoder. The client
// terminal is written only after EOF confirms the source terminal and that no
// data followed it. A failure before any client frame writes a fixed native
// error envelope; after commit it can only write the client protocol's in-stream
// error frame, abort, and leave the real upstream HTTP status unchanged.
func (r *relayRun) nativeStream() (RelayResult, error) {
	rawResponses := r.rawResponsesRelay()
	var codec nativeStreamCodec
	if rawResponses {
		// The raw bypass forwards the exact upstream wire, including the
		// diagnostic stripping of validated Responses frames. It is a baseline
		// exception: another backend never sees or rewrites those bytes.
		codec = goNativeStreamCodec{upstream: r.upstreamID, client: r.clientID, classifier: r.classifier}
	} else {
		codec = nativeStreamCodecFactory(r)
	}
	defer codec.Release()
	decoder, err := codec.NewDecoder()
	if err != nil {
		return r.failResponseLocally(CodeUpstreamProtocolMismatch, "upstream stream protocol is not supported")
	}
	encoder, err := codec.NewEncoder()
	if err != nil {
		return r.failResponseLocally(CodeTransformFailed, "client stream protocol is not supported")
	}
	restore := newNativeRestore(r.restorer)
	reader := &reportingReader{r: r.thinkingBodyReader(), onRead: r.onUpstreamBytes}
	buffer := make([]byte, StreamCopyBufferBytes)
	terminal := false
	var buffered, deferredCustomArgs nativeBufferedOutput
	// Non-data frames cannot commit a response by themselves. Keep their
	// original bytes with the next data frame. Hold the terminal and trailing
	// non-data frames until the decoder confirms clean EOF.
	var rawPending []byte
	// A Responses reasoning item can receive its sealed content only in the
	// terminal output snapshot. The shared decoder intentionally validates the
	// final item against its deltas and does not emit a second opaque event; the
	// relay recovers that terminal-only value here without changing the shared
	// codec. Sealed values already emitted for the item are never repeated.
	reasoningSeen := make(map[string]bool)
	sealedSeen := make(map[string]bool)

	process := func(frames []nativeStreamFrame, wire []byte) error {
		for _, frame := range frames {
			if frame.Facts.ModelObserved {
				r.observeNativeFrameModel(frame.Facts.Model)
			}
			if frame.Facts.UsageObserved {
				r.observeNativeFrameUsage(frame.Facts.Usage)
			}
			events := frame.Events
			branches := frame.Facts.AnswerBranches
			reasoning := false
			semantic, text := false, false
			if !rawResponses && frame.Terminal &&
				r.clientID == protocol.OpenAIResponses && r.upstreamID == protocol.OpenAIResponses && r.carry == nil {
				if extra := terminalSealedReasoningEvents(frame.Facts.TerminalReasoning, reasoningSeen, sealedSeen); len(extra) > 0 {
					at := len(events)
					for i, event := range events {
						if event.Kind == protocol.EventFinish {
							at = i
							break
						}
					}
					events = insertTerminalEvents(events, extra)
					branches = insertNativeFactBranches(branches, at, len(extra))
					for _, event := range extra {
						sealedSeen[event.ID] = true
					}
				}
			}
			for i, event := range events {
				if (event.Kind == protocol.EventThinking || event.Kind == protocol.EventOpaque) && event.ID != "" {
					reasoningSeen[event.ID] = true
				}
				if event.Kind == protocol.EventOpaque && event.ID != "" {
					sealedSeen[event.ID] = true
				}
				if (event.Kind == protocol.EventThinking || event.Kind == protocol.EventOpaque) && event.Text != "" {
					reasoning = true
					if r.carry != nil {
						r.observeThinking(true)
					}
				}
				if event.Kind == protocol.EventFinish {
					r.observeNativeFinish(event.Finish)
					r.res.InputTransformations = event.InputTransformations
					if r.replayedCarry && len(event.InputTransformations) != 0 {
						return errf(CodeCarryRejected, carryRejectDetail)
					}
				}
				if nativeStreamEventSemantic(event) {
					semantic = true
					if event.Kind != protocol.EventThinking {
						r.thinking.answerOrTool = true
					}
					if frame.Facts.Recovered {
						r.recordNativeFrameRecovery(frame.Facts.Recovery)
					}
				}
				text = text || nativeStreamEventAnswerText(event)
				// Answer classification is read from the decoded upstream event
				// before restoration or client encoding, so a tool or unsupported
				// shape cannot be hidden by what the encoder later emits. A tool
				// envelope whose fragment was empty can be dropped by the Chat,
				// Responses and Anthropic decoders, so the backend's typed frame
				// fact is consulted too, and that fact names the answer branch of
				// a text event.
				observed := inspectNativeAnswer(event)
				if frame.Facts.DroppedTool {
					r.answer.rejectShape()
				}
				if event.Kind == protocol.EventText && event.Text != "" {
					observed.branch = nativeFactAnswerBranch(branches, i)
				}
				r.answer.observe(observed)
				if r.streamInterrupted() {
					return errNativeInterrupted
				}
				if rawResponses {
					continue
				}
				if r.carry != nil {
					filtered, keep, err := r.carry.event(event)
					if err != nil {
						return err
					}
					if !keep {
						continue
					}
					event = filtered
				} else if event.Kind == protocol.EventOpaque && r.dropsSealedReasoning() {
					continue
				}
				restored, err := restore.pushTracked(event)
				if err != nil {
					return &nativeRestoreFailure{err: err}
				}
				if restore.firstTextDeferred {
					// The first content event was withheld as a candidate tail,
					// so the delivered first-text instant is later than its
					// source event and the window cannot be certified.
					r.answer.rejectShape()
				}
				if err := r.writeNativeStreamEvents(encoder, restored, &buffered, &deferredCustomArgs); err != nil {
					return err
				}
			}
			// One Responses frame can update several issued messages. Make all
			// of its phase changes durable together before marking the terminal.
			if r.carry != nil && r.carry.phasesDirty {
				if r.streamInterrupted() {
					return errNativeInterrupted
				}
				if err := r.carry.flushPhases(); err != nil {
					return err
				}
			}
			if frame.Terminal {
				terminal = true
			}
			if rawResponses && !terminal {
				if err := r.sendNativeThinkingFrame(wire, semantic, text, &buffered); err != nil {
					return err
				}
			}
			r.observeThinking(reasoning)
			if r.thinking.pending && r.res.Thinking == ThinkingObserved {
				if err := r.releaseThinkingFrames(); err != nil {
					return errNativeWrite
				}
			}
		}
		return nil
	}

	// Only the raw path needs exact framing bytes; feed the same decoder one
	// complete SSE frame at a time, leaving all semantic validation in it.
	var scanner *eventScanner
	firstWireFrame := true
	if rawResponses {
		scanner = newEventScanner(reader, MaxSSEEventBytes, nil)
		scanner.keepBlank = true
	}
	for {
		if r.streamInterrupted() {
			return r.readFailure(nil)
		}
		var chunk []byte
		var readErr error
		if rawResponses {
			var ev Event
			ev, readErr = scanner.next()
			chunk = ev.Raw
		} else {
			var n int
			n, readErr = reader.Read(buffer)
			chunk = buffer[:n]
		}
		if r.streamInterrupted() {
			return r.readFailure(readErr)
		}
		if len(chunk) > 0 {
			if rawResponses && (hasBareCR(chunk) || firstWireFrame && bytes.HasPrefix(chunk, []byte("\ufeff"))) {
				// Clients recognize bare CR and strip an initial BOM; the decoder
				// does neither. Do not forward differently interpreted frames.
				return r.nativeStreamFailure(encoder, &protocol.Error{Code: protocol.CodeStreamProtocol})
			}
			firstWireFrame = false
			frames, feedErr := decoder.Feed(chunk)
			if rawResponses && len(frames) != 0 {
				if clean := withoutResponsesDiagnostics(frames[0].Native, true); clean != nil {
					chunk = replaceDataLines(chunk, clean)
					if len(chunk) > MaxSSEEventBytes {
						return r.nativeStreamFailure(encoder, &protocol.Error{Code: protocol.CodeFrameTooLarge})
					}
				}
			}
			// Deliver the valid prefix the decoder already returned before acting
			// on its error. A prefix failure (cancellation, write, restore,
			// conversion) keeps its authority over the later decoder error, and a
			// prefix that reaches the first data frame commits exactly as it
			// would when the frames arrive in separate reads.
			wire := chunk
			if rawResponses && feedErr == nil && (len(frames) == 0 || frames[0].Terminal || len(rawPending) != 0) {
				if len(rawPending)+len(chunk) > MaxNonStreamResponseBytes {
					return r.nativeStreamFailure(encoder, &protocol.Error{Code: protocol.CodeOutputTooLarge})
				}
				rawPending = append(rawPending, chunk...)
				wire = rawPending
			}
			if err := process(frames, wire); err != nil {
				return r.nativeProcessFailure(encoder, err)
			}
			if rawResponses && len(frames) > 0 && !terminal {
				rawPending = nil
			}
			if feedErr != nil {
				if r.streamInterrupted() {
					return r.readFailure(nil)
				}
				if nativeStreamUpstreamFailed(feedErr) {
					// Never scan a network-read tail: only the decoder's actual
					// failing frame may supply finite upstream evidence.
					r.observeNativeStreamError(decoder.UpstreamErrorFrame())
					if r.res.Failure.Class == upstream.FailureNone && r.upstreamID != protocol.Ollama {
						feedErr = &protocol.Error{Code: protocol.CodeStreamProtocol, Detail: "upstream stream error has no finite evidence"}
					}
					// A decoded upstream error event is provisional switch
					// evidence even when its finite class is unknown; the shared
					// predicate still applies the classifier veto.
					r.markProvisionalFailure()
				}
				return r.nativeStreamFailure(encoder, feedErr)
			}
		}
		if readErr != nil {
			if errors.Is(readErr, ErrEventTooLarge) {
				return r.nativeStreamFailure(encoder, &protocol.Error{Code: protocol.CodeFrameTooLarge})
			}
			if errors.Is(readErr, ErrTruncatedEvent) {
				return r.nativeStreamFailure(encoder, &protocol.Error{Code: protocol.CodeStreamTruncated})
			}
			if errors.Is(readErr, errThinkingBufferLimit) {
				return r.failThinkingBuffer()
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			return r.readFailure(readErr)
		}
	}

	if r.streamInterrupted() {
		return r.readFailure(nil)
	}
	frames, closeErr := decoder.Close()
	if closeErr != nil {
		if nativeStreamUpstreamFailed(closeErr) {
			r.observeNativeStreamError(decoder.UpstreamErrorFrame())
		}
		return r.nativeStreamFailure(encoder, closeErr)
	}
	if err := process(frames, nil); err != nil {
		return r.nativeProcessFailure(encoder, err)
	}
	if !terminal {
		return r.nativeStreamFailure(encoder, &protocol.Error{
			Code:   protocol.CodeStreamTruncated,
			Detail: "stream ended before its terminal",
		})
	}

	tail, err := restore.finishTracked()
	if err != nil {
		return r.nativeRestoreFailure(encoder)
	}
	if err := r.writeNativeStreamEvents(encoder, tail, &buffered, &deferredCustomArgs); err != nil {
		return r.nativeProcessFailure(encoder, err)
	}

	end := rawPending
	if !rawResponses {
		end, err = encoder.End()
		if err != nil {
			return r.nativeStreamFailure(encoder, err)
		}
	}
	if len(end) > 0 {
		buffered.hold(deferredCustomArgs.counts)
		buffered.semantic = buffered.semantic || deferredCustomArgs.semantic
		if err := r.sendNativeThinkingFrame(end, false, false, &buffered); err != nil {
			return r.nativeProcessFailure(encoder, err)
		}
	}
	if r.thinking.pending {
		if r.rejectThinkingTerminal() {
			return r.failThinkingNotObserved()
		}
		if err := r.releaseThinkingFrames(); err != nil {
			return r.writeFailure()
		}
	}
	if err := r.flushProvisional(); err != nil {
		return r.writeFailure()
	}
	return r.complete()
}

// nativeBufferedOutput remembers semantic output, delivered answer text and
// restored counts the encoder has not emitted yet. Gemini and Ollama buffer
// tool calls until End or their next frame; Gemini also buffers one native part
// group until PartEnd. That output counts only after the eventual write and
// flush succeed.
type nativeBufferedOutput struct {
	semantic   bool
	answerText bool
	counts     map[string]uint64
}

func (b *nativeBufferedOutput) hold(counts map[string]uint64) {
	if len(counts) == 0 {
		return
	}
	if b.counts == nil {
		b.counts = make(map[string]uint64, len(counts))
	}
	for replacement, count := range counts {
		b.counts[replacement] += count
	}
}

// writeNativeStreamEvents encodes one restored event and writes every complete
// client frame it produced. Semantic timing, business output and restored counts
// are recorded only after the write and flush succeeded.
func (r *relayRun) writeNativeStreamEvents(encoder nativeStreamEncoder, outputs []nativeRestoredEvent, buffered, deferredCustomArgs *nativeBufferedOutput) error {
	for _, output := range outputs {
		if r.streamInterrupted() {
			return errNativeInterrupted
		}
		event := output.Event
		out, err := encoder.Encode(event)
		if err != nil {
			return &nativeEncodeFailure{err: err}
		}
		if len(out) == 0 {
			semantic := nativeStreamEventSemantic(event)
			if r.clientID == protocol.OpenAIResponses && event.Kind == protocol.EventToolArgs {
				// Ordinary function args always emit a delta. A custom wrapper
				// emits only at End, not with intervening text or reasoning.
				deferredCustomArgs.semantic = deferredCustomArgs.semantic || semantic
				deferredCustomArgs.hold(output.Restored)
			} else if nativeStreamEventBuffered(r.clientID, event) {
				buffered.semantic = buffered.semantic || semantic
				buffered.answerText = buffered.answerText || nativeStreamEventAnswerText(event)
				if nativeStreamEventAnswerText(event) {
					// The client encoder retained this answer text until a later
					// frame or End, so the delivered text timing is not the
					// upstream text timing. FirstTextAt is still recorded from
					// the real write, but the delivery window stays unknown.
					r.answer.rejectShape()
				}
				buffered.hold(output.Restored)
			} else if semantic || len(output.Restored) > 0 {
				return &nativeEncodeFailure{err: &protocol.Error{
					Code: protocol.CodeUnsupported, Detail: "client stream cannot represent this output",
				}}
			}
			continue
		}
		// The supported buffering encoders include every pending event in this
		// later frame, so the counts of that exact write can be committed now.
		buffered.hold(output.Restored)
		if err := r.sendNativeThinkingFrame(out, nativeStreamEventSemantic(event), nativeStreamEventAnswerText(event), buffered); err != nil {
			return err
		}
	}
	return nil
}

func (r *relayRun) sendNativeThinkingFrame(out []byte, semantic, text bool, buffered *nativeBufferedOutput) error {
	frame := privacyFrame{Raw: out, Semantic: semantic || buffered.semantic, AnswerText: text || buffered.answerText, Restored: buffered.counts}
	*buffered = nativeBufferedOutput{}
	if err := r.sendThinkingFrame(frame, false); err != nil {
		if errors.Is(err, errThinkingBufferLimit) {
			return err
		}
		return errNativeWrite
	}
	return nil
}

// Empty output is not evidence of buffering. Only these audited encoder paths
// retain content, and their next output (or End) includes all retained events.
func nativeStreamEventBuffered(client protocol.ID, event protocol.Event) bool {
	if client == protocol.Gemini && event.GeminiPart != nil && event.GeminiPart.Position >= 0 {
		return !event.PartEnd
	}
	if (client == protocol.OpenAIResponses || client == protocol.AnthropicMessages) &&
		event.Kind == protocol.EventImage {
		// A repeated HTTPS image is suppressed after the one notice. The event
		// is semantic but intentionally produces no bytes. Messages also emits
		// its notice at End when a tool block is still open.
		return true
	}
	return (client == protocol.Gemini || client == protocol.Ollama) &&
		(event.Kind == protocol.EventToolStart || event.Kind == protocol.EventToolArgs)
}

func nativeStreamEventSemantic(event protocol.Event) bool {
	switch event.Kind {
	case protocol.EventText, protocol.EventThinking:
		return event.Text != ""
	case protocol.EventToolStart:
		return event.Name != ""
	case protocol.EventToolArgs:
		return event.Text != ""
	case protocol.EventImage:
		// An inline image, a URL reference and the empty-source fixed notice
		// are all real downstream output.
		return true
	}
	return false
}

// nativeStreamEventAnswerText reports non-empty answer content, not reasoning or
// tool arguments. A buffered Gemini part or tool output therefore never records
// the first text instant until its real client frame is written.
func nativeStreamEventAnswerText(event protocol.Event) bool {
	return event.Kind == protocol.EventText && event.Text != ""
}

// nativeChatDoneFrame reports the exact Chat terminal marker the decoder has
// already validated. It is not a usage observation and must not reach the
// shared native normalizer, whose invalid state is sticky.
func nativeChatDoneFrame(id protocol.ID, frame protocol.Frame) bool {
	return id == protocol.OpenAIChat && frame.Terminal && bytes.Equal(bytes.TrimSpace(frame.Native), []byte("[DONE]"))
}

func nativeStreamUpstreamFailed(err error) bool {
	var protocolErr *protocol.Error
	return errors.As(err, &protocolErr) && protocolErr.Code == protocol.CodeUpstreamFailed
}

func nativeStreamTruncated(err error) bool {
	var protocolErr *protocol.Error
	return errors.As(err, &protocolErr) && protocolErr.Code == protocol.CodeStreamTruncated
}

// observeNativeStreamError classifies only the decoder-validated failing frame.
// Unknown or over-bound errors remain neutral and never authorize fallback.
func (r *relayRun) observeNativeStreamError(data []byte) {
	if message, ok := upstream.ExtractUpstreamErrorMessage(data); ok {
		r.reportUpstreamFailure(message)
	}
	if r.upstreamID == protocol.Ollama {
		return
	}
	kind := nativeEnvelopeKind(r.upstreamID)
	if r.upstreamID == protocol.OpenAIChat {
		kind = upstream.EnvelopeSSE
	}
	failure := r.classifier.ClassifyErrorEnvelope(kind, r.resp.StatusCode, data)
	r.res.Failure = failure
	if failure.Class != upstream.FailureNone {
		r.res.declaredUpstreamFailure = r.upstreamID != protocol.OpenAIChat || declaredStreamFailure(data)
	}
	if r.upstreamID == protocol.OpenAIChat && r.provisionalHolding() {
		r.vetoSentFieldSSE(data)
	}
}

func (r *relayRun) nativeProcessFailure(encoder nativeStreamEncoder, err error) (RelayResult, error) {
	if carryErr, ok := carryRelayFailure(err); ok {
		if !r.headersSent() {
			return r.failResponseLocally(carryErr.Code, carryErr.Detail)
		}
		if !r.clientSawData() {
			return r.fail(carryErr.Code, carryErr.Detail)
		}
		if err := r.writeNativeFailFrame(encoder, carryErr.Code, carryErr.Detail); err != nil {
			return r.writeFailure()
		}
		return r.fail(carryErr.Code, carryErr.Detail)
	}
	switch {
	case errors.Is(err, errThinkingBufferLimit):
		return r.failThinkingBuffer()
	case errors.Is(err, errNativeInterrupted):
		return r.readFailure(nil)
	case errors.Is(err, errNativeWrite):
		return r.writeFailure()
	}
	var restoreFailure *nativeRestoreFailure
	if errors.As(err, &restoreFailure) {
		return r.nativeRestoreFailure(encoder)
	}
	var encodeFailure *nativeEncodeFailure
	if errors.As(err, &encodeFailure) {
		return r.nativeStreamFailure(encoder, encodeFailure.err)
	}
	return r.nativeStreamFailure(encoder, err)
}

// nativeRestoreFailure keeps a failed push/finish from being hidden behind a
// later successful flush or terminal. Before commit it writes a fixed native
// error envelope; after the first data frame it writes only the client
// in-stream error frame; a provisional response ends without either.
func (r *relayRun) nativeRestoreFailure(encoder nativeStreamEncoder) (RelayResult, error) {
	r.res.Diagnostic = DiagnosticStream
	if !r.headersSent() {
		return r.failResponseLocally(CodeTransformFailed, privacyRestoreDetail)
	}
	if !r.clientSawData() {
		return r.fail(CodeTransformFailed, privacyRestoreDetail)
	}
	if err := r.writeNativeFailFrame(encoder, CodeTransformFailed, privacyRestoreDetail); err != nil {
		return r.writeFailure()
	}
	return r.fail(CodeTransformFailed, privacyRestoreDetail)
}

func (r *relayRun) nativeStreamFailure(encoder nativeStreamEncoder, err error) (RelayResult, error) {
	code, detail := nativeStreamErrorCategory(err)
	// A decoder-validated upstream error frame keeps the upstream-stream cause.
	// Every other native stream failure is a local representation/bound cause.
	if nativeStreamUpstreamFailed(err) {
		r.res.Diagnostic = DiagnosticUpstreamStream
	} else if r.res.Diagnostic == "" {
		r.res.Diagnostic = DiagnosticStream
	}
	if !r.headersSent() {
		return r.failResponseLocally(code, detail)
	}
	// Only a decoder-validated error envelope or a truncated source is upstream
	// evidence for a provisional switch. A local encode/representation failure
	// ends the response even before the first data frame.
	if nativeStreamUpstreamFailed(err) || nativeStreamTruncated(err) {
		r.markProvisionalFailure()
	}
	if !r.clientSawData() {
		return r.fail(code, detail)
	}
	if failErr := r.writeNativeFailFrame(encoder, code, nativeStreamFailureMessage(code)); failErr != nil {
		return r.writeFailure()
	}
	return r.fail(code, detail)
}

// writeNativeFailFrame emits the client protocol's in-stream error frame. It is
// only called after commit: no HTTP status changes, no success terminal and no
// upstream bytes are reflected.
func (r *relayRun) writeNativeFailFrame(encoder nativeStreamEncoder, code, message string) error {
	if encoder == nil {
		return nil
	}
	frame := encoder.Fail(protocol.ErrorInfo{Type: code, Message: message})
	if len(frame) == 0 {
		return nil
	}
	written, err := r.writeStreamFrameCount(frame)
	r.res.BytesForwarded += int64(written)
	return err
}

func nativeStreamErrorCategory(err error) (code, detail string) {
	var protocolErr *protocol.Error
	if errors.As(err, &protocolErr) {
		switch protocolErr.Code {
		case protocol.CodeStreamTruncated:
			return CodeStreamTruncated, "stream ended before a normal terminal marker"
		case protocol.CodeFrameTooLarge:
			return CodeSSEEventTooLarge, "sse event exceeds the fixed limit"
		case protocol.CodeUpstreamFailed:
			return CodeStreamFailed, "upstream reported a stream error"
		case protocol.CodeOutputTooLarge:
			return CodeResponseTooLarge, "stream output exceeds the fixed limit"
		default:
			return CodeUpstreamProtocolMismatch, "upstream stream is not a supported native representation"
		}
	}
	return CodeStreamFailed, "upstream stream failed"
}

func nativeStreamFailureMessage(code string) string {
	switch code {
	case CodeStreamTruncated:
		return "upstream stream ended before its native terminal"
	case CodeStreamFailed:
		return "upstream reported a stream failure"
	case CodeSSEEventTooLarge, CodeResponseTooLarge:
		return "upstream stream exceeds the fixed limit"
	}
	return "upstream stream is not a supported native representation"
}
