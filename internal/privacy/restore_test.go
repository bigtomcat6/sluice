package privacy

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type restoreMapping struct {
	original    string
	replacement string
}

type restoreFixture struct {
	lease    *MappingLease
	mappings []restoreMapping
}

func newRestoreFixture(t *testing.T, mutate func(*Settings), values ...[2]string) restoreFixture {
	t.Helper()
	p := privacyTestPolicy(t, mutate)
	store := mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
	lease := mustBegin(t, store, Scope{SessionHMAC: "synthetic-restore-session"}, p)
	f := restoreFixture{lease: lease}
	for _, value := range values {
		replacement := mustReplace(t, lease, value[0], value[1])
		f.mappings = append(f.mappings, restoreMapping{original: value[1], replacement: replacement})
	}
	t.Cleanup(lease.Close)
	return f
}

func (f restoreFixture) restorer() *Restorer { return &Restorer{lease: f.lease} }

type restoreCollector struct {
	text   strings.Builder
	counts map[string]uint64
	chunks int
}

func (c *restoreCollector) emit(result TextResult) error {
	c.text.WriteString(result.Text)
	c.chunks++
	for key, count := range result.Restored {
		if c.counts == nil {
			c.counts = make(map[string]uint64)
		}
		c.counts[key] += count
	}
	return nil
}

func (c *restoreCollector) restoredCount(key string) uint64 { return c.counts[key] }

func runRestoreStream(t *testing.T, r *Restorer, key ChannelKey, fragments []string) (string, map[string]uint64) {
	t.Helper()
	var collector restoreCollector
	for _, fragment := range fragments {
		if err := r.Push(key, fragment, collector.emit); err != nil {
			t.Fatalf("stream push failed: %v", err)
		}
	}
	if err := r.Finish(key, collector.emit); err != nil {
		t.Fatalf("stream finish failed: %v", err)
	}
	return collector.text.String(), collector.counts
}

func TestPrivacyRestoreEscapedArguments(t *testing.T) {
	original := "SYNTHETIC \"quoted\" \\path\\line\n中文"
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", original})
	replacement := f.mappings[0].replacement
	arguments, err := json.Marshal(map[string]string{
		"env":   replacement,
		"other": "synthetic unchanged",
	})
	if err != nil {
		t.Fatalf("build synthetic arguments: %v", err)
	}

	r := f.restorer()
	result, err := r.RestoreText(string(arguments), JSONArguments)
	if err != nil {
		t.Fatalf("restore arguments: %v", err)
	}
	if !json.Valid([]byte(result.Text)) {
		t.Fatal("restored arguments are not valid inner JSON")
	}
	var decoded map[string]string
	if err := json.Unmarshal([]byte(result.Text), &decoded); err != nil {
		t.Fatal("restored arguments did not decode")
	}
	if decoded["env"] != original {
		t.Fatal("restored arguments did not recover the original value")
	}
	if decoded["other"] != "synthetic unchanged" {
		t.Fatal("restoring one argument changed an untouched value")
	}
	if result.Restored[replacement] != 1 {
		t.Fatal("ordinary argument restoration count is wrong")
	}

	// The same logical arguments restored byte by byte keep the inner JSON
	// string state across pushes and emit the same text.
	streamed := f.restorer()
	pieces := make([]string, 0, len(arguments))
	for i := 0; i < len(arguments); i++ {
		pieces = append(pieces, string(arguments[i:i+1]))
	}
	got, counts := runRestoreStream(t, streamed, ChannelKey{Choice: 0, ToolIndex: 0, Field: "arguments"}, pieces)
	if got != result.Text {
		t.Fatalf("streamed argument restoration differs from ordinary restoration: got %d bytes, want %d", len(got), len(result.Text))
	}
	if counts[replacement] != 1 {
		t.Fatal("streamed argument restoration count is wrong")
	}
	r.Close()
	streamed.Close()

	for _, opaque := range []string{
		`{"unfinished":`,
		`synthetic opaque arguments`,
		`{"env":"synthetic unchanged"}`,
	} {
		got, err := f.restorer().RestoreText(opaque, JSONArguments)
		if err != nil {
			t.Fatalf("opaque arguments were rejected: %v", err)
		}
		if got.Text != opaque || len(got.Restored) != 0 {
			t.Fatal("arguments without a known replacement changed")
		}
	}

	// A placeholder directly beside inner quotes and backslash escapes, and one
	// outside any inner string, must both keep the document valid.
	nested := `{"shell":"echo \"` + replacement + `\"","deep":"{\"k\":\"` + replacement + `\"}",` +
		`"count":2,"plain":"` + replacement + `"}`
	nestedResult, err := f.restorer().RestoreText(nested, JSONArguments)
	if err != nil {
		t.Fatalf("nested escaped arguments restore: %v", err)
	}
	if !json.Valid([]byte(nestedResult.Text)) {
		t.Fatal("nested escaped arguments are not valid inner JSON")
	}
	if nestedResult.Restored[replacement] != 3 {
		t.Fatal("nested escaped argument count is wrong")
	}
	var nestedDecoded struct {
		Shell string `json:"shell"`
		Deep  string `json:"deep"`
	}
	if err := json.Unmarshal([]byte(nestedResult.Text), &nestedDecoded); err != nil {
		t.Fatal("nested escaped arguments did not decode")
	}
	if nestedDecoded.Shell != `echo "`+original+`"` {
		t.Fatal("nested escaped argument did not recover the original behind escapes")
	}
	if nestedDecoded.Deep != `{"k":"`+original+`"}` {
		t.Fatal("doubly escaped argument did not recover the original")
	}
}

