package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// Includes pre-stop caller work, Core's 120s observation and 30s shutdown;
	// the PowerShell caller must separately extend its outer wait to match.
	supervisorDeadline  = 300 * time.Second
	jobCleanupLimit     = 7 * time.Second
	supervisorExitGrace = 16 * time.Second
	jobFailureCode      = 7
)

func armSupervisorBackstop(args []string) func() {
	limit := supervisorDeadline + supervisorExitGrace
	if len(args) >= 3 && args[0] == "--h4-test-job" &&
		(args[2] == "setup-hang" || args[2] == "finalize-hang") {
		limit = 5 * time.Second
	}
	timer := time.NewTimer(limit)
	finished := make(chan struct{})
	go watchSupervisorBackstop(timer.C, finished, func() { os.Exit(1) })
	return func() { close(finished); timer.Stop() }
}

func watchSupervisor(state *supervisorLifecycle, job, worker windows.Handle, deadline <-chan time.Time, testRoot string) {
	<-deadline
	if !state.expire() {
		return
	}
	// A native termination or Job query can itself block. An independent timer
	// bounds the evidence attempt; OS process exit, not a second CloseHandle,
	// closes the one private Job handle even if that attempt cannot finish.
	cleaned := make(chan struct{})
	go func() {
		err := windows.TerminateJobObject(job, jobFailureCode)
		workerStopped := waitProcess(worker, jobCleanupLimit)
		jobEmpty := waitJobEmpty(job, jobCleanupLimit)
		if testRoot != "" && err == nil && workerStopped && jobEmpty {
			fixtureMarker(testRoot, "watchdog.job.terminated")
		}
		close(cleaned)
	}()
	select {
	case <-cleaned:
	case <-time.After(14 * time.Second):
	}
	printed := make(chan struct{})
	go func() {
		os.Stderr.WriteString("supervisor watchdog expired\n")
		close(printed)
	}()
	select {
	case <-printed:
	case <-time.After(time.Second):
	}
	os.Exit(1)
}

// Win32 JOBOBJECT_BASIC_ACCOUNTING_INFORMATION (4 LARGE_INTEGERs, 4 DWORDs).
type jobAccounting struct {
	TotalUserTime, TotalKernelTime, ThisPeriodTotalUserTime, ThisPeriodTotalKernelTime int64
	TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses     uint32
}

func activeJobProcesses(job windows.Handle) (uint32, error) {
	var info jobAccounting
	var returned uint32
	if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), &returned); err != nil || returned != uint32(unsafe.Sizeof(info)) {
		return 0, errors.New("supervisor Job accounting failed")
	}
	return info.ActiveProcesses, nil
}

