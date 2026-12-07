package failurediag

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/platform"
)

// testNow is captured once per test binary so the default Open (which uses
// the real wall clock) and the fixed observation times stay inside the
// retention windows regardless of when the suite runs.
var testNow = time.Now().UTC().Truncate(time.Second)

func clock() time.Time {
	return testNow
}

func newState(t *testing.T) string {
	t.Helper()
	state := filepath.Join(t.TempDir(), "state")
	if err := platform.EnsurePrivateDir(state); err != nil {
		t.Fatalf("create private state fixture: %v", err)
	}
	return state
}

func recordAt(id string, attempt int, at time.Time) Record {
	return Record{
		RequestID:  id,
		AttemptNo:  attempt,
		ObservedAt: at,
		Source:     SourceDispatch,
		Stage:      StageDispatch,
		Reason:     ReasonConnect,
		Dispatch:   DispatchYes,
		Commit:     CommitUnknown,
	}
}

func prehistoryRejectionAt(id string, at time.Time) Record {
	return Record{
		RequestID:        id,
		AttemptNo:        0,
		ObservedAt:       at,
		Source:           SourcePrehistory,
		Stage:            StagePrehistory,
		Reason:           ReasonHTTP,
		Dispatch:         DispatchNo,
		Commit:           CommitNo,
		DownstreamStatus: 400,
		Rejected:         true,
	}
}

func mustOpen(t *testing.T, stateDir string) *Store {
	t.Helper()
	st, err := Open(stateDir)
	if err != nil {
		t.Fatalf("Open(%q): %v", stateDir, err)
	}
	t.Cleanup(func() { _ = st.Close(context.Background()) })
	return st
}

func openConfigured(t *testing.T, stateDir string, cfg config) *Store {
	t.Helper()
	st, err := openWithConfig(stateDir, cfg)
	if err != nil {
		t.Fatalf("openWithConfig(%q): %v", stateDir, err)
	}
	t.Cleanup(func() { _ = st.Close(context.Background()) })
	return st
}

func lookup(t *testing.T, st *Store, id string) []Record {
	t.Helper()
	records, err := st.Lookup(context.Background(), id)
	if err != nil {
		t.Fatalf("Lookup(%q): %v", id, err)
	}
	return records
}

func waitForCount(t *testing.T, st *Store, id string, want int) []Record {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		records, err := st.Lookup(context.Background(), id)
		if err != nil {
			t.Fatalf("Lookup(%q): %v", id, err)
		}
		if len(records) == want {
			return records
		}
		if len(records) > want {
			t.Fatalf("Lookup(%q) = %d records, want %d", id, len(records), want)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d records for %q (have %d)", want, id, len(records))
		}
		time.Sleep(time.Millisecond)
	}
}

func TestOpenReopenAndPrivateFiles(t *testing.T) {
	state := newState(t)
	st := mustOpen(t, state)

	if runtime.GOOS != "windows" {
		assertPrivateFile(t, filepath.Join(state, FileName))
		for _, suffix := range []string{"-wal", "-shm"} {
			assertPrivateFile(t, filepath.Join(state, FileName+suffix))
		}
	}

	id := strings.Repeat("a", 32)
	if ok := st.Enqueue(recordAt(id, 1, clock())); !ok {
		t.Fatal("Enqueue rejected a valid record")
	}
	waitForCount(t, st, id, 1)
	if runtime.GOOS != "windows" {
		for _, suffix := range []string{"-wal", "-shm"} {
			assertPrivateFile(t, filepath.Join(state, FileName+suffix))
		}
	}
	if err := st.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened := mustOpen(t, state)
	records := lookup(t, reopened, id)
	if len(records) != 1 {
		t.Fatalf("reopened lookup = %d records, want 1", len(records))
	}
	if records[0].AttemptNo != 1 || records[0].Reason != ReasonConnect || !records[0].ObservedAt.Equal(clock()) {
		t.Fatalf("reopened record = %+v", records[0])
	}
	// A clean close removes the sidecars; reopening and writing proves the
	// pre-created private WAL/SHM paths are usable again.
	id2 := strings.Repeat("b", 32)
	if ok := reopened.Enqueue(recordAt(id2, 1, clock())); !ok {
		t.Fatal("Enqueue rejected a valid record after reopen")
	}
	waitForCount(t, reopened, id2, 1)
	if runtime.GOOS != "windows" {
		for _, suffix := range []string{"-wal", "-shm"} {
			assertPrivateFile(t, filepath.Join(state, FileName+suffix))
		}
	}
}

func TestOpenIsIndependentFromRouterDatabase(t *testing.T) {
	state := newState(t)
	routerPath := filepath.Join(state, "router.db")
	routerBytes := []byte("independent router database bytes")
	if err := os.WriteFile(routerPath, routerBytes, 0o600); err != nil {
		t.Fatalf("write router.db fixture: %v", err)
	}
	st := mustOpen(t, state)
	id := strings.Repeat("b", 32)
	if ok := st.Enqueue(recordAt(id, 1, clock())); !ok {
		t.Fatal("Enqueue rejected a valid record")
	}
	waitForCount(t, st, id, 1)
	if err := st.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	after, err := os.ReadFile(routerPath)
	if err != nil {
		t.Fatalf("read router.db after diagnostics use: %v", err)
	}
	if string(after) != string(routerBytes) {
		t.Fatal("diagnostics store modified router.db")
	}
}

