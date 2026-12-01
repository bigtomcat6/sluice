//go:build darwin

package supervisor

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"sluice/internal/jsonstrict"
)

// Darwin's fixed kernel process state and flag values. Verified against
// <MacOSX.sdk>/usr/include/sys/proc.h: SZOMB is 5 and P_WEXIT is 0x00002000.
// P_WEXIT is the XNU "working on exiting" flag, so it is only consulted at the
// exact ps "(basename)" projection and never from ps state or parentheses.
const (
	testPStatZombie = int8(5)
	testPFlagWExit  = int32(0x00002000)
)

type testExitSnapshot struct {
	PID, PPID, PGID, UID int
	Start, Comm          string
	Stat                 int8
	Flag                 int32
}

func (s testExitSnapshot) exiting() bool {
	return s.Stat == testPStatZombie || s.Flag&testPFlagWExit != 0
}

// testPlaceholderReceiptFacts is one read-only, strictly decoded creation
// receipt for the observed child, plus the parent record that produced it.
type testPlaceholderReceiptFacts struct {
	Receipt runtimeObservationReceipt
	Root    testRootIdentity
	Marker  runtimeObservationMarkerData
	Parent  testChildRecord
}

type testPlaceholderReceiptFn func(string, testChildRecord) (testPlaceholderReceiptFacts, error)

func testPlaceholderCustody(h *ProcessHost, child *os.Process, createdIdentity ChildIdentity) error {
	if h == nil || child == nil {
		return errors.New("placeholder: missing direct child")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.unresolved != nil {
		return errors.New("placeholder: unresolved creation")
	}
	if h.child != child || h.reaped {
		return errors.New("placeholder: retained child changed or reaped")
	}
	if createdIdentity.PID != uint32(child.Pid) || h.ownership != createdIdentity {
		return errors.New("placeholder: ownership identity changed")
	}
	if h.activeCreation == nil || h.activeCreation.pid != child.Pid ||
		h.activeCreation.generation != h.creationGeneration || !h.creationInFlightLocked() {
		return errors.New("placeholder: creation generation changed")
	}
	return nil
}

func testPlaceholderFactsMatch(observed testChildRecord, native testExitSnapshot, facts testPlaceholderReceiptFacts, expectedPath, digest string) error {
	if observed.ExitedBeforeIdentity || observed.PID <= 0 || observed.PPID != os.Getpid() ||
		observed.UID != os.Getuid() || observed.Start == "" {
		return errors.New("placeholder: observation incomplete")
	}
	if !testClearExitPlaceholder(observed.Executable, expectedPath) {
		return errors.New("placeholder: not the clear exit projection")
	}
	if len(digest) != 64 {
		return errors.New("placeholder: fixed digest incomplete")
	}
	if native.PID != observed.PID || native.PPID != observed.PPID || native.PGID != observed.PGID ||
		native.UID != observed.UID || native.Start != observed.Start {
		return errors.New("placeholder: native identity changed")
	}
	if !native.exiting() {
		return errors.New("placeholder: native process is not exiting")
	}
	if native.Comm != filepath.Base(expectedPath) {
		return errors.New("placeholder: native executable name changed")
	}
	receipt := facts.Receipt
	if receipt.SchemaVersion != 1 || receipt.Root != facts.Root.Path || receipt.Nonce != facts.Root.Nonce ||
		receipt.Marker != facts.Marker {
		return errors.New("placeholder: receipt root binding changed")
	}
	if receipt.Role != "core" || receipt.Outcome != "started" || receipt.Tracking != "complete" {
		return errors.New("placeholder: receipt is not a complete creation")
	}
	if receipt.Child == nil {
		return errors.New("placeholder: receipt child missing")
	}
	child := receipt.Child
	if child.PID != observed.PID || child.PPID != observed.PPID || child.PGID != observed.PGID ||
		child.UID != observed.UID || child.Start != observed.Start {
		return errors.New("placeholder: receipt child identity changed")
	}
	if child.Executable != expectedPath || child.SHA256 != digest {
		return errors.New("placeholder: receipt fixed launch bytes changed")
	}
	parent := facts.Parent
	if receipt.Parent.PID != observed.PPID || receipt.Parent.UID != observed.UID ||
		receipt.Parent.PID != parent.PID || receipt.Parent.Start != parent.Start ||
		receipt.Parent.UID != parent.UID || receipt.Parent.PGID != parent.PGID ||
		receipt.Parent.Executable != parent.Executable || receipt.Parent.SHA256 != parent.SHA256 {
		return errors.New("placeholder: receipt parent edge changed")
	}
	if parent.PID != os.Getpid() || parent.UID != os.Getuid() || parent.Start == "" ||
		!filepath.IsAbs(parent.Executable) || len(parent.SHA256) != 64 {
		return errors.New("placeholder: parent record incomplete")
	}
	return nil
}

func testDarwinExitSnapshot(pid int) (testExitSnapshot, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return testExitSnapshot{}, err
	}
	commBytes := make([]byte, len(info.Proc.P_comm))
	for i, v := range info.Proc.P_comm {
		commBytes[i] = byte(v)
	}
	return testExitSnapshot{
		PID: pid, PPID: int(info.Eproc.Ppid), PGID: int(info.Eproc.Pgid), UID: int(info.Eproc.Ucred.Uid),
		Start: fmt.Sprintf("%d.%06d", info.Proc.P_starttime.Sec, info.Proc.P_starttime.Usec),
		Comm:  observationCommName(commBytes), Stat: info.Proc.P_stat, Flag: info.Proc.P_flag,
	}, nil
}

