package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"sort"
	"unicode/utf8"

	"sluice/internal/privacy"
	"sluice/internal/upstream"
)

// maxPrivacyPendingBytes bounds the pending payload one reframing push holds: the
// borrowed upstream event frame (the approved input budget) plus every payload
// representation this adapter allocates for it — the decoded restorable text, one
// Restorer output chunk while it is framed, and the single encoded output frame.
// That is the approved two-maximum-SSE-frame budget: one input frame and one
// output frame together with their live temporaries. Candidate tails live inside
// the privacy Restorer's separate 256 KiB budget. A push that cannot fit fails
// explicitly before it allocates another output buffer.
const maxPrivacyPendingBytes = 2 * MaxSSEEventBytes

// privacyFramePrefix and privacyFrameSuffix frame one SSE data event.
const (
	privacyFramePrefix = "data: "
	privacyFrameSuffix = "\n\n"
)

// errPrivacyOverflow marks a restored body above the existing 32 MiB non-stream
// response bound.
var errPrivacyOverflow = errors.New("gateway: restored response exceeds the fixed limit")

// errPrivacyRestore marks a restoration failure that is not a downstream write
// failure: a mapping lease that is closed/unavailable, a channel budget
// overflow, or a restored body above the fixed response bound.
var errPrivacyRestore = errors.New("gateway: privacy restoration failed")

// errPrivacyWrite marks a downstream write or flush failure of one reframed
// frame. Relay classifies it through its existing write-failure path so the
// cancellation/timer causes are preserved.
var errPrivacyWrite = errors.New("gateway: privacy frame write failed")

// privacyRestoreDetail is the fixed client-safe detail of a restoration
// failure. It never carries response content, a replacement or an original.
const privacyRestoreDetail = "privacy restoration failed"

// restoreChatBody restores privacy replacements in one already-validated,
// already-mapped non-stream chat body. The top-level envelope, tool ids, types
// and names are copied, not rewritten; an argument string is restored as inner
// JSON text and is never newly validated as complete JSON. The returned counts
// are canonical replacement strings for memory-only reporting.
func restoreChatBody(data json.RawMessage, r *privacy.Restorer) (json.RawMessage, map[string]uint64, error) {
	if r == nil {
		return data, nil, nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, nil, errPrivacyRestore
	}
	var choices []map[string]json.RawMessage
	if err := json.Unmarshal(top["choices"], &choices); err != nil {
		return nil, nil, errPrivacyRestore
	}
	if len(choices) != 1 {
		return nil, nil, errChatShape
	}
	message, ok := chatObject(choices[0]["message"])
	if !ok {
		return nil, nil, errChatShape
	}
	counts := make(map[string]uint64)
	changed := false
	restore := func(raw json.RawMessage, mode privacy.TextMode) (json.RawMessage, error) {
		var text string
		if len(raw) == 0 || isJSONNull(raw) || json.Unmarshal(raw, &text) != nil {
			// Shape validation owns the wire type; a null or absent value is
			// forwarded unchanged.
			return raw, nil
		}
		result, err := r.RestoreText(text, mode)
		if err != nil {
			return nil, err
		}
		for replacement, count := range result.Restored {
			counts[replacement] += count
		}
		if result.Text == text {
			return raw, nil
		}
		encoded, err := json.Marshal(result.Text)
		if err != nil {
			return nil, err
		}
		changed = true
		return encoded, nil
	}
	for _, name := range []string{"content", "reasoning_content"} {
		raw, exists := message[name]
		if !exists {
			continue
		}
		restored, err := restore(raw, privacy.PlainText)
		if err != nil {
			return nil, nil, err
		}
		message[name] = restored
	}
	if raw, exists := message["tool_calls"]; exists && !isJSONNull(raw) {
		var calls []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &calls); err != nil {
			return nil, nil, errChatShape
		}
		toolChanged := false
		for i, call := range calls {
			function, ok := chatObject(call["function"])
			if !ok {
				continue
			}
			arguments, exists := function["arguments"]
			if !exists {
				continue
			}
			restored, err := restore(arguments, privacy.JSONArguments)
			if err != nil {
				return nil, nil, err
			}
			if bytes.Equal(restored, arguments) {
				continue
			}
			function["arguments"] = restored
			encoded, err := json.Marshal(function)
			if err != nil {
				return nil, nil, err
			}
			call["function"] = encoded
			calls[i] = call
			toolChanged = true
		}
		if toolChanged {
			encoded, err := json.Marshal(calls)
			if err != nil {
				return nil, nil, err
			}
			message["tool_calls"] = encoded
		}
	}
	if !changed {
		return data, countsOrNil(counts), nil
	}
	encodedMessage, err := json.Marshal(message)
	if err != nil {
		return nil, nil, err
	}
	choices[0]["message"] = encodedMessage
	encodedChoices, err := json.Marshal(choices)
	if err != nil {
		return nil, nil, err
	}
	top["choices"] = encodedChoices
	out, err := json.Marshal(top)
	if err != nil {
		return nil, nil, err
	}
	if int64(len(out)) > MaxNonStreamResponseBytes || !utf8.Valid(out) {
		return nil, nil, errPrivacyOverflow
	}
	return out, countsOrNil(counts), nil
}

func countsOrNil(counts map[string]uint64) map[string]uint64 {
	if len(counts) == 0 {
		return nil
	}
	return counts
}

// privacyTrace reports one payload lifetime event of a reframing push: the kind
// of representation, its size, the pending total reserved around it, and for an
// output frame the exact buffer that was allocated.
type privacyTrace func(kind string, size, reserved int, buf []byte)

// privacyFrame is one synchronous output frame from the streaming adapter.
// Restored carries the canonical replacement counts completed inside this
// frame; the relay adds them only after the write and flush succeed. Semantic
// carries the source channel's eligibility for a delayed fragment.
type privacyFrame struct {
	Raw      []byte
	Semantic bool
	// AnswerText reports non-empty restored content (not reasoning or tool
	// argument) or a non-empty refusal in this frame. It lets the relay record
	// the first delivered answer text without re-parsing the output.
	AnswerText bool
	Restored   map[string]uint64
}

// privacyChannelInfo remembers one logical channel's tool ownership so a tail
// released by a terminal or usage frame still names its tool index.
type privacyChannelInfo struct {
	toolIndex int
}

// privacyTextGroup is one logical string carried by an upstream event.
type privacyTextGroup struct {
	key       privacy.ChannelKey
	text      string
	toolIndex int
}

