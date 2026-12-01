package gateway

import (
	"encoding/binary"
	"errors"
	"io"
	"net/http"

	"sluice/internal/upstream"
	"sluice/internal/usage"
)

type ThinkingObservation uint8

const (
	ThinkingUnconfirmed ThinkingObservation = iota
	ThinkingZero
	ThinkingObserved
)

func (o ThinkingObservation) String() string {
	switch o {
	case ThinkingZero:
		return "explicit_zero"
	case ThinkingObserved:
		return "observed"
	default:
		return "unconfirmed"
	}
}

var errThinkingBufferLimit = errors.New("thinking verification buffer limit")

type thinkingReader struct {
	body      io.Reader
	pending   *bool
	remaining int
}

func (r *thinkingReader) Read(p []byte) (int, error) {
	if !*r.pending || len(p) == 0 {
		return r.body.Read(p)
	}
	// Give the decoder the full in-bound prefix before testing one byte
	// beyond it. A proof in that prefix disables the limit, even if the
	// upstream sent more than the cap in a single network packet.
	n, err := r.body.Read(p[:min(len(p), max(1, r.remaining))])
	if n > r.remaining && (err == nil || errors.Is(err, io.EOF)) {
		return 0, errThinkingBufferLimit
	}
	r.remaining -= n
	return n, err
}

func (r *relayRun) thinkingBodyReader() io.Reader {
	if !r.thinking.pending {
		return r.resp.Body
	}
	return &thinkingReader{body: r.resp.Body, pending: &r.thinking.pending, remaining: MaxNonStreamResponseBytes}
}

type thinkingVerification struct {
	requirement       upstream.ThinkingSendRequirement
	pending           bool
	verify            func(ThinkingObservation, bool) bool
	answerOrTool      bool
	conflictingFinish bool
	first, last       *thinkingBlock
	allocated         int
}

// Store whole records inline: no per-frame heap objects or growing index,
// and no old backing buffer to coexist with a new one during growth.
type thinkingBlock struct {
	next *thinkingBlock
	data []byte
}

const (
	thinkingFrameSemantic uint32 = 1 << 31
	thinkingFrameText     uint32 = 1 << 30
	thinkingFrameCounts   uint32 = 1 << 29
	thinkingFrameFlags           = thinkingFrameSemantic | thinkingFrameText | thinkingFrameCounts
)

func (r *relayRun) observeThinking(reasoning bool) {
	if reasoning && r.res.Thinking != ThinkingObserved {
		r.res.Thinking = ThinkingObserved
		if r.thinking.verify != nil {
			r.thinking.verify(ThinkingObserved, false)
		}
	}
}

func (r *relayRun) observeThinkingUsage(report usage.Observation) {
	if r.res.Thinking == ThinkingObserved || report.State == usage.UsageInvalid {
		return
	}
	if count := report.Usage.ReasoningTokens; count != nil {
		if *count > 0 {
			r.observeThinking(true)
		} else if *count == 0 {
			r.res.Thinking = ThinkingZero
		}
	}
}

func (r *relayRun) rejectThinkingTerminal() bool {
	if !r.thinking.pending || r.res.Thinking == ThinkingObserved {
		return false
	}
	zero := r.res.Thinking == ThinkingZero
	if r.thinking.verify == nil || r.streamInterrupted() {
		return zero
	}
	normal := false
	if r.res.UpstreamStatus == http.StatusOK && r.thinking.answerOrTool && !r.thinking.conflictingFinish && r.res.FinishReason != nil {
		switch *r.res.FinishReason {
		case "stop", "tool_calls", "function_call":
			normal = true
		}
	}
	return r.thinking.verify(r.res.Thinking, normal)
}

func (r *relayRun) failThinkingNotObserved() (RelayResult, error) {
	if r.streamInterrupted() {
		return r.readFailure(nil)
	}
	return r.failResponseLocally(CodeThinkingNotObserved, "upstream reported zero reasoning tokens without reasoning output")
}

func (r *relayRun) failThinkingBuffer() (RelayResult, error) {
	r.res.Thinking = ThinkingUnconfirmed
	if r.streamInterrupted() {
		return r.readFailure(nil)
	}
	return r.failResponseLocally(CodeThinkingBufferLimit, "upstream exceeded the thinking verification buffer limit")
}

