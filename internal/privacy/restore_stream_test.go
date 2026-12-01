package privacy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestPrivacyRestoreStreamActivityReservations(t *testing.T) {
	const original = "SYNTHETIC_ACTIVITY_4e7a"
	f := newRestoreFixture(t, nil, [2]string{"PASSWORD", original})
	token := f.mappings[0].replacement
	key := ChannelKey{Field: FieldContent}
	cut := len(token) / 2
	fragment := token[cut:] + "."
	want := original + "."
	// While the result is built, the borrowed fragment, new concatenation and
	// retained output must coexist. No emit callback may precede that reservation.
	peak := len(fragment) + len(token) + 1 + len(want)
	for _, delta := range []int{-1, 0, 1} {
		t.Run(fmt.Sprintf("concatenation_limit_delta_%d", delta), func(t *testing.T) {
			r := f.restorer()
			defer r.Close()
			if err := r.Push(key, token[:cut], func(TextResult) error { return nil }); err != nil {
				t.Fatal(err)
			}
			budget := NewRestoreBudget(peak + delta)
			if err := budget.Reserve(len(fragment)); err != nil {
				t.Fatal(err)
			}
			var got strings.Builder
			err := r.PushWithBudget(key, fragment, budget, func(result TextResult) error {
				if budget.held > budget.limit || budget.held < peak {
					t.Fatalf("output emitted without live reservations: held=%d peak=%d", budget.held, peak)
				}
				got.WriteString(result.Text)
				return nil
			})
			if delta < 0 {
				if err == nil || got.Len() != 0 || len(r.Pending()) != 0 {
					t.Fatalf("over-budget expansion reached emit: bytes=%d err=%v", got.Len(), err)
				}
				return
			}
			if err != nil || got.String() != want {
				t.Fatalf("exact budget failed: bytes=%d err=%v", got.Len(), err)
			}
			if budget.held != len(fragment)+len(want) {
				t.Fatal("temporary concatenation was not released")
			}
		})
	}
	t.Run("reject before concatenation", func(t *testing.T) {
		r := f.restorer()
		defer r.Close()
		if err := r.Push(key, token[:cut], func(TextResult) error { return nil }); err != nil {
			t.Fatal(err)
		}
		budget := NewRestoreBudget(len(fragment) + len(token)) // one byte short of the copy
		if err := budget.Reserve(len(fragment)); err != nil {
			t.Fatal(err)
		}
		called := false
		err := r.PushWithBudget(key, fragment, budget, func(TextResult) error { called = true; return nil })
		if err == nil || called || budget.held != len(fragment) || len(r.Pending()) != 0 {
			t.Fatalf("concatenation reservation failed open: called=%t err=%v", called, err)
		}
	})
	t.Run("tail copy also needs a reservation", func(t *testing.T) {
		r := f.restorer()
		defer r.Close()
		prefix := token[:cut]
		budget := NewRestoreBudget(2*len(prefix) - 1)
		if err := budget.Reserve(len(prefix)); err != nil {
			t.Fatal(err)
		}
		err := r.PushWithBudget(key, prefix, budget, func(TextResult) error { t.Fatal("tail emitted"); return nil })
		if err == nil || len(r.Pending()) != 0 {
			t.Fatal("tail copy exceeded the operation budget")
		}
	})
}

func TestPrivacyRestoreStreamBudgetedJSONEscaping(t *testing.T) {
	original := "\"\\/<>&中文\u2028\u2029"
	for c := byte(0); c < 32; c++ {
		original += string(c)
	}
	f := newRestoreFixture(t, nil, [2]string{"PASSWORD", original})
	token := f.mappings[0].replacement
	input := `{"x":"` + token + `"}`
	var expected bytes.Buffer
	enc := json.NewEncoder(&expected)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]string{"x": original}); err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSuffix(expected.String(), "\n")
	r := f.restorer()
	defer r.Close()
	budget := NewRestoreBudget(len(input) + len(want))
	if err := budget.Reserve(len(input)); err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	err := r.PushWithBudget(ChannelKey{Field: FieldArguments}, input, budget, func(result TextResult) error {
		got.WriteString(result.Text)
		return nil
	})
	if err != nil || got.String() != want {
		t.Fatalf("escaped output differs from standard JSON: bytes=%d err=%v", got.Len(), err)
	}
}