// privacyOwned is the pending payload one reframing push holds. Every
// representation that is live at the same time is charged:
//   - input: the borrowed upstream event frame. The scanner still owns it, but
//     it is the approved input half of the two-frame budget, so it is charged.
//   - text: the decoded restorable text of the current event,
//   - chunk: one Restorer output chunk while it is framed,
//   - frame: the single encoded output frame currently held.
//
// Tool-call identity and the rest of the envelope are json.RawMessage spans of
// the input frame; they are referenced, never copied, so they add no payload
// bytes. The total is capped at two maximum SSE frames and is checked before an
// oversize buffer is allocated, so an event whose input, decoded text and
// expansion cannot coexist fails explicitly as the contract requires.
type privacyOwned struct {
	input int
	text  int
	chunk int
	frame int
}

func (o privacyOwned) total() int { return o.input + o.text + o.chunk + o.frame }

// privacyDelivered records which parts of one upstream event were already
// forwarded downstream. It is per event, never per stream, so each source
// envelope travels exactly once even when its text is split, buffered as a
// candidate tail, or released by a later usage/terminal frame.
type privacyDelivered struct {
	// env covers the top-level and choice-level vendor extras, the
	// non-restorable delta fields and the tool identity of this event.
	env bool
	// usage covers the event's usage object.
	usage bool
}

// privacyStream restores content, reasoning and per-tool arguments of a
// choice-zero SSE stream. Push is synchronous: it hands each bounded output
// frame to emit and stops on the first error. It never starts a goroutine and
// never assembles all expanded frames.
type privacyStream struct {
	restorer *privacy.Restorer
	// owned is the pending payload of the push in progress and peak its
	// high-water mark; the two-frame bound is enforced as each part is charged.
	owned privacyOwned
	peak  int
	// trace, when set by a test, reports every payload buffer this push
	// allocates with the pending reservation covering it and the buffer itself.
	// Production leaves it nil; it exists so the resource regressions observe
	// the real allocation points and the buffer identity instead of a ledger
	// that could omit one.
	trace privacyTrace
	// semantic records a channel whose upstream text was eligible model output,
	// so a later tail still counts as the delayed output it carries.
	semantic map[privacy.ChannelKey]bool
	// contentSemantic/reasoningSemantic are this event's eligibility read from
	// the raw upstream delta. Only non-empty content and the configured
	// reasoning field are semantic; a stray local reasoning field is not.
	contentSemantic   bool
	reasoningSemantic bool
	toolSemantic      bool
	channels          map[privacy.ChannelKey]*privacyChannelInfo
	// answerTextSeen is true once a non-empty content fragment or refusal was
	// emitted.
	answerTextSeen bool
	// firstTextDeferred records that a non-empty content push emitted no text
	// before any answer text was delivered, so the first delivered answer text
	// is later than the upstream content that carried it.
	firstTextDeferred bool
}

// peakOwned is the high-water mark of the pending payload this stream has held.
// It exists for the resource regressions; production only reads the bound
// enforced before each payload allocation.
func (s *privacyStream) peakOwned() int {
	if s == nil {
		return 0
	}
	return s.peak
}

func (s *privacyStream) notePeak() {
	if total := s.owned.total(); total > s.peak {
		s.peak = total
	}
}

// chargeInput records the borrowed upstream event as this push's input budget.
// The scanner owns the bytes, but they stay live for the whole push because every
// frame references spans of them, so the approved input half of the two-frame
// budget is charged before anything is decoded.
func (s *privacyStream) chargeInput(ev Event) error {
	if len(ev.Raw) > MaxSSEEventBytes || len(ev.Data) > MaxSSEEventBytes {
		return errPrivacyRestore
	}
	s.owned.input = len(ev.Raw)
	s.notePeak()
	if s.trace != nil {
		s.trace("input", s.owned.input, s.owned.total(), nil)
	}
	return nil
}

// chargeText records the decoded restorable text of the current event. It is
// allocated by decoding the event's own spans, so the charge follows the decode
// but always precedes any output allocation or frame encoding.
func (s *privacyStream) chargeText(groups []privacyTextGroup) error {
	added := 0
	for _, group := range groups {
		added += len(group.text)
	}
	s.owned.text += added
	s.notePeak()
	if s.trace != nil && added > 0 {
		s.trace("text", added, s.owned.total(), nil)
	}
	if s.owned.total() > maxPrivacyPendingBytes {
		return errPrivacyRestore
	}
	return nil
}

// chargeChunk records the Restorer output chunk that is being framed. The chunk
// is live until the loop that writes all of its pieces finishes.
func (s *privacyStream) chargeChunk(size int) error {
	s.owned.chunk = size
	s.notePeak()
	if s.trace != nil {
		s.trace("chunk", size, s.owned.total(), nil)
	}
	if s.owned.total() > maxPrivacyPendingBytes {
		return errPrivacyRestore
	}
	return nil
}

// reserveFrame charges one output frame BEFORE its buffer is allocated. It fails
// without allocating when the total live payload would exceed the approved
// budget, so an oversize temporary is never built only to be rejected.
func (s *privacyStream) reserveFrame(size int) error {
	if size <= 0 || size > MaxSSEEventBytes {
		return errPrivacyRestore
	}
	total := s.owned.total() - s.owned.frame + size
	if total > maxPrivacyPendingBytes {
		if s.trace != nil {
			s.trace("refused", size, total, nil)
		}
		return errPrivacyRestore
	}
	s.owned.frame = size
	s.notePeak()
	if s.trace != nil {
		s.trace("reserve", size, s.owned.total(), nil)
	}
	return nil
}

// allocFrame is the adapter's only payload allocation. The frame length was
// computed by a counting pass and reserved against the pending budget first, so
// the allocation is exactly the emitted frame.
func (s *privacyStream) allocFrame(size int) []byte {
	buf := make([]byte, size)
	if s.trace != nil {
		s.trace("frame", size, s.owned.total(), buf)
	}
	return buf
}

// frameRoom is the largest output frame this push may allocate: the smaller of
// the 1 MiB SSE bound and the pending budget left after the input event, the
// decoded text and the Restorer chunk currently live.
func (s *privacyStream) frameRoom() int {
	room := maxPrivacyPendingBytes - s.owned.input - s.owned.text - s.owned.chunk
	if room > MaxSSEEventBytes {
		room = MaxSSEEventBytes
	}
	return room
}

