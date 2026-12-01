package privacy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unsafe"
)

// Reserving sum(pattern lengths) despite prefix sharing recreates the
// gigabyte allocation that this regression is intended to catch.
func TestPrivacyKnownResourceSharedReservation(t *testing.T) {
	k := newKnownIndex()
	for i := 0; i < 64; i++ {
		k.add("API_KEY", strings.Repeat("a", 16368)+fmt.Sprintf("%016d", i))
	}
	var stats knownBuildStats
	k.onBuild = func(s knownBuildStats) { stats = s }
	m, err := k.buildContext(context.Background(), 16384, nil)
	if err != nil || m == nil {
		t.Fatal("case=shared_build")
	}
	if stats.StateCapacity > stats.States+4095 {
		t.Fatalf("case=shared_reservation states=%d capacity=%d", stats.States, stats.StateCapacity)
	}
	value := strings.Repeat("a", 16368) + "0000000000000063"
	spans, _, err := m.scanContext(context.Background(), value)
	if err != nil || len(spans) != 1 || spans[0].Start != 0 || spans[0].End != 16384 {
		t.Fatal("case=shared_semantics")
	}
}

func TestPrivacyKnownResourcePageBoundaries(t *testing.T) {
	for _, size := range []int{4094, 4095, 4096, 8191, 8192} {
		t.Run(fmt.Sprintf("bytes-%d", size), func(t *testing.T) {
			k := newKnownIndex()
			value := strings.Repeat("a", size-1) + "!"
			k.add("API_KEY", value)
			var stats knownBuildStats
			k.onBuild = func(s knownBuildStats) { stats = s }
			out, _, err := k.spansContext(context.Background(), value, nil)
			if err != nil || len(out) != 1 || out[0].End != size || stats.States != size+1 || stats.StateCapacity != size+1 {
				t.Fatal("case=page_boundary_semantics")
			}
			if stats.AllocatedBytes != stats.RetainedBytes+stats.QueueBytes || stats.StatePageBytes != int64(size+1)*int64(unsafe.Sizeof(knownState{})) || stats.PageDirectoryBytes <= 0 {
				t.Fatal("case=page_accounting")
			}
		})
	}
	k := newKnownIndex()
	for _, prefix := range []string{"a", "b", "c"} {
		k.add("API_KEY", prefix+strings.Repeat("x", 4094))
	}
	var stats knownBuildStats
	k.onBuild = func(s knownBuildStats) { stats = s }
	m, err := k.buildContext(context.Background(), 4095, nil)
	if err != nil || stats.States != 12286 || stats.StateCapacity != 12286 {
		t.Fatal("case=disjoint_capacity")
	}
	out, _, err := m.scanContext(context.Background(), "b"+strings.Repeat("x", 4094))
	if err != nil || len(out) != 1 || out[0].Start != 0 || out[0].End != 4095 {
		t.Fatal("case=disjoint_semantics")
	}
}

type knownPageCancelContext struct {
	context.Context
	calls, cancelAt int
}

func (c *knownPageCancelContext) Err() error {
	c.calls++
	if c.calls >= c.cancelAt {
		return context.Canceled
	}
	return nil
}

func TestPrivacyKnownResourcePageCancellation(t *testing.T) {
	for _, cancelAt := range []int{1, 2} {
		s := knownStates{pages: make([][]knownState, 0, 1), maximum: 8}
		_, err := s.appendContext(&knownPageCancelContext{Context: context.Background(), cancelAt: cancelAt}, knownState{})
		var pe *Error
		if !errors.As(err, &pe) || pe.Code != CodeCanceled || s.length != 0 {
			t.Fatal("case=page_allocation_cancel")
		}
	}
	s := knownStates{maximum: 1}
	if _, err := s.appendContext(context.Background(), knownState{}); err != nil {
		t.Fatal("case=page_max_first")
	}
	if _, err := s.appendContext(context.Background(), knownState{}); err == nil || s.length != 1 {
		t.Fatal("case=page_max_exceeded")
	}
}
