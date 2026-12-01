package processrss

import "testing"

func TestParsePSRSSCurrentColumnToBytes(t *testing.T) {
	for raw, want := range map[string]int64{
		"4432\n":        4432 * 1024,
		"  1 ":          1024,
		"9007199254740": 9007199254740 * 1024,
	} {
		got, ok := parsePSRSS(raw)
		if !ok || got != want {
			t.Fatalf("parsePSRSS(%q) = %d, %v; want %d", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"", "0", "-1", "1 2", "x"} {
		if got, ok := parsePSRSS(raw); ok || got != 0 {
			t.Fatalf("parsePSRSS(%q) = %d, %v; want unavailable", raw, got, ok)
		}
	}
}
