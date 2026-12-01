//go:build darwin

package supervisor

import (
	"context"
	"sync"
	"testing"
	"time"

	"sluice/internal/lifecycle"
)

func autoPolicyRequest(id lifecycle.OperationID, expected lifecycle.Revision, enabled bool) lifecycle.Request {
	return lifecycle.Request{
		V:                1,
		ID:               id,
		Method:           lifecycle.MethodSetAutoPolicy,
		ExpectedRevision: revision(expected),
		Payload:          &lifecycle.SetAutoPolicyPayload{Enabled: enabled},
	}
}

func TestOperationResultOneView(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, _ := customRegistrationServer(t)
	paths := server.opts.Paths
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	router, raw := writeCustomRouter(t, "")
	settings := lifecycle.Revision(31)
	snapshot := writeCustomSnapshot(t, paths, id, settings, router)
	request := customRegisterRequest(id, 1, settings, sha256HexForTest(snapshot))

	finishReady := make(chan struct{})
	releaseFinish := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseFinish) }) })
	customBeforeFinishCommit = func() {
		close(finishReady)
		<-releaseFinish
	}

	accepted := replyAccepted(t, server.Handle(context.Background(), request))
	select {
	case <-finishReady:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not reach the terminal commit boundary")
	}
	beforeRevision := server.currentJournal().Revision
	beforeReceipts := len(server.currentJournal().RecentCommands)
	active := queryCustomOperation(t, server, id)
	if active.Record == nil || active.Record.State != lifecycle.CoordinationStateAccepted ||
		active.Record.CompletedRevision != nil || active.Record.ResultCode != "" || active.Record.Candidate != nil {
		t.Fatalf("active result = %+v", active.Record)
	}
	if active.Record.AcceptedRevision != accepted.AcceptedRevision ||
		active.Record.ExpectedRevision != 1 ||
		active.Record.RequestDigest == "" {
		t.Fatalf("active result binding = %+v", active.Record)
	}
	if after := server.currentJournal(); after.Revision != beforeRevision || len(after.RecentCommands) != beforeReceipts {
		t.Fatalf("query changed the journal: revision %d->%d receipts %d->%d", beforeRevision, after.Revision, beforeReceipts, len(after.RecentCommands))
	}

	releaseOnce.Do(func() { close(releaseFinish) })
	completed := waitCustomResultState(t, server, id, lifecycle.CoordinationStateCompleted)
	if completed.ResultCode != lifecycle.CoordinationResultCustomRegistered || completed.Candidate == nil ||
		completed.CompletedRevision == nil {
		t.Fatalf("completed result = %+v", completed)
	}
	if completed.Candidate.Build.BinarySHA256 != sha256HexForTest(raw) {
		t.Fatalf("completed candidate = %+v", completed.Candidate)
	}
	if *completed.CompletedRevision != server.currentJournal().Revision {
		t.Fatalf("completed revision = %d, journal = %d", *completed.CompletedRevision, server.currentJournal().Revision)
	}
	if completed.RequestDigest != active.Record.RequestDigest ||
		completed.AcceptedRevision != active.Record.AcceptedRevision ||
		completed.ExpectedRevision != active.Record.ExpectedRevision ||
		!coordinationBindingsEqual(completed.Binding, active.Record.Binding) {
		t.Fatalf("one view was spliced: active=%+v completed=%+v", active.Record, completed)
	}
}

