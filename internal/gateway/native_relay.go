package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"strings"

	"sluice/internal/decisions"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

func (r *relayRun) rawResponsesRelay() bool {
	if r.clientID != protocol.OpenAIResponses || r.upstreamID != protocol.OpenAIResponses || r.carry != nil {
		return false
	}
	// The raw path is safe whenever restoration cannot change any byte. A
	// restorer may still be non-nil after privacy preparation with no mapping,
	// and rebuilding equivalent JSON would lose the upstream's exact IDs and
	// event bytes for no benefit.
	return r.restorer == nil || !r.restorer.CanRestore()
}

// nativeNonStream relays one complete native response through the audited
// codecs: native shape validation and typed source observation, event-based
// restoration, client encoding (unless the validated wire body can be kept),
// then the ordinary single commit/write.
// The answer classification is read from the decoded upstream events before
// conversion. Native relays always set Usage; a non-stream response is
// delivered whole and never produces a first-text instant or window.
func (r *relayRun) nativeNonStream() (RelayResult, error) {
	body := io.Reader(&reportingReader{r: r.resp.Body, onRead: r.onUpstreamBytes})
	data, err := io.ReadAll(io.LimitReader(body, MaxNonStreamResponseBytes+1))
	if err != nil || r.ctx.Err() != nil || r.idleFired.Load() || r.totalFired.Load() {
		return r.readFailure(err)
	}
	if int64(len(data)) > MaxNonStreamResponseBytes {
		return r.fail(CodeResponseTooLarge, "non-stream response exceeds the fixed limit")
	}

	rawResponses := r.rawResponsesRelay()
	// The raw bypass forwards the exact upstream wire, including the
	// diagnostic stripping of validated Responses bytes. Its Go adapter proves
	// success bytes without conversion but never classifies a rejected body:
	// the projection wrapper supplies the linked Rust failure evidence. Every
	// other native non-stream body uses the linked Rust backend and its typed
	// failure projection, never the Go raw parse.
	var codec nativeResponseCodec
	if rawResponses {
		codec = withNativeFailureProjection(rawResponsesNativeResponseCodec{
			goNativeResponseCodec: goNativeResponseCodec{
				upstream:   r.upstreamID,
				client:     r.clientID,
				classifier: r.classifier,
			},
		})
	} else {
		codec = withNativeFailureProjection(nativeResponseCodecFactory(r))
	}
	defer codec.Release()
	decoded, decodeErr := codec.Decode(data)
	if decodeErr != nil {
		// A native error envelope is finite health evidence, but the actual
		// HTTP status remains the one the upstream returned. Only a validated
		// finite envelope sets the continuation fact; malformed, truncated,
		// unknown or over-bound bodies keep a zero Failure. A backend that
		// refuses this Go parse establishes the same evidence through the typed
		// projection capability, and one without it fails closed.
		if codec.AllowsGoErrorClassification() {
			r.res.Failure = r.classifier.ClassifyErrorEnvelope(nativeEnvelopeKind(r.upstreamID), r.resp.StatusCode, data)
			if message, ok := upstream.ExtractUpstreamErrorMessage(data); ok {
				r.reportUpstreamFailure(message)
			}
			if r.res.Failure.Class != upstream.FailureNone {
				r.res.declaredUpstreamFailure = true
			}
		} else if projector, ok := codec.(nativeFailureProjector); ok {
			r.applyProjectedFailure(projector, data)
		}
		return r.failResponseLocally(CodeUpstreamProtocolMismatch, "upstream response is not a supported native representation")
	}
	// Observation happens on the shape-validated native facts, before any
	// conversion or local identifier generation. Missing/invalid usage never
	// fails an otherwise valid body.
	if decoded.Facts.ModelObserved {
		r.observeNativeFrameModel(decoded.Facts.Model)
	}
	if decoded.Facts.UsageObserved {
		r.observeNativeFrameUsage(decoded.Facts.Usage)
	}
	r.observeNativeFinish(decoded.Response.Finish)
	r.res.InputTransformations = decoded.Response.InputTransformations
	if r.replayedCarry && len(decoded.Response.InputTransformations) != 0 {
		return r.failResponseLocally(CodeCarryRejected, carryRejectDetail)
	}
	semantic := nativeResponseSemantic(decoded.Response)
	if r.carry != nil {
		r.observeNativeThinking(decoded.Response)
		carried, carryErr := r.carry.parts(decoded.Response)
		if carryErr != nil {
			return r.failResponseLocally(CodeCarryUnavailable, carryWriteDetail)
		}
		decoded.Response = carried
	} else if r.dropsSealedReasoning() {
		r.observeNativeThinking(decoded.Response)
		decoded.Response = withoutSealedReasoning(decoded.Response)
	}

	out := data
	var restoredCounts map[string]uint64
	if rawResponses {
		if clean := decoded.Facts.CleanedResponses; clean != nil {
			out = clean
		}
	} else {
		restored, counts, restoreErr := r.restoreNativeResponse(decoded.Response)
		if restoreErr != nil {
			return r.failPrivacy()
		}
		if len(counts) == 0 && r.clientID == protocol.OpenAIResponses && r.upstreamID == protocol.OpenAIResponses {
			// Same-protocol restoration found nothing to replace, so the
			// validated upstream bytes already are the exact client
			// representation. Keep them instead of rebuilding equivalent JSON
			// with new identifiers.
			if clean := decoded.Facts.CleanedResponses; clean != nil {
				out = clean
			}
		} else {
			toEncode := decoded
			toEncode.Response = restored
			var encodeErr error
			out, encodeErr = codec.Encode(toEncode)
			if encodeErr != nil {
				if nativeResponseOutputTooLarge(encodeErr) {
					return r.failResponseLocally(CodeResponseTooLarge, "restored response exceeds the fixed limit")
				}
				return r.failResponseLocally(CodeTransformFailed, "upstream response cannot be represented in the client protocol")
			}
			restoredCounts = counts
		}
	}
	if int64(len(out)) > MaxNonStreamResponseBytes {
		return r.failResponseLocally(CodeResponseTooLarge, "restored response exceeds the fixed limit")
	}
	if r.carry == nil {
		r.observeNativeThinking(decoded.Response)
	}
	r.thinking.answerOrTool = semantic
	if r.rejectThinkingTerminal() {
		return r.failThinkingNotObserved()
	}

	// Eligibility is read from the validated native response, but TTFT and
	// business success are recorded only after the complete downstream write.
	if semantic && decoded.Facts.Recovered {
		r.recordNativeFrameRecovery(decoded.Facts.Recovery)
	}
	if err := r.write(out); err != nil {
		return r.writeFailure()
	}
	r.res.BytesForwarded += int64(len(out))
	if semantic {
		r.markSemantic()
	}
	r.addPrivacyRestored(restoredCounts)
	return r.complete()
}

