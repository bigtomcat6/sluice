//go:build unix

package supervisor

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type testRootIdentity struct {
	Path   string
	Device uint64
	Inode  uint64
	Nonce  string
}
type testChildRecord struct {
	PID, PPID, PGID, UID             int
	Start, Executable, SHA256, State string
	CapturedUTC                      string
	Root                             testRootIdentity
	Creator                          int
	ExitedBeforeIdentity             bool
	host                             *ProcessHost
	process                          *os.Process
}

var testChildren = struct {
	sync.Mutex
	records []*testChildRecord
}{}

var testDiagnosticFailures = struct {
	sync.Mutex
	roots map[string]bool
}{roots: map[string]bool{}}

func testReadCommandDiagnostics(root string, reader io.Reader) error {
	raw, err := io.ReadAll(io.LimitReader(reader, (4<<20)+1))
	if err != nil || len(raw) > 4<<20 || bytes.Contains(raw, []byte("isolated test runtime creation observation incomplete")) {
		testDiagnosticFailures.Lock()
		testDiagnosticFailures.roots[root] = true
		testDiagnosticFailures.Unlock()
		if err != nil || len(raw) > 4<<20 {
			return fmt.Errorf("owned command diagnostics unreadable or oversized")
		}
		phases := map[string]bool{"validate_route": true, "open_marker_sink": true, "reopen_marker_sink": true, "parent_identity": true, "prepare_receipt": true, "child_identity": true, "publish_receipt": true}
		codes := map[string]bool{"access_denied": true, "operation_denied": true, "missing_object": true, "io_failure": true, "no_space": true, "already_exists": true, "validation_failure": true, "executable_name_mismatch": true, "invalid_executable": true, "invalid_route": true, "missing_route": true, "root_binding_mismatch": true, "invalid_marker": true}
		for _, line := range strings.Split(string(raw), "\n") {
			const prefix = "isolated test runtime creation observation incomplete "
			if !strings.HasPrefix(line, prefix) {
				continue
			}
			fields := strings.Fields(strings.TrimPrefix(line, prefix))
			if len(fields) != 2 {
				continue
			}
			phase := strings.TrimPrefix(fields[0], "phase=")
			code := strings.TrimPrefix(fields[1], "error=")
			if fields[0] == "phase="+phase && fields[1] == "error="+code && phases[phase] && codes[code] {
				return fmt.Errorf("owned CLI creation tracking incomplete phase=%s error=%s", phase, code)
			}
		}
		return fmt.Errorf("owned CLI creation tracking incomplete")
	}
	return nil
}
func testFinalizeOwnedRoot(root string, identity testRootIdentity, failed bool) error {
	testDiagnosticFailures.Lock()
	incomplete := testDiagnosticFailures.roots[root]
	testDiagnosticFailures.Unlock()
	if failed || incomplete {
		return nil
	} // preserve all failed/incomplete cases
	current, err := testRoot(root)
	if err != nil || current != identity {
		return fmt.Errorf("root changed before deletion; preserved")
	}
	return os.RemoveAll(root)
}

var testCollectRuntimeCreations func(string, bool) error
var testEnableRuntimeObserver func(*testing.T, string)
var testBirthStamp func(int) (string, error)
var testHostRuntimeRoot func(*ProcessHost) string

// testExitPlaceholderProof is installed only by the Darwin test build. It may
// authorize the exact kernel "(basename)" projection only for a retained direct
// child with a fresh native exit proof and a matching creation receipt. A nil
// hook keeps every other Unix build on the strict executable check.
var testExitPlaceholderProof func(*ProcessHost, *os.Process, ChildIdentity, testChildRecord, string, string, string) error

// testClearExitPlaceholder recognizes only ps's clear exit projection for the
// fixed executable basename. A resolvable or absolute path is a real process
// image, and a non-ENOENT lookup failure is never downgraded to a placeholder.
func testClearExitPlaceholder(observed, expectedPath string) bool {
	if expectedPath == "" || !filepath.IsAbs(expectedPath) || filepath.IsAbs(observed) {
		return false
	}
	if observed != "("+filepath.Base(expectedPath)+")" {
		return false
	}
	resolved, err := filepath.EvalSymlinks(observed)
	return resolved == "" && os.IsNotExist(err)
}

