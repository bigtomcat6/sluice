package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/failurediag"
	"sluice/internal/store"
)

// fakeFailureDiagnostics is the narrow read surface with test-controlled
// content. Production opens a private SQLite store; history itself only reads.
type fakeFailureDiagnostics struct {
	records    []failurediag.Record
	lookupErr  error
	rejections []failurediag.Record
	listErr    error
	lookups    int
	lists      int
	listLimit  int
}

func (f *fakeFailureDiagnostics) Lookup(_ context.Context, id string) ([]failurediag.Record, error) {
	f.lookups++
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	var out []failurediag.Record
	for _, record := range f.records {
		if record.RequestID == id {
			out = append(out, record)
		}
	}
	return out, nil
}

func (f *fakeFailureDiagnostics) ListRejections(_ context.Context, limit int) ([]failurediag.Record, error) {
	f.lists++
	f.listLimit = limit
	if f.listErr != nil {
		return nil, f.listErr
	}
	if limit > len(f.rejections) {
		limit = len(f.rejections)
	}
	return append([]failurediag.Record(nil), f.rejections[:limit]...), nil
}

func diagnosticFixtureTime() time.Time {
	return time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)
}

func historyDiagnosticsFixture(t *testing.T, now time.Time, evidence failureDiagnostics) (*store.Store, control.HistoryAPI, string) {
	t.Helper()
	st, err := openFixtureStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	id := fmt.Sprintf("%032x", 1)
	started := now.Add(-time.Hour)
	in := store.TurnStartInput{
		RequestID: id,
		Binding: store.TurnBinding{
			SessionHash: strings.Repeat("a", 64), EndpointID: "build",
			ProviderID: "a", ModelID: "m", CreatedAtMS: started.UnixMilli(), LastActivityAtMS: started.UnixMilli(),
		},
		UpstreamModel: "m", ConfigRevision: strings.Repeat("b", 64),
		TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1,
		StartedAtMS: started.UnixMilli(),
	}
	if err := st.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	api, err := historyForControl(st, "epoch-diag", func() time.Time { return now }, evidence)
	if err != nil {
		t.Fatal(err)
	}
	return st, api, id
}

func finishHistoryRequest(t *testing.T, st *store.Store, id, status string, now time.Time) {
	t.Helper()
	finished := now.Add(-time.Minute).UnixMilli()
	if err := st.Complete(context.Background(), store.Completion{RequestID: id, FinishedAtMS: &finished, Status: status, CommitState: "no"}); err != nil {
		t.Fatal(err)
	}
}

func addHistoryAttempt(t *testing.T, st *store.Store, id string, number int64, status string, now time.Time) {
	t.Helper()
	started := now.Add(-time.Hour).UnixMilli()
	if err := st.StartAttempt(context.Background(), store.AttemptStart{RequestID: id, Number: number, ProviderID: fmt.Sprintf("p%d", number), ModelID: "m", UpstreamModel: "m", ConfigRevision: strings.Repeat("b", 64), Reason: "initial", StartedAtMS: started}); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishAttempt(context.Background(), store.AttemptOutcome{RequestID: id, Number: number, FinishedAtMS: started + 100, Status: status, CommitState: "no"}); err != nil {
		t.Fatal(err)
	}
}

func fakeDiagnostic(id string, attempt int, stage failurediag.Stage, reason failurediag.Reason, source failurediag.Source, dispatch failurediag.Dispatch, observed time.Time) failurediag.Record {
	commit := failurediag.CommitNo
	if dispatch == failurediag.DispatchYes {
		commit = failurediag.CommitUnknown
	}
	return failurediag.Record{
		RequestID: id, AttemptNo: attempt, ObservedAt: observed.UTC(),
		Source: source, Stage: stage, Reason: reason, Dispatch: dispatch, Commit: commit,
	}
}