func TestPrivacyRestoreStreamBoundedChunks(t *testing.T) {
	// The chunk boundary lands inside the first three-byte rune, so an emitted
	// fragment that splits it would not be valid UTF-8 for downstream protocol
	// encoding even though the concatenated logical text is right.
	original := strings.Repeat("a", maxRestoreChunkBytes-1) + "中文" + strings.Repeat("b", 32)
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", original})
	token := f.mappings[0].replacement
	key := ChannelKey{Choice: 0, ToolIndex: 0, Field: FieldContent}

	r := f.restorer()
	var chunks []TextResult
	emit := func(result TextResult) error {
		chunks = append(chunks, result)
		return nil
	}
	if err := r.Push(key, token, emit); err != nil {
		t.Fatalf("push large expansion: %v", err)
	}
	if err := r.Finish(key, emit); err != nil {
		t.Fatalf("finish large expansion: %v", err)
	}
	r.Close()

	if len(chunks) < 2 {
		t.Fatalf("large expansion was emitted as %d chunk(s), want bounded chunks", len(chunks))
	}
	var joined strings.Builder
	total := uint64(0)
	for i, chunk := range chunks {
		if len(chunk.Text) > maxRestoreChunkBytes {
			t.Fatalf("chunk %d is %d bytes, above the %d-byte output bound", i, len(chunk.Text), maxRestoreChunkBytes)
		}
		if !utf8.ValidString(chunk.Text) {
			t.Fatalf("chunk %d is not a valid UTF-8 fragment", i)
		}
		joined.WriteString(chunk.Text)
		count := chunk.Restored[token]
		if count > 0 && i != len(chunks)-1 {
			t.Fatalf("chunk %d counted an expansion that was not complete there", i)
		}
		total += count
	}
	if joined.Len() != len(original) || joined.String() != original {
		t.Fatalf("chunked expansion is %d bytes, want %d", joined.Len(), len(original))
	}
	if total != 1 {
		t.Fatalf("chunked expansion count is %d, want 1", total)
	}

	// An expansion whose last byte exactly fills a chunk must count on that
	// chunk, not on a following empty one.
	aligned := strings.Repeat("z", maxRestoreChunkBytes)
	af := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", aligned})
	atoken := af.mappings[0].replacement
	ar := af.restorer()
	var alignedChunks []TextResult
	aemit := func(result TextResult) error {
		alignedChunks = append(alignedChunks, result)
		return nil
	}
	if err := ar.Push(key, atoken, aemit); err != nil {
		t.Fatalf("push aligned expansion: %v", err)
	}
	if err := ar.Finish(key, aemit); err != nil {
		t.Fatalf("finish aligned expansion: %v", err)
	}
	ar.Close()
	if len(alignedChunks) != 1 {
		t.Fatalf("aligned expansion was emitted as %d chunk(s), want 1", len(alignedChunks))
	}
	if alignedChunks[0].Restored[atoken] != 1 || len(alignedChunks[0].Restored) != 1 {
		t.Fatal("aligned expansion count was not attached to its final chunk")
	}
	if len(alignedChunks[0].Text) != maxRestoreChunkBytes {
		t.Fatalf("aligned chunk is %d bytes, want %d", len(alignedChunks[0].Text), maxRestoreChunkBytes)
	}

	// The same alignment followed by more text must still count on the chunk
	// that completes the expansion, not on a chunk of later plain text.
	tr := af.restorer()
	var trailingChunks []TextResult
	temit := func(result TextResult) error {
		trailingChunks = append(trailingChunks, result)
		return nil
	}
	if err := tr.Push(key, atoken+"synthetic tail", temit); err != nil {
		t.Fatalf("push aligned expansion with tail: %v", err)
	}
	if err := tr.Finish(key, temit); err != nil {
		t.Fatalf("finish aligned expansion with tail: %v", err)
	}
	tr.Close()
	if len(trailingChunks) != 2 {
		t.Fatalf("aligned expansion with tail was emitted as %d chunk(s), want 2", len(trailingChunks))
	}
	if trailingChunks[0].Restored[atoken] != 1 || len(trailingChunks[0].Restored) != 1 {
		t.Fatal("aligned expansion count was not attached to its completing chunk")
	}
	if len(trailingChunks[1].Restored) != 0 || trailingChunks[1].Text != "synthetic tail" {
		t.Fatal("aligned expansion count or text crossed into the following chunk")
	}
}

func TestPrivacyRestoreStreamRuneAlignedChunks(t *testing.T) {
	// Fragments are allowed to split a logical string at any byte, and every
	// emitted fragment must still be valid UTF-8 because the adapter encodes
	// each one as protocol text.
	original := "SYNTHETIC_RUNE_ALIGN_41c7"
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", original})
	token := f.mappings[0].replacement
	key := ChannelKey{Choice: 0, ToolIndex: 0, Field: FieldContent}
	logical := "prefix中文suffix" + token + "尾"

	for split := 0; split <= len(logical); split++ {
		r := f.restorer()
		var chunks []TextResult
		emit := func(result TextResult) error {
			chunks = append(chunks, result)
			return nil
		}
		for _, fragment := range []string{logical[:split], logical[split:]} {
			if err := r.Push(key, fragment, emit); err != nil {
				t.Fatalf("split %d push: %v", split, err)
			}
		}
		if err := r.Finish(key, emit); err != nil {
			t.Fatalf("split %d finish: %v", split, err)
		}
		r.Close()
		var joined strings.Builder
		for i, chunk := range chunks {
			if !utf8.ValidString(chunk.Text) {
				t.Fatalf("split %d emitted chunk %d as invalid UTF-8", split, i)
			}
			joined.WriteString(chunk.Text)
		}
		if want := "prefix中文suffix" + original + "尾"; joined.String() != want {
			t.Fatalf("split %d restored %d bytes, want %d", split, joined.Len(), len(want))
		}
	}
}

