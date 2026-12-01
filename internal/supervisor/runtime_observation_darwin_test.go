//go:build darwin

package supervisor

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"sluice/internal/fixturecoord"
	"sluice/internal/jsonstrict"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func enableTestRuntimeObservation(t *testing.T, root string) {
	t.Helper()
	identity, err := testRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"schema_version": 1, "nonce": identity.Nonce, "device": identity.Device, "inode": identity.Inode, "uid": os.Getuid(), "mode": 0700})
	if err := os.MkdirAll(filepath.Join(root, ".test-runtime-observations"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".test-runtime-observer.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}
func TestExplicitTestRuntimeRecordsDirectCreationBeforeStartReturns(t *testing.T) {
	opts := testOptions(t, nil)
	enableTestRuntimeObservation(t, opts.Paths.Root)
	server, _ := newTestServer(t, opts)
	child := startReadyCore(t, context.Background(), opts.Host)
	defer cleanupTestOwnedPID(t, int(child.PID))
	files, err := filepath.Glob(filepath.Join(opts.Paths.Root, ".test-runtime-observations", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("explicit test-runtime child was exposed without immediate creation receipt")
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "SUPERVISOR_HELPER") || strings.Contains(string(raw), "--config") {
		t.Fatal("observer leaked argv/environment")
	}
	_ = server
}

// Import only nonce-bound receipts written at actual direct creation. No
// process discovery or executable-prefix ownership is used.

// knownParentReceipt reports whether a receipt names this very test process
// as the parent. The go test binary was not created through this package's
// seams, so no ledger record exists for it, but the process is the authority
// on its own identity: matching PID, resolved executable and kernel birth
// prove the receipt observed exactly this parent.
func knownParentReceipt(receipt runtimeObservationReceipt) bool {
	if receipt.Parent.PID != os.Getpid() {
		return false
	}
	executable, err := os.Executable()
	if err != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		executable = resolved
	}
	if receipt.Parent.Executable != executable {
		return false
	}
	if testBirthStamp == nil {
		return false
	}
	birth, err := testBirthStamp(os.Getpid())
	return err == nil && receipt.Parent.Start == birth
}

func collectTestRuntimeCreations(root string, strict bool) error {
	return collectTestRuntimeCreationsFor(root, strict, nil)
}
func collectTestRuntimeCreationsFor(root string, strict bool, inspect func(runtimeObservationReceipt)) error {
	identity, err := testRoot(root)
	if err != nil {
		return err
	}
	rfd, sfd, marker, err := observationOpen(root)
	if err != nil {
		return err
	}
	defer unix.Close(rfd)
	defer unix.Close(sfd)
	if marker.Nonce != identity.Nonce || marker.Device != identity.Device || marker.Inode != identity.Inode {
		return fmt.Errorf("observer root nonce changed")
	}
	dup, err := unix.Dup(sfd)
	if err != nil {
		return err
	}
	directory := os.NewFile(uintptr(dup), "known observation directory")
	names, err := directory.Readdirnames(4097)
	_ = directory.Close()
	if err != nil && err != io.EOF {
		return err
	}
	if len(names) > 4096 {
		return fmt.Errorf("observation directory bound exceeded")
	}
	var pending []runtimeObservationReceipt
	for _, name := range names {
		if strings.HasSuffix(name, ".pending") {
			if strict {
				return fmt.Errorf("pending creation observation: tracking incomplete")
			}
			continue
		}
		stem := strings.TrimSuffix(name, ".json")
		decoded, err := hex.DecodeString(stem)
		if err != nil || len(decoded) != 16 || hex.EncodeToString(decoded) != stem || stem == name {
			return fmt.Errorf("unexpected observation object")
		}
		fd, err := unix.Openat(sfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		st, err := observationPrivateStat(fd, false)
		if err != nil || st.Size < 0 || st.Size > 64<<10 {
			_ = unix.Close(fd)
			return fmt.Errorf("unsafe observation receipt")
		}
		file := os.NewFile(uintptr(fd), "known creation receipt")
		raw, err := io.ReadAll(io.LimitReader(file, (64<<10)+1))
		_ = file.Close()
		if err != nil || len(raw) > 64<<10 || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
			return fmt.Errorf("invalid bounded creation receipt")
		}
		var receipt runtimeObservationReceipt
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&receipt) != nil || decoder.Decode(new(any)) != io.EOF {
			return fmt.Errorf("invalid exact creation receipt")
		}
		// The child writes the paths it observed, through whatever parent
		// symlink spelling its exec used; retained records carry resolved
		// paths. Normalize before any comparison or ledger ingestion, so one
		// executable never appears under two names. A defunct child's path
		// may no longer resolve and stays verbatim; a not_created receipt has
		// no child facts to normalize.
		if resolved, err := filepath.EvalSymlinks(receipt.Parent.Executable); err == nil {
			receipt.Parent.Executable = resolved
		}
		if receipt.Child != nil {
			if resolved, err := filepath.EvalSymlinks(receipt.Child.Executable); err == nil {
				receipt.Child.Executable = resolved
			}
		}
		if receipt.SchemaVersion != 1 || receipt.Root != identity.Path || receipt.Nonce != identity.Nonce || receipt.Marker != marker || (receipt.Role != "core" && receipt.Role != "successor") {
			return fmt.Errorf("runtime creation binding/schema changed")
		}
		if receipt.Parent.PID <= 0 || receipt.Parent.PGID <= 0 || receipt.Parent.UID != os.Getuid() || receipt.Parent.Start == "" || !filepath.IsAbs(receipt.Parent.Executable) || len(receipt.Parent.SHA256) != 64 {
			return fmt.Errorf("creation parent facts incomplete")
		}
		if receipt.Outcome == "not_created" && receipt.Tracking == "complete" && receipt.Child == nil {
			records, err := allTestCreationRecords()
			if err != nil {
				return err
			}
			known := knownParentReceipt(receipt)
			for _, record := range records {
				if record.PID == receipt.Parent.PID && record.Start == receipt.Parent.Start && record.Executable == receipt.Parent.Executable && record.SHA256 == receipt.Parent.SHA256 {
					known = true
				}
			}
			if !known {
				return fmt.Errorf("not-created observation parent missing")
			}
			continue
		}
		if receipt.Outcome != "started" || receipt.Tracking != "complete" || receipt.Child == nil {
			return fmt.Errorf("runtime creation tracking incomplete")
		}
		if receipt.Child.PID <= 0 || receipt.Parent.PID <= 0 || receipt.Child.PPID != receipt.Parent.PID || receipt.Child.UID != os.Getuid() || receipt.Parent.UID != os.Getuid() || receipt.Child.Start == "" || receipt.Parent.Start == "" || len(receipt.Child.SHA256) != 64 || len(receipt.Parent.SHA256) != 64 {
			return fmt.Errorf("runtime creation edge incomplete")
		}
		pending = append(pending, receipt)
	}
	if strict {
		logs, err := unix.Openat(rfd, "logs", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err == nil {
			defer unix.Close(logs)
			fd, err := unix.Openat(logs, managerSuccessorLogName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if err == nil {
				if _, err := observationPrivateStat(fd, false); err != nil {
					_ = unix.Close(fd)
					return err
				}
				file := os.NewFile(uintptr(fd), "known successor diagnostics")
				raw, err := io.ReadAll(io.LimitReader(file, (4<<20)+1))
				_ = file.Close()
				if err != nil || len(raw) > 4<<20 {
					return fmt.Errorf("successor diagnostics unreadable or oversized")
				}
				if bytes.Contains(raw, []byte("isolated test runtime creation observation incomplete")) {
					return fmt.Errorf("successor observation failed")
				}
			} else if err != unix.ENOENT {
				return err
			}
		} else if err != unix.ENOENT {
			return err
		}
	}

	receipts := append([]runtimeObservationReceipt(nil), pending...)
	for len(pending) > 0 {
		progress := false
		var next []runtimeObservationReceipt
		for _, receipt := range pending {
			records, err := allTestCreationRecords()
			if err != nil {
				return err
			}
			parentKnown := knownParentReceipt(receipt)
			already := false
			for _, record := range records {
				if record.PID == receipt.Parent.PID && record.Start == receipt.Parent.Start && record.UID == receipt.Parent.UID && record.Executable == receipt.Parent.Executable && record.SHA256 == receipt.Parent.SHA256 {
					parentKnown = true
				}
				if record.PID == receipt.Child.PID && record.Start == receipt.Child.Start {
					complete := record.SHA256 != "" && record.Executable != "" && record.Executable != "<defunct>"
					if complete {
						c := receipt.Child
						if record.PPID != c.PPID || record.PGID != c.PGID || record.UID != c.UID || record.Executable != c.Executable || record.SHA256 != c.SHA256 || record.Root != identity {
							return fmt.Errorf("conflicting complete creation facts")
						}
						already = true
					}
				}
			}
			if !parentKnown {
				next = append(next, receipt)
				continue
			}
			if already {
				progress = true
				continue
			}
			child := receipt.Child
			r := &testChildRecord{PID: child.PID, PPID: child.PPID, PGID: child.PGID, UID: child.UID, Start: child.Start, Executable: child.Executable, SHA256: child.SHA256, Root: identity, Creator: receipt.Parent.PID}
			r.process, _ = os.FindProcess(r.PID)
			if err := writeTestOwnership("created", r); err != nil {
				return err
			}
			testChildren.Lock()
			testChildren.records = append(testChildren.records, r)
			testChildren.Unlock()
			progress = true
		}
		if !progress {
			if strict {
				return fmt.Errorf("runtime creation parent missing from retained ledger")
			}
			break
		}
		pending = next
	}
	if inspect != nil {
		for _, receipt := range receipts {
			inspect(receipt)
		}
	}
	return nil
}

func testSourceCoreCreationMatches(receipt runtimeObservationReceipt, parent, child *testChildRecord, root testRootIdentity) bool {
	c := receipt.Child
	return receipt.Role == "core" && receipt.Outcome == "started" && receipt.Tracking == "complete" && receipt.Root == root.Path && receipt.Nonce == root.Nonce && c != nil &&
		receipt.Parent.PID == parent.PID && receipt.Parent.Start == parent.Start && receipt.Parent.UID == parent.UID && receipt.Parent.PGID == parent.PGID && receipt.Parent.Executable == parent.Executable && receipt.Parent.SHA256 == parent.SHA256 &&
		c.PID == child.PID && c.PPID == parent.PID && c.Start == child.Start && c.UID == child.UID && c.PGID == child.PGID && c.Executable == child.Executable && c.SHA256 == child.SHA256
}
func requireTestSourceCoreCreation(t *testing.T, command *exec.Cmd, root, executable string, corePID int) {
	t.Helper()
	if err := testCheckCommandDiagnostics(command); err != nil {
		t.Fatal(err)
	}
	identity, err := testRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := testValidatedOwnedRecord(command.Process.Pid, executable)
	if err != nil {
		t.Fatal(err)
	}
	child, err := testValidatedOwnedRecord(corePID, executable)
	if err != nil {
		t.Fatal(err)
	}
	if parent.Root != identity || child.Root != identity {
		t.Fatal("source creation root changed")
	}
	matched := false
	if err := collectTestRuntimeCreationsFor(root, true, func(receipt runtimeObservationReceipt) {
		if testSourceCoreCreationMatches(receipt, parent, child, identity) {
			matched = true
		}
	}); err != nil {
		t.Fatal(err)
	}
	if !matched {
		t.Fatal("exact source Core creation receipt missing before handoff")
	}
	if err := testCheckCommandDiagnostics(command); err != nil {
		t.Fatal(err)
	}
}
func TestSourceCoreReceiptCannotUseEmptyImportOrLateRecord(t *testing.T) {
	parent := &testChildRecord{PID: 1, Start: "a", UID: os.Getuid()}
	child := &testChildRecord{PID: 2, Start: "b", UID: os.Getuid()}
	root := testRootIdentity{Path: "/owned", Nonce: "nonce"}
	if testSourceCoreCreationMatches(runtimeObservationReceipt{}, parent, child, root) {
		t.Fatal("empty source evidence accepted")
	}
	receipt := runtimeObservationReceipt{Role: "core", Outcome: "started", Tracking: "complete", Root: root.Path, Nonce: root.Nonce, Parent: runtimeObservationProcess{PID: 1, Start: "a", UID: os.Getuid()}, Child: &runtimeObservationProcess{PID: 2, PPID: 1, Start: "different", UID: os.Getuid()}}
	if testSourceCoreCreationMatches(receipt, parent, child, root) {
		t.Fatal("different source birth accepted")
	}
	receipt.Child.Start = "b"
	if !testSourceCoreCreationMatches(receipt, parent, child, root) {
		t.Fatal("matching source evidence rejected")
	}
}

func TestRuntimeObservationNormalAndInvalidMarkers(t *testing.T) {
	for _, kind := range []string{"normal", "relative", "missing-home", "nonce", "extra", "symlink", "hardlink", "file-mode"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("ROUTER_TEST_INSTANCE", "1")
			root, err := os.MkdirTemp(os.TempDir(), "observer-unit-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			enableTestRuntimeObservation(t, root)
			marker := filepath.Join(root, runtimeObservationMarker)
			if kind == "normal" {
				if err := os.WriteFile(marker, []byte("not JSON"), 0600); err != nil {
					t.Fatal(err)
				}
				if newTestRuntimeObserver(false, root) != nil {
					t.Fatal("normal runtime inspected observer marker")
				}
				return
			}
			switch kind {
			case "relative":
				root = "relative-untrusted-observer-root"
			case "missing-home":
				t.Setenv("HOME", "")
			case "nonce":
				raw, _ := os.ReadFile(marker)
				var object map[string]any
				_ = json.Unmarshal(raw, &object)
				object["nonce"] = ""
				raw, _ = json.Marshal(object)
				_ = os.WriteFile(marker, raw, 0600)
			case "extra":
				raw, _ := os.ReadFile(marker)
				var object map[string]any
				_ = json.Unmarshal(raw, &object)
				object["sink_path"] = "unused"
				raw, _ = json.Marshal(object)
				_ = os.WriteFile(marker, raw, 0600)
			case "symlink":
				target := filepath.Join(root, "owned-marker-copy")
				raw, _ := os.ReadFile(marker)
				_ = os.WriteFile(target, raw, 0600)
				_ = os.Remove(marker)
				if err := os.Symlink(target, marker); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(marker, filepath.Join(root, "owned-marker-link")); err != nil {
					t.Fatal(err)
				}
			case "file-mode":
				if err := os.Chmod(marker, 0640); err != nil {
					t.Fatal(err)
				}

			}
			observer := newTestRuntimeObserver(true, root)
			if observer == nil || observer.err == nil {
				t.Fatal("unsafe observation marker accepted tracking")
			}
			// No process is launched for an invalid-marker test.
		})
	}
}
func TestObservationFailurePreservesStartedOutcome(t *testing.T) {
	opts := testOptions(t, nil)
	t.Cleanup(func() { cleanupTestHost(t, opts.Host) })
	child := startReadyCore(t, context.Background(), opts.Host)
	observer := &testRuntimeObserver{}
	attempt := &testRuntimeObservationAttempt{observer: observer, err: fmt.Errorf("synthetic observer failure")}
	process, _ := os.FindProcess(int(child.PID))
	if err := attempt.finish(runtimeObservationChild{pid: process.Pid, handle: process}, ""); err == nil || attempt.receipt.Outcome != "started" || attempt.receipt.Tracking != "incomplete" {
		t.Fatal("observer failure rewrote actual launch outcome")
	}
	if seen, err := opts.Host.Observe(context.Background()); err != nil || seen.State != ObservationRunning {
		t.Fatal("observer controlled lifecycle")
	}
}

func TestRuntimeObservationRejectsSpecialBits(t *testing.T) {
	for _, directory := range []bool{false, true} {
		mode := uint16(unix.S_IFREG | 0600)
		if directory {
			mode = unix.S_IFDIR | 0700
		}
		st := unix.Stat_t{Mode: mode, Uid: uint32(os.Getuid()), Nlink: 1}
		if !observationStatPrivate(st, directory) {
			t.Fatal("valid private stat rejected")
		}
		for _, extra := range []uint16{unix.S_ISUID, unix.S_ISGID, unix.S_ISVTX} {
			changed := st
			changed.Mode |= extra
			if observationStatPrivate(changed, directory) {
				t.Fatalf("special mode bit accepted: %o", extra)
			}
		}
	}
}

// realNotCreatedReceipt drives the real pending-to-final receipt writer and
// returns its complete not_created result, whose child facts are absent.
func realNotCreatedReceipt(t *testing.T) (string, runtimeObservationReceipt) {
	t.Helper()
	home := t.TempDir()
	root := filepath.Join(home, "runtime")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	// ValidateTestRuntimeRoot returns the resolved spelling; the observer must
	// receive the same root or it rejects the explicit test route.
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	t.Setenv("HOME", home)
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	enableTestRuntimeObservation(t, root)
	observer := newTestRuntimeObserver(true, root)
	if observer == nil || observer.err != nil {
		t.Fatalf("observer setup: %+v", observer)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	attempt := observer.begin("core", executable)
	if attempt == nil || attempt.err != nil {
		t.Fatalf("begin receipt: %+v", attempt)
	}
	if err := attempt.finish(runtimeObservationChild{}, executable); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(root, runtimeObservationDirectory, "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("real not_created receipt missing: %v %v", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var receipt runtimeObservationReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Outcome != "not_created" || receipt.Tracking != "complete" || receipt.Child != nil {
		t.Fatalf("real writer receipt is not complete not_created without child: %+v", receipt)
	}
	return root, receipt
}

func TestRuntimeImporterAcceptsNotCreatedReceiptWithoutChild(t *testing.T) {
	root, _ := realNotCreatedReceipt(t)
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%t", strict), func(t *testing.T) {
			if err := collectTestRuntimeCreations(root, strict); err != nil {
				t.Fatalf("complete not_created receipt without child rejected: %v", err)
			}
		})
	}
}