// testExitPlaceholderCandidate gates the fallback on the original direct
// creation edge. Imports, self-ACK snapshots and a missing host cannot use it.
func testExitPlaceholderCandidate(h *ProcessHost, child *os.Process, createdIdentity ChildIdentity, observed testChildRecord, expectedPath string, directStarted bool) bool {
	return directStarted && h != nil && child != nil && child.Pid != os.Getpid() &&
		createdIdentity.PID == uint32(child.Pid) &&
		testClearExitPlaceholder(observed.Executable, expectedPath)
}

func testProcessIdentity(pid int) (testChildRecord, bool, error) {
	return testProcessIdentityWithBirth(pid, testBirthStamp)
}

func testProcessIdentityWithBirth(pid int, birthStamp func(int) (string, error)) (testChildRecord, bool, error) {
	out, err := exec.Command("/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "pid=,ppid=,pgid=,uid=,lstart=,stat=,comm=").Output()
	if len(strings.TrimSpace(string(out))) == 0 {
		if _, ok := err.(*exec.ExitError); err == nil || ok {
			return testChildRecord{}, false, nil
		}
	}
	if err != nil {
		return testChildRecord{}, false, err
	}
	f := strings.Fields(string(out))
	if len(f) < 11 {
		return testChildRecord{}, false, fmt.Errorf("invalid owned process observation")
	}
	r := testChildRecord{Start: strings.Join(f[4:9], " "), State: f[9], Executable: strings.Join(f[10:], " "), CapturedUTC: time.Now().UTC().Format(time.RFC3339Nano)}
	// ps reports the exec argv path verbatim, which on macOS runs through an
	// unresolved parent symlink (/var/... vs /private/var/...). Records carry
	// the resolved path, so a live process observation is resolved here too;
	// a terminal process's path may no longer exist and stays verbatim.
	if !strings.HasPrefix(r.State, "Z") && r.Executable != "" {
		if resolved, err := filepath.EvalSymlinks(r.Executable); err == nil {
			r.Executable = resolved
		}
	}
	if birthStamp != nil {
		birth, err := birthStamp(pid)
		if err != nil {
			// On Darwin, SysctlKinfoProc returns EIO if the process exits
			// after ps observes it and sysctl returns an empty record. Only
			// accept that outcome when the kernel confirms the PID is gone.
			if pid > 0 && errors.Is(err, syscall.EIO) && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				return testChildRecord{}, false, nil
			}
			return r, false, fmt.Errorf("process birth observation: %w", err)
		}
		r.Start = birth
	}
	for i, p := range []*int{&r.PID, &r.PPID, &r.PGID, &r.UID} {
		v, e := strconv.Atoi(f[i])
		if e != nil {
			return r, false, e
		}
		*p = v
	}
	return r, true, nil
}
func testRoot(path string) (testRootIdentity, error) {
	var r testRootIdentity
	if !filepath.IsAbs(path) {
		return r, fmt.Errorf("relative test root")
	}
	leaf, err := os.Lstat(path)
	if err != nil || leaf.Mode()&os.ModeSymlink != 0 || !leaf.IsDir() {
		return r, fmt.Errorf("unsafe test root")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return r, err
	}
	path = filepath.Join(parent, filepath.Base(path))
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return r, err
	}
	dir := os.NewFile(uintptr(fd), "retained test root")
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil || !os.SameFile(leaf, info) || info.Mode().Perm() != 0700 || info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return r, fmt.Errorf("unsafe test root")
	}
	st := info.Sys().(*syscall.Stat_t)
	if st.Uid != uint32(os.Getuid()) {
		return r, fmt.Errorf("foreign test root")
	}
	r = testRootIdentity{Path: path, Device: uint64(st.Dev), Inode: st.Ino}
	markerFD, err := unix.Openat(fd, ".test-owner.json", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err == nil {
		marker := os.NewFile(uintptr(markerFD), "retained test marker")
		defer marker.Close()
		mi, e := marker.Stat()
		if e != nil || !mi.Mode().IsRegular() || mi.Mode().Perm() != 0600 || mi.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 || mi.Size() > 4096 {
			return r, fmt.Errorf("unsafe test root marker")
		}
		ms := mi.Sys().(*syscall.Stat_t)
		if ms.Uid != uint32(os.Getuid()) || ms.Nlink != 1 {
			return r, fmt.Errorf("unsafe test root marker ownership")
		}
		raw, e := io.ReadAll(io.LimitReader(marker, 4097))
		if e != nil || len(raw) > 4096 {
			return r, fmt.Errorf("invalid test root marker")
		}
		var old testRootIdentity
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&old) != nil || decoder.Decode(new(any)) != io.EOF || old.Path != path || old.Device != r.Device || old.Inode != r.Inode || len(old.Nonce) != 32 {
			return r, fmt.Errorf("test root identity changed")
		}
		return old, nil
	}
	if err != unix.ENOENT {
		return r, err
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return r, err
	}
	r.Nonce = hex.EncodeToString(nonce)
	raw, _ := json.Marshal(r)
	markerFD, err = unix.Openat(fd, ".test-owner.json", unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err == unix.EEXIST {
		return testRoot(path)
	}
	if err != nil {
		return r, err
	}
	marker := os.NewFile(uintptr(markerFD), "new test root marker")
	_, err = marker.Write(raw)
	_ = marker.Close()
	return r, err
}

