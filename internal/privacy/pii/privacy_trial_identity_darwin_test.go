package pii

import (
	"context"
	"crypto/sha256"
	"errors"
	"os/exec"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPrivacyTrialOwnedRSSIdentity(t *testing.T) {
	cmd := exec.Command("/bin/sleep", ".3")
	rss := &trialRSS{}
	if err := rss.start(context.Background(), cmd); err != nil {
		t.Fatal("case=rss-owned-start")
	}
	defer func() { rss.finish(&trialMeasurement{}); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	p := rss.processes[0]
	identity, err := trialProcessIdentity(cmd.Process.Pid)
	p.mu.Lock()
	valid := err == nil && identity == p.identity && p.samples >= 1 && !p.failed
	p.mu.Unlock()
	if !valid {
		t.Fatal("case=rss-owned-identity-or-sample")
	}
}

func trialProcessIdentity(pid int) ([32]byte, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || info == nil || info.Proc.P_pid != int32(pid) {
		return [32]byte{}, errors.New("rss_process_unknown")
	}
	// Kernel microsecond birth identity, not ps's second-resolution date. A
	// reaped/reused PID cannot donate memory samples to the original child.
	birth := info.Proc.P_starttime
	return sha256.Sum256([]byte(strconv.Itoa(pid) + ":" + strconv.FormatInt(birth.Sec, 10) + ":" + strconv.FormatInt(int64(birth.Usec), 10))), nil
}