func TestRuntimeImporterRejectsNilChildWithInvalidOutcome(t *testing.T) {
	root, base := realNotCreatedReceipt(t)
	for i, tc := range []struct{ name, outcome, tracking string }{
		{"started-complete", "started", "complete"},
		{"not-created-incomplete", "not_created", "incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := base
			changed.Outcome, changed.Tracking = tc.outcome, tc.tracking
			raw, err := json.Marshal(changed)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, runtimeObservationDirectory, fmt.Sprintf("%032x.json", i+1))
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(path) })
			err = collectTestRuntimeCreations(root, true)
			if err == nil || err.Error() != "runtime creation tracking incomplete" {
				t.Fatalf("invalid nil-child receipt = %v, want tracking incomplete error", err)
			}
		})
	}
}

func TestRuntimeImporterRejectsPendingAndUnsafeObjects(t *testing.T) {
	for _, kind := range []string{"pending-empty", "pending-complete-looking", "symlink", "hardlink", "oversize", "unknown", "duplicate"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("ROUTER_TEST_INSTANCE", "1")
			root, err := os.MkdirTemp(os.TempDir(), "import-unit-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			enableTestRuntimeObservation(t, root)
			path := filepath.Join(root, runtimeObservationDirectory, strings.Repeat("a", 32)+".json")
			raw := []byte(`{"schema_version":1}`)
			switch kind {
			case "pending-empty":
				path = strings.TrimSuffix(path, ".json") + ".pending"
				raw = nil
			case "pending-complete-looking":
				path = strings.TrimSuffix(path, ".json") + ".pending"
				raw = []byte(`{"tracking":"complete","outcome":"started"}`)
			case "oversize":
				raw = bytes.Repeat([]byte("x"), (64<<10)+1)
			case "unknown":
				raw = []byte(`{"schema_version":1,"foreign":true}`)
			case "duplicate":
				raw = []byte(`{"schema_version":1,"schema_version":1}`)
			}
			if kind == "symlink" {
				target := filepath.Join(root, "owned-data")
				_ = os.WriteFile(target, raw, 0600)
				err = os.Symlink(target, path)
			} else {
				err = os.WriteFile(path, raw, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if kind == "hardlink" {
				if err := os.Link(path, filepath.Join(root, "owned-data-link")); err != nil {
					t.Fatal(err)
				}
			}
			if err := collectTestRuntimeCreations(root, true); err == nil {
				t.Fatal("unsafe or pending creation data accepted")
			}
		})
	}
}

func TestRuntimeImporterRejectsOversizedSuccessorDiagnostics(t *testing.T) {
	root, err := os.MkdirTemp(os.TempDir(), "diagnostic-import-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	enableTestRuntimeObservation(t, root)
	logs := filepath.Join(root, "logs")
	if err := os.Mkdir(logs, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logs, managerSuccessorLogName), bytes.Repeat([]byte("x"), (4<<20)+1), 0600); err != nil {
		t.Fatal(err)
	}
	err = collectTestRuntimeCreations(root, true)
	if err == nil || err.Error() != "successor diagnostics unreadable or oversized" {
		t.Fatal("oversized successor diagnostics accepted or raw error returned")
	}
}

func TestRuntimeObservationCommDecoding(t *testing.T) {
	maximum := bytes.Repeat([]byte("m"), len((unix.KinfoProc{}).Proc.P_comm))
	for _, tc := range []struct {
		name string
		raw  []byte
		want string
	}{
		{"short", []byte("router"), "router"},
		{"zero tail", append([]byte("router"), make([]byte, 10)...), "router"},
		{"nonzero after first NUL", []byte("router\x00stale-tail"), "router"},
		{"maximum array", maximum, string(maximum)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := observationCommName(tc.raw); got != tc.want {
				t.Fatalf("decoded fixed process name = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestKnownExecutableLookupImportsRealSourceCreation(t *testing.T) {
	opts := testOptions(t, nil)
	_, _ = newTestServer(t, opts)
	t.Cleanup(func() { cleanupTestHost(t, opts.Host) }) // independent direct owner survives RED
	directory := filepath.Join(opts.Paths.Root, "versions", "wiring")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "router")
	if err := os.WriteFile(path, raw, 0700); err != nil {
		t.Fatal(err)
	}
	heartbeat := filepath.Join(opts.Paths.Root, "wiring-heartbeat")
	spec := helperCoreSpec(t, heartbeat, false)
	spec.Path = path
	child, err := opts.Host.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, func() bool { _, err := os.Stat(heartbeat); return err == nil })
	// Retain original direct handles and durable ledger untouched for cleanup,
	// while removing their visibility from this one lookup. A late snapshot or
	// the direct recorder cannot satisfy the automatic source-import assertion.
	testChildren.Lock()
	saved := append([]*testChildRecord(nil), testChildren.records...)
	var expected *testChildRecord
	parentAnchor := false
	filtered := make([]*testChildRecord, 0, len(saved))
	for _, r := range saved {
		if r.PID == os.Getpid() && r.Start != "" && len(r.SHA256) == 64 && filepath.IsAbs(r.Executable) && r.UID == os.Getuid() {
			parentAnchor = true
		}
		if r.PID == int(child.PID) {
			expected = r
		} else {
			filtered = append(filtered, r)
		}
	}
	testChildren.records = filtered
	testChildren.Unlock()
	defer func() { testChildren.Lock(); testChildren.records = saved; testChildren.Unlock() }()
	if expected == nil || !parentAnchor {
		t.Fatal("independent child owner or retained real parent anchor missing")
	}
	t.Setenv("SUPERVISOR_TEST_OWNERSHIP_DIR", t.TempDir())
	records, err := testKnownExecutableRecords(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		if r.PID == expected.PID && r.PPID == expected.PPID && r.PGID == expected.PGID && r.UID == expected.UID && r.Start == expected.Start && r.Executable == expected.Executable && r.SHA256 == expected.SHA256 && r.Root == expected.Root && r.host == nil {
			return
		}
	}
	t.Fatal("existing executable lookup did not import exact real source-created child")
}

// This outer owner captures a real live child before requesting its terminal
// state. The recorder-under-test gets a separate scratch ledger afterward.
func knownTerminalSourceHelper(t *testing.T) (*ProcessHost, *testChildRecord) {
	t.Helper()
	opts := testOptions(t, nil)
	server, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupTestHost(t, opts.Host)
		_ = server.Close()
		_ = server.WaitWorkers(context.Background())
	})
	directory := filepath.Join(opts.Paths.Root, "versions", "terminal")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "router")
	if err := os.WriteFile(path, raw, 0700); err != nil {
		t.Fatal(err)
	}
	heartbeat := filepath.Join(opts.Paths.Root, "terminal-heartbeat")
	spec := helperCoreSpec(t, heartbeat, false)
	spec.Path = path
	spec.Env = append(spec.Env, "SUPERVISOR_HELPER_ROOT="+opts.Paths.Root)
	child, err := opts.Host.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, func() bool { _, err := os.Stat(heartbeat); return err == nil })
	owner, err := testValidatedOwnedRecord(int(child.PID), path)
	if err != nil {
		t.Fatal(err)
	}
	if owner.host != opts.Host || owner.process == nil || len(owner.SHA256) != 64 {
		t.Fatal("independent live direct authority missing")
	}
	if err := owner.process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, func() bool {
		r, live, err := testProcessIdentity(owner.PID)
		return err == nil && live && r.Start == owner.Start && strings.HasPrefix(r.State, "Z")
	})
	return opts.Host, owner
}
func terminalScratchView(t *testing.T, owner *testChildRecord, partial bool) func() {
	t.Helper()
	scratch, err := os.MkdirTemp(owner.Root.Path, "scratch-ledger-")
	if err != nil {
		t.Fatal(err)
	}
	previous, exists := os.LookupEnv("SUPERVISOR_TEST_OWNERSHIP_DIR")
	testChildren.Lock()
	saved := append([]*testChildRecord(nil), testChildren.records...)
	filtered := make([]*testChildRecord, 0, len(saved))
	parent := false
	for _, r := range saved {
		if r.PID == os.Getpid() && r.Start != "" && len(r.SHA256) == 64 {
			parent = true
		}
		if r.PID != owner.PID {
			filtered = append(filtered, r)
		}
	}
	if partial {
		p := *owner
		p.Executable = "<defunct>"
		p.SHA256 = ""
		p.State = "Z"
		p.host = nil
		p.process = nil
		filtered = append(filtered, &p)
	}
	testChildren.records = filtered
	testChildren.Unlock()
	restore := func() {
		if exists {
			_ = os.Setenv("SUPERVISOR_TEST_OWNERSHIP_DIR", previous)
		} else {
			_ = os.Unsetenv("SUPERVISOR_TEST_OWNERSHIP_DIR")
		}
		testChildren.Lock()
		testChildren.records = saved
		testChildren.Unlock()
	}
	if err := os.Setenv("SUPERVISOR_TEST_OWNERSHIP_DIR", scratch); err != nil {
		restore()
		t.Fatal(err)
	}
	if !parent {
		restore()
		t.Fatal("real retained parent anchor missing")
	}
	return restore
}
func TestFastExitedDirectChildKeepsKnownLaunchFacts(t *testing.T) {
	host, owner := knownTerminalSourceHelper(t)
	restore := terminalScratchView(t, owner, false)
	defer restore()
	observed, err := rememberTestChild(owner.process, os.Getpid(), owner.Executable, owner.Root.Path, host, true)
	if err != nil {
		t.Fatal(err)
	}
	if observed.State != "Z" || observed.Start != owner.Start || observed.Executable != owner.Executable || observed.SHA256 != owner.SHA256 || observed.Root != owner.Root {
		t.Fatalf("terminal direct launch facts incomplete: %+v", observed)
	}
}
func TestCompleteSourceCreationIsNotMaskedByPartialDirectRecord(t *testing.T) {
	_, owner := knownTerminalSourceHelper(t)
	restore := terminalScratchView(t, owner, true)
	defer restore()
	records, err := testKnownExecutableRecords(owner.Executable)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		if r.PID == owner.PID && r.Start == owner.Start && r.PPID == owner.PPID && r.PGID == owner.PGID && r.UID == owner.UID && r.SHA256 == owner.SHA256 && r.Executable == owner.Executable && r.Root == owner.Root && r.host == nil {
			return
		}
	}
	t.Fatal("complete actual source event hidden by partial PID/birth record")
}

