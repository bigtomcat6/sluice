//go:build darwin && arm64

package guard

import (
	"runtime"
	"testing"
)

// TestPlatformThreadQoS exercises the cgo-free libSystem binding on the machine
// running the test. It pins its own thread, changes only that thread's class
// and restores it, so a successful run is direct evidence that the dynamic
// import and assembly trampoline resolve without a signed release build.
func TestPlatformThreadQoS(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	before, err := platformReadThreadQoS()
	if err != nil {
		t.Fatalf("case=platform-qos-read: %v", err)
	}
	if err := platformWriteThreadQoS(qosBackground); err != nil {
		t.Fatalf("case=platform-qos-background: %v", err)
	}
	got, err := platformReadThreadQoS()
	if err != nil {
		t.Fatalf("case=platform-qos-read-background: %v", err)
	}
	if got != qosBackground {
		t.Fatalf("case=platform-qos-background class=%#x want=%#x", got, qosBackground)
	}
	if err := platformWriteThreadQoS(before); err != nil {
		t.Fatalf("case=platform-qos-restore: %v", err)
	}
	restored, err := platformReadThreadQoS()
	if err != nil {
		t.Fatalf("case=platform-qos-read-restored: %v", err)
	}
	if restored != before {
		t.Fatalf("case=platform-qos-restored class=%#x want=%#x", restored, before)
	}
}