func TestOpenAcceptsPrivateRollbackJournal(t *testing.T) {
	state := newState(t)
	journal := filepath.Join(state, FileName+"-journal")
	if err := platform.WritePrivateFile(journal, nil); err != nil {
		t.Fatal(err)
	}
	mustOpen(t, state)
}

func TestOpenResolvesRelativeStatePath(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	if err := platform.EnsurePrivateDir(state); err != nil {
		t.Fatalf("create private state fixture: %v", err)
	}
	t.Chdir(root)

	st := mustOpen(t, "state")
	id := strings.Repeat("b", 32)
	if ok := st.Enqueue(recordAt(id, 1, clock())); !ok {
		t.Fatal("Enqueue rejected a valid record")
	}
	waitForCount(t, st, id, 1)
	if err := st.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(state, FileName)); err != nil {
		t.Fatalf("relative state path did not resolve beside the working directory: %v", err)
	}
}

func TestOpenRejectsHardLinkedDatabase(t *testing.T) {
	state := newState(t)
	routerPath := filepath.Join(state, "router.db")
	routerBytes := []byte("independent router database bytes")
	if err := os.WriteFile(routerPath, routerBytes, 0o600); err != nil {
		t.Fatalf("write router.db fixture: %v", err)
	}
	if err := os.Link(routerPath, filepath.Join(state, FileName)); err != nil {
		t.Fatalf("create hard-link alias: %v", err)
	}
	_, err := Open(state)
	assertErrorCode(t, err, CodeUnsafeState)

	after, readErr := os.ReadFile(routerPath)
	if readErr != nil {
		t.Fatalf("read router.db after rejected open: %v", readErr)
	}
	if string(after) != string(routerBytes) {
		t.Fatal("rejected hard-link open modified router.db")
	}
}

func TestOpenRejectsUnsafeState(t *testing.T) {
	t.Run("missing directory", func(t *testing.T) {
		if _, err := Open(filepath.Join(t.TempDir(), "missing")); err == nil {
			t.Fatal("Open accepted a missing state directory")
		}
	})

	t.Run("insecure directory mode", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX modes are not the Windows privacy policy")
		}
		state := newState(t)
		if err := os.Chmod(state, 0o755); err != nil {
			t.Fatalf("chmod fixture: %v", err)
		}
		_, err := Open(state)
		assertErrorCode(t, err, CodeUnsafeState)
	})

	t.Run("symlinked state directory", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation is not part of the Windows test profile")
		}
		root := t.TempDir()
		real := filepath.Join(root, "real")
		if err := os.Mkdir(real, 0o700); err != nil {
			t.Fatalf("create real state fixture: %v", err)
		}
		link := filepath.Join(root, "linked")
		if err := os.Symlink(real, link); err != nil {
			t.Fatalf("create state symlink: %v", err)
		}
		_, err := Open(link)
		assertErrorCode(t, err, CodeUnsafeState)
	})

	t.Run("symlinked database file", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation is not part of the Windows test profile")
		}
		root := t.TempDir()
		state := filepath.Join(root, "state")
		if err := os.Mkdir(state, 0o700); err != nil {
			t.Fatalf("create state fixture: %v", err)
		}
		decoy := filepath.Join(root, "decoy")
		if err := os.WriteFile(decoy, []byte("not a database"), 0o600); err != nil {
			t.Fatalf("write decoy fixture: %v", err)
		}
		if err := os.Symlink(decoy, filepath.Join(state, FileName)); err != nil {
			t.Fatalf("create database symlink: %v", err)
		}
		_, err := Open(state)
		assertErrorCode(t, err, CodeUnsafeState)
	})

	t.Run("insecure database mode", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX modes are not the Windows privacy policy")
		}
		state := newState(t)
		database := filepath.Join(state, FileName)
		if err := os.WriteFile(database, nil, 0o644); err != nil {
			t.Fatalf("write database fixture: %v", err)
		}
		// The invoking umask can clear group and other bits, so set the
		// intentionally insecure mode explicitly.
		if err := os.Chmod(database, 0o644); err != nil {
			t.Fatalf("chmod database fixture: %v", err)
		}
		_, err := Open(state)
		assertErrorCode(t, err, CodeUnsafeState)
	})

	t.Run("symlinked wal sidecar", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation is not part of the Windows test profile")
		}
		root := t.TempDir()
		state := filepath.Join(root, "state")
		if err := platform.EnsurePrivateDir(state); err != nil {
			t.Fatalf("create private state fixture: %v", err)
		}
		decoy := filepath.Join(root, "decoy")
		if err := os.WriteFile(decoy, nil, 0o600); err != nil {
			t.Fatalf("write decoy fixture: %v", err)
		}
		if err := os.Symlink(decoy, filepath.Join(state, FileName+"-wal")); err != nil {
			t.Fatalf("create sidecar symlink: %v", err)
		}
		_, err := Open(state)
		assertErrorCode(t, err, CodeUnsafeState)
	})

	t.Run("insecure shm sidecar", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX modes are not the Windows privacy policy")
		}
		state := newState(t)
		sidecar := filepath.Join(state, FileName+"-shm")
		if err := os.WriteFile(sidecar, nil, 0o644); err != nil {
			t.Fatalf("write shm fixture: %v", err)
		}
		// The invoking umask can clear group and other bits, so set the
		// intentionally insecure mode explicitly.
		if err := os.Chmod(sidecar, 0o644); err != nil {
			t.Fatalf("chmod shm fixture: %v", err)
		}
		_, err := Open(state)
		assertErrorCode(t, err, CodeUnsafeState)
	})

	t.Run("hard-linked wal sidecar", func(t *testing.T) {
		state := newState(t)
		decoy := filepath.Join(filepath.Dir(state), "decoy")
		if err := os.WriteFile(decoy, nil, 0o600); err != nil {
			t.Fatalf("write decoy fixture: %v", err)
		}
		if err := os.Link(decoy, filepath.Join(state, FileName+"-wal")); err != nil {
			t.Fatalf("create sidecar hard link: %v", err)
		}
		_, err := Open(state)
		assertErrorCode(t, err, CodeUnsafeState)
	})

	t.Run("hard-linked rollback journal", func(t *testing.T) {
		state := newState(t)
		fixture := filepath.Join(state, "synthetic.db")
		const contents = "synthetic file contents"
		if err := platform.WritePrivateFile(fixture, []byte(contents)); err != nil {
			t.Fatal(err)
		}
		journal := filepath.Join(state, FileName+"-journal")
		if err := os.Link(fixture, journal); err != nil {
			t.Fatal(err)
		}
		st, err := Open(state)
		if st != nil {
			defer st.Close(context.Background())
		}
		assertErrorCode(t, err, CodeUnsafeState)
		if got, err := os.ReadFile(journal); err != nil || string(got) != contents {
			t.Fatalf("rejected journal changed: contents=%q, err=%v", got, err)
		}
	})
}