func testRecordRoot(spec LaunchSpec) (string, error) {
	helperRoot, heartbeat := "", ""
	// Last entry is effective, matching exec.Cmd environment dedup.
	for _, entry := range spec.Env {
		if strings.HasPrefix(entry, "SUPERVISOR_HELPER_ROOT=") {
			helperRoot = strings.TrimPrefix(entry, "SUPERVISOR_HELPER_ROOT=")
		}
		if strings.HasPrefix(entry, "SUPERVISOR_HELPER_HEARTBEAT=") {
			heartbeat = strings.TrimPrefix(entry, "SUPERVISOR_HELPER_HEARTBEAT=")
		}
	}
	versionRoot := ""
	if filepath.Base(filepath.Dir(filepath.Dir(spec.Path))) == "versions" {
		versionRoot = filepath.Dir(filepath.Dir(filepath.Dir(spec.Path)))
	}
	if helperRoot != "" && versionRoot != "" {
		a, err := testRoot(helperRoot)
		if err != nil {
			return "", err
		}
		b, err := testRoot(versionRoot)
		if err != nil {
			return "", err
		}
		if a != b {
			return "", fmt.Errorf("helper root contradicts fixed versions root")
		}
	}
	if helperRoot != "" {
		return helperRoot, nil
	}
	if versionRoot != "" {
		return versionRoot, nil
	}
	if heartbeat != "" {
		return filepath.Dir(heartbeat), nil
	}
	if dir := os.Getenv("SUPERVISOR_TEST_OWNERSHIP_DIR"); dir != "" {
		return filepath.Dir(dir), nil
	}
	return filepath.Dir(spec.Path), nil
}

func writeTestOwnership(kind string, r *testChildRecord) (returnedErr error) {
	dir := os.Getenv("SUPERVISOR_TEST_OWNERSHIP_DIR")
	if dir == "" {
		return nil
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, fmt.Sprintf("%s-%d-%d-%d.json", kind, os.Getpid(), r.PID, time.Now().UnixNano()))
	// Only a fully written, synced and closed record may match a ledger glob.
	// A child killed during this write leaves an unpublished stage, not an
	// empty final that poisons every later root's strict ledger read.
	stage, err := os.CreateTemp(dir, ".ownership-*.pending")
	if err != nil {
		return err
	}
	stagePath := stage.Name()
	defer func() {
		if err := os.Remove(stagePath); err != nil && !os.IsNotExist(err) {
			returnedErr = errors.Join(returnedErr, err)
		}
	}()
	writeErr := stage.Chmod(0o600)
	if writeErr == nil {
		var n int
		n, writeErr = stage.Write(raw)
		if writeErr == nil && n != len(raw) {
			writeErr = io.ErrShortWrite
		}
	}
	if writeErr == nil {
		writeErr = stage.Sync()
	}
	closeErr := stage.Close()
	if writeErr != nil || closeErr != nil {
		return errors.Join(writeErr, closeErr)
	}
	// Same-directory Link publishes atomically without overwriting any final.
	// Until our stage unlink, both names refer to our complete 0600 bytes.
	return os.Link(stagePath, path)
}

func observedTestChild(process *os.Process, parent int, executable, root string, host *ProcessHost, directStarted bool) (*testChildRecord, error) {
	return observedTestChildWithIdentity(process, parent, executable, root, host, directStarted, ChildIdentity{})
}

