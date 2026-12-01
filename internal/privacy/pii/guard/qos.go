package guard

import (
	"context"
	"errors"
	"runtime"
)

// qosClass is a macOS pthread QoS class, <pthread/qos.h>'s qos_class_t.
type qosClass uint32

// qosBackground is QOS_CLASS_BACKGROUND. Apple documents that background-QoS
// threads run on efficiency cores; the mode is accepted only on hardware whose
// perflevel reports them, and the release validation measures the actual
// placement rather than trusting that statement alone.
const qosBackground qosClass = 0x09

var errQoSUnsupported = errors.New("guard: thread QoS unsupported")

// errWindowQoS reports that a window could not run at its requested QoS, or
// that an applied downgrade could not be restored. It is a window error, never
// a fallback to normal-priority compute. When a restore fails the goroutine
// that saw it leaves without unlocking the thread, so Go terminates that
// downgraded thread instead of reusing it.
var errWindowQoS = errors.New("guard: window thread QoS failed")

// readThreadQoS and writeThreadQoS are variables so tests can observe and fail
// the transitions on any platform.
var (
	readThreadQoS  = platformReadThreadQoS
	writeThreadQoS = platformWriteThreadQoS
)

// windowThread runs one window's computation on a thread with mode's QoS. Only
// an efficiency window locks the OS thread and downgrades it; if that cannot be
// done it returns false without running fn, so the caller reports a window
// error instead of silently computing at normal priority. The prior class is
// restored before the thread is unlocked, including when fn returns an error or
// panics. If the restore fails the thread stays locked: the caller must leave
// its goroutine, which terminates that downgraded thread rather than letting Go
// reuse it.
func windowThread(mode coreMode, fn func()) (clean bool) {
	if mode != coreModeEfficiency {
		fn()
		return true
	}
	runtime.LockOSThread()
	saved, err := readThreadQoS()
	if err != nil {
		runtime.UnlockOSThread()
		return false
	}
	if err := writeThreadQoS(qosBackground); err != nil {
		if writeThreadQoS(saved) != nil {
			// The class is uncertain: leave the thread locked. The caller
			// returns on this window error, so Go terminates the thread.
			return false
		}
		runtime.UnlockOSThread()
		return false
	}
	clean = false
	defer func() {
		if err := writeThreadQoS(saved); err != nil {
			return
		}
		runtime.UnlockOSThread()
		clean = true
	}()
	fn()
	return
}

// windowModeKey carries the mode a window snapshotted at admission, so the
// in-process network's scratch workers use the same QoS as that window even if
// the setting changes mid-read.
type windowModeKey struct{}

func withWindowMode(ctx context.Context, mode coreMode) context.Context {
	return context.WithValue(ctx, windowModeKey{}, mode)
}

// windowMode is the window's snapshot, or the current mode for a direct call
// that did not come through a scheduled window.
func windowMode(ctx context.Context) coreMode {
	if mode, ok := ctx.Value(windowModeKey{}).(coreMode); ok {
		return mode
	}
	return effectiveCoreMode()
}
