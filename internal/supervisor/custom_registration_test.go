//go:build darwin

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

const (
	testCustomSnapshotsDir = "custom-snapshots"
	testQueryID            = lifecycle.OperationID("ffffffffffffffffffffffffffffffff")
)

func resetCustomRegistrationSeams(t *testing.T) {
	t.Helper()
	oldStage := customStage
	oldBudget := customStageCancelBudget
	oldCaptured := customSnapshotAfterCapture
	oldFailed := customSnapshotAfterFailure
	oldFinish := customBeforeFinishCommit
	oldAttempt := customAfterFinishAttempt
	customStage = coreruntime.StageCustom
	customStageCancelBudget = 30 * time.Second
	customSnapshotAfterCapture = nil
	customSnapshotAfterFailure = nil
	customBeforeFinishCommit = nil
	customAfterFinishAttempt = nil
	t.Cleanup(func() {
		customStage = oldStage
		customStageCancelBudget = oldBudget
		customSnapshotAfterCapture = oldCaptured
		customSnapshotAfterFailure = oldFailed
		customBeforeFinishCommit = oldFinish
		customAfterFinishAttempt = oldAttempt
	})
}

func customRegistrationServer(t *testing.T) (*Server, *JournalStore) {
	t.Helper()
	opts := testOptions(t, nil)
	opts.Capabilities = append([]string{}, opts.Capabilities...)
	opts.Capabilities = append(opts.Capabilities,
		lifecycle.CapabilityManagerOwnedCustomV1,
		lifecycle.CapabilityManagerOperationResultV1)
	store, err := NewJournalStore(opts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MigrateV2(0); err != nil {
		t.Fatalf("MigrateV2: %v", err)
	}
	opts.Store = store
	server, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.WaitWorkers(ctx)
	})
	return server, store
}

func customSnapshotPath(paths platform.RuntimePaths, id lifecycle.OperationID) string {
	return filepath.Join(paths.Root, testCustomSnapshotsDir, id.String()+".json")
}

func writeCustomRouter(t *testing.T, marker string) (string, []byte) {
	t.Helper()
	dir := t.TempDir()
	body := "#!/bin/sh\nexit 0\n"
	if marker != "" {
		body = "#!/bin/sh\ntouch '" + marker + "'\n"
	}
	raw := []byte(body)
	path := filepath.Join(dir, "router")
	if err := os.WriteFile(path, raw, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path, raw
}

func writeCustomSnapshot(t *testing.T, paths platform.RuntimePaths, id lifecycle.OperationID, settingsRevision lifecycle.Revision, routerPath string) []byte {
	t.Helper()
	dir := filepath.Join(paths.Root, testCustomSnapshotsDir)
	if err := platform.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(struct {
		SchemaVersion int                `json:"schema_version"`
		Revision      lifecycle.Revision `json:"revision"`
		RouterPath    string             `json:"router_path"`
	}{SchemaVersion: 1, Revision: settingsRevision, RouterPath: routerPath})
	if err != nil {
		t.Fatal(err)
	}
	path := customSnapshotPath(paths, id)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	return raw
}

func writeRawCustomSnapshot(t *testing.T, path string, raw []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, raw, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func customRegisterRequest(id lifecycle.OperationID, expected, settings lifecycle.Revision, snapshotSHA string) lifecycle.Request {
	snapshotRef := id
	return lifecycle.Request{
		V:                1,
		ID:               id,
		Method:           lifecycle.MethodRegisterCustom,
		ExpectedRevision: revision(expected),
		Payload: &lifecycle.RegisterCustomPayload{
			SnapshotRef:      snapshotRef,
			SnapshotSHA256:   snapshotSHA,
			SettingsRevision: settings,
		},
	}
}

func customOperationQueryRequest(queryID, operationID lifecycle.OperationID) lifecycle.Request {
	return lifecycle.Request{
		V:      1,
		ID:     queryID,
		Method: lifecycle.MethodOperationResult,
		Payload: &lifecycle.OperationResultPayload{
			OperationID: operationID,
		},
	}
}

func queryCustomOperation(t *testing.T, server *Server, operationID lifecycle.OperationID) lifecycle.OperationResult {
	t.Helper()
	reply := server.Handle(context.Background(), customOperationQueryRequest(testQueryID, operationID))
	if reply.Error != nil {
		t.Fatalf("operation_result error = %+v", reply.Error)
	}
	result, ok := reply.Result.(*lifecycle.OperationResult)
	if !ok {
		t.Fatalf("operation_result result = %#v", reply.Result)
	}
	if result.Kind != lifecycle.ResultKindOperationResult || result.OperationID != operationID {
		t.Fatalf("operation_result = %+v", result)
	}
	return *result
}

func waitCustomResultState(t *testing.T, server *Server, id lifecycle.OperationID, want string) *lifecycle.CoordinationResult {
	t.Helper()
	var found *lifecycle.CoordinationResult
	waitFor(t, 10*time.Second, func() bool {
		result := queryCustomOperation(t, server, id)
		if result.Record != nil && result.Record.State == want {
			record := *result.Record
			found = &record
			return true
		}
		return false
	})
	if found == nil {
		t.Fatalf("operation %s did not reach state %q", id, want)
	}
	return found
}

func waitOnlyInputSnapshot(t *testing.T, paths platform.RuntimePaths, input lifecycle.OperationID) {
	t.Helper()
	dir := filepath.Join(paths.Root, testCustomSnapshotsDir)
	waitFor(t, 10*time.Second, func() bool {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return false
		}
		for _, entry := range entries {
			if entry.Name() != input.String()+".json" {
				return false
			}
		}
		return true
	})
}

func onlyPrivateSnapshot(t *testing.T, paths platform.RuntimePaths, input lifecycle.OperationID) string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(paths.Root, testCustomSnapshotsDir))
	if err != nil {
		t.Fatal(err)
	}
	private := ""
	for _, entry := range entries {
		if entry.Name() == input.String()+".json" {
			continue
		}
		if private != "" {
			t.Fatalf("multiple manager snapshots: %v", entries)
		}
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 || !info.Mode().IsRegular() {
			t.Fatalf("manager snapshot mode = %v, want regular 0600", info.Mode())
		}
		private = filepath.Join(paths.Root, testCustomSnapshotsDir, entry.Name())
	}
	if private == "" {
		t.Fatal("manager-owned snapshot is missing")
	}
	return private
}

func assertPrivateMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != want {
		t.Fatalf("%s mode = %#o, want %#o", path, info.Mode().Perm(), want)
	}
}

func TestCustomRegistrationSnapshotSwapBeforeACK(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, _ := customRegistrationServer(t)
	paths := server.opts.Paths
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	originalRouter, originalRaw := writeCustomRouter(t, "")
	swappedRouter, swappedRaw := writeCustomRouter(t, filepath.Join(t.TempDir(), "swapped-marker"))
	settingsRevision := lifecycle.Revision(9007199254740993)
	originalSnapshot := writeCustomSnapshot(t, paths, id, settingsRevision, originalRouter)
	snapshotSHA := sha256HexForTest(originalSnapshot)
	request := customRegisterRequest(id, 1, settingsRevision, snapshotSHA)

	captured := make(chan struct{}, 1)
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	customSnapshotAfterCapture = func(lifecycle.OperationID) {
		captured <- struct{}{}
		<-release
	}

	server.writeMu.Lock()
	locked := true
	defer func() {
		if locked {
			server.writeMu.Unlock()
		}
	}()
	replyCh := make(chan lifecycle.Reply, 1)
	go func() { replyCh <- server.Handle(context.Background(), request) }()

	select {
	case <-captured:
	case <-time.After(10 * time.Second):
		t.Fatal("manager did not capture the snapshot")
	}
	if err := platform.VerifyRuntimeDir(filepath.Join(paths.Root, testCustomSnapshotsDir)); err != nil {
		t.Fatalf("snapshot directory: %v", err)
	}
	assertPrivateMode(t, customSnapshotPath(paths, id), 0o600)
	private := onlyPrivateSnapshot(t, paths, id)
	if err := platform.VerifyPrivateFile(private); err != nil {
		t.Fatalf("manager snapshot: %v", err)
	}

	swappedSnapshot := writeCustomSnapshot(t, paths, id, settingsRevision, swappedRouter)
	if sha256HexForTest(swappedSnapshot) == snapshotSHA {
		t.Fatal("test snapshot replacement did not change bytes")
	}
	close(release)
	released = true
	server.writeMu.Unlock()
	locked = false

	reply := <-replyCh
	accepted := replyAccepted(t, reply)
	if accepted.OperationID != id {
		t.Fatalf("accepted operation = %s", accepted.OperationID)
	}
	record := waitCustomResultState(t, server, id, lifecycle.CoordinationStateCompleted)
	if record.ResultCode != lifecycle.CoordinationResultCustomRegistered || record.Candidate == nil {
		t.Fatalf("completed record = %+v", record)
	}
	if record.Candidate.Build.BinarySHA256 != sha256HexForTest(originalRaw) {
		t.Fatalf("candidate build used mutable GUI input: got %s want %s", record.Candidate.Build.BinarySHA256, sha256HexForTest(originalRaw))
	}
	if record.Candidate.Build.BinarySHA256 == sha256HexForTest(swappedRaw) {
		t.Fatal("candidate was built from the post-capture replacement")
	}
	binding, ok := record.Binding.(*lifecycle.CustomOperationBinding)
	if !ok || binding.SnapshotSHA256 != snapshotSHA || binding.SettingsRevision != settingsRevision || binding.SnapshotRef != id {
		t.Fatalf("captured binding = %#v", record.Binding)
	}
	waitOnlyInputSnapshot(t, paths, id)
}

func TestCustomRegistrationDeleteAfterACK(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, _ := customRegistrationServer(t)
	paths := server.opts.Paths
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	router, raw := writeCustomRouter(t, "")
	settingsRevision := lifecycle.Revision(42)
	snapshot := writeCustomSnapshot(t, paths, id, settingsRevision, router)
	request := customRegisterRequest(id, 1, settingsRevision, sha256HexForTest(snapshot))

	snapshotDir := filepath.Join(paths.Root, testCustomSnapshotsDir)
	sentinel := filepath.Join(snapshotDir, "unrelated-private-file")
	writeRawCustomSnapshot(t, sentinel, []byte("not manager-owned"), 0o600)

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	customStage = func(ctx context.Context, source string, runtimePaths platform.RuntimePaths) (coreruntime.Candidate, error) {
		once.Do(func() { close(started) })
		<-release
		return coreruntime.StageCustom(ctx, source, runtimePaths)
	}

	reply := server.Handle(context.Background(), request)
	accepted := replyAccepted(t, reply)
	if accepted.OperationID != id {
		t.Fatalf("accepted operation = %s", accepted.OperationID)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not start")
	}
	if err := os.Remove(customSnapshotPath(paths, id)); err != nil {
		t.Fatal(err)
	}
	close(release)

	record := waitCustomResultState(t, server, id, lifecycle.CoordinationStateCompleted)
	if record.Candidate == nil || record.Candidate.Build.BinarySHA256 != sha256HexForTest(raw) {
		t.Fatalf("candidate after GUI input deletion = %+v", record.Candidate)
	}
	waitFor(t, 10*time.Second, func() bool {
		entries, err := os.ReadDir(snapshotDir)
		if err != nil {
			return false
		}
		if len(entries) != 1 || entries[0].Name() != filepath.Base(sentinel) {
			return false
		}
		return true
	})
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("cleanup deleted an unrelated file: %v", err)
	}
	if _, err := os.Stat(customSnapshotPath(paths, id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("GUI input unexpectedly exists: %v", err)
	}
}

