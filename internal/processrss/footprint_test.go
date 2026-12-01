package processrss

import (
	"os"
	"runtime"
	"testing"
)

func TestParseFootprint(t *testing.T) {
	for _, c := range []struct {
		raw  string
		want int64
		ok   bool
	}{
		{"======================================================================\nsleep [123]: 64-bit    Footprint: 966872 B (16384 bytes per page)\n======================================================================\n", 966872, true},
		{"", 0, false},
		{"no footprint here", 0, false},
		{"Footprint: 0 B", 0, false},
		{"Footprint: -1 B", 0, false},
		{"Footprint: nope", 0, false},
		{"Footprint: 12 B\nFootprint: 34 B", 0, false},
	} {
		got, ok := parseFootprint(c.raw)
		if ok != c.ok || got != c.want {
			t.Fatalf("parseFootprint(%q) = %d, %v; want %d, %v", c.raw, got, ok, c.want, c.ok)
		}
	}
}

func TestFootprintCurrentProcess(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("no local phys_footprint reader on this platform")
	}
	bytes, ok := Footprint(os.Getpid())
	if !ok || bytes <= 0 {
		t.Fatalf("current process footprint = %d, ok=%v", bytes, ok)
	}
}

func TestFootprintRejectsInvalidPID(t *testing.T) {
	for _, pid := range []int{0, -1} {
		if bytes, ok := Footprint(pid); ok || bytes != 0 {
			t.Fatalf("invalid pid %d returned %d, ok=%v", pid, bytes, ok)
		}
	}
}
