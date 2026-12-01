package journal

import (
	"context"
	"testing"
	"time"

	"sluice/internal/privacy"
)

func TestJournalDetailStatsMatchDetailSnapshot(t *testing.T) {
	now := time.Date(2026, 10, 27, 8, 0, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{Now: func() time.Time { return now }})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	meta := testMeta()
	ticket := j.Begin(meta, p.policy)
	prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
	ticket.Prepared(prep)
	ticket.Dispatched()
	prep.Close()
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})

	// Finish only queues the raw detail; compressed storage is published by the
	// packer. DetailStats reports published storage, so wait for it through the
	// existing context-aware payload read before asserting the charged bytes.
	if _, err := j.Payload(context.Background(), meta.RequestID); err != nil {
		t.Fatalf("case=stored-detail-not-ready code=%s", codeOf(t, err))
	}
	stats := j.DetailStats()
	if stats.Records != 1 || stats.Bodies != 1 || stats.Snips < 1 || stats.Bytes <= 0 {
		t.Fatalf("unexpected detail stats: %#v", stats)
	}
	records, snips, bodies, bytes := j.detailSnapshot()
	if stats.Records != records || stats.Snips != snips || stats.Bodies != bodies || stats.Bytes != bytes {
		t.Fatalf("accessor disagrees with detailSnapshot: %#v vs %d/%d/%d/%d", stats, records, snips, bodies, bytes)
	}
	closeTestJournal(t, j)
}

func TestJournalDetailStatsEmptyJournalAndNil(t *testing.T) {
	now := time.Date(2026, 10, 27, 8, 0, 0, 0, time.UTC)
	main, _ := openTestJournal(t, Options{Now: func() time.Time { return now }})
	stats := main.DetailStats()
	if stats != (DetailStats{}) {
		t.Fatalf("empty journal reported non-zero detail: %#v", stats)
	}
	var nilJournal *Journal
	if stats := nilJournal.DetailStats(); stats != (DetailStats{}) {
		t.Fatalf("nil journal reported non-zero detail: %#v", stats)
	}
	closeTestJournal(t, main)
}