// testReadPlaceholderReceipt reuses the existing strict observation binding and
// receipt shape without importing or publishing anything. A pending receipt is
// incomplete evidence and is refused rather than treated as an absent record.
func testReadPlaceholderReceipt(root string, observed testChildRecord) (testPlaceholderReceiptFacts, error) {
	var facts testPlaceholderReceiptFacts
	identity, err := testRoot(root)
	if err != nil {
		return facts, err
	}
	rfd, sfd, marker, err := observationOpen(root)
	if err != nil {
		return facts, err
	}
	defer unix.Close(rfd)
	defer unix.Close(sfd)
	if marker.Nonce != identity.Nonce || marker.Device != identity.Device || marker.Inode != identity.Inode {
		return facts, errors.New("placeholder: observer root marker changed")
	}
	dup, err := unix.Dup(sfd)
	if err != nil {
		return facts, err
	}
	directory := os.NewFile(uintptr(dup), "placeholder receipt directory")
	names, err := directory.Readdirnames(4097)
	_ = directory.Close()
	if err != nil && err != io.EOF {
		return facts, err
	}
	if len(names) > 4096 {
		return facts, errors.New("placeholder: receipt directory bound exceeded")
	}
	var matches []runtimeObservationReceipt
	for _, name := range names {
		if strings.HasSuffix(name, ".pending") {
			return facts, errors.New("placeholder: incomplete creation observation")
		}
		stem := strings.TrimSuffix(name, ".json")
		decoded, err := hex.DecodeString(stem)
		if err != nil || len(decoded) != 16 || hex.EncodeToString(decoded) != stem || stem == name {
			return facts, errors.New("placeholder: unexpected observation object")
		}
		fd, err := unix.Openat(sfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return facts, err
		}
		st, err := observationPrivateStat(fd, false)
		if err != nil || st.Size < 0 || st.Size > 64<<10 {
			_ = unix.Close(fd)
			return facts, errors.New("placeholder: unsafe creation receipt")
		}
		file := os.NewFile(uintptr(fd), "placeholder creation receipt")
		raw, err := io.ReadAll(io.LimitReader(file, (64<<10)+1))
		_ = file.Close()
		if err != nil || len(raw) > 64<<10 || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
			return facts, errors.New("placeholder: invalid creation receipt")
		}
		var receipt runtimeObservationReceipt
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&receipt) != nil || decoder.Decode(new(any)) != io.EOF {
			return facts, errors.New("placeholder: invalid exact creation receipt")
		}
		if receipt.SchemaVersion != 1 || receipt.Root != identity.Path || receipt.Nonce != identity.Nonce ||
			receipt.Marker != marker || receipt.Role != "core" {
			return facts, errors.New("placeholder: creation receipt binding changed")
		}
		if receipt.Parent.PID <= 0 || receipt.Parent.PGID <= 0 || receipt.Parent.UID != os.Getuid() ||
			receipt.Parent.Start == "" || !filepath.IsAbs(receipt.Parent.Executable) || len(receipt.Parent.SHA256) != 64 {
			return facts, errors.New("placeholder: creation parent incomplete")
		}
		if receipt.Outcome == "not_created" && receipt.Tracking == "complete" && receipt.Child == nil {
			continue
		}
		if receipt.Outcome != "started" || receipt.Tracking != "complete" || receipt.Child == nil {
			return facts, errors.New("placeholder: creation tracking incomplete")
		}
		if receipt.Child.PID <= 0 || receipt.Child.PPID != receipt.Parent.PID ||
			receipt.Child.UID != os.Getuid() || receipt.Child.Start == "" || len(receipt.Child.SHA256) != 64 {
			return facts, errors.New("placeholder: creation child incomplete")
		}
		if receipt.Child.PID == observed.PID && receipt.Child.Start == observed.Start {
			matches = append(matches, receipt)
		}
	}
	if len(matches) != 1 {
		return facts, errors.New("placeholder: matching creation receipt missing or ambiguous")
	}
	receipt := matches[0]
	findParent := func(records []*testChildRecord) bool {
		for _, record := range records {
			if record.PID == receipt.Parent.PID && record.Start == receipt.Parent.Start &&
				record.UID == receipt.Parent.UID && record.PGID == receipt.Parent.PGID &&
				record.Executable == receipt.Parent.Executable && record.SHA256 == receipt.Parent.SHA256 {
				facts.Parent = *record
				return true
			}
		}
		return false
	}
	testChildren.Lock()
	records := append([]*testChildRecord(nil), testChildren.records...)
	testChildren.Unlock()
	found := findParent(records)
	if !found {
		records, err = allTestCreationRecords()
		if err != nil {
			return facts, err
		}
		found = findParent(records)
	}
	if !found {
		// Without a private ownership ledger the init snapshot is intentionally
		// absent. The receipt still names this process as its parent, so compare
		// it with one fresh observation of the current test process rather than
		// requiring an environment variable or granting any child authority.
		current, err := testCurrentTestParentRecord()
		if err != nil {
			return facts, err
		}
		if current.PID != receipt.Parent.PID || current.Start != receipt.Parent.Start ||
			current.UID != receipt.Parent.UID || current.PGID != receipt.Parent.PGID ||
			current.Executable != receipt.Parent.Executable || current.SHA256 != receipt.Parent.SHA256 {
			return facts, errors.New("placeholder: creation parent record missing")
		}
		facts.Parent = current
	}
	facts.Receipt = receipt
	facts.Root = identity
	facts.Marker = marker
	return facts, nil
}

