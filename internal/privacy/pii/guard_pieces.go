package pii

import (
	"sort"
	"unicode/utf8"

	"sluice/internal/privacy/pii/guard"
)

// The guard model encodes every text of one call against one shared tokenizer
// budget (16 Ki tokens across the batch, 128 Ki normalized characters) and
// refuses the whole call over it. A single ordinary agent request — a long code
// file, a long tool output, a page of mixed prose — can far exceed one call's
// token budget. Offline, the pinned tokenizer refuses such a whole text with
// ErrTextTooLarge; the live incident's backoff cause remains unverified, so this
// split is the verified removal of that refusal, not a claim about every
// historical failure.
//
// guardCallBytes is the raw work unit handed to the detector, read when a call
// is planned so a mode change affects later calls without replanning one
// already sealed. It is not a tokenizer-budget estimate: normalization can
// expand a byte, and the guard model seals calls against its real normalized-
// character and token budgets before inference. A piece that alone cannot fit
// one such call remains the fixed input refusal. A long text is read in
// overlapping pieces, and a value cut by one piece's end is whole in the next.
//
// The budget grows with Cores(), which follows the selected core mode: a call
// with fewer windows than cores leaves cores idle, and an efficiency core
// reading a window is slow enough that a larger batch amortizes its tail. Each
// 8 KiB of common code, Chinese and JSON produced 10, 7 and 11 windows; 16 KiB
// produced 19, 14 and 22, and 24 KiB 28, 21 and 33, all inside the detector's
// 16 Ki-token call budget. Cores() <= 6 keeps the original 8 KiB, up to nine
// cores reads 16 KiB and up to twelve reads 24 KiB. guardPieceBytes and
// guardPieceOverlap are unchanged, so cache reuse still depends on the same
// piece boundaries.
//
// A work unit is bounded by its input count too, not only by its bytes: empty
// and tiny texts cost inputs without costing bytes, and the detector refuses a
// call over its own input-count bound. Pieces therefore travel in calls within
// both bounds; the detector re-seals those calls against the real tokenizer
// budgets.
var guardCallBytes = func() int { return guardCallBudget(guard.Cores()) }

// guardCallBudget is guardCallBytes's rule. It keeps 8 KiB through six cores,
// then uses 16 KiB through nine and 24 KiB through twelve, from the measured
// windows above. All three sizes stayed inside the detector's 16 Ki-token call
// budget for common code, Chinese and JSON.
func guardCallBudget(cores int) int {
	switch {
	case cores <= 6:
		return 8 << 10
	case cores <= 9:
		return 16 << 10
	default:
		return 24 << 10
	}
}

const (
	// guardPieceBytes bounds one piece of a long text, and guardPieceOverlap is
	// how much of the piece before it each later piece reads again.
	guardPieceBytes   = 8 << 10
	guardPieceOverlap = 1 << 10
)

// guardPiece is a byte range of one caller text. text is its index in the
// caller's slice; [start, end) is inside that text.
type guardPiece struct {
	text       int
	start, end int
}

// planGuardPieces cuts each pending text into pieces of at most guardPieceBytes.
// A text that fits is one piece. A cut always lands on a rune boundary, and each
// piece after the first starts guardPieceOverlap bytes before the previous one
// ended, so no rune and no value is lost at a cut.
func planGuardPieces(texts []string, pending []int) []guardPiece {
	var pieces []guardPiece
	for _, index := range pending {
		text := texts[index]
		for covered := 0; ; {
			piece := nextGuardPiece(text, index, covered)
			pieces = append(pieces, piece)
			if piece.end == len(text) {
				break
			}
			covered = piece.end
		}
	}
	return pieces
}

// Resume at the previous piece's overlap without planning its unread tail.
func nextGuardPiece(text string, index, covered int) guardPiece {
	at := max(0, covered-guardPieceOverlap)
	for at < covered && !utf8.RuneStart(text[at]) {
		at++
	}
	end := min(len(text), at+guardPieceBytes)
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	return guardPiece{text: index, start: at, end: end}
}

// planGuardCalls groups pieces, in order, into calls whose raw bytes stay
// within guardCallBytes and whose count stays within the detector's own
// per-call input bound. Bytes alone would let empty and tiny texts gather
// without limit: they cost inputs, not bytes. Short texts therefore still
// travel together, while a long text's pieces are spread over as many calls as
// it needs.
func planGuardCalls(texts []string, pieces []guardPiece) [][]guardPiece {
	var calls [][]guardPiece
	var current []guardPiece
	size := 0
	budget := guardCallBytes()
	flush := func() {
		if current != nil {
			calls = append(calls, current)
			current, size = nil, 0
		}
	}
	for _, piece := range pieces {
		n := piece.end - piece.start
		if current != nil && (size+n > budget || len(current) >= guard.MaxBatchTexts) {
			flush()
		}
		current = append(current, piece)
		size += n
	}
	flush()
	return calls
}

// mergeGuardSpans joins the spans of one text read in overlapping pieces.
//
// Only spans with the same parent label are combined (for example account and
// payment_card, which both map to account_number). A value split by a piece's end
// is whole in the neighbouring piece, so two such readings that overlap or touch
// are one detection: the union range is kept with the higher of the two
// confidences, and no part of the value can be lost. Spans of different parent
// labels stay separate here: ignored private_url/private_date readings cannot
// widen an actionable span, and no span inherits another label's score. The
// parent engine preserves their mask coverage only after applying ignores and
// policy. The caller has already refused a raw span that is
// out of its piece, off a rune boundary, unknown or non-finite, and has already
// dropped per-piece readings under the threshold. It is used only for a text that
// was actually split; a text that fits one piece keeps exactly the spans its
// single read reported.
func mergeGuardSpans(spans []guard.Span) []guard.Span {
	if len(spans) < 2 {
		return spans
	}
	sort.SliceStable(spans, func(i, j int) bool {
		if spans[i].Start != spans[j].Start {
			return spans[i].Start < spans[j].Start
		}
		if spans[i].End != spans[j].End {
			return spans[i].End > spans[j].End
		}
		return spans[i].Label < spans[j].Label
	})
	out := spans[:0]
	for _, span := range spans {
		last := len(out) - 1
		if last < 0 || guardLabelMap[span.Label] != guardLabelMap[out[last].Label] || span.Start > out[last].End {
			out = append(out, span)
			continue
		}
		if span.End > out[last].End {
			out[last].End = span.End
		}
		if span.Score > out[last].Score {
			out[last].Score = span.Score
		}
	}
	return out
}

// guardCallInputs is the detector input for one planned call: each piece as its
// own text, so the model reads each independently and the returned offsets stay
// piece-relative.
func guardCallInputs(texts []string, call []guardPiece) []string {
	inputs := make([]string, len(call))
	for i, piece := range call {
		inputs[i] = texts[piece.text][piece.start:piece.end]
	}
	return inputs
}