// setSemanticEligibility records one upstream event's semantic eligibility
// before it is restored. Relay reads it from the raw upstream delta, before the
// reasoning field is remapped. Non-empty content, configured reasoning and
// delivered tool names/arguments are semantic; role-only frames and a stray
// local reasoning field are not.
func (s *privacyStream) setSemanticEligibility(data []byte, mapping upstream.ReasoningMapping) {
	if s == nil {
		return
	}
	s.contentSemantic, s.reasoningSemantic = containerEligibility(data, mapping, "delta")
	s.toolSemantic = toolSemanticOutput(data, "delta")
}

func newPrivacyStream(r *privacy.Restorer) *privacyStream {
	return &privacyStream{
		restorer: r,
		semantic: make(map[privacy.ChannelKey]bool),
		channels: make(map[privacy.ChannelKey]*privacyChannelInfo),
	}
}

// push restores one upstream event and emits its bounded output frames. A
// comment/keep-alive and a role-only frame are forwarded without waiting for a
// candidate tail; terminal and DONE frames first release every retained tail so
// content never crosses the terminal marker. A usage-only frame drains the
// retained text but keeps each channel's lexical state, because the upstream
// stream may continue the same logical string afterwards.
func (s *privacyStream) push(ev Event, emit func(privacyFrame) error) error {
	if s == nil || emit == nil {
		return nil
	}
	s.owned = privacyOwned{}
	if s.restorer == nil {
		return emit(privacyFrame{Raw: ev.Raw})
	}
	// The scanner bounds each event. Refusing a larger one here keeps a caller
	// that bypassed it from turning it into an owned temporary before the bound
	// is checked. The event frame itself is the approved input half of the
	// pending budget and stays charged for the whole push even though the
	// scanner owns the bytes.
	if err := s.chargeInput(ev); err != nil {
		return err
	}
	if ev.IsDone() {
		if err := s.finishAll(nil, true, emit); err != nil {
			return err
		}
		return s.emitRaw(ev.Raw, emit)
	}
	trimmed := bytes.TrimSpace(ev.Data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		// Comments, blank data fields and other non-chat frames carry nothing
		// to restore and must not be blocked behind a candidate tail.
		return s.emitRaw(ev.Raw, emit)
	}
	top, ok := privacyObject(trimmed)
	if !ok {
		return s.emitRaw(ev.Raw, emit)
	}
	choicesRaw, exists := top["choices"]
	if !exists {
		return s.emitRaw(ev.Raw, emit)
	}
	choices, ok := privacyArray(choicesRaw)
	if !ok {
		return s.emitRaw(ev.Raw, emit)
	}
	if len(choices) == 0 {
		// A usage-only frame does not end the logical string: the retained text
		// has to precede the usage metadata, but each channel keeps its lexical
		// and inner-JSON state for a later fragment of the same field.
		if err := s.finishAll(nil, false, emit); err != nil {
			return err
		}
		return s.emitRaw(ev.Raw, emit)
	}
	choice, ok := privacyObject(choices[0])
	if !ok {
		return s.emitRaw(ev.Raw, emit)
	}
	delta, ok := privacyObject(choice["delta"])
	if !ok {
		return s.emitRaw(ev.Raw, emit)
	}
	finish, hasFinish := choice["finish_reason"]
	terminal := hasFinish && !isJSONNull(finish)
	groups, extras, toolCalls, err := privacyGroups(delta)
	if err != nil {
		return err
	}
	shape := &privacyFrameShape{
		top:         top,
		choice:      choice,
		deltaExtras: extras,
		toolCalls:   toolCalls,
		finish:      finish,
		hasFinish:   hasFinish,
		refusal:     nonEmptyString(delta["refusal"]),
	}
	if err := s.chargeText(groups); err != nil {
		return err
	}
	if len(groups) == 0 {
		if !terminal {
			// A role-only or metadata-only frame is forwarded verbatim: it
			// carries nothing to restore. A refusal is answer text, so this
			// frame establishes the first-text instant when it is delivered.
			return s.emitFrame(privacyFrame{Raw: ev.Raw, Semantic: s.toolSemantic, AnswerText: shape.refusal}, emit)
		}
		if err := s.finishAll(shape, true, emit); err != nil {
			return err
		}
		return s.emitTerminal(shape, emit)
	}
	for _, group := range groups {
		if err := s.pushGroup(shape, group, emit); err != nil {
			return err
		}
	}
	if terminal {
		if err := s.finishAll(shape, true, emit); err != nil {
			return err
		}
		return s.emitTerminal(shape, emit)
	}
	// If an event's whole text was retained as a candidate tail nothing was
	// emitted yet, so its envelope and protocol identity still have to travel.
	// Every other part is delivered at most once by the same tracking.
	return s.emitResidual(shape, emit)
}

// privacyFrameShape is the decoded envelope of one upstream event. Its raw
// slices are spans of the event's own data, valid only for the push that created
// them: a large vendor envelope is referenced, never copied into an owned buffer
// or repeated into every bounded continuation frame.
type privacyFrameShape struct {
	top         map[string]json.RawMessage
	choice      map[string]json.RawMessage
	deltaExtras map[string]json.RawMessage
	// toolCalls is the protocol identity (index, id/type/name) of the tool calls
	// in this event with their restorable arguments removed. Its fields are
	// borrowed spans of the event, not encoded copies.
	toolCalls []privacyCallPlan
	finish    json.RawMessage
	hasFinish bool
	// refusal is a non-empty refusal delta. It is answer text but is not
	// restorable, so it travels with the event envelope; the frame that
	// delivers that envelope reports the first-text instant.
	refusal   bool
	delivered privacyDelivered
}

// privacyCallPlan is the identity of one tool call as borrowed spans of the
// current event plus the argument fragment the frame carries. Keeping the fields
// as spans avoids encoding, and then re-encoding, the whole call identity just to
// frame one fragment.
type privacyCallPlan struct {
	index        json.RawMessage            // borrowed index span; nil for a synthesized call
	indexValue   int                        // numeric index, written directly when index is nil
	fields       map[string]json.RawMessage // call-level fields, "index"/"function" excluded
	function     map[string]json.RawMessage // function-level fields, "arguments" excluded
	arguments    string
	hasArguments bool
}