func waitJobEmpty(job windows.Handle, limit time.Duration) bool {
	until := time.Now().Add(limit)
	for {
		count, err := activeJobProcesses(job)
		if err == nil && count == 0 {
			return true
		}
		if time.Now().After(until) {
			return false
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func waitProcess(process windows.Handle, limit time.Duration) bool {
	result, err := windows.WaitForSingleObject(process, uint32(limit.Milliseconds()))
	return err == nil && result == windows.WAIT_OBJECT_0
}

func inPrivateJob(process, job windows.Handle) bool {
	var inJob int32
	r, _, _ := kernel.NewProc("IsProcessInJob").Call(uintptr(process), uintptr(job), uintptr(unsafe.Pointer(&inJob)))
	return r != 0 && inJob != 0
}

// Synthetic fixture only: query the private Job itself rather than opening
// any PID for termination (or trusting inherited outer-Job membership).
func fixtureMembersInJob(job windows.Handle, root string, names ...string) bool {
	ids := make([]uintptr, len(names))
	for i, name := range names {
		path := filepath.Join(root, name+".ready")
		until := time.Now().Add(4 * time.Second)
		for {
			data, err := os.ReadFile(path)
			if err == nil {
				id, err := strconv.ParseUint(string(data), 10, 32)
				if err != nil {
					return false
				}
				ids[i] = uintptr(id)
				break
			}
			if time.Now().After(until) {
				return false
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	var members struct {
		Assigned, Count uint32
		IDs             [64]uintptr
	}
	var returned uint32
	if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList,
		uintptr(unsafe.Pointer(&members)), uint32(unsafe.Sizeof(members)), &returned); err != nil ||
		members.Count > uint32(len(members.IDs)) || returned < 8+members.Count*uint32(unsafe.Sizeof(uintptr(0))) {
		return false
	}
	for _, id := range ids {
		found := false
		for _, member := range members.IDs[:members.Count] {
			found = found || member == id
		}
		if !found {
			return false
		}
	}
	return true
}

func fixtureMarker(root, name string) error {
	return os.WriteFile(filepath.Join(root, name), nil, 0o600)
}

func fixtureReady(root, name string, limit time.Duration) bool {
	until := time.Now().Add(limit)
	for time.Now().Before(until) {
		if _, err := os.Stat(filepath.Join(root, name)); err == nil {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// Internal synthetic worker only. The normal and breakaway branches launch
// the test binary, never product code or a user-configured executable.
func runJobFixtureWorker(args []string) error {
	if len(args) != 3 {
		return errors.New("supervisor fixture worker arguments missing")
	}
	root, exe := args[1], args[2]
	if err := fixtureMarker(root, "worker.started"); err != nil {
		return errors.New("supervisor fixture start marker failed")
	}
	stop := filepath.Join(root, "owned.stop")
	var env []string
	for _, key := range []string{"SystemRoot", "WINDIR", "PATH", "TEMP", "TMP"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	if args[0] == "--h4-test-breakaway-worker" {
		attempt := exec.Command(exe, "-test.run=^TestNativeJobFixture$", "--", "breakaway", stop, root)
		attempt.Env = env
		attempt.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_BREAKAWAY_FROM_JOB}
		if err := attempt.Start(); err != nil {
			if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				return errors.New("supervisor fixture breakaway attempt failed")
			}
			if err := fixtureMarker(root, "breakaway.denied"); err != nil {
				return errors.New("supervisor fixture breakaway denial marker failed")
			}
		} else {
			attempt.Process.Release() // no termination right retained by worker
			if !fixtureReady(root, "breakaway.ready", 4*time.Second) {
				return errors.New("supervisor fixture breakaway readiness missing")
			}
		}
		if err := fixtureMarker(root, "breakaway.checked"); err != nil {
			return errors.New("supervisor fixture breakaway attempt marker failed")
		}
	}
	child := exec.Command(exe, "-test.run=^TestNativeJobFixture$", "--", "child", stop, root)
	child.Env = env
	if args[0] == "--h4-test-zero-live-worker" {
		if err := child.Start(); err != nil {
			return errors.New("supervisor fixture child launch failed")
		}
		defer child.Process.Release() // descendants remain owned by the private Job
		if !fixtureReady(root, "worker.exit", jobFixtureLifetimeForSupervisor) {
			return errors.New("supervisor fixture worker exit signal missing")
		}
		return nil
	}
	if err := child.Run(); err != nil {
		return errors.New("supervisor fixture child exited nonzero")
	}
	return nil
}

func supervisorEnv() ([]uint16, error) {
	var block []uint16
	for _, key := range []string{"SystemRoot", "WINDIR", "PATH", "TEMP", "TMP"} {
		if value, ok := os.LookupEnv(key); ok {
			entry, err := windows.UTF16FromString(key + "=" + value)
			if err != nil {
				return nil, errors.New("supervisor environment failed")
			}
			block = append(block, entry...)
		}
	}
	// Windows requires two trailing NULs, including for an empty environment.
	if len(block) == 0 {
		block = append(block, 0)
	}
	return append(block, 0), nil
}

// The only inheritable handles are duplicates of available stdio. The Job,
// primary thread and process handles are never inherited by the worker.
func workerStartup() (windows.StartupInfoEx, *windows.ProcThreadAttributeListContainer, []windows.Handle, error) {
	var startup windows.StartupInfoEx
	startup.Cb = uint32(unsafe.Sizeof(startup))
	var handles []windows.Handle
	for _, slot := range []struct {
		id  uint32
		out *windows.Handle
	}{
		{windows.STD_INPUT_HANDLE, &startup.StdInput},
		{windows.STD_OUTPUT_HANDLE, &startup.StdOutput},
		{windows.STD_ERROR_HANDLE, &startup.StdErr},
	} {
		original, err := windows.GetStdHandle(slot.id)
		if err != nil || original == 0 || original == windows.InvalidHandle {
			continue
		}
		var dup windows.Handle
		if err := windows.DuplicateHandle(windows.CurrentProcess(), original, windows.CurrentProcess(),
			&dup, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
			for _, h := range handles {
				windows.CloseHandle(h)
			}
			return startup, nil, nil, errors.New("supervisor stdio duplication failed")
		}
		*slot.out = dup
		handles = append(handles, dup)
	}
	if len(handles) == 0 {
		return startup, nil, handles, nil
	}
	attrs, err := windows.NewProcThreadAttributeList(1)
	if err == nil {
		err = attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]),
			uintptr(len(handles))*unsafe.Sizeof(handles[0]))
	}
	if err != nil {
		if attrs != nil {
			attrs.Delete()
		}
		for _, h := range handles {
			windows.CloseHandle(h)
		}
		return startup, nil, nil, errors.New("supervisor stdio allowlist failed")
	}
	startup.Flags = windows.STARTF_USESTDHANDLES
	startup.ProcThreadAttributeList = attrs.List()
	return startup, attrs, handles, nil
}

func supervise(args []string) (failure error) {
	// Register first so this is the LAST defer: setup and every final close are
	// bounded even before assignment or after Finalized excludes the Job watchdog.
	finishBackstop := armSupervisorBackstop(args)
	defer finishBackstop()
	// Internal synthetic fixture: the supervisor itself retains the original
	// process handle; the test never reopens a PID to terminate the worker.
	testRoot, testMode := "", ""
	if len(args) >= 2 && args[0] == "--h4-test-kill-worker" {
		testRoot, testMode, args = args[1], "kill-worker", args[2:]
	} else if len(args) >= 2 && args[0] == "--h4-test-no-kill-on-close" {
		testRoot, testMode, args = args[1], "no-kill-on-close", args[2:]
	} else if len(args) >= 3 && args[0] == "--h4-test-job" {
		testRoot, testMode, args = args[1], args[2], args[3:]
		if testMode != "normal" && testMode != "watchdog" && testMode != "breakaway" &&
			testMode != "setup-hang" && testMode != "finalize-hang" && testMode != "zero-live" && testMode != "assign-barrier" {
			return errors.New("supervisor fixture mode invalid")
		}
	}
	if len(args) < 2 {
		return errors.New("supervisor arguments missing")
	}
	if testMode == "setup-hang" {
		if err := fixtureMarker(testRoot, "setup.entered"); err != nil {
			return errors.New("supervisor fixture setup marker failed")
		}
		select {} // synthetic blocked setup; no Job or worker handle exists yet
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return errors.New("supervisor Job creation failed")
	}
	var info windows.ProcessInformation
	var lifecycle supervisorLifecycle
	assigned := false
	defer func() {
		if failure != nil && info.Process != 0 {
			if !assigned {
				// Assign failed: this worker was never resumed. Only its
				// original process handle authorizes terminating it.
				windows.TerminateProcess(info.Process, jobFailureCode)
			} else if lifecycle.open() {
				windows.TerminateJobObject(job, jobFailureCode)
			}
			workerStopped := lifecycle.open() && waitProcess(info.Process, jobCleanupLimit)
			jobEmpty := !assigned || (lifecycle.open() && waitJobEmpty(job, jobCleanupLimit))
			if !workerStopped || !jobEmpty {
				failure = errors.Join(failure, errors.New("supervisor cleanup unproven"))
			}
		}
		if !lifecycle.finalize(func() {
			if testMode == "finalize-hang" {
				fixtureMarker(testRoot, "finalizer.entered")
				select {} // synthetic blocked final close AFTER ownership is Finalized
			}
			if info.Process != 0 {
				windows.CloseHandle(info.Process)
			}
			windows.CloseHandle(job)
		}) {
			// EXPIRED owns the exit path. No use or close of shared handles
			// after losing arbitration, and never report an ordinary success.
			<-make(chan struct{})
		}
	}()
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if testMode != "no-kill-on-close" {
		limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return errors.New("supervisor Job limit failed")
	}
	if testMode == "no-kill-on-close" {
		if err := fixtureMarker(testRoot, "limit.disabled"); err != nil {
			return errors.New("supervisor fixture limit marker failed")
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return errors.New("supervisor executable failed")
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return errors.New("supervisor executable failed")
	}
	app, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return errors.New("supervisor executable failed")
	}
	line := windows.EscapeArg(exe) + " " + windows.EscapeArg("--h4-worker")
	for _, arg := range args {
		line += " " + windows.EscapeArg(arg)
	}
	command, err := windows.UTF16PtrFromString(line)
	if err != nil {
		return errors.New("supervisor command failed")
	}
	env, err := supervisorEnv()
	if err != nil {
		return err
	}
	startup, attrs, stdio, err := workerStartup()
	if err != nil {
		return err
	}
	if attrs != nil {
		defer attrs.Delete()
	}
	defer func() {
		for _, h := range stdio {
			windows.CloseHandle(h)
		}
	}()
	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_UNICODE_ENVIRONMENT)
	if attrs != nil {
		flags |= windows.EXTENDED_STARTUPINFO_PRESENT
	} else {
		startup.Cb = uint32(unsafe.Sizeof(windows.StartupInfo{}))
	}
	if err := windows.CreateProcess(app, command, nil, nil, attrs != nil, flags, &env[0], nil,
		&startup.StartupInfo, &info); err != nil {
		return errors.New("supervisor worker creation failed")
	}
	defer func() {
		if info.Thread != 0 {
			windows.CloseHandle(info.Thread)
		}
	}()
	if err := windows.AssignProcessToJobObject(job, info.Process); err != nil {
		return errors.New("supervisor Job assignment failed")
	}
	assigned = true
	// Arm before any native membership check or ResumeThread call can block.
	deadline := supervisorDeadline
	if testMode == "watchdog" {
		deadline = 5 * time.Second
	}
	watchdog := time.NewTimer(deadline)
	watchdogRoot := ""
	if testMode == "watchdog" {
		watchdogRoot = testRoot
	}
	go watchSupervisor(&lifecycle, job, info.Process, watchdog.C, watchdogRoot)
	if !inPrivateJob(info.Process, job) {
		return errors.New("supervisor Job membership failed")
	}
	if testMode == "assign-barrier" {
		if err := fixtureMarker(testRoot, "worker.assigned-suspended"); err != nil {
			return errors.New("supervisor fixture suspended assignment marker failed")
		}
		if !fixtureReady(testRoot, "worker.resume", jobFixtureLifetimeForSupervisor) {
			return errors.New("supervisor fixture resume signal missing")
		}
	}
	prior, err := windows.ResumeThread(info.Thread)
	if err != nil || prior != 1 {
		return errors.New("supervisor worker resume failed")
	}
	windows.CloseHandle(info.Thread)
	info.Thread = 0
	if testRoot != "" && testMode != "finalize-hang" {
		if err := fixtureMarker(testRoot, "worker.assigned"); err != nil {
			return errors.New("supervisor fixture assignment marker failed")
		}
		if !fixtureMembersInJob(job, testRoot, "child", "grandchild") {
			return errors.New("supervisor fixture Job membership failed")
		}
		if err := fixtureMarker(testRoot, "members.verified"); err != nil {
			return errors.New("supervisor fixture membership marker failed")
		}
		if testMode == "breakaway" {
			if !fixtureReady(testRoot, "breakaway.checked", 4*time.Second) {
				return errors.New("supervisor fixture breakaway attempt missing")
			}
			if _, err := os.Stat(filepath.Join(testRoot, "breakaway.denied")); err != nil {
				if !fixtureMembersInJob(job, testRoot, "breakaway") {
					return errors.New("supervisor fixture breakaway escaped private Job")
				}
				if err := fixtureMarker(testRoot, "breakaway.contained"); err != nil {
					return errors.New("supervisor fixture containment marker failed")
				}
			}
		}
		if testMode == "kill-worker" || testMode == "no-kill-on-close" {
			until := time.Now().Add(jobFixtureLifetimeForSupervisor)
			for time.Now().Before(until) {
				if _, err := os.Stat(filepath.Join(testRoot, "kill-worker.stop")); err == nil {
					if err := windows.TerminateProcess(info.Process, jobFailureCode); err != nil {
						return errors.New("supervisor fixture worker termination failed")
					}
					if !waitProcess(info.Process, jobCleanupLimit) {
						return errors.New("supervisor fixture worker wait failed")
					}
					var exit uint32
					if err := windows.GetExitCodeProcess(info.Process, &exit); err != nil || exit != jobFailureCode {
						return errors.New("supervisor fixture worker exit failed")
					}
					if err := fixtureMarker(testRoot, "worker.terminated-by-handle"); err != nil {
						return errors.New("supervisor fixture worker marker failed")
					}
					if testMode == "kill-worker" && !fixtureReady(testRoot, "observer-gone.observed", 4*time.Second) {
						return errors.New("supervisor fixture observer death unobserved")
					}
					return errors.New("supervisor fixture worker terminated")
				}
				time.Sleep(20 * time.Millisecond)
			}
			return errors.New("supervisor fixture wait timed out")
		}
	}
	if !waitProcess(info.Process, supervisorDeadline) {
		return errors.New("supervisor worker wait failed")
	}
	var exit uint32
	if err := windows.GetExitCodeProcess(info.Process, &exit); err != nil || exit != 0 {
		return errors.New("supervisor worker exit nonzero")
	}
	if testMode == "zero-live" {
		if err := fixtureMarker(testRoot, "worker.zero"); err != nil {
			return errors.New("supervisor fixture zero exit marker failed")
		}
	}
	if !waitJobEmpty(job, jobCleanupLimit) {
		return errors.New("supervisor Job not empty")
	}
	if testMode == "normal" || testMode == "breakaway" {
		count, err := activeJobProcesses(job)
		if err != nil || count != 0 {
			return errors.New("supervisor fixture Job accounting not empty")
		}
		if err := fixtureMarker(testRoot, "job.empty"); err != nil {
			return errors.New("supervisor fixture accounting marker failed")
		}
	}
	return nil
}

const jobFixtureLifetimeForSupervisor = 30 * time.Second
