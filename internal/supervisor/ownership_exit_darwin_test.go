//go:build darwin

package supervisor

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

func TestProcessIdentityExitDuringBirthObservation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		birthErr error
		wantGone bool
	}{
		{name: "gone after EIO", birthErr: syscall.EIO, wantGone: true},
		{name: "other errors remain errors", birthErr: syscall.EACCES},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := exec.Command("/bin/sleep", "30")
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = child.Process.Kill()
				_, _ = child.Process.Wait()
			})
			_, live, err := testProcessIdentityWithBirth(child.Process.Pid, func(int) (string, error) {
				if err := child.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				_, _ = child.Process.Wait()
				return "", tc.birthErr
			})
			if tc.wantGone {
				if err != nil || live {
					t.Fatalf("exited process: live=%v err=%v", live, err)
				}
			} else if live || !errors.Is(err, tc.birthErr) {
				t.Fatalf("unexpected birth error handling: live=%v err=%v", live, err)
			}
		})
	}
}

func TestProcessIdentityEIOForLiveProcessRemainsError(t *testing.T) {
	_, live, err := testProcessIdentityWithBirth(os.Getpid(), func(int) (string, error) {
		return "", syscall.EIO
	})
	if live || !errors.Is(err, syscall.EIO) {
		t.Fatalf("live process EIO: live=%v err=%v", live, err)
	}
}
