//go:build darwin

package supervisor

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
	"sluice/internal/jsonstrict"
	"sluice/internal/platform"
)

const runtimeObservationMarker = ".test-runtime-observer.json"
const runtimeObservationDirectory = ".test-runtime-observations"

type runtimeObservationMarkerData struct {
	SchemaVersion int    `json:"schema_version"`
	Nonce         string `json:"nonce"`
	Device        uint64 `json:"device"`
	Inode         uint64 `json:"inode"`
	UID           uint32 `json:"uid"`
	Mode          uint32 `json:"mode"`
}
type runtimeObservationProcess struct {
	PID, PPID, PGID, UID      int
	Start, Executable, SHA256 string
}
type runtimeObservationReceipt struct {
	SchemaVersion int                          `json:"schema_version"`
	Nonce         string                       `json:"nonce"`
	Root          string                       `json:"root"`
	Marker        runtimeObservationMarkerData `json:"marker"`
	Role          string                       `json:"role"`
	Outcome       string                       `json:"outcome"`
	Tracking      string                       `json:"tracking"`
	Parent        runtimeObservationProcess    `json:"parent"`
	Child         *runtimeObservationProcess   `json:"child"`
}

// Values come only from a successful fixed Start; the wrapper does not grant
// ownership and never aliases the host-owned Process released by its reaper.
type runtimeObservationChild struct {
	pid    int
	handle *os.Process
}

type testRuntimeObserver struct {
	root              string
	testChildIdentity func(int, string) (runtimeObservationProcess, error)
	testPrepared      func(*testRuntimeObservationAttempt)
	marker            runtimeObservationMarkerData
	err               error
	phase             string
	mu                sync.Mutex
	// An observation failure never releases a newly created direct handle as a
	// tracked success. It cannot signal, adopt, retry or change launch outcome.
	retained    []*os.Process
	failedFacts []runtimeObservationReceipt
	failed      bool
}
type testRuntimeObservationAttempt struct {
	observer *testRuntimeObserver
	file     *os.File
	receipt  runtimeObservationReceipt
	err      error
	sink     int
	pending  string
	phase    string
}