func TestHelperOwnershipRootBinding(t *testing.T) {
	for _, mode := range []string{"server", "plain", "versioned-source"} {
		t.Run(mode, func(t *testing.T) {
			opts := testOptions(t, nil)
			if mode != "plain" {
				server, err := NewServer(opts)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = server.Close(); _ = server.WaitWorkers(context.Background()) })
			}
			t.Cleanup(func() { cleanupTestHost(t, opts.Host) })
			// The helper child self-acknowledges its ownership root as the
			// ledger directory's parent; keep that parent Paths.Root so the
			// direct record and the child's own record name one root.
			ledger := filepath.Join(opts.Paths.Root, "ownership-ledger")
			if err := os.MkdirAll(ledger, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("SUPERVISOR_TEST_OWNERSHIP_DIR", ledger)
			heartbeat := filepath.Join(opts.Paths.Root, "binding-heartbeat")
			spec := helperCoreSpec(t, heartbeat, false)
			if mode == "versioned-source" {
				directory := filepath.Join(opts.Paths.Root, "versions", "binding")
				if err := os.MkdirAll(directory, 0700); err != nil {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(spec.Path)
				if err != nil {
					t.Fatal(err)
				}
				spec.Path = filepath.Join(directory, "router")
				if err := os.WriteFile(spec.Path, raw, 0700); err != nil {
					t.Fatal(err)
				}
			}
			child, err := opts.Host.Start(context.Background(), spec)
			if err != nil {
				t.Fatal(err)
			}
			waitFor(t, 10*time.Second, func() bool { _, err := os.Stat(heartbeat); return err == nil })
			root, err := testRoot(opts.Paths.Root)
			if err != nil {
				t.Fatal(err)
			}
			records, err := allTestCreationRecords()
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, r := range records {
				if r.PID == int(child.PID) {
					count++
					if r.Root != root {
						t.Fatal("same child direct/self ownership roots differ")
					}
				}
			}
			if count < 2 {
				t.Fatal("direct and child self-ACK root observations missing")
			}
			if mode != "plain" {
				matched := false
				if err := collectTestRuntimeCreationsFor(opts.Paths.Root, true, func(receipt runtimeObservationReceipt) {
					if receipt.Child != nil && receipt.Child.PID == int(child.PID) && receipt.Root == root.Path && receipt.Nonce == root.Nonce {
						matched = true
					}
				}); err != nil {
					t.Fatal(err)
				}
				if !matched {
					t.Fatal("same child source runtime root differs")
				}
			}
		})
	}
}
func TestHelperRootBindingRejectsContradictoryVersionsWithoutStart(t *testing.T) {
	first, second := ownedTestRoot(t, "binding-a-"), ownedTestRoot(t, "binding-b-")
	spec := helperCoreSpec(t, filepath.Join(second, "hb"), false)
	spec.Path = filepath.Join(first, "versions", "binding", "router")
	if _, err := testRecordRoot(spec); err == nil {
		t.Fatal("contradictory helper and fixed versions roots accepted")
	}
}
func TestAttachedReadyCoreUsesUniqueHeartbeat(t *testing.T) {
	opts := testOptions(t, nil)
	server, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupTestHost(t, opts.Host)
		_ = server.Close()
		_ = server.WaitWorkers(context.Background())
	})
	if err := os.WriteFile(filepath.Join(opts.Paths.Root, "hb"), []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	first := startReadyCore(t, context.Background(), opts.Host)
	paths, err := filepath.Glob(filepath.Join(opts.Paths.Root, "hb-*"))
	if err != nil || len(paths) != 1 {
		t.Fatal("first readiness did not use a unique runtime heartbeat")
	}
	old := paths[0]
	if !cleanupTestOwnedPID(t, int(first.PID)) {
		t.Fatal("first direct child cleanup failed")
	}
	_ = startReadyCore(t, context.Background(), opts.Host)
	paths, err = filepath.Glob(filepath.Join(opts.Paths.Root, "hb-*"))
	if err != nil || len(paths) != 2 {
		t.Fatal("second readiness reused old heartbeat")
	}
	found := false
	for _, path := range paths {
		if path != old {
			found = true
		}
	}
	if !found {
		t.Fatal("fresh readiness name missing")
	}
}

