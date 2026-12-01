//go:build darwin

package requestbudget

import (
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

func TestParseMemSizeRestoresTrimmedSysctlInteger(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		want int64
		ok   bool
	}{
		// syscall.Sysctl drops the final NUL, so 36 GiB (0x900000000)
		// arrives as these seven bytes.
		{name: "36 GiB trimmed", raw: []byte{0, 0, 0, 0, 9, 0, 0}, want: 36 << 30, ok: true},
		{name: "16 GiB full", raw: []byte{0, 0, 0, 0, 4, 0, 0, 0}, want: 16 << 30, ok: true},
		{name: "2 GiB legacy width", raw: []byte{0, 0, 0, 0x80}, want: 2 << 30, ok: true},
		{name: "empty", raw: nil, want: 0, ok: false},
		{name: "zero value", raw: []byte{0}, want: 0, ok: false},
		{name: "too wide", raw: []byte{0, 0, 0, 0, 0, 0, 0, 0, 1}, want: 0, ok: false},
		{name: "does not fit int64", raw: []byte{0, 0, 0, 0, 0, 0, 0, 0x80}, want: 0, ok: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := parseMemSize(string(c.raw))
			if got != c.want || ok != c.ok {
				t.Fatalf("parseMemSize(% x) = (%d, %v), want (%d, %v)", c.raw, got, ok, c.want, c.ok)
			}
		})
	}
}

func TestProbeDarwinReadsAndFallsBack(t *testing.T) {
	read := func(value string, err error) func(string) (string, error) {
		return func(name string) (string, error) {
			if name != "hw.memsize" {
				t.Fatalf("read %q, want hw.memsize", name)
			}
			return value, err
		}
	}
	if got, ok := probeDarwin(read(string([]byte{0, 0, 0, 0, 9, 0, 0}), nil)); !ok || got != 36<<30 {
		t.Fatalf("trimmed 36 GiB probe = (%d, %v), want (38654705664, true)", got, ok)
	}
	if got, ok := probeDarwin(read("", errors.New("sysctl missing"))); ok || got != 0 {
		t.Fatalf("failed probe = (%d, %v), want unknown", got, ok)
	}
	if got, ok := probeDarwin(read("", nil)); ok || got != 0 {
		t.Fatalf("empty probe = (%d, %v), want unknown", got, ok)
	}
	if limit := LimitFor(36<<30, true); limit != DefaultHardCap {
		t.Fatalf("36 GiB budget = %d, want %d", limit, DefaultHardCap)
	}
}

func TestProbeReadsThisMachinesPhysicalMemory(t *testing.T) {
	got, ok := Probe()
	if !ok {
		t.Fatal("Probe could not read hw.memsize")
	}
	if got < 1<<30 {
		t.Fatalf("Probe = %d bytes, implausibly small", got)
	}
	// Independent read of the same read-only value; skipped only if the
	// command is unavailable in a constrained test environment.
	if out, err := exec.Command("/usr/sbin/sysctl", "-n", "hw.memsize").Output(); err == nil {
		want, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if err != nil {
			t.Fatalf("parse sysctl output: %v", err)
		}
		if got != want {
			t.Fatalf("Probe = %d, sysctl = %d", got, want)
		}
	}
	limit := LimitFor(got, true)
	t.Logf("hw.memsize=%d budget=%d", got, limit)
	if got >= 16<<30 && limit != DefaultHardCap {
		t.Fatalf("machine with %d bytes got budget %d, want %d", got, limit, DefaultHardCap)
	}
	if limit == FallbackBudget && got > 2<<30 {
		t.Fatalf("known %d-byte machine fell back to %d", got, FallbackBudget)
	}
}
