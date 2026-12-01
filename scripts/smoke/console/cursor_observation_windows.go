package main

import (
	"errors"
	"strconv"
	"time"
)

type cursorState struct{ Size, Visible uint32 }

func parseCursorBaseline(args []string) ([]string, *cursorState, error) {
	if len(args) == 0 || args[0] != "--cursor-baseline" {
		return args, nil, nil
	}
	invalid := errors.New("invalid console cursor baseline arguments")
	if len(args) < 5 || args[3] != "tui" {
		return nil, nil, invalid
	}
	size, sizeErr := strconv.ParseUint(args[1], 10, 32)
	visible, visibleErr := strconv.ParseUint(args[2], 10, 32)
	if sizeErr != nil || visibleErr != nil || size < 1 || size > 100 || visible > 1 {
		return nil, nil, invalid
	}
	return args[3:], &cursorState{uint32(size), uint32(visible)}, nil
}

// Called only AFTER the unchanged full state/text equality succeeds. Each fresh
// native read must match the original captured baseline, never a prior sample.
func checkDelayedCursor(before cursorState, waitUntil func(time.Duration), read func() (cursorState, error)) error {
	for _, at := range []time.Duration{50 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond} {
		waitUntil(at)
		after, err := read()
		if err != nil || after != before {
			return errors.New("TUI cursor changed after initial restoration")
		}
	}
	return nil
}
