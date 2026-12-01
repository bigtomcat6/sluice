package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"sluice/internal/routepolicy"
)

func allocationPathFixture(nodeKey, groupID, memberID string) *AllocationPath {
	return &AllocationPath{
		Source: []routepolicy.Step{
			{Kind: routepolicy.StepRoute, Index: 0},
			{Kind: routepolicy.StepGroup, ID: groupID},
			{Kind: routepolicy.StepMember, Index: 0},
		},
		Nodes: []AllocationStep{{
			NodeKey: nodeKey, GroupID: groupID,
			Member:    AllocationMember{Kind: "provider", ID: memberID},
			RuleEpoch: 1, BindingRevision: 1,
		}},
	}
}

func allocationRecordFixture(sequence int64) AllocationRecord {
	return AllocationRecord{
		Version: 1, Sequence: sequence, Scope: "allocation", State: "bound", Reason: "initial",
		Path: allocationPathFixture("route[0]/group:g", "g", "a"),
		Attempts: []AllocationAttempt{{
			Number: 1, Scope: "allocation",
			Path: allocationPathFixture("route[0]/group:g", "g", "a"),
		}},
		Waits: []AllocationWait{{Attempt: 1, Kind: "capacity", ElapsedMS: 25}},
	}
}

func commitAllocationRecord(s *Store, requestID string, r AllocationRecord, terminal bool) error {
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := writeAllocationRecordTx(ctx, tx, requestID, r, terminal); err != nil {
		return err
	}
	return tx.Commit()
}