func assertPrivateFile(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat private fixture %s: %v", filepath.Base(path), err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 {
		t.Fatalf("%s mode = %v, want regular 0600", filepath.Base(path), info.Mode())
	}
}

func assertErrorCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want code %q", want)
	}
	var target *Error
	if !errors.As(err, &target) || target.Code != want {
		t.Fatalf("error = %v, want code %q", err, want)
	}
}

func TestEnqueueAndLookupMultipleAttempts(t *testing.T) {
	st := mustOpen(t, newState(t))
	id := strings.Repeat("c", 32)
	base := clock()
	for attempt := 1; attempt <= MaxAttemptNo; attempt++ {
		rec := recordAt(id, attempt, base.Add(time.Duration(attempt)*time.Second))
		rec.Reason = ReasonTimeout
		rec.UpstreamStatus = 503
		if ok := st.Enqueue(rec); !ok {
			t.Fatalf("Enqueue rejected attempt %d", attempt)
		}
	}
	records := waitForCount(t, st, id, MaxAttemptNo)
	for i, rec := range records {
		if rec.AttemptNo != i+1 {
			t.Fatalf("records[%d].AttemptNo = %d, want %d", i, rec.AttemptNo, i+1)
		}
		if rec.RequestID != id || rec.Reason != ReasonTimeout || rec.UpstreamStatus != 503 || rec.Commit != CommitUnknown {
			t.Fatalf("records[%d] = %+v", i, rec)
		}
	}
}