func (r *relayRun) sendThinkingFrame(frame privacyFrame, restored bool) error {
	v := &r.thinking
	if !v.pending {
		held, err := r.holdProvisional(frame, restored)
		if err != nil {
			return err
		}
		if held {
			return nil
		}
		if restored {
			return r.emitPrivacyFrame(frame)
		}
		n, err := r.writeStreamFrameCount(frame.Raw)
		if r.native || err == nil {
			r.res.BytesForwarded += int64(n)
		}
		if err != nil {
			return err
		}
		if frame.Semantic {
			r.markSemantic()
		}
		r.markAnswerText(frame.AnswerText)
		if !r.native {
			r.frameOrder.observeEgress(frame.Raw)
		}
		r.addPrivacyRestored(frame.Restored)
		return nil
	}
	// Reserve the still-live framing input when copying into the queue. The
	// Chat privacy adapter can also hold decoded/reframed copies before emit.
	scratch := cap(frame.Raw)
	if restored {
		scratch = max(scratch, maxPrivacyPendingBytes)
	} else if r.native && r.restorer != nil {
		scratch += maxNativeRestoreActiveBytes
	}
	size := 4 + len(frame.Raw)
	if len(frame.Restored) != 0 {
		size += 4
		for key := range frame.Restored {
			size += 12 + len(key)
		}
		// During the copy both the source counters and the packed record live.
		scratch += size - len(frame.Raw) + 64*(len(frame.Restored)+1)
	}
	if v.allocated+scratch > MaxNonStreamResponseBytes {
		return errThinkingBufferLimit
	}
	if v.last == nil || cap(v.last.data)-len(v.last.data) < size {
		// Charge allocated capacity (including unused tails) and the block node
		// before allocating. Rounding large blocks covers page rounding as well.
		const page = 16 << 10
		capacity := max(64<<10, (size+page-1)&^(page-1))
		const node = 64
		if v.allocated+capacity+node+scratch > MaxNonStreamResponseBytes {
			return errThinkingBufferLimit
		}
		block := &thinkingBlock{data: make([]byte, 0, capacity)}
		if v.last == nil {
			v.first = block
		} else {
			v.last.next = block
		}
		v.last = block
		v.allocated += capacity + node
	}
	entry := uint32(len(frame.Raw))
	if frame.Semantic {
		entry |= thinkingFrameSemantic
	}
	if frame.AnswerText {
		entry |= thinkingFrameText
	}
	if len(frame.Restored) != 0 {
		entry |= thinkingFrameCounts
	}
	p := binary.LittleEndian.AppendUint32(v.last.data, entry)
	p = append(p, frame.Raw...)
	if len(frame.Restored) != 0 {
		p = binary.LittleEndian.AppendUint32(p, uint32(len(frame.Restored)))
		for key, count := range frame.Restored {
			p = binary.LittleEndian.AppendUint32(p, uint32(len(key)))
			p = binary.LittleEndian.AppendUint64(p, count)
			p = append(p, key...)
		}
	}
	v.last.data = p
	return nil
}

func (r *relayRun) releaseThinkingFrames() error {
	v := &r.thinking
	v.pending = false
	if r.provisionalOn && !r.headersSent() {
		// Verification passed; now the provisional header can be written before
		// the first buffered frame. A later zero-reasoning rejection never
		// reaches this branch and keeps its local status.
		r.startProvisional()
	}
	for v.first != nil {
		p := v.first.data
		for len(p) != 0 {
			entry := binary.LittleEndian.Uint32(p)
			end := 4 + (entry &^ thinkingFrameFlags)
			frame := privacyFrame{Raw: p[4:end], Semantic: entry&thinkingFrameSemantic != 0, AnswerText: entry&thinkingFrameText != 0}
			if err := r.sendThinkingFrame(frame, r.privacy != nil); err != nil {
				return err
			}
			p = p[end:]
			if entry&thinkingFrameCounts != 0 {
				n := binary.LittleEndian.Uint32(p)
				p = p[4:]
				if r.res.PrivacyRestored == nil {
					r.res.PrivacyRestored = make(map[string]uint64)
				}
				for range n {
					length := binary.LittleEndian.Uint32(p)
					count := binary.LittleEndian.Uint64(p[4:])
					r.res.PrivacyRestored[string(p[12:12+length])] += count
					p = p[12+length:]
				}
			}
		}
		v.first = v.first.next
	}
	v.last, v.allocated = nil, 0
	return nil
}