func testCurrentTestParentRecord() (testChildRecord, error) {
	r, live, err := testProcessIdentity(os.Getpid())
	if err != nil || !live || r.PID != os.Getpid() || r.UID != os.Getuid() || r.Start == "" {
		return testChildRecord{}, errors.New("placeholder: current parent observation incomplete")
	}
	executable, err := os.Executable()
	if err != nil {
		return testChildRecord{}, err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return testChildRecord{}, err
	}
	digest, err := testExecutableSHA(executable)
	if err != nil {
		return testChildRecord{}, err
	}
	r.Executable = executable
	r.SHA256 = digest
	return r, nil
}

// testPlaceholderExitProof reads one fresh native snapshot and one complete
// creation receipt, then rechecks the original creation custody after all I/O.
// The two kernel reads are never mixed silently: the native birth must equal the
// observation start, which was itself derived from the earlier fresh kinfo read.
func testPlaceholderExitProof(h *ProcessHost, child *os.Process, createdIdentity ChildIdentity, observed testChildRecord, root, expectedPath, digest string, nativeFn func(int) (testExitSnapshot, error), receiptFn testPlaceholderReceiptFn) error {
	if err := testPlaceholderCustody(h, child, createdIdentity); err != nil {
		return err
	}
	if observed.PID != child.Pid {
		return errors.New("placeholder: observation PID changed")
	}
	native, err := nativeFn(child.Pid)
	if err != nil {
		return err
	}
	facts, err := receiptFn(root, observed)
	if err != nil {
		return err
	}
	if err := testPlaceholderFactsMatch(observed, native, facts, expectedPath, digest); err != nil {
		return err
	}
	currentDigest, err := testExecutableSHA(expectedPath)
	if err != nil || currentDigest != digest {
		return errors.New("placeholder: fixed launch bytes changed during proof")
	}
	return testPlaceholderCustody(h, child, createdIdentity)
}