// diagnosticSource must name the plane that made the statement. A real
// upstream HTTP rejection or error envelope is "upstream"; transport, parser,
// admission and recovery observations are Core's own even when the upstream
// answered HTTP 200. An undispatched admission refusal can never be upstream.
func TestDiagnosticSource(t *testing.T) {
	cases := []struct {
		name   string
		record failurediag.Record
		want   string
	}{
		{"upstream http rejection", failurediag.Record{Dispatch: failurediag.DispatchYes, Reason: failurediag.ReasonHTTP}, "upstream"},
		{"upstream http with unknown dispatch", failurediag.Record{Dispatch: failurediag.DispatchUnknown, Reason: failurediag.ReasonHTTP}, "upstream"},
		{"upstream error envelope", failurediag.Record{Dispatch: failurediag.DispatchYes, Reason: failurediag.ReasonUpstreamStream}, "upstream"},
		{"local stream parser", failurediag.Record{Dispatch: failurediag.DispatchYes, Reason: failurediag.ReasonStream}, "router"},
		{"local tool identity conflict", failurediag.Record{Dispatch: failurediag.DispatchYes, Reason: failurediag.ReasonToolIdentityIDConflict}, "router"},
		{"transport timeout", failurediag.Record{Dispatch: failurediag.DispatchYes, Reason: failurediag.ReasonTimeout}, "router"},
		{"transport dns", failurediag.Record{Dispatch: failurediag.DispatchYes, Reason: failurediag.ReasonDNS}, "router"},
		{"cancel", failurediag.Record{Dispatch: failurediag.DispatchYes, Reason: failurediag.ReasonCancel}, "router"},
		{"recovery", failurediag.Record{Dispatch: failurediag.DispatchYes, Reason: failurediag.ReasonRecovery, Source: failurediag.SourceRecovery}, "router"},
		{"undispatched http rejection", failurediag.Record{Dispatch: failurediag.DispatchNo, Reason: failurediag.ReasonHTTP, Source: failurediag.SourcePrehistory}, "router"},
		{"privacy prepare", failurediag.Record{Dispatch: failurediag.DispatchNo, Reason: failurediag.ReasonPrivacyPrepare, Source: failurediag.SourcePrehistory}, "router"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := diagnosticSource(tc.record); got != tc.want {
				t.Fatalf("diagnosticSource(%+v) = %q, want %q", tc.record, got, tc.want)
			}
		})
	}
}

// A completed request with one real failed attempt keeps that evidence while a
// contradictory record for the completed later attempt is filtered. A terminal
// request with no readable evidence reports unavailable instead of absence.
func TestHistoryDiagnosticsLinkedEligibility(t *testing.T) {
	now := diagnosticFixtureTime()
	row := store.TurnRequestRecord{RequestID: fmt.Sprintf("%032x", 1), Status: "completed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	attempts := []store.AttemptRecord{{Number: 1, Status: "failed"}, {Number: 2, Status: "completed"}}
	evidence := &fakeFailureDiagnostics{records: []failurediag.Record{
		fakeDiagnostic(row.RequestID, 1, failurediag.StageResponse, failurediag.ReasonHTTP, failurediag.SourceDispatch, failurediag.DispatchYes, now.Add(-30*time.Minute)),
		fakeDiagnostic(row.RequestID, 2, failurediag.StageStream, failurediag.ReasonStream, failurediag.SourceDispatch, failurediag.DispatchYes, now.Add(-20*time.Minute)),
	}}
	got := historyDiagnosticsForControl(context.Background(), evidence, row, attempts, now)
	if got == nil || got.State != "available" || len(got.Records) != 1 || got.Records[0].AttemptNo != 1 {
		t.Fatalf("diagnostics = %+v, want only the failed attempt", got)
	}
	if got.Records[0].Source != "upstream" {
		t.Fatalf("http rejection source = %q", got.Records[0].Source)
	}

	terminal := store.TurnRequestRecord{RequestID: fmt.Sprintf("%032x", 2), Status: "failed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	noEvidence := historyDiagnosticsForControl(context.Background(), evidence, terminal, []store.AttemptRecord{{Number: 1, Status: "failed"}}, now)
	if noEvidence == nil || noEvidence.State != "unavailable" || noEvidence.Records == nil || len(noEvidence.Records) != 0 {
		t.Fatalf("terminal diagnostics = %+v, want unavailable with empty records", noEvidence)
	}
}

// A clean completed request must not gain a diagnostics object, and a failed
// diagnostics read must never turn main-history success into an error.
func TestHistoryDiagnosticsCleanAndFailureStates(t *testing.T) {
	now := diagnosticFixtureTime()
	clean := store.TurnRequestRecord{RequestID: fmt.Sprintf("%032x", 3), Status: "completed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	evidence := &fakeFailureDiagnostics{records: []failurediag.Record{
		fakeDiagnostic(clean.RequestID, 1, failurediag.StageDispatch, failurediag.ReasonConnect, failurediag.SourceDispatch, failurediag.DispatchYes, now.Add(-30*time.Minute)),
	}}
	if got := historyDiagnosticsForControl(context.Background(), evidence, clean, []store.AttemptRecord{{Number: 1, Status: "completed"}}, now); got != nil {
		t.Fatalf("clean completed diagnostics = %+v, want none", got)
	}
	if evidence.lookups != 0 {
		t.Fatalf("clean completed request performed %d lookups", evidence.lookups)
	}

	evidence.lookupErr = errors.New("synthetic diagnostics read failure")
	failed := store.TurnRequestRecord{RequestID: fmt.Sprintf("%032x", 4), Status: "failed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	if got := historyDiagnosticsForControl(context.Background(), evidence, failed, []store.AttemptRecord{{Number: 1, Status: "failed"}}, now); got == nil || got.State != "unavailable" {
		t.Fatalf("failed read diagnostics = %+v, want unavailable", got)
	}
	cleanRow := store.TurnRequestRecord{RequestID: fmt.Sprintf("%032x", 5), Status: "completed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	if got := historyDiagnosticsForControl(context.Background(), evidence, cleanRow, []store.AttemptRecord{{Number: 1, Status: "completed"}}, now); got != nil {
		t.Fatalf("failed read on clean completed request = %+v, want none", got)
	}
}

// Linked evidence is promised only for 72 hours after the parent start. Neither
// an empty successful read nor an old record may claim a terminal request has
// no failure evidence after that window.
func TestHistoryDiagnosticsLinkedFreshness(t *testing.T) {
	now := diagnosticFixtureTime()
	row := store.TurnRequestRecord{RequestID: fmt.Sprintf("%032x", 6), Status: "failed", StartedAtMS: now.Add(-failurediag.LinkedRetention - time.Minute).UnixMilli()}
	evidence := &fakeFailureDiagnostics{records: []failurediag.Record{
		fakeDiagnostic(row.RequestID, 1, failurediag.StageResponse, failurediag.ReasonHTTP, failurediag.SourceDispatch, failurediag.DispatchYes, now.Add(-time.Hour)),
	}}
	got := historyDiagnosticsForControl(context.Background(), evidence, row, []store.AttemptRecord{{Number: 1, Status: "failed"}}, now)
	if got == nil || got.State != "unavailable" || len(got.Records) != 0 {
		t.Fatalf("expired linked diagnostics = %+v, want unavailable", got)
	}

	fresh := store.TurnRequestRecord{RequestID: fmt.Sprintf("%032x", 7), Status: "failed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	old := fakeDiagnostic(fresh.RequestID, 1, failurediag.StageResponse, failurediag.ReasonHTTP, failurediag.SourceDispatch, failurediag.DispatchYes, now.Add(-failurediag.LinkedRetention-time.Minute))
	got = historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{old}}, fresh, []store.AttemptRecord{{Number: 1, Status: "failed"}}, now)
	if got == nil || got.State != "unavailable" || len(got.Records) != 0 {
		t.Fatalf("older-than-72h record = %+v, want unavailable", got)
	}
}

