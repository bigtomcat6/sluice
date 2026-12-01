package app

import (
	"os"
	"testing"

	"sluice/internal/control"
)

type fakeProcessRuntime struct {
	pid   int
	alive bool
}

func (f fakeProcessRuntime) ProcessID() (int, bool) { return f.pid, f.alive }

func TestProcessStatusReportsOnlyLiveProcesses(t *testing.T) {
	const coreBytes = int64(64 << 20)
	const helperBytes = int64(512 << 20)
	read := func(pid int) (int64, bool) {
		switch pid {
		case os.Getpid():
			return coreBytes, true
		case 200:
			return helperBytes, true
		default:
			return 0, false
		}
	}

	status := processStatus(fakeProcessRuntime{pid: 200, alive: true}, read)
	if !status.Core.Running || status.Core.RSSBytes == nil || *status.Core.RSSBytes != coreBytes {
		t.Fatalf("core status = %+v", status.Core)
	}
	if !status.Privacy.Running || status.Privacy.RSSBytes == nil || *status.Privacy.RSSBytes != helperBytes {
		t.Fatalf("privacy status = %+v", status.Privacy)
	}
}

func TestProcessStatusClearsAProcessThatStoppedDuringSampling(t *testing.T) {
	runtime := &sequencedRuntime{ids: []processID{{pid: 200, ok: true}, {pid: 0, ok: false}}}
	status := processStatus(runtime, func(pid int) (int64, bool) { return 512 << 20, true })
	if status.Privacy.Running || status.Privacy.RSSBytes != nil {
		t.Fatalf("privacy status retained a stopped helper: %+v", status.Privacy)
	}
}

func TestProcessStatusUsesNilForUnavailableReadings(t *testing.T) {
	status := processStatus(nil, func(int) (int64, bool) { return 0, false })
	if !status.Core.Running || status.Core.RSSBytes != nil {
		t.Fatalf("core status = %+v", status.Core)
	}
	if status.Privacy.Running || status.Privacy.RSSBytes != nil {
		t.Fatalf("privacy status = %+v", status.Privacy)
	}
	if status == (control.ProcessStatus{}) {
		t.Fatal("core running fact must remain present")
	}
}

func TestProcessStatusKeepsARunningHelperWithoutAReading(t *testing.T) {
	status := processStatus(fakeProcessRuntime{pid: 200, alive: true}, func(int) (int64, bool) { return 0, false })
	if !status.Privacy.Running || status.Privacy.RSSBytes != nil {
		t.Fatalf("privacy status = %+v", status.Privacy)
	}
}

func TestProcessStatusRejectsNonPositiveReadings(t *testing.T) {
	for _, bytes := range []int64{0, -1} {
		status := processStatus(fakeProcessRuntime{pid: 200, alive: true}, func(int) (int64, bool) { return bytes, true })
		if status.Core.RSSBytes != nil || status.Privacy.RSSBytes != nil {
			t.Fatalf("non-positive reading %d became %+v", bytes, status)
		}
	}
}

type processID struct {
	pid int
	ok  bool
}

type sequencedRuntime struct {
	ids []processID
}

func (r *sequencedRuntime) ProcessID() (int, bool) {
	if len(r.ids) == 0 {
		return 0, false
	}
	next := r.ids[0]
	r.ids = r.ids[1:]
	return next.pid, next.ok
}