// privacyGroups extracts the restorable logical strings of one delta in a fixed
// order, the remaining non-restorable delta fields and the borrowed tool-call
// identity. A tool call whose arguments are absent or empty travels as metadata
// so a later continuation frame still owns its id/type/name.
func privacyGroups(delta map[string]json.RawMessage) ([]privacyTextGroup, map[string]json.RawMessage, []privacyCallPlan, error) {
	extras := make(map[string]json.RawMessage, len(delta))
	var groups []privacyTextGroup
	for _, name := range []string{"content", "reasoning_content"} {
		raw, exists := delta[name]
		if !exists {
			continue
		}
		var text string
		if isJSONNull(raw) || json.Unmarshal(raw, &text) != nil || text == "" {
			// A null or empty value carries nothing to restore, so it travels
			// unchanged with the event's other non-restorable fields.
			extras[name] = raw
			continue
		}
		field := privacy.FieldContent
		if name == "reasoning_content" {
			field = privacy.FieldReasoning
		}
		groups = append(groups, privacyTextGroup{
			key:  privacy.ChannelKey{Choice: 0, Field: field},
			text: text,
		})
	}
	raw, exists := delta["tool_calls"]
	if !exists {
		for name, value := range delta {
			if name != "content" && name != "reasoning_content" {
				extras[name] = value
			}
		}
		return groups, extras, nil, nil
	}
	var toolCalls []privacyCallPlan
	if isJSONNull(raw) {
		extras["tool_calls"] = raw
	} else {
		calls, ok := privacyArray(raw)
		if !ok {
			return nil, nil, nil, errChatShape
		}
		for _, rawCall := range calls {
			call, ok := privacyObject(rawCall)
			if !ok {
				return nil, nil, nil, errChatShape
			}
			var index int
			if json.Unmarshal(call["index"], &index) != nil {
				return nil, nil, nil, errChatShape
			}
			function, hasFunction := privacyObject(call["function"])
			arguments, hasArguments := function["arguments"]
			var text string
			restorable := hasFunction && hasArguments && !isJSONNull(arguments) && json.Unmarshal(arguments, &text) == nil
			// The protocol identity of a call is forwarded once, with the first
			// frame of its event, and never replaced. A restorable arguments
			// string is removed from that identity because its restored text
			// travels in the argument frames instead.
			fields := make(map[string]json.RawMessage, len(call))
			for name, value := range call {
				if name == "function" || name == "index" {
					continue
				}
				fields[name] = value
			}
			bare := make(map[string]json.RawMessage, len(function))
			for name, value := range function {
				if name == "arguments" {
					continue
				}
				bare[name] = value
			}
			if len(fields) > 0 || len(bare) > 0 {
				toolCalls = append(toolCalls, privacyCallPlan{
					index:      call["index"],
					indexValue: index,
					fields:     fields,
					function:   bare,
				})
			}
			if !restorable || text == "" {
				continue
			}
			groups = append(groups, privacyTextGroup{
				key:       privacy.ChannelKey{Choice: 0, ToolIndex: index, Field: privacy.FieldArguments},
				text:      text,
				toolIndex: index,
			})
		}
	}
	for name, value := range delta {
		if name == "content" || name == "reasoning_content" || name == "tool_calls" {
			continue
		}
		extras[name] = value
	}
	return groups, extras, toolCalls, nil
}

// hasUsage reports whether this event carries a non-null usage object.
func (s *privacyFrameShape) hasUsage() bool {
	if s == nil {
		return false
	}
	raw, exists := s.top["usage"]
	return exists && !isJSONNull(raw)
}

// carriesEnvelope reports whether this event carries anything the minimal chat
// chunk envelope does not: vendor extras, non-restorable delta fields or tool
// identity. index is part of every frame the adapter builds, so it is not an
// extra.
func (s *privacyFrameShape) carriesEnvelope() bool {
	if s == nil {
		return false
	}
	if len(s.deltaExtras) > 0 || len(s.toolCalls) > 0 {
		return true
	}
	for name := range s.top {
		if name != "usage" && name != "choices" {
			return true
		}
	}
	for name := range s.choice {
		if name != "delta" && name != "finish_reason" && name != "index" {
			return true
		}
	}
	return false
}

func (s *privacyStream) pushGroup(shape *privacyFrameShape, group privacyTextGroup, emit func(privacyFrame) error) error {
	info := s.channels[group.key]
	if info == nil {
		info = &privacyChannelInfo{toolIndex: group.key.ToolIndex}
		s.channels[group.key] = info
	}
	switch group.key.Field {
	case privacy.FieldContent:
		if s.contentSemantic {
			s.semantic[group.key] = true
		}
	case privacy.FieldReasoning:
		if s.reasoningSemantic {
			s.semantic[group.key] = true
		}
	case privacy.FieldArguments:
		if group.text != "" {
			s.semantic[group.key] = true
		}
	}
	if err := s.restorer.Push(group.key, group.text, func(result privacy.TextResult) error {
		return s.emitText(shape, group, info, result, emit)
	}); err != nil {
		return err
	}
	if group.key.Field == privacy.FieldContent && group.text != "" && !s.answerTextSeen {
		// The push ended before delivering any of this content fragment:
		// restoration withheld it as a candidate tail.
		s.firstTextDeferred = true
	}
	return nil
}

// finishAll releases retained candidate tails in a stable order. A usage-only
// frame only drains them: the text has to precede the usage metadata, but each
// channel keeps its lexical and inner-JSON state (and its share of the
// 128-channel budget) because a later fragment may continue the same logical
// string. A terminal or DONE frame finishes every channel, releasing its state.
// The current shape (when there is one) supplies the envelope; DONE and
// usage-only frames use a minimal one because a retained tail must still precede
// them.
func (s *privacyStream) finishAll(shape *privacyFrameShape, final bool, emit func(privacyFrame) error) error {
	if len(s.channels) == 0 {
		return nil
	}
	keys := make([]privacy.ChannelKey, 0, len(s.channels))
	if final {
		for key := range s.channels {
			keys = append(keys, key)
		}
	} else {
		keys = append(keys, s.restorer.Pending()...)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Choice != keys[j].Choice {
			return keys[i].Choice < keys[j].Choice
		}
		if keys[i].ToolIndex != keys[j].ToolIndex {
			return keys[i].ToolIndex < keys[j].ToolIndex
		}
		return keys[i].Field < keys[j].Field
	})
	for _, key := range keys {
		info := s.channels[key]
		if info == nil {
			continue
		}
		group := privacyTextGroup{key: key, toolIndex: info.toolIndex}
		release := s.restorer.Drain
		if final {
			release = s.restorer.Finish
		}
		if err := release(key, func(result privacy.TextResult) error {
			return s.emitText(shape, group, info, result, emit)
		}); err != nil {
			return err
		}
		if final {
			delete(s.channels, key)
			delete(s.semantic, key)
		}
	}
	return nil
}

