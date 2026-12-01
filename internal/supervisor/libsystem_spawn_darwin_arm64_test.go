//go:build darwin && arm64

package supervisor

import (
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSpawnSuspendedVectorsUnderGC(t *testing.T) {
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = null.Close() })
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				runtime.GC()
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })

	// The shell uses only builtins. Distinct long values exercise both packed
	// buffers; the empty argument must not be confused with the NULL sentinel.
	const path = "/bin/sh"
	const script = `case "$1" in *[!a]*) exit 11;; esac
case "$MR_SPAWN_TEST" in *[!b]*) exit 12;; esac
[ "$#" -eq 2 ] && [ -z "$2" ] && [ "${#1}" -eq 4096 ] && [ "${#MR_SPAWN_TEST}" -eq 8192 ]`
	argv := []string{path, "-c", script, "mr-spawn-fixture", strings.Repeat("a", 4096), ""}
	env := []string{"HOME=" + t.TempDir(), "MR_SPAWN_TEST=" + strings.Repeat("b", 8192)}
	for range 24 {
		t.Run("spawn", func(t *testing.T) {
			pid, created, err := posixSpawnSuspended(path, argv, env, null, null, null)
			if err != nil || !created || pid <= 1 {
				t.Fatalf("spawn: pid=%d created=%t err=%v", pid, created, err)
			}
			child := &verifiedChild{pid: pid}
			t.Cleanup(child.killAndReap)
			if !awaitSuspended(pid, execSuspendTimeout) {
				t.Fatal("child did not start suspended")
			}
			if err := syscall.Kill(pid, syscall.SIGCONT); err != nil {
				t.Fatal(err)
			}
			status, err := child.waitTerminal(5 * time.Second)
			if err != nil || !status.Exited() || status.ExitStatus() != 0 {
				t.Fatalf("child did not receive the expected argv/env: status=%v err=%v", status, err)
			}
		})
	}
}