func TestEnqueueValidationRejectsUnknownValues(t *testing.T) {
	st := mustOpen(t, newState(t))
	id := strings.Repeat("d", 32)
	base := recordAt(id, 1, clock())

	mutate := func(change func(*Record)) Record {
		r := base
		change(&r)
		return r
	}

	invalid := []struct {
		name   string
		record Record
	}{
		{"empty request id", mutate(func(r *Record) { r.RequestID = "" })},
		{"uppercase request id", mutate(func(r *Record) { r.RequestID = strings.Repeat("A", 32) })},
		{"short request id", mutate(func(r *Record) { r.RequestID = strings.Repeat("a", 31) })},
		{"arbitrary request id", mutate(func(r *Record) { r.RequestID = "request-from-upstream" })},
		{"negative attempt", mutate(func(r *Record) { r.AttemptNo = -1 })},
		{"attempt beyond limit", mutate(func(r *Record) { r.AttemptNo = MaxAttemptNo + 1 })},
		{"zero observed time", mutate(func(r *Record) { r.ObservedAt = time.Time{} })},
		{"unknown source string", mutate(func(r *Record) { r.Source = Source("lease_expired") })},
		{"empty source string", mutate(func(r *Record) { r.Source = Source("") })},
		{"unknown stage string", mutate(func(r *Record) { r.Stage = Stage("handshake") })},
		{"unknown reason string", mutate(func(r *Record) { r.Reason = Reason("insufficient_quota") })},
		{"injected reason text", mutate(func(r *Record) { r.Reason = Reason("key sk-123 invalid") })},
		{"unknown dispatch string", mutate(func(r *Record) { r.Dispatch = Dispatch("partial") })},
		{"unknown commit string", mutate(func(r *Record) { r.Commit = Commit("partial") })},
		{"low upstream status", mutate(func(r *Record) { r.UpstreamStatus = 42 })},
		{"high upstream status", mutate(func(r *Record) { r.UpstreamStatus = 600 })},
		{"negative downstream status", mutate(func(r *Record) { r.DownstreamStatus = -1 })},
		{"privacy stage without rejection", mutate(func(r *Record) {
			r.Stage, r.Source, r.Reason = StagePrivacyPrepare, SourcePrehistory, ReasonPrivacyPolicyUnavailable
		})},
		{"prehistory attempt zero with dispatch", mutate(func(r *Record) {
			r.AttemptNo, r.Source, r.Stage, r.Reason, r.Dispatch, r.Commit = 0, SourcePrehistory, StagePrehistory, ReasonHTTP, DispatchYes, CommitNo
		})},
		{"prehistory attempt zero from recovery", mutate(func(r *Record) {
			r.AttemptNo, r.Source, r.Stage, r.Reason, r.Dispatch, r.Commit = 0, SourceRecovery, StagePrehistory, ReasonHTTP, DispatchNo, CommitNo
		})},
		{"privacy rejection with http reason", mutate(func(r *Record) {
			r.AttemptNo, r.Source, r.Stage, r.Reason, r.Dispatch, r.Commit, r.Rejected = 0, SourcePrehistory, StagePrivacyPrepare, ReasonHTTP, DispatchNo, CommitNo, true
		})},
		{"attempt marked rejected", mutate(func(r *Record) { r.Rejected = true })},
		{"attempt from prehistory", mutate(func(r *Record) {
			r.Source, r.Stage, r.Reason = SourcePrehistory, StageDispatch, ReasonConnect
		})},
		{"attempt at prehistory stage", mutate(func(r *Record) {
			r.Stage, r.Reason = StagePrehistory, ReasonHTTP
		})},
		{"attempt from privacy stage with a send", mutate(func(r *Record) {
			r.Stage, r.Reason, r.Dispatch, r.Commit = StagePrivacyPrepare, ReasonPrivacyPrepare, DispatchYes, CommitNo
		})},
		{"attempt from privacy stage with http reason", mutate(func(r *Record) {
			r.Stage, r.Reason, r.Dispatch, r.Commit = StagePrivacyPrepare, ReasonHTTP, DispatchNo, CommitNo
		})},
		{"attempt from privacy stage from recovery", mutate(func(r *Record) {
			r.Source, r.Stage, r.Reason, r.Dispatch, r.Commit = SourceRecovery, StagePrivacyPrepare, ReasonPrivacyPrepare, DispatchNo, CommitNo
		})},
		{"attempt from privacy stage with downstream status", mutate(func(r *Record) {
			r.Stage, r.Reason, r.Dispatch, r.Commit, r.DownstreamStatus = StagePrivacyPrepare, ReasonPrivacyPrepare, DispatchNo, CommitNo, 503
		})},
	}
	for _, tc := range invalid {
		if ok := st.Enqueue(tc.record); ok {
			t.Errorf("Enqueue accepted %s: %+v", tc.name, tc.record)
		}
	}
	if got := st.count.Load(); got != 0 {
		t.Fatalf("store count after rejected inputs = %d, want 0", got)
	}
}

func TestEnqueueAttemptNumberedPrivacyRefusal(t *testing.T) {
	st := mustOpen(t, newState(t))
	id := strings.Repeat("9", 32)
	base := clock()
	for attempt := 1; attempt <= 2; attempt++ {
		rec := recordAt(id, attempt, base.Add(time.Duration(attempt)*time.Second))
		rec.Stage = StagePrivacyPrepare
		rec.Reason = ReasonPrivacyPolicyUnavailable
		rec.Dispatch = DispatchNo
		rec.Commit = CommitNo
		if ok := st.Enqueue(rec); !ok {
			t.Fatalf("Enqueue rejected privacy refusal at attempt %d", attempt)
		}
	}
	records := waitForCount(t, st, id, 2)
	for i, rec := range records {
		if rec.AttemptNo != i+1 || rec.Stage != StagePrivacyPrepare || rec.Reason != ReasonPrivacyPolicyUnavailable {
			t.Fatalf("records[%d] = %+v", i, rec)
		}
		if rec.Dispatch != DispatchNo || rec.Commit != CommitNo || rec.Rejected || rec.UpstreamStatus != 0 || rec.DownstreamStatus != 0 {
			t.Fatalf("records[%d] carries send facts: %+v", i, rec)
		}
	}
}

func TestDuplicateIsIdempotentFirstWrite(t *testing.T) {
	state := newState(t)
	st := mustOpen(t, state)
	id := strings.Repeat("e", 32)
	first := recordAt(id, 1, clock())
	first.Reason = ReasonConnect
	if ok := st.Enqueue(first); !ok {
		t.Fatal("Enqueue rejected first record")
	}
	waitForCount(t, st, id, 1)

	second := first
	second.Reason = ReasonTimeout
	second.UpstreamStatus = 503
	second.Commit = CommitNo
	second.ObservedAt = clock().Add(time.Hour)
	if ok := st.Enqueue(second); !ok {
		t.Fatal("Enqueue rejected duplicate record for flushing")
	}
	if err := st.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened := mustOpen(t, state)
	records := lookup(t, reopened, id)
	if len(records) != 1 {
		t.Fatalf("duplicate lookup = %d records, want 1", len(records))
	}
	if records[0].Reason != ReasonConnect || records[0].Commit != CommitUnknown || records[0].UpstreamStatus != 0 || !records[0].ObservedAt.Equal(clock()) {
		t.Fatalf("duplicate replaced first write: %+v", records[0])
	}
}