// emitText writes one restored TextResult as one or more bounded frames. The
// Restorer already bounds a chunk by source bytes; the adapter additionally
// bounds the fully JSON-escaped and framed SSE event and the pending budget this
// push holds. Every frame is measured first, reserved against the budget, and
// then written straight into its single final buffer. Counts stay on the last
// piece.
func (s *privacyStream) emitText(shape *privacyFrameShape, group privacyTextGroup, info *privacyChannelInfo, result privacy.TextResult, emit func(privacyFrame) error) error {
	if result.Text == "" && len(result.Restored) == 0 {
		return nil
	}
	semantic := keySemantic(s.semantic, group.key)
	// The first frame of an upstream event carries its envelope, the
	// non-restorable delta fields and, for a tool call, its id/type/name. Later
	// frames carry only the minimal envelope and their own fragment, so a large
	// vendor field is neither repeated nor copied into every bounded frame.
	first := shape != nil && !shape.delivered.env
	// The Restorer chunk is live for every piece framed from it.
	if err := s.chargeChunk(len(result.Text)); err != nil {
		return err
	}
	defer func() { s.owned.chunk = 0 }()
	nested := group.key.Field == privacy.FieldArguments
	text, pieceIndex := result.Text, 0
	for {
		withExtras := first && pieceIndex == 0
		room := s.frameRoom()
		if room <= 0 {
			return errPrivacyRestore
		}
		overhead, err := s.measureFrame(s.textFrameSpec(shape, info, group, "", withExtras))
		if err != nil {
			return err
		}
		if overhead >= room {
			return errPrivacyRestore
		}
		budget := room - overhead
		var piece, rest string
		var size int
		var spec privacyFrameSpec
		for {
			if budget <= 0 {
				return errPrivacyRestore
			}
			piece, rest, err = privacySplitText(text, budget, nested)
			if err != nil {
				return err
			}
			spec = s.textFrameSpec(shape, info, group, piece, withExtras)
			size, err = s.measureFrame(spec)
			if err != nil {
				return err
			}
			if size <= room {
				break
			}
			if piece == "" {
				return errPrivacyRestore
			}
			// The priced length is conservative, so a measured overshoot is
			// rare; retreat proportionally without allocating anything.
			shrunk := budget * (room - 64) / size
			if shrunk >= budget {
				shrunk = budget - 1
			}
			if shrunk <= 0 {
				return errPrivacyRestore
			}
			budget = shrunk
		}
		frame, err := s.encodeFrame(spec, size)
		if err != nil {
			return err
		}
		lastPiece := rest == ""
		var counts map[string]uint64
		if lastPiece {
			counts = result.Restored
		}
		if err := s.emitFrame(privacyFrame{
			Raw:      frame,
			Semantic: semantic && piece != "" || spec.toolNameSemantic(),
			// A refusal travels in this frame's non-restorable extras, so it
			// is delivered at the same instant as the first restored text.
			AnswerText: group.key.Field == privacy.FieldContent && piece != "" || withExtras && shape.refusal,
			Restored:   counts,
		}, emit); err != nil {
			return err
		}
		if withExtras {
			shape.delivered.env = true
		}
		if lastPiece {
			return nil
		}
		text = rest
		pieceIndex++
	}
}

// privacyFrameWriter writes one JSON chat chunk into its final buffer. With a
// nil buf it only counts, so the exact frame length is known before the buffer is
// allocated; both passes emit identical bytes.
type privacyFrameWriter struct {
	buf []byte
	n   int
}

func (w *privacyFrameWriter) raw(b []byte) {
	if w.buf != nil {
		copy(w.buf[w.n:], b)
	}
	w.n += len(b)
}

func (w *privacyFrameWriter) lit(s string) {
	if w.buf != nil {
		copy(w.buf[w.n:], s)
	}
	w.n += len(s)
}

// str writes one JSON string with the same escaping encoding/json applies in
// json.Marshal, directly into the frame buffer. It never builds an intermediate
// encoded copy of the text.
func (w *privacyFrameWriter) str(s string) error {
	w.lit(`"`)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			return errPrivacyRestore
		}
		switch {
		case r == '"':
			w.lit(`\"`)
		case r == '\\':
			w.lit(`\\`)
		case r == '\n':
			w.lit(`\n`)
		case r == '\r':
			w.lit(`\r`)
		case r == '\t':
			w.lit(`\t`)
		case r < 0x20 || r == '<' || r == '>' || r == '&' || r == '\u2028' || r == '\u2029':
			w.uhex(r)
		default:
			// A plain rune span is copied straight from the source string;
			// converting it to []byte would allocate a payload copy.
			w.lit(s[i : i+size])
		}
		i += size
	}
	w.lit(`"`)
	return nil
}

func (w *privacyFrameWriter) uhex(r rune) {
	const hex = "0123456789abcdef"
	b := [6]byte{'\\', 'u', 0, 0, 0, 0}
	b[2] = hex[(r>>12)&0xf]
	b[3] = hex[(r>>8)&0xf]
	b[4] = hex[(r>>4)&0xf]
	b[5] = hex[r&0xf]
	w.raw(b[:])
}

var (
	privacyIndexZero = json.RawMessage("0")
	privacyNull      = json.RawMessage("null")
)

// privacyFrameSpec is one output event: the borrowed top-level and choice fields,
// the choice index/finish reason and the delta this frame carries. Every RawMessage
// is a borrowed span of the current upstream event (or a small constant), never an
// encoded copy, so the only payload allocation is the final frame buffer.
type privacyFrameSpec struct {
	top    map[string]json.RawMessage
	choice map[string]json.RawMessage
	index  json.RawMessage
	finish json.RawMessage
	delta  map[string]json.RawMessage
	// field names the delta text field ("content", "reasoning_content" or
	// "arguments"); empty means this frame carries no restorable text.
	field string
	text  string
	calls []privacyCallPlan
	// answerText reports that this metadata frame delivers a non-empty refusal
	// carried in its delta extras.
	answerText bool
}

func (spec privacyFrameSpec) toolNameSemantic() bool {
	for _, call := range spec.calls {
		if nonEmptyString(call.function["name"]) {
			return true
		}
	}
	return false
}

func sortedRawKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for name := range m {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	return keys
}