func TestPrivacyRestoreEveryBoundary(t *testing.T) {
	placeholderOriginal := "SYNTHETIC placeholder \"with\" \\ and\n中文"
	shapeOriginal := "sk_syntheticABC123def456GHI789"
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
		s.PreserveFormat = true
	}, [2]string{"PASSWORD", placeholderOriginal}, [2]string{"API_KEY", shapeOriginal})

	key := ChannelKey{Choice: 0, ToolIndex: 0, Field: "content"}
	for _, mapping := range f.mappings {
		token := mapping.replacement
		for split := 0; split <= len(token); split++ {
			r := f.restorer()
			got, counts := runRestoreStream(t, r, key, []string{token[:split], token[split:]})
			if got != mapping.original || counts[token] != 1 {
				t.Fatalf("replacement split at %d of %d did not restore: got %d bytes, want %d, counts %v", split, len(token), len(got), len(mapping.original), counts)
			}
			r.Close()
		}
		r := f.restorer()
		pieces := make([]string, 0, len(token))
		for i := 0; i < len(token); i++ {
			pieces = append(pieces, token[i:i+1])
		}
		got, counts := runRestoreStream(t, r, key, pieces)
		if got != mapping.original || counts[token] != 1 {
			t.Fatalf("bytewise replacement of %d bytes did not restore", len(token))
		}
		r.Close()

		if strings.HasPrefix(token, "{{") && strings.HasSuffix(token, "}}") {
			body := token[2 : len(token)-2]
			variants := []struct{ text, want string }{
				{"{{ " + body + " }}", mapping.original},
				{"{{" + body + "}", mapping.original},
				{"{" + body + "}}", mapping.original},
				{"{" + body + "}", mapping.original},
				{"{{" + body, mapping.original},
				{body, mapping.original},
				{"`" + body + "`", "`" + mapping.original + "`"},
				{strings.ToUpper(body), mapping.original},
				{strings.ToLower(body), mapping.original},
			}
			for i, variant := range variants {
				vr := f.restorer()
				result, err := vr.RestoreText(variant.text, PlainText)
				vr.Close()
				if err != nil {
					t.Fatalf("placeholder variant %d restore: %v", i, err)
				}
				if result.Text != variant.want || result.Restored[token] != 1 {
					t.Fatalf("placeholder variant %d did not restore", i)
				}
			}
		}
	}
}