func TestListRejectionsOrdinaryStandaloneOnly(t *testing.T) {
	st := mustOpen(t, newState(t))
	ordinaryID := strings.Repeat("f", 32)
	attemptID := strings.Repeat("1", 32)
	privacyID := strings.Repeat("2", 32)
	notRejectedID := strings.Repeat("3", 32)
	base := clock()

	records := []Record{
		prehistoryRejectionAt(ordinaryID, base),
		recordAt(attemptID, 1, base.Add(time.Second)),
		{
			RequestID:  privacyID,
			AttemptNo:  0,
			ObservedAt: base.Add(2 * time.Second),
			Source:     SourcePrehistory,
			Stage:      StagePrivacyPrepare,
			Reason:     ReasonPrivacyPolicyUnavailable,
			Dispatch:   DispatchNo,
			Commit:     CommitNo,
			Rejected:   true,
		},
		{
			RequestID:  notRejectedID,
			AttemptNo:  0,
			ObservedAt: base.Add(3 * time.Second),
			Source:     SourcePrehistory,
			Stage:      StagePrehistory,
			Reason:     ReasonHTTP,
			Dispatch:   DispatchNo,
			Commit:     CommitNo,
			Rejected:   false,
		},
	}
	for _, rec := range records {
		if ok := st.Enqueue(rec); !ok {
			t.Fatalf("Enqueue rejected %+v", rec)
		}
	}
	waitForCount(t, st, ordinaryID, 1)
	waitForCount(t, st, attemptID, 1)
	waitForCount(t, st, privacyID, 1)
	waitForCount(t, st, notRejectedID, 1)

	rejections, err := st.ListRejections(context.Background(), 10)
	if err != nil {
		t.Fatalf("ListRejections: %v", err)
	}
	if len(rejections) != 1 {
		t.Fatalf("ListRejections returned %d records, want 1: %+v", len(rejections), rejections)
	}
	if rejections[0].RequestID != ordinaryID || !rejections[0].Rejected || rejections[0].Stage != StagePrehistory {
		t.Fatalf("ListRejections[0] = %+v", rejections[0])
	}

	privacyRecords := lookup(t, st, privacyID)
	if len(privacyRecords) != 1 || !privacyRecords[0].Rejected || privacyRecords[0].Stage != StagePrivacyPrepare {
		t.Fatalf("privacy prepare record was not stored: %+v", privacyRecords)
	}
}

func TestListRejectionsBounds(t *testing.T) {
	state := newState(t)
	st := mustOpen(t, state)
	ctx := context.Background()

	for _, limit := range []int{0, -1, MaxListRejections + 1} {
		if _, err := st.ListRejections(ctx, limit); err == nil {
			t.Fatalf("ListRejections accepted limit %d", limit)
		} else {
			assertErrorCode(t, err, CodeInvalidInput)
		}
	}

	idA := strings.Repeat("4", 32)
	idB := strings.Repeat("5", 32)
	if ok := st.Enqueue(recordAt(idA, 1, clock())); !ok {
		t.Fatal("Enqueue rejected A attempt 1")
	}
	if ok := st.Enqueue(recordAt(idA, 2, clock().Add(time.Second))); !ok {
		t.Fatal("Enqueue rejected A attempt 2")
	}
	if ok := st.Enqueue(recordAt(idB, 1, clock().Add(2*time.Second))); !ok {
		t.Fatal("Enqueue rejected B")
	}
	waitForCount(t, st, idA, 2)
	waitForCount(t, st, idB, 1)

	if _, err := st.ListRejections(ctx, MaxListRejections); err != nil {
		t.Fatalf("ListRejections at the maximum limit: %v", err)
	}
}

func TestPruneTTLOnWrite(t *testing.T) {
	now := clock()
	cfg := defaultConfig()
	cfg.now = func() time.Time { return now }
	cfg.pruneInterval = 0
	state := newState(t)
	st := openConfigured(t, state, cfg)

	oldID := strings.Repeat("6", 32)
	freshID := strings.Repeat("7", 32)
	if ok := st.Enqueue(recordAt(oldID, 1, now.Add(-15*24*time.Hour))); !ok {
		t.Fatal("Enqueue rejected expired record")
	}
	if ok := st.Enqueue(recordAt(freshID, 1, now.Add(-24*time.Hour))); !ok {
		t.Fatal("Enqueue rejected fresh record")
	}
	waitForCount(t, st, freshID, 1)

	var oldRows int
	if err := st.db.QueryRow("SELECT COUNT(*) FROM failure_diagnostics WHERE request_id=?", oldID).Scan(&oldRows); err != nil {
		t.Fatalf("count expired rows: %v", err)
	}
	if oldRows != 0 {
		t.Fatalf("expired rows persisted past prune: %d", oldRows)
	}
}