func testPlaceholderExitProofHook(h *ProcessHost, child *os.Process, createdIdentity ChildIdentity, observed testChildRecord, root, expectedPath, digest string) error {
	if err := testPlaceholderExitProof(h, child, createdIdentity, observed, root, expectedPath, digest, testDarwinExitSnapshot, testReadPlaceholderReceipt); err != nil {
		// The recorder error is surfaced to a test panic. Keep it fixed so a
		// rejected proof cannot leak a private root, receipt or process detail.
		return errors.New("exit placeholder proof rejected")
	}
	return nil
}

func testPlaceholderReplay(t *testing.T) (testChildRecord, testExitSnapshot, testPlaceholderReceiptFacts, string, string) {
	t.Helper()
	expected := filepath.Join(t.TempDir(), "versions", "replay", "router")
	if err := os.MkdirAll(filepath.Dir(expected), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(expected, []byte("fixed-launch-bytes"), 0o700); err != nil {
		t.Fatal(err)
	}
	digest, err := testExecutableSHA(expected)
	if err != nil {
		t.Fatal(err)
	}
	parent := testChildRecord{
		PID: os.Getpid(), PPID: os.Getppid(), PGID: 501, UID: os.Getuid(), Start: "100.000001",
		Executable: filepath.Join(t.TempDir(), "supervisor.test"), SHA256: strings.Repeat("b", 64),
	}
	observed := testChildRecord{
		PID: 4242, PPID: os.Getpid(), PGID: 4242, UID: os.Getuid(), Start: "200.000002",
		State: "R", Executable: "(router)", Creator: os.Getpid(),
	}
	root := testRootIdentity{Path: filepath.Join(t.TempDir(), "root"), Device: 11, Inode: 12, Nonce: strings.Repeat("c", 32)}
	marker := runtimeObservationMarkerData{SchemaVersion: 1, Nonce: root.Nonce, Device: root.Device, Inode: root.Inode, UID: uint32(os.Getuid()), Mode: 0700}
	receipt := runtimeObservationReceipt{
		SchemaVersion: 1, Nonce: root.Nonce, Root: root.Path, Marker: marker, Role: "core",
		Outcome: "started", Tracking: "complete",
		Parent: runtimeObservationProcess{PID: parent.PID, PPID: 1, PGID: parent.PGID, UID: parent.UID, Start: parent.Start, Executable: parent.Executable, SHA256: parent.SHA256},
		Child:  &runtimeObservationProcess{PID: observed.PID, PPID: observed.PPID, PGID: observed.PGID, UID: observed.UID, Start: observed.Start, Executable: expected, SHA256: digest},
	}
	native := testExitSnapshot{PID: observed.PID, PPID: observed.PPID, PGID: observed.PGID, UID: observed.UID, Start: observed.Start, Comm: "router", Stat: 2, Flag: testPFlagWExit}
	return observed, native, testPlaceholderReceiptFacts{Receipt: receipt, Root: root, Marker: marker, Parent: parent}, expected, digest
}

func TestExitPlaceholderReplayRequiresNativeExitAndCompleteReceipt(t *testing.T) {
	baseObserved, baseNative, baseFacts, expected, digest := testPlaceholderReplay(t)
	copyReceipt := func(in runtimeObservationReceipt) runtimeObservationReceipt {
		out := in
		if in.Child != nil {
			child := *in.Child
			out.Child = &child
		}
		return out
	}
	cases := []struct {
		name    string
		mutate  func(*testChildRecord, *testExitSnapshot, *testPlaceholderReceiptFacts)
		wantErr bool
	}{
		{name: "R_pwexit", mutate: func(_ *testChildRecord, n *testExitSnapshot, _ *testPlaceholderReceiptFacts) {
			n.Stat, n.Flag = 2, testPFlagWExit
		}},
		{name: "question_e_szomb", mutate: func(o *testChildRecord, n *testExitSnapshot, _ *testPlaceholderReceiptFacts) {
			o.State, n.Stat, n.Flag = "?E", testPStatZombie, testPFlagWExit
		}},
		{name: "non_exit_placeholder", wantErr: true, mutate: func(_ *testChildRecord, n *testExitSnapshot, _ *testPlaceholderReceiptFacts) {
			n.Stat, n.Flag = 2, 0x00004004
		}},
		{name: "real_different_full_path", wantErr: true, mutate: func(o *testChildRecord, _ *testExitSnapshot, _ *testPlaceholderReceiptFacts) {
			o.Executable = "/different/router"
		}},
		{name: "real_same_basename_path", wantErr: true, mutate: func(o *testChildRecord, _ *testExitSnapshot, _ *testPlaceholderReceiptFacts) {
			o.Executable = filepath.Join(t.TempDir(), "other", "router")
		}},
		{name: "native_birth_changed", wantErr: true, mutate: func(_ *testChildRecord, n *testExitSnapshot, _ *testPlaceholderReceiptFacts) {
			n.Start = "200.000003"
		}},
		{name: "native_uid_changed", wantErr: true, mutate: func(_ *testChildRecord, n *testExitSnapshot, _ *testPlaceholderReceiptFacts) {
			n.UID++
		}},
		{name: "native_ppid_changed", wantErr: true, mutate: func(_ *testChildRecord, n *testExitSnapshot, _ *testPlaceholderReceiptFacts) {
			n.PPID--
		}},
		{name: "native_pgid_changed", wantErr: true, mutate: func(_ *testChildRecord, n *testExitSnapshot, _ *testPlaceholderReceiptFacts) {
			n.PGID--
		}},
		{name: "native_name_changed", wantErr: true, mutate: func(_ *testChildRecord, n *testExitSnapshot, _ *testPlaceholderReceiptFacts) {
			n.Comm = "other"
		}},
		{name: "missing_receipt_child", wantErr: true, mutate: func(_ *testChildRecord, _ *testExitSnapshot, f *testPlaceholderReceiptFacts) {
			f.Receipt.Child = nil
		}},
		{name: "incomplete_receipt", wantErr: true, mutate: func(_ *testChildRecord, _ *testExitSnapshot, f *testPlaceholderReceiptFacts) {
			f.Receipt.Tracking = "incomplete"
		}},
		{name: "not_created_receipt", wantErr: true, mutate: func(_ *testChildRecord, _ *testExitSnapshot, f *testPlaceholderReceiptFacts) {
			f.Receipt.Outcome, f.Receipt.Child = "not_created", nil
		}},
		{name: "receipt_root_changed", wantErr: true, mutate: func(_ *testChildRecord, _ *testExitSnapshot, f *testPlaceholderReceiptFacts) {
			f.Receipt.Root = "/other-root"
		}},
		{name: "receipt_nonce_changed", wantErr: true, mutate: func(_ *testChildRecord, _ *testExitSnapshot, f *testPlaceholderReceiptFacts) {
			f.Receipt.Nonce = strings.Repeat("d", 32)
		}},
		{name: "receipt_marker_changed", wantErr: true, mutate: func(_ *testChildRecord, _ *testExitSnapshot, f *testPlaceholderReceiptFacts) {
			f.Receipt.Marker.Inode++
		}},
		{name: "receipt_sha_contradiction", wantErr: true, mutate: func(_ *testChildRecord, _ *testExitSnapshot, f *testPlaceholderReceiptFacts) {
			f.Receipt.Child.SHA256 = strings.Repeat("e", 64)
		}},
		{name: "receipt_path_contradiction", wantErr: true, mutate: func(_ *testChildRecord, _ *testExitSnapshot, f *testPlaceholderReceiptFacts) {
			f.Receipt.Child.Executable = "/different/router"
		}},
		{name: "receipt_child_birth_changed", wantErr: true, mutate: func(_ *testChildRecord, _ *testExitSnapshot, f *testPlaceholderReceiptFacts) {
			f.Receipt.Child.Start = "200.000004"
		}},
		{name: "receipt_parent_edge_changed", wantErr: true, mutate: func(_ *testChildRecord, _ *testExitSnapshot, f *testPlaceholderReceiptFacts) {
			f.Receipt.Parent.Start = "100.000009"
		}},
		{name: "parent_record_changed", wantErr: true, mutate: func(_ *testChildRecord, _ *testExitSnapshot, f *testPlaceholderReceiptFacts) {
			f.Parent.PGID++
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			observed, native, facts, wantPath, wantDigest := baseObserved, baseNative, baseFacts, expected, digest
			facts.Receipt = copyReceipt(facts.Receipt)
			tc.mutate(&observed, &native, &facts)
			err := testPlaceholderFactsMatch(observed, native, facts, wantPath, wantDigest)
			if tc.wantErr && err == nil {
				t.Fatal("mismatched placeholder evidence was accepted")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("matching placeholder evidence was rejected: %v", err)
			}
		})
	}
}

func syntheticPlaceholderCustody(t *testing.T) (*ProcessHost, *os.Process, ChildIdentity) {
	t.Helper()
	child := &os.Process{Pid: 4242}
	created := ChildIdentity{PID: 4242, StartedAt: 1234}
	h := &ProcessHost{creationGeneration: 7, child: child, ownership: created,
		activeCreation: &creationCustody{pid: 4242, generation: 7}}
	return h, child, created
}

func TestExitPlaceholderCustodyRequiresRetainedOriginalGeneration(t *testing.T) {
	h, child, created := syntheticPlaceholderCustody(t)
	if err := testPlaceholderCustody(h, child, created); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		mutate func(*ProcessHost)
	}{
		{name: "reaped", mutate: func(h *ProcessHost) { h.reaped = true }},
		{name: "unresolved", mutate: func(h *ProcessHost) { h.unresolved = &unresolvedCreation{} }},
		{name: "different_child", mutate: func(h *ProcessHost) { h.child = &os.Process{Pid: 4242} }},
		{name: "ownership_changed", mutate: func(h *ProcessHost) { h.ownership.StartedAt++ }},
		{name: "no_active_creation", mutate: func(h *ProcessHost) { h.activeCreation = nil }},
		{name: "active_pid_changed", mutate: func(h *ProcessHost) { h.activeCreation.pid = 4243 }},
		{name: "generation_conflict", mutate: func(h *ProcessHost) { h.activeCreation.generation = 6 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, child, created := syntheticPlaceholderCustody(t)
			tc.mutate(h)
			if err := testPlaceholderCustody(h, child, created); err == nil {
				t.Fatal("lost custody was accepted")
			}
		})
	}
}