// terminalSealedReasoning returns the sealed reasoning values that a terminal
// Responses output snapshot carries for items the client already received but
// whose output_item.done omitted encrypted_content. The decoder validates this
// snapshot before the relay sees it, so the parse here is a bounded extraction,
// not a second shape check. An item the encoder never saw is not synthesized:
// adding it after later output would violate source order, and its summary was
// already omitted by the existing terminal handling.
func terminalSealedReasoning(raw json.RawMessage, reasoningSeen, sealedSeen map[string]bool) []protocol.Event {
	if len(raw) == 0 || len(reasoningSeen) == 0 {
		return nil
	}
	var event struct {
		Response struct {
			Output []struct {
				Type             string `json:"type"`
				ID               string `json:"id"`
				EncryptedContent string `json:"encrypted_content"`
			} `json:"output"`
		} `json:"response"`
	}
	if json.Unmarshal(raw, &event) != nil {
		return nil
	}
	var out []protocol.Event
	for index, item := range event.Response.Output {
		if item.Type != "reasoning" || item.ID == "" || item.EncryptedContent == "" {
			continue
		}
		if !reasoningSeen[item.ID] || sealedSeen[item.ID] {
			continue
		}
		out = append(out, protocol.Event{
			Kind:      protocol.EventOpaque,
			Text:      item.EncryptedContent,
			ID:        item.ID,
			ItemIndex: index,
			Origin:    protocol.OpenAIResponses,
		})
	}
	return out
}

// insertTerminalEvents places recovered terminal metadata before the finish
// event so retained reasoning summary text drains first and the encoder sees
// the sealed value while it can still attach it to the right item.
func insertTerminalEvents(events, extra []protocol.Event) []protocol.Event {
	if len(extra) == 0 {
		return events
	}
	at := len(events)
	for i, event := range events {
		if event.Kind == protocol.EventFinish {
			at = i
			break
		}
	}
	out := make([]protocol.Event, 0, len(events)+len(extra))
	out = append(out, events[:at]...)
	out = append(out, extra...)
	out = append(out, events[at:]...)
	return out
}