func TestPruneUsesClassSpecificRetention(t *testing.T) {
	now := clock()
	cfg := defaultConfig()
	cfg.now = func() time.Time { return now }
	cfg.pruneInterval = 0
	st := openConfigured(t, newState(t), cfg)

	linkedOld := strings.Repeat("1", 32)
	linkedFresh := strings.Repeat("2", 32)
	standaloneOld := strings.Repeat("3", 32)
	standaloneFresh := strings.Repeat("4", 32)
	privacyOld := strings.Repeat("8", 32)
	privacyFresh := strings.Repeat("9", 32)
	if !st.Enqueue(recordAt(linkedOld, 1, now.Add(-73*time.Hour))) {
		t.Fatal("Enqueue rejected old linked record")
	}
	if !st.Enqueue(recordAt(linkedFresh, 1, now.Add(-71*time.Hour))) {
		t.Fatal("Enqueue rejected fresh linked record")
	}
	oldRejection := prehistoryRejectionAt(standaloneOld, now.Add(-15*24*time.Hour))
	if !st.Enqueue(oldRejection) {
		t.Fatal("Enqueue rejected old standalone record")
	}
	freshRejection := prehistoryRejectionAt(standaloneFresh, now.Add(-13*24*time.Hour))
	if !st.Enqueue(freshRejection) {
		t.Fatal("Enqueue rejected fresh standalone record")
	}
	privacyRecord := func(id string, at time.Time) Record {
		return Record{
			RequestID:  id,
			AttemptNo:  0,
			ObservedAt: at,
			Source:     SourcePrehistory,
			Stage:      StagePrivacyPrepare,
			Reason:     ReasonPrivacyPolicyUnavailable,
			Dispatch:   DispatchNo,
			Commit:     CommitNo,
			Rejected:   true,
		}
	}
	if !st.Enqueue(privacyRecord(privacyOld, now.Add(-73*time.Hour))) {
		t.Fatal("Enqueue rejected old privacy record")
	}
	if !st.Enqueue(privacyRecord(privacyFresh, now.Add(-71*time.Hour))) {
		t.Fatal("Enqueue rejected fresh privacy record")
	}
	waitForCount(t, st, standaloneFresh, 1)

	for _, tc := range []struct {
		id   string
		want int
	}{
		{linkedOld, 0},
		{linkedFresh, 1},
		{standaloneOld, 0},
		{standaloneFresh, 1},
		{privacyOld, 0},
		{privacyFresh, 1},
	} {
		var got int
		if err := st.db.QueryRow("SELECT COUNT(*) FROM failure_diagnostics WHERE request_id=?", tc.id).Scan(&got); err != nil {
			t.Fatalf("count %s: %v", tc.id, err)
		}
		if got != tc.want {
			t.Fatalf("physical rows for %s = %d, want %d", tc.id, got, tc.want)
		}
	}
}

func TestReadsHideExpiredWithoutWriting(t *testing.T) {
	now := clock()
	cfg := defaultConfig()
	cfg.now = func() time.Time { return now }
	cfg.pruneInterval = time.Hour
	st := openConfigured(t, newState(t), cfg)
	insert := `INSERT INTO failure_diagnostics(
		request_id, attempt_no, observed_at_ms, source, stage, reason,
		dispatch, commit_state, upstream_status, downstream_status, rejected
	) VALUES(?,?,?,?,?,?,?,?,?,?,?)`
	linkedID := strings.Repeat("5", 32)
	standaloneOld := strings.Repeat("6", 32)
	standaloneFresh := strings.Repeat("7", 32)
	rows := []struct {
		id       string
		attempt  int
		observed time.Time
		source   Source
		stage    Stage
		reason   Reason
		dispatch Dispatch
		commit   Commit
		rejected int
	}{
		{linkedID, 1, now.Add(-73 * time.Hour), SourceDispatch, StageDispatch, ReasonConnect, DispatchYes, CommitUnknown, 0},
		{linkedID, 2, now.Add(-71 * time.Hour), SourceDispatch, StageDispatch, ReasonTimeout, DispatchYes, CommitNo, 0},
		{standaloneOld, 0, now.Add(-15 * 24 * time.Hour), SourcePrehistory, StagePrehistory, ReasonHTTP, DispatchNo, CommitNo, 1},
		{standaloneFresh, 0, now.Add(-13 * 24 * time.Hour), SourcePrehistory, StagePrehistory, ReasonHTTP, DispatchNo, CommitNo, 1},
	}
	for _, row := range rows {
		if _, err := st.db.Exec(insert, row.id, row.attempt, row.observed.UnixMilli(),
			string(row.source), string(row.stage), string(row.reason),
			string(row.dispatch), string(row.commit), 0, 0, row.rejected); err != nil {
			t.Fatalf("insert raw fixture: %v", err)
		}
	}

	linked := lookup(t, st, linkedID)
	if len(linked) != 1 || linked[0].AttemptNo != 2 {
		t.Fatalf("linked lookup = %+v, want only the 71h attempt", linked)
	}
	if got := lookup(t, st, standaloneOld); len(got) != 0 {
		t.Fatalf("15d standalone rejection was visible: %+v", got)
	}
	rejections, err := st.ListRejections(context.Background(), 10)
	if err != nil {
		t.Fatalf("ListRejections: %v", err)
	}
	if len(rejections) != 1 || rejections[0].RequestID != standaloneFresh {
		t.Fatalf("rejections = %+v, want only the 13d record", rejections)
	}
	var physical int
	if err := st.db.QueryRow("SELECT COUNT(*) FROM failure_diagnostics").Scan(&physical); err != nil {
		t.Fatalf("count physical rows: %v", err)
	}
	if physical != len(rows) {
		t.Fatalf("reads removed physical rows: got %d, want %d", physical, len(rows))
	}
}