func observationPrivateStat(fd int, directory bool) (unix.Stat_t, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return st, err
	}
	if !observationStatPrivate(st, directory) {
		return st, errors.New("unsafe test observation object")
	}
	return st, nil
}
func observationStatPrivate(st unix.Stat_t, directory bool) bool {
	mode := uint32(0600)
	kind := uint16(unix.S_IFREG)
	if directory {
		mode = 0700
		kind = unix.S_IFDIR
	}
	return st.Mode&unix.S_IFMT == kind && st.Mode&(unix.S_ISUID|unix.S_ISGID|unix.S_ISVTX) == 0 && uint32(st.Mode)&0777 == mode && st.Uid == uint32(os.Getuid()) && (directory || st.Nlink == 1)

}
func observationOpen(root string) (int, int, runtimeObservationMarkerData, error) {
	var marker runtimeObservationMarkerData
	rootFD, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, -1, marker, err
	}
	fail := func(err error) (int, int, runtimeObservationMarkerData, error) {
		_ = unix.Close(rootFD)
		return -1, -1, marker, err
	}
	st, err := observationPrivateStat(rootFD, true)
	if err != nil {
		return fail(err)
	}
	fd, err := unix.Openat(rootFD, runtimeObservationMarker, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return fail(err)
	}
	if _, err := observationPrivateStat(fd, false); err != nil {
		_ = unix.Close(fd)
		return fail(err)
	}
	file := os.NewFile(uintptr(fd), runtimeObservationMarker)
	raw, err := io.ReadAll(io.LimitReader(file, 4097))
	_ = file.Close()
	if err != nil || len(raw) > 4096 || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return fail(errors.New("invalid test observation marker"))
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&marker) != nil || decoder.Decode(new(any)) != io.EOF {
		return fail(errors.New("invalid test observation marker"))
	}
	nonce, err := hex.DecodeString(marker.Nonce)
	if err != nil || len(nonce) != 16 || hex.EncodeToString(nonce) != marker.Nonce || marker.SchemaVersion != 1 || marker.Device != uint64(st.Dev) || marker.Inode != st.Ino || marker.UID != st.Uid || marker.Mode != 0700 {
		return fail(errors.New("test observation root binding mismatch"))
	}
	sink, err := unix.Openat(rootFD, runtimeObservationDirectory, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fail(err)
	}
	if _, err := observationPrivateStat(sink, true); err != nil {
		_ = unix.Close(sink)
		return fail(err)
	}
	return rootFD, sink, marker, nil
}
func newTestRuntimeObserver(enabled bool, root string) *testRuntimeObserver {
	if !enabled {
		return nil
	} // normal production performs no observation I/O
	observer := &testRuntimeObserver{root: root, phase: "validate_route"}
	home := os.Getenv("HOME")
	if root == "" || !filepath.IsAbs(root) || home == "" || !filepath.IsAbs(home) {
		observer.err = errors.New("explicit isolated test runtime required")
		return observer
	}
	validated, err := platform.ValidateTestRuntimeRoot(home, root)
	if err != nil || validated != filepath.Clean(root) {
		observer.err = errors.New("invalid isolated test runtime")
		return observer
	}
	// Only after validating the existing explicit test route may fixed observer
	// objects be inspected. Missing marker leaves that route unchanged.
	if _, err := os.Lstat(filepath.Join(root, runtimeObservationMarker)); os.IsNotExist(err) {
		return nil
	}
	observer.phase = "open_marker_sink"
	rfd, sfd, marker, err := observationOpen(root)
	observer.err = err
	observer.marker = marker
	if rfd >= 0 {
		_ = unix.Close(rfd)
	}
	if sfd >= 0 {
		_ = unix.Close(sfd)
	}
	return observer
}
func observationProcess(pid int, executable string) (runtimeObservationProcess, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return runtimeObservationProcess{}, err
	}
	path, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return runtimeObservationProcess{}, err
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return runtimeObservationProcess{}, err
	}
	file := os.NewFile(uintptr(fd), "known test executable")
	defer file.Close()
	st, err := file.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 512<<20 {
		return runtimeObservationProcess{}, errors.New("invalid known executable")
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return runtimeObservationProcess{}, err
	}
	commBytes := make([]byte, len(info.Proc.P_comm))
	for i, v := range info.Proc.P_comm {
		commBytes[i] = byte(v)
	}
	comm := observationCommName(commBytes)
	if comm != filepath.Base(path) {
		return runtimeObservationProcess{}, errors.New("known child executable mismatch")
	}
	return runtimeObservationProcess{PID: pid, PPID: int(info.Eproc.Ppid), PGID: int(info.Eproc.Pgid), UID: int(info.Eproc.Ucred.Uid), Start: fmt.Sprintf("%d.%06d", info.Proc.P_starttime.Sec, info.Proc.P_starttime.Usec), Executable: path, SHA256: hex.EncodeToString(digest.Sum(nil))}, nil
}
func (o *testRuntimeObserver) begin(role, executable string) *testRuntimeObservationAttempt {
	if o == nil {
		return nil
	}
	a := &testRuntimeObservationAttempt{observer: o, err: o.err, phase: o.phase, receipt: runtimeObservationReceipt{SchemaVersion: 1, Nonce: o.marker.Nonce, Root: o.root, Marker: o.marker, Role: role, Outcome: "prepared", Tracking: "pending"}}
	if a.err != nil {
		return a
	}
	a.phase = "reopen_marker_sink"
	rfd, sfd, marker, err := observationOpen(o.root)
	if err != nil {
		a.err = err
		return a
	}
	defer unix.Close(rfd)
	defer unix.Close(sfd)
	if marker != o.marker {
		a.err = errors.New("test observation marker changed")
		return a
	}
	a.phase = "parent_identity"
	parentPath, err := os.Executable()
	if err == nil {
		a.receipt.Parent, err = observationProcess(os.Getpid(), parentPath)
	}
	if err != nil {
		a.err = err
		return a
	}
	// Prepare the fixed receipt before cmd.Start. The successful direct exec
	// and kernel parent/child relationship supply creation authority afterward.
	a.phase = "prepare_receipt"
	nonce := make([]byte, 16)
	if _, err = rand.Read(nonce); err != nil {
		a.err = err
		return a
	}
	fd, err := unix.Openat(sfd, hex.EncodeToString(nonce)+".pending", unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		a.err = err
		return a
	}
	if _, err := observationPrivateStat(fd, false); err != nil {
		_ = unix.Close(fd)
		a.err = err
		return a
	}
	a.sink, err = unix.Dup(sfd)
	if err != nil {
		_ = unix.Close(fd)
		a.err = err
		return a
	}
	a.pending = hex.EncodeToString(nonce) + ".pending"
	a.file = os.NewFile(uintptr(fd), "test creation receipt")
	raw, _ := json.Marshal(a.receipt)
	_, a.err = a.file.Write(raw)
	if a.err == nil {
		a.err = a.file.Sync()
	}
	_ = executable // execution path is the caller's existing fixed LaunchSpec
	if o.testPrepared != nil {
		o.testPrepared(a)
	}
	return a
}
func (a *testRuntimeObservationAttempt) finish(child runtimeObservationChild, executable string) error {
	if a == nil {
		return nil
	}
	if a.sink > 0 {
		defer unix.Close(a.sink)
	}
	if a.file != nil {
		defer a.file.Close()
	}
	if child.pid > 0 {
		a.receipt.Child = &runtimeObservationProcess{PID: child.pid, PPID: os.Getpid(), Executable: executable}
	}
	if a.err == nil && child.pid > 0 {
		a.phase = "child_identity"
		observe := a.observer.testChildIdentity
		if observe == nil {
			observe = observationProcess
		}
		observed, err := observe(child.pid, executable)
		if err != nil {
			a.err = err
		} else if observed.PPID != os.Getpid() || observed.UID != os.Getuid() {
			a.err = errors.New("direct test child relationship changed")
		} else {
			a.receipt.Child = &observed
		}
	}
	a.receipt.Outcome = "not_created"
	if child.pid > 0 {
		a.receipt.Outcome = "started"
	}
	a.receipt.Tracking = "complete"
	if a.err != nil {
		a.receipt.Tracking = "incomplete"
	}
	if a.file != nil {
		if a.err == nil {
			a.phase = "publish_receipt"
		}
		raw, _ := json.Marshal(a.receipt)
		if _, err := a.file.Seek(0, 0); err != nil {
			a.err = err
		} else if err := a.file.Truncate(0); err != nil {
			a.err = err
		} else if _, err := a.file.Write(raw); err != nil {
			a.err = err
		} else if err := a.file.Sync(); err != nil {
			a.err = err
		}
		if a.err == nil {
			if err := a.file.Close(); err != nil {
				a.err = err
			}
		}
		// Only a completely written/synced/closed record is published. A .pending
		// file is never accepted, including after write/Sync/close failure. This
		// proves live same-boot publication, not directory-fsync crash durability.
		if a.err == nil {
			a.err = unix.RenameatxNp(a.sink, a.pending, a.sink, strings.TrimSuffix(a.pending, ".pending")+".json", unix.RENAME_EXCL)
		}
	}
	if a.err != nil {
		a.receipt.Tracking = "incomplete"
		a.observer.mu.Lock()
		a.observer.failed = true
		if child.pid > 0 {
			a.observer.retained = append(a.observer.retained, child.handle)
			a.observer.failedFacts = append(a.observer.failedFacts, a.receipt)
		}
		a.observer.mu.Unlock()
		_, _ = fmt.Fprintf(os.Stderr, "isolated test runtime creation observation incomplete phase=%s error=%s\n", a.phase, observationErrorCode(a.err))
	}
	return a.err
}