// A fail-closed privacy preparation refusal happens before any attempt row but
// after admission, so it can be linked to its parent detail as attempt 0. It is
// not a standalone ordinary rejection.
func TestHistoryDiagnosticsZeroAttemptPrivacyPrepare(t *testing.T) {
	now := diagnosticFixtureTime()
	row := store.TurnRequestRecord{RequestID: fmt.Sprintf("%032x", 8), Status: "failed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	record := failurediag.Record{
		RequestID: row.RequestID, AttemptNo: 0, ObservedAt: now.Add(-30 * time.Minute),
		Source: failurediag.SourcePrehistory, Stage: failurediag.StagePrivacyPrepare,
		Reason:   failurediag.ReasonPrivacyPolicyUnavailable,
		Dispatch: failurediag.DispatchNo, Commit: failurediag.CommitNo,
		Rejected: true,
	}
	got := historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{record}}, row, nil, now)
	if got == nil || got.State != "available" || len(got.Records) != 1 {
		t.Fatalf("zero-attempt privacy diagnostics = %+v", got)
	}
	mapped := got.Records[0]
	if mapped.AttemptNo != 0 || mapped.Stage != "privacy_prepare" || mapped.Source != "router" || mapped.DownstreamHTTP != nil {
		t.Fatalf("mapped privacy record = %+v", mapped)
	}

	// Once an attempt row exists, attempt 0 can no longer describe this request.
	withAttempt := historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{record}}, row, []store.AttemptRecord{{Number: 1, Status: "failed"}}, now)
	if withAttempt == nil || withAttempt.State != "unavailable" || len(withAttempt.Records) != 0 {
		t.Fatalf("attempt zero alongside attempt rows = %+v, want unavailable", withAttempt)
	}
}

// assertDiagnostics checks the published shape: a present object always carries
// a non-nil records array, and only the named attempt numbers are reported.
func assertDiagnostics(t *testing.T, got *control.HistoryDiagnostics, state string, attempts ...int) {
	t.Helper()
	if got == nil {
		t.Fatalf("diagnostics = nil, want state %q", state)
	}
	if got.State != state || got.Records == nil {
		t.Fatalf("diagnostics = %+v, want state %q with non-nil records", got, state)
	}
	if len(got.Records) != len(attempts) {
		t.Fatalf("diagnostic attempts = %+v, want %v", got.Records, attempts)
	}
	seen := make(map[int]bool, len(got.Records))
	for _, record := range got.Records {
		seen[record.AttemptNo] = true
	}
	for _, attempt := range attempts {
		if !seen[attempt] {
			t.Fatalf("diagnostic attempts = %+v, want %v", got.Records, attempts)
		}
	}
}