func TestPruneCountByOldestRequestGroups(t *testing.T) {
	cfg := defaultConfig()
	cfg.maxRecords = 4
	cfg.pruneInterval = 0
	gate := make(chan struct{})
	var once sync.Once
	cfg.beforeWrite = func() { once.Do(func() { <-gate }) }

	state := newState(t)
	st := openConfigured(t, state, cfg)
	now := clock()

	ids := []string{
		strings.Repeat("8", 32),
		strings.Repeat("9", 32),
		strings.Repeat("a", 32),
		strings.Repeat("b", 32),
	}
	for i, id := range ids {
		for attempt := 1; attempt <= 2; attempt++ {
			rec := recordAt(id, attempt, now.Add(time.Duration(i)*time.Minute))
			if ok := st.Enqueue(rec); !ok {
				t.Fatalf("Enqueue rejected %s attempt %d", id, attempt)
			}
		}
	}
	close(gate)

	deadline := time.Now().Add(5 * time.Second)
	for {
		if st.count.Load() == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for count prune (count=%d)", st.count.Load())
		}
		time.Sleep(time.Millisecond)
	}
	for _, id := range ids[:2] {
		if got := lookup(t, st, id); len(got) != 0 {
			t.Fatalf("oldest request group %s retained %d rows", id, len(got))
		}
	}
	for _, id := range ids[2:] {
		if got := lookup(t, st, id); len(got) != 2 {
			t.Fatalf("newest request group %s has %d rows, want 2", id, len(got))
		}
	}
}

func TestCountCapEnforcedWithinPruneInterval(t *testing.T) {
	cfg := defaultConfig()
	cfg.maxRecords = 4
	cfg.pruneInterval = time.Hour
	cfg.batchSize = 8
	cfg.batchWait = 20 * time.Millisecond
	st := openConfigured(t, newState(t), cfg)
	now := clock()

	first := []string{strings.Repeat("a", 32), strings.Repeat("b", 32)}
	second := []string{strings.Repeat("c", 32), strings.Repeat("d", 32)}
	enqueueGroup := func(id string, at time.Time) {
		t.Helper()
		for attempt := 1; attempt <= 2; attempt++ {
			if ok := st.Enqueue(recordAt(id, attempt, at)); !ok {
				t.Fatalf("Enqueue rejected %s attempt %d", id, attempt)
			}
		}
	}
	for _, id := range first {
		enqueueGroup(id, now)
	}
	for _, id := range first {
		waitForCount(t, st, id, 2)
	}
	deadline := time.Now().Add(5 * time.Second)
	for st.count.Load() != 4 {
		if time.Now().After(deadline) {
			t.Fatalf("first burst count = %d, want 4", st.count.Load())
		}
		time.Sleep(time.Millisecond)
	}

	// This burst arrives well inside pruneInterval, after the first age cleanup
	// already ran. The hard cap must still be applied by this same batch.
	for _, id := range second {
		enqueueGroup(id, now.Add(time.Minute))
	}
	for _, id := range second {
		waitForCount(t, st, id, 2)
	}
	capDeadline := time.Now().Add(5 * time.Second)
	for st.count.Load() > 4 {
		if time.Now().After(capDeadline) {
			t.Fatalf("count cap not enforced within pruneInterval: count=%d", st.count.Load())
		}
		time.Sleep(time.Millisecond)
	}
	for _, id := range first {
		if got := lookup(t, st, id); len(got) != 0 {
			t.Fatalf("oldest group %s retained %d rows", id, len(got))
		}
	}
	for _, id := range second {
		if got := lookup(t, st, id); len(got) != 2 {
			t.Fatalf("newest group %s has %d rows, want 2", id, len(got))
		}
	}
}

func TestCountCapRollsBackWhenEvictionDoesNotDelete(t *testing.T) {
	cfg := defaultConfig()
	cfg.maxRecords = 1
	st := openConfigured(t, newState(t), cfg)
	old := recordAt(strings.Repeat("a", 32), 1, clock())
	st.flush([]Record{old})
	// SQLite can report a successful DELETE even when it deletes no rows.
	if _, err := st.db.Exec(`CREATE TRIGGER skip_eviction BEFORE DELETE ON failure_diagnostics
		BEGIN SELECT RAISE(IGNORE); END`); err != nil {
		t.Fatal(err)
	}
	fresh := recordAt(strings.Repeat("b", 32), 1, clock().Add(time.Second))
	st.flush([]Record{fresh})
	if got := lookup(t, st, fresh.RequestID); len(got) != 0 {
		t.Fatalf("over-cap batch was committed: %v", got)
	}
	if got := lookup(t, st, old.RequestID); len(got) != 1 {
		t.Fatalf("previous batch should survive rollback: %v", got)
	}
}