func TestCustomRegistrationDedupWithoutSnapshot(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, _ := customRegistrationServer(t)
	paths := server.opts.Paths
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	router, _ := writeCustomRouter(t, "")
	settingsRevision := lifecycle.Revision(7)
	snapshot := writeCustomSnapshot(t, paths, id, settingsRevision, router)
	request := customRegisterRequest(id, 1, settingsRevision, sha256HexForTest(snapshot))
	first := replyAccepted(t, server.Handle(context.Background(), request))
	waitCustomResultState(t, server, id, lifecycle.CoordinationStateCompleted)

	if err := os.Remove(customSnapshotPath(paths, id)); err != nil {
		t.Fatal(err)
	}
	beforeRevision := server.currentJournal().Revision
	beforeReceipts := len(server.currentJournal().RecentCommands)

	var captured atomic.Int32
	customSnapshotAfterCapture = func(lifecycle.OperationID) { captured.Add(1) }
	replay := server.Handle(context.Background(), request)
	replayed := replyAccepted(t, replay)
	if replayed.AcceptedRevision != first.AcceptedRevision {
		t.Fatalf("dedup accepted revision = %d, want %d", replayed.AcceptedRevision, first.AcceptedRevision)
	}
	if captured.Load() != 0 {
		t.Fatal("dedup reread the deleted GUI snapshot")
	}
	after := server.currentJournal()
	if after.Revision != beforeRevision || len(after.RecentCommands) != beforeReceipts {
		t.Fatalf("dedup changed state: revision %d->%d receipts %d->%d", beforeRevision, after.Revision, beforeReceipts, len(after.RecentCommands))
	}

	conflict := customRegisterRequest(id, 1, settingsRevision, strings.Repeat("b", 64))
	reply := server.Handle(context.Background(), conflict)
	if reply.Error == nil || reply.Error.Code != lifecycle.CodeRequestIDConflict {
		t.Fatalf("same id changed digest error = %+v", reply.Error)
	}
}

func TestCustomRegistrationConcurrentSameID(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, _ := customRegistrationServer(t)
	paths := server.opts.Paths
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	router, raw := writeCustomRouter(t, "")
	settingsRevision := lifecycle.Revision(11)
	snapshot := writeCustomSnapshot(t, paths, id, settingsRevision, router)
	request := customRegisterRequest(id, 1, settingsRevision, sha256HexForTest(snapshot))

	var stageCalls atomic.Int32
	customStage = func(ctx context.Context, source string, runtimePaths platform.RuntimePaths) (coreruntime.Candidate, error) {
		stageCalls.Add(1)
		return coreruntime.StageCustom(ctx, source, runtimePaths)
	}
	var captures atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	customSnapshotAfterCapture = func(lifecycle.OperationID) {
		if captures.Add(1) == 2 {
			releaseOnce.Do(func() { close(release) })
		}
		<-release
	}

	replies := make(chan lifecycle.Reply, 2)
	for i := 0; i < 2; i++ {
		go func() { replies <- server.Handle(context.Background(), request) }()
	}
	select {
	case <-release:
	case <-time.After(10 * time.Second):
		t.Fatal("both handlers did not capture the same request")
	}
	first := replyAccepted(t, <-replies)
	second := replyAccepted(t, <-replies)
	if first.AcceptedRevision != second.AcceptedRevision {
		t.Fatalf("same-ID ACKs differ: %d vs %d", first.AcceptedRevision, second.AcceptedRevision)
	}
	record := waitCustomResultState(t, server, id, lifecycle.CoordinationStateCompleted)
	if record.Candidate == nil || record.Candidate.Build.BinarySHA256 != sha256HexForTest(raw) {
		t.Fatalf("completed record = %+v", record)
	}
	if got := stageCalls.Load(); got != 1 {
		t.Fatalf("StageCustom calls = %d, want 1", got)
	}
}