func TestPrivacyRestoreInterleavedChannels(t *testing.T) {
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", "SYNTHETIC_ISOLATED_ALPHA_42f1"}, [2]string{"PASSWORD", "SYNTHETIC_ISOLATED_BETA_7c9d"})
	alpha, beta := f.mappings[0], f.mappings[1]
	keyA := ChannelKey{Choice: 0, ToolIndex: 0, Field: "content"}
	keyB := ChannelKey{Choice: 0, ToolIndex: 1, Field: "reasoning"}

	t.Run("halves across channels do not combine", func(t *testing.T) {
		r := f.restorer()
		defer r.Close()
		var a, b restoreCollector
		halfA := len(alpha.replacement) / 2
		halfB := len(beta.replacement) / 2
		if err := r.Push(keyA, alpha.replacement[:halfA], a.emit); err != nil {
			t.Fatalf("push alpha half: %v", err)
		}
		if err := r.Push(keyB, alpha.replacement[halfA:], b.emit); err != nil {
			t.Fatalf("push alpha remainder: %v", err)
		}
		if err := r.Push(keyA, beta.replacement[:halfB], a.emit); err != nil {
			t.Fatalf("push beta half: %v", err)
		}
		if err := r.Push(keyB, beta.replacement[halfB:], b.emit); err != nil {
			t.Fatalf("push beta remainder: %v", err)
		}
		if err := r.Finish(keyA, a.emit); err != nil {
			t.Fatalf("finish first channel: %v", err)
		}
		if err := r.Finish(keyB, b.emit); err != nil {
			t.Fatalf("finish second channel: %v", err)
		}
		if len(a.counts) != 0 || len(b.counts) != 0 {
			t.Fatal("cross-channel halves were counted as restored")
		}
		if a.text.Len() == 0 || b.text.Len() == 0 {
			t.Fatal("cross-channel halves were not released")
		}
	})

	t.Run("each channel restores its own interleaved token", func(t *testing.T) {
		r := f.restorer()
		defer r.Close()
		var a, b restoreCollector
		maxLen := len(alpha.replacement)
		if len(beta.replacement) > maxLen {
			maxLen = len(beta.replacement)
		}
		for i := 0; i < maxLen; i++ {
			if i < len(alpha.replacement) {
				if err := r.Push(keyA, alpha.replacement[i:i+1], a.emit); err != nil {
					t.Fatalf("push alpha byte: %v", err)
				}
			}
			if i < len(beta.replacement) {
				if err := r.Push(keyB, beta.replacement[i:i+1], b.emit); err != nil {
					t.Fatalf("push beta byte: %v", err)
				}
			}
		}
		if err := r.Finish(keyA, a.emit); err != nil {
			t.Fatalf("finish alpha: %v", err)
		}
		if err := r.Finish(keyB, b.emit); err != nil {
			t.Fatalf("finish beta: %v", err)
		}
		if a.text.String() != alpha.original || b.text.String() != beta.original {
			t.Fatalf("interleaved channels did not restore independently: got %d/%d bytes, want %d/%d", a.text.Len(), b.text.Len(), len(alpha.original), len(beta.original))
		}
		if a.counts[alpha.replacement] != 1 || len(a.counts) != 1 {
			t.Fatal("alpha counts crossed channels")
		}
		if b.counts[beta.replacement] != 1 || len(b.counts) != 1 {
			t.Fatal("beta counts crossed channels")
		}
	})

	t.Run("same tool index across choices stays independent", func(t *testing.T) {
		r := f.restorer()
		defer r.Close()
		choice0 := ChannelKey{Choice: 0, ToolIndex: 0, Field: "arguments"}
		choice1 := ChannelKey{Choice: 1, ToolIndex: 0, Field: "arguments"}
		var zero, one restoreCollector
		for i := 0; i < len(alpha.replacement); i++ {
			if err := r.Push(choice0, alpha.replacement[i:i+1], zero.emit); err != nil {
				t.Fatalf("push choice zero: %v", err)
			}
			if err := r.Push(choice1, beta.replacement[i:i+1], one.emit); err != nil {
				t.Fatalf("push choice one: %v", err)
			}
		}
		if err := r.Finish(choice0, zero.emit); err != nil {
			t.Fatalf("finish choice zero: %v", err)
		}
		if err := r.Finish(choice1, one.emit); err != nil {
			t.Fatalf("finish choice one: %v", err)
		}
		if zero.text.String() != alpha.original || one.text.String() != beta.original {
			t.Fatalf("same tool index across choices shared restoration state: got %d/%d bytes, want %d/%d", zero.text.Len(), one.text.Len(), len(alpha.original), len(beta.original))
		}
		if zero.counts[alpha.replacement] != 1 || one.counts[beta.replacement] != 1 {
			t.Fatal("choice counts were not isolated")
		}
	})

	t.Run("finish keeps another channel tail", func(t *testing.T) {
		r := f.restorer()
		defer r.Close()
		half := len(beta.replacement) / 2
		var a, b restoreCollector
		if err := r.Push(keyB, beta.replacement[:half], b.emit); err != nil {
			t.Fatalf("push beta tail: %v", err)
		}
		if pending := r.Pending(); len(pending) != 1 || pending[0] != keyB {
			t.Fatal("pending tail was not reported for the second channel")
		}
		if err := r.Push(keyA, alpha.replacement, a.emit); err != nil {
			t.Fatalf("push alpha token: %v", err)
		}
		if err := r.Finish(keyA, a.emit); err != nil {
			t.Fatalf("finish alpha: %v", err)
		}
		if a.text.String() != alpha.original || a.counts[alpha.replacement] != 1 {
			t.Fatal("finishing one channel did not restore its own token")
		}
		if pending := r.Pending(); len(pending) != 1 || pending[0] != keyB {
			t.Fatal("finishing one channel cleared another channel's tail")
		}
		if err := r.Push(keyB, beta.replacement[half:], b.emit); err != nil {
			t.Fatalf("push beta remainder: %v", err)
		}
		if err := r.Finish(keyB, b.emit); err != nil {
			t.Fatalf("finish beta: %v", err)
		}
		if b.text.String() != beta.original || b.counts[beta.replacement] != 1 || len(b.counts) != 1 {
			t.Fatal("second channel did not finish independently")
		}
	})
}