func (o *testRuntimeObserver) trackingIncomplete() bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.err != nil || o.failed
}

// Fixed diagnostics never serialize raw paths, environment or syscall text.
func observationErrorCode(err error) string {
	switch err.Error() {
	case "known child executable mismatch":
		return "executable_name_mismatch"
	case "invalid known executable":
		return "invalid_executable"
	case "invalid isolated test runtime":
		return "invalid_route"
	case "explicit isolated test runtime required":
		return "missing_route"
	case "test observation root binding mismatch":
		return "root_binding_mismatch"
	case "invalid test observation marker":
		return "invalid_marker"
	}
	for _, item := range []struct {
		err  error
		code string
	}{
		{unix.EACCES, "access_denied"}, {unix.EPERM, "operation_denied"}, {unix.ENOENT, "missing_object"},
		{unix.EIO, "io_failure"}, {unix.ENOSPC, "no_space"}, {unix.EEXIST, "already_exists"},
	} {
		if errors.Is(err, item.err) {
			return item.code
		}
	}
	return "validation_failure"
}

func observationCommName(raw []byte) string {
	// Darwin's fixed process-name array is NUL-terminated. Bytes beyond its
	// first terminator are not part of the name and need not be zero-filled.
	if end := bytes.IndexByte(raw, 0); end >= 0 {
		raw = raw[:end]
	}
	return string(raw)
}