func TestCustomRegistrationConcurrentSameIDAfterCaptureFailure(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, _ := customRegistrationServer(t)
	paths := server.opts.Paths
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	router, _ := writeCustomRouter(t, "")
	settingsRevision := lifecycle.Revision(12)
	snapshot := writeCustomSnapshot(t, paths, id, settingsRevision, router)
	request := customRegisterRequest(id, 1, settingsRevision, sha256HexForTest(snapshot))

	captured := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	failed := make(chan struct{}, 1)
	releaseFailed := make(chan struct{})
	var closeFirst, closeFailed sync.Once
	t.Cleanup(func() {
		closeFirst.Do(func() { close(releaseFirst) })
		closeFailed.Do(func() { close(releaseFailed) })
	})
	customSnapshotAfterCapture = func(lifecycle.OperationID) {
		captured <- struct{}{}
		<-releaseFirst
	}
	customSnapshotAfterFailure = func(lifecycle.OperationID) {
		failed <- struct{}{}
		<-releaseFailed
	}
	releaseWorker := make(chan struct{})
	var closeWorker sync.Once
	t.Cleanup(func() { closeWorker.Do(func() { close(releaseWorker) }) })
	var stageCalls atomic.Int32
	customStage = func(ctx context.Context, source string, runtimePaths platform.RuntimePaths) (coreruntime.Candidate, error) {
		stageCalls.Add(1)
		<-releaseWorker
		return coreruntime.StageCustom(ctx, source, runtimePaths)
	}

	firstCh := make(chan lifecycle.Reply, 1)
	go func() { firstCh <- server.Handle(context.Background(), request) }()
	select {
	case <-captured:
	case <-time.After(10 * time.Second):
		t.Fatal("first handler did not capture")
	}
	if err := os.Remove(customSnapshotPath(paths, id)); err != nil {
		t.Fatal(err)
	}
	secondCh := make(chan lifecycle.Reply, 1)
	go func() { secondCh <- server.Handle(context.Background(), request) }()
	select {
	case <-failed:
	case <-time.After(10 * time.Second):
		t.Fatal("second handler did not observe the capture failure")
	}
	closeFirst.Do(func() { close(releaseFirst) })
	first := replyAccepted(t, <-firstCh)
	server.writeMu.Lock()
	server.mu.Lock()
	server.handoff = true
	server.mu.Unlock()
	server.writeMu.Unlock()
	before := server.currentJournal()
	beforeBytes, err := os.ReadFile(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	closeFailed.Do(func() { close(releaseFailed) })
	second := replyAccepted(t, <-secondCh)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("dedup ACK = %+v, want original %+v", second, first)
	}
	afterBytes, err := os.ReadFile(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(server.currentJournal(), before) || string(afterBytes) != string(beforeBytes) {
		t.Fatal("same-ID replay changed journal/receipt/intent")
	}
	server.writeMu.Lock()
	server.mu.Lock()
	server.handoff = false
	server.mu.Unlock()
	server.writeMu.Unlock()
	closeWorker.Do(func() { close(releaseWorker) })
	waitCustomResultState(t, server, id, lifecycle.CoordinationStateCompleted)
	if got := stageCalls.Load(); got != 1 {
		t.Fatalf("StageCustom calls = %d, want 1", got)
	}
}

func TestCustomRegistrationConcurrentGUI(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, _ := customRegistrationServer(t)
	paths := server.opts.Paths
	firstID, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	firstRouter, _ := writeCustomRouter(t, "")
	secondRouter, _ := writeCustomRouter(t, "")
	settingsRevision := lifecycle.Revision(13)
	firstSnapshot := writeCustomSnapshot(t, paths, firstID, settingsRevision, firstRouter)
	secondSnapshot := writeCustomSnapshot(t, paths, secondID, settingsRevision, secondRouter)
	firstRequest := customRegisterRequest(firstID, 1, settingsRevision, sha256HexForTest(firstSnapshot))
	secondRequest := customRegisterRequest(secondID, 1, settingsRevision, sha256HexForTest(secondSnapshot))

	var captures atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	customSnapshotAfterCapture = func(lifecycle.OperationID) {
		if captures.Add(1) == 2 {
			releaseOnce.Do(func() { close(release) })
		}
		<-release
	}
	var stageCalls atomic.Int32
	customStage = func(ctx context.Context, source string, runtimePaths platform.RuntimePaths) (coreruntime.Candidate, error) {
		stageCalls.Add(1)
		return coreruntime.StageCustom(ctx, source, runtimePaths)
	}

	ch := make(chan lifecycle.Reply, 2)
	go func() { ch <- server.Handle(context.Background(), firstRequest) }()
	go func() { ch <- server.Handle(context.Background(), secondRequest) }()
	select {
	case <-release:
	case <-time.After(10 * time.Second):
		t.Fatal("both GUIs did not capture their snapshots")
	}
	var acceptedID lifecycle.OperationID
	for i := 0; i < 2; i++ {
		reply := <-ch
		if reply.Error != nil {
			if reply.Error.Code != lifecycle.CodeRevisionConflict {
				t.Fatalf("loser error = %+v", reply.Error)
			}
			continue
		}
		accepted := replyAccepted(t, reply)
		if acceptedID != "" {
			t.Fatalf("both GUIs were accepted: %s and %s", acceptedID, accepted.OperationID)
		}
		acceptedID = accepted.OperationID
	}
	if acceptedID == "" {
		t.Fatal("no registration was accepted")
	}
	waitCustomResultState(t, server, acceptedID, lifecycle.CoordinationStateCompleted)
	if got := stageCalls.Load(); got != 1 {
		t.Fatalf("StageCustom calls = %d, want 1", got)
	}
}

func TestCustomRegistrationPostCaptureArbitration(t *testing.T) {
	for _, failedCapture := range []bool{true, false} {
		for _, change := range []string{"revision", "reservation", "admission", "revision and admission"} {
			t.Run(fmt.Sprintf("failed_capture=%t/%s", failedCapture, change), func(t *testing.T) {
				resetCustomRegistrationSeams(t)
				server, _ := customRegistrationServer(t)
				router, _ := writeCustomRouter(t, "")
				snapshot := writeCustomSnapshot(t, server.opts.Paths, opA, 3, router)
				request := customRegisterRequest(opA, 1, 3, sha256HexForTest(snapshot))
				if failedCapture {
					if err := os.Remove(customSnapshotPath(server.opts.Paths, opA)); err != nil {
						t.Fatal(err)
					}
				}
				captured := make(chan struct{})
				release := make(chan struct{})
				barrier := func(lifecycle.OperationID) { close(captured); <-release }
				if failedCapture {
					customSnapshotAfterFailure = barrier
				} else {
					customSnapshotAfterCapture = barrier
				}
				replies := make(chan lifecycle.Reply, 1)
				done := make(chan struct{})
				var once sync.Once
				t.Cleanup(func() {
					once.Do(func() { close(release) })
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Error("capture handler did not return")
					}
				})
				go func() {
					defer close(done)
					replies <- server.Handle(context.Background(), request)
				}()
				select {
				case <-captured:
				case <-time.After(5 * time.Second):
					t.Fatal("handler did not reach post-capture barrier")
				}
				wantCode := lifecycle.CodeTransactionBusy
				if strings.Contains(change, "revision") {
					accepted := replyAccepted(t, server.Handle(context.Background(), lifecycle.Request{
						V: 1, ID: opB, Method: lifecycle.MethodSetAutoPolicy, ExpectedRevision: revision(1),
						Payload: &lifecycle.SetAutoPolicyPayload{Enabled: false},
					}))
					if accepted.AcceptedRevision != 2 {
						t.Fatalf("concurrent accepted revision = %d, want 2", accepted.AcceptedRevision)
					}
					wantCode = lifecycle.CodeRevisionConflict
				}
				server.writeMu.Lock()
				if change == "reservation" {
					server.reserve(lifecycle.MethodPrepareCandidate, opB)
				}
				if strings.Contains(change, "admission") {
					server.mu.Lock()
					server.handoff = true
					server.mu.Unlock()
				}
				server.writeMu.Unlock()
				before := server.currentJournal()
				beforeBytes, err := os.ReadFile(server.opts.Paths.ManagerStatePath)
				if err != nil {
					t.Fatal(err)
				}
				status := server.status()
				once.Do(func() { close(release) })
				result := <-replies
				if result.Error == nil || result.Error.Code != wantCode || result.Result != nil {
					t.Fatalf("post-capture error = %+v, result = %#v, want %s", result.Error, result.Result, wantCode)
				}
				if wantCode == lifecycle.CodeRevisionConflict && !reflect.DeepEqual(result.Error.CurrentStatus, &status) {
					t.Fatalf("conflict current_status = %+v, want %+v", result.Error.CurrentStatus, status)
				}
				afterBytes, err := os.ReadFile(server.opts.Paths.ManagerStatePath)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(server.currentJournal(), before) || string(afterBytes) != string(beforeBytes) {
					t.Fatal("rejected capture changed journal/receipt/intent")
				}
				waitOnlyInputSnapshot(t, server.opts.Paths, opA)
			})
		}
	}
}

