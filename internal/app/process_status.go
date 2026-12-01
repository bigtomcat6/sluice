package app

import (
	"os"

	"sluice/internal/control"
	"sluice/internal/processrss"
)

// processRuntime is the minimal read-only boundary needed for the privacy
// helper. The production value is the pii.Backend that owns the process.
type processRuntime interface {
	ProcessID() (int, bool)
}

// processStatus samples the Core process and the exact installed privacy
// helper. A failed read leaves only RSSBytes nil; it never changes service
// running state, routing or the caller's request. A helper that exits during
// sampling is reported as not running rather than donating recycled-PID bytes.
func processStatus(privacy processRuntime, read func(int) (int64, bool)) control.ProcessStatus {
	if read == nil {
		read = processrss.Read
	}
	core := control.ProcessMemory{Running: true}
	if bytes, ok := read(os.Getpid()); ok && bytes > 0 {
		core.RSSBytes = &bytes
	}
	status := control.ProcessStatus{Core: core}
	if privacy == nil {
		return status
	}
	pid, running := privacy.ProcessID()
	if !running || pid <= 0 {
		return status
	}
	bytes, readOK := read(pid)
	if after, still := privacy.ProcessID(); !still || after != pid {
		return status
	}
	status.Privacy.Running = true
	if readOK && bytes > 0 {
		status.Privacy.RSSBytes = &bytes
	}
	return status
}