// observedTestChildWithIdentity lets the actual Start recorder carry the exact
// host-clock ownership token into the placeholder proof. Other callers retain
// the strict zero-token path.
func observedTestChildWithIdentity(process *os.Process, parent int, executable, root string, host *ProcessHost, directStarted bool, createdIdentity ChildIdentity) (*testChildRecord, error) {
	r, live, err := testProcessIdentity(process.Pid)
	if err != nil {
		return nil, err
	}
	r.Creator = os.Getpid()
	r.host = host
	r.process = process
	if !live {
		return nil, fmt.Errorf("creation birth unavailable; tracking incomplete")
	} else if r.UID != os.Getuid() {
		return nil, fmt.Errorf("owned creation UID changed")
	} else if process.Pid == os.Getpid() && !directStarted {
		// Self-ACK classification uses this one actual kernel snapshot. Do not
		// race multiple Getppid calls across deliberate parent exit.
		parent = r.PPID
	} else if r.PPID != parent {
		return nil, fmt.Errorf("owned creation relationship changed")
	}
	terminal := strings.HasPrefix(r.State, "Z")
	if terminal && (!directStarted || parent != os.Getpid() || process.Pid == os.Getpid() || r.Start == "") {
		return nil, fmt.Errorf("terminal observation lacks retained direct launch proof")
	}
	if live {
		expected, err := filepath.EvalSymlinks(executable)
		if err != nil {
			return nil, err
		}
		var digest string
		if !terminal {
			actual, err := filepath.EvalSymlinks(r.Executable)
			if err != nil || actual != expected {
				if !testExitPlaceholderCandidate(host, process, createdIdentity, r, expected, directStarted) || testExitPlaceholderProof == nil {
					return nil, fmt.Errorf("owned executable changed")
				}
				digest, err = testExecutableSHA(expected)
				if err != nil {
					return nil, err
				}
				if err := testExitPlaceholderProof(host, process, createdIdentity, r, root, expected, digest); err != nil {
					return nil, fmt.Errorf("owned executable changed: %v", err)
				}
			}
		}
		// A direct successfully exec-created terminal child still has its
		// original kernel birth/PPID and retained handle. This records fixed
		// launch input bytes, not an independently observed mapped image.
		if digest == "" {
			digest, err = testExecutableSHA(expected)
			if err != nil {
				return nil, err
			}
		}
		r.Executable = expected
		r.SHA256 = digest
	}
	r.Root, err = testRoot(root)
	if err != nil {
		return nil, err
	}
	return &r, nil
}
func rememberTestChild(process *os.Process, parent int, executable, root string, host *ProcessHost, directStarted bool) (*testChildRecord, error) {
	return rememberTestChildWithIdentity(process, parent, executable, root, host, directStarted, ChildIdentity{})
}

func rememberTestChildWithIdentity(process *os.Process, parent int, executable, root string, host *ProcessHost, directStarted bool, createdIdentity ChildIdentity) (*testChildRecord, error) {
	r, err := observedTestChildWithIdentity(process, parent, executable, root, host, directStarted, createdIdentity)
	if err != nil {
		return nil, err
	}
	if err := publishTestCreation(r); err != nil {
		return nil, err
	}
	return r, nil
}

func publishTestCreation(r *testChildRecord) error {
	if err := writeTestOwnership("created", r); err != nil {
		return err
	}
	testChildren.Lock()
	testChildren.records = append(testChildren.records, r)
	testChildren.Unlock()
	return nil
}