func TestCustomRegistrationSnapshotUnicode(t *testing.T) {
	for _, tc := range []struct {
		name, encoded, decoded string
		valid                  bool
	}{
		{name: "invalid UTF8", encoded: string([]byte{0xff}), decoded: "�"},
		{name: "unpaired high surrogate", encoded: `\ud800`, decoded: "�"},
		{name: "unpaired low surrogate", encoded: `\udc00`, decoded: "�"},
		{name: "high surrogate followed by scalar", encoded: `\ud800\u0061`, decoded: "�a"},
		{name: "UTF8 replacement character", encoded: "�", decoded: "�", valid: true},
		{name: "escaped replacement character", encoded: `\ufffd`, decoded: "�", valid: true},
		{name: "supplementary surrogate pair", encoded: `\ud83d\ude80`, decoded: "🚀", valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetCustomRegistrationSeams(t)
			server, _ := customRegistrationServer(t)
			router, binary := writeCustomRouter(t, "")
			routerPath := filepath.Join(filepath.Dir(router), tc.decoded)
			if err := os.Rename(router, routerPath); err != nil {
				t.Fatal(err)
			}
			// Keep every source path inside this test's private directory, including
			// the lossy replacement that the old decoder would stage.
			prefix, err := json.Marshal(filepath.Dir(router) + string(filepath.Separator))
			if err != nil {
				t.Fatal(err)
			}
			raw := []byte(`{"schema_version":1,"revision":"3","router_path":` + string(prefix[:len(prefix)-1]) + tc.encoded + `"}`)
			if err := platform.EnsurePrivateDir(filepath.Join(server.opts.Paths.Root, testCustomSnapshotsDir)); err != nil {
				t.Fatal(err)
			}
			writeRawCustomSnapshot(t, customSnapshotPath(server.opts.Paths, opA), raw, 0o600)
			before := server.currentJournal()
			beforeBytes, err := os.ReadFile(server.opts.Paths.ManagerStatePath)
			if err != nil {
				t.Fatal(err)
			}
			result := server.Handle(context.Background(), customRegisterRequest(opA, 1, 3, sha256HexForTest(raw)))
			if tc.valid {
				replyAccepted(t, result)
				record := waitCustomResultState(t, server, opA, lifecycle.CoordinationStateCompleted)
				if record.Candidate == nil || record.Candidate.Build.BinarySHA256 != sha256HexForTest(binary) {
					t.Fatalf("valid Unicode did not stage the exact source: %+v", record)
				}
				return
			}
			if err := server.Close(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := server.WaitWorkers(ctx); err != nil {
				t.Fatal(err)
			}
			if result.Error == nil || result.Error.Code != lifecycle.CodeInvalidRequest || result.Result != nil {
				t.Errorf("malformed Unicode error = %+v, result = %#v, want invalid_request", result.Error, result.Result)
			}
			afterBytes, err := os.ReadFile(server.opts.Paths.ManagerStatePath)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(server.currentJournal(), before) || string(afterBytes) != string(beforeBytes) {
				t.Error("malformed Unicode created a receipt/intent/result or changed journal bytes")
			}
			entries, err := os.ReadDir(server.opts.Paths.VersionsDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Errorf("malformed Unicode staged output: %v", entries)
			}
			waitOnlyInputSnapshot(t, server.opts.Paths, opA)
		})
	}
}