func TestQueueOverloadAndClose(t *testing.T) {
	cfg := defaultConfig()
	cfg.queueSize = 2
	gate := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	cfg.beforeWrite = func() {
		once.Do(func() {
			close(started)
			<-gate
		})
	}
	state := newState(t)
	st := openConfigured(t, state, cfg)

	ids := []string{
		strings.Repeat("c", 32),
		strings.Repeat("d", 32),
		strings.Repeat("e", 32),
		strings.Repeat("f", 32),
		strings.Repeat("0", 32),
	}
	if !st.Enqueue(recordAt(ids[0], 1, clock())) {
		t.Fatal("Enqueue rejected the in-flight record")
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not reach the first batch")
	}
	accepted := 1
	for _, id := range ids[1:] {
		if st.Enqueue(recordAt(id, 1, clock())) {
			accepted++
		}
	}
	if accepted != 1+cfg.queueSize {
		t.Fatalf("accepted %d records with one in-flight and a queue of size %d", accepted, cfg.queueSize)
	}
	close(gate)
	if err := st.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if st.Enqueue(recordAt(ids[0], 1, clock())) {
		t.Fatal("Enqueue succeeded after Close")
	}

	reopened := mustOpen(t, state)
	for _, id := range ids[:accepted] {
		if got := lookup(t, reopened, id); len(got) != 1 {
			t.Fatalf("accepted record %s has %d rows after shutdown flush", id, len(got))
		}
	}
	for _, id := range ids[accepted:] {
		if got := lookup(t, reopened, id); len(got) != 0 {
			t.Fatalf("rejected record %s was persisted", id)
		}
	}
}

func TestCloseFlushesBoundedQueue(t *testing.T) {
	state := newState(t)
	st := mustOpen(t, state)
	const total = 100
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("%032x", i+1)
		if ok := st.Enqueue(recordAt(id, 1, clock())); !ok {
			t.Fatalf("Enqueue rejected record %d", i)
		}
	}
	if err := st.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := st.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	reopened := mustOpen(t, state)
	if got := reopened.count.Load(); got != total {
		t.Fatalf("persisted count = %d, want %d", got, total)
	}
}

func TestCloseTimeoutThenComplete(t *testing.T) {
	cfg := defaultConfig()
	gate := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	cfg.beforeWrite = func() {
		once.Do(func() {
			close(started)
			<-gate
		})
	}
	state := newState(t)
	st := openConfigured(t, state, cfg)
	id := strings.Repeat("a", 32)
	if !st.Enqueue(recordAt(id, 1, clock())) {
		t.Fatal("Enqueue rejected a valid record")
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not reach the blocked batch")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := st.Close(ctx); err == nil {
		t.Fatal("Close reported success while the writer was still blocked")
	} else {
		assertErrorCode(t, err, CodeShutdownTimeout)
	}
	if st.Enqueue(recordAt(id, 1, clock())) {
		t.Fatal("Enqueue succeeded after timed-out Close")
	}
	close(gate)
	select {
	case <-st.shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown worker did not complete after the initial caller timed out")
	}
	if err := st.db.Ping(); err == nil {
		t.Fatal("database remained open after the shutdown worker finished")
	}
	if err := st.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	reopened := mustOpen(t, state)
	if got := lookup(t, reopened, id); len(got) != 1 {
		t.Fatalf("flushed rows after second Close = %d, want 1", len(got))
	}
}

func TestCloseDeadlineCoversActiveOperation(t *testing.T) {
	state := newState(t)
	st := mustOpen(t, state)
	id := strings.Repeat("a", 32)
	if !st.Enqueue(recordAt(id, 1, clock())) {
		t.Fatal("Enqueue rejected a valid record")
	}
	waitForCount(t, st, id, 1)

	// Hold the read barrier as an in-flight read would. The writer is already
	// idle, so only the active operation can delay shutdown.
	st.lifecycle.RLock()
	locked := true
	defer func() {
		if locked {
			st.lifecycle.RUnlock()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := st.Close(ctx); err == nil {
		t.Fatal("Close reported success while an operation held the read barrier")
	} else {
		assertErrorCode(t, err, CodeShutdownTimeout)
	}
	select {
	case <-st.shutdownDone:
		t.Fatal("shutdown closed the database while a read barrier was held")
	default:
	}

	st.lifecycle.RUnlock()
	locked = false
	select {
	case <-st.shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown worker did not finish after the active operation released")
	}
	if err := st.Close(context.Background()); err != nil {
		t.Fatalf("retry Close: %v", err)
	}

	reopened := mustOpen(t, state)
	if got := lookup(t, reopened, id); len(got) != 1 {
		t.Fatalf("flushed rows after shutdown = %d, want 1", len(got))
	}
}

func TestClosedStoreOperationsFail(t *testing.T) {
	state := newState(t)
	st := mustOpen(t, state)
	ctx := context.Background()
	if err := st.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if st.Enqueue(recordAt(strings.Repeat("a", 32), 1, clock())) {
		t.Fatal("Enqueue succeeded after Close")
	}
	if _, err := st.Lookup(ctx, strings.Repeat("a", 32)); err == nil {
		t.Fatal("Lookup succeeded after Close")
	} else {
		assertErrorCode(t, err, CodeClosed)
	}
	if _, err := st.ListRejections(ctx, 1); err == nil {
		t.Fatal("ListRejections succeeded after Close")
	} else {
		assertErrorCode(t, err, CodeClosed)
	}
}