// textFrameSpec builds the spec of one restored-text frame. With extras it
// selects the upstream envelope other than usage, the non-restorable delta fields
// and the tool identity; a continuation frame carries only the minimal envelope
// and its own fragment.
func (s *privacyStream) textFrameSpec(shape *privacyFrameShape, info *privacyChannelInfo, group privacyTextGroup, text string, extras bool) privacyFrameSpec {
	spec := privacyFrameSpec{index: privacyIndexZero, finish: privacyNull}
	switch group.key.Field {
	case privacy.FieldContent:
		spec.field = "content"
	case privacy.FieldReasoning:
		spec.field = "reasoning_content"
	case privacy.FieldArguments:
		// arguments are framed per tool call below.
	default:
		spec.field = ""
	}
	spec.text = text
	if shape != nil && extras {
		spec.top = make(map[string]json.RawMessage, len(shape.top))
		for name, raw := range shape.top {
			if name == "usage" || name == "choices" {
				continue
			}
			spec.top[name] = raw
		}
		spec.choice = make(map[string]json.RawMessage, len(shape.choice))
		for name, raw := range shape.choice {
			if name == "delta" || name == "finish_reason" {
				continue
			}
			spec.choice[name] = raw
		}
		if index, exists := shape.choice["index"]; exists {
			spec.index = index
		}
		spec.delta = shape.deltaExtras
		spec.calls = append(spec.calls, shape.toolCalls...)
	}
	if group.key.Field != privacy.FieldArguments {
		return spec
	}
	// A continuation frame carries only the tool index and its argument
	// fragment; the call's id/type/name travel once with the event's first frame,
	// so they are neither replaced nor repeated. When this event also carries
	// that tool's identity, the fragment is folded into it instead of emitting a
	// second call with the same index.
	for i := range spec.calls {
		if spec.calls[i].indexValue == info.toolIndex {
			// spec.calls is a fresh slice, so attaching the fragment here cannot
			// alter the event shape a later metadata frame reads.
			spec.calls[i].arguments = text
			spec.calls[i].hasArguments = true
			return spec
		}
	}
	spec.calls = append(spec.calls, privacyCallPlan{
		indexValue:   info.toolIndex,
		arguments:    text,
		hasArguments: true,
	})
	return spec
}

// metadataSpec builds the spec of one metadata-only frame: the envelope and usage
// selected by its arguments, the event's non-restorable delta fields and tool
// identity, an empty text delta, and the event's finish reason when terminal.
func (s *privacyStream) metadataSpec(shape *privacyFrameShape, envelope, usage, terminal bool) privacyFrameSpec {
	spec := privacyFrameSpec{index: privacyIndexZero, finish: privacyNull}
	top := make(map[string]json.RawMessage, len(shape.top)+1)
	for name, raw := range shape.top {
		switch {
		case name == "choices":
			// The single choice is rebuilt by writeChatFrame.
		case name == "usage":
			if usage {
				top[name] = raw
			}
		case envelope:
			top[name] = raw
		}
	}
	spec.top = top
	choice := make(map[string]json.RawMessage, len(shape.choice)+2)
	if envelope {
		for name, raw := range shape.choice {
			if name == "delta" || name == "finish_reason" {
				continue
			}
			choice[name] = raw
		}
	}
	if index, exists := choice["index"]; exists {
		spec.index = index
	}
	spec.choice = choice
	if terminal && shape.hasFinish {
		spec.finish = shape.finish
	}
	delta := make(map[string]json.RawMessage, len(shape.deltaExtras))
	if envelope {
		for name, raw := range shape.deltaExtras {
			delta[name] = raw
		}
		// A metadata frame carries only the tool identity: a restorable argument
		// fragment travels in its own frame, never repeated here.
		for _, call := range shape.toolCalls {
			call.arguments = ""
			call.hasArguments = false
			spec.calls = append(spec.calls, call)
		}
	}
	spec.delta = delta
	// A refusal travels in the metadata frame's delta extras, so that delivery
	// is the first answer text instant.
	spec.answerText = envelope && shape.refusal
	return spec
}

// measureFrame returns the exact encoded length of one frame without allocating
// its payload buffer.
func (s *privacyStream) measureFrame(spec privacyFrameSpec) (int, error) {
	var w privacyFrameWriter
	if err := writeChatFrame(&w, spec); err != nil {
		return 0, err
	}
	return w.n, nil
}

// encodeFrame reserves one already-measured frame against the pending budget and
// writes it once into its single final buffer.
func (s *privacyStream) encodeFrame(spec privacyFrameSpec, size int) ([]byte, error) {
	if err := s.reserveFrame(size); err != nil {
		return nil, err
	}
	buf := s.allocFrame(size)
	w := &privacyFrameWriter{buf: buf}
	if err := writeChatFrame(w, spec); err != nil {
		return nil, err
	}
	if w.n != size {
		return nil, errPrivacyRestore
	}
	return buf, nil
}

// writeChatFrame emits one "data: {…}\n\n" event. The field order is fixed so the
// counting and writing passes produce identical bytes.
func writeChatFrame(w *privacyFrameWriter, spec privacyFrameSpec) error {
	w.lit(privacyFramePrefix)
	w.lit("{")
	wrote := false
	for _, name := range sortedRawKeys(spec.top) {
		if wrote {
			w.lit(",")
		}
		if err := w.str(name); err != nil {
			return err
		}
		w.lit(":")
		w.raw(spec.top[name])
		wrote = true
	}
	if wrote {
		w.lit(",")
	}
	if err := w.str("choices"); err != nil {
		return err
	}
	w.lit(":[{")
	if err := w.str("index"); err != nil {
		return err
	}
	w.lit(":")
	w.raw(spec.index)
	for _, name := range sortedRawKeys(spec.choice) {
		if name == "index" {
			continue
		}
		w.lit(",")
		if err := w.str(name); err != nil {
			return err
		}
		w.lit(":")
		w.raw(spec.choice[name])
	}
	w.lit(",")
	if err := w.str("delta"); err != nil {
		return err
	}
	w.lit(":")
	if err := writeDelta(w, spec); err != nil {
		return err
	}
	w.lit(",")
	if err := w.str("finish_reason"); err != nil {
		return err
	}
	w.lit(":")
	w.raw(spec.finish)
	w.lit("}]}")
	w.lit(privacyFrameSuffix)
	return nil
}