func TestPrivacyRestoreStreamEmitFailureReleasesChannel(t *testing.T) {
	original := "SYNTHETIC_EMIT_FAILURE_5c1a"
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", original})
	token := f.mappings[0].replacement
	key := ChannelKey{Choice: 0, ToolIndex: 0, Field: FieldContent}
	half := len(token) / 2

	r := f.restorer()
	defer r.Close()
	sentinel := errors.New("synthetic emit failure")
	if err := r.Push(key, token[:half], func(TextResult) error { return nil }); err != nil {
		t.Fatalf("push retained half: %v", err)
	}
	if err := r.Push(key, token[half:], func(TextResult) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("emit failure did not stop the stream: got %v", err)
	}
	if pending := r.Pending(); len(pending) != 0 {
		t.Fatalf("emit failure retained %d channel tail(s)", len(pending))
	}

	// The failed channel's retained half must not be joined to a later push.
	got, counts := runRestoreStream(t, r, key, []string{token})
	if got != original {
		t.Fatalf("push after emit failure restored %d bytes, want %d", len(got), len(original))
	}
	if counts[token] != 1 || len(counts) != 1 {
		t.Fatal("push after emit failure did not count exactly one restore")
	}
}

func TestPrivacyRestoreStreamLargeArguments(t *testing.T) {
	original := strings.Repeat("synthetic \"quoted\" \\ path\n", 20000) + "中文"
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", original})
	token := f.mappings[0].replacement
	arguments := `{"env":"` + token + `","padding":"` + strings.Repeat("x", 64) + `"}`
	key := ChannelKey{Choice: 0, ToolIndex: 0, Field: FieldArguments}

	wantR := f.restorer()
	want, err := wantR.RestoreText(arguments, JSONArguments)
	wantR.Close()
	if err != nil {
		t.Fatalf("ordinary argument restore: %v", err)
	}
	if !json.Valid([]byte(want.Text)) {
		t.Fatal("ordinary argument restore did not keep the inner JSON valid")
	}

	r := f.restorer()
	var chunks []TextResult
	emit := func(result TextResult) error {
		chunks = append(chunks, result)
		return nil
	}
	for start := 0; start < len(arguments); start += 4096 {
		end := start + 4096
		if end > len(arguments) {
			end = len(arguments)
		}
		if err := r.Push(key, arguments[start:end], emit); err != nil {
			t.Fatalf("push argument fragment at %d: %v", start, err)
		}
	}
	if err := r.Finish(key, emit); err != nil {
		t.Fatalf("finish argument fragments: %v", err)
	}
	r.Close()

	var joined strings.Builder
	total := uint64(0)
	for i, chunk := range chunks {
		if len(chunk.Text) > maxRestoreChunkBytes {
			t.Fatalf("argument chunk %d is %d bytes, above the %d-byte output bound", i, len(chunk.Text), maxRestoreChunkBytes)
		}
		joined.WriteString(chunk.Text)
		total += chunk.Restored[token]
	}
	if joined.String() != want.Text {
		t.Fatalf("streamed arguments are %d bytes, want %d", joined.Len(), len(want.Text))
	}
	if !json.Valid([]byte(joined.String())) {
		t.Fatal("streamed argument restore did not keep the inner JSON valid")
	}
	if total != 1 {
		t.Fatalf("streamed argument count is %d, want 1", total)
	}
}

func TestPrivacyRestoreStreamValidation(t *testing.T) {
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", "SYNTHETIC_VALIDATION_7e2b"})
	noop := func(TextResult) error { return nil }
	key := ChannelKey{Choice: 0, ToolIndex: 0, Field: FieldContent}

	r := f.restorer()
	for _, bad := range []ChannelKey{
		{Choice: -1, ToolIndex: 0, Field: FieldContent},
		{Choice: 0, ToolIndex: -1, Field: FieldContent},
		{Choice: 0, ToolIndex: 0, Field: "tool_name"},
		{Choice: 0, ToolIndex: 0, Field: ""},
	} {
		if err := r.Push(bad, "synthetic", noop); err == nil {
			t.Fatal("Push accepted an invalid channel key")
		}
		if err := r.Finish(bad, noop); err == nil {
			t.Fatal("Finish accepted an invalid channel key")
		}
	}
	if err := r.Push(key, "synthetic", nil); err == nil {
		t.Fatal("Push accepted a nil emit")
	}
	if err := r.Finish(key, nil); err == nil {
		t.Fatal("Finish accepted a nil emit")
	}
	if _, err := r.RestoreText("synthetic", TextMode(9)); err == nil {
		t.Fatal("RestoreText accepted an unknown mode")
	}
	if _, err := r.RestoreText(strings.Repeat("a", maxRestoreTextBytes+1), PlainText); err == nil {
		t.Fatal("RestoreText accepted input above the output bound")
	}

	var nilR *Restorer
	if _, err := nilR.RestoreText("synthetic", PlainText); err == nil {
		t.Fatal("nil Restorer restored text")
	}
	if err := nilR.Push(key, "synthetic", noop); err == nil {
		t.Fatal("nil Restorer accepted a push")
	}
	if err := nilR.Finish(key, noop); err == nil {
		t.Fatal("nil Restorer accepted a finish")
	}
	if nilR.Pending() != nil {
		t.Fatal("nil Restorer reported pending channels")
	}
	nilR.Close()

	r.Close()
	if err := r.Finish(key, noop); err == nil {
		t.Fatal("Finish succeeded after Close")
	}
	if err := r.Push(key, "synthetic", noop); err == nil {
		t.Fatal("Push succeeded after Close")
	}
	if r.Pending() != nil {
		t.Fatal("Pending reported channels after Close")
	}
}