// A missing sidecar, an unreadable sidecar and an empty read must never look
// like a successful empty diagnostic set. The object is present as unavailable
// exactly where a failure is expected, and omitted for a clean completion or a
// request with nothing applicable to explain.
func TestHistoryDiagnosticsMissingEvidenceStates(t *testing.T) {
	now := diagnosticFixtureTime()
	id := fmt.Sprintf("%032x", 11)
	failed := store.TurnRequestRecord{RequestID: id, Status: "failed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	failedAttempts := []store.AttemptRecord{{Number: 1, Status: "failed"}}
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), nil, failed, failedAttempts, now), "unavailable")
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{lookupErr: errors.New("synthetic unreadable sidecar")}, failed, failedAttempts, now), "unavailable")
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{}, failed, failedAttempts, now), "unavailable")

	interrupted := store.TurnRequestRecord{RequestID: id, Status: "interrupted", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), nil, interrupted, []store.AttemptRecord{{Number: 1, Status: "interrupted"}}, now), "unavailable")

	cancelled := store.TurnRequestRecord{RequestID: id, Status: "cancelled", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), nil, cancelled, nil, now), "unavailable")

	completedWithFailure := store.TurnRequestRecord{RequestID: id, Status: "completed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), nil, completedWithFailure, []store.AttemptRecord{{Number: 1, Status: "failed"}, {Number: 2, Status: "completed"}}, now), "unavailable")

	inflightWithFailure := store.TurnRequestRecord{RequestID: id, Status: "inflight", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), nil, inflightWithFailure, []store.AttemptRecord{{Number: 1, Status: "failed"}, {Number: 2, Status: "inflight"}}, now), "unavailable")

	clean := store.TurnRequestRecord{RequestID: id, Status: "completed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	if got := historyDiagnosticsForControl(context.Background(), nil, clean, []store.AttemptRecord{{Number: 1, Status: "completed"}}, now); got != nil {
		t.Fatalf("clean completed missing sidecar = %+v, want none", got)
	}
	unrelated := store.TurnRequestRecord{RequestID: id, Status: "inflight", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	if got := historyDiagnosticsForControl(context.Background(), nil, unrelated, []store.AttemptRecord{{Number: 1, Status: "inflight"}}, now); got != nil {
		t.Fatalf("inflight without a failure = %+v, want none", got)
	}
}

// Every failed attempt is an expected slot. A readable subset is partial, a
// complete set is available and no expected record at all is unavailable.
func TestHistoryDiagnosticsExpectedAttemptSlots(t *testing.T) {
	now := diagnosticFixtureTime()
	row := store.TurnRequestRecord{RequestID: fmt.Sprintf("%032x", 12), Status: "failed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	attempts := []store.AttemptRecord{{Number: 1, Status: "failed"}, {Number: 2, Status: "failed"}}
	first := fakeDiagnostic(row.RequestID, 1, failurediag.StageResponse, failurediag.ReasonHTTP, failurediag.SourceDispatch, failurediag.DispatchYes, now.Add(-40*time.Minute))
	second := fakeDiagnostic(row.RequestID, 2, failurediag.StageDispatch, failurediag.ReasonTimeout, failurediag.SourceDispatch, failurediag.DispatchYes, now.Add(-30*time.Minute))

	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{first}}, row, attempts, now), "partial", 1)
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{second}}, row, attempts, now), "partial", 2)
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{first, second}}, row, attempts, now), "available", 1, 2)
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{}, row, attempts, now), "unavailable")

	// A record that no main attempt row can explain is never substituted for
	// the missing expected attempt.
	third := fakeDiagnostic(row.RequestID, 3, failurediag.StageResponse, failurediag.ReasonHTTP, failurediag.SourceDispatch, failurediag.DispatchYes, now.Add(-20*time.Minute))
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{third}}, row, attempts, now), "unavailable")

	// A failed request that created no attempt row expects the request-level
	// admission/preparation record instead.
	zero := store.TurnRequestRecord{RequestID: fmt.Sprintf("%032x", 13), Status: "failed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	privacy := failurediag.Record{
		RequestID: zero.RequestID, AttemptNo: 0, ObservedAt: now.Add(-30 * time.Minute),
		Source: failurediag.SourcePrehistory, Stage: failurediag.StagePrivacyPrepare,
		Reason:   failurediag.ReasonPrivacyPolicyUnavailable,
		Dispatch: failurediag.DispatchNo, Commit: failurediag.CommitNo,
		DownstreamStatus: 503, Rejected: true,
	}
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{}, zero, nil, now), "unavailable")
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{privacy}}, zero, nil, now), "available", 0)
}