func TestCustomRegistrationCancelWaitsForWorker(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, _ := customRegistrationServer(t)
	paths := server.opts.Paths
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	router, _ := writeCustomRouter(t, "")
	settingsRevision := lifecycle.Revision(15)
	snapshot := writeCustomSnapshot(t, paths, id, settingsRevision, router)
	request := customRegisterRequest(id, 1, settingsRevision, sha256HexForTest(snapshot))

	customStageCancelBudget = 20 * time.Millisecond
	started := make(chan struct{})
	contextDone := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	customStage = func(ctx context.Context, source string, runtimePaths platform.RuntimePaths) (coreruntime.Candidate, error) {
		close(started)
		<-ctx.Done()
		close(contextDone)
		<-release
		return coreruntime.Candidate{}, ctx.Err()
	}

	reply := server.Handle(context.Background(), request)
	accepted := replyAccepted(t, reply)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not start")
	}
	select {
	case <-contextDone:
	case <-time.After(10 * time.Second):
		t.Fatal("cancel budget did not request cancellation")
	}
	journal := server.currentJournal()
	if journal.Execution == nil || journal.Execution.OperationID != id {
		t.Fatal("cancel released the active writer reservation")
	}
	if got := server.Reserved(); got != lifecycle.MethodRegisterCustom {
		t.Fatalf("reservation = %q, want %q", got, lifecycle.MethodRegisterCustom)
	}
	active := queryCustomOperation(t, server, id)
	if active.Record == nil || active.Record.State != lifecycle.CoordinationStateAccepted ||
		active.Record.CompletedRevision != nil || active.Record.ResultCode != "" {
		t.Fatalf("cancel terminalized before the writer returned: %+v", active.Record)
	}
	if accepted.AcceptedRevision != 2 {
		t.Fatalf("accepted revision = %d", accepted.AcceptedRevision)
	}

	once.Do(func() { close(release) })
	record := waitCustomResultState(t, server, id, lifecycle.CoordinationStateFailed)
	if record.ResultCode != lifecycle.CoordinationResultCustomRegistrationCancel || record.CompletedRevision == nil {
		t.Fatalf("cancelled record = %+v", record)
	}
	waitFor(t, 10*time.Second, func() bool {
		journal := server.currentJournal()
		return journal.Execution == nil && server.Reserved() == ""
	})
	waitOnlyInputSnapshot(t, paths, id)
}