func TestPrivacyRestoreStreamCloseDuringPush(t *testing.T) {
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", "SYNTHETIC_CLOSE_RACE_3f84"})
	token := f.mappings[0].replacement
	key := ChannelKey{Choice: 0, ToolIndex: 0, Field: FieldContent}
	half := len(token) / 2

	for i := 0; i < 16; i++ {
		r := f.restorer()
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			// Either the push wins the lock or Close does; both outcomes are
			// safe, and no retained state may survive the pair.
			_ = r.Push(key, token[:half], func(TextResult) error { return nil })
		}()
		close(start)
		r.Close()
		wg.Wait()
		if pending := r.Pending(); len(pending) != 0 {
			t.Fatalf("iteration %d retained %d channel tail(s) after Close", i, len(pending))
		}
	}
}

// streamRestoreMatchesOrdinary restores logical through r in the given
// fragments and compares the joined text and accumulated counts with the
// ordinary path. Only lengths, counts, and indexes are printed.
func streamRestoreMatchesOrdinary(t *testing.T, r *Restorer, key ChannelKey, logical string, fragments []string) {
	t.Helper()
	want, err := r.RestoreText(logical, PlainText)
	if err != nil {
		t.Fatalf("ordinary restore: %v", err)
	}
	var collector restoreCollector
	for _, fragment := range fragments {
		if err := r.Push(key, fragment, collector.emit); err != nil {
			t.Fatalf("stream push: %v", err)
		}
	}
	if err := r.Finish(key, collector.emit); err != nil {
		t.Fatalf("stream finish: %v", err)
	}
	if got := collector.text.String(); got != want.Text {
		t.Fatalf("stream text is %d bytes, ordinary is %d", len(got), len(want.Text))
	}
	if len(collector.counts) != len(want.Restored) {
		t.Fatalf("stream counted %d replacement(s), ordinary counted %d", len(collector.counts), len(want.Restored))
	}
	for key, count := range want.Restored {
		if collector.counts[key] != count {
			t.Fatalf("stream count %d differs from ordinary count %d", collector.counts[key], count)
		}
	}
}

// TestPrivacyRestoreStreamBraceBoundaryEquivalence checks that an incremental
// stream restores exactly like the ordinary path for every supported brace,
// case, and whitespace variant, at every split and bytewise. A closing brace
// decision is deferred until it can no longer change, so a fragment that
// already emitted a single-brace form cannot disagree with ordinary restore.
func TestPrivacyRestoreStreamBraceBoundaryEquivalence(t *testing.T) {
	original := "SYNTHETIC_BRACE_BOUNDARY_5d21"
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", original})
	token := f.mappings[0].replacement
	body := token[2 : len(token)-2]
	key := ChannelKey{Choice: 0, ToolIndex: 0, Field: FieldContent}

	variants := []string{
		"{{" + body + "}}",
		"{{ " + body + " }}",
		"{{  " + body + "  }}",
		"{{ " + body + "}}",
		"{{" + body + " }}",
		"{{" + body + "}",
		"{" + body + "}}",
		"{" + body + "}",
		"{{" + body,
		body + "}}",
		body + "}",
		body,
		strings.ToUpper(body),
		strings.ToLower(body),
	}
	// Bodies that name no known value must never restore, at any boundary.
	for _, unknownBody := range []string{
		"PASSWORD_zzzzzzzzzzzzzzzzzzzzzzzzzzzz",
		"API_KEY_000000000000000000000000000000",
		"PASSWORD_" + strings.Repeat("q", len(body)-len("PASSWORD_")),
	} {
		variants = append(variants,
			"{{"+unknownBody+"}}",
			"{"+unknownBody+"}}",
			"{"+unknownBody+"}",
			"{{ "+unknownBody+" }}",
			"{{"+unknownBody+"}",
			unknownBody,
			strings.ToUpper(unknownBody),
		)
	}

	prefixes := []string{"", "x", "x ", ".", "{{", body[:1], "PASSWORD_"}
	suffixes := []string{"", "x", " tail", "}", "}}", " {{" + strings.ToUpper(body) + "}}", body[len(body)-1:]}

	cases := 0
	for vi, variant := range variants {
		for _, prefix := range prefixes {
			for _, suffix := range suffixes {
				logical := prefix + variant + suffix
				cases++
				// Two-fragment split at every byte offset.
				for split := 0; split <= len(logical); split++ {
					r := f.restorer()
					streamRestoreMatchesOrdinary(t, r, key, logical, []string{logical[:split], logical[split:]})
					r.Close()
				}
				// Bytewise input.
				pieces := make([]string, 0, len(logical))
				for i := 0; i < len(logical); i++ {
					pieces = append(pieces, logical[i:i+1])
				}
				r := f.restorer()
				streamRestoreMatchesOrdinary(t, r, key, logical, pieces)
				r.Close()
			}
		}
		if vi%4 == 0 && t.Failed() {
			return
		}
	}
	if cases == 0 {
		t.Fatal("no synthetic brace variants were exercised")
	}
}