// The sidecar can only store attempt numbers 0..failurediag.MaxAttemptNo. An
// unlimited route can record more ordinary attempts than that, so failed sends
// beyond the diagnostic range must not make otherwise complete capture partial.
// They still stay visible as ordinary history attempts, and a missing record
// inside the supported range is still partial.
func TestHistoryDiagnosticsAttemptsBeyondDiagnosticRange(t *testing.T) {
	now := diagnosticFixtureTime()
	row := store.TurnRequestRecord{RequestID: fmt.Sprintf("%032x", 18), Status: "failed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	attempts := make([]store.AttemptRecord, 0, failurediag.MaxAttemptNo+1)
	for number := 1; number <= failurediag.MaxAttemptNo+1; number++ {
		attempts = append(attempts, store.AttemptRecord{Number: int64(number), Status: "failed"})
	}
	records := make([]failurediag.Record, 0, failurediag.MaxAttemptNo)
	for number := 1; number <= failurediag.MaxAttemptNo; number++ {
		records = append(records, fakeDiagnostic(row.RequestID, number, failurediag.StageResponse, failurediag.ReasonHTTP, failurediag.SourceDispatch, failurediag.DispatchYes, now.Add(-time.Duration(50-10*number)*time.Minute)))
	}
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: records}, row, attempts, now), "available", 1, 2, 3, 4)

	// A record missing inside the supported range remains a real partial read.
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: records[:3]}, row, attempts, now), "partial", 1, 2, 3)

	// Attempts beyond the range alone have no representable evidence, so a
	// terminal request still reports unavailable rather than claiming success.
	beyondOnly := []store.AttemptRecord{{Number: int64(failurediag.MaxAttemptNo + 1), Status: "failed"}}
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{}, row, beyondOnly, now), "unavailable")
}

// A recovered interrupted request must never claim an available empty set: the
// interrupted attempts are expected records. Only some of them means partial.
func TestHistoryDiagnosticsInterruptedRecovery(t *testing.T) {
	now := diagnosticFixtureTime()
	row := store.TurnRequestRecord{RequestID: fmt.Sprintf("%032x", 14), Status: "interrupted", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	attempts := []store.AttemptRecord{{Number: 1, Status: "interrupted"}, {Number: 2, Status: "interrupted"}}

	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{}, row, attempts, now), "unavailable")
	first := fakeDiagnostic(row.RequestID, 1, failurediag.StageRecovery, failurediag.ReasonRecovery, failurediag.SourceRecovery, failurediag.DispatchUnknown, now.Add(-30*time.Minute))
	second := fakeDiagnostic(row.RequestID, 2, failurediag.StageRecovery, failurediag.ReasonRecovery, failurediag.SourceRecovery, failurediag.DispatchUnknown, now.Add(-20*time.Minute))
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{first}}, row, attempts, now), "partial", 1)
	got := historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{first, second}}, row, attempts, now)
	assertDiagnostics(t, got, "available", 1, 2)
	if got.Records[0].Stage != "recovery" || got.Records[0].Source != "router" {
		t.Fatalf("recovery record = %+v", got.Records[0])
	}

	// A crash between retries interrupts only the parent. The saved rejection
	// explains the first attempt, not the interruption, and there is no second row.
	failure := fakeDiagnostic(row.RequestID, 1, failurediag.StageResponse, failurediag.ReasonHTTP, failurediag.SourceDispatch, failurediag.DispatchYes, now.Add(-30*time.Minute))
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{failure}}, row, []store.AttemptRecord{{Number: 1, Status: "failed"}}, now), "partial", 1)

	// An interrupted parent with no attempt row still has no readable evidence,
	// so it must report unavailable rather than an available empty set.
	noAttempts := store.TurnRequestRecord{RequestID: fmt.Sprintf("%032x", 15), Status: "interrupted", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{}, noAttempts, nil, now), "unavailable")
}

// Attempt-level records are shown only for an attempt that failed, was
// cancelled or was recovered as interrupted, and only while its main row
// exists. Completed, in-flight and unknown attempts are contradictory or
// premature, so they are omitted rather than presented as available.
func TestHistoryDiagnosticsAttemptApplicability(t *testing.T) {
	now := diagnosticFixtureTime()
	id := fmt.Sprintf("%032x", 16)
	good := fakeDiagnostic(id, 1, failurediag.StageStream, failurediag.ReasonStream, failurediag.SourceDispatch, failurediag.DispatchYes, now.Add(-30*time.Minute))

	inflight := store.TurnRequestRecord{RequestID: id, Status: "inflight", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	if got := historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{good}}, inflight, []store.AttemptRecord{{Number: 1, Status: "inflight"}}, now); got != nil {
		t.Fatalf("inflight attempt record = %+v, want none", got)
	}

	mixed := store.TurnRequestRecord{RequestID: id, Status: "inflight", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	got := historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{good}}, mixed, []store.AttemptRecord{{Number: 1, Status: "failed"}, {Number: 2, Status: "inflight"}}, now)
	assertDiagnostics(t, got, "available", 1)

	completed := store.TurnRequestRecord{RequestID: id, Status: "failed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{good}}, completed, []store.AttemptRecord{{Number: 1, Status: "completed"}}, now), "unavailable")

	cancelled := fakeDiagnostic(id, 1, failurediag.StageDispatch, failurediag.ReasonCancel, failurediag.SourceDispatch, failurediag.DispatchYes, now.Add(-30*time.Minute))
	got = historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{cancelled}}, completed, []store.AttemptRecord{{Number: 1, Status: "cancelled"}}, now)
	assertDiagnostics(t, got, "available", 1)

	// Attempt 0 describes only a terminal request with no attempt row. On an
	// in-flight request it is not applicable, so nothing is published at all.
	zero := failurediag.Record{
		RequestID: id, AttemptNo: 0, ObservedAt: now.Add(-30 * time.Minute),
		Source: failurediag.SourcePrehistory, Stage: failurediag.StagePrivacyPrepare,
		Reason:   failurediag.ReasonPrivacyPolicyUnavailable,
		Dispatch: failurediag.DispatchNo, Commit: failurediag.CommitNo,
		DownstreamStatus: 503, Rejected: true,
	}
	if got := historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{zero}}, inflight, nil, now); got != nil {
		t.Fatalf("inflight request-level record = %+v, want none", got)
	}
	completedWithFailure := store.TurnRequestRecord{RequestID: id, Status: "completed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{zero}}, completedWithFailure, []store.AttemptRecord{{Number: 1, Status: "failed"}}, now), "unavailable")
	cancelledNoAttempts := store.TurnRequestRecord{RequestID: id, Status: "cancelled", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	assertDiagnostics(t, historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{zero}}, cancelledNoAttempts, nil, now), "available", 0)
}

