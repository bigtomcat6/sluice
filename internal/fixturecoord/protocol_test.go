package fixturecoord

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestStrictProtocolRejectsMissingNullExtraDuplicate(t *testing.T) {
	for _, raw := range []string{`{}`, `{"pid":null}`, `{"pid":1,"pid":2}`, `{"extra":1}`} {
		var id Identity
		if StrictJSON([]byte(raw), &id) == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}
func TestLostAckStickyAndOriginalIntentNeverReallocated(t *testing.T) {
	calls := 0
	c := &Client{nonce: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", sender: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", exchange: func(_ context.Context, f Frame) (Reply, error) { calls++; return Reply{}, errors.New("lost channel") }}
	_, err := c.prearm(context.Background(), Plan{Role: "core", OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Revision: 1, Ordinal: 1})
	if !errors.Is(err, ErrAbort) {
		t.Fatal(err)
	}
	_, _ = c.prearm(context.Background(), Plan{Role: "core", OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Revision: 1, Ordinal: 1})
	if calls != 1 {
		t.Fatal("replayed after lost admission")
	}
}
func TestStartedUntrackedIsDistinctFromAbort(t *testing.T) {
	err := &StartedUntracked{ErrAbort}
	if !errors.Is(err, ErrStartedUntracked) || !errors.Is(err, ErrAbort) {
		t.Fatal(err)
	}
}
func TestAckChecksExactLaunch(t *testing.T) {
	c := &Client{nonce: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", sender: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", exchange: func(_ context.Context, f Frame) (Reply, error) {
		return Reply{1, f.Nonce, "cccccccccccccccccccccccccccccccc", "ack", json.RawMessage(`{}`)}, nil
	}}
	if c.await(context.Background(), "dddddddddddddddddddddddddddddddd", "child_entry", struct{}{}) == nil {
		t.Fatal("accepted other launch ACK")
	}
}

func TestFix1ClosedRoleCorrelation(t *testing.T) {
	op := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, test := range []struct {
		role, operation   string
		revision, ordinal uint64
		valid             bool
	}{
		{"core", op, 3, 1, true}, {"core", op, 4, 2, true}, {"successor", op, 3, 1, true},
		{"core", "", 3, 1, false}, {"successor", "", 3, 1, false}, {"core", op, 0, 1, false}, {"core", op, 3, 3, false},
		{"manager", "", 0, 1, true}, {"manager", "", 0, 2, false},
		{"bootstrap_describe", "", 0, 1, true}, {"bootstrap_prepare", "", 0, 2, true}, {"bootstrap_selection", "", 0, 3, true},
		{"bootstrap_arbitrary", "", 0, 1, false}, {"bootstrap_run", "", 0, 1, false},
	} {
		if validLaunchCorrelation(test.role, test.operation, test.revision, test.ordinal) != test.valid {
			t.Fatalf("correlation %+v", test)
		}
	}
}
