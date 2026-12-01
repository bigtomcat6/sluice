package main

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestNativeConsoleCursorBaselineArguments(t *testing.T) {
	for _, args := range [][]string{nil, {"tui", "product 测试.exe", "--cursor-baseline", "25", "1"}, {"core", "stop", "core.exe"}} {
		rest, seed, err := parseCursorBaseline(args)
		if err != nil || seed != nil || !reflect.DeepEqual(rest, args) {
			t.Fatalf("ordinary arguments changed: %v %v %v", rest, seed, err)
		}
	}
	for _, seed := range []struct {
		size, visible string
		want          cursorState
	}{{"25", "1", cursorState{25, 1}}, {"60", "0", cursorState{60, 0}}, {"1", "1", cursorState{1, 1}}, {"100", "0", cursorState{100, 0}}, {"37", "0", cursorState{37, 0}}} {
		args := []string{"--cursor-baseline", seed.size, seed.visible, "tui", "product 测试.exe", "argument"}
		rest, got, err := parseCursorBaseline(args)
		if err != nil || got == nil || *got != seed.want || !reflect.DeepEqual(rest, args[3:]) {
			t.Fatalf("valid seed rejected/forwarded: %v %v %v", rest, got, err)
		}
	}
	for _, args := range [][]string{
		{"--cursor-baseline"}, {"--cursor-baseline", "25"}, {"--cursor-baseline", "25", "1"},
		{"--cursor-baseline", "25", "1", "core", "stop", "core.exe"},
	} {
		if _, _, err := parseCursorBaseline(args); err == nil || err.Error() != "invalid console cursor baseline arguments" {
			t.Fatalf("invalid seed accepted: %v: %v", args, err)
		}
	}
	for _, pair := range [][2]string{{"0", "1"}, {"101", "0"}, {"-1", "1"}, {"4294967296", "0"}, {"", "0"}, {"25%", "1"}, {" 25", "1"}, {"25", "2"}, {"25", "-1"}, {"25", "true"}, {"25", ""}, {"25", " 1"}} {
		if _, _, err := parseCursorBaseline([]string{"--cursor-baseline", pair[0], pair[1], "tui", "product.exe"}); err == nil || err.Error() != "invalid console cursor baseline arguments" {
			t.Fatalf("invalid seed accepted: %v: %v", pair, err)
		}
	}
}

// Catch skipping a sample, using the last sample as a new baseline, accepting
// convergence after a dirty sample, and converting native read failure to green.
func TestNativeConsoleDelayedCursorOracle(t *testing.T) {
	for _, before := range []cursorState{{25, 1}, {60, 0}, {1, 1}, {100, 0}} {
		for _, mutation := range []string{"clean", "size", "visible", "read-failure"} {
			for badAt := 0; badAt < 3; badAt++ {
				var waits []time.Duration
				reads := 0
				err := checkDelayedCursor(before, func(at time.Duration) { waits = append(waits, at) }, func() (cursorState, error) {
					if len(waits) != reads+1 {
						t.Fatal("sample not preceded by its wait")
					}
					at := reads
					reads++
					got := before
					if at == badAt {
						switch mutation {
						case "size":
							got.Size = got.Size%100 + 1
						case "visible":
							got.Visible ^= 1
						case "read-failure":
							return cursorState{}, errors.New("synthetic private error")
						}
					}
					return got, nil
				})
				wantReads := 3
				if mutation != "clean" {
					wantReads = badAt + 1
				}
				if reads != wantReads || !reflect.DeepEqual(waits, []time.Duration{50 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond}[:wantReads]) {
					t.Fatalf("wrong sample schedule: %s %v reads=%d", mutation, waits, reads)
				}
				if mutation == "clean" {
					if err != nil {
						t.Fatal(err)
					}
				} else if err == nil || err.Error() != "TUI cursor changed after initial restoration" {
					t.Fatalf("late %s accepted or unsafe error: %v", mutation, err)
				}
			}
		}
	}
}