// A legacy attempt row can exist before any upstream send. Its linked record is
// displayed with the recorded no-dispatch fact and no invented HTTP status.
func TestHistoryDiagnosticsUnsentAttemptEvidence(t *testing.T) {
	now := diagnosticFixtureTime()
	row := store.TurnRequestRecord{RequestID: fmt.Sprintf("%032x", 17), Status: "failed", StartedAtMS: now.Add(-time.Hour).UnixMilli()}
	record := fakeDiagnostic(row.RequestID, 1, failurediag.StageDispatch, failurediag.ReasonConnect, failurediag.SourceDispatch, failurediag.DispatchNo, now.Add(-30*time.Minute))
	got := historyDiagnosticsForControl(context.Background(), &fakeFailureDiagnostics{records: []failurediag.Record{record}}, row, []store.AttemptRecord{{Number: 1, Status: "failed"}}, now)
	assertDiagnostics(t, got, "available", 1)
	mapped := got.Records[0]
	if mapped.Stage != "dispatch" || mapped.Reason != "connect" || mapped.Source != "router" {
		t.Fatalf("unsent attempt record = %+v", mapped)
	}
	if mapped.DispatchStarted == nil || *mapped.DispatchStarted {
		t.Fatalf("unsent attempt dispatch = %v, want false", mapped.DispatchStarted)
	}
	if mapped.DownstreamCommitted == nil || *mapped.DownstreamCommitted {
		t.Fatalf("unsent attempt commit = %v, want false", mapped.DownstreamCommitted)
	}
	if mapped.UpstreamHTTP != nil {
		t.Fatalf("unsent attempt invented upstream HTTP %d", *mapped.UpstreamHTTP)
	}
}

