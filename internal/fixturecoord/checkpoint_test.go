package fixturecoord

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func increment3Fact() CheckpointFact {
	return CheckpointFact{Name: "manager.reply.before_send", Purpose: "accepted_reply", OperationID: strings.Repeat("a", 32), ExpectedRevision: 4, NextRevision: 4, ContentSHA256: strings.Repeat("b", 64), Ordinal: 1, RequestDigest: strings.Repeat("c", 64)}
}
func TestIncrement3CheckpointStrictReplyAndStickyAbort(t *testing.T) {
	for _, status := range []string{"continue", "drop_reply", "hold", "ack"} {
		t.Run(status, func(t *testing.T) {
			calls := 0
			c := &Client{nonce: strings.Repeat("d", 32), sender: strings.Repeat("e", 32)}
			c.exchange = func(ctx context.Context, f Frame) (Reply, error) {
				calls++
				if f.Kind != "checkpoint" || f.LaunchID != c.sender {
					t.Fatal("wrong actual request")
				}
				return Reply{1, c.nonce, c.sender, status, json.RawMessage(`{}`)}, nil
			}
			err := c.checkpoint(context.Background(), increment3Fact())
			if status == "continue" && err != nil {
				t.Fatal(err)
			}
			if status == "drop_reply" && (!errors.Is(err, ErrDropReply) || c.admission() != nil) {
				t.Fatal("expected loss became abort")
			}
			if status == "hold" || status == "ack" {
				if !errors.Is(err, ErrAbort) {
					t.Fatal(err)
				}
				_ = c.checkpoint(context.Background(), increment3Fact())
				if calls != 1 {
					t.Fatal("sticky abort exchanged again")
				}
			}
		})
	}
}
func TestIncrement3CheckpointRejectsIncompleteFactsBeforeTransport(t *testing.T) {
	fact := increment3Fact()
	fact.NextRevision++
	c := &Client{exchange: func(context.Context, Frame) (Reply, error) {
		t.Fatal("invalid facts reached wire")
		return Reply{}, nil
	}}
	if !errors.Is(c.checkpoint(context.Background(), fact), ErrAbort) {
		t.Fatal("invalid revision pair accepted")
	}
}
func TestIncrement3CheckpointKeepsCallerDeadlineAcrossPhases(t *testing.T) {
	c := &Client{nonce: strings.Repeat("d", 32), sender: strings.Repeat("e", 32)}
	deadline := time.Now().Add(time.Second)
	calls := 0
	c.exchange = func(ctx context.Context, f Frame) (Reply, error) {
		calls++
		got, ok := ctx.Deadline()
		if !ok || !got.Equal(deadline) {
			t.Fatal("phase reset or extended original deadline")
		}
		return Reply{1, c.nonce, c.sender, "continue", json.RawMessage(`{}`)}, nil
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	fact := increment3Fact()
	for i := 0; i < 2; i++ {
		if err := c.checkpoint(ctx, fact); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatal(calls)
	}
}

func TestIncrement3Fix1CanceledExchangeCannotContinueOrDrop(t *testing.T) {
	for _, status := range []string{"continue", "drop_reply"} {
		t.Run(status, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			c := &Client{nonce: strings.Repeat("d", 32), sender: strings.Repeat("e", 32)}
			c.exchange = func(context.Context, Frame) (Reply, error) {
				calls++
				cancel()
				return Reply{1, c.nonce, c.sender, status, json.RawMessage(`{}`)}, nil
			}
			if err := c.checkpoint(ctx, increment3Fact()); !errors.Is(err, ErrAbort) || errors.Is(err, ErrDropReply) {
				t.Errorf("canceled completion admitted as %v", err)
			}
			if c.admission() == nil {
				t.Error("return-time cancellation did not latch abort")
			}
			_ = c.checkpoint(context.Background(), increment3Fact())
			if calls != 1 {
				t.Errorf("sticky abort made %d exchanges", calls)
			}
		})
	}
}