func TestPrivacyRestoreUnknownAndLimits(t *testing.T) {
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", "SYNTHETIC_UNKNOWN_LIMIT_9a3e"})
	known := f.mappings[0].replacement
	unknown := known[:len(known)-3] + "0" + known[len(known)-2:]
	if unknown == known {
		unknown = known[:len(known)-3] + "1" + known[len(known)-2:]
	}
	r := f.restorer()
	got, err := r.RestoreText(unknown, PlainText)
	if err != nil {
		t.Fatalf("unknown replacement restore: %v", err)
	}
	if got.Text != unknown || len(got.Restored) != 0 {
		t.Fatal("unknown replacement was restored")
	}
	r.Close()

	t.Run("channel count boundary", func(t *testing.T) {
		r := f.restorer()
		defer r.Close()
		for i := 0; i < 128; i++ {
			key := ChannelKey{Choice: i, ToolIndex: 0, Field: "content"}
			if err := r.Push(key, "x", func(TextResult) error { return nil }); err != nil {
				t.Fatalf("channel %d was rejected: %v", i, err)
			}
		}
		key := ChannelKey{Choice: 128, ToolIndex: 0, Field: "content"}
		if err := r.Push(key, "x", func(TextResult) error { return nil }); err == nil {
			t.Fatal("129th restoration channel was accepted")
		}
	})

	t.Run("pending tail byte boundary", func(t *testing.T) {
		shapeOriginal := strings.Repeat("a", 4096)
		sf := newRestoreFixture(t, func(s *Settings) {
			s.Secrets = true
			s.PreserveFormat = true
		}, [2]string{"SECRET", shapeOriginal})
		shape := sf.mappings[0].replacement
		if len(shape) != 4096 {
			t.Fatalf("synthetic shape length is %d", len(shape))
		}
		r := sf.restorer()
		defer r.Close()
		for i := 0; i < 64; i++ {
			key := ChannelKey{Choice: i, ToolIndex: 0, Field: "content"}
			if err := r.Push(key, shape[:4095], func(TextResult) error { return nil }); err != nil {
				t.Fatalf("tail %d was rejected before the budget: %v", i, err)
			}
		}
		key := ChannelKey{Choice: 64, ToolIndex: 0, Field: "content"}
		if err := r.Push(key, shape[:4095], func(TextResult) error { return nil }); err == nil {
			t.Fatal("pending tail beyond the byte budget was accepted")
		}
	})

	t.Run("incomplete plain tail is released", func(t *testing.T) {
		incomplete := known[:3]
		r := f.restorer()
		defer r.Close()
		var collector restoreCollector
		if err := r.Push(ChannelKey{Choice: 0, ToolIndex: 0, Field: "content"}, incomplete, collector.emit); err != nil {
			t.Fatalf("incomplete tail push: %v", err)
		}
		if len(r.Pending()) != 1 {
			t.Fatal("incomplete plain tail was not retained")
		}
		if err := r.Finish(ChannelKey{Choice: 0, ToolIndex: 0, Field: "content"}, collector.emit); err != nil {
			t.Fatalf("incomplete tail finish: %v", err)
		}
		if collector.text.String() != incomplete || len(collector.counts) != 0 {
			t.Fatal("incomplete plain tail was not released unchanged")
		}
	})
}