// The standalone list is exactly the ordinary prehistory rejection class: no
// parent, attempt 0, prehistory source and stage, rejected, within 14 days.
func TestHistoryStandaloneRejections(t *testing.T) {
	now := diagnosticFixtureTime()
	ordinary := failurediag.Record{
		RequestID: strings.Repeat("a", 32), AttemptNo: 0, ObservedAt: now.Add(-time.Hour),
		Source: failurediag.SourcePrehistory, Stage: failurediag.StagePrehistory, Reason: failurediag.ReasonHTTP,
		Dispatch: failurediag.DispatchNo, Commit: failurediag.CommitNo, DownstreamStatus: 400, Rejected: true,
	}
	privacy := ordinary
	privacy.RequestID = strings.Repeat("b", 32)
	privacy.Stage = failurediag.StagePrivacyPrepare
	privacy.Reason = failurediag.ReasonPrivacyPrepare
	dispatched := ordinary
	dispatched.RequestID = strings.Repeat("c", 32)
	dispatched.AttemptNo = 1
	dispatched.Source = failurediag.SourceDispatch
	dispatched.Dispatch = failurediag.DispatchYes
	dispatched.Stage = failurediag.StageResponse
	dispatched.Rejected = false
	expired := privacy
	expired.RequestID = strings.Repeat("d", 32)
	expired.Stage = failurediag.StagePrehistory
	expired.Reason = failurediag.ReasonHTTP
	expired.ObservedAt = now.Add(-failurediag.StandaloneRetention - time.Minute)
	evidence := &fakeFailureDiagnostics{rejections: []failurediag.Record{expired, privacy, dispatched, ordinary}}

	_, api, _ := historyDiagnosticsFixture(t, now, evidence)
	got, err := api.Rejections(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.AsOf != now.Format(time.RFC3339Nano) || len(got.Items) != 1 {
		t.Fatalf("rejections = %+v", got)
	}
	item := got.Items[0]
	if item.DiagnosticID != ordinary.RequestID || item.Stage != "prehistory" || item.Source != "router" || item.Reason != "http" ||
		item.DownstreamHTTP == nil || *item.DownstreamHTTP != 400 {
		t.Fatalf("standalone rejection = %+v", item)
	}
	if evidence.listLimit != control.MaxHistoryRejectionItems {
		t.Fatalf("rejection read limit = %d", evidence.listLimit)
	}
}

func TestHistoryRejectionsFailClosed(t *testing.T) {
	now := diagnosticFixtureTime()
	_, api, _ := historyDiagnosticsFixture(t, now, nil)
	_, err := api.Rejections(context.Background())
	var configErr *control.ConfigError
	if !errors.As(err, &configErr) || configErr.Status != 503 || configErr.Code != "history_unavailable" {
		t.Fatalf("missing evidence error = %v", err)
	}

	failing := &fakeFailureDiagnostics{listErr: errors.New("synthetic rejection read failure")}
	_, failingAPI, _ := historyDiagnosticsFixture(t, now, failing)
	_, err = failingAPI.Rejections(context.Background())
	if !errors.As(err, &configErr) || configErr.Status != 503 || configErr.Code != "history_unavailable" {
		t.Fatalf("read failure error = %v", err)
	}
}

// The detail closure attaches the sidecar and the whole detail still fits its
// 64 KiB bound. Existing facts and the optional diagnostics coexist.
func TestHistoryDetailIncludesDiagnostics(t *testing.T) {
	now := diagnosticFixtureTime()
	evidence := &fakeFailureDiagnostics{}
	st, api, id := historyDiagnosticsFixture(t, now, evidence)
	addHistoryAttempt(t, st, id, 1, "failed", now)
	addHistoryAttempt(t, st, id, 2, "completed", now)
	finishHistoryRequest(t, st, id, "completed", now)
	evidence.records = []failurediag.Record{
		fakeDiagnostic(id, 1, failurediag.StageResponse, failurediag.ReasonHTTP, failurediag.SourceDispatch, failurediag.DispatchYes, now.Add(-30*time.Minute)),
	}
	detail, err := api.Detail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Diagnostics == nil || detail.Diagnostics.State != "available" || len(detail.Diagnostics.Records) != 1 {
		t.Fatalf("detail diagnostics = %+v", detail.Diagnostics)
	}
	raw, err := json.Marshal(detail)
	if err != nil || len(raw) > control.MaxHistoryDetailBytes {
		t.Fatalf("detail bytes = %d err = %v", len(raw), err)
	}
}

func shortSkip() store.FailoverSkip {
	return store.FailoverSkip{Provider: strings.Repeat("p", 10), Reason: "cooling"}
}

// A failed sidecar read must never turn an authoritative history detail into an
// error: the existing facts stay present and the optional object says only that
// the failure evidence is unavailable.
func TestHistoryDetailSurvivesDiagnosticsReadFailure(t *testing.T) {
	now := diagnosticFixtureTime()
	evidence := &fakeFailureDiagnostics{lookupErr: errors.New("synthetic diagnostics read failure")}
	st, api, id := historyDiagnosticsFixture(t, now, evidence)
	addHistoryAttempt(t, st, id, 1, "failed", now)
	finishHistoryRequest(t, st, id, "failed", now)
	detail, err := api.Detail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Attempts) != 1 || detail.Attempts[0].Status != "failed" {
		t.Fatalf("main detail changed: %+v", detail.Attempts)
	}
	if detail.Diagnostics == nil || detail.Diagnostics.State != "unavailable" || detail.Diagnostics.Records == nil || len(detail.Diagnostics.Records) != 0 {
		t.Fatalf("read failure diagnostics = %+v", detail.Diagnostics)
	}
	if raw, err := json.Marshal(detail); err != nil || len(raw) > control.MaxHistoryDetailBytes {
		t.Fatalf("detail bytes = %d err = %v", len(raw), err)
	}
}

