package store

import (
	"context"
	"path/filepath"
	"testing"
)

// A completion admitted to the queue keeps the answer-TPS pointers it was
// admitted with, like the dispatch observation: mutating the caller's values
// after Enqueue must not change the queued write.
func TestAnswerTPSQueueDetachesCallerPointers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	mustStart(t, s, "queued", "s", fixtureTargetGo)
	release := acquireWriteLock(t, path)
	q := NewCompletionQueue(s)
	cleanupQueue(t, q)

	reasoning, firstText, answer := int64(4), int64(1200), int64(800)
	c := fixtureCompletion("queued", 1)
	c.Usage.ReasoningTokens = &reasoning
	c.FirstTextAtMS = &firstText
	c.AnswerGenerationMS = &answer
	if err := q.Enqueue(c); err != nil {
		t.Fatal(err)
	}
	// Mutate the caller's variables while the write is blocked on the lock.
	reasoning, firstText, answer = 9, 1300, 200
	release()
	shutdownQueue(t, q, "")

	r, err := s.LoadTurnRequest(context.Background(), testID("queued"))
	if err != nil {
		t.Fatal(err)
	}
	if r.FirstTextAtMS == nil || *r.FirstTextAtMS != 1200 || r.AnswerGenerationMS == nil || *r.AnswerGenerationMS != 800 || r.ReasoningTokens == nil || *r.ReasoningTokens != 4 {
		t.Fatalf("queued completion changed after caller mutation: %+v", r)
	}
}

func assertAnswerPtr(t *testing.T, name string, want, got *int64) {
	t.Helper()
	if (want == nil) != (got == nil) || want != nil && *want != *got {
		t.Fatalf("%s = %v, want %v", name, got, want)
	}
}

// Null, explicit zero and positive values all round-trip, survive a reopen and
// leave the legacy three counts and state unchanged.
func TestAnswerTPSRequestPersistence(t *testing.T) {
	for _, tc := range []struct {
		name             string
		reasoning, first *int64
		answer           *int64
	}{
		{"unknown", nil, nil, nil},
		{"explicit_zero", ptrI(0), ptrI(0), ptrI(0)},
		{"positive", ptrI(4), ptrI(1200), ptrI(800)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			s := openTestStore(t, path)
			mustStart(t, s, "r", "s", fixtureTargetGo)
			c := fixtureCompletion("r", 1)
			c.Usage.ReasoningTokens = tc.reasoning
			c.FirstTextAtMS = tc.first
			c.AnswerGenerationMS = tc.answer
			if err := s.Complete(context.Background(), c); err != nil {
				t.Fatal(err)
			}
			check := func(label string, r TurnRequestRecord) {
				t.Helper()
				assertAnswerPtr(t, label+" reasoning", tc.reasoning, r.ReasoningTokens)
				assertAnswerPtr(t, label+" first_text", tc.first, r.FirstTextAtMS)
				assertAnswerPtr(t, label+" answer_generation", tc.answer, r.AnswerGenerationMS)
				if r.PromptTokens == nil || *r.PromptTokens != 1000 || r.CachedTokens == nil || *r.CachedTokens != 200 || r.OutputTokens == nil || *r.OutputTokens != 300 || r.UsageState == nil || *r.UsageState != "complete" {
					t.Fatalf("legacy usage changed: %+v", r)
				}
			}
			r, err := s.LoadTurnRequest(context.Background(), testID("r"))
			if err != nil {
				t.Fatal(err)
			}
			check("live", r)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			reopened := openTestStore(t, path)
			defer reopened.Close()
			again, err := reopened.LoadTurnRequest(context.Background(), testID("r"))
			if err != nil {
				t.Fatal(err)
			}
			check("durable", again)
		})
	}
}

// A negative new fact is invalid terminal metadata and changes no row.
func TestAnswerTPSInvalidNegativeFacts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Completion)
	}{
		{"reasoning", func(c *Completion) { n := int64(-1); c.Usage.ReasoningTokens = &n }},
		{"first_text", func(c *Completion) { n := int64(-1); c.FirstTextAtMS = &n }},
		{"answer_generation", func(c *Completion) { n := int64(-1); c.AnswerGenerationMS = &n }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			mustStart(t, s, "r", "s", fixtureTargetGo)
			c := fixtureCompletion("r", 1)
			tc.mutate(&c)
			requireCode(t, s.Complete(context.Background(), c), CodeCompletionInvalid)
			r, err := s.LoadTurnRequest(context.Background(), testID("r"))
			if err != nil || r.Status != "inflight" || r.ReasoningTokens != nil || r.FirstTextAtMS != nil || r.AnswerGenerationMS != nil {
				t.Fatalf("invalid facts changed the row: %+v %v", r, err)
			}
		})
	}
}

// A terminal legacy row is never overwritten by a later completion, so the new
// columns cannot be retro-filled through a replayed completion.
func TestAnswerTPSLegacyTerminalNotOverwritten(t *testing.T) {
	s, in := attemptFixture(t)
	ctx := context.Background()
	first := Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes"}
	if err := s.Complete(ctx, first); err != nil {
		t.Fatal(err)
	}
	reasoning, firstText, answer := int64(4), int64(1200), int64(800)
	replay := first
	replay.Usage.ReasoningTokens, replay.FirstTextAtMS, replay.AnswerGenerationMS = &reasoning, &firstText, &answer
	if err := s.Complete(ctx, replay); err != nil {
		t.Fatal(err)
	}
	r, err := s.LoadTurnRequest(ctx, in.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "completed" || r.FinishedAtMS == nil || *r.FinishedAtMS != 2000 {
		t.Fatalf("old terminal changed: %+v", r)
	}
	if r.ReasoningTokens != nil || r.FirstTextAtMS != nil || r.AnswerGenerationMS != nil {
		t.Fatal("a later completion backfilled answer-TPS facts into a terminal row")
	}
}
