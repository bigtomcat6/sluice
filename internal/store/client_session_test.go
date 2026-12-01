package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// The client session is bound to exactly one admitted request, stays inside the
// same durable admission transaction and disappears with that request.
func TestClientSessionRequestBinding(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))

	withSession, withoutSession := hotInput(801), hotInput(802)
	withSession.ClientSession = &ClientSession{Client: "opencode", ID: "ses_native_logical_1"}
	withoutSession.Binding.EndpointID = "other"
	if err := s.StartTurn(ctx, withSession); err != nil {
		t.Fatal(err)
	}
	if err := s.StartTurn(ctx, withoutSession); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadTurnRequest(ctx, withSession.RequestID)
	if err != nil || got.ClientSession == nil || *got.ClientSession != *withSession.ClientSession {
		t.Fatalf("client session lost: %+v %v", got.ClientSession, err)
	}
	if got, err := s.LoadTurnRequest(ctx, withoutSession.RequestID); err != nil || got.ClientSession != nil {
		t.Fatalf("absent client session invented: %+v %v", got.ClientSession, err)
	}

	// The maximum accepted id survives both the bounded projection and the row
	// validator (its TEXT bound is 256, not the default 64).
	longest := hotInput(805)
	longest.ClientSession = &ClientSession{Client: "opencode", ID: strings.Repeat("s", 256)}
	if err := s.StartTurn(ctx, longest); err != nil {
		t.Fatal(err)
	}
	if got := mustLoad(t, s, longest.RequestID); got.ClientSession == nil || got.ClientSession.ID != longest.ClientSession.ID {
		t.Fatalf("maximum client session id lost: %+v", got.ClientSession)
	}

	// A sibling request in the same affinity session still owns its own value.
	sibling := hotInput(803)
	sibling.ClientSession = &ClientSession{Client: "opencode", ID: "ses_native_logical_2"}
	if err := s.StartTurn(ctx, sibling); err != nil {
		t.Fatal(err)
	}
	first, second := mustLoad(t, s, withSession.RequestID), mustLoad(t, s, sibling.RequestID)
	if first.SessionHash != second.SessionHash {
		t.Fatal("fixture must share one session hash")
	}
	if first.ClientSession.ID == second.ClientSession.ID {
		t.Fatal("sibling requests crossed their client session")
	}

	for _, mutate := range []func(*TurnStartInput){
		func(in *TurnStartInput) { in.ClientSession.Client = "cursor" },
		func(in *TurnStartInput) { in.ClientSession.ID = "" },
		func(in *TurnStartInput) { in.ClientSession.ID = "has space" },
		func(in *TurnStartInput) { in.ClientSession.ID = "has,comma" },
		func(in *TurnStartInput) { in.ClientSession.ID = "tab\there" },
		func(in *TurnStartInput) { in.ClientSession.ID = "é" },
		func(in *TurnStartInput) { in.ClientSession.ID = strings.Repeat("x", 257) },
	} {
		bad := hotInput(804)
		bad.ClientSession = &ClientSession{Client: "opencode", ID: "ses_native_logical_1"}
		mutate(&bad)
		requireCode(t, s.StartTurn(ctx, bad), CodeInvalidInput)
	}

	// Retention removes the request row and its client session together; the
	// calendar tables never gain a copy.
	if _, err := s.db.Exec(`UPDATE request_records SET status='completed',finished_at_ms=1000 WHERE request_id=?`, withSession.RequestID); err != nil {
		t.Fatal(err)
	}
	// The returned count also includes expired bindings, so only the request
	// row's absence is asserted here.
	if _, err := s.RunRetention(ctx, 1000+retentionWindowMS+usageFactBucketMS+1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadTurnRequest(ctx, withSession.RequestID); err == nil {
		t.Fatal("retained request row was still readable")
	} else {
		requireCode(t, err, CodeRequestNotFound)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND sql LIKE '%client_session%' AND name <> 'request_records'`); got != 0 {
		t.Fatal("client session leaked into another table")
	}
}

func mustLoad(t *testing.T, s *Store, id string) TurnRequestRecord {
	t.Helper()
	r, err := s.LoadTurnRequest(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