// writeDelta emits one delta object. A field carried by the upstream event as a
// null/empty extra is replaced by the text or tool call this frame synthesizes
// for the same key, so the extra is skipped instead of being written twice. The
// skip happens here, in the pass shared by measurement and the real writer, so
// both still produce identical bytes and the shape itself is left untouched for
// the event's metadata frame.
func writeDelta(w *privacyFrameWriter, spec privacyFrameSpec) error {
	w.lit("{")
	wrote := false
	for _, name := range sortedRawKeys(spec.delta) {
		if spec.field != "" && name == spec.field {
			continue
		}
		if name == "tool_calls" && len(spec.calls) > 0 {
			continue
		}
		if wrote {
			w.lit(",")
		}
		if err := w.str(name); err != nil {
			return err
		}
		w.lit(":")
		w.raw(spec.delta[name])
		wrote = true
	}
	if spec.field != "" {
		if wrote {
			w.lit(",")
		}
		if err := w.str(spec.field); err != nil {
			return err
		}
		w.lit(":")
		if err := w.str(spec.text); err != nil {
			return err
		}
		wrote = true
	}
	if len(spec.calls) > 0 {
		if wrote {
			w.lit(",")
		}
		if err := w.str("tool_calls"); err != nil {
			return err
		}
		w.lit(":[")
		for i, call := range spec.calls {
			if i > 0 {
				w.lit(",")
			}
			if err := writeCall(w, call); err != nil {
				return err
			}
		}
		w.lit("]")
	}
	w.lit("}")
	return nil
}

// decimal writes a non-negative integer without allocating: the digits are
// rendered into a small stack array and copied straight into the frame buffer.
func (w *privacyFrameWriter) decimal(value int) {
	var buf [20]byte
	i := len(buf)
	if value == 0 {
		w.lit("0")
		return
	}
	for value > 0 {
		i--
		buf[i] = byte('0' + value%10)
		value /= 10
	}
	if w.buf != nil {
		copy(w.buf[w.n:], buf[i:])
	}
	w.n += len(buf) - i
}

// writeCall emits one tool call: its index, the borrowed identity fields and its
// function identity with the argument fragment directly escaped into the buffer.
func writeCall(w *privacyFrameWriter, call privacyCallPlan) error {
	w.lit("{")
	if err := w.str("index"); err != nil {
		return err
	}
	w.lit(":")
	if call.index != nil {
		w.raw(call.index)
	} else {
		w.decimal(call.indexValue)
	}
	for _, name := range sortedRawKeys(call.fields) {
		if name == "index" {
			continue
		}
		w.lit(",")
		if err := w.str(name); err != nil {
			return err
		}
		w.lit(":")
		w.raw(call.fields[name])
	}
	if len(call.function) > 0 || call.hasArguments {
		w.lit(",")
		if err := w.str("function"); err != nil {
			return err
		}
		w.lit(":{")
		wrote := false
		for _, name := range sortedRawKeys(call.function) {
			if wrote {
				w.lit(",")
			}
			if err := w.str(name); err != nil {
				return err
			}
			w.lit(":")
			w.raw(call.function[name])
			wrote = true
		}
		if call.hasArguments {
			if wrote {
				w.lit(",")
			}
			if err := w.str("arguments"); err != nil {
				return err
			}
			w.lit(":")
			if err := w.str(call.arguments); err != nil {
				return err
			}
		}
		w.lit("}")
	}
	w.lit("}")
	return nil
}

func keySemantic(semantic map[privacy.ChannelKey]bool, key privacy.ChannelKey) bool {
	return semantic[key]
}

// emitTerminal writes the terminal metadata of an upstream frame after all
// restored text and released tails, so finish and usage appear exactly once and
// in their original order. An envelope that an earlier frame of the same event
// already delivered is not repeated, while usage always travels here.
func (s *privacyStream) emitTerminal(shape *privacyFrameShape, emit func(privacyFrame) error) error {
	if shape == nil {
		return nil
	}
	envelope := !shape.delivered.env && shape.carriesEnvelope()
	usage := shape.hasUsage() && !shape.delivered.usage
	if err := s.emitMetadata(shape, envelope, usage, true, emit); err != nil {
		return err
	}
	shape.delivered.env = true
	shape.delivered.usage = true
	return nil
}

// emitResidual forwards whatever part of an event has not been delivered: its
// envelope and non-restorable delta fields when its whole text was retained as a
// candidate tail, and its usage object when it was not already sent. Metadata
// such as role, vendor extras or usage is therefore neither lost nor duplicated.
func (s *privacyStream) emitResidual(shape *privacyFrameShape, emit func(privacyFrame) error) error {
	if shape == nil {
		return nil
	}
	envelope := !shape.delivered.env && shape.carriesEnvelope()
	usage := shape.hasUsage() && !shape.delivered.usage
	if !envelope && !usage {
		return nil
	}
	if err := s.emitMetadata(shape, envelope, usage, false, emit); err != nil {
		return err
	}
	if envelope {
		shape.delivered.env = true
	}
	if usage {
		shape.delivered.usage = true
	}
	return nil
}

// emitFrame hands one already-reserved, already-encoded frame to the relay's
// bounded write/flush and releases its pending slot afterwards. The reservation
// happened before its buffer was allocated, so this never grows the live payload.
func (s *privacyStream) emitFrame(frame privacyFrame, emit func(privacyFrame) error) error {
	err := emit(frame)
	s.owned.frame = 0
	if err == nil && frame.AnswerText {
		// The write and flush succeeded, so the first-text instant can no
		// longer be delayed by a candidate tail retained in this push.
		s.answerTextSeen = true
	}
	return err
}

// emitRaw forwards a frame verbatim. Its bytes are the borrowed input event, so
// it allocates nothing and adds no payload beyond the input already charged.
func (s *privacyStream) emitRaw(raw []byte, emit func(privacyFrame) error) error {
	return emit(privacyFrame{Raw: raw, Semantic: s.toolSemantic})
}

// emitMetadata measures, reserves and emits one metadata-only frame.
func (s *privacyStream) emitMetadata(shape *privacyFrameShape, envelope, usage, terminal bool, emit func(privacyFrame) error) error {
	spec := s.metadataSpec(shape, envelope, usage, terminal)
	size, err := s.measureFrame(spec)
	if err != nil {
		return err
	}
	frame, err := s.encodeFrame(spec, size)
	if err != nil {
		return err
	}
	return s.emitFrame(privacyFrame{Raw: frame, Semantic: spec.toolNameSemantic(), AnswerText: spec.answerText}, emit)
}