func TestExitPlaceholderProofRechecksCustodyAfterIO(t *testing.T) {
	h, child, created := syntheticPlaceholderCustody(t)
	observed, native, facts, expected, digest := testPlaceholderReplay(t)
	observed.PID, observed.PPID, observed.PGID, observed.UID = child.Pid, os.Getpid(), child.Pid, os.Getuid()
	observed.Start = "200.000002"
	native.PID, native.PPID, native.PGID, native.UID, native.Start = observed.PID, observed.PPID, observed.PGID, observed.UID, observed.Start
	facts.Receipt.Child.PID, facts.Receipt.Child.PPID, facts.Receipt.Child.PGID, facts.Receipt.Child.UID, facts.Receipt.Child.Start =
		observed.PID, observed.PPID, observed.PGID, observed.UID, observed.Start
	nativeFn := func(int) (testExitSnapshot, error) { return native, nil }
	receiptFn := func(string, testChildRecord) (testPlaceholderReceiptFacts, error) { return facts, nil }
	if err := testPlaceholderExitProof(h, child, created, observed, facts.Root.Path, expected, digest, nativeFn, receiptFn); err != nil {
		t.Fatal(err)
	}
	receiptFn = func(string, testChildRecord) (testPlaceholderReceiptFacts, error) {
		h.mu.Lock()
		h.reaped = true
		h.mu.Unlock()
		return facts, nil
	}
	if err := testPlaceholderExitProof(h, child, created, observed, facts.Root.Path, expected, digest, nativeFn, receiptFn); err == nil {
		t.Fatal("custody lost during I/O was accepted")
	}
}

