package main

import (
	"sync/atomic"
	"testing"
	"time"
)

// This file and supervisor_lifecycle_windows.go have no Win32 imports; the
// explicit two-file go test command executes real arbitration on macOS too.
func TestNativeJobLifecycleFinalization(t *testing.T) {
	t.Run("ExpiryDuringAbnormalCleanup", func(t *testing.T) {
		var lifecycle supervisorLifecycle
		var closes atomic.Int32
		entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan bool, 1)
		go func() {
			close(entered)
			<-release // deterministic stand-in for a blocked native Job query
			finished <- lifecycle.finalize(func() { closes.Add(1) })
		}()
		<-entered
		if !lifecycle.expire() {
			close(release)
			t.Fatal("watchdog could not expire while cleanup remained open")
		}
		close(release)
		select {
		case won := <-finished:
			if won || closes.Load() != 0 {
				t.Fatal("expired ordinary path closed shared handles")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("ordinary cleanup did not release after barrier")
		}
	})
	t.Run("FinalizedBeforeExpiry", func(t *testing.T) {
		var lifecycle supervisorLifecycle
		var jobCloses, workerCloses atomic.Int32
		closeHandles := func() { jobCloses.Add(1); workerCloses.Add(1) }
		if !lifecycle.finalize(closeHandles) || lifecycle.finalize(closeHandles) || lifecycle.expire() ||
			jobCloses.Load() != 1 || workerCloses.Load() != 1 {
			t.Fatal("completed ordinary path must close each shared handle once and exclude watchdog")
		}
	})
	t.Run("ExpiryDuringFinalizerClose", func(t *testing.T) {
		var lifecycle supervisorLifecycle
		entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan bool, 1)
		var closes atomic.Int32
		go func() {
			finished <- lifecycle.finalize(func() {
				close(entered)
				<-release // a finalizer that has won ownership but has not closed yet
				closes.Add(1)
			})
		}()
		<-entered
		if lifecycle.expire() {
			close(release)
			t.Fatal("watchdog claimed handles after finalization already won")
		}
		close(release)
		select {
		case won := <-finished:
			if !won || closes.Load() != 1 {
				t.Fatal("finalizer must close exactly once after watchdog loses")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("finalizer did not release after barrier")
		}
	})
}

func TestNativeJobHandleFreeBackstop(t *testing.T) {
	t.Run("FinalizedCloseStillBlocked", func(t *testing.T) {
		var lifecycle supervisorLifecycle
		entered, release, finalized := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			lifecycle.finalize(func() { close(entered); <-release })
			close(finalized)
		}()
		<-entered
		defer func() { close(release); <-finalized }()
		if lifecycle.expire() {
			t.Fatal("Job watchdog must not claim finalizer-owned handles")
		}
		deadline, finished, exited := make(chan time.Time, 1), make(chan struct{}), make(chan struct{})
		go watchSupervisorBackstop(deadline, finished, func() { close(exited) })
		deadline <- time.Now() // deterministic expiry while final CloseHandle is held
		select {
		case <-exited:
		case <-time.After(time.Second):
			t.Fatal("Finalized incorrectly disabled the handle-free exit backstop")
		}
	})
	t.Run("DisarmedAfterAllCloses", func(t *testing.T) {
		deadline, finished, returned := make(chan time.Time, 1), make(chan struct{}), make(chan struct{})
		var exits atomic.Int32
		go func() {
			watchSupervisorBackstop(deadline, finished, func() { exits.Add(1) })
			close(returned)
		}()
		close(finished)
		<-returned
		deadline <- time.Now()
		if exits.Load() != 0 {
			t.Fatal("completed finalization still triggered exit")
		}
	})
}