// privacyObject splits one already-validated JSON object into raw value spans of
// data. Reframing reads them only while the event that produced them is current,
// so a large vendor envelope is neither copied into an owned buffer nor charged
// against the pending budget. The caller has already validated the shape, so an
// unexpected structure simply falls back to verbatim forwarding.
func privacyObject(data []byte) (map[string]json.RawMessage, bool) {
	fields := make(map[string]json.RawMessage, 8)
	i := privacySkipSpace(data, 0)
	if i >= len(data) || data[i] != '{' {
		return nil, false
	}
	i++
	for {
		i = privacySkipSpace(data, i)
		if i >= len(data) {
			return nil, false
		}
		if data[i] == '}' {
			return fields, true
		}
		end, ok := privacyScanString(data, i)
		if !ok {
			return nil, false
		}
		var name string
		if json.Unmarshal(data[i:end], &name) != nil {
			return nil, false
		}
		i = privacySkipSpace(data, end)
		if i >= len(data) || data[i] != ':' {
			return nil, false
		}
		i = privacySkipSpace(data, i+1)
		valueEnd, ok := privacyScanValue(data, i)
		if !ok {
			return nil, false
		}
		fields[name] = json.RawMessage(data[i:valueEnd])
		i = privacySkipSpace(data, valueEnd)
		if i >= len(data) {
			return nil, false
		}
		switch data[i] {
		case ',':
			i++
		case '}':
			return fields, true
		default:
			return nil, false
		}
	}
}

// privacyArray splits one already-validated JSON array into raw element spans.
func privacyArray(data []byte) ([]json.RawMessage, bool) {
	i := privacySkipSpace(data, 0)
	if i >= len(data) || data[i] != '[' {
		return nil, false
	}
	i++
	var out []json.RawMessage
	for {
		i = privacySkipSpace(data, i)
		if i >= len(data) {
			return nil, false
		}
		if data[i] == ']' {
			return out, true
		}
		if len(out) > 0 {
			if data[i] != ',' {
				return nil, false
			}
			i = privacySkipSpace(data, i+1)
		}
		end, ok := privacyScanValue(data, i)
		if !ok {
			return nil, false
		}
		out = append(out, json.RawMessage(data[i:end]))
		i = end
	}
}

func privacySkipSpace(data []byte, i int) int {
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

// privacyScanString returns the index just past the JSON string starting at i.
func privacyScanString(data []byte, i int) (int, bool) {
	if i >= len(data) || data[i] != '"' {
		return 0, false
	}
	for i++; i < len(data); i++ {
		switch data[i] {
		case '\\':
			i++
		case '"':
			return i + 1, true
		}
	}
	return 0, false
}

// privacyScanValue returns the end index of the JSON value starting at i.
func privacyScanValue(data []byte, i int) (int, bool) {
	if i >= len(data) {
		return 0, false
	}
	if data[i] == '"' {
		return privacyScanString(data, i)
	}
	if data[i] == '{' || data[i] == '[' {
		depth := 0
		for i < len(data) {
			switch data[i] {
			case '"':
				end, ok := privacyScanString(data, i)
				if !ok {
					return 0, false
				}
				i = end
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return 0, false
	}
	start := i
	for i < len(data) {
		switch data[i] {
		case ',', '}', ']', ' ', '\t', '\r', '\n':
			return i, i > start
		}
		i++
	}
	return i, i > start
}

// privacySplitText splits text so that its JSON-escaped form fits budget. It
// never splits a multi-byte rune. An empty text is returned as one empty piece.
// A tool argument is written as a JSON string value like any other delta text, so
// its single-level escaped length is the exact cost; the nested case additionally
// prices the protocol's inner-JSON wrapper conservatively. Over-pricing only
// shortens a piece, and writeChatFrame measures the real encoded frame before its
// buffer exists, so no oversize temporary is ever allocated for a known piece.
func privacySplitText(text string, budget int, nested bool) (piece, rest string, err error) {
	if text == "" {
		return "", "", nil
	}
	cost, end := 0, 0
	for end < len(text) {
		r, size := utf8.DecodeRuneInString(text[end:])
		if r == utf8.RuneError && size == 1 {
			return "", "", errPrivacyRestore
		}
		c := privacyEscapedRuneLen(r)
		if nested {
			// The first escape writes c bytes; the outer JSON string then
			// escapes its quote/backslash bytes again.
			c += privacyNestedEscapeExtra(r)
		}
		if cost+c > budget {
			if end == 0 {
				return "", "", errPrivacyRestore
			}
			return text[:end], text[end:], nil
		}
		cost += c
		end += size
	}
	return text, "", nil
}

// privacyNestedEscapeExtra is the conservative extra cost reserved per rune for
// the protocol wrapper of an inner-JSON argument string: every rune that needs an
// inner escape begins with a backslash, and a literal quote or backslash yields
// two such bytes. It deliberately over-prices rather than under-prices.
func privacyNestedEscapeExtra(r rune) int {
	switch r {
	case '"', '\\':
		return 2
	case '\n', '\r', '\t', '<', '>', '&', '\u2028', '\u2029':
		return 1
	}
	if r < 0x20 {
		return 1
	}
	return 0
}

// privacyEscapedRuneLen is the encoded length of one rune inside a JSON string
// as encoding/json writes it, including HTML-safe escaping.
func privacyEscapedRuneLen(r rune) int {
	switch r {
	case '"', '\\', '\n', '\r', '\t':
		return 2
	case '<', '>', '&', '\u2028', '\u2029':
		return 6
	}
	if r < 0x20 {
		return 6
	}
	return utf8.RuneLen(r)
}

// failPrivacy reports a restoration failure. Before commit it writes the fixed
// local 502; after commit it only records the failed, already-committed state so
// the HTTP edge can terminate the stream without a second body or a fake DONE.
func (r *relayRun) failPrivacy() (RelayResult, error) {
	return r.failResponseLocally(CodeTransformFailed, privacyRestoreDetail)
}

// emitPrivacyFrame accounts one reframed output frame. Downstream bytes are the
// bytes the writer actually accepted, including a partial write before an
// error. Restored counts and the semantic instant are recorded only when the
// complete write and flush succeeded.
func (r *relayRun) emitPrivacyFrame(frame privacyFrame) error {
	n, err := r.writeStreamFrameCount(frame.Raw)
	r.res.BytesForwarded += int64(n)
	if err != nil {
		return errPrivacyWrite
	}
	if frame.Semantic {
		r.markSemantic()
	}
	r.markAnswerText(frame.AnswerText)
	r.frameOrder.observeEgress(frame.Raw)
	if len(frame.Restored) == 0 {
		return nil
	}
	if r.res.PrivacyRestored == nil {
		r.res.PrivacyRestored = make(map[string]uint64, len(frame.Restored))
	}
	for replacement, count := range frame.Restored {
		r.res.PrivacyRestored[replacement] += count
	}
	return nil
}
