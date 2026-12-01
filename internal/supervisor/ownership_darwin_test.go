//go:build darwin

package supervisor

import (
	"fmt"
	"golang.org/x/sys/unix"
)

func init() {
	testCollectRuntimeCreations = collectTestRuntimeCreations
	testExitPlaceholderProof = testPlaceholderExitProofHook
	testHostRuntimeRoot = func(host *ProcessHost) string {
		host.mu.Lock()
		observer := host.testObservation
		host.mu.Unlock()
		if observer == nil {
			return ""
		}
		return observer.root
	}
	testEnableRuntimeObserver = enableTestRuntimeObservation
	testBirthStamp = func(pid int) (string, error) {
		info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%d.%06d", info.Proc.P_starttime.Sec, info.Proc.P_starttime.Usec), nil
	}
}