func commitTerminalAllocationRecord(s *Store, requestID string, r AllocationRecord) error {
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE request_records SET status='completed',finished_at_ms=? WHERE request_id=? AND status='inflight'`, fixtureCreatedAtMS+1, requestID); err != nil {
		return err
	}
	if err := writeAllocationRecordTx(ctx, tx, requestID, r, true); err != nil {
		return err
	}
	return tx.Commit()
}

func mustCommitAllocationRecord(t *testing.T, s *Store, requestID string, r AllocationRecord, terminal bool) {
	t.Helper()
	if err := commitAllocationRecord(s, requestID, r, terminal); err != nil {
		t.Fatalf("write allocation record: %v", err)
	}
}

func TestAllocationHistoryKeepsRepeatedAttempts(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	in := hotInput(800)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	pathA := allocationPathFixture("route[0]/group:g", "g", "a")
	pathB := allocationPathFixture("route[0]/group:g/member[1]", "g", "a")
	for n := int64(1); n <= 2; n++ {
		if err := s.StartAttempt(ctx, startedAttempt(in, n, "a")); err != nil {
			t.Fatal(err)
		}
		out := AttemptOutcome{RequestID: in.RequestID, Number: n, FinishedAtMS: 2000, Status: "completed", CommitState: "yes"}
		if err := s.FinishAttempt(ctx, out); err != nil {
			t.Fatal(err)
		}
	}
	record := AllocationRecord{
		Version: 1, Sequence: 1, Scope: "allocation", State: "bound", Reason: "initial",
		Path: pathA,
		Attempts: []AllocationAttempt{
			{Number: 1, Scope: "allocation", Path: pathA},
			{Number: 2, Scope: "allocation", Path: pathB},
		},
		Waits: []AllocationWait{
			{Attempt: 1, Kind: "capacity", ElapsedMS: 25},
			{Attempt: 1, Kind: "upstream_429", ElapsedMS: 500},
			{Attempt: 2, Kind: "capacity", ElapsedMS: 75},
			{Attempt: 2, Kind: "upstream_429", ElapsedMS: 0},
		},
	}
	mustCommitAllocationRecord(t, s, in.RequestID, record, false)

	detail, err := s.ReadHistoryDetail(ctx, in.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Allocation == nil {
		t.Fatal("history detail omitted the allocation record")
	}
	if len(detail.Attempts) != 2 || detail.Attempts[0].Provider != "a" || detail.Attempts[1].Provider != "a" || detail.Attempts[0].Number != 1 || detail.Attempts[1].Number != 2 {
		t.Fatalf("repeated provider attempts were merged: %+v", detail.Attempts)
	}
	for _, attempt := range detail.Attempts {
		if attempt.DispatchStarted != nil {
			t.Fatalf("unknown dispatch was coerced to %v", *attempt.DispatchStarted)
		}
		if attempt.UsageState != nil {
			t.Fatalf("unknown usage state was filled: %q", *attempt.UsageState)
		}
	}
	if detail.Request.DispatchStarted != nil {
		t.Fatalf("unknown request dispatch was coerced to %v", *detail.Request.DispatchStarted)
	}
	if got := detail.Allocation.Attempts; len(got) != 2 || got[0].Number != 1 || got[1].Number != 2 || got[0].Path == nil || got[1].Path == nil || got[0].Path.Nodes[0].NodeKey == got[1].Path.Nodes[0].NodeKey {
		t.Fatalf("attempt scopes/paths were merged: %+v", got)
	}
	if got := detail.Allocation.Waits; len(got) != 4 || got[0].Kind != "capacity" || got[1].Kind != "upstream_429" || got[2].Kind != "capacity" || got[3].Kind != "upstream_429" {
		t.Fatalf("wait categories were merged: %+v", got)
	}
	page, err := s.QueryHistory(ctx, HistoryQuery{FromMS: 0, ToMS: 5000, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if pageRecord := page.Allocations[in.RequestID]; pageRecord == nil || len(pageRecord.Attempts) != 2 || len(pageRecord.Waits) != 4 {
		t.Fatalf("history page lost allocation facts: %+v", pageRecord)
	}
	snapshot, err := s.ReadRoutingSnapshot(ctx, 5000)
	if err != nil {
		t.Fatal(err)
	}
	if snapshotRecord := snapshot.Allocations[in.RequestID]; snapshotRecord == nil || len(snapshotRecord.Attempts) != 2 || len(snapshotRecord.Waits) != 4 {
		t.Fatalf("snapshot lost allocation facts: %+v", snapshotRecord)
	}
}

func TestAllocationObservationBounds(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()

	base := func() AllocationRecord { return allocationRecordFixture(1) }
	invalid := []struct {
		name   string
		mutate func(*AllocationRecord)
	}{
		{"version zero", func(r *AllocationRecord) { r.Version = 0 }},
		{"version two", func(r *AllocationRecord) { r.Version = 2 }},
		{"sequence zero", func(r *AllocationRecord) { r.Sequence = 0 }},
		{"sequence negative", func(r *AllocationRecord) { r.Sequence = -1 }},
		{"unknown scope", func(r *AllocationRecord) { r.Scope = "provider" }},
		{"unknown state", func(r *AllocationRecord) { r.State = "completed" }},
		{"unknown reason", func(r *AllocationRecord) { r.Reason = "PRIVATE_SENTINEL" }},
		{"empty reason", func(r *AllocationRecord) { r.Reason = "" }},
		{"unknown member kind", func(r *AllocationRecord) { r.Path.Nodes[0].Member.Kind = "endpoint" }},
		{"invalid group id", func(r *AllocationRecord) { r.Path.Nodes[0].GroupID = "Bad ID" }},
		{"invalid member id", func(r *AllocationRecord) { r.Path.Nodes[0].Member.ID = "Bad ID" }},
		{"zero rule epoch", func(r *AllocationRecord) { r.Path.Nodes[0].RuleEpoch = 0 }},
		{"zero binding revision", func(r *AllocationRecord) { r.Path.Nodes[0].BindingRevision = 0 }},
		{"empty node key", func(r *AllocationRecord) { r.Path.Nodes[0].NodeKey = "" }},
		{"overlong node key", func(r *AllocationRecord) { r.Path.Nodes[0].NodeKey = strings.Repeat("k", 513) }},
		{"path too deep", func(r *AllocationRecord) {
			r.Path.Nodes = nil
			for i := 0; i < routepolicy.MaxDepth+1; i++ {
				id := "g" + strings.Repeat("a", i)
				r.Path.Nodes = append(r.Path.Nodes, AllocationStep{NodeKey: "node" + id, GroupID: id, Member: AllocationMember{Kind: "provider", ID: "a"}, RuleEpoch: 1, BindingRevision: 1})
			}
		}},
		{"invalid source kind", func(r *AllocationRecord) { r.Path.Source[0].Kind = "PRIVATE" }},
		{"invalid source index", func(r *AllocationRecord) { r.Path.Source[0].Index = 32 }},
		{"invalid source id", func(r *AllocationRecord) { r.Path.Source[1].ID = "Bad ID" }},
		{"source too long", func(r *AllocationRecord) {
			r.Path.Source = nil
			for i := 0; i < 1+2*routepolicy.MaxDepth+1; i++ {
				r.Path.Source = append(r.Path.Source, routepolicy.Step{Kind: routepolicy.StepRoute, Index: i})
			}
		}},
		{"too many attempts", func(r *AllocationRecord) {
			r.Attempts = nil
			for n := int64(1); n <= MaxAttempts+1; n++ {
				r.Attempts = append(r.Attempts, AllocationAttempt{Number: n, Scope: "allocation", Path: allocationPathFixture("node", "g", "a")})
			}
		}},
		{"attempt number zero", func(r *AllocationRecord) { r.Attempts[0].Number = 0 }},
		{"attempt number too high", func(r *AllocationRecord) { r.Attempts[0].Number = MaxAttempts + 1 }},
		{"duplicate attempt number", func(r *AllocationRecord) {
			r.Attempts = append(r.Attempts, r.Attempts[0])
		}},
		{"unknown attempt scope", func(r *AllocationRecord) { r.Attempts[0].Scope = "internal" }},
		{"legacy attempt path", func(r *AllocationRecord) { r.Attempts[0].Scope = "legacy" }},
		{"allocation attempt without path", func(r *AllocationRecord) { r.Attempts[0].Path = nil }},
		{"legacy root with path", func(r *AllocationRecord) { r.Scope = "legacy" }},
		{"unknown wait kind", func(r *AllocationRecord) { r.Waits[0].Kind = "http_429" }},
		{"wait attempt zero", func(r *AllocationRecord) { r.Waits[0].Attempt = 0 }},
		{"wait attempt too high", func(r *AllocationRecord) { r.Waits[0].Attempt = MaxAttempts + 1 }},
		{"negative wait", func(r *AllocationRecord) { r.Waits[0].ElapsedMS = -1 }},
	}
	for i, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			in := hotInput(900 + i)
			if err := s.StartTurn(ctx, in); err != nil {
				t.Fatal(err)
			}
			r := base()
			tc.mutate(&r)
			err := commitAllocationRecord(s, in.RequestID, r, true)
			if err == nil {
				t.Fatal("invalid allocation record was accepted")
			}
			requireCode(t, err, CodeInvalidInput)
			got, loadErr := s.LoadAllocationRecord(ctx, in.RequestID)
			if loadErr != nil || got != nil {
				t.Fatalf("invalid write left a row: %+v %v", got, loadErr)
			}
		})
	}

	t.Run("duplicate group stored once", func(t *testing.T) {
		in := hotInput(950)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		r := base()
		r.Path.Nodes = nil
		for i := 0; i < routepolicy.MaxDepth; i++ {
			id := "g" + strings.Repeat("a", i)
			r.Path.Nodes = append(r.Path.Nodes, AllocationStep{NodeKey: "node" + id, GroupID: id, Member: AllocationMember{Kind: "provider", ID: "a"}, RuleEpoch: 1, BindingRevision: 1})
		}
		r.Path.Nodes = append(r.Path.Nodes, r.Path.Nodes[0])
		mustCommitAllocationRecord(t, s, in.RequestID, r, true)
		got, err := s.LoadAllocationRecord(ctx, in.RequestID)
		if err != nil || got == nil || len(got.Path.Nodes) != routepolicy.MaxDepth {
			t.Fatalf("duplicate group binding was not collapsed: %+v %v", got, err)
		}
	})

	t.Run("duplicate wait accumulates", func(t *testing.T) {
		in := hotInput(951)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		r := base()
		r.Waits = []AllocationWait{{Attempt: 1, Kind: "capacity", ElapsedMS: 100}, {Attempt: 1, Kind: "capacity", ElapsedMS: 250}}
		mustCommitAllocationRecord(t, s, in.RequestID, r, true)
		got, err := s.LoadAllocationRecord(ctx, in.RequestID)
		if err != nil || got == nil || len(got.Waits) != 1 || got.Waits[0].ElapsedMS != 350 {
			t.Fatalf("wait buckets did not accumulate: %+v %v", got, err)
		}
	})

	t.Run("all waits fit", func(t *testing.T) {
		in := hotInput(952)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		r := base()
		r.Waits = nil
		for attempt := int64(1); attempt <= MaxAttempts; attempt++ {
			r.Waits = append(r.Waits, AllocationWait{Attempt: attempt, Kind: "capacity", ElapsedMS: attempt}, AllocationWait{Attempt: attempt, Kind: "upstream_429", ElapsedMS: attempt})
		}
		mustCommitAllocationRecord(t, s, in.RequestID, r, true)
		got, err := s.LoadAllocationRecord(ctx, in.RequestID)
		if err != nil || got == nil || len(got.Waits) != 2*MaxAttempts {
			t.Fatalf("maximum wait set rejected: %+v %v", got, err)
		}
	})

	t.Run("old rows stay nil", func(t *testing.T) {
		oldStore := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		in := hotInput(953)
		if err := oldStore.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		got, err := oldStore.LoadAllocationRecord(ctx, in.RequestID)
		if err != nil || got != nil {
			t.Fatalf("old request gained an allocation: %+v %v", got, err)
		}
		detail, err := oldStore.ReadHistoryDetail(ctx, in.RequestID)
		if err != nil || detail.Allocation != nil {
			t.Fatalf("history backfilled an allocation: %+v %v", detail.Allocation, err)
		}
		page, err := oldStore.QueryHistory(ctx, HistoryQuery{FromMS: 0, ToMS: 5000, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if rec, ok := page.Allocations[in.RequestID]; ok || rec != nil {
			t.Fatalf("history page backfilled an allocation: %+v", rec)
		}
		snapshot, err := oldStore.ReadRoutingSnapshot(ctx, 5000)
		if err != nil {
			t.Fatal(err)
		}
		if rec, ok := snapshot.Allocations[in.RequestID]; ok || rec != nil {
			t.Fatalf("snapshot backfilled an allocation: %+v", rec)
		}
	})

	t.Run("stored json is strict", func(t *testing.T) {
		in := hotInput(954)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(allocationRecordFixture(1))
		if err != nil {
			t.Fatal(err)
		}
		raw = []byte(strings.TrimSuffix(string(raw), "}") + `,"extra":1}`)
		if _, err := s.db.ExecContext(ctx, `INSERT INTO request_allocations(request_id,record_json) VALUES(?,?)`, in.RequestID, string(raw)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.LoadAllocationRecord(ctx, in.RequestID); err == nil {
			t.Fatal("unknown persisted field was accepted")
		} else {
			requireCode(t, err, CodeSchemaMalformed)
		}
	})
}

func TestAllocationObservationNotOptimistic(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	in := hotInput(960)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	pathA := allocationPathFixture("route[0]/group:g", "g", "a")
	pathB := allocationPathFixture("route[0]/group:g/member[1]", "g", "b")

	first := AllocationRecord{Version: 1, Sequence: 1, Scope: "allocation", State: "unassigned", Reason: "initial"}
	if err := s.RecordAllocation(ctx, in.RequestID, first); err != nil {
		t.Fatal(err)
	}
	optimistic := first
	optimistic.Sequence, optimistic.State, optimistic.Path = 2, "bound", pathA
	err := s.RecordAllocation(ctx, in.RequestID, optimistic)
	requireCode(t, err, CodeCompletionConflict)
	loaded, err := s.LoadAllocationRecord(ctx, in.RequestID)
	if err != nil || loaded == nil || loaded.Sequence != 1 || loaded.Path != nil {
		t.Fatalf("optimistic path reached storage: %+v %v", loaded, err)
	}

	// A trusted transaction may establish the CAS-confirmed path; the ordinary
	// live flush can only preserve it.
	if err := commitAllocationRecord(s, in.RequestID, optimistic, true); err != nil {
		t.Fatal(err)
	}
	pending := optimistic
	pending.Sequence, pending.State = 3, "finalize_pending"
	if err := s.RecordAllocation(ctx, in.RequestID, pending); err != nil {
		t.Fatal(err)
	}
	changed := pending
	changed.Sequence, changed.Path = 4, pathB
	err = s.RecordAllocation(ctx, in.RequestID, changed)
	requireCode(t, err, CodeCompletionConflict)
	loaded, err = s.LoadAllocationRecord(ctx, in.RequestID)
	if err != nil || loaded == nil || loaded.Sequence != 3 || loaded.State != "finalize_pending" || !reflect.DeepEqual(loaded.Path, pathA) {
		t.Fatalf("pending flush changed the confirmed path: %+v %v", loaded, err)
	}

	confirmed := changed
	confirmed.Sequence, confirmed.State, confirmed.Reason = 5, "bound", "http_failover"
	if err := commitTerminalAllocationRecord(s, in.RequestID, confirmed); err != nil {
		t.Fatal(err)
	}
	loaded, err = s.LoadAllocationRecord(ctx, in.RequestID)
	if err != nil || loaded == nil || loaded.Sequence != 5 || !reflect.DeepEqual(loaded.Path, pathB) {
		t.Fatalf("terminal transaction did not confirm the path: %+v %v", loaded, err)
	}
}

// TestAllocationStartRejectsStaleObservation proves a newer live wait flush
// cannot let a start attempt commit without the allocation scope/path it was
// admitted under. The attempt row is the send permit, so the stale transaction
// must roll it back; the next start at the newer sequence must then persist the
// attempt evidence.
func TestAllocationStartRejectsStaleObservation(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	in := hotInput(971)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	pathA := allocationPathFixture("route[0]/group:g", "g", "a")
	if err := commitAllocationRecord(s, in.RequestID, AllocationRecord{
		Version: 1, Sequence: 1, Scope: "allocation", State: "unassigned", Reason: "initial",
	}, false); err != nil {
		t.Fatal(err)
	}
	if err := commitAllocationRecord(s, in.RequestID, AllocationRecord{
		Version: 1, Sequence: 2, Scope: "allocation", State: "bound", Reason: "initial", Path: pathA,
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.StartAttempt(ctx, AttemptStart{
		RequestID: in.RequestID, Number: 1, ProviderID: "a", ModelID: in.Binding.ModelID,
		UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision, StartedAtMS: in.StartedAtMS,
		Reason: "initial",
		Allocation: &AllocationRecord{
			Version: 1, Sequence: 3, Scope: "allocation", State: "bound", Reason: "initial", Path: pathA,
			Attempts: []AllocationAttempt{{Number: 1, Scope: "allocation", Path: pathA}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, AttemptOutcome{
		RequestID: in.RequestID, Number: 1, FinishedAtMS: in.StartedAtMS + 100,
		Status: "failed", CommitState: "no", ErrorCode: t10StringPtr("upstream_429"),
	}); err != nil {
		t.Fatal(err)
	}

	// Two newer live wait flushes commit while the start still carries the
	// sequence it snapshotted before them.
	for _, flush := range []struct {
		sequence int64
		elapsed  int64
	}{{4, 25}, {5, 50}} {
		if err := s.RecordAllocation(ctx, in.RequestID, AllocationRecord{
			Version: 1, Sequence: flush.sequence, Scope: "allocation", State: "waiting_capacity",
			Reason: "initial", Path: pathA,
			Waits: []AllocationWait{{Attempt: 2, Kind: "capacity", ElapsedMS: flush.elapsed}},
		}); err != nil {
			t.Fatalf("flush sequence %d: %v", flush.sequence, err)
		}
	}

	stale := AttemptStart{
		RequestID: in.RequestID, Number: 2, ProviderID: "a", ModelID: in.Binding.ModelID,
		UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision, StartedAtMS: in.StartedAtMS,
		Reason: "retryable_http",
		Allocation: &AllocationRecord{
			Version: 1, Sequence: 4, Scope: "allocation", State: "bound", Reason: "http_failover", Path: pathA,
			Attempts: []AllocationAttempt{{Number: 2, Scope: "allocation", Path: pathA}},
		},
	}
	requireCode(t, s.StartAttempt(ctx, stale), CodeCompletionConflict)

	rows, err := s.ReadAttempts(ctx, in.RequestID)
	if err != nil || len(rows) != 1 || rows[0].Number != 1 {
		t.Fatalf("stale start left attempt rows: %+v, %v", rows, err)
	}
	request, err := s.LoadTurnRequest(ctx, in.RequestID)
	if err != nil || request.AttemptCount != 1 {
		t.Fatalf("stale start moved the attempt count: %+v, %v", request, err)
	}
	loaded, err := s.LoadAllocationRecord(ctx, in.RequestID)
	if err != nil || loaded == nil || loaded.Sequence != 5 || len(loaded.Attempts) != 1 ||
		len(loaded.Waits) != 1 || loaded.Waits[0].ElapsedMS != 50 {
		t.Fatalf("stale start changed the allocation facts: %+v, %v", loaded, err)
	}

	valid := stale
	valid.Allocation = &AllocationRecord{
		Version: 1, Sequence: 6, Scope: "allocation", State: "bound", Reason: "http_failover", Path: pathA,
		Attempts: []AllocationAttempt{{Number: 2, Scope: "allocation", Path: pathA}},
	}
	if err := s.StartAttempt(ctx, valid); err != nil {
		t.Fatalf("valid start after stale rejection: %v", err)
	}
	rows, err = s.ReadAttempts(ctx, in.RequestID)
	if err != nil || len(rows) != 2 || rows[1].Number != 2 {
		t.Fatalf("valid start rows: %+v, %v", rows, err)
	}
	loaded, err = s.LoadAllocationRecord(ctx, in.RequestID)
	if err != nil || loaded == nil || loaded.Sequence != 6 || len(loaded.Attempts) != 2 ||
		loaded.Attempts[1].Scope != "allocation" || loaded.Attempts[1].Path == nil ||
		len(loaded.Waits) != 1 || loaded.Waits[0].ElapsedMS != 50 {
		t.Fatalf("valid start facts: %+v, %v", loaded, err)
	}
}

func TestAllocationObservationRejectsLateFlush(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	in := hotInput(970)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	first := AllocationRecord{Version: 1, Sequence: 1, Scope: "allocation", State: "unassigned", Reason: "initial"}
	if err := s.RecordAllocation(ctx, in.RequestID, first); err != nil {
		t.Fatal(err)
	}
	waiting := first
	waiting.Sequence, waiting.State = 2, "waiting_429"
	waiting.Waits = []AllocationWait{{Attempt: 1, Kind: "upstream_429", ElapsedMS: 1250}}
	if err := s.RecordAllocation(ctx, in.RequestID, waiting); err != nil {
		t.Fatal(err)
	}

	late := first
	late.State = "bound"
	if err := s.RecordAllocation(ctx, in.RequestID, late); err != nil {
		t.Fatalf("low sequence should be a no-op: %v", err)
	}
	loaded, err := s.LoadAllocationRecord(ctx, in.RequestID)
	if err != nil || loaded == nil || loaded.Sequence != 2 || loaded.State != "waiting_429" {
		t.Fatalf("low sequence rolled the record back: %+v %v", loaded, err)
	}
	if err := s.RecordAllocation(ctx, in.RequestID, waiting); err != nil {
		t.Fatalf("same sequence/value should be idempotent: %v", err)
	}
	conflict := waiting
	conflict.Waits = []AllocationWait{{Attempt: 1, Kind: "upstream_429", ElapsedMS: 1251}}
	requireCode(t, s.RecordAllocation(ctx, in.RequestID, conflict), CodeCompletionConflict)

	rawBefore := allocationRecordRaw(t, s, in.RequestID)
	rowsBefore := countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE request_id=?`, in.RequestID)
	if _, err := s.LoadAllocationRecord(ctx, in.RequestID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadHistoryDetail(ctx, in.RequestID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.QueryHistory(ctx, HistoryQuery{FromMS: 0, ToMS: 5000, Limit: 10}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadRoutingSnapshot(ctx, 5000); err != nil {
		t.Fatal(err)
	}
	if got := allocationRecordRaw(t, s, in.RequestID); got != rawBefore {
		t.Fatal("read path wrote allocation metadata")
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE request_id=?`, in.RequestID); got != rowsBefore {
		t.Fatal("read path changed allocation row count")
	}

	confirmed := waiting
	confirmed.Sequence, confirmed.State, confirmed.Reason = 3, "finalize_pending", "initial"
	confirmed.Path = allocationPathFixture("route[0]/group:g", "g", "a")
	if err := commitTerminalAllocationRecord(s, in.RequestID, confirmed); err != nil {
		t.Fatal(err)
	}
	lateAgain := confirmed
	lateAgain.Sequence, lateAgain.State = 4, "waiting_capacity"
	lateAgain.Waits = []AllocationWait{{Attempt: 1, Kind: "capacity", ElapsedMS: 10}}
	if err := s.RecordAllocation(ctx, in.RequestID, lateAgain); err != nil {
		t.Fatalf("late terminal flush should be a no-op: %v", err)
	}
	if err := s.RecordAllocation(ctx, in.RequestID, confirmed); err != nil {
		t.Fatalf("same-sequence terminal replay should be a no-op: %v", err)
	}
	loaded, err = s.LoadAllocationRecord(ctx, in.RequestID)
	if err != nil || loaded == nil || loaded.Sequence != 3 || loaded.State != "finalize_pending" || !reflect.DeepEqual(loaded.Path, confirmed.Path) {
		t.Fatalf("late flush overwrote the confirmed record: %+v %v", loaded, err)
	}
}

func allocationRecordRaw(t *testing.T, s *Store, requestID string) string {
	t.Helper()
	var raw string
	if err := s.db.QueryRow(`SELECT record_json FROM request_allocations WHERE request_id=?`, requestID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAllocationHistoryPaginationUsesOneReadSnapshot(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	legacy := hotInput(1)
	observed := hotInput(2)
	for _, in := range []TurnStartInput{legacy, observed} {
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	mustCommitAllocationRecord(t, s, observed.RequestID, allocationRecordFixture(1), false)

	// A second concurrent reader holds the only other read connection. The paged
	// query must load its associated allocations through the same snapshot
	// instead of waiting for an impossible third read connection.
	s.readDB.SetMaxOpenConns(2)
	if got := s.readDB.Stats().MaxOpenConnections; got != 2 {
		t.Fatalf("read pool limit = %d, want 2", got)
	}
	held, err := s.readDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	page, err := s.QueryHistory(readCtx, HistoryQuery{FromMS: 0, ToMS: 2000, Limit: 1})
	if err != nil {
		t.Fatalf("paged history with one held read connection failed: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].RequestID != legacy.RequestID || !page.More {
		t.Fatalf("first page = %+v, want legacy request and a next page", page)
	}
	if len(page.Allocations) != 0 {
		t.Fatalf("legacy page gained allocations: %+v", page.Allocations)
	}

	after := page.Items[0]
	page, err = s.QueryHistory(readCtx, HistoryQuery{
		FromMS: 0, ToMS: 2000, Limit: 1,
		AfterTimeMS: &after.StartedAtMS, AfterID: after.RequestID,
	})
	if err != nil {
		t.Fatalf("second paged history with one held read connection failed: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].RequestID != observed.RequestID || page.More {
		t.Fatalf("second page = %+v, want observed request and no next page", page)
	}
	if rec := page.Allocations[observed.RequestID]; rec == nil || rec.Sequence != 1 {
		t.Fatalf("second page lost its allocation: %+v", page.Allocations)
	}
}

func storedAllocationJSONMap(t *testing.T, r AllocationRecord) map[string]any {
	t.Helper()
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func insertStoredAllocationJSON(t *testing.T, s *Store, requestID, raw string) {
	t.Helper()
	if _, err := s.db.ExecContext(context.Background(), `INSERT INTO request_allocations(request_id,record_json) VALUES(?,?)`, requestID, raw); err != nil {
		t.Fatal(err)
	}
}

func TestAllocationObservationStoredWaitShape(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	mutated := func(t *testing.T, mutate func(map[string]any)) string {
		t.Helper()
		m := storedAllocationJSONMap(t, allocationRecordFixture(1))
		waits, ok := m["waits"].([]any)
		if !ok || len(waits) != 1 {
			t.Fatalf("fixture waits = %+v", m["waits"])
		}
		wait, ok := waits[0].(map[string]any)
		if !ok {
			t.Fatalf("fixture wait = %+v", waits[0])
		}
		mutate(wait)
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	cases := []struct {
		name string
		raw  func(*testing.T) string
	}{
		{"missing elapsed_ms", func(t *testing.T) string {
			return mutated(t, func(wait map[string]any) { delete(wait, "elapsed_ms") })
		}},
		{"null elapsed_ms", func(t *testing.T) string {
			return mutated(t, func(wait map[string]any) { wait["elapsed_ms"] = nil })
		}},
		{"string elapsed_ms", func(t *testing.T) string {
			return mutated(t, func(wait map[string]any) { wait["elapsed_ms"] = "25" })
		}},
		{"overflow elapsed_ms", func(t *testing.T) string {
			return mutated(t, func(wait map[string]any) { wait["elapsed_ms"] = json.RawMessage("9223372036854775808") })
		}},
		{"unknown wait key", func(t *testing.T) string {
			return mutated(t, func(wait map[string]any) { wait["extra"] = 1 })
		}},
		{"duplicate elapsed_ms key", func(t *testing.T) string {
			raw, err := json.Marshal(allocationRecordFixture(1))
			if err != nil {
				t.Fatal(err)
			}
			duplicate := strings.Replace(string(raw), `"elapsed_ms":25`, `"elapsed_ms":25,"elapsed_ms":26`, 1)
			if duplicate == string(raw) {
				t.Fatalf("fixture has no unique elapsed_ms: %s", raw)
			}
			return duplicate
		}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := hotInput(1100 + i)
			if err := s.StartTurn(ctx, in); err != nil {
				t.Fatal(err)
			}
			insertStoredAllocationJSON(t, s, in.RequestID, tc.raw(t))
			got, err := s.LoadAllocationRecord(ctx, in.RequestID)
			if err == nil {
				t.Fatalf("corrupt persisted wait was accepted: %+v", got)
			}
			requireCode(t, err, CodeSchemaMalformed)
		})
	}

	t.Run("real zero remains legal", func(t *testing.T) {
		in := hotInput(1120)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		record := allocationRecordFixture(1)
		record.Waits = []AllocationWait{{Attempt: 1, Kind: "capacity", ElapsedMS: 0}}
		raw, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		insertStoredAllocationJSON(t, s, in.RequestID, string(raw))
		got, err := s.LoadAllocationRecord(ctx, in.RequestID)
		if err != nil || got == nil || len(got.Waits) != 1 || got.Waits[0].ElapsedMS != 0 {
			t.Fatalf("genuine zero wait was not preserved: %+v %v", got, err)
		}
	})
}

func TestAllocationObservationRejectsWaitKeyAliases(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	raw, err := json.Marshal(allocationRecordFixture(1))
	if err != nil {
		t.Fatal(err)
	}
	const originalWaits = `"waits":[{"attempt":1,"kind":"capacity","elapsed_ms":25}]`
	if strings.Count(string(raw), originalWaits) != 1 {
		t.Fatalf("fixture waits changed: %s", raw)
	}
	const zero = `[{"attempt":1,"kind":"capacity","elapsed_ms":0}]`
	const missing = `[{"attempt":1,"kind":"capacity"}]`
	const null = `[{"attempt":1,"kind":"capacity","elapsed_ms":null}]`
	cases := []struct{ name, fields string }{
		{"Waits missing elapsed", `"Waits":` + missing},
		{"Waits null elapsed", `"Waits":` + null},
		{"WAITS missing elapsed", `"WAITS":` + missing},
		{"WAITS null elapsed", `"WAITS":` + null},
		{"Waits real zero", `"Waits":` + zero},
		{"WAITS real zero", `"WAITS":` + zero},
		{"canonical then alias", `"waits":` + zero + `,"Waits":` + missing},
		{"alias then canonical", `"Waits":` + missing + `,"waits":` + zero},
		{"canonical then uppercase", `"waits":` + zero + `,"WAITS":` + null},
		{"uppercase then canonical", `"WAITS":` + null + `,"waits":` + zero},
		{"null waits then alias", `"waits":null,"Waits":` + missing},
		{"alias then null waits", `"Waits":` + missing + `,"waits":null`},
		{"alias then uppercase", `"Waits":` + zero + `,"WAITS":` + null},
		{"uppercase then alias", `"WAITS":` + null + `,"Waits":` + zero},
		{"escaped alias", `"\u0057aits":` + missing},
		{"unicode fold alias", `"wait\u017f":` + null},
	}
	for _, key := range []string{"Elapsed_MS", "ELAPSED_MS"} {
		for _, top := range []string{"waits", "Waits"} {
			prefix := `"` + top + `":[{"attempt":1,"kind":"capacity",`
			alias := `"` + key + `":`
			cases = append(cases,
				struct{ name, fields string }{top + " " + key + " null", prefix + alias + `null}]`},
				struct{ name, fields string }{top + " " + key + " zero", prefix + alias + `0}]`},
				struct{ name, fields string }{top + " elapsed then " + key, prefix + `"elapsed_ms":0,` + alias + `null}]`},
				struct{ name, fields string }{top + " " + key + " then elapsed", prefix + alias + `null,"elapsed_ms":0}]`},
			)
		}
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := hotInput(1300 + i)
			if err := s.StartTurn(ctx, in); err != nil {
				t.Fatal(err)
			}
			mutated := strings.Replace(string(raw), originalWaits, tc.fields, 1)
			insertStoredAllocationJSON(t, s, in.RequestID, mutated)
			got, err := s.LoadAllocationRecord(ctx, in.RequestID)
			if err == nil {
				t.Fatalf("persisted wait key alias was accepted: waits=%+v", got.Waits)
			}
			requireCode(t, err, CodeSchemaMalformed)
		})
	}
}

func setRequestStatusUnchecked(t *testing.T, s *Store, requestID, status string) {
	t.Helper()
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints=ON`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.ExecContext(ctx, `PRAGMA ignore_check_constraints=OFF`) }()
	if _, err := conn.ExecContext(ctx, `UPDATE request_records SET status=? WHERE request_id=?`, status, requestID); err != nil {
		t.Fatal(err)
	}
}