// TestPrivacyRestoreStreamPrecedingContextKeepsBoundary checks that a body
// that begins a new fragment still sees the last byte already emitted on the
// channel, so a word byte before it prevents a false restore just as it does
// in ordinary restoration. It also pins count timing across the deferred
// closing brace.
func TestPrivacyRestoreStreamPrecedingContextKeepsBoundary(t *testing.T) {
	original := "SYNTHETIC_CONTEXT_BOUNDARY_8a4c"
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", original})
	token := f.mappings[0].replacement
	body := token[2 : len(token)-2]
	key := ChannelKey{Choice: 0, ToolIndex: 0, Field: FieldContent}

	t.Run("word byte across a fragment prevents restoration", func(t *testing.T) {
		r := f.restorer()
		defer r.Close()
		var collector restoreCollector
		if err := r.Push(key, "x", collector.emit); err != nil {
			t.Fatalf("push context byte: %v", err)
		}
		if err := r.Push(key, body, collector.emit); err != nil {
			t.Fatalf("push body after context: %v", err)
		}
		if err := r.Finish(key, collector.emit); err != nil {
			t.Fatalf("finish body after context: %v", err)
		}
		if len(collector.counts) != 0 {
			t.Fatalf("body after a word byte was restored %d time(s)", len(collector.counts))
		}
		if collector.text.String() != "x"+body {
			t.Fatalf("body after a word byte changed: got %d bytes, want %d", collector.text.Len(), 1+len(body))
		}
	})

	t.Run("non-word byte across a fragment still restores", func(t *testing.T) {
		r := f.restorer()
		defer r.Close()
		var collector restoreCollector
		if err := r.Push(key, "x ", collector.emit); err != nil {
			t.Fatalf("push context: %v", err)
		}
		if err := r.Push(key, body, collector.emit); err != nil {
			t.Fatalf("push body: %v", err)
		}
		if err := r.Finish(key, collector.emit); err != nil {
			t.Fatalf("finish body: %v", err)
		}
		if collector.text.String() != "x "+original {
			t.Fatalf("body after a non-word byte restored %d bytes, want %d", collector.text.Len(), len("x ")+len(original))
		}
		if collector.restoredCount(token) != 1 || len(collector.counts) != 1 {
			t.Fatal("body after a non-word byte was not counted once")
		}
	})

	t.Run("single-brace form waits for a possible closing brace", func(t *testing.T) {
		r := f.restorer()
		defer r.Close()
		var collector restoreCollector
		if err := r.Push(key, "{"+body+"}", collector.emit); err != nil {
			t.Fatalf("push single-brace form: %v", err)
		}
		if len(collector.counts) != 0 {
			t.Fatal("single-brace form was counted before its closing brace was decided")
		}
		// "{"+body+"}" followed by "}" is exactly ordinary "{"+body+"}}",
		// which restores to the original with both closing braces consumed.
		if err := r.Push(key, "}", collector.emit); err != nil {
			t.Fatalf("push closing brace: %v", err)
		}
		if err := r.Finish(key, collector.emit); err != nil {
			t.Fatalf("finish closing brace: %v", err)
		}
		if collector.text.String() != original {
			t.Fatalf("single-brace form restored %d bytes, want %d", collector.text.Len(), len(original))
		}
		if collector.restoredCount(token) != 1 || len(collector.counts) != 1 {
			t.Fatal("single-brace form was not counted once on its completing fragment")
		}
	})

	t.Run("closing brace added by a later fragment is consumed", func(t *testing.T) {
		r := f.restorer()
		defer r.Close()
		var collector restoreCollector
		if err := r.Push(key, "{{"+body+"}", collector.emit); err != nil {
			t.Fatalf("push one-brace form: %v", err)
		}
		if err := r.Push(key, "}", collector.emit); err != nil {
			t.Fatalf("push final brace: %v", err)
		}
		if err := r.Finish(key, collector.emit); err != nil {
			t.Fatalf("finish final brace: %v", err)
		}
		if collector.text.String() != original || collector.restoredCount(token) != 1 {
			t.Fatalf("one closing brace from a later fragment restored %d bytes with %d count(s)", collector.text.Len(), collector.restoredCount(token))
		}
	})
}