func TestExitPlaceholderReceiptReaderRejectsMissingAndPending(t *testing.T) {
	root, err := os.MkdirTemp(os.TempDir(), "placeholder-receipt-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	enableTestRuntimeObservation(t, root)
	observed := testChildRecord{PID: 4242, Start: "200.000002"}
	if _, err := testReadPlaceholderReceipt(root, observed); err == nil {
		t.Fatal("missing creation receipt was accepted")
	}
	pending := filepath.Join(root, runtimeObservationDirectory, strings.Repeat("a", 32)+".pending")
	if err := os.WriteFile(pending, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := testReadPlaceholderReceipt(root, observed); err == nil {
		t.Fatal("pending creation receipt was accepted")
	}
}

func TestExitPlaceholderCurrentParentRecordMatchesThisProcess(t *testing.T) {
	r, err := testCurrentTestParentRecord()
	if err != nil {
		t.Fatal(err)
	}
	current, live, err := testProcessIdentity(os.Getpid())
	if err != nil || !live {
		t.Fatalf("current process observation = %+v %v", current, err)
	}
	if r.PID != current.PID || r.PPID != current.PPID || r.PGID != current.PGID ||
		r.UID != current.UID || r.Start != current.Start || r.Start == "" {
		t.Fatalf("parent identity = %+v, current = %+v", r, current)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil || r.Executable != executable {
		t.Fatalf("parent executable = %q, want %q (%v)", r.Executable, executable, err)
	}
	digest, err := testExecutableSHA(r.Executable)
	if err != nil || digest != r.SHA256 {
		t.Fatalf("parent digest = %q, want %q (%v)", r.SHA256, digest, err)
	}
}

func TestExitPlaceholderCandidateRejectsImportsSelfAckAndRealPaths(t *testing.T) {
	h, child, created := syntheticPlaceholderCustody(t)
	observed := testChildRecord{PID: child.Pid, PPID: os.Getpid(), PGID: child.Pid, UID: os.Getuid(), Start: "200.000002", Executable: "(router)"}
	expected := filepath.Join(t.TempDir(), "versions", "x", "router")
	if err := os.MkdirAll(filepath.Dir(expected), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(expected, []byte("fixed"), 0o700); err != nil {
		t.Fatal(err)
	}
	if !testExitPlaceholderCandidate(h, child, created, observed, expected, true) {
		t.Fatal("retained direct placeholder was not considered")
	}
	if testExitPlaceholderCandidate(h, child, created, observed, expected, false) {
		t.Fatal("non-direct creation was considered")
	}
	if testExitPlaceholderCandidate(nil, child, created, observed, expected, true) {
		t.Fatal("import without a host was considered")
	}
	self := &os.Process{Pid: os.Getpid()}
	selfCreated := ChildIdentity{PID: uint32(self.Pid), StartedAt: created.StartedAt}
	observedSelf := observed
	observedSelf.PID = self.Pid
	if testExitPlaceholderCandidate(h, self, selfCreated, observedSelf, expected, true) {
		t.Fatal("self-ACK process was considered")
	}
	realPath := observed
	realPath.Executable = filepath.Join(t.TempDir(), "other", "router")
	if testExitPlaceholderCandidate(h, child, created, realPath, expected, true) {
		t.Fatal("real different path was considered")
	}
	sameBase := observed
	sameBase.Executable = filepath.Join(t.TempDir(), "same", "router")
	if testExitPlaceholderCandidate(h, child, created, sameBase, expected, true) {
		t.Fatal("real same-basename path was considered")
	}
}