// The existing upstream-error budget runs first. If diagnostics alone are the
// reason the detail is over budget, the whole diagnostics object is dropped,
// never a silently shortened diagnostic set; all other facts stay identical.
func TestFitDetailDropsWholeDiagnostics(t *testing.T) {
	detail := control.HistoryDetail{
		Request:      historyDetailRequestBody(fmt.Sprintf("%032x", 1)),
		Attempts:     []control.HistoryAttempt{{Number: 1}},
		AttemptUsage: &control.AttemptUsageTotal{},
		Diagnostics: &control.HistoryDiagnostics{State: "available", Records: []control.HistoryDiagnostic{
			{AttemptNo: 1, Stage: "response", Reason: "http", Source: "upstream", ObservedAtMS: 1, UpstreamHTTP: ptrInt(503)},
			{AttemptNo: 2, Stage: "stream", Reason: "stream", Source: "router", ObservedAtMS: 2},
			{AttemptNo: 3, Stage: "dispatch", Reason: "connect", Source: "router", ObservedAtMS: 3, DispatchStarted: ptrBool(true)},
			{AttemptNo: 4, Stage: "dispatch", Reason: "timeout", Source: "router", ObservedAtMS: 4},
			{AttemptNo: 0, Stage: "prehistory", Reason: "http", Source: "router", ObservedAtMS: 5, DownstreamHTTP: ptrInt(400)},
		}},
	}
	diagnosticsJSON, err := json.Marshal(detail.Diagnostics)
	if err != nil {
		t.Fatal(err)
	}
	diagnostics := detail.Diagnostics
	detail = padDetailTo(t, withoutDiagnostics(detail), control.MaxHistoryDetailBytes-len(diagnosticsJSON)+1)
	detail.Diagnostics = diagnostics
	base := withoutDiagnostics(detail)
	if len(mustHistoryDetailJSON(t, base)) > control.MaxHistoryDetailBytes {
		t.Fatalf("baseline without diagnostics is already over budget")
	}
	if len(mustHistoryDetailJSON(t, detail)) <= control.MaxHistoryDetailBytes {
		t.Fatalf("fixture did not exceed the detail budget")
	}
	fitted, ok := fitDetail(detail)
	if !ok || fitted.Diagnostics != nil {
		t.Fatalf("fitDetail kept oversized diagnostics: ok=%v diagnostics=%+v", ok, fitted.Diagnostics)
	}
	if raw := mustHistoryDetailJSON(t, fitted); len(raw) > control.MaxHistoryDetailBytes {
		t.Fatalf("fitted detail = %d bytes", len(raw))
	}
	if before, after := mustHistoryDetailJSON(t, withoutDiagnostics(base)), mustHistoryDetailJSON(t, withoutDiagnostics(fitted)); !bytes.Equal(before, after) {
		t.Fatal("dropping diagnostics changed existing details facts")
	}
}

func withoutDiagnostics(detail control.HistoryDetail) control.HistoryDetail {
	detail.Diagnostics = nil
	return detail
}

func ptrInt(v int) *int { return &v }

// Messages are the older optional detail fact, so they are trimmed before the
// new diagnostics object. At least the newest message survives when diagnostics
// themselves still fit without it.
func TestFitDetailTrimsMessagesBeforeDiagnostics(t *testing.T) {
	detail := control.HistoryDetail{
		Request:      historyDetailRequestBody(fmt.Sprintf("%032x", 1)),
		Attempts:     []control.HistoryAttempt{{Number: 1}, {Number: 2}, {Number: 3}, {Number: 4}},
		AttemptUsage: &control.AttemptUsageTotal{},
		Diagnostics:  &control.HistoryDiagnostics{State: "available", Records: []control.HistoryDiagnostic{validHistoryDiagnosticForFit(1)}},
	}
	message := &control.HistoryUpstreamError{Message: strings.Repeat("x", store.MaxUpstreamFailureMessageBytes), Truncated: true}
	withOne := detail
	withOne.Attempts = append([]control.HistoryAttempt(nil), detail.Attempts...)
	withOne.Attempts[0].UpstreamError = message
	messageJSONBytes := len(mustHistoryDetailJSON(t, withOne)) - len(mustHistoryDetailJSON(t, detail))
	diagnosticsJSON, err := json.Marshal(detail.Diagnostics)
	if err != nil {
		t.Fatal(err)
	}
	detail = padDetailTo(t, detail, control.MaxHistoryDetailBytes-len(diagnosticsJSON)-messageJSONBytes-1)
	for i := range detail.Attempts {
		detail.Attempts[i].UpstreamError = message
	}
	if len(mustHistoryDetailJSON(t, detail)) <= control.MaxHistoryDetailBytes {
		t.Fatal("fixture did not exceed the detail budget")
	}
	fitted, ok := fitDetail(detail)
	if !ok || fitted.Diagnostics == nil {
		t.Fatalf("diagnostics were dropped before older messages: ok=%v diagnostics=%+v", ok, fitted.Diagnostics)
	}
	if raw := mustHistoryDetailJSON(t, fitted); len(raw) > control.MaxHistoryDetailBytes {
		t.Fatalf("fitted detail = %d bytes", len(raw))
	}
	kept := 0
	for _, attempt := range fitted.Attempts {
		if attempt.UpstreamError != nil {
			kept++
		}
	}
	if kept != 1 || fitted.Attempts[len(fitted.Attempts)-1].UpstreamError == nil {
		t.Fatalf("kept messages = %d, want only the newest", kept)
	}
}

func validHistoryDiagnosticForFit(attempt int) control.HistoryDiagnostic {
	return control.HistoryDiagnostic{AttemptNo: attempt, Stage: "response", Reason: "http", Source: "upstream", ObservedAtMS: 1, UpstreamHTTP: ptrInt(503)}
}

// Without either additive object an oversized baseline still fails closed.
func TestFitDetailFailsClosed(t *testing.T) {
	detail := control.HistoryDetail{Request: historyDetailRequestBody(fmt.Sprintf("%032x", 1)), Attempts: []control.HistoryAttempt{{Number: 1}}}
	detail = padDetailTo(t, detail, control.MaxHistoryDetailBytes+1)
	if _, ok := fitDetail(detail); ok {
		t.Fatal("detail over budget without additive fields was accepted")
	}
}