// TestPrivacyRestoreStreamShapeTailWorkBounded proves the shape tail lookup is
// indexed: the work per pushed byte does not grow with how many shapes are
// known. Work is counted as automaton transitions and suffix hops inside the
// production tail lookup, never wall-clock time, so the assertion is
// meaningful on a slow or busy machine.
func TestPrivacyRestoreStreamShapeTailWorkBounded(t *testing.T) {
	text := strings.Repeat("Q7", 256)
	measure := func(count int) (work int, restored int) {
		t.Helper()
		values := make([][2]string, 0, count)
		for i := 0; i < count; i++ {
			values = append(values, [2]string{"API_KEY", fmt.Sprintf("sk_syntheticShape%03dAlphaNumeric%03dTail", i, i)})
		}
		fx := newRestoreFixture(t, func(s *Settings) {
			s.Secrets = true
			s.PreserveFormat = true
		}, values...)
		r := fx.restorer()
		defer r.Close()
		var collector restoreCollector
		before, err := r.restoreTableLocked()
		if err != nil {
			t.Fatalf("restore table: %v", err)
		}
		if len(before.shapeTrie.nodes) < 2 {
			t.Fatal("synthetic shapes were not indexed")
		}
		startWork := 0
		before.shapeTrie.work = &startWork
		key := ChannelKey{Choice: 0, ToolIndex: 0, Field: FieldContent}
		for i := 0; i < len(text); i++ {
			if err := r.Push(key, text[i:i+1], collector.emit); err != nil {
				t.Fatalf("push byte %d: %v", i, err)
			}
		}
		if err := r.Finish(key, collector.emit); err != nil {
			t.Fatalf("finish bytewise text: %v", err)
		}
		if collector.text.String() != text {
			t.Fatalf("nonmatching text changed: got %d bytes, want %d", collector.text.Len(), len(text))
		}
		return startWork, len(collector.counts)
	}

	smallWork, smallRestored := measure(8)
	largeWork, largeRestored := measure(256)
	if smallRestored != 0 || largeRestored != 0 {
		t.Fatal("nonmatching synthetic text was restored")
	}
	// One transition per byte plus a handful of suffix hops. Scanning every
	// shape, as the reviewed code did, cost 256 shapes x ~500 comparisons on
	// the same input, so this bound separates the two by more than two orders
	// of magnitude.
	if limit := 4 * len(text); largeWork > limit {
		t.Fatalf("shape tail work over %d bytes is %d steps, above the %d-step bound", len(text), largeWork, limit)
	}
	if limit := 4 * len(text); smallWork > limit {
		t.Fatalf("shape tail work over %d bytes is %d steps with few shapes, above the %d-step bound", len(text), smallWork, limit)
	}
	if largeWork != smallWork {
		t.Fatalf("shape tail work depends on the shape count: %d steps for 8 shapes, %d for 256", smallWork, largeWork)
	}
}

// TestPrivacyRestoreStreamShapeTailBehaviour checks the indexed tail still
// holds a partial shape and restores it across the boundary, and that
// nonmatching text is not held or restored.
func TestPrivacyRestoreStreamShapeTailBehaviour(t *testing.T) {
	original := "sk_syntheticShapeHead00AlphaNumericTail77"
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
		s.PreserveFormat = true
	}, [2]string{"API_KEY", original})
	shape := f.mappings[0].replacement
	key := ChannelKey{Choice: 0, ToolIndex: 0, Field: FieldContent}

	for split := 0; split <= len(shape); split++ {
		r := f.restorer()
		got, counts := runRestoreStream(t, r, key, []string{shape[:split], shape[split:]})
		r.Close()
		if got != original || counts[shape] != 1 {
			t.Fatalf("shape split at %d of %d restored %d bytes with %d count(s)", split, len(shape), len(got), counts[shape])
		}
	}

	// A fragment that ends in a shape prefix is held, then released unchanged
	// when no continuation arrives: a partial shape is never restored.
	r := f.restorer()
	defer r.Close()
	head := shape[:5]
	var collector restoreCollector
	if err := r.Push(key, "synthetic"+head, collector.emit); err != nil {
		t.Fatalf("push synthetic shape prefix: %v", err)
	}
	if pending := r.Pending(); len(pending) != 1 {
		t.Fatalf("shape prefix retained %d channel(s), want 1", len(pending))
	}
	if err := r.Finish(key, collector.emit); err != nil {
		t.Fatalf("finish shape prefix: %v", err)
	}
	if collector.text.String() != "synthetic"+head || len(collector.counts) != 0 {
		t.Fatalf("unfinished shape prefix changed: %d bytes, %d count(s)", collector.text.Len(), len(collector.counts))
	}

	// A suffix of a shape is not a prefix of one, so it is not held at all.
	suffix := shape[len(shape)-5:]
	r2 := f.restorer()
	var suffixCollector restoreCollector
	if err := r2.Push(key, "synthetic"+suffix, suffixCollector.emit); err != nil {
		t.Fatalf("push shape suffix: %v", err)
	}
	if pending := r2.Pending(); len(pending) != 0 {
		t.Fatalf("shape suffix retained %d channel(s), want 0", len(pending))
	}
	if err := r2.Finish(key, suffixCollector.emit); err != nil {
		t.Fatalf("finish shape suffix: %v", err)
	}
	if suffixCollector.text.String() != "synthetic"+suffix || len(suffixCollector.counts) != 0 {
		t.Fatalf("shape suffix changed: %d bytes, %d count(s)", suffixCollector.text.Len(), len(suffixCollector.counts))
	}
	r2.Close()
}