func init() {
	processHostAfterStart = func(h *ProcessHost, child *os.Process, createdIdentity ChildIdentity, spec LaunchSpec) {
		root, err := testRecordRoot(spec)
		if err == nil && testHostRuntimeRoot != nil {
			if source := testHostRuntimeRoot(h); source != "" {
				a, e := testRoot(root)
				if e != nil {
					err = e
				} else {
					b, e := testRoot(source)
					if e != nil {
						err = e
					} else if a != b {
						err = fmt.Errorf("direct child root contradicts source runtime root")
					}
				}
			}
		}
		if err == nil {
			recordHost := h
			if current, owned := h.OwnershipIdentity(); !owned || current != createdIdentity {
				recordHost = nil
			}
			_, err = rememberTestChildWithIdentity(child, os.Getpid(), spec.Path, root, recordHost, true, createdIdentity)
		}
		if err != nil {
			// The retained directly-created handle is still ours even if recording
			// failed. Do not expose a success/fault step with an unrecorded live child.
			_ = child.Kill()
			_, _ = child.Wait()
			panic(fmt.Sprintf("owned creation recorder: %v", err))
		}

		h.mu.Lock()
		observer := h.testObservation
		h.mu.Unlock()
		if observer.trackingIncomplete() {
			cleanupTestOwnedRecord, _ := allTestCreationRecords()
			for _, record := range cleanupTestOwnedRecord {
				if record.PID == child.Pid && record.host == h {
					direct := *record
					direct.host = nil
					_ = stopTestChild(&direct)
				}
			}
			panic("isolated creation tracking incomplete")
		}
	}
	if dir := os.Getenv("SUPERVISOR_TEST_OWNERSHIP_DIR"); dir != "" {
		executable, err := os.Executable()
		if err != nil {
			panic(err)
		}
		self, _ := os.FindProcess(os.Getpid())
		root := filepath.Dir(dir)
		for _, key := range []string{"SUPERVISOR_HELPER_ROOT", "COORD_PROCESS_ROOT"} {
			if value := os.Getenv(key); value != "" {
				root = value
				break
			}
		}
		snapshot, err := observedTestChild(self, os.Getppid(), executable, root, nil, false)
		if err != nil {
			panic(err)
		}
		if snapshot.PPID == 1 {
			if err := writeTestOwnership("snapshot", snapshot); err != nil {
				panic(err)
			}
			records, err := allTestCreationRecords()
			if err != nil {
				panic(err)
			}
			if !testSnapshotHasCreationEdge(snapshot, records) {
				panic("late helper snapshot lacks original direct creation edge")
			}
		} else if err := publishTestCreation(snapshot); err != nil {
			panic(err)
		}
	}
}
func testSnapshotHasCreationEdge(snapshot *testChildRecord, records []*testChildRecord) bool {
	for _, r := range records {
		if r.PID == snapshot.PID && r.Start == snapshot.Start && r.PPID > 1 && r.Creator == r.PPID && r.UID == snapshot.UID && r.PGID == snapshot.PGID && r.Executable == snapshot.Executable && r.SHA256 != "" && r.SHA256 == snapshot.SHA256 && r.Root == snapshot.Root {
			return true
		}
	}
	return false
}
func sameTestProcess(want, current testChildRecord) bool {
	return !want.ExitedBeforeIdentity && current.PID == want.PID && current.PGID == want.PGID && current.UID == want.UID && current.Start == want.Start && current.Executable == want.Executable
}
func testFinishOwnedExit(r *testChildRecord) error {
	current, live, err := testProcessIdentity(r.PID)
	if err != nil {
		return err
	}
	if !live {
		return nil
	}
	if current.Start != r.Start || current.PGID != r.PGID || current.UID != r.UID || r.SHA256 == "" {
		return fmt.Errorf("terminal owned identity incomplete or changed; preserved")
	}
	if !strings.HasPrefix(current.State, "Z") {
		return fmt.Errorf("owned child still running; preserved")
	}
	root, err := testRoot(r.Root.Path)
	if err != nil || root != r.Root {
		return fmt.Errorf("terminal owned root changed; preserved")
	}
	digest, err := testExecutableSHA(r.Executable)
	if err != nil || digest != r.SHA256 {
		return fmt.Errorf("terminal fixed launch bytes changed; preserved")
	}
	if r.host != nil {
		if _, err := r.host.Observe(context.Background()); err != nil {
			return err
		}
	} else if r.PPID == os.Getpid() && current.PPID == os.Getpid() && r.process != nil {
		_, err := r.process.Wait()
		if err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ECHILD) {
			return err
		}
	}
	// Only a current direct child may be Waited. A reparented child's original
	// creation event proves ownership but grants no adoption or Wait authority.
	deadline := time.Now().Add(time.Second)
	for {
		next, live, err := testProcessIdentity(r.PID)
		if err != nil {
			return err
		}
		if !live || next.Start != r.Start {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("owned exit not reaped; preserved")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
func stopTestChild(r *testChildRecord) error {
	current, live, err := testProcessIdentity(r.PID)
	if err != nil {
		return err
	}
	if !live || strings.HasPrefix(current.State, "Z") {
		if err := testFinishOwnedExit(r); err != nil {
			return err
		}
		return writeTestOwnership("dead", r)
	}
	if !sameTestProcess(*r, current) &&
		r.PID == current.PID && r.Start == current.Start && r.PGID == current.PGID && r.UID == current.UID {
		// ps may report a parenthesized short name, such as "(sluice)",
		// while a live child is already exiting. The stable kernel identity
		// still proves the same process, so wait for the terminal observation
		// owned by testFinishOwnedExit before declaring that identity changed.
		deadline := time.Now().Add(time.Second)
		for !sameTestProcess(*r, current) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
			current, live, err = testProcessIdentity(r.PID)
			if err != nil {
				return err
			}
			if !live || strings.HasPrefix(current.State, "Z") {
				if err := testFinishOwnedExit(r); err != nil {
					return err
				}
				return writeTestOwnership("dead", r)
			}
		}
	}
	if !sameTestProcess(*r, current) {
		return fmt.Errorf("owned process identity changed; preserved (creator_terminal=%t pid_match=%t birth_match=%t pgid_match=%t uid_match=%t executable_match=%t)", r.ExitedBeforeIdentity, r.PID == current.PID, r.Start == current.Start, r.PGID == current.PGID, r.UID == current.UID, r.Executable == current.Executable)
	}
	root, err := testRoot(r.Root.Path)
	if err != nil || root != r.Root {
		return fmt.Errorf("owned root changed; preserved")
	}
	digest, err := testExecutableSHA(r.Executable)
	if err != nil {
		return err
	}
	if digest != r.SHA256 {
		return fmt.Errorf("owned executable bytes changed; preserved")
	}

	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		current, live, err = testProcessIdentity(r.PID)
		if err != nil {
			return err
		}
		if !live || strings.HasPrefix(current.State, "Z") {
			break
		}
		if !sameTestProcess(*r, current) {
			return fmt.Errorf("owned identity changed before teardown; preserved")
		}
		if r.process == nil {
			r.process, _ = os.FindProcess(r.PID)
		}
		if err := r.process.Signal(signal); err != nil && !os.IsNotExist(err) {
			return err
		}
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if r.host != nil {
				_, _ = r.host.Observe(context.Background())
			}
			_, live, _ = testProcessIdentity(r.PID)
			if !live {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	current, live, err = testProcessIdentity(r.PID)
	if err != nil {
		return err
	}
	if live && !strings.HasPrefix(current.State, "Z") {
		return fmt.Errorf("owned teardown residue; preserved")
	}
	if err := testFinishOwnedExit(r); err != nil {
		return err
	}
	return writeTestOwnership("dead", r)
}
func cleanupTestOwnedPID(t *testing.T, pid int) bool {
	t.Helper()
	testChildren.Lock()
	records := append([]*testChildRecord(nil), testChildren.records...)
	testChildren.Unlock()
	if dir := os.Getenv("SUPERVISOR_TEST_OWNERSHIP_DIR"); dir != "" {
		files, _ := filepath.Glob(filepath.Join(dir, "created-*.json"))
		for _, file := range files {
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Error(err)
				return false
			}
			var r testChildRecord
			if json.Unmarshal(raw, &r) != nil {
				t.Error("invalid creation ledger")
				return false
			}
			if r.PID == pid {
				records = append(records, &r)
			}
		}
	}
	found := false
	clean := true
	for _, r := range records {
		if r.PID == pid {
			found = true
			if err := stopTestChild(r); err != nil {
				t.Error(err)
				clean = false
			}
		}
	}
	if !found {
		t.Errorf("missing owned creation record for PID %d; preserved", pid)
	}
	return found && clean
}
func cleanupTestHost(t *testing.T, h *ProcessHost) {
	t.Helper()
	h.mu.Lock()
	observer := h.testObservation
	h.mu.Unlock()
	if observer.trackingIncomplete() {
		t.Error("isolated test-runtime observation incomplete")
	}
	testChildren.Lock()
	records := append([]*testChildRecord(nil), testChildren.records...)
	testChildren.Unlock()
	for _, r := range records {
		if r.host == h {
			if err := stopTestChild(r); err != nil {
				t.Error(err)
			}
		}
	}
}

var testCommandDiagnostics = struct {
	sync.Mutex
	readers map[*exec.Cmd]func() error
}{readers: map[*exec.Cmd]func() error{}}

func testCheckCommandDiagnostics(cmd *exec.Cmd) error {
	testCommandDiagnostics.Lock()
	check := testCommandDiagnostics.readers[cmd]
	testCommandDiagnostics.Unlock()
	if check == nil {
		return fmt.Errorf("owned command diagnostics missing")
	}
	return check()
}
func registerTestCommand(t *testing.T, cmd *exec.Cmd, root string) {
	t.Helper()
	if log, ok := cmd.Stderr.(*os.File); ok {
		fd, err := syscall.Open(log.Name(), syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if err == nil {
			reader := os.NewFile(uintptr(fd), "owned command diagnostics")
			original, _ := log.Stat()
			actual, _ := reader.Stat()
			if original == nil || actual == nil || !os.SameFile(original, actual) {
				_ = reader.Close()
				t.Fatal("owned diagnostic file changed")
			}
			check := func() error { return testReadCommandDiagnostics(root, io.NewSectionReader(reader, 0, (4<<20)+1)) }
			testCommandDiagnostics.Lock()
			testCommandDiagnostics.readers[cmd] = check
			testCommandDiagnostics.Unlock()
			t.Cleanup(func() {
				defer reader.Close()
				if err := check(); err != nil {
					t.Error(err)
				}
			})
		}
	}

	if _, err := rememberTestChild(cmd.Process, os.Getpid(), cmd.Path, root, nil, true); err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		t.Fatal(err)
	}
}
func registerTestExternalChild(t *testing.T, pid, parent int, path, root string) {
	t.Helper()
	process, _ := os.FindProcess(pid)
	if _, err := rememberTestChild(process, parent, path, root, nil, false); err != nil {
		t.Fatal(err)
	}
}
func ownedTestRoot(t *testing.T, prefix string) string {
	t.Helper()
	root, err := os.MkdirTemp(os.TempDir(), prefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(filepath.Join(root, "manager.sock")) >= 100 {
		t.Fatal("test socket path too long")
	}
	identity, err := testRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	if testEnableRuntimeObserver != nil {
		testEnableRuntimeObserver(t, root)
	}
	t.Cleanup(func() {
		if testCollectRuntimeCreations != nil {
			if err := testCollectRuntimeCreations(root, true); err != nil {
				t.Error(err)
			}
		}
		testChildren.Lock()
		records := append([]*testChildRecord(nil), testChildren.records...)
		testChildren.Unlock()
		for _, r := range records {
			if r.Root == identity {
				if err := stopTestChild(r); err != nil {
					t.Error(err)
				}
			}
		}
		// Children recorded by our test-binary launcher retain the same private
		// root nonce across parent loss. This directory is exclusive to this run.
		if dir := os.Getenv("SUPERVISOR_TEST_OWNERSHIP_DIR"); dir != "" {
			files, _ := filepath.Glob(filepath.Join(dir, "created-*.json"))
			for _, file := range files {
				raw, err := os.ReadFile(file)
				if err != nil {
					t.Error(err)
					continue
				}
				var r testChildRecord
				if json.Unmarshal(raw, &r) != nil {
					t.Error("invalid owned ledger")
					continue
				}
				if r.Root == identity && r.PID != os.Getpid() {
					if err := stopTestChild(&r); err != nil {
						t.Error(err)
					}
				}
			}
		}
		if err := testFinalizeOwnedRoot(root, identity, t.Failed()); err != nil {
			t.Error(err)
		}
	})
	return root
}

func allTestCreationRecords() ([]*testChildRecord, error) {
	testChildren.Lock()
	records := append([]*testChildRecord(nil), testChildren.records...)
	testChildren.Unlock()
	if dir := os.Getenv("SUPERVISOR_TEST_OWNERSHIP_DIR"); dir != "" {
		files, err := filepath.Glob(filepath.Join(dir, "created-*.json"))
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			raw, err := os.ReadFile(file)
			if err != nil {
				return nil, err
			}
			var r testChildRecord
			if json.Unmarshal(raw, &r) != nil {
				return nil, fmt.Errorf("invalid creation ledger")
			}
			records = append(records, &r)
		}
	}
	return records, nil
}
func testKnownExecutableRecords(executable string) ([]*testChildRecord, error) {
	expected, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return nil, err
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(expected)))
	if testCollectRuntimeCreations != nil {
		if err := testCollectRuntimeCreations(root, false); err != nil {
			return nil, err
		}
	}
	records, err := allTestCreationRecords()
	if err != nil {
		return nil, err
	}
	var out []*testChildRecord
	seen := map[string]bool{}
	for _, r := range records {
		key := fmt.Sprintf("%d/%s", r.PID, r.Start)
		if r.Executable == expected && !seen[key] {
			seen[key] = true
			out = append(out, r)
		}
	}
	return out, nil
}
func testValidatedOwnedRecord(pid int, executable string) (*testChildRecord, error) {
	records, err := testKnownExecutableRecords(executable)
	if err != nil {
		return nil, err
	}
	for _, r := range records {
		if r.PID != pid {
			continue
		}
		current, live, err := testProcessIdentity(pid)
		if err != nil {
			return nil, err
		}
		if live && sameTestProcess(*r, current) {
			root, err := testRoot(r.Root.Path)
			if err != nil || root != r.Root {
				return nil, fmt.Errorf("owned root binding changed")
			}
			digest, err := testExecutableSHA(r.Executable)
			if err != nil {
				return nil, err
			}
			if digest != r.SHA256 {
				return nil, fmt.Errorf("owned executable bytes changed")
			}
			return r, nil
		}
	}
	return nil, fmt.Errorf("no matching retained creation identity")
}