func TestPrivacyRestoreCountsAreCanonicalPerResult(t *testing.T) {
	original := "SYNTHETIC_CANONICAL_COUNT_6d0f"
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", original})
	token := f.mappings[0].replacement
	body := token[2 : len(token)-2]

	// Restored keys are the canonical replacement strings this request emitted,
	// never an original and never the variant spelling the model produced.
	r := f.restorer()
	result, err := r.RestoreText(strings.ToUpper(body), PlainText)
	r.Close()
	if err != nil {
		t.Fatalf("restore variant: %v", err)
	}
	if result.Text != original {
		t.Fatal("variant spelling did not restore")
	}
	if len(result.Restored) != 1 || result.Restored[token] != 1 {
		t.Fatal("variant spelling was not counted under its canonical replacement")
	}
	for key := range result.Restored {
		if key == original || strings.Contains(key, original) {
			t.Fatal("restoration counts exposed an original value")
		}
	}

	// Each result counts only what that call restored: a buffered tail and an
	// already-emitted replacement add nothing to a later result.
	key := ChannelKey{Choice: 0, ToolIndex: 0, Field: FieldContent}
	r = f.restorer()
	defer r.Close()
	var collector restoreCollector
	if err := r.Push(key, token+token, collector.emit); err != nil {
		t.Fatalf("push two replacements: %v", err)
	}
	if collector.restoredCount(token) != 2 {
		t.Fatal("two replacements in one push were not counted in that result")
	}
	if err := r.Push(key, token[:5], collector.emit); err != nil {
		t.Fatalf("push incomplete prefix: %v", err)
	}
	if collector.restoredCount(token) != 2 {
		t.Fatal("an incomplete tail was counted before it was restored")
	}
	if err := r.Finish(key, collector.emit); err != nil {
		t.Fatalf("finish incomplete tail: %v", err)
	}
	if collector.restoredCount(token) != 2 {
		t.Fatal("an incomplete tail released unchanged was counted as restored")
	}
	if collector.text.String() != original+original+token[:5] {
		t.Fatalf("stream text is %d bytes, want %d", collector.text.Len(), 2*len(original)+5)
	}
}

func TestPrivacyRestoreCloseDuringEmit(t *testing.T) {
	original := strings.Repeat("synthetic-close-emit-", 64)
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", original})
	token := f.mappings[0].replacement
	key := ChannelKey{Choice: 0, ToolIndex: 0, Field: FieldContent}

	r := f.restorer()
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- r.Push(key, token, func(TextResult) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	// Close from another goroutine waits for the in-flight push instead of
	// racing its retained state; it must not deadlock.
	closed := make(chan struct{})
	go func() {
		r.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned while an emit was still in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("push after concurrent close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("push did not finish after the emit was released")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not finish after the in-flight push completed")
	}
	if pending := r.Pending(); len(pending) != 0 {
		t.Fatal("concurrent Close retained incremental state")
	}
	if err := r.Push(key, token, func(TextResult) error { return nil }); err == nil {
		t.Fatal("Push succeeded after a concurrent Close")
	}
}

func TestPrivacyRestoreTextOutputBound(t *testing.T) {
	// One mapped value is referenced many times, so the bounded 32 MiB output
	// check is exercised without a matching 32 MiB of active mapping bytes.
	original := strings.Repeat("synthetic-bound-", 1024) // 16 KiB
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", original})
	token := f.mappings[0].replacement
	if len(original) <= len(token) {
		t.Fatal("synthetic expansion is not larger than its replacement")
	}
	copies := maxRestoreTextBytes/len(original) + 1
	text := strings.Repeat(token, copies)
	if len(text) > maxRestoreTextBytes {
		t.Fatalf("synthetic input is %d bytes, above the %d-byte input bound", len(text), maxRestoreTextBytes)
	}

	r := f.restorer()
	defer r.Close()
	result, err := r.RestoreText(text, PlainText)
	if err == nil {
		t.Fatalf("RestoreText expanded to %d bytes without the output bound", len(result.Text))
	}
	if privacyErrorCode(t, err) != CodePayloadTooLarge {
		t.Fatal("output bound failure did not report the payload-size code")
	}
	if result.Text != "" || len(result.Restored) != 0 {
		t.Fatal("output bound failure returned partial restored text or counts")
	}
}

func TestPrivacyRestoreCloseReleasesChannels(t *testing.T) {
	f := newRestoreFixture(t, func(s *Settings) {
		s.Secrets = true
	}, [2]string{"PASSWORD", "SYNTHETIC_CLOSE_TAIL_2b7c"})
	key := ChannelKey{Choice: 0, ToolIndex: 0, Field: "content"}
	partial := f.mappings[0].replacement[:len(f.mappings[0].replacement)/2]
	prep := &Prepared{lease: f.lease, restorer: f.restorer()}
	r := prep.Restorer()
	if err := r.Push(key, partial, func(TextResult) error { return nil }); err != nil {
		t.Fatalf("push before close: %v", err)
	}
	if len(r.Pending()) != 1 {
		t.Fatal("tail was not retained before close")
	}
	prep.Close()
	if len(r.Pending()) != 0 {
		t.Fatal("Close retained incremental restoration state")
	}
	if err := r.Push(key, partial, func(TextResult) error { return nil }); err == nil {
		t.Fatal("Push succeeded after Close")
	}
	if _, err := r.RestoreText("plain", PlainText); err == nil {
		t.Fatal("RestoreText succeeded after Close")
	}
}