// TestPrivacyRestoreStreamDrainKeepsChannelState pins the boundary seam: Drain
// releases the retained bytes early but keeps the channel and its lexical state,
// so a later fragment of the same logical string is still restored with valid
// inner JSON. Finish remains the only call that also ends the channel.
func TestPrivacyRestoreStreamDrainKeepsChannelState(t *testing.T) {
	quoted := "SYNTHETIC_DRAIN_ORIGINAL \"q\" \\back\\ line\n中文"
	// The post-drain value needs inner escaping, so it is only valid JSON when the
	// channel's string state survived the drain.
	keep := "SYNTHETIC_DRAIN_KEEP \"quoted\" \\back\\ line\n中文"
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", quoted}, [2]string{"PASSWORD", keep})
	replacement := f.mappings[0].replacement
	keepReplacement := f.mappings[1].replacement
	key := ChannelKey{Choice: 0, ToolIndex: 0, Field: FieldArguments}

	// A replacement split across a drain boundary is released unchanged at the
	// boundary (its own characters complete the token, so the inner string is
	// still open), and the following valid inner-JSON field is restored with the
	// correct inner escaping.
	head := `{"env":"` + replacement[:len(replacement)/2]
	var collector restoreCollector
	r := f.restorer()
	if err := r.Push(key, head, collector.emit); err != nil {
		t.Fatalf("push head: %v", err)
	}
	if pending := r.Pending(); len(pending) != 1 {
		t.Fatalf("head retained %d channel(s), want 1", len(pending))
	}
	if err := r.Drain(key, collector.emit); err != nil {
		t.Fatalf("drain channel: %v", err)
	}
	if pending := r.Pending(); len(pending) != 0 {
		t.Fatalf("drain retained %d channel(s), want 0", len(pending))
	}
	// Drain must not release the channel itself: the mapping index and the
	// inner-string state are still available, so the next fragment can be
	// restored and escaped as string content.
	tail := replacement[len(replacement)/2:] + `","other":"` + keepReplacement + `"}`
	if err := r.Push(key, tail, collector.emit); err != nil {
		t.Fatalf("push tail after drain: %v", err)
	}
	if err := r.Finish(key, collector.emit); err != nil {
		t.Fatalf("finish after drain: %v", err)
	}
	r.Close()
	if !json.Valid([]byte(collector.text.String())) {
		t.Fatalf("drained arguments are not valid inner JSON (%d bytes)", collector.text.Len())
	}
	var decoded map[string]string
	if err := json.Unmarshal([]byte(collector.text.String()), &decoded); err != nil {
		t.Fatalf("drained arguments did not decode: %v", err)
	}
	if decoded["env"] != replacement {
		t.Fatalf("drained env is %d bytes, want the %d-byte replacement", len(decoded["env"]), len(replacement))
	}
	if decoded["other"] != keep {
		t.Fatalf("post-drain value is %d bytes, want %d", len(decoded["other"]), len(keep))
	}
	if collector.counts[keepReplacement] != 1 {
		t.Fatalf("post-drain restore count = %d, want 1", collector.counts[keepReplacement])
	}
	if collector.counts[replacement] != 0 {
		t.Fatalf("a drained incomplete tail reported %d restore(s)", collector.counts[replacement])
	}

	// Finish still ends the channel, exactly as before this seam existed.
	r2 := f.restorer()
	defer r2.Close()
	var ended restoreCollector
	if err := r2.Push(key, replacement[:4], ended.emit); err != nil {
		t.Fatalf("push partial for finish: %v", err)
	}
	if err := r2.Finish(key, ended.emit); err != nil {
		t.Fatalf("finish partial: %v", err)
	}
	if pending := r2.Pending(); len(pending) != 0 {
		t.Fatalf("finish retained %d channel(s), want 0", len(pending))
	}
	if err := r2.Push(key, replacement[4:], ended.emit); err != nil {
		t.Fatalf("push after finish: %v", err)
	}
	if ended.text.String() != replacement || len(ended.counts) != 0 {
		t.Fatalf("finish kept channel state: %d bytes, %d count(s)", ended.text.Len(), len(ended.counts))
	}
}

// TestPrivacyRestoreStreamDrainRejectsInvalidInput keeps the error contract of
// the new Drain seam identical to Finish for invalid keys, nil emit and closed
// restorers.
func TestPrivacyRestoreStreamDrainRejectsInvalidInput(t *testing.T) {
	f := newRestoreFixture(t, func(s *Settings) { s.Secrets = true }, [2]string{"PASSWORD", "SYNTHETIC_DRAIN_GUARD"})
	key := ChannelKey{Choice: 0, Field: FieldContent}
	noop := func(TextResult) error { return nil }
	r := f.restorer()
	defer r.Close()
	if err := r.Drain(ChannelKey{Choice: -1, Field: FieldContent}, noop); err == nil {
		t.Fatal("Drain accepted an invalid channel key")
	}
	if err := r.Drain(ChannelKey{Choice: 0, Field: "unknown"}, noop); err == nil {
		t.Fatal("Drain accepted an invalid field")
	}
	if err := r.Drain(key, nil); err == nil {
		t.Fatal("Drain accepted a nil emit")
	}
	var nilR *Restorer
	if err := nilR.Drain(key, noop); err == nil {
		t.Fatal("Drain succeeded on a nil Restorer")
	}
	r.Close()
	if err := r.Drain(key, noop); err == nil {
		t.Fatal("Drain succeeded after Close")
	}
}