func TestOperationResultRetained(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, _ := customRegistrationServer(t)
	paths := server.opts.Paths
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	router, _ := writeCustomRouter(t, "")
	settings := lifecycle.Revision(32)
	snapshot := writeCustomSnapshot(t, paths, id, settings, router)
	request := customRegisterRequest(id, 1, settings, sha256HexForTest(snapshot))
	replyAccepted(t, server.Handle(context.Background(), request))
	completed := waitCustomResultState(t, server, id, lifecycle.CoordinationStateCompleted)

	for i := 0; i < 2; i++ {
		operation, err := lifecycle.NewOperationID()
		if err != nil {
			t.Fatal(err)
		}
		current := server.currentJournal()
		reply := server.Handle(context.Background(), autoPolicyRequest(operation, current.Revision, i%2 == 0))
		replyAccepted(t, reply)
	}
	retained := queryCustomOperation(t, server, id)
	if retained.Record == nil || retained.Record.State != lifecycle.CoordinationStateCompleted ||
		retained.Record.CompletedRevision == nil || *retained.Record.CompletedRevision != *completed.CompletedRevision ||
		!coordinationBindingsEqual(retained.Record.Binding, completed.Binding) {
		t.Fatalf("retained result = %+v", retained.Record)
	}
	if retained.Record.Candidate == nil || retained.Record.Candidate.CandidateID != completed.Candidate.CandidateID {
		t.Fatalf("retained candidate = %+v", retained.Record.Candidate)
	}
}

func TestOperationResultMissing(t *testing.T) {
	resetCustomRegistrationSeams(t)
	server, _ := customRegistrationServer(t)
	unknown, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	before := server.currentJournal()
	missing := queryCustomOperation(t, server, unknown)
	if missing.Record != nil {
		t.Fatalf("unknown result = %+v, want null", missing.Record)
	}
	after := server.currentJournal()
	if after.Revision != before.Revision || len(after.RecentCommands) != len(before.RecentCommands) ||
		len(after.CoordinationResults) != len(before.CoordinationResults) {
		t.Fatal("missing query changed the journal")
	}

	ordinary, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	replyAccepted(t, server.Handle(context.Background(), autoPolicyRequest(ordinary, after.Revision, true)))
	ordinaryResult := queryCustomOperation(t, server, ordinary)
	if ordinaryResult.Record != nil {
		t.Fatalf("ordinary command produced a coordination result: %+v", ordinaryResult.Record)
	}
	afterOrdinary := server.currentJournal()
	if afterOrdinary.Revision == before.Revision {
		t.Fatal("ordinary command did not commit")
	}

	invalid := server.Handle(context.Background(), customOperationQueryRequest(testQueryID, lifecycle.OperationID("not-an-operation-id")))
	if invalid.Error == nil || invalid.Error.Code != lifecycle.CodeInvalidRequest {
		t.Fatalf("invalid query error = %+v", invalid.Error)
	}
	if final := server.currentJournal(); final.Revision != afterOrdinary.Revision {
		t.Fatal("invalid query changed the revision")
	}
}

func TestOperationResultCapabilityGate(t *testing.T) {
	resetCustomRegistrationSeams(t)
	opts := testOptions(t, nil)
	opts.Capabilities = append([]string{}, opts.Capabilities...)
	opts.Capabilities = append(opts.Capabilities, lifecycle.CapabilityManagerOwnedCustomV1)
	store, err := NewJournalStore(opts.Paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MigrateV2(0); err != nil {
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
	before := server.currentJournal()
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	register := customRegisterRequest(id, before.Revision, 1, repeatTestDigits('a', 64))
	if reply := server.Handle(context.Background(), register); reply.Error == nil || reply.Error.Code != lifecycle.CodeUnsupported {
		t.Fatalf("register without result capability error = %+v", reply.Error)
	}
	if reply := server.Handle(context.Background(), customOperationQueryRequest(testQueryID, id)); reply.Error == nil || reply.Error.Code != lifecycle.CodeUnsupported {
		t.Fatalf("query without result capability error = %+v", reply.Error)
	}
	if after := server.currentJournal(); after.Revision != before.Revision || after.Execution != nil {
		t.Fatalf("capability rejection changed journal: %+v", after)
	}
}

func repeatTestDigits(value byte, count int) string {
	out := make([]byte, count)
	for i := range out {
		out[i] = value
	}
	return string(out)
}
