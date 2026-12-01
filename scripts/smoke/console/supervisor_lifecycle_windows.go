package main

import (
	"sync/atomic"
	"time"
)

// Independent of handle ownership: even a finalizer that already won arbitration
// can hang in CloseHandle. This backstop only exits; it never touches handles.
func watchSupervisorBackstop(deadline <-chan time.Time, finished <-chan struct{}, exit func()) {
	select {
	case <-finished:
		return
	case <-deadline:
		exit()
	}
}

const (
	supervisorOpen uint32 = iota
	supervisorFinalized
	supervisorExpired
)

// The normal path alone may close the sole Job and worker process handles.
// Expiry leaves both open until os.Exit closes the supervisor's handle table.
type supervisorLifecycle struct{ phase atomic.Uint32 }

func (s *supervisorLifecycle) open() bool { return s.phase.Load() == supervisorOpen }

func (s *supervisorLifecycle) finalize(closeShared func()) bool {
	if !s.phase.CompareAndSwap(supervisorOpen, supervisorFinalized) {
		return false
	}
	closeShared()
	return true
}

func (s *supervisorLifecycle) expire() bool {
	return s.phase.CompareAndSwap(supervisorOpen, supervisorExpired)
}
