package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The synthetic descendants have their own absolute deadline, even if the
// observer and the test runner both disappear. No fixture kills by numeric PID.
const jobFixtureLifetime = 35 * time.Second

func TestNativeJobFixture(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 || len(os.Args) != i+4 {
		return
	}
	mode, stop, root := os.Args[i+1], os.Args[i+2], os.Args[i+3]
	if mode == "child" {
		grandchild := exec.Command(os.Args[0], "-test.run=^TestNativeJobFixture$", "--", "grandchild", stop, root)
		grandchild.Env = jobFixtureEnvironment()
		if err := grandchild.Start(); err != nil {
			os.Exit(9)
		}
		if !waitForJobFixture(filepath.Join(root, "grandchild.ready"), 3*time.Second) {
			// The grandchild still has its own deadline and the same stop file.
			os.Exit(9)
		}
	}
	if mode != "child" && mode != "grandchild" && mode != "decoy" && mode != "breakaway" {
		os.Exit(9)
	}
	if err := fixtureReadyPublish(filepath.Join(root, mode+".ready"), []byte(strconv.Itoa(os.Getpid())), nil); err != nil {
		os.Exit(9)
	}
	deadline := time.Now().Add(jobFixtureLifetime)
	clean := false
	for time.Now().Before(deadline) {
		if _, err := os.Stat(stop); err == nil {
			clean = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The ready file is published before this process can exit; completion is
	// checked with a retained SYNCHRONIZE-only process handle, not this marker.
	if clean && mode != "decoy" {
		if err := os.WriteFile(filepath.Join(root, mode+".clean"), nil, 0o600); err != nil {
			os.Exit(9)
		}
	}
	if !clean && mode != "decoy" {
		os.Exit(8)
	}
	os.Exit(0)
}

func jobFixtureEnvironment() []string {
	var env []string
	for _, key := range []string{"SystemRoot", "WINDIR", "PATH", "TEMP", "TMP"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

// jobFixtureEnvBlock encodes each KEY=VALUE independently, because the pinned
// x/sys UTF16FromString rejects any string with an embedded NUL. Each entry is
// already NUL-terminated by the encoder; one extra zero yields the required
// Windows double-NUL terminator.
func jobFixtureEnvBlock(env []string) ([]uint16, error) {
	var block []uint16
	for _, entry := range env {
		encoded, err := windows.UTF16FromString(entry)
		if err != nil {
			return nil, err
		}
		block = append(block, encoded...)
	}
	return append(block, 0), nil
}

// Deterministic guard for the fixture launch boundary: the previous builder
// embedded a NUL between entries, which the pinned x/sys rejects, so the fixture
// failed at setup instead of reaching its behavioral oracle. This also proves
// the real allowlisted block ends with a double NUL.
func TestNativeJobFixtureEnvironmentBlock(t *testing.T) {
	if _, err := windows.UTF16FromString(strings.Join([]string{"A=1", "B=2"}, "\x00") + "\x00"); err == nil {
		t.Fatal("pinned x/sys accepted an embedded NUL; the builder regression control is stale")
	}
	block, err := jobFixtureEnvBlock(jobFixtureEnvironment())
	if err != nil {
		t.Fatalf("env block builder rejected an allowlisted entry: %v", err)
	}
	if len(block) < 2 || block[len(block)-1] != 0 || block[len(block)-2] != 0 {
		t.Fatalf("env block must end with a double NUL, got %d units", len(block))
	}
	got := map[string]bool{}
	for start, i := 0, 0; i < len(block); i++ {
		if block[i] != 0 {
			continue
		}
		if i > start {
			got[windows.UTF16ToString(block[start:i])] = true
		}
		start = i + 1
	}
	for _, name := range []string{"SystemRoot", "PATH"} {
		value := os.Getenv(name)
		if value == "" || !got[name+"="+value] {
			t.Fatalf("env block missing %s entry: %v", name, got)
		}
	}
}

// fixtureReadyPublish publishes a readiness report atomically: the bytes are
// written to an exclusively created temporary path in the fixture's own
// directory and then committed with a single rename. A reader that observes the
// final path therefore observes complete contents, so the supervisor's
// single-attempt ParseUint can never see the empty file os.WriteFile briefly
// exposes. beforeCommit is an optional test seam invoked after the temporary
// bytes are durable and immediately before the rename; the fixture passes nil.
func fixtureReadyPublish(path string, data []byte, beforeCommit func()) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if beforeCommit != nil {
		beforeCommit()
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

const readyPublisherJoinLimit = 5 * time.Second

// awaitReadyPublisher releases a publisher parked at its commit boundary and
// waits, with a bound, for its goroutine to exit. It reports false when the
// publisher stalled; the caller must then treat that as a failure and must not
// remove the fixture root while the publisher is still active.
func awaitReadyPublisher(release func(), completed <-chan struct{}, limit time.Duration) bool {
	release()
	select {
	case <-completed:
		return true
	case <-time.After(limit):
		return false
	}
}

// finishReadyPublisherRoot releases and joins the publisher before removing its
// owned root. The root is removed only after the goroutine has exited, so a
// fatal or timeout path can never delete the directory out from under an
// in-flight create or rename. A stalled publisher reports joined=false and the
// root is intentionally left intact rather than deleted underneath it.
func finishReadyPublisherRoot(root string, release func(), completed <-chan struct{}, limit time.Duration) (joined bool, err error) {
	if !awaitReadyPublisher(release, completed, limit) {
		return false, nil
	}
	if err := os.RemoveAll(root); err != nil {
		return true, err
	}
	return true, nil
}

// The fixture publishes child/grandchild readiness as a PID file that both the
// test observer and the supervisor parse in a single attempt. This boundary
// test pins the atomic commit: after the temporary bytes are complete but
// before the rename the final path must be absent, and after the commit the
// PID must be exact with no temporary path left behind. Cleanup joins the
// publisher goroutine before removing the root.
func TestNativeJobReadyPublicationBoundary(t *testing.T) {
	// Not t.TempDir: its unconditional removal could race the publisher. This
	// root is removed only after the joined publisher has exited.
	root, err := os.MkdirTemp("", "job-ready-boundary-")
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(root, "child.ready")
	const pid = 424242

	tempWritten := make(chan struct{})
	release := make(chan struct{})
	published := make(chan error, 1)
	completed := make(chan struct{})
	// A t.Fatal while the publisher is parked at the barrier must not strand the
	// goroutine or the root removal, so releasing is idempotent and cleanup
	// unblocks and joins with a bound before removing anything.
	releaseOnce := sync.Once{}
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer func() {
		joined, err := finishReadyPublisherRoot(root, unblock, completed, readyPublisherJoinLimit)
		if err != nil {
			t.Errorf("remove boundary root: %v", err)
		}
		if !joined {
			t.Errorf("publisher did not exit within %s; left %s intact", readyPublisherJoinLimit, root)
		}
	}()

	go func() {
		defer close(completed)
		published <- fixtureReadyPublish(ready, []byte(strconv.Itoa(pid)), func() {
			close(tempWritten)
			<-release
		})
	}()

	select {
	case <-tempWritten:
	case err := <-published:
		t.Fatalf("publisher committed without reaching the boundary seam: %v", err)
	case <-time.After(4 * time.Second):
		t.Fatal("publisher did not reach the pre-commit boundary")
	}
	if data, err := os.ReadFile(ready); err == nil {
		t.Fatalf("final ready path visible before commit with contents %q", data)
	}
	unblock()
	select {
	case err := <-published:
		if err != nil {
			t.Fatalf("atomic readiness publish failed: %v", err)
		}
	case <-time.After(readyPublisherJoinLimit):
		// Cleanup still releases and joins with its own bound, retaining the root
		// rather than deleting it under the still-active publisher.
		t.Fatal("atomic readiness publisher did not commit within bound")
	}
	data, err := os.ReadFile(ready)
	if err != nil {
		t.Fatalf("final ready path missing after commit: %v", err)
	}
	got, err := strconv.ParseUint(string(data), 10, 32)
	if err != nil || got != pid {
		t.Fatalf("published readiness not an exact PID: %q err=%v", data, err)
	}
	if leftovers, err := filepath.Glob(ready + ".tmp-*"); err != nil || len(leftovers) != 0 {
		t.Fatalf("atomic publish left temporary paths: %v err=%v", leftovers, err)
	}
}

func waitForJobFixture(path string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// Start with CreateProcess so ProcessInformation.Process is the handle returned
// by the launch itself. OpenProcess is only used for observation on descendants;
// it is NEVER used to terminate any process.
func startOwnedJobFixture(t *testing.T, exe string, args ...string) windows.Handle {
	t.Helper()
	absolute, err := filepath.Abs(exe)
	if err != nil {
		t.Fatal(err)
	}
	app, err := windows.UTF16PtrFromString(absolute)
	if err != nil {
		t.Fatal(err)
	}
	line := windows.EscapeArg(absolute)
	for _, arg := range args {
		line += " " + windows.EscapeArg(arg)
	}
	command, err := windows.UTF16PtrFromString(line)
	if err != nil {
		t.Fatal(err)
	}
	// A private synthetic child needs no user/provider credentials or config.
	environment, err := jobFixtureEnvBlock(jobFixtureEnvironment())
	if err != nil {
		t.Fatal(err)
	}
	var info windows.ProcessInformation
	startup := windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{}))}
	if err := windows.CreateProcess(app, command, nil, nil, false, windows.CREATE_UNICODE_ENVIRONMENT,
		&environment[0], nil, &startup, &info); err != nil {
		t.Fatalf("create test-owned fixture: %v", err)
	}
	windows.CloseHandle(info.Thread)
	return info.Process
}

// These PIDs come only from private, newly written readiness files. The handle
// has wait/query access ONLY: a PID here cannot authorize termination.
func observeOwnedJobFixture(t *testing.T, root, name string) windows.Handle {
	t.Helper()
	path := filepath.Join(root, name+".ready")
	if !waitForJobFixture(path, 4*time.Second) {
		t.Fatalf("%s fixture not ready", name)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.ParseUint(string(data), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		t.Fatalf("%s fixture exited before observation: %v", name, err)
	}
	return h
}

func jobFixtureAlive(t *testing.T, h windows.Handle) bool {
	t.Helper()
	result, err := windows.WaitForSingleObject(h, 0)
	if err != nil || (result != uint32(windows.WAIT_TIMEOUT) && result != windows.WAIT_OBJECT_0) {
		t.Fatalf("test fixture wait failed: %d %v", result, err)
	}
	return result == uint32(windows.WAIT_TIMEOUT)
}

func awaitJobFixture(h windows.Handle, timeout time.Duration) bool {
	result, err := windows.WaitForSingleObject(h, uint32(timeout.Milliseconds()))
	return err == nil && result == windows.WAIT_OBJECT_0
}

// The supervisor terminates its original CreateProcess worker handle while
// both descendants are alive, then must clear the private Job.
func TestNativeJobPartialObserverDeath(t *testing.T) {
	root := filepath.Join(t.TempDir(), "job 测试")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	stop := filepath.Join(root, "owned.stop")
	decoyStop := filepath.Join(root, "decoy.stop")
	var supervisor, child, grandchild, decoy windows.Handle
	// Register before any launch. Even t.Fatal during readiness triggers a stop
	// for every synthetic descendant, whose own deadline is the second backstop.
	t.Cleanup(func() {
		if err := os.WriteFile(stop, nil, 0o600); err != nil {
			t.Errorf("synthetic stop signal: %v", err)
		}
		if err := os.WriteFile(decoyStop, nil, 0o600); err != nil {
			t.Errorf("decoy stop signal: %v", err)
		}
		if err := os.WriteFile(filepath.Join(root, "kill-worker.stop"), nil, 0o600); err != nil {
			t.Errorf("supervisor stop signal: %v", err)
		}
		if supervisor != 0 && !awaitJobFixture(supervisor, time.Second) {
			// This is exclusively the handle returned by our CreateProcess.
			if err := windows.TerminateProcess(supervisor, 7); err != nil {
				t.Errorf("stop owned supervisor: %v", err)
			}
		}
		for _, fixture := range []struct {
			name string
			h    windows.Handle
		}{{"child", child}, {"grandchild", grandchild}, {"decoy", decoy}, {"supervisor", supervisor}} {
			if fixture.h == 0 {
				continue
			}
			if !awaitJobFixture(fixture.h, jobFixtureLifetime+5*time.Second) {
				t.Errorf("test-owned %s did not terminate by isolated stop/self-timeout", fixture.name)
			}
			windows.CloseHandle(fixture.h)
		}
		// When readiness fails before we obtain a descendant handle, the
		// stop and self-timeout still run; don't remove its root prematurely.
		if supervisor != 0 && (child == 0 || grandchild == 0) {
			time.Sleep(jobFixtureLifetime + time.Second)
		}
	})
	observerExe := filepath.Join(root, "observer.exe")
	if out, err := exec.Command("go", "build", "-o", observerExe, ".").CombinedOutput(); err != nil {
		t.Fatalf("build observer: %v: %s", err, out)
	}
	// Test-only mode uses the supervisor's original worker handle, not a PID.
	supervisor = startOwnedJobFixture(t, observerExe, "--h4-test-kill-worker", root, "core", stop, os.Args[0],
		"-test.run=^TestNativeJobFixture$", "--", "child", stop, root)
	child = observeOwnedJobFixture(t, root, "child")
	grandchild = observeOwnedJobFixture(t, root, "grandchild")
	if !waitForJobFixture(filepath.Join(root, "worker.assigned"), 4*time.Second) {
		t.Fatal("worker Job assignment not confirmed")
	}
	if !waitForJobFixture(filepath.Join(root, "members.verified"), 4*time.Second) {
		t.Fatal("native Job query did not confirm child and grandchild membership")
	}
	decoy = startOwnedJobFixture(t, os.Args[0], "-test.run=^TestNativeJobFixture$", "--", "decoy", decoyStop, root)
	if !waitForJobFixture(filepath.Join(root, "decoy.ready"), 4*time.Second) {
		t.Fatal("decoy fixture not ready")
	}
	for name, h := range map[string]windows.Handle{"child": child, "grandchild": grandchild, "decoy": decoy} {
		if !jobFixtureAlive(t, h) {
			t.Fatalf("%s exited before supervisor termination", name)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "kill-worker.stop"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !waitForJobFixture(filepath.Join(root, "worker.terminated-by-handle"), 4*time.Second) {
		t.Fatal("no proof worker exited after termination via launch-owned handle")
	}
	// The observer (worker) is gone, but its descendants are still running.
	// Release the supervisor's test-only barrier only after both observations.
	for _, h := range []windows.Handle{child, grandchild} {
		if !jobFixtureAlive(t, h) {
			t.Fatal("descendant died before Job cleanup after observer exit")
		}
	}
	if err := os.WriteFile(filepath.Join(root, "observer-gone.observed"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !awaitJobFixture(supervisor, 8*time.Second) {
		t.Fatal("supervisor did not finish observer-death cleanup")
	}
	var exit uint32
	if err := windows.GetExitCodeProcess(supervisor, &exit); err != nil || exit == 0 {
		t.Fatalf("partial observer death must fail: exit=%d err=%v", exit, err)
	}
	t.Run("UnrelatedDecoySurvives", func(t *testing.T) {
		if !jobFixtureAlive(t, decoy) {
			t.Error("unrelated decoy was terminated")
		}
	})
	t.Run("ChildAndGrandchildExit", func(t *testing.T) {
		for _, fixture := range []struct {
			name string
			h    windows.Handle
		}{{"child", child}, {"grandchild", grandchild}} {
			if !awaitJobFixture(fixture.h, 2*time.Second) {
				t.Errorf("%s survived observer death: Job cleanup missing", fixture.name)
			}
		}
	})
}

// Closing the only Job handle by terminating the launch-owned supervisor
// must end its already-assigned worker's entire descendant tree, not decoys.
func TestNativeJobExternalSupervisorDeath(t *testing.T) {
	for _, mode := range []string{"kill-on-close", "no-kill-on-close"} {
		t.Run(mode, func(t *testing.T) { testNativeJobExternalSupervisorDeath(t, mode) })
	}
}

func testNativeJobExternalSupervisorDeath(t *testing.T, mode string) {
	root := filepath.Join(t.TempDir(), "external 测试")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	stop, decoyStop := filepath.Join(root, "owned.stop"), filepath.Join(root, "decoy.stop")
	var supervisor, child, grandchild, decoy windows.Handle
	t.Cleanup(func() {
		for _, path := range []string{stop, decoyStop, filepath.Join(root, "kill-worker.stop")} {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Errorf("fixture cleanup signal: %v", err)
			}
		}
		if supervisor != 0 && !awaitJobFixture(supervisor, 0) {
			if err := windows.TerminateProcess(supervisor, 7); err != nil {
				t.Errorf("stop launch-owned supervisor: %v", err)
			}
		}
		for _, fixture := range []struct {
			name string
			h    windows.Handle
		}{{"supervisor", supervisor}, {"child", child}, {"grandchild", grandchild}, {"decoy", decoy}} {
			if fixture.h != 0 {
				if !awaitJobFixture(fixture.h, jobFixtureLifetime+5*time.Second) {
					t.Errorf("fixture %s survived cleanup", fixture.name)
				}
				windows.CloseHandle(fixture.h)
			}
		}
		if supervisor != 0 && (child == 0 || grandchild == 0) {
			time.Sleep(jobFixtureLifetime + time.Second)
		}
	})
	exe := filepath.Join(root, "observer.exe")
	if out, err := exec.Command("go", "build", "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("build observer: %v: %s", err, out)
	}
	args := []string{"--h4-test-kill-worker", root, "core", stop, os.Args[0],
		"-test.run=^TestNativeJobFixture$", "--", "child", stop, root}
	if mode == "no-kill-on-close" {
		args = append([]string{"--h4-test-no-kill-on-close", root}, args[2:]...)
	}
	supervisor = startOwnedJobFixture(t, exe, args...)
	child = observeOwnedJobFixture(t, root, "child")
	grandchild = observeOwnedJobFixture(t, root, "grandchild")
	if !waitForJobFixture(filepath.Join(root, "worker.assigned"), 4*time.Second) {
		t.Fatal("private Job assignment not confirmed")
	}
	if !waitForJobFixture(filepath.Join(root, "members.verified"), 4*time.Second) {
		t.Fatal("native Job query did not confirm child and grandchild membership")
	}
	if mode == "no-kill-on-close" && !waitForJobFixture(filepath.Join(root, "limit.disabled"), time.Second) {
		t.Fatal("synthetic negative control did not confirm disabled limit")
	}
	decoy = startOwnedJobFixture(t, os.Args[0], "-test.run=^TestNativeJobFixture$", "--", "decoy", decoyStop, root)
	if !waitForJobFixture(filepath.Join(root, "decoy.ready"), 4*time.Second) {
		t.Fatal("decoy fixture not ready")
	}
	for _, h := range []windows.Handle{supervisor, child, grandchild, decoy} {
		if !jobFixtureAlive(t, h) {
			t.Fatal("fixture exited before supervisor termination")
		}
	}
	if err := windows.TerminateProcess(supervisor, 7); err != nil {
		t.Fatalf("terminate launch-owned supervisor: %v", err)
	}
	if !awaitJobFixture(supervisor, 3*time.Second) {
		t.Fatal("supervisor did not terminate")
	}
	for _, fixture := range []struct {
		name string
		h    windows.Handle
	}{{"child", child}, {"grandchild", grandchild}} {
		if mode == "no-kill-on-close" {
			if !jobFixtureAlive(t, fixture.h) {
				t.Errorf("%s died despite synthetic kill-on-close being disabled", fixture.name)
			}
		} else if !awaitJobFixture(fixture.h, 3*time.Second) {
			t.Errorf("%s survived last private Job handle closing", fixture.name)
		}
	}
	if !jobFixtureAlive(t, decoy) {
		t.Error("unrelated decoy died on supervisor termination")
	}
}

// The watchdog must terminate a hung synthetic tree, not merely return a
// failure while descendants continue running or reach their self-deadline.
func TestNativeJobHungWatchdog(t *testing.T) {
	root := filepath.Join(t.TempDir(), "hung 测试")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	stop, decoyStop := filepath.Join(root, "owned.stop"), filepath.Join(root, "decoy.stop")
	var supervisor, child, grandchild, decoy windows.Handle
	defer cleanupJobFixtures(t, root, stop, decoyStop, &supervisor, &child, &grandchild, &decoy)
	exe := buildJobObserver(t, root)
	supervisor = startOwnedJobFixture(t, exe, "--h4-test-job", root, "watchdog", "--h4-test-native-worker", root, os.Args[0])
	child = observeOwnedJobFixture(t, root, "child")
	grandchild = observeOwnedJobFixture(t, root, "grandchild")
	if !waitForJobFixture(filepath.Join(root, "members.verified"), 4*time.Second) {
		t.Fatal("private Job membership not confirmed")
	}
	decoy = startOwnedJobFixture(t, os.Args[0], "-test.run=^TestNativeJobFixture$", "--", "decoy", decoyStop, root)
	if !waitForJobFixture(filepath.Join(root, "decoy.ready"), 4*time.Second) {
		t.Fatal("decoy not ready")
	}
	for _, h := range []windows.Handle{child, grandchild, decoy} {
		if !jobFixtureAlive(t, h) {
			t.Fatal("fixture exited before watchdog deadline")
		}
	}
	if !awaitJobFixture(supervisor, 24*time.Second) {
		t.Fatal("watchdog did not bound supervisor exit")
	}
	var exit uint32
	if err := windows.GetExitCodeProcess(supervisor, &exit); err != nil || exit == 0 {
		t.Fatalf("watchdog exit not nonzero: %d %v", exit, err)
	}
	if _, err := os.Stat(filepath.Join(root, "watchdog.job.terminated")); err != nil {
		t.Error("watchdog did not prove TerminateJobObject plus zero active members")
	}
	for _, h := range []windows.Handle{child, grandchild} {
		if !awaitJobFixture(h, 2*time.Second) {
			t.Error("watchdog left Job descendant alive")
		}
	}
	if !jobFixtureAlive(t, decoy) {
		t.Error("watchdog killed unrelated decoy")
	}
}

func TestNativeJobNormalCloseAndBreakaway(t *testing.T) {
	for _, mode := range []string{"normal", "breakaway"} {
		t.Run(mode, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "normal 测试")
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			stop, decoyStop := filepath.Join(root, "owned.stop"), filepath.Join(root, "decoy.stop")
			var supervisor, child, grandchild, decoy, attempted windows.Handle
			defer func() {
				if err := os.WriteFile(stop, nil, 0o600); err != nil {
					t.Errorf("stop attempted child: %v", err)
				}
				if attempted == 0 && mode == "breakaway" && waitForJobFixture(filepath.Join(root, "breakaway.ready"), 4*time.Second) {
					data, err := os.ReadFile(filepath.Join(root, "breakaway.ready"))
					if err == nil {
						var id uint64
						id, err = strconv.ParseUint(string(data), 10, 32)
						if err == nil {
							attempted, err = windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(id))
						}
					}
					if err != nil {
						t.Errorf("breakaway wait-only observation: %v", err)
					}
				}
				if attempted != 0 {
					if !awaitJobFixture(attempted, jobFixtureLifetime+5*time.Second) {
						t.Error("attempted breakaway survived stop/self-deadline")
					}
					windows.CloseHandle(attempted)
				} else if mode == "breakaway" && supervisor != 0 {
					// A failed/late launch must not outlive TempDir if readiness was lost.
					time.Sleep(jobFixtureLifetime + time.Second)
				}
			}()
			defer cleanupJobFixtures(t, root, stop, decoyStop, &supervisor, &child, &grandchild, &decoy)
			exe := buildJobObserver(t, root)
			workerArgs := []string{"--h4-test-native-worker", root, os.Args[0]}
			if mode == "breakaway" {
				workerArgs[0] = "--h4-test-breakaway-worker"
			}
			supervisor = startOwnedJobFixture(t, exe, append([]string{"--h4-test-job", root, mode}, workerArgs...)...)
			child = observeOwnedJobFixture(t, root, "child")
			grandchild = observeOwnedJobFixture(t, root, "grandchild")
			if !waitForJobFixture(filepath.Join(root, "members.verified"), 4*time.Second) {
				t.Fatal("private Job membership missing")
			}
			if mode == "breakaway" {
				if !waitForJobFixture(filepath.Join(root, "breakaway.checked"), 4*time.Second) {
					t.Fatal("breakaway attempt unproven")
				}
				if _, err := os.Stat(filepath.Join(root, "breakaway.ready")); err == nil {
					attempted = observeOwnedJobFixture(t, root, "breakaway")
					if !waitForJobFixture(filepath.Join(root, "breakaway.contained"), time.Second) {
						t.Error("created breakaway process escaped private Job")
					}
				} else if _, err := os.Stat(filepath.Join(root, "breakaway.denied")); err != nil {
					t.Error("breakaway neither denied nor privately contained")
				}
			}
			decoy = startOwnedJobFixture(t, os.Args[0], "-test.run=^TestNativeJobFixture$", "--", "decoy", decoyStop, root)
			if !waitForJobFixture(filepath.Join(root, "decoy.ready"), 4*time.Second) {
				t.Fatal("decoy not ready")
			}
			for _, h := range []windows.Handle{child, grandchild, decoy} {
				if !jobFixtureAlive(t, h) {
					t.Fatal("fixture exited before cooperative shutdown")
				}
			}
			if err := os.WriteFile(stop, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"child", "grandchild"} {
				if !waitForJobFixture(filepath.Join(root, name+".clean"), 4*time.Second) {
					t.Errorf("%s did not exit cooperatively", name)
				}
			}
			if !awaitJobFixture(supervisor, 9*time.Second) {
				t.Fatal("normal supervisor did not exit")
			}
			var exit uint32
			if err := windows.GetExitCodeProcess(supervisor, &exit); err != nil || exit != 0 {
				t.Errorf("normal supervisor exit: %d %v", exit, err)
			}
			if _, err := os.Stat(filepath.Join(root, "job.empty")); err != nil {
				t.Error("supervisor did not query zero active Job processes before close")
			}
			for _, h := range []windows.Handle{child, grandchild} {
				if !awaitJobFixture(h, time.Second) {
					t.Error("owned descendant remained active after last Job handle closed")
				}
				var code uint32
				if err := windows.GetExitCodeProcess(h, &code); err != nil || code != 0 {
					t.Errorf("normal descendant did not exit zero: %d %v", code, err)
				}
			}
			if attempted != 0 {
				var code uint32
				if !awaitJobFixture(attempted, time.Second) {
					t.Error("contained breakaway descendant remained active")
				}
				if err := windows.GetExitCodeProcess(attempted, &code); err != nil || code != 0 {
					t.Errorf("contained breakaway descendant did not exit zero: %d %v", code, err)
				}
			}
			if !jobFixtureAlive(t, decoy) {
				t.Error("unrelated decoy died on normal close")
			}
		})
	}
}

func buildJobObserver(t *testing.T, root string) string {
	t.Helper()
	exe := filepath.Join(root, "observer.exe")
	if out, err := exec.Command("go", "build", "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("build observer: %v: %s", err, out)
	}
	return exe
}

// Each stall is inside supervise: before Job creation, or after finalization
// has won ownership but before the final handle closes. Neither may rely on
// the Job watchdog claiming ownership to bound process exit.
func TestNativeJobAbsoluteBackstop(t *testing.T) {
	for _, mode := range []string{"setup-hang", "finalize-hang"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			exe := buildJobObserver(t, root)
			h := startOwnedJobFixture(t, exe, "--h4-test-job", root, mode, "invalid", "synthetic")
			t.Cleanup(func() {
				if !awaitJobFixture(h, 0) {
					if err := windows.TerminateProcess(h, jobFailureCode); err != nil {
						t.Errorf("terminate launch-owned stalled supervisor: %v", err)
					}
				}
				if !awaitJobFixture(h, 3*time.Second) {
					t.Error("stalled supervisor survived teardown")
				}
				windows.CloseHandle(h)
			})
			marker := "setup.entered"
			if mode == "finalize-hang" {
				marker = "finalizer.entered"
			}
			if !waitForJobFixture(filepath.Join(root, marker), 4*time.Second) {
				t.Fatal("supervisor did not enter the intended stall")
			}
			if !awaitJobFixture(h, 8*time.Second) {
				t.Fatal("absolute backstop did not bound stalled supervisor")
			}
			var code uint32
			if err := windows.GetExitCodeProcess(h, &code); err != nil || code == 0 {
				t.Fatalf("stalled supervisor must exit nonzero: %d %v", code, err)
			}
		})
	}
}

// A worker's zero exit is insufficient: the ordinary accounting path must
// reject still-live descendants before closing the kill-on-close Job handle.
func TestNativeJobZeroWorkerLiveDescendants(t *testing.T) {
	root := t.TempDir()
	stop, decoyStop := filepath.Join(root, "owned.stop"), filepath.Join(root, "decoy.stop")
	var supervisor, child, grandchild, decoy windows.Handle
	defer cleanupJobFixtures(t, root, stop, decoyStop, &supervisor, &child, &grandchild, &decoy)
	exe := buildJobObserver(t, root)
	supervisor = startOwnedJobFixture(t, exe, "--h4-test-job", root, "zero-live", "--h4-test-zero-live-worker", root, os.Args[0])
	child = observeOwnedJobFixture(t, root, "child")
	grandchild = observeOwnedJobFixture(t, root, "grandchild")
	if !waitForJobFixture(filepath.Join(root, "members.verified"), 4*time.Second) {
		t.Fatal("descendant membership unproven")
	}
	if err := os.WriteFile(filepath.Join(root, "worker.exit"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !waitForJobFixture(filepath.Join(root, "worker.zero"), 4*time.Second) {
		t.Fatal("worker zero exit unproven")
	}
	for _, h := range []windows.Handle{child, grandchild} {
		if !jobFixtureAlive(t, h) {
			t.Fatal("descendant was not live after worker zero exit")
		}
	}
	if !awaitJobFixture(supervisor, 12*time.Second) {
		t.Fatal("ordinary nonempty Job rejection did not finish")
	}
	var code uint32
	if err := windows.GetExitCodeProcess(supervisor, &code); err != nil || code == 0 {
		t.Fatalf("zero worker with live descendants must fail: %d %v", code, err)
	}
	for _, h := range []windows.Handle{child, grandchild} {
		if !awaitJobFixture(h, time.Second) {
			t.Error("abnormal Job cleanup left a descendant live")
		}
	}
}

func TestNativeJobAssignmentBeforeResume(t *testing.T) {
	root := t.TempDir()
	stop, decoyStop := filepath.Join(root, "owned.stop"), filepath.Join(root, "decoy.stop")
	var supervisor, child, grandchild, decoy windows.Handle
	defer cleanupJobFixtures(t, root, stop, decoyStop, &supervisor, &child, &grandchild, &decoy)
	exe := buildJobObserver(t, root)
	supervisor = startOwnedJobFixture(t, exe, "--h4-test-job", root, "assign-barrier", "--h4-test-native-worker", root, os.Args[0])
	if !waitForJobFixture(filepath.Join(root, "worker.assigned-suspended"), 4*time.Second) {
		t.Fatal("private Job membership not verified before resume barrier")
	}
	if waitForJobFixture(filepath.Join(root, "worker.started"), 250*time.Millisecond) {
		t.Fatal("worker executed while assignment/resume barrier was held")
	}
	if err := os.WriteFile(filepath.Join(root, "worker.resume"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	child = observeOwnedJobFixture(t, root, "child")
	grandchild = observeOwnedJobFixture(t, root, "grandchild")
	if !waitForJobFixture(filepath.Join(root, "members.verified"), 4*time.Second) {
		t.Fatal("resumed descendants not members of the private Job")
	}
	if err := os.WriteFile(stop, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !awaitJobFixture(supervisor, 9*time.Second) {
		t.Fatal("resumed supervisor failed to finish")
	}
	var code uint32
	if err := windows.GetExitCodeProcess(supervisor, &code); err != nil || code != 0 {
		t.Fatalf("resumed supervisor exit: %d %v", code, err)
	}
}

func cleanupJobFixtures(t *testing.T, root, stop, decoyStop string, supervisor, child, grandchild, decoy *windows.Handle) {
	t.Helper()
	for _, path := range []string{stop, decoyStop, filepath.Join(root, "kill-worker.stop"), filepath.Join(root, "observer-gone.observed")} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Errorf("fixture stop: %v", err)
		}
	}
	if *supervisor != 0 && !awaitJobFixture(*supervisor, 0) {
		if err := windows.TerminateProcess(*supervisor, jobFailureCode); err != nil {
			t.Errorf("terminate launch-owned supervisor: %v", err)
		}
	}
	for _, fixture := range []struct {
		name string
		h    windows.Handle
	}{{"supervisor", *supervisor}, {"child", *child}, {"grandchild", *grandchild}, {"decoy", *decoy}} {
		if fixture.h != 0 {
			if !awaitJobFixture(fixture.h, jobFixtureLifetime+5*time.Second) {
				t.Errorf("%s survived stop/self-deadline", fixture.name)
			}
			windows.CloseHandle(fixture.h)
		}
	}
	if *supervisor != 0 && (*child == 0 || *grandchild == 0) {
		time.Sleep(jobFixtureLifetime + time.Second)
	}
}
