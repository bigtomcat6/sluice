package pii

// Dormant Task17 observation seam. This file is never part of a product binary.
// Counts are submissions accepted by stdin, NOT completed inference. Only the
// four-byte protocol word is retained; text bytes pass straight through.
import (
	"encoding/binary"
	"io"
	"sync"
)

type trialFrames struct {
	dest       io.WriteCloser
	mu         sync.Mutex
	word       [4]byte
	wordN      int
	remaining  uint32
	textBytes  uint32
	frameTexts uint32
	frameBytes uint64
	length     bool
	invalid    bool
	batches    uint64
	texts      uint64
}

func newTrialFrames(dest io.WriteCloser) *trialFrames { return &trialFrames{dest: dest} }

func (w *trialFrames) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.dest.Write(p)
	if n < 0 || n > len(p) {
		w.invalid = true
		return n, err
	}
	w.accept(p[:n])
	return n, err
}

func (w *trialFrames) accept(p []byte) {
	for len(p) != 0 && !w.invalid {
		if w.textBytes > 0 {
			n := min(len(p), int(w.textBytes))
			w.textBytes -= uint32(n)
			p = p[n:]
			if w.textBytes == 0 {
				w.finishText()
			}
			continue
		}
		n := min(len(p), 4-w.wordN)
		copy(w.word[w.wordN:], p[:n])
		w.wordN += n
		p = p[n:]
		if w.wordN != 4 {
			continue
		}
		value := binary.LittleEndian.Uint32(w.word[:])
		w.word = [4]byte{}
		w.wordN = 0
		if !w.length {
			if value > maxBatchTexts {
				w.invalid = true
				continue
			}
			w.frameTexts, w.remaining, w.frameBytes = value, value, 4
			w.length = true
			if value == 0 {
				w.finishFrame()
			}
		} else {
			w.frameBytes += 4 + uint64(value)
			if w.frameBytes > maxRequestBytes {
				w.invalid = true
				continue
			}
			w.textBytes = value
			if value == 0 {
				w.finishText()
			}
		}
	}
}

func (w *trialFrames) finishText() {
	w.remaining--
	if w.remaining == 0 {
		w.finishFrame()
	}
}

func (w *trialFrames) finishFrame() {
	w.batches++
	w.texts += uint64(w.frameTexts)
	w.frameTexts, w.frameBytes, w.length = 0, 0, false
}

func (w *trialFrames) counts() (uint64, uint64, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.batches, w.texts, !w.invalid && w.wordN == 0 && !w.length
}

func (w *trialFrames) Close() error { return w.dest.Close() }