func TestCustomRegistrationPublishFailureKeepsAccepted(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, store := customRegistrationServer(t)
	paths := server.opts.Paths
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	router, _ := writeCustomRouter(t, "")
	settingsRevision := lifecycle.Revision(17)
	snapshot := writeCustomSnapshot(t, paths, id, settingsRevision, router)
	request := customRegisterRequest(id, 1, settingsRevision, sha256HexForTest(snapshot))

	attempted := make(chan error, 1)
	customAfterFinishAttempt = func(err error) { attempted <- err }
	customStage = func(ctx context.Context, source string, runtimePaths platform.RuntimePaths) (coreruntime.Candidate, error) {
		candidate, err := coreruntime.StageCustom(ctx, source, runtimePaths)
		if err != nil {
			return candidate, err
		}
		if err := os.WriteFile(store.fencePath(), []byte("publication-uncertain"), 0o600); err != nil {
			return coreruntime.Candidate{}, err
		}
		return candidate, nil
	}

	reply := server.Handle(context.Background(), request)
	replyAccepted(t, reply)
	// Acceptance is a durable commit before the ACK. The uncertainty assertion
	// is therefore relative to the accepted bytes: the failing terminal attempt
	// must not publish anything further.
	before, err := os.ReadFile(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-attempted:
		if !errors.Is(err, ErrJournalUncertain) {
			t.Fatalf("finish error = %v, want publication uncertainty", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not attempt the terminal commit")
	}
	if _, err := os.Lstat(store.fencePath()); err != nil {
		t.Fatalf("fence was removed: %v", err)
	}
	journal := server.currentJournal()
	if journal.Execution == nil || journal.Execution.Coordination == nil ||
		journal.Execution.OperationID != id || journal.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
		t.Fatalf("accepted intent was cleared after publication failure: %+v", journal.Execution)
	}
	if len(journal.CoordinationResults) != 0 {
		t.Fatalf("fabricated a terminal result: %+v", journal.CoordinationResults)
	}
	if got := server.Reserved(); got != lifecycle.MethodRegisterCustom {
		t.Fatalf("reservation = %q, want active writer", got)
	}
	if journal.LaunchTarget != nil || journal.Candidate != nil {
		t.Fatal("failed registration changed a global target/candidate")
	}
	after, err := os.ReadFile(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("publication failure changed durable journal bytes")
	}
}

func TestCustomRegistrationNoTargetChange(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, _ := customRegistrationServer(t)
	paths := server.opts.Paths
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "executed")
	router, raw := writeCustomRouter(t, marker)
	settingsRevision := lifecycle.Revision(21)
	snapshot := writeCustomSnapshot(t, paths, id, settingsRevision, router)
	request := customRegisterRequest(id, 1, settingsRevision, sha256HexForTest(snapshot))

	accepted := replyAccepted(t, server.Handle(context.Background(), request))
	record := waitCustomResultState(t, server, id, lifecycle.CoordinationStateCompleted)
	if record.ResultCode != lifecycle.CoordinationResultCustomRegistered || record.Candidate == nil {
		t.Fatalf("completed record = %+v", record)
	}
	buildID := "custom-" + sha256HexForTest(raw)
	if record.Candidate.CandidateID != buildID || record.Candidate.Build.BuildID != buildID {
		t.Fatalf("candidate identity = %+v, want %s", record.Candidate, buildID)
	}
	if record.Candidate.AutoEligible {
		t.Fatal("custom candidate was marked auto eligible")
	}
	candidatePath := filepath.Join(paths.VersionsDir, buildID, platform.CoreExecutableName)
	if _, err := os.Stat(candidatePath); err != nil {
		t.Fatalf("published candidate: %v", err)
	}
	if err := platform.VerifyRuntimeExecutable(candidatePath); err != nil {
		t.Fatalf("published candidate permissions: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("custom source was executed: %v", err)
	}
	journal := server.currentJournal()
	if journal.Execution != nil || journal.LaunchTarget != nil || journal.Candidate != nil {
		t.Fatalf("registration changed global state: %+v", journal)
	}
	status := replyStatus(t, server.Handle(context.Background(), statusRequest()))
	if status.LaunchTarget != nil || status.Candidate != nil || status.Core.State != lifecycle.CoreAbsent {
		t.Fatalf("status changed target/candidate/core: %+v", status)
	}
	if record.CompletedRevision == nil || *record.CompletedRevision != accepted.AcceptedRevision+1 {
		t.Fatalf("completed revision = %v, accepted = %d", record.CompletedRevision, accepted.AcceptedRevision)
	}
	waitOnlyInputSnapshot(t, paths, id)
	assertPrivateMode(t, customSnapshotPath(paths, id), 0o600)
	if _, err := os.Stat(filepath.Join(paths.Root, testCustomSnapshotsDir)); err != nil {
		t.Fatal(err)
	}
}

func TestCustomRegistrationInvalidSnapshot(t *testing.T) {
	tests := []struct {
		name   string
		code   string
		mutate func(t *testing.T, path string, request *lifecycle.Request, settings lifecycle.Revision)
	}{
		{name: "missing file", code: lifecycle.CodeIO, mutate: func(t *testing.T, _ string, _ *lifecycle.Request, _ lifecycle.Revision) {}},
		{name: "unknown field", code: lifecycle.CodeInvalidRequest, mutate: func(t *testing.T, path string, request *lifecycle.Request, settings lifecycle.Revision) {
			raw := []byte(fmt.Sprintf(`{"schema_version":1,"revision":"%d","router_path":"/bin/echo","extra":true}`, settings))
			writeRawCustomSnapshot(t, path, raw, 0o600)
			request.Payload.(*lifecycle.RegisterCustomPayload).SnapshotSHA256 = sha256HexForTest(raw)
		}},
		{name: "missing field", code: lifecycle.CodeInvalidRequest, mutate: func(t *testing.T, path string, request *lifecycle.Request, settings lifecycle.Revision) {
			raw := []byte(fmt.Sprintf(`{"schema_version":1,"revision":"%d"}`, settings))
			writeRawCustomSnapshot(t, path, raw, 0o600)
			request.Payload.(*lifecycle.RegisterCustomPayload).SnapshotSHA256 = sha256HexForTest(raw)
		}},
		{name: "duplicate field", code: lifecycle.CodeInvalidRequest, mutate: func(t *testing.T, path string, request *lifecycle.Request, settings lifecycle.Revision) {
			raw := []byte(fmt.Sprintf(`{"schema_version":1,"revision":"%d","revision":"%d","router_path":"/bin/echo"}`, settings, settings))
			writeRawCustomSnapshot(t, path, raw, 0o600)
			request.Payload.(*lifecycle.RegisterCustomPayload).SnapshotSHA256 = sha256HexForTest(raw)
		}},
		{name: "wrong schema", code: lifecycle.CodeInvalidRequest, mutate: func(t *testing.T, path string, request *lifecycle.Request, settings lifecycle.Revision) {
			raw := []byte(fmt.Sprintf(`{"schema_version":2,"revision":"%d","router_path":"/bin/echo"}`, settings))
			writeRawCustomSnapshot(t, path, raw, 0o600)
			request.Payload.(*lifecycle.RegisterCustomPayload).SnapshotSHA256 = sha256HexForTest(raw)
		}},
		{name: "revision mismatch", code: lifecycle.CodeInvalidRequest, mutate: func(t *testing.T, path string, request *lifecycle.Request, settings lifecycle.Revision) {
			raw := []byte(fmt.Sprintf(`{"schema_version":1,"revision":"%d","router_path":"/bin/echo"}`, settings+1))
			writeRawCustomSnapshot(t, path, raw, 0o600)
			request.Payload.(*lifecycle.RegisterCustomPayload).SnapshotSHA256 = sha256HexForTest(raw)
		}},
		{name: "digest mismatch", code: lifecycle.CodeInvalidRequest, mutate: func(t *testing.T, _ string, request *lifecycle.Request, _ lifecycle.Revision) {
			request.Payload.(*lifecycle.RegisterCustomPayload).SnapshotSHA256 = strings.Repeat("a", 64)
		}},
		{name: "relative router path", code: lifecycle.CodeInvalidRequest, mutate: func(t *testing.T, path string, request *lifecycle.Request, settings lifecycle.Revision) {
			raw := []byte(fmt.Sprintf(`{"schema_version":1,"revision":"%d","router_path":"router"}`, settings))
			writeRawCustomSnapshot(t, path, raw, 0o600)
			request.Payload.(*lifecycle.RegisterCustomPayload).SnapshotSHA256 = sha256HexForTest(raw)
		}},
		{name: "oversized", code: lifecycle.CodeInvalidRequest, mutate: func(t *testing.T, path string, request *lifecycle.Request, _ lifecycle.Revision) {
			raw := make([]byte, (64<<10)+1)
			for i := range raw {
				raw[i] = 'x'
			}
			writeRawCustomSnapshot(t, path, raw, 0o600)
			request.Payload.(*lifecycle.RegisterCustomPayload).SnapshotSHA256 = sha256HexForTest(raw)
		}},
		{name: "insecure mode", code: lifecycle.CodeInvalidRequest, mutate: func(t *testing.T, path string, request *lifecycle.Request, _ lifecycle.Revision) {
			raw := []byte(`{"schema_version":1,"revision":"1","router_path":"/bin/echo"}`)
			writeRawCustomSnapshot(t, path, raw, 0o644)
		}},
		{name: "symlink", code: lifecycle.CodeInvalidRequest, mutate: func(t *testing.T, path string, request *lifecycle.Request, _ lifecycle.Revision) {
			target := filepath.Join(t.TempDir(), "target.json")
			raw := []byte(`{"schema_version":1,"revision":"1","router_path":"/bin/echo"}`)
			writeRawCustomSnapshot(t, target, raw, 0o600)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "snapshot ref mismatch", code: lifecycle.CodeInvalidRequest, mutate: func(t *testing.T, _ string, request *lifecycle.Request, _ lifecycle.Revision) {
			other, err := lifecycle.NewOperationID()
			if err != nil {
				t.Fatal(err)
			}
			request.Payload.(*lifecycle.RegisterCustomPayload).SnapshotRef = other
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resetCustomRegistrationSeams(t)
			server, _ := customRegistrationServer(t)
			paths := server.opts.Paths
			id, err := lifecycle.NewOperationID()
			if err != nil {
				t.Fatal(err)
			}
			settings := lifecycle.Revision(3)
			router, _ := writeCustomRouter(t, "")
			snapshot := writeCustomSnapshot(t, paths, id, settings, router)
			request := customRegisterRequest(id, 1, settings, sha256HexForTest(snapshot))
			path := customSnapshotPath(paths, id)
			tc.mutate(t, path, &request, settings)
			if tc.code == lifecycle.CodeIO {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			before := server.currentJournal()
			reply := server.Handle(context.Background(), request)
			if reply.Error == nil || reply.Error.Code != tc.code {
				t.Fatalf("error = %+v, want %s", reply.Error, tc.code)
			}
			after := server.currentJournal()
			if after.Revision != before.Revision || after.Execution != nil || len(after.CoordinationResults) != 0 {
				t.Fatalf("invalid snapshot changed journal: %+v", after)
			}
			entries, err := os.ReadDir(paths.VersionsDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("invalid snapshot staged a version: %v", entries)
			}
		})
	}
}

func TestCustomRegistrationV1AndCapabilityGates(t *testing.T) {
	resetCustomRegistrationSeams(t)

	// A v1 journal must not advertise or accept the new methods even when the
	// explicit Options carry the tokens. The passive constructor alone decides
	// nothing, so this is the plain v1 manager view without a migration.
	opts := testOptions(t, nil)
	opts.Capabilities = append(opts.Capabilities,
		lifecycle.CapabilityManagerOwnedCustomV1,
		lifecycle.CapabilityManagerOperationResultV1,
		lifecycle.CapabilityManagerHandoffClaimV1)
	store, err := NewJournalStore(opts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	opts.Store = store
	server, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.WaitWorkers(ctx)
	})
	if journal := server.currentJournal(); journal.Version != JournalVersion {
		t.Fatalf("passive construction changed the v1 journal: %d", journal.Version)
	}
	hello := server.Handle(context.Background(), lifecycle.Request{V: 1, ID: testQueryID, Method: lifecycle.MethodHello, Payload: &lifecycle.HelloPayload{}})
	if hello.Error != nil {
		t.Fatalf("hello error = %+v", hello.Error)
	}
	helloResult, ok := hello.Result.(*lifecycle.HelloResult)
	if !ok {
		t.Fatalf("hello result = %#v", hello.Result)
	}
	for _, capability := range []string{
		lifecycle.CapabilityManagerOwnedCustomV1,
		lifecycle.CapabilityManagerOperationResultV1,
		lifecycle.CapabilityManagerHandoffClaimV1,
	} {
		if hasCapability(helloResult.Capabilities, capability) {
			t.Fatalf("v1 hello advertised %s", capability)
		}
	}

	paths := server.opts.Paths
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	router, _ := writeCustomRouter(t, "")
	settings := lifecycle.Revision(1)
	snapshot := writeCustomSnapshot(t, paths, id, settings, router)
	register := customRegisterRequest(id, server.currentJournal().Revision, settings, sha256HexForTest(snapshot))
	before := server.currentJournal()
	if reply := server.Handle(context.Background(), register); reply.Error == nil || reply.Error.Code != lifecycle.CodeUnsupported {
		t.Fatalf("v1 register error = %+v", reply.Error)
	}
	if after := server.currentJournal(); after.Revision != before.Revision || after.Execution != nil {
		t.Fatalf("v1 register changed journal: %+v", after)
	}
	query := server.Handle(context.Background(), customOperationQueryRequest(testQueryID, id))
	if query.Error == nil || query.Error.Code != lifecycle.CodeUnsupported {
		t.Fatalf("v1 query error = %+v", query.Error)
	}

	v2, _ := customRegistrationServer(t)
	hello = v2.Handle(context.Background(), lifecycle.Request{V: 1, ID: testQueryID, Method: lifecycle.MethodHello, Payload: &lifecycle.HelloPayload{}})
	helloResult, _ = hello.Result.(*lifecycle.HelloResult)
	if !hasCapability(helloResult.Capabilities, lifecycle.CapabilityManagerOwnedCustomV1) ||
		!hasCapability(helloResult.Capabilities, lifecycle.CapabilityManagerOperationResultV1) {
		t.Fatalf("v2 hello capabilities = %v", helloResult.Capabilities)
	}
	if hasCapability(helloResult.Capabilities, lifecycle.CapabilityManagerHandoffClaimV1) {
		t.Fatal("unimplemented handoff capability was advertised")
	}
}