func TestLateSnapshotKeepsObservedParentAndRequiresOriginalEdge(t *testing.T) {
	_, owner := knownTerminalSourceHelper(t)
	snapshot := *owner
	snapshot.PPID = 1
	if testSnapshotHasCreationEdge(&snapshot, nil) {
		t.Fatal("late snapshot became authority without an original edge")
	}
	if !testSnapshotHasCreationEdge(&snapshot, []*testChildRecord{owner}) {
		t.Fatal("full original direct edge not recognized")
	}
	if snapshot.PPID != 1 {
		t.Fatal("late observed PPID was rewritten")
	}
	snapshot.Start += "changed"
	if testSnapshotHasCreationEdge(&snapshot, []*testChildRecord{owner}) {
		t.Fatal("PID-only late snapshot match accepted")
	}
}

func TestCreationCustodyReleasesOnObserverErrorAndKeepsIndependentHandle(t *testing.T) {
	opts := testOptions(t, nil)
	observer := newTestRuntimeObserver(true, opts.Paths.Root)
	observer.err = fmt.Errorf("expected observation error")
	opts.Host.setTestRuntimeObserver(observer)
	spec := helperCoreSpec(t, filepath.Join(opts.Paths.Root, "hb"), false)
	var owner *testChildRecord
	var originalChild *os.Process
	var generation uint64
	opts.Host.testCreationCapture = func(pid int) {
		// Capture this successful constructor's original capability while the
		// creation fence still holds; the reported number grants no authority.
		opts.Host.mu.Lock()
		originalChild, generation = opts.Host.child, opts.Host.creationGeneration
		opts.Host.mu.Unlock()
		if originalChild == nil || originalChild.Pid != pid {
			panic("original direct creator capability missing")
		}
		var err error
		// Independent direct owner: unresolved Host custody must stay fenced.
		owner, err = rememberTestChild(originalChild, os.Getpid(), spec.Path, opts.Paths.Root, nil, true)
		if err != nil {
			panic(err)
		}
	}
	original := processHostAfterStart
	processHostAfterStart = func(h *ProcessHost, p *os.Process, id ChildIdentity, spec LaunchSpec) {
		if h != opts.Host {
			original(h, p, id, spec)
		}
	}
	defer func() { processHostAfterStart = original }()
	id, err := opts.Host.Start(context.Background(), spec)
	joined := false
	cleanup := func() {
		if joined || owner == nil {
			return
		}
		if err := stopTestChild(owner); err != nil {
			t.Error(err)
			return
		}
		joined = true
		// Only this creator's proved terminal join permits closing its retained
		// origins. Leave production's unresolved authority fence intact.
		opts.Host.mu.Lock()
		retained := opts.Host.unresolved
		valid := retained != nil && retained.child == originalChild && retained.generation == generation
		opts.Host.mu.Unlock()
		if !valid || retained.stdio == nil {
			t.Error("original unresolved resource binding changed; preserved")
			return
		}
		retained.stdio.close()
	}
	t.Cleanup(cleanup)
	if !errors.Is(err, fixturecoord.ErrStartedUntracked) || owner == nil {
		t.Fatalf("started child with failed observation = %+v %v", id, err)
	}
	opts.Host.mu.Lock()
	held := opts.Host.activeCreation != nil
	opts.Host.mu.Unlock()
	if held {
		t.Fatal("observation error stranded custody")
	}
	if !observer.trackingIncomplete() || len(observer.failedFacts) != 1 || observer.failedFacts[0].Outcome != "started" || observer.failedFacts[0].Child.PID != int(id.PID) {
		t.Fatal("observation error erased actual started classification")
	}
	if len(observer.retained) != 1 || observer.retained[0] != originalChild {
		t.Fatal("observer did not retain the original direct creator capability")
	}
	cleanup()
	if !joined {
		t.Fatal("independent creator did not affirmatively join its child")
	}
}
func TestObservationRecordsSuccessfulStartBeforeIdentityValidationError(t *testing.T) {
	opts := testOptions(t, nil)
	host, err := NewProcessHost(ProcessHostOptions{Verify: func(string) error { return nil }, Now: func() time.Time { return time.Unix(0, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	observer := newTestRuntimeObserver(true, opts.Paths.Root)
	host.setTestRuntimeObserver(observer)
	spec := helperCoreSpec(t, filepath.Join(opts.Paths.Root, "hb"), false)
	var owner *testChildRecord
	host.testCreationCapture = func(pid int) {
		process, _ := os.FindProcess(pid)
		var err error
		owner, err = rememberTestChild(process, os.Getpid(), spec.Path, opts.Paths.Root, nil, true)
		if err != nil {
			panic(err)
		}
	}
	_, err = host.Start(context.Background(), spec)
	if !errors.Is(err, ErrProcessNotRunning) || owner == nil {
		t.Fatalf("late identity validation = %v", err)
	}
	host.mu.Lock()
	held := host.activeCreation != nil
	host.mu.Unlock()
	if held {
		t.Fatal("validation error stranded custody")
	}
	matched := false
	if err := collectTestRuntimeCreationsFor(opts.Paths.Root, true, func(receipt runtimeObservationReceipt) {
		if receipt.Outcome == "started" && receipt.Child != nil && receipt.Child.PID == owner.PID {
			matched = true
		}
	}); err != nil {
		t.Fatal(err)
	}
	if !matched {
		t.Fatal("successful Start mislabeled not_created after validation error")
	}
	if err := stopTestChild(owner); err != nil {
		t.Fatal(err)
	}
}