func testExecutableSHA(path string) (string, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(fd), "known owned executable")
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 512<<20 {
		return "", fmt.Errorf("unsafe owned executable")
	}
	st := info.Sys().(*syscall.Stat_t)
	if st.Nlink != 1 {
		return "", fmt.Errorf("linked owned executable")
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, io.LimitReader(file, (512<<20)+1)); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func TestOwnedRootPreservesPreReceiptDiagnosticFailure(t *testing.T) {
	root, err := os.MkdirTemp(os.TempDir(), "preserve-unit-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	identity, err := testRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := testReadCommandDiagnostics(root, strings.NewReader("isolated test runtime creation observation incomplete phase=parent_identity error=validation_failure")); err == nil {
		t.Fatal("diagnostic failure ignored")
	}
	if err := testFinalizeOwnedRoot(root, identity, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); err != nil {
		t.Fatal("pre-receipt failure lost root evidence")
	}
}

func TestOwnedDiagnosticEnumsDoNotCopyRawText(t *testing.T) {
	for _, raw := range []string{
		"isolated test runtime creation observation incomplete phase=parent_identity error=validation_failure",
		"isolated test runtime creation observation incomplete phase=/private/secret error=token",
		"isolated test runtime creation observation incomplete phase=parent_identity error=validation_failure extra=secret",
	} {
		err := testReadCommandDiagnostics("unused-diagnostic-unit-root", strings.NewReader(raw))
		if err == nil {
			t.Fatal("diagnostic lost")
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "token") || strings.Contains(err.Error(), "/private") {
			t.Fatal("raw diagnostic escaped")
		}
		if !strings.Contains(raw, "secret") && !strings.Contains(err.Error(), "phase=parent_identity error=validation_failure") {
			t.Fatal("allowed diagnostic lost")
		}
	}
}

type testDiagnosticErrorReader struct{}

func (testDiagnosticErrorReader) Read([]byte) (int, error) {
	return 0, fmt.Errorf("private-path-and-token-must-not-escape")
}
func TestOwnedDiagnosticBoundAndIOFailurePreserveRoot(t *testing.T) {
	for _, input := range []io.Reader{strings.NewReader(strings.Repeat("x", (4<<20)+1)), testDiagnosticErrorReader{}} {
		root, err := os.MkdirTemp(os.TempDir(), "diagnostic-bound-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(root)
		identity, err := testRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		err = testReadCommandDiagnostics(root, input)
		if err == nil || err.Error() != "owned command diagnostics unreadable or oversized" {
			t.Fatal("non-generic diagnostic bound/read error")
		}
		if err := testFinalizeOwnedRoot(root, identity, false); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(root); err != nil {
			t.Fatal("diagnostic read failure removed root")
		}
	}
}
