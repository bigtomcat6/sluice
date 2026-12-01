package configured

import (
	"strings"
	"testing"
)

func TestCanonicalLoopbackRejectsLookalikes(t *testing.T) {
	for _, raw := range []string{"http://localhost:11434/v1", "http://127.0.0.1.evil:11434/v1", "http://127.0.0.2:11434/v1", "http://2130706433:11434/v1", "http://[::1%25lo0]:11434/v1", "http://127.0.0.1:11434/v1?"} {
		if _, err := CanonicalBaseURL(raw); err == nil {
			t.Fatal("accepted forbidden URL")
		}
	}
	got, err := CanonicalBaseURL("http://127.0.0.1:11434/v1/")
	if err != nil || got != "http://127.0.0.1:11434/v1" {
		t.Fatal("literal canonicalization", err)
	}
}

func TestURLGrammarAndBounds(t *testing.T) {
	for raw, want := range map[string]string{
		"https://EXAMPLE.invalid:443/v1/": "https://example.invalid/v1",
		"https://[::1]/":                  "https://[::1]", "http://[::1]:1": "http://[::1]:1",
		"https://127.0.0.1":               "https://127.0.0.1",
		"https://192.0.2.1:65535/a-b_~.c": "https://192.0.2.1:65535/a-b_~.c",
		"https://[2001:db8::1]/v1":        "https://[2001:db8::1]/v1",
		"https://name.example.invalid/v1": "https://name.example.invalid/v1",
		"http://127.0.0.1:80":             "http://127.0.0.1:80",
	} {
		got, err := CanonicalBaseURL(raw)
		if err != nil || got != want {
			t.Fatal("valid URL", err)
		}
	}
	for _, raw := range []string{
		"HTTPS://example.invalid", "https://2130706433", "https://127.000.0.1", "https://127.1", "https://123",
		"https://[::ffff:127.0.0.1]", "https://[0:0:0:0:0:0:0:1]", "https://[::1%25lo0]", "https://[127.0.0.1]",
		"https://example.invalid:", "https://example.invalid:0443", "https://example.invalid:0", "https://example.invalid:65536",
		"https://example.invalid.", "https://-a.invalid", "https://a_.invalid", "https://a..invalid", "https://u:p@example.invalid",
		"https://example.invalid?", "https://example.invalid#", "https://example.invalid/%61", "https://example.invalid/.",
		"https://example.invalid/..", "https://example.invalid/a//b", "https://example.invalid//", "https://example.invalid/a\\b",
		"https://example.invalid/a:b", "https://example.invalid/é", "http://127.0.0.1", "http://example.invalid:80",
		"https://" + strings.Repeat("a", 64) + ".invalid",
	} {
		if _, err := CanonicalBaseURL(raw); err == nil {
			t.Fatal("invalid URL accepted")
		}
	}
	base := "https://example.invalid/"
	raw := base + strings.Repeat("a", 2048-len(base))
	if _, err := CanonicalBaseURL(raw); err != nil {
		t.Fatal("exact URL byte bound", err)
	}
	if _, err := CanonicalBaseURL(raw + "a"); err == nil {
		t.Fatal("URL byte bound ignored")
	}
}
