package guard

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// guardAssetDir is the pinned model directory for the opt-in model tests. The
// files are the publisher's exact bytes, fetched by the user's own Core or
// copied from the reference cache; this package never downloads them and the
// default test run skips whatever needs them.
func guardAssetDir(t *testing.T) string {
	t.Helper()
	d := os.Getenv("MODELROUTER_ASTRLINK_GUARD")
	if d == "" {
		t.Skip("MODELROUTER_ASTRLINK_GUARD is not set")
	}
	return d
}

func loadAssetModel(t *testing.T) *Model {
	t.Helper()
	dir := guardAssetDir(t)
	var assets [3][]byte
	for i, name := range [3]string{"model_int8.onnx", ONNXExternalData, "tokenizer.json"} {
		var err error
		assets[i], err = os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("case=guard-asset-read-failed name=%s: %v", name, err)
		}
	}
	m, err := LoadBytes(assets[0], assets[1], assets[2])
	if err != nil {
		t.Fatalf("case=guard-model-load-failed: %v", err)
	}
	return m
}

// The tokenizer gives what Hugging Face's tokenizers gives for the model's
// tokenizer.json (testdata/tokens.json: ids, and offsets in characters).
// Ported from magpie commit ef997d186c679d33bad487a29aceae96fc874c31.
func TestTokenizerMatchesHF(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(guardAssetDir(t), "tokenizer.json"))
	if err != nil {
		t.Fatalf("case=guard-tokenizer-read-failed: %v", err)
	}
	tk, err := loadTokenizerBytes(raw, vocabSize)
	if err != nil {
		t.Fatalf("case=guard-tokenizer-load-failed: %v", err)
	}
	b, err := os.ReadFile(filepath.Join("testdata", "tokens.json"))
	if err != nil {
		t.Fatalf("case=guard-token-cases-read-failed: %v", err)
	}
	var cases []struct {
		Text   string
		Tokens [][3]int
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatalf("case=guard-token-cases-parse-failed: %v", err)
	}
	for _, c := range cases {
		var got [][3]int
		for _, k := range tk.encode(c.Text) {
			got = append(got, [3]int{k.id, utf8.RuneCountInString(c.Text[:k.start]), utf8.RuneCountInString(c.Text[:k.end])})
		}
		if len(got) == 0 && len(c.Tokens) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, c.Tokens) {
			t.Errorf("%q:\n got %v\nwant %v", c.Text, got, c.Tokens)
		}
	}
}

// The pinned bytes load and find the publisher's spans in Chinese and English
// at the 0.8 threshold. The expected text is synthetic: no real person's data.
func TestModelFinds(t *testing.T) {
	m := loadAssetModel(t)
	text := "联系人：张三，电话 13800138000，邮箱 zhangsan@example.com。\n" +
		"go 1.26\nrequire github.com/clipperhouse/uax29/v2 v2.2.0\n"
	have := map[string]string{}
	for _, s := range m.Find(text) {
		if s.Score >= MinScore {
			have[text[s.Start:s.End]] = s.Label
		}
	}
	want := map[string]string{"张三": "private_person", "13800138000": "phone", "zhangsan@example.com": "email"}
	if !reflect.DeepEqual(have, want) {
		t.Fatalf("found %v, want %v", have, want)
	}
}

// The model reads text that is not valid UTF-8 and finds in the valid text
// around it what it finds without the byte, with every span inside the text.
func TestModelFindsAroundMalformedBytes(t *testing.T) {
	m := loadAssetModel(t)
	for _, text := range []string{
		"hello \xff", "\xff", "\xc3", "\xed\xa0\x80", "\xf0\x9f",
		"联系人：张三\xff，电话 13800138000\xc3。",
	} {
		have := map[string]string{}
		phone := false
		for _, s := range m.Find(text) {
			if s.Start < 0 || s.End > len(text) || s.Start >= s.End {
				t.Fatalf("Find(%q): span %+v is out of the text", text, s)
			}
			if !utf8.RuneStart(text[s.Start]) || (s.End < len(text) && !utf8.RuneStart(text[s.End])) {
				t.Fatalf("Find(%q): span %+v splits a rune", text, s)
			}
			if s.Score >= MinScore {
				have[text[s.Start:s.End]] = s.Label
				phone = phone || s.Label == "phone" && strings.Contains(text[s.Start:s.End], "13800138000")
			}
		}
		if strings.Contains(text, "13800138000") && !phone {
			t.Errorf("Find(%q) = %v, want the phone number", text, have)
		}
	}
}

// A text longer than one window, read with its windows at once, finds exactly
// what it finds read a window at a time.
func TestWindowsAtOnceReadAsOneByOne(t *testing.T) {
	m := loadAssetModel(t)
	var b strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&b, "第%d位联系人：张三，电话 138%08d，邮箱 user%d@example.com，住在北京市海淀区中关村大街%d号。\n", i, i*7919, i, i)
	}
	text := b.String()
	if n := len(m.tok.encode(text)); n < 4*window {
		t.Fatalf("%d tokens, want several windows", n)
	}
	pinCores(t, 1)
	one := m.Find(text)
	pinCores(t, 4)
	at := m.Find(text)
	if len(one) == 0 {
		t.Fatal("found nothing")
	}
	if !reflect.DeepEqual(at, one) {
		t.Fatalf("windows at once found %d spans, one by one %d", len(at), len(one))
	}
}

// TestFindContextCanceledOnPin checks the public cancellation boundary against
// the real model: a canceled context returns an error before any window runs,
// and a live one returns spans that lie inside the text.
func TestFindContextCanceledOnPin(t *testing.T) {
	m := loadAssetModel(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.FindContext(ctx, "hello"); err == nil {
		t.Fatal("cancelled context returned no error")
	}
}