// TestPrivacyRestoreStreamDrainRuneBoundary pins that Drain never emits an
// incomplete multi-byte rune: a tail ending inside a rune keeps that rune until the
// next fragment completes it, so every emitted fragment stays valid UTF-8.
func TestPrivacyRestoreStreamDrainRuneBoundary(t *testing.T) {
	// The trailing rune of this original is split by the drain boundary. The
	// original itself is not retained (nothing matches a replacement), so the tail
	// is ordinary pending text.
	f := newRestoreFixture(t, func(s *Settings) { s.Secrets = true }, [2]string{"PASSWORD", "SYNTHETIC_DRAIN_RUNE"})
	key := ChannelKey{Choice: 0, Field: FieldContent}
	r := f.restorer()
	defer r.Close()

	head := "synthetic 中文" // "文" is three bytes
	cut := len(head) - 1   // inside the final rune
	var collector restoreCollector
	if err := r.Push(key, head[:cut], collector.emit); err != nil {
		t.Fatalf("push partial rune: %v", err)
	}
	if err := r.Drain(key, collector.emit); err != nil {
		t.Fatalf("drain partial rune: %v", err)
	}
	if !utf8.ValidString(collector.text.String()) {
		t.Fatalf("drain emitted an invalid UTF-8 fragment (%d bytes)", collector.text.Len())
	}
	if err := r.Push(key, head[cut:], collector.emit); err != nil {
		t.Fatalf("push rune remainder: %v", err)
	}
	if err := r.Finish(key, collector.emit); err != nil {
		t.Fatalf("finish rune remainder: %v", err)
	}
	if collector.text.String() != head || !utf8.ValidString(collector.text.String()) {
		t.Fatalf("drained rune text is %d bytes, want %d valid UTF-8 bytes", collector.text.Len(), len(head))
	}
}

// TestPrivacyRestoreStreamDrainKeepsPendingAccounting pins the channel budget
// bookkeeping of Drain: the drained prefix leaves the pending budget, a kept
// incomplete rune stays charged, and repeated drains cannot lose or double-count
// retained bytes.
func TestPrivacyRestoreStreamDrainKeepsPendingAccounting(t *testing.T) {
	f := newRestoreFixture(t, func(s *Settings) { s.Secrets = true }, [2]string{"PASSWORD", "SYNTHETIC_DRAIN_ACCOUNT"})
	r := f.restorer()
	defer r.Close()
	key := ChannelKey{Choice: 0, Field: FieldContent}
	noop := func(TextResult) error { return nil }

	// A fragment that ends inside a multi-byte rune retains only that rune prefix,
	// because nothing else could still complete a replacement.
	tail := "synthetic 中文"
	cut := len(tail) - 1
	if err := r.Push(key, tail[:cut], noop); err != nil {
		t.Fatalf("push partial rune: %v", err)
	}
	held := r.pendingBytes
	if held != 2 {
		t.Fatalf("pending bytes before drain = %d, want the 2-byte rune prefix", held)
	}
	if err := r.Drain(key, noop); err != nil {
		t.Fatalf("drain: %v", err)
	}
	// The incomplete rune cannot be emitted, so it stays charged.
	if r.pendingBytes != 2 {
		t.Fatalf("pending bytes after drain = %d, want the retained 2-byte rune prefix", r.pendingBytes)
	}
	if err := r.Drain(key, noop); err != nil {
		t.Fatalf("second drain: %v", err)
	}
	if r.pendingBytes != 2 {
		t.Fatalf("pending bytes after a no-op drain = %d, want 2", r.pendingBytes)
	}
	if err := r.Push(key, tail[cut:], noop); err != nil {
		t.Fatalf("push rune remainder: %v", err)
	}
	if r.pendingBytes != 0 {
		t.Fatalf("pending bytes after completing the rune = %d, want 0", r.pendingBytes)
	}
	if err := r.Finish(key, noop); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if r.pendingBytes != 0 {
		t.Fatalf("pending bytes after finish = %d, want 0", r.pendingBytes)
	}

	// A drained placeholder candidate is released from the budget: the tail either
	// becomes a replacement (charged nowhere) or is forwarded unchanged (charged
	// nowhere), and only a newly retained candidate is charged again.
	r2 := f.restorer()
	defer r2.Close()
	if err := r2.Push(key, "synthetic {{PASS", noop); err != nil {
		t.Fatalf("push placeholder candidate: %v", err)
	}
	candidate := r2.pendingBytes
	if candidate == 0 {
		t.Fatal("a placeholder candidate retained no pending bytes")
	}
	if err := r2.Drain(key, noop); err != nil {
		t.Fatalf("drain placeholder candidate: %v", err)
	}
	if r2.pendingBytes != 0 {
		t.Fatalf("pending bytes after draining a candidate = %d, want 0", r2.pendingBytes)
	}
}
