package pii

import (
	"context"
	"strings"
	"testing"

	"sluice/internal/privacy"
)

// Removing independent code-boundary views must lose this name: the compiled
// helper emits no PERSON for mixed-code context, but does for natural fragments.
func TestPIICodeContextPreservesOriginalOffsetsAndCache(t *testing.T) {
	f := newBackendFixture(t, "contextperson")
	f.keys.set([]byte(strings.Repeat("k", 32)))
	b := f.open(t, true)
	defer f.close(t)
	text := "前置 Alice BUILD_MARKER trailing text"
	got, e := b.Find(context.Background(), []string{text}, privacy.RequestPriority, b.ArtifactIdentity())
	if e != nil {
		t.Fatal("case=context-find")
	}
	start := strings.Index(text, "Alice")
	if len(got.Matches) != 1 || len(got.Matches[0]) != 1 || got.Matches[0][0] != (privacy.Found{Start: start, End: start + 5, Label: "private_person"}) {
		t.Fatalf("case=context-person spans=%d", countSpans(got.Matches))
	}
	before := f.batchCount(t)
	if _, e = b.Find(context.Background(), []string{text}, privacy.RequestPriority, b.ArtifactIdentity()); e != nil || f.batchCount(t) != before {
		t.Fatal("case=context-cache")
	}
}

func TestPIICodeContextBoundsAndRuneAlignment(t *testing.T) {
	cases := []struct {
		code, text string
		want       []string
	}{
		{"unicode", "前 Alice code_marker 后", []string{"前 Alice", "后"}},
		{"no-code", "Alice Example", nil},
		{"attached", "中文code_marker中文", nil},
		{"multi", "Alice a_b Bob c_d Carol", []string{"Alice", "Bob", "Carol"}},
		{"no-truncation", strings.Repeat("x", 13<<10) + " a_b Alice", []string{"Alice"}},
	}
	for _, c := range cases {
		t.Run(c.code, func(t *testing.T) {
			text := []string{c.text}
			got := planContextViews(text, []int{0})
			if len(got) != len(c.want) {
				t.Fatal("case=context-plan-count")
			}
			for i, v := range got {
				if text[v.index][v.start:v.end] != c.want[i] {
					t.Fatal("case=context-plan-offset")
				}
			}
		})
	}
	texts := make([]string, 100)
	pending := make([]int, len(texts))
	for i := range texts {
		texts[i] = strings.Repeat("Alice a_b ", 10)
		pending[i] = i
	}
	views := planContextViews(texts, pending)
	if len(views) != 32 {
		t.Fatal("case=context-view-bound")
	}
	counts := make(map[int]int)
	for _, v := range views {
		counts[v.index]++
		if counts[v.index] > 4 {
			t.Fatal("case=context-text-bound")
		}
	}
	for i := range texts {
		texts[i] = strings.Repeat("x", 11<<10) + " a_b " + strings.Repeat("y", 11<<10)
	}
	views = planContextViews(texts, pending)
	total := 0
	for _, v := range views {
		total += v.end - v.start
		if v.end-v.start != 11<<10 {
			t.Fatal("case=context-truncated")
		}
	}
	if len(views) == 0 || total > 64<<10 {
		t.Fatal("case=context-byte-bound")
	}
}

func TestPIICodeContextKeepsFullLabelsAndDeduplicatesPeople(t *testing.T) {
	f := newBackendFixture(t, "ok")
	b := f.open(t, false)
	defer f.close(t)
	text := "Alice code_marker bob@example.com"
	got, e := b.Find(context.Background(), []string{text}, privacy.RequestPriority, b.ArtifactIdentity())
	if e != nil {
		t.Fatal("case=context-full")
	}
	people, email := 0, 0
	for _, s := range got.Matches[0] {
		if s.Label == "private_person" {
			people++
		}
		if s.Label == "private_email" {
			email++
		}
	}
	if people != 1 || email != 1 {
		t.Fatal("case=context-full-labels")
	}
}