// withoutResponsesDiagnostics keeps upstream transformation IDs and free text
// private. The validated decoder already records the finite reasons separately.
// Return nil when the validated envelope needs no rewrite.
func withoutResponsesDiagnostics(data []byte, stream bool) []byte {
	const key = "input_transformations"
	var top map[string]json.RawMessage
	_ = json.Unmarshal(data, &top) // The native decoder has validated the JSON.
	_, changed := top[key]
	delete(top, key)
	if stream && top["response"] != nil {
		var response map[string]json.RawMessage
		if json.Unmarshal(top["response"], &response) == nil && response[key] != nil {
			delete(response, key)
			top["response"], _ = json.Marshal(response)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	// Compact JSON is also safe in one SSE data line.
	clean, _ := json.Marshal(top)
	return clean
}

func (r *relayRun) observeNativeThinking(decoded *protocol.Response) {
	for _, part := range decoded.Parts {
		if part.Kind == protocol.PartThinking && (part.Text != "" || part.Opaque != "") {
			r.observeThinking(true)
			return
		}
	}
}

// dropsSealedReasoning reports a Responses answer whose sealed reasoning has no
// place to go: no carry will replay it, and the client protocol cannot hold it.
// Third-party relays return such items as the official API does, so refusing
// them would fail every answer in which the model reasoned.
func (r *relayRun) dropsSealedReasoning() bool {
	return r.carry == nil && r.upstreamID == protocol.OpenAIResponses && r.clientID != protocol.OpenAIResponses
}

// withoutSealedReasoning removes the ciphertext and keeps any readable summary.
func withoutSealedReasoning(resp *protocol.Response) *protocol.Response {
	out := *resp
	out.Parts = nil
	for _, part := range resp.Parts {
		if part.Kind == protocol.PartThinking {
			part.Opaque = ""
			if part.Text == "" && part.Signature == "" {
				continue
			}
		}
		out.Parts = append(out.Parts, part)
	}
	return &out
}

// restoreNativeResponse applies the shared event restoration adapter to a
// complete native response. The original part order, identifiers and signatures
// are retained; only the restorable text/thinking/argument payloads are
// replaced by their restored form. A signature whose covered content changed is
// refused instead of being reattached to bytes it no longer signs.
func (r *relayRun) restoreNativeResponse(resp *protocol.Response) (*protocol.Response, map[string]uint64, error) {
	restore := newNativeRestore(r.restorer)
	text := make(map[int]*strings.Builder)
	thinking := make(map[int]*strings.Builder)
	arguments := make(map[int]*strings.Builder)
	for i, part := range resp.Parts {
		switch part.Kind {
		case protocol.PartText:
			text[i] = &strings.Builder{}
		case protocol.PartThinking:
			thinking[i] = &strings.Builder{}
		case protocol.PartToolCall:
			arguments[i] = &strings.Builder{}
		}
	}
	counts := make(map[string]uint64)
	collect := func(outputs []nativeRestoredEvent) {
		for _, output := range outputs {
			event := output.Event
			switch event.Kind {
			case protocol.EventText:
				if builder := text[event.ItemIndex]; builder != nil {
					builder.WriteString(event.Text)
				}
			case protocol.EventThinking:
				if builder := thinking[event.ItemIndex]; builder != nil {
					builder.WriteString(event.Text)
				}
			case protocol.EventToolArgs:
				if builder := arguments[event.Index]; builder != nil {
					builder.WriteString(event.Text)
				}
			}
			for replacement, count := range output.Restored {
				counts[replacement] += count
			}
		}
	}
	push := func(event protocol.Event) error {
		outputs, err := restore.pushTracked(event)
		if err != nil {
			return err
		}
		collect(outputs)
		return nil
	}
	for i, part := range resp.Parts {
		switch part.Kind {
		case protocol.PartText:
			if part.Text != "" {
				if err := push(protocol.Event{Kind: protocol.EventText, ItemIndex: i, Text: part.Text}); err != nil {
					return nil, nil, err
				}
			}
		case protocol.PartThinking:
			if part.Text != "" {
				if err := push(protocol.Event{Kind: protocol.EventThinking, ItemIndex: i, Text: part.Text}); err != nil {
					return nil, nil, err
				}
			}
		case protocol.PartToolCall:
			if err := push(protocol.Event{Kind: protocol.EventToolStart, Index: i, ID: part.ID, Name: part.Name}); err != nil {
				return nil, nil, err
			}
			if args := nativePartArguments(part); args != "" {
				if err := push(protocol.Event{Kind: protocol.EventToolArgs, Index: i, Text: args}); err != nil {
					return nil, nil, err
				}
			}
		}
		if part.Signature != "" {
			if err := push(protocol.Event{Kind: protocol.EventSignature, ItemIndex: i, Signature: part.Signature, Origin: part.Origin}); err != nil {
				return nil, nil, err
			}
		}
		if part.Opaque != "" {
			if err := push(protocol.Event{Kind: protocol.EventOpaque, ItemIndex: i, Text: part.Opaque, Origin: part.Origin}); err != nil {
				return nil, nil, err
			}
		}
	}
	tail, err := restore.finishTracked()
	if err != nil {
		return nil, nil, err
	}
	collect(tail)

	out := *resp
	out.Parts = append([]protocol.Part(nil), resp.Parts...)
	for i := range out.Parts {
		switch out.Parts[i].Kind {
		case protocol.PartText:
			if builder := text[i]; builder != nil {
				out.Parts[i].Text = builder.String()
			}
		case protocol.PartThinking:
			if builder := thinking[i]; builder != nil {
				out.Parts[i].Text = builder.String()
			}
		case protocol.PartToolCall:
			builder := arguments[i]
			if builder == nil {
				continue
			}
			value := builder.String()
			out.Parts[i].ArgsText = value
			if out.Parts[i].Args != nil {
				if isJSONObject(value) {
					out.Parts[i].Args = json.RawMessage(value)
				} else {
					out.Parts[i].Args = nil
				}
			}
		}
		// A same-protocol signature covers the content it accompanied. The
		// generic event adapter already rejects rewritten text/thinking
		// channels; tool arguments are compared here so a restored ordinary
		// Gemini functionCall never keeps a signature for bytes it no longer
		// covers.
		if nativeSignedContentChanged(resp.Parts[i], out.Parts[i]) {
			return nil, nil, errPrivacyRestore
		}
	}
	if len(counts) == 0 {
		counts = nil
	}
	return &out, counts, nil
}

func nativePartArguments(part protocol.Part) string {
	if part.ArgsText != "" {
		return part.ArgsText
	}
	if part.Args != nil {
		return string(part.Args)
	}
	return ""
}

// nativeSignedContentChanged reports whether restoration replaced content that a
// same-protocol signature covers. A signature-only part has no covered bytes and
// stays valid; an unchanged part keeps its original structure.
func nativeSignedContentChanged(before, after protocol.Part) bool {
	if after.Signature == "" {
		return false
	}
	switch after.Kind {
	case protocol.PartText, protocol.PartThinking:
		return after.Text != before.Text
	case protocol.PartToolCall:
		return nativePartArguments(after) != nativePartArguments(before)
	}
	return false
}

func isJSONObject(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Valid([]byte(trimmed))
}

func nativeResponseSemantic(resp *protocol.Response) bool {
	for _, part := range resp.Parts {
		switch part.Kind {
		case protocol.PartText, protocol.PartThinking:
			if part.Text != "" {
				return true
			}
		case protocol.PartToolCall:
			if part.Name != "" || nativePartArguments(part) != "" {
				return true
			}
		case protocol.PartImage:
			// Inline bytes, a URL source and the empty-source fixed notice are
			// all represented output; the target renders what it can.
			return true
		}
	}
	return false
}

func (r *relayRun) observeNativeFinish(finish protocol.Finish) {
	if finish == "" {
		return
	}
	value := string(finish)
	r.res.FinishReason = &value
}

// nativeResponseOutputTooLarge reports whether a backend encoder refused only
// because the encoded target body exceeded the fixed response bound. The Rust
// writer checks that bound per append, so a source under the upstream limit can
// fail while escaping expands its output; the Go oracle returns the larger body
// and the caller's post-encode check refuses it. Both are the same
// nonstream_response_too_large terminal, never a transformation failure.
func nativeResponseOutputTooLarge(err error) bool {
	if errors.Is(err, decisions.ErrResponseEventsTooLarge) {
		return true
	}
	var codecErr *decisions.ResponseCodecError
	return errors.As(err, &codecErr) && codecErr.Issue == decisions.ResponseCodecTooLarge
}

func nativeEnvelopeKind(id protocol.ID) upstream.ErrorEnvelopeKind {
	switch id {
	case protocol.OpenAIChat:
		return upstream.EnvelopeChat
	case protocol.OpenAIResponses:
		return upstream.EnvelopeResponses
	case protocol.AnthropicMessages:
		return upstream.EnvelopeMessages
	case protocol.Gemini:
		return upstream.EnvelopeGemini
	case protocol.Ollama:
		return upstream.EnvelopeOllama
	}
	return upstream.EnvelopeHTTP
}
