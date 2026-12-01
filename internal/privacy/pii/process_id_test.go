package pii

import (
	"os"
	"os/exec"
	"testing"
)

func TestBackendProcessIDIsOnlyALiveInstalledHelper(t *testing.T) {
	var nilBackend *Backend
	if pid, ok := nilBackend.ProcessID(); ok || pid != 0 {
		t.Fatal("case=nil-backend-reported-a-process")
	}
	if pid, ok := (&Backend{}).ProcessID(); ok || pid != 0 {
		t.Fatal("case=empty-backend-reported-a-process")
	}

	self, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal("current process")
	}
	helper := &Helper{cmd: &exec.Cmd{Process: self}, waitDone: make(chan struct{})}
	backend := &Backend{helper: helper}
	if pid, ok := backend.ProcessID(); !ok || pid != os.Getpid() {
		t.Fatal("case=live-helper-not-reported")
	}
	close(helper.waitDone)
	if pid, ok := backend.ProcessID(); ok || pid != 0 {
		t.Fatal("case=exited-helper-still-reported")
	}
}