func TestAllocationObservationParentStatus(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()

	empty := hotInput(1200)
	if err := s.StartTurn(ctx, empty); err != nil {
		t.Fatal(err)
	}
	setRequestStatusUnchecked(t, s, empty.RequestID, "bogus")
	corrupt := allocationRecordFixture(1)
	requireCode(t, s.RecordAllocation(ctx, empty.RequestID, corrupt), CodeSchemaMalformed)
	requireCode(t, commitAllocationRecord(s, empty.RequestID, corrupt, true), CodeSchemaMalformed)
	if n := countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE request_id=?`, empty.RequestID); n != 0 {
		t.Fatalf("corrupt parent status left %d allocation rows", n)
	}

	// A terminal helper must fail before touching an already persisted row, so
	// its caller's transaction can roll back without a partial confirmation.
	existing := hotInput(1201)
	if err := s.StartTurn(ctx, existing); err != nil {
		t.Fatal(err)
	}
	first := AllocationRecord{Version: 1, Sequence: 1, Scope: "allocation", State: "unassigned", Reason: "initial"}
	mustCommitAllocationRecord(t, s, existing.RequestID, first, false)
	setRequestStatusUnchecked(t, s, existing.RequestID, "bogus")
	late := allocationRecordFixture(2)
	requireCode(t, s.RecordAllocation(ctx, existing.RequestID, late), CodeSchemaMalformed)
	requireCode(t, commitAllocationRecord(s, existing.RequestID, late, true), CodeSchemaMalformed)
	loaded, err := s.LoadAllocationRecord(ctx, existing.RequestID)
	if err != nil || loaded == nil || loaded.Sequence != 1 || loaded.Path != nil {
		t.Fatalf("corrupt terminal helper changed the stored record: %+v %v", loaded, err)
	}

	for i, status := range []string{"completed", "failed", "cancelled", "interrupted"} {
		in := hotInput(1210 + i)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE request_records SET status=?,finished_at_ms=? WHERE request_id=?`, status, fixtureCreatedAtMS+1, in.RequestID); err != nil {
			t.Fatal(err)
		}
		record := allocationRecordFixture(1)
		if err := s.RecordAllocation(ctx, in.RequestID, record); err != nil {
			t.Fatalf("legal %s late live flush should be a no-op: %v", status, err)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM request_allocations WHERE request_id=?`, in.RequestID); n != 0 {
			t.Fatalf("legal %s late live flush wrote a row", status)
		}
		if err := commitAllocationRecord(s, in.RequestID, record, true); err != nil {
			t.Fatalf("terminal helper rejected legal %s: %v", status, err)
		}
		loaded, err := s.LoadAllocationRecord(ctx, in.RequestID)
		if err != nil || loaded == nil || !reflect.DeepEqual(loaded.Path, record.Path) {
			t.Fatalf("terminal helper did not confirm legal %s path: %+v %v", status, loaded, err)
		}
	}
}
